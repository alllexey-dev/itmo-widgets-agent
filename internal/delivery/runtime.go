package delivery

import (
	"context"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

// Runtime adapts the retained login to one agent loop. It is not a cache:
// every operation opens the committed record again. The loop is the only
// writer except for an explicit, serialized pair or unpair in another process.
type Runtime struct {
	files    state.Files
	verifier Verifier
	now      func() time.Time
}

// ErrUnsettled means a durable candidate is waiting for receipt recovery.
var ErrUnsettled = errors.New("retained login awaiting confirmation")

// ErrUnverified means we have no trusted ITMO credential to log out.
// The separate connection token can still be revoked and removed.
var ErrUnverified = errors.New("cannot verify the retained login")

// ErrGrants is terminal for this refresh-only pilot. Do not silently drop
// a grant the owner selected or continue without one the agent needs.
var ErrGrants = errors.New("для пилота нужен только доступ к My ITMO без SSO, проверьте права на телефоне")

func NewRuntime(files state.Files, verifier Verifier, now func() time.Time) *Runtime {
	return &Runtime{files: files, verifier: verifier, now: now}
}

func (r *Runtime) Token() (string, error) {
	storage := loginFiles(r.files)
	if storage == nil {
		return "", errLocal
	}
	return storage.token()
}

func (r *Runtime) matchesToken(token string) bool {
	current, err := r.Token()
	return token != "" && err == nil && current == token
}

// read authenticates the committed login. A missing file (e.g. the phone
// already ended the login) is distinct from an existing file without a key.
func (r *Runtime) read(storage loginStorage) (loginRecord, bool, error) {
	if storage == nil {
		return loginRecord{}, false, errLocal
	}
	key, err := storage.localKey(false)
	if err != nil {
		if errors.Is(err, ErrQRRequired) {
			if _, statErr := os.Lstat(r.files.SessionPath()); errors.Is(statErr, os.ErrNotExist) {
				return loginRecord{}, false, nil
			}
		}
		return loginRecord{}, false, err
	}
	defer clear(key)
	o, err := newFileOwner(storage, key, r.verifier, r.now)
	if err != nil {
		return loginRecord{}, false, err
	}
	rec, err := o.load()
	clear(rec.Receiver)
	return rec, err == nil, err
}

// Session is also used by status and the TUI. A read-only snapshot of the
// atomically replaced file must not contend with an acknowledgement for
// the directory lock. Never expose a staged login or guess after a lost ACK.
func (r *Runtime) Session() (state.Session, int64, bool, error) {
	rec, ok, err := r.read(loginFiles(r.files))
	if err != nil || !ok {
		return state.Session{}, 0, false, err
	}
	if rec.Ready != nil {
		return state.Session{}, 0, false, ErrUnsettled
	}
	if rec.Active.RefreshedAt.IsZero() {
		return state.Session{}, 0, false, errLocal
	}
	// Writing an attempt, rejection or cancellation changes the file's mtime
	// but must not reopen an active login previously marked closed.
	return rec.Active, rec.Active.RefreshedAt.UnixNano(), true, nil
}

// Rotate a normal keep-alive or on-demand refresh. Apply only to the same
// token set, not just the same ISU/sid. Preserve all pairing and recovery data.
func (r *Runtime) Rotate(token string, previous, next state.Session) (int64, error) {
	o, err := OpenLocalOwner(r.files, r.verifier, r.now)
	if err != nil {
		return 0, err
	}
	err = o.withWriter(false, func(Owner) error {
		rec, err := o.load()
		if err != nil {
			return err
		}
		defer clear(rec.Receiver)
		if !r.matchesToken(token) || rec.Ready != nil || rec.Active.RefreshToken != previous.RefreshToken ||
			rec.Active.AccessToken != previous.AccessToken || !rec.Active.RefreshedAt.Equal(previous.RefreshedAt) ||
			!matches(previous, rec.Pair.ISU, rec.Pair.Active) || !matches(next, rec.Pair.ISU, rec.Pair.Active) ||
			next.SSO != nil || next.RefreshedAt.IsZero() || !next.RefreshExpiresAt.After(next.RefreshedAt) ||
			next.AccessToken == "" || !next.AccessExpiresAt.After(next.RefreshedAt) {
			return ErrStale
		}
		rec.Active = next
		return o.save(rec, false)
	})
	if err != nil {
		return 0, err
	}
	return next.RefreshedAt.UnixNano(), nil
}

// Reconcile before publishing status, refreshing the active credentials or
// starting observers. Even an idle slot needs a live account and approval
// check: the phone can revoke access without creating another offer.
func (r *Runtime) Reconcile(ctx context.Context, c *backend.Client, beforeSwitch func()) error {
	if c.BaseURL != config.DevBackendURL {
		return ErrStale
	}
	o, err := OpenLocalOwner(r.files, r.verifier, r.now)
	if err != nil {
		return r.checkRevocation(ctx, c, err)
	}
	return o.withWriter(false, func(w Owner) error {
		if !r.matchesToken(c.Token) {
			return ErrStale
		}
		stepErr := step(ctx, c, w, r.now, beforeSwitch)
		if stepErr != nil && !errors.Is(stepErr, errLocal) && !errors.Is(stepErr, ErrStale) {
			return stepErr
		}
		rec, err := o.load()
		clear(rec.Receiver)
		if err != nil {
			return errLocal
		}
		me, err := c.DeliveryMe(ctx)
		if err != nil {
			return err
		}
		if !r.matchesToken(c.Token) || !rec.Pair.matches(me) {
			return ErrStale
		}
		// /closed can race even an already committed ACK. Require the exact
		// live owner and connection and an explicit empty grant list. Forget
		// both credentials and the pairing keys, not the Widgets connection.
		conn := me.Connection
		if conn.ItmoStatus == "closed" && conn.Itmo == nil && conn.ItmoGrants != nil && len(conn.ItmoGrants) == 0 &&
			!conn.ApprovedAt.Before(rec.Pair.ApprovedAt) {
			if beforeSwitch != nil {
				beforeSwitch()
			}
			if err := o.files.wipe(); err != nil {
				return err
			}
			return ErrQRRequired
		}
		if conn.Itmo != nil && !refreshOnly(conn.ItmoGrants) {
			return ErrGrants
		}
		if errors.Is(stepErr, ErrStale) || !rec.Pair.current(me) || conn.ItmoStatus == "closed" {
			return ErrStale
		}
		if rec.Ready != nil {
			return errLocal
		}
		// After an interrupted rotation without a durable candidate there
		// was no ACK. Keep the old login while waiting for cancellation.
		if stepErr != nil && rec.Attempt == nil {
			return stepErr
		}
		return nil
	})
}

// A damaged login is not a revocation. Check only a confirmed private
// token, never the broken login, and never retry it against the issuer.
func (r *Runtime) checkRevocation(ctx context.Context, c *backend.Client, openErr error) error {
	storage := loginFiles(r.files)
	if storage == nil {
		return openErr
	}
	dir, err := storage.lock(false)
	if err != nil {
		return openErr
	}
	defer dir.Close()
	if _, _, err := r.read(storage); err == nil {
		return openErr
	}
	if token, err := storage.token(); err != nil || token != c.Token {
		return ErrStale
	}
	if _, err := c.DeliveryMe(ctx); backend.StatusOf(err) == http.StatusUnauthorized {
		return err
	}
	return errors.Join(ErrUnverified, ErrQRRequired)
}

// Logout excludes an ACK throughout logout, revocation and cleanup. The
// phone owns the unused login, whether or not a decision was received.
func (r *Runtime) Logout(token string, end func(state.Session)) error {
	storage := loginFiles(r.files)
	if storage == nil {
		return errLocal
	}
	dir, err := storage.lock(false)
	if err != nil {
		return err
	}
	defer dir.Close()
	if current, err := storage.token(); err != nil || current != token {
		return ErrStale
	}
	rec, ok, readErr := r.read(storage)
	if !ok {
		// Revocation still uses the original connection token. Never trust a
		// refresh token or erase a login that could not be authenticated.
		rec.Active = state.Session{}
	}
	end(rec.Active)
	if current, err := storage.token(); err != nil || current != token {
		return ErrStale
	}
	if ok {
		if err := storage.wipe(); err != nil {
			return err
		}
	}
	if err := storage.removeToken(); err != nil {
		return err
	}
	if err := r.files.ResetLoginState(); err != nil {
		return err
	}
	if readErr != nil {
		return ErrUnverified
	}
	return nil
}
