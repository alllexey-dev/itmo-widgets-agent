package bars_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/bars"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
)

func TestAuthorizationRequiresTheExactCallbackAndFreshState(t *testing.T) {
	for name, replace := range map[string]func(string) string{
		"wrong host":      func(s string) string { return strings.Replace(s, barsHost, barsHost+".invalid", 1) },
		"userinfo":        func(s string) string { return strings.Replace(s, barsHost, "user@"+barsHost, 1) },
		"wrong path":      func(s string) string { return strings.Replace(s, "/rest/", "/backend/rest/", 1) },
		"missing state":   func(s string) string { return callback + "?code=private" },
		"wrong state":     func(s string) string { return strings.Replace(s, "state=", "state=x", 1) },
		"duplicate state": func(s string) string { return s + "&s%74ate=x" },
		"duplicate code":  func(s string) string { return s + "&code=second" },
		"bad issuer":      func(s string) string { return strings.Replace(s, "iss=", "iss=x", 1) },
		"fragment":        func(s string) string { return s + "#" },
		"malformed value": func(s string) string { return s + "&x=%" },
		"missing code":    func(s string) string { return strings.Replace(s, "private-code", "", 1) },
		"error":           func(s string) string { return s + "&error=private" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.customize = func(_ *http.Request, w *httptest.ResponseRecorder, _ *string) {
				w.Header().Set("Location", replace(w.Header().Get("Location")))
			}
			unavailable(t, f.reader())
			if len(f.queries) != 1 {
				t.Fatal("sent a request after rejecting the callback")
			}
		})
	}
}

func TestJournalNeverUsesAnUntrustedEndpoint(t *testing.T) {
	for i, value := range []string{"a/../b", "//foreign.invalid", "a%2fb", "q?name=x", "a#frag", "a;b", "a\\\\b", "a/./b"} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			f := newFixture(t)
			f.customize = func(req *http.Request, _ *httptest.ResponseRecorder, body *string) {
				if req.URL.Path == groups {
					*body = strings.Replace(*body, "a/b", value, 1)
				}
			}
			unavailable(t, f.reader())
			if len(f.journals) != 0 {
				t.Fatal("unsafe journal path accepted")
			}
		})
	}
}

func TestSessionRotationStaysInMemoryAndDoesNotCrossReset(t *testing.T) {
	f := newFixture(t)
	r := f.reader()
	check(t, r, false)
	f.cookie = rotation
	reject := true
	f.customize = func(req *http.Request, rec *httptest.ResponseRecorder, _ *string) {
		if req.URL.Path == user && reject {
			reject = false
			rec.Code = http.StatusUnauthorized
		}
	}
	f.score++
	check(t, r, true)
	if reject || len(f.journals) != 2 {
		t.Fatal("expired BARS session not renewed")
	}
	r.Reset()
	f.cookie = identity
	f.score++
	check(t, r, false)
}

func TestIneligibleReaderDoesNotMakeAnyRequests(t *testing.T) {
	f := newFixture(t)
	now := func() time.Time { return f.now }
	tr := budget.NewWithWatch(inMemory(f.send), 0, 60, time.Hour, now)
	for _, id := range []string{"", "\r\nX: y", "a;b", "a b", "a,b", strings.Repeat("x", 16385)} {
		unavailable(t, bars.New(tr, now, 123456, id, f.now.Add(time.Hour)))
	}
	unavailable(t, bars.New(inMemory(f.send), now, 123456, identity, f.now.Add(time.Hour)))
	unavailable(t, bars.New(tr, now, 123456, identity, f.now))
	unavailable(t, bars.New(tr, now, -1, identity, f.now.Add(time.Hour)))
	if len(f.queries) != 0 {
		t.Fatal("unexpected network activity")
	}
}

func TestWatchBudgetOnlyAndNoLeakedTransportError(t *testing.T) {
	f := newFixture(t)
	now := func() time.Time { return f.now }
	tr := budget.NewWithWatch(inMemory(f.send), 90, 1, time.Hour, now)
	r := bars.New(tr, now, 123456, identity, f.now.Add(time.Hour))
	if changed, err := r.Check(t.Context(), 2025, 2); !errors.Is(err, budget.ErrExceeded) || changed || len(f.queries) != 2 {
		t.Fatal("did not stop at the watcher budget")
	}
	tr = budget.NewWithWatch(inMemory(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("private " + req.URL.String() + req.Header.Get("Cookie"))
	}), 90, 1, time.Hour, now)
	unavailable(t, bars.New(tr, now, 123456, identity, f.now.Add(time.Hour)))
}

func TestRedirectAndBadLoginRepliesAreTerminal(t *testing.T) {
	for _, path := range []string{login, user, subjects, groups} {
		t.Run(path, func(t *testing.T) {
			f := newFixture(t)
			f.customize = func(req *http.Request, w *httptest.ResponseRecorder, _ *string) {
				if req.URL.Path == path {
					w.Code = 307
					w.Header().Set("Location", "https://foreign.invalid/")
				}
			}
			unavailable(t, f.reader())
			if f.queries[len(f.queries)-1] != path {
				t.Fatal("followed a redirect")
			}
		})
	}
	for i, header := range []string{"", "Basic private-credentials", "Bearer x", "Bearer invalid\r\nX: private"} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			f := newFixture(t)
			f.customize = func(req *http.Request, w *httptest.ResponseRecorder, _ *string) {
				if req.URL.Path == login {
					w.Header().Set("Authorization", header)
				}
			}
			unavailable(t, f.reader())
			if len(f.queries) != 2 {
				t.Fatal("accepted malformed BARS permission")
			}
		})
	}
}

func TestBodyAndExpiryLimitsCoverTheEntireObservation(t *testing.T) {
	f := newFixture(t)
	f.customize = func(req *http.Request, _ *httptest.ResponseRecorder, body *string) {
		if req.URL.Path == user || req.URL.Path == subjects {
			*body += strings.Repeat(" ", 2<<20)
		}
	}
	unavailable(t, f.reader())
	if len(f.journals) != 0 {
		t.Fatal("ignored aggregate body size")
	}
	f = newFixture(t)
	r := f.reader()
	f.customize = func(req *http.Request, _ *httptest.ResponseRecorder, _ *string) {
		if req.URL.Path == user {
			f.now = f.now.Add(24 * time.Hour)
		}
	}
	unavailable(t, r)
	unavailable(t, r)
	if len(f.queries) != 3 {
		t.Fatal("issued a request after SSO expiry")
	}
}
