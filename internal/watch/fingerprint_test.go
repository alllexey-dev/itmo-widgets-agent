package watch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func lesson() Lesson {
	return Lesson{
		PairID: 1, FlowTypeID: 2, SubjectID: 23, FlowID: 12, TypeID: 3, FormatID: 1,
		Start: at(14, 0), End: at(15, 30), Room: "  101 А ", Building: "Учебный  корпус",
		TeacherISU: 123456, TeacherName: "Synthetic Teacher",
	}
}

func TestScheduleWindowSlidesPastMidnightWithoutInventingChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := lesson()
		shared := lesson()
		shared.PairID = 2
		shared.Start, shared.End = old.Start.AddDate(0, 0, 1), old.End.AddDate(0, 0, 1)
		last := lesson()
		last.PairID = 3
		last.Start, last.End = old.Start.AddDate(0, 0, 8), old.End.AddDate(0, 0, 8)
		moved := shared
		moved.Room = "212"
		next := answers([]Lesson{old, shared}, []Lesson{shared, last}, []Lesson{moved, last})
		signals := make(outbox, 8)
		w := watcher(at(23, 58).UTC(), Sources{
			Schedule: func(context.Context, time.Time, time.Time) ([]Lesson, error) { return next(), nil },
		}, signals.send, nil)
		defer startLoop(t, w, Schedule)()
		advance(5 * time.Minute)
		c := w.Snapshot()[Schedule]
		if len(c.Hashes) != 8 || c.Pending || c.EmptyHeld {
			t.Fatal("a day leaving and another day entering the window became a change")
		}
		advance(5 * time.Minute)
		if !w.Snapshot()[Schedule].Pending || len(signals) != 0 {
			t.Fatal("an actual change inside the overlap should wait for morning")
		}
	})
}

func TestScheduleFingerprintIgnoresOrderNonAcademicAndCosmeticChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := lesson()
		duplicate := first
		duplicate.Start = at(16, 0)
		duplicate.End = at(17, 30)
		sport, booking := first, first
		sport.FlowTypeID, booking.FlowTypeID = 3, 5
		sport.PairID, booking.PairID = 4, 5
		yesterday := first
		yesterday.PairID = 6
		yesterday.Start = at(0, 0).Add(-time.Minute)
		beyond := first
		beyond.PairID = 7
		beyond.Start = at(0, 0).AddDate(0, 0, 8)

		other := first
		other.PairID, other.TeacherISU = 0, 0
		other.Start, other.End = at(17, 0), at(18, 30)
		clean, cleanOther := first, other
		clean.Room, clean.Building = "101 а", "учебный корпус"
		clean.TeacherName = "same ISU"
		cleanOther.TeacherName = " synthetic    TEACHER "
		clean.PairID = 10
		next := answers([]Lesson{sport, booking, yesterday, beyond, duplicate, first, other}, []Lesson{cleanOther, clean})
		signals := make(outbox, 8)
		w := watcher(midday, Sources{
			Schedule: func(context.Context, time.Time, time.Time) ([]Lesson, error) { return next(), nil },
		}, signals.send, nil)
		defer startLoop(t, w, Schedule)()
		advance(5 * time.Minute)
		if len(signals) != 0 {
			t.Fatal("equivalent schedules produced a hint")
		}
	})
}

func TestScheduleChangesInEachComparedField(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := lesson()
		n := 0
		edits := []func(){
			func() { l.Start = l.Start.Add(time.Minute) },
			func() { l.End = l.End.Add(time.Minute) },
			func() { l.Room = "777" },
			func() { l.Building = "different" },
			func() { l.FormatID++ },
			func() { l.TeacherISU++ },
			func() { l.TeacherISU = 0; l.TeacherName = "new teacher" },
			func() { l.TeacherName = "another teacher" },
		}
		signals := make(outbox, 8)
		w := watcher(midday, Sources{
			Schedule: func(context.Context, time.Time, time.Time) ([]Lesson, error) {
				if n > 0 {
					edits[n-1]()
				}
				n++
				return []Lesson{l}, nil
			},
		}, signals.send, nil)
		defer startLoop(t, w, Schedule)()
		for range edits {
			advance(5 * time.Minute)
			signals.expect(t, Schedule)
		}
	})
}

