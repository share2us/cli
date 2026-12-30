// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 10: one test (or more) per finding, at the wiring level.

// waitPastes waits for the delivery pastes running on their own goroutines, and nothing else (no save).
func (r *leaseRig) waitPastes() {
	tl := r.rt.leases()
	tl.qmu.Lock()
	for tl.pastes > 0 {
		tl.qcond.Wait()
	}
	tl.qmu.Unlock()
}

// ownedTask delivers req into the idle window and starts its own turn (prompt id p1): the lease owns that turn.
func (r *leaseRig) ownedTask(req string) {
	r.t.Helper()
	r.deliver(req)
	r.ups("p1", taskPrompt(req))
	if st := r.state(req); st != lease.Owned {
		r.t.Fatalf("setup: %s is %s, want owned", req, st)
	}
}

func (f *approvalsFake) reported(status, sub string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.reports {
		if r[0] == status && strings.Contains(r[1], sub) {
			return true
		}
	}
	return false
}

// 1a. An approval the guard hook asks for in a typed task's own turn (its proven prompt id) is filed for that request,
// with its sender, and the sender is told it waits on the owner. One asked in another turn (the owner's own) is not.
func TestLeaseReview10_ApprovalIsFiledForTheTypedTaskThatOwnsTheTurn(t *testing.T) {
	r := newLeaseRig(t)
	r.ownedTask("req-a")
	f := &approvalsFake{}
	r.rt.setApprovalBridge(f, nil, keyedDeps())
	check := func(prompt, text string) {
		resp := r.rt.approvalCheck(context.Background(), map[string]string{"session": "win-1", "prompt_id": prompt,
			"tool": "Bash", "text": text, "reason": "guard"})
		var out map[string]string
		if json.Unmarshal(resp.Data, &out) != nil || out["decision"] != "pending" {
			t.Fatalf("approval-check: %s", resp.Data)
		}
	}
	check("p1", "ip -4 addr")
	if len(f.created) != 1 || f.created[0].RequestID != "req-a" || f.created[0].SenderLabel == "" {
		t.Fatalf("filed %+v, want it for req-a with its sender", f.created)
	}
	if !f.reported("running", "Waiting for the target's owner to allow") {
		t.Fatalf("the sender was not told it waits on the owner: %v", f.reports)
	}
	check("p-owner", "ip route")
	if len(f.created) != 2 || f.created[1].RequestID != "" {
		t.Fatalf("an ask in the owner's own turn was filed for %q", f.created[1].RequestID)
	}
}

// 1b. A consent request from inside a typed task's turn (no prompt id: the queued task whose turn began, never owned)
// is filed for that request.
func TestLeaseReview10_ConsentIsFiledForTheTypedTask(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a") // queued behind a running turn: never owned
	r.stop("p0", "")
	r.ups("p9", taskPrompt("req-a")) // its turn begins (round 12: only a begun or owned task is credited)
	f := &consentFake{}
	r.rt.setApprovalBridge(f, nil, keyedDeps())
	resp, ok := r.rt.approvalControl(daemonctl.Request{Op: "consent-request", Args: map[string]string{
		"session": "win-1", "summary": "Add a rule", "details": "d", "expires_minutes": "30"}})
	if !ok || !resp.OK || len(f.asked) != 1 {
		t.Fatalf("request: %+v %+v", resp, f.asked)
	}
	if f.asked[0].RequestID != "req-a" || f.asked[0].SenderLabel == "" {
		t.Fatalf("filed %+v, want it for req-a with its sender", f.asked[0])
	}
	if !f.reported("running", "Waiting for the target's owner to OK") {
		t.Fatalf("the sender was not told it waits on the owner: %v", f.reports)
	}
}

// 1c. A suggested command from a typed task's turn (no prompt id: the lease that owns the window's running turn) is
// filed for that request.
func TestLeaseReview10_SuggestedRunIsFiledForTheTypedTask(t *testing.T) {
	r := newLeaseRig(t)
	fastRun(t)
	r.ownedTask("req-a")
	f := &runFake{st: clicore.ApprovalState{Status: "denied", Kind: "run"}}
	r.rt.setApprovalBridge(f, map[string]AgentRunner{"claude": typedRunner(r.dir)}, keyedDeps())
	resp, ok := r.rt.approvalControl(daemonctl.Request{Op: "run-request", Args: map[string]string{
		"session": "win-1", "command": "ls", "reason": "check it", "expires_minutes": "5"}})
	if !ok || !resp.OK || len(f.asked) != 1 {
		t.Fatalf("request: %+v %+v", resp, f.asked)
	}
	if f.asked[0].RequestID != "req-a" || f.asked[0].SenderLabel == "" {
		t.Fatalf("filed %+v, want it for req-a with its sender", f.asked[0])
	}
	waitFor(t, func() bool { return r.rt.holding.Load() == 0 }) // its watch ends on the denial
}

