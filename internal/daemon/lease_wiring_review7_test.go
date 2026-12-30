// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 7: one test (or more) per finding, at the wiring level.

// 1. A queued (deferred) paste never takes Claude's ghost suggestion for a stale draft: it is not set aside, and it is
// never typed back afterwards as real text.
func TestLeaseReview7_DeferredPasteNeverTypesASuggestionBack(t *testing.T) {
	r := newLeaseRig(t)
	oldWait, oldStale := suggestionProbeWait, draftStaleAfter
	suggestionProbeWait, draftStaleAfter = time.Millisecond, 0
	t.Cleanup(func() { suggestionProbeWait, draftStaleAfter = oldWait, oldStale })
	r.queueBehindAPaste()
	r.deliver("req-b")
	const ghost = `Try "refactor the parser"`
	// The suggestion has stood in the input long enough to count as a stale draft, and was never probed.
	r.z.mu.Lock()
	r.z.live.text, r.z.live.suggestion = ghost, true
	r.z.mu.Unlock()
	r.rt.typedBlockMu.Lock()
	r.rt.inputSeen = map[string]string{"win-1": ghost}
	r.rt.draftSeen = map[string]seenDraft{"win-1": {text: ghost, since: time.Now().Add(-time.Minute)}}
	r.rt.typedBlockMu.Unlock()
	tl := r.rt.leases()
	tl.fire(func(m *lease.Manager) []lease.Effect { return m.PasteResult("req-x", true) })
	tl.flush()
	if n := r.pastes("request req-b:"); n != 1 {
		t.Fatalf("typed %d times", n)
	}
	if n := r.pastes(ghost); n != 0 {
		t.Fatalf("the suggestion was typed back as text %d times", n)
	}
	if got := r.inputText(); strings.Contains(got, ghost) && !strings.Contains(got, "req-b") {
		t.Fatalf("input = %q", got)
	}
}

// 2a. An errored paste whose watch cannot cover the whole pasteErrSettle (the paste's budget cuts it) is never called
// "never landed": it stays unconfirmed and is never typed again.
func TestLeaseReview7_ShortWatchNeverRetypes(t *testing.T) {
	r := newLeaseRig(t)
	oldMax, oldSettle := pasteTaskMax, pasteErrSettle
	pasteTaskMax, pasteErrSettle = 300*time.Millisecond, time.Hour
	t.Cleanup(func() { pasteTaskMax, pasteErrSettle = oldMax, oldSettle })
	r.z.pasteErrs, r.z.pasteErrLost = 1, true // errors and never lands: the input stays empty on every read
	r.handOver(r.rt, "req-a")
	if l := leaseOf(r.rt, "req-a"); l.State != lease.Typed || !l.Unverified {
		t.Fatalf("lease = %+v, want typed and unverified", l)
	}
	time.Sleep(lease.PasteRetryAfter + 100*time.Millisecond)
	r.sweep(10 * time.Millisecond)
	if n := r.pastes("request req-a:"); n != 0 || r.z.enters() != 0 {
		t.Fatalf("retyped (%d landed pastes, %d enters)", n, r.z.enters())
	}
}

// 2b. One read in the watch that showed text (the paste landing, then cleared) is enough: never typed again.
func TestLeaseReview7_OneNonEmptyReadNeverRetypes(t *testing.T) {
	r := newLeaseRig(t)
	old := pasteErrSettle
	pasteErrSettle = 200 * time.Millisecond
	t.Cleanup(func() { pasteErrSettle = old })
	r.z.pasteErrs, r.z.pasteErrLost = 1, true
	errored := false
	r.z.onPasteErr = func() { errored = true }
	reads := 0
	r.z.onDump = func() {
		if !errored {
			return
		}
		reads++
		switch reads {
		case 2:
			r.z.live.text = "request req-a: half drawn" // seen once...
		case 3:
			r.z.live.text = "" // ...then gone again
		}
	}
	r.handOver(r.rt, "req-a")
	r.z.mu.Lock()
	r.z.onDump = nil
	r.z.mu.Unlock()
	if l := leaseOf(r.rt, "req-a"); l.State != lease.Typed || !l.Unverified {
		t.Fatalf("lease = %+v, want typed and unverified", l)
	}
	time.Sleep(lease.PasteRetryAfter + 100*time.Millisecond)
	r.sweep(10 * time.Millisecond)
	if n := r.pastes("request req-a:"); n != 0 {
		t.Fatalf("retyped %d times", n)
	}
}

// 3. A delivery into a window whose screen lists a queued owner prompt (no running-turn marker yet) reads it busy, as
// the sweep does: the task can never own the turn that runs the owner's queued prompt with it.
func TestLeaseReview7_QueuedOwnerPromptMakesTheWindowBusy(t *testing.T) {
	r := newLeaseRig(t)
	r.z.mu.Lock()
	r.z.live.queued = "the owner's own next question"
	r.z.mu.Unlock()
	r.deliver("req-a")
	r.z.mu.Lock()
	r.z.live.queued = ""
	r.z.mu.Unlock()
	// Claude runs the queued owner prompt and the task as one turn.
	r.ups("p1", "the owner's own next question\n"+taskPrompt("req-a"))
	if st := r.state("req-a"); st == lease.Owned {
		t.Fatal("the task owns the owner's queued turn")
	}
}

