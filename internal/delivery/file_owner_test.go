package delivery_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

type qrFixture struct{}

func (qrFixture) SenderPublicKey() []byte {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil
	}
	data, _ := x509.MarshalPKIXPublicKey(&private.PublicKey)
	return data
}

func (qrFixture) RecipientKey(string, int64, backend.SessionRef) (hpke.PrivateKey, error) {
	return hpke.DHKEM(ecdh.X25519()).GenerateKey()
}

type verifier struct {
	proof               delivery.Stage
	packet              string
	offered, fresh      state.Session
	opens, refreshes    int
	openErr, refreshErr error
	duringRefresh       func()
	preflightErr        error
	preparations        int
}

func (v *verifier) Open(_ context.Context, p delivery.Pair, recipient hpke.PrivateKey, sender *ecdsa.PublicKey, packet string) (delivery.Stage, state.Session, error) {
	v.opens++
	if sender == nil || recipient == nil || packet != v.packet || p != v.proof.Base {
		return delivery.Stage{}, state.Session{}, delivery.ErrUnusable
	}
	return v.proof, v.offered, v.openErr
}

func (v *verifier) Prepare(context.Context) (delivery.RefreshFunc, error) {
	v.preparations++
	return v.Refresh, v.preflightErr
}

func (v *verifier) Refresh(_ context.Context, s state.Session) (state.Session, error) {
	v.refreshes++
	if s != v.offered {
		return state.Session{}, errors.New("wrong synthetic login")
	}
	if v.duringRefresh != nil {
		v.duringRefresh()
	}
	return v.fresh, v.refreshErr
}

func login(p delivery.Pair, ref backend.SessionRef, name string) state.Session {
	return state.Session{Isu: p.ISU, Sid: ref.Sid, ExpiresAt: ref.ExpiresAt,
		RefreshToken: name + "-refresh", RefreshExpiresAt: now().Add(24 * time.Hour),
		AccessToken: name + "-access", AccessExpiresAt: now().Add(time.Hour), RefreshedAt: now()}
}

type fileFixture struct {
	*delivery.FileOwner
	files    state.Files
	key      []byte
	verifier *verifier
	now      func() time.Time
}

func testKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

func (f fileFixture) reopen(t *testing.T) *fileFixture {
	t.Helper()
	owner, err := delivery.NewFileOwner(f.files, f.key, f.verifier, f.now)
	if err != nil {
		t.Fatal(err)
	}
	f.FileOwner = owner
	return &f
}

func agentFiles(t *testing.T) state.Files {
	t.Helper()
	return state.Files{Dir: filepath.Join(t.TempDir(), "agent")}
}

func verifiedOffer(t *testing.T) (*backend.Client, *relay, *verifier) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the pilot requires Unix file modes and directory sync")
	}
	c, r, o := setup(t)
	v := &verifier{proof: o.authenticated, packet: r.slot.Offer.SealedBlob,
		offered: login(o.pair, o.authenticated.Session, "offered"), fresh: login(o.pair, o.authenticated.Session, "rotated")}
	return c, r, v
}

func fileSetup(t *testing.T) (*backend.Client, *relay, *fileFixture, *verifier) {
	t.Helper()
	c, r, v := verifiedOffer(t)
	f := fileFixture{files: agentFiles(t), key: testKey(t), verifier: v, now: now}.reopen(t)
	p := v.proof.Base
	if err := f.Retain(p, login(p, p.Active, "old"), qrFixture{}); err != nil {
		t.Fatal(err)
	}
	return c, r, f, v
}

