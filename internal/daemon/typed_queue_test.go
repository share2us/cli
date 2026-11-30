// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// A window that is working (input empty) gets the prompt typed anyway once the wait is
// up; Claude queues it behind the running turn (owner, 2026-11-26).
func TestBusyWindowGetsThePromptQueued(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := typedQueueAfter
	typedQueueAfter = 0
	t.Cleanup(func() { typedQueueAfter = old })
	runtime, z, dir := typedRuntime(t,
		"│ ❯  │\nesc to interrupt",                          // working, input empty
		"│ ❯ [Pasted text #1 +5 lines] │\nesc to interrupt", // our paste, still working
	)
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 8)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-queued", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "running", "runs right after the current turn")
	if z.enters() != 1 {
		t.Fatalf("enter=%d, want the queued prompt submitted once", z.enters())
	}
	// Until Claude submits it, the turn running now is the owner's.
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	_ = os.WriteFile(tr, []byte(`{"type":"user","message":{"role":"user","content":"owner's own prompt"}}`+"\n"), 0o600)
	if !TypedHopNotStarted("win-1", tr) {
		t.Fatal("the owner's running turn was treated as the hop")
	}
	_ = os.WriteFile(tr, []byte(`{"type":"user","message":{"role":"user","content":"[Share2Us] from device d, request req-queued:\n\nping"}}`+"\n"), 0o600)
	if TypedHopNotStarted("win-1", tr) {
		t.Fatal("the submitted hop ran without its guard")
	}
	if TypedHopNotStarted("win-1", filepath.Join(t.TempDir(), "missing.jsonl")) {
		t.Fatal("an unreadable transcript must count as started (fail closed)")
	}
}

// Someone's unsent text in the input is not typed over while it may still be changing
// (younger than draftStaleAfter); the sender is told what blocks.
func TestDraftInTheInputIsNeverTypedOver(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldQ, oldP, oldS := typedQueueAfter, injectHoldPoll, draftStaleAfter
	typedQueueAfter, injectHoldPoll, draftStaleAfter = 0, time.Millisecond, time.Hour
	t.Cleanup(func() { typedQueueAfter, injectHoldPoll, draftStaleAfter = oldQ, oldP, oldS })
	screens := []string{}
	for i := 0; i < 20; i++ {
		screens = append(screens, "│ ❯ my half-written draft │\nesc to interrupt")
	}
	runtime, z, dir := typedRuntime(t, screens...)
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-draft", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "waiting", `its input holds unsent text ("my half-written draft")`)
	cancel()
	waitIdle(t, runtime)
	if z.enters() != 0 {
		t.Fatalf("pressed Enter over the owner's draft (%d)", z.enters())
	}
}

// Do not disturb: a paused agent's prompts are held (never typed, never run headless) and
// delivered once resumed.
func TestPausedAgentHoldsPrompts(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := injectHoldPoll
	injectHoldPoll = time.Millisecond
	t.Cleanup(func() { injectHoldPoll = old })
	runtime, z, dir := typedRuntime(t, "│ ❯  │", "│ ❯  │", "│ ❯ [Pasted text #1 +5 lines] │")
	if _, err := SetPaused(dir, true); err != nil {
		t.Fatal(err)
	}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := typedRunner(dir)
	runtime.handleInject(ctx, c, runner, keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-dnd", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "waiting", "paused deliveries")
	time.Sleep(20 * time.Millisecond)
	if z.enters() != 0 {
		t.Fatalf("a paused agent was typed into (%d)", z.enters())
	}
	for _, r := range c.reportsSnapshot() {
		if strings.Contains(r[1], "headless") {
			t.Fatalf("a paused agent ran headless: %v", r)
		}
	}
	if _, err := SetPaused(dir, false); err != nil {
		t.Fatal(err)
	}
	waitForReport(t, c, "running", "Delivered")
}

// A draft that has stayed the same for draftStaleAfter (owner, 2026-11-30) is set aside, the
// prompt typed and queued, and the draft typed back exactly; the local stash is then removed.
func TestStaleDraftIsSetAsideAndPutBack(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldQ, oldP, oldS := typedQueueAfter, injectHoldPoll, draftStaleAfter
	typedQueueAfter, injectHoldPoll, draftStaleAfter = 0, time.Millisecond, 0
	t.Cleanup(func() { typedQueueAfter, injectHoldPoll, draftStaleAfter = oldQ, oldP, oldS })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: "my half-written draft", busy: true} // the owner left a draft; a turn runs
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-stale", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "running", "runs right after the current turn")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		z.mu.Lock()
		n := len(z.pasted)
		z.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	z.mu.Lock()
	keys, pasted := strings.Join(z.keys, ","), append([]string(nil), z.pasted...)
	z.mu.Unlock()
	if !strings.Contains(keys, "Ctrl e,Ctrl u") {
		t.Fatalf("the draft was not cleared first: keys %q", keys)
	}
	if z.enters() != 1 {
		t.Fatalf("enter=%d, want the prompt submitted once (and never the draft)", z.enters())
	}
	if len(pasted) != 2 || pasted[1] != "my half-written draft" {
		t.Fatalf("pasted %q, want the prompt then the draft typed back", pasted)
	}
	// The stash goes once the draft reads back in the input (just after its paste).
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(draftStashPath("win-1")); os.IsNotExist(err) {
			break
		} else if time.Now().After(end) {
			t.Fatalf("the stash was not removed after the draft was put back: %v", err)
		}
	}
}

// A draft too long to read back exactly is never cleared: the prompt keeps waiting.
func TestLongDraftIsNeverSetAside(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldQ, oldP, oldS := typedQueueAfter, injectHoldPoll, draftStaleAfter
	typedQueueAfter, injectHoldPoll, draftStaleAfter = 0, time.Millisecond, 0
	t.Cleanup(func() { typedQueueAfter, injectHoldPoll, draftStaleAfter = oldQ, oldP, oldS })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: strings.Repeat("long draft ", 30), busy: true}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-long", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "waiting", "its input holds unsent text")
	time.Sleep(50 * time.Millisecond) // many polls
	cancel()
	waitIdle(t, runtime)
	z.mu.Lock()
	keys := strings.Join(z.keys, ",")
	z.mu.Unlock()
	if strings.Contains(keys, "Ctrl u") || z.enters() != 0 {
		t.Fatalf("a long draft was cleared or submitted: keys %q enters %d", keys, z.enters())
	}
}
