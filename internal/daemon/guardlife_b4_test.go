// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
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

// An unconfirmed paste the agent already answered, whose input then reads empty (the owner submitted it and the turn
// end never reached the daemon), ends with the report: sending it back to the wait would drop the answer and type
// the task again.
func TestReportedUnverifiedPasteEndsWithItsReport(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := unverifiedRecheck
	unverifiedRecheck = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { unverifiedRecheck = old })
	holdPoll := injectHoldPoll
	injectHoldPoll = 300 * time.Millisecond
	t.Cleanup(func() { injectHoldPoll = holdPoll })
	screens := []string{"│ ❯  │", "│ ❯ owner text [Pasted text +3 lines] │"}
	for i := 0; i < stuckAfterChecks+1; i++ {
		screens = append(screens, "│ ❯ owner text [Pasted text +3 lines] │")
	}
	for i := 0; i < 20; i++ {
		screens = append(screens, "│ ❯  │")
	}
	runtime, _, dir := typedRuntime(t, screens...)
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-rep", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "remote text"}))
	waitForReport(t, c, "waiting", "Stuck: input not clean")
	if !runtime.hub().report("req-rep", "the answer") {
		t.Fatal("report refused")
	}
	waitForReport(t, c, "done", "the answer")
	waitFor(t, func() bool { return TypedGuardRequest("win-1") == "" })
}
