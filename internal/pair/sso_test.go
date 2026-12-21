package pair_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/pair"
)

func identityItem(session, sid string, expiry time.Time) map[string]any {
	payload, _ := json.Marshal(map[string]any{session: sid, "exp": expiry.Unix()})
	return map[string]any{
		"grant": backend.SSOGrantID, "value": "test." + raw.EncodeToString(payload) + ".synthetic",
		"expiresAt": expiry.Format(time.RFC3339),
	}
}

func TestOptionalAgentSSO(t *testing.T) {
	end := fake.Now.Add(24 * time.Hour)
	item := identityItem("sid", "sid-new", end)
	legacy := identityItem("session_state", "sid-new", end)
	bad := identityItem("sid", "sid-new", end)
	bad["expiresAt"] = end.Add(time.Minute).Format(time.RFC3339)
	for _, tt := range []struct {
		name                            string
		items                           []map[string]any
		grant, decline, closed, wantErr bool
	}{
		{name: "off on the phone", items: []map[string]any{testItem()}},
		{name: "on", items: []map[string]any{testItem(), item}, grant: true},
		{name: "legacy session id", items: []map[string]any{legacy, testItem()}, grant: true},
		{name: "not offered", items: []map[string]any{testItem(), item}, grant: true, decline: true, wantErr: true},
		{name: "not approved", items: []map[string]any{testItem(), item}, wantErr: true},
		{name: "missing", items: []map[string]any{testItem()}, grant: true, wantErr: true},
		{name: "duplicate", items: []map[string]any{testItem(), item, item}, grant: true, wantErr: true},
		{name: "wrong login", items: []map[string]any{testItem(), identityItem("sid", "old", end)}, grant: true, wantErr: true},
		{name: "stale", items: []map[string]any{testItem(), identityItem("sid", "sid-new", fake.Now)}, grant: true, wantErr: true},
		{name: "expiry mismatch", items: []map[string]any{testItem(), bad}, grant: true, wantErr: true},
		{name: "closed", items: []map[string]any{testItem(), item}, grant: true, closed: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			w.flow.WatchOrigin = config.DefaultBackendURL
			w.flow.Origin, w.flow.Backend.BaseURL = config.DefaultBackendURL, config.DefaultBackendURL
			w.flow.Backend.HTTP = &http.Client{Transport: syntheticServer{w.b.Srv.Config.Handler}}
			w.flow.ITMO.HTTP = &http.Client{Transport: syntheticServer{w.f.Srv.Config.Handler}}
			w.flow.OfferSSO = !tt.decline
			w.flow.Scopes = []string{"sport"}
			w.items = tt.items
			grants := []string{refreshID}
			if tt.grant {
				grants = []string{backend.SSOGrantID, refreshID}
			}
			status := "none"
			if tt.closed {
				status = "closed"
			}
			data, _ := json.Marshal(grants)
			w.b.MeData = `{"isu":100001,"connection":{"id":"c1","client":"agent","clientId":"itmo-widgets-agent",
				"itmo":{"sid":"sid-new","expiresAt":"2027-01-05T06:00:00Z"},"itmoStatus":"` + status + `","itmoGrants":` + string(data) + `}}`
			w.phone(t, pair.KindConnect, 100001, false)
			err := w.flow.Pair(t.Context(), false)
			if strings.Contains(w.logs.String()+w.out.String(), ".synthetic") {
				t.Fatal("logged SSO")
			}
			for _, g := range w.b.Created[0]["grants"].([]any) {
				if e := g.(map[string]any); e["id"] != refreshID && e["required"] == true {
					t.Fatal("optional grant marked as required")
				}
			}
			if tt.wantErr {
				if !errors.Is(err, pair.ErrBundle) || len(w.f.RefreshTokens) != 0 || w.b.SelfRevokes != 1 {
					t.Fatal("accepted inconsistent approval or contacted the issuer")
				}
				if _, _, ok, err := w.files.Session(); err != nil || ok {
					t.Fatal("stored an inconsistent approval")
				}
				return
			}
			if err != nil {
				t.Fatalf("pair failed: %T", err)
			}
			stored, _, ok, err := w.files.Session()
			if !ok || err != nil || (stored.SSO != nil) != tt.grant {
				t.Fatal("stored grant differs from phone choice")
			}
			if tt.grant {
				data, err := os.ReadFile(w.files.SessionPath())
				if err != nil || bytes.Contains(data, []byte(".synthetic")) || bytes.Contains(data, []byte("refreshToken")) ||
					!stored.SSO.ExpiresAt.Equal(end) || !strings.HasSuffix(stored.SSO.Value, ".synthetic") {
					t.Fatal("login was not protected or lost during refresh")
				}
			}
		})
	}
}