func checkLogin(t *testing.T, f *fileFixture, p delivery.Pair, attempt *delivery.Stage) {
	t.Helper()
	// Reopen from disk without carrying over any in-memory login or stage.
	got, next, err := f.reopen(t).State(t.Context())
	if err != nil || got != p || (next == nil) != (attempt == nil) || next != nil && *next != *attempt {
		t.Fatal("wrong durable pairing or stage")
	}
	entries, err := os.ReadDir(f.files.Dir)
	if err != nil || len(entries) != 1 {
		t.Fatal("expected one login record and no side files")
	}
	info, err := entries[0].Info()
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("login record is not private")
	}
	data, err := os.ReadFile(f.files.SessionPath())
	if err != nil || len(data) == 0 || bytes.Contains(data, f.key) {
		t.Fatal("expected a sealed login without a key")
	}
	v := f.verifier
	for _, field := range []string{p.ConnectionID, p.PairingID, p.Active.Sid, v.proof.Session.Sid, v.proof.DeliveryID,
		"old-refresh", "old-access", v.offered.RefreshToken, v.offered.AccessToken, v.fresh.RefreshToken, v.fresh.AccessToken, v.packet} {
		if field != "" && bytes.Contains(data, []byte(field)) {
			t.Fatal("saved a plaintext login or offer")
		}
	}
}

func TestFileOwnerRequiresLocalKey(t *testing.T) {
	files := state.Files{Dir: t.TempDir()}
	keys := [][]byte{nil, testKey(t)[:31]}
	if runtime.GOOS == "windows" {
		keys = append(keys, testKey(t))
	}
	for _, k := range keys {
		if owner, err := delivery.NewFileOwner(files, k, &verifier{}, now); owner != nil || err == nil {
			t.Fatal("enabled storage without a usable local key or platform")
		}
	}
	_, _, o := setup(t)
	var zero delivery.FileOwner
	if zero.Retain(o.pair, login(o.pair, o.pair.Active, "old"), qrFixture{}) == nil {
		t.Fatal("zero-value owner accepted a login")
	}
	if entries, err := os.ReadDir(files.Dir); err != nil || len(entries) != 0 {
		t.Fatal("an unavailable owner created a file")
	}
}

func TestFileOwnerWrongKeyCannotUseOrReplaceLogin(t *testing.T) {
	c, r, f, v := fileSetup(t)
	p := v.proof.Base
	checkLogin(t, f, p, nil)
	wrong := fileFixture{files: f.files, key: testKey(t), verifier: v, now: now}.reopen(t)
	if delivery.Step(t.Context(), c, wrong, now) == nil || r.reads != 0 || v.opens != 0 ||
		wrong.Retain(p, login(p, p.Active, "replacement"), qrFixture{}) == nil {
		t.Fatal("used or replaced a login without its local key")
	}
	checkLogin(t, f, p, nil)
}

func TestIssuerPreflightIsRetryableBeforeRotationAndUnneededAfterIt(t *testing.T) {
	c, r, f, v := fileSetup(t)
	v.preflightErr = errors.New("key set unavailable")
	if err := delivery.Step(t.Context(), c, f, now); err == nil || v.refreshes != 0 || len(r.decisions) != 0 {
		t.Fatal("reserved a login or decided before key lookup")
	}
	p := v.proof.Base
	checkLogin(t, f, p, nil)
	v.preflightErr = nil
	r.lose = "before"
	if err := delivery.Step(t.Context(), c, f, now); err == nil || v.refreshes != 1 || v.preparations != 2 {
		t.Fatal("did not stage the login after recovery")
	}
	v.preflightErr = errors.New("key set unavailable again")
	r.lose = ""
	if err := delivery.Step(t.Context(), c, f.reopen(t), now); err != nil || v.refreshes != 1 || v.preparations != 2 {
		t.Fatal("fetched keys or rotated the ready login again", err)
	}
}

