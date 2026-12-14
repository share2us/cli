package daemon

import (
	"os"
	"testing"
	"time"
)

// RCA 2026-12-11: a typed-guard marker that nothing holds any more must stop blocking every tool call.
func TestClearOrphanTypedGuard(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const session, request = "sess-1", "run:abc"
	if err := beginTypedGuard(session, request, 4242, false); err != nil {
		t.Fatal(err)
	}
	if ClearOrphanTypedGuard(session, request, OrphanGuardAgeDaemonUp) {
		t.Fatal("a fresh marker was cleared (the hop may still be registering)")
	}
	if TypedGuardRequest(session) != request {
		t.Fatal("fresh marker lost")
	}
	path, _ := terminalGuardPath(session, "active")
	old := time.Now().Add(-OrphanGuardAgeDaemonUp - time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if ClearOrphanTypedGuard(session, "someone-else", OrphanGuardAgeDaemonUp) || TypedGuardRequest(session) != request {
		t.Fatal("cleared a different request's marker")
	}
	if ClearOrphanTypedGuard(session, request, OrphanGuardAgeDaemonDown) {
		t.Fatal("daemon-down grace not respected")
	}
	if !ClearOrphanTypedGuard(session, request, OrphanGuardAgeDaemonUp) || TypedGuardRequest(session) != "" {
		t.Fatal("an old orphan marker was not cleared")
	}
	if ClearOrphanTypedGuard(session, "", OrphanGuardAgeDaemonUp) {
		t.Fatal("cleared with no request")
	}
}
