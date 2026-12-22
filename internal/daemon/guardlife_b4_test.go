// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// B4: a result notice the window never collects must not keep the session busy.
func TestUncollectedNoticeDoesNotBlockTheSession(t *testing.T) {
	h := newChannelHub()
	h.poll("s1", 123) // the channel was listening
	if !h.notice("s1", ChannelDelivery{RequestID: "sent-1", Prompt: "done"}) {
		t.Fatal("notice not queued for a listening channel")
	}
	// The window stops polling; a task typed into the session later must still get in.
	if _, _, ok := h.beginTyped("s1", ChannelDelivery{RequestID: "typed-1"}); !ok {
		t.Fatal("an uncollected result notice blocked a typed task")
	}
	h.turnEnded("s1")
	if _, _, ok := h.deliver("s1", ChannelDelivery{RequestID: "chan-1"}); !ok {
		t.Fatal("an uncollected result notice blocked a channel task")
	}
	// A queued task still occupies it.
	if _, _, ok := h.beginTyped("s1", ChannelDelivery{RequestID: "typed-2"}); ok {
		t.Fatal("a typed task entered beside a queued channel task")
	}
}

func TestUncollectedNoticesAreBounded(t *testing.T) {
	h := newChannelHub()
	h.poll("s1", 123)
	for i := 0; i < 3*maxQueuedNotices; i++ {
		h.notice("s1", ChannelDelivery{RequestID: fmt.Sprintf("r%d", i)})
	}
	h.mu.Lock()
	n := len(h.queue["s1"])
	last := h.queue["s1"][n-1].RequestID
	h.mu.Unlock()
	if n != maxQueuedNotices || last != fmt.Sprintf("r%d", 3*maxQueuedNotices-1) {
		t.Fatalf("queue holds %d notices (last %s), want the newest %d", n, last, maxQueuedNotices)
	}
}

// B4: a typed request whose paste was never confirmed, then ended by the daemon (released here), must drop the
// typed-guard marker and tell the sender why, as the confirmed path does. It used to leave the marker behind, so
// every later tool call in that window was blocked until the orphan sweep, and the sender heard "a later owner turn".
func TestEndedUnverifiedPasteDropsTheTypedGuard(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := unverifiedRecheck
	unverifiedRecheck = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { unverifiedRecheck = old })
	screens := []string{"│ ❯  │", "│ ❯ owner text [Pasted text +3 lines] │"}
	for i := 0; i < stuckAfterChecks+1; i++ {
		screens = append(screens, "│ ❯ owner text [Pasted text +3 lines] │")
	}
	runtime, _, dir := typedRuntime(t, screens...)
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-end", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "remote text"}))
	waitForReport(t, c, "waiting", "Stuck: input not clean")
	if got := TypedGuardRequest("win-1"); got != "req-end" {
		t.Fatalf("typed guard marker = %q before the release", got)
	}
	if !runtime.hub().Release("req-end") {
		t.Fatal("release refused")
	}
	waitForReport(t, c, "failed", "")
	for _, r := range c.reportsSnapshot() {
		if r[0] == "failed" && strings.Contains(r[1], "later owner turn") {
			t.Fatalf("sender told %q, not the release", r[1])
		}
	}
	waitFor(t, func() bool { return TypedGuardRequest("win-1") == "" })
}

// B4: a cancelled typed turn the Escape can't reach keeps running, so it must stay guarded until it ends. The guard
// used to be lifted first, leaving the cancelled task running with no guard at all.
func TestCancelledTurnThatCannotBeInterruptedStaysGuarded(t *testing.T) {
	runtime, z, c := startTyped(t, "req-unreachable")
	z.mu.Lock()
	z.escErr = errors.New("pane gone")
	z.mu.Unlock()
	if !BindTypedPromptID("win-1", "[Share2Us] from device laptop, request req-unreachable: ...", "prompt-1") {
		t.Fatal("could not bind the prompt")
	}
	c.cancel.Store(true)
	time.Sleep(80 * time.Millisecond)
	if active, _ := runtime.hub().guarded("win-1"); !active {
		t.Fatal("guard lifted from a cancelled turn that is still running")
	}
	if got := TypedGuardRequest("win-1"); got != "req-unreachable" {
		t.Fatalf("typed guard marker = %q while the cancelled turn still runs", got)
	}
	// The turn ends by itself: now the guard goes.
	runtime.hub().turnEnded("win-1")
	waitIdle(t, runtime)
	if active, _ := runtime.hub().guarded("win-1"); active {
		t.Fatal("guard kept after the cancelled turn ended")
	}
	if got := TypedGuardRequest("win-1"); got != "" {
		t.Fatalf("typed guard marker %q left after the turn ended", got)
	}
}

