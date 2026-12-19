package backend

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

// Signal implements watch.Signal. The caller enables only granted sources; Backend
// authorizes the whole batch against the current connection and registry. A success
// means accepted, not delivered. The watcher owns retries, never the HTTP client.
func (c *Client) Signal(ctx context.Context, kinds []watch.Kind) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The wire limit applies before deduplication. Never marshal an arbitrary
	// string as a kind: even a mixed batch must fail before the first request.
	if len(kinds) == 0 || len(kinds) > 5 {
		return errors.New("invalid check signal size")
	}
	var body struct {
		Kinds []watch.Kind `json:"kinds"`
	}
	for _, k := range kinds {
		switch k {
		case watch.Schedule, watch.Marks, watch.QR, watch.Sheets:
			if !slices.Contains(body.Kinds, k) {
				body.Kinds = append(body.Kinds, k)
			}
		default:
			return errors.New("unsupported check signal")
		}
	}
	return c.watchRequest(ctx, http.MethodPost, "/api/client/signals", body, nil)
}

// Watch requests never follow a redirect or carry cookies. In particular a
// login page cannot be mistaken for a successful deletion of all settings.
func (c *Client) watchRequest(ctx context.Context, method, path string, in, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.Token == "" || c.HTTP == nil {
		return errors.New("watch request needs a connection")
	}
	client := *c
	client.HTTP = &http.Client{
		Transport: c.HTTP.Transport, Timeout: c.HTTP.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	err := client.doBounded(ctx, method, path, 15*time.Second, in, out, 2<<20)
	if err == nil {
		return nil
	}
	// Keep the status and known codes for the caller. A transport error may
	// include a URL and an untrusted error code can contain arbitrary text.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if status := StatusOf(err); status != 0 {
		code := CodeOf(err)
		switch code {
		case "unauthorized", "access_denied", "permission_denied", "rate_limited", "invalid_request", "invalid_request_data":
		default:
			code = ""
		}
		return &APIError{Status: status, Code: code}
	}
	return errors.New("watch request failed")
}
