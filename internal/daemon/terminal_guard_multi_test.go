// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Slice 2b (guard-lease.md): one typed-guard record per (session, request), so a second lease never overwrites
// the first one's fail-closed record and ending one leaves the others guarding.

func TestTypedGuardTwoRecordsInOneSession(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := AddTypedGuard("s1", "req-z", 123); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := AddTypedGuard("s1", "req-a", 123); err != nil {
		t.Fatal(err)
	}
	if err := AddTypedGuard("s2", "req-other", 123); err != nil {
		t.Fatal(err)
	}
	// Oldest first by the stored creation time: neither the name nor the file's mtime decides.
	path, _ := typedGuardPath("s1", "req-z")
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-z", "req-a"}) {
		t.Fatalf("open records = %v", got)
	}
	if got := TypedGuardRequest("s1"); got != "req-z" {
		t.Fatalf("oldest = %q", got)
	}
	if !BindTypedPromptID("s1", "[Share2Us] from device test, request req-a:\n\nwork", "prompt-a") {
		t.Fatal("second record's prompt id was not bound")
	}
	if TypedGuardPromptID("s1", "req-a") != "prompt-a" || TypedGuardPromptID("s1", "req-z") != "" {
		t.Fatal("a prompt id was bound to the wrong record")
	}
	if !TypedGuardBound("s1", "prompt-a") || TypedGuardBound("s1", "prompt-z") || TypedGuardBound("s2", "prompt-a") {
		t.Fatal("bound prompt lookup is not per session and id")
	}
	if err := EndTypedGuard("s1", "req-z"); err != nil {
		t.Fatal(err)
	}
	if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-a"}) {
		t.Fatalf("ending one record touched the other: %v", got)
	}
	if TypedGuardPromptID("s1", "req-a") != "prompt-a" || !TypedGuardOpen("s1", "req-a") || TypedGuardOpen("s1", "req-z") {
		t.Fatal("the remaining record lost its state")
	}
	if got := TypedGuardRequests("s2"); !reflect.DeepEqual(got, []string{"req-other"}) {
		t.Fatalf("another session's record changed: %v", got)
	}
}

func TestEndTerminalSessionRemovesOnlyThatPIDsRecords(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := AddTypedGuard("s1", "req-old-process", 100); err != nil {
		t.Fatal(err)
	}
	if err := AddTypedGuard("s1", "req-other-1", 200); err != nil {
		t.Fatal(err)
	}
	if err := AddTypedGuard("s1", "req-old-process-2", 100); err != nil {
		t.Fatal(err)
	}
	EndTerminalSession("s1", 100)
	if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-other-1"}) {
		t.Fatalf("after the old process ended: %v", got)
	}
}

func TestLegacyTypedGuardHonouredThenRemoved(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// Written by a daemon from before the upgrade: one file per session.
	if err := writeTerminalGuard("s1", "active", terminalGuardRecord{Session: "s1", Request: "req-legacy", PID: 123}); err != nil {
		t.Fatal(err)
	}
	if err := AddTypedGuard("s1", "req-new", 123); err != nil {
		t.Fatal(err)
	}
	if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-legacy", "req-new"}) {
		t.Fatalf("legacy record not honoured: %v", got)
	}
	if !BindTypedPromptID("s1", "[Share2Us] from device test, request req-legacy:\n\nwork", "prompt-legacy") ||
		TypedGuardPromptID("s1", "req-legacy") != "prompt-legacy" {
		t.Fatal("legacy record could not be bound")
	}
	if err := EndTypedGuard("s1", "req-new"); err != nil {
		t.Fatal(err)
	}
	if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-legacy"}) {
		t.Fatalf("ending the new record removed the legacy one: %v", got)
	}
	if err := EndTypedGuard("s1", "req-legacy"); err != nil {
		t.Fatal(err)
	}
	legacy, _ := terminalGuardPath("s1", "active")
	if _, err := os.Stat(legacy); !os.IsNotExist(err) || len(TypedGuardRequests("s1")) != 0 {
		t.Fatalf("legacy file not removed when its request ended: %v", err)
	}
	// A legacy record of an exited process goes with EndTerminalSession too.
	if err := writeTerminalGuard("s1", "active", terminalGuardRecord{Session: "s1", Request: "req-legacy-2", PID: 123}); err != nil {
		t.Fatal(err)
	}
	EndTerminalSession("s1", 456)
	if TypedGuardRequest("s1") != "req-legacy-2" {
		t.Fatal("another process's legacy record was removed")
	}
	EndTerminalSession("s1", 123)
	if TypedGuardRequest("s1") != "" {
		t.Fatal("legacy record outlived its process")
	}
}

