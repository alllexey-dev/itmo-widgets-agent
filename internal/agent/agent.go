// Package agent is the poll loop: it long-polls Backend events and hands them to the features.
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/pair"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/sheetcsv"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/sport"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

const (
	pollWait       = 30
	itmoPerHour    = 60
	keepAlive      = 24 * time.Hour
	maxBackoff     = 5 * time.Minute
	rateLimitPause = time.Minute
	accessOffPause = time.Hour
	healthyPoll    = 2 * time.Minute
	tokenWait      = 10 * time.Second
)

// ErrTokenRevoked: Backend answered 401; the ITMO session was logged out (best effort) and the files wiped (exit code 3).
var ErrTokenRevoked = errors.New("агент отключён на сервере: токен и сессия ИТМО удалены, подключите агент заново (pair)")

type Agent struct {
	Files    state.Files
	Backend  *backend.Client
	ITMO     *itmo.Client
	Sport    *sport.Executor
	Features map[string]bool
	Log      *slog.Logger
	Now      func() time.Time
	Sleep    func(context.Context, time.Duration) error

	version     string
	watchOrigin string
	offerSSO    bool
	retained    *delivery.Runtime
	// handle processes one event; tests replace it.
	handle      func(context.Context, backend.Event) error
	st          state.State
	loadedMtime int64
	sessionOK   bool
	watching    *sessionWatch
	openCSV     csvReader
	jitter      func(time.Duration) time.Duration
}

// Build wires the real clients. now is the only clock; tests pass a fake one.
func Build(cfg config.Config, build backend.BuildInfo, log *slog.Logger, now func() time.Time) *Agent {
	ua := "itmo-widgets-agent/" + build.Version
	plain := &http.Client{Transport: http.DefaultTransport}
	itmoHTTP := &http.Client{
		Transport:     budget.NewWithWatch(http.DefaultTransport, itmoPerHour, itmoPerHour, time.Hour, now),
		CheckRedirect: itmo.NoRedirects,
	}
	a := &Agent{
		Files:       state.Files{Dir: cfg.StateDir, TokenPath: cfg.TokenFile},
		Backend:     &backend.Client{BaseURL: cfg.BackendURL, UserAgent: ua, XClient: build.XClient(), HTTP: plain},
		ITMO:        &itmo.Client{HTTP: itmoHTTP, TokenURL: itmo.DefaultTokenURL, BaseURL: itmo.DefaultBaseURL, UserAgent: ua, Now: now},
		Features:    cfg.Features,
		watchOrigin: cfg.WatchOrigin,
		offerSSO:    cfg.OfferSSO,
		Log:         log,
		Now:         now,
		Sleep:       sleep,
		version:     build.Version,
		openCSV:     sheetcsv.New(now).OpenCSV,
	}
	if cfg.DevDelivery {
		plain.CheckRedirect = itmo.NoRedirects
		a.retained = delivery.NewRuntime(a.Files, delivery.SignedOffers{Issuer: a.ITMO, Now: now}, now)
		a.Files.Retained = a.retained
	}
	a.ITMO.Save = func(old, s state.Session) error {
		if a.retained != nil {
			m, err := a.retained.Rotate(a.Backend.Token, old, s)
			if err != nil {
				a.discardSession()
				return err
			}
			a.loadedMtime = m
			return nil
		}
		// A separate renew process may have replaced the file during the
		// HTTP round trip. Do not write a late refresh over its login.
		if a.loadedMtime != 0 {
			previous, m, ok, err := a.Files.Session()
			if err != nil || !ok || m != a.loadedMtime || previous.Isu != s.Isu || previous.Sid != s.Sid {
				a.discardSession()
				return errors.New("session replaced while refreshing")
			}
		}
		m, err := a.Files.SaveSession(s)
		if err == nil {
			a.loadedMtime = m
		}
		return err
	}
	a.Sport = &sport.Executor{Backend: a.Backend, ITMO: a.ITMO, Log: log, Now: now,
		Record: func(at state.SportAttempt) { a.st.AddSport(at) }}
	a.jitter = Jitter
	return a
}

