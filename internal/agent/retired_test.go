package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
)

func TestUpgradeDoesNotContactTheOldNotifierOrKeepFriendEvents(t *testing.T) {
	h := newHarness(t, true)
	var contacted atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { contacted.Add(1) }))
	defer external.Close()
	env := map[string]string{
		"IW_STATE_DIR": h.a.Files.Dir, "IW_AGENT_TOKEN_FILE": h.a.Files.TokenPath, "IW_BACKEND_URL": h.b.Srv.URL,
		"IW_FEATURES": "sport,friends", "IW_NOTIFY_NTFY_URL": external.URL,
	}
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	a := Build(cfg, backend.BuildInfo{Version: "test"}, slog.New(slog.NewJSONHandler(h.logs, nil)), h.clock.Now)
	a.ITMO.TokenURL, a.ITMO.BaseURL = h.f.TokenURL(), h.f.Srv.URL
	a.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	h.b.Entries["free"] = "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]"
	old := backend.Event{Seq: 1, ID: "friend:REQUEST_RECEIVED:222222:1", Type: "FRIENDSHIP_EVENT_PAYLOAD",
		Payload: json.RawMessage(`{"event":"REQUEST_RECEIVED","user":{"name":"private-actor"}}`)}
	h.b.Responses = []fake.Response{page(2, old, sportEvent(2, "sport-free:11:1", 9001))}
	if err := a.Run(h.ctx); err != nil {
		t.Fatal(err)
	}
	if contacted.Load() != 0 {
		t.Fatal("old notifier received a request")
	}
	st, err := a.Files.State()
	if err != nil || st.Cursor != 2 || len(st.Sport) != 1 || st.Sport[0].Outcome != "SIGNED_IN" || len(st.Events) != 1 {
		t.Fatal("cursor or sport processing changed")
	}
	b, err := os.ReadFile(a.Files.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-actor", "222222", "FRIENDSHIP_EVENT_PAYLOAD", external.URL} {
		if strings.Contains(string(b)+h.logs.String(), private) {
			t.Fatal("retained or logged retired data")
		}
	}
	flow := a.PairFlow("test", "test", nil)
	if len(flow.Scopes) != 1 || flow.Scopes[0] != "sport" {
		t.Fatal("retired permission requested on a new pairing")
	}
}

func TestFriendsOnlyDoesNotDefaultToSport(t *testing.T) {
	h := newHarness(t, false)
	env := map[string]string{"IW_STATE_DIR": t.TempDir(), "IW_FEATURES": "friends", "IW_BACKEND_URL": h.b.Srv.URL}
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil || len(cfg.Features) > 0 {
		t.Fatal("retired features must be ignored, not converted to sport")
	}
	a := Build(cfg, backend.BuildInfo{Version: "test"}, slog.New(slog.DiscardHandler), h.clock.Now)
	if err := a.PairFlow("test", "test", nil).Pair(t.Context(), false); err == nil || len(h.b.Created) != 0 {
		t.Fatal("paired a feature the owner never enabled")
	}
}
