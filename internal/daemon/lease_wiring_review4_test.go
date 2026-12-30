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

// PR #223 review round 4: one test (or more) per finding, at the wiring level.

// hookWhileTheWorkerWaits sends a UPS hook for req's prompt while the event worker is held, runs during() before the
// worker goes on, and waits for it.
func (r *leaseRig) hookWhileTheWorkerWaits(req string, during func()) {
	r.t.Helper()
	tl := r.rt.leases()
	release := make(chan struct{})
	tl.post(func() { <-release })
	resp := r.rt.control()(daemonctl.Request{PeerPID: rigPeer, Op: "lease-hook",
		Args: map[string]string{"event": "user-prompt-submit", "session": "win-1", "prompt_id": "p1", "prompt": taskPrompt(req)}})
	if !resp.OK {
		r.t.Fatalf("refused: %+v", resp)
	}
	if during != nil {
		during()
	}
	close(release)
	tl.flush()
}

// freshDiscovery makes the caller cache hold a fresh discovery with exactly these sessions.
func (r *leaseRig) freshDiscovery(sessions map[int]DiscoveredSession) {
	v := &r.rt.channelCaller
	v.mu.Lock()
	v.known, v.sessions, v.sessionsAt = nil, sessions, time.Now()
	v.mu.Unlock()
}

// 1. A Claude process started after the last discovery (still fresh) is not in it: that miss is no denial. The
// worker discovers again and the hook's event reaches its window.
func TestLeaseReview4_ClaudeStartedSinceTheLastDiscovery(t *testing.T) {
	r := newLeaseRig(t)
	r.deliver("req-a")
	r.freshDiscovery(map[int]DiscoveredSession{})
	r.hookWhileTheWorkerWaits("req-a", nil)
	if got := r.state("req-a"); got != lease.Owned {
		t.Fatalf("state = %s, want owned (the hook was dropped on a stale miss)", got)
	}
}

// fakeCodex makes codexSessionLookup answer for pid (and counts every lookup).
func fakeCodex(t *testing.T, codexPID int) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	old := codexSessionLookup
	codexSessionLookup = func(pid int) (DiscoveredSession, bool) {
		n.Add(1)
		if pid == codexPID {
			return DiscoveredSession{PID: pid, SessionID: "codex-1", Tool: "codex"}, true
		}
		return DiscoveredSession{}, false
	}
	t.Cleanup(func() { codexSessionLookup = old })
	return &n
}

// 2a. The reply path never asks whether a process is a Codex session (that can run lsof): with a fresh discovery or
// none, the lookups happen in the worker only.
func TestLeaseReview4_ReplyPathNeverLooksUpCodex(t *testing.T) {
	for _, warm := range []bool{true, false} {
		r := newLeaseRig(t)
		r.deliver("req-a")
		if warm {
			r.freshDiscovery(map[int]DiscoveredSession{rigPID: {PID: rigPID, SessionID: "win-1", Tool: "claude"}})
		} else {
			r.freshDiscovery(nil)
		}
		n := fakeCodex(t, -1)
		var onReply int32
		r.hookWhileTheWorkerWaits("req-a", func() { onReply = n.Load() })
		if onReply != 0 {
			t.Fatalf("warm=%v: %d Codex lookups on the reply path", warm, onReply)
		}
		if got := r.state("req-a"); got != lease.Owned {
			t.Fatalf("warm=%v: state = %s", warm, got)
		}
	}
}

// 2b. A Codex session nearer to the hook than the Claude process never claims the Claude window: the reply path
// cannot see it, the worker can.
func TestLeaseReview4_NestedCodexNeverClaimsTheParentWindow(t *testing.T) {
	for _, warm := range []bool{true, false} {
		r := newLeaseRig(t)
		r.deliver("req-a")
		if warm {
			r.freshDiscovery(map[int]DiscoveredSession{rigPID: {PID: rigPID, SessionID: "win-1", Tool: "claude"}})
		} else {
			r.freshDiscovery(nil)
		}
		fakeCodex(t, rigPeer)
		r.hookWhileTheWorkerWaits("req-a", nil)
		if got := r.state("req-a"); got == lease.Owned {
			t.Fatalf("warm=%v: a nested Codex session's hook claimed the Claude window", warm)
		}
	}
}

