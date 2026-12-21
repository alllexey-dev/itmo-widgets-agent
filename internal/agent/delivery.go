package agent

import (
	"context"
	"errors"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

// Keep exit code 3 without claiming that an unverified login was deleted.
type revokedWithFiles struct{ error }

func (revokedWithFiles) Unwrap() error { return ErrTokenRevoked }

// The session owner alone may accept a new login. Never let a status call,
// an event poll, keep-alive or observer publish or use an unresolved login.
// Check only between polls and no more than once a minute when up to date.
func (a *Agent) reconcileDelivery(ctx context.Context, next *time.Time) error {
	if a.retained == nil || a.Now().Before(*next) {
		return nil
	}
	var backoff time.Duration
	for ctx.Err() == nil {
		if a.Backend.BaseURL != config.DevBackendURL || a.offerSSO {
			return delivery.ErrStale
		}
		call, cancel := context.WithTimeout(ctx, 45*time.Second)
		err := a.retained.Reconcile(call, a.Backend, func() { a.stopWatch(true) })
		cancel()
		if changed := a.checkPairing(); changed != nil {
			return changed
		}
		if err == nil {
			*next = a.Now().Add(time.Minute)
			return nil
		}
		a.discardSession()
		if ctx.Err() != nil {
			break
		}
		if errors.Is(err, delivery.ErrQRRequired) || errors.Is(err, delivery.ErrGrants) {
			a.st.LastError = err.Error()
			a.saveState()
			if errors.Is(err, delivery.ErrUnverified) {
				return errors.New("не удалось проверить вход агента: выполните unpair, проверьте доступ на телефоне и подключите агент в новой пустой папке IW_STATE_DIR")
			}
			return err
		}
		if pause, stop := a.pollFailed(ctx, err, &backoff); stop != nil {
			return stop
		} else if err := a.Sleep(ctx, pause); err != nil {
			if ctx.Err() == nil {
				return err
			}
			break
		}
	}
	return nil
}

func (a *Agent) endRetained(ctx context.Context, token string, revoked bool) (Unpaired, error) {
	if a.Backend.BaseURL != config.DevBackendURL {
		return Unpaired{}, delivery.ErrStale
	}
	u := Unpaired{Server: revoked}
	err := a.retained.Logout(token, func(active state.Session) {
		if active.Valid() && active.Sid != "" {
			u.ItmoErr = a.ITMO.Logout(ctx, active.RefreshToken)
		}
		if !revoked {
			u.Server, u.Err = classifyRevoke(a.Backend.WithToken(token).RevokeSelf(ctx))
		}
	})
	if errors.Is(err, delivery.ErrUnverified) {
		u.ItmoErr = delivery.ErrUnverified
		return u, nil
	}
	return u, err
}
