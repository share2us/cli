// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"strings"
	"testing"
	"time"
)

// The 19 tests from the design's "Failing tests slice 2 starts from" list, at the state-machine level. Screen
// reads and hook plumbing are the caller's (slice 2b); where a test needs them, the machine-level part is tested
// here and the comment says so.

// 1. Two leases share the running turn; one Stop. The reported one ends, the other stays open.
func TestLease_AbsorbedIntoRunningTurn_OneStopTwoLeases(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.typedBusy("B")
	h.do(h.m.Report("A", "done A"))
	effs := h.do(h.m.Stop(W, "P0", "owner text"))
	h.adv(5 * time.Second)
	effs = append(effs, h.do(h.m.Quiet(W))...)
	h.wantState("A", Ended)
	s := wantOneFinal(t, effs, "A", StatusDone, false)
	if s.Text != "done A" {
		t.Fatalf("A text = %q", s.Text)
	}
	h.wantState("B", Typed)
	wantNoFinal(t, effs, "B")
	h.wantGuard(W, true)
}

// 2. A busy-typed lease whose text runs later as its own turn (a prompt id no UserPromptSubmit announced) is never
// owned and ends only on its report, then a turn end, then quiet.
func TestLease_QueuedLaterTurn_UnannouncedPromptID(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.do(h.m.Stop(W, "P0", ""))
	h.do(h.m.PreToolUse(W, "P2")) // the queued prompt runs as P2, never announced
	h.wantState("A", Typed)
	h.do(h.m.Stop(W, "P2", "")) // unreported: a turn end never ends it
	h.adv(10 * time.Second)
	h.do(h.m.Quiet(W))
	h.wantState("A", Typed)

	h.do(h.m.PreToolUse(W, "P3"))
	h.do(h.m.Report("A", "r"))
	h.do(h.m.Stop(W, "P3", ""))
	h.adv(2 * time.Second)
	if effs := h.do(h.m.Quiet(W)); len(finalsFor(effs, "A")) != 0 {
		t.Fatalf("quiet before 5 s ended the lease: %+v", effs)
	}
	h.wantState("A", Reported)
	h.adv(3 * time.Second)
	effs := h.do(h.m.Quiet(W))
	wantOneFinal(t, effs, "A", StatusDone, false)
	h.wantGuard(W, false)
}

// 3. Esc with two leases open: the reported one ends done + note, the unreported one becomes interrupted.
func TestLease_EscWithLeasesOpen(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.typedBusy("B")
	h.do(h.m.Report("A", "a"))
	effs := h.do(h.m.Interrupt(W, "P0"))
	h.wantState("A", Ended)
	wantOneFinal(t, effs, "A", StatusDone, true)
	h.wantState("B", Interrupted)
	st := statusesFor(effs, "B")
	if len(st) != 1 || st[0].Status != StatusWaiting || st[0].Reason != "interrupted" {
		t.Fatalf("B statuses = %+v, want one waiting(interrupted)", st)
	}
	h.wantGuard(W, true)
}

// 4. Owner turns stay guarded until the last lease in the window ends.
func TestGuard_OnWhileAnyLeaseOpen(t *testing.T) {
	h := newHarness(t)
	effs := []Effect{}
	h.typedBusy("A")
	h.typedBusy("B")
	if count(h.all, func(g GuardChanged) bool { return g.On }) != 1 {
		t.Fatalf("want one guard-on, got %+v", h.all)
	}
	effs = append(effs, h.do(h.m.Release("A"))...)
	h.wantGuard(W, true)
	h.ownerTurn("P7")
	h.do(h.m.Stop(W, "P7", ""))
	h.adv(time.Minute)
	h.do(h.m.Quiet(W))
	h.wantGuard(W, true)
	effs = append(effs, h.do(h.m.Release("B"))...)
	h.wantGuard(W, false)
	if n := count(effs, func(g GuardChanged) bool { return !g.On && g.Window == W }); n != 1 {
		t.Fatalf("guard-off effects = %d, want 1 (only at the last lease)", n)
	}
}

// 5. Stop with any id leaves typed and interrupted leases open.
func TestLease_UnreportedNeverEndsOnTurnEnd(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("T")
	h.interrupted("I")
	for _, id := range []string{"P0", "P1", "Pzz", ""} {
		h.do(h.m.Stop(W, id, "last"))
		h.adv(time.Minute)
		h.do(h.m.Quiet(W))
	}
	// The owner turn that typed T restarts I's text as typed (row 8); either way neither may end.
	for _, r := range []string{"T", "I"} {
		if st := h.state(r); st != Typed && st != Interrupted {
			t.Fatalf("%s state = %s, want still open and unreported", r, st)
		}
	}
	wantNoFinal(t, h.all, "T")
	wantNoFinal(t, h.all, "I")
	h.wantGuard(W, true)
}

