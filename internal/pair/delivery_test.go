//go:build unix

package pair_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/agent"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/pair"
)

const (
	devConnection = "00000000-0000-4000-8000-000000000608"
	devIssuer     = "https://id.itmo.ru/auth/realms/itmo"
	devClient     = "student-personal-cabinet"
)

// All messages, including the phone's QR claim and issuer proofs, are
// synthetic. No network listener, socket, system key store or running agent.
type connectTrial struct {
	t                                                       *testing.T
	cfg                                                     config.Config
	app                                                     *agent.Agent
	view, logs                                              syncBuffer
	sender                                                  string
	signing                                                 jose.Signer
	keys                                                    jose.JSONWebKeySet
	conn                                                    backend.Connection
	keyCommitment                                           string
	issuerSID, accessType                                   string
	failure                                                 string
	registrations, refreshes, lookups, revocations, logouts int
}

func testConnect(t *testing.T) *connectTrial {
	t.Helper()
	env := map[string]string{"IW_DEV_DELIVERY": "1", "IW_BACKEND_URL": config.DevBackendURL, "IW_STATE_DIR": t.TempDir()}
	cfg, err := config.Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	sign, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&sign.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: priv}, (&jose.SignerOptions{}).WithHeader("kid", "fixture"))
	if err != nil {
		t.Fatal(err)
	}
	h := &connectTrial{t: t, cfg: cfg, sender: raw.EncodeToString(spki), signing: signer, issuerSID: "sid-new", accessType: "Bearer",
		keys: jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &priv.PublicKey, KeyID: "fixture", Use: "sig", Algorithm: "RS256"}}},
		conn: backend.Connection{ID: devConnection, Client: "agent", ClientID: backend.AgentClientID, ApprovedAt: fake.Now, ItmoStatus: "none",
			ItmoGrants: []string{backend.RefreshGrantID}, Itmo: &backend.SessionRef{Sid: "sid-new", ExpiresAt: fake.Now.Add(90 * 24 * time.Hour)}}}
	h.app = agent.Build(cfg, backend.BuildInfo{Version: "test"}, slog.New(slog.NewJSONHandler(&h.logs, nil)), func() time.Time { return fake.Now })
	h.app.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	h.app.Backend.HTTP.Transport = h
	h.app.ITMO.HTTP.Transport = h
	return h
}

func (h *connectTrial) proof(aud, kind string) string {
	v, err := jwt.Signed(h.signing).Claims(map[string]any{
		"typ": kind,
		"iss": devIssuer, "azp": devClient, "sub": "synthetic", "aud": aud, "isu": 100001, "sid": h.issuerSID,
		"iat": fake.Now.Unix(), "exp": fake.Now.Add(time.Hour).Unix(),
	}).Serialize()
	if err != nil {
		h.t.Fatal("test issuer")
	}
	return v
}

