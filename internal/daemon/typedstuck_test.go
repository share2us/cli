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