// 6. A new turn starting within the quiet window keeps a reported lease open.
func TestLease_ReportedHoldsWhileQueuedTurnStarts(t *testing.T) {
	h := newHarness(t)
	h.reported("A")
	h.do(h.m.Stop(W, "P0", ""))
	h.adv(2 * time.Second)
	h.do(h.m.UserPromptSubmit(W, "P2", "owner prompt", false))
	h.adv(10 * time.Second)
	h.do(h.m.Quiet(W))
	h.wantState("A", Reported)
	h.do(h.m.Stop(W, "P2", ""))
	h.adv(5 * time.Second)
	effs := h.do(h.m.Quiet(W))
	wantOneFinal(t, effs, "A", StatusDone, false)
}

// 7. owned + report + its own Stop: the report, no note, at once.
func TestLease_OwnStop_DoneWithoutNote(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Report("A", "the answer"))
	effs := h.do(h.m.Stop(W, "P1", "last words"))
	h.wantState("A", Ended)
	s := wantOneFinal(t, effs, "A", StatusDone, false)
	if s.Text != "the answer" || s.NoReport {
		t.Fatalf("status = %+v", s)
	}
	h.wantGuard(W, false)
}

// 8. Interrupt, Release, deadline and process gone on a reported lease each send done + note.
func TestLease_EndedEarly_DoneWithNote(t *testing.T) {
	cases := map[string]func(h *harness) []Effect{
		"interrupt":    func(h *harness) []Effect { return h.m.Interrupt(W, "P0") },
		"release":      func(h *harness) []Effect { return h.m.Release("A") },
		"deadline":     func(h *harness) []Effect { return h.m.Deadline("A") },
		"process gone": func(h *harness) []Effect { return h.m.ProcessGone(W, 42, 7) },
	}
	for name, ev := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.reported("A")
			effs := h.do(ev(h))
			if name == "deadline" {
				// The deadline sends done + note at once but keeps the lease (and guard) until its turn ends.
				h.wantState("A", Lingering)
			} else {
				h.wantState("A", Ended)
			}
			s := wantOneFinal(t, effs, "A", StatusDone, true)
			if s.Text != "result of A" {
				t.Fatalf("text = %q", s.Text)
			}
		})
	}
}

// 9. Cancel of a pending, typed or interrupted lease never presses a key.
func TestLease_CancelUnbound_NoEsc(t *testing.T) {
	for _, from := range []string{"pending", "typed", "interrupted", "reminded"} {
		t.Run(from, func(t *testing.T) {
			h := newHarness(t)
			switch from {
			case "pending":
				h.pending("A")
			case "typed":
				h.typedBusy("A")
			case "interrupted":
				h.interrupted("A")
			case "reminded":
				h.reminded("A")
			}
			effs := h.do(h.m.Cancel("A"))
			if escs(effs) != 0 {
				t.Fatalf("Esc pressed for %s: %+v", from, effs)
			}
			wantOneFinal(t, effs, "A", StatusCancelled, false)
			if from == "pending" {
				h.wantState("A", Ended)
				if pastesOf(h.all, "A") != 0 {
					t.Fatal("a cancelled pending lease was pasted")
				}
				h.do(h.m.Screen(W, false, false))
				if pastesOf(h.all, "A") != 0 {
					t.Fatal("a cancelled pending lease was pasted after the dialog cleared")
				}
			} else {
				h.wantState("A", Lingering)
				h.wantGuard(W, true)
			}
		})
	}
}

// 10. Cancel of an owned lease that is the window's only open lease: one Esc, then lingering until Interrupt with
// its id.
func TestLease_CancelOwnedSoleLease_EscOnce(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	effs := h.do(h.m.Cancel("A"))
	if escs(effs) != 1 {
		t.Fatalf("Esc count = %d, want 1", escs(effs))
	}
	wantOneFinal(t, effs, "A", StatusCancelled, false)
	h.wantState("A", Lingering)
	if escs(h.do(h.m.Cancel("A"))) != 0 {
		t.Fatal("second cancel pressed Esc again")
	}
	h.do(h.m.Interrupt(W, "Pother"))
	h.wantState("A", Lingering)
	h.wantGuard(W, true)
	effs = h.do(h.m.Interrupt(W, "P1"))
	h.wantState("A", Ended)
	wantNoFinal(t, effs, "A")
	h.wantGuard(W, false)
	if escs(h.all) != 1 {
		t.Fatalf("total Esc = %d", escs(h.all))
	}
}

