package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
)

var midday = time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC) // 12:00 Moscow

func at(hour, minute int) time.Time {
	return time.Date(2026, 12, 19, hour, minute, 0, 0, moscow)
}

// synctest advances the real timer implementation without sleeping on the wall clock.
// The injected calendar deliberately does not use the computer's time zone.
func watcher(start time.Time, sources Sources, signal Signal, state State) *Watcher {
	epoch := time.Now()
	w := New(func() time.Time { return start.Add(time.Since(epoch)) }, sources, signal, state)
	w.jitter = func(d time.Duration) time.Duration { return d }
	return w
}

func startLoop(t *testing.T, w *Watcher, kinds ...Kind) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	w.SetEnabled(kinds...)
	go func() {
		if err := w.Run(ctx); err != nil {
			t.Errorf("run: %v", err)
		}
	}()
	synctest.Wait()
	return cancel
}

func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

type outbox chan []Kind

func (o outbox) send(_ context.Context, kinds []Kind) error {
	o <- kinds
	return nil
}

func (o outbox) expect(t *testing.T, want ...Kind) {
	t.Helper()
	select {
	case got := <-o:
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	default:
		t.Fatalf("missing %v", want)
	}
}

// A script for the watcher goroutine. Repeat the last answer after the script ends.
func answers[T any](first T, rest ...T) func() T {
	return func() T {
		value := first
		if len(rest) > 0 {
			first, rest = rest[0], rest[1:]
		}
		return value
	}
}

func TestFirstAnswerThenOneSignalForTheChangedKinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		score := answers(51.0, 60.0)
		pass := answers("synthetic-qr", "updated")
		room := answers("private room", "different")
		signals := make(outbox, 8)
		sources := Sources{
			Schedule: func(_ context.Context, start, end time.Time) ([]Lesson, error) {
				if !start.Equal(at(0, 0)) || !end.Equal(at(0, 0).AddDate(0, 0, 8)) {
					t.Error("not today through the next seven days")
				}
				return []Lesson{{Start: at(14, 0), End: at(15, 30), FlowTypeID: 2, Room: room(), TeacherName: "synthetic teacher"}}, nil
			},
			Marks: func(_ context.Context, year, half int) ([]Mark, error) {
				if year != 2026 || half != 1 {
					t.Error("wrong half-year")
				}
				return []Mark{{EntryID: 123456, CurrentScore: score(), Rate: "synthetic grade"}}, nil
			},
			QR: func(context.Context) (string, error) { return pass(), nil },
		}
		w := watcher(midday, sources, signals.send, nil)
		defer startLoop(t, w, QR, Marks, Schedule)()
		if len(signals) != 0 || len(w.Snapshot()) != 3 {
			t.Fatal("first answer was not a baseline")
		}
		data, err := json.Marshal(w.Snapshot())
		if err != nil {
			t.Fatal(err)
		}
		for _, raw := range []string{"synthetic", "private room", "123456", "2026-12-19", "teacher", "grade"} {
			if bytes.Contains(data, []byte(raw)) {
				t.Fatal("the snapshot contains source data")
			}
		}

		advance(5*time.Minute - time.Second)
		if len(signals) != 0 {
			t.Fatal("polled early")
		}
		advance(time.Second)
		advance(5 * time.Minute)
		signals.expect(t, Schedule, Marks, QR)
		if len(signals) != 0 {
			t.Fatal("duplicate signal")
		}
	})
}

func TestOneEmptyIsHeldAndFailuresAreNotAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n int
		sent := make(outbox, 8)
		sources := Sources{QR: func(context.Context) (string, error) {
			n++
			switch n {
			case 1, 5:
				return "synthetic", nil
			case 2, 4, 6, 8:
				return "", nil
			case 3, 7:
				return "never store a failed result", errors.New("private upstream error")
			default:
				return "synthetic", nil
			}
		}}
		w := watcher(midday, sources, sent.send, nil)
		defer startLoop(t, w, QR)()
		for i, want := range []int{0, 0, 1, 2, 2, 2, 3} {
			advance(5 * time.Minute)
			if len(sent) != want {
				t.Fatalf("after poll %d: sent %d, want %d", i+2, len(sent), want)
			}
		}
	})
}

