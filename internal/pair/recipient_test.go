package pair_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/pair"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

func verifiedClaim(t *testing.T, kind string) (pair.Recipient, delivery.Pair, []byte, []byte) {
	t.Helper()
	target, err := pair.NewTarget()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&signer.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	args := sealArgs{senderKey: raw.EncodeToString(spki), pk: target.PK, s: target.Secret, infoID: fake.ChallengeID, infoKind: kind,
		bundleID: fake.ChallengeID, bundleKind: kind, isu: 100001, issuedAt: fake.Now,
		version: 2, clientID: backend.AgentClientID}
	b, recipient, err := target.OpenForRetention(seal(t, args), fake.ChallengeID, kind, fake.Now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(recipient.SenderPublicKey(), spki) {
		t.Fatal("missing verified phone key")
	}
	p := delivery.Pair{ISU: b.Isu, RetainedV2: true, PairingID: fake.ChallengeID,
		ConnectionID: "00000000-0000-4000-8000-000000000123", ApprovedAt: fake.Now,
		Active: backend.SessionRef{Sid: b.Itmo.Sid, ExpiresAt: b.Itmo.ExpiresAt}}
	return recipient, p, target.PK, target.Secret
}

func TestRetentionOnlyAcceptsTheSingleApprovedRefreshGrant(t *testing.T) {
	valid, _, _, _ := verifiedClaim(t, pair.KindConnect)
	target, err := pair.NewTarget()
	if err != nil {
		t.Fatal(err)
	}
	args := sealArgs{pk: target.PK, s: target.Secret, infoID: fake.ChallengeID, infoKind: pair.KindConnect,
		bundleID: fake.ChallengeID, bundleKind: pair.KindConnect, isu: 100001, issuedAt: fake.Now,
		version: 2, clientID: backend.AgentClientID, senderKey: raw.EncodeToString(valid.SenderPublicKey()),
		items: []map[string]any{testItem(), {"grant": "other", "value": "extra", "expiresAt": "2026-11-06T06:00:00Z"}}}
	sealed := seal(t, args)
	if _, err := target.Open(sealed, fake.ChallengeID, pair.KindConnect, fake.Now); err != nil {
		t.Fatal("ordinary QR handling changed")
	}
	if _, _, err := target.OpenForRetention(sealed, fake.ChallengeID, pair.KindConnect, fake.Now); !errors.Is(err, pair.ErrBundle) {
		t.Fatal("a wider claim could be retained")
	}
	args.items, args.senderKey = nil, ""
	legacy := seal(t, args)
	if _, err := target.Open(legacy, fake.ChallengeID, pair.KindConnect, fake.Now); err != nil {
		t.Fatal("ordinary QR handling changed")
	}
	if _, _, err := target.OpenForRetention(legacy, fake.ChallengeID, pair.KindConnect, fake.Now); !errors.Is(err, pair.ErrBundle) {
		t.Fatal("retained a QR without a phone verification key")
	}
}

func TestRetainedRecipientRequiresTheVerifiedClaim(t *testing.T) {
	for _, kind := range []string{pair.KindConnect, pair.KindRenew} {
		recipient, p, pk, _ := verifiedClaim(t, kind)
		key, err := recipient.RecipientKey(p.PairingID, p.ISU, p.Active)
		if err != nil || !bytes.Equal(key.PublicKey().Bytes(), pk) {
			t.Fatal("wrong QR recipient")
		}
		for _, change := range []func(*delivery.Pair){
			func(p *delivery.Pair) { p.PairingID = p.ConnectionID },
			func(p *delivery.Pair) { p.ISU++ },
			func(p *delivery.Pair) { p.Active.Sid = "another" },
			func(p *delivery.Pair) { p.Active.ExpiresAt = p.Active.ExpiresAt.Add(time.Second) },
		} {
			other := p
			change(&other)
			if key, err := recipient.RecipientKey(other.PairingID, other.ISU, other.Active); err == nil || key != nil {
				t.Fatal("retained for a different claim")
			}
		}
	}
}

// Only an interoperability probe: the real offer and account verifier are not enabled.
const probeContext = "itmo-widgets retained recipient test"

type recipientProbe struct {
	stage delivery.Stage
}

func candidate(p delivery.Pair, ref backend.SessionRef) state.Session {
	return state.Session{Isu: p.ISU, Sid: ref.Sid, ExpiresAt: ref.ExpiresAt, RefreshToken: "fixture-refresh",
		RefreshExpiresAt: fake.Now.Add(time.Hour), AccessToken: "fixture-access", AccessExpiresAt: fake.Now.Add(time.Minute),
		RefreshedAt: fake.Now}
}

func (v recipientProbe) Open(_ context.Context, p delivery.Pair, key hpke.PrivateKey, _ *ecdsa.PublicKey, packet string) (delivery.Stage, state.Session, error) {
	plain, err := hpke.Open(key, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), []byte(probeContext), []byte(packet))
	if err != nil || p != v.stage.Base || string(plain) != "fixture" {
		return delivery.Stage{}, state.Session{}, delivery.ErrUnusable
	}
	return v.stage, candidate(p, v.stage.Session), nil
}

func (v recipientProbe) Prepare(context.Context) (delivery.RefreshFunc, error) {
	return func(_ context.Context, in state.Session) (state.Session, error) { return in, nil }, nil
}

func TestReopenReceiverAfterCancellationAndActivation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires private Unix directory")
	}
	recipient, p, pk, secret := verifiedClaim(t, pair.KindConnect)
	key, err := recipient.RecipientKey(p.PairingID, p.ISU, p.Active)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := key.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	files := state.Files{Dir: filepath.Join(t.TempDir(), "agent")}
	now := func() time.Time { return fake.Now }
	if _, err := delivery.CreateLocalOwner(files, p, candidate(p, p.Active), pair.Recipient{}, recipientProbe{}, now); !errors.Is(err, delivery.ErrStale) {
		t.Fatal("a missing receiver was trusted")
	}
	if _, err := os.Stat(files.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unverified enrollment wrote files")
	}
	if _, err := delivery.CreateLocalOwner(files, p, candidate(p, p.Active), recipient, recipientProbe{}, now); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(files.SessionPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range [][]byte{encoded, secret, []byte("fixture-refresh")} {
		if bytes.Contains(data, value) || bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString(value))) {
			t.Fatal("plaintext in the local record")
		}
	}
	pub, err := hpke.DHKEM(ecdh.X25519()).NewPublicKey(pk)
	if err != nil {
		t.Fatal(err)
	}
	for i, sid := range []string{"unused", "replacement", "after-restart"} {
		stage := delivery.Stage{Base: p, DeliveryID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
			Version: int64(i + 1), Grant: backend.RefreshGrantID, Session: backend.SessionRef{Sid: sid, ExpiresAt: fake.Now.Add(time.Hour)}}
		ciphertext, err := hpke.Seal(pub, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), []byte(probeContext), []byte("fixture"))
		if err != nil {
			t.Fatal(err)
		}
		owner, err := delivery.OpenLocalOwner(files, recipientProbe{stage}, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.VerifyAndStage(t.Context(), stage, string(ciphertext)); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			at := fake.Now.Add(time.Minute)
			if err := owner.Activate(t.Context(), stage, at); err != nil {
				t.Fatal(err)
			}
			p.Active, p.ApprovedAt, p.Version = stage.Session, at, stage.Version
		} else if err := owner.Discard(t.Context(), stage); err != nil {
			t.Fatal(err)
		}
	}
}
