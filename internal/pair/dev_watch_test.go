package pair_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/pair"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

type syntheticServer struct{ handler http.Handler }

func (s syntheticServer) RoundTrip(req *http.Request) (*http.Response, error) {
	rr := httptest.NewRecorder()
	if req.Body == nil {
		req = req.Clone(req.Context())
		req.Body = http.NoBody
	}
	s.handler.ServeHTTP(rr, req)
	return rr.Result(), nil
}

// Even if CONNECT asked for all three checks, the agent can watch only grants the phone accepted.
func TestWatchConnectClaimAndApprovedSubset(t *testing.T) {
	for _, server := range []string{config.DefaultBackendURL, config.DevBackendURL} {
		t.Run(server, func(t *testing.T) {
			w := newWorld(t)
			w.flow.WatchOrigin = server
			w.flow.Scopes = []string{"sport"}
			w.flow.Origin = server
			w.flow.Backend.BaseURL = server
			w.flow.Backend.HTTP = &http.Client{Transport: syntheticServer{w.b.Srv.Config.Handler}}
			w.flow.ITMO.HTTP = &http.Client{Transport: syntheticServer{w.f.Srv.Config.Handler}}
			w.b.MeData = `{"isu":100001,"connection":{"id":"c1","client":"agent","clientId":"itmo-widgets-agent",
		"itmoStatus":"ok","itmo":{"sid":"sid-new","expiresAt":"2027-01-05T06:00:00Z"},
		"itmoGrants":["itmo:refresh:student-personal-cabinet"],"scopes":[
			{"scope":{"id":"watch:schedule"},"granted":false},
			{"scope":{"id":"watch:marks"},"granted":true},
			{"scope":{"id":"watch:qr"},"granted":false}
		]}}`
			w.phone(t, pair.KindConnect, 100001, false)
			if err := w.flow.Pair(t.Context(), false); err != nil {
				t.Fatalf("fake connect failed: %T", err)
			}
			if len(w.b.Created) != 1 || len(w.b.Created[0]["grants"].([]any)) != 5 {
				t.Fatal("missing watch grants")
			}
			token, err := w.files.Token()
			if err != nil {
				t.Fatal("no synthetic token")
			}
			session, _, ok, err := w.files.Session()
			if err != nil || !ok {
				t.Fatal("no synthetic session")
			}
			kinds, err := w.flow.Backend.WithToken(token).WatchAccess(t.Context(), session.Isu, session.Sid, fake.Now)
			if err != nil || !slices.Equal(kinds, []watch.Kind{watch.Marks, watch.Sheets}) {
				t.Fatal("access did not match the approved subset")
			}
		})
	}
}
