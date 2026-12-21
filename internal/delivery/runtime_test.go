//go:build unix

package delivery_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

func runtimeFixture(t *testing.T) (*backend.Client, *relay, *verifier, state.Files, *delivery.Runtime) {
	t.Helper()
	c, server, v := verifiedOffer(t)
	c.BaseURL = config.DevBackendURL
	files := agentFiles(t)
	files.TokenPath = filepath.Join(files.Dir, "agent-token")
	createLocal(t, files, v)
	if err := files.SaveToken(c.Token); err != nil {
		t.Fatal(err)
	}
	return c, server, v, files, delivery.NewRuntime(files, v, now)
}

func TestRuntimeReconcilesACommittedAckBeforeUsingTheLogin(t *testing.T) {
	c, server, v, files, run := runtimeFixture(t)
	server.lose = "after"
	stopped := false
	server.afterPost = func() {
		if !stopped {
			t.Error("old observer still active when the server could switch")
		}
	}
	if run.Reconcile(t.Context(), c, func() { stopped = true }) == nil || !stopped || server.slot.Receipt.Phase != "ACKED" {
		t.Fatal("lost response treated as an acknowledgement")
	}
	if _, _, ok, err := run.Session(); ok || err == nil {
		t.Fatal("ambiguous pending login escaped recovery")
	}
	server.lose = ""
	restored := delivery.NewRuntime(files, v, now)
	if err := restored.Reconcile(t.Context(), c, func() {}); err != nil {
		t.Fatal(err)
	}
	s, _, ok, err := restored.Session()
	if err != nil || !ok || s != v.fresh || v.refreshes != 1 || len(server.decisions) != 1 {
		t.Fatal("did not activate the durable verified login exactly once")
	}
	server.me.Connection.Itmo = nil
	if restored.Reconcile(t.Context(), c, func() {}) == nil {
		t.Fatal("terminal receipt overrode a subsequent closure")
	}
}

func TestRuntimeDailyRefreshOnlyReplacesTheActiveCredentials(t *testing.T) {
	c, server, v, files, run := runtimeFixture(t)
	s, first, ok, err := run.Session()
	if err != nil || !ok {
		t.Fatal(err)
	}
	next := s
	next.RefreshToken, next.AccessToken = "synthetic-rotation", "another-access"
	next.RefreshedAt = s.RefreshedAt.Add(time.Second)
	stamp, err := run.Rotate(c.Token, s, next)
	if err != nil || first == stamp {
		t.Fatal("failed to rotate the live login", err)
	}
	if _, err := run.Rotate(c.Token, s, s); err == nil {
		t.Fatal("accepted a late answer from the same previous login")
	}
	if _, err := run.Rotate("iwc_other", next, s); err == nil {
		t.Fatal("accepted a late answer from another connection")
	}
	for _, change := range []func(*state.Session){
		func(s *state.Session) { s.Isu++ },
		func(s *state.Session) { s.Sid = "other" },
		func(s *state.Session) { s.ExpiresAt = s.ExpiresAt.Add(time.Minute) },
		func(s *state.Session) { s.SSO = &state.SingleSignOn{Value: "synthetic"} },
	} {
		other := next
		change(&other)
		if _, err := run.Rotate(c.Token, next, other); err == nil {
			t.Fatal("accepted a changed identity or extra grant")
		}
	}
	got, seen, ok, err := run.Session()
	if err != nil || !ok || seen != stamp || got != next {
		t.Fatal("wrong session after a late answer")
	}
	if bytes.Contains(readFixture(t, files.SessionPath()), []byte(next.RefreshToken)) {
		t.Fatal("ordinary rotation stored a plaintext login")
	}
	if err := run.Reconcile(t.Context(), c, func() {}); err != nil || v.refreshes != 1 || server.slot.Receipt.Phase != "ACKED" {
		t.Fatal("ordinary rotation lost the pairing", err)
	}
	if _, err := run.Rotate(c.Token, next, next); err == nil {
		t.Fatal("accepted a late rotation after a delivery")
	}
}

