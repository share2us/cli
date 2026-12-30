// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 6: one test (or more) per finding, at the wiring level.

// lockedNotifier records desktop notices from any goroutine.
type lockedNotifier struct {
	mu   sync.Mutex
	msgs []string
}

func (n *lockedNotifier) Info(_, message string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.msgs = append(n.msgs, message)
}
func (n *lockedNotifier) SupportsActions() bool { return false }

func (n *lockedNotifier) has(sub string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, m := range n.msgs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

// restartWith starts a second daemon on the same disk and windows with its own notifier. flushFirst false leaves
// the first daemon's disk as it is (a killed daemon never flushes).
func (r *leaseRig) restartWith(n Notifier, flushFirst bool) *Runtime {
	r.t.Helper()
	if flushFirst {
		r.rt.leases().flush()
	}
	rt2 := &Runtime{notifier: n}
	rt2.zellij = r.z
	rt2.processPane = r.rt.processPane
	r.wireCaller(rt2)
	rt2.leases().setBridge(r.c, false, nil)
	rt2.leases().restore()
	r.timings(rt2, time.Millisecond, time.Hour)
	r.t.Cleanup(func() { rt2.leases().flush() })
	return rt2
}

// 1. A sweep over an idle window changes nothing on disk, so it writes nothing; a real change still writes.
func TestLeaseReview6_IdleSweepWritesNothing(t *testing.T) {
	var writes atomic.Int32
	old := leaseSave
	leaseSave = func(path string, snap lease.Snapshot) error {
		writes.Add(1)
		return old(path, snap)
	}
	t.Cleanup(func() { leaseSave = old })
	r := newLeaseRig(t)
	r.deliver("req-a")
	r.rt.leases().flush()
	writes.Store(0)
	for range 5 {
		r.sweep(2 * time.Millisecond)
	}
	if n := writes.Load(); n != 0 {
		t.Fatalf("idle sweeps wrote the lease file %d times", n)
	}
	r.report("req-a", "the result")
	r.rt.leases().flush()
	if writes.Load() == 0 {
		t.Fatal("a report was never saved")
	}
}

// 2. Pastes queued for three windows behind a slow one each get their full PasteTimeout from when they start, not
// from when the machine emitted them: none is timed out (and skipped as stale) while it waits its turn.
func TestLeaseReview6_QueuedPastesTimeOutFromTheirStart(t *testing.T) {
	r := newLeaseRig(t)
	tl := r.rt.leases()
	var clockMu sync.Mutex
	now := time.Now()
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	tl.mu.Lock()
	tl.m.SetClock(clock)
	tl.mu.Unlock()

	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var typedMu sync.Mutex
	var typed []string
	ids := []string{"req-a", "req-b", "req-c"}
	for i, id := range ids {
		slow := i == 0
		d := &leaseDelivery{req: clicore.AgentRequest{ID: id, Tool: "claude", TargetSessionID: "s-" + id}, client: r.c,
			logf: func(string, ...any) {}}
		d.paste = func(ctx context.Context, deferred bool) pasteOutcome {
			typedMu.Lock()
			typed = append(typed, id)
			typedMu.Unlock()
			if slow {
				started <- struct{}{}
				<-release
			}
			return pasteConfirmed
		}
		pid := 900 + i
		tl.mu.Lock()
		tl.dels[id] = d
		effs := tl.applyLocked(func(m *lease.Manager) []lease.Effect {
			return m.Deliver(lease.Delivery{Request: id, Session: "s-" + id, Window: leaseWin("s-"+id, pid), Agent: lease.Claude, PID: pid})
		})
		tl.mu.Unlock()
		tl.enqueue(effs...)
	}
	<-started // req-a's paste runs; req-b and req-c wait behind it on the effect worker
	advance(lease.PasteTimeout + 5*time.Second)
	for i, id := range ids[1:] {
		win := leaseWin("s-"+id, 901+i)
		tl.fire(func(m *lease.Manager) []lease.Effect { return m.Screen(win, false, false) })
	}
	close(release)
	tl.flush()
	typedMu.Lock()
	got := strings.Join(typed, ",")
	typedMu.Unlock()
	if got != "req-a,req-b,req-c" {
		t.Fatalf("typed %q: a queued paste timed out before it started", got)
	}
	for _, id := range ids[1:] {
		if l := leaseOf(r.rt, id); l.Unverified || l.Entered != lease.EnterYes {
			t.Fatalf("%s = %+v", id, l)
		}
	}
}

// 3a. After a restart, a cancel of a restored lease whose task was submitted (Enter pressed) never says it was not
// submitted.
func TestLeaseReview6_RestoredSubmittedLeaseCancelSaysNothingFalse(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	if l := leaseOf(r.rt, "req-a"); l.Entered != lease.EnterYes {
		t.Fatalf("lease = %+v", l)
	}
	n := &lockedNotifier{}
	rt2 := r.restartWith(n, true)
	r.c.cancel("req-a")
	rt2.leases().sweep(context.Background())
	rt2.leases().flush()
	if st := leaseOf(rt2, "req-a").State; st == lease.Typed || st == lease.Owned {
		t.Fatalf("the cancel was not applied (state %s)", st)
	}
	if n.has("NOT submitted") {
		t.Fatalf("a submitted task was called not submitted: %q", n.msgs)
	}
}

// 3b. ...while a restored lease known to be unsubmitted (saved Entered=no: cancelled before Enter) still gets the
// notice. (Since round 8 an unconfirmed paste is saved as unknown and gets none: TestLeaseReview8_UnconfirmedPasteClaimsNothing.)
func TestLeaseReview6_RestoredUnsubmittedLeaseCancelStillNotifies(t *testing.T) {
	r := newLeaseRig(t)
	saveLeases(t, lease.Lease{Request: "req-a", Session: "win-1", Window: rigWin(), Agent: lease.Claude, PID: rigPID,
		ProcStart: 777, State: lease.Typed, Unverified: true, PasteSent: true, Entered: lease.EnterNo, Opened: time.Now(), Seq: 1})
	n := &lockedNotifier{}
	rt2 := r.restartWith(n, false)
	if l := leaseOf(rt2, "req-a"); l.Entered != lease.EnterNo {
		t.Fatalf("restored lease = %+v", l)
	}
	r.c.cancel("req-a")
	rt2.leases().sweep(context.Background())
	rt2.leases().flush()
	if !n.has("NOT submitted") {
		t.Fatalf("no notice for a cancelled task left unsent in the input: %q", n.msgs)
	}
}

// 4. A daemon killed right after the paste and Enter, before its background save ran, still has the lease on disk
// (saved synchronously around the paste): the restarted daemon knows it was submitted and a second hand-over never
// types it again. Killed in the middle of the paste, the lease is on disk too (as handed to Paste), so it comes back
// typed and unverified and is never typed again either.
func TestLeaseReview6_KilledBeforeTheBackgroundSaveNeverRetypes(t *testing.T) {
	leaseAsyncSaves.Store(false)
	t.Cleanup(func() { leaseAsyncSaves.Store(true) })
	r := newLeaseRig(t)
	path, err := typedLeasesPath()
	if err != nil {
		t.Fatal(err)
	}
	var midPaste []byte
	var midErr error
	r.z.onPaste = func() { midPaste, midErr = os.ReadFile(path) } // killed while the text lands
	r.rt.handleInject(context.Background(), r.c, typedRunner(r.dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-a", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "task req-a"}))
	r.waitPastes()
	r.z.onPaste = nil
	if r.pastes("request req-a:") != 1 || r.z.enters() == 0 {
		t.Fatalf("not typed and submitted (pastes %d)", r.pastes("request req-a:"))
	}
	// Killed here: only what the synchronous saves wrote is on disk.
	saved, rerr := os.ReadFile(path)
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		t.Fatal(rerr)
	}
	r.rt.leases().flush() // the test's own cleanup of the dead daemon's workers (it writes the file again)...
	if rerr != nil {
		_ = os.Remove(path) // ...so the disk is put back as the kill left it
	} else if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	rt2 := r.restartWith(NoopNotifier{}, false)
	if l := leaseOf(rt2, "req-a"); l.State != lease.Typed || l.Unverified || l.Entered != lease.EnterYes {
		t.Fatalf("restored lease = %+v", l)
	}
	r.handOver(rt2, "req-a")
	if n := r.pastes("request req-a:"); n != 1 {
		t.Fatalf("typed %d times after the restart", n)
	}
	rt2.leases().flush()
	if midErr != nil {
		t.Fatalf("nothing on disk while the paste ran: %v", midErr)
	}
	if err := os.WriteFile(path, midPaste, 0o600); err != nil {
		t.Fatal(err)
	}
	rt3 := r.restartWith(NoopNotifier{}, false)
	if l := leaseOf(rt3, "req-a"); l.State != lease.Typed || !l.Unverified || l.Entered != lease.EnterUnknown {
		t.Fatalf("lease restored from the middle of its paste = %+v", l)
	}
	r.handOver(rt3, "req-a")
	if n := r.pastes("request req-a:"); n != 1 {
		t.Fatalf("typed %d times after a restart from the middle of the paste", n)
	}
}

// reminderPending brings req-a to the point where the next sweep types its reminder.
func (r *leaseRig) reminderPending() {
	r.t.Helper()
	r.timings(r.rt, time.Millisecond, 10*time.Millisecond)
	r.busy(true)
	r.deliver("req-a")
	r.busy(false)
	r.stop("p1", "")
}

// 5a. A reminder paste that lands but is not confirmed is not counted (ReminderFailed): its exact text is ours, so it
// is cleared, and Enter is never pressed.
func TestLeaseReview6_UnconfirmedReminderIsClearedAndNotCounted(t *testing.T) {
	r := newLeaseRig(t)
	n := &lockedNotifier{}
	r.rt.notifier = n
	r.reminderPending()
	enters := r.z.enters()
	reminder := lease.ReminderText("req-a")
	shown := false
	r.z.onDump = func() {
		// The first read after the reminder landed shows something else (Claude redrawing), so it is never
		// confirmed; the next read shows exactly the reminder.
		switch {
		case r.z.live.text == reminder && !shown:
			shown = true
			r.z.live.text = "?" + reminder
		case r.z.live.text == "?"+reminder:
			r.z.live.text = reminder
		}
	}
	r.sweep(20 * time.Millisecond)
	if r.pastes("has no report yet") != 1 {
		t.Fatalf("reminder pasted %d times", r.pastes("has no report yet"))
	}
	if st := r.state("req-a"); st == lease.Reminded {
		t.Fatal("an unconfirmed reminder was counted")
	}
	if l := leaseOf(r.rt, "req-a"); l.Reminded {
		t.Fatalf("lease = %+v", l)
	}
	if got := r.inputText(); got != "" {
		t.Fatalf("the reminder was left in the input: %q", got)
	}
	if r.z.enters() != enters {
		t.Fatal("Enter pressed on an unconfirmed reminder")
	}
	if n.has("reminder may be left") {
		t.Fatal("told the owner text may be left after clearing it")
	}
}

// 5b. When the input holds more than the reminder (the owner typed beside it), it is not ours to clear: not counted,
// left alone, and the owner is told.
func TestLeaseReview6_UnconfirmedReminderBesideOwnerTextNotifies(t *testing.T) {
	r := newLeaseRig(t)
	n := &lockedNotifier{}
	r.rt.notifier = n
	r.reminderPending()
	r.z.onPaste = func() {
		r.z.mu.Lock()
		if strings.Contains(r.z.live.text, "has no report yet") {
			r.z.live.text = "owner words " + r.z.live.text
		}
		r.z.mu.Unlock()
	}
	r.sweep(20 * time.Millisecond)
	if r.pastes("has no report yet") != 1 {
		t.Fatalf("reminder pasted %d times", r.pastes("has no report yet"))
	}
	if l := leaseOf(r.rt, "req-a"); l.Reminded || l.State == lease.Reminded {
		t.Fatalf("an unconfirmed reminder was counted: %+v", l)
	}
	if got := r.inputText(); !strings.HasPrefix(got, "owner words ") {
		t.Fatalf("the owner's text was touched: %q", got)
	}
	if !n.has("reminder may be left") {
		t.Fatalf("the owner was not told: %q", n.msgs)
	}
}

// resumeInOtherProcess makes otherPID (hook process otherPeer) the session's Claude process, as when the owner
// resumes win-1 in a new window after the first one closed.
func (r *leaseRig) resumeInOtherProcess() {
	r.setAlive(otherPID, true)
	parent := r.rt.channelCaller.parent
	r.rt.channelCaller.discover = func(context.Context) (map[int]DiscoveredSession, error) {
		return map[int]DiscoveredSession{otherPID: {PID: otherPID, SessionID: "win-1", Tool: "claude"}}, nil
	}
	r.rt.channelCaller.parent = func(pid int) (int, error) {
		if pid == otherPeer {
			return otherPID, nil
		}
		return parent(pid)
	}
}

// 6a. A late follow-up for a lease that ended when its process went away is accepted from a resumed process of the
// same session and project, and goes out once as the late follow-up.
func TestLeaseReview6_LateFollowUpFromAResumedWindow(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.setAlive(rigPID, false)
	r.sweep(0)
	if r.state("req-a") != lease.Ended || len(r.c.of("req-a", "failed")) != 1 {
		t.Fatalf("state %s, failed %q", r.state("req-a"), r.c.of("req-a", "failed"))
	}
	r.resumeInOtherProcess()
	resp := r.call(otherPeer, "channel-report", map[string]string{"request_id": "req-a", "result": "the late answer"})
	if !resp.OK {
		t.Fatalf("the resumed window's late follow-up was refused: %+v", resp)
	}
	got := r.c.of("req-a", "done")
	if len(got) != 1 || !strings.Contains(got[0], "the late answer") || !strings.Contains(got[0], lease.ReasonLateWindowClosed) {
		t.Fatalf("late follow-up = %q", got)
	}
}

// 6b. ...but not when the session is now bound to another project. (A lease still open stays with its own process:
// TestLeaseReview_SecondProcessCannotTouchTheFirstOnesLeases.)
func TestLeaseReview6_LateFollowUpNeedsTheSameProject(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	if leaseOf(r.rt, "req-a").Project == "" {
		t.Fatal("the lease has no project")
	}
	r.setAlive(rigPID, false)
	r.sweep(0)
	r.resumeInOtherProcess()
	// The session id is now bound in another project.
	list := mustBindings(t)
	for i := range list {
		if list[i].SessionID == "win-1" {
			list[i].Project = t.TempDir()
		}
	}
	if err := saveBindings(list); err != nil {
		t.Fatal(err)
	}
	if b, ok := BindingForSession(mustBindings(t), "win-1"); !ok || b.Project == leaseOf(r.rt, "req-a").Project {
		t.Fatalf("the session did not move to another project: %+v", b)
	}
	if resp := r.call(otherPeer, "channel-report", map[string]string{"request_id": "req-a", "result": "forged"}); resp.OK {
		t.Fatal("a late follow-up from another project's binding was accepted")
	}
	if got := r.c.of("req-a", "done"); len(got) != 0 {
		t.Fatalf("sent %q", got)
	}
}