// 3. A status runs after its lease may be pruned: it carries the lease facts from when it was created.
func TestLeaseReview4_StatusOutlivesItsPrunedLease(t *testing.T) {
	r := newLeaseRig(t)
	r.queueBehindAPaste()
	slots := r.typedSlots()
	r.deliver("req-b") // queued: never typed
	tl := r.rt.leases()
	tl.mu.Lock()
	effs := tl.applyLocked(func(m *lease.Manager) []lease.Effect { return m.Cancel("req-b") })
	tl.m.Prune() // gone before the worker runs its status
	_, still := tl.m.Get("req-b")
	tl.mu.Unlock()
	if still {
		t.Fatal("setup: the lease was not pruned")
	}
	for _, e := range effs {
		if s, ok := e.(lease.SendStatus); ok {
			tl.sendStatus(context.Background(), s)
		}
	}
	hops, err := LoadHops(50)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, h := range hops {
		if h.RequestID == "req-b" && h.Status == "cancelled" {
			found = true
			if h.Target != "win-1" || h.RanIn != "win-1" {
				t.Fatalf("hop = %+v", h)
			}
		}
	}
	if !found {
		t.Fatal("no cancelled hop recorded")
	}
	if got := r.typedSlots(); got != slots {
		t.Fatalf("slots = %d, want %d (refunded)", got, slots)
	}
}

// shortFinalRetry makes the final-status retries fast for a test.
func shortFinalRetry(t *testing.T, attempts int) {
	t.Helper()
	oldBase, oldMax, oldN := finalRetryBase, finalRetryMax, finalMaxAttempts
	finalRetryBase, finalRetryMax, finalMaxAttempts = time.Millisecond, 4*time.Millisecond, attempts
	t.Cleanup(func() { finalRetryBase, finalRetryMax, finalMaxAttempts = oldBase, oldMax, oldN })
}

// finishWithReport delivers req into a busy window, reports it and ends its turn: done.
func (r *leaseRig) finishWithReport(req, text string) {
	r.t.Helper()
	r.busy(true)
	r.deliver(req)
	r.report(req, text)
	r.stop("p0", "")
	r.busy(false)
	r.sweep(5 * time.Millisecond)
	if st := r.state(req); st != lease.Ended && st != "" { // "": ended and already pruned
		r.t.Fatalf("setup: %s is %s", req, st)
	}
}

// 4a. A final status the server did not take is sent again (bounded backoff) until it is.
func TestLeaseReview4_FailedFinalIsSentAgain(t *testing.T) {
	r := newLeaseRig(t)
	shortFinalRetry(t, 12)
	r.c.mu.Lock()
	r.c.down = 2
	r.c.mu.Unlock()
	r.finishWithReport("req-a", "the answer")
	for i := 0; i < 50 && r.c.finals("req-a") == 0; i++ {
		r.sweep(5 * time.Millisecond)
	}
	if got := r.c.of("req-a", "done"); len(got) != 1 || !strings.Contains(got[0], "the answer") {
		t.Fatalf("done = %q (lost %d)", got, r.c.lost)
	}
	for i := 0; i < 5; i++ {
		r.sweep(5 * time.Millisecond)
	}
	if r.c.finals("req-a") != 1 {
		t.Fatal("sent again after the server took it")
	}
}

// 4b. The retries are bounded.
func TestLeaseReview4_FinalRetriesAreBounded(t *testing.T) {
	r := newLeaseRig(t)
	shortFinalRetry(t, 3)
	r.c.mu.Lock()
	r.c.down = -1
	r.c.mu.Unlock()
	r.finishWithReport("req-a", "the answer")
	for i := 0; i < 40; i++ {
		r.sweep(5 * time.Millisecond)
	}
	r.c.mu.Lock()
	lost := r.c.lost
	r.c.mu.Unlock()
	if lost != 3 {
		t.Fatalf("sent %d times, want 3", lost)
	}
}

