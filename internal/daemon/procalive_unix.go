// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build !windows

package daemon

import (
	"errors"
	"syscall"
)

// processAliveOS reports whether pid still exists. An unknown pid (0 or 1) is never reported dead, and a process we
// may not signal (EPERM) is alive. A reused pid reads as alive, which only keeps the old behaviour.
func processAliveOS(pid int) bool {
	if pid <= 1 {
		return true
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
