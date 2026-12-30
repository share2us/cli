// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// Events added for the slice 2c wiring (PR #223 review round 1).

// A pending lease restored without its text is detached: never pasted, and its deadline ends it as not started.
func TestLease_DetachedPendingIsNeverPastedAndEndsNotStarted(t *testing.T) {
	h := newHarness(t)
	h.pending("A")
	h.restart(true)
	h.do(h.m.Detach("A"))
	if effs := h.do(h.m.Screen(W, false, false)); pastesOf(effs, "A") != 0 {
		t.Fatalf("a detached lease was pasted: %+v", effs)
	}
	h.adv(time.Hour)
	h.idleAfter()
	h.wantState("A", Pending) // no reminder, no unconfirmed status
	for _, st := range statusesFor(h.all, "A") {
		if st.Reason != "" {
			t.Fatalf("status %+v for a lease that was never typed", st)
		}
	}
	if count(h.all, func(x TypeText) bool { return x.Request == "A" }) != 0 {
		t.Fatal("reminded a lease that was never typed")
	}
	f := wantOneFinal(t, h.do(h.m.Deadline("A")), "A", StatusFailed, false)
	if f.Reason != ReasonDeadlineNotStarted {
		t.Fatalf("reason = %q", f.Reason)
	}
	h.wantGuard(W, false)
}

// Attach gives a detached lease its text back: it is pasted once.
func TestLease_AttachPastesADetachedLeaseOnce(t *testing.T) {
	h := newHarness(t)
	h.pending("A")
	h.restart(true)
	h.do(h.m.Detach("A"))
	h.do(h.m.Screen(W, false, false))
	if effs := h.do(h.m.Attach("A")); pastesOf(effs, "A") != 1 {
		t.Fatalf("not pasted on attach: %+v", effs)
	}
	h.do(h.m.Attach("A"))
	h.do(h.m.Screen(W, false, false))
	if n := pastesOf(h.all, "A"); n != 1 {
		t.Fatalf("pasted %d times", n)
	}
}

// A paste the caller did not start leaves the lease pending and unsent, frees the lock for the next lease, and is
// pumped again only after PasteRetryAfter.
func TestLease_PasteSkippedRetriesLater(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7}))
	effs := h.do(h.m.PasteSkipped("A"))
	if pastesOf(effs, "B") != 1 || pastesOf(effs, "A") != 0 {
		t.Fatalf("after skip: %+v", effs)
	}
	if l, _ := h.m.Get("A"); l.PasteSent || l.PasteInFlight || l.State != Pending {
		t.Fatalf("A = %+v", l)
	}
	h.do(h.m.PasteResult("B", true))
	if effs := h.do(h.m.Screen(W, false, false)); pastesOf(effs, "A") != 0 {
		t.Fatalf("retried at once: %+v", effs)
	}
	h.adv(PasteRetryAfter)
	if effs := h.do(h.m.Screen(W, false, false)); pastesOf(effs, "A") != 1 {
		t.Fatalf("not retried: %+v", effs)
	}
}

// A lease cancelled while its paste was handed off, whose paste then never started, has nothing that can run: it
// ends, and no late follow-up is kept for it.
func TestLease_PasteSkippedAfterCancelEnds(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.Cancel("A"))
	h.wantState("A", Lingering)
	h.do(h.m.PasteSkipped("A"))
	h.wantState("A", Ended)
	h.wantGuard(W, false)
}

// A reminder that could not be typed puts the lease back where it was; a later idle reminds it (once) and only the
// reminded turn's end fails it.
func TestLease_ReminderFailedPutsTheLeaseBack(t *testing.T) {
	h := newHarness(t)
	h.reminded("A")
	h.do(h.m.ReminderFailed("A"))
	h.wantState("A", Typed)
	if l, _ := h.m.Get("A"); l.Reminded {
		t.Fatal("still marked reminded")
	}
	effs := h.idleAfter()
	if count(effs, func(x TypeText) bool { return x.Request == "A" }) != 1 || len(finalsFor(effs, "A")) != 0 {
		t.Fatalf("second idle: %+v", effs)
	}
	h.wantState("A", Reminded)
}

