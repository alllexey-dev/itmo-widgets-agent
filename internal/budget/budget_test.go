package budget

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestBudgetCeiling(t *testing.T) {
	var served atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served.Add(1) }))
	defer srv.Close()
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer other.Close()

	now := time.Date(2026, 10, 7, 9, 0, 0, 0, time.UTC)
	client := &http.Client{Transport: New(http.DefaultTransport, 60, time.Hour, func() time.Time { return now })}
	get := func(url string) error {
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}

	tests := []struct {
		name    string
		advance time.Duration
		url     string
		wantErr bool
	}{
		{name: "61st request within the hour is refused", url: srv.URL, wantErr: true},
		{name: "another host has its own budget", url: other.URL},
		{name: "still refused 59 minutes later", advance: 59 * time.Minute, url: srv.URL, wantErr: true},
		{name: "allowed once the window slid past the first requests", advance: time.Minute, url: srv.URL},
	}
	for i := 0; i < 60; i++ {
		if err := get(srv.URL); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now = now.Add(tt.advance)
			before := served.Load()
			err := get(tt.url)
			if tt.wantErr {
				if !errors.Is(err, ErrExceeded) {
					t.Fatalf("want ErrExceeded, got %v", err)
				}
				if served.Load() != before {
					t.Fatal("a refused request reached the server")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A synthetic transport avoids open sockets and clock delays in the contention tests.
type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func get(ctx context.Context, tr http.RoundTripper, host string) error {
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	_, err := tr.RoundTrip(req)
	return err
}

func TestWatchOffByDefaultAndSeparatePerHostWindows(t *testing.T) {
	base := testTransport(func(*http.Request) (*http.Response, error) { return &http.Response{StatusCode: 200}, nil })
	start := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	now := start
	clock := func() time.Time { return now }
	sport := t.Context()
	watch := ForWatch(sport)
	tr := New(base, 1, time.Hour, clock)
	check := func(ctx context.Context, host string, want error) {
		t.Helper()
		if err := get(ctx, tr, host); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	check(watch, "a.test", ErrExceeded)
	check(sport, "a.test", nil)
	check(sport, "a.test", ErrExceeded)

	tr = NewWithWatch(base, 1, 2, time.Hour, clock)
	check(watch, "a.test", nil)
	now = start.Add(time.Minute)
	check(watch, "a.test", nil)
	check(watch, "a.test", ErrExceeded)
	check(watch, "b.test", nil)
	check(sport, "a.test", nil)
	check(sport, "a.test", ErrExceeded)
	now = start.Add(time.Hour - time.Nanosecond)
	check(watch, "a.test", ErrExceeded)
	now = start.Add(time.Hour)
	check(watch, "a.test", nil)
	check(watch, "a.test", ErrExceeded)
	check(sport, "a.test", ErrExceeded)
	now = now.Add(time.Minute)
	check(sport, "a.test", nil)
	check(watch, "a.test", nil)
}

func TestConcurrentWatchersNeverSpendSportsReserve(t *testing.T) {
	var served, watched, ordinary atomic.Int32
	base := testTransport(func(*http.Request) (*http.Response, error) {
		served.Add(1)
		return &http.Response{StatusCode: 200}, nil
	})
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	tr := NewWithWatch(base, 60, 60, time.Hour, func() time.Time { return now })
	start := make(chan struct{})
	var wg sync.WaitGroup
	send := func(ctx context.Context, count *atomic.Int32) {
		<-start
		if err := get(ctx, tr, "same.test"); err == nil {
			count.Add(1)
		} else if !errors.Is(err, ErrExceeded) {
			t.Errorf("unexpected request failure: %v", err)
		}
	}
	for range 100 {
		wg.Go(func() { send(ForWatch(t.Context()), &watched) })
		wg.Go(func() { send(t.Context(), &ordinary) })
	}
	close(start)
	wg.Wait()
	if watched.Load() != 60 || ordinary.Load() != 60 || served.Load() != 120 {
		t.Fatalf("watch %d, ordinary %d, sent %d", watched.Load(), ordinary.Load(), served.Load())
	}
}

func TestInFlightWatchDoesNotBlockSport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		base := testTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/watch" {
				close(started)
				<-release
			}
			return &http.Response{StatusCode: 200}, nil
		})
		tr := NewWithWatch(base, 1, 1, time.Hour, time.Now)
		done := make(chan error, 1)
		go func() {
			r := httptest.NewRequestWithContext(ForWatch(t.Context()), http.MethodGet, "https://same.test/watch", nil)
			_, err := tr.RoundTrip(r)
			done <- err
		}()
		<-started
		if err := get(t.Context(), tr, "same.test"); err != nil {
			t.Error(err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}
