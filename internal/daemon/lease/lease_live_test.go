// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// Cases from the live check on Claude Code 2.1.358 (2026-12-30) that override the design table.

// A <task-notification> turn fires UserPromptSubmit with a new id too: only a prompt carrying the request id
// makes the lease owned, and (review round 8) only the first new turn after the paste can: once a notification
// turn came first, the lease stays typed and takes the report/reminder path.
func TestLease_Live_TaskNotificationUPSDoesNotOwn(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.PasteResult("A", true))
	h.do(h.m.UserPromptSubmit(W, "Pa", "Share2Us request_id A: do the thing", false))
	h.wantState("A", Owned)
	if l, _ := h.m.Get("A"); l.OwnedPromptID != "Pa" {
		t.Fatalf("owned id = %q", l.OwnedPromptID)
	}
	h2 := newHarness(t)
	h2.pendingInFlight("B")
	h2.do(h2.m.PasteResult("B", true))
	h2.do(h2.m.UserPromptSubmit(W, "Pn", "<task-notification>background job done</task-notification>", false))
	h2.wantState("B", Typed)
	h2.do(h2.m.UserPromptSubmit(W, "Pb", "Share2Us request_id B: do the thing", false))
	h2.wantState("B", Typed)
}

// A UserPromptSubmit that fires before PasteResult binds only when the paste is then confirmed.
func TestLease_Live_UPSBeforePasteResult(t *testing.T) {
	for _, ok := range []bool{true, false} {
		h := newHarness(t)
		h.pendingInFlight("A")
		h.do(h.m.UserPromptSubmit(W, "Pa", "request_id A", false))
		h.do(h.m.PasteResult("A", ok))
		want := Owned
		if !ok {
			want = Typed
		}
		h.wantState("A", want)
	}
}

// A prompt merged into the owned turn: the turn ends under a different, never-announced id. A reported owned
// lease still ends on that Stop + quiet (row 14), with no note.
func TestLease_Live_OwnedMergedTurn_ReportedEndsOnAnyStopQuiet(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Report("A", "answer"))
	h.do(h.m.Stop(W, "Pmerged", ""))
	h.wantState("A", Reported)
	h.adv(5 * time.Second)
	effs := h.do(h.m.Quiet(W))
	wantOneFinal(t, effs, "A", StatusDone, false)
	h.wantGuard(W, false)
}

// The same merge with no report: the owned lease falls through to the row 17 reminder path.
func TestLease_Live_OwnedMergedTurn_UnreportedGetsReminder(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Stop(W, "Pmerged", "owner words"))
	h.adv(5 * time.Second)
	if effs := h.do(h.m.Quiet(W)); len(finalsFor(effs, "A")) != 0 {
		t.Fatalf("ended on another id's Stop: %+v", effs)
	}
	effs := h.idleAfter()
	if count(effs, func(x TypeText) bool { return x.Request == "A" }) != 1 {
		t.Fatalf("no reminder: %+v", effs)
	}
	h.do(h.m.UserPromptSubmit(W, "Pr", "Share2Us: request A has no report yet", false))
	h.do(h.m.Report("A", "late but in time"))
	h.do(h.m.Stop(W, "Pr", ""))
	h.adv(5 * time.Second)
	effs = h.do(h.m.Quiet(W))
	s := wantOneFinal(t, effs, "A", StatusDone, false)
	if s.Text != "late but in time" {
		t.Fatalf("text = %q", s.Text)
	}
}

// Several queued prompts run as ONE later turn carrying only the last prompt's id: one Stop covers all three.
func TestLease_Live_ThreeQueuedLeasesOneStop(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.typedBusy("B")
	h.typedBusy("C")
	h.do(h.m.Stop(W, "P0", "")) // the owner's turn
	h.do(h.m.PreToolUse(W, "Plast"))
	for _, r := range []string{"A", "B", "C"} {
		h.do(h.m.Report(r, "rep "+r))
	}
	effs := h.do(h.m.Stop(W, "Plast", ""))
	h.adv(5 * time.Second)
	effs = append(effs, h.do(h.m.Quiet(W))...)
	for _, r := range []string{"A", "B", "C"} {
		h.wantState(r, Ended)
		wantOneFinal(t, effs, r, StatusDone, false)
	}
	h.wantGuard(W, false)
}

// After an Esc the queued text still runs ~1.5 s later as its own turn (a new id with no UPS); the interrupted
// lease is ended by its report and that turn's Stop like a typed one.
func TestLease_Live_InterruptedTextStillRuns(t *testing.T) {
	h := newHarness(t)
	h.interrupted("A")
	h.adv(1500 * time.Millisecond)
	h.do(h.m.PreToolUse(W, "Pq"))
	h.do(h.m.Report("A", "ran anyway"))
	h.do(h.m.Stop(W, "Pq", ""))
	h.adv(5 * time.Second)
	effs := h.do(h.m.Quiet(W))
	wantOneFinal(t, effs, "A", StatusDone, false)
}

// The reminder is emitted once per lease even with several unreported leases (it may merge into a queue).
func TestLease_Live_ReminderOncePerLease(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.typedBusy("B")
	h.do(h.m.Stop(W, "P0", ""))
	h.idleAfter()
	h.idleAfter()
	h.idleAfter()
	for _, r := range []string{"A", "B"} {
		if n := count(h.all, func(x TypeText) bool { return x.Request == r }); n != 1 {
			t.Fatalf("%s reminded %d times", r, n)
		}
	}
}
