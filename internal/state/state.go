// Package state keeps the agent's files: the connection token, the ITMO session and the poll state.
package state

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

const (
	// MaxSeen is how many handled event ids the agent remembers.
	MaxSeen = 1000
	// MaxHistory is how many recent events and sport attempts status shows.
	MaxHistory = 10
)

type Files struct {
	Dir       string
	TokenPath string
	// A retained login has a different owner. Readers use the active login
	// from its authenticated record. Never route a write to the JSON path.
	Retained interface {
		Token() (string, error)
		Session() (Session, int64, bool, error)
	}
}

var errRetained = errors.New("retained login requires its owner")

func (f Files) SessionPath() string { return filepath.Join(f.Dir, "session.json") }
func (f Files) StatePath() string   { return filepath.Join(f.Dir, "state.json") }

// Session is the agent's own ITMO.ID session. It is secret: String and LogValue never print it.
type Session struct {
	Isu int64 `json:"isu"`
	// Sid and ExpiresAt name the session at ITMO.ID: it ends at ExpiresAt, 90 days after the sign-in on the phone,
	// however often it refreshes.
	Sid              string        `json:"sid"`
	ExpiresAt        time.Time     `json:"expiresAt"`
	RefreshToken     string        `json:"refreshToken"`
	RefreshExpiresAt time.Time     `json:"refreshExpiresAt"`
	AccessToken      string        `json:"accessToken,omitempty"`
	AccessExpiresAt  time.Time     `json:"accessExpiresAt"`
	RefreshedAt      time.Time     `json:"refreshedAt"`
	SSO              *SingleSignOn `json:"-"`
	// Copy this marker on refresh, including when the optional grant expires.
	protectedFor sessionBinding
}

func (Session) String() string       { return "Session[redacted]" }
func (Session) GoString() string     { return "Session[redacted]" }
func (Session) LogValue() slog.Value { return slog.StringValue("[redacted]") }
func (s Session) Valid() bool        { return s.RefreshToken != "" }

// State is what the poll loop persists between runs.
type State struct {
	Cursor     int64     `json:"cursor"`
	Seen       []string  `json:"seen"`
	LastPollAt time.Time `json:"lastPollAt"`
	LastError  string    `json:"lastError,omitempty"`
	// SessionClosedMtime is the session file's mtime (Unix ns) when ITMO closed that session; 0 when open.
	SessionClosedMtime int64 `json:"sessionClosedMtime,omitempty"`
	// Disambiguate two different QR sessions on a volume with coarse timestamps.
	// Older state files have only the timestamp.
	SessionClosedBinding string `json:"sessionClosedBinding,omitempty"`
	// Events and Sport are the recent history for status, oldest first; no names or lesson titles.
	Events []EventRecord  `json:"events,omitempty"`
	Sport  []SportAttempt `json:"sport,omitempty"`
	Watch  *WatchRecord   `json:"watch,omitempty"`
}

// WatchRecord binds fingerprints to one agent session. No account number,
// session id or sheet selector is written to the poll file.
type WatchRecord struct {
	Binding string      `json:"binding"`
	Data    watch.State `json:"data"`
}

type EventRecord struct {
	At   time.Time `json:"at"`
	Seq  int64     `json:"seq"`
	Type string    `json:"type"`
}

// SportAttempt is one booking decision; Outcome is SIGNED_IN, ALREADY_BOOKED, NO_CAPACITY, REJECTED or RETRY_LATER.
type SportAttempt struct {
	At       time.Time `json:"at"`
	Queue    string    `json:"queue"`
	LessonID int64     `json:"lessonId"`
	Start    time.Time `json:"start"`
	Outcome  string    `json:"outcome"`
}

func (s *State) AddEvent(e EventRecord)  { s.Events = keepLast(append(s.Events, e), MaxHistory) }
func (s *State) AddSport(a SportAttempt) { s.Sport = keepLast(append(s.Sport, a), MaxHistory) }

func (s *State) HasSeen(id string) bool { return slices.Contains(s.Seen, id) }

func (s *State) MarkSeen(id string) { s.Seen = keepLast(append(s.Seen, id), MaxSeen) }

func keepLast[T any](xs []T, n int) []T {
	if over := len(xs) - n; over > 0 {
		return slices.Delete(xs, 0, over)
	}
	return xs
}

