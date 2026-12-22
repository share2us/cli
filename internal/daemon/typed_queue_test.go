// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"fmt"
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
	if z.enters() != 1 {
		t.Fatalf("enter=%d, want one once idle", z.enters())
	}
}

// A turn that starts between the first look and Enter (the owner sent something meanwhile): the paste is taken
// back out and the hop waits, so it never joins Claude's queue behind that turn or runs under the owner's turn's
// guard. Once the window is idle it is typed again and sent once. A set-aside draft is put back each time.
func TestTurnStartedBeforeEnterTakesThePasteBack(t *testing.T) {
	for _, draft := range []string{"", "my half-written draft"} {
		t.Run(fmt.Sprintf("draft=%q", draft), func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			oldP, oldS := injectHoldPoll, draftStaleAfter
			injectHoldPoll, draftStaleAfter = time.Millisecond, 0
			t.Cleanup(func() { injectHoldPoll, draftStaleAfter = oldP, oldS })
			runtime, z, dir := typedRuntime(t)
			z.live = &liveInput{text: draft}
			first := true
			z.onPaste = func() {
				z.mu.Lock()
				defer z.mu.Unlock()
				if first && z.live.text != draft { // our prompt landed: a turn starts right then
					first, z.live.busy = false, true
				}
			}
			c := &fakeAgentClient{reportNotify: make(chan struct{}, 64)}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
				signedReq(t, clicore.AgentRequest{ID: "req-race", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
			waitForReport(t, c, "waiting", "a turn started in that window just as it was typed")
			z.mu.Lock()
			text, enters := z.live.text, z.entered
			z.mu.Unlock()
			if enters != 0 || text != draft {
				t.Fatalf("after the turn started: enters %d, input %q, want 0 and the draft %q", enters, text, draft)
			}
			if TypedGuardRequest("win-1") == "req-race" {
				t.Fatal("the hop's guard stayed on the owner's turn")
			}
			z.mu.Lock()
			z.live.busy = false // the owner's turn ends
			z.mu.Unlock()
			waitForReport(t, c, "running", "Delivered")
			if z.enters() != 1 {
				t.Fatalf("enter=%d, want one once idle", z.enters())
			}
		})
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
