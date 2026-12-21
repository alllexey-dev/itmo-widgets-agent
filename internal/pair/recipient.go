package pair

import (
	"crypto/hpke"
	"strings"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
)

// Recipient belongs to one checked protocol-2 claim. It does not retain
// the QR secret, link, claim token or the sign-in from the bundle.
type Recipient struct {
	key     hpke.PrivateKey
	sender  []byte
	pairing string
	isu     int64
	login   backend.SessionRef
}

func (Recipient) String() string   { return "Recipient[redacted]" }
func (Recipient) GoString() string { return "Recipient[redacted]" }

// OpenForRetention is separate from the ordinary ephemeral QR path. The
// caller must still check the connection and refresh before saving anything.
func (t *Target) OpenForRetention(sealed, challengeID, kind string, now time.Time) (Bundle, Recipient, error) {
	if kind != KindConnect && kind != KindRenew {
		return Bundle{}, Recipient{}, ErrBundle
	}
	b, err := t.open(sealed, challengeID, kind, now, retainForDelivery)
	if err != nil {
		return Bundle{}, Recipient{}, err
	}
	return b, Recipient{
		key: t.key, sender: b.deliverySender, pairing: challengeID, isu: b.Isu,
		login: backend.SessionRef{Sid: b.Itmo.Sid, ExpiresAt: b.Itmo.ExpiresAt},
	}, nil
}

// SenderPublicKey is the phone's verification key from the encrypted QR claim.
func (r Recipient) SenderPublicKey() []byte { return append([]byte(nil), r.sender...) }

// RecipientKey lets the local owner retain the key only with this claim's login.
func (r Recipient) RecipientKey(pairing string, isu int64, active backend.SessionRef) (hpke.PrivateKey, error) {
	if r.key == nil || !strings.EqualFold(pairing, r.pairing) || isu != r.isu ||
		active.Sid != r.login.Sid || !active.ExpiresAt.Equal(r.login.ExpiresAt) {
		return nil, ErrBundle
	}
	return r.key, nil
}