// WriteAtomic writes through a temporary file and a rename, so readers never see half a file.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	return publish(path, data, perm, os.Rename)
}

func publish(path string, data []byte, perm os.FileMode, install func(tmp, path string) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return install(tmp.Name(), path)
}

func (f Files) Token() (string, error) {
	if f.Retained != nil {
		return f.Retained.Token()
	}
	b, err := os.ReadFile(f.TokenPath)
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", errors.New("connection token file is empty")
	}
	return t, nil
}

func (f Files) SaveToken(token string) error {
	if f.Retained != nil {
		return errRetained
	}
	return WriteAtomic(f.TokenPath, []byte(token+"\n"), 0o600)
}

// CreatePair stages each file on its own volume. A running service wakes up on
// the token, so publish it last. Neither link can replace a concurrent pairing.
func (f Files) CreatePair(token string, session Session) error {
	if f.Retained != nil {
		return errRetained
	}
	b, err := encodeSession(session, token)
	if err != nil {
		return err
	}
	defer clear(b)
	return publish(f.TokenPath, []byte(token+"\n"), 0o600, func(stagedToken, tokenPath string) error {
		return publish(f.SessionPath(), b, 0o600, func(stagedSession, path string) error {
			if err := os.Link(stagedSession, path); err != nil {
				return err
			}
			if err := os.Link(stagedToken, tokenPath); err != nil {
				// Only roll back our own session, never a replacement.
				staged, e1 := os.Stat(stagedSession)
				current, e2 := os.Lstat(path)
				if e1 == nil && e2 == nil && os.SameFile(staged, current) {
					return errors.Join(err, os.Remove(path))
				}
				return err
			}
			return nil
		})
	})
}

// Session returns the stored session and the file's mtime, or ok=false when there is none.
func (f Files) Session() (s Session, mtime int64, ok bool, err error) {
	if f.Retained != nil {
		return f.Retained.Session()
	}
	file, err := os.Open(f.SessionPath())
	if errors.Is(err, os.ErrNotExist) {
		return Session{}, 0, false, nil
	}
	if err != nil {
		return Session{}, 0, false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Session{}, 0, false, err
	}
	b, err := io.ReadAll(file)
	if err != nil {
		return Session{}, 0, false, err
	}
	defer clear(b)
	s, err = f.decodeSession(b)
	if err != nil || !s.Valid() {
		return Session{}, 0, false, errors.New("session.json is damaged")
	}
	return s, info.ModTime().UnixNano(), true, nil
}

func (f Files) SessionMtime() (int64, bool) {
	fi, err := os.Stat(f.SessionPath())
	if err != nil {
		return 0, false
	}
	return fi.ModTime().UnixNano(), true
}

func (f Files) SaveSession(s Session) (int64, error) {
	if f.Retained != nil {
		return 0, errRetained
	}
	var token string
	if s.protected() {
		var err error
		if token, err = f.Token(); err != nil {
			return 0, err
		}
	}
	b, err := encodeSession(s, token)
	if err != nil {
		return 0, err
	}
	defer clear(b)
	if err := WriteAtomic(f.SessionPath(), b, 0o600); err != nil {
		return 0, err
	}
	m, _ := f.SessionMtime()
	return m, nil
}

// Wipe removes credentials, the closed-session marker and the watch baseline. Keep the event cursor and history.
func (f Files) Wipe() error {
	if f.Retained != nil {
		return errRetained
	}
	var errs []error
	for _, p := range []string{f.TokenPath, f.SessionPath()} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, f.ResetLoginState())...)
}

// ResetLoginState preserves the event cursor and history. The caller has
// already removed the appropriate credentials in its own storage format.
func (f Files) ResetLoginState() error {
	if s, err := f.State(); err == nil && (s.Watch != nil || s.SessionClosedMtime != 0 || s.SessionClosedBinding != "") {
		s.Watch = nil
		s.SessionClosedBinding, s.SessionClosedMtime = "", 0
		return f.SaveState(s)
	}
	return nil
}

func (f Files) State() (State, error) {
	var s State
	b, err := os.ReadFile(f.StatePath())
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

func (f Files) SaveState(s State) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return WriteAtomic(f.StatePath(), b, 0o600)
}
