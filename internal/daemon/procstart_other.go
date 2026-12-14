// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build !linux && !windows && !darwin

package daemon

// processStartTimeOS: no start time is available on this platform. Fail closed: the interactive terminal
// (ADR-059) requires a process start time to rule out a recycled pid, so it is never offered here.
func processStartTimeOS(int) (uint64, bool) { return 0, false }
