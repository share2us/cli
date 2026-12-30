// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Fixes from the PR #221 review and the owner's answers on rows 38 and 41.

// The window's paste lock is held until PasteResult for that lease arrives, even if the lease ended or reported
// meanwhile: the next lease is never pasted into the middle of a running paste.
func TestLease_PasteLockHeldUntilPasteResult(t *testing.T) {
	for name, ev := range map[string]func(h *harness) []Effect{
		"release": func(h *harness) []Effect { return h.m.Release("A") },
		"report":  func(h *harness) []Effect { return h.m.Report("A", "r") },
		"cancel":  func(h *harness) []Effect { return h.m.Cancel("A") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.pendingInFlight("A")
			h.do(h.m.Deliver(Delivery{Request: "B", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Busy: true}))
			if effs := h.do(ev(h)); pastesOf(effs, "B") != 0 {
				t.Fatalf("B pasted while A's paste is still running: %+v", effs)
			}
			if pastesOf(h.do(h.m.Screen(W, true, false)), "B") != 0 {
				t.Fatal("B pasted on a screen update while A's paste is still running")
			}
			before := h.state("A")
			if pastesOf(h.do(h.m.PasteResult("A", true)), "B") != 1 {
				t.Fatal("B not pasted once A's paste returned")
			}
			if before == Ended {
				h.wantState("A", Ended) // PasteResult on an ended lease only releases the lock
			}
		})
	}
}

// A report that arrives after its own turn already ended is not "ended early": done without the note.
func TestLease_ReportAfterOwnStop_NoNote(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Stop(W, "P1", "last"))
	h.do(h.m.Report("A", "r"))
	h.adv(5 * time.Second)
	effs := h.do(h.m.Quiet(W))
	s := wantOneFinal(t, effs, "A", StatusDone, false)
	if s.Text != "r" || s.NoReport {
		t.Fatalf("status = %+v", s)
	}
}

func TestLease_ReportAfterQuietStop_NoNote(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	h.do(h.m.Stop(W, "P0", ""))
	h.adv(10 * time.Second)
	h.do(h.m.Report("A", "r"))
	effs := h.do(h.m.Quiet(W))
	effs = append(effs, h.idleAfter()...)
	wantOneFinal(t, effs, "A", StatusDone, false)
}

// Interrupt on an owned lease whose own Stop already arrived settles it as row 13, not interrupted.
func TestLease_InterruptAfterOwnStop_SettlesRow13(t *testing.T) {
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Stop(W, "P1", "last words"))
	h.adv(5 * time.Second) // row 13 settles once the window is quiet (review round 7)
	effs := h.do(h.m.Interrupt(W, "Pother"))
	h.wantState("A", Ended)
	s := wantOneFinal(t, effs, "A", StatusDone, false)
	if !s.NoReport || s.Text != "last words" {
		t.Fatalf("status = %+v", s)
	}
	if st := statusesFor(effs, "A"); len(st) != 1 {
		t.Fatalf("statuses = %+v", st)
	}
}

