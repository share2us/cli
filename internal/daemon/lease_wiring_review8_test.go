// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 8: one test (or more) per finding, at the wiring level. (Finding 3, placeholder markers, is in
// the hook's package: TestPlaceholderMarkerWithNoDaemonLeaseClears.)

// 1. Two saves of the final records that overlap never land out of order: the newer record is on disk at the end.
func TestLeaseReview8_FinalsSavesLandInOrder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	rt := &Runtime{notifier: NoopNotifier{}}
	tl := rt.leases()
	var first atomic.Bool
	paused := make(chan struct{})
	secondDone := make(chan struct{})
	finalsSnapshotHook = func() {
		if first.CompareAndSwap(false, true) {
			close(paused)
			select { // the first save waits here, its snapshot taken, while the second runs
			case <-secondDone:
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	t.Cleanup(func() { finalsSnapshotHook = nil })
	now := time.Now()
	tl.mu.Lock()
	tl.finals["req-a"] = &finalRecord{Request: "req-a", Status: "done", Text: "a", At: now}
	tl.mu.Unlock()
	firstDone := make(chan struct{})
	go func() { tl.saveFinals(); close(firstDone) }()
	<-paused
	tl.mu.Lock()
	tl.finals["req-b"] = &finalRecord{Request: "req-b", Status: "done", Text: "b", At: now.Add(time.Second)}
	tl.mu.Unlock()
	go func() { tl.saveFinals(); close(secondDone) }()
	<-firstDone
	<-secondDone
	data, err := os.ReadFile(typedFinalsPath(tl.path))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"req-b"`) {
		t.Fatalf("the newer record was overwritten by an older save: %s", data)
	}
}

// 2a. An unconfirmed paste (the text may have landed; Enter may have been pressed) is saved as Enter unknown, so a
// cancel never claims it was not submitted.
func TestLeaseReview8_UnconfirmedPasteClaimsNothing(t *testing.T) {
	r := newLeaseRig(t)
	n := &lockedNotifier{}
	r.rt.notifier = n
	old := pasteErrSettle
	pasteErrSettle = 50 * time.Millisecond
	t.Cleanup(func() { pasteErrSettle = old })
	r.z.pasteErrs = 1
	r.z.onPasteErr = func() {
		r.z.mu.Lock()
		r.z.live.text = "owner words "
		r.z.mu.Unlock()
	}
	r.deliver("req-a")
	if l := leaseOf(r.rt, "req-a"); l.Entered != lease.EnterUnknown || !l.Unverified {
		t.Fatalf("lease = %+v", l)
	}
	r.c.cancel("req-a")
	r.sweep(0)
	if st := r.state("req-a"); st != lease.Lingering {
		t.Fatalf("the cancel was not applied (state %s)", st)
	}
	if n.has("NOT submitted") {
		t.Fatalf("claimed an unconfirmed paste was not submitted: %q", n.msgs)
	}
}

// 2b. A task cancelled before Enter is known not submitted: the notice still goes out.
func TestLeaseReview8_CancelledBeforeEnterStillNotifies(t *testing.T) {
	r := newLeaseRig(t)
	n := &lockedNotifier{}
	r.rt.notifier = n
	r.z.onPaste = func() { r.c.cancel("req-a") } // cancelled at the running claim, after the paste
	r.deliver("req-a")
	if l := leaseOf(r.rt, "req-a"); l.Entered != lease.EnterNo || r.z.enters() != 0 {
		t.Fatalf("lease = %+v, enters %d", l, r.z.enters())
	}
	if !n.has("NOT submitted") {
		t.Fatalf("no notice for a task cancelled before Enter: %q", n.msgs)
	}
}

// rigProject is the project win-1 is bound to in the rig.
func rigProject(t *testing.T) string {
	t.Helper()
	b, ok := BindingForSession(mustBindings(t), "win-1")
	if !ok {
		t.Fatal("win-1 is not bound")
	}
	return b.Project
}

// 4a. After a restart, a detached lease (never typed) of a window whose session was resumed in a new Claude process
// moves to that process's window when the server hands it over there, and is typed there once.
func TestLeaseReview8_DetachedLeaseMovesToTheResumedWindow(t *testing.T) {
	r := newLeaseRig(t)
	r.setAlive(otherPID, true) // the old process: still alive, but the session now runs in rigPID's window
	saveLeases(t, lease.Lease{Request: "req-a", Session: "win-1", Window: leaseWin("win-1", otherPID), Agent: lease.Claude,
		PID: otherPID, ProcStart: 777, State: lease.Pending, Project: rigProject(t), Opened: time.Now(), Seq: 1})
	rt2 := r.restartWith(NoopNotifier{}, false)
	if l := leaseOf(rt2, "req-a"); !l.Detached || l.Window != leaseWin("win-1", otherPID) {
		t.Fatalf("setup: restored lease = %+v", l)
	}
	r.handOver(rt2, "req-a") // discovered in rigPID's window
	if n := r.pastes("request req-a:"); n != 1 {
		t.Fatalf("typed %d times", n)
	}
	if l := leaseOf(rt2, "req-a"); l.Detached || l.Window != rigWin() || l.PID != rigPID {
		t.Fatalf("lease = %+v, want it in the new window", l)
	}
	r.handOver(rt2, "req-a")
	if n := r.pastes("request req-a:"); n != 1 {
		t.Fatalf("typed %d times after a second hand-over", n)
	}
}

// 4b. A detached, never-typed lease guards its window only for a short time after the restore.
func TestLeaseReview8_DetachedLeaseGuardIsBounded(t *testing.T) {
	r := newLeaseRig(t)
	saveLeases(t, lease.Lease{Request: "req-a", Session: "win-1", Window: rigWin(), Agent: lease.Claude,
		PID: rigPID, ProcStart: 777, State: lease.Pending, Project: rigProject(t), Opened: time.Now(), Seq: 1})
	rt2 := r.restartWith(NoopNotifier{}, false)
	if on, _, _ := rt2.leases().guarded("win-1"); !on {
		t.Fatal("not guarded right after the restore")
	}
	old := detachedGuardMax
	detachedGuardMax = 0
	t.Cleanup(func() { detachedGuardMax = old })
	if on, _, _ := rt2.leases().guarded("win-1"); on {
		t.Fatal("a detached, never-typed lease still guards after the bound")
	}
}

// 5. An ended request handed over again (after a restart) gives back the slot and the owner's draft, and keeps its
// start record: it did start here, so it is never parked to run again.
func TestLeaseReview8_EndedRequestKeepsItsStartRecord(t *testing.T) {
	r := newLeaseRig(t)
	r.queueBehindAPaste()
	r.deliver("req-b")
	tl := r.rt.leases()
	tl.fire(func(m *lease.Manager) []lease.Effect { return m.Deadline("req-b") })
	tl.flush()
	if r.c.finals("req-b") != 1 {
		t.Fatal("setup: no final")
	}
	rt2 := r.restart()
	r.rt = rt2
	slots := r.typedSlots()
	r.staleDraftNow("my half-written draft")
	binding, _ := BindingForSession(mustBindings(t), "win-1")
	session := typedRunner(r.dir).discovered[0]
	req := clicore.AgentRequest{ID: "req-b", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "task req-b"}
	if !rt2.typedInject(context.Background(), r.c, typedRunner(r.dir), keyedDeps(), req, binding, session,
		"task req-b", "task req-b", "", r.dir, 0, false) {
		t.Fatal("the ended request was sent back to the wait")
	}
	rt2.leases().flush()
	if n := r.pastes("request req-b:"); n != 0 {
		t.Fatalf("typed %d times", n)
	}
	if got := r.inputText(); got != "my half-written draft" {
		t.Fatalf("input = %q, want the owner's draft back", got)
	}
	if got := r.typedSlots(); got != slots {
		t.Fatalf("slots used = %d, want %d (refunded)", got, slots)
	}
	rt2.parkMu.Lock()
	started, parked := rt2.started["req-b"], rt2.parked["req-b"]
	rt2.parkMu.Unlock()
	if !started || parked {
		t.Fatalf("started %v, parked %v: the start record was erased", started, parked)
	}
}
