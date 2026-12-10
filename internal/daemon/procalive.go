// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

// processAlive reports whether a Claude process still exists. A variable so tests, which use made-up process ids,
// can stand in for it; the real check is processAliveOS (procalive_unix.go / procalive_windows.go).
var processAlive = processAliveOS
