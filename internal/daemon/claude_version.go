// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// InterruptHook is the `s2u agent hook` event for Claude Code's Interrupt hook.
const InterruptHook = "interrupt"

// InterruptHookMinVersion is the first Claude Code with the Interrupt hook. An Esc that ends a turn runs Interrupt
// (with the turn's prompt_id, source and reason) and no Stop (checked live on 2.1.358, 2026-12-29).
var InterruptHookMinVersion = [3]int{2, 1, 335}

// ClaudeHasInterruptHook asks the installed claude for its version. Only a version known to have the Interrupt
// hook gets one in its settings: an older Claude is never handed a hook event it doesn't know.
func ClaudeHasInterruptHook(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", "--version")
	// On Windows `claude` is often an npm .cmd shim: the timeout kills cmd.exe, but its node child can keep the
	// output pipe open. WaitDelay stops waiting for that pipe, so a stalled Claude can't hang `s2u claude`.
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return err == nil && versionAtLeast(string(out), InterruptHookMinVersion)
}

// versionAtLeast reads "2.1.358 (Claude Code)".
func versionAtLeast(out string, min [3]int) bool {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return false
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) != 3 {
		return false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		if n != min[i] {
			return n > min[i]
		}
	}
	return true
}
