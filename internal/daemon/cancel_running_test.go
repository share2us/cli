// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// flipClient reports "cancelled" once cancel is set (the portal's Cancel on a running task).
type flipClient struct {
	fakeAgentClient
	cancel atomic.Bool
}

func (c *flipClient) AgentInjectStatus(context.Context, string) (clicore.AgentInjectState, error) {
	if c.cancel.Load() {
		return clicore.AgentInjectState{Status: "cancelled"}, nil
	}
	return clicore.AgentInjectState{Status: "running"}, nil
}

func fastPolls(t *testing.T) {
	oldA, oldC, oldS := approvalPoll, cancelPoll, startPoll
	approvalPoll, cancelPoll, startPoll = 5*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { approvalPoll, cancelPoll, startPoll = oldA, oldC, oldS })
}

func noFinalReport(t *testing.T, c *fakeAgentClient) {
	t.Helper()
	for _, r := range c.reportsSnapshot() {
		if r[0] == "done" || r[0] == "failed" {
			t.Fatalf("a cancelled task was reported %q: %v", r[0], r)
		}
	}
}

func escapes(z *fakeZellij) int {
	z.mu.Lock()
	defer z.mu.Unlock()
	n := 0
	for _, k := range z.keys {
		if k == "Esc" {
			n++
		}
	}
	return n
}

// startTyped delivers a typed hop and waits until it reports "running".
func startTyped(t *testing.T, id string) (*Runtime, *fakeZellij, *flipClient) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fastPolls(t)
	runtime, z, dir := typedRuntime(t, "│ ❯  │", "│ ❯ [Pasted text #1 +3 lines] │")
	c := &flipClient{fakeAgentClient: fakeAgentClient{reportNotify: make(chan struct{}, 8)}}
	runtime.handleInject(context.Background(), c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: id, Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "a long refactor"}))
	waitForReport(t, &c.fakeAgentClient, "running", "")
	return runtime, z, c
}

// Cancelling a typed hop whose turn is running interrupts it with one Escape, reports nothing.
func TestCancelInterruptsARunningTypedTurn(t *testing.T) {
	runtime, z, c := startTyped(t, "req-stop")
	if !BindTypedPromptID("win-1", "[Share2Us] from device laptop, request req-stop: ...", "prompt-1") {
		t.Fatal("could not bind the prompt (the window's hook)")
	}
	c.cancel.Store(true)
	waitIdle(t, runtime)
	if n := escapes(z); n != 1 {
		t.Fatalf("want exactly one Escape, got %d (keys %v)", n, z.keys)
	}
	noFinalReport(t, &c.fakeAgentClient)
}

// A cancelled hop still queued behind the owner's own turn is not interrupted early (that
// would stop the owner's turn); it is interrupted the moment it starts.
func TestCancelOfAQueuedHopWaitsForItsOwnTurn(t *testing.T) {
	runtime, z, c := startTyped(t, "req-queued")
	c.cancel.Store(true)
	time.Sleep(60 * time.Millisecond)
	if n := escapes(z); n != 0 {
		t.Fatalf("pressed Escape during the owner's turn (%d)", n)
	}
	// While it waits, the window's hooks refuse the hop's tools whatever the daemon (which let go) answers.
	if !TypedHopCancelled("win-1") {
		t.Fatal("the cancelled hop was not marked for the window's hooks")
	}
	if !BindTypedPromptID("win-1", "[Share2Us] from device laptop, request req-queued: ...", "prompt-2") {
		t.Fatal("could not bind the prompt")
	}
	waitIdle(t, runtime)
	deadline := time.Now().Add(2 * time.Second)
	for escapes(z) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := escapes(z); n != 1 {
		t.Fatalf("want one Escape once the hop started, got %d", n)
	}
	noFinalReport(t, &c.fakeAgentClient)
}

// blockingRunner runs until its context is cancelled, like a long agent turn.
type blockingRunner struct{ stopped atomic.Bool }

func (b *blockingRunner) Tool() string { return "claude" }
func (b *blockingRunner) Discover(context.Context) ([]DiscoveredSession, error) {
	return nil, nil
}
func (b *blockingRunner) Run(ctx context.Context, _, _, _ string) (string, error) {
	select {
	case <-ctx.Done():
		b.stopped.Store(true)
		return "", ctx.Err()
	case <-time.After(5 * time.Second):
		return "finished anyway", nil
	}
}

// Cancelling a headless run stops the agent process and reports nothing.
func TestCancelStopsAHeadlessRun(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fastPolls(t)
	c := &flipClient{fakeAgentClient: fakeAgentClient{reportNotify: make(chan struct{}, 8)}}
	runner := &blockingRunner{}
	go func() { time.Sleep(30 * time.Millisecond); c.cancel.Store(true) }()
	start := time.Now()
	rt().runHeadless(context.Background(), c, runner, keyedDeps(),
		clicore.AgentRequest{ID: "req-headless", Tool: "claude", TargetSessionID: "s1"}, "shown", "prompt", "Leo", t.TempDir(), 0)
	if !runner.stopped.Load() || time.Since(start) > 3*time.Second {
		t.Fatalf("the run was not stopped (stopped=%v after %s)", runner.stopped.Load(), time.Since(start))
	}
	noFinalReport(t, &c.fakeAgentClient)
}
