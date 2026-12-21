package delivery

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hpke"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

// VerifiedRecipient is a checked QR claim (pair.Recipient), not a key supplied by Backend.
type VerifiedRecipient interface {
	RecipientKey(pairingID string, isu int64, active backend.SessionRef) (hpke.PrivateKey, error)
	SenderPublicKey() []byte
}

var recipientKEM = hpke.DHKEM(ecdh.X25519())

// Verifier authenticates the sender and returns the binding from the offer,
// not a copy of the expected metadata. Only prepare a refresh for a verified
// new offer. Neither opening nor preparing can rotate the login.
type Verifier interface {
	Open(context.Context, Pair, hpke.PrivateKey, *ecdsa.PublicKey, string) (Stage, state.Session, error)
	Prepare(context.Context) (RefreshFunc, error)
}

type RefreshFunc func(context.Context, state.Session) (state.Session, error)

// FileOwner owns one encrypted login in a dedicated directory. This is an
// alternative to the running agent's session format, not a second copy.
// Operations fail without waiting if another writer owns the directory.
type FileOwner struct {
	mu       sync.Mutex
	files    loginStorage
	verifier Verifier
	now      func() time.Time
	record   cipher.AEAD
}

// A step uses one writer from its first read through the remote decision
// and local activation. Its nested operations must not reacquire the lock.
type fileWriter struct{ *FileOwner }

func (o *FileOwner) withWriter(create bool, run func(Owner) error) error {
	if o == nil || !o.mu.TryLock() {
		return errLocal
	}
	defer o.mu.Unlock()
	if o.files == nil {
		return errLocal
	}
	dir, err := o.files.lock(create)
	if err != nil {
		return err
	}
	defer dir.Close()
	return run(fileWriter{o})
}

// NewFileOwner accepts an externally supplied key and does not persist it.
// For the agent-local key use CreateLocalOwner and OpenLocalOwner.
// The pilot requires Unix file permissions and directory sync.
func NewFileOwner(files state.Files, key []byte, verifier Verifier, now func() time.Time) (*FileOwner, error) {
	return newFileOwner(loginFiles(files), key, verifier, now)
}

func newFileOwner(files loginStorage, key []byte, verifier Verifier, now func() time.Time) (*FileOwner, error) {
	if files == nil || len(key) != localKeySize || verifier == nil || now == nil {
		return nil, errLocal
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errLocal
	}
	record, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, errLocal
	}
	return &FileOwner{files: files, verifier: verifier, now: now, record: record}, nil
}

// Receiver is the QR recipient key, not the key used to encrypt this record.
// Attempt alone reserves a refresh that may already have rotated the login.
// It lets a cancellation identify what to discard, never authorizes an ACK.
// Only a matching Ready can be activated. The original offer is never saved.
type loginRecord struct {
	Pair     Pair           `json:"pair"`
	Receiver []byte         `json:"receiver"`
	Sender   []byte         `json:"sender"`
	Active   state.Session  `json:"active"`
	Attempt  *Stage         `json:"attempt,omitempty"`
	Ready    *state.Session `json:"ready,omitempty"`
	Refused  bool           `json:"refused,omitempty"`
}

func matches(s state.Session, isu int64, ref backend.SessionRef) bool {
	return s.Isu == isu && s.Sid == ref.Sid && s.ExpiresAt == ref.ExpiresAt && s.Valid() && !s.RefreshExpiresAt.IsZero()
}

func refreshed(s state.Session, binding Stage) bool {
	return matches(s, binding.Base.ISU, binding.Session) && s.AccessToken != "" && !s.RefreshedAt.IsZero() &&
		s.AccessExpiresAt.After(s.RefreshedAt) && s.RefreshExpiresAt.After(s.RefreshedAt)
}

