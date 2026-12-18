// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// holdsRecorder captures what the hub persists.
type holdsRecorder struct {
	mu    sync.Mutex
	last  []savedHold
	ended []restoredEnd
}

func (r *holdsRecorder) save(f holdsFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last = append([]savedHold(nil), f.Holds...)
	r.ended = append([]restoredEnd(nil), f.Ended...)
}

func (r *holdsRecorder) getEnded() []restoredEnd {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]restoredEnd(nil), r.ended...)
}

func (r *holdsRecorder) get() []savedHold {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]savedHold(nil), r.last...)
}

func allAlive(int) bool          { return true }
func noStart(int) (uint64, bool) { return 0, false }
func startOf(v uint64) func(int) (uint64, bool) {
	return func(int) (uint64, bool) { return v, true }
}

// A picked-up channel request is on disk until it ends, with its report once the agent sent one.
func TestHeldChannelRequestIsSavedUntilItEnds(t *testing.T) {
	t.Cleanup(setProcHooks(allAlive, startOf(42)))
	rec := &holdsRecorder{}
	h := newChannelHub()
	h.enablePersist(rec.save)
	_, result, _ := h.deliver("s1", ChannelDelivery{RequestID: "r1", Strict: true})
	if got := rec.get(); len(got) != 0 {
		t.Fatalf("a queued (not picked up) request was saved: %+v", got)
	}
	h.poll("s1", 111)
	got := rec.get()
	if len(got) != 1 || got[0].Request != "r1" || got[0].Session != "s1" || got[0].PID != 111 || got[0].PIDStart != 42 || !got[0].Strict || got[0].Since.IsZero() {
		t.Fatalf("saved = %+v", got)
	}
	if !h.reportFromCaller("r1", "done it", 111) {
		t.Fatal("report refused")
	}
	if got := rec.get(); len(got) != 1 || !got[0].HasReported || got[0].Reported != "done it" {
		t.Fatalf("the report was not saved: %+v", got)
	}
	h.turnEndedForCaller("s1", "", true, 111, "")
	if v := recv(t, result); v != "done it" {
		t.Fatalf("result %q", v)
	}
	if got := rec.get(); len(got) != 0 {
		t.Fatalf("an ended request is still saved: %+v", got)
	}
}

// After a restart the guard is back for a request whose Claude process still runs, the task the server hands back
// is attached to (not delivered again), and the agent's report reaches the sender.
func TestRestoredHoldGuardsAndIsAdopted(t *testing.T) {
	saved := []savedHold{{Request: "r1", Session: "s1", PID: 111, PIDStart: 42, Since: time.Now().Add(-time.Minute), Strict: true, Turns: 2}}
	h := newChannelHub()
	if n := h.restore(saved, allAlive, startOf(42)); n != 1 {
		t.Fatalf("restored %d", n)
	}
	if active, strict := h.guarded("s1"); !active || !strict {
		t.Fatalf("restored request does not guard: active=%v strict=%v", active, strict)
	}
	if _, _, ok := h.deliver("s1", ChannelDelivery{RequestID: "r2"}); ok {
		t.Fatal("a second task was delivered into a session still working on one")
	}
	if _, ok := h.adopt("r1", "other-session"); ok {
		t.Fatal("adopted for the wrong session")
	}
	result, ok := h.adopt("r1", "s1")
	if !ok {
		t.Fatal("not adopted")
	}
	if _, ok := h.adopt("r1", "s1"); ok {
		t.Fatal("adopted twice")
	}
	if h.reportFromCaller("r1", "x", 222) {
		t.Fatal("another process reported it")
	}
	if !h.reportFromCaller("r1", "finished", 111) {
		t.Fatal("the running process could not report it")
	}
	h.turnEndedForCaller("s1", "", true, 111, "")
	if v := recv(t, result); v != "finished" {
		t.Fatalf("result %q", v)
	}
}