// 4c. A final not yet taken when the daemon restarts is sent by the next one.
func TestLeaseReview4_UnsentFinalSurvivesARestart(t *testing.T) {
	r := newLeaseRig(t)
	oldBase := finalRetryBase
	finalRetryBase = time.Hour // the first daemon does not get to retry
	t.Cleanup(func() { finalRetryBase = oldBase })
	r.c.mu.Lock()
	r.c.down = 1
	r.c.mu.Unlock()
	r.finishWithReport("req-a", "the answer")
	if r.c.finals("req-a") != 0 {
		t.Fatal("setup: the first send went through")
	}
	finalRetryBase = time.Millisecond
	rt2 := r.restart()
	time.Sleep(5 * time.Millisecond)
	for i := 0; i < 20 && r.c.finals("req-a") == 0; i++ {
		rt2.leases().sweep(context.Background())
		rt2.leases().flush()
		time.Sleep(2 * time.Millisecond)
	}
	if got := r.c.of("req-a", "done"); len(got) != 1 || !strings.Contains(got[0], "the answer") {
		t.Fatalf("done after the restart = %q", got)
	}
}

// 4d. An ended request handed over again gets its stored final again; nothing is typed, and no lease holds it.
func TestLeaseReview4_EndedRequestHandedOverAgainGetsItsFinalAgain(t *testing.T) {
	r := newLeaseRig(t)
	r.finishWithReport("req-a", "the answer")
	if r.c.finals("req-a") != 1 {
		t.Fatal("setup: no final")
	}
	if r.rt.leases().holds("req-a") {
		t.Fatal("an ended lease still holds its request")
	}
	pasted := r.pastes("request req-a:")
	r.handOver(r.rt, "req-a")
	if got := r.c.of("req-a", "done"); len(got) != 2 || got[1] != got[0] {
		t.Fatalf("done = %q", got)
	}
	if r.pastes("request req-a:") != pasted {
		t.Fatal("typed again")
	}
}

// 5. A queued (deferred) paste checks the binding again: typed delivery turned off, or the binding gone, ends the
// lease as not started (one final status, slot refunded) and types nothing.
func TestLeaseReview4_DeferredPasteEndsWhenTypedDeliveryIsOff(t *testing.T) {
	for _, gone := range []bool{false, true} {
		r := newLeaseRig(t)
		r.queueBehindAPaste()
		slots := r.typedSlots()
		r.deliver("req-b")
		if gone {
			if err := saveBindings(nil); err != nil {
				t.Fatal(err)
			}
		} else if _, err := SetTypedDelivery(r.dir, false); err != nil {
			t.Fatal(err)
		}
		tl := r.rt.leases()
		tl.fire(func(m *lease.Manager) []lease.Effect { return m.PasteResult("req-x", true) })
		tl.flush()
		want := "turned off"
		if gone {
			want = "no longer bound"
		}
		if got := r.c.of("req-b", "failed"); len(got) != 1 || !strings.Contains(got[0], want) {
			t.Fatalf("gone=%v: failed = %q", gone, got)
		}
		if r.pastes("request req-b:") != 0 || r.state("req-b") != lease.Ended {
			t.Fatalf("gone=%v: typed, or state %s", gone, r.state("req-b"))
		}
		if got := r.typedSlots(); got != slots {
			t.Fatalf("gone=%v: slots = %d, want %d", gone, got, slots)
		}
		r.sweep(0)
		if r.c.finals("req-b") != 1 {
			t.Fatal("a second final status")
		}
	}
}

// 6a. The owner accepted the remembered suggestion with Tab: the same text is now a real draft. It is probed again
// right before a reminder would be typed, and the reminder never types over it.
func TestLeaseReview4_AcceptedSuggestionIsNeverTypedOver(t *testing.T) {
	r := newLeaseRig(t)
	old := suggestionProbeWait
	suggestionProbeWait = time.Millisecond
	t.Cleanup(func() { suggestionProbeWait = old })
	r.timings(r.rt, time.Millisecond, 10*time.Millisecond)
	r.busy(true)
	r.deliver("req-a")
	r.busy(false)
	r.stop("p1", "")
	const text = `Try "fix typecheck errors"`
	r.input(text) // a real draft now (accepted), the same text as the suggestion remembered below
	r.rt.typedBlockMu.Lock()
	r.rt.suggestionKnown = map[string]string{"win-1": text}
	r.rt.inputSeen = map[string]string{"win-1": text}
	r.rt.typedBlockMu.Unlock()
	for i := 0; i < 4; i++ {
		r.sweep(20 * time.Millisecond)
	}
	if n := r.pastes("has no report yet"); n != 0 || r.inputText() != text {
		t.Fatalf("reminders typed %d, input %q", n, r.inputText())
	}
}

