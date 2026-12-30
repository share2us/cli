// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 5: one test (or more) per finding, at the wiring level. (Finding 1, Unreadable, is covered by
// TestLeaseReview2_UnreadableWindowEndsItsLeases and the machine tests.)

// 2a. A Paste effect that went stale while it waited in the queue (its lease no longer has that paste in flight)
// types nothing.
func TestLeaseReview5_StalePasteIsSkipped(t *testing.T) {
	r := newLeaseRig(t)
	r.queueBehindAPaste()
	r.deliver("req-b") // pending behind req-x: no paste in flight
	tl := r.rt.leases()
	tl.enqueue(lease.Paste{Request: "req-b", Window: rigWin(), Gen: 1})
	tl.flush()
	if n := r.pastes("request req-b:"); n != 0 {
		t.Fatalf("a stale paste typed %d times", n)
	}
	if l := leaseOf(r.rt, "req-b"); l.State != lease.Pending || l.PasteSent {
		t.Fatalf("lease = %+v", l)
	}
}

// 2b. A server that does not answer never delays a paste: statuses are sent off the effect worker, each bounded.
func TestLeaseReview5_SlowServerNeverDelaysAPaste(t *testing.T) {
	r := newLeaseRig(t)
	old := statusSendTimeout
	statusSendTimeout = 300 * time.Millisecond
	t.Cleanup(func() { statusSendTimeout = old })
	stall := make(chan struct{})
	var once sync.Once
	unstall := func() { once.Do(func() { close(stall) }) }
	t.Cleanup(unstall)
	r.c.mu.Lock()
	r.c.stall = stall
	r.c.mu.Unlock()
	r.queueBehindAPaste()
	r.deliver("req-b")
	tl := r.rt.leases()
	// req-x's paste could not be confirmed: a "waiting" status (the server stalls on it), then req-b is pasted.
	tl.fire(func(m *lease.Manager) []lease.Effect { return m.PasteResult("req-x", false) })
	deadline := time.Now().Add(time.Second)
	for r.pastes("request req-b:") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if r.pastes("request req-b:") != 1 {
		t.Fatal("the paste waited for the stalled server")
	}
	done := make(chan struct{})
	go func() { tl.flush(); close(done) }()
	select {
	case <-done: // the stalled send gave up at its timeout
	case <-time.After(3 * time.Second):
		unstall()
		t.Fatal("a status send is not bounded")
	}
}

// 3. The rechecks fit the paste's budget: an input that shows the task only at the last recheck is still confirmed
// and entered.
func TestLeaseReview5_LastRecheckRunsInsideTheBudget(t *testing.T) {
	r := newLeaseRig(t)
	oldR, oldMax, oldSettle := unverifiedRecheck, pasteTaskMax, pasteErrSettle
	unverifiedRecheck = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}
	pasteTaskMax, pasteErrSettle = 120*time.Millisecond, 0
	t.Cleanup(func() { unverifiedRecheck, pasteTaskMax, pasteErrSettle = oldR, oldMax, oldSettle })
	// The paste reports an error and its text shows only at the 4th read: the last recheck.
	r.z.pasteErrs, r.z.pasteLate = 1, len(unverifiedRecheck)-1
	r.deliver("req-a")
	if r.z.enters() != 1 {
		t.Fatalf("enters = %d, want 1 (the last recheck never ran)", r.z.enters())
	}
	if l := leaseOf(r.rt, "req-a"); l.Unverified {
		t.Fatalf("lease = %+v", l)
	}
}

// 3b. With no budget left for the schedule, one recheck still runs.
func TestLeaseReview5_RecheckEndKeepsAReserve(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	end := recheckEnd(ctx, start, 0)
	dl, _ := ctx.Deadline()
	if !end.Before(dl) || end.Before(start) {
		t.Fatalf("end %v not inside [start, deadline) %v..%v", end, start, dl)
	}
}

// 4. Two attempts for the same request never run at once: the second one types nothing and takes nothing (no slot,
// no draft), and the first types it once.
func TestLeaseReview5_ConcurrentAttemptsForOneRequest(t *testing.T) {
	r := newLeaseRig(t)
	slots := r.typedSlots()
	r.staleDraftNow("my half-written draft")
	inFirst := make(chan struct{})
	goOn := make(chan struct{})
	var first atomic.Bool
	r.c.mu.Lock()
	r.c.onStatusCheck = func(id string) {
		if id != "req-a" || !first.CompareAndSwap(false, true) {
			return // later checks (a second attempt's) go straight through
		}
		close(inFirst)
		<-goOn // the first attempt waits here, between its checks and its paste
	}
	r.c.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.handOver(r.rt, "req-a")
	}()
	<-inFirst
	// A second attempt meanwhile (as the hold loop retries a held hop): straight into typedInject, past the bridge's
	// own "already here" check.
	list, err := LoadBindings()
	if err != nil {
		t.Fatal(err)
	}
	binding, _ := BindingForSession(list, "win-1")
	session := typedRunner(r.dir).discovered[0]
	req := clicore.AgentRequest{ID: "req-a", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "task req-a"}
	if !r.rt.typedInject(context.Background(), r.c, typedRunner(r.dir), keyedDeps(), req, binding, session,
		"task req-a", "task req-a", "", r.dir, 0, false) {
		t.Fatal("the second attempt did not leave the request to the first")
	}
	if n := r.pastes("request req-a:"); n != 0 {
		t.Fatalf("the second attempt typed %d times", n)
	}
	if got := r.typedSlots(); got != slots+1 {
		t.Fatalf("slots = %d, want %d (only the first attempt's)", got, slots+1)
	}
	close(goOn)
	<-done
	r.rt.leases().flush()
	if n := r.pastes("request req-a:"); n != 1 || r.z.enters() != 1 {
		t.Fatalf("typed %d times, enters %d", n, r.z.enters())
	}
	if got := r.inputText(); got != "my half-written draft" {
		t.Fatalf("input = %q, want the owner's draft back", got)
	}
}

// 4b. deliver on a request a lease already owns answers deliverAlready (typedInject then gives back its slot and
// draft, and leaves the start record to that lease), never "taken".
func TestLeaseReview5_DeliverOnAnOwnedRequestGivesBack(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	d := &leaseDelivery{req: clicore.AgentRequest{ID: "req-a", Tool: "claude", TargetSessionID: "win-1"}, client: r.c, logf: func(string, ...any) {},
		paste: func(context.Context, bool) pasteOutcome {
			t.Fatal("typed twice")
			return pasteConfirmed
		}}
	if got := r.rt.leases().deliver(context.Background(), d, rigPID, true); got != deliverAlready {
		t.Fatalf("deliver = %v, want deliverAlready", got)
	}
}
