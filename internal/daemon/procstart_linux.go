// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build linux

package daemon

import (
	"os"
	"strconv"
)

// processStartTimeOS reads field 22 (starttime, clock ticks since boot) of /proc/<pid>/stat. The comm
// field may contain spaces and parentheses, so parsing starts after the LAST ')'.
func processStartTimeOS(pid int) (uint64, bool) {
	if pid <= 1 {
		return 0, false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	return parseProcStatStart(string(b))
}
