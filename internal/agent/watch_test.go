package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

const (
	sheet         = "test_sheet-ID_1234567890"
	sheetSelector = `[{"sheetId":"test_sheet-ID_1234567890","cells":[{"gid":42,"column":1,"headerHash":"7ff7fc9b628221a3382cc4182e75e05dac7d0c37bdd100101986b601b6522379"}]}]`
	gradeGrant    = `{"scope":{"id":"watch:marks"},"granted":true}`
	passGrant     = `{"scope":{"id":"watch:qr"},"granted":true}`
)

type watchTransport func(*http.Request) (int, string)

func (f watchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	code, body := f(req)
	rec := httptest.NewRecorder()
	rec.WriteHeader(code)
	_, _ = io.WriteString(rec, body)
	return rec.Result(), nil
}

type watchWorld struct {
	mu                                    sync.Mutex
	a                                     *Agent
	s                                     state.Session
	now                                   func() time.Time
	allowed, owner, plans, csv            string
	status                                int
	calls, downloads, upstream, refreshes int
	sent                                  []string
}

// Publish a new fixture before advancing the synthetic timer. A timer by
// itself does not synchronize the goroutines for the race detector.
func (w *watchWorld) next(d time.Duration, change func()) {
	w.mu.Lock()
	change()
	w.mu.Unlock()
	time.Sleep(d)
	synctest.Wait()
}

func setupWatch(t *testing.T) *watchWorld {
	t.Helper()
	dir := t.TempDir()
	epoch := time.Now()
	now := func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC).Add(time.Since(epoch)) }
	a := Build(config.Config{BackendURL: "https://backend.invalid", TokenFile: filepath.Join(dir, "agent-token"), StateDir: dir},
		backend.BuildInfo{Version: "test"}, slog.New(slog.DiscardHandler), now)
	session := state.Session{Isu: 123456, Sid: "synthetic-sid", ExpiresAt: now().Add(24 * time.Hour), RefreshToken: "synthetic-refresh", RefreshExpiresAt: now().Add(3 * time.Hour),
		AccessToken: "synthetic-access", AccessExpiresAt: now().Add(2 * time.Hour), RefreshedAt: now()}
	w := &watchWorld{a: a, s: session, now: now, owner: "123456", allowed: gradeGrant, plans: sheetSelector, csv: "ИСУ,Итог зачет,Другое\n123456,71,21", status: 200}
	if err := a.Files.SaveToken("iwc_synthetic"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Files.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	a.Backend.Token = "iwc_synthetic"
	a.Backend.HTTP = &http.Client{Transport: watchTransport(func(req *http.Request) (int, string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if req.Header.Get("Authorization") != "Bearer iwc_synthetic" {
			t.Error("wrong agent token")
		}
		switch req.URL.Path {
		case "/api/client/me":
			w.calls++
			if w.status != 200 {
				return w.status, `{"success":false,"error":{"code":"access_denied"}}`
			}
			data := fmt.Sprintf(`{"isu":%s,"connection":{"id":"connection-one","client":"agent","clientId":"itmo-widgets-agent","itmoStatus":"ok","itmoGrants":["itmo:refresh:student-personal-cabinet"],"itmo":{"sid":"synthetic-sid","expiresAt":"2026-12-20T10:00:00Z"},"scopes":[%s]}}`, w.owner, w.allowed)
			return 200, `{"success":true,"data":` + data + "}"
		case "/api/client/sheets":
			return 200, `{"success":true,"data":` + w.plans + "}"
		case "/api/client/signals":
			data, _ := io.ReadAll(req.Body)
			w.sent = append(w.sent, string(data))
			return 200, `{"success":true,"data":{}}`
		}
		t.Error("unexpected Backend request")
		return 404, ""
	})}
	a.ITMO.HTTP.Transport = budget.NewWithWatch(watchTransport(func(req *http.Request) (int, string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if req.URL.Host == "id.itmo.ru" {
			w.refreshes++
			return 200, `{"access_token":"synthetic-new","refresh_token":"synthetic-next","id_token":"synthetic-id","expires_in":3600,"refresh_expires_in":7200}`
		}
		w.upstream++
		if req.Method != "GET" || !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer synthetic-") {
			t.Error("unexpected ITMO request")
		}
		switch req.URL.Path {
		case "/api/record_book/specializations":
			return 200, `{"error_code":0,"result":[{"main_plan":51,"semesters":[{"study_year":"2026/2027","semester":3},{"study_year":"2026/2027","semester":4}]}]}`
		case "/api/record_book/51/3":
			return 200, `{"error_code":0,"result":[{"est_id":61,"current_score":72.5,"rate":" 4/C "}]}`
		case "/v1/user/pass":
			return 200, `{"response":{"qr_hex":"001122aAbB"}}`
		}
		t.Error("unexpected ITMO route")
		return 404, ""
	}), 1, 60, time.Hour, now)
	a.openCSV = func(ctx context.Context, id string, gid int64) (io.ReadCloser, error) {
		if ctx.Err() != nil || id != sheet || gid != 42 {
			t.Error("unexpected sheet selector")
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.downloads++
		return io.NopCloser(strings.NewReader(w.csv)), nil
	}
	a.checkSession(t.Context())
	return w
}

