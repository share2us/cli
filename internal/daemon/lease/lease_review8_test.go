// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// Fixes from the eighth PR #221 review.

// 1. Cancel of a reported lease whose report turn already ended, in a quiet window, ends it at once: cancelled,
// then the report as the late follow-up.
func TestLease_CancelReportedTurnDoneQuiet_EndsAtOnce(t *testing.T) {
	h := newHarness(t)
	h.reported("A")
	h.do(h.m.Stop(W, "P0", ""))
	h.adv(5 * time.Second)
	effs := h.do(h.m.Cancel("A"))
	h.wantState("A", Ended)
	wantOneFinal(t, effs, "A", StatusCancelled, false)
	if ls := latesFor(effs, "A"); len(ls) != 1 || ls[0].Text != "result of A" {
		t.Fatalf("late follow-ups = %+v", ls)
	}
	h.wantGuard(W, false)
}

// 2. Eligibility is spent on the first new turn after the paste, matching or not; a reminder turn never makes a
// lease owned.
func TestLease_EligibleSpentOnFirstNewTurn(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.PasteResult("A", true))
	h.do(h.m.UserPromptSubmit(W, "Pn", "<task-notification>job done</task-notification>", false))
	h.do(h.m.UserPromptSubmit(W, "Pa", "request_id A", false))
	h.wantState("A", Typed)
}

func TestLease_ReminderTurnNeverOwns(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A") // idle window: eligible
	h.do(h.m.PasteResult("A", true))
	h.do(h.m.PreToolUse(W, "P0")) // its text ran as an unannounced turn: no UserPromptSubmit
	h.do(h.m.Stop(W, "P0", ""))
	h.idleAfter() // reminder typed
	h.wantState("A", Reminded)
	h.do(h.m.Interrupt(W, "Pq")) // an Esc makes it interrupted; the next turn start makes it typed again
	h.do(h.m.UserPromptSubmit(W, "Pr", ReminderText("A"), false))
	h.do(h.m.Stop(W, "Pr", "the reminder turn's words"))
	effs := h.idleAfter()
	s := wantOneFinal(t, effs, "A", StatusFailed, false)
	if s.Reason != ReasonNoReport {
		t.Fatalf("status = %+v", s)
	}
}

// 3. At most one reminder per window per Idle pass.
func TestLease_OneReminderPerIdlePass(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.typedBusy("B")
	h.do(h.m.Stop(W, "P0", ""))
	effs := h.idleAfter()
	if n := count[TypeText](effs, nil); n != 1 {
		t.Fatalf("reminders in one pass = %d, want 1: %+v", n, effs)
	}
	h.wantState("A", Reminded)
	h.wantState("B", Typed)
	effs = h.idleAfter()
	if count(effs, func(x TypeText) bool { return x.Request == "B" }) != 1 {
		t.Fatalf("B not reminded on the next pass: %+v", effs)
	}
}

// 4. A lingering owned lease waits for quiet after its own Stop, like an owned one.
func TestLease_LingeringOwnStopWaitsForQuiet(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Cancel("A")) // Esc pressed, lingering
	h.do(h.m.Stop(W, "P1", ""))
	h.wantState("A", Lingering)
	h.wantGuard(W, true)
	h.adv(5 * time.Second)
	h.do(h.m.Quiet(W))
	h.wantState("A", Ended)
	h.wantGuard(W, false)
}
