// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
// A cancelled hop that leaves Claude's queue unrun is let go without any Escape (its text, if sent again, is
// refused at its prompt hook).
func TestCancelledHopLeavingTheQueueIsLetGo(t *testing.T) {
	runtime, z, c := startTyped(t, "req-queued")
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	hop := `[Share2Us] from device laptop, request req-queued:\n\nwork`
	write := func(lines ...string) { _ = os.WriteFile(tr, []byte(strings.Join(lines, "\n")+"\n"), 0o600) }
	owner := `{"type":"user","promptId":"P","message":{"role":"user","content":"owner work"}}`
	write(owner, `{"type":"queue-operation","operation":"enqueue","content":"`+hop+`"}`)
	ClaudeHopSubmitted("win-1", "[Share2Us] from device laptop, request req-queued:\n\nwork", tr)
	c.cancel.Store(true)
	time.Sleep(60 * time.Millisecond)
	if TypedGuardRequest("win-1") != "req-queued" {
		t.Fatal("let go while still queued")
	}
	write(owner, `{"type":"queue-operation","operation":"enqueue","content":"`+hop+`"}`,
		`{"type":"queue-operation","operation":"popAll","timestamp":"2099-01-01T00:00:00Z","content":"`+hop+`"}`)
	waitIdle(t, runtime)
	if TypedGuardRequest("win-1") != "" || escapes(z) != 0 {
		t.Fatalf("marker %q, escapes %d", TypedGuardRequest("win-1"), escapes(z))
	}
}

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

// A cancel while the pasted text waited for Enter: marked first (the window's prompt hook then refuses the text),
// and if the owner had already sent it, handled as a running hop's cancel, the marker kept for its turn.
func TestCancelledPasteMarksBeforeItDecides(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := cancelSettle
	cancelSettle = 0
	defer func() { cancelSettle = old }()
	rt, _, _ := typedRuntime(t, "│ ❯  │")
	req := clicore.AgentRequest{ID: "req-p", Tool: "claude", TargetSessionID: "win-1"}
	hop := "[Share2Us] from device laptop, request req-p:\n\nwork"

	_ = BeginTypedGuard("win-1", "req-p", 123)
	if !rt.dropCancelledPaste(context.Background(), req, noDeps(), resolvedZellijPane{}) || TypedGuardRequest("win-1") != "" {
		t.Fatal("an unsent cancelled paste kept its marker")
	}

	_ = BeginQueuedTypedGuard("win-1", "req-p", 123)
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	_ = os.WriteFile(tr, []byte(`{"type":"user","promptId":"P","message":{"role":"user","content":"owner"}}`+"\n"), 0o600)
	ClaudeHopSubmitted("win-1", hop, tr) // the owner pressed Enter by hand
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if !rt.dropCancelledPaste(ctx, req, noDeps(), resolvedZellijPane{}) || TypedGuardRequest("win-1") != "req-p" || !TypedHopCancelled("win-1") {
		t.Fatal("a sent cancelled paste lost its marker or cancel record")
	}

	_ = os.Remove(func() string { p, _ := terminalGuardPath("win-1", hopCancelKind("req-p")); return p }())
	_ = BeginTypedGuard("win-1", "req-q", 123)
	cancelPath, _ := terminalGuardPath("win-1", hopCancelKind("req-q"))
	_ = os.MkdirAll(cancelPath, 0o700) // the cancel record can't be written
	if rt.dropCancelledPaste(context.Background(), clicore.AgentRequest{ID: "req-q", Tool: "claude", TargetSessionID: "win-1"}, noDeps(), resolvedZellijPane{}) ||
		TypedGuardRequest("win-1") != "req-q" {
		t.Fatal("a cancel that could not be recorded still let go of the hop")
	}
}
