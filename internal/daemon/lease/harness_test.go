// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"path/filepath"
	"testing"
	"time"
)

// harness drives one Manager with a fake clock and can simulate a daemon restart through Save/Load.
type harness struct {
	t   *testing.T
	m   *Manager
	now time.Time
	dir string
	all []Effect // every effect seen, across restarts
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, now: time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC), dir: t.TempDir()}
	h.m = NewManager(h.clock)
	return h
}

func (h *harness) clock() time.Time { return h.now }

func (h *harness) adv(d time.Duration) { h.now = h.now.Add(d) }

// do records the effects of one event.
func (h *harness) do(effs []Effect) []Effect {
	h.all = append(h.all, effs...)
	return effs
}

// restart saves the open leases, loads them into a fresh Manager and restores them (rows 26 to 28).
func (h *harness) restart(alive bool) []Effect {
	h.t.Helper()
	path := filepath.Join(h.dir, "leases.json")
	if err := Save(path, h.m.Snapshot()); err != nil {
		h.t.Fatalf("Save: %v", err)
	}
	ls, err := Load(path)
	if err != nil {
		h.t.Fatalf("Load: %v", err)
	}
	h.m = NewManager(h.clock)
	return h.do(h.m.Restore(ls, func(Lease) bool { return alive }))
}

func (h *harness) state(req string) State {
	h.t.Helper()
	l, ok := h.m.Get(req)
	if !ok {
		h.t.Fatalf("lease %s not found", req)
	}
	return l.State
}

func (h *harness) wantState(req string, want State) {
	h.t.Helper()
	if got := h.state(req); got != want {
		h.t.Fatalf("lease %s state = %s, want %s", req, got, want)
	}
}

func (h *harness) wantGuard(window string, on bool) {
	h.t.Helper()
	if got := h.m.GuardOn(window); got != on {
		h.t.Fatalf("guard on %s = %v, want %v", window, got, on)
	}
}

// --- setups that bring lease req in window W to a given state ---

const W = "win-1"

// ownerTurn starts an owner turn in the window, so it is busy.
func (h *harness) ownerTurn(id string) { h.do(h.m.UserPromptSubmit(W, id, "owner prompt", false)) }

// typedBusy delivers req into a busy window (a turn P0 runs) and confirms the paste: typed, never owned.
func (h *harness) typedBusy(req string) {
	h.t.Helper()
	if _, ok := h.m.windows[W]; !ok || h.m.windows[W].turn == "" {
		h.ownerTurn("P0")
	}
	h.do(h.m.Deliver(Delivery{Request: req, Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true}))
	h.do(h.m.PasteResult(req, true))
	h.wantState(req, Typed)
}

// owned delivers req into an idle window and binds the first new prompt id P1.
func (h *harness) owned(req string) {
	h.t.Helper()
	h.do(h.m.Deliver(Delivery{Request: req, Window: W, Agent: Claude, PID: 42, ProcStart: 7}))
	h.do(h.m.PasteResult(req, true))
	h.do(h.m.UserPromptSubmit(W, "P1", "Share2Us task, request_id "+req+": do it", false))
	h.wantState(req, Owned)
}

// pending delivers req while a dialog shows: nothing is pasted.
func (h *harness) pending(req string) {
	h.t.Helper()
	h.do(h.m.Deliver(Delivery{Request: req, Window: W, Agent: Claude, PID: 42, ProcStart: 7, Dialog: true}))
	h.wantState(req, Pending)
}

// pendingInFlight delivers req and leaves its paste unconfirmed.
func (h *harness) pendingInFlight(req string) {
	h.t.Helper()
	h.do(h.m.Deliver(Delivery{Request: req, Window: W, Agent: Claude, PID: 42, ProcStart: 7}))
	h.wantState(req, Pending)
	if l, _ := h.m.Get(req); l.PasteInFlight {
		h.do(h.m.PasteStarted(req, l.PasteGen)) // the caller starts it at once
	}
}

func (h *harness) interrupted(req string) {
	h.t.Helper()
	h.typedBusy(req)
	h.do(h.m.Interrupt(W, "P0"))
	h.wantState(req, Interrupted)
}

func (h *harness) reported(req string) {
	h.t.Helper()
	h.typedBusy(req)
	h.do(h.m.Report(req, "result of "+req))
	h.wantState(req, Reported)
}

func (h *harness) reminded(req string) {
	h.t.Helper()
	h.typedBusy(req)
	h.do(h.m.Stop(W, "P0", ""))
	h.adv(46 * time.Second)
	h.do(h.m.Screen(W, false, false)) // Idle is raised only on a quiet screen
	h.do(h.m.Idle(W, "", false))
	h.wantState(req, Reminded)
}

func (h *harness) lingering(req string, final Final) {
	h.t.Helper()
	h.typedBusy(req)
	if final == FinalDeadline {
		h.do(h.m.Deadline(req))
	} else {
		h.do(h.m.Cancel(req))
	}
	h.wantState(req, Lingering)
}

// idleAfter lets the idle period pass and runs the idle check with an empty input.
func (h *harness) idleAfter() []Effect {
	h.adv(46 * time.Second)
	effs := h.do(h.m.Screen(W, false, false)) // Idle is raised only on a quiet screen
	return append(effs, h.do(h.m.Idle(W, "", false))...)
}

// --- effect filters ---

func statusesFor(effs []Effect, req string) []SendStatus {
	var out []SendStatus
	for _, e := range effs {
		if s, ok := e.(SendStatus); ok && s.Request == req {
			out = append(out, s)
		}
	}
	return out
}

func finalsFor(effs []Effect, req string) []SendStatus {
	var out []SendStatus
	for _, s := range statusesFor(effs, req) {
		if s.Status != StatusWaiting && !s.LateFollowUp {
			out = append(out, s)
		}
	}
	return out
}

func latesFor(effs []Effect, req string) []SendStatus {
	var out []SendStatus
	for _, s := range statusesFor(effs, req) {
		if s.LateFollowUp {
			out = append(out, s)
		}
	}
	return out
}

func count[T Effect](effs []Effect, match func(T) bool) int {
	n := 0
	for _, e := range effs {
		if v, ok := e.(T); ok && (match == nil || match(v)) {
			n++
		}
	}
	return n
}

func pastesOf(effs []Effect, req string) int {
	return count(effs, func(p Paste) bool { return p.Request == req })
}

func escs(effs []Effect) int { return count[PressEsc](effs, nil) }

// wantOneFinal asserts exactly one final status for req in effs, of the given kind.
func wantOneFinal(t *testing.T, effs []Effect, req string, status Status, note bool) SendStatus {
	t.Helper()
	fs := finalsFor(effs, req)
	if len(fs) != 1 {
		t.Fatalf("final statuses for %s = %+v, want exactly one %s", req, fs, status)
	}
	if fs[0].Status != status || fs[0].Note != note {
		t.Fatalf("final for %s = %+v, want status %s note %v", req, fs[0], status, note)
	}
	return fs[0]
}

func wantNoFinal(t *testing.T, effs []Effect, req string) {
	t.Helper()
	if fs := finalsFor(effs, req); len(fs) != 0 {
		t.Fatalf("unexpected final status for %s: %+v", req, fs)
	}
}