// 4. A server that does not answer the cancel poll never stalls the sweep: the poll runs on the net worker, bounded.
func TestLeaseReview7_StalledCancelPollNeverStallsTheSweep(t *testing.T) {
	r := newLeaseRig(t)
	old := statusSendTimeout
	statusSendTimeout = 300 * time.Millisecond
	t.Cleanup(func() { statusSendTimeout = old })
	r.busy(true)
	r.deliver("req-a")
	stall := make(chan struct{})
	r.c.mu.Lock()
	r.c.statusStall = stall
	r.c.mu.Unlock()
	done := make(chan struct{})
	go func() { r.rt.leases().sweep(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(stall)
		<-done
		t.Fatal("the sweep waited on the stalled server")
	}
	r.rt.leases().flush() // the stalled poll gave up at its timeout
	close(stall)
	r.c.mu.Lock()
	r.c.statusStall = nil
	r.c.mu.Unlock()
	r.c.cancel("req-a")
	r.sweep(0)
	if st := r.state("req-a"); st != lease.Lingering {
		t.Fatalf("the cancel was not applied through the net worker (state %s)", st)
	}
}

// 5. A queued paste whose lease was cancelled while the paste was handed off, and which then can never be typed
// (typed delivery turned off), ends at once: no paste left in flight to time out as unconfirmed, and the hourly slot
// goes back.
func TestLeaseReview7_RefusedPasteOfACancelledLeaseEnds(t *testing.T) {
	r := newLeaseRig(t)
	r.queueBehindAPaste()
	slots := r.typedSlots()
	r.deliver("req-b") // queued behind req-x: a slot taken, nothing typed
	if got := r.typedSlots(); got != slots+1 {
		t.Fatalf("setup: slots %d, want %d", got, slots+1)
	}
	tl := r.rt.leases()
	tl.mu.Lock()
	pasteEffs := tl.applyLocked(func(m *lease.Manager) []lease.Effect { return m.PasteResult("req-x", true) }) // req-b's Paste
	cancelEffs := tl.applyLocked(func(m *lease.Manager) []lease.Effect { return m.Cancel("req-b") })
	tl.mu.Unlock()
	if l := leaseOf(r.rt, "req-b"); l.State != lease.Lingering || !l.PasteInFlight {
		t.Fatalf("setup: lease = %+v", l)
	}
	list := mustBindings(t)
	for i := range list {
		if list[i].SessionID == "win-1" {
			list[i].TypedDeliveryDisabled = true
		}
	}
	if err := saveBindings(list); err != nil {
		t.Fatal(err)
	}
	tl.enqueue(cancelEffs...) // the cancelled status goes out while the paste is still handed off...
	tl.flush()
	tl.enqueue(pasteEffs...) // ...then the paste runs, and is refused
	tl.flush()
	if l := leaseOf(r.rt, "req-b"); l.State != "" && (l.State != lease.Ended || l.PasteInFlight) {
		t.Fatalf("lease = %+v, want ended with no paste in flight", l)
	}
	if n := r.pastes("request req-b:"); n != 0 {
		t.Fatalf("typed %d times", n)
	}
	if got := r.typedSlots(); got != slots {
		t.Fatalf("slots used = %d, want %d (refunded)", got, slots)
	}
}

// 6. A second daemon that loses the single-instance lock changes nothing on disk: the running daemon's lease file and
// guard markers stay exactly as they were.
func TestLeaseReview7_SecondDaemonLeavesTheRunningOnesFilesAlone(t *testing.T) {
	rtDir, err := os.MkdirTemp("/tmp", "s2u-ctl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rtDir) })
	t.Setenv("XDG_RUNTIME_DIR", rtDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	first := &Runtime{}
	closer, err := daemonctl.Listen(first.control())
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	// The running daemon's state: a lease in a window whose process this daemon would find gone, and its marker.
	const deadPID = 999999
	t.Cleanup(setProcHooks(func(pid int) bool { return pid != deadPID }, func(int) (uint64, bool) { return 0, false }))
	saveLeases(t, lease.Lease{Request: "req-a", Session: "win-1", Window: leaseWin("win-1", deadPID), Agent: lease.Claude,
		PID: deadPID, ProcStart: 1, State: lease.Typed, PasteSent: true, Opened: time.Now()})
	if err := AddTypedGuard("win-1", "req-a", deadPID); err != nil {
		t.Fatal(err)
	}
	path, err := typedLeasesPath()
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := Run(ctx, Options{}, noDeps()); err == nil {
		t.Fatal("a second daemon ran beside the first")
	}
	time.Sleep(300 * time.Millisecond) // a background save would have landed by now
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the lease file changed (%v):\n%s", err, after)
	}
	if !TypedGuardOpen("win-1", "req-a") {
		t.Fatal("the running daemon's guard marker was removed")
	}
}

// 6b. Once the lock is held (enablePersist), what the in-memory restore decided is written: the ended lease's marker
// goes, and the lease file is saved.
func TestLeaseReview7_EnablePersistWritesTheRestore(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const deadPID = 999998
	t.Cleanup(setProcHooks(func(pid int) bool { return pid != deadPID }, func(int) (uint64, bool) { return 0, false }))
	saveLeases(t, lease.Lease{Request: "req-a", Session: "win-1", Window: leaseWin("win-1", deadPID), Agent: lease.Claude,
		PID: deadPID, ProcStart: 1, State: lease.Typed, PasteSent: true, Opened: time.Now()})
	if err := AddTypedGuard("win-1", "req-a", deadPID); err != nil {
		t.Fatal(err)
	}
	path, err := typedLeasesPath()
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	rt := &Runtime{notifier: NoopNotifier{}}
	tl := rt.leases()
	tl.holdPersist()
	tl.restore()
	tl.flush()
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) || !TypedGuardOpen("win-1", "req-a") {
		t.Fatal("the in-memory restore wrote to disk")
	}
	tl.enablePersist()
	tl.flush()
	if TypedGuardOpen("win-1", "req-a") {
		t.Fatal("the ended lease's marker is still there")
	}
	if after, _ := os.ReadFile(path); bytes.Equal(before, after) {
		t.Fatal("the restore was never saved")
	}
}
