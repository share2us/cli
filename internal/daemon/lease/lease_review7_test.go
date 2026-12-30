// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// Fixes from the seventh PR #221 review.

// 1. Stale clears a timed-out paste lock and pumps the window, so the next pending lease is pasted at once.
func TestLease_StalePumpsAfterPasteTimeout(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7}))
	h.adv(PasteTimeout + time.Second)
	effs := h.do(h.m.Stale())
	if pastesOf(effs, "B") != 1 {
		t.Fatalf("B not pasted after Stale cleared the timed-out lock: %+v", effs)
	}
}

// 2. An empty prompt id never starts a turn and never binds an owned lease.
func TestLease_EmptyPromptIDIgnored(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.PasteResult("A", true))
	h.do(h.m.UserPromptSubmit(W, "", "task request_id A", false))
	h.wantState("A", Typed)
	h.do(h.m.UserPromptSubmit(W, "P1", "task request_id A", false))
	h.wantState("A", Owned)
	if l, _ := h.m.Get("A"); l.OwnedPromptID != "P1" {
		t.Fatalf("owned id = %q", l.OwnedPromptID)
	}
	// Candidate path: an empty id before PasteResult binds nothing either.
	h2 := newHarness(t)
	h2.pendingInFlight("B")
	h2.do(h2.m.UserPromptSubmit(W, "", "task request_id B", false))
	h2.do(h2.m.PasteResult("B", true))
	h2.wantState("B", Typed)
}

// 3. Cancel, Deadline and Interrupt on an owned lease whose own Stop arrived settle it as row 13 only once the
// window is quiet; before that, the event's normal path runs and the lease ends at the next quiet.
func TestLease_OwnStopSettlesOnlyWhenQuiet(t *testing.T) {
	t.Run("cancel before quiet", func(t *testing.T) {
		h := newHarness(t)
		h.owned("A")
		h.do(h.m.Stop(W, "P1", "last"))
		effs := h.do(h.m.Cancel("A"))
		wantOneFinal(t, effs, "A", StatusCancelled, false)
		if escs(effs) != 0 {
			t.Fatal("Esc pressed after the own turn ended")
		}
		h.wantState("A", Lingering)
		h.wantGuard(W, true)
		h.adv(5 * time.Second)
		h.do(h.m.Quiet(W))
		h.wantState("A", Ended)
		h.wantGuard(W, false)
	})
	t.Run("deadline before quiet", func(t *testing.T) {
		h := newHarness(t)
		h.owned("A")
		h.do(h.m.Stop(W, "P1", "last"))
		wantOneFinal(t, h.do(h.m.Deadline("A")), "A", StatusFailed, false)
		h.wantState("A", Lingering)
		h.adv(5 * time.Second)
		h.do(h.m.Quiet(W))
		h.wantState("A", Ended)
	})
	t.Run("interrupt before quiet", func(t *testing.T) {
		h := newHarness(t)
		h.owned("A")
		h.do(h.m.Stop(W, "P1", "last"))
		h.do(h.m.PreToolUse(W, "P2")) // a merged/queued prompt started within 5 s
		effs := h.do(h.m.Interrupt(W, "P2"))
		h.wantState("A", Interrupted)
		wantNoFinal(t, effs, "A")
	})
	for name, ev := range map[string]func(h *harness) []Effect{
		"cancel":    func(h *harness) []Effect { return h.m.Cancel("A") },
		"deadline":  func(h *harness) []Effect { return h.m.Deadline("A") },
		"interrupt": func(h *harness) []Effect { return h.m.Interrupt(W, "Px") },
	} {
		t.Run(name+" after quiet", func(t *testing.T) {
			h := newHarness(t)
			h.owned("A")
			h.do(h.m.Stop(W, "P1", "last"))
			h.adv(5 * time.Second)
			s := wantOneFinal(t, h.do(ev(h)), "A", StatusDone, false)
			if !s.NoReport || s.Text != "last" {
				t.Fatalf("status = %+v", s)
			}
		})
	}
}

// 4. A typed but unsent reminder in the input box does not keep a reminded lease from failing.
func TestLease_UnsentReminderDoesNotHoldReminded(t *testing.T) {
	h := newHarness(t)
	h.reminded("A")
	h.adv(46 * time.Second)
	effs := h.do(h.m.Idle(W, ReminderText("A"), false))
	wantOneFinal(t, effs, "A", StatusFailed, false)
}