// 11. An unconfirmed paste and a restart never type the text again.
func TestLease_UnconfirmedPaste_NeverRetyped(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	effs := h.do(h.m.PasteResult("A", false))
	h.wantState("A", Typed)
	if l, _ := h.m.Get("A"); !l.Unverified {
		t.Fatal("unconfirmed paste not flagged unverified")
	}
	st := statusesFor(effs, "A")
	if len(st) != 1 || st[0].Status != StatusWaiting || st[0].Reason != "delivery not confirmed" {
		t.Fatalf("statuses = %+v", st)
	}
	h.do(h.m.ForceSend("A"))
	h.pending("B") // waits for a dialog
	h.restart(true)
	h.wantState("B", Typed) // row 27: a restored pending lease is typed + unverified
	if l, _ := h.m.Get("B"); !l.Unverified {
		t.Fatal("restored pending lease not unverified")
	}
	h.do(h.m.Screen(W, false, false))
	h.do(h.m.ForceSend("A"))
	h.do(h.m.ForceSend("B"))
	h.idleAfter()
	if n := pastesOf(h.all, "A"); n != 1 {
		t.Fatalf("A pasted %d times", n)
	}
	if n := pastesOf(h.all, "B"); n != 0 {
		t.Fatalf("B pasted %d times", n)
	}
}

// 12. The held report and the guard survive a daemon restart.
func TestLease_RestartRestoresReportAndGuard(t *testing.T) {
	h := newHarness(t)
	h.reported("A")
	effs := h.restart(true)
	if count(effs, func(g GuardChanged) bool { return g.On && g.Window == W }) != 1 {
		t.Fatalf("restore did not put the guard back on: %+v", effs)
	}
	h.wantGuard(W, true)
	h.wantState("A", Reported)
	effs = h.do(h.m.Interrupt(W, "Px"))
	s := wantOneFinal(t, effs, "A", StatusDone, true)
	if s.Text != "result of A" {
		t.Fatalf("restored report text = %q", s.Text)
	}
}

// 13. An owner draft in the input does not block idle; the lease's request id in the input does, and a folded
// paste blocks every lease. (Reading the input box is the caller's; the machine gets its text.)
func TestLease_IdleIgnoresOwnerDraft_HoldsOnRequestID(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("req-A")
	h.typedBusy("req-B")
	h.do(h.m.Stop(W, "P0", ""))
	h.adv(46 * time.Second)
	h.do(h.m.Screen(W, false, false))
	if effs := h.do(h.m.Idle(W, "", true)); count[TypeText](effs, nil) != 0 {
		t.Fatalf("folded paste did not block idle: %+v", effs)
	}
	effs := h.do(h.m.Idle(W, "half-typed owner draft ... req-B ...", false))
	if count(effs, func(x TypeText) bool { return x.Request == "req-A" }) != 1 {
		t.Fatalf("owner draft blocked idle for req-A: %+v", effs)
	}
	if count(effs, func(x TypeText) bool { return x.Request == "req-B" }) != 0 {
		t.Fatalf("req-B was reminded while its id shows in the input: %+v", effs)
	}
	h.wantState("req-A", Reminded)
	h.wantState("req-B", Typed)
}

// 14. Deadline: one failed status, guard kept. Owner decision 2026-12-30 overrides "later report not sent": the
// later report goes out once as a late follow-up, never as a second final status.
func TestLease_DeadlineFailsOnceThenLingers(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	effs := h.do(h.m.Deadline("A"))
	s := wantOneFinal(t, effs, "A", StatusFailed, false)
	if !strings.Contains(s.Reason, "read-only") {
		t.Fatalf("reason = %q", s.Reason)
	}
	h.wantState("A", Lingering)
	h.wantGuard(W, true)
	h.do(h.m.Deadline("A"))
	effs = h.do(h.m.Report("A", "late"))
	if len(statusesFor(effs, "A")) != 0 {
		t.Fatalf("report sent before the lease ended: %+v", effs)
	}
	h.do(h.m.Stop(W, "P0", ""))
	h.idleAfter()
	h.wantState("A", Ended)
	if fs := finalsFor(h.all, "A"); len(fs) != 1 {
		t.Fatalf("finals = %+v", fs)
	}
	if ls := latesFor(h.all, "A"); len(ls) != 1 || ls[0].Text != "late" {
		t.Fatalf("late follow-ups = %+v", ls)
	}
	h.wantGuard(W, false)
}

// 15. SessionEnd with a live process changes nothing; it only asks for a liveness check.
func TestLease_SessionEndOnlyChecksLiveness(t *testing.T) {
	h := newHarness(t)
	h.reported("A")
	h.typedBusy("B")
	effs := h.do(h.m.SessionEnd(W))
	if len(effs) != 1 {
		t.Fatalf("effects = %+v, want one CheckLiveness", effs)
	}
	if c, ok := effs[0].(CheckLiveness); !ok || c.PID != 42 || c.ProcStart != 7 {
		t.Fatalf("effect = %+v", effs[0])
	}
	h.wantState("A", Reported)
	h.wantState("B", Typed)
	h.wantGuard(W, true)
}