// PairFlow returns the pairing flow over the same clients; a new connection asks for the scopes of the features.
func (a *Agent) PairFlow(name, version string, view pair.View) *pair.Flow {
	u, _ := url.Parse(a.Backend.BaseURL)
	scopes := []string{}
	if a.Features["sport"] {
		scopes = append(scopes, "sport")
	}
	return &pair.Flow{
		Backend: a.Backend, ITMO: a.ITMO, Files: a.Files, Origin: u.Scheme + "://" + u.Host,
		Name: name, Version: version, Scopes: scopes, WatchOrigin: a.watchOrigin, OfferSSO: a.offerSSO,
		View: view, Log: a.Log, Now: a.Now, Sleep: a.Sleep,
	}
}

// Run polls until ctx ends or the token is revoked. Without a token it waits for one.
func (a *Agent) Run(ctx context.Context) error {
	token, err := a.waitToken(ctx)
	if err != nil || token == "" {
		return err
	}
	a.Backend = a.Backend.WithToken(token)
	a.Sport.Backend = a.Backend
	if a.handle == nil {
		a.handle = a.handleEvent
	}
	if a.st, err = a.Files.State(); err != nil {
		a.Log.Warn("state.json unreadable, starting from the beginning", "err", err)
	}
	a.Log.Info("agent started", "cursor", a.st.Cursor)
	var nextDelivery time.Time
	if err := a.reconcileDelivery(ctx, &nextDelivery); err != nil || ctx.Err() != nil {
		return err
	}
	if !a.checkSession(ctx) {
		return delivery.ErrStale
	}
	if err := a.Backend.ReportStatus(ctx, a.itmoState(), a.version); err != nil {
		a.Log.Warn("status report failed", "err", err)
	} else {
		a.updateWatch(ctx, false)
	}
	defer func() {
		if a.watching != nil {
			a.stopWatch(true)
			a.saveState()
		}
	}()
	var backoff time.Duration
	for ctx.Err() == nil {
		if err := a.checkPairing(); err != nil {
			return err
		}
		if err := a.reconcileDelivery(ctx, &nextDelivery); err != nil || ctx.Err() != nil {
			return err
		}
		if !a.checkSession(ctx) {
			return delivery.ErrStale
		}
		if a.watching != nil {
			a.updateWatch(ctx, false)
		}
		page, err := a.Backend.Events(ctx, a.st.Cursor, pollWait, a.itmoState())
		if ctx.Err() != nil {
			break
		}
		// A second process can unpair and pair again while this poll waits.
		// Neither its events nor its 401 may touch the replacement's files.
		if changed := a.checkPairing(); changed != nil {
			return changed
		}
		if err != nil {
			if pause, stop := a.pollFailed(ctx, err, &backoff); stop != nil {
				return stop
			} else if a.Sleep(ctx, pause) != nil {
				break
			}
			continue
		}
		backoff = 0
		a.st.LastPollAt, a.st.LastError = a.Now(), ""
		if page.Gap {
			a.Log.Warn("event gap: older events were dropped; sport entries are rechecked per event")
		}
		if len(page.Events) != 0 && !a.loadSession() {
			return delivery.ErrStale
		}
		for _, ev := range page.Events {
			if ctx.Err() != nil {
				return nil
			}
			// An older Backend may have queued a friendship notification. Its
			// event id contains an ISU. Consume the cursor, never store the id or payload.
			if ev.Type != "FRIENDSHIP_EVENT_PAYLOAD" && !a.st.HasSeen(ev.ID) {
				a.st.AddEvent(state.EventRecord{At: a.Now(), Seq: ev.Seq, Type: ev.Type})
				if err := a.handle(ctx, ev); err != nil {
					a.Log.Warn("event handling failed", "type", ev.Type, "seq", ev.Seq, "err", err)
				}
				a.st.MarkSeen(ev.ID)
			}
			a.st.Cursor = ev.Seq
			a.saveState()
		}
		a.st.Cursor = page.NextCursor
		a.updateWatch(ctx, !page.HasMore)
		a.saveState()
		if !page.HasMore && a.Sleep(ctx, time.Second) != nil {
			break
		}
	}
	return nil
}

