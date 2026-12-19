package backend

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

// Signal implements watch.Signal. The caller enables only granted sources; Backend
// authorizes the whole batch against the current connection and registry. A success
// means accepted, not delivered. The watcher owns retries, never the HTTP client.
func (c *Client) Signal(ctx context.Context, kinds []watch.Kind) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.Token == "" {
		return errors.New("check signal needs a connection")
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
		case watch.Schedule, watch.Marks, watch.QR:
			if !slices.Contains(body.Kinds, k) {
				body.Kinds = append(body.Kinds, k)
			}
		default:
			return errors.New("unsupported check signal")
		}
	}
	err := c.do(ctx, http.MethodPost, "/api/client/signals", 0, body, nil)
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
	return errors.New("check signal failed")
}
