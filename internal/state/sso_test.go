package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const syntheticToken = "iwc_0123456789abcdefghijklmnopqrstuvwxyzABCDEF0"

func testSSO() Session {
	end := time.Date(2027, 1, 23, 12, 0, 0, 0, time.UTC)
	return Session{
		Isu: 123456, Sid: "synthetic-session", ExpiresAt: end,
		RefreshToken: "synthetic-refresh", AccessToken: "synthetic-access",
		SSO: &SingleSignOn{Value: "synthetic-identity", ExpiresAt: end.Add(-time.Hour)},
	}
}

func TestSSOIsNeverFormattedOrExported(t *testing.T) {
	s := testSSO()
	for _, v := range []any{s.SSO, *s.SSO, s} {
		b, err := json.Marshal(v)
		var line bytes.Buffer
		slog.New(slog.NewJSONHandler(&line, nil)).Info("test", "login", v)
		if err != nil || bytes.Contains(b, []byte(s.SSO.Value)) ||
			strings.Contains(fmt.Sprintf("%v %+v %#v %s", v, v, v, v), s.SSO.Value) ||
			strings.Contains(line.String(), "synthetic-") {
			t.Fatal("secret in diagnostic output")
		}
	}
}

func TestSSOProtectsTheEntireSessionEvenAfterCookieExpiry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent")
	f := Files{Dir: dir, TokenPath: filepath.Join(t.TempDir(), "token")}
	s := testSSO()
	if err := f.CreatePair(syntheticToken, s); err != nil {
		t.Fatal(err)
	}
	read := func() []byte {
		t.Helper()
		b, err := os.ReadFile(f.SessionPath())
		if err != nil || !json.Valid(b) || bytes.Contains(b, []byte("synthetic-")) ||
			bytes.Contains(b, []byte(syntheticToken)) || bytes.Contains(b, []byte("123456")) {
			t.Fatal("expected only a protected record")
		}
		return b
	}
	first := read()
	loaded, _, ok, err := f.Session()
	if err != nil || !ok || loaded.SSO == nil || *loaded.SSO != *s.SSO ||
		loaded.RefreshToken != s.RefreshToken || loaded.AccessToken != s.AccessToken || loaded.Sid != s.Sid {
		t.Fatal("incomplete protected session")
	}
	if _, err := f.SaveSession(loaded); err != nil || bytes.Equal(first, read()) {
		t.Fatal("saving the same login must use a fresh nonce")
	}
	loaded.SSO = nil
	loaded.RefreshToken = "synthetic-rotated"
	if _, err := f.SaveSession(loaded); err != nil {
		t.Fatal(err)
	}
	read()
	restored, _, ok, err := f.Session()
	if err != nil || !ok || restored.SSO != nil || restored.RefreshToken != loaded.RefreshToken {
		t.Fatal("refresh restored an expired grant or lost the login")
	}
	if _, err := f.SaveSession(restored); err != nil {
		t.Fatal(err)
	}
	read()
	if err := f.Wipe(); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("wipe left session material")
	}
	if _, err := f.Token(); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("wipe left the token")
	}
}

func TestSSORejectsCorruptSessionsAndReplacedOrMissingTokens(t *testing.T) {
	dir := t.TempDir()
	f := Files{Dir: dir, TokenPath: filepath.Join(dir, "agent-token")}
	if err := f.CreatePair(syntheticToken, testSSO()); err != nil {
		t.Fatal(err)
	}
	old, _, _, err := f.Session()
	if err != nil {
		t.Fatal(err)
	}
	assertUnreadable := func() {
		t.Helper()
		s, _, ok, err := f.Session()
		if ok || err == nil || s != (Session{}) || strings.Contains(err.Error(), "synthetic-") {
			t.Fatal("unsafe or partial session returned")
		}
	}
	original, err := os.ReadFile(f.SessionPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SaveToken(syntheticToken + "other"); err != nil {
		t.Fatal(err)
	}
	assertUnreadable()
	if _, err := f.SaveSession(old); err == nil {
		t.Fatal("rebound a stale login to another connection")
	}
	if err := os.Remove(f.TokenPath); err != nil {
		t.Fatal(err)
	}
	assertUnreadable()
	if _, err := f.SaveSession(old); err == nil {
		t.Fatal("silently saved without a key")
	}
	if b, err := os.ReadFile(f.SessionPath()); err != nil || !bytes.Equal(b, original) {
		t.Fatal("failed save changed the session")
	}
	if err := f.SaveToken(syntheticToken); err != nil {
		t.Fatal(err)
	}
	// Change ciphertext but keep a valid JSON string and base64 alphabet.
	tampered := bytes.Clone(original)
	i := len(tampered) / 2
	if tampered[i] == 'A' {
		tampered[i] = 'B'
	} else {
		tampered[i] = 'A'
	}
	for _, bad := range [][]byte{tampered, original[:len(original)/2], []byte(`"future-version"`)} {
		if err := os.WriteFile(f.SessionPath(), bad, 0o600); err != nil {
			t.Fatal(err)
		}
		assertUnreadable()
	}
}

func TestSSOCannotPartiallyInstallOrReplaceAnotherPair(t *testing.T) {
	f := Files{Dir: t.TempDir(), TokenPath: filepath.Join(t.TempDir(), "agent-token")}
	if err := f.CreatePair("iwc_short", testSSO()); err == nil {
		t.Fatal("accepted a short key")
	}
	bad := testSSO()
	bad.SSO.Value = ""
	if err := f.CreatePair(syntheticToken, bad); err == nil {
		t.Fatal("accepted empty identity")
	}
	if err := f.SaveToken("iwc_original"); err != nil {
		t.Fatal(err)
	}
	if err := f.CreatePair(syntheticToken, testSSO()); !errors.Is(err, os.ErrExist) {
		t.Fatalf("want file exists, got %v", err)
	}
	if tok, err := f.Token(); err != nil || tok != "iwc_original" {
		t.Fatal("overwrote the concurrent connection")
	}
	if files, err := os.ReadDir(f.Dir); err != nil || len(files) != 0 {
		t.Fatal("staged login leaked after rejection")
	}
}

func TestConcurrentSSOPairingLeavesOnlyTheWinningLogin(t *testing.T) {
	dir := t.TempDir()
	f := Files{Dir: dir, TokenPath: filepath.Join(dir, "agent-token")}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, name := range []string{"alpha", "beta"} {
		go func() {
			<-start
			s := testSSO()
			s.SSO.Value = name
			results <- f.CreatePair(syntheticToken+name, s)
		}()
	}
	close(start)
	a, b := <-results, <-results
	if !((a == nil && errors.Is(b, os.ErrExist)) || (b == nil && errors.Is(a, os.ErrExist))) {
		t.Fatal("expected one successful pairing")
	}
	token, err := f.Token()
	if err != nil {
		t.Fatal(err)
	}
	s, _, ok, err := f.Session()
	if err != nil || !ok || s.SSO == nil || syntheticToken+s.SSO.Value != token {
		t.Fatal("the installed files came from different pairings")
	}
}