func TestClearOrphanTypedGuardPerRecord(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := AddTypedGuard("s1", "req-stale", 123); err != nil {
		t.Fatal(err)
	}
	if err := AddTypedGuard("s1", "req-fresh", 123); err != nil {
		t.Fatal(err)
	}
	path, _ := typedGuardPath("s1", "req-stale")
	old := time.Now().Add(-OrphanGuardAgeDaemonUp - time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if ClearOrphanTypedGuard("s1", "req-fresh", OrphanGuardAgeDaemonUp) {
		t.Fatal("a fresh record was cleared")
	}
	if !ClearOrphanTypedGuard("s1", "req-stale", OrphanGuardAgeDaemonUp) {
		t.Fatal("the stale record was not cleared")
	}
	if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-fresh"}) {
		t.Fatalf("after clearing one orphan: %v", got)
	}
	// A stale legacy record is cleared the same way.
	if err := writeTerminalGuard("s1", "active", terminalGuardRecord{Session: "s1", Request: "req-legacy", PID: 123}); err != nil {
		t.Fatal(err)
	}
	legacy, _ := terminalGuardPath("s1", "active")
	if err := os.Chtimes(legacy, old, old); err != nil {
		t.Fatal(err)
	}
	if !ClearOrphanTypedGuard("s1", "req-legacy", OrphanGuardAgeDaemonUp) {
		t.Fatal("stale legacy record was not cleared")
	}
	if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-fresh"}) {
		t.Fatalf("after clearing the legacy orphan: %v", got)
	}
}

// One prompt that carries two task headers binds only the oldest marker: readers of "the task bound to this turn"
// handle one.
func TestOnePromptBindsOneMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, r := range []string{"req-1", "req-2"} {
		if err := AddTypedGuard("s1", r, 123); err != nil {
			t.Fatal(err)
		}
	}
	prompt := "[Share2Us] from device a, request req-1:\n\nx\n[Share2Us] from device b, request req-2:\n\ny"
	if !BindTypedPromptID("s1", prompt, "p-1") {
		t.Fatal("nothing bound")
	}
	if TypedGuardPromptID("s1", "req-1") != "p-1" || TypedGuardPromptID("s1", "req-2") != "" {
		t.Fatalf("bound req-1=%q req-2=%q", TypedGuardPromptID("s1", "req-1"), TypedGuardPromptID("s1", "req-2"))
	}
}

// Today's delivery (one typed task per window): starting a task replaces a leftover marker, as the single file did,
// so the leftover cannot keep the window read-only after the new task ends.
func TestBeginTypedGuardReplacesALeftover(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := AddTypedGuard("s1", "req-left", 123); err != nil {
		t.Fatal(err)
	}
	if err := AddTypedGuard("s2", "req-other-window", 123); err != nil {
		t.Fatal(err)
	}
	if err := BeginTypedGuard("s1", "req-new", 123); err != nil {
		t.Fatal(err)
	}
	if got := TypedGuardRequests("s1"); len(got) != 1 || got[0] != "req-new" {
		t.Fatalf("s1 markers = %v, want only req-new", got)
	}
	if got := TypedGuardRequests("s2"); len(got) != 1 {
		t.Fatalf("another window's marker was removed: %v", got)
	}
}

// A config dir with glob characters in its path must not hide the markers (the guard would fail open).
func TestTypedGuardsFoundUnderAGlobLikeConfigDir(t *testing.T) {
	name := "[work]*?"
	if runtime.GOOS == "windows" {
		name = "[work]" // `*` and `?` are not allowed in Windows names; brackets still are a glob class
	}
	dir := filepath.Join(t.TempDir(), name)
	old := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = old })
	if err := AddTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	if got := TypedGuardRequests("s1"); len(got) != 1 || got[0] != "req-1" {
		t.Fatalf("markers = %v", got)
	}
}

