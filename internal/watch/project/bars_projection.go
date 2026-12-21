package project

import (
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// ErrBarsCourse distinguishes a known unsupported journal from a failed read.
// The phone handles course projects; the agent may check the next plan.
var ErrBarsCourse = errors.New("course project left to the phone")

// BarsPeriod describes an already-selected period, not a request to change
// the account setting shared with the website. Check before and after reads;
// discard the batch if either check fails. No credentials enter this package.
type BarsPeriod struct {
	owner, year string
	term        int
}

// SelectedBarsPeriod checks the expected owner and StudyHalf against current_user.
func SelectedBarsPeriod(isu, yearStart, half int, current Reply) (BarsPeriod, error) {
	var user struct {
		Login string `json:"login"`
		Year  string `json:"selected_year"`
		Term  *int   `json:"selected_term"`
	}
	if isu <= 0 || yearStart < 1000 || yearStart > 9998 || (half != 1 && half != 2) ||
		!current.decode(&user) || user.Login != strconv.Itoa(isu) || user.Term == nil ||
		*user.Term != 2-half || user.Year != strconv.Itoa(yearStart)+"/"+strconv.Itoa(yearStart+1) {
		return BarsPeriod{}, errIncomplete
	}
	// StudyHalf: autumn 1, spring 2. BARS Term: autumn 1, spring 0.
	return BarsPeriod{user.Login, user.Year, *user.Term}, nil
}

// BarsReference names the first group or flow for a distinct plan, matching
// BarsJournals.kt. Identifier is opaque and can contain slashes.
type BarsReference struct {
	PlanID           int64
	Type, Identifier string
}

// BarsReferences skips plans without a corresponding group. Missing references
// do not justify clearing earlier observations.
func BarsReferences(disciplines, groups Reply) ([]BarsReference, error) {
	type plans struct {
		IDs        []int64 `json:"checkpoint_plan_ids"`
		Type       string  `json:"type"`
		Identifier string  `json:"identifier"`
	}
	var ds, gs []plans
	if !disciplines.decode(&ds) || !groups.decode(&gs) || ds == nil || gs == nil {
		return nil, errIncomplete
	}
	first := make(map[int64]BarsReference)
	for _, g := range gs {
		for _, id := range g.IDs {
			if _, seen := first[id]; !seen {
				first[id] = BarsReference{id, g.Type, g.Identifier}
			}
		}
	}
	var refs []BarsReference
	for _, d := range ds {
		for _, id := range d.IDs {
			if ref, ok := first[id]; ok {
				if id <= 0 || ref.Type == "" || ref.Identifier == "" {
					return nil, errIncomplete
				}
				refs = append(refs, ref)
				delete(first, id)
			}
		}
	}
	return refs, nil
}

// Only the inputs to MarkDiff.barsEvents, held in memory. Never log,
// serialize or reuse across revocation. A missing plan is not a deletion.
type BarsPlan struct {
	period    BarsPeriod
	id        int64
	marks     map[int64]barsValue
	statement barsStatement
}
type barsValue struct {
	score  float64
	absent bool
}
type barsStatement struct {
	rate    string
	attempt int
	absent  bool
}

type barsCheckpoint struct {
	ID       int64            `json:"id"`
	Children []barsCheckpoint `json:"sub_checkpoints"`
}
type barsMark struct {
	CheckpointID int64    `json:"checkpoint_id"`
	PlanID       int64    `json:"checkpoint_plan_id"`
	Score        *float64 `json:"mark"`
	Absent       *bool    `json:"is_absent"`
}
type barsApproval struct {
	Owner   string `json:"student_login"`
	PlanID  int64  `json:"checkpoint_plan_id"`
	Attempt int    `json:"attempt"`
	Active  bool   `json:"is_active"`
	Invalid bool   `json:"is_invalid"`
	Course  bool   `json:"course"`
	Absent  bool   `json:"is_absent"`
	Grade   string `json:"mark_string"`
}
type barsJournal struct {
	Students []struct {
		Login string `json:"student_login"`
		Marks struct {
			Total      *float64       `json:"total"`
			Regular    []barsMark     `json:"regular"`
			Final      *barsMark      `json:"final"`
			Additional *barsMark      `json:"additional"`
			Approvals  []barsApproval `json:"active_approvals"`
		} `json:"marks"`
	} `json:"students"`
	Headers struct {
		Type       string `json:"type"`
		Identifier string `json:"identifier"`
		Plan       struct {
			ID            int64            `json:"id"`
			Year          string           `json:"year"`
			CourseProject *bool            `json:"has_course_project"`
			Regular       []barsCheckpoint `json:"regular_checkpoints"`
			Final         *barsCheckpoint  `json:"final_checkpoint"`
		} `json:"plan"`
	} `json:"headers"`
}

// Observe returns a new snapshot of one plan and whether it warrants a hint.
// The first successful answer is quiet. Errors preserve the previous snapshot.
// A caller batching journals must not commit a partial network read.
func (old BarsPlan) Observe(period BarsPeriod, ref BarsReference, reply Reply) (BarsPlan, bool, error) {
	var j barsJournal
	if period.owner == "" || ref.PlanID <= 0 || ref.Type == "" || ref.Identifier == "" || !reply.decode(&j) ||
		len(j.Students) != 1 || j.Students[0].Login != period.owner ||
		j.Headers.Type != ref.Type || j.Headers.Identifier != ref.Identifier {
		return old, false, errIncomplete
	}
	plan, m := j.Headers.Plan, j.Students[0].Marks
	if plan.ID != ref.PlanID || plan.Year != period.year || plan.CourseProject == nil {
		return old, false, errIncomplete
	}
	if *plan.CourseProject {
		return old, false, ErrBarsCourse
	}
	if plan.Regular == nil || m.Total == nil || m.Regular == nil || m.Approvals == nil {
		return old, false, errIncomplete
	}
	seen := map[int64]bool{}
	var visit func(barsCheckpoint, int) bool
	visit = func(cp barsCheckpoint, depth int) bool {
		if depth >= 20 || cp.ID <= 0 || seen[cp.ID] {
			return false
		}
		seen[cp.ID] = true
		for _, child := range cp.Children {
			if !visit(child, depth+1) {
				return false
			}
		}
		return true
	}
	if plan.Final != nil {
		plan.Regular = append(plan.Regular, *plan.Final)
	}
	for _, cp := range plan.Regular {
		if !visit(cp, 0) {
			return old, false, errIncomplete
		}
	}
	next := BarsPlan{period: period, id: plan.ID, marks: make(map[int64]barsValue)}
	if m.Final != nil {
		m.Regular = append(m.Regular, *m.Final)
	}
	if m.Additional != nil {
		m.Additional.CheckpointID = -plan.ID
		seen[-plan.ID] = true
		m.Regular = append(m.Regular, *m.Additional)
	}
	for _, row := range m.Regular {
		id := row.CheckpointID
		if row.PlanID != plan.ID || !seen[id] || row.Score == nil || row.Absent == nil {
			return old, false, errIncomplete
		}
		delete(seen, id) // a second mark for one checkpoint is ambiguous
		next.marks[id] = barsValue{*row.Score, *row.Absent}
	}
	latest := 0
	for _, a := range m.Approvals {
		if a.Owner != period.owner || a.PlanID != plan.ID || !a.Active || a.Invalid || a.Course {
			continue
		}
		if a.Attempt <= 0 {
			return old, false, errIncomplete
		}
		if a.Attempt < latest {
			continue
		}
		if a.Attempt == latest {
			next.statement = barsStatement{} // no unique latest approval
			continue
		}
		latest = a.Attempt
		next.statement = barsStatement{barsGradeKey(a.Grade), a.Attempt, a.Absent}
	}
	if old.period != period || old.id != next.id {
		return next, false, nil
	}
	if next.statement.rate == "" && !next.statement.absent {
		next.statement = old.statement
	}
	changed := next.statement != old.statement
	for id, mark := range next.marks {
		prev, known := old.marks[id]
		if !known || math.Abs(prev.score-mark.score) >= 0.005 || prev.absent != mark.absent {
			changed = true
		}
	}
	for id, prev := range old.marks {
		if _, known := next.marks[id]; !known {
			next.marks[id] = prev
		}
	}
	return next, changed, nil
}

var barsGradeSuffix = regexp.MustCompile(`^[A-FX]{1,2}$`)

// MyItmoApi Approval.gradeCode followed by the phone's rateKey.
func barsGradeKey(raw string) string {
	grade := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "ё", "е")
	word, letter, ok := strings.Cut(grade, ",")
	letter = strings.TrimSpace(letter)
	if ok && barsGradeSuffix.MatchString(strings.ToUpper(letter)) {
		switch strings.TrimRight(strings.TrimSpace(word), ".") {
		case "отл":
			return "5" + letter
		case "хор":
			return "4" + letter
		case "удвл", "удовл":
			return "3" + letter
		case "неуд":
			return "2" + letter
		}
	}
	return strings.ReplaceAll(strings.Join(strings.Fields(grade), ""), "/", "")
}
