// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// A task is typed into a busy window, where Claude queues it behind the running turn (owner, 2026-12-30: the guard
// lease tells the turns apart). Force send (owner 2026-12-08) presses Enter twice.
func TestBusyWindowIsTypedIntoAndForceSendPressesEnterTwice(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldE := forceSecondEnterAfter
	forceSecondEnterAfter = time.Millisecond
	t.Cleanup(func() { forceSecondEnterAfter = oldE })
	runtime, z, dir := typedRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	z.live = &liveInput{busy: true} // a turn is running, input empty
	b, _ := BindingForSession(mustBindings(t), "win-1")
	sess := DiscoveredSession{SessionID: "win-1", Tool: "claude", Project: dir, PID: 123, Status: "available", Live: true}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 8)}
	req := signedReq(t, clicore.AgentRequest{ID: "req-busy", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"})
	typed := runtime.typedInject(ctx, c, typedRunner(dir), keyedDeps(), req, b, sess, "ping", "ping", "sender", dir, time.Hour, false)
	runtime.leases().flush() // the paste runs on its own goroutine
	if !typed || z.enters() != 1 || !TypedGuardOpen("win-1", "req-busy") {
		t.Fatalf("a busy window was not typed into: enters %d", z.enters())
	}
	z.mu.Lock()
	z.live.busy = false
	z.live.text = ""
	z.mu.Unlock()
	req = signedReq(t, clicore.AgentRequest{ID: "req-force", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"})
	if !runtime.typedInject(ctx, c, typedRunner(dir), keyedDeps(), req, b, sess, "ping", "ping", "sender", dir, 0, true) {
		t.Fatal("force send did not deliver to the idle window")
	}
	runtime.leases().flush()
	if z.enters() != 3 {
		t.Fatalf("Enter pressed %d times, want 1 + 2", z.enters())
	}
	if !runtime.leases().isOpen("req-busy") {
		t.Fatal("force send closed the other task's lease")
	}
	waitForReport(t, c, "running", "")
}

// Force send never types into a dialog: an Enter there could answer a permission prompt.
func TestForceSendNeverTypesIntoADialog(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	runtime, z, dir := typedRuntime(t, "Do you want to proceed?\n│ ❯ 1. Yes │\n  2. No\nEsc to cancel")
	b, _ := BindingForSession(mustBindings(t), "win-1")
	sess := DiscoveredSession{SessionID: "win-1", Tool: "claude", Project: dir, PID: 123, Status: "available", Live: true}
	req := signedReq(t, clicore.AgentRequest{ID: "req-dialog", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"})
	if runtime.typedInject(context.Background(), &fakeAgentClient{}, typedRunner(dir), keyedDeps(), req, b, sess, "ping", "ping", "sender", dir, 0, true) {
		t.Fatal("force send typed into a dialog")
	}
	if z.enters() != 0 || len(z.pasted) != 0 || strings.Contains(TypedGuardRequest("win-1"), "req-dialog") {
		t.Fatalf("a dialog was touched: enters=%d pasted=%v", z.enters(), z.pasted)
	}
}