// 1d. A late approval continues a typed task whose lease already ended: the continuation is typed into the window as
// the same request, and a lease holds it again.
func TestLeaseReview10_LateApprovalContinuesAnEndedTypedTask(t *testing.T) {
	r := newLeaseRig(t)
	old := injectHoldPoll
	injectHoldPoll = time.Millisecond
	t.Cleanup(func() { injectHoldPoll = old })
	r.finishWithReport("req-a", "blocked on an approval")
	f := &approvalsFake{state: clicore.ApprovalState{ID: "appr-9", Status: "approved", Scope: "command", Minutes: 15}, cont: "req-a"}
	r.rt.setApprovalBridge(f, map[string]AgentRunner{"claude": typedRunner(r.dir)}, keyedDeps())
	r.rt.parkApproval("appr-9", "win-1")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		waitFor(t, func() bool { return r.rt.holding.Load() == 0 })
	})
	r.rt.checkParked(ctx, r.rt.approvals().parked["appr-9"])
	waitFor(t, func() bool { return r.pastes("Continue the task from request req-a") == 1 })
	r.rt.leases().flush()
	if st := r.state("req-a"); st == lease.Ended || st == "" || !r.guarded() {
		t.Fatalf("the continuation holds no lease: %s", st)
	}
}

// 2. The delivery returns once the lease exists: a paste that takes long (an uncertain one is watched for up to
// pasteTaskMax) runs on its own goroutine and never holds up the receive loop.
func TestLeaseReview10_DeliveryDoesNotWaitForThePaste(t *testing.T) {
	r := newLeaseRig(t)
	release := make(chan struct{})
	r.z.onPaste = func() { <-release }
	done := make(chan struct{})
	go func() {
		r.rt.handleInject(context.Background(), r.c, typedRunner(r.dir), keyedDeps(),
			signedReq(t, clicore.AgentRequest{ID: "req-a", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "task req-a"}))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("the delivery waited for its paste")
	}
	if on, _, _ := r.rt.leases().guarded("win-1"); !r.rt.leases().known("req-a") || !on {
		t.Fatal("no lease before the paste ended")
	}
	close(release)
	r.waitPastes()
	r.z.onPaste = nil
	r.rt.leases().flush()
	if r.pastes("request req-a:") != 1 || r.z.enters() != 1 {
		t.Fatalf("pastes %d, enters %d", r.pastes("request req-a:"), r.z.enters())
	}
}

// 3a. A task typed into a busy window is only queued: it stays "waiting" (cancellable) until a turn carrying it
// starts, and only then is "running" claimed (once).
func TestLeaseReview10_QueuedTaskClaimsRunningWhenItsTurnStarts(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	if r.z.enters() != 1 {
		t.Fatalf("enters %d", r.z.enters())
	}
	if got := r.c.of("req-a", "running"); len(got) != 0 {
		t.Fatalf("claimed running while it was queued: %q", got)
	}
	r.stop("p0", "")
	r.ups("p9", taskPrompt("req-a"))
	r.ups("p10", taskPrompt("req-a")) // a later prompt naming it claims nothing more
	if got := r.c.of("req-a", "running"); len(got) != 1 {
		t.Fatalf("running = %q, want one claim when its turn started", got)
	}
}

// 3b. A cancel while the task waits in Claude's queue is a cancel of text that never started: the owner is told it
// may still run (its text is not provably in the input), and its turn starting later claims nothing.
func TestLeaseReview10_CancelWhileQueuedTellsTheOwner(t *testing.T) {
	r := newLeaseRig(t)
	n := &lockedNotifier{}
	r.rt.notifier = n
	r.busy(true)
	r.deliver("req-a")
	r.c.cancel("req-a")
	r.sweep(0)
	if st := r.state("req-a"); st != lease.Lingering {
		t.Fatalf("state %s, want lingering", st)
	}
	if !n.has("cancelled by its sender before it started") {
		t.Fatalf("owner not told: %q", n.msgs)
	}
	r.ups("p9", taskPrompt("req-a"))
	if got := r.c.of("req-a", "running"); len(got) != 0 {
		t.Fatalf("a cancelled task claimed running: %q", got)
	}
}