// A report for a lease that already ended with a failed or cancelled final goes out once as a late follow-up with
// a matching reason; a done final never gets one.
func TestLease_ReportAfterFailedFinal_LateFollowUp(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(h *harness)
		reason string
	}{
		{"no report after reminder", func(h *harness) {
			h.reminded("A")
			h.do(h.m.UserPromptSubmit(W, "P2", "owner prompt", false))
			h.do(h.m.Stop(W, "P2", ""))
			h.idleAfter()
		}, ReasonLateFailed},
		{"released", func(h *harness) { h.typedBusy("A"); h.do(h.m.Release("A")) }, ReasonLateReleased},
		{"window closed", func(h *harness) { h.typedBusy("A"); h.do(h.m.ProcessGone(W, 42, 7)) }, ReasonLateWindowClosed},
		{"deadline", func(h *harness) {
			h.lingering("A", FinalDeadline)
			h.do(h.m.Stop(W, "P0", ""))
			h.idleAfter()
		}, ReasonLateDeadline},
		{"cancelled", func(h *harness) {
			h.lingering("A", FinalCancelled)
			h.do(h.m.Stop(W, "P0", ""))
			h.idleAfter()
		}, ReasonLateCancelled},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			c.setup(h)
			h.wantState("A", Ended)
			h.do(h.m.Report("A", "late"))
			h.do(h.m.Report("A", "again"))
			ls := latesFor(h.all, "A")
			if len(ls) != 1 || ls[0].Reason != c.reason || ls[0].Text != "late" {
				t.Fatalf("late follow-ups = %+v, want one with reason %q", ls, c.reason)
			}
		})
	}
	t.Run("done final without a report (row 13)", func(t *testing.T) {
		h := newHarness(t)
		h.owned("A")
		h.do(h.m.Stop(W, "P1", "last"))
		h.adv(5 * time.Second)
		h.do(h.m.Quiet(W))
		h.wantState("A", Ended)
		h.do(h.m.Report("A", "more"))
		if ls := latesFor(h.all, "A"); len(ls) != 0 {
			t.Fatalf("late follow-up after a done final: %+v", ls)
		}
	})
	t.Run("done final", func(t *testing.T) {
		h := newHarness(t)
		h.reported("A")
		h.do(h.m.Interrupt(W, "P0"))
		h.do(h.m.Report("A", "more"))
		if ls := latesFor(h.all, "A"); len(ls) != 0 {
			t.Fatalf("late follow-up after a done final: %+v", ls)
		}
	})
}

// The held report is capped at internal/daemon maxReportedResult, on a rune boundary.
func TestLease_ReportTextCapped(t *testing.T) {
	h := newHarness(t)
	h.typedBusy("A")
	long := strings.Repeat("é", MaxReportText) // 2 bytes each
	h.do(h.m.Report("A", long))
	l, _ := h.m.Get("A")
	if len(l.Report) > MaxReportText || len(l.Report) < MaxReportText-1 || !strings.HasPrefix(long, l.Report) {
		t.Fatalf("stored report len = %d, want <= %d on a rune boundary", len(l.Report), MaxReportText)
	}
}

// The lease file holds report text: owner-only.
func TestLease_SaveFileMode0600(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	path := filepath.Join(t.TempDir(), "leases.json")
	if err := Save(path, Snapshot{Leases: []Lease{{Request: "A", Window: W, State: Reported, HasReport: true, Report: "x"}}}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", st.Mode().Perm())
	}
}

// Owner 2026-12-30, row 38: cancel after a report sends "cancelled" at once; the held report goes out as the late
// follow-up when the lease ends. No "done" after a cancel.
func TestLease_CancelAfterReport_CancelledThenLateFollowUp(t *testing.T) {
	h := newHarness(t)
	h.reported("A")
	effs := h.do(h.m.Cancel("A"))
	wantOneFinal(t, effs, "A", StatusCancelled, false)
	h.wantState("A", Reported)
	h.wantGuard(W, true)
	h.do(h.m.Stop(W, "P0", ""))
	h.adv(5 * time.Second)
	effs = h.do(h.m.Quiet(W))
	h.wantState("A", Ended)
	wantNoFinal(t, effs, "A")
	ls := latesFor(effs, "A")
	if len(ls) != 1 || ls[0].Text != "result of A" || ls[0].Reason != ReasonLateCancelled {
		t.Fatalf("late follow-ups = %+v", ls)
	}
}

// Owner 2026-12-30, row 41: the release ask also covers owned and reported leases.
func TestLease_StaleAsksOwnedAndReported(t *testing.T) {
	for _, from := range []string{"owned", "reported"} {
		t.Run(from, func(t *testing.T) {
			h := newHarness(t)
			if from == "owned" {
				h.owned("A")
			} else {
				h.reported("A")
			}
			h.adv(11 * time.Minute)
			effs := h.do(h.m.Stale())
			effs = append(effs, h.do(h.m.Stale())...)
			if count(effs, func(a AskRelease) bool { return a.Request == "A" }) != 1 {
				t.Fatalf("release asks = %+v", effs)
			}
		})
	}
}
