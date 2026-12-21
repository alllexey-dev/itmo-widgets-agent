package pair

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

var (
	// ErrSessionRejected: ITMO.ID refused the new session at its first refresh (exit code 4).
	ErrSessionRejected = errors.New("ИТМО не принял новую сессию: запустите команду ещё раз")
	ErrExpired         = errors.New("время подключения истекло или его отменили на телефоне, запустите команду ещё раз")
	ErrOtherAccount    = errors.New("сессия ИТМО от другого аккаунта, чем подключение: запустите команду ещё раз")
	ErrPaired          = errors.New("агент уже подключён: renew обновит вход в ИТМО, unpair отключит агент")
)

// Flow runs `pair` and `renew`.
type Flow struct {
	Backend *backend.Client
	// ITMO is a template for the one refresh of the new session; its Save is not used.
	ITMO    *itmo.Client
	Files   state.Files
	Origin  string
	Name    string
	Version string
	// Scopes requested at CONNECT; nil keeps the defaults, an explicit empty list disables pairing.
	Scopes      []string
	WatchOrigin string
	OfferSSO    bool
	View        View
	Log         *slog.Logger
	Now         func() time.Time
	Sleep       func(context.Context, time.Duration) error
}

// A renewal replaces only the ITMO session, and cannot change Widgets permissions.
func requestedGrants(scopes []string, renew bool) []backend.GrantRequest {
	var grants []backend.GrantRequest
	if !renew {
		if len(scopes) == 0 {
			scopes = []string{"sport"}
		}
		for _, scope := range scopes {
			grants = append(grants, backend.GrantRequest{ID: "widgets:" + scope})
		}
	}
	return append(grants, backend.GrantRequest{ID: backend.RefreshGrantID, Required: true})
}

// Pair connects this agent (CONNECT) or, with renew, gets a new ITMO session for its connection (RENEW).
func (f *Flow) Pair(ctx context.Context, renew bool) error {
	retained, _ := f.Files.Retained.(*delivery.Runtime)
	if f.Files.Retained != nil && (retained == nil || renew || f.OfferSSO || f.Origin != config.DevBackendURL || f.Backend.BaseURL != config.DevBackendURL) {
		return errors.New("для пилота нужен новый QR на dev без SSO, обычная замена входа недоступна")
	}
	if !renew && f.Scopes != nil && len(f.Scopes) == 0 {
		return errors.New("в IW_FEATURES нет действующих функций, для записи на физкультуру укажите sport")
	}
	t, err := NewTarget()
	if err != nil {
		return err
	}
	commitment := Commitment(t.PK, t.Secret)
	grants := requestedGrants(f.Scopes, renew)
	token, tokenErr := f.Files.Token()
	kind := KindConnect
	var ch backend.Challenge
	switch {
	case renew && tokenErr != nil:
		return fmt.Errorf("агент не подключён, сначала выполните pair: %w", tokenErr)
	case renew:
		kind = KindRenew
		ch, err = f.Backend.WithToken(token).RenewPairing(ctx, commitment, grants)
	case tokenErr == nil:
		if retained != nil {
			return errors.New("пилот уже подключён, обновите вход на телефоне или выполните unpair для нового подключения")
		}
		return ErrPaired
	case !errors.Is(tokenErr, os.ErrNotExist):
		return fmt.Errorf("токен агента не читается: %w", tokenErr)
	default:
		if retained != nil {
			if _, err := os.Lstat(f.Files.SessionPath()); !errors.Is(err, os.ErrNotExist) {
				return errors.New("здесь остались файлы входа. Проверьте отключение на телефоне и укажите новую пустую папку IW_STATE_DIR")
			}
		}
		ch, err = f.connect(ctx, backend.ChallengeRequest{Kind: KindConnect, ClientID: backend.AgentClientID,
			KeyCommitment: commitment, Name: f.Name, Version: f.Version, Platform: Platform(), Grants: grants})
	}
	if err != nil {
		return fmt.Errorf("сервер не создал подключение: %w", err)
	}
	if _, err := ParseUUID(ch.ID); err != nil {
		return err
	}
	if err := f.View.Link(Link(f.Origin, ch.Code, t.PK, t.Secret), ch.ExpiresAt); err != nil {
		return err
	}

	claim, err := f.wait(ctx, ch)
	if err != nil {
		return err
	}
	newToken := ""
	if !renew {
		if !strings.HasPrefix(claim.Token, "iwc_") {
			return errors.New("сервер не выдал токен подключения")
		}
		token, newToken = claim.Token, claim.Token
	}
	if retained != nil {
		return f.retain(ctx, retained, t, ch.ID, claim)
	}
	mode := refreshOnly
	if !renew && f.OfferSSO && f.watchAllowed() {
		mode = optionalSSO
	}
	bundle, err := t.open(claim.SealedBundle, ch.ID, kind, f.Now(), mode)
	if err != nil {
		f.abandon(ctx, newToken, "")
		return err
	}
	c := *f.ITMO
	c.Save = nil
	c.SetSession(bundle.session())
	if err := f.finish(ctx, token, claim.Connection.ID, newToken != "", &c); err != nil {
		f.abandon(ctx, newToken, c.Session().RefreshToken)
		return err
	}
	return nil
}