func TestRestoreSkipsExitedAndReusedProcesses(t *testing.T) {
	saved := []savedHold{
		{Request: "dead", Session: "s1", PID: 111, Since: time.Now()},
		{Request: "reused", Session: "s2", PID: 222, PIDStart: 7, Since: time.Now()},
		{Request: "", Session: "s3", PID: 333},
		{Request: "nopid", Session: "s4", PID: 1},
	}
	h := newChannelHub()
	n := h.restore(saved, func(pid int) bool { return pid != 111 }, startOf(8))
	if n != 0 {
		t.Fatalf("restored %d, want 0", n)
	}
	for _, s := range []string{"s1", "s2", "s3", "s4"} {
		if active, _ := h.guarded(s); active {
			t.Fatalf("%s is guarded by a request nothing can report", s)
		}
	}
	// The server will hand "dead" and "reused" back: that must report how they ended, not run them again.
	for _, id := range []string{"dead", "reused"} {
		result, ok := h.adopt(id, map[string]string{"dead": "s1", "reused": "s2"}[id])
		if !ok {
			t.Fatalf("%s: the hand-over was not recognised, the task would run again", id)
		}
		if v := recv(t, result); !strings.Contains(v, "session ended") {
			t.Fatalf("%s: %q", id, v)
		}
	}
	// A platform without start markers trusts liveness alone.
	h = newChannelHub()
	if n := h.restore(saved[1:2], allAlive, noStart); n != 1 {
		t.Fatalf("restored %d, want 1", n)
	}
}

// A restored request the server never hands back (it was cancelled, finished or failed while the daemon was down)
// keeps its guard while the turn running it may still go on, and ends once that turn ends or the session is idle.
// The grace starts at the first successful long-poll after the requeue, not at the requeue itself.
func TestUnadoptedRestoredHoldBecomesAnOrphanThenEnds(t *testing.T) {
	h := newChannelHub()
	h.restore([]savedHold{
		{Request: "r1", Session: "s1", PID: 111, Since: time.Now()},
		{Request: "r2", Session: "s2", PID: 112, Since: time.Now()},
		{Request: "r3", Session: "s3", PID: 113, Since: time.Now()},
	}, allAlive, noStart)
	now := time.Now()
	if n := h.dropUnadopted(now.Add(time.Minute)); n != 0 {
		t.Fatalf("orphaned %d before the server was asked", n)
	}
	if _, ok := h.adopt("r2", "s2"); !ok {
		t.Fatal("r2 not adopted")
	}
	h.notePolled(now.Add(-time.Hour)) // a poll before the requeue says nothing about the hand-over
	h.noteRequeued()
	if n := h.dropUnadopted(now.Add(bridgelessGrace / 2)); n != 0 {
		t.Fatalf("orphaned %d before any long-poll succeeded (the server may still hand them back)", n)
	}
	h.notePolled(now)
	if n := h.dropUnadopted(now.Add(adoptGrace / 2)); n != 0 {
		t.Fatalf("orphaned %d inside the grace", n)
	}
	if n := h.dropUnadopted(now.Add(adoptGrace + time.Second)); n != 2 {
		t.Fatalf("orphaned %d, want 2", n)
	}
	for _, s := range []string{"s1", "s2", "s3"} {
		if active, _ := h.guarded(s); !active {
			t.Fatalf("%s lost its guard while its turn may still run", s)
		}
	}
	// r1: its turn ends. r3: its session is idle. r2 (adopted) is untouched by both.
	h.turnEndedForCaller("s1", "", true, 111, "")
	if active, _ := h.guarded("s1"); active {
		t.Fatal("the orphan outlived its turn")
	}
	if n := h.releaseOrphans(func(s string) bool { return s == "s3" || s == "s2" }); n != 1 {
		t.Fatalf("released %d, want 1", n)
	}
	if active, _ := h.guarded("s3"); active {
		t.Fatal("the orphan of an idle session still guards")
	}
	if active, _ := h.guarded("s2"); !active {
		t.Fatal("the adopted request was released as an orphan")
	}
	if h.releaseOrphans(nil) != 0 {
		t.Fatal("no idle check must release nothing")
	}
}

