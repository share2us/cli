// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 1: one test (or more) per finding, at the wiring level.

const (
	otherPID  = 125 // a second Claude process resumed into the same session id (win-1)
	otherPeer = 126 // a hook process inside it
)

func rigWin() string { return leaseWin("win-1", rigPID) }

// bareRestart starts a second daemon on the same disk WITHOUT the bridge's client (as Run does: restore runs before
// the bridge starts).
func (r *leaseRig) bareRestart() *Runtime {
	r.t.Helper()
	r.rt.leases().flush()
	rt2 := &Runtime{notifier: NoopNotifier{}}
	rt2.zellij = r.z
	rt2.processPane = r.rt.processPane
	r.wireCaller(rt2)
	rt2.leases().setBridge(nil, false, nil)
	rt2.leases().restore()
	rt2.leases().flush() // the restore's statuses ran, with no client yet
	r.timings(rt2, time.Millisecond, time.Hour)
	r.t.Cleanup(func() { rt2.leases().flush() })
	return rt2
}

// saveLeases writes a lease file as a previous daemon left it.
func saveLeases(t *testing.T, ls ...lease.Lease) {
	t.Helper()
	path, err := typedLeasesPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Save(path, lease.Snapshot{Leases: ls}); err != nil {
		t.Fatal(err)
	}
}

func (r *leaseRig) handOver(rt *Runtime, id string) {
	r.t.Helper()
	rt.handleInject(context.Background(), r.c, typedRunner(r.dir), keyedDeps(),
		signedReq(r.t, clicore.AgentRequest{ID: id, Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "task " + id}))
	rt.leases().flush()
}

func leaseOf(rt *Runtime, id string) lease.Lease {
	l, _ := rt.leases().lease(id)
	return l
}

// 1. A status the restore decides before the bridge has a client is sent once the client exists, not dropped.
func TestLeaseReview_RestoredStatusWaitsForTheClient(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.setAlive(rigPID, false) // the window closed while the daemon was down
	rt2 := r.bareRestart()
	if got := r.c.of("req-a", "failed"); len(got) != 0 {
		t.Fatalf("sent with no client: %q", got)
	}
	rt2.leases().setBridge(r.c, false, nil)
	rt2.leases().flush()
	if got := r.c.of("req-a", "failed"); len(got) != 1 || !strings.Contains(got[0], "window closed") {
		t.Fatalf("failed = %q", got)
	}
}

// 2a. A pending lease restored without its text is never typed as "unconfirmed": the next hand-over types it, once.
func TestLeaseReview_RestoredPendingIsTypedOnTheNextHandOver(t *testing.T) {
	r := newLeaseRig(t)
	saveLeases(t, lease.Lease{Request: "req-p", Session: "win-1", Window: rigWin(), Agent: lease.Claude, PID: rigPID,
		ProcStart: 777, State: lease.Pending, Opened: time.Now(), Seq: 1})
	rt2 := r.restart()
	if !TypedGuardOpen("win-1", "req-p") {
		t.Fatal("the restored pending lease does not guard its window")
	}
	rt2.leases().sweep(context.Background())
	rt2.leases().flush()
	if len(r.c.of("req-p", "waiting")) != 0 || r.pastes("") != 0 {
		t.Fatalf("a lease with no text was reported or typed: %v", r.c.got)
	}
	r.handOver(rt2, "req-p")
	if n := r.pastes("request req-p:"); n != 1 || r.z.enters() != 1 {
		t.Fatalf("typed %d times, enters %d", n, r.z.enters())
	}
	if l := leaseOf(rt2, "req-p"); l.State == lease.Pending || l.Unverified {
		t.Fatalf("lease = %+v", l)
	}
	r.handOver(rt2, "req-p")
	if n := r.pastes("request req-p:"); n != 1 {
		t.Fatalf("typed %d times", n)
	}
}