// Expired credentials must still be readable for cancellation or replacement.
func (r loginRecord) valid() bool {
	p := r.Pair
	if len(r.Receiver) != 32 || parseSender(r.Sender) == nil || !p.valid() || p.ApprovedAt.Location() != time.UTC || !sessionID.MatchString(p.Active.Sid) ||
		p.Active.ExpiresAt.IsZero() || p.Active.ExpiresAt.Location() != time.UTC || !matches(r.Active, p.ISU, p.Active) {
		return false
	}
	if r.Attempt == nil {
		return r.Ready == nil && !r.Refused
	}
	return r.Attempt.Base == p && r.Attempt.valid() &&
		(r.Ready == nil || !r.Refused && refreshed(*r.Ready, *r.Attempt))
}

func initialRecord(p Pair, active state.Session, recipient VerifiedRecipient, now time.Time) (loginRecord, error) {
	if recipient == nil || p.Version != 0 || active.SSO != nil || !active.ExpiresAt.After(now) || !active.RefreshExpiresAt.After(now) {
		return loginRecord{}, ErrStale
	}
	key, err := recipient.RecipientKey(p.PairingID, p.ISU, p.Active)
	if err != nil || key == nil || key.KEM().ID() != recipientKEM.ID() {
		return loginRecord{}, ErrStale
	}
	data, err := key.Bytes()
	r := loginRecord{Pair: p, Active: active, Receiver: data, Sender: recipient.SenderPublicKey()}
	if err != nil || !r.valid() {
		clear(data)
		return loginRecord{}, ErrStale
	}
	return r, nil
}

// Retain initializes a fresh, explicitly retained pairing. Never infer one
// from a legacy session or overwrite an existing or damaged record.
func (o *FileOwner) Retain(p Pair, active state.Session, recipient VerifiedRecipient) error {
	if o == nil || o.now == nil {
		return errLocal
	}
	r, err := initialRecord(p, active, recipient, o.now())
	if err != nil {
		return err
	}
	defer clear(r.Receiver)
	return o.withWriter(true, func(Owner) error { return o.save(r, true) })
}

func (o *FileOwner) load() (loginRecord, error) {
	if o == nil || o.record == nil {
		return loginRecord{}, errLocal
	}
	sealed, err := o.files.read()
	if err != nil {
		return loginRecord{}, errLocal
	}
	data, err := o.record.Open(nil, nil, sealed, nil)
	if err != nil {
		return loginRecord{}, errLocal
	}
	defer clear(data)
	var r loginRecord
	if json.Unmarshal(data, &r) != nil || !r.valid() {
		return loginRecord{}, errLocal
	}
	return r, nil
}

func (o *FileOwner) save(r loginRecord, create bool) error {
	data, err := json.Marshal(r)
	if err != nil {
		return errLocal
	}
	sealed := o.record.Seal(nil, nil, data, nil)
	clear(data)
	return o.files.publish(sealed, create)
}

func (o *FileOwner) State(ctx context.Context) (p Pair, stage *Stage, err error) {
	err = o.withWriter(false, func(w Owner) error {
		p, stage, err = w.State(ctx)
		return err
	})
	return
}

func (o fileWriter) State(ctx context.Context) (Pair, *Stage, error) {
	if err := ctx.Err(); err != nil {
		return Pair{}, nil, err
	}
	r, err := o.load()
	clear(r.Receiver)
	return r.Pair, r.Attempt, err
}

// Re-read at each transition. A delayed result must never overwrite a new
// pairing or a different attempt, even if the session file has the same mtime.
func (o *FileOwner) current(p Pair, attempt *Stage) (loginRecord, error) {
	r, err := o.load()
	if err != nil {
		return loginRecord{}, err
	}
	if r.Pair != p || (r.Attempt == nil) != (attempt == nil) || attempt != nil && *r.Attempt != *attempt {
		return loginRecord{}, ErrStale
	}
	return r, nil
}

func verificationError(err error) error {
	if errors.Is(err, ErrUnusable) {
		return ErrUnusable
	}
	return errLocal
}