// Review of #204: a cancelled hop that had not started when watching stopped (the daemon stopping) may still be
// submitted, so its typed guard is kept.
func TestCancelWatchStoppedBeforeStartKeepsTheGuard(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := BeginTypedGuard("win-9", "req-q", 123); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rt := &Runtime{}
	if rt.interruptTypedTurn(ctx, keyedDeps(), "win-9", "req-q", "", "") {
		t.Fatal("an unstarted hop was reported over when watching stopped")
	}
	if got := TypedGuardRequest("win-9"); got != "req-q" {
		t.Fatalf("typed guard marker = %q, want it kept", got)
	}
}

// Review rounds 2-3 of #204: a typed task past its deadline is reported failed but stays guarded until its turn
// ends, then drops its typed-guard marker.
func TestTypedTaskPastItsDeadlineDropsTheTypedGuard(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fastPolls(t)
	screens := []string{"│ ❯  │", "│ ❯ [Pasted text #1 +3 lines] │"}
	for i := 0; i < 2000; i++ {
		screens = append(screens, "│ ❯  │\nesc to interrupt")
	}
	runtime, z, dir := typedRuntime(t, screens...)
	c := &flipClient{fakeAgentClient: fakeAgentClient{reportNotify: make(chan struct{}, 8)}}
	created := time.Now().Add(-injectHoldMax + 1500*time.Millisecond).UTC().Format(time.RFC3339)
	runtime.handleInject(context.Background(), c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-late", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "x", CreatedAt: created}))
	waitForReport(t, &c.fakeAgentClient, "running", "")
	waitForReport(t, &c.fakeAgentClient, "failed", "did not finish")
	// The turn now asks its owner to approve a step: no "running" status after the final "failed".
	z.mu.Lock()
	z.screens = repeat(claudeFixture("Do you want to run this command?\n│ ❯ 1. Yes │"), 2000)
	z.mu.Unlock()
	// Still working on the remote task: the guard stays until the turn ends.
	time.Sleep(80 * time.Millisecond)
	if active, _ := runtime.hub().guarded("win-1"); !active || TypedGuardRequest("win-1") != "req-late" {
		t.Fatal("guard lifted by the deadline while the turn still runs")
	}
	runtime.hub().turnEnded("win-1")
	waitFor(t, func() bool { return TypedGuardRequest("win-1") == "" })
	reports := c.reportsSnapshot()
	if last := reports[len(reports)-1]; last[0] != "failed" {
		t.Fatalf("reported after the final failure: %v", reports)
	}
}

// unverifiedEnter delivers a typed hop whose Enter reports an error (so it may or may not have reached the window),
// created so that its deadline passes in about a second. screens follow the paste.
func unverifiedEnter(t *testing.T, id string, after ...string) (*Runtime, *flipClient) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fastPolls(t)
	old := unverifiedRecheck
	unverifiedRecheck = []time.Duration{5 * time.Millisecond}
	oldHold := injectHoldPoll
	injectHoldPoll = 5 * time.Millisecond
	t.Cleanup(func() { unverifiedRecheck, injectHoldPoll = old, oldHold })
	screens := append([]string{"│ ❯  │", "│ ❯ [Pasted text #1 +3 lines] │"}, after...)
	runtime, z, dir := typedRuntime(t, screens...)
	z.enterErr = errors.New("send-keys: broken pipe")
	c := &flipClient{fakeAgentClient: fakeAgentClient{reportNotify: make(chan struct{}, 64)}}
	created := time.Now().Add(-injectHoldMax + 1500*time.Millisecond).UTC().Format(time.RFC3339)
	runtime.handleInject(context.Background(), c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: id, Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "x", CreatedAt: created}))
	return runtime, c
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// Review round 4 of #204: an uncertain Enter whose text still waits in the input at the deadline never ran: it ends
// (guard lifted, "not submitted"), instead of staying read-only for good.
func TestUnsubmittedPasteEndsAtTheDeadline(t *testing.T) {
	runtime, c := unverifiedEnter(t, "req-unsub", repeat("│ ❯ [Pasted text #1 +3 lines] │", 5000)...)
	waitForReport(t, &c.fakeAgentClient, "failed", "not submitted or cleared")
	waitFor(t, func() bool { return TypedGuardRequest("win-1") == "" })
	if active, _ := runtime.hub().guarded("win-1"); active {
		t.Fatal("an unsubmitted paste kept the session guarded")
	}
}