// 3c. ...but when the input still holds exactly the text Share2Us typed, it is cleared and the owner is not asked.
func TestLeaseReview10_CancelWhileQueuedClearsOurExactText(t *testing.T) {
	r := newLeaseRig(t)
	n := &lockedNotifier{}
	r.rt.notifier = n
	r.busy(true)
	r.deliver("req-a")
	r.z.mu.Lock()
	typed := r.z.pasted[0]
	r.z.mu.Unlock()
	r.input(strings.ReplaceAll(typed, "\n", " ")) // still in the input (Claude had not taken it)
	r.c.cancel("req-a")
	r.sweep(0)
	if got := r.inputText(); got != "" {
		t.Fatalf("input = %q, want our text cleared", got)
	}
	if n.has("before it started") {
		t.Fatalf("owner told although the text was cleared: %q", n.msgs)
	}
}

// 3d. A cancel that reaches the server while the task is queued, before any poll saw it: the claim at its turn start
// is refused, and the lease is cancelled then.
func TestLeaseReview10_CancelRacingTheTurnStartCancelsTheLease(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.c.cancel("req-a")
	r.ups("p9", taskPrompt("req-a"))
	r.rt.leases().flush()
	if st := r.state("req-a"); st != lease.Lingering {
		t.Fatalf("state %s, want lingering (cancelled)", st)
	}
}

// 4. The Esc decided for a cancelled task that owned the running turn is sent only while that turn still runs: a turn
// that changed since (the owner's own now), or a screen with no running turn, gets no Esc.
func TestLeaseReview10_EscOnlyIntoTheLeasesOwnRunningTurn(t *testing.T) {
	esc := func(t *testing.T, change func(r *leaseRig)) int {
		r := newLeaseRig(t)
		r.ownedTask("req-a")
		r.busy(true)
		tl := r.rt.leases()
		effs := tl.apply(func(m *lease.Manager) []lease.Effect { return m.Cancel("req-a") })
		var pe *lease.PressEsc
		for _, e := range effs {
			if p, ok := e.(lease.PressEsc); ok {
				pe = &p
			}
		}
		if pe == nil {
			t.Fatalf("setup: no Esc decided: %+v", effs)
		}
		change(r)
		tl.pressEsc(context.Background(), *pe)
		return r.escs()
	}
	if n := esc(t, func(*leaseRig) {}); n != 1 {
		t.Fatalf("its own running turn: %d Esc, want 1", n)
	}
	if n := esc(t, func(r *leaseRig) {
		r.stop("p1", "")
		r.ups("p-owner", "the owner's own prompt")
	}); n != 0 {
		t.Fatalf("the owner's turn got %d Esc", n)
	}
	if n := esc(t, func(r *leaseRig) { r.busy(false) }); n != 0 {
		t.Fatalf("an idle screen got %d Esc", n)
	}
}

// 5a. A reminder holds the session's paste lock while it is typed: a delivery meanwhile is busy.
func TestLeaseReview10_DeliveryIsBusyWhileAReminderIsTyped(t *testing.T) {
	r := newLeaseRig(t)
	r.reminderPending()
	in, release := make(chan struct{}), make(chan struct{})
	r.z.onPaste = func() {
		close(in)
		<-release
	}
	go func() {
		for range 50 { // the window goes idle, then the reminder is due
			time.Sleep(20 * time.Millisecond)
			select {
			case <-in:
				return
			default:
			}
			r.rt.leases().sweep(context.Background())
		}
	}()
	select {
	case <-in:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("the reminder was not typed")
	}
	d := &leaseDelivery{req: clicore.AgentRequest{ID: "req-b", Tool: "claude", TargetSessionID: "win-1"}, client: r.c,
		logf: func(string, ...any) {}, paste: func(context.Context, bool) pasteOutcome {
			t.Error("typed into a reminder")
			return pasteConfirmed
		}}
	got := r.rt.leases().deliver(context.Background(), d, rigPID, false)
	close(release)
	r.rt.leases().flush()
	r.z.onPaste = nil
	if got != deliverBusy {
		t.Fatalf("deliver = %v, want busy while the reminder is typed", got)
	}
}

