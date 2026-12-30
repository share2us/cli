// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"sort"
	"testing"
	"time"
)

// Fixes from the sixth PR #221 review.

// 1. A late PreToolUse or UserPromptSubmit for an older turn (id already seen, not the running one) is ignored: it
// must not restart that turn.
func TestLease_LateHookForOlderTurnIgnored(t *testing.T) {
	for name, late := range map[string]func(h *harness){
		"PreToolUse":       func(h *harness) { h.do(h.m.PreToolUse(W, "P0")) },
		"UserPromptSubmit": func(h *harness) { h.do(h.m.UserPromptSubmit(W, "P0", "owner prompt", false)) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.reported("A")
			h.do(h.m.Stop(W, "P0", ""))
			late(h)
			h.adv(5 * time.Second)
			wantOneFinal(t, h.do(h.m.Quiet(W)), "A", StatusDone, false)
		})
	}
}

// 2+3. A reported lease whose report turn already ended keeps that fact even when the owner starts a new turn:
// no ended-early note from a later Interrupt or Release.
func TestLease_ReportTurnDoneIsSticky(t *testing.T) {
	for name, ev := range map[string]func(h *harness) []Effect{
		"interrupt": func(h *harness) []Effect { return h.m.Interrupt(W, "P5") },
		"release":   func(h *harness) []Effect { return h.m.Release("A") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.reported("A")
			h.do(h.m.Stop(W, "P0", ""))
			h.do(h.m.UserPromptSubmit(W, "P5", "owner prompt", false)) // the owner's next turn
			wantOneFinal(t, h.do(ev(h)), "A", StatusDone, false)
		})
	}
	t.Run("ends at the next quiet", func(t *testing.T) {
		h := newHarness(t)
		h.reported("A")
		h.do(h.m.Stop(W, "P0", ""))
		h.do(h.m.UserPromptSubmit(W, "P5", "owner prompt", false))
		h.do(h.m.Interrupt(W, "P5"))
		h.wantState("A", Ended)
	})
}

// 4. ProcessGone with survivors resets the window's turn view and makes its screen unknown.
func TestLease_ProcessGoneResetsWindowForSurvivors(t *testing.T) {
	h := newHarness(t)
	h.ownerTurn("P0")
	h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true}))
	h.do(h.m.PasteResult("A", true))
	h.do(h.m.Deliver(Delivery{Request: "C", Window: W, Agent: Claude, PID: 50, ProcStart: 9, Busy: true}))
	h.do(h.m.PasteResult("C", true))
	h.do(h.m.ProcessGone(W, 42, 7))
	w := h.m.windows[W]
	if w.turn != "" || w.busy || !w.lastStop.IsZero() || len(w.seen) != 0 || !w.unknown {
		t.Fatalf("window not reset: turn=%q busy=%v lastStop=%v seen=%d unknown=%v", w.turn, w.busy, w.lastStop, len(w.seen), w.unknown)
	}
	h.adv(time.Minute)
	if effs := h.do(h.m.Idle(W, "", false)); len(effs) != 0 {
		t.Fatalf("Idle acted before a fresh screen read: %+v", effs)
	}
	h.do(h.m.Screen(W, false, false))
	h.adv(time.Minute)
	if effs := h.do(h.m.Idle(W, "", false)); count[TypeText](effs, nil) != 1 {
		t.Fatalf("no reminder after a fresh screen read: %+v", effs)
	}
}

// 5. Deadline and Cancel settle an owned lease whose own Stop already arrived as row 13; a never-pasted lease
// ended at the deadline gets its own reason.
func TestLease_DeadlineCancel_OwnStopSettlesRow13(t *testing.T) {
	for name, ev := range map[string]func(h *harness) []Effect{
		"deadline": func(h *harness) []Effect { return h.m.Deadline("A") },
		"cancel":   func(h *harness) []Effect { return h.m.Cancel("A") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.owned("A")
			h.do(h.m.Stop(W, "P1", "last words"))
			h.adv(5 * time.Second) // row 13 settles once the window is quiet (review round 7)
			effs := h.do(ev(h))
			h.wantState("A", Ended)
			s := wantOneFinal(t, effs, "A", StatusDone, false)
			if !s.NoReport || s.Text != "last words" {
				t.Fatalf("status = %+v", s)
			}
		})
	}
	t.Run("deadline never pasted", func(t *testing.T) {
		h := newHarness(t)
		h.pending("A")
		s := wantOneFinal(t, h.do(h.m.Deadline("A")), "A", StatusFailed, false)
		if s.Reason != ReasonDeadlineNotStarted {
			t.Fatalf("reason = %q", s.Reason)
		}
	})
}

// 6. A lost PasteResult times out: the paste counts as unconfirmed (typed + unverified, never retyped) and the
// lock clears. Stuck pending leases get the release ask.
func TestLease_PasteTimeout(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7}))
	h.adv(PasteTimeout - time.Second)
	if pastesOf(h.do(h.m.Screen(W, false, false)), "B") != 0 {
		t.Fatal("lock cleared before the paste timeout")
	}
	h.adv(2 * time.Second)
	effs := h.do(h.m.Screen(W, false, false))
	h.wantState("A", Typed)
	if l, _ := h.m.Get("A"); !l.Unverified {
		t.Fatal("timed-out paste not unverified")
	}
	if st := statusesFor(effs, "A"); len(st) != 1 || st[0].Reason != ReasonNotConfirmed {
		t.Fatalf("A statuses = %+v", st)
	}
	if pastesOf(effs, "B") != 1 || pastesOf(h.all, "A") != 1 {
		t.Fatalf("lock not cleared or A retyped: %+v", effs)
	}
	h.do(h.m.PasteResult("A", true)) // the lost result arriving late changes nothing
	h.wantState("A", Typed)
}

func TestLease_StaleAsksStuckPending(t *testing.T) {
	h := newHarness(t)
	h.pending("A")
	h.adv(11 * time.Minute)
	if effs := h.do(h.m.Stale()); count(effs, func(a AskRelease) bool { return a.Request == "A" }) != 1 {
		t.Fatalf("no release ask for a stuck pending lease: %+v", effs)
	}
}

// 7. Restore orders the ended ids by time and applies the age bound to ended leases too.
func TestLease_RestoreEndedIDsOrderedAndAged(t *testing.T) {
	h := newHarness(t)
	now := h.now
	snap := Snapshot{
		Ended: []EndedID{
			{Request: "new", At: now.Add(-time.Hour)},
			{Request: "old", At: now.Add(-48 * time.Hour)},
		},
		Leases: []Lease{
			{Request: "expired", Window: W, State: Ended, PasteSent: true, FinalSent: true, FinalStatus: StatusFailed,
				EndedAt: now.Add(-EndedKeep - time.Hour)},
			{Request: "mid", Window: W, State: Ended, PasteSent: true, FinalSent: true, FinalStatus: StatusFailed,
				EndedAt: now.Add(-24 * time.Hour)},
		},
	}
	h.do(h.m.Restore(snap, func(Lease) bool { return true }))
	if !sort.SliceIsSorted(h.m.endedOrder, func(i, j int) bool {
		return h.m.ended[h.m.endedOrder[i]].Before(h.m.ended[h.m.endedOrder[j]])
	}) {
		t.Fatalf("ended ids not ordered by time: %v", h.m.endedOrder)
	}
	if _, ok := h.m.ended["expired"]; ok {
		t.Fatal("an ended lease older than EndedKeep was remembered")
	}
	if len(h.m.endedOrder) != 3 {
		t.Fatalf("ended ids = %v", h.m.endedOrder)
	}
}
