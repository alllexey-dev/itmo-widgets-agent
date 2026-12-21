package bars_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/bars"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
)

const (
	idHost    = "id.itmo.ru"
	barsHost  = "bars.itmo.ru"
	issuer    = "https://id.itmo.ru/auth/realms/itmo"
	auth      = "/auth/realms/itmo/protocol/openid-connect/auth"
	callback  = "https://bars.itmo.ru/rest/login"
	rest      = "/backend/rest/"
	login     = rest + "login"
	user      = rest + "users/current_user/"
	subjects  = rest + "journal/disciplines"
	groups    = rest + "journal/groups-and-flows"
	identity  = "test-identity"
	rotation  = "test-rotated-identity"
	token     = "Bearer synthetic-permission"
	userReply = `{"login":"123456","selected_year":"2025/2026","selected_term":0}`
)

type inMemory func(*http.Request) (*http.Response, error)

func (f inMemory) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Only synthetic HTTP replies. Check the entire request, not just the host:
// ITMO.ID may see a cookie, login only the code, journals only the BARS token.
type fixture struct {
	t         *testing.T
	now       time.Time
	cookie    string
	score     float64
	plans     int
	queries   []string
	journals  []int
	customize func(*http.Request, *httptest.ResponseRecorder, *string)
}

func newFixture(t *testing.T) *fixture {
	return &fixture{t: t, now: time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC), cookie: identity, score: 3, plans: 1}
}

func (f *fixture) reader() *bars.Reader {
	now := func() time.Time { return f.now }
	return bars.New(budget.NewWithWatch(inMemory(f.send), 0, 60, time.Hour, now), now, 123456, identity, f.now.Add(24*time.Hour))
}

func (f *fixture) send(req *http.Request) (*http.Response, error) {
	if req.Method != "GET" || req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Fragment != "" {
		f.t.Fatal("unexpected method or origin")
	}
	host, path := req.URL.Host, req.URL.EscapedPath()
	if path == auth && host != idHost || path != auth && host != barsHost {
		f.t.Fatal("wrong origin")
	}
	cookie, bearer, query := req.Header.Get("Cookie"), req.Header.Get("Authorization"), req.URL.Query()
	if path != auth && cookie != "" {
		f.t.Fatal("SSO disclosed outside issuer")
	}
	if path != auth && path != login && bearer != token {
		f.t.Fatal("not using BARS credentials")
	}
	if path != auth && path != login && path != subjects && len(query) != 0 {
		f.t.Fatal("unexpected query")
	}
	f.queries = append(f.queries, path)
	w := httptest.NewRecorder()
	var body string
	switch path {
	case auth:
		if cookie != "KEYCLOAK_IDENTITY="+f.cookie || bearer != "" || len(query) != 5 ||
			query.Get("client_id") != "bars" || query.Get("redirect_uri") != callback || query.Get("response_type") != "code" ||
			query.Get("scope") != "openid" || len(query.Get("state")) < 16 {
			f.t.Fatal("bad SSO request")
		}
		w.Header().Set("Location", callback+"?code=private-code&state="+query.Get("state")+"&iss="+url.QueryEscape(issuer))
		w.Header().Add("Set-Cookie", "unrelated=secret")
		w.Header().Add("Set-Cookie", "KEYCLOAK_IDENTITY="+rotation+"; Secure; HttpOnly")
		w.Code = 302
	case login:
		if bearer != "" || len(query) != 2 || query.Get("code") != "private-code" || query.Get("customRedirectUri") != callback {
			f.t.Fatal("bad code exchange")
		}
		w.Header().Set("Authorization", token)
	case user:
		body = userReply
	case subjects, groups:
		if path == subjects && req.URL.RawQuery != "withCheckpointPlansOnly=true" {
			f.t.Fatal("wrong catalog")
		}
		ids := make([]string, f.plans)
		for i := range ids {
			ids[i] = fmt.Sprint(i + 1)
		}
		body = `[{"checkpoint_plan_ids":[` + strings.Join(ids, ",") + `],"type":"flow","identifier":"a/b"}]`
	default:
		var plan int
		if _, err := fmt.Sscanf(path, rest+"marks/%d/", &plan); err != nil || plan < 1 || plan > f.plans ||
			path != rest+"marks/"+fmt.Sprint(plan)+"/flow/a%2Fb/student" {
			f.t.Fatal("unexpected endpoint")
		}
		f.journals = append(f.journals, plan)
		body = fmt.Sprintf(`{"students":[{"student_login":"123456","marks":{"regular":[
		    {"checkpoint_plan_id":%d,"checkpoint_id":42,"mark":%g,"is_absent":false}],"total":0,"active_approvals":[]}}],
		    "headers":{"plan":{"id":%d,"year":"2025/2026","has_course_project":false,
		    "regular_checkpoints":[{"id":42}]},"type":"flow","identifier":"a/b"}}`, plan, f.score, plan)
	}
	if f.customize != nil {
		f.customize(req, w, &body)
	}
	if w.Code == 200 {
		w.WriteString(body)
	}
	return w.Result(), nil
}