func TestFileOwnerRecoversLostAckFromDisk(t *testing.T) {
	for _, loss := range []string{"before", "after"} {
		t.Run(loss, func(t *testing.T) {
			c, r, f, v := fileSetup(t)
			p := v.proof.Base
			r.lose = loss
			if delivery.Step(t.Context(), c, f, now) == nil {
				t.Fatal("lost ACK appeared successful")
			}
			checkLogin(t, f, p, &v.proof)
			reopened := f.reopen(t)
			r.lose = ""
			if err := delivery.Step(t.Context(), c, reopened, now); err != nil {
				t.Fatal(err)
			}
			p.Active, p.Version, p.ApprovedAt = v.proof.Session, v.proof.Version, now()
			checkLogin(t, reopened, p, nil)
			if err := delivery.Step(t.Context(), c, reopened, now); err != nil {
				t.Fatal(err)
			}
			want := []string{"ACK"}
			if loss == "before" {
				want = append(want, "ACK")
			}
			if !slices.Equal(r.decisions, want) || v.opens != len(want) || v.refreshes != 1 {
				t.Fatal("replayed refresh or skipped authentication")
			}
			if reopened.Discard(t.Context(), v.proof) == nil || reopened.Activate(t.Context(), v.proof, now()) == nil {
				t.Fatal("terminal stage reused")
			}
		})
	}
}

func TestFileOwnerRefreshExcludesOnlyTheSameDirectory(t *testing.T) {
	_, _, f, v := fileSetup(t)
	c, r, independent, _ := fileSetup(t)
	other := f.reopen(t)
	v.duringRefresh = func() {
		if f.Discard(t.Context(), v.proof) == nil || other.Discard(t.Context(), v.proof) == nil {
			t.Fatal("discarded an in-flight rotation")
		}
		if delivery.Step(t.Context(), c, other, now) == nil || r.reads != 0 {
			t.Fatal("competing step reached the relay during refresh")
		}
		if err := delivery.Step(t.Context(), c, independent, now); err != nil {
			t.Fatal("blocked a different directory", err)
		}
	}
	if err := f.VerifyAndStage(t.Context(), v.proof, v.packet); err != nil || v.refreshes != 1 {
		t.Fatal("failed to stage the login", err)
	}
	checkLogin(t, f, v.proof.Base, &v.proof)
}

func TestFileOwnerComparesAuthenticatedAndRefreshedLogin(t *testing.T) {
	for name, change := range map[string]func(*verifier){
		"wrong version":     func(v *verifier) { v.proof.Version++ },
		"other grant":       func(v *verifier) { v.proof.Grant = "itmo:sso" },
		"offered account":   func(v *verifier) { v.offered.Isu++ },
		"offered sid":       func(v *verifier) { v.offered.Sid = "other" },
		"refreshed account": func(v *verifier) { v.fresh.Isu++ },
		"refreshed sid":     func(v *verifier) { v.fresh.Sid = "other" },
		"refreshed expiry":  func(v *verifier) { v.fresh.ExpiresAt = now() },
		"empty refresh":     func(v *verifier) { v.fresh.RefreshToken = "" },
		"expired refresh":   func(v *verifier) { v.fresh.RefreshExpiresAt = now() },
		"not refreshed":     func(v *verifier) { v.fresh.RefreshedAt = time.Time{} },
		"no access":         func(v *verifier) { v.fresh.AccessToken = "" },
		"expired access":    func(v *verifier) { v.fresh.AccessExpiresAt = now() },
	} {
		t.Run(name, func(t *testing.T) {
			c, r, f, v := fileSetup(t)
			expected, fresh := v.proof, v.fresh
			change(v)
			if delivery.Step(t.Context(), c, f, now) == nil || len(r.decisions) != 0 {
				t.Fatal("unverified login decided")
			}
			var attempt *delivery.Stage
			if fresh != v.fresh {
				attempt = &expected
			} else if v.refreshes != 0 {
				t.Fatal("refreshed before verifying the offer")
			}
			checkLogin(t, f, expected.Base, attempt)
		})
	}
}

func TestFileOwnerCannotAcknowledgeUnsavedCredentials(t *testing.T) {
	c, r, f, v := fileSetup(t)
	// Force JSON serialization to fail after the isolated refresh succeeded.
	v.fresh.AccessExpiresAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	if delivery.Step(t.Context(), c, f, now) == nil || len(r.decisions) != 0 || v.refreshes != 1 {
		t.Fatal("acknowledged a refresh result that could not be saved")
	}
	checkLogin(t, f, v.proof.Base, &v.proof)
	reopened := f.reopen(t)
	if delivery.Step(t.Context(), c, reopened, now) == nil || len(r.decisions) != 0 || v.refreshes != 1 {
		t.Fatal("replayed the refresh after a failed save")
	}
}

