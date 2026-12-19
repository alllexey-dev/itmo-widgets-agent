package sport_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/notify"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/sport"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

const (
	start = "2026-10-07T10:00+03:00"
	end   = "2026-10-07T11:30+03:00"
)

var noCapacity = `{"error_code":137,"error_message":"[` + itmo.NoCapacityMessage + ` (student 123456, lesson 9001)]","result":null}`

const rejectedReport = `rejected/{"attempt":"sport-free:11:1","lessonId":9001}`

func event(queue string, lessons ...string) backend.Event {
	id := "sport-free:11:1"
	if queue == "auto" {
		id = "sport-auto:21:1"
	}
	return backend.Event{ID: id, Type: "SPORT_" + strings.ToUpper(queue) + "_SIGN_LESSONS_PAYLOAD",
		OccurredAt: fake.Now, ExpiresAt: fake.Now.Add(time.Hour), Payload: fake.Payload(lessons...)}
}

func TestHandle(t *testing.T) {
	tests := []struct {
		name        string
		queue       string
		entries     string
		chosen      []int64
		signStatus  int
		signBody    string
		myStatus    int
		lessons     []string
		wantSignIns []int64
		wantReports []string
		wantNotes   int
		wantSync    bool
		wantErr     error
	}{
		{
			name: "booked: satisfied, notified, synced", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]", lessons: []string{fake.Lesson(9001, start, end)},
			wantSignIns: []int64{9001}, wantReports: []string{"free/9001/mark-satisfied"}, wantNotes: 1, wantSync: true,
		},
		{
			name: "auto queue matches realLessonId", queue: "auto",
			entries: "[" + fake.AutoEntry(9001, "NOTIFIED") + "]", lessons: []string{fake.Lesson(9001, start, end)},
			wantSignIns: []int64{9001}, wantReports: []string{"auto/9001/mark-satisfied"}, wantNotes: 1, wantSync: true,
		},
		{
			name: "REJECTED reports only the exact attempt without another alert", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]", lessons: []string{fake.Lesson(9001, start, end)},
			signBody:    `{"error_code":137,"error_message":"[cannot enroll student: [daily limit]]","result":null}`,
			wantSignIns: []int64{9001}, wantReports: []string{rejectedReport},
		},
		{
			name: "NO_CAPACITY keeps the entry", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]", lessons: []string{fake.Lesson(9001, start, end)},
			signBody: noCapacity, wantSignIns: []int64{9001},
		},
		{
			name: "server error is retried later", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]", lessons: []string{fake.Lesson(9001, start, end)},
			signStatus: 502, signBody: "bad gateway", wantSignIns: []int64{9001},
		},
		{
			name: "HTTP 400 code 137 is a refusal", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]", lessons: []string{fake.Lesson(9001, start, end)},
			signStatus: 400, signBody: `{"error_code":137,"error_message":"[cannot enroll]"}`, wantSignIns: []int64{9001},
			wantReports: []string{rejectedReport},
		},
		{
			name: "already booked only reports satisfied", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]", chosen: []int64{9001},
			lessons: []string{fake.Lesson(9001, start, end)}, wantReports: []string{"free/9001/mark-satisfied"}, wantSync: true,
		},
		{
			name: "ended lesson skipped", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]",
			lessons: []string{fake.Lesson(9001, "2026-10-07T07:00:00+03:00", "2026-10-07T08:30:00+03:00")},
		},
		{
			name: "cancelled entry is not booked", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", true) + "]", lessons: []string{fake.Lesson(9001, start, end)},
		},
		{
			name: "satisfied entry is not booked", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "SATISFIED", false) + "]", lessons: []string{fake.Lesson(9001, start, end)},
		},
		{
			name: "free event does not book an auto entry", queue: "free",
			entries: "[" + fake.AutoEntry(9001, "NOTIFIED") + "]", lessons: []string{fake.Lesson(9001, start, end)},
		},
		{
			name: "malformed and repeated lessons are skipped", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]",
			lessons: []string{`{"id":"x"}`, fake.Lesson(0, start, end), `{"id":9002,"sectionName":"","start":"` + start + `","end":"` + end + `"}`,
				fake.Lesson(9001, start, end), fake.Lesson(9001, start, end)},
		},
		{
			name: "closed session stops the event", queue: "free",
			entries: "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]", lessons: []string{fake.Lesson(9001, start, end)},
			myStatus: 401, wantErr: itmo.ErrSessionClosed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := fake.NewBackend(t)
			b.Entries[tt.queue] = tt.entries
			f := fake.NewITMO(t)
			f.Chosen, f.SignStatus, f.SignBody, f.MyStatus = tt.chosen, tt.signStatus, tt.signBody, tt.myStatus
			n := fake.NewNtfy(t)
			now := func() time.Time { return fake.Now }
			client := &itmo.Client{HTTP: &http.Client{}, TokenURL: f.TokenURL(), BaseURL: f.Srv.URL, UserAgent: "t", Now: now}
			client.SetSession(&state.Session{RefreshToken: "R0"})
			e := &sport.Executor{
				Backend: &backend.Client{BaseURL: b.Srv.URL, Token: fake.AgentToken, UserAgent: "t", HTTP: &http.Client{}},
				ITMO:    client,
				Notify:  &notify.Ntfy{URL: n.Srv.URL, HTTP: &http.Client{}},
				Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
				Now:     now,
			}
			err := e.Handle(context.Background(), event(tt.queue, tt.lessons...))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			signIns, _ := f.Snapshot()
			reports, syncs, _ := b.Calls()
			if !slices.Equal(signIns, tt.wantSignIns) {
				t.Errorf("sign-ins %v, want %v", signIns, tt.wantSignIns)
			}
			if !slices.Equal(reports, tt.wantReports) {
				t.Errorf("reports %v, want %v", reports, tt.wantReports)
			}
			if notes := n.All(); len(notes) != tt.wantNotes {
				t.Errorf("notifications %q, want %d", notes, tt.wantNotes)
			} else if len(notes) == 1 && !strings.Contains(notes[0], "Плавание, 07.10 10:00") {
				t.Errorf("notification %q lacks the lesson", notes[0])
			}
			if (len(syncs) == 1 && slices.Contains(syncs[0], 9001)) != tt.wantSync {
				t.Errorf("syncs %v, want sync %v", syncs, tt.wantSync)
			}
		})
	}
}

