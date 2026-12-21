package state

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// SingleSignOn belongs only to the agent's explicitly approved ITMO.ID session.
// Neither the regular Session JSON nor a standalone encoding can expose it.
type SingleSignOn struct {
	Value     string    `json:"-"`
	ExpiresAt time.Time `json:"-"`
}

func (SingleSignOn) String() string       { return "SingleSignOn[redacted]" }
func (SingleSignOn) GoString() string     { return "SingleSignOn[redacted]" }
func (SingleSignOn) LogValue() slog.Value { return slog.StringValue("[redacted]") }

const sealedPrefix = "iw-session-v1."

var errProtectedSession = errors.New("invalid protected session")

type sessionBinding [sha256.Size]byte

func (s Session) protected() bool {
	return s.SSO != nil || s.protectedFor != (sessionBinding{})
}

// The connection token is unique to this installation. A backup containing
// both files can unlock the login and must be protected like the login itself.
func sessionCipher(token string) (cipher.AEAD, error) {
	if !strings.HasPrefix(token, "iwc_") || len(token) < 4+43 || strings.TrimSpace(token) != token {
		return nil, errProtectedSession
	}
	key, err := hkdf.Key(sha256.New, []byte(token), nil, "itmo-widgets-agent local session v1", 32)
	if err != nil {
		return nil, errProtectedSession
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errProtectedSession
	}
	return cipher.NewGCMWithRandomNonce(block)
}

type protectedSession struct {
	Session
	Identity          string    `json:"identity,omitempty"`
	IdentityExpiresAt time.Time `json:"identityExpiresAt,omitzero"`
}

func (s Session) validForStorage() bool {
	return s.Valid() && s.Isu > 0 && s.Sid != "" && !s.ExpiresAt.IsZero() &&
		(s.SSO == nil || strings.TrimSpace(s.SSO.Value) != "" &&
			!s.SSO.ExpiresAt.IsZero() && !s.SSO.ExpiresAt.After(s.ExpiresAt))
}

func encodeSession(s Session, token string) ([]byte, error) {
	if !s.protected() {
		return json.Marshal(s)
	}
	if !s.validForStorage() || s.protectedFor != (sessionBinding{}) && s.protectedFor != sha256.Sum256([]byte(token)) {
		return nil, errProtectedSession
	}
	aead, err := sessionCipher(token)
	if err != nil {
		return nil, err
	}
	record := protectedSession{Session: s}
	if s.SSO != nil {
		record.Identity, record.IdentityExpiresAt = s.SSO.Value, s.SSO.ExpiresAt
	}
	plain, err := json.Marshal(record)
	if err != nil {
		return nil, errProtectedSession
	}
	defer clear(plain)
	sealed := aead.Seal(nil, nil, plain, []byte(sealedPrefix))
	return json.Marshal(sealedPrefix + base64.RawURLEncoding.EncodeToString(sealed))
}

// Older sessions are JSON objects. Protected sessions are JSON strings, so
// an unsupported version or failed authentication cannot fall back to plaintext.
func (f Files) decodeSession(data []byte) (Session, error) {
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		var s Session
		err := json.Unmarshal(data, &s)
		return s, err
	}
	var envelope string
	if json.Unmarshal(data, &envelope) != nil || !strings.HasPrefix(envelope, sealedPrefix) {
		return Session{}, errProtectedSession
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(envelope[len(sealedPrefix):])
	if err != nil {
		return Session{}, errProtectedSession
	}
	token, err := f.Token()
	if err != nil {
		return Session{}, err
	}
	aead, err := sessionCipher(token)
	if err != nil {
		return Session{}, err
	}
	plain, err := aead.Open(nil, nil, sealed, []byte(sealedPrefix))
	if err != nil {
		return Session{}, errProtectedSession
	}
	defer clear(plain)
	var record protectedSession
	if json.Unmarshal(plain, &record) != nil {
		return Session{}, errProtectedSession
	}
	s := record.Session
	s.protectedFor = sha256.Sum256([]byte(token))
	if record.Identity != "" || !record.IdentityExpiresAt.IsZero() {
		s.SSO = &SingleSignOn{Value: record.Identity, ExpiresAt: record.IdentityExpiresAt}
	}
	if !s.validForStorage() {
		return Session{}, errProtectedSession
	}
	return s, nil
}
