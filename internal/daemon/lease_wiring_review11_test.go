// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 11: one test (or more) per finding, at the wiring level.

// typeContinuation runs one typed attempt of an owner-approved continuation of req (as continueAfterApproval's
// hold loop does), with ctx marked or not.
func (r *leaseRig) typeContinuation(ctx context.Context, req string) bool {
	r.t.Helper()
	b, _ := BindingForSession(mustBindings(r.t), "win-1")
	sess := DiscoveredSession{SessionID: "win-1", Tool: "claude", Project: r.dir, PID: rigPID, Status: "available", Live: true}
	text := "Your owner has now allowed the action that was blocked. Continue the task from request " + req + "."
	creq := clicore.AgentRequest{ID: req, Tool: "claude", TargetSessionID: "win-1", SenderDeviceID: approvalContinuationSender}
	ok := r.rt.typedInject(ctx, r.c, typedRunner(r.dir), keyedDeps(), creq, b, sess, text, text, "Share2Us (owner approval)", r.dir, 0, false)
	r.rt.leases().flush()
	return ok
}

func (r *leaseRig) screenWork() (scrolls, keys int) {
	r.z.mu.Lock()
	defer r.z.mu.Unlock()
	return r.z.scrolls, len(r.z.keys)
}

// 1. A continuation whose task is still open waits without touching the window: no scroll, no probe key, no draft set
// aside and put back, on any poll.
func TestLeaseReview11_WaitingContinuationDoesNoScreenWork(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a") // open: typed, queued behind the running turn
	r.busy(false)
	r.staleDraftNow("the owner's draft")
	scrolls, keys := r.screenWork()
	for range 3 {
		if r.typeContinuation(withContinuation(context.Background()), "req-a") {
			t.Fatal("the continuation stopped waiting while its task is open")
		}
	}
	if s, k := r.screenWork(); s != scrolls || k != keys {
		t.Fatalf("a waiting continuation worked on the window: scrolls %d->%d, keys %d->%d", scrolls, s, keys, k)
	}
	if got := r.inputText(); got != "the owner's draft" || r.pastes("Continue the task") != 0 {
		t.Fatalf("input %q", got)
	}
}

// endCancelled leaves req-a ended after a cancel (its window closed while it lingered).
func (r *leaseRig) endCancelled() {
	r.t.Helper()
	r.busy(true)
	r.deliver("req-a")
	r.c.cancel("req-a")
	r.sweep(0)
	r.setAlive(rigPID, false)
	r.sweep(0)
	r.setAlive(rigPID, true)
	if st := r.state("req-a"); st != lease.Ended {
		r.t.Fatalf("setup: req-a is %s", st)
	}
}

