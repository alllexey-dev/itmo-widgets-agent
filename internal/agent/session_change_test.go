package agent

import (
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/fake"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

func TestRenewalWithTheSameFileTimestamp(t *testing.T) {
	for _, step := range []string{"active", "late rejection", "closed then renewed"} {
		t.Run(step, func(t *testing.T) {
			h := newHarness(t, true)
			a := h.a
			stamp := time.Unix(1_800_000_000, 0)
			stampSession := func() {
				t.Helper()
				if err := os.Chtimes(a.Files.SessionPath(), stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			stampSession()
			a.checkSession(h.ctx)
			next := *a.ITMO.Session()
			next.Sid, next.RefreshToken = "synthetic-next", "synthetic-refresh-next"
			if step == "closed then renewed" {
				a.st.LastPollAt = h.clock.Now()
				a.closeSession(h.ctx)
				before, err := ReadReport(a.Files)
				if err != nil || before.Session != SessionClosed {
					t.Fatal("the current login was not closed")
				}
				b, err := os.ReadFile(a.Files.StatePath())
				if err != nil || strings.Contains(string(b), "sid-0") || strings.Contains(string(b), "SECRET") {
					t.Fatal("a login was exposed in the event file")
				}
			}
			if _, err := a.Files.SaveSession(next); err != nil {
				t.Fatal(err)
			}
			stampSession()
			if step == "late rejection" {
				a.closeSession(h.ctx)
			}
			if step != "active" {
				report, err := ReadReport(a.Files)
				if err != nil || report.Session != SessionOK {
					t.Fatal("status treated the replacement login as closed")
				}
			}
			if step == "closed then renewed" {
				if err := Health(a.Files, h.clock.Now()); err != nil {
					t.Fatal("an earlier session still controls health")
				}
			}
			a.checkSession(h.ctx)
			if !a.sessionOK || a.ITMO.Session() == nil || a.ITMO.Session().Sid != next.Sid || a.st.SessionClosedMtime != 0 {
				t.Fatal("the agent did not pick up a renewed login with the same mtime")
			}
		})
	}
}

func TestOldPollCannotWipeOrBookWithAReplacementPairing(t *testing.T) {
	for _, status := range []int{200, 401} {
		h := newHarness(t, true)
		var called atomic.Bool
		h.b.BeforeEvents = func(string) {
			if called.Swap(true) {
				return
			}
			if err := h.a.Files.SaveToken("iwc_synthetic_new"); err != nil {
				t.Error(err)
			}
			if _, err := h.a.Files.SaveSession(state.Session{Isu: 100002, Sid: "next", RefreshToken: "replacement"}); err != nil {
				t.Error(err)
			}
		}
		reply := page(1, sportEvent(1, "e1", 9123))
		if status == 401 {
			reply = fake.Response{Status: status, Code: "unauthorized"}
		}
		h.b.Responses = []fake.Response{reply}
		err := h.a.Run(h.ctx)
		token, tokenErr := h.a.Files.Token()
		s, _, ok, sessionErr := h.a.Files.Session()
		if !called.Load() || tokenErr != nil || token != "iwc_synthetic_new" || !ok || sessionErr != nil || s.Sid != "next" {
			t.Errorf("poll %d removed replacement state", status)
		}
		if len(h.f.LoggedOut()) != 0 || h.f.MyCalls != 0 || errors.Is(err, ErrTokenRevoked) || err == nil {
			t.Errorf("poll %d affected an unrelated login or accepted an old event", status)
		}
	}
}

func TestUnpairClearsClosedSessionMarkerWithoutLosingPollHistory(t *testing.T) {
	h := newHarness(t, true)
	a := h.a
	a.checkSession(h.ctx)
	a.st.Cursor = 7
	a.closeSession(h.ctx)
	if err := a.Files.Wipe(); err != nil {
		t.Fatal(err)
	}
	st, err := a.Files.State()
	if err != nil || st.SessionClosedMtime != 0 || st.SessionClosedBinding != "" || st.Cursor != 7 {
		t.Fatal("unexpected state after unpair")
	}
}