// Every request, including the ITMO reader and the sheet projection, is
// intercepted by an in-memory transport. No network listener or credentials.
func TestOneGradeGrantRefreshesOnlySelectedInputsAndSurvivesRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := setupWatch(t)
		a := w.a
		defer a.stopWatch(false)
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		if w.downloads != 1 || w.upstream != 2 || len(w.sent) > 0 {
			t.Fatal("expected a quiet sheet and grade baseline")
		}
		a.saveState()
		b, err := os.ReadFile(a.Files.StatePath())
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"synthetic", "123456", sheet, "Итог", "72.5", "001122aAbB", "/api/"} {
			if strings.Contains(string(b), s) {
				t.Fatal("private input reached state")
			}
		}
		a.stopWatch(false)
		a.st, err = a.Files.State()
		if err != nil || a.st.Watch == nil || len(a.st.Watch.Data) != 2 {
			t.Fatal("no restart baseline")
		}
		w.csv = strings.Replace(w.csv, "71,21", "71,22", 1)
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		if len(w.sent) != 0 || w.downloads != 2 {
			t.Fatal("an unrelated cell caused a signal")
		}
		w.next(6*time.Minute, func() {
			w.csv = strings.Replace(w.csv, "71,22", "73,22", 1)
		})
		if len(w.sent) != 1 || w.sent[0] != `{"kinds":["sheets"]}` {
			t.Fatal("expected a single content-free sheet signal")
		}
		w.next(6*time.Minute, func() {
			w.plans = "[]"
		})
		if len(w.sent) != 1 || w.downloads != 3 {
			t.Fatal("a disconnected sheet was fetched or caused a hint")
		}
		w.next(6*time.Minute, func() {
			w.allowed = passGrant
		})
		record := a.watching.snapshot()
		if record == nil || len(record.Data) != 1 || w.downloads != 3 {
			t.Fatal("old permission survived removal")
		}
		if _, ok := record.Data[watch.QR]; !ok {
			t.Fatal("new permission not applied")
		}
		a.saveState()
		if err := a.Files.Wipe(); err != nil {
			t.Fatal(err)
		}
		st, err := a.Files.State()
		if err != nil || st.Watch != nil {
			t.Fatal("unpair kept a baseline")
		}
	})
}

func TestBarsRequiresBothTheLocalLoginAndTheCurrentPermission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := setupWatch(t)
		a := w.a
		defer a.stopWatch(false)
		a.Backend.BaseURL = config.DefaultBackendURL
		// Revocation is seen by minute 11 even at maximum jitter. Re-enable
		// only after expiry, not halfway through a possible polling window.
		item := &state.SingleSignOn{Value: "synthetic-only", ExpiresAt: w.now().Add(11*time.Minute + 30*time.Second)}
		grant := true
		calls := 0
		a.Backend.HTTP.Transport = watchTransport(func(req *http.Request) (int, string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if req.URL.Path != "/api/client/me" || req.Header.Get("Cookie") != "" {
				t.Error("unexpected request to Backend")
				return 403, ""
			}
			return 200, fmt.Sprintf(`{"success":true,"data":{"isu":123456,"connection":{
				"id":"c1","client":"agent","clientId":"itmo-widgets-agent","itmoStatus":"ok",
				"itmoGrants":["itmo:refresh:student-personal-cabinet","itmo:sso"],
				"itmo":{"sid":"synthetic-sid","expiresAt":"2026-12-20T10:00:00Z"},
				"scopes":[{"scope":{"id":"watch:bars"},"granted":%t}]}}}`, grant)
		})
		a.ITMO.HTTP.Transport = budget.NewWithWatch(watchTransport(func(req *http.Request) (int, string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			calls++
			if req.URL.Host != "id.itmo.ru" || req.Header.Get("Authorization") != "" ||
				req.Header.Get("Cookie") != "KEYCLOAK_IDENTITY=synthetic-only" {
				t.Error("misdirected BARS request")
			}
			return 401, ""
		}), 60, 60, time.Hour, w.now)
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		if calls != 0 {
			t.Fatal("no session, no BARS access")
		}
		a.stopWatch(false)
		a.ITMO.Session().SSO = item
		grant = false
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		if calls != 0 {
			t.Fatal("SSO alone must not read BARS")
		}
		w.next(6*time.Minute, func() { grant = true })
		if calls != 1 {
			t.Fatal("authorized source did not run")
		}
		w.next(6*time.Minute, func() { grant = false })
		w.next(6*time.Minute, func() { grant = true })
		w.next(6*time.Minute, func() {})
		if calls != 1 {
			t.Fatal("an expired login or removed permission triggered another read")
		}
	})
}