// waitToken returns the token, waiting for `pair` to write one: under Docker or launchd an exit would only restart the
// agent into the same state over and over. "" when ctx ends first.
func (a *Agent) waitToken(ctx context.Context) (string, error) {
	for logged := false; ; logged = true {
		token, err := a.Files.Token()
		if err == nil {
			return token, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("токен агента не читается: %w", err)
		}
		if !logged {
			a.Log.Warn("no agent token; waiting for pair to write one", "path", a.Files.TokenPath)
		}
		if a.Sleep(ctx, tokenWait) != nil {
			return "", nil
		}
	}
}

// itmoState is the events and status parameter: "ok" while the session refreshes, "closed" after ITMO ended it,
// "none" without one.
func (a *Agent) itmoState() string {
	switch {
	case a.sessionOK:
		return "ok"
	case a.st.SessionClosedMtime != 0:
		return "closed"
	}
	return "none"
}

// pollFailed decides the pause after a failed poll, or stops the agent on 401.
func (a *Agent) pollFailed(ctx context.Context, err error, backoff *time.Duration) (time.Duration, error) {
	if code := backend.StatusOf(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
		a.stopWatch(false)
	}
	a.st.LastError = err.Error()
	a.saveState()
	switch status := backend.StatusOf(err); {
	case status == http.StatusUnauthorized:
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unpairTimeout)
		defer cancel()
		if a.retained != nil {
			u, err := a.endRetained(lctx, a.Backend.Token, true)
			if err != nil {
				return 0, err
			}
			if errors.Is(u.ItmoErr, delivery.ErrUnverified) {
				return 0, revokedWithFiles{errors.New(u.Message())}
			}
			return 0, ErrTokenRevoked
		}
		if lerr := a.endSession(lctx); lerr != nil {
			a.Log.Warn("ending the ITMO session failed; the phone ends it", "err", lerr)
		}
		if changed := a.checkPairing(); changed != nil {
			return 0, changed
		}
		if werr := a.Files.Wipe(); werr != nil {
			a.Log.Error("wiping token and session failed", "err", werr)
		}
		a.Log.Error("connection revoked; ITMO session ended, token and session deleted")
		return 0, ErrTokenRevoked
	case status == http.StatusTooManyRequests:
		a.Log.Warn("rate limited by backend")
		return rateLimitPause, nil
	case status == http.StatusForbidden && backend.CodeOf(err) == "permission_denied":
		a.Log.Warn("agents are turned off on the server; retrying hourly")
		return accessOffPause, nil
	default:
		*backoff = NextBackoff(*backoff)
		pause := a.jitter(*backoff)
		a.Log.Warn("poll failed", "err", err, "retryIn", pause.String())
		return pause, nil
	}
}

// Forget only the in-memory login. The file may already belong to a newer QR.
func (a *Agent) discardSession() {
	a.stopWatch(false)
	a.ITMO.SetSession(nil)
	a.sessionOK, a.loadedMtime = false, 0
}

func (a *Agent) checkPairing() error {
	token, err := a.Files.Token()
	if err == nil && token == a.Backend.Token {
		return nil
	}
	a.discardSession()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("токен агента не читается: %w", err)
	}
	return errors.New("подключение изменилось, перезапустите агент")
}

// Jitter spreads a pause over [d/2, d], so many agents do not reconnect in step after an outage.
func Jitter(d time.Duration) time.Duration {
	return d/2 + rand.N(d/2+1)
}

// NextBackoff doubles from 1 s up to 5 min.
func NextBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Second
	}
	return min(2*d, maxBackoff)
}

func sessionClosed(st state.State, s state.Session, mtime int64) bool {
	return st.SessionClosedMtime != 0 && mtime == st.SessionClosedMtime &&
		(st.SessionClosedBinding == "" || st.SessionClosedBinding == watchBinding(&s))
}

func (a *Agent) sameSession(s state.Session, mtime int64) bool {
	active := a.ITMO.Session()
	return active != nil && mtime == a.loadedMtime && active.Isu == s.Isu && active.Sid == s.Sid && active.RefreshToken == s.RefreshToken
}