// With no agent bridge (nothing asks the server), restored holds still become orphans after bridgelessGrace.
func TestRestoredHoldWithoutABridgeIsBounded(t *testing.T) {
	h := newChannelHub()
	h.restore([]savedHold{{Request: "r1", Session: "s1", PID: 111, Since: time.Now()}}, allAlive, noStart)
	if n := h.dropUnadopted(time.Now().Add(bridgelessGrace / 2)); n != 0 {
		t.Fatalf("orphaned %d early", n)
	}
	if n := h.dropUnadopted(time.Now().Add(bridgelessGrace + time.Second)); n != 1 {
		t.Fatalf("orphaned %d, want 1", n)
	}
	h.releaseOrphans(func(string) bool { return true })
	if active, _ := h.guarded("s1"); active {
		t.Fatal("still guarded")
	}
}

// A restored request that ended before the server handed it back (its turn ended after its report while the daemon
// was offline) is not delivered again when the hand-over comes: adopt returns its final result at once.
func TestRestoredRequestEndedBeforeHandOverIsNotRunAgain(t *testing.T) {
	h := newChannelHub()
	h.restore([]savedHold{{Request: "r1", Session: "s1", PID: 111, Since: time.Now(), Reported: "the result", HasReported: true}}, allAlive, noStart)
	h.turnEndedForCaller("s1", "", true, 111, "")
	if active, _ := h.guarded("s1"); active {
		t.Fatal("still guarded after its turn ended")
	}
	if _, ok := h.adopt("r1", "other"); ok {
		t.Fatal("adopted for another session")
	}
	result, ok := h.adopt("r1", "s1")
	if !ok {
		t.Fatal("the hand-over was not recognised: the task would run again")
	}
	if v := recv(t, result); v != "the result" {
		t.Fatalf("result %q", v)
	}
	// Ended with no report (released): the hand-over still never runs it again.
	h.restore([]savedHold{{Request: "r2", Session: "s2", PID: 112, Since: time.Now()}}, allAlive, noStart)
	h.Release("r2")
	result, ok = h.adopt("r2", "s2")
	if !ok {
		t.Fatal("released request not recognised")
	}
	if v := recv(t, result); !strings.Contains(v, "released") {
		t.Fatalf("result %q", v)
	}
}

// What the guard refused survives a restart, so the sender is not told a blocked turn was a plain success.
func TestRefusalsSurviveARestart(t *testing.T) {
	rec := &holdsRecorder{}
	h := newChannelHub()
	h.enablePersist(rec.save)
	h.deliver("s1", ChannelDelivery{RequestID: "r1"})
	h.poll("s1", 111)
	h.recordDenied("s1", "`rm -rf build`", "")
	h.recordDenied("s1", "`git push`", "https://example.invalid/a")
	h2 := newChannelHub()
	h2.restore(rec.get(), allAlive, noStart)
	result, _ := h2.adopt("r1", "s1")
	h2.reportFromCaller("r1", "done", 111)
	h2.turnEndedForCaller("s1", "", true, 111, "")
	v := recv(t, result)
	if !strings.Contains(v, "Blocked on the target") || !strings.Contains(v, "rm -rf build") || !strings.Contains(v, "Waiting for the target owner") {
		t.Fatalf("sender got %q", v)
	}
}

// While the daemon stops, ending a request is not written down: the next daemon restores it.
func TestStoppingDaemonDoesNotWipeHolds(t *testing.T) {
	rec := &holdsRecorder{}
	h := newChannelHub()
	h.enablePersist(rec.save)
	h.deliver("s1", ChannelDelivery{RequestID: "r1"})
	h.poll("s1", 111)
	h.stopPersistingRemovals()
	h.reportFromCaller("r1", "x", 111)
	h.turnEndedForCaller("s1", "", true, 111, "")
	if got := rec.get(); len(got) != 1 || got[0].Request != "r1" || !got[0].HasReported || got[0].Reported != "x" {
		t.Fatalf("saved = %+v (the hold, with its report, must outlive the stopping daemon)", got)
	}
}

