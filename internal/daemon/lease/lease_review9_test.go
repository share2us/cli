// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// Fixes from the ninth PR #221 review.

// wantRow13 checks a row-13 end: done with the last message, no report, no note.
func wantRow13(t *testing.T, effs []Effect, req, text string) {
	t.Helper()
	s := wantOneFinal(t, effs, req, StatusDone, false)
	if !s.NoReport || s.Text != text {
		t.Fatalf("final for %s = %+v, want done with %q and NoReport", req, s, text)
	}
}

// 1. An owned lease whose own Stop arrived (waiting for quiet) is finished: process gone or release ends it as row
// 13, not failed.
func TestLease_OwnStoppedProcessGone_Row13(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Stop(W, "P1", "last words"))
	effs := h.do(h.m.ProcessGone(W, 42, 7))
	h.wantState("A", Ended)
	wantRow13(t, effs, "A", "last words")
}

func TestLease_OwnStoppedRelease_Row13(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Stop(W, "P1", "last words"))
	effs := h.do(h.m.Release("A"))
	h.wantState("A", Ended)
	wantRow13(t, effs, "A", "last words")
}

// A lingering lease whose own Stop arrived (cancelled before quiet) only gets its late follow-up on release: no
// second final.
func TestLease_LingeringOwnStoppedRelease_NoSecondFinal(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Stop(W, "P1", "last words"))
	h.do(h.m.Cancel("A"))
	h.wantState("A", Lingering)
	effs := h.do(h.m.Release("A"))
	h.wantState("A", Ended)
	if ss := statusesFor(effs, "A"); len(ss) != 0 {
		t.Fatalf("statuses on release = %+v", ss)
	}
}

// 2. A restart in the quiet period keeps the own Stop and its last message: the next idle ends it as row 13, not
// via a reminder.
func TestLease_OwnStoppedSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Stop(W, "P1", "last words"))
	h.adv(2 * time.Second)
	h.restart(true)
	h.wantState("A", Owned)
	effs := h.idleAfter()
	h.wantState("A", Ended)
	wantRow13(t, effs, "A", "last words")
}

// The same lease restored with its process dead ends as row 13 at once.
func TestLease_OwnStoppedRestoreDead_Row13(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Stop(W, "P1", "last words"))
	effs := h.restart(false)
	h.wantState("A", Ended)
	wantRow13(t, effs, "A", "last words")
}
