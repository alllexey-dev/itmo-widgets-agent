// Package pair implements the client side of a connection pairing: the ephemeral key, the QR and link, the claim and
// the checks of the sealed ITMO session (ITMO.Widgets connected-clients plan, section 5; Backend connections.md).
// The cryptography is the app's PairingCrypto byte for byte.
package pair

import (
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

const (
	KindConnect  = "CONNECT"
	KindRenew    = "RENEW"
	maxBundleAge = 15 * time.Minute
)

var b64 = base64.RawURLEncoding

// Suite: DHKEM(X25519, HKDF-SHA256) / HKDF-SHA256 / ChaCha20-Poly1305 (RFC 9180 ids 0x0020, 0x0001, 0x0003).
var (
	kem  = hpke.DHKEM(ecdh.X25519())
	kdf  = hpke.HKDFSHA256()
	aead = hpke.ChaCha20Poly1305()
)

// Target holds the ephemeral pairing secrets; they live in memory only.
type Target struct {
	key    hpke.PrivateKey
	PK     []byte
	Secret []byte
}

func NewTarget() (*Target, error) {
	key, err := kem.GenerateKey()
	if err != nil {
		return nil, err
	}
	pk := key.PublicKey().Bytes()
	s := make([]byte, 16)
	if _, err := rand.Read(s); err != nil {
		return nil, err
	}
	return &Target{key: key, PK: pk, Secret: s}, nil
}

// Commitment = SHA-256("iw-pair-commit-v1" || pk || s), base64url without padding.
func Commitment(pk, s []byte) string {
	h := sha256.New()
	h.Write([]byte("iw-pair-commit-v1"))
	h.Write(pk)
	h.Write(s)
	return b64.EncodeToString(h.Sum(nil))
}

// Info = "itmo-widgets pair v1" || 0x00 || challengeId || kind || 0x00 || s.
func Info(challengeID [16]byte, kind string, s []byte) []byte {
	out := append([]byte("itmo-widgets pair v1"), 0)
	out = append(out, challengeID[:]...)
	out = append(out, kind...)
	out = append(out, 0)
	return append(out, s...)
}

// Link is https://<host>/pair#v1.CODE.pk.s; everything after # stays on the device that opens it.
func Link(origin, code string, pk, s []byte) string {
	return fmt.Sprintf("%s/pair#v1.%s.%s.%s", origin, code, b64.EncodeToString(pk), b64.EncodeToString(s))
}

// ParseUUID turns a challenge UUID into its 16 bytes.
func ParseUUID(s string) ([16]byte, error) {
	var out [16]byte
	h := strings.ReplaceAll(s, "-", "")
	if len(h) != 32 || len(s) != 36 {
		return out, errors.New("challenge id is not a UUID")
	}
	_, err := hex.Decode(out[:], []byte(h))
	return out, err
}

// Bundle keeps only the requested item. No unrecognised credentials escape the decoder.
type Bundle struct {
	Isu            int64
	deliverySender []byte
	sso            *state.SingleSignOn
	Itmo           struct {
		Sid              string
		ExpiresAt        time.Time
		RefreshToken     string
		RefreshExpiresAt time.Time
	}
}

// The v2 payload uses the same QR, commitment, HPKE suite and info as protocol 1.
type wireBundle struct {
	DeliverySender json.RawMessage `json:"deliverySender"`
	V              int             `json:"v"`
	ChallengeID    string          `json:"challengeId"`
	Kind           string          `json:"kind"`
	ClientID       string          `json:"clientId"`
	Isu            int64           `json:"isu"`
	IssuedAt       time.Time       `json:"issuedAt"`
	Itmo           struct {
		Sid       string    `json:"sid"`
		ExpiresAt time.Time `json:"expiresAt"`
		Items     []struct {
			Grant     string    `json:"grant"`
			Value     string    `json:"value"`
			ExpiresAt time.Time `json:"expiresAt"`
		} `json:"items"`
	} `json:"itmo"`
}

func (Bundle) String() string   { return "Bundle[redacted]" }
func (Bundle) GoString() string { return "Bundle[redacted]" }

var ErrBundle = errors.New("the sealed session does not match this pairing")

type bundleMode uint8

const (
	refreshOnly bundleMode = iota
	optionalSSO
	retainForDelivery
)

// Open decrypts the sealed bundle (enc || ciphertext, base64url) and checks that it belongs to this challenge.
func (t *Target) Open(sealed, challengeID, kind string, now time.Time) (Bundle, error) {
	return t.open(sealed, challengeID, kind, now, refreshOnly)
}

func (t *Target) open(sealed, challengeID, kind string, now time.Time, mode bundleMode) (Bundle, error) {
	var b Bundle
	id, err := ParseUUID(challengeID)
	if err != nil {
		return b, err
	}
	raw, err := b64.DecodeString(strings.TrimRight(sealed, "="))
	if err != nil || len(raw) < 48 || len(raw) > 16<<10 {
		return b, ErrBundle
	}
	plain, err := hpke.Open(t.key, kdf, aead, Info(id, kind, t.Secret), raw)
	if err != nil {
		return b, ErrBundle
	}
	defer clear(plain)
	var wire wireBundle
	if json.Unmarshal(plain, &wire) != nil || wire.V != 2 || wire.ClientID != backend.AgentClientID ||
		!strings.EqualFold(wire.ChallengeID, challengeID) || wire.Kind != kind || wire.Isu <= 0 ||
		strings.TrimSpace(wire.Itmo.Sid) == "" || !wire.Itmo.ExpiresAt.After(now) {
		return Bundle{}, ErrBundle
	}
	if age := now.Sub(wire.IssuedAt); age > maxBundleAge || age < -maxBundleAge {
		return Bundle{}, fmt.Errorf("%w: issued too long ago", ErrBundle)
	}
	// Legacy QR handling ignores extra items. The delivery pilot is refresh-only.
	if mode == retainForDelivery {
		if len(wire.Itmo.Items) != 1 {
			return Bundle{}, ErrBundle
		}
		var encoded string
		if json.Unmarshal(wire.DeliverySender, &encoded) != nil || len(encoded) > 256 {
			return Bundle{}, ErrBundle
		}
		b.deliverySender, err = b64.Strict().DecodeString(encoded)
		if err != nil || b64.EncodeToString(b.deliverySender) != encoded || len(b.deliverySender) == 0 {
			return Bundle{}, ErrBundle
		}
	}
	b.Isu, b.Itmo.Sid, b.Itmo.ExpiresAt = wire.Isu, wire.Itmo.Sid, wire.Itmo.ExpiresAt
	for _, item := range wire.Itmo.Items {
		if item.Grant == backend.SSOGrantID {
			if mode != optionalSSO || wire.Kind != KindConnect || b.sso != nil ||
				!item.ExpiresAt.After(now) || !matchesIdentity(item.Value, wire.Itmo.Sid, item.ExpiresAt) {
				return Bundle{}, ErrBundle
			}
			end := item.ExpiresAt
			if wire.Itmo.ExpiresAt.Before(end) {
				end = wire.Itmo.ExpiresAt
			}
			b.sso = &state.SingleSignOn{Value: item.Value, ExpiresAt: end}
			continue
		}
		if item.Grant != backend.RefreshGrantID {
			continue
		}
		if b.Itmo.RefreshToken != "" || strings.TrimSpace(item.Value) == "" || !item.ExpiresAt.After(now) {
			return Bundle{}, ErrBundle
		}
		b.Itmo.RefreshToken, b.Itmo.RefreshExpiresAt = item.Value, item.ExpiresAt
	}
	if b.Itmo.RefreshToken == "" {
		return Bundle{}, ErrBundle
	}
	return b, nil
}

// Match the phone's isolated login and expiry, never grant access from unverified
// claims. Backend must separately confirm the grant and ITMO.ID authenticates it.
func matchesIdentity(value, sid string, expires time.Time) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" || strings.ContainsAny(value, " ,") ||
		(&http.Cookie{Name: "KEYCLOAK_IDENTITY", Value: value}).Valid() != nil {
		return false
	}
	raw, err := b64.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return false
	}
	defer clear(raw)
	var claims struct {
		SID     string `json:"sid"`
		Legacy  string `json:"session_state"`
		Expires int64  `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil || !time.Unix(claims.Expires, 0).Equal(expires) {
		return false
	}
	return claims.SID == sid || claims.SID == "" && claims.Legacy == sid
}
