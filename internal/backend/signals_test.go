package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

func TestBarsRequiresBothGrantsOnTheActiveAgentSession(t *testing.T) {
	const granted = `{"success":true,"data":{"isu":123456,"connection":{
		"id":"c1","client":"agent","clientId":"itmo-widgets-agent","itmoStatus":"ok",
		"itmo":{"sid":"same","expiresAt":"2027-01-01T00:00:00Z"},
		"itmoGrants":["itmo:refresh:student-personal-cabinet","itmo:sso"],
		"scopes":[{"scope":{"id":"watch:marks"},"granted":true},{"scope":{"id":"watch:bars"},"granted":true}]}}}`
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	grades := []watch.Kind{watch.Marks, watch.Sheets}
	for _, tc := range []struct {
		name, from, to string
		want           []watch.Kind
	}{
		{"both", "", "", []watch.Kind{watch.Marks, watch.Sheets, watch.Bars}},
		{"not granted", `"watch:bars"},"granted":true`, `"watch:bars"},"granted":false`, grades},
		{"no SSO", `,"itmo:sso"`, "", grades},
		{"BARS without marks", `"watch:marks"},"granted":true`, `"watch:marks"},"granted":false`, []watch.Kind{watch.Bars}},
		{"no refresh", `"itmo:refresh:student-personal-cabinet",`, "", nil},
		{"account", "123456", "654321", nil},
		{"session", "same", "other", nil},
		{"closed", `"ok"`, `"closed"`, nil},
		{"expired", "2027-01-01", "2026-12-21", nil},
		{"client", "itmo-widgets-agent", "other", nil},
		{"revoked", `"id":"c1"`, `"id":"c1","revokedAt":"2026-12-20T00:00:00Z"`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.RequestURI != "/api/client/me" || r.Header.Get("Cookie") != "" {
					t.Error("unexpected permission check")
				}
				io.WriteString(w, strings.Replace(granted, tc.from, tc.to, 1))
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: "iwc_synthetic"}
			got, err := c.WatchAccess(t.Context(), 123456, "same", now)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v %v, want %v", got, err, tc.want)
			}
		})
	}
}

func TestSignalSendsOnlyKindsWithTheConnection(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.RequestURI != "/api/client/signals" {
			t.Error("unexpected signal route")
		}
		if r.Header.Get("Authorization") != "Bearer iwc_synthetic" || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("X-Client") != "kind=agent" || r.UserAgent() != "test-agent" {
			t.Error("missing signal headers")
		}
		raw, err := io.ReadAll(r.Body)
		want := `{"kinds":["qr","schedule","marks","sheets"]}`
		if requests.Load() == 2 {
			want = `{"kinds":["qr","schedule","marks","sheets","bars"]}`
		}
		if err != nil || string(raw) != want {
			t.Error("unexpected signal body")
		}
		io.WriteString(w, `{"success":true,"data":{}}`)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), UserAgent: "test-agent", XClient: "kind=agent"}
	var send watch.Signal = c.WithToken("iwc_synthetic").Signal
	if err := send(t.Context(), []watch.Kind{watch.QR, watch.Schedule, watch.QR, watch.Marks, watch.Sheets}); err != nil {
		t.Fatal(err)
	}
	if err := send(t.Context(), []watch.Kind{watch.QR, watch.Schedule, watch.Marks, watch.Sheets, watch.Bars}); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatal("expected one coalesced signal per batch")
	}
}

func TestSignalRejectsInvalidBatchesBeforeHTTP(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	if err := c.Signal(t.Context(), []watch.Kind{watch.QR}); err == nil {
		t.Fatal("accepted a signal without a connection")
	}
	c = c.WithToken("iwc_synthetic")
	for _, kinds := range [][]watch.Kind{
		nil, {}, {""}, {"Schedule"}, {"sheet"}, {"BARS"}, {watch.Marks, "private-value"},
		{watch.QR, watch.QR, watch.QR, watch.QR, watch.QR, watch.QR},
	} {
		if err := c.Signal(t.Context(), kinds); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatal("accepted or exposed an invalid signal")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.Signal(ctx, []watch.Kind{watch.Marks}); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation")
	}
	if requests.Load() != 0 {
		t.Fatal("rejected signal reached Backend")
	}
}

func TestSignalErrorsAreSafeAndNeverRetryInTheClient(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		want   string
	}{
		{400, "invalid_request_data", "invalid_request_data"},
		{401, "unauthorized", "unauthorized"},
		{403, "access_denied", "access_denied"},
		{429, "rate_limited", "rate_limited"},
		{500, "private-value", ""},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(tc.status)
				io.WriteString(w, `{"success":false,"error":{"code":"`+tc.code+`","message":"private-value"}}`)
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, Token: "iwc_private-value", HTTP: srv.Client()}
			err := c.Signal(t.Context(), []watch.Kind{watch.Schedule})
			if StatusOf(err) != tc.status || CodeOf(err) != tc.want || strings.Contains(err.Error(), "private-value") {
				t.Fatal("wrong status or sensitive error")
			}
			if requests.Load() != 1 {
				t.Fatal("unexpected retry")
			}
		})
	}
}

func TestSignalDoesNotExposeATransportError(t *testing.T) {
	c := &Client{BaseURL: "://private-value", Token: "iwc_synthetic", HTTP: http.DefaultClient}
	err := c.Signal(t.Context(), []watch.Kind{watch.QR})
	if err == nil || strings.Contains(err.Error(), "private-value") {
		t.Fatal("expected a safe request failure")
	}
}
