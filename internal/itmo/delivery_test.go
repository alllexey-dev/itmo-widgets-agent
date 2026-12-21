package itmo_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

const (
	fixtureIssuer = "https://id.itmo.ru/auth/realms/itmo"
	fixtureClient = "student-personal-cabinet"
)

// All keys and responses live inside the test. The transport only answers
// the two fixed endpoints and never resolves a hostname.
type identityFixture struct {
	client     *itmo.Client
	offer      state.Session
	keys       jose.JSONWebKeySet
	signer     jose.Signer
	id, access map[string]any
	calls      []string
}

func newIdentity(t *testing.T) *identityFixture {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: private},
		(&jose.SignerOptions{}).WithHeader("kid", "fixture"))
	if err != nil {
		t.Fatal(err)
	}
	claims := func(audience string) map[string]any {
		return map[string]any{
			"iss": fixtureIssuer, "sub": "synthetic-user", "aud": audience, "azp": fixtureClient,
			"exp": fake.Now.Add(time.Minute).Unix(), "iat": fake.Now.Unix(), "isu": 100001, "sid": "candidate",
		}
	}
	f := &identityFixture{
		keys:   jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &private.PublicKey, KeyID: "fixture", Use: "sig", Algorithm: "RS256"}}},
		signer: sign, id: claims(fixtureClient), access: claims("my-itmo"),
		offer: state.Session{Isu: 100001, Sid: "candidate", RefreshToken: "offered", ExpiresAt: fake.Now.Add(time.Hour), RefreshExpiresAt: fake.Now.Add(time.Minute)},
	}
	f.access["typ"] = "Bearer"
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := url.Parse(fixtureIssuer)
	jar.SetCookies(origin, []*http.Cookie{{Name: "fixture", Value: "not-for-the-candidate"}})
	roundTrip := watchHandler(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Fatal("unexpected session material")
		}
		f.calls = append(f.calls, req.Method)
		switch req.URL.String() {
		case fixtureIssuer + "/protocol/openid-connect/certs":
			if req.Method != "GET" || req.Body != nil {
				t.Fatal("unexpected key lookup")
			}
			if err := json.NewEncoder(w).Encode(f.keys); err != nil {
				t.Fatal("keys")
			}
		case itmo.DefaultTokenURL:
			if req.Method != "POST" || req.FormValue("refresh_token") != "offered" {
				t.Fatal("refreshed the wrong session")
			}
			token := func(payload map[string]any) string {
				s, err := jwt.Signed(f.signer).Claims(payload).Serialize()
				if err != nil {
					t.Fatal("signing fixture")
				}
				return s
			}
			if err := json.NewEncoder(w).Encode(map[string]any{
				"id_token": token(f.id), "access_token": token(f.access), "refresh_token": "rotated",
				"expires_in": 600, "refresh_expires_in": 1800,
			}); err != nil {
				t.Fatal("reply")
			}
		default:
			t.Fatal("unexpected endpoint")
		}
	})
	f.client = &itmo.Client{HTTP: &http.Client{Transport: roundTrip, Jar: jar}, TokenURL: itmo.DefaultTokenURL,
		Now: func() time.Time { return fake.Now }, Save: func(state.Session, state.Session) error { t.Fatal("saved before approval"); return nil }}
	f.client.SetSession(&state.Session{Isu: 100001, Sid: "current", RefreshToken: "working"})
	return f
}

func TestDeliveryRefreshIsolatedFromActiveSession(t *testing.T) {
	f := newIdentity(t)
	f.access["typ"] = "bearer"
	original := *f.client.Session()
	probe, err := f.client.PrepareDeliveryRefresh(t.Context())
	if err != nil || !slices.Equal(f.calls, []string{"GET"}) {
		t.Fatal("preflight used credentials", err)
	}
	next, err := probe.Refresh(t.Context(), f.offer)
	if err != nil || next.RefreshToken != "rotated" || next.Sid != f.offer.Sid || next.Isu != f.offer.Isu ||
		next.AccessToken == "" || !next.AccessExpiresAt.Equal(fake.Now.Add(time.Minute)) {
		t.Fatal("expected independently checked successor", err)
	}
	if !slices.Equal(f.calls, []string{"GET", "POST"}) || *f.client.Session() != original || f.offer.RefreshToken != "offered" {
		t.Fatal("isolated check changed the active or proposed login")
	}
}

