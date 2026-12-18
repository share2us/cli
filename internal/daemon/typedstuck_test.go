// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestTypedStuckReason(t *testing.T) {
	now := time.Now()
	alive := func(int) bool { return true }
	dead := func(int) bool { return false }
	base := typedStuckInput{OwnerPID: 4242, Alive: alive, ScreenOK: true}
	cases := []struct {
		name string
		in   func() typedStuckInput
		want string // substring of the reason, "" = fine
	}{
		{"the window's process is gone", func() typedStuckInput { i := base; i.Alive = dead; return i }, "closed before the turn finished"},
		{"an unknown owner pid is never dead", func() typedStuckInput { i := base; i.OwnerPID = 0; i.Alive = dead; i.Busy = true; return i }, ""},
		{"the turn started", func() typedStuckInput { i := base; i.PromptBound = true; return i }, ""},
		{"busy (queued behind the owner's own turn)", func() typedStuckInput { i := base; i.Busy = true; return i }, ""},
		{"an approval dialog is open", func() typedStuckInput { i := base; i.Dialog = true; return i }, ""},
	}
	for _, c := range cases {
		w := &typedStuckWatch{}
		if got := typedStuckReason(w, c.in(), now); (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
	// idle and never started: only after the grace, and a busy moment resets it
	w := &typedStuckWatch{}
	idle := base
	if got := typedStuckReason(w, idle, now); got != "" {
		t.Fatalf("first idle sample gave up: %q", got)
	}
	if got := typedStuckReason(w, idle, now.Add(typedIdleGrace-time.Second)); got != "" {
		t.Fatalf("gave up before the grace: %q", got)
	}
	busy := base
	busy.Busy = true
	typedStuckReason(w, busy, now.Add(typedIdleGrace-time.Second/2))
	if got := typedStuckReason(w, idle, now.Add(typedIdleGrace+time.Second)); got != "" {
		t.Fatalf("a busy moment did not reset the idle clock: %q", got)
	}
	if got := typedStuckReason(w, idle, now.Add(2*typedIdleGrace+2*time.Second)); !strings.Contains(got, "never started a turn") {
		t.Fatalf("idle past the grace: %q", got)
	}
	// an unreadable screen: only after repeated failures
	w = &typedStuckWatch{}
	gone := base
	gone.ScreenOK = false
	for i := 0; i < typedDumpFailures-1; i++ {
		if got := typedStuckReason(w, gone, now); got != "" {
			t.Fatalf("gave up after %d unreadable samples: %q", i+1, got)
		}
	}
	if got := typedStuckReason(w, gone, now); !strings.Contains(got, "can no longer be read") {
		t.Fatalf("unreadable screen: %q", got)
	}
	typedStuckReason(w, base, now) // one good read resets the count
	if got := typedStuckReason(w, gone, now); got != "" {
		t.Fatalf("the failure count was not reset: %q", got)
	}
}

func TestPausedLogGateLogsOncePerWindow(t *testing.T) {
	var g pausedLogGate
	now := time.Now()
	if !g.allow("s1|cap", now) {
		t.Fatal("the first line must be logged")
	}
	for i := 1; i < 200; i++ {
		if g.allow("s1|cap", now.Add(time.Duration(i)*3*time.Second)) && time.Duration(i)*3*time.Second < pausedLogEvery {
			t.Fatalf("repeat %d inside the window was logged", i)
		}
	}
	if !g.allow("s1|cap", now.Add(pausedLogEvery+time.Second)) {
		t.Fatal("the window ended but nothing was logged")
	}
	if !g.allow("s2|cap", now) || !g.allow("s1|cooldown", now) {
		t.Fatal("another session or reason must log separately")
	}
}

func TestProcessAliveSeesARealExit(t *testing.T) {
	if !processAliveOS(os.Getpid()) {
		t.Fatal("this process reads as dead")
	}
	if !processAliveOS(0) || !processAliveOS(1) {
		t.Fatal("an unknown pid must never read as dead")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if processAliveOS(cmd.Process.Pid) {
		t.Fatalf("a process that has exited (pid %d) reads as alive", cmd.Process.Pid)
	}
}

func TestDropDeadEndsOnlyChannelRequestsOfDeadProcesses(t *testing.T) {
	h := newChannelHub()
	_, result, _ := h.deliver("s1", ChannelDelivery{RequestID: "c1"})
	h.poll("s1", 111)
	if n := h.dropDead(func(int) bool { return true }); n != 0 {
		t.Fatalf("dropped %d with every process alive", n)
	}
	if n := h.dropDead(func(pid int) bool { return pid != 111 }); n != 1 {
		t.Fatalf("dropped %d, want 1", n)
	}
	if got := recv(t, result); !strings.Contains(got, "session ended") {
		t.Fatalf("sender was told %q", got)
	}
	if active, _ := h.guarded("s1"); active {
		t.Fatal("the dead process still guards the session")
	}
}

func TestTypedHopEndedByTheDaemonCarriesItsReason(t *testing.T) {
	t.Cleanup(setProcHooks(func(pid int) bool { return pid != 111 }, func(int) (uint64, bool) { return 0, false }))
	h := newChannelHub()
	_, abort, ok := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "t1"}, 111)
	if !ok {
		t.Fatal("refused")
	}
	h.dropOtherProcess("s1", 222)
	select {
	case <-abort:
	default:
		t.Fatal("the waiting hop was not told to stop")
	}
	if got := h.takeEndReason("t1"); !strings.Contains(got, "resumed or restarted") {
		t.Fatalf("reason %q", got)
	}
	if h.takeEndReason("t1") != "" {
		t.Fatal("the reason must be read once")
	}
	// an ordinary abandon carries no reason (the hop keeps its generic text)
	_, abort2, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "t2"}, 111)
	h.abandonTyped("s1", "t2")
	<-abort2
	if h.takeEndReason("t2") != "" {
		t.Fatal("an ordinary abandon got a reason")
	}
}

