package delivery_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

func createLocal(t *testing.T, files state.Files, v *verifier) *delivery.FileOwner {
	t.Helper()
	p := v.proof.Base
	o, err := delivery.CreateLocalOwner(files, p, login(p, p.Active, "old"), qrFixture{}, v, now)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected file or directory")
	}
}

func TestLocalOwnerLogoutCannotInvalidateAnInFlightAck(t *testing.T) {
	files := agentFiles(t)
	c, r, v := verifiedOffer(t)
	o := createLocal(t, files, v)
	other, err := delivery.OpenLocalOwner(files, v, now)
	if err != nil {
		t.Fatal(err)
	}
	// The relay has accepted the candidate. Until the reply reaches the
	// agent and it activates the login, the local pair still names the old one.
	r.afterPost = func() {
		done := make(chan error, 1)
		go func() { done <- other.Wipe(v.proof.Base) }()
		select {
		case err := <-done:
			if err == nil {
				t.Error("logout erased the candidate while ACK was in flight")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("logout waited for the in-flight request")
		}
	}
	if err := delivery.Step(t.Context(), c, o, now); err != nil {
		t.Fatalf("delivery ended in %s without local activation: %v", r.slot.Receipt.Phase, err)
	}
	current, attempt, err := o.State(t.Context())
	if err != nil || current.Active != v.proof.Session || attempt != nil || v.refreshes != 1 || len(r.decisions) != 1 {
		t.Fatal("wrong durable login after ACK")
	}
	if err := other.Wipe(current); err != nil {
		t.Fatal("logout stayed blocked after the delivery", err)
	}
}

func TestLocalOwnerRegistrationExcludesAnotherStep(t *testing.T) {
	c, r, v := verifiedOffer(t)
	files := agentFiles(t)
	o := createLocal(t, files, v)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(files.Dir), alias); err != nil {
		t.Fatal(err)
	}
	other, err := delivery.OpenLocalOwner(state.Files{Dir: filepath.Join(alias, "agent")}, v, now)
	if err != nil {
		t.Fatal(err)
	}
	r.afterPost = func() {
		client, relay, _ := verifiedOffer(t)
		if err := delivery.Step(t.Context(), client, other, now); err == nil || relay.reads != 0 {
			t.Fatal("competing step reached the relay during registration")
		}
	}
	if err := delivery.Register(t.Context(), c, o, now); err != nil || r.register != 1 {
		t.Fatal("failed to register", err)
	}
}

func TestLocalOwnerStateAndWipeOnTheSameOwner(t *testing.T) {
	files := agentFiles(t)
	_, _, v := verifiedOffer(t)
	o := createLocal(t, files, v)
	done := make(chan bool, 1)
	go func() {
		p, stage, err := o.State(t.Context())
		done <- err != nil || p == v.proof.Base && stage == nil
	}()
	err := o.Wipe(v.proof.Base)
	if !<-done {
		t.Fatal("read an incomplete login during logout")
	}
	if err != nil && o.Wipe(v.proof.Base) != nil {
		t.Fatal("could not retry logout after a concurrent read")
	}
	if _, _, err := o.State(t.Context()); err == nil {
		t.Fatal("the wiped owner still returned a login")
	}
	if entries, err := os.ReadDir(files.Dir); err != nil || len(entries) != 0 {
		t.Fatal("logout left a login, key or lock file behind")
	}
}

func TestLocalOwnerCrashAfterAckReleasesTheDirectory(t *testing.T) {
	const child = "IW_TEST_CRASH_AFTER_ACK"
	c, r, v := verifiedOffer(t)
	if os.Getenv(child) == "1" {
		o, err := delivery.OpenLocalOwner(state.Files{Dir: "."}, v, now)
		if err != nil {
			t.Fatal(err)
		}
		r.afterPost = func() {
			if r.slot.Receipt.Phase != "ACKED" {
				t.Fatal("expected ACK")
			}
			_, _ = os.Stdout.Write([]byte{1})
			_, _ = io.Copy(io.Discard, os.Stdin)
			os.Exit(23) // End the process before activation, without running defers.
		}
		err = delivery.Step(t.Context(), c, o, now)
		t.Fatal("delivery did not reach ACK", err)
	}

	files := agentFiles(t)
	o := createLocal(t, files, v)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestLocalOwnerCrashAfterAckReleasesTheDirectory$")
	cmd.Dir, cmd.Env = files.Dir, []string{child + "=1"}
	ready, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stop, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var signal [1]byte
	_, readErr := io.ReadFull(ready, signal[:])
	wipe := o.Wipe(v.proof.Base)
	stop.Close()
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 23 || readErr != nil || signal[0] != 1 {
		t.Fatal("child did not stop at the ACK", err)
	}
	if wipe == nil {
		t.Fatal("logout erased another process's acknowledged login")
	}
	// Mirror the child's accepted ACK in the surviving process's relay.
	r.accept()
	if err := delivery.Step(t.Context(), c, o, now); err != nil {
		t.Fatal("owner could not recover after process exit", err)
	}
	p, stage, err := o.State(t.Context())
	if err != nil || stage != nil || p.Active != v.proof.Session || v.refreshes != 0 || len(r.decisions) != 0 {
		t.Fatal("lost the login or repeated a refresh or ACK")
	}
}

