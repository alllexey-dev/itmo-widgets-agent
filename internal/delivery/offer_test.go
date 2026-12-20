package delivery_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

func sender(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func issue(t *testing.T, phone *ecdsa.PrivateKey, pub hpke.PublicKey, s delivery.Stage, change func(map[string]any)) string {
	t.Helper()
	p := s.Base
	item := map[string]any{"grant": s.Grant, "value": "synthetic-only", "expiresAt": now().Add(24 * time.Hour)}
	body := map[string]any{
		"v": 1, "clientId": backend.AgentClientID, "connectionId": p.ConnectionID, "pairingId": p.PairingID,
		"deliveryId": s.DeliveryID, "version": s.Version, "approvedAt": p.ApprovedAt, "isu": p.ISU, "issuedAt": now(),
		"itmo": map[string]any{"sid": s.Session.Sid, "expiresAt": s.Session.ExpiresAt, "items": []any{item}},
	}
	if change != nil {
		change(body)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	info := []byte("itmo-widgets agent delivery v1\x00" + p.ConnectionID + "\x00" + p.PairingID)
	signed := append(append([]byte(nil), info...), 0)
	digest := sha256.Sum256(append(signed, payload...))
	signature, err := ecdsa.SignASN1(rand.Reader, phone, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	plain, err := json.Marshal(map[string]string{"signature": encode(signature), "payload": encode(payload)})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := hpke.Seal(pub, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info, plain)
	if err != nil {
		t.Fatal(err)
	}
	return encode(sealed)
}

type deliveryClaim struct {
	key    hpke.PrivateKey
	sender []byte
}

func (c deliveryClaim) SenderPublicKey() []byte { return c.sender }
func (c deliveryClaim) RecipientKey(string, int64, backend.SessionRef) (hpke.PrivateKey, error) {
	return c.key, nil
}

type rotatingOffers struct {
	delivery.SignedOffers
	rotations int
}

func (r *rotatingOffers) Prepare(context.Context) (delivery.RefreshFunc, error) {
	return func(_ context.Context, s state.Session) (state.Session, error) {
		r.rotations++
		s.RefreshToken = "rotated"
		s.RefreshExpiresAt = now().Add(time.Hour)
		s.AccessToken = "access"
		s.RefreshedAt = now()
		s.AccessExpiresAt = now().Add(time.Minute)
		return s, nil
	}, nil
}

func TestSignedOfferRetriesAckAfterTheOriginalRefreshExpires(t *testing.T) {
	client, relay, v := verifiedOffer(t)
	p := v.proof.Base
	phone := sender(t)
	verificationKey, err := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	key, err := hpke.DHKEM(ecdh.X25519()).GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	relay.slot.Offer.SealedBlob = issue(t, phone, key.PublicKey(), v.proof, func(m map[string]any) {
		m["itmo"].(map[string]any)["items"].([]any)[0].(map[string]any)["expiresAt"] = now().Add(time.Second)
	})
	at := now()
	clock := func() time.Time { return at }
	reader := &rotatingOffers{SignedOffers: delivery.SignedOffers{Now: clock}}
	files := agentFiles(t)
	owner, err := delivery.CreateLocalOwner(files, p, login(p, p.Active, "old"), deliveryClaim{key, verificationKey}, reader, clock)
	if err != nil {
		t.Fatal(err)
	}
	relay.lose = "before"
	if err := delivery.Step(t.Context(), client, owner, clock); err == nil || !slices.Equal(relay.decisions, []string{"ACK"}) {
		t.Fatal("first ACK was not lost")
	}
	at = at.Add(time.Minute)
	relay.lose = ""
	owner, err = delivery.OpenLocalOwner(files, reader, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := delivery.Step(t.Context(), client, owner, clock); err != nil {
		t.Fatal(err)
	}
	current, pending, err := owner.State(t.Context())
	if err != nil || pending != nil || current.Active != v.proof.Session || reader.rotations != 1 || !slices.Equal(relay.decisions, []string{"ACK", "ACK"}) {
		t.Fatal("expiry of the original offer lost a verified successor")
	}
}

func TestSealedOfferRequiresTheEnrolledPhoneAndExactApproval(t *testing.T) {
	_, _, o := setup(t)
	want := o.authenticated
	phone := sender(t)
	receiver, err := hpke.DHKEM(ecdh.X25519()).GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	verify := delivery.SignedOffers{Now: now}
	blob := issue(t, phone, receiver.PublicKey(), want, nil)
	stage, login, err := verify.Open(t.Context(), o.pair, receiver, &phone.PublicKey, blob)
	if err != nil || stage != want || login.Isu != o.pair.ISU || login.Sid != want.Session.Sid || login.RefreshToken != "synthetic-only" {
		t.Fatal("verified offer did not preserve the stage")
	}
	if _, _, err := verify.Open(t.Context(), o.pair, receiver, &sender(t).PublicKey, blob); !errors.Is(err, delivery.ErrUnusable) {
		t.Fatal("offer from a different phone")
	}
	for _, tt := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"account", func(m map[string]any) { m["isu"] = 100002 }},
		{"client", func(m map[string]any) { m["clientId"] = "other" }},
		{"connection", func(m map[string]any) { m["connectionId"] = o.pair.PairingID }},
		{"pairing", func(m map[string]any) { m["pairingId"] = o.pair.ConnectionID }},
		{"approval", func(m map[string]any) { m["approvedAt"] = approved.Add(time.Microsecond) }},
		{"before approval", func(m map[string]any) { m["issuedAt"] = approved.Add(-time.Millisecond) }},
		{"not issued", func(m map[string]any) { m["issuedAt"] = now().Add(time.Hour) }},
		{"earlier version", func(m map[string]any) { m["version"] = o.pair.Version }},
		{"old login", func(m map[string]any) { m["itmo"].(map[string]any)["sid"] = o.pair.Active.Sid }},
		{"other grant", func(m map[string]any) {
			m["itmo"].(map[string]any)["items"].([]any)[0].(map[string]any)["grant"] = "other"
		}},
		{"extra item", func(m map[string]any) {
			itmo := m["itmo"].(map[string]any)
			items := itmo["items"].([]any)
			itmo["items"] = append(items, items[0])
		}},
		{"unexpected field", func(m map[string]any) { m["extra"] = true }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			packet := issue(t, phone, receiver.PublicKey(), want, tt.change)
			s, session, err := verify.Open(t.Context(), o.pair, receiver, &phone.PublicKey, packet)
			if !errors.Is(err, delivery.ErrUnusable) || s != (delivery.Stage{}) || session != (state.Session{}) {
				t.Fatal("unusable delivery returned a session")
			}
		})
	}
	verify.Now = func() time.Time { return now().Add(7 * 24 * time.Hour) }
	if _, _, err := verify.Open(t.Context(), o.pair, receiver, &phone.PublicKey, blob); !errors.Is(err, delivery.ErrUnusable) {
		t.Fatal("expired delivery")
	}
}
