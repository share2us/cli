// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// Fixes from the fourth PR #221 review.

// The reminder is typed only into an EMPTY input box: typing into an owner draft would submit the owner's
// half-written text. The draft does not block ending rules.
func TestLease_ReminderOnlyIntoEmptyInput(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.lingering("L", FinalCancelled)
	h.do(h.m.Stop(W, "P0", ""))
	h.adv(46 * time.Second)
	h.do(h.m.Screen(W, false, false))
	effs := h.do(h.m.Idle(W, "owner's half-written draft", false))
	if n := count[TypeText](effs, nil); n != 0 {
		t.Fatalf("reminder typed into an owner draft: %+v", effs)
	}
	h.wantState("A", Typed)
	h.wantState("L", Ended) // a draft without its id does not block an end
	effs = h.do(h.m.Idle(W, "", false))
	if count(effs, func(x TypeText) bool { return x.Request == "A" }) != 1 {
		t.Fatalf("no reminder once the input is empty: %+v", effs)
	}
}

// A never-pasted lease ended by cancel or deadline gets no late follow-up from any report.
func TestLease_NoLateFollowUpForNeverPastedLease(t *testing.T) {
	for _, final := range []string{"cancel", "deadline"} {
		t.Run(final, func(t *testing.T) {
			h := newHarness(t)
			h.pending("A")
			if final == "cancel" {
				h.do(h.m.Cancel("A"))
			} else {
				h.do(h.m.Deadline("A"))
			}
			h.wantState("A", Ended)
			h.do(h.m.Report("A", "r"))
			if ls := latesFor(h.all, "A"); len(ls) != 0 {
				t.Fatalf("late follow-up for a never-pasted lease: %+v", ls)
			}
		})
	}
}

// The paste hand-off is persisted: a pending lease whose paste was in flight restores typed + unverified and is
// never retyped; a pending lease never handed to Paste restores pending and is typed normally.
func TestLease_RestorePasteHandOff(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")                                                                     // Paste emitted, no result
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7})) // waits behind A
	h.restart(true)
	h.wantState("A", Typed)
	if l, _ := h.m.Get("A"); !l.Unverified {
		t.Fatal("in-flight paste not restored unverified")
	}
	h.wantState("B", Pending)
	h.do(h.m.Screen(W, false, false))
	if n := pastesOf(h.all, "A"); n != 1 {
		t.Fatalf("A pasted %d times", n)
	}
	if n := pastesOf(h.all, "B"); n != 1 {
		t.Fatalf("B pasted %d times, want 1 after the restart", n)
	}
}

// After a restart, a never-pasted cancelled lease still gets no follow-up (the flag survives persistence).
func TestLease_PasteSentSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.do(h.m.Release("A"))
	h.restart(true)
	if l, ok := h.m.Get("A"); !ok || !l.PasteSent {
		t.Fatalf("paste hand-off not persisted: %+v", l)
	}
	if ls := latesFor(h.do(h.m.Report("A", "r")), "A"); len(ls) != 1 {
		t.Fatalf("late follow-up after restart = %+v", ls)
	}
}
