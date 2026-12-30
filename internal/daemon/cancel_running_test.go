// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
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
	oldS := startPoll
	startPoll = 5 * time.Millisecond
	t.Cleanup(func() { startPoll = oldS })
	setCancelPoll(t, 5*time.Millisecond)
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

// setCancelPoll changes how often running tasks check for a cancel, for this test only.
func setCancelPoll(t *testing.T, d time.Duration) {
	old := cancelPoll.Swap(int64(d))
	t.Cleanup(func() { cancelPoll.Store(old) })
}
