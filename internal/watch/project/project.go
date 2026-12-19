// Package project converts complete MyItmoApi replies into watch inputs. It does
// no I/O. Neither the replies nor the projections may be logged or persisted.
package project

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

// Reply is a single completed request. A transport failure is never a reply.
type Reply struct {
	Status int
	Body   []byte
}

// Do not return decoder errors or server messages: either may include private data.
var errIncomplete = errors.New("invalid or incomplete watcher reply")

func (r Reply) decode(dst any) bool {
	// These are whole-document GETs; even a decodable 206 is not complete.
	return r.Status == 200 && utf8.Valid(r.Body) && json.Unmarshal(r.Body, dst) == nil
}

// Schedule uses code/data, the recordbook error_code/result. QR has neither code.
// Even a parseable payload must not override a server error.
type codes struct {
	Code      *int `json:"code"`
	ErrorCode *int `json:"error_code"`
}

func (c codes) failed() bool {
	return c.Code != nil && *c.Code != 0 || c.ErrorCode != nil && *c.ErrorCode != 0
}

var moscow = time.FixedZone("MSK", 3*60*60)

func midnight(t time.Time) bool {
	return t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0
}

// ScheduleDates converts the watcher's Moscow [start, end) to the inclusive
// date_start and date_end of ScheduleApi.getPersonalSchedule.
func ScheduleDates(start, end time.Time) (first, last string, err error) {
	start, end = start.In(moscow), end.In(moscow)
	if !start.Before(end) || !midnight(start) || !midnight(end) {
		return "", "", errIncomplete
	}
	return start.Format(time.DateOnly), end.AddDate(0, 0, -1).Format(time.DateOnly), nil
}

type lesson struct {
	PairID      *int64 `json:"pair_id"`
	SubjectID   int64  `json:"subject_id"`
	FlowTypeID  int    `json:"flow_type_id"`
	FlowID      int64  `json:"flow_id"`
	WorkTypeID  int    `json:"work_type_id"`
	FormatID    int    `json:"format_id"`
	Start       string `json:"time_start"`
	End         string `json:"time_end"`
	Room        string `json:"room"`
	Building    string `json:"building"`
	TeacherID   int64  `json:"teacher_id"`
	TeacherName string `json:"teacher_name"`
}

// Schedule requires exactly one day per requested date, even for days without
// lessons. A missing day is not evidence that every lesson on it was cancelled.
func Schedule(start, end time.Time, reply Reply) ([]watch.Lesson, error) {
	first, last, err := ScheduleDates(start, end)
	if err != nil {
		return nil, err
	}
	var env struct {
		codes
		Data []struct {
			Date    string   `json:"date"`
			Lessons []lesson `json:"lessons"`
		} `json:"data"`
	}
	if !reply.decode(&env) || env.failed() || env.Code == nil || len(env.Data) != int(end.Sub(start)/(24*time.Hour)) {
		return nil, errIncomplete
	}

	var rows []watch.Lesson
	seen := make(map[string]bool)
	for _, day := range env.Data {
		if _, err := time.Parse(time.DateOnly, day.Date); err != nil || day.Date < first || day.Date > last ||
			seen[day.Date] || day.Lessons == nil {
			return nil, errIncomplete
		}
		seen[day.Date] = true
		for _, l := range day.Lessons {
			if l.FlowTypeID <= 0 {
				return nil, errIncomplete
			}
			if l.FlowTypeID != 2 {
				continue
			}
			const layout = time.DateOnly + " 15:04"
			from, errStart := time.ParseInLocation(layout, day.Date+" "+l.Start, moscow)
			until, errEnd := time.ParseInLocation(layout, day.Date+" "+l.End, moscow)
			if errStart != nil || errEnd != nil || len(l.Start) != 5 || len(l.End) != 5 || !from.Before(until) ||
				l.PairID == nil || l.SubjectID <= 0 || l.FlowID <= 0 || l.WorkTypeID <= 0 || l.FormatID <= 0 {
				return nil, errIncomplete
			}
			rows = append(rows, watch.Lesson{
				PairID: *l.PairID, SubjectID: l.SubjectID, FlowID: l.FlowID,
				FlowTypeID: l.FlowTypeID, TypeID: l.WorkTypeID, FormatID: l.FormatID,
				Start: from, End: until, Room: strings.TrimSpace(l.Room), Building: strings.TrimSpace(l.Building),
				TeacherISU: l.TeacherID, TeacherName: strings.TrimSpace(l.TeacherName),
			})
		}
	}
	return rows, nil
}

// Pass preserves the exact QR text including leading zeroes. A missing pass is
// inconclusive, not a change to an empty code.
func Pass(reply Reply) (string, error) {
	var env struct {
		codes
		Response struct {
			Hex string `json:"qr_hex"`
		} `json:"response"`
	}
	if !reply.decode(&env) || env.failed() || env.Response.Hex == "" {
		return "", errIncomplete
	}
	for _, r := range env.Response.Hex {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return "", errIncomplete
		}
	}
	return env.Response.Hex, nil
}
