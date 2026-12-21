package itmo_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

func TestClassify(t *testing.T) {
	long := "[" + itmo.NoCapacityMessage + " (student 123456, lesson 9001)]"
	tests := []struct {
		name string
		err  error
		want itmo.Outcome
	}{
		{"success", nil, itmo.SignedIn},
		{"no capacity with context", &itmo.APIError{Status: 200, Code: 137, Message: long}, itmo.NoCapacity},
		{"bare capacity", &itmo.APIError{Status: 200, Code: 137, Message: itmo.NoCapacityMessage}, itmo.NoCapacity},
		{"400 capacity", &itmo.APIError{Status: 400, Code: 137, Message: itmo.NoCapacityMessage}, itmo.NoCapacity},
		{"400 capacity with context", &itmo.APIError{Status: 400, Code: 137, Message: long}, itmo.NoCapacity},
		{"400 another refusal", &itmo.APIError{Status: 400, Code: 137, Message: "daily limit"}, itmo.Rejected},
		{"400 refusal without text", &itmo.APIError{Status: 400, Code: 137}, itmo.Rejected},
		{"capacity followed by limit", &itmo.APIError{Status: 200, Code: 137, Message: itmo.NoCapacityMessage + "  , Выбрано 1 занятие в этот день"}, itmo.Rejected},
		{"limit then capacity", &itmo.APIError{Status: 400, Code: 137, Message: "нельзя записать студента: лимит, нет свободных мест на занятии"}, itmo.Rejected},
		{"capacity on server error", &itmo.APIError{Status: 500, Code: 137, Message: itmo.NoCapacityMessage}, itmo.RetryLater},
		{"session", &itmo.APIError{Status: 200, Code: 401}, itmo.RetryLater},
		{"access", &itmo.APIError{Status: 201, Code: 403}, itmo.RetryLater},
		{"missing", &itmo.APIError{Status: 200, Code: 404}, itmo.RetryLater},
		{"invalid error", &itmo.APIError{Status: 200}, itmo.RetryLater},
		{"other refusal", &itmo.APIError{Status: 200, Code: 137, Message: "[cannot enroll student: [daily limit]]"}, itmo.Rejected},
		{"envelope on non-2xx", &itmo.APIError{Status: 400, Code: 100}, itmo.RetryLater},
		{"http error", &itmo.HTTPError{Status: 502}, itmo.RetryLater},
		{"session closed", itmo.ErrSessionClosed, itmo.RetryLater},
		{"transport", errors.New("connection reset"), itmo.RetryLater},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := itmo.Classify(tt.err); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSignInAnswers(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   itmo.Outcome
	}{
		{"enrolled", 200, `{"error_code":0,"result":[9001]}`, itmo.SignedIn},
		{"empty list", 200, `{"result":[]}`, itmo.SignedIn},
		{"null", 200, `{"error_code":0,"result":null}`, itmo.RetryLater},
		{"missing", 200, `{"error_code":0}`, itmo.RetryLater},
		{"malformed", 200, "<html>", itmo.RetryLater},
		{"wrong shape", 200, `{"result":{}}`, itmo.RetryLater},
		{"null id", 200, `{"result":[null]}`, itmo.RetryLater},
		{"legacy refusal", 400, `{"code":137,"message":"` + itmo.NoCapacityMessage + `"}`, itmo.NoCapacity},
		{"quoted code", 400, `{"error_code":"137","error_message":"` + itmo.NoCapacityMessage + `"}`, itmo.NoCapacity},
		{"access", 200, `{"error_code":403,"result":null}`, itmo.RetryLater},
		{"access on 400", 400, `{"error_code":94}`, itmo.RetryLater},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := fake.NewITMO(t)
			f.SignStatus, f.SignBody = tt.status, tt.body
			c := newClient(f)
			c.SetSession(&state.Session{RefreshToken: "R0"})
			got, err := c.SignIn(t.Context(), 9001)
			if got != tt.want || (err == nil) != (got == itmo.SignedIn) {
				t.Fatalf("got %v (err %T), want %v", got, err, tt.want)
			}
		})
	}
}

func newClient(f *fake.ITMO) *itmo.Client {
	return &itmo.Client{
		HTTP: &http.Client{CheckRedirect: itmo.NoRedirects}, TokenURL: f.TokenURL(), BaseURL: f.Srv.URL,
		UserAgent: "test", Now: func() time.Time { return fake.Now },
	}
}