// 2b. With no hand-over before its deadline it ends as not started, never as unconfirmed or reminded.
func TestLeaseReview_RestoredPendingEndsNotStartedAtItsDeadline(t *testing.T) {
	r := newLeaseRig(t)
	saveLeases(t, lease.Lease{Request: "req-p", Session: "win-1", Window: rigWin(), Agent: lease.Claude, PID: rigPID,
		ProcStart: 777, State: lease.Pending, Opened: time.Now().Add(-injectHoldMax - time.Minute), Seq: 1})
	rt2 := r.restart()
	r.timings(rt2, time.Millisecond, time.Millisecond)
	for i := 0; i < 3; i++ {
		time.Sleep(3 * time.Millisecond)
		rt2.leases().sweep(context.Background())
		rt2.leases().flush()
	}
	got := r.c.of("req-p", "failed")
	if len(got) != 1 || !strings.Contains(got[0], "before the task was typed") {
		t.Fatalf("failed = %q (all %v)", got, r.c.got)
	}
	if len(r.c.of("req-p", "waiting")) != 0 || r.pastes("") != 0 || TypedGuardOpen("win-1", "req-p") {
		t.Fatalf("reported unconfirmed, typed or still guarded: %v", r.c.got)
	}
}

// 3a. One paste is bounded well inside the machine's PasteTimeout, however long the pasted text takes to show.
func TestLeaseReview_PasteIsBoundedInsidePasteTimeout(t *testing.T) {
	r := newLeaseRig(t)
	oldMax, oldSettle := pasteTaskMax, pasteErrSettle
	pasteTaskMax, pasteErrSettle = 100*time.Millisecond, time.Hour
	t.Cleanup(func() { pasteTaskMax, pasteErrSettle = oldMax, oldSettle })
	r.z.pasteErrs, r.z.pasteLate = 1, 1<<30 // reports an error and never shows
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.rt.handleInject(context.Background(), r.c, typedRunner(r.dir), keyedDeps(),
			signedReq(t, clicore.AgentRequest{ID: "req-a", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "task"}))
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the paste ran past its bound")
	}
	r.rt.leases().flush()
	// Bounded, and never entered. The input is still empty after the settle, so since round 3 the paste counts as
	// never landed (pending, to be typed again) rather than unconfirmed.
	if l := leaseOf(r.rt, "req-a"); l.State == lease.Ended || r.z.enters() != 0 ||
		!((l.State == lease.Typed && l.Unverified) || (l.State == lease.Pending && !l.PasteSent)) {
		t.Fatalf("lease = %+v, enters %d", l, r.z.enters())
	}
}

// 3b. A paste the machine pumps while another paste runs in the same pane is not started (nothing typed): the lease
// stays pending, unsent.
func TestLeaseReview_NoSecondPasteWhileOneRuns(t *testing.T) {
	r := newLeaseRig(t)
	tl := r.rt.leases()
	var ran atomic.Int32
	tl.mu.Lock()
	tl.pasting["win-1"] = "req-other"
	tl.dels["req-b"] = &leaseDelivery{req: clicore.AgentRequest{ID: "req-b", Tool: "claude", TargetSessionID: "win-1"}, client: r.c,
		paste: func(context.Context, bool) pasteOutcome { ran.Add(1); return pasteConfirmed }}
	effs := tl.applyLocked(func(m *lease.Manager) []lease.Effect {
		return m.Deliver(lease.Delivery{Request: "req-b", Session: "win-1", Window: rigWin(), Agent: lease.Claude, PID: rigPID, ProcStart: 777})
	})
	tl.mu.Unlock()
	tl.enqueue(effs...)
	tl.flush()
	if ran.Load() != 0 {
		t.Fatal("a second paste started in a pane where one runs")
	}
	if l := leaseOf(r.rt, "req-b"); l.State != lease.Pending || l.PasteSent || l.PasteInFlight {
		t.Fatalf("lease = %+v", l)
	}
}

