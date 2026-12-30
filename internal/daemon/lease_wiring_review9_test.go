// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 9: one test (or more) per finding, at the wiring level.

func (r *leaseRig) keysTyped(key string) int {
	r.z.mu.Lock()
	defer r.z.mu.Unlock()
	n := 0
	for _, k := range r.z.keys {
		if k == key {
			n++
		}
	}
	return n
}

// 1. The sweep never types a probe key into the window, however long a stable text sits in the input while a lease
// is open (the owner may be typing it).
func TestLeaseReview9_SweepNeverProbesTheInput(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.busy(false)
	r.stop("p1", "")
	r.input("the owner is typing this")
	for range 5 {
		r.sweep(5 * time.Millisecond)
	}
	if n := r.keysTyped("x"); n != 0 {
		t.Fatalf("the sweep typed %d probe keys into the owner's input", n)
	}
	if got := r.inputText(); got != "the owner is typing this" {
		t.Fatalf("input = %q", got)
	}
}

// 1b. ...and a reminder still never types over an owner draft: it is probed once, right before the reminder would be
// typed, and nothing is typed into it.
func TestLeaseReview9_ReminderProbesOnceBeforeTyping(t *testing.T) {
	r := newLeaseRig(t)
	old := suggestionProbeWait
	suggestionProbeWait = time.Millisecond
	t.Cleanup(func() { suggestionProbeWait = old })
	r.timings(r.rt, time.Millisecond, 10*time.Millisecond)
	r.busy(true)
	r.deliver("req-a")
	r.busy(false)
	r.stop("p1", "")
	r.input("my own draft")
	for range 6 {
		r.sweep(20 * time.Millisecond)
	}
	if n := r.pastes("has no report yet"); n != 0 {
		t.Fatalf("reminder typed %d times into a draft", n)
	}
	if n := r.keysTyped("x"); n != 1 {
		t.Fatalf("probed %d times, want once", n)
	}
	if got := r.inputText(); got != "my own draft" || r.state("req-a") == lease.Reminded {
		t.Fatalf("input %q, state %s", got, r.state("req-a"))
	}
}

// 2. A final status decided while there is no connection to the server (restored before the bridge started) is
// saved in the finals outbox at once: a daemon that stops before its bridge starts still sends it after the next
// start.
func TestLeaseReview9_FinalWithNoClientSurvivesAStop(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.setAlive(rigPID, false) // the window closes while the daemon is down
	rt2 := r.bareRestart()    // the restore fails req-a; no client yet
	rt2.leases().flush()
	if n := len(r.c.of("req-a", "failed")); n != 0 {
		t.Fatalf("setup: sent with no client (%d)", n)
	}
	// rt2 stops before its bridge starts. The next daemon sends the final.
	rt3 := r.restartWith(NoopNotifier{}, false)
	rt3.leases().sweep(context.Background())
	rt3.leases().flush()
	if got := r.c.of("req-a", "failed"); len(got) != 1 {
		t.Fatalf("failed = %q, want the final sent once after the next start", got)
	}
}

// restoreDetached leaves rt2 with req-a restored detached in rig's window (never typed, no text here).
func (r *leaseRig) restoreDetached() *Runtime {
	r.t.Helper()
	saveLeases(r.t, lease.Lease{Request: "req-a", Session: "win-1", Window: rigWin(), Agent: lease.Claude,
		PID: rigPID, ProcStart: 777, State: lease.Pending, Project: rigProject(r.t), Opened: time.Now(), Seq: 1})
	rt2 := r.restartWith(NoopNotifier{}, false)
	if l := leaseOf(rt2, "req-a"); !l.Detached {
		r.t.Fatalf("setup: restored lease = %+v", l)
	}
	return rt2
}

// 3. An ended detached lease is never taken over by a hand-over in its own window: no new marker, nothing queued;
// it goes to the ended path.
func TestLeaseReview9_EndedDetachedLeaseIsNotTakenOver(t *testing.T) {
	r := newLeaseRig(t)
	rt2 := r.restoreDetached()
	tl := rt2.leases()
	tl.fire(func(m *lease.Manager) []lease.Effect { return m.Deadline("req-a") })
	tl.flush()
	if l := leaseOf(rt2, "req-a"); l.State != lease.Ended || !l.Detached {
		t.Fatalf("setup: lease = %+v", l)
	}
	d := &leaseDelivery{req: clicore.AgentRequest{ID: "req-a", Tool: "claude", TargetSessionID: "win-1"}, client: r.c,
		logf: func(string, ...any) {}, project: rigProject(t), paste: func(context.Context, bool) pasteOutcome {
			t.Fatal("typed an ended request")
			return pasteConfirmed
		}}
	if got := tl.deliver(context.Background(), d, rigPID, false); got != deliverEnded {
		t.Fatalf("deliver = %v, want ended", got)
	}
	tl.flush()
	if TypedGuardOpen("win-1", "req-a") {
		t.Fatal("an ended lease got a new marker")
	}
}

// 4. A detached, never-typed lease stops holding the session for channel deliveries and the hooks (openIn) after the
// same bound as the guard.
func TestLeaseReview9_DetachedLeaseStopsHoldingTheSession(t *testing.T) {
	r := newLeaseRig(t)
	rt2 := r.restoreDetached()
	if n := rt2.leases().openIn("win-1"); n != 1 {
		t.Fatalf("openIn = %d right after the restore", n)
	}
	old := detachedGuardMax
	detachedGuardMax = 0
	t.Cleanup(func() { detachedGuardMax = old })
	if n := rt2.leases().openIn("win-1"); n != 0 {
		t.Fatalf("openIn = %d after the bound", n)
	}
}

// badLeaseFiles lists the lease files moved aside.
func badLeaseFiles(t *testing.T, path string) []string {
	t.Helper()
	m, err := filepath.Glob(path + ".bad-*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// 5. A lease file that cannot be loaded (corrupt, or another file version) is never overwritten: it is moved aside
// once this daemon holds the lock, and the markers on disk keep guarding.
func TestLeaseReview9_UnreadableLeaseFileIsMovedAsideNotOverwritten(t *testing.T) {
	for name, content := range map[string]string{
		"corrupt":       "{not json",
		"other version": `{"version":99,"leases":[{"request":"req-z","session":"win-1"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			path, err := typedLeasesPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := AddTypedGuard("win-1", "req-z", rigPID); err != nil {
				t.Fatal(err)
			}
			rt := &Runtime{notifier: NoopNotifier{}}
			tl := rt.leases()
			tl.holdPersist()
			tl.restore()
			tl.flush()
			if got, _ := os.ReadFile(path); string(got) != content || len(badLeaseFiles(t, path)) != 0 {
				t.Fatal("the file was touched before this daemon held the lock")
			}
			tl.enablePersist()
			tl.flush()
			bad := badLeaseFiles(t, path)
			if len(bad) != 1 {
				t.Fatalf("moved aside: %v", bad)
			}
			if got, _ := os.ReadFile(bad[0]); string(got) != content {
				t.Fatalf("the moved file = %q", got)
			}
			if !TypedGuardOpen("win-1", "req-z") {
				t.Fatal("the unreadable file's task lost its marker")
			}
			// Saving works again, into a new file.
			tl.fire(func(m *lease.Manager) []lease.Effect { return m.Stale() })
			tl.flush()
			if got, err := os.ReadFile(path); err != nil || string(got) == content {
				t.Fatalf("no new lease file (%v)", err)
			}
		})
	}
}
