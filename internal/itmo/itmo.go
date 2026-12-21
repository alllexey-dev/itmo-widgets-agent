// Package itmo is the agent's minimal client for ITMO.ID and My ITMO: token refresh, logout of its own session, chosen
// sport lessons and the sport sign-up. The separate read-only watch adapter cannot refresh or sign in.
// MyItmoApi (github.com/alllexey123/MyItmoApi) is the reference implementation.
package itmo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

const (
	issuer          = "https://id.itmo.ru/auth/realms/itmo"
	DefaultTokenURL = issuer + "/protocol/openid-connect/token"
	DefaultBaseURL  = "https://my.itmo.ru"
	clientID        = "student-personal-cabinet"
	refusalPrefix   = "нельзя записать студента: "
	noPlaces        = "нет свободных мест на занятии"
	// NoCapacityMessage is the bare refusal; older servers append student and lesson context.
	NoCapacityMessage = refusalPrefix + noPlaces
	accessSkew        = 30 * time.Second
	maxBody           = 4 << 20
)

var (
	// ErrSessionClosed means ITMO.ID ended the session: an OAuth error from the token endpoint, or MyITMO still
	// answering 401 after a refresh. Never retried.
	ErrSessionClosed = errors.New("ITMO session closed")
	ErrNoSession     = errors.New("no ITMO session")
	errMalformed     = errors.New("MyITMO answer is malformed")
	errUnconfirmed   = errors.New("sport refusal could not be confirmed")
)

// APIError is MyITMO's error envelope (error_code or code not 0), which may come with any HTTP status.
type APIError struct {
	Status  int
	Code    int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("MyITMO error code %d (HTTP %d)", e.Code, e.Status)
}

type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return fmt.Sprintf("ITMO HTTP %d", e.Status) }

type Client struct {
	HTTP      *http.Client
	TokenURL  string
	BaseURL   string
	UserAgent string
	Now       func() time.Time
	// Save persists a rotation against the previous credentials; nil keeps it in memory only.
	Save func(previous, next state.Session) error

	session *state.Session
}

func (c *Client) SetSession(s *state.Session) { c.session = s }

// Session returns the current session; nil when there is none.
func (c *Client) Session() *state.Session { return c.session }

// Refresh exchanges the refresh token for a new token set and stores it.
func (c *Client) Refresh(ctx context.Context) error {
	_, err := c.refresh(ctx)
	return err
}

// Keep the identity proof in memory only. An isolated delivery client checks
// it before returning anything to the session owner.
func (c *Client) refresh(ctx context.Context) (string, error) {
	if c.session == nil {
		return "", ErrNoSession
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {c.session.RefreshToken},
		"client_id":     {clientID},
		// The 1.x wire form: plural "scopes", as MyItmoApi sends it.
		"scopes": {"openid profile"},
	}
	status, body, err := c.postForm(ctx, c.TokenURL, form)
	if err != nil {
		return "", err
	}
	defer clear(body)
	if status >= 500 {
		return "", &HTTPError{status}
	}
	var wire struct {
		Error            string `json:"error"`
		AccessToken      string `json:"access_token"`
		ExpiresIn        int64  `json:"expires_in"`
		RefreshToken     string `json:"refresh_token"`
		RefreshExpiresIn int64  `json:"refresh_expires_in"`
		IDToken          string `json:"id_token"`
	}
	parseErr := json.Unmarshal(body, &wire)
	if strings.TrimSpace(wire.Error) != "" {
		return "", ErrSessionClosed
	}
	if status/100 != 2 {
		return "", &HTTPError{status}
	}
	if parseErr != nil || wire.AccessToken == "" || wire.RefreshToken == "" || wire.IDToken == "" ||
		wire.ExpiresIn < 0 || wire.RefreshExpiresIn < 0 {
		return "", errors.New("ITMO.ID token answer is malformed")
	}
	now := c.Now()
	// A refresh rotates only the My ITMO token set. Never extend the separate
	// SSO lifetime or send its value in a refresh request.
	previous := *c.session
	next := previous
	if next.SSO != nil && !now.Before(next.SSO.ExpiresAt) {
		next.SSO = nil
	}
	next.RefreshToken = wire.RefreshToken
	next.RefreshExpiresAt = now.Add(time.Duration(wire.RefreshExpiresIn) * time.Second)
	next.AccessToken = wire.AccessToken
	next.AccessExpiresAt = now.Add(time.Duration(wire.ExpiresIn) * time.Second)
	next.RefreshedAt = now
	c.session = &next
	if c.Save != nil {
		return "", c.Save(previous, next)
	}
	return wire.IDToken, nil
}