func (b Bundle) session() *state.Session {
	return &state.Session{Isu: b.Isu, Sid: b.Itmo.Sid, ExpiresAt: b.Itmo.ExpiresAt, SSO: b.sso,
		RefreshToken: b.Itmo.RefreshToken, RefreshExpiresAt: b.Itmo.RefreshExpiresAt}
}

func (f *Flow) retain(ctx context.Context, owner *delivery.Runtime, target *Target, id string, claim backend.Claim) error {
	b, recipient, err := target.OpenForRetention(claim.SealedBundle, id, KindConnect, f.Now())
	if err != nil {
		f.abandon(ctx, claim.Token, "")
		return err
	}
	verified, err := owner.Connect(ctx, f.Backend.WithToken(claim.Token), claim.Connection.ID, id, *b.session(), recipient)
	if err != nil {
		f.abandon(ctx, claim.Token, verified.RefreshToken)
		if errors.Is(err, delivery.ErrUnusable) {
			return ErrSessionRejected
		}
		return fmt.Errorf("не удалось подтвердить подключение пилота: %w", err)
	}
	f.View.Paired(verified.Isu)
	return nil
}

func (f *Flow) watchAllowed() bool {
	return (f.WatchOrigin == config.DefaultBackendURL || f.WatchOrigin == config.DevBackendURL) &&
		f.Backend.BaseURL == f.WatchOrigin && f.Origin == f.WatchOrigin
}

// Only an explicit CONNECT on the configured official origin may offer watch grants.
func (f *Flow) connect(ctx context.Context, req backend.ChallengeRequest) (backend.Challenge, error) {
	if !f.watchAllowed() {
		return f.Backend.CreatePairing(ctx, req)
	}

	client := *f.Backend
	client.HTTP = &http.Client{Transport: f.Backend.HTTP.Transport, Timeout: f.Backend.HTTP.Timeout, CheckRedirect: itmo.NoRedirects}
	extended := req
	extended.Grants = slices.Concat(req.Grants, []backend.GrantRequest{
		{ID: "widgets:watch:schedule"},
		{ID: "widgets:watch:marks"},
		{ID: "widgets:watch:qr"},
	})
	if f.OfferSSO {
		extended.Grants = append(extended.Grants,
			backend.GrantRequest{ID: backend.SSOGrantID},
			backend.GrantRequest{ID: "widgets:watch:bars"})
	}
	ch, err := client.CreatePairing(ctx, extended)
	if f.OfferSSO || f.WatchOrigin != config.DevBackendURL || backend.StatusOf(err) != http.StatusBadRequest ||
		backend.CodeOf(err) != "invalid_request_data" || ctx.Err() != nil {
		return ch, err
	}
	// The dev registry may not yet include all three grants. Retry once with exactly the
	// original grant set, never after a lost response, denial or rate limit.
	f.Log.Warn("watch grant request rejected; requesting the standard dev pairing instead")
	return client.CreatePairing(ctx, req)
}

// Platform is the challenge's platform; the phone picks the browser label of the ITMO.ID sign-in by it.
func Platform() string {
	if runtime.GOOS == "darwin" {
		return "macos"
	}
	return runtime.GOOS
}

// wait claims the challenge every 2 seconds until the phone approves it; Backend answers 404 once it expired.
func (f *Flow) wait(ctx context.Context, ch backend.Challenge) (backend.Claim, error) {
	deadline := f.Now().Add(15 * time.Minute)
	shown := false
	for f.Now().Before(deadline) {
		if err := f.Sleep(ctx, 2*time.Second); err != nil {
			return backend.Claim{}, err
		}
		c, err := f.Backend.ClaimPairing(ctx, ch.ID, ch.ClaimSecret)
		if backend.StatusOf(err) == http.StatusNotFound {
			return c, ErrExpired
		}
		if err != nil {
			f.Log.Warn("pairing claim failed", "err", err)
			continue
		}
		switch c.Status {
		case "OPENED":
			if !shown {
				f.View.Opened()
				shown = true
			}
		case "CLAIMED":
			return c, nil
		}
	}
	return backend.Claim{}, ErrExpired
}

