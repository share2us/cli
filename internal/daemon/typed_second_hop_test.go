// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// Owner report 2026-12-07: the first ShareNet message reaches the Claude window, the next
// one says "Waiting: the claude session is busy ..." although the window is idle with an
// empty input. A second hop must be typed too (Claude queues it behind the running turn),
// not held for 5 minutes by the typed-delivery cooldown (it fell back to the "busy" text).
func TestSecondHopIsTypedRightAfterTheFirst(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldP := injectHoldPoll
	injectHoldPoll = time.Millisecond
	t.Cleanup(func() { injectHoldPoll = oldP })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{} // an idle window with an empty input, before and after the first hop
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := typedRunner(dir)
	runtime.handleInject(ctx, c, runner, keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-one", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "first"}))
	waitForReport(t, c, "running", "")
	runtime.hub().turnEnded("win-1") // the first turn ends (Stop hook): its hop closes
	runtime.handleInject(ctx, c, runner, keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-two", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "second"}))
	deadline := time.After(3 * time.Second)
	for z.enters() < 2 {
		select {
		case <-c.reportNotify:
		case <-time.After(5 * time.Millisecond): // the paste runs on its own goroutine: Enter may follow the last report
		case <-deadline:
			for _, r := range c.reportsSnapshot() {
				t.Logf("report: %s | %.140s", r[0], r[1])
			}
			t.Fatalf("second hop was never typed (enters=%d)", z.enters())
		}
	}
}
