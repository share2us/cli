// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 13: one test (or more) per finding, at the wiring level.

// 1. Without a prompt id, a known running turn that no lease proves is the owner's: nothing is credited to the task
// that owned an earlier turn.
func TestLeaseReview13_KnownOwnerTurnIsNotCreditedWithoutAPromptID(t *testing.T) {
	r := newLeaseRig(t)
	r.ownedTask("req-a")
	r.stop("p1", "")
	r.ups("p-owner", "the owner's own prompt")
	f := &consentFake{}
	r.rt.setApprovalBridge(f, nil, keyedDeps())
	resp, ok := r.rt.approvalControl(daemonctl.Request{Op: "consent-request", Args: map[string]string{
		"session": "win-1", "summary": "Add a rule", "details": "d", "expires_minutes": "30"}})
	if !ok || !resp.OK || len(f.asked) != 1 {
		t.Fatalf("request: %+v", resp)
	}
	if f.asked[0].RequestID != "" {
		t.Fatalf("the owner's turn was credited to %q", f.asked[0].RequestID)
	}
}

// cancelOwned leaves req-a owned and cancelled in a busy window, and returns the Esc the machine decided.
func (r *leaseRig) cancelOwned() lease.PressEsc {
	r.t.Helper()
	r.ownedTask("req-a")
	r.busy(true)
	for _, e := range r.rt.leases().apply(func(m *lease.Manager) []lease.Effect { return m.Cancel("req-a") }) {
		if p, ok := e.(lease.PressEsc); ok {
			return p
		}
	}
	r.t.Fatal("setup: no Esc decided")
	return lease.PressEsc{}
}

// 3a. No Esc while another task is open in the window: the key could stop it instead. The owner is told.
func TestLeaseReview13_NoEscWithAnotherTaskOpen(t *testing.T) {
	r := newLeaseRig(t)
	n := &lockedNotifier{}
	r.rt.notifier = n
	pe := r.cancelOwned()
	r.deliver("req-b") // queued behind the running turn
	r.rt.leases().pressEsc(context.Background(), pe)
	if r.escs() != 0 || !n.has("may still be running") {
		t.Fatalf("Esc %d, owner told %q", r.escs(), n.msgs)
	}
}

// 3b. No Esc while a paste runs in the session.
func TestLeaseReview13_NoEscWhileAPasteRuns(t *testing.T) {
	r := newLeaseRig(t)
	pe := r.cancelOwned()
	tl := r.rt.leases()
	tl.mu.Lock()
	tl.pasting["win-1"] = "req-x"
	tl.mu.Unlock()
	tl.pressEsc(context.Background(), pe)
	tl.mu.Lock()
	delete(tl.pasting, "win-1")
	tl.mu.Unlock()
	if r.escs() != 0 {
		t.Fatalf("Esc %d during a paste", r.escs())
	}
}

// 4. A pane that cannot be resolved gets no Esc by any other way; the owner is told the task may still run.
func TestLeaseReview13_NoEscWithoutItsPane(t *testing.T) {
	r := newLeaseRig(t)
	n := &lockedNotifier{}
	r.rt.notifier = n
	pe := r.cancelOwned()
	r.z.mu.Lock()
	r.z.sessionsErr = errors.New("zellij: no session")
	r.z.mu.Unlock()
	r.rt.leases().pressEsc(context.Background(), pe)
	if r.escs() != 0 || !n.has("may still be running") {
		t.Fatalf("Esc %d, owner told %q", r.escs(), n.msgs)
	}
}

// 6. A paste never known to be submitted is never reminded: while its text may be in the input (the owner's text
// beside it) it waits; once the idle input is empty, it ends as not started and its slot goes back.
func TestLeaseReview13_UnsubmittedTaskIsNeverReminded(t *testing.T) {
	r := newLeaseRig(t)
	r.timings(r.rt, time.Millisecond, 10*time.Millisecond)
	slots := r.typedSlots()
	r.z.pasteErrs = 1
	r.z.onPasteErr = func() {
		r.z.mu.Lock()
		r.z.live.text = "owner words "
		r.z.mu.Unlock()
	}
	r.deliver("req-a")
	if l := leaseOf(r.rt, "req-a"); l.State != lease.Typed || !l.Unverified || r.z.enters() != 0 {
		t.Fatalf("setup: %+v", l)
	}
	r.sweep(20 * time.Millisecond)
	r.sweep(20 * time.Millisecond)
	if st := r.state("req-a"); st != lease.Typed || r.pastes("has no report yet") != 0 {
		t.Fatalf("with text in the input: state %s, reminders %d", st, r.pastes("has no report yet"))
	}
	r.input("")
	r.sweep(20 * time.Millisecond)
	r.sweep(20 * time.Millisecond)
	if r.pastes("has no report yet") != 0 {
		t.Fatal("an unsubmitted task was reminded")
	}
	if got := r.c.of("req-a", "failed"); len(got) != 1 || !strings.Contains(got[0], "never submitted") {
		t.Fatalf("failed = %q", got)
	}
	if got := r.typedSlots(); got != slots {
		t.Fatalf("slots = %d, want %d (given back)", got, slots)
	}
}
