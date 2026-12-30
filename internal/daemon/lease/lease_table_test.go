// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"fmt"
	"testing"
	"time"
)

// TestLease_StateTable walks every row (1 to 41) of the slice 2 state table. Each case brings lease "R" in window W
// to the row's From state, applies the row's event, and checks the next state, what the sender is told and the
// window guard ("window rule": off only if R was the window's last open lease; every case here has R alone unless
// the row needs another lease).
func TestLease_StateTable(t *testing.T) {
	type row struct {
		row    int
		name   string
		setup  func(h *harness)
		event  func(h *harness) []Effect
		state  State
		status Status // "" = nothing sent by the event
		reason string // checked when set
		note   bool
		late   bool
		guard  bool
		check  func(t *testing.T, h *harness, effs []Effect)
	}
	none := func(*harness) {}
	setupFor := map[State]func(h *harness){
		Pending:     func(h *harness) { h.pending("R") },
		Typed:       func(h *harness) { h.typedBusy("R") },
		Owned:       func(h *harness) { h.owned("R") },
		Interrupted: func(h *harness) { h.interrupted("R") },
		Reported:    func(h *harness) { h.reported("R") },
		Reminded:    func(h *harness) { h.reminded("R") },
		Lingering:   func(h *harness) { h.lingering("R", FinalCancelled) },
	}
	stopQuiet := func(id string) func(h *harness) []Effect {
		return func(h *harness) []Effect {
			effs := h.do(h.m.Stop(W, id, "last message"))
			h.adv(5 * time.Second)
			return append(effs, h.do(h.m.Quiet(W))...)
		}
	}
	noEsc := func(t *testing.T, _ *harness, effs []Effect) {
		if escs(effs) != 0 {
			t.Fatalf("Esc pressed: %+v", effs)
		}
	}

	rows := []row{
		{row: 1, name: "deliver idle", setup: none,
			event: func(h *harness) []Effect {
				return h.do(h.m.Deliver(Delivery{Request: "R", Window: W, Agent: Claude, PID: 42, ProcStart: 7}))
			},
			state: Pending, status: StatusWaiting, guard: true,
			check: func(t *testing.T, h *harness, effs []Effect) {
				if pastesOf(effs, "R") != 1 {
					t.Fatalf("idle delivery not pasted at once: %+v", effs)
				}
				h.do(h.m.PasteResult("R", true))
				h.wantState("R", Typed)
			}},
		{row: 2, name: "deliver busy, paste lock held", setup: func(h *harness) { h.ownerTurn("P0"); h.pendingInFlight("X") },
			event: func(h *harness) []Effect {
				return h.do(h.m.Deliver(Delivery{Request: "R", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true}))
			},
			state: Pending, status: StatusWaiting, guard: true,
			check: func(t *testing.T, h *harness, effs []Effect) {
				if pastesOf(effs, "R") != 0 {
					t.Fatal("pasted while the paste lock was held")
				}
				if pastesOf(h.do(h.m.PasteResult("X", true)), "R") != 1 {
					t.Fatal("not pasted when the lock freed")
				}
			}},
		{row: 2, name: "deliver busy, dialog", setup: func(h *harness) { h.ownerTurn("P0") },
			event: func(h *harness) []Effect {
				return h.do(h.m.Deliver(Delivery{Request: "R", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true, Dialog: true}))
			},
			state: Pending, status: StatusWaiting, guard: true,
			check: func(t *testing.T, h *harness, effs []Effect) {
				if pastesOf(effs, "R") != 0 {
					t.Fatal("pasted under a dialog")
				}
				if pastesOf(h.do(h.m.Screen(W, true, false)), "R") != 1 {
					t.Fatal("not pasted when the dialog cleared")
				}
			}},
		{row: 3, name: "paste confirmed", setup: func(h *harness) { h.pendingInFlight("R") },
			event: func(h *harness) []Effect { return h.do(h.m.PasteResult("R", true)) },
			state: Typed, guard: true},
		{row: 4, name: "paste not confirmed", setup: func(h *harness) { h.pendingInFlight("R") },
			event: func(h *harness) []Effect { return h.do(h.m.PasteResult("R", false)) },
			state: Typed, status: StatusWaiting, reason: "delivery not confirmed", guard: true},
		{row: 5, name: "first new prompt id after idle paste", setup: func(h *harness) {
			h.pendingInFlight("R")
			h.do(h.m.PasteResult("R", true))
		},
			event: func(h *harness) []Effect { return h.do(h.m.UserPromptSubmit(W, "P1", "task request_id R", false)) },
			state: Owned, guard: true,
			check: func(t *testing.T, h *harness, _ []Effect) {
				if l, _ := h.m.Get("R"); l.OwnedPromptID != "P1" {
					t.Fatalf("owned id = %q", l.OwnedPromptID)
				}
			}},
		{row: 5, name: "busy paste never owned", setup: setupFor[Typed],
			event: func(h *harness) []Effect {
				h.do(h.m.Stop(W, "P0", ""))
				return h.do(h.m.UserPromptSubmit(W, "P5", "owner prompt", false))
			},
			state: Typed, guard: true},
		{row: 6, name: "UPS carrying the running id", setup: setupFor[Typed],
			event: func(h *harness) []Effect { return h.do(h.m.UserPromptSubmit(W, "P0", "owner prompt", true)) },
			state: Typed, guard: true},
		{row: 6, name: "UPS running id on owned", setup: setupFor[Owned],
			event: func(h *harness) []Effect { return h.do(h.m.UserPromptSubmit(W, "P1", "owner prompt", true)) },
			state: Owned, guard: true},
		{row: 7, name: "PreToolUse", setup: setupFor[Owned],
			event: func(h *harness) []Effect { return h.do(h.m.PreToolUse(W, "P1")) },
			state: Owned, guard: true},
		{row: 8, name: "unannounced turn, typed", setup: setupFor[Typed],
			event: func(h *harness) []Effect {
				h.do(h.m.Stop(W, "P0", ""))
				return h.do(h.m.PreToolUse(W, "P8"))
			},
			state: Typed, guard: true},
		{row: 8, name: "unannounced turn, interrupted", setup: setupFor[Interrupted],
			event: func(h *harness) []Effect { return h.do(h.m.PreToolUse(W, "P8")) },
			state: Typed, guard: true},
	}
	// Review round 3: only a lease whose paste was sent can be reported; a never-pasted pending lease ignores it.
	rows = append(rows, row{row: 9, name: "report from pending, paste sent", setup: func(h *harness) { h.pendingInFlight("R") },
		event: func(h *harness) []Effect { return h.do(h.m.Report("R", "rep")) },
		state: Reported, guard: true})
	rows = append(rows, row{row: 9, name: "report from pending, never pasted: ignored", setup: setupFor[Pending],
		event: func(h *harness) []Effect { return h.do(h.m.Report("R", "rep")) },
		state: Pending, guard: true})
	for _, from := range []State{Typed, Owned, Interrupted, Reminded} {
		rows = append(rows, row{row: 9, name: "report from " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.do(h.m.Report("R", "rep")) },
			state: Reported, guard: true})
	}
	for _, final := range []Final{FinalCancelled, FinalDeadline} {
		r, reason := 10, "arrived after the task was cancelled"
		if final == FinalDeadline {
			r, reason = 11, "arrived after the deadline"
		}
		rows = append(rows,
			row{row: r, name: "report while lingering, held", setup: func(h *harness) { h.lingering("R", final) },
				event: func(h *harness) []Effect { return h.do(h.m.Report("R", "rep")) },
				state: Lingering, guard: true},
			row{row: r, name: "report while lingering, then idle", setup: func(h *harness) {
				h.lingering("R", final)
				h.do(h.m.Report("R", "rep"))
				h.do(h.m.Stop(W, "P0", ""))
			},
				event: func(h *harness) []Effect { return h.idleAfter() },
				state: Ended, status: StatusDone, reason: reason, late: true, guard: false},
		)
	}
	rows = append(rows,
		row{row: 12, name: "own Stop, reported", setup: func(h *harness) { h.owned("R"); h.do(h.m.Report("R", "rep")) },
			event: func(h *harness) []Effect { return h.do(h.m.Stop(W, "P1", "x")) },
			state: Ended, status: StatusDone, guard: false},
		row{row: 13, name: "own Stop, no report", setup: setupFor[Owned],
			event: stopQuiet("P1"),
			state: Ended, status: StatusDone, guard: false,
			check: func(t *testing.T, _ *harness, effs []Effect) {
				s := finalsFor(effs, "R")[0]
				if !s.NoReport || s.Text != "last message" {
					t.Fatalf("fallback = %+v", s)
				}
			}},
		row{row: 14, name: "other Stop then quiet", setup: setupFor[Reported],
			event: stopQuiet("P0"),
			state: Ended, status: StatusDone, guard: false},
		row{row: 15, name: "new turn within 5 s", setup: setupFor[Reported],
			event: func(h *harness) []Effect {
				effs := h.do(h.m.Stop(W, "P0", ""))
				h.adv(3 * time.Second)
				effs = append(effs, h.do(h.m.UserPromptSubmit(W, "P9", "owner prompt", false))...)
				h.adv(5 * time.Second)
				return append(effs, h.do(h.m.Quiet(W))...)
			},
			state: Reported, guard: true},
	)
	for _, from := range []State{Typed, Interrupted, Lingering, Reminded} {
		rows = append(rows, row{row: 16, name: "Stop on unreported " + string(from), setup: setupFor[from],
			event: stopQuiet("Pz"), state: from, guard: true})
	}
	rows = append(rows,
		row{row: 17, name: "idle, typed: one reminder", setup: func(h *harness) { h.typedBusy("R"); h.do(h.m.Stop(W, "P0", "")) },
			event: func(h *harness) []Effect { return h.idleAfter() },
			state: Reminded, status: StatusWaiting, guard: true,
			check: func(t *testing.T, _ *harness, effs []Effect) {
				if count(effs, func(x TypeText) bool { return x.Request == "R" && x.Window == W }) != 1 {
					t.Fatalf("reminder not typed: %+v", effs)
				}
			}},
		row{row: 17, name: "idle again after the reminded turn: failed", setup: setupFor[Reminded],
			event: func(h *harness) []Effect {
				h.do(h.m.UserPromptSubmit(W, "P2", "owner prompt", false))
				h.do(h.m.Stop(W, "P2", "owner text"))
				return h.idleAfter()
			},
			state: Ended, status: StatusFailed, reason: "the agent did not report a result; ask the owner", guard: false},
		// Row 18 changed by the 2026-12-30 live check: after an Esc the queued text still runs as its own turn, so
		// an interrupted lease takes the row 17 path (one reminder, failed only after the reminded turn).
		row{row: 18, name: "idle, interrupted: one reminder", setup: setupFor[Interrupted],
			event: func(h *harness) []Effect { return h.idleAfter() },
			state: Reminded, status: StatusWaiting, guard: true,
			check: func(t *testing.T, h *harness, effs []Effect) {
				if count(effs, func(x TypeText) bool { return x.Request == "R" }) != 1 {
					t.Fatalf("reminder not typed: %+v", effs)
				}
				h.do(h.m.Stop(W, "P4", ""))
				effs = h.idleAfter()
				wantOneFinal(t, effs, "R", StatusFailed, false)
				if count[TypeText](h.all, nil) != 1 {
					t.Fatal("reminded twice")
				}
			}},
		row{row: 18, name: "idle, interrupted after a reminder: failed", setup: func(h *harness) {
			h.reminded("R")
			h.do(h.m.Interrupt(W, "P2"))
		},
			event: func(h *harness) []Effect { return h.idleAfter() },
			state: Ended, status: StatusFailed, reason: "the agent did not report a result; ask the owner", guard: false},
		row{row: 19, name: "idle, lingering", setup: func(h *harness) { h.lingering("R", FinalCancelled); h.do(h.m.Stop(W, "P0", "")) },
			event: func(h *harness) []Effect { return h.idleAfter() },
			state: Ended, guard: false},
		row{row: 20, name: "Interrupt, reported", setup: setupFor[Reported],
			event: func(h *harness) []Effect { return h.do(h.m.Interrupt(W, "P0")) },
			state: Ended, status: StatusDone, note: true, guard: false},
	)
	for _, from := range []State{Typed, Owned, Reminded} {
		rows = append(rows, row{row: 21, name: "Interrupt, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.do(h.m.Interrupt(W, "P1")) },
			state: Interrupted, status: StatusWaiting, reason: "interrupted", guard: true})
	}
	for _, from := range []State{Interrupted, Lingering} {
		rows = append(rows, row{row: 22, name: "Interrupt, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.do(h.m.Interrupt(W, "Pq")) },
			state: from, guard: true})
	}
	for _, from := range []State{Pending, Typed, Owned, Interrupted, Reported, Reminded, Lingering} {
		rows = append(rows, row{row: 23, name: "SessionEnd, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.do(h.m.SessionEnd(W)) },
			state: from, guard: true,
			check: func(t *testing.T, _ *harness, effs []Effect) {
				if count[CheckLiveness](effs, nil) != 1 {
					t.Fatalf("no liveness check: %+v", effs)
				}
			}})
	}
	rows = append(rows, row{row: 24, name: "process gone, reported", setup: setupFor[Reported],
		event: func(h *harness) []Effect { return h.do(h.m.ProcessGone(W, 42, 7)) },
		state: Ended, status: StatusDone, note: true, guard: false})
	for _, from := range []State{Pending, Typed, Owned, Interrupted, Reminded} {
		rows = append(rows, row{row: 25, name: "process gone, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.do(h.m.ProcessGone(W, 42, 7)) },
			state: Ended, status: StatusFailed, reason: "the window closed before the task reported", guard: false})
	}
	for _, from := range []State{Typed, Owned, Interrupted, Reported, Reminded, Lingering} {
		rows = append(rows, row{row: 26, name: "restart alive, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.restart(true) },
			state: from, guard: true,
			check: func(t *testing.T, h *harness, effs []Effect) {
				if count(effs, func(g GuardChanged) bool { return g.On }) != 1 {
					t.Fatalf("guard not restored: %+v", effs)
				}
			}})
	}
	rows = append(rows,
		row{row: 27, name: "restart, pending with its paste in flight", setup: func(h *harness) { h.pendingInFlight("R") },
			event: func(h *harness) []Effect { return h.restart(true) },
			state: Typed, guard: true,
			check: func(t *testing.T, h *harness, effs []Effect) {
				if l, _ := h.m.Get("R"); !l.Unverified || pastesOf(effs, "R") != 0 {
					t.Fatalf("restored pending: %+v %+v", l, effs)
				}
				h.do(h.m.Screen(W, false, false))
				if pastesOf(h.all, "R") != 1 {
					t.Fatal("retyped after a restart")
				}
			}},
		// Review round 4: a pending lease never handed to Paste stays pending and is typed normally.
		row{row: 27, name: "restart, pending never pasted", setup: setupFor[Pending],
			event: func(h *harness) []Effect { return h.restart(true) },
			state: Pending, guard: true,
			check: func(t *testing.T, h *harness, effs []Effect) {
				if pastesOf(effs, "R") != 0 {
					t.Fatalf("Restore pasted: %+v", effs)
				}
				if pastesOf(h.do(h.m.Screen(W, false, false)), "R") != 1 {
					t.Fatal("not typed after the restart")
				}
			}},
		row{row: 28, name: "restart dead, reported", setup: setupFor[Reported],
			event: func(h *harness) []Effect { return h.restart(false) },
			state: Ended, status: StatusDone, note: true, guard: false},
		row{row: 28, name: "restart dead, typed", setup: setupFor[Typed],
			event: func(h *harness) []Effect { return h.restart(false) },
			state: Ended, status: StatusFailed, reason: "the window closed before the task reported", guard: false},
		row{row: 29, name: "release, reported", setup: setupFor[Reported],
			event: func(h *harness) []Effect { return h.do(h.m.Release("R")) },
			state: Ended, status: StatusDone, note: true, guard: false},
	)
	for _, from := range []State{Pending, Typed, Owned, Interrupted, Reminded} {
		rows = append(rows, row{row: 30, name: "release, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.do(h.m.Release("R")) },
			state: Ended, status: StatusFailed, reason: "released by the owner before it reported", guard: false})
	}
	rows = append(rows,
		row{row: 31, name: "release, lingering", setup: setupFor[Lingering],
			event: func(h *harness) []Effect { return h.do(h.m.Release("R")) },
			state: Ended, guard: false},
		row{row: 32, name: "force send, pending", setup: setupFor[Pending],
			event: func(h *harness) []Effect { return h.do(h.m.ForceSend("R")) },
			state: Pending, guard: true,
			check: func(t *testing.T, h *harness, effs []Effect) {
				if pastesOf(effs, "R") != 1 {
					t.Fatalf("force send did not paste: %+v", effs)
				}
			}},
	)
	for _, from := range []State{Typed, Owned, Interrupted, Reported, Reminded, Lingering} {
		rows = append(rows, row{row: 33, name: "force send, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.do(h.m.ForceSend("R")) },
			state: from, guard: true,
			check: func(t *testing.T, _ *harness, effs []Effect) {
				if len(effs) != 0 {
					t.Fatalf("force send offered: %+v", effs)
				}
			}})
	}
	rows = append(rows, row{row: 34, name: "cancel, pending", setup: setupFor[Pending],
		event: func(h *harness) []Effect { return h.do(h.m.Cancel("R")) },
		state: Ended, status: StatusCancelled, guard: false, check: noEsc})
	for _, from := range []State{Typed, Interrupted, Reminded} {
		rows = append(rows, row{row: 35, name: "cancel, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.do(h.m.Cancel("R")) },
			state: Lingering, status: StatusCancelled, guard: true, check: noEsc})
	}
	rows = append(rows,
		row{row: 36, name: "cancel, owned sole lease", setup: setupFor[Owned],
			event: func(h *harness) []Effect { return h.do(h.m.Cancel("R")) },
			state: Lingering, status: StatusCancelled, guard: true,
			check: func(t *testing.T, h *harness, effs []Effect) {
				if escs(effs) != 1 {
					t.Fatalf("Esc = %d", escs(effs))
				}
				h.do(h.m.Stop(W, "P1", ""))
				h.wantState("R", Lingering) // review round 8: ends at the next quiet, like row 13
				h.adv(5 * time.Second)
				h.do(h.m.Quiet(W))
				h.wantState("R", Ended)
				h.wantGuard(W, false)
			}},
		row{row: 37, name: "cancel, owned with others open", setup: func(h *harness) {
			h.owned("R")
			h.do(h.m.Deliver(Delivery{Request: "X", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true}))
			h.do(h.m.PasteResult("X", true))
		},
			event: func(h *harness) []Effect { return h.do(h.m.Cancel("R")) },
			state: Lingering, status: StatusCancelled, guard: true, check: noEsc},
		// Owner 2026-12-30: cancelled at once; the held report is the late follow-up when the lease ends.
		row{row: 38, name: "cancel, reported", setup: setupFor[Reported],
			event: func(h *harness) []Effect { return h.do(h.m.Cancel("R")) },
			state: Reported, status: StatusCancelled, guard: true,
			check: func(t *testing.T, h *harness, _ []Effect) {
				effs := stopQuiet("P0")(h)
				h.wantState("R", Ended)
				wantNoFinal(t, effs, "R")
				if len(latesFor(effs, "R")) != 1 {
					t.Fatalf("no late follow-up: %+v", effs)
				}
			}},
		// Review round 2: done + note at the deadline, but the lease lingers (guard on) until its turn ends.
		row{row: 39, name: "deadline, reported", setup: setupFor[Reported],
			event: func(h *harness) []Effect { return h.do(h.m.Deadline("R")) },
			state: Lingering, status: StatusDone, note: true, guard: true,
			check: func(t *testing.T, h *harness, _ []Effect) {
				effs := stopQuiet("P0")(h)
				h.wantState("R", Ended)
				h.wantGuard(W, false)
				if len(statusesFor(effs, "R")) != 0 {
					t.Fatalf("sent again: %+v", effs)
				}
			}},
		row{row: 40, name: "deadline, pending (paste in flight)", setup: func(h *harness) { h.pendingInFlight("R") },
			event: func(h *harness) []Effect { return h.do(h.m.Deadline("R")) },
			state: Lingering, status: StatusFailed, guard: true},
		// Deviation: a pending lease never pasted cannot run, so the deadline ends it (nothing to linger for).
		row{row: 40, name: "deadline, pending never pasted", setup: setupFor[Pending],
			event: func(h *harness) []Effect { return h.do(h.m.Deadline("R")) },
			state: Ended, status: StatusFailed, guard: false},
	)
	for _, from := range []State{Typed, Owned, Interrupted, Reminded} {
		rows = append(rows, row{row: 40, name: "deadline, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect { return h.do(h.m.Deadline("R")) },
			state: Lingering, status: StatusFailed, reason: "stays read-only in that window until the task's turn ends", guard: true})
	}
	// Owner 2026-12-30: owned and reported leases get the release ask too.
	for _, from := range []State{Typed, Owned, Interrupted, Reported, Lingering, Reminded} {
		rows = append(rows, row{row: 41, name: "stale, " + string(from), setup: setupFor[from],
			event: func(h *harness) []Effect {
				h.adv(11 * time.Minute)
				effs := h.do(h.m.Stale())
				return append(effs, h.do(h.m.Stale())...)
			},
			state: from, guard: true,
			check: func(t *testing.T, _ *harness, effs []Effect) {
				if count(effs, func(a AskRelease) bool { return a.Request == "R" }) != 1 {
					t.Fatalf("release ask count wrong: %+v", effs)
				}
			}})
	}

	seen := map[int]bool{}
	for _, r := range rows {
		seen[r.row] = true
		t.Run(fmt.Sprintf("row%02d_%s", r.row, r.name), func(t *testing.T) {
			h := newHarness(t)
			r.setup(h)
			effs := r.event(h)
			h.wantState("R", r.state)
			st := statusesFor(effs, "R")
			if r.status == "" {
				if len(st) != 0 {
					t.Fatalf("sender got %+v, want nothing", st)
				}
			} else {
				if len(st) != 1 {
					t.Fatalf("sender got %+v, want one %s", st, r.status)
				}
				s := st[0]
				if s.Status != r.status || s.Note != r.note || s.LateFollowUp != r.late {
					t.Fatalf("status = %+v, want %s note=%v late=%v", s, r.status, r.note, r.late)
				}
				if r.reason != "" && s.Reason != r.reason {
					t.Fatalf("reason = %q, want %q", s.Reason, r.reason)
				}
			}
			h.wantGuard(W, r.guard)
			if r.check != nil {
				r.check(t, h, effs)
			}
		})
	}
	for i := 1; i <= 41; i++ {
		if !seen[i] {
			t.Errorf("state table row %d has no case", i)
		}
	}
}
