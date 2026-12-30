// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"os"
	"testing"

	"github.com/share2us/cli-core/daemonctl"
)

func TestTerminalHookProofIsProcessBoundAndChannelIndependent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if TerminalHookReady("s1", 123) {
		t.Fatal("unproved session was ready")
	}
	pane := &ZellijPane{Session: "test", Pane: "1"}
	if err := ProveTerminalHook("s1", 123, pane); err != nil {
		t.Fatal(err)
	}
	if !TerminalHookReady("s1", 123) || TerminalHookReady("s1", 456) || TerminalHookReady("s2", 123) {
		t.Fatal("proof was not tied to session and process")
	}
	if TerminalTypedReady("s1", 123) {
		t.Fatal("old wrapper without prompt hook was allowed typed delivery")
	}
	if err := ProveTerminalPromptHook("s1", 123, pane); err != nil {
		t.Fatal(err)
	}
	if !TerminalTypedReady("s1", 123) || TerminalTypedReady("s1", 456) {
		t.Fatal("prompt hook proof was not tied to session and process")
	}
	if err := ProveTerminalHook("s1", 123, pane); err != nil || !TerminalTypedReady("s1", 123) {
		t.Fatal("Stop hook lost prompt-hook proof for same process")
	}
	if got := TerminalHookPane("s1", 123); got == nil || *got != *pane || TerminalHookPane("s1", 456) != nil {
		t.Fatalf("pane proof = %+v", got)
	}
	path, _ := terminalGuardPath("s1", "proof")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("hook proof missing: %v", err)
	}
	wantPrivate(t, info.Mode(), "hook proof")
}

func TestTypedGuardMarkerIsPerSessionAndRequest(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := BeginTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	if TypedGuardRequest("s1") != "req-1" || TypedGuardRequest("s2") != "" {
		t.Fatal("active marker was not session-specific")
	}
	if err := EndTypedGuard("s1", "wrong"); err != nil || TypedGuardRequest("s1") == "" {
		t.Fatal("wrong request removed the active marker")
	}
	if err := EndTypedGuard("s1", "req-1"); err != nil || TypedGuardRequest("s1") != "" {
		t.Fatal("matching request did not remove the marker")
	}
	if err := BeginTypedGuard("s1", "req-2", 123); err != nil {
		t.Fatal(err)
	}
	if err := ProveTerminalHook("s1", 123, &ZellijPane{Session: "test", Pane: "1"}); err != nil {
		t.Fatal(err)
	}
	EndTerminalProof("s1", 123)
	if TypedGuardRequest("s1") != "req-2" || TerminalHookReady("s1", 123) {
		t.Fatal("a SessionEnd the daemon handles must drop only the proof: the markers are the leases'")
	}
	EndTerminalSession("s1", 123)
	if TypedGuardRequest("s1") != "" || TerminalHookReady("s1", 123) {
		t.Fatal("SessionEnd without the daemon retained stale guard records")
	}
}

func TestOtherClaudeSessionEndCannotRemoveActiveTypedGuard(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := ProveTerminalHook("same-id", 100, nil); err != nil {
		t.Fatal(err)
	}
	if err := BeginTypedGuard("same-id", "active-hop", 100); err != nil {
		t.Fatal(err)
	}
	EndTerminalSession("same-id", 300)
	if TypedGuardRequest("same-id") != "active-hop" || !TerminalHookReady("same-id", 100) {
		t.Fatal("another Claude process erased the running hop's fallback guard")
	}
	EndTerminalSession("same-id", 100)
	if TypedGuardRequest("same-id") != "" || TerminalHookReady("same-id", 100) {
		t.Fatal("own SessionEnd did not clear its guard")
	}
}

func TestChannelReportStillCompletesThroughVerifiedStopControl(t *testing.T) {
	h := newChannelHub()
	_, result, ok := h.deliver("s1", ChannelDelivery{RequestID: "channel-1"})
	if !ok {
		t.Fatal("channel setup")
	}
	h.poll("s1", 123)
	if !h.report("channel-1", "reported") {
		t.Fatal("channel report")
	}
	h.channelControl(daemonctl.Request{Op: "channel-turn-ended", Args: map[string]string{"session": "s1"}}, func(int, string) int { return 123 })
	select {
	case got := <-result:
		if got != "reported" {
			t.Fatalf("channel result = %q", got)
		}
	default:
		t.Fatal("verified Stop broke reported channel delivery")
	}
}
