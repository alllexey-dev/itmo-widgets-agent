package agent

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
)

type pairingTransport func(*http.Request) (*http.Response, error)

func (f pairingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var stopAtQR = errors.New("stop before claim")

type stopView struct{}

func (stopView) Link(string, time.Time) error { return stopAtQR }
func (stopView) Opened()                      { panic("unexpected claim") }
func (stopView) Paired(int64)                 { panic("unexpected pairing") }

func TestOptionalSSOIsOffByDefaultAndOnlyRequestedForNewPairings(t *testing.T) {
	for _, renew := range []bool{false, true} {
		env := map[string]string{"IW_STATE_DIR": t.TempDir(), "IW_WATCH": "1", "IW_SSO": "1"}
		cfg, err := config.Load(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		a := Build(cfg, backend.BuildInfo{Version: "test"}, slog.New(slog.DiscardHandler), func() time.Time { return fake.Now })
		if renew {
			if err := a.Files.SaveToken(fake.AgentToken); err != nil {
				t.Fatal(err)
			}
		}
		var got []backend.GrantRequest
		a.Backend.HTTP.Transport = pairingTransport(func(r *http.Request) (*http.Response, error) {
			var req backend.ChallengeRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			got = req.Grants
			w := httptest.NewRecorder()
			_, _ = io.WriteString(w, `{"success":true,"data":{"challengeId":"`+fake.ChallengeID+`","code":"ABCD2345","claimSecret":"synthetic"}}`)
			return w.Result(), nil
		})
		err = a.PairFlow("synthetic", "test", stopView{}).Pair(t.Context(), renew)
		refresh := backend.GrantRequest{ID: backend.RefreshGrantID, Required: true}
		want := []backend.GrantRequest{refresh}
		if !renew {
			want = []backend.GrantRequest{{ID: "widgets:sport"}, refresh, {ID: "widgets:watch:schedule"}, {ID: "widgets:watch:marks"},
				{ID: "widgets:watch:qr"}, {ID: "itmo:sso"}, {ID: "widgets:watch:bars"}}
		}
		if !errors.Is(err, stopAtQR) || !reflect.DeepEqual(got, want) {
			t.Fatalf("renew=%t: wrong grant selection", renew)
		}
	}
}

// Exercise environment -> agent -> pairing flow -> actual protocol-2 JSON. Intercept
// every request before DNS and stop at the QR, without calling the ITMO client.
func TestWatchPairing(t *testing.T) {
	const dev = "https://dev.widgets.alllexey.dev"
	const rejected = "invalid_request_data"
	refresh := backend.GrantRequest{ID: backend.RefreshGrantID, Required: true}
	sport := backend.GrantRequest{ID: "widgets:sport"}
	normal := []backend.GrantRequest{sport, refresh}
	withWatch := []backend.GrantRequest{sport, refresh, {ID: "widgets:watch:schedule"}, {ID: "widgets:watch:marks"}, {ID: "widgets:watch:qr"}}
	for _, tt := range []struct {
		name, base, devFlag, flag string
		renew                     bool
		status                    int
		code                      string
		want                      [][]backend.GrantRequest
		showQR                    bool
	}{
		{"default unchanged", "", "", "", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"production ignores legacy flag", config.DefaultBackendURL, "1", "", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"different host", dev + ".invalid", "1", "", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"different path", dev + "/proxy", "1", "", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"production opt-in", "", "", "1", false, 200, "", [][]backend.GrantRequest{withWatch}, true},
		{"production trailing slash", config.DefaultBackendURL + "/", "", "1", false, 200, "", [][]backend.GrantRequest{withWatch}, true},
		{"production disabled", config.DefaultBackendURL, "", "0", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"production renewal unchanged", config.DefaultBackendURL, "", "1", true, 200, "", [][]backend.GrantRequest{{refresh}}, true},
		{"production no downgrade", config.DefaultBackendURL, "", "1", false, 400, rejected, [][]backend.GrantRequest{withWatch}, false},
		{"production no redirect", config.DefaultBackendURL, "", "1", false, 307, "", [][]backend.GrantRequest{withWatch}, false},
		{"custom backend", config.DefaultBackendURL + ".invalid", "", "1", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"custom path", config.DefaultBackendURL + "/proxy", "", "1", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"dev default unchanged", dev, "", "", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"dev explicit opt-in", dev, "", "1", false, 200, "", [][]backend.GrantRequest{withWatch}, true},
		{"explicit opt-out overrides dev flag", dev, "1", "0", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"dev disabled", dev, "0", "", false, 200, "", [][]backend.GrantRequest{normal}, true},
		{"dev enabled", dev + "/", "1", "", false, 200, "", [][]backend.GrantRequest{withWatch}, true},
		{"renewal never widens", dev, "1", "", true, 200, "", [][]backend.GrantRequest{{refresh}}, true},
		{"missing registration", dev, "1", "", false, 400, rejected, [][]backend.GrantRequest{withWatch, normal}, true},
		{"fallback also rejected", dev, "1", "", false, 400, rejected, [][]backend.GrantRequest{withWatch, normal}, false},
		{"other bad request", dev, "1", "", false, 400, "invalid_request", [][]backend.GrantRequest{withWatch}, false},
		{"access denied", dev, "1", "", false, 403, "permission_denied", [][]backend.GrantRequest{withWatch}, false},
		{"rate limit", dev, "1", "", false, 429, "rate_limited", [][]backend.GrantRequest{withWatch}, false},
		{"unavailable", dev, "1", "", false, 503, rejected, [][]backend.GrantRequest{withWatch}, false},
		{"lost reply", dev, "1", "", false, 0, "", [][]backend.GrantRequest{withWatch}, false},
		{"redirect", dev, "1", "", false, 307, "", [][]backend.GrantRequest{withWatch}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{"IW_STATE_DIR": t.TempDir(), "IW_BACKEND_URL": tt.base, "IW_DEV_WATCH": tt.devFlag, "IW_WATCH": tt.flag}
			cfg, err := config.Load(func(k string) string { return env[k] })
			if err != nil {
				t.Fatal(err)
			}
			a := Build(cfg, backend.BuildInfo{Version: "test"}, slog.New(slog.DiscardHandler), func() time.Time { return fake.Now })
			if tt.renew {
				if err := a.Files.SaveToken(fake.AgentToken); err != nil {
					t.Fatal(err)
				}
			}
			var calls [][]backend.GrantRequest
			a.Backend.HTTP = &http.Client{Transport: pairingTransport(func(r *http.Request) (*http.Response, error) {
				path := "/api/pair/challenges"
				if tt.renew {
					path = "/api/client/pair/renew"
				}
				if r.Method != "POST" || r.URL.String() != cfg.BackendURL+path || (r.Header.Get("Authorization") != "") != tt.renew {
					t.Fatal("unexpected route or credentials")
				}
				var req struct {
					backend.ChallengeRequest
					Scopes json.RawMessage `json:"scopes"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || req.Scopes != nil || req.KeyCommitment == "" {
					t.Fatal("invalid challenge wire shape")
				}
				if !tt.renew && (req.Kind != "CONNECT" || req.ClientID != backend.AgentClientID) {
					t.Fatal("not an agent CONNECT")
				}
				calls = append(calls, req.Grants)
				w := httptest.NewRecorder()
				status := tt.status
				if len(calls) > 1 && tt.showQR {
					status = 200
				}
				if len(calls) > len(tt.want) {
					t.Fatal("unexpected extra request")
				}
				if status == 0 {
					return nil, errors.New("offline")
				}
				if status == 307 {
					w.Header().Set("Location", config.DefaultBackendURL+path)
				}
				w.WriteHeader(status)
				if status == 200 {
					io.WriteString(w, `{"success":true,"data":{"challengeId":"`+fake.ChallengeID+`","code":"ABCD2345","claimSecret":"synthetic"}}`)
				} else {
					io.WriteString(w, `{"success":false,"error":{"code":"`+tt.code+`"}}`)
				}
				return w.Result(), nil
			})}
			err = a.PairFlow("synthetic", "test", stopView{}).Pair(t.Context(), tt.renew)
			if err == nil || errors.Is(err, stopAtQR) != tt.showQR || !reflect.DeepEqual(calls, tt.want) {
				t.Fatalf("QR shown=%v grants=%v, want QR=%v grants=%v", errors.Is(err, stopAtQR), calls, tt.showQR, tt.want)
			}
		})
	}
}