// Review round 4 of #204: once an uncertain turn is reported failed past its deadline, nothing else is reported, and
// a cleared input ends it instead of queueing the task again.
func TestExpiredUncertainTurnReportsNothingMore(t *testing.T) {
	runtime, c := unverifiedEnter(t, "req-exp", repeat("│ ❯  │\nesc to interrupt", 20000)...)
	waitForReport(t, &c.fakeAgentClient, "failed", "stays read-only")
	// The turn ends and the input is empty.
	z := runtime.zellij.(*fakeZellij)
	z.mu.Lock()
	z.screens = repeat(claudeFixture("│ ❯  │"), 5000)
	z.mu.Unlock()
	waitFor(t, func() bool { return TypedGuardRequest("win-1") == "" })
	time.Sleep(50 * time.Millisecond)
	reports := c.reportsSnapshot()
	for i, r := range reports {
		if r[0] == "failed" {
			if rest := reports[i+1:]; len(rest) != 0 {
				t.Fatalf("reported after the final failure: %v", rest)
			}
			break
		}
	}
	if active, _ := runtime.hub().guarded("win-1"); active {
		t.Fatal("still guarded after the input cleared")
	}
	waitIdle(t, runtime)
}

// Review round 5 of #204: an uncertain-Enter turn showing an approval dialog at the deadline may be running the task,
// so it keeps its guard.
func TestUncertainTurnInADialogKeepsItsGuardPastTheDeadline(t *testing.T) {
	runtime, c := unverifiedEnter(t, "req-dlg", repeat("Do you want to run this command?\n│ ❯ 1. Yes │", 20000)...)
	waitForReport(t, &c.fakeAgentClient, "failed", "stays read-only")
	time.Sleep(50 * time.Millisecond)
	if active, _ := runtime.hub().guarded("win-1"); !active || TypedGuardRequest("win-1") != "req-dlg" {
		t.Fatal("the deadline lifted the guard of a turn waiting on a dialog")
	}
	runtime.hub().turnEnded("win-1")
	waitFor(t, func() bool { return TypedGuardRequest("win-1") == "" })
}

// Review round 5 of #204: a paste Share2Us never submitted, but the owner did (the screen is busy), keeps its guard
// at the deadline.
func TestOwnerSubmittedPasteKeepsItsGuardPastTheDeadline(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fastPolls(t)
	old, oldHold := unverifiedRecheck, injectHoldPoll
	unverifiedRecheck, injectHoldPoll = []time.Duration{5 * time.Millisecond}, 5*time.Millisecond
	t.Cleanup(func() { unverifiedRecheck, injectHoldPoll = old, oldHold })
	screens := []string{"│ ❯  │", "│ ❯ owner text [Pasted text +3 lines] │"}
	screens = append(screens, repeat("│ ❯  │\nesc to interrupt", 20000)...)
	runtime, z, dir := typedRuntime(t, screens...)
	c := &flipClient{fakeAgentClient: fakeAgentClient{reportNotify: make(chan struct{}, 64)}}
	created := time.Now().Add(-injectHoldMax + 1500*time.Millisecond).UTC().Format(time.RFC3339)
	runtime.handleInject(context.Background(), c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-own", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "x", CreatedAt: created}))
	waitForReport(t, &c.fakeAgentClient, "failed", "stays read-only")
	if z.enters() != 0 {
		t.Fatal("Share2Us pressed Enter on someone else's input")
	}
	if active, _ := runtime.hub().guarded("win-1"); !active || TypedGuardRequest("win-1") != "req-own" {
		t.Fatal("the deadline lifted the guard of a turn the owner submitted")
	}
	runtime.hub().turnEnded("win-1")
	waitFor(t, func() bool { return TypedGuardRequest("win-1") == "" })
}

// Review round 5 of #204: past the deadline, a window that can no longer be read and whose prompt never started a turn
// ends the hop (quietly), instead of keeping the session read-only for good.
func TestExpiredUncertainTurnEndsWhenItsWindowIsGone(t *testing.T) {
	runtime, c := unverifiedEnter(t, "req-gone", repeat("│ ❯  │\nesc to interrupt", 20000)...)
	waitForReport(t, &c.fakeAgentClient, "failed", "stays read-only")
	z := runtime.zellij.(*fakeZellij)
	z.mu.Lock()
	z.screens = nil // every later read fails
	z.mu.Unlock()
	waitFor(t, func() bool { return TypedGuardRequest("win-1") == "" })
	if active, _ := runtime.hub().guarded("win-1"); active {
		t.Fatal("still guarded after its window went away")
	}
	reports := c.reportsSnapshot()
	if last := reports[len(reports)-1]; last[0] != "failed" || !strings.Contains(last[1], "stays read-only") {
		t.Fatalf("reported after the final failure: %v", reports)
	}
	waitIdle(t, runtime)
}
