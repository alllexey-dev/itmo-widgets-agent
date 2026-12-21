//go:build unix

package delivery_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/agent"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/pair"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

func TestDamagedRetainedLoginDoesNotBlockRevocation(t *testing.T) {
	for _, mode := range []string{"missing-key", "damaged-key", "damaged-login"} {
		for _, action := range []string{"unpair", "401"} {
			t.Run(mode+"/"+action, func(t *testing.T) {
				c, server, _, files, _ := runtimeFixture(t)
				h := newRunner(t, c, server, files)
				key := filepath.Join(files.Dir, "session.key")
				switch mode {
				case "missing-key":
					if err := os.Remove(key); err != nil {
						t.Fatal(err)
					}
				case "damaged-key":
					if err := os.WriteFile(key, []byte("incomplete"), 0o600); err != nil {
						t.Fatal(err)
					}
				case "damaged-login":
					if err := os.WriteFile(files.SessionPath(), []byte("private-unreadable-login"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				st := state.State{Watch: &state.WatchRecord{Binding: "previous"}, Cursor: 34}
				if err := files.SaveState(st); err != nil {
					t.Fatal(err)
				}
				original := readFixture(t, files.SessionPath())
				var msg string
				if action == "401" {
					server.status = 401
					err := h.run(t, nil)
					if !errors.Is(err, agent.ErrTokenRevoked) || !slices.Equal(h.calls, []string{"GET /api/client/me"}) {
						t.Fatal("did not confirm revocation on the exact token", err)
					}
					msg = err.Error()
				} else {
					u, err := h.agent.Unpair(t.Context())
					if err != nil || !u.Server || !slices.Equal(h.calls, []string{"DELETE /api/client/self"}) {
						t.Fatal("did not revoke the original connection", err)
					}
					msg = u.Message()
				}
				if h.logouts != 0 || h.refreshes != 0 || strings.Contains(msg, h.token) ||
					strings.Contains(msg, "private-unreadable-login") || !strings.Contains(msg, "IW_STATE_DIR") {
					t.Fatal("tried an untrusted login or gave no recovery path")
				}
				requireAbsent(t, files.TokenPath)
				if !bytes.Equal(original, readFixture(t, files.SessionPath())) {
					t.Fatal("erased an unverified login")
				}
				if got, err := files.State(); err != nil || got.Cursor != 34 || got.Watch != nil {
					t.Fatal("wrong state after disconnect")
				}
				calls := len(h.calls)
				err := h.agent.PairFlow("fixture", "test", pair.Text{}).Pair(t.Context(), false)
				if err == nil || !strings.Contains(err.Error(), "IW_STATE_DIR") || len(h.calls) != calls {
					t.Fatal("started a fresh pairing on top of unknown files")
				}
			})
		}
	}
}

func TestDamagedRetainedLoginIsNotEvidenceOfRevocation(t *testing.T) {
	c, server, _, files, _ := runtimeFixture(t)
	h := newRunner(t, c, server, files)
	if err := os.Remove(filepath.Join(files.Dir, "session.key")); err != nil {
		t.Fatal(err)
	}
	err := h.run(t, nil)
	if err == nil || !strings.Contains(err.Error(), "unpair") || !slices.Equal(h.calls, []string{"GET /api/client/me"}) ||
		errors.Is(err, agent.ErrTokenRevoked) {
		t.Fatal("local damage closed a live connection or left a retry loop", err)
	}
	if token, err := files.Token(); err != nil || token != c.Token {
		t.Fatal("active token erased")
	}
}

func TestRetainedUnpairRejectsReplacementEvenWithTheSameTokenText(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		c, server, _, files, _ := runtimeFixture(t)
		h := newRunner(t, c, server, files)
		if damaged {
			if err := os.Remove(filepath.Join(files.Dir, "session.key")); err != nil {
				t.Fatal(err)
			}
		}
		original := readFixture(t, files.SessionPath())
		h.onRevoke = func() {
			if err := files.SaveToken(c.Token); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := h.agent.Unpair(t.Context()); err == nil {
			t.Fatal("removed a concurrently replaced connection")
		}
		if token, err := files.Token(); err != nil || token != c.Token || !bytes.Equal(original, readFixture(t, files.SessionPath())) {
			t.Fatal("changed the replacement")
		}
	}
}

func TestDevDeliveryDoesNotUseAnAliasedToken(t *testing.T) {
	c, server, _, files, _ := runtimeFixture(t)
	h := newRunner(t, c, server, files)
	target := filepath.Join(t.TempDir(), "token")
	if err := os.Rename(files.TokenPath, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, files.TokenPath); err != nil {
		t.Fatal(err)
	}
	if _, err := h.agent.Unpair(t.Context()); err == nil || len(h.calls) != 0 {
		t.Fatal("unpair followed a token symlink")
	}
}

func TestRetainedLoopRequiresExactlyTheRefreshGrant(t *testing.T) {
	for _, grants := range [][]string{nil, {}, {backend.SSOGrantID}, {backend.RefreshGrantID, backend.SSOGrantID}, {backend.RefreshGrantID, backend.RefreshGrantID}} {
		c, server, _, files, _ := runtimeFixture(t)
		server.slot = backend.AgentDelivery{Receipt: backend.DeliveryReceipt{Phase: "EMPTY"}}
		server.me.Connection.ItmoGrants = grants
		h := newRunner(t, c, server, files)
		err := h.run(t, nil)
		if err == nil || !strings.Contains(err.Error(), "My ITMO") || len(h.reports) != 0 ||
			h.refreshes != 0 || h.logouts != 0 || h.agent.ITMO.Session() != nil {
			t.Fatal("continued without the exact approved grant", err)
		}
		r, err := agent.ReadReport(h.agent.Files)
		if err != nil || r.Session == agent.SessionOK || r.LastError == "" || !r.HasToken {
			t.Fatal("status advertised an unsupported grant")
		}
	}
}
