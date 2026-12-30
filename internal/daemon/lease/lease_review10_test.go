// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fixes from the tenth PR #221 review.

// 1. An Interrupt that cuts a pending lease's candidate turn before PasteResult: the confirmed paste is never owned
// by the cut turn; the lease takes the interrupted path (interrupted status, then the reminder path).
func TestLease_InterruptClearsCandidate(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.UserPromptSubmit(W, "P1", "request_id A: do it", false)) // candidate P1
	h.do(h.m.Interrupt(W, "P1"))
	effs := h.do(h.m.PasteResult("A", true))
	h.wantState("A", Interrupted)
	ss := statusesFor(effs, "A")
	if len(ss) != 1 || ss[0].Status != StatusWaiting || ss[0].Reason != ReasonInterrupted {
		t.Fatalf("statuses = %+v, want one waiting/interrupted", ss)
	}
	// A late Stop for the cut turn binds nothing.
	h.do(h.m.Stop(W, "P1", "words"))
	h.wantState("A", Interrupted)
	effs = h.idleAfter()
	h.wantState("A", Reminded)
	if fs := finalsFor(effs, "A"); len(fs) != 0 {
		t.Fatalf("finals = %+v", fs)
	}
}

// The candidate's Stop before the Interrupt is cleared too: no row-13 done for the cut turn.
func TestLease_InterruptClearsCandidateStop(t *testing.T) {
	h := newHarness(t)
	h.pendingInFlight("A")
	h.do(h.m.UserPromptSubmit(W, "P1", "request_id A: do it", false))
	h.do(h.m.PreToolUse(W, "P1"))
	h.do(h.m.Interrupt(W, "P1"))
	h.do(h.m.Stop(W, "P1", "words"))
	h.do(h.m.PasteResult("A", true))
	h.wantState("A", Interrupted)
	if l, _ := h.m.Get("A"); l.OwnStopped || l.OwnedPromptID != "" {
		t.Fatalf("lease = %+v", l)
	}
}

// 2. The Stop's last message is capped like a report before it is held or persisted.
func TestLease_LastMessageCapped(t *testing.T) {
	long := strings.Repeat("x", 3*MaxReportText)
	h := newHarness(t)
	h.owned("A")
	h.do(h.m.Stop(W, "P1", long))
	if l, _ := h.m.Get("A"); len(l.LastMessage) > MaxReportText {
		t.Fatalf("held last message = %d bytes", len(l.LastMessage))
	}
	path := filepath.Join(h.dir, "cap.json")
	if err := Save(path, h.m.Snapshot()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), strings.Repeat("x", MaxReportText+1)) {
		t.Fatalf("lease file holds more than %d bytes of the last message", MaxReportText)
	}

	// The candidate path (Stop before PasteResult) is capped too.
	h2 := newHarness(t)
	h2.pendingInFlight("B")
	h2.do(h2.m.UserPromptSubmit(W, "Q1", "request_id B", false))
	h2.do(h2.m.Stop(W, "Q1", long))
	h2.do(h2.m.PasteResult("B", true))
	if l, _ := h2.m.Get("B"); !l.OwnStopped || len(l.LastMessage) > MaxReportText || l.LastMessage == "" {
		t.Fatalf("candidate last message = %d bytes, own stopped %v", len(l.LastMessage), l.OwnStopped)
	}
}