// 5b. A reminder never types while a task's paste holds the session's lock: it fails (not counted) and is tried later.
func TestLeaseReview10_ReminderWaitsForARunningPaste(t *testing.T) {
	r := newLeaseRig(t)
	r.reminderPending()
	tl := r.rt.leases()
	tl.mu.Lock()
	tl.pasting["win-1"] = "req-x"
	tl.mu.Unlock()
	r.sweep(20 * time.Millisecond)
	tl.mu.Lock()
	delete(tl.pasting, "win-1")
	tl.mu.Unlock()
	if n := r.pastes("has no report yet"); n != 0 {
		t.Fatalf("reminder typed %d times during another paste", n)
	}
	if l := leaseOf(r.rt, "req-a"); l.Reminded || l.State == lease.Reminded {
		t.Fatalf("lease = %+v, want the reminder not counted", l)
	}
}

// 6. A typed task that never proved a turn of its own ends failed once its window has stayed unreadable for the
// bound, with its final status and a word to the owner. An owned one keeps its marker.
func TestLeaseReview10_UnreadableTypedTaskEndsAfterTheBound(t *testing.T) {
	r := newLeaseRig(t)
	n := &lockedNotifier{}
	r.rt.notifier = n
	r.busy(true)
	r.deliver("req-a")
	tl := r.rt.leases()
	tl.mu.Lock()
	tl.m.UnreadableAfter = 30 * time.Millisecond
	tl.mu.Unlock()
	r.z.mu.Lock()
	r.z.sessionsErr = errors.New("zellij: no session")
	r.z.mu.Unlock()
	for range typedDumpFailures {
		r.sweep(0)
	}
	if r.state("req-a") == lease.Ended {
		t.Fatal("ended before the bound")
	}
	time.Sleep(40 * time.Millisecond)
	for range typedDumpFailures {
		r.sweep(0)
	}
	if got := r.c.of("req-a", "failed"); len(got) != 1 || !strings.Contains(got[0], "can no longer be read") {
		t.Fatalf("failed = %q", got)
	}
	// Round 13: it was submitted, so it may still run from Claude's queue: it lingers with its guard until its
	// process exits or its deadline passes.
	if !r.guarded() || r.state("req-a") != lease.Lingering || !n.has("could not read that window") {
		t.Fatalf("guard on %v, state %s, owner told %q", r.guarded(), r.state("req-a"), n.msgs)
	}
	tl.mu.Lock()
	tl.dels["req-a"].deadline = time.Now().Add(-time.Second)
	tl.mu.Unlock()
	r.sweep(0)
	if r.guarded() || r.c.finals("req-a") != 1 {
		t.Fatalf("past its deadline: guard on %v, finals %d", r.guarded(), r.c.finals("req-a"))
	}
}

func TestLeaseReview10_UnreadableOwnedTaskIsKept(t *testing.T) {
	r := newLeaseRig(t)
	r.ownedTask("req-a")
	tl := r.rt.leases()
	tl.mu.Lock()
	tl.m.UnreadableAfter = time.Millisecond
	tl.mu.Unlock()
	r.z.mu.Lock()
	r.z.sessionsErr = errors.New("zellij: no session")
	r.z.mu.Unlock()
	for range 3 * typedDumpFailures {
		r.sweep(time.Millisecond)
	}
	if st := r.state("req-a"); st != lease.Owned || r.c.finals("req-a") != 0 {
		t.Fatalf("an owned task ended: %s", st)
	}
}

// 7. A late follow-up never replaces a final the server has not taken: it is kept beside it and sent after it.
func TestLeaseReview10_LateFollowUpWaitsForItsFinal(t *testing.T) {
	r := newLeaseRig(t)
	shortFinalRetry(t, 5)
	tl := r.rt.leases()
	tl.mu.Lock()
	tl.client = r.c
	tl.mu.Unlock()
	r.c.mu.Lock()
	r.c.down = 1
	r.c.mu.Unlock()
	ctx := context.Background()
	tl.sendFinal(ctx, r.c, "req-a", "failed", "the final", false)
	tl.sendFinal(ctx, r.c, "req-a", "done", "the late answer", true)
	if got := r.c.of("req-a", "done"); len(got) != 0 {
		t.Fatalf("the follow-up went out before its final: %q", got)
	}
	waitFor(t, func() bool {
		time.Sleep(5 * time.Millisecond)
		tl.kickFinals(ctx)
		tl.flush()
		return len(r.c.of("req-a", "done")) == 1
	})
	r.c.mu.Lock()
	defer r.c.mu.Unlock()
	var order []string
	for _, g := range r.c.got {
		if g.id == "req-a" {
			order = append(order, g.status+":"+g.text)
		}
	}
	if len(order) != 2 || order[0] != "failed:the final" || order[1] != "done:the late answer" {
		t.Fatalf("sent %q, want the final then the follow-up", order)
	}
}
