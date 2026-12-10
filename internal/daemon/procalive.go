// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"strconv"
	"strings"
)

// processAlive reports whether a Claude process still exists. A variable so tests, which use made-up process ids,
// can stand in for it; the real check is processAliveOS (procalive_unix.go / procalive_windows.go).
var processAlive = processAliveOS

// processStartTime returns an opaque, stable start marker of a process (equal values mean the same process
// instance, so a recycled pid is told apart). ok=false means this platform or process cannot provide one;
// callers that need identity must then fail closed. A variable so tests can stand in for it.
var processStartTime = processStartTimeOS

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
