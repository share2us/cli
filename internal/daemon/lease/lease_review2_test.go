// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// Fixes from the second PR #221 review.

// Deadline on a reported lease sends done + note at once but keeps the guard until its turn ends.
func TestLease_DeadlineOnReported_DoneNowGuardUntilTurnEnds(t *testing.T) {
	ends := map[string]func(h *harness) []Effect{
		"stop+quiet": func(h *harness) []Effect {
			effs := h.do(h.m.Stop(W, "P0", ""))
			h.adv(5 * time.Second)
			return append(effs, h.do(h.m.Quiet(W))...)
		},
		"interrupt": func(h *harness) []Effect { return h.do(h.m.Interrupt(W, "P0")) },
		"idle": func(h *harness) []Effect {
			h.do(h.m.Stop(W, "P0", ""))
			return h.idleAfter()
		},
		"process gone": func(h *harness) []Effect { return h.do(h.m.ProcessGone(W, 42, 7)) },
		"release":      func(h *harness) []Effect { return h.do(h.m.Release("A")) },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.reported("A")
			effs := h.do(h.m.Deadline("A"))
			s := wantOneFinal(t, effs, "A", StatusDone, true)
			if s.Text != "result of A" {
				t.Fatalf("text = %q", s.Text)
			}
			if !h.m.GuardOn(W) || h.state("A") == Ended {
				t.Fatalf("deadline dropped the guard while the reported turn may run (state %s)", h.state("A"))
			}
			effs = end(h)
			h.wantState("A", Ended)
			h.wantGuard(W, false)
			if len(statusesFor(effs, "A")) != 0 {
				t.Fatalf("sent again at the end: %+v", effs)
			}
		})
	}
}

// With a dialog showing, a forced lease behind an older non-forced pending lease is still pasted.
func TestLease_ForceSendBehindOlderPending(t *testing.T) {
	h := newHarness(t)
	h.pending("A")
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Dialog: true}))
	effs := h.do(h.m.ForceSend("B"))
	if pastesOf(effs, "B") != 1 || pastesOf(effs, "A") != 0 {
		t.Fatalf("force send behind an older pending lease: %+v", effs)
	}
}

// A late report after a restart still reaches the sender: ended leases still eligible for the late follow-up are
// persisted, restored as ended, and pruned after LateKeep.
func TestLease_LateFollowUpSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.do(h.m.Release("A"))
	h.wantState("A", Ended)
	effs := h.restart(true)
	h.wantState("A", Ended)
	h.wantGuard(W, false)
	if count[GuardChanged](effs, nil) != 0 {
		t.Fatalf("restored ended lease touched the guard: %+v", effs)
	}
	effs = h.do(h.m.Report("A", "late"))
	ls := latesFor(effs, "A")
	if len(ls) != 1 || ls[0].Reason != ReasonLateReleased {
		t.Fatalf("late follow-up after restart = %+v", ls)
	}
	// Once sent, it is no longer persisted.
	h.restart(true)
	if _, ok := h.m.Get("A"); ok {
		t.Fatal("ended lease with its late follow-up sent was persisted")
	}
}

func TestLease_LateEligibleEndedPrunedAfterLateKeep(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.do(h.m.Cancel("A"))
	h.do(h.m.Release("A"))
	h.adv(LateKeep + time.Hour)
	h.restart(true)
	if _, ok := h.m.Get("A"); ok {
		t.Fatal("ended lease older than LateKeep was persisted")
	}
	// A done final is never kept for a late follow-up.
	h2 := newHarness(t)
	h2.reported("B")
	h2.do(h2.m.Interrupt(W, "P0"))
	h2.restart(true)
	if _, ok := h2.m.Get("B"); ok {
		t.Fatal("ended lease with a done final was persisted")
	}
}

