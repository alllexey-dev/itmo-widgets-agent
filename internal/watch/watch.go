// Package watch turns successful source reads into coalesced, content-free change hints.
// It owns no clients or files. The caller supplies projections, applies the granted kinds
// and includes Snapshot in its own state writes. A new Watcher starts with all kinds off.
package watch

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
)

type Kind string

const (
	Schedule Kind = "schedule"
	Marks    Kind = "marks"
	QR       Kind = "qr"
	Sheets   Kind = "sheets"
	Bars     Kind = "bars"

	pollInterval  = 5 * time.Minute
	retryInterval = time.Minute
)

// Like the sport executor, use Moscow's fixed offset so scratch images need no tzdata.
var moscow = time.FixedZone("MSK", 3*60*60)

// BarsSource owns its in-memory comparison. Check reports changes, not grades or journals.
// Reset must be quick and safe alongside a cancelled Check. A new grant starts fresh.
type BarsSource interface {
	Check(ctx context.Context, yearStart, half int) (bool, error)
	Reset()
}

// Sources return complete answers only; partial data, a budget refusal or no session
// must return an error. Nil callbacks are unavailable. Carry the supplied context
// through all HTTP work so cancellation and the watcher budget both apply.
type Sources struct {
	// Schedule receives [start, end), both midnight in Moscow.
	Schedule func(ctx context.Context, start, end time.Time) ([]Lesson, error)
	// Marks returns every programme's rows for the current study year and half (1 or 2).
	Marks  func(ctx context.Context, yearStart, half int) ([]Mark, error)
	QR     func(context.Context) (string, error)
	Sheets *SheetSource
	Bars   BarsSource
}

// Signal succeeds for the entire batch or returns an error to retry. It never receives
// fingerprints or source data. On cancellation it must stop using the affected scopes.
type Signal func(context.Context, []Kind) error

type source struct {
	kind     Kind
	interval time.Duration
	fetch    func(context.Context, time.Time) (checkpoint, error)
	recheck  func(context.Context, time.Time) (checkpoint, error) // optional plan check before a delayed hint
	reset    func()                                               // discard in-memory observations on revocation

	enabled     bool
	next, retry time.Time
	cancel      context.CancelFunc // in-flight fetch or batch including this source
}

type Watcher struct {
	now    func() time.Time
	jitter func(time.Duration) time.Duration
	signal Signal
	wake   chan struct{}

	mu      sync.Mutex
	running bool
	sources []*source
	state   State
}

// New copies a restart snapshot from this account. The caller still has to call
// SetEnabled with current permissions before anything can be fetched or sent.
func New(now func() time.Time, sources Sources, signal Signal, previous State) *Watcher {
	w := &Watcher{
		now: now, signal: signal, state: make(State), wake: make(chan struct{}, 1),
		jitter: func(d time.Duration) time.Duration { return d - d/10 + rand.N(d/5+1) },
	}
	add := func(kind Kind, size int, fetch func(context.Context, time.Time) (checkpoint, error)) *source {
		s := &source{kind: kind, interval: pollInterval, fetch: fetch}
		w.sources = append(w.sources, s)
		if c, ok := previous[kind]; ok && len(c.Hashes) == size {
			if kind == Sheets {
				if len(c.Cells) > maxSheetCells {
					return s
				}
				c.Pending = false
				for _, cell := range c.Cells {
					c.Pending = c.Pending || cell.Pending
				}
			} else {
				c.Cells = nil
			}
			w.state[kind] = c.clone()
		}
		return s
	}
	if sources.Schedule != nil {
		add(Schedule, scheduleDays, func(ctx context.Context, now time.Time) (checkpoint, error) {
			start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, moscow)
			rows, err := sources.Schedule(ctx, start, start.AddDate(0, 0, scheduleDays))
			if err != nil {
				return checkpoint{}, err
			}
			return scheduleFingerprint(start, rows), nil
		})
	}
	if sources.Marks != nil {
		add(Marks, 1, func(ctx context.Context, now time.Time) (checkpoint, error) {
			year, half := studyHalf(now)
			rows, err := sources.Marks(ctx, year, half)
			if err != nil {
				return checkpoint{}, err
			}
			return marksFingerprint(year, half, rows), nil
		})
	}
	if sources.QR != nil {
		add(QR, 1, func(ctx context.Context, _ time.Time) (checkpoint, error) {
			code, err := sources.QR(ctx)
			if err != nil {
				return checkpoint{}, err
			}
			return passFingerprint(code), nil
		})
	}
	if s := sources.Sheets; s != nil && s.Plans != nil && s.OpenCSV != nil {
		add(Sheets, 0, s.fetcher(false)).recheck = s.fetcher(true)
	}
	if b := sources.Bars; b != nil {
		add(Bars, 0, func(ctx context.Context, now time.Time) (checkpoint, error) {
			year, half := studyHalf(now)
			changed, err := b.Check(ctx, year, half)
			return checkpoint{Pending: changed}, err
		}).reset = b.Reset
	}
	return w
}

// SetEnabled replaces, not adds to, the permission set. Revocation cancels in-flight
// work and forgets the baseline and queued hint. Re-enabling starts from scratch.
func (w *Watcher) SetEnabled(kinds ...Kind) {
	w.setEnabled(kinds, true)
}

