// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"strconv"
	"strings"
	"sync"
)

// processAlive reports whether a Claude process still exists. A variable so tests, which use made-up process ids,
// can stand in for it; the real check is processAliveOS (procalive_unix.go / procalive_windows.go).
func processAlive(pid int) bool {
	procHookMu.RLock()
	f := processAliveImpl
	procHookMu.RUnlock()
	return f(pid)
}

var (
	procHookMu       sync.RWMutex
	processAliveImpl = processAliveOS
)

// processStartTime returns an opaque, stable start marker of a process (equal values mean the same process
// instance, so a recycled pid is told apart). ok=false means this platform or process cannot provide one;
// callers that need identity must then fail closed. A variable so tests can stand in for it.
func processStartTime(pid int) (uint64, bool) {
	procHookMu.RLock()
	f := processStartTimeImpl
	procHookMu.RUnlock()
	return f(pid)
}

var processStartTimeImpl = processStartTimeOS

// setProcHooks swaps the process stand-ins (tests only) under the lock, so a goroutine that outlives its
// test can never race the swap, and returns the restore function.
func setProcHooks(alive func(int) bool, start func(int) (uint64, bool)) (restore func()) {
	procHookMu.Lock()
	oa, os := processAliveImpl, processStartTimeImpl
	if alive != nil {
		processAliveImpl = alive
	}
	if start != nil {
		processStartTimeImpl = start
	}
	procHookMu.Unlock()
	return func() {
		procHookMu.Lock()
		processAliveImpl, processStartTimeImpl = oa, os
		procHookMu.Unlock()
	}
}

// parseProcStatStart reads field 22 (starttime) of a Linux /proc/<pid>/stat line (any OS can parse it,
// so it is testable everywhere). Parsing starts after the LAST ')' because comm may contain both.
func parseProcStatStart(stat string) (uint64, bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(stat[i+1:])
	// after the comm field: state is f[0] (field 3), so starttime (field 22) is f[19].
	if len(f) < 20 {
		return 0, false
	}
	v, err := strconv.ParseUint(f[19], 10, 64)
	return v, err == nil
}