// Use the very same running observer through a complete series of edits made on a phone.
func TestOneAgentAcrossPlanEdits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		world := setupWatch(t)
		a := world.a
		defer a.stopWatch(false)
		world.plans = "[]"
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		loop := a.watching
		if loop == nil || world.downloads != 0 || len(world.sent) != 0 {
			t.Fatal("an initially empty watch list must start the agent without a sheet read or signal")
		}
		step := func(name, plans, csv, grant string, downloads bool, count int) {
			t.Helper()
			last := world.downloads
			// Six minutes on synctest's clock covers even the maximum five-minute poll jitter.
			world.next(6*time.Minute, func() {
				world.plans, world.csv, world.allowed = plans, csv, grant
			})
			if a.watching != loop || len(world.sent) != count || (world.downloads > last) != downloads {
				t.Fatalf("%s: sent %d, downloads %d", name, len(world.sent), world.downloads-last)
			}
			for _, body := range world.sent {
				if body != `{"kinds":["sheets"]}` {
					t.Fatal("unexpected signal")
				}
			}
		}
		const changed = `[{"sheetId":"test_sheet-ID_1234567890","cells":[{"gid":42,"column":2,"headerHash":"e8fa7ecfc0eeee2c4e1acb7f5ca613a807837a9d672deedf4cdf677edc21b2aa"}]}]`
		const header = "ИСУ,Итог зачет,Другая\n123456,"
		step("added", sheetSelector, header+"71,21", gradeGrant, true, 0)
		step("neighbor only", sheetSelector, header+"71,22", gradeGrant, true, 0)
		step("first changed", sheetSelector, header+"72,22", gradeGrant, true, 1)
		step("selector switched", changed, header+"73,26", gradeGrant, true, 1)
		step("old input", changed, header+"74,26", gradeGrant, true, 1)
		step("new input", changed, header+"74,27", gradeGrant, true, 2)
		step("removed", "[]", header+"74,28", gradeGrant, false, 2)
		step("added again", changed, header+"74,29", gradeGrant, true, 2)
		step("access withdrawn", changed, header+"74,30", "", false, 2)
		if _, ok := loop.worker.Snapshot()[watch.Sheets]; ok {
			t.Fatal("sheet state survived grant removal")
		}
		step("re-granted", changed, header+"74,31", gradeGrant, true, 2)
		step("other student", changed, header+"74,31\n654321,51,60", gradeGrant, true, 2)
		step("own change", changed, header+"74,32", gradeGrant, true, 3)
	})
}

func TestWatchNeverUsesLegacyForeignOrUnverifiedAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := setupWatch(t)
		w.allowed = `{"scope":{"id":"sport"},"granted":true},{"scope":{"id":"watch:marks"},"granted":false}`
		a := w.a
		defer a.stopWatch(false)
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		w.next(6*time.Minute, func() {
			w.allowed = gradeGrant
			w.owner = "999999"
		})
		w.next(6*time.Minute, func() {
			w.owner = "123456"
			w.status = 503
		})
		if w.calls < 3 || w.downloads != 0 || w.upstream != 0 || w.refreshes != 0 || a.watching.snapshot() != nil {
			t.Fatal("read without valid access")
		}
		w.next(2*time.Minute, func() {
			w.status = 200
		})
		before := a.watching.snapshot()
		if before == nil || w.downloads != 1 {
			t.Fatal("did not recover")
		}
		w.next(6*time.Minute, func() {
			w.status = 500
		})
		if a.watching.snapshot() == nil || w.downloads != 1 {
			t.Fatal("transient failure lost or used a baseline")
		}
		w.next(2*time.Minute, func() {
			w.status = 403
		})
		if a.watching.snapshot() != nil || w.downloads != 1 {
			t.Fatal("permission denial must clear state")
		}
	})
}