// An older turn's late Stop must not end the current turn: it does not set quiet for reported leases.
func TestLease_OlderTurnLateStopDoesNotEndCurrentTurn(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A") // turn P0 runs
	h.do(h.m.UserPromptSubmit(W, "P2", "owner prompt", false))
	h.do(h.m.Report("A", "r"))
	h.do(h.m.Stop(W, "P0", "")) // P0's Stop arrives late, P2 is running
	h.adv(10 * time.Second)
	if effs := h.do(h.m.Quiet(W)); len(finalsFor(effs, "A")) != 0 {
		t.Fatalf("an older turn's Stop ended the current turn: %+v", effs)
	}
	h.wantState("A", Reported)
	h.do(h.m.Stop(W, "P2", ""))
	h.adv(5 * time.Second)
	wantOneFinal(t, h.do(h.m.Quiet(W)), "A", StatusDone, false)
}

// An older turn's late Stop still ends a lease that owns that id.
func TestLease_OlderTurnLateStopEndsItsOwnLease(t *testing.T) {
	h := newHarness(t)
	h.owned("A") // owns P1
	h.do(h.m.Report("A", "r"))
	h.do(h.m.UserPromptSubmit(W, "P2", "owner prompt", false))
	effs := h.do(h.m.Stop(W, "P1", ""))
	wantOneFinal(t, effs, "A", StatusDone, false)
}

// A Stop with an id never seen (a merged or unannounced turn) is still the current turn's end.
func TestLease_UnseenIDStopEndsCurrentTurn(t *testing.T) {
	h := newHarness(t)
	h.owned("A") // P1 running
	h.do(h.m.Report("A", "r"))
	h.do(h.m.Stop(W, "Pmerged", ""))
	h.adv(5 * time.Second)
	wantOneFinal(t, h.do(h.m.Quiet(W)), "A", StatusDone, false)
}

// Liveness is per lease: SessionEnd checks each distinct process; ProcessGone ends only that process's leases.
func TestLease_LivenessPerLease(t *testing.T) {
	h := newHarness(t)
	h.ownerTurn("P0")
	h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true}))
	h.do(h.m.PasteResult("A", true))
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true}))
	h.do(h.m.PasteResult("B", true))
	h.do(h.m.Deliver(Delivery{Request: "C", Window: W, Agent: Claude, PID: 50, ProcStart: 9, Busy: true}))
	h.do(h.m.PasteResult("C", true))
	effs := h.do(h.m.SessionEnd(W))
	if n := count[CheckLiveness](effs, nil); n != 2 {
		t.Fatalf("liveness checks = %d, want 2 (one per distinct process): %+v", n, effs)
	}
	effs = h.do(h.m.ProcessGone(W, 42, 8)) // same pid, different start: a reused pid, not ours
	if len(effs) != 0 {
		t.Fatalf("ProcessGone for another process ended leases: %+v", effs)
	}
	effs = h.do(h.m.ProcessGone(W, 42, 7))
	h.wantState("A", Ended)
	h.wantState("B", Ended)
	h.wantState("C", Typed)
	h.wantGuard(W, true)
	effs = h.do(h.m.ProcessGone(W, 50, 9))
	h.wantState("C", Ended)
	h.wantGuard(W, false)
}

// Restore ends only leases whose own process is dead.
func TestLease_RestoreEndsOnlyDeadProcessLeases(t *testing.T) {
	h := newHarness(t)
	h.ownerTurn("P0")
	h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true}))
	h.do(h.m.PasteResult("A", true))
	h.do(h.m.Deliver(Delivery{Request: "C", Window: W, Agent: Claude, PID: 50, ProcStart: 9, Busy: true}))
	h.do(h.m.PasteResult("C", true))
	path := h.dir + "/leases.json"
	if err := Save(path, h.m.Persisted()); err != nil {
		t.Fatal(err)
	}
	ls, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	h.m = NewManager(h.clock)
	h.do(h.m.Restore(ls, func(l Lease) bool { return l.PID != 42 }))
	h.wantState("A", Ended)
	h.wantState("C", Typed)
	h.wantGuard(W, true)
}
