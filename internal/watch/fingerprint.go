package watch

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Lesson and Mark are projections for hashing, not wire types. They are used only during
// a fetch. No title, programme, room, teacher, grade or pass is part of State or Signal.
type Lesson struct {
	PairID, SubjectID, FlowID    int64
	FlowTypeID, TypeID, FormatID int
	Start, End                   time.Time
	Room, Building               string
	TeacherISU                   int64 // zero when absent
	TeacherName                  string
}

type Mark struct {
	ProgramID, EntryID int64
	Semester           int
	CurrentScore       float64 // missing and zero are equal
	Rate               string
}

// State is one account's restart snapshot, suitable for embedding in state.json. Never
// reuse it after unpairing or changing accounts. It contains no date or subject keys
// from the answers: Start is the requested window's first day or half-year index.
type State map[Kind]checkpoint

type checkpoint struct {
	Start     int64                      `json:"start,omitempty"`
	Hashes    []digest                   `json:"hashes,omitempty"`
	Cells     map[digest]cellFingerprint `json:"cells,omitempty"`
	EmptyHeld bool                       `json:"emptyHeld,omitempty"`
	Pending   bool                       `json:"pending,omitempty"`
}

func (c checkpoint) clone() checkpoint {
	c.Hashes = slices.Clone(c.Hashes)
	c.Cells = maps.Clone(c.Cells)
	return c
}

type digest [sha256.Size]byte

func (d digest) MarshalText() ([]byte, error) {
	return hex.AppendEncode(nil, d[:]), nil
}

func (d *digest) UnmarshalText(b []byte) error {
	if len(b) == hex.EncodedLen(len(d)) {
		if _, err := hex.Decode(d[:], b); err == nil {
			return nil
		}
	}
	return errors.New("invalid watch fingerprint")
}

// The digests of the rows are sorted, so answer order is immaterial. The zero digest
// represents a successful empty answer; a failed fetch never reaches this comparison.
func aggregate(rows []digest) digest {
	if len(rows) == 0 {
		return digest{}
	}
	slices.SortFunc(rows, func(a, b digest) int { return bytes.Compare(a[:], b[:]) })
	h := sha256.New()
	for _, row := range rows {
		h.Write(row[:])
	}
	return digest(h.Sum(nil))
}

func fields(parts ...string) digest {
	// A string array is unambiguous even if a field contains separators or newlines.
	b, _ := json.Marshal(parts)
	return sha256.Sum256(b)
}

func number(n int64) string      { return strconv.FormatInt(n, 10) }
func normalized(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// Like ScheduleDiff, ignore formatting of the location and use the teacher's ISU when
// known. Use the subject, flow and lesson type rather than a replaceable pair id.
func (l Lesson) fingerprint() digest {
	teacher := "name:" + normalized(l.TeacherName)
	if l.TeacherISU > 0 {
		teacher = "isu:" + number(l.TeacherISU)
	}
	return fields(number(l.Start.UnixNano()), number(l.End.UnixNano()), number(l.SubjectID),
		number(l.FlowID), strconv.Itoa(l.TypeID), strconv.Itoa(l.FormatID),
		normalized(l.Room), normalized(l.Building), teacher)
}

const scheduleDays = 8

// The schedule covers today and the next seven Moscow dates. As in academicSnapshot,
// a repeated positive pair id denotes only the earliest slot in the requested window.
func scheduleFingerprint(start time.Time, lessons []Lesson) checkpoint {
	var days [scheduleDays][]digest
	seen := make(map[int64]bool)
	rows := slices.Clone(lessons)
	slices.SortFunc(rows, func(a, b Lesson) int {
		order := cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End), cmp.Compare(a.PairID, b.PairID))
		if order != 0 || a.PairID <= 0 {
			return order
		}
		// Conflicting duplicates at the exact same time: pick the same one in either order.
		left, right := a.fingerprint(), b.fingerprint()
		return bytes.Compare(left[:], right[:])
	})
	for _, l := range rows {
		i := int(l.Start.Sub(start) / (24 * time.Hour))
		if l.FlowTypeID != 2 || l.Start.Before(start) || i >= scheduleDays || seen[l.PairID] {
			continue
		}
		if l.PairID > 0 {
			seen[l.PairID] = true
		}
		days[i] = append(days[i], l.fingerprint())
	}
	_, offset := start.Zone()
	c := checkpoint{Start: (start.Unix() + int64(offset)) / 86400, Hashes: make([]digest, scheduleDays)}
	for i, rows := range days {
		c.Hashes[i] = aggregate(rows)
	}
	return c
}

// StudyHalf.of(today): September-January in the first half, February-August in the second.
func studyHalf(now time.Time) (yearStart, half int) {
	switch {
	case now.Month() >= time.September:
		return now.Year(), 1
	case now.Month() >= time.February:
		return now.Year() - 1, 2
	default:
		return now.Year() - 1, 1
	}
}

// A fingerprint is only a wake-up hint. Rounding to hundredths approximates the phone's
// pairwise score tolerance; only the phone can relink replaced rows or classify a change.
func marksFingerprint(year, half int, marks []Mark) checkpoint {
	rows := make([]digest, 0, len(marks))
	for _, m := range marks {
		rate := strings.Map(func(r rune) rune {
			if r == '/' || unicode.IsSpace(r) {
				return -1
			}
			if r = unicode.ToLower(r); r == 'ё' {
				return 'е'
			}
			return r
		}, m.Rate)
		score := int64(math.Round(m.CurrentScore * 100))
		if score == 0 && rate == "" {
			continue
		}
		rows = append(rows, fields(number(m.ProgramID), strconv.Itoa(m.Semester), number(m.EntryID), number(score), rate))
	}
	return checkpoint{Start: int64(2*year + half), Hashes: []digest{aggregate(rows)}}
}

func passFingerprint(pass string) checkpoint {
	var d digest
	if pass != "" {
		d = sha256.Sum256([]byte(pass))
	}
	return checkpoint{Hashes: []digest{d}}
}

// Compare only the overlap of the two windows. For marks the window is one half-year,
// for the pass a single permanent slot. A source's first successful answer is a baseline.
func (old checkpoint) observe(next checkpoint) checkpoint {
	if next.Cells != nil {
		return old.observeCells(next)
	}
	changed, empty := false, true
	for i, current := range next.Hashes {
		if current != (digest{}) {
			empty = false
		}
		j := next.Start + int64(i) - old.Start
		if j >= 0 && j < int64(len(old.Hashes)) && old.Hashes[j] != current {
			changed = true
		}
	}
	if changed && empty && !old.EmptyHeld {
		old.EmptyHeld = true
		return old
	}
	next.Pending = old.Pending || next.Pending || changed
	return next
}
