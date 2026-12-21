// Package bars reads the consenting student's current BARS journals.
// It cannot select a period, send a signal, or persist a login or grades.
package bars

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch/project"
)

const (
	maxBytes   = 4 << 20
	maxPlans   = 256
	batchSize  = 2
	catalogTTL = time.Hour
)

var errUnavailable = errors.New("BARS check unavailable")

// Reader belongs to one approved SSO session. Its caller gates every Check
// on the live BARS grant and discards the reader when the session changes.
type Reader struct{ s *source }

func (Reader) String() string       { return "BARS[redacted]" }
func (Reader) GoString() string     { return "BARS[redacted]" }
func (Reader) LogValue() slog.Value { return slog.StringValue("[redacted]") }

type source struct {
	transport *budget.Transport
	now       func() time.Time
	isu       int
	expires   time.Time

	mu       sync.Mutex
	identity string
	cancel   context.CancelFunc
	cache    cache
}

type cache struct {
	rotated, bearer string
	period          project.BarsPeriod
	loaded          time.Time
	refs            []project.BarsReference
	cursor          int
	single          bool
	plans           map[project.BarsReference]project.BarsPlan
}

// New uses only the watch allowance of the agent's shared transport. It
// never falls back to the default transport or a phone's ambient cookies.
func New(transport http.RoundTripper, now func() time.Time, isu int, identity string, expiresAt time.Time) *Reader {
	t, ok := transport.(*budget.Transport)
	if !ok || t == nil || t.Base == nil || t.Now == nil || now == nil || isu <= 0 ||
		!validIdentity(identity) || !now().Before(expiresAt) {
		return nil
	}
	return &Reader{&source{transport: t, now: now, isu: isu, identity: identity, expires: expiresAt}}
}

// Reset revokes the BARS observation without waiting for any network call.
// Only the original, separately granted SSO remains for a future opt-in.
func (r *Reader) Reset() {
	if r == nil || r.s == nil {
		return
	}
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	s.cache = cache{}
	if !s.now().Before(s.expires) {
		s.identity = ""
	}
}

// A round only sees a snapshot. All updates are private to it until Check
// revalidates the period, caller's context and credential lifetime.
type round struct {
	*source
	cache
	ctx  context.Context
	left int
}

// Check receives the watcher's Moscow study year and half. The first
// complete observation of a plan is a baseline, never a change.
func (r *Reader) Check(ctx context.Context, yearStart, half int) (bool, error) {
	if r == nil || r.s == nil || yearStart < 1000 || yearStart > 9998 || (half != 1 && half != 2) {
		return false, errUnavailable
	}
	s := r.s
	s.mu.Lock()
	remaining := s.expires.Sub(s.now())
	if remaining <= 0 {
		s.identity, s.cache = "", cache{}
	}
	if s.identity == "" || s.cancel != nil {
		s.mu.Unlock()
		return false, errUnavailable
	}
	ctx, cancel := context.WithTimeout(budget.ForWatch(ctx), min(remaining, 30*time.Second))
	defer cancel()
	s.cancel = cancel
	b := round{source: s, cache: s.cache, ctx: ctx, left: maxBytes}
	if b.rotated == "" {
		b.rotated = s.identity
	}
	s.mu.Unlock()

	changed, err := b.observe(yearStart, half)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel = nil
	if !s.now().Before(s.expires) {
		s.identity, s.cache = "", cache{}
		return false, errUnavailable
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		// Keep any credential rotation, but never a partial batch. Give
		// the next plan a round of its own: a persistently failing
		// journal must not cause us to roll back its neighbour forever.
		s.cache.rotated, s.cache.bearer, s.cache.cursor = b.rotated, b.bearer, b.cursor
		s.cache.single = true
		return false, err
	}
	s.cache = b.cache
	return changed, nil
}

func (b *round) current(year, half int) (project.BarsPeriod, error) {
	reply, err := b.get("users/current_user/")
	if err != nil {
		return project.BarsPeriod{}, err
	}
	return project.SelectedBarsPeriod(b.isu, year, half, reply)
}

func (b *round) observe(year, half int) (bool, error) {
	cached := b.bearer != ""
	if !cached {
		if err := b.login(); err != nil {
			return false, err
		}
	}
	period, err := b.current(year, half)
	if cached && errors.Is(err, errExpired) {
		// Only retry before reading any journal. A mid-batch 401 may
		// mean a changed selection; never continue in a new session.
		if err = b.login(); err != nil {
			return false, err
		}
		period, err = b.current(year, half)
	}
	if err != nil {
		return false, err
	}
	if period != b.period || b.now().Sub(b.loaded) >= catalogTTL {
		ds, err := b.get("journal/disciplines?withCheckpointPlansOnly=true")
		if err != nil {
			return false, err
		}
		gs, err := b.get("journal/groups-and-flows")
		if err != nil {
			return false, err
		}
		refs, err := project.BarsReferences(ds, gs)
		if err != nil || len(refs) > maxPlans {
			return false, errUnavailable
		}
		// Do not carry marks across periods or into a different group.
		plans := make(map[project.BarsReference]project.BarsPlan, len(refs))
		if period == b.period {
			for _, ref := range refs {
				plans[ref] = b.plans[ref]
			}
		}
		b.period, b.loaded, b.refs, b.plans = period, b.now(), refs, plans
	} else {
		b.plans = maps.Clone(b.plans)
	}

	changed := false
	n := min(len(b.refs), batchSize)
	if b.single {
		n = min(n, 1)
		b.single = false
	}
	for range n {
		ref := b.refs[b.cursor%len(b.refs)]
		b.cursor = (b.cursor + 1) % len(b.refs)
		path, err := journalPath(ref)
		if err != nil {
			return false, err
		}
		reply, err := b.get(path)
		if err != nil {
			return false, err
		}
		next, hint, err := b.plans[ref].Observe(period, ref, reply)
		if errors.Is(err, project.ErrBarsCourse) {
			continue
		}
		if err != nil {
			return false, err
		}
		b.plans[ref], changed = next, changed || hint
	}
	after, err := b.current(year, half)
	if err != nil {
		return false, err
	}
	if after != period {
		return false, errUnavailable
	}
	return changed, nil
}

// The identifier is a single opaque segment, including any embedded slash.
func journalPath(ref project.BarsReference) (string, error) {
	if ref.PlanID <= 0 || (ref.Type != "flow" && ref.Type != "group") ||
		len(ref.Identifier) > 1024 || strings.ContainsAny(ref.Identifier, "\\?#%;\x00\r\n") {
		return "", errUnavailable
	}
	for part := range strings.SplitSeq(ref.Identifier, "/") {
		if part == "" || part == "." || part == ".." {
			return "", errUnavailable
		}
	}
	return "marks/" + strconv.FormatInt(ref.PlanID, 10) + "/" + ref.Type + "/" + url.PathEscape(ref.Identifier) + "/student", nil
}
