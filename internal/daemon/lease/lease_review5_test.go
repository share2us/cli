// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// Fixes from the fifth PR #221 review.

// Restore ending a dead process's leases pastes nothing, even when a live process's pending lease is waiting.
func TestLease_RestoreDeadProcess_PastesNothing(t *testing.T) {
	h := newHarness(t)
	h.ownerTurn("P0")
	h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true}))
	h.do(h.m.PasteResult("A", true))
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 50, ProcStart: 9, Busy: true, Dialog: true}))
	h.wantState("B", Pending)
	path := h.dir + "/leases.json"
	if err := Save(path, h.m.Snapshot()); err != nil {
		t.Fatal(err)
	}
	snap, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	h.m = NewManager(h.clock)
	effs := h.do(h.m.Restore(snap, func(l Lease) bool { return l.PID != 42 }))
	h.wantState("A", Ended)
	if count[Paste](effs, nil) != 0 {
		t.Fatalf("Restore pasted: %+v", effs)
	}
	if pastesOf(h.do(h.m.Screen(W, true, false)), "B") != 1 {
		t.Fatal("B not pasted after the first screen read")
	}
}

// A restored window is "screen unknown" until a Screen or Deliver read: no paste, no Idle, no Quiet there.
func TestLease_RestoredWindowScreenUnknown(t *testing.T) {
	h := newHarness(t)
	h.reported("A")
	h.typedBusy("C")
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true, Dialog: true}))
	h.restart(true)
	h.do(h.m.Stop(W, "P0", ""))
	h.adv(time.Minute)
	if effs := h.do(h.m.Quiet(W)); len(effs) != 0 {
		t.Fatalf("Quiet acted on an unknown screen: %+v", effs)
	}
	if effs := h.do(h.m.Idle(W, "", false)); len(effs) != 0 {
		t.Fatalf("Idle acted on an unknown screen: %+v", effs)
	}
	if effs := h.do(h.m.Release("C")); pastesOf(effs, "B") != 0 {
		t.Fatalf("pasted into an unknown screen: %+v", effs)
	}
	effs := h.do(h.m.Screen(W, false, false))
	if pastesOf(effs, "B") != 1 {
		t.Fatalf("not pasted after the screen read: %+v", effs)
	}
	h.do(h.m.PasteResult("B", true))
	wantOneFinal(t, h.do(h.m.Quiet(W)), "A", StatusDone, false)
}

// A candidate's Stop that arrives before PasteResult is applied once the lease becomes owned: done with that
// message after quiet, not a reminder.
func TestLease_CandidateStopBeforePasteResult(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.UserPromptSubmit(W, "P1", "request_id A", false))
	h.do(h.m.Stop(W, "P1", "the turn's last words"))
	h.do(h.m.PasteResult("A", true))
	h.wantState("A", Owned)
	h.adv(5 * time.Second)
	effs := h.do(h.m.Quiet(W))
	s := wantOneFinal(t, effs, "A", StatusDone, false)
	if !s.NoReport || s.Text != "the turn's last words" {
		t.Fatalf("status = %+v", s)
	}
	if count[TypeText](h.all, nil) != 0 {
		t.Fatal("reminder typed")
	}
}

// An ended request is never typed again: Deliver ignores it after Forget, Prune and a restart.
func TestLease_EndedRequestNeverRetyped(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.do(h.m.Release("A"))
	h.m.Forget("A")
	h.m.Prune()
	if effs := h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7})); len(effs) != 0 {
		t.Fatalf("redelivered after Forget/Prune: %+v", effs)
	}
	h.restart(true)
	h.do(h.m.Screen(W, false, false))
	if effs := h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7})); len(effs) != 0 {
		t.Fatalf("redelivered after a restart: %+v", effs)
	}
	if n := pastesOf(h.all, "A"); n != 1 {
		t.Fatalf("A pasted %d times", n)
	}
	// The set is bounded: older than EndedKeep, an id may be delivered again.
	h.adv(EndedKeep + time.Hour)
	h.m.Prune()
	if effs := h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7})); len(effs) == 0 {
		t.Fatal("ended-id set is not bounded by EndedKeep")
	}
}