func TestLocalOwnerExplicitQRAndRecovery(t *testing.T) {
	files := agentFiles(t)
	files.Dir = filepath.Join(files.Dir, "nested")
	c, r, v := verifiedOffer(t)
	p := v.proof.Base
	if _, err := delivery.OpenLocalOwner(files, v, now); !errors.Is(err, delivery.ErrQRRequired) {
		t.Fatal("expected a QR on a new installation")
	}
	legacy := p
	legacy.RetainedV2 = false
	if _, err := delivery.CreateLocalOwner(files, legacy, login(p, p.Active, "old"), qrFixture{}, v, now); err == nil {
		t.Fatal("adopted a regular pairing")
	}
	requireAbsent(t, files.Dir)

	o := createLocal(t, files, v)
	keyPath := filepath.Join(files.Dir, "session.key")
	for path, mode := range map[string]os.FileMode{files.Dir: os.ModeDir | 0o700, keyPath: 0o600, files.SessionPath(): 0o600} {
		if info, err := os.Lstat(path); err != nil || info.Mode() != mode {
			t.Fatal("not a private file or directory")
		}
	}
	key := readFixture(t, keyPath)
	if len(key) != 32 {
		t.Fatal("expected a local AES-256 key")
	}
	r.lose = "after"
	if delivery.Step(t.Context(), c, o, now) == nil {
		t.Fatal("expected lost ACK")
	}
	encrypted := readFixture(t, files.SessionPath())
	for _, value := range [][]byte{key, []byte("old-refresh"), []byte(v.fresh.RefreshToken), []byte(v.fresh.AccessToken), []byte(v.packet)} {
		if bytes.Contains(encrypted, value) {
			t.Fatal("expected encrypted login and candidate")
		}
	}
	o, err := delivery.OpenLocalOwner(files, v, now)
	if err != nil {
		t.Fatal(err)
	}
	r.lose = ""
	if err := delivery.Step(t.Context(), c, o, now); err != nil {
		t.Fatal(err)
	}
	current, staged, err := o.State(t.Context())
	if err != nil || staged != nil || current.Active != v.proof.Session || current.Version != v.proof.Version ||
		v.refreshes != 1 || !bytes.Equal(key, readFixture(t, keyPath)) {
		t.Fatal("wrong recovery or changed key")
	}
	if err := o.Wipe(p); !errors.Is(err, delivery.ErrStale) {
		t.Fatal("stale generation wiped the new login")
	}
	if err := files.SaveState(state.State{Cursor: 13}); err != nil {
		t.Fatal(err)
	}
	if err := o.Wipe(current); err != nil {
		t.Fatal(err)
	}
	requireAbsent(t, keyPath)
	requireAbsent(t, files.SessionPath())
	if s, err := files.State(); err != nil || s.Cursor != 13 {
		t.Fatal("local wipe touched poll state")
	}
	if o.Retain(p, login(p, p.Active, "old"), qrFixture{}) == nil {
		t.Fatal("wiped owner reused an old key")
	}
	createLocal(t, files, v)
	if bytes.Equal(key, readFixture(t, keyPath)) {
		t.Fatal("a new pairing after wipe reused its predecessor's key")
	}
}

func TestLocalOwnerKeyLossRequiresQRWithoutChangingLogin(t *testing.T) {
	files := agentFiles(t)
	_, _, v := verifiedOffer(t)
	o := createLocal(t, files, v)
	keyPath := filepath.Join(files.Dir, "session.key")
	saved := readFixture(t, files.SessionPath())
	if err := os.Rename(keyPath, keyPath+".away"); err != nil {
		t.Fatal(err)
	}
	if _, err := delivery.OpenLocalOwner(files, v, now); !errors.Is(err, delivery.ErrQRRequired) {
		t.Fatal("missing key did not request a QR")
	}
	p := v.proof.Base
	if _, err := delivery.CreateLocalOwner(files, p, login(p, p.Active, "other"), qrFixture{}, v, now); err == nil || o.Wipe(p) == nil {
		t.Fatal("overwrote a login or wiped an unverified pairing")
	}
	requireAbsent(t, keyPath)
	if !bytes.Equal(saved, readFixture(t, files.SessionPath())) {
		t.Fatal("changed the original login")
	}
}