func (w *Watcher) setEnabled(kinds []Kind, wake bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	changed := false
	for _, s := range w.sources {
		enabled := slices.Contains(kinds, s.kind)
		if !enabled {
			delete(w.state, s.kind)
		}
		if s.enabled == enabled {
			continue
		}
		changed = true
		if s.cancel != nil {
			s.cancel()
		}
		if !enabled && s.reset != nil {
			s.reset()
		}
		s.enabled, s.next, s.retry = enabled, time.Time{}, time.Time{}
	}
	if changed && wake {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

// Snapshot can run concurrently with Run and SetEnabled. It never aliases live state.
func (w *Watcher) Snapshot() State {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(State, len(w.state))
	for k, c := range w.state {
		// No BARS baseline on disk. Keep only a queued, unacknowledged hint.
		if k == Bars {
			if c.Pending {
				out[k] = checkpoint{Pending: true}
			}
			continue
		}
		out[k] = c.clone()
	}
	return out
}

// Run uses a single reusable timer. Fetches are serial, with a jittered delay after
// each attempt. A failed fetch leaves both the previous answer and any pending hint intact.
// Callback errors can contain private payloads, so none is retained or logged here.
func (w *Watcher) Run(ctx context.Context) error {
	return w.RunGranted(ctx, nil)
}

// RunGranted rechecks access before each round of reads or retries, using
// the same timer as the sources. A failed check permits no read or signal,
// but does not erase the last good baseline. Empty grants are a revocation.
func (w *Watcher) RunGranted(ctx context.Context, grants func(context.Context) ([]Kind, error)) error {
	w.mu.Lock()
	if w.running {
		w.mu.Unlock()
		return errors.New("watcher already running")
	}
	if w.now == nil || w.signal == nil {
		w.mu.Unlock()
		return errors.New("watcher needs a clock and signal callback")
	}
	w.running = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.running = false
		w.mu.Unlock()
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		case <-w.wake:
		}
		if grants != nil {
			allowed, err := grants(ctx)
			if err != nil {
				timer.Reset(retryInterval)
				continue
			}
			w.setEnabled(allowed, false)
		}
		for _, s := range w.sources {
			w.poll(ctx, s)
		}
		w.flush(ctx)
		if delay, ok := w.delay(); ok {
			timer.Reset(delay)
		} else if grants != nil {
			// A grant can change on the phone without restarting this agent.
			timer.Reset(w.jitter(pollInterval))
		} else {
			timer.Stop()
		}
	}
}

func (w *Watcher) poll(ctx context.Context, s *source) {
	w.mu.Lock()
	now := w.now().In(moscow)
	if !s.enabled || ctx.Err() != nil {
		w.mu.Unlock()
		return
	}
	fetch := s.fetch
	recheck := s.next.After(now)
	if recheck {
		// The one-minute retry and the end of quiet hours can fall between CSV polls.
		if s.recheck == nil || !w.state[s.kind].Pending || s.sendAt(now).After(now) {
			w.mu.Unlock()
			return
		}
		fetch = s.recheck
	}
	call, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	w.mu.Unlock()

	next, err := fetch(budget.ForWatch(call), now)

	w.mu.Lock()
	defer w.mu.Unlock()
	defer cancel()
	s.cancel = nil
	// A revoke followed by a new grant while fetching must not restore the old scope.
	if call.Err() != nil {
		return
	}
	if !recheck {
		s.next = w.now().Add(w.jitter(s.interval))
	}
	if err == nil {
		w.state[s.kind] = w.state[s.kind].observe(next)
	} else if s.recheck != nil && w.state[s.kind].Pending {
		// An unavailable plan cannot confirm the queued choice. Retain it, but do not send it yet.
		s.retry = w.now().Add(retryInterval)
	}
}

// A night change gets its own wakeup at 06:00, even between two source polls.
func (s *source) sendAt(now time.Time) time.Time {
	if s.kind != QR && now.Hour() < 6 {
		morning := time.Date(now.Year(), now.Month(), now.Day(), 6, 0, 0, 0, moscow)
		if morning.After(s.retry) {
			return morning
		}
	}
	return s.retry
}

func (w *Watcher) flush(ctx context.Context) {
	w.mu.Lock()
	now := w.now().In(moscow)
	var batch []*source
	var kinds []Kind
	for _, s := range w.sources {
		if s.enabled && w.state[s.kind].Pending && !s.sendAt(now).After(now) {
			batch = append(batch, s)
			kinds = append(kinds, s.kind)
		}
	}
	if len(batch) == 0 || ctx.Err() != nil {
		w.mu.Unlock()
		return
	}
	call, cancel := context.WithCancel(ctx)
	for _, s := range batch {
		s.cancel = cancel
	}
	w.mu.Unlock()

	err := w.signal(call, kinds)

	w.mu.Lock()
	defer w.mu.Unlock()
	defer cancel()
	for _, s := range batch {
		s.cancel = nil
		if call.Err() != nil {
			// A revoked member cancelled the batch. Its state is gone; the rest retry.
			continue
		}
		if err != nil {
			s.retry = w.now().Add(retryInterval)
			continue
		}
		c := w.state[s.kind]
		c.Pending = false
		for key, cell := range c.Cells {
			if cell.Pending {
				cell.Pending = false
				c.Cells[key] = cell
			}
		}
		w.state[s.kind] = c
		s.retry = time.Time{}
	}
}

// The next due source, quiet-hours end or signal retry, whichever comes first.
func (w *Watcher) delay() (time.Duration, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now().In(moscow)
	var delay time.Duration
	active := false
	for _, s := range w.sources {
		if !s.enabled {
			continue
		}
		due := s.next
		if w.state[s.kind].Pending && s.sendAt(now).Before(due) {
			due = s.sendAt(now)
		}
		if !active || due.Sub(now) < delay {
			active, delay = true, due.Sub(now)
		}
	}
	return max(0, delay), active
}