// Read the identity and timestamp from the same descriptor. A new login can
// have exactly the old mtime, especially on a network volume.
func (a *Agent) loadSession() bool {
	s, mtime, exists, err := a.Files.Session()
	switch {
	case err != nil:
		a.Log.Warn("ITMO session file unreadable", "err", err)
		a.discardSession()
	case !exists:
		if a.sessionOK || a.loadedMtime != 0 {
			a.Log.Info("no ITMO session file")
		}
		a.discardSession()
	case sessionClosed(a.st, s, mtime):
		a.discardSession()
	case !a.sameSession(s, mtime):
		if a.watching != nil && a.watching.binding != watchBinding(&s) {
			a.stopWatch(false)
		}
		a.loadedMtime = mtime
		if a.st.SessionClosedMtime != 0 {
			a.st.SessionClosedMtime, a.st.SessionClosedBinding = 0, ""
			a.saveState()
			a.Log.Info("new ITMO session file, resuming")
		}
		a.ITMO.SetSession(&s)
		a.sessionOK = true
	}
	// A normal agent without a login can still poll with "none". A retained
	// agent must not publish that guess if the file changed during recovery.
	return a.retained == nil || err == nil && exists
}

func (a *Agent) checkSession(ctx context.Context) bool {
	if !a.loadSession() {
		return false
	}
	if s := a.ITMO.Session(); a.sessionOK && s != nil && a.Now().Sub(s.RefreshedAt) >= keepAlive {
		if err := a.ITMO.Refresh(ctx); errors.Is(err, itmo.ErrSessionClosed) {
			a.closeSession(ctx)
		} else if err != nil {
			a.Log.Warn("ITMO keep-alive refresh failed", "err", err)
		}
	}
	return a.retained == nil || a.sessionOK || a.st.SessionClosedMtime != 0
}

// closeSession: stop MyITMO calls and poll with itmo=closed until a new session file appears.
func (a *Agent) closeSession(_ context.Context) {
	if !a.sessionOK {
		return
	}
	s, mtime, exists, err := a.Files.Session()
	if err != nil || !exists || !a.sameSession(s, mtime) {
		a.discardSession()
		return
	}
	a.stopWatch(false)
	a.st.SessionClosedMtime = max(mtime, 1)
	a.st.SessionClosedBinding = watchBinding(&s)
	a.saveState()
	a.sessionOK = false
	a.ITMO.SetSession(nil)
	a.Log.Warn("ITMO session closed; waiting for a new session (renew)")
}

func (a *Agent) handleEvent(ctx context.Context, ev backend.Event) error {
	log := a.Log.With("type", ev.Type, "seq", ev.Seq)
	switch ev.Type {
	case "SPORT_FREE_SIGN_LESSONS_PAYLOAD", "SPORT_AUTO_SIGN_LESSONS_PAYLOAD":
	default:
		log.Info("event type ignored")
		return nil
	}
	if !a.Features["sport"] {
		return nil
	}
	if !a.sessionOK {
		log.Info("sport event skipped: no working ITMO session")
		return nil
	}
	err := a.Sport.Handle(ctx, ev)
	if errors.Is(err, itmo.ErrSessionClosed) {
		a.closeSession(ctx)
		return nil
	}
	return err
}

func (a *Agent) saveState() {
	if a.watching != nil {
		a.st.Watch = a.watching.snapshot()
	}
	if err := a.Files.SaveState(a.st); err != nil {
		a.Log.Error("saving state.json failed", "err", err)
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Health is nil when the last poll succeeded within 2 minutes and the ITMO session is not closed.
func Health(files state.Files, now time.Time) error {
	st, err := files.State()
	if err != nil {
		return err
	}
	if now.Sub(st.LastPollAt) > healthyPoll {
		return errors.New("no successful poll in the last 2 minutes")
	}
	if st.SessionClosedMtime != 0 || files.Retained != nil {
		s, m, ok, err := files.Session()
		if err != nil {
			return err
		}
		if files.Retained != nil && (!ok || st.LastError != "") {
			return errors.New("retained login unavailable")
		}
		if ok && sessionClosed(st, s, m) {
			return errors.New("ITMO session closed")
		}
	}
	return nil
}
