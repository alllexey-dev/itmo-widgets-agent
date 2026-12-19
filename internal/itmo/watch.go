package itmo

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch/project"
)

const (
	scheduleURL   = DefaultBaseURL + "/api/schedule/schedule/personal"
	recordBookURL = DefaultBaseURL + "/api/record_book/"
	passURL       = "https://qr.itmo.su/v1/user/pass"
	watchTimeout  = 30 * time.Second
)

var errWatchRead = errors.New("watch source unavailable")

// Reader is a short-lived, read-only snapshot for watch.Sources. It owns neither
// a session nor an ITMO.ID client. Its results must not be logged or persisted.
type Reader struct {
	transport *budget.Transport
	now       func() time.Time
	until     time.Time
	userAgent string
	access    string
}

func (Reader) String() string       { return "Reader[redacted]" }
func (Reader) GoString() string     { return "Reader[redacted]" }
func (Reader) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Ready also works on an absent snapshot while the event loop owns a refresh.
func (r *Reader) Ready() bool {
	return r != nil && r.now != nil && r.now().Before(r.until)
}

// WatchReader must be called by the session owner, never concurrently with
// SetSession or Refresh. The owner checks grants, cancels reads on revocation
// and replaces the snapshot after rotation. No watcher call can refresh a token.
func (c *Client) WatchReader() (*Reader, error) {
	if c == nil || c.HTTP == nil || c.BaseURL != DefaultBaseURL || c.Now == nil {
		return nil, errWatchRead
	}
	transport, ok := c.HTTP.Transport.(*budget.Transport)
	if !ok || transport == nil || transport.Base == nil || transport.Now == nil {
		return nil, errWatchRead
	}
	s := c.session
	if s == nil || !s.Valid() || s.Isu <= 0 || s.Sid == "" ||
		s.AccessToken == "" || strings.ContainsAny(s.AccessToken, " \t\r\n") {
		return nil, ErrNoSession
	}
	until := s.AccessExpiresAt.Add(-accessSkew)
	for _, end := range []time.Time{s.ExpiresAt, s.RefreshExpiresAt} {
		if end.Before(until) {
			until = end
		}
	}
	if !c.Now().Before(until) {
		return nil, ErrNoSession
	}
	return &Reader{transport: transport, now: c.Now, until: until, userAgent: c.UserAgent, access: s.AccessToken}, nil
}

// Schedule reads MyItmoApi's personal schedule for at most the watcher's eight Moscow days.
func (r *Reader) Schedule(ctx context.Context, start, end time.Time) ([]watch.Lesson, error) {
	first, last, err := project.ScheduleDates(start, end)
	if err != nil || end.Sub(start) > 8*24*time.Hour {
		return nil, errWatchRead
	}
	q := url.Values{"date_start": {first}, "date_end": {last}}
	reply, err := r.get(ctx, scheduleURL+"?"+q.Encode(), maxBody)
	if err != nil {
		return nil, err
	}
	return project.Schedule(start, end, reply)
}

// Marks reads every programme in the half-year. One deadline and one total
// byte limit cover the entire observation. Never return a partial recordbook.
func (r *Reader) Marks(ctx context.Context, yearStart, half int) ([]watch.Mark, error) {
	if yearStart < 1000 || yearStart > 9998 || (half != 1 && half != 2) {
		return nil, errWatchRead
	}
	ctx, cancel := context.WithTimeout(ctx, watchTimeout)
	defer cancel()
	programs, err := r.get(ctx, recordBookURL+"specializations", maxBody)
	if err != nil {
		return nil, err
	}
	periods, err := project.Periods(yearStart, half, programs)
	if err != nil {
		return nil, err
	}
	left := maxBody - len(programs.Body)
	books := make(map[project.Period]project.Reply)
	for _, p := range periods {
		path := strconv.FormatInt(p.ProgramID, 10) + "/" + strconv.Itoa(p.Semester)
		reply, err := r.get(ctx, recordBookURL+path, left)
		if err != nil {
			return nil, err
		}
		left -= len(reply.Body)
		books[p] = reply
	}
	return project.Marks(periods, books)
}

// Pass uses the separate QR service with the same bearer, as in MyItmoApi's QrApi.
func (r *Reader) Pass(ctx context.Context) (string, error) {
	reply, err := r.get(ctx, passURL, maxBody)
	if err != nil {
		return "", err
	}
	return project.Pass(reply)
}

// Use only the shared budget transport, not the mutable client's cookie jar,
// redirect policy, 401 retry or refresh path. Never expose a URL or error body.
func (r *Reader) get(ctx context.Context, endpoint string, limit int) (project.Reply, error) {
	var empty project.Reply
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if r == nil || r.now == nil || r.transport == nil || r.access == "" {
		return empty, ErrNoSession
	}
	remaining := r.until.Sub(r.now())
	if remaining <= 0 {
		return empty, ErrNoSession
	}
	if limit <= 0 {
		return empty, errWatchRead
	}
	ctx, cancel := context.WithTimeout(budget.ForWatch(ctx), min(remaining, watchTimeout))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return empty, errWatchRead
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "ru")
	req.Header.Set("User-Agent", r.userAgent)
	req.Header.Set("Authorization", "Bearer "+r.access)
	client := http.Client{Transport: r.transport, CheckRedirect: NoRedirects}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return empty, ctx.Err()
		}
		if errors.Is(err, budget.ErrExceeded) {
			return empty, budget.ErrExceeded
		}
		return empty, errWatchRead
	}
	defer resp.Body.Close()
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if resp.StatusCode != http.StatusOK {
		return empty, &HTTPError{Status: resp.StatusCode}
	}
	if resp.ContentLength > int64(limit) {
		return empty, errWatchRead
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if err != nil || len(body) > limit || resp.ContentLength >= 0 && resp.ContentLength != int64(len(body)) {
		return empty, errWatchRead
	}
	if !r.now().Before(r.until) {
		return empty, ErrNoSession
	}
	return project.Reply{Status: resp.StatusCode, Body: body}, nil
}
