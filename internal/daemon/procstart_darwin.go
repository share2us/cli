// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build darwin

package daemon

import "golang.org/x/sys/unix"

// processStartTimeOS returns kinfo_proc.p_starttime (seconds and microseconds) of the process.
func processStartTimeOS(pid int) (uint64, bool) {
	if pid <= 1 {
		return 0, false
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid {
		return 0, false
	}
	t := kp.Proc.P_starttime
	return uint64(t.Sec)*1_000_000 + uint64(t.Usec), true
}