// 16. Force send types a pending lease and leaves the others open; it is not offered for other states.
func TestLease_ForceSendDoesNotCloseOtherLeases(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.do(h.m.Screen(W, true, true)) // a dialog shows
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true, Dialog: true}))
	h.wantState("B", Pending)
	if pastesOf(h.all, "B") != 0 {
		t.Fatal("pasted under a dialog")
	}
	effs := h.do(h.m.ForceSend("B"))
	if pastesOf(effs, "B") != 1 {
		t.Fatalf("force send did not paste: %+v", effs)
	}
	h.wantState("A", Typed)
	wantNoFinal(t, effs, "A")
	if effs := h.do(h.m.ForceSend("A")); len(effs) != 0 {
		t.Fatalf("force send offered for a typed lease: %+v", effs)
	}
}

// 17. Codex: Esc runs no hook. A Codex lease is never moved by Interrupt and ends only on idle, process gone or a
// release (binding Codex turn ids for its own Stop is slice 3).
func TestCodexLease_EscWithoutHook_StaysOpen(t *testing.T) {
	h := newHarness(t)
	h.do(h.m.UserPromptSubmit(W, "T0", "owner prompt", false))
	h.do(h.m.Deliver(Delivery{Request: "C", Window: W, Agent: Codex, PID: 9, ProcStart: 1, Busy: true}))
	h.do(h.m.PasteResult("C", true))
	h.do(h.m.Interrupt(W, "T0")) // never fires for Codex; if it did it must not count
	h.wantState("C", Typed)
	h.do(h.m.Stop(W, "T9", ""))
	h.adv(time.Minute)
	h.do(h.m.Quiet(W))
	h.wantState("C", Typed)
	h.wantGuard(W, true)
	effs := h.do(h.m.ProcessGone(W, 9, 1))
	wantOneFinal(t, effs, "C", StatusFailed, false)
	h.wantGuard(W, false)
}

// 18. Row 17 (owner 2026-12-30): one reminder typed; failed only after the reminded turn also ends with no report.
func TestUnreportedAbsorbedLease_GetsOneReminderThenFails(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.do(h.m.Stop(W, "P0", "owner's own answer"))
	effs := h.idleAfter()
	tt := []TypeText{}
	for _, e := range effs {
		if x, ok := e.(TypeText); ok {
			tt = append(tt, x)
		}
	}
	if len(tt) != 1 || tt[0].Text != ReminderText("A") || !strings.Contains(tt[0].Text, "request_id A") {
		t.Fatalf("reminder = %+v", tt)
	}
	wantNoFinal(t, effs, "A")
	h.wantState("A", Reminded)
	// Idle right after the reminder does not fail it: the reminded turn has not had its chance.
	if effs := h.do(h.m.Idle(W, "", false)); len(finalsFor(effs, "A")) != 0 {
		t.Fatalf("failed before the reminded turn: %+v", effs)
	}
	h.do(h.m.UserPromptSubmit(W, "P2", "owner prompt", false))
	h.do(h.m.Stop(W, "P2", "I forgot"))
	effs = h.idleAfter()
	s := wantOneFinal(t, effs, "A", StatusFailed, false)
	if s.Reason != "the agent did not report a result; ask the owner" || strings.Contains(s.Text, "owner's own answer") || strings.Contains(s.Text, "I forgot") {
		t.Fatalf("failed status = %+v (owner turn text must never be forwarded)", s)
	}
	if n := count[TypeText](h.all, nil); n != 1 {
		t.Fatalf("reminders typed = %d", n)
	}
}

// 19. Rows 10 and 11: a report after cancel or after the deadline goes out once as a late follow-up.
func TestReportAfterCancel_SentAsLateFollowUp(t *testing.T) {
	for _, final := range []Final{FinalCancelled, FinalDeadline} {
		t.Run(string(final), func(t *testing.T) {
			h := newHarness(t)
			h.lingering("A", final)
			h.do(h.m.Report("A", "late answer"))
			h.wantGuard(W, true)
			h.do(h.m.Stop(W, "P0", ""))
			h.idleAfter()
			h.wantState("A", Ended)
			h.do(h.m.Report("A", "again"))
			ls := latesFor(h.all, "A")
			if len(ls) != 1 || ls[0].Text != "late answer" {
				t.Fatalf("late follow-ups = %+v", ls)
			}
			want := "arrived after the task was cancelled"
			if final == FinalDeadline {
				want = "arrived after the deadline"
			}
			if ls[0].Reason != want {
				t.Fatalf("reason = %q, want %q", ls[0].Reason, want)
			}
			if fs := finalsFor(h.all, "A"); len(fs) != 1 {
				t.Fatalf("finals = %+v", fs)
			}
		})
	}
}
