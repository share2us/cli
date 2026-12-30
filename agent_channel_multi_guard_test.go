// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli/internal/daemon"
)

func runPreToolUseNoDaemon(t *testing.T, session string) string {
	t.Helper()
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	os.Stdin = reader
	if _, err := writer.WriteString(`{"session_id":"` + session + `","cwd":"/tmp","tool_name":"Bash","tool_input":{"command":"echo unsafe"}}`); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	var out bytes.Buffer
	if code := (app{stdout: &out}).agentHook([]string{"pre-tool-use"}); code != 0 {
		t.Fatalf("hook exit = %d", code)
	}
	return out.String()
}

// ageTypedGuard backdates the on-disk record of request so the orphan rule sees it as abandoned.
func ageTypedGuard(t *testing.T, request string, by time.Duration) {
	t.Helper()
	cfg, err := os.UserConfigDir() // the root the daemon package uses on every OS (setConfigHome points it here)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg, "share2us", "agents", "terminal-guards")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-by)
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(path)
		if err == nil && strings.HasPrefix(e.Name(), "active-") && strings.Contains(string(raw), `"request":"`+request+`"`) {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no record for %s", request)
}

// Slice 2b: with the daemon unreachable the hook denies while ANY open record remains, not just the oldest.
func TestTwoTypedHopsFailClosedWithoutDaemon(t *testing.T) {
	setConfigHome(t, t.TempDir())
	if err := daemon.AddTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := daemon.AddTypedGuard("session-1", "request-2", 123); err != nil {
		t.Fatal(err)
	}
	if out := runPreToolUseNoDaemon(t, "session-1"); !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("two open records, tool allowed: %q", out)
	}
	// The oldest record is an orphan and is cleared; the younger one still guards.
	ageTypedGuard(t, "request-1", daemon.OrphanGuardAgeDaemonDown+time.Minute)
	if out := runPreToolUseNoDaemon(t, "session-1"); !strings.Contains(out, `"permissionDecision":"deny"`) || !strings.Contains(out, "request-2") {
		t.Fatalf("clearing one orphan lifted the other record's guard: %q", out)
	}
	if got := daemon.TypedGuardRequests("session-1"); len(got) != 1 || got[0] != "request-2" {
		t.Fatalf("open records = %v", got)
	}
}

// Ending one lease keeps the other's record and the window guard.
func TestEndingOneTypedHopKeepsTheOthersGuard(t *testing.T) {
	setConfigHome(t, t.TempDir())
	if err := daemon.AddTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	if err := daemon.AddTypedGuard("session-1", "request-2", 123); err != nil {
		t.Fatal(err)
	}
	if err := daemon.EndTypedGuard("session-1", "request-1"); err != nil {
		t.Fatal(err)
	}
	if out := runPreToolUseNoDaemon(t, "session-1"); !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("ending one record lifted the guard: %q", out)
	}
	if err := daemon.EndTypedGuard("session-1", "request-2"); err != nil {
		t.Fatal(err)
	}
	if out := runPreToolUseNoDaemon(t, "session-1"); strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("no open record, tool denied: %q", out)
	}
}

// PR #223 review round 8, finding 3: a marker whose record cannot be parsed (a placeholder) goes through the same
// orphan rule as any other: with no daemon lease behind it, it is cleared once old enough and stops blocking.
func TestPlaceholderMarkerWithNoDaemonLeaseClears(t *testing.T) {
	setConfigHome(t, t.TempDir())
	if err := daemon.AddTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg, "share2us", "agents", "terminal-guards")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var marker string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "active-") {
			marker = filepath.Join(dir, e.Name())
		}
	}
	if marker == "" {
		t.Fatal("no marker")
	}
	if err := os.WriteFile(marker, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if g := daemon.TypedGuards("session-1"); len(g) != 1 || !g[0].Placeholder {
		t.Fatalf("setup: guards = %+v", g)
	}
	if out := runPreToolUseNoDaemon(t, "session-1"); !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("a fresh placeholder did not guard: %q", out)
	}
	old := time.Now().Add(-(daemon.OrphanGuardAgeDaemonDown + time.Minute))
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	if out := runPreToolUseNoDaemon(t, "session-1"); strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("an old placeholder with no daemon lease still blocks: %q", out)
	}
	if g := daemon.TypedGuards("session-1"); len(g) != 0 {
		t.Fatalf("guards left = %+v", g)
	}
}
