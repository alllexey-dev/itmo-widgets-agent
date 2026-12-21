// Package delivery implements one reconciliation step for a retained v2
// pairing. It has no poller or sign-in.
// Reconcile before publishing the old session status after a restart. Neither
// an old receipt nor /client/me alone proves which pairing is still current.
package delivery

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
)

// Pair is trusted local metadata. A normal v2 QR login is NOT a retained
// pairing. Version is the last locally activated delivery, initially zero.
type Pair struct {
	RetainedV2              bool
	ISU                     int64
	ConnectionID, PairingID string
	ApprovedAt              time.Time
	Active                  backend.SessionRef
	Version                 int64
}

// Stage binds a verified new login to the exact old approval. Times are UTC.
// This pilot only understands the single refresh grant, never SSO.
type Stage struct {
	Base       Pair
	DeliveryID string
	Version    int64
	Session    backend.SessionRef
	Grant      string
}

// Owner serializes these operations with renewal, closure and local logout.
// State returns only trusted, durably retained metadata. VerifyAndStage must
// authenticate the sender and all bindings, verify account and sid after
// refresh, then durably stage the candidate without replacing the active login.
// On a retry recheck authenticity but never repeat a completed refresh.
// ErrUnusable is a definitive refusal; other failures keep the offer pending.
// Activate and Discard compare-and-swap only the exact stage. Activate must
// also check local credential validity, update the approval and retire the
// stage atomically. Discard never logs out a session.
type Owner interface {
	State(context.Context) (Pair, *Stage, error)
	VerifyAndStage(context.Context, Stage, string) error
	Activate(context.Context, Stage, time.Time) error
	Discard(context.Context, Stage) error
}

var (
	ErrUnusable = errors.New("unusable delivery")
	ErrStale    = errors.New("delivery no longer matches local pairing")
	errLocal    = errors.New("session owner not ready")
	sessionID   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
)

func (p Pair) valid() bool {
	return p.RetainedV2 && p.ISU > 0 && p.Version >= 0 && !p.ApprovedAt.IsZero() &&
		backend.ValidDeliveryID(p.ConnectionID) && backend.ValidDeliveryID(p.PairingID)
}

func (p Pair) matches(me backend.ClientMe) bool {
	c := me.Connection
	return me.Isu == p.ISU && c.ID == p.ConnectionID && c.Client == "agent" && c.ClientID == backend.AgentClientID &&
		c.RevokedAt == nil && !c.ApprovedAt.IsZero() && (c.ItmoStatus == "ok" || c.ItmoStatus == "none" || c.ItmoStatus == "closed")
}

func refreshOnly(grants []string) bool {
	return len(grants) == 1 && grants[0] == backend.RefreshGrantID
}

func (p Pair) current(me backend.ClientMe) bool {
	c := me.Connection
	if !p.matches(me) || !p.ApprovedAt.Equal(c.ApprovedAt) {
		return false
	}
	if c.Itmo == nil {
		return p.Active == (backend.SessionRef{}) && c.ItmoStatus == "closed" && len(c.ItmoGrants) == 0
	}
	return refreshOnly(c.ItmoGrants) && *c.Itmo == p.Active && sessionID.MatchString(p.Active.Sid)
}

// Keep the directory locked across requests, not just individual writes:
// after the final state check, logout must not erase a login being ACKed.
func withWriter(owner Owner, run func(Owner) error) error {
	if f, ok := owner.(interface {
		withWriter(bool, func(Owner) error) error
	}); ok {
		return f.withWriter(false, run)
	}
	return run(owner)
}

// Register must only be invoked immediately after retaining a fresh QR claim.
func Register(ctx context.Context, c *backend.Client, owner Owner, now func() time.Time) error {
	return withWriter(owner, func(w Owner) error { return register(ctx, c, w, now) })
}

func register(ctx context.Context, c *backend.Client, owner Owner, now func() time.Time) error {
	p, staged, err := owner.State(ctx)
	if err != nil {
		return errLocal
	}
	if !p.valid() || staged != nil || p.Version != 0 || !p.Active.ExpiresAt.After(now()) {
		return ErrStale
	}
	me, err := c.DeliveryMe(ctx)
	if err != nil {
		return err
	}
	if !p.current(me) || me.Connection.ItmoStatus == "closed" {
		return ErrStale
	}
	return c.RegisterDelivery(ctx, p.PairingID)
}

// Step is safe to repeat after an uncertain ACK. No response alone, including
// a successful ACK, authorises using a staged login.
func Step(ctx context.Context, c *backend.Client, owner Owner, now func() time.Time) error {
	return withWriter(owner, func(w Owner) error { return step(ctx, c, w, now, nil) })
}

