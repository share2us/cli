// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"
)

func recv(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Second):
		t.Fatal("the sender was not told")
		return ""
	}
}

// The reported latch: a channel request the agent never reported keeps the session guarded, and a resumed or
// restarted Claude (another process) could not clear it. Asking from the new process drops it and tells the sender.
func TestStaleProcessGuardIsDroppedWhenAnotherProcessAsks(t *testing.T) {
	alive111 := true
	t.Cleanup(setProcHooks(func(pid int) bool { return pid != 111 || alive111 }, func(int) (uint64, bool) { return 0, false }))
	h := newChannelHub()
	_, result, ok := h.deliver("s1", ChannelDelivery{RequestID: "r1", Prompt: "p", Strict: true})
	if !ok {
		t.Fatal("delivery refused")
	}
	h.poll("s1", 111)
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("a picked-up request must guard the session")
	}
	h.dropOtherProcess("s1", 111) // the same process: nothing changes
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("the owning process's own check dropped its guard")
	}
	h.dropOtherProcess("s1", 222) // the session is open in a second window: the first can still report
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("a guard whose process still runs was dropped")
	}
	alive111 = false
	h.dropOtherProcess("s1", 222) // the session was restarted: the first process is gone
	if active, _ := h.guarded("s1"); active {
		t.Fatal("a guard owned by a dead process still holds the session")
	}
	if got := recv(t, result); !strings.Contains(got, "resumed or restarted") {
		t.Fatalf("sender was told %q", got)
	}
	if _, _, ok := h.deliver("s1", ChannelDelivery{RequestID: "r2"}); !ok {
		t.Fatal("the session stayed occupied")
	}
}

func TestUnknownCallerProcessNeverDropsAGuard(t *testing.T) {
	h := newChannelHub()
	h.deliver("s1", ChannelDelivery{RequestID: "r1"})
	h.poll("s1", 111)
	h.dropOtherProcess("s1", 0)
	h.dropOtherProcess("s1", 1)
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("an unresolved caller must not release a guard")
	}
}

func TestReleaseEndsAStuckChannelRequestAndTellsTheSender(t *testing.T) {
	h := newChannelHub()
	_, result, _ := h.deliver("s1", ChannelDelivery{RequestID: "r1", Prompt: "p", From: "dev"})
	h.poll("s1", 111)
	list := h.Guards()
	if len(list) != 1 || list[0].Request != "r1" || !list[0].Channel || list[0].Since.IsZero() {
		t.Fatalf("guards = %+v", list)
	}
	if h.Release("nope") {
		t.Fatal("released a request that does not exist")
	}
	if !h.Release("r1") {
		t.Fatal("release refused")
	}
	if got := recv(t, result); !strings.Contains(got, "owner released") {
		t.Fatalf("sender was told %q", got)
	}
	if active, _ := h.guarded("s1"); active || len(h.Guards()) != 0 {
		t.Fatal("the guard is still held after release")
	}
	if h.Release("r1") {
		t.Fatal("a second release must find nothing")
	}
}

func TestReleaseOfATypedHopClosesItsAbortChannel(t *testing.T) {
	h := newChannelHub()
	_, abort, ok := h.beginTyped("s1", ChannelDelivery{RequestID: "t1"})
	if !ok {
		t.Fatal("typed hop refused")
	}
	if list := h.Guards(); len(list) != 1 || list[0].Channel {
		t.Fatalf("guards = %+v", list)
	}
	if !h.Release("t1") {
		t.Fatal("release refused")
	}
	select {
	case <-abort:
	default:
		t.Fatal("the typed turn was not told to stop waiting")
	}
}

func TestChannelGuardedOpNamesTheHolderAndDropsStaleOwners(t *testing.T) {
	alive111 := true
	t.Cleanup(setProcHooks(func(pid int) bool { return pid != 111 || alive111 }, func(int) (uint64, bool) { return 0, false }))
	h := newChannelHub()
	h.deliver("s1", ChannelDelivery{RequestID: "r9", Strict: true})
	h.poll("s1", 111)
	caller := func(pid int) func(int, string) int { return func(int, string) int { return pid } }
	resp, _ := h.channelControl(daemonctl.Request{Op: "channel-guarded", Args: map[string]string{"session": "s1"}}, caller(111))
	if !resp.OK || !strings.Contains(string(resp.Data), `"request":"r9"`) || !strings.Contains(string(resp.Data), `"channel":true`) {
		t.Fatalf("response = ok=%v data=%s", resp.OK, resp.Data)
	}
	alive111 = false // the session was restarted: the first Claude process exited
	resp, _ = h.channelControl(daemonctl.Request{Op: "channel-guarded", Args: map[string]string{"session": "s1"}}, caller(222))
	if resp.OK {
		t.Fatalf("a restarted session is still reported guarded: %s", resp.Data)
	}
}

func TestGitStatusRefusalSaysWhyAndIsNotListedAsAllowed(t *testing.T) {
	dir := t.TempDir()
	deny, reason := HookDecision(dir, "Bash", map[string]any{"command": "git status"}, false)
	if !deny || !strings.Contains(reason, "git status") || !strings.Contains(reason, "repository's configuration") || strings.Contains(reason, "rules for delivered prompts") {
		t.Fatalf("deny=%v reason=%q", deny, reason)
	}
	_, other := HookDecision(dir, "Bash", map[string]any{"command": "make build"}, true)
	if strings.Contains(other, "ls, cat, grep, git status") {
		t.Fatalf("the allowlist wording still lists git status as allowed: %q", other)
	}
	if deny, _ := HookDecision(dir, "Bash", map[string]any{"command": "s2u agent release r1"}, false); !deny {
		t.Fatal("a guarded agent could release its own guard")
	}
}