func TestMarksCompareGradesAndScoresIndependentOfOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := Mark{ProgramID: 10, Semester: 2, EntryID: 5, CurrentScore: 51, Rate: " ЗАЧЁТ "}
		b := Mark{ProgramID: 20, Semester: 2, EntryID: 5, CurrentScore: 90, Rate: "4/C"}
		aa, bb := a, b
		aa.CurrentScore, aa.Rate, bb.Rate = 51.004, "зачет", "4 c"
		regraded := a
		regraded.Rate = "5/A"
		next := answers([]Mark{a, b}, []Mark{bb, aa, {}}, []Mark{regraded, b},
			[]Mark{{ProgramID: 10, Semester: 2, EntryID: 5, CurrentScore: 90, Rate: "5/A"},
				{ProgramID: 20, Semester: 2, EntryID: 5, CurrentScore: 51, Rate: "4/C"}})
		signals := make(outbox, 8)
		w := watcher(midday, Sources{
			Marks: func(context.Context, int, int) ([]Mark, error) { return next(), nil },
		}, signals.send, nil)
		defer startLoop(t, w, Marks)()
		advance(5 * time.Minute)
		if len(signals) != 0 {
			t.Fatal("ignored grade formatting or score noise produced a hint")
		}
		advance(5 * time.Minute)
		signals.expect(t, Marks)
		advance(5 * time.Minute)
		signals.expect(t, Marks)
	})
}

func TestNewStudyHalfIsABaseline(t *testing.T) {
	for _, tc := range []struct {
		month      time.Month
		year, half int
	}{{time.February, 2025, 2}, {time.September, 2026, 1}} {
		t.Run(tc.month.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				boundary := time.Date(2026, tc.month, 1, 0, 0, 0, 0, moscow)
				n := 0
				signals := make(outbox, 8)
				w := watcher(boundary.Add(-time.Minute).UTC(), Sources{
					Marks: func(_ context.Context, year, half int) ([]Mark, error) {
						n++
						if n == 2 && (year != tc.year || half != tc.half) {
							t.Errorf("requested %d/%d", year, half)
						}
						return []Mark{{CurrentScore: float64(n)}}, nil
					},
				}, signals.send, nil)
				defer startLoop(t, w, Marks)()
				advance(5 * time.Minute)
				if w.Snapshot()[Marks].Pending || len(signals) != 0 {
					t.Fatal("a new half-year is not a grade change")
				}
			})
		})
	}
}

func TestMalformedFingerprintIsRejectedWithoutEchoingTheInput(t *testing.T) {
	for _, input := range []string{"private-qr", strings.Repeat("x", 64)} {
		var state State
		err := json.Unmarshal([]byte(`{"qr":{"hashes":["`+input+`"]}}`), &state)
		if err == nil || strings.Contains(err.Error(), input) {
			t.Fatal("invalid snapshot accepted or exposed")
		}
	}
}

func TestConflictingPairDuplicatesAtOneSlotAreOrderIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := lesson(), lesson()
		b.Room = "conflicting"
		next := answers([]Lesson{a, b}, []Lesson{b, a})
		signals := make(outbox, 2)
		w := watcher(midday, Sources{
			Schedule: func(context.Context, time.Time, time.Time) ([]Lesson, error) { return next(), nil },
		}, signals.send, nil)
		defer startLoop(t, w, Schedule)()
		advance(5 * time.Minute)
		if len(signals) != 0 {
			t.Fatal("duplicate order changed the fingerprint")
		}
	})
}
