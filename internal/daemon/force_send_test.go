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

// Force send (owner 2026-12-08): a busy window is typed into at once and Enter is pressed twice;
// without force the same window waits out typedQueueAfter.
func TestForceSendTypesIntoABusyWindowAndPressesEnterTwice(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldQ, oldE := typedQueueAfter, forceSecondEnterAfter
	typedQueueAfter, forceSecondEnterAfter = time.Hour, time.Millisecond
	t.Cleanup(func() { typedQueueAfter, forceSecondEnterAfter = oldQ, oldE })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{busy: true} // a turn is running, input empty
	b, _ := BindingForSession(mustBindings(t), "win-1")
	sess := DiscoveredSession{SessionID: "win-1", Tool: "claude", Project: dir, PID: 123, Status: "available", Live: true}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 8)}
	req := signedReq(t, clicore.AgentRequest{ID: "req-plain", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"})
	if runtime.typedInject(context.Background(), c, typedRunner(dir), keyedDeps(), req, b, sess, "ping", "ping", "sender", dir, 0, false) || z.enters() != 0 {
		t.Fatal("a busy window was typed into without force")
	}
	req = signedReq(t, clicore.AgentRequest{ID: "req-force", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"})
	if !runtime.typedInject(context.Background(), c, typedRunner(dir), keyedDeps(), req, b, sess, "ping", "ping", "sender", dir, 0, true) {
		t.Fatal("force send did not deliver")
	}
	if z.enters() != 2 {
		t.Fatalf("Enter pressed %d times, want 2", z.enters())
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