// Logout ends this session at ITMO.ID: the OIDC logout with its refresh token ends exactly its sid, other sessions of
// the account live. An OAuth error answer means the session had already ended, which is success too.
func (c *Client) Logout(ctx context.Context, refreshToken string) error {
	form := url.Values{"client_id": {clientID}, "refresh_token": {refreshToken}}
	status, body, err := c.postForm(ctx, strings.TrimSuffix(c.TokenURL, "/token")+"/logout", form)
	if err != nil || status/100 == 2 {
		return err
	}
	var wire struct {
		Error string `json:"error"`
	}
	if status < 500 && json.Unmarshal(body, &wire) == nil && strings.TrimSpace(wire.Error) != "" {
		return nil
	}
	return &HTTPError{status}
}

func (c *Client) postForm(ctx context.Context, endpoint string, form url.Values) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", c.UserAgent)
	return c.send(req)
}

// ChosenLesson is a lesson the student is signed up for.
type ChosenLesson struct {
	ID  int64
	End time.Time
}

// Chosen reads GET /api/sport/sign/chosen: result[].lesson_groups[].lessons[].
func (c *Client) Chosen(ctx context.Context) ([]ChosenLesson, error) {
	return c.chosen(ctx, 0)
}

// A rejection needs positive evidence or a complete negative answer. A weekday slot is not a dated booking.
func (c *Client) chosen(ctx context.Context, verifyID int64) ([]ChosenLesson, error) {
	var result []struct {
		LessonGroups []struct {
			HasFutureLessons bool `json:"has_future_lessons"`
			Weekdays         []struct {
				ID int64 `json:"id"`
			} `json:"weekdays"`
			Lessons []struct {
				ID      int64  `json:"id"`
				DateEnd string `json:"date_end"`
			} `json:"lessons"`
		} `json:"lesson_groups"`
	}
	if err := c.call(ctx, http.MethodGet, "/api/sport/sign/chosen", nil, &result); err != nil {
		return nil, err
	}
	var out []ChosenLesson
	for _, section := range result {
		if verifyID != 0 && section.LessonGroups == nil {
			return nil, errUnconfirmed
		}
		for _, group := range section.LessonGroups {
			if verifyID != 0 {
				if group.Lessons == nil || group.HasFutureLessons && len(group.Lessons) == 0 {
					return nil, errUnconfirmed
				}
				for _, slot := range group.Weekdays {
					if slot.ID <= 0 || slot.ID == verifyID {
						return nil, errUnconfirmed
					}
				}
			}
			for _, l := range group.Lessons {
				if verifyID != 0 && l.ID <= 0 {
					return nil, errUnconfirmed
				}
				end, _ := time.Parse(time.RFC3339, l.DateEnd)
				out = append(out, ChosenLesson{ID: l.ID, End: end})
			}
		}
	}
	return out, nil
}

// BookedAfterRejection rechecks /chosen after another device may have won the race. A true result
// confirms the booking. An inconclusive response must never turn into a queue cancellation.
func (c *Client) BookedAfterRejection(ctx context.Context, lessonID int64, refusal error) (bool, error) {
	var api *APIError
	if lessonID <= 0 || !errors.As(refusal, &api) || Classify(refusal) != Rejected {
		return false, errUnconfirmed
	}
	chosen, err := c.chosen(ctx, lessonID)
	if err != nil {
		return false, err
	}
	for _, l := range chosen {
		if l.ID == lessonID {
			return true, nil
		}
	}
	// Unlike the phone's personal calendar, /chosen can miss a booking. An explicit conflict
	// with an existing booking makes a negative result inconclusive. Never log the wire text.
	message := strings.ToLower(strings.Join(strings.Fields(api.Message), " "))
	if message == "" || message == strings.TrimSpace(refusalPrefix) ||
		strings.Contains(message, "есть запись") || strings.Contains(message, "уже запис") ||
		strings.Contains(message, "запись уже") || strings.Contains(message, "already booked") ||
		strings.Contains(message, "already enrolled") || strings.Contains(message, "already signed up") {
		return false, errUnconfirmed
	}
	return false, nil
}

// Outcome of a sign-up, mapped like MyItmoApi's SportSignResult.
type Outcome int