func check(t *testing.T, r *bars.Reader, want bool) {
	t.Helper()
	changed, err := r.Check(t.Context(), 2025, 2)
	if err != nil || changed != want {
		t.Fatalf("changed=%t want=%t err=%v", changed, want, err)
	}
}

func unavailable(t *testing.T, r *bars.Reader) {
	t.Helper()
	changed, err := r.Check(t.Context(), 2025, 2)
	if changed || err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "123456") {
		t.Fatal("accepted incomplete observation or returned private data")
	}
}

func TestReadOnlyRotationAndIndependentBaselines(t *testing.T) {
	f := newFixture(t)
	f.plans = 5
	r := f.reader()
	if r == nil {
		t.Fatal("reader not created")
	}
	check(t, r, false)
	if !slices.Equal(f.queries[:5], []string{auth, login, user, subjects, groups}) || len(f.queries) != 8 || f.queries[7] != user {
		t.Fatal("wrong initial batch")
	}
	f.score++
	check(t, r, false)
	check(t, r, true)
	if !slices.Equal(f.journals, []int{1, 2, 3, 4, 5, 1}) || len(f.queries) != 16 {
		t.Fatal("expected rotating pairs and a cached directory")
	}
	f.now = f.now.Add(time.Hour)
	check(t, r, true)
	if !slices.Equal(f.queries[16:19], []string{user, subjects, groups}) || f.queries[len(f.queries)-1] != user {
		t.Fatal("directory not refreshed under a period check")
	}
	r.Reset()
	check(t, r, false)
	if strings.Contains(fmt.Sprintf("%+v %#v %v", r, *r, r), "test-") {
		t.Fatal("diagnostics exposed credentials")
	}
}

func TestCheckRejectsWrongStudentOrPeriodWithoutWriting(t *testing.T) {
	for _, change := range []string{
		strings.Replace(userReply, "123456", "654321", 1),
		strings.Replace(userReply, "2025/2026", "2024/2025", 1),
		strings.Replace(userReply, "term\":0", "term\":1", 1),
	} {
		f := newFixture(t)
		r := f.reader()
		check(t, r, false)
		f.score++
		count := 0
		f.customize = func(req *http.Request, _ *httptest.ResponseRecorder, body *string) {
			if req.URL.Path == user {
				count++
				if count == 2 {
					*body = change
				}
			}
		}
		unavailable(t, r)
		if count != 2 {
			t.Fatal("did not recheck current_user")
		}
		f.customize = func(_ *http.Request, _ *httptest.ResponseRecorder, body *string) { *body = change }
		unavailable(t, r)
		if len(f.journals) != 2 {
			t.Fatal("read a journal under a different owner or selection")
		}
		f.customize = nil
		check(t, r, true)
		check(t, r, false)
	}
}

func TestIncompleteBatchDoesNotCommitTheFirstJournal(t *testing.T) {
	f := newFixture(t)
	f.plans = 2
	r := f.reader()
	check(t, r, false)
	f.score++
	f.customize = func(req *http.Request, rec *httptest.ResponseRecorder, body *string) {
		if strings.Contains(req.URL.Path, "/marks/2/") {
			rec.Code = 503
		}
	}
	unavailable(t, r)
	f.customize = func(req *http.Request, _ *httptest.ResponseRecorder, body *string) {
		if strings.Contains(req.URL.Path, "/marks/2/") {
			*body = strings.Replace(*body, "course_project\":false", "course_project\":true", 1)
		}
	}
	check(t, r, true)
	check(t, r, false)
}

func TestOneUnavailableJournalDoesNotStarveItsNeighbour(t *testing.T) {
	f := newFixture(t)
	f.plans = 2
	r := f.reader()
	check(t, r, false)
	f.score++
	f.customize = func(req *http.Request, rec *httptest.ResponseRecorder, _ *string) {
		if strings.Contains(req.URL.Path, "/marks/1/") {
			rec.Code = 503
		}
	}
	unavailable(t, r)
	check(t, r, true)
	unavailable(t, r)
	check(t, r, false)
}

func TestResetDuringCheckDiscardsUncooperativeReply(t *testing.T) {
	f := newFixture(t)
	r := f.reader()
	check(t, r, false)
	entered, release, cancelled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.score++
	f.customize = func(req *http.Request, _ *httptest.ResponseRecorder, _ *string) {
		if strings.Contains(req.URL.Path, "/marks/") {
			close(entered)
			<-req.Context().Done()
			close(cancelled)
			<-release
		}
	}
	done := make(chan bool, 1)
	go func() {
		changed, err := r.Check(t.Context(), 2025, 2)
		done <- !changed && errors.Is(err, context.Canceled)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("journal was never requested")
	}
	unavailable(t, r)
	r.Reset()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("Reset did not cancel promptly")
	}
	close(release)
	if !<-done {
		t.Fatal("a cancelled reply was used")
	}
	f.customize = nil
	f.score++
	check(t, r, false)
}
