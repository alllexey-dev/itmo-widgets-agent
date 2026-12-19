// Package sheetcsv reads anonymous Google Sheets CSV exports. A Reader owns
// its anonymous transport and one watcher allowance for all Google hosts.
package sheetcsv

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
)

const (
	docsHost        = "docs.google.com"
	maxRedirects    = 5
	maxBytes        = 5 << 20
	timeout         = 10 * time.Second
	requestsPerHour = 60
)

var (
	sheetIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{20,128}$`)
	shardPattern   = regexp.MustCompile(`^doc-[a-z0-9-]+-sheets\.googleusercontent\.com$`)
	ErrUnavailable = errors.New("sheet CSV unavailable")
	ErrTooLarge    = errors.New("sheet CSV too large")
)

// Reader is safe to share between tabs and polls. Keep one for the life of
// the agent: each GET, including each redirect, spends one of 60 per hour.
type Reader struct {
	transport *budget.Transport
}

// New uses a private transport without a proxy, cookie jar, credentials,
// transparent compression or automatic retries on reused connections.
func New(now func() time.Time) *Reader {
	return newReader(&http.Transport{
		DisableCompression:     true,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 64 << 10,
	}, now)
}

func newReader(base http.RoundTripper, now func() time.Time) *Reader {
	return &Reader{transport: budget.NewWithWatch(googleTransport{base}, 0, requestsPerHour, time.Hour, now)}
}

// The budget keys on URL.Host. Bill every hop to docs.google.com, retaining
// the validated destination in Request.Host. Restore it for both DNS and TLS
// only after admission. The transport is private and never takes caller URLs.
type googleTransport struct{ base http.RoundTripper }

func (t googleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	actual := req.Clone(req.Context())
	actual.URL.Host = req.Host
	return t.base.RoundTrip(actual)
}

// OpenCSV returns a stream for a single public tab. The 10 s deadline covers
// all redirects and body reads. Read to EOF and Close even on an early exit.
// Errors never contain URLs or upstream data. A spent budget is budget.ErrExceeded.
func (r *Reader) OpenCSV(ctx context.Context, sheetID string, gid int64) (io.ReadCloser, error) {
	if !sheetIDPattern.MatchString(sheetID) || gid < 0 || gid > 999999999999 {
		return nil, ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(budget.ForWatch(ctx), timeout)
	body, err := r.open(ctx, sheetID, strconv.FormatInt(gid, 10))
	if err != nil {
		cancel()
		return nil, err
	}
	// A caller can stop reading at any point. Also interrupt a blocked body
	// when the tab's deadline or the caller's permission expires.
	closeBody := sync.OnceValue(body.Close)
	stop := context.AfterFunc(ctx, func() { _ = closeBody() })
	closeStream := sync.OnceValue(func() error {
		stop()
		err := ctx.Err()
		cancel()
		if closeBody() != nil && err == nil {
			return ErrUnavailable
		}
		return err
	})
	input := bufio.NewReaderSize(io.LimitReader(body, maxBytes+1), 512)
	prefix, err := input.Peek(512)
	sample := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(prefix), []byte("\xef\xbb\xbf")))
	if err != nil && err != io.EOF || len(sample) == 0 || sample[0] == '<' ||
		bytes.Contains(sample, []byte("ServiceLogin")) || bytes.Contains(sample, []byte("accounts.google.com/signin")) ||
		!strings.HasPrefix(http.DetectContentType(sample), "text/plain") {
		failure := readFailure(ctx)
		_ = closeStream()
		return nil, failure
	}
	return &stream{ctx: ctx, input: input, remaining: maxBytes, close: closeStream}, nil
}

func (r *Reader) open(ctx context.Context, id, gid string) (io.ReadCloser, error) {
	path := "/spreadsheets/d/" + id + "/export"
	target := &url.URL{Scheme: "https", Host: docsHost, Path: path, RawQuery: "format=csv&gid=" + gid}
	for hop := 0; hop <= maxRedirects; hop++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		billed := *target
		billed.Host = docsHost
		req := (&http.Request{Method: http.MethodGet, URL: &billed, Host: target.Host, Header: http.Header{
			"Accept":          {"text/csv"},
			"Accept-Encoding": {"identity"},
		}}).WithContext(ctx)
		resp, err := r.transport.RoundTrip(req)
		if err != nil {
			if err == budget.ErrExceeded {
				return nil, err
			}
			return nil, readFailure(ctx)
		}
		switch resp.StatusCode {
		case http.StatusOK:
			if resp.ContentLength > maxBytes {
				resp.Body.Close()
				return nil, ErrTooLarge
			}
			media, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
			if err != nil || len(resp.Header.Values("Content-Type")) != 1 || media != "text/csv" ||
				(params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) ||
				len(resp.Header.Values("Content-Encoding")) != 0 {
				resp.Body.Close()
				return nil, ErrUnavailable
			}
			return resp.Body, nil
		case http.StatusRequestEntityTooLarge:
			resp.Body.Close()
			return nil, ErrTooLarge
		case 301, 302, 303, 307, 308:
			resp.Body.Close()
			next := redirect(target, resp.Header.Values("Location"), path, gid)
			if next == nil {
				return nil, ErrUnavailable
			}
			target = next
		default:
			resp.Body.Close()
			return nil, ErrUnavailable
		}
	}
	return nil, ErrUnavailable
}

func redirect(current *url.URL, locations []string, exportPath, gid string) *url.URL {
	if len(locations) != 1 || locations[0] == "" {
		return nil
	}
	next, err := current.Parse(locations[0])
	if err != nil || next.Scheme != "https" || next.Opaque != "" || next.User != nil || next.Fragment != "" ||
		strings.Contains(next.Path, "/ServiceLogin") || strings.Contains(next.Path, "\\") {
		return nil
	}
	next.Host = strings.ToLower(next.Host)
	q, err := url.ParseQuery(next.RawQuery)
	if err != nil || len(q["gid"]) > 1 || len(q["format"]) > 1 ||
		(q.Has("gid") && q.Get("gid") != gid) || (q.Has("format") && q.Get("format") != "csv") {
		return nil
	}
	switch {
	case next.Host == docsHost && next.EscapedPath() == exportPath && q.Has("gid") && q.Has("format"):
		return next
	case shardPattern.MatchString(next.Host) && strings.HasPrefix(next.EscapedPath(), "/export/") &&
		path.Clean(next.Path) == next.Path:
		return next
	}
	return nil
}

func readFailure(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrUnavailable
}

type stream struct {
	ctx       context.Context
	input     *bufio.Reader
	remaining int
	close     func() error
}

func (s *stream) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if s.remaining < 0 {
		return 0, ErrTooLarge
	}
	n, err := s.input.Read(p)
	if n > s.remaining {
		// The extra byte proves overflow but never goes to the CSV parser.
		n = s.remaining
		s.remaining = -1
		return n, ErrTooLarge
	}
	s.remaining -= n
	if err != nil && err != io.EOF {
		return n, readFailure(s.ctx)
	}
	return n, err
}

func (s *stream) Close() error { return s.close() }