func TestRuntimeRejectsForeignOriginAndUnverifiedLocalState(t *testing.T) {
	c, server, v, files, run := runtimeFixture(t)
	for _, target := range []string{config.DefaultBackendURL, "https://other.invalid", config.DevBackendURL + ".example"} {
		c.BaseURL = target
		if err := run.Reconcile(t.Context(), c, func() {}); err == nil || server.reads != 0 {
			t.Fatal("a delivery request reached another origin")
		}
	}
	c.BaseURL = config.DevBackendURL
	if err := run.Reconcile(t.Context(), c.WithToken("iwc_different"), func() {}); err == nil || server.reads != 0 {
		t.Fatal("used a replaced agent token")
	}
	if err := os.Remove(filepath.Join(files.Dir, "session.key")); err != nil {
		t.Fatal(err)
	}
	if err := run.Reconcile(t.Context(), c, func() {}); !errors.Is(err, delivery.ErrQRRequired) || server.reads != 0 || v.opens != 0 {
		t.Fatal("missing key did not require a new QR", err)
	}
	requireAbsent(t, filepath.Join(files.Dir, "session.key"))
}

func TestRuntimeDoesNotEraseALoginOnAnAmbiguousClosure(t *testing.T) {
	for _, mutate := range []func(*backend.ClientMe){
		func(me *backend.ClientMe) { me.Isu++ },
		func(me *backend.ClientMe) { me.Connection.ID = "00000000-0000-4000-8000-000000000608" },
		func(me *backend.ClientMe) { me.Connection.ApprovedAt = me.Connection.ApprovedAt.Add(-time.Minute) },
		func(me *backend.ClientMe) { me.Connection.ItmoGrants = nil },
		func(me *backend.ClientMe) { me.Connection.ItmoStatus = "ok" },
	} {
		c, server, _, files, run := runtimeFixture(t)
		server.slot = backend.AgentDelivery{Receipt: backend.DeliveryReceipt{Phase: "EMPTY"}}
		server.me.Connection.Itmo = nil
		server.me.Connection.ItmoStatus = "closed"
		server.me.Connection.ItmoGrants = []string{}
		mutate(&server.me)
		previous := readFixture(t, files.SessionPath())
		if !errors.Is(run.Reconcile(t.Context(), c, func() {}), delivery.ErrStale) ||
			!bytes.Equal(readFixture(t, files.SessionPath()), previous) {
			t.Fatal("an incomplete or foreign notice erased a login")
		}
	}
}

func TestRuntimePendingRotationKeepsTheOldLoginUntilCancellation(t *testing.T) {
	c, server, v, files, run := runtimeFixture(t)
	v.refreshErr = errors.New("connection dropped after sending the refresh")
	if err := run.Reconcile(t.Context(), c, func() { t.Error("could not ACK") }); err != nil {
		t.Fatal(err)
	}
	active, _, ok, err := run.Session()
	if err != nil || !ok || active.Sid != v.proof.Base.Active.Sid {
		t.Fatal("old session unavailable")
	}
	next := active
	next.RefreshToken = "old-after-rotation"
	if _, err := run.Rotate(c.Token, active, next); err != nil {
		t.Fatal(err)
	}
	reopened := delivery.NewRuntime(files, v, now)
	if err := reopened.Reconcile(t.Context(), c, func() { t.Error("could not ACK") }); err != nil {
		t.Fatal(err)
	}
	if v.refreshes != 1 || len(server.decisions) != 0 {
		t.Fatal("retried an uncertain rotation")
	}
	server.slot.Receipt.Phase, server.slot.Offer = "CANCELLED", nil
	if err := reopened.Reconcile(t.Context(), c, func() {}); err != nil {
		t.Fatal(err)
	}
	after, _, ok, err := reopened.Session()
	if err != nil || !ok || after != next {
		t.Fatal("cancellation lost the active session")
	}
}

func TestRuntimeUnpairSerializesWithDeliveryAndKeepsAPairingThatReplacedIt(t *testing.T) {
	c, server, v, files, run := runtimeFixture(t)
	server.afterPost = func() {
		if err := run.Logout(c.Token, func(state.Session) { t.Error("logout reached the issuer") }); err == nil {
			t.Error("logout raced the acknowledgement")
		}
	}
	if err := run.Reconcile(t.Context(), c, func() {}); err != nil {
		t.Fatal(err)
	}
	if err := run.Logout(c.Token, func(active state.Session) {
		if active != v.fresh {
			t.Fatal("logout targeted the previous login")
		}
		if err := files.SaveToken("iwc_replacement"); err != nil {
			t.Fatal(err)
		}
	}); err == nil {
		t.Fatal("logout removed a concurrent replacement")
	}
	if token, err := files.Token(); err != nil || token != "iwc_replacement" {
		t.Fatal("replacement token missing")
	}
	if err := files.SaveToken(c.Token); err != nil {
		t.Fatal(err)
	}
	if err := run.Logout(c.Token, func(state.Session) {}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{files.TokenPath, files.SessionPath(), filepath.Join(files.Dir, "session.key")} {
		requireAbsent(t, path)
	}
}
