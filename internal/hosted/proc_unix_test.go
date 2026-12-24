// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build unix

package hosted

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCommandsTheAgentStartedEndWithTheSession(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("S2U_FAKE_CHILD_PIDFILE", pidFile)
	s, r := start(t, Config{})
	s.Enqueue(owner, "CHILD")
	r.next(t)
	<-s.Done()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	end := time.Now().Add(5 * time.Second)
	for time.Now().Before(end) {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("the agent's child %d outlived the session", pid)
}

// escapeGroup starts the fake agent's child in a session of its own, out of reach of
// the group kill.
func escapeGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// A child that left the agent's group still holds its output: the session ends anyway,
// once the drain time after the agent's exit has passed.
func TestAChildOutsideTheGroupDoesNotHangTheSession(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("S2U_FAKE_CHILD_PIDFILE", pidFile)
	s, r := start(t, Config{})
	s.Enqueue(owner, "ESCAPE")
	r.next(t)
	defer func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(raw))); pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}()
	select {
	case <-s.Done():
	case <-time.After(outputDrain + 8*time.Second):
		t.Fatal("the session never ended while an escaped child held the agent's output")
	}
}

// On Windows closing the pipe may not unblock a read: the session still ends once the
// drain time has passed twice, without the reader.
func TestASessionEndsEvenIfClosingTheOutputDoesNotUnblockTheRead(t *testing.T) {
	old := closeOutput
	closeOutput = func(io.Closer) {} // the read stays blocked, as on Windows
	defer func() { closeOutput = old }()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("S2U_FAKE_CHILD_PIDFILE", pidFile)
	s, r := start(t, Config{})
	s.Enqueue(owner, "ESCAPE")
	r.next(t)
	defer func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(raw))); pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}()
	select {
	case <-s.Done():
	case <-time.After(2*outputDrain + 3*time.Second): // under the 10 s test context
		t.Fatal("the session never ended while the read stayed blocked")
	}
}