func (o *FileOwner) VerifyAndStage(ctx context.Context, expected Stage, blob string) error {
	return o.withWriter(false, func(w Owner) error { return w.VerifyAndStage(ctx, expected, blob) })
}

func (o fileWriter) VerifyAndStage(ctx context.Context, expected Stage, blob string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	initial, err := o.load()
	if err != nil {
		return err
	}
	defer clear(initial.Receiver)
	p, attempt := initial.Pair, initial.Attempt
	if p != expected.Base || !expected.usable(o.now()) || attempt != nil && *attempt != expected {
		return ErrStale
	}
	recipient, err := recipientKEM.NewPrivateKey(initial.Receiver)
	if err != nil {
		return errLocal
	}
	proof, offered, err := o.verifier.Open(ctx, p, recipient, parseSender(initial.Sender), blob)
	if err != nil {
		return verificationError(err)
	}
	if proof != expected || !matches(offered, p.ISU, proof.Session) {
		return ErrStale
	}
	r, err := o.current(p, attempt)
	if err != nil {
		return err
	}
	if r.Attempt != nil {
		if r.Refused {
			return ErrUnusable
		}
		// Even a process death between refresh and save must not cause
		// a second refresh. In doubt wait for cancellation or expiry.
		if r.Ready == nil {
			return errLocal
		}
		if !r.Ready.RefreshExpiresAt.After(o.now()) {
			return ErrUnusable
		}
		return nil
	}
	if !offered.RefreshExpiresAt.After(o.now()) {
		return ErrUnusable
	}
	// No rotation has happened when key lookup fails. A retry is still safe.
	refresh, err := o.verifier.Prepare(ctx)
	if err != nil || refresh == nil {
		return errLocal
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.Attempt = &proof
	if err := o.save(r, false); err != nil {
		return err
	}
	fresh, failure := refresh(ctx, offered)
	if failure != nil && !errors.Is(failure, ErrUnusable) {
		return errLocal
	}
	r, err = o.current(p, &proof)
	if err != nil {
		return err
	}
	if r.Ready != nil || r.Refused {
		return ErrStale
	}
	// A definitive refusal is not an interrupted rotation. An uncertain
	// REJECT can be repeated after a restart without another refresh.
	if failure != nil {
		r.Refused = true
		if err := o.save(r, false); err != nil {
			return err
		}
		return ErrUnusable
	}
	now := o.now()
	if !refreshed(fresh, proof) || !proof.usable(now) || !fresh.RefreshExpiresAt.After(now) || !fresh.AccessExpiresAt.After(now) {
		return ErrStale
	}
	r.Ready = &fresh
	return o.save(r, false)
}

func (o *FileOwner) Activate(ctx context.Context, s Stage, at time.Time) error {
	return o.withWriter(false, func(w Owner) error { return w.Activate(ctx, s, at) })
}

func (o fileWriter) Activate(ctx context.Context, s Stage, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r, err := o.current(s.Base, &s)
	if err != nil {
		return err
	}
	now := o.now()
	if !at.After(s.Base.ApprovedAt) || at.Location() != time.UTC || !s.usable(now) ||
		r.Ready == nil || !r.Ready.RefreshExpiresAt.After(now) {
		return ErrStale
	}
	p := r.Pair
	p.Active, p.Version, p.ApprovedAt = s.Session, s.Version, at
	r.Pair, r.Active = p, *r.Ready
	r.Attempt, r.Ready, r.Refused = nil, nil, false
	return o.save(r, false)
}

func (o *FileOwner) Discard(ctx context.Context, s Stage) error {
	return o.withWriter(false, func(w Owner) error { return w.Discard(ctx, s) })
}

func (o fileWriter) Discard(ctx context.Context, s Stage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r, err := o.current(s.Base, &s)
	if err != nil {
		return err
	}
	r.Attempt, r.Ready, r.Refused = nil, nil, false
	return o.save(r, false)
}