// 6b. A remembered suggestion is forgotten as soon as the input holds something else or nothing.
func TestLeaseReview4_SuggestionIsForgottenWhenTheInputChanges(t *testing.T) {
	r := newLeaseRig(t)
	known := func() string {
		r.rt.typedBlockMu.Lock()
		defer r.rt.typedBlockMu.Unlock()
		return r.rt.suggestionKnown["win-1"]
	}
	remember := func(text string) {
		r.rt.typedBlockMu.Lock()
		r.rt.suggestionKnown = map[string]string{"win-1": text}
		r.rt.typedBlockMu.Unlock()
	}
	ctx := context.Background()
	remember("old suggestion")
	r.input("something else")
	screen, _ := r.z.Dump(ctx, "", "")
	if r.rt.inputIsSuggestion(ctx, r.z, resolvedZellijPane{}, "win-1", screen, false, false) || known() != "" {
		t.Fatalf("a changed input kept the old answer: %q", known())
	}
	r.input("")
	r.busy(true)
	r.deliver("req-a") // a lease, so the sweep reads the window
	r.busy(false)
	remember("old suggestion")
	r.sweep(0)
	if known() != "" {
		t.Fatalf("an empty input kept the old answer: %q", known())
	}
}

// 4e. An ended lease (kept until the next prune) no longer holds its request: a hand-over goes to the resend path.
func TestLeaseReview4_EndedLeaseNoLongerHolds(t *testing.T) {
	r := newLeaseRig(t)
	r.queueBehindAPaste()
	r.deliver("req-b")
	tl := r.rt.leases()
	tl.fire(func(m *lease.Manager) []lease.Effect { return m.Cancel("req-b") })
	tl.flush()
	if r.state("req-b") != lease.Ended {
		t.Fatalf("setup: state %s", r.state("req-b"))
	}
	if tl.holds("req-b") {
		t.Fatal("an ended lease still holds its request")
	}
}

// 4f. Should a hand-over of an ended request still reach deliver (it raced the resend check), deliver drops it
// (nothing typed) and sends its stored final again, whether the ended lease is still kept or already pruned.
func TestLeaseReview4_DeliverOfAnEndedRequestIsDropped(t *testing.T) {
	for _, pruned := range []bool{false, true} {
		r := newLeaseRig(t)
		r.queueBehindAPaste()
		r.deliver("req-b")
		tl := r.rt.leases()
		tl.fire(func(m *lease.Manager) []lease.Effect { return m.Deadline("req-b") })
		tl.flush()
		if r.c.finals("req-b") != 1 {
			t.Fatalf("pruned=%v: setup: no final", pruned)
		}
		if pruned {
			tl.mu.Lock()
			tl.m.Forget("req-b")
			tl.mu.Unlock()
		}
		d := &leaseDelivery{req: clicore.AgentRequest{ID: "req-b", Tool: "claude", TargetSessionID: "win-1"}, client: r.c,
			logf: func(string, ...any) {}, paste: func(context.Context, bool) pasteOutcome {
				t.Fatal("typed an ended request")
				return pasteConfirmed
			}}
		if got := tl.deliver(context.Background(), d, rigPID, false); got != deliverDropped {
			t.Fatalf("pruned=%v: deliver = %v, want dropped", pruned, got)
		}
		tl.flush()
		if got := r.c.of("req-b", "failed"); len(got) != 2 {
			t.Fatalf("pruned=%v: failed = %q, want the final sent again", pruned, got)
		}
	}
}
