package itmo_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

const (
	watchAccess = "synthetic-reader-access"
	programs    = `{"error_code":0,"result":[
		{"main_plan":51,"semesters":[{"study_year":"2026/2027","semester":3},{"study_year":"2026/2027","semester":4}]},
		{"main_plan":52,"semesters":[{"study_year":"2026/2027","semester":1}]}]}`
	subjects  = `{"error_code":0,"result":[{"est_id":61,"current_score":72.5,"rate":" 4/C "}]}`
	passReply = `{"response":{"qr_hex":"001122aAbB"}}`
)

var watchNow = time.Date(2026, 12, 31, 21, 0, 0, 0, time.UTC)

// Record the real request shape without opening a socket or resolving any host.
type watchHandler func(http.ResponseWriter, *http.Request)

func (h watchHandler) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec.Result(), nil
}

func watchClient(t *testing.T, allowance int, handler watchHandler) *itmo.Client {
	t.Helper()
	now := func() time.Time { return watchNow }
	jar, _ := cookiejar.New(nil)
	for _, host := range []string{"my.itmo.ru", "qr.itmo.su"} {
		jar.SetCookies(&url.URL{Scheme: "https", Host: host}, []*http.Cookie{{Name: "private", Value: "synthetic-cookie"}})
	}
	c := &itmo.Client{
		HTTP:    &http.Client{Transport: budget.NewWithWatch(handler, 1, allowance, time.Hour, now), Jar: jar},
		BaseURL: itmo.DefaultBaseURL, TokenURL: "https://identity.invalid/token", Now: now, UserAgent: "synthetic-agent",
		Save: func(state.Session, state.Session) error { t.Error("watcher tried to save a session"); return nil },
	}
	c.SetSession(&state.Session{
		Isu: 123456, Sid: "synthetic-session", ExpiresAt: watchNow.Add(48 * time.Hour),
		AccessToken: watchAccess, AccessExpiresAt: watchNow.Add(15 * time.Minute),
		RefreshToken: "synthetic-refresh", RefreshExpiresAt: watchNow.Add(time.Hour),
	})
	return c
}

func snapshot(t *testing.T, c *itmo.Client) *itmo.Reader {
	t.Helper()
	reader, err := c.WatchReader()
	if err != nil || reader == nil {
		t.Fatalf("no reader: %T", err)
	}
	return reader
}

func TestWatchReaderFixedOriginsAndProjections(t *testing.T) {
	var seen []string
	c := watchClient(t, 4, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.User != nil || r.Body != nil ||
			r.Header.Get("Authorization") != "Bearer "+watchAccess || r.Header.Get("Cookie") != "" ||
			r.Header.Get("Accept-Language") != "ru" || r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "synthetic-agent" {
			t.Error("unexpected watch request metadata")
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Error("request has no deadline")
		}
		seen = append(seen, r.URL.Host+r.URL.Path)
		switch r.URL.Path {
		case "/api/schedule/schedule/personal":
			q := r.URL.Query()
			if len(q) != 2 || q.Get("date_start") != "2027-01-01" || q.Get("date_end") != "2027-01-02" {
				t.Error("wrong inclusive Moscow dates")
			}
			fmt.Fprint(w, `{"code":0,"data":[{"date":"2027-01-01","lessons":[]},{"date":"2027-01-02","lessons":[
			{"flow_type_id":3},{"flow_type_id":2,"pair_id":12,"subject_id":71,"work_type_id":4,"flow_id":5,
			 "format_id":1,"time_start":"08:20","time_end":"09:50"}]}]}`)
		case "/api/record_book/specializations":
			fmt.Fprint(w, programs)
		case "/api/record_book/51/3", "/api/record_book/52/1":
			fmt.Fprint(w, subjects)
		case "/v1/user/pass":
			fmt.Fprint(w, passReply)
		default:
			t.Error("unexpected route")
		}
		if r.URL.Path != "/api/schedule/schedule/personal" && r.URL.RawQuery != "" {
			t.Error("unexpected query")
		}
	})
	r := snapshot(t, c)
	// Rotation is owned by the main loop, not the reader.
	c.Session().AccessToken = "new-token"
	c.SetSession(nil)
	c.UserAgent = "different"
	source := watch.Sources{Schedule: r.Schedule, Marks: r.Marks, QR: r.Pass}
	lessons, err := source.Schedule(t.Context(), watchNow, watchNow.AddDate(0, 0, 2))
	if err != nil || len(lessons) != 1 || lessons[0].PairID != 12 {
		t.Fatal("bad schedule projection")
	}
	marks, err := source.Marks(t.Context(), 2026, 1)
	if err != nil || len(marks) != 2 || marks[0].Semester != 3 || marks[1].ProgramID != 52 || marks[1].Rate != "4/C" {
		t.Fatal("bad marks projection")
	}
	if code, err := source.QR(t.Context()); err != nil || code != "001122aAbB" {
		t.Fatal("bad pass projection")
	}
	if !slices.Equal(seen, []string{
		"my.itmo.ru/api/schedule/schedule/personal", "my.itmo.ru/api/record_book/specializations",
		"my.itmo.ru/api/record_book/51/3", "my.itmo.ru/api/record_book/52/1", "qr.itmo.su/v1/user/pass",
	}) {
		t.Fatal("unexpected endpoints, refresh or retries")
	}
}

