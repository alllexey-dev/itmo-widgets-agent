package sheetcsv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
)

const (
	sheet  = "synthetic_worksheet-42"
	export = "/spreadsheets/d/" + sheet + "/export"
	shard  = "https://doc-a1-b2-sheets.googleusercontent.com/export/signed"
	csv    = "ID,Result\n123456,42\n"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func reply(status int, contentType, data string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, ContentLength: -1, Body: io.NopCloser(strings.NewReader(data))}
}
func redirectTo(location string) *http.Response {
	resp := reply(302, "text/html", "")
	resp.Header.Set("Location", location)
	return resp
}

func TestFixedExportAndAnonymousRedirects(t *testing.T) {
	// All requests terminate at a local fake. Capture the effective request after
	// budget admission, and only then substitute the local dial target.
	var hops atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.TLS == nil || r.Header.Get("Accept") != "text/csv" ||
			r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("Cookie") != "" ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
			t.Error("not an anonymous CSV GET")
		}
		w.Header().Set("Set-Cookie", "private=synthetic")
		switch hops.Add(1) {
		case 1:
			if r.Host != docsHost || r.RequestURI != export+"?format=csv&gid=42" {
				t.Error("wrong initial URL")
			}
			w.Header().Set("Location", "?format=csv&gid=42&confirm=yes")
			w.WriteHeader(303)
		case 2:
			if r.Host != docsHost || r.URL.Path != export {
				t.Error("changed export path")
			}
			w.Header().Set("Location", shard)
			w.WriteHeader(307)
		case 3:
			if "https://"+r.Host+r.URL.Path != shard {
				t.Error("wrong shard")
			}
			w.Header().Set("Content-Type", "text/csv; charset=UTF-8")
			io.WriteString(w, csv)
		default:
			t.Error("extra hop")
		}
	}))
	defer srv.Close()
	local, _ := url.Parse(srv.URL)
	tr := srv.Client().Transport
	reader := newReader(roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != req.Host || req.URL.Scheme != "https" || req.URL.User != nil {
			t.Error("wrong TLS authority")
		}
		actual := req.Clone(req.Context())
		actual.URL.Host = local.Host
		return tr.RoundTrip(actual)
	}), time.Now)
	stream, err := reader.OpenCSV(t.Context(), sheet, 42)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(stream)
	if err != nil || string(got) != csv || stream.Close() != nil || hops.Load() != 3 {
		t.Fatal("unexpected CSV")
	}
}

func TestBadInputAndCancelledCallsSpendNothing(t *testing.T) {
	r := newReader(roundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected transport call")
		return nil, nil
	}), time.Now)
	for _, id := range []string{"", strings.Repeat("x", 19), strings.Repeat("x", 129), sheet + "/edit", sheet + "?", sheet + "%2f", "https://example.invalid/"} {
		if _, err := r.OpenCSV(t.Context(), id, 0); err != ErrUnavailable {
			t.Fatal("bad ID")
		}
	}
	for _, gid := range []int64{-1, 1000000000000} {
		if _, err := r.OpenCSV(t.Context(), sheet, gid); err != ErrUnavailable {
			t.Fatal("bad gid")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.OpenCSV(ctx, sheet, 0); err != context.Canceled {
		t.Fatal("cancelled call")
	}
}

func TestUnsafeRedirectsNeverReachAnotherHop(t *testing.T) {
	for i, location := range []string{"", "%zz", "http://docs.google.com" + export + "?format=csv&gid=42",
		"https://accounts.google.com/ServiceLogin", "https://docs.google.com.evil.invalid" + export,
		"https://user:secret@docs.google.com" + export + "?format=csv&gid=42",
		export + "?format=html&gid=42", export + "?format=csv&gid=1", export + "?format=csv&gid=42&gid=1",
		"/spreadsheets/d/other/export?format=csv&gid=42", shard + "#private", shard + "/ServiceLogin",
		"https://doc-x-sheets.googleusercontent.com:443/export/private",
		"https://doc-x-sheets.googleusercontent.com.evil.invalid/export/private",
		"https://doc-x-sheets.googleusercontent.com/other/private",
		"https://doc-x-sheets.googleusercontent.com/export/%2e%2e/signin",
		"https://doc-x-sheets.googleusercontent.com/export/%2e%2e",
	} {
		hops := 0
		r := newReader(roundTrip(func(*http.Request) (*http.Response, error) {
			hops++
			return redirectTo(location), nil
		}), time.Now)
		stream, err := r.OpenCSV(t.Context(), sheet, 42)
		if hops != 1 || err != ErrUnavailable || stream != nil {
			t.Fatalf("redirect case %d", i)
		}
	}
}

func TestOnlySuccessfulCSV(t *testing.T) {
	cases := []*http.Response{
		reply(206, "text/csv", csv), reply(403, "text/csv", csv), reply(200, "text/html", csv),
		reply(200, "text/plain", csv), reply(200, "application/octet-stream", csv),
		reply(200, "text/csv; charset=UTF-16", csv), reply(200, "text/csv", "\ufeff \n<!DOCTYPE html>ServiceLogin"),
		reply(200, "text/csv", " ServiceLogin"), reply(200, "text/csv", "  \ufeff <html>"),
		reply(200, "text/csv", "<html>private"), reply(200, "text/csv", "\x00bad"), reply(200, "text/csv", ""),
	}
	for i, resp := range cases {
		r := newReader(roundTrip(func(*http.Request) (*http.Response, error) { return resp, nil }), time.Now)
		if stream, err := r.OpenCSV(t.Context(), sheet, 0); stream != nil || err != ErrUnavailable {
			t.Fatalf("case %d", i)
		}
	}
}

func TestSizeIncludesStreamAndReportsOverflow(t *testing.T) {
	for _, extra := range []int{0, 1, 8192} {
		data := csv + strings.Repeat("a", maxBytes-len(csv)+extra)
		r := newReader(roundTrip(func(*http.Request) (*http.Response, error) { return reply(200, "text/csv", data), nil }), time.Now)
		stream, err := r.OpenCSV(t.Context(), sheet, 0)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, stream)
		if n != maxBytes || (extra == 0 && err != nil) || (extra != 0 && err != ErrTooLarge) {
			t.Fatalf("extra %d: %d bytes, %v", extra, n, err)
		}
		stream.Close()
	}
	r := newReader(roundTrip(func(*http.Request) (*http.Response, error) {
		resp := reply(200, "text/csv", "")
		resp.ContentLength = maxBytes + 1
		return resp, nil
	}), time.Now)
	if _, err := r.OpenCSV(t.Context(), sheet, 0); err != ErrTooLarge {
		t.Fatal("ignored content length")
	}
}