// 4. A second Claude process resumed into the same session id cannot settle, interrupt or own the first one's
// leases (restores the protection of the removed TestSecondClaudeProcessCannotClearFirstProcessHop).
func TestLeaseReview_SecondProcessCannotTouchTheFirstOnesLeases(t *testing.T) {
	r := newLeaseRig(t)
	r.setAlive(otherPID, true)
	parent := r.rt.channelCaller.parent
	r.rt.channelCaller.discover = func(context.Context) (map[int]DiscoveredSession, error) {
		return map[int]DiscoveredSession{
			rigPID:   {PID: rigPID, SessionID: "win-1", Tool: "claude"},
			otherPID: {PID: otherPID, SessionID: "win-1", Tool: "claude"},
		}, nil
	}
	r.rt.channelCaller.parent = func(pid int) (int, error) {
		if pid == otherPeer {
			return otherPID, nil
		}
		return parent(pid)
	}
	r.deliver("req-a")
	r.ups("p1", taskPrompt("req-a"))
	if r.state("req-a") != lease.Owned {
		t.Fatalf("state = %s", r.state("req-a"))
	}
	other := func(event, id string, extra ...string) {
		args := map[string]string{"event": event, "session": "win-1", "prompt_id": id}
		for i := 0; i+1 < len(extra); i += 2 {
			args[extra[i]] = extra[i+1]
		}
		if resp := r.call(otherPeer, "lease-hook", args); !resp.OK {
			t.Fatalf("the other process's own hook was refused (it must be accepted, and touch only its own leases): %+v", resp)
		}
	}
	other("interrupt", "p1")
	other("stop", "p1", "last_message", "the other process's words")
	if l := leaseOf(r.rt, "req-a"); l.OwnStopped || l.State != lease.Owned {
		t.Fatalf("the other process settled the lease: %+v", l)
	}
	if resp := r.call(otherPeer, "channel-report", map[string]string{"request_id": "req-a", "result": "forged"}); resp.OK {
		t.Fatal("the other process reported the task")
	}
	if !r.guarded() {
		t.Fatal("guard dropped")
	}
}

// 5. The read-only (strict) guard of a task survives a restart, whatever mode the new bridge starts in.
func TestLeaseReview_StrictGuardSurvivesARestart(t *testing.T) {
	r := newLeaseRig(t)
	r.rt.leases().setBridge(r.c, true, nil)
	r.busy(true)
	r.deliver("req-a")
	rt2 := r.restart() // its bridge is not strict
	resp := rt2.control()(daemonctl.Request{PeerPID: rigPeer, Op: "channel-guarded", Args: map[string]string{"session": "win-1"}})
	if !resp.OK || !strings.Contains(string(resp.Data), `"strict":true`) {
		t.Fatalf("guard after the restart = %+v %s", resp, resp.Data)
	}
}

// 6a. A refusal in a turn the task does not own (the owner's own turn here) never reaches its sender.
func TestLeaseReview_DenialsOnlyReachTheOwningTask(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a") // typed into a busy window: owns no turn
	r.call(rigPeer, "channel-denied", map[string]string{"session": "win-1", "prompt_id": "p0", "what": "Bash: owner-secret-cmd"})
	r.call(rigPeer, "channel-denied", map[string]string{"session": "win-1", "prompt_id": "p0", "what": "Bash: owner-approval-cmd", "approval": "https://portal.example/approvals/a1/"})
	r.report("req-a", "answer a")
	r.stop("p0", "")
	r.busy(false)
	r.sweep(5 * time.Millisecond)
	got := r.c.of("req-a", "done")
	if len(got) != 1 || strings.Contains(got[0], "owner-secret-cmd") || strings.Contains(got[0], "approvals/a1") {
		t.Fatalf("done = %q", got)
	}
	// The task that owns the running turn hears about its own refusals.
	r.deliver("req-b")
	r.ups("p2", taskPrompt("req-b"))
	r.call(rigPeer, "channel-denied", map[string]string{"session": "win-1", "prompt_id": "p2", "what": "Bash: its-own-cmd"})
	r.report("req-b", "answer b")
	r.stop("p2", "")
	if got := r.c.of("req-b", "done"); len(got) != 1 || !strings.Contains(got[0], "its-own-cmd") {
		t.Fatalf("done = %q", got)
	}
}