func TestLocalOwnerResumesFailedFirstInstallOnlyAfterExplicitQR(t *testing.T) {
	files := agentFiles(t)
	_, _, v := verifiedOffer(t)
	p := v.proof.Base
	bad := login(p, p.Active, "old")
	bad.AccessToken = strings.Repeat("x", 512<<10) // sealed record exceeds the read limit
	if _, err := delivery.CreateLocalOwner(files, p, bad, qrFixture{}, v, now); err == nil {
		t.Fatal("expected failed login installation")
	}
	keyPath := filepath.Join(files.Dir, "session.key")
	key := readFixture(t, keyPath)
	requireAbsent(t, files.SessionPath())
	if _, err := delivery.OpenLocalOwner(files, v, now); !errors.Is(err, delivery.ErrQRRequired) {
		t.Fatal("opened an orphan key as a login")
	}
	requireAbsent(t, files.SessionPath())
	createLocal(t, files, v)
	if !bytes.Equal(key, readFixture(t, keyPath)) {
		t.Fatal("replaced a private key instead of completing the first install")
	}
	if err := os.Truncate(files.SessionPath(), (512<<10)+1); err != nil {
		t.Fatal(err)
	}
	if _, err := delivery.OpenLocalOwner(files, v, now); err == nil {
		t.Fatal("accepted an oversized login")
	}
}

func TestLocalOwnerRefusesUntrustedFiles(t *testing.T) {
	_, _, v := verifiedOffer(t)
	p := v.proof.Base
	for _, kind := range []string{"wide dir", "dir link", "key link", "hard link", "wide key", "short key", "legacy", "login link"} {
		t.Run(kind, func(t *testing.T) {
			files := agentFiles(t)
			keyPath := filepath.Join(files.Dir, "session.key")
			other := filepath.Join(t.TempDir(), "other")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			if kind == "dir link" {
				must(os.Mkdir(other, 0o700))
				must(os.Symlink(other, files.Dir))
			} else {
				must(os.Mkdir(files.Dir, 0o700))
				must(os.WriteFile(other, testKey(t), 0o600))
			}
			switch kind {
			case "wide dir":
				must(os.Chmod(files.Dir, 0o755))
			case "key link":
				must(os.Symlink(other, keyPath))
			case "hard link":
				must(os.Link(other, keyPath))
			case "wide key":
				must(os.WriteFile(keyPath, testKey(t), 0o600))
				must(os.Chmod(keyPath, 0o644))
			case "short key":
				must(os.WriteFile(keyPath, testKey(t)[:31], 0o600))
			case "legacy":
				must(os.WriteFile(files.SessionPath(), []byte("legacy"), 0o600))
			case "login link":
				must(os.Symlink(other, files.SessionPath()))
			}
			before, err := os.Lstat(files.Dir)
			must(err)
			if _, err := delivery.CreateLocalOwner(files, p, login(p, p.Active, "old"), qrFixture{}, v, now); err == nil {
				t.Fatal("installed in an untrusted or occupied location")
			}
			after, err := os.Lstat(files.Dir)
			must(err)
			if before.Mode() != after.Mode() {
				t.Fatal("silently changed directory permissions")
			}
			if kind == "legacy" {
				requireAbsent(t, keyPath)
				if string(readFixture(t, files.SessionPath())) != "legacy" {
					t.Fatal("replaced the old login")
				}
			} else if kind == "login link" {
				requireAbsent(t, keyPath)
			} else {
				requireAbsent(t, files.SessionPath())
			}
		})
	}
}

func TestLocalOwnerSupportsParentAliasesButRejectsRelinking(t *testing.T) {
	_, _, v := verifiedOffer(t)
	parent := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	files := state.Files{Dir: filepath.Join(alias, "agent")}
	o := createLocal(t, files, v)
	if _, err := delivery.OpenLocalOwner(files, v, now); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(files.Dir, "session.key")
	if err := os.Rename(key, key+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(key+".moved", key); err != nil {
		t.Fatal(err)
	}
	if _, err := delivery.OpenLocalOwner(files, v, now); err == nil || o.Wipe(v.proof.Base) == nil {
		t.Fatal("followed a replacement key link")
	}
	_ = readFixture(t, key+".moved")
	_ = readFixture(t, files.SessionPath())
}

func TestLocalOwnerUnavailableOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows guard")
	}
	files := agentFiles(t)
	_, _, o := setup(t)
	p := o.pair
	if _, err := delivery.CreateLocalOwner(files, p, login(p, p.Active, "old"), qrFixture{}, &verifier{}, now); err == nil {
		t.Fatal("enabled the pilot on Windows")
	}
	requireAbsent(t, files.Dir)
}