func TestOneSlidingBudgetForAllShardsAndTabs(t *testing.T) {
	now := time.Unix(0, 0)
	var calls atomic.Int32
	r := newReader(roundTrip(func(req *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if req.Host == docsHost {
			return redirectTo(fmt.Sprintf("https://doc-%d-sheets.googleusercontent.com/export/synthetic", n)), nil
		}
		return reply(200, "text/csv", csv), nil
	}), func() time.Time { return now })
	for i := range 30 {
		stream, err := r.OpenCSV(t.Context(), sheet, int64(i))
		if err != nil {
			t.Fatal(err)
		}
		stream.Close()
	}
	now = now.Add(time.Hour - time.Nanosecond)
	if _, err := r.OpenCSV(t.Context(), sheet, 1); !errors.Is(err, budget.ErrExceeded) || calls.Load() != 60 {
		t.Fatal("per-shard bypass")
	}
	now = now.Add(time.Nanosecond)
	stream, err := r.OpenCSV(t.Context(), sheet, 999999999999)
	if err != nil {
		t.Fatal(err)
	}
	stream.Close()
}

func TestConcurrentRedirectLoopsStopAtBothLimits(t *testing.T) {
	var calls atomic.Int32
	r := newReader(roundTrip(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return redirectTo(shard), nil
	}), time.Now)
	if _, err := r.OpenCSV(t.Context(), sheet, 0); err != ErrUnavailable || calls.Load() != maxRedirects+1 {
		t.Fatal("wrong hop limit")
	}
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			_, err := r.OpenCSV(t.Context(), sheet, 0)
			if err != ErrUnavailable && err != budget.ErrExceeded {
				t.Error("unexpected error")
			}
		})
	}
	wg.Wait()
	if calls.Load() != 60 {
		t.Fatal("wrong concurrent budget")
	}
}

func TestOneDeadlineAcrossRedirectAndBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		input, output := io.Pipe()
		defer output.Close()
		go func() { _, _ = io.WriteString(output, strings.Repeat("a,", 512)) }()
		r := newReader(roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.Host == docsHost {
				time.Sleep(7 * time.Second)
				return redirectTo(shard), nil
			}
			resp := reply(200, "text/csv", "")
			resp.Body = input
			return resp, nil
		}), time.Now)
		stream, err := r.OpenCSV(t.Context(), sheet, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, stream)
		if err != context.DeadlineExceeded || time.Since(started) != timeout {
			t.Fatal("body did not share the redirect deadline")
		}
		stream.Close()
	})
}

func TestCancellationAndEarlyCloseStopBodyAndTransport(t *testing.T) {
	for _, early := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			input, output := io.Pipe()
			defer output.Close()
			go func() { _, _ = io.WriteString(output, strings.Repeat("a,", 512)) }()
			var request context.Context
			r := newReader(roundTrip(func(req *http.Request) (*http.Response, error) {
				request = req.Context()
				resp := reply(200, "text/csv", "")
				resp.Body = input
				return resp, nil
			}), time.Now)
			stream, err := r.OpenCSV(ctx, sheet, 0)
			if err != nil {
				t.Fatal(err)
			}
			if early {
				if stream.Close() != nil || stream.Close() != nil {
					t.Fatal("early close")
				}
			} else {
				cancel()
				synctest.Wait()
				if _, err := stream.Read(make([]byte, 1)); err != context.Canceled {
					t.Fatal("read after cancellation")
				}
				stream.Close()
			}
			if request.Err() != context.Canceled {
				t.Fatal("request still alive")
			}
			if _, err := output.Write([]byte("x")); err == nil {
				t.Fatal("body not closed")
			}
		})
	}
}

type failingBody struct {
	io.Reader
	err error
}

func (b failingBody) Close() error { return b.err }
func (b failingBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		return n, b.err
	}
	return n, err
}

func TestRequestReadAndCloseErrorsNeverExposeURLsOrBody(t *testing.T) {
	private := errors.New("https://docs.google.com/" + sheet + "/private-data")
	r := newReader(roundTrip(func(*http.Request) (*http.Response, error) { return nil, private }), time.Now)
	if _, err := r.OpenCSV(t.Context(), sheet, 0); err != ErrUnavailable {
		t.Fatal("raw transport error")
	}
	r = newReader(roundTrip(func(*http.Request) (*http.Response, error) {
		resp := reply(200, "text/csv", "")
		resp.Body = failingBody{strings.NewReader(strings.Repeat(csv, 100)), private}
		return resp, nil
	}), time.Now)
	stream, err := r.OpenCSV(t.Context(), sheet, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, stream); err != ErrUnavailable {
		t.Fatal("raw body error")
	}
	if stream.Close() != ErrUnavailable {
		t.Fatal("raw close error")
	}
}