func TestFailedSignalSurvivesRestartWithoutReplayingSuccessfulHints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pass := answers("initial", "changed")
		var attempts atomic.Int32
		sources := Sources{QR: func(context.Context) (string, error) { return pass(), nil }}
		signal := func(context.Context, []Kind) error {
			if attempts.Add(1) <= 2 {
				return errors.New("sensitive API failure")
			}
			return nil
		}
		first := watcher(midday, sources, signal, nil)
		stop := startLoop(t, first, QR)
		advance(5 * time.Minute)
		stop()
		synctest.Wait()
		if attempts.Load() != 1 || !first.Snapshot()[QR].Pending {
			t.Fatal("signal was not retained")
		}

		var state State
		raw, err := json.Marshal(first.Snapshot())
		if err != nil || json.Unmarshal(raw, &state) != nil {
			t.Fatal("invalid snapshot")
		}
		second := watcher(midday, sources, signal, state)
		clear(state) // the caller retains ownership of its restart data
		defer startLoop(t, second, QR)()
		if attempts.Load() != 2 || !second.Snapshot()[QR].Pending {
			t.Fatal("restart lost a failed signal")
		}
		advance(time.Minute)
		advance(10 * time.Minute)
		if attempts.Load() != 3 || second.Snapshot()[QR].Pending {
			t.Fatal("incorrect retry or duplicate delivery")
		}
	})
}

func TestNightCoalescesAtSixButNotForThePass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		score := answers(1.0, 2.0, 3.0)
		pass := answers("a", "b", "c")
		signals := make(outbox, 8)
		w := watcher(at(23, 58).UTC(), Sources{
			Marks: func(context.Context, int, int) ([]Mark, error) {
				return []Mark{{CurrentScore: score()}}, nil
			},
			QR: func(context.Context) (string, error) { return pass(), nil },
		}, signals.send, nil)
		defer startLoop(t, w, Marks, QR)()
		advance(5 * time.Minute) // 00:03
		advance(5 * time.Minute) // 00:08
		advance(5*time.Hour + 52*time.Minute - time.Second)
		signals.expect(t, QR)
		signals.expect(t, QR)
		if len(signals) != 0 {
			t.Fatal("non-QR signal at night")
		}
		advance(time.Second) // 06:00, before the next 06:03 poll
		signals.expect(t, Marks)
		if len(signals) != 0 {
			t.Fatal("duplicate morning signal")
		}
	})
}

func TestPermissionChangeCancelsAReadAndForgetsTheBaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		sent := make(outbox, 8)
		var cancelled bool
		resume := make(chan struct{})
		w := watcher(midday, Sources{QR: func(ctx context.Context) (string, error) {
			n := reads.Add(1)
			if n == 2 {
				<-ctx.Done()
				cancelled = true
				<-resume
			}
			return number(int64(n)), nil
		}}, sent.send, nil)
		defer startLoop(t, w)()
		advance(time.Hour)
		if reads.Load() != 0 {
			t.Fatal("read without permission")
		}
		w.SetEnabled(QR)
		synctest.Wait()
		advance(5 * time.Minute)
		w.SetEnabled()
		w.SetEnabled(QR)
		close(resume)
		synctest.Wait()
		if reads.Load() != 3 || len(sent) != 0 || !cancelled {
			t.Fatalf("read count=%d, signals=%d, cancelled=%v", reads.Load(), len(sent), cancelled)
		}
		advance(5 * time.Minute)
		if len(sent) != 1 {
			t.Fatal("re-enabled source did not resume")
		}
		w.SetEnabled()
		advance(time.Hour)
		if reads.Load() != 4 || len(w.Snapshot()) != 0 {
			t.Fatal("revocation retained work or state")
		}
	})
}

func TestRevokingOneKindWhileSendingRetainsTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		score := answers(1.0, 2.0, 3.0)
		pass := answers("a", "b", "c")
		var signals [][]Kind
		w := watcher(midday, Sources{
			Marks: func(context.Context, int, int) ([]Mark, error) { return []Mark{{CurrentScore: score()}}, nil },
			QR:    func(context.Context) (string, error) { return pass(), nil },
		}, func(ctx context.Context, kinds []Kind) error {
			signals = append(signals, kinds)
			if len(signals) == 1 {
				<-ctx.Done()
			}
			return ctx.Err()
		}, nil)
		defer startLoop(t, w, Marks, QR)()
		advance(5 * time.Minute)
		w.SetEnabled(Marks)
		synctest.Wait()
		if len(signals) != 2 || !slices.Equal(signals[0], []Kind{Marks, QR}) || !slices.Equal(signals[1], []Kind{Marks}) {
			t.Fatalf("signals: %v", signals)
		}
		if _, ok := w.Snapshot()[QR]; ok {
			t.Fatal("retained revoked state")
		}
	})
}

func TestConcurrentSnapshotsAndScopeChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watcher(midday, Sources{QR: func(context.Context) (string, error) { return "synthetic", nil }},
			func(context.Context, []Kind) error { return nil }, nil)
		defer startLoop(t, w, QR)()
		if w.Run(t.Context()) == nil {
			t.Fatal("two concurrent loops")
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 50 {
					state := w.Snapshot()
					if c, ok := state[QR]; ok {
						clear(c.Hashes)
					}
					w.SetEnabled()
					w.SetEnabled(QR)
				}
			})
		}
		wg.Wait()
		synctest.Wait()
		if len(w.Snapshot()) != 1 {
			t.Fatal("last grant was lost")
		}
	})
}

func TestDefaultJitterKeepsTheNextPollWithinTenPercent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		w := New(time.Now, Sources{QR: func(context.Context) (string, error) {
			reads.Add(1)
			return "same", nil
		}}, make(outbox, 1).send, nil)
		defer startLoop(t, w, QR)()
		advance(4*time.Minute + 29*time.Second)
		if reads.Load() != 1 {
			t.Fatal("early poll")
		}
		advance(61 * time.Second)
		if reads.Load() != 2 {
			t.Fatal("late poll")
		}
	})
}

func TestRevocationDropsNightHints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scores := answers(1.0, 2.0)
		signals := make(outbox, 8)
		w := watcher(at(5, 50), Sources{Marks: func(context.Context, int, int) ([]Mark, error) {
			return []Mark{{CurrentScore: scores()}}, nil
		}}, signals.send, nil)
		defer startLoop(t, w, Marks)()
		advance(5 * time.Minute)
		if !w.Snapshot()[Marks].Pending {
			t.Fatal("night hint not retained")
		}
		w.SetEnabled()
		advance(6 * time.Minute)
		w.SetEnabled(Marks)
		synctest.Wait()
		if len(signals) != 0 || w.Snapshot()[Marks].Pending {
			t.Fatal("a new grant inherited an old hint")
		}
	})
}

type testBars struct {
	check func(context.Context, int, int) (bool, error)
	reset func()
}

func (b testBars) Check(ctx context.Context, year, half int) (bool, error) {
	return b.check(ctx, year, half)
}

func (b testBars) Reset() { b.reset() }

func TestBarsOnlyPersistsAPendingHintAndBatchesWithMarks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads int
		tr := budget.NewWithWatch(syntheticTransport{}, 0, 3, time.Hour, time.Now)
		grade := answers(1.0, 2.0)
		sent := make(outbox, 3)
		sources := Sources{
			Marks: func(context.Context, int, int) ([]Mark, error) {
				return []Mark{{CurrentScore: grade()}}, nil
			},
			Bars: testBars{reset: func() {}, check: func(ctx context.Context, year, half int) (bool, error) {
				if year != 2026 || half != 1 {
					t.Error("wrong study period")
				}
				if _, err := tr.RoundTrip(httptest.NewRequestWithContext(ctx, http.MethodGet, "https://same.test/", nil)); err != nil {
					t.Error("used the sport allowance")
				}
				reads++
				return reads == 2, nil
			}},
		}
		w := watcher(midday, sources, func(ctx context.Context, kinds []Kind) error {
			sent <- kinds
			return errors.New("offline")
		}, nil)
		stop := startLoop(t, w, Bars, Marks)
		if _, ok := w.Snapshot()[Bars]; ok || len(sent) != 0 {
			t.Fatal("BARS baseline persisted or sent")
		}
		advance(pollInterval)
		sent.expect(t, Marks, Bars)
		stop()
		synctest.Wait()
		saved := w.Snapshot()
		raw, err := json.Marshal(saved[Bars])
		if err != nil || string(raw) != `{"pending":true}` {
			t.Fatal("expected only a pending flag")
		}
		restarted := watcher(midday, sources, sent.send, saved)
		defer startLoop(t, restarted, Bars, Marks)()
		sent.expect(t, Marks, Bars)
		advance(retryInterval)
		if _, ok := restarted.Snapshot()[Bars]; ok || len(sent) != 0 || reads != 3 {
			t.Fatal("BARS sent twice or retained its baseline")
		}
	})
}