// A live process that switched to another session in place can no longer report this one's request.
func TestRequestOfAProcessThatMovedSessionIsDropped(t *testing.T) {
	t.Cleanup(setProcHooks(allAlive, noStart))
	h := newChannelHub()
	moved := false
	h.procSessions = func() (map[int]map[string]bool, error) {
		if moved {
			return map[int]map[string]bool{111: {"s2": true}, 222: {"s1": true}}, nil
		}
		// Listed twice, the other entry last: still holds s1.
		return map[int]map[string]bool{111: {"s1": true, "s9": true}, 222: {"s1": true}}, nil
	}
	_, result, _ := h.deliver("s1", ChannelDelivery{RequestID: "r1"})
	h.poll("s1", 111)
	h.dropOtherProcess("s1", 222)
	h.dropMoved()
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("dropped while its process still holds the session")
	}
	moved = true
	h.dropOtherProcess("s1", 222) // the hook's cheap check: liveness only
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("the per-tool-call check ran discovery")
	}
	h.dropMoved()
	if active, _ := h.guarded("s1"); active {
		t.Fatal("kept after its process moved to another session")
	}
	if v := recv(t, result); !strings.Contains(v, "resumed or restarted") {
		t.Fatalf("sender got %q", v)
	}
}

type requeueErrClient struct {
	fakeAgentClient
	err error
}

func (c *requeueErrClient) AgentRequeueWaiting(context.Context) (int, error) { return 0, c.err }

// Only a server that can never answer ends the wait for hand-overs; a 401 while a token refreshes is retried.
func TestRequeueRetriesTransientErrors(t *testing.T) {
	for _, tc := range []struct {
		err   error
		final bool
	}{
		{&clicore.APIError{Status: 401}, false},
		{&clicore.APIError{Status: 409}, true},
		{&clicore.APIError{Status: 403}, true},
		{&clicore.APIError{Status: 429}, false},
		{&clicore.APIError{Status: 500}, false},
		{&clicore.APIError{Status: 503}, false},
		{&clicore.APIError{Status: 404}, true},
		{&clicore.APIError{Status: 501}, true},
	} {
		r := rt()
		got := r.requeueWaitingOnce(context.Background(), &requeueErrClient{err: tc.err}, keyedDeps())
		r.hub().mu.Lock()
		requeued := r.hub().requeued
		r.hub().mu.Unlock()
		if got != tc.final || requeued != tc.final {
			t.Fatalf("%v: done=%v requeued=%v, want %v", tc.err, got, requeued, tc.final)
		}
	}
}

// B1: ending a request (owner release, dead process) after the agent reported must hand the sender that report,
// not "released" or "ended": the work was done.
func TestReleaseAfterReportKeepsTheResult(t *testing.T) {
	h := newChannelHub()
	_, result, _ := h.deliver("s1", ChannelDelivery{RequestID: "r1"})
	h.poll("s1", 111)
	if !h.reportFromCaller("r1", "the real result", 111) {
		t.Fatal("report refused")
	}
	if !h.Release("r1") {
		t.Fatal("release refused")
	}
	if v := recv(t, result); v != "the real result" {
		t.Fatalf("sender got %q", v)
	}

	_, result, _ = h.deliver("s2", ChannelDelivery{RequestID: "r2"})
	h.poll("s2", 222)
	h.reportFromCaller("r2", "result two", 222)
	h.dropDead(func(int) bool { return false })
	if v := recv(t, result); v != "result two" {
		t.Fatalf("sender got %q", v)
	}
}

// A pid reused by another process is not the request's Claude any more.
func TestDropDeadNoticesAReusedPID(t *testing.T) {
	restore := setProcHooks(allAlive, startOf(42))
	h := newChannelHub()
	h.enablePersist(func(holdsFile) {}) // records the start marker at pickup
	_, result, _ := h.deliver("s1", ChannelDelivery{RequestID: "r1"})
	h.poll("s1", 111)
	restore()
	t.Cleanup(setProcHooks(allAlive, startOf(43)))
	if n := h.dropDead(allAlive); n != 1 {
		t.Fatalf("dropped %d, want 1", n)
	}
	if v := recv(t, result); !strings.Contains(v, "session ended") {
		t.Fatalf("sender got %q", v)
	}
}