func TestFileOwnerRetainsARefusalUntilTheRelayAcceptsIt(t *testing.T) {
	c, r, f, v := fileSetup(t)
	v.refreshErr = delivery.ErrUnusable
	r.lose = "before"
	if err := delivery.Step(t.Context(), c, f, now); err == nil || v.refreshes != 1 || !slices.Equal(r.decisions, []string{"REJECT"}) {
		t.Fatal("expected a lost refusal")
	}
	v.refreshErr = nil
	r.lose = ""
	owner := f.reopen(t)
	if err := delivery.Step(t.Context(), c, owner, now); err != nil || v.refreshes != 1 ||
		!slices.Equal(r.decisions, []string{"REJECT", "REJECT"}) {
		t.Fatal("did not repeat just the refusal", err)
	}
	if err := delivery.Step(t.Context(), c, owner, now); err != nil {
		t.Fatal(err)
	}
	checkLogin(t, owner, v.proof.Base, nil)
}

func TestFileOwnerIncompleteRefreshNeverAcknowledged(t *testing.T) {
	c, r, f, v := fileSetup(t)
	v.refreshErr = errors.New("private refresh detail")
	if err := f.VerifyAndStage(t.Context(), v.proof, v.packet); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("uncertain refresh succeeded or leaked")
	}
	f = f.reopen(t)
	v.refreshErr = nil
	if delivery.Step(t.Context(), c, f, now) == nil || v.opens != 2 || v.refreshes != 1 || len(r.decisions) != 0 {
		t.Fatal("retried or acknowledged an interrupted refresh")
	}
	if f.Activate(t.Context(), v.proof, now()) == nil {
		t.Fatal("activated a marker without a candidate")
	}
	p := v.proof.Base
	checkLogin(t, f, p, &v.proof)
	r.slot.Receipt.Phase, r.slot.Offer = "CANCELLED", nil
	if err := delivery.Step(t.Context(), c, f, now); err != nil {
		t.Fatal(err)
	}
	checkLogin(t, f, p, nil)
}

func TestFileOwnerRechecksPendingAfterRestart(t *testing.T) {
	c, r, f, v := fileSetup(t)
	r.lose = "before"
	if delivery.Step(t.Context(), c, f, now) == nil {
		t.Fatal("missing lost ACK")
	}
	f = f.reopen(t)
	r.lose = ""
	v.openErr = errors.New("private verifier detail")
	if err := delivery.Step(t.Context(), c, f, now); err == nil || strings.Contains(err.Error(), "private") ||
		v.opens != 2 || v.refreshes != 1 || len(r.decisions) != 1 {
		t.Fatal("reused an unverified claim or disclosed an error")
	}
	v.openErr = delivery.ErrUnusable
	if delivery.Step(t.Context(), c, f, now) != nil || !slices.Equal(r.decisions, []string{"ACK", "REJECT"}) {
		t.Fatal("definitive refusal was not distinguished from a temporary failure")
	}
	if err := delivery.Step(t.Context(), c, f, now); err != nil {
		t.Fatal(err)
	}
	checkLogin(t, f, v.proof.Base, nil)
}