func (h *connectTrial) RoundTrip(req *http.Request) (*http.Response, error) {
	t := h.t
	rec := httptest.NewRecorder()
	if req.Body != nil {
		defer req.Body.Close()
	}
	reply := func(v any) (*http.Response, error) {
		if err := json.NewEncoder(rec).Encode(v); err != nil {
			t.Fatal("test response")
		}
		return rec.Result(), nil
	}
	ok := func(v any) (*http.Response, error) { return reply(map[string]any{"success": true, "data": v}) }
	auth := strings.HasPrefix(req.URL.Path, "/api/client/")
	if req.Header.Get("Cookie") != "" || auth && req.Header.Get("Authorization") != "Bearer "+fake.AgentToken ||
		!auth && req.Header.Get("Authorization") != "" {
		t.Fatal("unexpected credential")
	}
	switch req.Method + " " + req.URL.String() {
	case "POST " + config.DevBackendURL + "/api/pair/challenges":
		var create backend.ChallengeRequest
		if json.NewDecoder(req.Body).Decode(&create) != nil || create.Kind != "CONNECT" || create.ClientID != backend.AgentClientID ||
			!slices.Equal(create.Grants, []backend.GrantRequest{{ID: "widgets:sport"}, {ID: backend.RefreshGrantID, Required: true}}) {
			t.Fatal("delivery changed the grant set")
		}
		h.keyCommitment = create.KeyCommitment
		return ok(backend.Challenge{ID: fake.ChallengeID, Code: "ABCD2345", ClaimSecret: "fake-claim", ExpiresAt: fake.Now.Add(2 * time.Minute)})
	case "POST " + config.DevBackendURL + "/api/pair/challenges/" + fake.ChallengeID + "/claim":
		m := linkRE.FindStringSubmatch(h.view.String())
		if m == nil {
			t.Fatal("no QR")
		}
		pk, _ := raw.DecodeString(m[2])
		s, _ := raw.DecodeString(m[3])
		if senderCommitment(pk, s) != h.keyCommitment {
			t.Fatal("wrong QR")
		}
		blob := seal(t, sealArgs{senderKey: h.sender, pk: pk, s: s, infoID: fake.ChallengeID, infoKind: pair.KindConnect,
			bundleID: fake.ChallengeID, bundleKind: pair.KindConnect, isu: 100001, issuedAt: fake.Now, version: 2, clientID: backend.AgentClientID})
		return ok(backend.Claim{Status: "CLAIMED", Token: fake.AgentToken, SealedBundle: blob, Connection: backend.Connection{ID: devConnection}})
	case "GET " + config.DevBackendURL + "/api/client/me":
		return ok(backend.ClientMe{Isu: 100001, Connection: h.conn})
	case "GET " + devIssuer + "/protocol/openid-connect/certs":
		h.lookups++
		return reply(h.keys)
	case "POST " + itmo.DefaultTokenURL:
		h.refreshes++
		if req.FormValue("client_id") != devClient || req.FormValue("refresh_token") != "SECRET-R0" {
			t.Fatal("wrong refresh")
		}
		return reply(map[string]any{"id_token": h.proof(devClient, "ID"), "access_token": h.proof("my-itmo", h.accessType),
			"refresh_token": "rotated-qr", "expires_in": 1800, "refresh_expires_in": 86400})
	case "POST " + config.DevBackendURL + "/api/client/itmo-delivery/register":
		h.registrations++
		body, _ := io.ReadAll(req.Body)
		if string(body) != `{"pairingId":"`+fake.ChallengeID+`"}` {
			t.Fatal("unexpected registration material")
		}
		if _, err := os.Lstat(h.cfg.TokenFile); !os.IsNotExist(err) {
			t.Fatal("service could start before registration")
		}
		if session, _, ok, err := h.app.Files.Session(); err != nil || !ok || session.RefreshToken != "rotated-qr" {
			t.Fatal("registration before encrypted login")
		}
		switch h.failure {
		case "lost":
			if h.registrations == 1 {
				return nil, errors.New("private upstream error")
			}
		case "offline":
			return nil, errors.New("private upstream error")
		case "denied":
			rec.WriteHeader(403)
			return reply(map[string]bool{"success": false})
		case "replaced":
			if err := os.WriteFile(h.cfg.TokenFile, []byte("iwc_other"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return ok(struct{}{})
	case "DELETE " + config.DevBackendURL + "/api/client/self":
		h.revocations++
		return ok(struct{}{})
	case "POST " + devIssuer + "/protocol/openid-connect/logout":
		if req.FormValue("refresh_token") != "rotated-qr" {
			t.Fatal("logged out an unverified login")
		}
		h.logouts++
		return reply(struct{}{})
	}
	t.Fatal("unexpected route")
	return nil, errors.New("test route")
}

func (h *connectTrial) connect(renew bool) error {
	return h.app.PairFlow("fixture", "test", pair.Text{W: &h.view}).Pair(h.t.Context(), renew)
}

func TestDevConnectInitializesARegisteredPairing(t *testing.T) {
	for _, mode := range []string{"normal", "lost"} {
		t.Run(mode, func(t *testing.T) {
			h := testConnect(t)
			h.failure = mode
			if err := h.connect(false); err != nil {
				t.Fatal(err)
			}
			want := 1
			if mode == "lost" {
				want = 2
			}
			if h.registrations != want || h.refreshes != 1 || h.lookups != 1 || h.revocations != 0 || h.logouts != 0 {
				t.Fatal("wrong registration, refresh or cleanup count")
			}
			if token, err := h.app.Files.Token(); err != nil || token != fake.AgentToken {
				t.Fatal("no registered connection")
			}
			o, err := delivery.OpenLocalOwner(h.app.Files, delivery.SignedOffers{Issuer: h.app.ITMO, Now: h.app.Now}, h.app.Now)
			if err != nil {
				t.Fatal(err)
			}
			p, staged, err := o.State(t.Context())
			if err != nil || p.PairingID != fake.ChallengeID || p.ConnectionID != devConnection || !p.RetainedV2 || staged != nil || p.Version != 0 {
				t.Fatal("wrong pairing after restart")
			}
			text, err := os.ReadFile(h.app.Files.SessionPath())
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{h.sender, "SECRET-R0", "rotated-qr", fake.AgentToken, h.conn.Itmo.Sid, "private upstream error"} {
				if bytes.Contains(text, []byte(secret)) || strings.Contains(h.logs.String(), secret) {
					t.Fatal("unprotected login data")
				}
			}
			if h.connect(true) == nil || h.registrations != want || h.refreshes != 1 {
				t.Fatal("ordinary renewal replaced a delivery pairing")
			}
		})
	}
}

func TestDevConnectCannotDowngradeToAStandardPairing(t *testing.T) {
	for _, tt := range []struct {
		name                              string
		change                            func(*connectTrial)
		refreshes, registrations, logouts int
	}{
		{"missing sender", func(h *connectTrial) { h.sender = "" }, 0, 0, 0},
		{"invalid sender", func(h *connectTrial) { h.sender = raw.EncodeToString([]byte("not-a-key")) }, 0, 0, 0},
		{"broader approval", func(h *connectTrial) { h.conn.ItmoGrants = append(h.conn.ItmoGrants, backend.SSOGrantID) }, 0, 0, 0},
		{"other login", func(h *connectTrial) { h.conn.Itmo.Sid = "another" }, 0, 0, 0},
		{"issuer mismatch", func(h *connectTrial) { h.issuerSID = "another" }, 1, 0, 0},
		{"wrong access type", func(h *connectTrial) { h.accessType = "ID" }, 1, 0, 0},
		{"registration disabled", func(h *connectTrial) { h.failure = "denied" }, 1, 1, 1},
		{"registration unavailable", func(h *connectTrial) { h.failure = "offline" }, 1, 2, 1},
		{"concurrent token", func(h *connectTrial) { h.failure = "replaced" }, 1, 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := testConnect(t)
			tt.change(h)
			err := h.connect(false)
			if strings.Contains(h.logs.String(), "private upstream error") || err != nil && strings.Contains(err.Error(), "private upstream error") {
				t.Fatal("registration error contained upstream data")
			}
			if err == nil || h.refreshes != tt.refreshes || h.registrations != tt.registrations || h.logouts != tt.logouts || h.revocations != 1 {
				t.Fatalf("unexpected result: err=%v refreshes=%d registrations=%d logouts=%d revocations=%d", err, h.refreshes, h.registrations, h.logouts, h.revocations)
			}
			for _, path := range []string{h.app.Files.SessionPath(), filepath.Join(h.cfg.StateDir, "session.key")} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("abandoned login left behind")
				}
			}
			token, err := h.app.Files.Token()
			if h.failure == "replaced" {
				if err != nil || token != "iwc_other" {
					t.Fatal("concurrent connection lost")
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("premature token publication")
			}
		})
	}
}

func TestDevConnectRefusesOriginChangesAndUnexpectedGrantsBeforeQR(t *testing.T) {
	for _, change := range []func(*pair.Flow){
		func(f *pair.Flow) { f.Backend.BaseURL = config.DefaultBackendURL },
		func(f *pair.Flow) { f.Origin = config.DefaultBackendURL },
		func(f *pair.Flow) { f.OfferSSO = true },
	} {
		h := testConnect(t)
		f := h.app.PairFlow("fixture", "test", pair.Text{W: &h.view})
		change(f)
		if err := f.Pair(t.Context(), false); err == nil || h.keyCommitment != "" || h.view.String() != "" {
			t.Fatal("started QR without the exact dev-only configuration")
		}
	}
}
