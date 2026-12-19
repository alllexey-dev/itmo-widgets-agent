package project

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

// Period is the pair of arguments to RecordBookApi.getRecordBook: main_plan
// and the sequential semester in that programme, not the half-year number.
type Period struct {
	ProgramID int64
	Semester  int
}

type program struct {
	MainPlan  int64 `json:"main_plan"`
	Semesters []struct {
		StudyYear string `json:"study_year"`
		Semester  int    `json:"semester"`
	} `json:"semesters"`
}

type entry struct {
	EstID int64 `json:"est_id"`
	// Explicit null means no score or grade yet. An absent field might be a
	// different or incomplete payload; never turn that into a changed grade.
	CurrentScore json.RawMessage `json:"current_score"`
	Rate         json.RawMessage `json:"rate"`
}

// An empty book for just one programme would evade the watcher's whole-batch
// empty-answer guard. Keep the last complete observation instead.
func result[T any](reply Reply) ([]T, error) {
	var env struct {
		codes
		Result []T `json:"result"`
	}
	if !reply.decode(&env) || env.failed() || env.ErrorCode == nil || len(env.Result) == 0 {
		return nil, errIncomplete
	}
	return env.Result, nil
}

// Periods selects all matching semesters from getSpecializations. As in
// RecordbookPeriod.studyHalf, odd semesters are autumn, even ones spring;
// neither actual nor course selects a period.
func Periods(yearStart, half int, reply Reply) ([]Period, error) {
	programs, err := result[program](reply)
	if err != nil || yearStart < 1000 || yearStart > 9998 || (half != 1 && half != 2) {
		return nil, errIncomplete
	}
	var selected []Period
	seen := make(map[Period]bool)
	for _, p := range programs {
		if p.MainPlan <= 0 || len(p.Semesters) == 0 {
			return nil, errIncomplete
		}
		for _, s := range p.Semesters {
			period := Period{p.MainPlan, s.Semester}
			year := strings.TrimSpace(s.StudyYear)
			if seen[period] || s.Semester <= 0 || len(year) != 9 || year[4] != '/' {
				return nil, errIncomplete
			}
			seen[period] = true
			start, err := strconv.Atoi(year[:4])
			if err != nil || start < 1000 || year[5:] != strconv.Itoa(start+1) {
				return nil, errIncomplete
			}
			if start == yearStart && s.Semester%2 == half%2 {
				selected = append(selected, period)
			}
		}
	}
	if len(selected) == 0 {
		return nil, errIncomplete
	}
	return selected, nil
}

// Marks projects one complete set of recordbooks. Never return partial marks
// when even one selected programme failed or its answer is missing.
func Marks(periods []Period, books map[Period]Reply) ([]watch.Mark, error) {
	if len(periods) == 0 || len(books) != len(periods) {
		return nil, errIncomplete
	}
	var rows []watch.Mark
	seen := make(map[Period]bool)
	for _, p := range periods {
		if p.ProgramID <= 0 || p.Semester <= 0 || seen[p] {
			return nil, errIncomplete
		}
		seen[p] = true
		entries, err := result[entry](books[p])
		if err != nil {
			return nil, err
		}
		ids := make(map[int64]bool)
		for _, e := range entries {
			mark := watch.Mark{ProgramID: p.ProgramID, Semester: p.Semester, EntryID: e.EstID}
			if e.EstID <= 0 || ids[e.EstID] || json.Unmarshal(e.CurrentScore, &mark.CurrentScore) != nil ||
				math.Abs(mark.CurrentScore)*100 >= math.MaxInt64 || json.Unmarshal(e.Rate, &mark.Rate) != nil {
				return nil, errIncomplete
			}
			ids[e.EstID] = true
			mark.Rate = strings.TrimSpace(mark.Rate)
			rows = append(rows, mark)
		}
	}
	return rows, nil
}
