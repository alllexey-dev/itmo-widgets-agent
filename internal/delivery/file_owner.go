package delivery

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

// Verifier authenticates the sender and returns the binding from the offer,
// not a copy of the expected metadata. Open must not refresh. Refresh uses
// only the offered login and independently verifies its account and sid.
// Only ErrUnusable is definitive. There is deliberately no live implementation.
type Verifier interface {
	Open(context.Context, Pair, string) (Stage, state.Session, error)
	Refresh(context.Context, state.Session) (state.Session, error)
}

// FileOwner owns a single login file in a dedicated directory. This is an
// alternative to the running agent's session format, not a second copy.
// The caller must serialize all writers, including renewal and logout.
type FileOwner struct {
	files    state.Files
	verifier Verifier
	now      func() time.Time
	record   cipher.AEAD
}

// NewFileOwner requires the same external 32-byte local key on every open.
// The owner neither generates nor persists it. The pilot requires Unix file
// permissions and directory sync; it is not available on Windows.
func NewFileOwner(files state.Files, key []byte, verifier Verifier, now func() time.Time) (*FileOwner, error) {
	if runtime.GOOS == "windows" || files.Dir == "" || len(key) != 32 || verifier == nil || now == nil {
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

// Attempt alone reserves a refresh that may already have rotated the login.
// It lets a cancellation identify what to discard, never authorizes an ACK.
// Only a matching Ready can be activated. The original offer is never saved.
type loginRecord struct {
	Pair    Pair           `json:"pair"`
	Active  state.Session  `json:"active"`
	Attempt *Stage         `json:"attempt,omitempty"`
	Ready   *state.Session `json:"ready,omitempty"`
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
	if !p.valid() || p.ApprovedAt.Location() != time.UTC || !sessionID.MatchString(p.Active.Sid) ||
		p.Active.ExpiresAt.IsZero() || p.Active.ExpiresAt.Location() != time.UTC || !matches(r.Active, p.ISU, p.Active) {
		return false
	}
	if r.Attempt == nil {
		return r.Ready == nil
	}
	return r.Attempt.Base == p && r.Attempt.valid() && (r.Ready == nil || refreshed(*r.Ready, *r.Attempt))
}

// Retain initializes a fresh, explicitly retained pairing. Never infer one
// from a legacy session or overwrite an existing or damaged record.
func (o *FileOwner) Retain(p Pair, active state.Session) error {
	if o == nil || o.record == nil {
		return errLocal
	}
	r := loginRecord{Pair: p, Active: active}
	now := o.now()
	if !r.valid() || p.Version != 0 || !active.ExpiresAt.After(now) || !active.RefreshExpiresAt.After(now) {
		return ErrStale
	}
	if _, err := os.Lstat(o.files.SessionPath()); !errors.Is(err, os.ErrNotExist) {
		return errLocal
	}
	return o.save(r)
}

func (o *FileOwner) load() (loginRecord, error) {
	if o == nil || o.record == nil {
		return loginRecord{}, errLocal
	}
	path := o.files.SessionPath()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return loginRecord{}, errLocal
	}
	sealed, err := os.ReadFile(path)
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

func (o *FileOwner) save(r loginRecord) error {
	data, err := json.Marshal(r)
	if err != nil {
		return errLocal
	}
	sealed := o.record.Seal(nil, nil, data, nil)
	clear(data)
	if state.WriteAtomic(o.files.SessionPath(), sealed, 0o600) != nil {
		return errLocal
	}
	// WriteAtomic syncs the file. Also persist the rename before refresh or ACK.
	dir, err := os.Open(o.files.Dir)
	if err != nil {
		return errLocal
	}
	defer dir.Close()
	if dir.Sync() != nil {
		return errLocal
	}
	return nil
}

func (o *FileOwner) State(ctx context.Context) (Pair, *Stage, error) {
	if err := ctx.Err(); err != nil {
		return Pair{}, nil, err
	}
	r, err := o.load()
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
	p, attempt, err := o.State(ctx)
	if err != nil {
		return err
	}
	if p != expected.Base || !expected.usable(o.now()) || attempt != nil && *attempt != expected {
		return ErrStale
	}
	proof, offered, err := o.verifier.Open(ctx, p, blob)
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
	if err := ctx.Err(); err != nil {
		return err
	}
	r.Attempt = &proof
	if err := o.save(r); err != nil {
		return err
	}
	fresh, err := o.verifier.Refresh(ctx, offered)
	if err != nil {
		return verificationError(err)
	}
	now := o.now()
	if !refreshed(fresh, proof) || !proof.usable(now) || !fresh.RefreshExpiresAt.After(now) || !fresh.AccessExpiresAt.After(now) {
		return ErrStale
	}
	r, err = o.current(p, &proof)
	if err != nil {
		return err
	}
	if r.Ready != nil {
		return ErrStale
	}
	r.Ready = &fresh
	return o.save(r)
}

func (o *FileOwner) Activate(ctx context.Context, s Stage, at time.Time) error {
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
	return o.save(loginRecord{Pair: p, Active: *r.Ready})
}

func (o *FileOwner) Discard(ctx context.Context, s Stage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r, err := o.current(s.Base, &s)
	if err != nil {
		return err
	}
	return o.save(loginRecord{Pair: r.Pair, Active: r.Active})
}
