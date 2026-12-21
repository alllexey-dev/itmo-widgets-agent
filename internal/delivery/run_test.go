//go:build unix

package delivery_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/agent"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

// Use the real owner, agent loop and delivery client. All transports stay
// in memory. An observer can read /me concurrently with the poll loop.
type runner struct {
	mu sync.Mutex
	*relay
	agent     *agent.Agent
	token     string
	now       time.Time
	calls     []string
	reports   []string
	logs      strings.Builder
	logouts   int
	refreshes int
	onRevoke  func()
}

func newRunner(t *testing.T, c *backend.Client, r *relay, files state.Files) *runner {
	t.Helper()
	h := &runner{relay: r, token: c.Token, now: now()}
	cfg := config.Config{BackendURL: config.DevBackendURL, StateDir: files.Dir, TokenFile: files.TokenPath,
		DevDelivery: true, Features: map[string]bool{"sport": true}}
	h.agent = agent.Build(cfg, backend.BuildInfo{Version: "test"}, slog.New(slog.NewJSONHandler(&h.logs, nil)), h.clock)
	h.agent.Backend.HTTP.Transport = h
	h.agent.ITMO.HTTP.Transport = h
	return h
}

func (h *runner) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *runner) RoundTrip(req *http.Request) (*http.Response, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	path := req.Method + " " + req.URL.Path
	h.calls = append(h.calls, path)
	response := func(body string) *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	}
	if req.URL.String() == strings.TrimSuffix(itmo.DefaultTokenURL, "/token")+"/logout" {
		h.logouts++
		return response("{}"), nil
	}
	if req.URL.String() == itmo.DefaultTokenURL {
		h.refreshes++
		return response(`{"access_token":"fixture-new-access","refresh_token":"fixture-new-refresh","id_token":"fixture-itmo-id","expires_in":600,"refresh_expires_in":1800}`), nil
	}
	if "https://"+req.URL.Host != config.DevBackendURL || req.URL.Scheme != "https" ||
		req.Header.Get("Authorization") != "Bearer "+h.token {
		h.t.Error("unexpected request during recovery")
		return nil, errors.New("private bogus login")
	}
	switch path {
	case "PUT /api/client/status", "GET /api/client/events":
		if req.Body != nil {
			_ = req.Body.Close()
		}
		s := h.agent.ITMO.Session()
		if s == nil {
			h.t.Error("reported without an active login")
		} else {
			h.reports = append(h.reports, s.Sid)
		}
		return response(`{"success":true,"data":{"events":[],"nextCursor":0}}`), nil
	case "DELETE /api/client/self":
		if h.onRevoke != nil {
			h.onRevoke()
		}
		return response(`{"success":true,"data":{}}`), nil
	default:
		return h.relay.RoundTrip(req)
	}
}

func (h *runner) run(t *testing.T, after func(int)) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	n := 0
	h.agent.Sleep = func(ctx context.Context, _ time.Duration) error {
		n++
		if after == nil || n > 2 {
			cancel()
		} else {
			h.mu.Lock()
			after(n)
			h.mu.Unlock()
		}
		return ctx.Err()
	}
	err := h.agent.Run(ctx)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("did not return to the poll loop")
	}
	for _, secret := range []string{"synthetic-current", "synthetic-new", h.token, "-refresh", "private bogus login"} {
		if strings.Contains(h.logs.String(), secret) {
			t.Fatal("private session data reached logs")
		}
	}
	return err
}

func TestAgentRecoveryBeforeStatusAndEvents(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "committed", true: "closed-after-ack"}[stale], func(t *testing.T) {
			c, server, v, files, _ := runtimeFixture(t)
			owner, err := delivery.OpenLocalOwner(files, v, now)
			if err != nil {
				t.Fatal(err)
			}
			server.lose = "after"
			if delivery.Step(t.Context(), c, owner, now) == nil || server.slot.Receipt.Phase != "ACKED" {
				t.Fatal("expected a staged login and a lost acknowledgement")
			}
			server.lose = ""
			if stale {
				server.me.Connection.Itmo = nil
				server.me.Connection.ItmoStatus = "closed"
				server.me.Connection.ItmoGrants = []string{}
			}
			h := newRunner(t, c, server, files)
			before, err := agent.ReadReport(h.agent.Files)
			if err != nil || before.Session != agent.SessionPending || before.Isu != 0 {
				t.Fatal("status advertised an uncertain login")
			}
			err = h.run(t, nil)
			if !stale && err != nil || stale && !errors.Is(err, delivery.ErrQRRequired) {
				t.Fatal(err)
			}
			if !slices.Equal(h.calls[:min(len(h.calls), 2)], []string{"GET " + prefix, "GET /api/client/me"}) || v.refreshes != 1 || len(server.decisions) != 1 {
				t.Fatal("did not recover from the receipt and live connection first")
			}
			if stale {
				if len(h.reports) != 0 || h.agent.ITMO.Session() != nil || h.refreshes != 0 {
					t.Fatal("used the login after closure")
				}
				requireAbsent(t, files.SessionPath())
				requireAbsent(t, filepath.Join(files.Dir, "session.key"))
				return
			}
			if !slices.Equal(h.reports, []string{v.fresh.Sid, v.fresh.Sid}) || h.agent.ITMO.Session() == nil ||
				*h.agent.ITMO.Session() != v.fresh {
				t.Fatal("did not restore the accepted session")
			}
			report, err := agent.ReadReport(h.agent.Files)
			if err != nil || report.Session != agent.SessionOK || report.Expires != v.fresh.ExpiresAt || agent.Health(h.agent.Files, h.clock()) != nil {
				t.Fatal("health or status did not read the active encrypted login")
			}
		})
	}
}

