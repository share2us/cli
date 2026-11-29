// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build windows

package daemon

import (
	"os"
	"os/exec"
)

// RunInWindow on Windows runs the tool directly (a ConPTY-owned window is not built yet), so
// a cancelled task there is stopped only at its next tool call or when its turn ends.
func RunInWindow(cmd *exec.Cmd) error {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