func TestDeliveryRefreshRequiresMatchingIssuerProofs(t *testing.T) {
	for _, tt := range []struct {
		name, field string
		access      bool
		value       any
	}{
		{"id account", "isu", false, 100002}, {"id session", "sid", false, "current"},
		{"access account", "isu", true, 100002}, {"access session", "sid", true, "different"},
		{"id audience", "aud", false, "other"}, {"access client", "azp", true, "other"},
		{"id used for access", "typ", true, "ID"}, {"missing access type", "typ", true, nil},
		{"access used for id", "typ", false, "Bearer"},
		{"different subject", "sub", true, "other"}, {"issuer", "iss", false, "other"},
		{"expired", "exp", true, fake.Now.Add(-time.Second).Unix()}, {"no expiry", "exp", false, nil},
		{"no issued at", "iat", true, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newIdentity(t)
			claims := f.id
			if tt.access {
				claims = f.access
			}
			if tt.value == nil {
				delete(claims, tt.field)
			} else {
				claims[tt.field] = tt.value
			}
			probe, err := f.client.PrepareDeliveryRefresh(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			next, err := probe.Refresh(t.Context(), f.offer)
			if !errors.Is(err, itmo.ErrDeliveryIdentity) || next != (state.Session{}) || f.client.Session().Sid != "current" {
				t.Fatal("invalid credentials did not leave the active login intact")
			}
		})
	}
}

func TestDeliveryRefreshRejectsUnknownSignerWithoutChangingActiveLogin(t *testing.T) {
	f := newIdentity(t)
	probe, err := f.client.PrepareDeliveryRefresh(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f.signer = newIdentity(t).signer
	if _, err := probe.Refresh(t.Context(), f.offer); !errors.Is(err, itmo.ErrDeliveryIdentity) || f.client.Session().RefreshToken != "working" {
		t.Fatal("unexpected issuer was accepted")
	}
}

func TestDeliveryDoesNotRotateAnExpiredOrCancelledOffer(t *testing.T) {
	f := newIdentity(t)
	probe, err := f.client.PrepareDeliveryRefresh(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	expired := f.offer
	expired.RefreshExpiresAt = fake.Now
	if _, err := probe.Refresh(t.Context(), expired); !errors.Is(err, itmo.ErrDeliveryIdentity) {
		t.Fatal("expected expired offer to be rejected")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := probe.Refresh(ctx, f.offer); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled check should stop")
	}
	if !slices.Equal(f.calls, []string{"GET"}) || f.client.Session().RefreshToken != "working" {
		t.Fatal("unexpected candidate request")
	}
}

func TestDeliveryPreflightNeverSendsLoginToAnotherEndpoint(t *testing.T) {
	f := newIdentity(t)
	f.client.TokenURL = "https://test.invalid/token"
	if p, err := f.client.PrepareDeliveryRefresh(t.Context()); err == nil || p != nil || len(f.calls) != 0 {
		t.Fatal("custom token URL used")
	}
	f.client.TokenURL = itmo.DefaultTokenURL
	f.keys.Keys = append(f.keys.Keys, f.keys.Keys[0])
	if p, err := f.client.PrepareDeliveryRefresh(t.Context()); err == nil || p != nil || !slices.Equal(f.calls, []string{"GET"}) {
		t.Fatal("ambiguous key set")
	}
	f.client.HTTP.Transport = watchHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "id.itmo.ru" || r.Method != "GET" {
			t.Fatal("followed a redirect")
		}
		http.Redirect(w, r, "https://test.invalid/fixture", http.StatusTemporaryRedirect)
	})
	if p, err := f.client.PrepareDeliveryRefresh(t.Context()); err == nil || p != nil || strings.Contains(err.Error(), "test.invalid") {
		t.Fatal("accepted a redirect or returned upstream text")
	}
}