func TestWatchReaderRequiresAReadySessionAndWatchBudget(t *testing.T) {
	for _, invalidate := range []func(*itmo.Client){
		func(c *itmo.Client) { c.SetSession(nil) },
		func(c *itmo.Client) { c.Session().AccessToken = "" },
		func(c *itmo.Client) { c.Session().AccessExpiresAt = watchNow.Add(30 * time.Second) },
		func(c *itmo.Client) { c.Session().ExpiresAt = watchNow },
		func(c *itmo.Client) { c.Session().RefreshExpiresAt = watchNow },
		func(c *itmo.Client) { c.Session().Sid = "" },
		func(c *itmo.Client) { c.BaseURL = "https://other.invalid" },
		func(c *itmo.Client) { c.HTTP.Transport = c.HTTP.Transport.(*budget.Transport).Base },
	} {
		c := watchClient(t, 1, func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected request") })
		invalidate(c)
		if r, err := c.WatchReader(); r != nil || err == nil {
			t.Fatal("created a reader without a safe session")
		}
	}
	c := watchClient(t, 0, func(http.ResponseWriter, *http.Request) { t.Fatal("spent the sport reserve") })
	if _, err := snapshot(t, c).Pass(t.Context()); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("wrong budget failure: %T", err)
	}
}

func TestWatchReaderChecksBeforeIssuingEachRequest(t *testing.T) {
	now := watchNow
	c := watchClient(t, 6, func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected request") })
	c.Now = func() time.Time { return now }
	r := snapshot(t, c)
	if _, err := r.Schedule(t.Context(), now, now.AddDate(0, 0, 9)); err == nil {
		t.Fatal("accepted oversized window")
	}
	if _, err := r.Marks(t.Context(), 2026, 3); err == nil {
		t.Fatal("accepted invalid half-year")
	}
	now = now.Add(15 * time.Minute)
	if _, err := r.Pass(t.Context()); !errors.Is(err, itmo.ErrNoSession) {
		t.Fatal("used expired snapshot")
	}
}

func TestWatchReaderPartialMarksNeverEscape(t *testing.T) {
	for _, tt := range []struct {
		mode             string
		allowance, calls int
		want             error
	}{
		{"budget", 2, 2, budget.ErrExceeded},
		{"expiry", 4, 2, itmo.ErrNoSession},
		{"cancel", 4, 2, context.Canceled},
		{"incomplete", 4, 3, nil},
		{"aggregate byte limit", 4, 3, nil},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			now := watchNow
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			c := watchClient(t, tt.allowance, func(w http.ResponseWriter, r *http.Request) {
				calls++
				switch calls {
				case 1:
					fmt.Fprint(w, programs)
				case 2:
					fmt.Fprint(w, subjects)
					switch tt.mode {
					case "expiry":
						now = now.Add(16 * time.Minute)
					case "cancel":
						cancel()
					case "aggregate byte limit":
						fmt.Fprint(w, strings.Repeat(" ", 2<<20))
					}
				case 3:
					if tt.mode == "aggregate byte limit" {
						fmt.Fprint(w, subjects, strings.Repeat(" ", 2<<20))
					} else {
						fmt.Fprint(w, `{"error_code":0,"result":[]}`)
					}
				default:
					t.Error("unexpected extra request")
				}
			})
			c.Now = func() time.Time { return now }
			rows, err := snapshot(t, c).Marks(ctx, 2026, 1)
			if err == nil || rows != nil {
				t.Fatal("accepted a partial recordbook")
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("wrong failure: %T", err)
			}
			if calls != tt.calls {
				t.Errorf("got %d requests", calls)
			}
		})
	}
}

