package project_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch/project"
)

// Reduced synthetic cases from MyItmoApi fixtures/schedule, recordbook and qr.
func ok(body string) project.Reply {
	return project.Reply{Status: 200, Body: []byte(body)}
}

const personal = `{"code":0,"data":[
    {"date":"2026-10-06","lessons":[]},
    {"date":"2026-10-05","lessons":[
        {"pair_id":9000001,"subject_id":70001,"time_start":"08:20","time_end":"09:50",
         "teacher_id":200001,"teacher_name":" Test Teacher ","room":"1404","building":" Test Building ",
         "work_type_id":1,"flow_type_id":2,"flow_id":80001,"format_id":1},
        {"pair_id":9000002,"subject":null,"subject_id":70002,"time_start":"10:00","time_end":"11:30",
         "room":null,"work_type_id":3,"flow_type_id":2,"flow_id":80002,"format_id":3},
        {"flow_type_id":3},{"flow_type_id":5}
    ]}
]}`

func TestScheduleWindow(t *testing.T) {
	// Midnight in Moscow, passed as UTC instants. The last of eight days crosses New Year.
	start := time.Date(2026, 12, 27, 21, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 8)
	first, last, err := project.ScheduleDates(start, end)
	if err != nil || first != "2026-12-28" || last != "2027-01-04" {
		t.Fatal("wrong inclusive Moscow dates")
	}
	for _, bad := range []time.Time{start, start.Add(-24 * time.Hour), end.Add(time.Nanosecond), end.Add(time.Hour)} {
		if _, _, err := project.ScheduleDates(start, bad); err == nil {
			t.Fatal("accepted a non-midnight or non-positive range")
		}
	}
}

func TestScheduleAcademicRowsAndExplicitEmptyDays(t *testing.T) {
	start := time.Date(2026, 10, 4, 21, 0, 0, 0, time.UTC)
	rows, err := project.Schedule(start, start.AddDate(0, 0, 2), ok(personal))
	if err != nil || len(rows) != 2 {
		t.Fatal("expected only the two academic lessons")
	}
	l := rows[0]
	if l.PairID != 9000001 || l.SubjectID != 70001 || l.FlowID != 80001 || l.FlowTypeID != 2 ||
		l.TypeID != 1 || l.FormatID != 1 || l.TeacherISU != 200001 || l.TeacherName != "Test Teacher" ||
		l.Building != "Test Building" || l.Room != "1404" ||
		l.Start.Format(time.RFC3339) != "2026-10-05T08:20:00+03:00" || l.End.Sub(l.Start) != 90*time.Minute {
		t.Fatal("the academic lesson differs from LessonMappers")
	}
	if rows[1].TeacherISU != 0 || rows[1].TeacherName != "" || rows[1].Room != "" || rows[1].FormatID != 3 {
		t.Fatal("optional remote lesson details")
	}
	rows, err = project.Schedule(start, start.AddDate(0, 0, 1),
		ok(`{"code":0,"data":[{"date":"2026-10-05","lessons":[]}]}`))
	if err != nil || len(rows) != 0 {
		t.Fatal("a day explicitly without lessons is complete")
	}
}

func TestIncompleteScheduleNeverReturnsSomeLessons(t *testing.T) {
	start := time.Date(2026, 10, 4, 21, 0, 0, 0, time.UTC)
	replace := func(old, next string) project.Reply { return ok(strings.Replace(personal, old, next, 1)) }
	for i, reply := range []project.Reply{
		{Status: 503, Body: []byte(personal)}, {Status: 206, Body: []byte(personal)}, ok("not json"), ok(`{"code":0,"data":[]}`),
		replace(`"code":0,`, ""), replace(`"code":0`, `"code":7`),
		replace(`"code":0`, `"code":0,"error_code":7`),
		replace(`{"date":"2026-10-06","lessons":[]},`, ""),
		replace("2026-10-06", "2026-10-05"), replace("2026-10-06", "2026-10-07"),
		replace(`"lessons":[]`, `"lessons":null`), replace("11:30", "09:00"), replace("10:00", "24:00"),
		replace(`"flow_type_id":2`, `"flow_type_id":null`), replace(`"work_type_id":3,`, ""),
		replace(`"pair_id":9000002,`, ""), replace(`"format_id":3`, `"format_id":0`),
	} {
		if rows, err := project.Schedule(start, start.AddDate(0, 0, 2), reply); err == nil || rows != nil {
			t.Fatalf("incomplete schedule accepted: case %d", i)
		}
	}
}

const programs = `{"error_code":0,"result":[
    {"main_plan":50001,"semesters":[
        {"study_year":"2025/2026","semester":3,"course":2,"actual":false},
        {"study_year":"2025/2026","semester":4,"course":2,"actual":true},
        {"study_year":"2024/2025","semester":1,"course":1,"actual":false}]},
    {"main_plan":50002,"semesters":[
        {"study_year":" 2025/2026 ","semester":1,"course":1,"actual":false}]}
]}`

const book = `{"error_code":0,"result":[
    {"discipline_id":70001,"est_id":60001,"current_score":71.5,"rate":" 4/C "},
    {"discipline_id":70002,"est_id":60002,"current_score":null,"rate":null}
]}`