const (
	RetryLater Outcome = iota
	SignedIn
	NoCapacity
	Rejected
)

func (o Outcome) String() string {
	return [...]string{"RETRY_LATER", "SIGNED_IN", "NO_CAPACITY", "REJECTED"}[o]
}

// SignIn posts POST /api/sport/sign/schedule/lessons [id]. The error is returned too, so callers can tell a closed
// session from other retriable failures.
func (c *Client) SignIn(ctx context.Context, lessonID int64) (Outcome, error) {
	// Like SportApi.signInLessons, expect a non-null List<Long>. A malformed 2xx is not a booking.
	var ids []json.Number
	err := c.call(ctx, http.MethodPost, "/api/sport/sign/schedule/lessons", []int64{lessonID}, &ids)
	if err == nil {
		for _, id := range ids {
			if _, parseErr := id.Int64(); parseErr != nil {
				return RetryLater, errMalformed
			}
		}
	}
	return Classify(err), err
}

// Classify mirrors SportSignResult: HTTP 400 with code 137 and legacy 2xx refusals decide about
// the lesson. Session and access errors say nothing about it.
func Classify(err error) Outcome {
	if err == nil {
		return SignedIn
	}
	var api *APIError
	if !errors.As(err, &api) || api == nil || api.Code == 0 || api.Code == 401 || api.Code == 403 || api.Code == 404 {
		return RetryLater
	}
	if api.Status/100 != 2 && !(api.Status == http.StatusBadRequest && api.Code == 137) {
		return RetryLater
	}
	// A comma immediately after the capacity reason starts another reason. A comma inside
	// a legacy context such as "(student ..., lesson ...)" does not.
	_, reasons, _ := strings.Cut(api.Message, refusalPrefix)
	tail, full := strings.CutPrefix(strings.TrimSpace(reasons), noPlaces)
	if full && !strings.HasPrefix(strings.TrimSpace(tail), ",") {
		return NoCapacity
	}
	return Rejected
}

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	for attempt := 0; ; attempt++ {
		if c.session == nil {
			return ErrNoSession
		}
		if c.session.AccessToken == "" || !c.Now().Add(accessSkew).Before(c.session.AccessExpiresAt) {
			if err := c.Refresh(ctx); err != nil {
				return err
			}
		}
		status, env, err := c.request(ctx, method, path, in)
		if err != nil {
			return err
		}
		if err := env.apiError(status); err != nil {
			return err
		}
		if status == http.StatusUnauthorized {
			if attempt == 0 {
				c.session.AccessToken = ""
				continue
			}
			return ErrSessionClosed
		}
		if status/100 != 2 {
			return &HTTPError{status}
		}
		if env == nil || bytes.Equal(env.Result, []byte("null")) || json.Unmarshal(env.Result, out) != nil {
			return errMalformed
		}
		return nil
	}
}

type envelope struct {
	ErrorCode    *json.Number    `json:"error_code"`
	ErrorMessage any             `json:"error_message"`
	Code         *json.Number    `json:"code"`
	Message      any             `json:"message"`
	Result       json.RawMessage `json:"result"`
}

// ItmoTransport checks the standard envelope before the legacy one. Both may quote an integer.
func (e *envelope) apiError(status int) error {
	if e == nil {
		return nil
	}
	number, message := e.ErrorCode, e.ErrorMessage
	if number == nil {
		number, message = e.Code, e.Message
	}
	if number == nil {
		return nil
	}
	code, err := strconv.ParseInt(number.String(), 10, 32)
	if err != nil {
		return errMalformed
	}
	if code == 0 {
		return nil
	}
	text, _ := message.(string)
	return &APIError{Status: status, Code: int(code), Message: text}
}

func (c *Client) request(ctx context.Context, method, path string, in any) (int, *envelope, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.session.AccessToken)
	req.Header.Set("Accept-Language", "ru")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	status, raw, err := c.send(req)
	if err != nil {
		return 0, nil, err
	}
	var env envelope
	if json.Unmarshal(raw, &env) != nil {
		return status, nil, nil
	}
	return status, &env, nil
}

func (c *Client) send(req *http.Request) (int, []byte, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// url.Error keeps the URL only; tokens travel in headers and bodies, never in URLs.
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return resp.StatusCode, body, err
}

// NoRedirects is the CheckRedirect for ITMO clients: MyITMO answers are never followed.
func NoRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