// finish checks the token and the account, refreshes the new session once and only then writes anything. A renewal
// ends the replaced session too, in case the phone could not.
func (f *Flow) finish(ctx context.Context, token, claimedID string, saveToken bool, c *itmo.Client) error {
	me, err := f.Backend.WithToken(token).Me(ctx)
	if err != nil {
		return fmt.Errorf("сервер не принял токен подключения: %w", err)
	}
	if c.Session().Isu != me.Isu {
		return ErrOtherAccount
	}
	conn := me.Connection
	grants := conn.ItmoGrants
	approved := len(grants) == 1 && grants[0] == backend.RefreshGrantID
	if c.Session().SSO != nil {
		// Before the first status report a newly approved session is still "none".
		approved = saveToken && conn.Client == "agent" && conn.RevokedAt == nil &&
			(conn.ItmoStatus == "none" || conn.ItmoStatus == "ok") &&
			len(grants) == 2 && slices.Contains(grants, backend.RefreshGrantID) && slices.Contains(grants, backend.SSOGrantID)
	}
	if claimedID == "" || conn.ID != claimedID || conn.ClientID != backend.AgentClientID ||
		conn.Itmo == nil || conn.Itmo.Sid != c.Session().Sid || !conn.Itmo.ExpiresAt.After(f.Now()) ||
		!approved {
		return ErrBundle
	}
	if err := c.Refresh(ctx); err != nil {
		if errors.Is(err, itmo.ErrSessionClosed) {
			return ErrSessionRejected
		}
		return fmt.Errorf("ITMO.ID недоступен, попробуйте позже: %w", err)
	}
	if c.Session().SSO == nil && slices.Contains(grants, backend.SSOGrantID) {
		return ErrBundle
	}
	if saveToken {
		if err := f.Files.CreatePair(token, *c.Session()); err != nil {
			return err
		}
	} else if err := f.replaceSession(ctx, token, c); err != nil {
		return err
	}
	f.Log.Info("paired", "isu", me.Isu)
	f.View.Paired(me.Isu)
	return nil
}

// Another terminal can disconnect and pair again while this QR is open.
func (f *Flow) replaceSession(ctx context.Context, token string, c *itmo.Client) error {
	old, _, hadOld, _ := f.Files.Session()
	current, err := f.Files.Token()
	if err != nil {
		return err
	}
	if current != token {
		return errors.New("подключение изменилось, запустите renew ещё раз")
	}
	if _, err := f.Files.SaveSession(*c.Session()); err != nil {
		return err
	}
	if hadOld && old.Sid != "" && old.Sid != c.Session().Sid {
		if err := c.Logout(ctx, old.RefreshToken); err != nil {
			f.Log.Warn("ending the replaced ITMO session failed; the phone ends it", "err", err)
		}
	}
	return nil
}

// abandon undoes a claimed pairing that failed its checks, best effort: the new ITMO session ends, and a new
// connection is revoked so it does not hold one of the five places.
func (f *Flow) abandon(ctx context.Context, newToken, refresh string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if refresh != "" {
		if err := f.ITMO.Logout(ctx, refresh); err != nil {
			f.Log.Warn("ending the new ITMO session failed", "err", err)
		}
	}
	if newToken != "" {
		if err := f.Backend.WithToken(newToken).RevokeSelf(ctx); err != nil {
			f.Log.Warn("revoking the new connection failed", "err", err)
		}
	}
}

// View shows the pairing to the user: Text prints it for logs and pipes, the TUI draws a screen.
type View interface {
	// Link shows the QR and the link; expiresAt may be zero.
	Link(link string, expiresAt time.Time) error
	// Opened says the phone opened the link and the rest happens there.
	Opened()
	Paired(isu int64)
}

// Text is the plain View: the QR and the link go to W, which may be a log. Renew words it for `renew`.
type Text struct {
	W     io.Writer
	Renew bool
}

func (t Text) Link(link string, _ time.Time) error {
	where := "Профиль -> «Устройства» -> «Подключить устройство»"
	if t.Renew {
		where = "Профиль -> «Устройства» -> этот агент -> «Обновить вход»"
	}
	fmt.Fprintf(t.W, "Откройте ITMO.Widgets на телефоне: %s и отсканируйте QR:\n\n", where)
	if err := WriteQR(t.W, link); err != nil {
		return err
	}
	_, err := fmt.Fprintf(t.W, "\nИли вставьте ссылку в приложении:\n%s\n\nСсылка действует 2 минуты, не пересылайте её.\n", link)
	return err
}

func (t Text) Opened() {
	fmt.Fprintln(t.W, "\nТелефон открыл ссылку: подтвердите там подключение и войдите в ИТМО.")
}

func (t Text) Paired(isu int64) {
	if t.Renew {
		fmt.Fprintf(t.W, "\nВход в ИТМО обновлён (ISU %d). Запущенный агент подхватит его сам.\n", isu)
		return
	}
	fmt.Fprintf(t.W, "\nПодключено (ISU %d). Запустите агент: itmo-widgets-agent run\n", isu)
}