// 6b. An approval dialog in a turn the task does not own is not told to its sender.
func TestLeaseReview_ApprovalDialogOnlyReachesTheOwningTask(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.z.mu.Lock()
	r.z.live.dialog = true
	r.z.mu.Unlock()
	r.sweep(0)
	for _, s := range r.c.of("req-a", "running") {
		if strings.Contains(s, "approval") {
			t.Fatalf("the owner's dialog was told to the sender: %q", s)
		}
	}
	r.z.mu.Lock()
	r.z.live.dialog = false
	r.z.live.busy = false
	r.z.mu.Unlock()
	r.rt.releaseRequest("req-a")
	r.rt.leases().flush()
	// Owned (typed into an idle window, alone there): its own turn's dialog is told.
	r.deliver("req-b")
	r.ups("p2", taskPrompt("req-b"))
	if r.state("req-b") != lease.Owned {
		t.Fatalf("req-b = %s", r.state("req-b"))
	}
	r.z.mu.Lock()
	r.z.live.dialog = true
	r.z.mu.Unlock()
	r.sweep(0)
	found := false
	for _, s := range r.c.of("req-b", "running") {
		found = found || strings.Contains(s, "approval")
	}
	if !found {
		t.Fatalf("the task's own dialog was not told: %v", r.c.of("req-b", "running"))
	}
}

// 7. The reminder is typed only into an idle, empty input read just before typing; when nothing is typed the lease
// is not counted as reminded and the sender is not told it was.
func TestLeaseReview_ReminderNeedsAnIdleEmptyInput(t *testing.T) {
	r := newLeaseRig(t)
	r.timings(r.rt, time.Millisecond, time.Millisecond)
	r.busy(true)
	r.deliver("req-a")
	r.busy(false)
	r.stop("p1", "")
	r.input("the owner started typing") // after the machine's own idle read
	time.Sleep(5 * time.Millisecond)
	tl := r.rt.leases()
	tl.fire(func(m *lease.Manager) []lease.Effect {
		effs := m.Screen(rigWin(), false, false)
		return append(effs, m.Idle(rigWin(), "", false)...) // the read the machine got said: empty
	})
	tl.flush()
	if n := r.pastes("has no report yet"); n != 0 {
		t.Fatalf("reminder typed over the owner's text (%d)", n)
	}
	if l := leaseOf(r.rt, "req-a"); l.State == lease.Reminded || l.Reminded {
		t.Fatalf("counted as reminded: %+v", l)
	}
	for _, s := range r.c.of("req-a", "running") {
		if strings.Contains(s, "reminded") {
			t.Fatalf("sender told it was reminded: %q", s)
		}
	}
}

// 8. A paste the machine pumps later (here: queued behind another paste) checks the window again: with the owner's
// text in the input nothing is typed and the lease waits; it is typed once the input is empty.
func TestLeaseReview_DeferredPasteRechecksTheWindow(t *testing.T) {
	r := newLeaseRig(t)
	tl := r.rt.leases()
	tl.mu.Lock() // another lease's paste is in flight in the machine (its lock): the next one queues
	tl.applyLocked(func(m *lease.Manager) []lease.Effect {
		return m.Deliver(lease.Delivery{Request: "req-x", Session: "win-1", Window: rigWin(), Agent: lease.Claude, PID: rigPID, ProcStart: 777})
	})
	tl.mu.Unlock()
	r.deliver("req-b")
	if r.pastes("request req-b:") != 0 {
		t.Fatal("typed while another paste was in flight")
	}
	r.input("the owner's new draft")
	tl.fire(func(m *lease.Manager) []lease.Effect { return m.PasteResult("req-x", true) })
	tl.flush()
	if n := r.pastes("request req-b:"); n != 0 {
		t.Fatalf("typed over the owner's draft (%d)", n)
	}
	if l := leaseOf(r.rt, "req-b"); l.State != lease.Pending || l.PasteSent {
		t.Fatalf("lease = %+v", l)
	}
	r.input("")
	time.Sleep(lease.PasteRetryAfter + 50*time.Millisecond)
	r.sweep(0)
	if n := r.pastes("request req-b:"); n != 1 {
		t.Fatalf("typed %d times once the input was empty", n)
	}
}
