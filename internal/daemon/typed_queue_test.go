// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// A window that is working is never typed into, however long the hop waits (owner, 2026-12-22): Claude would
// queue it behind the running turn and hand its prompt hook that turn's id. It is typed once the turn ends.
func TestBusyWindowIsNeverTypedInto(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := injectHoldPoll
	injectHoldPoll = time.Millisecond
	t.Cleanup(func() { injectHoldPoll = old })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{busy: true}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-busy", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "waiting", "a turn is running in that window")
	time.Sleep(50 * time.Millisecond) // many polls
	z.mu.Lock()
	pasted := len(z.pasted)
	z.live.busy = false // the owner's turn ends
	z.mu.Unlock()
	if pasted != 0 || z.enters() != 0 {
		t.Fatalf("typed into a busy window: pasted %d, enters %d", pasted, z.enters())
	}
	waitForReport(t, c, "running", "Delivered")
	for end := time.Now().Add(2 * time.Second); z.enters() == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if z.enters() != 1 {
		t.Fatalf("enter=%d, want one once idle", z.enters())
	}
}

// Someone's unsent text in the input is not typed over while it may still be changing
// (younger than draftStaleAfter); the sender is told what blocks.
func TestDraftInTheInputIsNeverTypedOver(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldP, oldS := injectHoldPoll, draftStaleAfter
	injectHoldPoll, draftStaleAfter = time.Millisecond, time.Hour
	t.Cleanup(func() { injectHoldPoll, draftStaleAfter = oldP, oldS })
	screens := []string{}
	for i := 0; i < 20; i++ {
		screens = append(screens, "│ ❯ my half-written draft │")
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

// A draft that has stayed the same for draftStaleAfter (owner, 2026-11-30) in an idle window is set aside, the
// prompt typed and sent, and the draft typed back exactly; the local stash is then removed.
func TestStaleDraftIsSetAsideAndPutBack(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldP, oldS := injectHoldPoll, draftStaleAfter
	injectHoldPoll, draftStaleAfter = time.Millisecond, 0
	t.Cleanup(func() { injectHoldPoll, draftStaleAfter = oldP, oldS })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: "my half-written draft"} // the owner left a draft; the window is idle
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-stale", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "running", "Delivered")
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
	oldP, oldS := injectHoldPoll, draftStaleAfter
	injectHoldPoll, draftStaleAfter = time.Millisecond, 0
	t.Cleanup(func() { injectHoldPoll, draftStaleAfter = oldP, oldS })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: strings.Repeat("long draft ", 30)}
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

// Only Claude's own "esc to interrupt" marks a running turn: the same words in the input (a draft or a suggestion,
// one row or several) don't, so an idle window with such a draft is still served.
func TestTurnRunningIgnoresTheInput(t *testing.T) {
	cases := []struct {
		name, screen string
		want         bool
	}{
		{"idle", claudeFixture("│ ❯  │"), false},
		{"busy footer", claudeFixture("│ ❯  │\nesc to interrupt"), true},
		{"draft quotes it", claudeFixture("│ ❯ why does it say esc to interrupt │"), false},
		{"draft quotes it, busy", claudeFixture("│ ❯ why does it say esc to interrupt │\nesc to interrupt"), true},
		{"multi-row input above a divider", "────────────────────────\n❯ first row\n  esc to interrupt, quoted\n────────────────────────\n  ⏵⏵ auto mode on", false},
		{"multi-row input, busy below the divider", "────────────────────────\n❯ first row\n  esc to interrupt, quoted\n────────────────────────\n  esc to interrupt", true},
	}
	for _, c := range cases {
		if got := turnRunning(c.screen); got != c.want {
			t.Errorf("%s: turnRunning = %v, want %v", c.name, got, c.want)
		}
	}
}
