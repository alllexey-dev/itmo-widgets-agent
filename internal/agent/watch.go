package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/bars"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/itmo"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

type csvReader func(context.Context, string, int64) (io.ReadCloser, error)

// A watch belongs to exactly one agent session. Only the event loop can
// replace or refresh the session or write files. The observer sees an
// immutable, expiring reader, never the owner's refresh token.
type sessionWatch struct {
	binding   string
	reader    atomic.Pointer[itmo.Reader]
	refreshBy atomic.Int64
	worker    *watch.Watcher
	cancel    context.CancelFunc
	done      chan struct{}
}

func watchBinding(s *state.Session) string {
	sum := sha256.Sum256([]byte("watch-v1\x00" + strconv.FormatInt(s.Isu, 10) + "\x00" + s.Sid))
	return hex.EncodeToString(sum[:])
}

func (a *Agent) startWatch(parent context.Context, s state.Session, reader *itmo.Reader) *sessionWatch {
	now, client, saved := a.Now, a.Backend, a.st.Watch
	ctx, cancel := context.WithCancel(parent)
	r := &sessionWatch{binding: watchBinding(&s), cancel: cancel, done: make(chan struct{})}
	r.reader.Store(reader)
	var previous watch.State
	if saved != nil && saved.Binding == r.binding {
		previous = saved.Data
	}
	isu, sid := s.Isu, s.Sid
	end := s.ExpiresAt
	sources := watch.Sources{
		Schedule: func(ctx context.Context, start, end time.Time) ([]watch.Lesson, error) {
			return r.reader.Load().Schedule(ctx, start, end)
		},
		Marks: func(ctx context.Context, year, half int) ([]watch.Mark, error) {
			return r.reader.Load().Marks(ctx, year, half)
		},
		QR: func(ctx context.Context) (string, error) {
			return r.reader.Load().Pass(ctx)
		},
		Sheets: &watch.SheetSource{
			Plans: func(ctx context.Context) (int, []watch.SheetPlan, error) {
				plans, err := client.WatchSheets(ctx)
				return int(isu), plans, err
			},
			OpenCSV: a.openCSV,
		},
	}
	// A local SSO item is not permission to read BARS. WatchAccess below
	// checks the current connection and both grants on every round.
	var barsUntil time.Time
	if (client.BaseURL == config.DefaultBackendURL || client.BaseURL == config.DevBackendURL) &&
		s.SSO != nil && a.ITMO.HTTP != nil {
		if source := bars.New(a.ITMO.HTTP.Transport, now, int(isu), s.SSO.Value, s.SSO.ExpiresAt); source != nil {
			sources.Bars = source
			barsUntil = s.SSO.ExpiresAt
		}
	}
	r.worker = watch.New(now, sources, client.Signal, previous)
	go func() {
		defer close(r.done)
		_ = r.worker.RunGranted(ctx, func(ctx context.Context) ([]watch.Kind, error) {
			r.refreshBy.Store(0)
			if !now().Before(end) {
				return nil, nil
			}
			kinds, err := client.WatchAccess(ctx, isu, sid, now())
			if !now().Before(barsUntil) {
				kinds = slices.DeleteFunc(kinds, func(k watch.Kind) bool { return k == watch.Bars })
			}
			if err == nil && len(kinds) > 0 && !r.reader.Load().Ready() {
				// Request one refresh from the owner, never from a reader.
				r.refreshBy.Store(now().Add(time.Minute).Unix())
				return nil, itmo.ErrNoSession
			}
			return kinds, err
		})
	}()
	return r
}

func (r *sessionWatch) snapshot() *state.WatchRecord {
	data := r.worker.Snapshot()
	if len(data) == 0 {
		return nil
	}
	return &state.WatchRecord{Binding: r.binding, Data: data}
}

// Called only by the event loop. Finish cancellation before starting another
// session or erasing credentials so an old signal cannot use a new connection.
func (a *Agent) stopWatch(keep bool) {
	if a.watching != nil {
		a.watching.cancel()
		<-a.watching.done
		if keep {
			a.st.Watch = a.watching.snapshot()
		}
		a.watching = nil
	}
	if !keep {
		a.st.Watch = nil
	}
}

func (a *Agent) updateWatch(ctx context.Context, idle bool) {
	s := a.ITMO.Session()
	if !a.sessionOK || s == nil || !s.Valid() || s.Sid == "" || s.Isu < 1000 || s.Isu > 99999999 ||
		!s.ExpiresAt.After(a.Now()) || !s.RefreshExpiresAt.After(a.Now()) || a.ITMO.BaseURL != itmo.DefaultBaseURL {
		a.stopWatch(false)
		return
	}
	if a.watching != nil && a.watching.binding != watchBinding(s) {
		a.stopWatch(false)
	}
	reader, _ := a.ITMO.WatchReader()
	if a.watching == nil {
		a.watching = a.startWatch(ctx, *s, reader)
		return
	}
	if reader == nil && idle && a.watching.refreshBy.Swap(0) > a.Now().Unix() {
		// A replacement may have arrived while the poll was parked. Never
		// rotate the superseded session over it, or use the sport allowance.
		if stored, mtime, ok, err := a.Files.Session(); err != nil || !ok || !a.sameSession(stored, mtime) {
			a.stopWatch(false)
			return
		}
		if err := a.ITMO.Refresh(budget.ForWatch(ctx)); errors.Is(err, itmo.ErrSessionClosed) {
			a.closeSession(ctx)
			return
		} else if err != nil {
			return // A late response can also have invalidated this watch.
		}
		reader, _ = a.ITMO.WatchReader()
	}
	a.watching.reader.Store(reader)
}
