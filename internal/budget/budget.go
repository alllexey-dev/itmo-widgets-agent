// Package budget caps requests per host in the HTTP layer, so no code path can exceed the ITMO budget.
package budget

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// ErrExceeded is returned instead of sending a request over the budget.
var ErrExceeded = errors.New("request budget exceeded")

type watchKey struct{}

// ForWatch marks a source read and any refresh or retry it triggers. Pass the
// context through to HTTP, not a header: the classification stays on this device.
func ForWatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, watchKey{}, true)
}

type bucket struct {
	host  string
	watch bool
}

// Transport allows at most Limit ordinary requests per host within any Window.
// Watcher reads are off unless explicitly allocated a separate allowance.
type Transport struct {
	Base   http.RoundTripper
	Limit  int
	Window time.Duration
	Now    func() time.Time

	watchLimit int
	mu         sync.Mutex
	sent       map[bucket][]time.Time
}

func New(base http.RoundTripper, limit int, window time.Duration, now func() time.Time) *Transport {
	return &Transport{Base: base, Limit: limit, Window: window, Now: now}
}

// NewWithWatch reserves ordinary requests for sport and session maintenance.
// Neither side borrows from the other. The total ceiling is ordinary + watch
// per host per sliding window, regardless of which side arrives first.
func NewWithWatch(base http.RoundTripper, ordinary, watch int, window time.Duration, now func() time.Time) *Transport {
	t := New(base, ordinary, window, now)
	t.watchLimit = watch
	return t
}

func (t *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	watching, _ := r.Context().Value(watchKey{}).(bool)
	if !t.take(bucket{host: r.URL.Host, watch: watching}) {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, ErrExceeded
	}
	return t.Base.RoundTrip(r)
}

func (t *Transport) take(key bucket) bool {
	limit := t.Limit
	if key.watch {
		limit = t.watchLimit
	}
	if limit <= 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sent == nil {
		t.sent = map[bucket][]time.Time{}
	}
	now := t.Now()
	times := t.sent[key]
	i := 0
	for i < len(times) && now.Sub(times[i]) >= t.Window {
		i++
	}
	times = times[i:]
	if len(times) >= limit {
		t.sent[key] = times
		return false
	}
	t.sent[key] = append(times, now)
	return true
}
