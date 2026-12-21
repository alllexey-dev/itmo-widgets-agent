package backend

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

// WatchAccess gets the permissions of this connection, not all of the owner's
// devices. Match the agent's own installed session before returning a source.
// A network failure suspends checks; a denied or obsolete session clears them.
func (c *Client) WatchAccess(ctx context.Context, isu int64, sid string, now time.Time) ([]watch.Kind, error) {
	var me ClientMe
	err := c.watchRequest(ctx, http.MethodGet, "/api/client/me", nil, &me)
	if StatusOf(err) == http.StatusUnauthorized || StatusOf(err) == http.StatusForbidden {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	conn := me.Connection
	if isu <= 0 || sid == "" || me.Isu != isu || conn.ID == "" || conn.Client != "agent" ||
		conn.RevokedAt != nil || conn.ClientID != AgentClientID ||
		conn.Itmo == nil || conn.Itmo.Sid != sid || !conn.Itmo.ExpiresAt.After(now) ||
		conn.ItmoStatus != "ok" || !slices.Contains(conn.ItmoGrants, RefreshGrantID) {
		return nil, nil
	}
	var kinds []watch.Kind
	for _, scope := range conn.Scopes {
		if !scope.Granted {
			continue
		}
		switch scope.Scope.ID {
		case "watch:schedule":
			kinds = append(kinds, watch.Schedule)
		case "watch:marks":
			kinds = append(kinds, watch.Marks, watch.Sheets)
		case "watch:bars":
			if slices.Contains(conn.ItmoGrants, SSOGrantID) {
				kinds = append(kinds, watch.Bars)
			}
		case "watch:qr":
			kinds = append(kinds, watch.QR)
		}
	}
	return kinds, nil
}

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
		case watch.Schedule, watch.Marks, watch.QR, watch.Sheets, watch.Bars:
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