// B3: an ask about a request that ended is forgotten with it, and it is saved and restored with its request, so a
// restart neither asks the owner twice nor loses the answer.
func TestReleaseAskFollowsItsRequest(t *testing.T) {
	rec := &holdsRecorder{}
	h := newChannelHub()
	h.enablePersist(rec.save)
	h.deliver("s1", ChannelDelivery{RequestID: "r1"})
	h.poll("s1", 111)
	h.addReleaseAsk("consent-1", "r1")
	got := rec.get()
	if len(got) != 1 || got[0].Ask != "consent-1" {
		t.Fatalf("ask not saved: %+v", got)
	}
	h2 := newChannelHub()
	h2.restore(got, allAlive, noStart)
	if !h2.hasAsk("r1") || h2.releaseAsks()["consent-1"] != "r1" {
		t.Fatal("ask not restored")
	}
	h.Release("r1")
	if len(h.releaseAsks()) != 0 {
		t.Fatalf("asks left after the request ended: %v", h.releaseAsks())
	}
}

// A restored request that had already reported finishes once its session is idle: its turn ended while the daemon
// was down, so no Stop is coming for it.
func TestRestoredReportedRequestFinishesWhenIdle(t *testing.T) {
	old := restoredIdlePoll
	restoredIdlePoll = 5 * time.Millisecond
	t.Cleanup(func() { restoredIdlePoll = old })
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	r := rt()
	r.hub().restore([]savedHold{{Request: "r1", Session: "s1", PID: 111, Since: time.Now(), Reported: "all done", HasReported: true}}, allAlive, noStart)
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 8)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := clicore.AgentRequest{ID: "r1", Tool: "claude", TargetSessionID: "s1", Kind: "channel", CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	runner := &idleRunner{idle: false}
	r.handleInject(ctx, c, runner, keyedDeps(), req)
	time.Sleep(30 * time.Millisecond)
	if active, _ := r.hub().guarded("s1"); !active {
		t.Fatal("finished while the session was not at rest (its turn may still run)")
	}
	runner.setIdle(true)
	deadline := time.After(5 * time.Second)
	for {
		c.mu.Lock()
		var done string
		for _, rep := range c.reports {
			if rep[0] == "done" {
				done = rep[1]
			}
		}
		c.mu.Unlock()
		if done != "" {
			if done != "all done" {
				t.Fatalf("done result %q", done)
			}
			break
		}
		select {
		case <-c.reportNotify:
		case <-deadline:
			t.Fatalf("no done report; reports = %v", c.reports)
		}
	}
	if active, _ := r.hub().guarded("s1"); active {
		t.Fatal("still guarded after finishing")
	}
}

