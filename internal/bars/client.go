package bars

import (
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/budget"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch/project"
)

// The callback is not the REST endpoint. See MyItmoApi's BarsConfiguration,
// BarsLogin and BarsClient. No request target comes from a redirect.
const (
	issuer       = "https://id.itmo.ru/auth/realms/itmo"
	authorize    = issuer + "/protocol/openid-connect/auth"
	callback     = "https://bars.itmo.ru/rest/login"
	rest         = "https://bars.itmo.ru/backend/rest/"
	login        = rest + "login"
	identityName = "KEYCLOAK_IDENTITY"
)

var errExpired = errors.New("BARS session expired")

func validIdentity(value string) bool {
	c := http.Cookie{Name: identityName, Value: value}
	return len(value) > 0 && len(value) <= 16384 && !strings.ContainsAny(value, " ,") && c.Valid() == nil
}

func bearer(h http.Header) string {
	fields := h.Values("Authorization")
	if len(fields) != 1 {
		return ""
	}
	value := fields[0]
	token, ok := strings.CutPrefix(value, "Bearer ")
	if !ok || len(value) < 16 || len(value) > 16384 || strings.ContainsAny(token, " ,\t\r\n") {
		return ""
	}
	return value
}

// One GET on the budget transport, without a cookie jar, redirect handling
// or retries. Never return an HTTP error that might contain the request URL.
func (b *round) send(endpoint string) (*http.Response, error) {
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	if b.left <= 0 || !b.now().Before(b.expires) {
		return nil, errUnavailable
	}
	req, err := http.NewRequestWithContext(b.ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errUnavailable
	}
	req.Header.Set("User-Agent", "itmo-widgets-agent")
	req.Header.Set("Cache-Control", "no-store")
	switch {
	case strings.HasPrefix(endpoint, authorize+"?"):
		req.AddCookie(&http.Cookie{Name: identityName, Value: b.rotated})
	case strings.HasPrefix(endpoint, login+"?"):
		// Code exchange uses neither the SSO cookie nor a previous bearer.
	case strings.HasPrefix(endpoint, rest) && b.bearer != "":
		req.Header.Set("Authorization", b.bearer)
		req.Header.Set("Accept", "application/json")
	default:
		return nil, errUnavailable
	}
	res, err := b.transport.RoundTrip(req)
	if err != nil || res == nil || res.Body == nil {
		if b.ctx.Err() != nil {
			return nil, b.ctx.Err()
		}
		if errors.Is(err, budget.ErrExceeded) {
			return nil, budget.ErrExceeded
		}
		return nil, errUnavailable
	}
	return res, nil
}

func (b *round) authorize() (string, error) {
	state := rand.Text()
	q := url.Values{
		"response_type": {"code"}, "scope": {"openid"}, "client_id": {"bars"},
		"redirect_uri": {callback}, "state": {state},
	}
	res, err := b.send(authorize + "?" + q.Encode())
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	locations := res.Header.Values("Location")
	if res.StatusCode != http.StatusFound || len(locations) != 1 {
		return "", errUnavailable
	}
	location := locations[0]
	raw, ok := strings.CutPrefix(location, callback+"?")
	if !ok || len(location) > 16384 || strings.ContainsAny(raw, "#\\\r\n") {
		return "", errUnavailable
	}
	params, err := url.ParseQuery(raw)
	code := params.Get("code")
	if err != nil || params.Get("state") != state || params.Has("error") ||
		(params.Has("iss") && params.Get("iss") != issuer) ||
		len(code) > 4096 || strings.TrimSpace(code) == "" || strings.ContainsAny(code, "\x00\r\n") {
		return "", errUnavailable
	}
	for key, values := range params {
		if len(values) != 1 || (key != "code" && key != "state" && key != "session_state" && key != "iss") {
			return "", errUnavailable
		}
	}
	// Only the approved issuer can rotate this value, and only in memory.
	for _, c := range res.Cookies() {
		if c.Name == identityName && c.MaxAge >= 0 && (c.Expires.IsZero() || c.Expires.After(b.now())) && validIdentity(c.Value) {
			b.rotated = c.Value
		}
	}
	return code, nil
}

func (b *round) login() error {
	code, err := b.authorize()
	if err != nil {
		return err
	}
	q := url.Values{"code": {code}, "customRedirectUri": {callback}}
	res, err := b.send(login + "?" + q.Encode())
	if err != nil {
		return err
	}
	defer res.Body.Close()
	token := bearer(res.Header)
	if res.StatusCode != http.StatusOK || token == "" {
		return errUnavailable
	}
	b.bearer = token
	return nil
}

func (b *round) get(path string) (project.Reply, error) {
	res, err := b.send(rest + path)
	if err != nil {
		return project.Reply{}, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		b.bearer = ""
		return project.Reply{}, errExpired
	}
	if res.StatusCode != http.StatusOK || res.ContentLength > int64(b.left) {
		return project.Reply{}, errUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, int64(b.left)+1))
	if err != nil || len(body) > b.left || res.ContentLength >= 0 && res.ContentLength != int64(len(body)) {
		return project.Reply{}, errUnavailable
	}
	b.left -= len(body)
	if rotated := bearer(res.Header); rotated != "" {
		b.bearer = rotated
	}
	return project.Reply{Status: res.StatusCode, Body: body}, nil
}
