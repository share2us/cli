// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// Fixes from the third PR #221 review.

// ProcessGone ends every lease of the dead process before any paste, never pastes into the dead pane, and then
// pumps once so a newer process's pending lease is not left stuck behind the released lock.
func TestLease_ProcessGone_NoPasteToDeadPane_PumpsSurvivor(t *testing.T) {
	h := newHarness(t)
	h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7})) // paste in flight
	h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7}))
	h.do(h.m.Deliver(Delivery{Request: "C", Window: W, Agent: Claude, PID: 50, ProcStart: 9}))
	effs := h.do(h.m.ProcessGone(W, 42, 7))
	if pastesOf(effs, "B") != 0 {
		t.Fatalf("pasted into the dead pane: %+v", effs)
	}
	// Review round 6: with survivors the window's screen is unknown until a fresh read, then C goes.
	if pastesOf(effs, "C") != 0 {
		t.Fatalf("pasted before a fresh screen read: %+v", effs)
	}
	if effs := h.do(h.m.Screen(W, false, false)); pastesOf(effs, "C") != 1 || pastesOf(effs, "B") != 0 {
		t.Fatalf("survivor's pending lease left stuck: %+v", effs)
	}
	h.wantState("A", Ended)
	h.wantState("B", Ended)
	h.wantState("C", Pending)
}

// Idle never types a reminder after a paste was started in the same pass.
func TestLease_Idle_NoReminderAfterPasteStarts(t *testing.T) {
	h := newHarness(t)
	h.lingering("L", FinalCancelled) // ends at idle, which runs a pump
	h.typedBusy("T")                 // unreported: gets a reminder at idle
	h.do(h.m.Deliver(Delivery{Request: "P", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true, Dialog: true}))
	h.do(h.m.Stop(W, "P0", ""))
	// The dialog went away and the screen is quiet, without a screen event: P is pasteable at the next pump.
	h.m.windows[W].dialog = false
	h.m.windows[W].busy = false
	h.adv(46 * time.Second)
	effs := h.do(h.m.Idle(W, "", false))
	pasted := false
	for _, e := range effs {
		switch e.(type) {
		case Paste:
			pasted = true
		case TypeText:
			if pasted {
				t.Fatalf("reminder typed while a paste is in flight: %+v", effs)
			}
		}
	}
}

// A reported lease whose own turn already finished gets no ended-early note from Interrupt, Release or
// ProcessGone.
func TestLease_ReportedTurnFinished_NoNoteOnEarlyEnd(t *testing.T) {
	evs := map[string]func(h *harness) []Effect{
		"interrupt":    func(h *harness) []Effect { return h.m.Interrupt(W, "Px") },
		"release":      func(h *harness) []Effect { return h.m.Release("A") },
		"process gone": func(h *harness) []Effect { return h.m.ProcessGone(W, 42, 7) },
	}
	for name, ev := range evs {
		t.Run(name+"/turnEnded", func(t *testing.T) {
			h := newHarness(t)
			h.reported("A")
			h.do(h.m.Stop(W, "P0", ""))
			wantOneFinal(t, h.do(ev(h)), "A", StatusDone, false)
		})
		t.Run(name+"/report after own Stop", func(t *testing.T) {
			h := newHarness(t)
			h.owned("A")
			h.do(h.m.Stop(W, "P1", "last"))
			h.do(h.m.Report("A", "r"))
			wantOneFinal(t, h.do(ev(h)), "A", StatusDone, false)
		})
	}
}

// A report for a pending lease that was never pasted is ignored; the lease stays pending and is still typed.
func TestLease_ReportOnUnpastedPending_Ignored(t *testing.T) {
	h := newHarness(t)
	h.pending("A")
	h.do(h.m.Report("A", "r"))
	h.wantState("A", Pending)
	if pastesOf(h.do(h.m.Screen(W, false, false)), "A") != 1 {
		t.Fatal("pending lease not typed after an ignored report")
	}
}

// Idle does nothing while the caller's screen read says busy.
func TestLease_IdleIgnoredWhileScreenBusy(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.do(h.m.Stop(W, "P0", ""))
	h.do(h.m.Screen(W, true, false))
	h.adv(46 * time.Second)
	if effs := h.do(h.m.Idle(W, "", false)); len(effs) != 0 {
		t.Fatalf("idle acted on a busy screen: %+v", effs)
	}
	h.wantState("A", Typed)
	h.do(h.m.Screen(W, false, false))
	if effs := h.do(h.m.Idle(W, "", false)); count[TypeText](effs, nil) != 1 {
		t.Fatalf("idle on a quiet screen did not remind: %+v", effs)
	}
}