// A marker or a markers directory that cannot be read keeps guarding, and an old unreadable marker is never
// reported as cleared (permissions stand in for a file Windows holds open).
func TestUnreadableMarkersFailClosed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions as a non-root user")
	}
	dir := t.TempDir()
	old := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = old })
	if err := AddTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	e, ok := typedGuardEntryFor("s1", "req-1")
	if !ok {
		t.Fatal("no marker")
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(e.path, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.path, 0o600) })
	open := TypedGuardRequests("s1")
	if len(open) != 1 {
		t.Fatalf("unreadable marker not guarding: %v", open)
	}
	if ClearOrphanTypedGuard("s1", open[0], time.Minute) {
		t.Fatal("an unreadable marker was reported as cleared")
	}
	guards := filepath.Dir(e.path)
	if err := os.Chmod(guards, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(guards, 0o700) })
	if got := TypedGuardRequests("s1"); len(got) == 0 {
		t.Fatal("an unlistable markers directory guards nothing")
	}
}

// Two begins racing on one window (write A, write B, A sweeps, B sweeps) must leave the newest marker: a begin only
// sweeps markers strictly older than its own.
func TestBeginTypedGuardSweepKeepsTheNewerMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t0 := time.Now().UTC().Add(-time.Minute)
	t1 := t0.Add(time.Second)
	if err := writeTypedGuardAt("s1", "req-a", 123, false, t0); err != nil {
		t.Fatal(err)
	}
	if err := writeTypedGuardAt("s1", "req-b", 123, false, t1); err != nil {
		t.Fatal(err)
	}
	sweepOlderTypedGuards("s1", "req-a", t0) // A's sweep runs late: B is newer and must stay
	if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-a", "req-b"}) {
		t.Fatalf("after the older begin's sweep: %v", got)
	}
	sweepOlderTypedGuards("s1", "req-b", t1)
	if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-b"}) {
		t.Fatalf("after the newer begin's sweep: %v", got)
	}
}

func TestConcurrentBeginTypedGuardLeavesAMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for round := 0; round < 20; round++ {
		const n = 8
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_ = BeginTypedGuard("s1", fmt.Sprintf("req-%d-%d", round, i), 123)
			}(i)
		}
		close(start)
		wg.Wait()
		if got := TypedGuardRequests("s1"); len(got) == 0 {
			t.Fatalf("round %d: concurrent begins left no marker (guard fails open)", round)
		}
	}
}