func TestRecordbooksByStudyYearSequentialSemesterAndPlan(t *testing.T) {
	periods, err := project.Periods(2025, 1, ok(programs))
	if err != nil || !slices.Equal(periods, []project.Period{{50001, 3}, {50002, 1}}) {
		t.Fatal("fall must include both programmes, regardless of actual")
	}
	spring, err := project.Periods(2025, 2, ok(programs))
	if err != nil || !slices.Equal(spring, []project.Period{{50001, 4}}) {
		t.Fatal("spring must keep the original semester")
	}
	rows, err := project.Marks(periods, map[project.Period]project.Reply{
		periods[0]: ok(book), periods[1]: ok(book),
	})
	want := []watch.Mark{
		{ProgramID: 50001, Semester: 3, EntryID: 60001, CurrentScore: 71.5, Rate: "4/C"},
		{ProgramID: 50001, Semester: 3, EntryID: 60002},
		{ProgramID: 50002, Semester: 1, EntryID: 60001, CurrentScore: 71.5, Rate: "4/C"},
		{ProgramID: 50002, Semester: 1, EntryID: 60002},
	}
	if err != nil || !slices.Equal(rows, want) {
		t.Fatal("must keep each programme's own est_id, score and grade")
	}
}

func TestIncompletePeriodsAndBooksAreNotEmptyGrades(t *testing.T) {
	for _, body := range []string{
		`{"error_code":0,"result":[]}`, `{"error_code":0,"result":[{"main_plan":1}]}`,
		strings.Replace(programs, "2025/2026", "2025/2028", 1),
		strings.Replace(programs, `"main_plan":50002`, `"main_plan":50003,"semesters":[]},{"main_plan":50002`, 1),
		strings.Replace(programs, `"semester":3`, `"semester":0`, 1),
		strings.Replace(programs, `"error_code":0`, `"error_code":2`, 1),
		strings.Replace(programs, `"main_plan":50002`, `"main_plan":0`, 1),
	} {
		if periods, err := project.Periods(2025, 1, ok(body)); err == nil || periods != nil {
			t.Fatal("accepted incomplete specializations")
		}
	}
	periods := []project.Period{{50001, 3}, {50002, 1}}
	books := map[project.Period]project.Reply{periods[0]: ok(book)}
	if rows, err := project.Marks(periods, books); err == nil || rows != nil {
		t.Fatal("missing second programme")
	}
	replace := func(old, next string) project.Reply { return ok(strings.Replace(book, old, next, 1)) }
	for i, reply := range []project.Reply{
		{Status: 401, Body: []byte(book)}, ok(`{"error_code":0,"result":null}`),
		ok(`{"error_code":0,"result":[]}`),
		replace(`"error_code":0,`, ""), replace(`"error_code":0`, `"error_code":1`),
		replace("60002", "60001"), replace("60002", "0"), replace("71.5", `"wrong"`),
		replace(`"current_score":null,`, ""), replace(`,"rate":null`, ""), replace("71.5", "1e38"),
	} {
		books[periods[1]] = reply
		if rows, err := project.Marks(periods, books); err == nil || rows != nil {
			t.Fatalf("accepted partial recordbook: case %d", i)
		}
	}
}

func TestPassPreservesTextAndRejectsMissingPassWithoutEchoingIt(t *testing.T) {
	const pass = `{"response":{"qr_hex":"001122aAbB"}}`
	if code, err := project.Pass(ok(pass)); err != nil || code != "001122aAbB" {
		t.Fatal("changed the hexadecimal text")
	}
	for _, reply := range []project.Reply{
		{Status: 401, Body: []byte(pass)}, ok("{}"), ok(`{"response":null}`),
		ok(`{"response":{"qr_hex":""}}`), ok(`{"response":{"qr_hex":" "}}`),
		ok(`{"response":{"qr_hex":"synthetic-private"}}`), ok(`{"response":{"qr_hex":123}}`),
		ok(`{"error_code":1,"response":{"qr_hex":"001122aAbB"}}`),
	} {
		code, err := project.Pass(reply)
		if err == nil || code != "" || strings.Contains(err.Error(), "synthetic-private") || strings.Contains(err.Error(), "001122") {
			t.Fatal("failed pass was accepted or echoed")
		}
	}
}

// A synthetic January morning: a complete change, then an empty second book
// before 06:00. Neither the stored comparison nor the pending hint may be lost.
func TestPartialBooksKeepPendingChangeUntilMorning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		epoch := time.Now()
		start := time.Date(2026, 1, 31, 2, 45, 0, 0, time.UTC)
		now := func() time.Time { return start.Add(time.Since(epoch)) }
		attempts := 0
		source := func(_ context.Context, year, half int) ([]watch.Mark, error) {
			periods, err := project.Periods(year, half, ok(programs))
			if err != nil {
				return nil, err
			}
			attempts++
			second := `{"error_code":0,"result":[]}`
			switch attempts {
			case 1:
				second = book
			case 2:
				second = strings.Replace(book, "71.5", "81.5", 1)
			}
			return project.Marks(periods, map[project.Period]project.Reply{
				{ProgramID: 50001, Semester: 3}: ok(book),
				{ProgramID: 50002, Semester: 1}: ok(second),
			})
		}
		var sent []watch.Kind
		w := watch.New(now, watch.Sources{Marks: source}, func(_ context.Context, kinds []watch.Kind) error {
			sent = append(sent, kinds...)
			return nil
		}, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.SetEnabled(watch.Marks)
		go func() {
			if err := w.Run(ctx); err != nil {
				t.Error(err)
			}
		}()
		// The 6 and 12 minute checkpoints allow for the watcher's 10% jitter.
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		before := w.Snapshot()
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		if attempts != 3 || !before[watch.Marks].Pending || len(sent) != 0 || !reflect.DeepEqual(before, w.Snapshot()) {
			t.Fatal("partial answers must preserve a complete pending observation")
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if !slices.Equal(sent, []watch.Kind{watch.Marks}) || w.Snapshot()[watch.Marks].Pending {
			t.Fatal("morning should deliver only the queued change")
		}
	})
}