func TestRefresh(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantClosed bool
		wantErr    bool
	}{
		{name: "success rotates the token"},
		{name: "invalid_grant closes the session", status: 400, body: `{"error":"invalid_grant","error_description":"Session not active"}`, wantClosed: true},
		{name: "oauth error with 200 closes too", status: 200, body: `{"error":"invalid_grant"}`, wantClosed: true},
		{name: "5xx is transient even with an error field", status: 503, body: `{"error":"temporarily_unavailable"}`, wantErr: true},
		{name: "non-JSON 4xx is transient", status: 403, body: `<html>`, wantErr: true},
		{name: "missing fields", status: 200, body: `{"access_token":"a"}`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := fake.NewITMO(t)
			f.TokenStatus, f.TokenBody = tt.status, tt.body
			c := newClient(f)
			var saved []state.Session
			c.Save = func(_ state.Session, s state.Session) error { saved = append(saved, s); return nil }
			end := fake.Now.Add(90 * 24 * time.Hour)
			c.SetSession(&state.Session{Isu: 1, Sid: "sid-1", ExpiresAt: end, RefreshToken: "R0"})
			err := c.Refresh(context.Background())
			switch {
			case tt.wantClosed:
				if !errors.Is(err, itmo.ErrSessionClosed) {
					t.Fatalf("want closed, got %v", err)
				}
			case tt.wantErr:
				if err == nil || errors.Is(err, itmo.ErrSessionClosed) {
					t.Fatalf("want a transient error, got %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				s := c.Session()
				if s.RefreshToken != "SECRET-REFRESH-1" || s.AccessToken != "SECRET-ACCESS-1" || s.Isu != 1 ||
					s.Sid != "sid-1" || !s.ExpiresAt.Equal(end) ||
					!s.AccessExpiresAt.Equal(fake.Now.Add(30*time.Minute)) || len(saved) != 1 {
					t.Fatalf("session not rotated and saved: %d saves", len(saved))
				}
			}
			if (tt.wantClosed || tt.wantErr) && len(saved) != 0 {
				t.Fatal("a failed refresh saved a session")
			}
		})
	}
}

func TestRefreshPreservesOnlyUnexpiredSSOWithoutExtendingIt(t *testing.T) {
	for _, remaining := range []time.Duration{-time.Second, 0, time.Hour} {
		f := fake.NewITMO(t)
		c := newClient(f)
		item := &state.SingleSignOn{Value: "synthetic-only", ExpiresAt: fake.Now.Add(remaining)}
		c.SetSession(&state.Session{Isu: 1, Sid: "sid-1", ExpiresAt: fake.Now.Add(24 * time.Hour), RefreshToken: "R0", SSO: item})
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal("refresh failed")
		}
		got := c.Session().SSO
		if remaining <= 0 && got != nil || remaining > 0 && (got == nil || *got != *item) {
			t.Fatal("wrong SSO lifetime after refresh")
		}
	}
}

func TestLogout(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{name: "204 ends the session"},
		{name: "an OAuth error: already ended", status: 400, body: `{"error":"invalid_grant","error_description":"Session not active"}`},
		{name: "5xx is an error", status: 503, body: `{"error":"temporarily_unavailable"}`, wantErr: true},
		{name: "non-JSON 4xx is an error", status: 403, body: `<html>`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := fake.NewITMO(t)
			f.LogoutStatus, f.LogoutBody = tt.status, tt.body
			err := newClient(f).Logout(context.Background(), "SECRET-R")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err %v, want error %v", err, tt.wantErr)
			}
			if got := f.LoggedOut(); len(got) != 1 || got[0] != "SECRET-R" {
				t.Fatalf("logged out %v", got)
			}
		})
	}
}

func TestUnauthorized(t *testing.T) {
	tests := []struct {
		name       string
		always     int
		once       int
		wantClosed bool
		wantErr    bool
	}{
		{name: "401 once is fixed by a refresh", once: 401},
		{name: "401 after a refresh closes the session", always: 401, wantClosed: true},
		{name: "403 never closes the session", always: 403, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := fake.NewITMO(t)
			f.MyStatus, f.MyStatusOnce, f.Chosen = tt.always, tt.once, []int64{9001}
			c := newClient(f)
			c.SetSession(&state.Session{Isu: 1, RefreshToken: "R0", AccessToken: "SECRET-ACCESS-0", AccessExpiresAt: fake.Now.Add(time.Hour)})
			chosen, err := c.Chosen(context.Background())
			switch {
			case tt.wantClosed:
				if !errors.Is(err, itmo.ErrSessionClosed) {
					t.Fatalf("want closed, got %v", err)
				}
			case tt.wantErr:
				if err == nil || errors.Is(err, itmo.ErrSessionClosed) {
					t.Fatalf("want a plain error, got %v", err)
				}
			default:
				if err != nil || len(chosen) != 1 || chosen[0].ID != 9001 {
					t.Fatalf("got %v, %v", chosen, err)
				}
			}
		})
	}
}

func TestAccessRefreshedBeforeExpiry(t *testing.T) {
	f := fake.NewITMO(t)
	c := newClient(f)
	c.SetSession(&state.Session{RefreshToken: "R0", AccessToken: "SECRET-ACCESS-0", AccessExpiresAt: fake.Now.Add(20 * time.Second)})
	if _, err := c.Chosen(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, refreshes := f.Snapshot(); refreshes != 1 {
		t.Fatalf("want a refresh 30 s before expiry, got %d", refreshes)
	}
}