// The legacy file and the request's own file can both hold one request: an orphan clear removes both, and reports
// cleared only when none is left.
func TestClearOrphanTypedGuardClearsEveryCopy(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := time.Now().Add(-OrphanGuardAgeDaemonUp - time.Minute)
	if err := writeTerminalGuard("s1", "active", terminalGuardRecord{Session: "s1", Request: "req-x", PID: 123}); err != nil {
		t.Fatal(err)
	}
	legacy, _ := terminalGuardPath("s1", "active")
	if err := AddTypedGuard("s1", "req-x", 123); err != nil {
		t.Fatal(err)
	}
	own, _ := typedGuardPath("s1", "req-x")
	if err := os.Chtimes(legacy, old, old); err != nil {
		t.Fatal(err)
	}
	// The request's own file is young: it stays, so the clear is not reported.
	if ClearOrphanTypedGuard("s1", "req-x", OrphanGuardAgeDaemonUp) {
		t.Fatal("reported cleared while a young copy is still guarding")
	}
	if !TypedGuardOpen("s1", "req-x") {
		t.Fatal("the young copy was removed")
	}
	if err := os.Chtimes(own, old, old); err != nil {
		t.Fatal(err)
	}
	if err := writeTerminalGuard("s1", "active", terminalGuardRecord{Session: "s1", Request: "req-x", PID: 123}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(legacy, old, old); err != nil {
		t.Fatal(err)
	}
	if !ClearOrphanTypedGuard("s1", "req-x", OrphanGuardAgeDaemonUp) {
		t.Fatal("stale copies were not cleared")
	}
	if got := TypedGuardRequests("s1"); len(got) != 0 {
		t.Fatalf("a copy survived the clear: %v", got)
	}
}

// A marker whose name matches but whose content does not parse (or names no request) keeps guarding; an orphan
// sweep removes it only once it is old enough.
func TestCorruptMarkersFailClosed(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := AddTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	truncated, _ := typedGuardPath("s1", "req-1")
	if err := os.WriteFile(truncated, []byte(`{"session":"s1","req`), 0o600); err != nil {
		t.Fatal(err)
	}
	empty, _ := typedGuardPath("s1", "req-2")
	if err := writeGuardFile(empty, terminalGuardRecord{Session: "s1", PID: 123}); err != nil {
		t.Fatal(err)
	}
	open := TypedGuardRequests("s1")
	if len(open) != 2 {
		t.Fatalf("corrupt markers not guarding: %v", open)
	}
	for _, r := range open {
		if !strings.HasPrefix(r, "unreadable:") {
			t.Fatalf("corrupt marker reported as %q", r)
		}
		if ClearOrphanTypedGuard("s1", r, OrphanGuardAgeDaemonUp) {
			t.Fatalf("a young corrupt marker %q was cleared", r)
		}
	}
	past := time.Now().Add(-OrphanGuardAgeDaemonUp - time.Minute)
	for _, p := range []string{truncated, empty} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range open {
		if !ClearOrphanTypedGuard("s1", r, OrphanGuardAgeDaemonUp) {
			t.Fatalf("an old corrupt marker %q was not cleared", r)
		}
	}
	if got := TypedGuardRequests("s1"); len(got) != 0 {
		t.Fatalf("corrupt markers survived the sweep: %v", got)
	}
}

// An old marker that is unreadable because it is locked (not corrupt) is never removed by an orphan sweep.
func TestLockedMarkerNeverSweptAsCorrupt(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions as a non-root user")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := AddTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	path, _ := typedGuardPath("s1", "req-1")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	open := TypedGuardRequests("s1")
	if len(open) != 1 || !strings.HasPrefix(open[0], "unreadable:") {
		t.Fatalf("locked marker = %v", open)
	}
	if ClearOrphanTypedGuard("s1", open[0], time.Minute) {
		t.Fatal("a locked marker was cleared")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("a locked marker was removed: %v", err)
	}
}

// Two begins in one clock tick: the tie is broken on the request, the order typedGuardEntries sorts by, so exactly
// one marker survives (the one sorting last), whichever sweep runs first.
func TestBeginTypedGuardSweepBreaksTiesOnRequest(t *testing.T) {
	for _, first := range []string{"req-a", "req-b"} {
		t.Run(first, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			tick := time.Now().UTC()
			for _, r := range []string{"req-a", "req-b"} {
				if err := writeTypedGuardAt("s1", r, 123, false, tick); err != nil {
					t.Fatal(err)
				}
			}
			second := map[string]string{"req-a": "req-b", "req-b": "req-a"}[first]
			sweepOlderTypedGuards("s1", first, tick)
			sweepOlderTypedGuards("s1", second, tick)
			if got := TypedGuardRequests("s1"); !reflect.DeepEqual(got, []string{"req-b"}) {
				t.Fatalf("markers after a tie = %v, want only req-b", got)
			}
		})
	}
}