func TestOnlyOwnerRefreshesAfterGrantAndNeverWithASportPagePending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := setupWatch(t)
		a := w.a
		defer a.stopWatch(false)
		w.s.AccessExpiresAt = w.now()
		a.ITMO.SetSession(&w.s)
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		a.updateWatch(t.Context(), false)
		if w.refreshes != 0 || w.upstream != 0 || w.downloads != 0 {
			t.Fatal("read with expired access or watcher rotated a session")
		}
		a.updateWatch(t.Context(), true)
		if w.refreshes != 1 {
			t.Fatal("no refresh by the owner")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if w.refreshes != 1 || w.downloads != 1 || w.upstream != 2 {
			t.Fatal("fresh reader not used")
		}
		stored, _, ok, err := a.Files.Session()
		if err != nil || !ok || stored.AccessToken != "synthetic-new" {
			t.Fatal("refresh not durable")
		}
	})
}

func TestSessionReplacementStopsBlockedWatchBeforePublishingAnything(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := setupWatch(t)
		var stopped atomic.Bool
		w.a.openCSV = func(ctx context.Context, _ string, _ int64) (io.ReadCloser, error) {
			<-ctx.Done()
			stopped.Store(true)
			return nil, ctx.Err()
		}
		a := w.a
		defer a.stopWatch(false)
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		old := a.watching
		changed := w.s
		changed.Sid = "new-synthetic-sid"
		a.ITMO.SetSession(&changed)
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		if !stopped.Load() || old == a.watching || len(w.sent) != 0 || a.watching.snapshot() != nil {
			t.Fatal("session replacement leaked a check")
		}
		data, _ := json.Marshal(a.st)
		if strings.Contains(string(data), "synthetic") {
			t.Fatal("session leaked")
		}
	})
}

func TestRunKeepsBookingEventsIndependentOfBlockedSheetReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := setupWatch(t)
		a := w.a
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		entered, finished := make(chan struct{}), make(chan struct{})
		a.openCSV = func(ctx context.Context, id string, gid int64) (io.ReadCloser, error) {
			close(entered)
			<-ctx.Done()
			close(finished)
			return nil, ctx.Err()
		}
		prev := a.Backend.HTTP.Transport.(watchTransport)
		a.Backend.HTTP.Transport = watchTransport(func(req *http.Request) (int, string) {
			switch req.URL.Path {
			case "/api/client/status":
				return 200, `{"success":true,"data":{}}`
			case "/api/client/events":
				<-entered
				return 200, `{"success":true,"data":{"events":[{"seq":1,"id":"sport-free:1:1","type":"SPORT_FREE_SIGN_LESSONS_PAYLOAD"}],"nextCursor":1}}`
			}
			return prev(req)
		})
		called := false
		a.handle = func(_ context.Context, ev backend.Event) error {
			select {
			case <-finished:
				t.Fatal("event was blocked by the sheet reader")
			default:
			}
			called = ev.ID == "sport-free:1:1"
			cancel()
			return nil
		}
		if err := a.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if !called || a.watching != nil {
			t.Fatal("booking was blocked or watcher survived Run")
		}
		select {
		case <-finished:
		default:
			t.Fatal("outstanding sheet reader was not cancelled")
		}
		got, err := a.Files.State()
		if err != nil || got.Cursor != 1 || !got.HasSeen("sport-free:1:1") {
			t.Fatal("booking cursor lost")
		}
	})
}

func TestWatcherRefreshCannotReplaceANewQrSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := setupWatch(t)
		a := w.a
		defer a.stopWatch(false)
		w.s.AccessExpiresAt = w.now()
		a.ITMO.SetSession(&w.s)
		next := w.s
		next.Sid = "new-synthetic-sid"
		next.RefreshToken = "new-synthetic-session"
		a.ITMO.HTTP.Transport = budget.NewWithWatch(watchTransport(func(req *http.Request) (int, string) {
			if req.URL.Host != "id.itmo.ru" {
				t.Fatal("unexpected ITMO call")
			}
			if _, err := a.Files.SaveSession(next); err != nil {
				t.Fatal(err)
			}
			m := time.Unix(0, a.loadedMtime).Add(time.Second)
			if err := os.Chtimes(a.Files.SessionPath(), m, m); err != nil {
				t.Fatal(err)
			}
			return 200, `{"access_token":"synthetic-rotated","refresh_token":"synthetic-rotated-refresh","id_token":"synthetic-id","expires_in":3600,"refresh_expires_in":7200}`
		}), 1, 60, time.Hour, w.now)
		a.updateWatch(t.Context(), false)
		synctest.Wait()
		a.updateWatch(t.Context(), true)
		a.checkSession(t.Context())
		stored, _, ok, err := a.Files.Session()
		if err != nil || !ok || stored.Sid != next.Sid || a.ITMO.Session() == nil || a.ITMO.Session().Sid != next.Sid {
			t.Fatal("late refresh replaced a newer login")
		}
	})
}
