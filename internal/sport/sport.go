// Package sport books queued sport lessons on a Backend event, the agent's version of the app's SportSignPushBooker.
package sport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/notify"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

// Both the Kotlin and Go backends use this event key and the same
// 15-minute AGENT interval. Entry limits can differ across versions.
var attemptKey = regexp.MustCompile(`^sport-(auto|free):([1-9][0-9]{0,17}):([1-9][0-9]{0,8})$`)

const attemptWindow = 15 * time.Minute

// Moscow has had no DST since 2014; a fixed zone works in a scratch image without tzdata.
var moscow = time.FixedZone("MSK", 3*60*60)

type Executor struct {
	Backend *backend.Client
	ITMO    *itmo.Client
	Notify  *notify.Ntfy
	Log     *slog.Logger
	Now     func() time.Time
	// Record, when set, gets every booking decision for the status history.
	Record func(state.SportAttempt)
}

type lesson struct {
	ID          int64  `json:"id"`
	SectionName string `json:"sectionName"`
	Start       string `json:"start"`
	End         string `json:"end"`
}

// Handle executes one reservation. Only the envelope supplies the attempt ID;
// neither a payload field nor another waiting entry for this lesson may replace it.
func (e *Executor) Handle(ctx context.Context, ev backend.Event) error {
	now := e.Now()
	key := attemptKey.FindStringSubmatch(ev.ID)
	if key == nil || ev.Type != "SPORT_"+strings.ToUpper(key[1])+"_SIGN_LESSONS_PAYLOAD" ||
		ev.OccurredAt.IsZero() || ev.OccurredAt.After(now) || !ev.ExpiresAt.After(now) ||
		!ev.OccurredAt.Add(attemptWindow).After(now) {
		e.Log.Warn("invalid or stale sport event skipped")
		return nil
	}
	queue := key[1]
	entryID, _ := strconv.ParseInt(key[2], 10, 64) // at most 18 digits
	attempt, _ := strconv.Atoi(key[3])             // at most 9 digits

	var p struct {
		Lessons []lesson `json:"sportLessons"`
	}
	if json.Unmarshal(ev.Payload, &p) != nil || len(p.Lessons) != 1 {
		e.Log.Warn("expected one sport lesson per event")
		return nil
	}
	l := p.Lessons[0]
	start, errStart := parseTime(l.Start)
	end, errEnd := parseTime(l.End)
	section := strings.TrimSpace(l.SectionName)
	if l.ID <= 0 || section == "" || errStart != nil || errEnd != nil || !end.After(start) || !end.After(now) {
		e.Log.Warn("malformed or ended sport lesson skipped")
		return nil
	}
	log := e.Log.With("queue", queue, "lesson", l.ID)
	entries, err := e.Backend.Entries(ctx, queue)
	if err != nil {
		log.Warn("queue recheck failed, lesson left to the next attempt", "err", err)
		return nil
	}
	reserved := reservation(entries, queue, entryID, attempt, l.ID)
	current := func() bool {
		now := e.Now()
		return ctx.Err() == nil && !reserved.IsZero() && !reserved.After(ev.OccurredAt) &&
			now.Before(reserved.Add(attemptWindow)) && now.Before(ev.ExpiresAt) && now.Before(end)
	}
	if !current() {
		log.Info("sport reservation no longer current, skipped")
		return nil
	}
	chosen, err := e.ITMO.Chosen(ctx)
	if err != nil {
		if errors.Is(err, itmo.ErrSessionClosed) {
			return err
		}
		log.Warn("chosen lessons check failed, lesson left to the next attempt", "err", err)
		return nil
	}
	if !current() {
		return nil
	}

	already := slices.ContainsFunc(chosen, func(c itmo.ChosenLesson) bool { return c.ID == l.ID })
	var outcome itmo.Outcome
	if !already {
		outcome, err = e.ITMO.SignIn(ctx, l.ID)
		if outcome == itmo.Rejected {
			already, err = e.ITMO.BookedAfterRejection(ctx, l.ID, err)
			if err != nil {
				outcome = itmo.RetryLater
			} else if already {
				chosen = append(chosen, itmo.ChosenLesson{ID: l.ID, End: end})
			}
		}
	}
	if already {
		log.Info("already booked, reporting satisfied")
		e.record(queue, l.ID, start, "ALREADY_BOOKED")
	} else {
		log.Info("sport sign-up", "outcome", outcome.String())
		e.record(queue, l.ID, start, outcome.String())
		switch outcome {
		case itmo.SignedIn:
			label := fmt.Sprintf("%s, %s", section, start.In(moscow).Format("02.01 15:04"))
			e.notify(ctx, log, "Записал на физкультуру", label)
			chosen = append(chosen, itmo.ChosenLesson{ID: l.ID, End: end})
		case itmo.Rejected:
			if !current() {
				log.Warn("sport refusal expired before report")
				return nil
			}
			if err := e.Backend.ReportRejection(ctx, ev.ID, l.ID); err != nil {
				log.Warn("sport refusal report unconfirmed", "status", backend.StatusOf(err))
			}
			// Only Backend knows whether the reservation still won. It alerts
			// the owner's devices after commit. Never cancel by lesson here.
			return nil
		case itmo.NoCapacity:
			return nil
		case itmo.RetryLater:
			if errors.Is(err, itmo.ErrSessionClosed) {
				return err
			}
			log.Warn("sport sign-up deferred", "err", err)
			return nil
		default:
			return nil
		}
	}
	if err := e.Backend.MarkSatisfied(ctx, queue, l.ID); err != nil {
		log.Warn("sport success report failed", "err", err)
	}
	var future []int64
	now = e.Now()
	for _, c := range chosen {
		if c.End.After(now) {
			future = append(future, c.ID)
		}
	}
	if err := e.Backend.SyncSport(ctx, future); err != nil {
		log.Warn("sport bookings sync failed", "err", err)
	}
	return nil
}

// Match the committed attempt, not a replacement at the same time. The
// last allowed reservation already has GAVE_UP_NOTIFYING when delivered.
func reservation(entries []backend.Entry, queue string, entryID int64, attempt int, lessonID int64) time.Time {
	for _, en := range entries {
		if en.Type != queue || en.ID != entryID || en.IsCancelled == nil || *en.IsCancelled ||
			en.NotificationAttempts != attempt || attempt > en.MaxNotificationAttempts {
			continue
		}
		id := en.LessonID
		if queue == "auto" {
			id = en.RealLessonID
		}
		if id == nil || *id != lessonID {
			continue
		}
		if en.Status == "NOTIFIED" || (en.Status == "GAVE_UP_NOTIFYING" && attempt == en.MaxNotificationAttempts) {
			stamp, err := parseTime(en.LastNotifiedAt)
			if err == nil {
				return stamp
			}
		}
	}
	return time.Time{}
}

func (e *Executor) record(queue string, id int64, start time.Time, outcome string) {
	if e.Record != nil {
		e.Record(state.SportAttempt{At: e.Now(), Queue: queue, LessonID: id, Start: start, Outcome: outcome})
	}
}

func (e *Executor) notify(ctx context.Context, log *slog.Logger, title, body string) {
	if err := e.Notify.Send(ctx, title, body); err != nil {
		log.Warn("notification failed", "err", err)
	}
}

// parseTime accepts both Backend writers: Jackson ISO-8601 and Gson's OffsetDateTime without ":00" seconds.
func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04Z07:00", s)
}