func TestFileOwnerOnlyMutatesTheExactStage(t *testing.T) {
	_, _, f, v := fileSetup(t)
	if err := f.VerifyAndStage(t.Context(), v.proof, v.packet); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*delivery.Stage){
		func(s *delivery.Stage) { s.Base.ApprovedAt = now() },
		func(s *delivery.Stage) { s.Base.PairingID = connection },
		func(s *delivery.Stage) { s.Version++ },
		func(s *delivery.Stage) { s.DeliveryID = connection },
		func(s *delivery.Stage) { s.Session.Sid = "another" },
	} {
		stale := v.proof
		mutate(&stale)
		if f.Activate(t.Context(), stale, now()) == nil || f.Discard(t.Context(), stale) == nil ||
			f.VerifyAndStage(t.Context(), stale, v.packet) == nil {
			t.Fatal("mutated a different generation")
		}
	}
	if f.Activate(t.Context(), v.proof, approved) == nil {
		t.Fatal("reused the previous approval")
	}
	f.now = func() time.Time { return v.fresh.RefreshExpiresAt }
	f = f.reopen(t)
	if f.Activate(t.Context(), v.proof, now()) == nil {
		t.Fatal("activated expired local credentials")
	}
	p := v.proof.Base
	checkLogin(t, f, p, &v.proof)
	if err := f.Discard(t.Context(), v.proof); err != nil {
		t.Fatal(err)
	}
	checkLogin(t, f, p, nil)
}

func TestFileOwnerLateRefreshCannotOverwriteReplacement(t *testing.T) {
	c, r, f, v := fileSetup(t)
	replacement := fileFixture{files: agentFiles(t), key: f.key, verifier: v, now: now}.reopen(t)
	p := v.proof.Base
	p.PairingID = "00000000-0000-4000-8000-000000000999"
	active := login(p, p.Active, "replacement")
	if err := replacement.Retain(p, active, qrFixture{}); err != nil {
		t.Fatal(err)
	}
	v.duringRefresh = func() {
		data, err := os.ReadFile(replacement.files.SessionPath())
		if err != nil || state.WriteAtomic(f.files.SessionPath(), data, 0o600) != nil {
			t.Fatal("replacing synthetic login failed")
		}
	}
	if delivery.Step(t.Context(), c, f, now) == nil || len(r.decisions) != 0 {
		t.Fatal("stale refresh was acknowledged")
	}
	checkLogin(t, f, p, nil)
}

func TestFileOwnerDoesNotAdoptOrRepairForeignFiles(t *testing.T) {
	_, _, f, v := fileSetup(t)
	p := v.proof.Base
	active := login(p, p.Active, "old")
	empty := fileFixture{files: agentFiles(t), key: testKey(t), verifier: v, now: now}.reopen(t)
	legacy, other := p, active
	legacy.RetainedV2 = false
	other.Isu++
	if empty.Retain(legacy, active, qrFixture{}) == nil || empty.Retain(p, other, qrFixture{}) == nil {
		t.Fatal("adopted a legacy or foreign login")
	}
	if _, err := os.Stat(empty.files.SessionPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid retention wrote a login")
	}
	if f.Retain(p, active, qrFixture{}) == nil {
		t.Fatal("reinitialized an existing login")
	}
	for _, data := range []string{`{"refreshToken":"legacy"}`, `{"private`} {
		if err := state.WriteAtomic(f.files.SessionPath(), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.State(t.Context()); err == nil || strings.Contains(err.Error(), "private") || f.Retain(p, active, qrFixture{}) == nil {
			t.Fatal("foreign file used, disclosed or overwritten")
		}
	}
}

func TestFileOwnerRevalidatesStoredCredentials(t *testing.T) {
	c, r, f, v := fileSetup(t)
	r.lose = "after"
	if delivery.Step(t.Context(), c, f, now) == nil {
		t.Fatal("missing lost ACK")
	}
	r.lose = ""
	path := f.files.SessionPath()
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Clone(saved)
	damaged[len(damaged)/2] ^= 1
	for _, broken := range [][]byte{damaged, saved[:1], saved[:len(saved)-1]} {
		if err := state.WriteAtomic(path, broken, 0o600); err != nil {
			t.Fatal(err)
		}
		if delivery.Step(t.Context(), c, f, now) == nil || f.Activate(t.Context(), v.proof, now()) == nil {
			t.Fatal("damaged local credentials survived recovery")
		}
	}
	if err := state.WriteAtomic(path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.State(t.Context()); err == nil {
		t.Fatal("trusted a non-private login")
	}
}
