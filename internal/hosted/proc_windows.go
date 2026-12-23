// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build windows

package hosted

import (
	"os/exec"
	"strconv"
)

// ownGroup makes a cancel end the agent's whole process tree.
func ownGroup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		killGroup(cmd)
		return cmd.Process.Kill()
	}
}

// killGroup ends the agent's process tree. Windows finds the tree through the agent's
// pid, so children left after the agent exits are not reached (a job object would be).
func killGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
}