func TestAgentPhoneClosureDiscardsTheOldLoginAndNeverReportsItAgain(t *testing.T) {
	c, server, _, files, _ := runtimeFixture(t)
	server.slot = backend.AgentDelivery{Receipt: backend.DeliveryReceipt{Phase: "EMPTY"}}
	h := newRunner(t, c, server, files)
	err := h.run(t, func(n int) {
		// The owner reported this exact login to /closed after a successful poll.
		server.me.Connection.Itmo = nil
		server.me.Connection.ItmoStatus = "closed"
		server.me.Connection.ItmoGrants = []string{}
		h.now = h.now.Add(time.Minute)
	})
	if !errors.Is(err, delivery.ErrQRRequired) || len(h.reports) != 2 || h.agent.ITMO.Session() != nil ||
		h.refreshes != 0 || h.logouts != 0 || len(server.decisions) != 0 {
		t.Fatal("continued or renewed a login after /closed", err)
	}
	requireAbsent(t, files.SessionPath())
	requireAbsent(t, filepath.Join(files.Dir, "session.key"))
	restored := newRunner(t, c, server, files)
	if !errors.Is(restored.run(t, nil), delivery.ErrQRRequired) || len(restored.calls) != 0 {
		t.Fatal("restarted the revoked login")
	}
	report, err := agent.ReadReport(restored.agent.Files)
	if err != nil || !report.HasToken || report.Session != agent.SessionClosed ||
		agent.Health(restored.agent.Files, h.clock()) == nil {
		t.Fatal("closure did not reach status and health", err)
	}
	u, err := restored.agent.Unpair(t.Context())
	if err != nil || !u.Server || restored.logouts != 0 {
		t.Fatal("could not revoke a loginless connection", err)
	}
	requireAbsent(t, files.TokenPath)
}

func TestAgentKeepAlivePreservesTheRetainedPairing(t *testing.T) {
	c, server, v, files, store := runtimeFixture(t)
	server.slot = backend.AgentDelivery{Receipt: backend.DeliveryReceipt{Phase: "EMPTY"}}
	h := newRunner(t, c, server, files)
	old, _, ok, err := store.Session()
	if err != nil || !ok {
		t.Fatal("missing initial session")
	}
	current := old
	current.RefreshedAt = h.now.Add(-25 * time.Hour)
	if _, err := store.Rotate(c.Token, old, current); err != nil {
		t.Fatal(err)
	}
	if err := h.run(t, nil); err != nil || h.refreshes != 1 || len(h.reports) != 2 {
		t.Fatal("keep-alive failed", err)
	}
	s, _, ok, err := store.Session()
	if err != nil || !ok || s.Sid != current.Sid || s.RefreshToken != "fixture-new-refresh" {
		t.Fatal("rotation did not save to the encrypted record")
	}
	owner, err := delivery.OpenLocalOwner(files, v, now)
	if err != nil {
		t.Fatal(err)
	}
	p, attempt, err := owner.State(t.Context())
	if err != nil || p != v.proof.Base || attempt != nil {
		t.Fatal("keep-alive lost the delivery pairing")
	}
	if _, err := h.agent.Files.SaveSession(current); err == nil || h.agent.Files.CreatePair("iwc_other", current) == nil || h.agent.Files.Wipe() == nil {
		t.Fatal("ordinary storage can overwrite the retained login")
	}
}

func TestAgentChecksBetweenLongPollsWithoutGrantExpansion(t *testing.T) {
	c, server, v, files, _ := runtimeFixture(t)
	offer := server.slot
	offer.Offer.ItmoGrants = append(offer.Offer.ItmoGrants, backend.SSOGrantID)
	server.slot = backend.AgentDelivery{Receipt: backend.DeliveryReceipt{Phase: "EMPTY"}}
	h := newRunner(t, c, server, files)
	err := h.run(t, func(n int) {
		server.slot = offer
		h.now = h.now.Add(31 * time.Second)
	})
	if err != nil || server.reads != 2 || !slices.Equal(server.decisions, []string{"REJECT"}) ||
		v.refreshes != 0 || len(h.reports) != 4 {
		t.Fatal("unexpected checks or decisions", err)
	}
	for _, sid := range h.reports {
		if sid != v.proof.Base.Active.Sid {
			t.Fatal("an unsupported offer changed the login")
		}
	}
}

func TestAgentWipesRetainedLoginAndKeyOnUnpairAndRevocation(t *testing.T) {
	for _, revoked := range []bool{true, false} {
		t.Run(map[bool]string{false: "unpair", true: "revoked"}[revoked], func(t *testing.T) {
			c, server, _, files, _ := runtimeFixture(t)
			h := newRunner(t, c, server, files)
			if revoked {
				server.status = 401
				if !errors.Is(h.run(t, nil), agent.ErrTokenRevoked) {
					t.Fatal("revocation not observed")
				}
			} else {
				u, err := h.agent.Unpair(t.Context())
				if err != nil || !u.Server || u.Err != nil || u.ItmoErr != nil {
					t.Fatal("unpair failed", err)
				}
			}
			if h.logouts != 1 || len(h.reports) != 0 {
				t.Fatal("unexpected logout or status activity")
			}
			for _, p := range []string{files.SessionPath(), filepath.Join(files.Dir, "session.key"), files.TokenPath} {
				requireAbsent(t, p)
			}
		})
	}
}