// The first /chosen is empty. Only a fresh GET after the sign-up sees the other device or a failed check.
type recheckTransport struct {
	onRecheck func()
	chosen    int
	answer    string
}

func (tr *recheckTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/api/sport/sign/chosen" {
		tr.chosen++
		if tr.chosen > 1 {
			if tr.onRecheck != nil {
				tr.onRecheck()
			}
			if tr.answer == "" {
				return nil, errors.New("offline")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tr.answer)), Header: make(http.Header)}, nil
		}
	}
	return http.DefaultTransport.RoundTrip(req)
}

func TestRefusalRecheck(t *testing.T) {
	const (
		rejected  = `{"error_code":137,"error_message":"нельзя записать студента: Занятие в прошлом"}`
		duplicate = `{"error_code":137,"error_message":"нельзя записать студента: Выбрано 1 занятие в этот день, Есть запись на занятия в это время"}`
		full      = `{"error_code":137,"error_message":"` + itmo.NoCapacityMessage + `"}`
		booked    = `{"result":[{"lesson_groups":[{"lessons":[{"id":9001,"date_end":"2026-10-07T11:30:00+03:00"}]}]}]}`
		empty     = `{"result":[]}`
	)
	for _, tt := range []struct {
		name          string
		status        int
		body, again   string
		limit, checks int
		outcome       string
		report        string
	}{
		{"other device", 400, duplicate, booked, 3, 2, "ALREADY_BOOKED", "mark-satisfied"},
		{"other device legacy", 200, rejected, booked, 3, 2, "ALREADY_BOOKED", "mark-satisfied"},
		{"clear refusal", 400, rejected, empty, 3, 2, "REJECTED", rejectedReport},
		{"offline", 400, rejected, "", 3, 2, "RETRY_LATER", ""},
		{"budget exhausted", 400, rejected, empty, 2, 1, "RETRY_LATER", ""},
		{"already booked message", 400, duplicate, empty, 3, 2, "RETRY_LATER", ""},
		{"direct duplicate", 400, `{"error_code":137,"error_message":"Вы уже записаны на это занятие"}`, empty, 3, 2, "RETRY_LATER", ""},
		{"missing reason", 400, `{"error_code":137,"error_message":null}`, empty, 3, 2, "RETRY_LATER", ""},
		{"contradictory chosen", 400, rejected, `{"result":[{"lesson_groups":[{"has_future_lessons":true,"lessons":[]}]}]}`, 3, 2, "RETRY_LATER", ""},
		{"null chosen", 400, rejected, `{"result":null}`, 3, 2, "RETRY_LATER", ""},
		{"missing groups", 400, rejected, `{"result":[{}]}`, 3, 2, "RETRY_LATER", ""},
		{"missing lessons", 400, rejected, `{"result":[{"lesson_groups":[{}]}]}`, 3, 2, "RETRY_LATER", ""},
		{"missing lesson id", 400, rejected, `{"result":[{"lesson_groups":[{"lessons":[{}]}]}]}`, 3, 2, "RETRY_LATER", ""},
		{"weekday only", 400, rejected, `{"result":[{"lesson_groups":[{"weekdays":[{"id":9001}],"lessons":[]}]}]}`, 3, 2, "RETRY_LATER", ""},
		{"bare capacity", 200, full, "", 3, 1, "NO_CAPACITY", ""},
		{"access", 200, `{"error_code":401}`, "", 3, 1, "RETRY_LATER", ""},
		{"missing answer", 200, `{"error_code":0,"result":null}`, "", 3, 1, "RETRY_LATER", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, f, n := fake.NewBackend(t), fake.NewITMO(t), fake.NewNtfy(t)
			b.Entries["free"] = "[" + fake.FreeEntry(9001, "NOTIFIED", false) + "]"
			f.SignStatus, f.SignBody = tt.status, tt.body
			now := func() time.Time { return fake.Now }
			tr := &recheckTransport{answer: tt.again}
			client := &itmo.Client{HTTP: &http.Client{Transport: budget.New(tr, tt.limit, time.Hour, now)}, BaseURL: f.Srv.URL, TokenURL: f.TokenURL(), Now: now}
			client.SetSession(&state.Session{AccessToken: "SECRET-ACCESS-0", AccessExpiresAt: fake.Now.Add(time.Hour)})
			var history []string
			var logs strings.Builder
			e := &sport.Executor{
				Backend: &backend.Client{BaseURL: b.Srv.URL, Token: fake.AgentToken, HTTP: &http.Client{}},
				ITMO:    client, Notify: &notify.Ntfy{URL: n.Srv.URL, HTTP: &http.Client{}},
				Record: func(a state.SportAttempt) { history = append(history, a.Outcome) },
				Now:    now, Log: slog.New(slog.NewTextHandler(&logs, nil)),
			}
			if err := e.Handle(t.Context(), event("free", fake.Lesson(9001, start, end))); err != nil {
				t.Fatal(err)
			}
			reports, syncs, _ := b.Calls()
			signs, _ := f.Snapshot()
			var want []string
			switch tt.report {
			case "mark-satisfied":
				want = []string{"free/9001/mark-satisfied"}
			case rejectedReport:
				want = []string{rejectedReport}
			}
			if !slices.Equal(history, []string{tt.outcome}) || !slices.Equal(reports, want) || tr.chosen != tt.checks || !slices.Equal(signs, []int64{9001}) {
				t.Errorf("history %v reports %v chosen %d signs %v", history, reports, tr.chosen, signs)
			}
			wantSyncs := 0
			if tt.report == "mark-satisfied" {
				wantSyncs = 1
			}
			if len(n.All()) != 0 || len(syncs) != wantSyncs || wantSyncs == 1 && !slices.Contains(syncs[0], 9001) {
				t.Errorf("notes %d syncs %v", len(n.All()), syncs)
			}
			if strings.Contains(logs.String(), "нельзя записать") {
				t.Fatal("server message logged")
			}
		})
	}
}