// The strict flag is kept over a restart.
func TestLease_StrictSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Strict: true}))
	h.restart(true)
	if l, _ := h.m.Get("A"); !l.Strict {
		t.Fatal("strict lost over a restart")
	}
}

// Turn names the running turn.
func TestLease_TurnNamesTheRunningTurn(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	if h.m.Turn(W) != "P1" {
		t.Fatalf("turn = %q", h.m.Turn(W))
	}
}

// An unreadable window ends its leases, each with one final status: a held report with the note, the rest failed.
func TestLease_UnreadableEndsTheWindowsLeases(t *testing.T) {
	h := newHarness(t)
	h.pending("B") // never pasted (a dialog showed)
	effs := h.do(h.m.Unreadable(W))
	if f := wantOneFinal(t, effs, "B", StatusFailed, false); f.Reason != ReasonWindowUnreadable {
		t.Fatalf("reason = %q", f.Reason)
	}
	h.wantGuard(W, false)
	if effs := h.do(h.m.Unreadable(W)); len(effs) != 0 {
		t.Fatalf("second pass: %+v", effs)
	}
}

// A lease whose text was pasted keeps its marker in an unreadable window while its process lives: an owned or
// reported one may still run its turn, and a typed, never-owned one may sit queued in a busy Claude window (round 5).
func TestLease_UnreadableKeepsStartedLeases(t *testing.T) {
	for _, setup := range []func(*harness){
		func(h *harness) { h.owned("A") },
		func(h *harness) { h.reported("A") },
		func(h *harness) { h.typedBusy("A") },
		func(h *harness) { h.pendingInFlight("A") },
	} {
		h := newHarness(t)
		setup(h)
		if effs := h.do(h.m.Unreadable(W)); len(effs) != 0 {
			t.Fatalf("effects: %+v", effs)
		}
		if l, _ := h.m.Get("A"); l.State == Ended {
			t.Fatalf("a pasted lease ended: %+v", l)
		}
		h.wantGuard(W, true)
	}
}

// A paste the caller reports as not landed, whose prompt nonetheless started a turn (its UserPromptSubmit came while
// the paste was in flight): it was typed after all, so it is never pasted again.
func TestLease_PasteSkippedAfterItsTurnStartedIsNeverRetyped(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.UserPromptSubmit(W, "P1", "Share2Us task, request_id A: do it", false))
	h.do(h.m.PasteSkipped("A"))
	l, _ := h.m.Get("A")
	if !l.PasteSent || l.State == Pending {
		t.Fatalf("A = %+v", l)
	}
	h.adv(PasteRetryAfter)
	if effs := h.do(h.m.Screen(W, false, false)); pastesOf(effs, "A") != 0 {
		t.Fatalf("pasted again: %+v", effs)
	}
}

// Every status carries the lease facts its caller needs, as they were when it was created (the lease may be pruned
// before the caller runs it).
func TestLease_StatusesCarryTheirLease(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.m.leases["A"].Session = "sess"
	effs := h.do(h.m.Cancel("A"))
	var got *SendStatus
	for _, e := range effs {
		if s, ok := e.(SendStatus); ok && s.Request == "A" {
			got = &s
		}
	}
	if got == nil || got.Session != "sess" || got.Window != W || !got.PasteSent {
		t.Fatalf("status = %+v", got)
	}
}

// Abandon ends a never-typed pending lease as not started, with one final status; a typed one is left alone.
func TestLease_AbandonEndsANeverTypedLease(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	effs := h.do(h.m.Abandon("A", "typed delivery was turned off"))
	if f := wantOneFinal(t, effs, "A", StatusFailed, false); f.Reason != "typed delivery was turned off" || f.PasteSent {
		t.Fatalf("final = %+v", f)
	}
	h.wantState("A", Ended)
	h.typedBusy("B")
	if effs := h.do(h.m.Abandon("B", "off")); len(effs) != 0 {
		t.Fatalf("a typed lease was abandoned: %+v", effs)
	}
}