// 2a. A continuation of a request that ended cancelled can never be typed: the attempt ends the wait (true) at once,
// and the approval path sends nothing and holds nothing.
func TestLeaseReview11_CancelledRequestEndsTheContinuation(t *testing.T) {
	r := newLeaseRig(t)
	r.endCancelled()
	if !r.typeContinuation(withContinuation(context.Background()), "req-a") || r.pastes("Continue the task") != 0 {
		t.Fatal("a continuation of a cancelled request kept waiting or was typed")
	}
	old := injectHoldPoll
	injectHoldPoll = time.Millisecond
	t.Cleanup(func() { injectHoldPoll = old })
	f := &approvalsFake{state: clicore.ApprovalState{ID: "appr-9", Status: "approved", Scope: "command", Minutes: 15}, cont: "req-a"}
	r.rt.setApprovalBridge(f, map[string]AgentRunner{"claude": typedRunner(r.dir)}, keyedDeps())
	r.rt.parkApproval("appr-9", "win-1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.rt.checkParked(ctx, r.rt.approvals().parked["appr-9"])
	time.Sleep(20 * time.Millisecond)
	f.mu.Lock()
	n := len(f.reports)
	f.mu.Unlock()
	if n != 0 || r.rt.holding.Load() != 0 {
		t.Fatalf("statuses %d, holding %d: a continuation that can never run waits on", n, r.rt.holding.Load())
	}
}

// 2b. The lease manager itself drops such a continuation (and one into another session) for good, never "later".
func TestLeaseReview11_DeliverDropsAContinuationThatCannotRun(t *testing.T) {
	r := newLeaseRig(t)
	r.endCancelled()
	d := &leaseDelivery{req: clicore.AgentRequest{ID: "req-a", Tool: "claude", TargetSessionID: "win-1"}, client: r.c,
		logf: func(string, ...any) {}, continuation: true, paste: func(context.Context, bool) pasteOutcome {
			t.Error("typed a continuation of a cancelled request")
			return pasteConfirmed
		}}
	if got := r.rt.leases().deliver(context.Background(), d, rigPID, false); got != deliverDropped {
		t.Fatalf("deliver = %v, want dropped", got)
	}
}

// 2c. ...and a continuation into another session than the one its task ran in.
func TestLeaseReview11_ContinuationIntoAnotherSessionEnds(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.setAlive(rigPID, false) // its window closed: it ended failed, kept for a late follow-up
	r.sweep(0)
	r.setAlive(rigPID, true)
	r.rt.leases().flush()
	if l := leaseOf(r.rt, "req-a"); l.State != lease.Ended || l.Final != lease.FinalNone {
		t.Fatalf("setup: %+v", l)
	}
	if st, _ := r.rt.leases().continuationState("req-a", "win-1"); st != contReady {
		t.Fatalf("its own session: %v, want ready", st)
	}
	if st, _ := r.rt.leases().continuationState("req-a", "win-2"); st != contEnded {
		t.Fatalf("another session: %v, want ended", st)
	}
}

// 3. Reopening a request for its continuation drops its earlier final that the server never took: it is never sent
// after the reopen (it would close the request before the continuation ran).
func TestLeaseReview11_ReopenDropsTheUnsentFinal(t *testing.T) {
	r := newLeaseRig(t)
	shortFinalRetry(t, 5)
	r.c.mu.Lock()
	r.c.down = -1
	r.c.mu.Unlock()
	r.finishWithReport("req-a", "the earlier answer")
	if r.rt.leases().finals["req-a"] == nil {
		t.Fatal("setup: no unsent final")
	}
	d := &leaseDelivery{req: clicore.AgentRequest{ID: "req-a", Tool: "claude", TargetSessionID: "win-1"}, client: r.c,
		logf: func(string, ...any) {}, continuation: true, project: rigProject(t),
		paste: func(context.Context, bool) pasteOutcome { return pasteConfirmed }}
	if got := r.rt.leases().deliver(context.Background(), d, rigPID, false); got != deliverTaken {
		t.Fatalf("deliver = %v", got)
	}
	r.rt.leases().flush()
	r.c.mu.Lock()
	r.c.down = 0
	r.c.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	r.rt.leases().kickFinals(context.Background())
	r.rt.leases().flush()
	if got := r.c.of("req-a", "done"); len(got) != 0 {
		t.Fatalf("the earlier final went out after the reopen: %q", got)
	}
}

// 4a. A delivered lease records its request's deadline.
func TestLeaseReview11_LeaseRecordsItsDeadline(t *testing.T) {
	r := newLeaseRig(t)
	r.deliver("req-a")
	if l := leaseOf(r.rt, "req-a"); l.Deadline.IsZero() {
		t.Fatalf("lease = %+v, want its deadline", l)
	}
}

// 4b. After a restart the saved deadline still applies, a detached lease's too (not opening + injectHoldMax).
func TestLeaseReview11_DeadlineSurvivesARestart(t *testing.T) {
	r := newLeaseRig(t)
	saveLeases(t, lease.Lease{Request: "req-a", Session: "win-1", Window: rigWin(), Agent: lease.Claude,
		PID: rigPID, ProcStart: 777, State: lease.Pending, Project: rigProject(t), Opened: time.Now(),
		Deadline: time.Now().Add(-time.Minute), Seq: 1})
	rt2 := r.restartWith(NoopNotifier{}, false)
	if l := leaseOf(rt2, "req-a"); !l.Detached {
		t.Fatalf("setup: %+v", l)
	}
	rt2.leases().sweep(context.Background())
	rt2.leases().flush()
	if l := leaseOf(rt2, "req-a"); (l.State != lease.Ended && l.State != "") || r.c.finals("req-a") != 1 {
		t.Fatalf("state %s, finals %d: the saved deadline was lost", l.State, r.c.finals("req-a"))
	}
}

// 5a. A request from the server claiming the approval's sender label is refused, never typed.
func TestLeaseReview11_InboundApprovalSenderIsRefused(t *testing.T) {
	r := newLeaseRig(t)
	req := signedReq(t, clicore.AgentRequest{ID: "req-x", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "task req-x"})
	req.SenderDeviceID = approvalContinuationSender
	r.rt.handleInject(context.Background(), r.c, typedRunner(r.dir), keyedDeps(), req)
	r.rt.leases().flush()
	// Refused for its label, before anything else (its signature would not have been checked yet).
	if got := r.c.of("req-x", "failed"); r.rt.leases().known("req-x") || r.pastes("req-x") != 0 || len(got) != 1 ||
		!strings.Contains(got[0], "the sender is not a device") {
		t.Fatalf("typed %d, failed %q", r.pastes("req-x"), r.c.of("req-x", "failed"))
	}
}

// 5b. A continuation is recognised by its context only: the sender label alone never reopens an ended request.
func TestLeaseReview11_SenderLabelAloneIsNoContinuation(t *testing.T) {
	r := newLeaseRig(t)
	r.finishWithReport("req-a", "done")
	r.typeContinuation(context.Background(), "req-a")
	if r.pastes("Continue the task") != 0 {
		t.Fatal("the wire label reopened an ended request")
	}
}
