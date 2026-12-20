package delivery

import (
	"errors"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

const localKeySize = 32

// ErrQRRequired means the local pairing is missing. Opening never repairs a
// login, creates a replacement key, or adopts a pre-pilot session.
var ErrQRRequired = errors.New("agent pairing requires a new QR")

type loginStorage interface {
	localKey(create bool) ([]byte, error)
	read() ([]byte, error)
	publish(sealed []byte, create bool) error
	wipe() error
}

// CreateLocalOwner is only for a fresh, verified QR. It never replaces an
// existing login. A private key left by a failed first install can be reused.
func CreateLocalOwner(files state.Files, p Pair, active state.Session, recipient VerifiedRecipient,
	verifier Verifier, now func() time.Time) (*FileOwner, error) {
	if now == nil {
		return nil, ErrStale
	}
	record, err := initialRecord(p, active, recipient, now())
	if err != nil {
		return nil, err
	}
	defer clear(record.Receiver)
	o, err := localOwner(files, verifier, now, true)
	if err != nil {
		return nil, err
	}
	if err := o.save(record, true); err != nil {
		return nil, err
	}
	return o, nil
}

// OpenLocalOwner authenticates both the local key and the encrypted login
// before returning an owner. Nothing is written, even on a failed open.
func OpenLocalOwner(files state.Files, verifier Verifier, now func() time.Time) (*FileOwner, error) {
	o, err := localOwner(files, verifier, now, false)
	if err != nil {
		return nil, err
	}
	record, err := o.load()
	if err != nil {
		return nil, err
	}
	clear(record.Receiver)
	return o, nil
}

func localOwner(files state.Files, verifier Verifier, now func() time.Time, create bool) (*FileOwner, error) {
	store := loginFiles(files)
	if store == nil || verifier == nil || now == nil {
		return nil, errLocal
	}
	key, err := store.localKey(create)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return newFileOwner(store, key, verifier, now)
}

// Wipe is an explicit local logout, serialized with all other writes.
// It removes only this pairing's encrypted login and key, never the agent
// token or poll history. It cannot wipe a different or unverifiable login.
func (o *FileOwner) Wipe(expected Pair) error {
	if o == nil || o.files == nil {
		return errLocal
	}
	r, err := o.load()
	if err != nil {
		return err
	}
	if r.Pair != expected {
		return ErrStale
	}
	if err := o.files.wipe(); err != nil {
		return errLocal
	}
	o.record, o.files = nil, nil
	return nil
}