func TestBarsRechecksPermissionBeforeMorningAndDiscardsRevokedChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads, resets, grants int
		sent := make(outbox, 1)
		w := watcher(at(5, 54), Sources{Bars: testBars{
			check: func(context.Context, int, int) (bool, error) {
				reads++
				return reads == 2, nil
			},
			reset: func() { resets++ },
		}}, sent.send, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			if err := w.RunGranted(ctx, func(context.Context) ([]Kind, error) {
				grants++
				if grants == 3 {
					return nil, nil
				}
				return []Kind{Bars}, nil
			}); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		advance(pollInterval)
		if len(sent) != 0 || !w.Snapshot()[Bars].Pending {
			t.Fatal("night hint lost or sent early")
		}
		advance(time.Minute)
		if resets != 1 || reads != 2 || len(w.Snapshot()) != 0 || len(sent) != 0 {
			t.Fatal("revocation retained BARS state or sent a signal")
		}
		advance(pollInterval)
		if reads != 3 || len(sent) != 0 {
			t.Fatal("re-enabled source used a revoked baseline")
		}
	})
}

func TestRevokingBarsCancelsCheckButNotOtherHints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads, resets int
		sent := make(outbox, 3)
		pass := answers("one", "two")
		w := watcher(midday, Sources{
			QR: func(context.Context) (string, error) { return pass(), nil },
			Bars: testBars{
				check: func(ctx context.Context, _, _ int) (bool, error) {
					reads++
					if reads == 2 {
						<-ctx.Done()
						return true, nil // cancelled response must be ignored
					}
					return false, nil
				},
				reset: func() { resets++ },
			},
		}, sent.send, nil)
		defer startLoop(t, w, QR)()
		if reads != 0 {
			t.Fatal("read without BARS permission")
		}
		w.SetEnabled(QR, Bars)
		synctest.Wait()
		advance(pollInterval)
		w.SetEnabled(QR)
		synctest.Wait()
		sent.expect(t, QR)
		if reads != 2 || resets != 1 || len(sent) != 0 {
			t.Fatal("stale BARS result or missing reset")
		}
	})
}

type syntheticTransport struct{}

func (syntheticTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK}, nil
}

// Drive the real timer, not a direct call to the transport. A source may need
// several requests (including refresh); none of them may use the sport quota.
func TestPendingSignalAndExhaustedReadsLeaveSportAvailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := budget.NewWithWatch(syntheticTransport{}, 1, 2, time.Hour, time.Now)
		request := func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			_, err := tr.RoundTrip(httptest.NewRequestWithContext(ctx, http.MethodGet, "https://same.test/", nil))
			return err
		}
		pass := answers("first", "changed")
		reads := make(chan error, 3)
		sources := Sources{QR: func(ctx context.Context) (string, error) {
			err := request(ctx)
			reads <- err
			return pass(), err
		}}
		w := watcher(midday, sources, func(context.Context, []Kind) error {
			return errors.New("signal rate limited")
		}, nil)
		defer startLoop(t, w, QR)()
		advance(5 * time.Minute)
		if <-reads != nil || <-reads != nil || !w.Snapshot()[QR].Pending {
			t.Fatal("wanted a pending hint after two successful reads")
		}
		if err := request(t.Context()); err != nil {
			t.Fatalf("sport blocked while the signal backs off: %v", err)
		}
		advance(5 * time.Minute)
		if !errors.Is(<-reads, budget.ErrExceeded) || !w.Snapshot()[QR].Pending {
			t.Fatal("watcher crossed its ceiling or lost a pending hint")
		}
		w.SetEnabled()
		if len(w.Snapshot()) != 0 {
			t.Fatal("revocation during backoff did not clear the pending hint")
		}
	})
}