// The adopted task is never delivered again: nothing is queued for the session's channel.
func TestAdoptedTaskIsNotDeliveredAgain(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	r := rt()
	r.hub().restore([]savedHold{{Request: "r1", Session: "s1", PID: 111, Since: time.Now()}}, allAlive, noStart)
	c := &fakeAgentClient{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := clicore.AgentRequest{ID: "r1", Tool: "claude", TargetSessionID: "s1", Kind: "channel", CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	runner := &fakeRunner{}
	r.handleInject(ctx, c, runner, keyedDeps(), req)
	time.Sleep(50 * time.Millisecond)
	c.mu.Lock()
	reports := append([][2]string(nil), c.reports...)
	c.mu.Unlock()
	for _, rep := range reports {
		if rep[0] != "waiting" {
			t.Fatalf("the adopted task was handled again: reports = %v", reports)
		}
	}
	if runner.ranSID != "" {
		t.Fatal("the adopted task was run again")
	}
	if got := r.hub().poll("s1", 111); len(got) != 0 {
		t.Fatalf("the task was delivered again: %+v", got)
	}
	if active, _ := r.hub().guarded("s1"); !active {
		t.Fatal("the adopted request lost its guard")
	}
}

func TestChannelHoldsFileRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if f := loadChannelHolds(); len(f.Holds)+len(f.Ended) != 0 {
		t.Fatal("holds from nowhere")
	}
	in := []savedHold{{Request: "r1", Session: "s1", PID: 111, PIDStart: 9, Since: time.Now().UTC().Truncate(time.Second), Reported: "x", HasReported: true, Ask: "c1"}}
	if err := saveChannelHolds(holdsFile{Holds: in, Ended: []restoredEnd{{Request: "r0", Session: "s0", Text: "t"}}}); err != nil {
		t.Fatal(err)
	}
	path, _ := channelHoldsPath()
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v err %v", st.Mode().Perm(), err)
		}
	}
	f := loadChannelHolds()
	out := f.Holds
	if len(f.Ended) != 1 || f.Ended[0].Text != "t" {
		t.Fatalf("ended = %+v", f.Ended)
	}
	if len(out) != 1 || out[0].Request != "r1" || out[0].PIDStart != 9 || !out[0].Since.Equal(in[0].Since) || out[0].Ask != "c1" || !out[0].HasReported {
		t.Fatalf("round trip = %+v", out)
	}
	if err := saveChannelHolds(holdsFile{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("empty holds left a file")
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f := loadChannelHolds(); len(f.Holds)+len(f.Ended) != 0 {
		t.Fatal("a corrupt file restored holds")
	}
}

type idleRunner struct {
	mu   sync.Mutex
	idle bool
}

func (r *idleRunner) setIdle(v bool) { r.mu.Lock(); r.idle = v; r.mu.Unlock() }
func (r *idleRunner) Tool() string   { return "claude" }
func (r *idleRunner) Discover(context.Context) ([]DiscoveredSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return []DiscoveredSession{{SessionID: "s1", Tool: "claude", Status: "available", Idle: r.idle, Live: true}}, nil
}
func (r *idleRunner) Run(context.Context, string, string, string) (string, error) { return "", nil }

// A turn blocked on a prompt reads "available" but is not at rest: it must not end a restored guard.
func TestOnlyAWindowAtRestCountsAsIdle(t *testing.T) {
	got, err := parseClaudeAgents([]byte(`[
		{"pid": 10, "sessionId": "a", "kind": "interactive", "status": "idle"},
		{"pid": 11, "sessionId": "b", "kind": "background", "state": "waiting"},
		{"pid": 12, "sessionId": "c", "kind": "interactive", "status": "idle"},
		{"pid": 13, "sessionId": "c", "kind": "background", "state": "blocked"},
		{"pid": 14, "sessionId": "d", "kind": "interactive", "status": "busy"}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	idle := map[string]bool{}
	for _, s := range got {
		idle[s.SessionID] = s.Idle
	}
	if !idle["a"] || idle["b"] || idle["c"] || idle["d"] {
		t.Fatalf("idle = %v, want only a", idle)
	}
}

// The final texts kept for hand-overs survive the bridgeless bound: a requeue may still come once the network is back.
func TestTombstoneSurvivesUntilTheServerHadItsChance(t *testing.T) {
	h := newChannelHub()
	h.restore([]savedHold{{Request: "r1", Session: "s1", PID: 111, Since: time.Now()}}, func(int) bool { return false }, noStart)
	h.dropUnadopted(time.Now().Add(bridgelessGrace + time.Minute))
	h.noteRequeued()
	now := time.Now()
	h.notePolled(now)
	h.dropUnadopted(now.Add(adoptGrace / 2))
	if _, ok := h.adopt("r1", "s1"); !ok {
		t.Fatal("the kept text was wiped before the server could hand the task back")
	}
	h.restore([]savedHold{{Request: "r2", Session: "s2", PID: 112, Since: time.Now()}}, func(int) bool { return false }, noStart)
	h.dropUnadopted(now.Add(adoptGrace + time.Second))
	if _, ok := h.adopt("r2", "s2"); ok {
		t.Fatal("kept texts are never dropped")
	}
}

// A server that will never hand tasks back (bridge refused) still lets restored holds expire.
func TestRefusedBridgeStillExpiresRestoredHolds(t *testing.T) {
	r := rt()
	r.hub().restore([]savedHold{{Request: "r1", Session: "s1", PID: 111, Since: time.Now()}}, allAlive, noStart)
	if !r.requeueWaitingOnce(context.Background(), &requeueErrClient{err: errors.New("agent_bridge_not_allowed")}, keyedDeps()) {
		t.Fatal("a refused bridge was retried")
	}
	if n := r.hub().dropUnadopted(time.Now().Add(adoptGrace + time.Second)); n != 1 {
		t.Fatalf("orphaned %d, want 1", n)
	}
}

// The texts kept for hand-overs survive a second restart: the task must still not run again.
func TestEndedRequestSurvivesASecondRestart(t *testing.T) {
	rec := &holdsRecorder{}
	h := newChannelHub()
	h.restore([]savedHold{{Request: "r1", Session: "s1", PID: 111, Since: time.Now(), Reported: "real", HasReported: true}}, allAlive, noStart)
	h.enablePersist(rec.save)
	h.turnEndedForCaller("s1", "", true, 111, "")
	ended := rec.getEnded()
	if len(ended) != 1 || ended[0].Request != "r1" || ended[0].Text != "real" {
		t.Fatalf("ended = %+v", ended)
	}
	h2 := newChannelHub()
	h2.restoreEnded(ended)
	result, ok := h2.adopt("r1", "s1")
	if !ok {
		t.Fatal("after a second restart the task would run again")
	}
	if v := recv(t, result); v != "real" {
		t.Fatalf("result %q", v)
	}
}

// An orphan that had reported is ended with the agent's report, not a restart notice.
func TestReportedOrphanKeepsItsReport(t *testing.T) {
	h := newChannelHub()
	h.restore([]savedHold{{Request: "r1", Session: "s1", PID: 111, Since: time.Now(), Reported: "real", HasReported: true, Denied: []string{"`rm x`"}}}, allAlive, noStart)
	h.dropUnadopted(time.Now().Add(bridgelessGrace + time.Second))
	if n := h.releaseOrphans(func(string) bool { return true }); n != 1 {
		t.Fatalf("released %d", n)
	}
	result, ok := h.adopt("r1", "s1")
	if !ok {
		t.Fatal("not recognised")
	}
	if v := recv(t, result); !strings.Contains(v, "real") || !strings.Contains(v, "rm x") {
		t.Fatalf("result %q", v)
	}
}

// Requeued, but no long-poll has succeeded since: restored holds still expire.
func TestRequeuedButNeverPolledStillExpires(t *testing.T) {
	h := newChannelHub()
	h.restore([]savedHold{{Request: "r1", Session: "s1", PID: 111, Since: time.Now()}}, allAlive, noStart)
	h.noteRequeued()
	if n := h.dropUnadopted(time.Now().Add(bridgelessGrace / 2)); n != 0 {
		t.Fatalf("orphaned %d early", n)
	}
	if n := h.dropUnadopted(time.Now().Add(bridgelessGrace + time.Second)); n != 1 {
		t.Fatalf("orphaned %d, want 1", n)
	}
}

// A background entry reports only state: at rest when it says idle.
func TestBackgroundEntryAtRestCountsAsIdle(t *testing.T) {
	got, err := parseClaudeAgents([]byte(`[
		{"pid": 10, "sessionId": "a", "kind": "interactive", "status": "idle"},
		{"pid": 11, "sessionId": "a", "kind": "background", "state": "idle"}
	]`))
	if err != nil || len(got) != 1 || !got[0].Idle {
		t.Fatalf("got %+v err %v", got, err)
	}
}

type countingRequeue struct {
	fakeAgentClient
	mu    sync.Mutex
	calls int
	fail  int
	polls int
}

func (c *countingRequeue) AgentRequeueWaiting(context.Context) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls <= c.fail {
		return 0, &clicore.APIError{Status: 503}
	}
	return 0, nil
}

func (c *countingRequeue) AgentLongPoll(ctx context.Context, _ int) ([]clicore.AgentRequest, error) {
	c.mu.Lock()
	c.polls++
	calls := c.calls
	c.mu.Unlock()
	if calls <= c.fail {
		panic("long-poll before the requeue succeeded: tasks taken now could be re-queued and run twice")
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// The requeue finishes before the first long-poll, even when it has to be retried.
func TestRequeueFinishesBeforeReceiving(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := &countingRequeue{fail: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { rt().agentReceiveLoop(ctx, c, []AgentRunner{&sessionFake{}}, keyedDeps()); close(done) }()
	deadline := time.After(8 * time.Second)
	for {
		c.mu.Lock()
		polls, calls := c.polls, c.calls
		c.mu.Unlock()
		if polls > 0 {
			if calls != 2 {
				t.Fatalf("requeue calls %d, want 2", calls)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("never received")
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

// While stopping, only a hold whose result nobody took stays on disk; one already sent does not come back guarded.
func TestStoppingKeepsOnlyUnsentResults(t *testing.T) {
	rec := &holdsRecorder{}
	h := newChannelHub()
	h.enablePersist(rec.save)
	_, r1, _ := h.deliver("s1", ChannelDelivery{RequestID: "sent"})
	h.poll("s1", 111)
	h.deliver("s2", ChannelDelivery{RequestID: "unsent"})
	h.poll("s2", 222)
	h.stopPersistingRemovals()
	h.reportFromCaller("sent", "a", 111)
	h.reportFromCaller("unsent", "b", 222)
	go func() { <-r1 }() // its waiter is still there and takes it
	h.mu.Lock()
	out := h.reported["sent"]
	r := h.result["sent"]
	h.mu.Unlock()
	r <- out
	for len(r) > 0 {
		time.Sleep(time.Millisecond)
	}
	h.mu.Lock()
	h.forget("sent")
	h.mu.Unlock()
	h.turnEndedForCaller("s2", "", true, 222, "") // nobody reads unsent's result
	got := rec.get()
	if len(got) != 1 || got[0].Request != "unsent" {
		t.Fatalf("saved = %+v, want only the unsent one", got)
	}
}

// A typed hop whose process moved to another session ends too, with its reason.
func TestTypedHopOfAMovedProcessEnds(t *testing.T) {
	t.Cleanup(setProcHooks(allAlive, noStart))
	h := newChannelHub()
	h.procSessions = func() (map[int]map[string]bool, error) { return map[int]map[string]bool{111: {"s2": true}}, nil }
	_, abort, ok := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "t1"}, 111)
	if !ok {
		t.Fatal("refused")
	}
	if n := h.dropMoved(); n != 1 {
		t.Fatalf("ended %d", n)
	}
	select {
	case <-abort:
	default:
		t.Fatal("the typed hop was not told")
	}
}

// Finished or processless background entries do not keep a session busy; unknown window statuses do.
func TestFinishedBackgroundEntryDoesNotBlockIdle(t *testing.T) {
	got, err := parseClaudeAgents([]byte(`[
		{"pid": 10, "sessionId": "a", "kind": "interactive", "status": "idle"},
		{"pid": 0, "sessionId": "a", "kind": "background", "state": "completed"},
		{"pid": 0, "sessionId": "a", "kind": "background", "state": "running"},
		{"pid": 20, "sessionId": "b", "kind": "interactive", "status": "idle"},
		{"pid": 21, "sessionId": "b", "kind": "background", "state": "stopped"},
		{"pid": 30, "sessionId": "c", "kind": "interactive", "status": "idle"},
		{"pid": 31, "sessionId": "c", "kind": "background", "state": "running"}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	idle := map[string]bool{}
	for _, s := range got {
		idle[s.SessionID] = s.Idle
	}
	if !idle["a"] || !idle["b"] || idle["c"] {
		t.Fatalf("idle = %v, want a and b", idle)
	}
}