func TestOnlyOneCurrentReservationCanSignAndReport(t *testing.T) {
	single := fake.Lesson(9001, start, end)
	current := fake.FreeEntry(9001, "NOTIFIED", false)
	for _, tc := range []struct {
		name   string
		key    string
		entry  string
		adjust func(*backend.Event)
	}{
		{"absent key", "", current, nil},
		{"bad key", "sport-free:011:1", current, nil},
		{"wrong queue", "sport-auto:11:1", current, nil},
		{"different entry", "sport-free:12:1", current, nil},
		{"different attempt", "sport-free:11:2", current, nil},
		{"different lesson", "sport-free:11:1", fake.FreeEntry(9002, "NOTIFIED", false), nil},
		{"not reserved", "sport-free:11:1", fake.FreeEntry(9001, "WAITING", false), nil},
		{"gave up early", "sport-free:11:1", fake.FreeEntry(9001, "GAVE_UP_NOTIFYING", false), nil},
		{"old reservation", "sport-free:11:1", strings.Replace(current, fake.Now.Format(time.RFC3339), fake.Now.Add(-15*time.Minute).Format(time.RFC3339), 1), nil},
		{"missing time", "sport-free:11:1", strings.Replace(current, "lastNotifiedAt", "ignored", 1), nil},
		{"expired", "sport-free:11:1", current, func(ev *backend.Event) { ev.ExpiresAt = fake.Now }},
		{"too late", "sport-free:11:1", current, func(ev *backend.Event) { ev.OccurredAt = fake.Now.Add(-15 * time.Minute) }},
		{"newer reservation", "sport-free:11:1", current, func(ev *backend.Event) { ev.OccurredAt = fake.Now.Add(-time.Minute) }},
		{"multiple lessons", "sport-free:11:1", current, func(ev *backend.Event) { ev.Payload = fake.Payload(single, fake.Lesson(9002, start, end)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := fake.NewBackend(t)
			b.Entries["free"] = "[" + tc.entry + "]"
			ev := event("free", single)
			ev.ID = tc.key
			if tc.adjust != nil {
				tc.adjust(&ev)
			}
			// No ITMO client at all: a read or a write would fail the test.
			e := sport.Executor{Backend: &backend.Client{BaseURL: b.Srv.URL, Token: fake.AgentToken, HTTP: b.Srv.Client()},
				Log: slog.New(slog.DiscardHandler), Now: func() time.Time { return fake.Now }}
			if err := e.Handle(t.Context(), ev); err != nil {
				t.Fatal(err)
			}
			if reports, syncs, _ := b.Calls(); len(reports) != 0 || len(syncs) != 0 {
				t.Fatal("stale event caused writes")
			}
		})
	}
}

func TestAutoLastAttemptAndExpiryDuringConfirmation(t *testing.T) {
	for _, expired := range []bool{false, true} {
		b, f := fake.NewBackend(t), fake.NewITMO(t)
		old := fake.AutoEntry(9001, "GAVE_UP_NOTIFYING")
		b.Entries["auto"] = "[" + strings.NewReplacer(`"notificationAttempts":1`, `"notificationAttempts":50`, `"maxNotificationAttempts":3`, `"maxNotificationAttempts":50`).Replace(old) + "]"
		ev := event("auto", fake.Lesson(9001, start, end))
		ev.ID = "sport-auto:21:50"
		f.SignStatus, f.SignBody = 400, `{"error_code":137,"error_message":"cannot enroll"}`
		clock := fake.NewClock()
		tr := &recheckTransport{answer: `{"result":[]}`}
		if expired {
			tr.onRecheck = func() { clock.Add(15 * time.Minute) }
		}
		c := &itmo.Client{HTTP: &http.Client{Transport: tr}, BaseURL: f.Srv.URL, TokenURL: f.TokenURL(), Now: clock.Now}
		c.SetSession(&state.Session{AccessToken: "SECRET-ACCESS-0", AccessExpiresAt: fake.Now.Add(time.Hour)})
		e := sport.Executor{Backend: &backend.Client{BaseURL: b.Srv.URL, Token: fake.AgentToken, HTTP: b.Srv.Client()}, ITMO: c, Now: clock.Now, Log: slog.New(slog.DiscardHandler)}
		if err := e.Handle(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
		reports, syncs, _ := b.Calls()
		signs, _ := f.Snapshot()
		var want []string
		if !expired {
			want = []string{`rejected/{"attempt":"sport-auto:21:50","lessonId":9001}`}
		}
		if !slices.Equal(reports, want) || len(syncs) != 0 || !slices.Equal(signs, []int64{9001}) || tr.chosen != 2 {
			t.Fatalf("expired=%v: signs=%v checks=%d reports=%v", expired, signs, tr.chosen, reports)
		}
	}
}
