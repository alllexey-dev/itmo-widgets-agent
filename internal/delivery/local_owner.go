package delivery

import (
	"errors"
	"io"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

const localKeySize = 32

// ErrQRRequired means the local pairing is missing. Opening never repairs a
// login, creates a replacement key, or adopts a pre-pilot session.
var ErrQRRequired = errors.New("agent pairing requires a new QR")

type loginStorage interface {
	lock(create bool) (io.Closer, error)
	localKey(create bool) ([]byte, error)
	read() ([]byte, error)
	token() (string, error)
	removeToken() error
	publish(sealed []byte, create bool) error
	publishToken(token string) error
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
	return localOwner(files, verifier, now, &record, nil)
}

// OpenLocalOwner authenticates both the local key and the encrypted login
// before returning an owner. Nothing is written, even on a failed open.
func OpenLocalOwner(files state.Files, verifier Verifier, now func() time.Time) (*FileOwner, error) {
	return localOwner(files, verifier, now, nil, nil)
}

func localOwner(files state.Files, verifier Verifier, now func() time.Time, initial *loginRecord, onCreate func(*FileOwner) error) (*FileOwner, error) {
	store := loginFiles(files)
	if store == nil || verifier == nil || now == nil {
		return nil, errLocal
	}
	create := initial != nil
	dir, err := store.lock(create)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	key, err := store.localKey(create)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	o, err := newFileOwner(store, key, verifier, now)
	if err != nil {
		return nil, err
	}
	if create {
		err = o.save(*initial, true)
		if err == nil && onCreate != nil {
			// Keep the directory locked from creation through registration
			// and publication of the token. Roll back only our own record.
			if err = onCreate(o); err != nil {
				current, checkErr := o.current(initial.Pair, nil)
				clear(current.Receiver)
				if checkErr == nil {
					err = errors.Join(err, store.wipe())
				}
			}
		}
	} else {
		var record loginRecord
		record, err = o.load()
		clear(record.Receiver)
	}
	if err != nil {
		return nil, err
	}
	return o, nil
}

// Wipe is an explicit local logout, serialized with all other writes.
// It removes only this pairing's encrypted login and key, never the agent
// token or poll history. It cannot wipe a different or unverifiable login.
func (o *FileOwner) Wipe(expected Pair) error {
	return o.withWriter(false, func(Owner) error {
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
	})
}
