// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build unix

package hosted

import (
	"os/exec"
	"sync"
	"syscall"
)

// procGroup is the agent's process group: the agent and every command it starts.
type procGroup struct {
	mu   sync.Mutex
	pgid int
	done bool
}

// prepareGroup makes the agent start a process group of its own, and a cancel kill
// the whole group.
func prepareGroup(cmd *exec.Cmd) *procGroup {
	g := &procGroup{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		g.kill()
		return nil
	}
	return g
}

func (g *procGroup) attach(cmd *exec.Cmd) {
	g.mu.Lock()
	g.pgid = cmd.Process.Pid
	g.mu.Unlock()
}

// kill ends the group, once. It is called on cancel and right after the agent is
// reaped: the group's number stays reserved while any member lives, so it can only
// name another program after the whole group is gone, and then there is nothing left
// to kill; calling it once, at once, keeps that window to the moment after the reap.
func (g *procGroup) kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done || g.pgid <= 0 {
		return
	}
	g.done = true
	_ = syscall.Kill(-g.pgid, syscall.SIGKILL)
}