// The reported case end to end: a typed hop whose prompt never starts a turn, in a window that sits idle, is failed
// with a reason instead of guarding the session for 24 hours.
func TestTypedHopThatNeverStartsIsGivenUp(t *testing.T) {
	old := typedIdleGrace
	typedIdleGrace = 40 * time.Millisecond
	t.Cleanup(func() { typedIdleGrace = old })
	runtime, _, c := startTyped(t, "req-never")
	waitForReport(t, &c.fakeAgentClient, "failed", "never started a turn")
	waitIdle(t, runtime)
	if active, _ := runtime.hub().guarded("win-1"); active {
		t.Fatal("the given-up hop still guards the session")
	}
}

// A hop whose turn did start is not touched, however long the window sits idle afterwards.
func TestTypedHopWithAStartedTurnIsNotGivenUp(t *testing.T) {
	old, oldFails := typedIdleGrace, typedDumpFailures
	typedIdleGrace, typedDumpFailures = 40*time.Millisecond, 1000 // the fake window's scripted screens run out; the poll here is 5 ms
	t.Cleanup(func() { typedIdleGrace, typedDumpFailures = old, oldFails })
	runtime, _, c := startTyped(t, "req-ok")
	if !BindTypedPromptID("win-1", "[Share2Us] from device laptop, request req-ok: ...", "prompt-1") {
		t.Fatal("could not bind the prompt")
	}
	time.Sleep(300 * time.Millisecond)
	for _, r := range c.reportsSnapshot() {
		if r[0] == "failed" {
			t.Fatalf("a started turn was given up: %v", r)
		}
	}
	if active, _ := runtime.hub().guarded("win-1"); !active {
		t.Fatal("the running hop lost its guard")
	}
	// end the hop here, so its goroutine does not write its history into the next test
	runtime.hub().abandonTyped("win-1", "req-ok")
	waitIdle(t, runtime)
}