type failingWatchTransport struct{}

func (failingWatchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return nil, errors.New("private-response " + req.Header.Get("Authorization"))
}

func TestWatchReaderTransportErrorCannotDiscloseCredentials(t *testing.T) {
	c := watchClient(t, 1, func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected request") })
	c.HTTP.Transport = budget.NewWithWatch(failingWatchTransport{}, 1, 1, time.Hour, c.Now)
	_, err := snapshot(t, c).Pass(t.Context())
	if err == nil || errors.Unwrap(err) != nil || strings.Contains(err.Error(), watchAccess) ||
		strings.Contains(err.Error(), "private-response") || strings.Contains(err.Error(), "/v1/user/pass") {
		t.Fatal("transport failure was not sanitized")
	}
}

func TestWatchReaderRejectionsAreRedactedAndNeverRetried(t *testing.T) {
	for _, mode := range []string{"401", "redirect", "malformed", "oversize", "truncated", "partial"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			c := watchClient(t, 4, func(w http.ResponseWriter, r *http.Request) {
				calls++
				switch mode {
				case "401":
					w.WriteHeader(401)
				case "redirect":
					w.Header().Set("Location", "https://identity.invalid/private-response")
					w.WriteHeader(307)
				case "malformed":
					fmt.Fprint(w, `{"response":{"qr_hex":"private-response"}}`)
					return
				case "oversize":
					fmt.Fprint(w, passReply, strings.Repeat(" ", 4<<20))
					return
				case "truncated":
					w.Header().Set("Content-Length", "100")
					fmt.Fprint(w, passReply)
					return
				case "partial":
					w.WriteHeader(206)
					fmt.Fprint(w, passReply)
					return
				}
				fmt.Fprint(w, "private-response")
			})
			r := snapshot(t, c)
			code, err := r.Pass(t.Context())
			if calls != 1 || err == nil || code != "" || c.Session().AccessToken != watchAccess {
				t.Fatal("watcher followed redirect, retried, mutated the session or accepted an incomplete response")
			}
			var logs strings.Builder
			slog.New(slog.NewJSONHandler(&logs, nil)).Info("test", "reader", r, "failure", err)
			encoded, _ := json.Marshal(r)
			text := fmt.Sprintf("%v %+v %#v %v %s", r, *r, r, err, encoded) + logs.String()
			for _, private := range []string{watchAccess, "synthetic-refresh", "synthetic-session", "private-response", "/v1/user/pass"} {
				if strings.Contains(text, private) {
					t.Fatal("reader or failure disclosed private information")
				}
			}
		})
	}
}

func TestWatchReaderDoesNotBlockSportOrUseTheRotatedSession(t *testing.T) {
	arrived := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := watchClient(t, 1, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/schedule/schedule/personal":
			close(arrived)
			<-r.Context().Done()
		case "/api/sport/sign/chosen":
			if r.Header.Get("Authorization") != "Bearer rotated" {
				t.Error("sport used an old access token")
			}
			fmt.Fprint(w, `{"error_code":0,"result":[]}`)
		default:
			t.Error("unexpected route")
		}
	})
	r := snapshot(t, c)
	done := make(chan error, 1)
	go func() { _, err := r.Schedule(ctx, watchNow, watchNow.AddDate(0, 0, 1)); done <- err }()
	select {
	case <-arrived:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not start")
	}
	c.Session().AccessToken = "rotated"
	sport := make(chan error, 1)
	go func() { _, err := c.Chosen(t.Context()); sport <- err }()
	select {
	case err := <-sport:
		if err != nil {
			t.Fatalf("sport failed: %T", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watcher blocked sport")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("wrong cancellation: %T", err)
	}
}