func step(ctx context.Context, c *backend.Client, owner Owner, now func() time.Time, beforeSwitch func()) error {
	p, staged, err := owner.State(ctx)
	if err != nil {
		return errLocal
	}
	if !p.valid() || (staged != nil && staged.Base != p) {
		return ErrStale
	}
	d, err := c.FetchDelivery(ctx)
	if err != nil {
		return err
	}
	if d.Receipt.Phase != "PENDING" {
		if staged == nil {
			return nil
		}
		if d.Receipt.Phase == "ACKED" && beforeSwitch != nil {
			beforeSwitch()
		}
		return finish(ctx, c, owner, *staged, d.Receipt, now)
	}
	o, r := d.Offer, d.Receipt
	if o.PairingID != p.PairingID || o.ExpectedApprovedAt != p.ApprovedAt || r.Version <= p.Version {
		return ErrStale
	}
	me, err := c.DeliveryMe(ctx)
	if err != nil {
		return err
	}
	if !p.current(me) {
		return ErrStale
	}
	expected := Stage{Base: p, DeliveryID: r.DeliveryID, Version: r.Version, Session: o.Itmo, Grant: backend.RefreshGrantID}
	if staged != nil && *staged != expected {
		// The slot only retains its latest receipt. A newer offer on this exact
		// pairing and unchanged live approval supersedes an unacknowledged
		// candidate even if we were offline for the cancellation and cleanup.
		if staged.Version >= expected.Version || staged.DeliveryID == expected.DeliveryID {
			return ErrStale
		}
		if err := owner.Discard(ctx, *staged); err != nil {
			return errLocal
		}
	}
	if !refreshOnly(o.ItmoGrants) || !expected.usable(now()) {
		return c.DecideDelivery(ctx, r, "REJECT")
	}
	if err := owner.VerifyAndStage(ctx, expected, o.SealedBlob); err != nil {
		if errors.Is(err, ErrUnusable) {
			return c.DecideDelivery(ctx, r, "REJECT")
		}
		return errLocal
	}
	// A verifier returning success is not enough: read back the independent,
	// durable binding before the server may replace anything.
	current, proof, err := owner.State(ctx)
	if err != nil {
		return errLocal
	}
	if current != p || proof == nil || *proof != expected {
		return ErrStale
	}
	me, err = c.DeliveryMe(ctx)
	if err != nil {
		return err
	}
	if !p.current(me) || !expected.usable(now()) {
		return ErrStale
	}
	if beforeSwitch != nil {
		beforeSwitch()
	}
	if err := c.DecideDelivery(ctx, r, "ACK"); err != nil {
		return err
	}
	confirmed, err := c.FetchDelivery(ctx)
	if err != nil {
		return err
	}
	return finish(ctx, c, owner, expected, confirmed.Receipt, now)
}

func (s Stage) valid() bool {
	expiry := s.Session.ExpiresAt
	return backend.ValidDeliveryID(s.DeliveryID) && s.Version > s.Base.Version && s.Grant == backend.RefreshGrantID &&
		sessionID.MatchString(s.Session.Sid) && s.Session.Sid != s.Base.Active.Sid &&
		expiry.Location() == time.UTC && !expiry.IsZero() && expiry.Nanosecond()%1000 == 0
}

func (s Stage) usable(now time.Time) bool {
	return s.valid() && s.Session.ExpiresAt.After(now) && !s.Session.ExpiresAt.After(now.Add(91*24*time.Hour))
}

func finish(ctx context.Context, c *backend.Client, owner Owner, stage Stage, receipt backend.DeliveryReceipt, now func() time.Time) error {
	if receipt.Version != stage.Version || receipt.DeliveryID != stage.DeliveryID {
		return ErrStale
	}
	me, err := c.DeliveryMe(ctx)
	if err != nil {
		return err
	}
	if !stage.Base.matches(me) {
		return ErrStale
	}
	if receipt.Phase == "CANCELLED" {
		if err := owner.Discard(ctx, stage); err != nil {
			return errLocal
		}
		return nil
	}
	conn := me.Connection
	if receipt.Phase != "ACKED" || !stage.usable(now()) || !conn.ApprovedAt.After(stage.Base.ApprovedAt) ||
		conn.ItmoStatus != "ok" || conn.Itmo == nil || *conn.Itmo != stage.Session || !refreshOnly(conn.ItmoGrants) {
		return ErrStale
	}
	if err := owner.Activate(ctx, stage, conn.ApprovedAt); err != nil {
		return errLocal
	}
	return nil
}
