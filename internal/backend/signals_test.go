package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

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
		if err != nil || string(raw) != `{"kinds":["qr","schedule","marks","sheets"]}` {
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
	if requests.Load() != 1 {
		t.Fatal("expected one coalesced signal")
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
		nil, {}, {""}, {"Schedule"}, {"sheet"}, {"bars"}, {watch.Marks, "private-value"},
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
