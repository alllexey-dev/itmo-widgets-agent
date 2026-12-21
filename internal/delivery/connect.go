package delivery

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

// Connect accepts only the verified recipient of a new, explicit dev QR.
// Return the verified login even on an installation failure so the caller
// can end it. An unverified credential must never reach logout.
func (r *Runtime) Connect(ctx context.Context, c *backend.Client, connectionID, pairingID string,
	offered state.Session, recipient VerifiedRecipient) (state.Session, error) {
	if c.BaseURL != config.DevBackendURL || r.verifier == nil || r.now == nil ||
		r.files.TokenPath != filepath.Join(r.files.Dir, "agent-token") || r.files.Dir == "" {
		return state.Session{}, ErrStale
	}
	for _, name := range []string{r.files.TokenPath, r.files.SessionPath()} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			return state.Session{}, ErrStale
		}
	}
	me, err := c.DeliveryMe(ctx)
	if err != nil {
		return state.Session{}, err
	}
	p := Pair{RetainedV2: true, ConnectionID: connectionID, PairingID: pairingID, ApprovedAt: me.Connection.ApprovedAt,
		ISU: offered.Isu, Active: backend.SessionRef{Sid: offered.Sid, ExpiresAt: offered.ExpiresAt}}
	if !refreshOnly(me.Connection.ItmoGrants) {
		return state.Session{}, ErrGrants
	}
	if !p.valid() || !p.current(me) || me.Connection.ItmoStatus == "closed" {
		return state.Session{}, ErrStale
	}
	rec, err := initialRecord(p, offered, recipient, r.now())
	if err != nil {
		return state.Session{}, err
	}
	defer clear(rec.Receiver)
	// Match both signed issuer replies before retaining the QR or advertising
	// support to the phone. This refresh never writes a plain session file.
	refresh, err := r.verifier.Prepare(ctx)
	if err != nil || refresh == nil {
		return state.Session{}, errLocal
	}
	fresh, err := refresh(ctx, offered)
	if err != nil {
		return state.Session{}, verificationError(err)
	}
	now := r.now()
	if !refreshed(fresh, Stage{Base: p, Session: p.Active}) || fresh.SSO != nil ||
		!fresh.ExpiresAt.After(now) || !fresh.RefreshExpiresAt.After(now) || !fresh.AccessExpiresAt.After(now) {
		return state.Session{}, ErrUnusable
	}
	rec.Active = fresh
	_, err = localOwner(r.files, r.verifier, r.now, &rec, func(o *FileOwner) error {
		// Only the same retained pairing can be registered twice. A lost
		// response must not trigger a new QR, a second refresh or a fallback.
		err := register(ctx, c, fileWriter{o}, r.now)
		status := backend.StatusOf(err)
		if err != nil && ctx.Err() == nil && !errors.Is(err, ErrStale) && !errors.Is(err, errLocal) &&
			(status == 0 || status >= 500) {
			err = register(ctx, c, fileWriter{o}, r.now)
		}
		if err != nil {
			return err
		}
		// A waiting run sees the connection only after a successful register.
		return o.files.publishToken(c.Token)
	})
	return fresh, err
}
