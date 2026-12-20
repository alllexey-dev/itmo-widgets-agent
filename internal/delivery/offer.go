package delivery

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

// SignedOffers handles only the initial QR's refresh-only grant. It never
// accepts a sender key from an offer, a key directory or an agent status.
type SignedOffers struct {
	Issuer *itmo.Client
	Now    func() time.Time
}

var _ Verifier = SignedOffers{}

func parseSender(spki []byte) *ecdsa.PublicKey {
	if len(spki) == 0 || len(spki) > 192 {
		return nil
	}
	key, err := x509.ParsePKIXPublicKey(spki)
	pub, ok := key.(*ecdsa.PublicKey)
	if err != nil || !ok || pub.Curve != elliptic.P256() {
		return nil
	}
	return pub
}

type signedOffer struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

type offerContent struct {
	V            int       `json:"v"`
	ClientID     string    `json:"clientId"`
	ConnectionID string    `json:"connectionId"`
	PairingID    string    `json:"pairingId"`
	DeliveryID   string    `json:"deliveryId"`
	Version      int64     `json:"version"`
	ApprovedAt   time.Time `json:"approvedAt"`
	ISU          int64     `json:"isu"`
	IssuedAt     time.Time `json:"issuedAt"`
	Itmo         struct {
		SID       string    `json:"sid"`
		ExpiresAt time.Time `json:"expiresAt"`
		Items     []struct {
			Grant     string    `json:"grant"`
			Value     string    `json:"value"`
			ExpiresAt time.Time `json:"expiresAt"`
		} `json:"items"`
	} `json:"itmo"`
}

func decodeOffer(data []byte, target any) bool {
	reader := json.NewDecoder(bytes.NewReader(data))
	reader.DisallowUnknownFields()
	return reader.Decode(target) == nil && reader.Decode(new(any)) == io.EOF
}

func offerBytes(encoded string) ([]byte, bool) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	return raw, err == nil && len(raw) > 0 && !strings.ContainsAny(encoded, "\r\n")
}

func (v SignedOffers) Open(ctx context.Context, p Pair, receiver hpke.PrivateKey, sender *ecdsa.PublicKey, blob string) (Stage, state.Session, error) {
	if err := ctx.Err(); err != nil {
		return Stage{}, state.Session{}, err
	}
	if v.Now == nil || !p.valid() || receiver == nil || sender == nil || sender.Curve != elliptic.P256() {
		return Stage{}, state.Session{}, errLocal
	}
	if len(blob) > base64.RawURLEncoding.EncodedLen(16<<10) {
		return Stage{}, state.Session{}, ErrUnusable
	}
	packet, ok := offerBytes(blob)
	if !ok || len(packet) < 48 {
		return Stage{}, state.Session{}, ErrUnusable
	}
	info := []byte("itmo-widgets agent delivery v1\x00" + p.ConnectionID + "\x00" + p.PairingID)
	plain, err := hpke.Open(receiver, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info, packet)
	if err != nil {
		return Stage{}, state.Session{}, ErrUnusable
	}
	defer clear(plain)
	var frame signedOffer
	if !decodeOffer(plain, &frame) {
		return Stage{}, state.Session{}, ErrUnusable
	}
	payload, ok := offerBytes(frame.Payload)
	defer clear(payload)
	signature, valid := offerBytes(frame.Signature)
	if !ok || !valid {
		return Stage{}, state.Session{}, ErrUnusable
	}
	// Verify the original bytes. Do not depend on either platform's JSON serialization order.
	h := sha256.New()
	h.Write(info)
	h.Write([]byte{0})
	h.Write(payload)
	if !ecdsa.VerifyASN1(sender, h.Sum(nil), signature) {
		return Stage{}, state.Session{}, ErrUnusable
	}
	var body offerContent
	if !decodeOffer(payload, &body) {
		return Stage{}, state.Session{}, ErrUnusable
	}
	return body.proposal(p, v.Now())
}

func (b offerContent) proposal(p Pair, now time.Time) (Stage, state.Session, error) {
	if b.V != 1 || b.ClientID != backend.AgentClientID || b.ConnectionID != p.ConnectionID || b.PairingID != p.PairingID ||
		b.ISU != p.ISU || b.ApprovedAt != p.ApprovedAt || b.IssuedAt.Location() != time.UTC ||
		b.IssuedAt.Before(p.ApprovedAt) || b.IssuedAt.After(now.Add(time.Minute)) || !b.IssuedAt.Add(7*24*time.Hour).After(now) ||
		len(b.Itmo.Items) != 1 {
		return Stage{}, state.Session{}, ErrUnusable
	}
	item := b.Itmo.Items[0]
	stage := Stage{Base: p, DeliveryID: b.DeliveryID, Version: b.Version, Grant: item.Grant,
		Session: backend.SessionRef{Sid: b.Itmo.SID, ExpiresAt: b.Itmo.ExpiresAt}}
	// Check the lifetime of the original item at issue. The owner checks
	// the current credential: before the first rotation, or the rotated one on retry.
	if !stage.usable(now) || !stage.Session.ExpiresAt.After(b.IssuedAt) || strings.TrimSpace(item.Value) == "" ||
		item.ExpiresAt.Location() != time.UTC || !item.ExpiresAt.After(b.IssuedAt) {
		return Stage{}, state.Session{}, ErrUnusable
	}
	return stage, state.Session{Isu: b.ISU, Sid: b.Itmo.SID, ExpiresAt: b.Itmo.ExpiresAt,
		RefreshToken: item.Value, RefreshExpiresAt: item.ExpiresAt}, nil
}

// Load the trusted keys before reserving an attempt. A failed key lookup
// is retryable; an interrupted rotation must never be attempted twice.
func (v SignedOffers) Prepare(ctx context.Context) (RefreshFunc, error) {
	probe, err := v.Issuer.PrepareDeliveryRefresh(ctx)
	if err != nil {
		return nil, errLocal
	}
	return func(ctx context.Context, offered state.Session) (state.Session, error) {
		next, err := probe.Refresh(ctx, offered)
		if errors.Is(err, itmo.ErrDeliveryIdentity) || errors.Is(err, itmo.ErrSessionClosed) {
			return state.Session{}, ErrUnusable
		}
		return next, err
	}, nil
}