func writeCorruptMarker(t *testing.T, session, name string, age time.Duration) string {
	t.Helper()
	path, _ := typedGuardPath(session, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"session":`), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

// TypedGuards marks placeholders so the hooks never bind, complete or abandon an "unreadable:" id.
func TestTypedGuardsMarkPlaceholders(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := AddTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	writeCorruptMarker(t, "s1", "req-2", 0)
	var real, placeholders int
	for _, g := range TypedGuards("s1") {
		if g.Placeholder != strings.HasPrefix(g.Request, "unreadable:") {
			t.Fatalf("placeholder flag wrong on %+v", g)
		}
		if g.Placeholder {
			placeholders++
		} else {
			real++
		}
	}
	if real != 1 || placeholders != 1 {
		t.Fatalf("real=%d placeholders=%d", real, placeholders)
	}
	// A prompt naming the placeholder id must not bind it (that would rewrite the corrupt file as a real record).
	for _, g := range TypedGuards("s1") {
		if g.Placeholder && BindTypedPromptID("s1", "[Share2Us] from device x, request "+g.Request+":\n\nwork", "p-1") {
			t.Fatal("a placeholder was bound")
		}
	}
	if !TypedGuards("s1")[0].Placeholder && !TypedGuards("s1")[1].Placeholder {
		t.Fatal("the placeholder became a real record")
	}
}

// A corrupt marker blocks `agent run` only while it is younger than the orphan age; a locked one always does.
func TestTypedGuardBusyIgnoresOldCorruptMarkers(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if TypedGuardBusy("s1", OrphanGuardAgeDaemonUp) {
		t.Fatal("an empty window is busy")
	}
	path := writeCorruptMarker(t, "s1", "req-1", 0)
	if !TypedGuardBusy("s1", OrphanGuardAgeDaemonUp) {
		t.Fatal("a young corrupt marker does not make the window busy")
	}
	old := time.Now().Add(-OrphanGuardAgeDaemonUp - time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if TypedGuardBusy("s1", OrphanGuardAgeDaemonUp) {
		t.Fatal("an old corrupt marker keeps the window busy forever")
	}
	if err := AddTypedGuard("s2", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	real, _ := typedGuardPath("s2", "req-1")
	if err := os.Chtimes(real, old, old); err != nil {
		t.Fatal(err)
	}
	if !TypedGuardBusy("s2", OrphanGuardAgeDaemonUp) {
		t.Fatal("an old real marker is not busy")
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(real, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(real, 0o600) })
		if !TypedGuardBusy("s2", OrphanGuardAgeDaemonUp) {
			t.Fatal("an old locked marker is not busy")
		}
	}
}

// The daemon's guard sweep removes old corrupt markers of every session, and nothing else.
func TestSweepCorruptTypedGuards(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	age := OrphanGuardAgeDaemonUp + time.Minute
	oldCorrupt := writeCorruptMarker(t, "s1", "req-1", age)
	youngCorrupt := writeCorruptMarker(t, "s2", "req-1", 0)
	// Valid JSON in a file named for another session is corrupt too.
	foreign, _ := typedGuardPath("s3", "req-1")
	if err := writeGuardFile(foreign, terminalGuardRecord{Session: "not-s3", Request: "req-1", PID: 123}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	_ = os.Chtimes(foreign, old, old)
	if err := AddTypedGuard("s4", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	valid, _ := typedGuardPath("s4", "req-1")
	_ = os.Chtimes(valid, old, old)
	if err := writeTerminalGuard("s5", "proof", terminalGuardRecord{Session: "s5", PID: 123}); err != nil {
		t.Fatal(err)
	}
	proof, _ := terminalGuardPath("s5", "proof")
	if err := os.WriteFile(proof, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(proof, old, old)
	if n := SweepCorruptTypedGuards(OrphanGuardAgeDaemonUp); n != 2 {
		t.Fatalf("swept %d, want 2", n)
	}
	for _, p := range []string{oldCorrupt, foreign} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("old corrupt marker %s survived", filepath.Base(p))
		}
	}
	for _, p := range []string{youngCorrupt, valid, proof} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("%s was removed: %v", filepath.Base(p), err)
		}
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		locked := writeCorruptMarker(t, "s6", "req-1", age)
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })
		_ = os.Chtimes(locked, old, old)
		SweepCorruptTypedGuards(OrphanGuardAgeDaemonUp)
		if _, err := os.Lstat(locked); err != nil {
			t.Fatal("a locked marker was swept")
		}
	}
}

// The fail-closed entry for a markers directory that cannot be listed is a placeholder too: hooks never send it as a
// request id, bind it or try to end it.
func TestUnlistableMarkersDirIsAPlaceholder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions as a non-root user")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := AddTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	path, _ := typedGuardPath("s1", "req-1")
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	guards := TypedGuards("s1")
	if len(guards) != 1 || !guards[0].Placeholder || !strings.HasPrefix(guards[0].Request, "unreadable:") {
		t.Fatalf("unlistable dir guards = %+v, want one placeholder", guards)
	}
	if !TypedGuardBusy("s1", time.Nanosecond) {
		t.Fatal("an unlistable markers dir is not busy")
	}
}

// Codex owner turns: a corrupt marker guards while young, and is cleared (by the hook itself, as the daemon may be
// down) once older than the daemon-down orphan age; a locked marker always guards.
func TestCodexTurnGuardedClearsAnOldCorruptMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := writeCorruptMarker(t, "codex-1", "req-1", 0)
	if !CodexTurnGuarded("codex-1", "owner-turn", "") {
		t.Fatal("a young corrupt marker does not guard")
	}
	old := time.Now().Add(-OrphanGuardAgeDaemonDown - time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if CodexTurnGuarded("codex-1", "owner-turn", "") {
		t.Fatal("an old corrupt marker guards every owner Codex turn forever")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("the old corrupt marker was not cleared")
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		locked := writeCorruptMarker(t, "codex-2", "req-1", 0)
		if err := os.Chtimes(locked, old, old); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })
		if !CodexTurnGuarded("codex-2", "owner-turn", "") {
			t.Fatal("a locked marker does not guard")
		}
	}
}
