// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 2: one test (or more) per finding, at the wiring level.

// staleDraftNow makes the owner's draft in the input count as stale at once, already probed (not a suggestion).
func (r *leaseRig) staleDraftNow(text string) {
	r.t.Helper()
	old := draftStaleAfter
	draftStaleAfter = 0
	r.t.Cleanup(func() { draftStaleAfter = old })
	r.rt.typedBlockMu.Lock()
	r.rt.inputSeen, r.rt.draftKnown = map[string]string{"win-1": text}, map[string]string{"win-1": text}
	r.rt.draftSeen = map[string]seenDraft{"win-1": {text: text, since: time.Now().Add(-time.Minute)}}
	r.rt.typedBlockMu.Unlock()
	r.input(text)
}

// typedSlots is how many hourly typed-delivery slots the window has used (read by reserving one more).
func (r *leaseRig) typedSlots() int {
	r.t.Helper()
	n, _, err := r.rt.reserveTypedDelivery("win-1")
	if err != nil {
		r.t.Fatal(err)
	}
	r.rt.refundTypedDelivery("win-1")
	return n - 1
}

func (r *leaseRig) inputText() string {
	r.z.mu.Lock()
	defer r.z.mu.Unlock()
	return r.z.live.text
}

// queueBehindAPaste puts another lease's paste in flight in the machine, so the next delivery queues.
func (r *leaseRig) queueBehindAPaste() {
	tl := r.rt.leases()
	tl.mu.Lock()
	tl.applyLocked(func(m *lease.Manager) []lease.Effect {
		return m.Deliver(lease.Delivery{Request: "req-x", Session: "win-1", Window: rigWin(), Agent: lease.Claude, PID: rigPID, ProcStart: 777})
	})
	tl.mu.Unlock()
}

// 1. After a restart, the server hands back a request that ended here before it was ever typed (cancelled while it
// queued). Nothing is typed, and the owner's draft and the hourly slot end as they were. It does not wait either.
// (Since round 4 the hand-over stops at the resend check before any of that is taken; deliver's own ended paths are
// covered by TestLeaseReview4_DeliverOfAnEndedRequestIsDropped.)
func TestLeaseReview2_DroppedDeliveryGivesBackWhatItTook(t *testing.T) {
	r := newLeaseRig(t)
	r.queueBehindAPaste()
	r.deliver("req-a") // queued behind req-x: nothing typed
	tl := r.rt.leases()
	tl.fire(func(m *lease.Manager) []lease.Effect { return m.Cancel("req-a") })
	tl.fire(func(m *lease.Manager) []lease.Effect { return m.PasteResult("req-x", true) })
	tl.flush()
	tl.mu.Lock()
	tl.m.Forget("req-a") // gone from the leases; its id is still remembered as ended
	tl.mu.Unlock()
	rt2 := r.restart()
	if _, ok := rt2.leases().lease("req-a"); ok {
		t.Fatal("setup: the cancelled lease came back")
	}
	waiting := len(r.c.of("req-a", "waiting"))
	r.rt = rt2
	slots := r.typedSlots()
	r.staleDraftNow("my half-written draft")
	r.handOver(rt2, "req-a")
	if n := r.pastes("request req-a:"); n != 0 {
		t.Fatalf("typed %d times", n)
	}
	if got := r.inputText(); got != "my half-written draft" {
		t.Fatalf("input = %q, want the owner's draft back", got)
	}
	if got := r.typedSlots(); got != slots {
		t.Fatalf("slots used = %d, want %d (refunded)", got, slots)
	}
	if got := r.c.of("req-a", "waiting"); len(got) != waiting {
		t.Fatalf("the dropped attempt waits to be typed: %q", got)
	}
	rt2.parkMu.Lock()
	started := rt2.started["req-a"]
	rt2.parkMu.Unlock()
	if started {
		t.Fatal("the dropped attempt is still recorded as started")
	}
}

// 2a. A queued (deferred) paste sets a stale owner draft aside, types the task, and puts the draft back, as the
// immediate path does.
func TestLeaseReview2_DeferredPasteSetsAStaleDraftAside(t *testing.T) {
	r := newLeaseRig(t)
	r.queueBehindAPaste()
	r.deliver("req-b")
	r.staleDraftNow("the owner's old draft")
	tl := r.rt.leases()
	tl.fire(func(m *lease.Manager) []lease.Effect { return m.PasteResult("req-x", true) })
	tl.flush()
	if n := r.pastes("request req-b:"); n != 1 {
		t.Fatalf("typed %d times", n)
	}
	if got := r.inputText(); !strings.HasSuffix(got, "the owner's old draft") {
		t.Fatalf("input = %q, want the draft put back", got)
	}
}

// 2b. A lease that ends without its text ever being typed gives the hourly slot back.
func TestLeaseReview2_NotStartedLeaseRefundsItsSlot(t *testing.T) {
	r := newLeaseRig(t)
	r.queueBehindAPaste()
	slots := r.typedSlots()
	r.deliver("req-b")
	if got := r.typedSlots(); got != slots+1 {
		t.Fatalf("slots = %d, want %d", got, slots+1)
	}
	tl := r.rt.leases()
	tl.mu.Lock()
	tl.dels["req-b"].deadline = time.Now().Add(-time.Second)
	tl.mu.Unlock()
	r.sweep(0)
	if got := r.c.of("req-b", "failed"); len(got) != 1 || !strings.Contains(got[0], "before the task was typed") {
		t.Fatalf("failed = %q", got)
	}
	if got := r.typedSlots(); got != slots {
		t.Fatalf("slots = %d, want %d (refunded)", got, slots)
	}
}

// 4. A window whose pane cannot be found or read for typedDumpFailures sweeps in a row while its process lives ends
// its never-pasted pending leases, each with one final status. A lease whose text was pasted (reported, typed and
// queued in a busy window, or with its paste in flight) keeps the guard (rounds 3 and 5).
func TestLeaseReview2_UnreadableWindowEndsItsLeases(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a") // typed into the busy window: its text may sit queued there
	r.queueBehindAPaste()
	r.deliver("req-b") // queued behind req-x's paste: never pasted
	r.z.mu.Lock()
	r.z.sessionsErr = errors.New("zellij: no session")
	r.z.mu.Unlock()
	for i := 1; i < typedDumpFailures; i++ {
		r.sweep(0)
	}
	if !r.guarded() || r.c.finals("req-b") != 0 {
		t.Fatal("ended before the threshold")
	}
	r.sweep(0)
	if got := r.c.of("req-b", "failed"); len(got) != 1 || !strings.Contains(got[0], "can no longer be read") {
		t.Fatalf("req-b failed = %q", got)
	}
	for i := 0; i < 2*typedDumpFailures; i++ {
		r.sweep(0)
	}
	if r.c.finals("req-b") != 1 {
		t.Fatal("a second final status")
	}
	for _, id := range []string{"req-a", "req-x"} {
		if r.state(id) == lease.Ended || r.c.finals(id) != 0 {
			t.Fatalf("%s ended (state %s)", id, r.state(id))
		}
	}
	if !r.guarded() {
		t.Fatal("the guard dropped")
	}
}

// 4c. An owned lease (its turn may still run) is never ended by an unreadable window while its process lives.
func TestLeaseReview3_UnreadableWindowKeepsAnOwnedLease(t *testing.T) {
	r := newLeaseRig(t)
	r.deliver("req-a")
	r.ups("p1", taskPrompt("req-a"))
	if r.state("req-a") != lease.Owned {
		t.Fatalf("setup: state = %s", r.state("req-a"))
	}
	r.z.mu.Lock()
	r.z.sessionsErr = errors.New("zellij: no session")
	r.z.mu.Unlock()
	for i := 0; i < 3*typedDumpFailures; i++ {
		r.sweep(0)
	}
	if r.state("req-a") != lease.Owned || r.c.finals("req-a") != 0 || !r.guarded() {
		t.Fatalf("state %s, finals %d, guarded %v", r.state("req-a"), r.c.finals("req-a"), r.guarded())
	}
}

// 4b. Reads that fail now and then (fewer than the threshold in a row) end nothing.
func TestLeaseReview2_OccasionalReadFailuresEndNothing(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	for i := 0; i < 3*typedDumpFailures; i++ {
		r.z.mu.Lock()
		if i%typedDumpFailures == 0 {
			r.z.sessionsErr = nil
		} else {
			r.z.sessionsErr = errors.New("zellij: busy")
		}
		r.z.mu.Unlock()
		r.sweep(0)
	}
	if r.state("req-a") == lease.Ended {
		t.Fatal("ended on scattered read failures")
	}
}

// 5. Claude's ghost suggestion (undimmed in the dump) does not count as owner text: the reminder is typed.
func TestLeaseReview2_GhostSuggestionDoesNotBlockTheReminder(t *testing.T) {
	r := newLeaseRig(t)
	old := suggestionProbeWait
	suggestionProbeWait = time.Millisecond
	t.Cleanup(func() { suggestionProbeWait = old })
	r.timings(r.rt, time.Millisecond, 10*time.Millisecond)
	r.busy(true)
	r.deliver("req-a")
	r.busy(false)
	r.stop("p1", "")
	r.z.mu.Lock()
	r.z.live.text, r.z.live.suggestion = `Try "fix typecheck errors"`, true
	r.z.mu.Unlock()
	// First look at the text, then the same text again: probed, a suggestion, and the reminder replaces it.
	for i := 0; i < 4 && r.pastes("has no report yet") == 0; i++ {
		r.sweep(20 * time.Millisecond)
	}
	if n := r.pastes("has no report yet"); n != 1 || r.state("req-a") != lease.Reminded {
		t.Fatalf("reminders typed %d, state %s", n, r.state("req-a"))
	}
}

// 5b. An owner draft is still never typed over: the probe finds it is a draft and the reminder waits.
func TestLeaseReview2_OwnerDraftStillBlocksTheReminder(t *testing.T) {
	r := newLeaseRig(t)
	old := suggestionProbeWait
	suggestionProbeWait = time.Millisecond
	t.Cleanup(func() { suggestionProbeWait = old })
	r.timings(r.rt, time.Millisecond, 10*time.Millisecond)
	r.busy(true)
	r.deliver("req-a")
	r.busy(false)
	r.stop("p1", "")
	r.input("my own words")
	for i := 0; i < 4; i++ {
		r.sweep(20 * time.Millisecond)
	}
	if n := r.pastes("has no report yet"); n != 0 || r.inputText() != "my own words" {
		t.Fatalf("reminders typed %d, input %q", n, r.inputText())
	}
}

// 6. A slow save never delays the reply to a hook: events are applied after the reply and the machine is saved off
// that path, then written by a flush (as at shutdown).
func TestLeaseReview2_SlowSaveDoesNotBlockTheHookReply(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.rt.leases().flush()
	old := leaseSave
	leaseSave = func(path string, snap lease.Snapshot) error {
		time.Sleep(time.Second)
		return old(path, snap)
	}
	t.Cleanup(func() { leaseSave = old })
	ctl := r.rt.control()
	for _, req := range []daemonctl.Request{
		{PeerPID: rigPeer, Op: "lease-hook", Args: map[string]string{"event": "user-prompt-submit", "session": "win-1", "prompt_id": "p1", "prompt": "owner"}},
		{PeerPID: rigPeer, Op: "channel-report", Args: map[string]string{"request_id": "req-a", "result": "answer"}},
		{PeerPID: rigPeer, Op: "lease-hook", Args: map[string]string{"event": "stop", "session": "win-1", "prompt_id": "p1", "last_message": strings.Repeat("words ", 500)}},
		{PeerPID: rigPeer, Op: "channel-guarded", Args: map[string]string{"session": "win-1", "prompt_id": "p2"}},
	} {
		start := time.Now()
		resp := ctl(req)
		if took := time.Since(start); took > 200*time.Millisecond {
			t.Fatalf("%s %s took %s", req.Op, req.Args["event"], took)
		}
		if !resp.OK {
			t.Fatalf("%s refused: %+v", req.Op, resp)
		}
	}
	r.rt.leases().flush()
	path, _ := typedLeasesPath()
	snap, err := lease.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Leases) != 1 || !snap.Leases[0].HasReport {
		t.Fatalf("saved = %+v", snap.Leases)
	}
}

// 3. The turn's last reply from the transcript (a Stop whose last_assistant_message is empty): the latest turn only,
// and only the transcript's tail is read.
func TestTranscriptTurnLastReply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	lines := `{"type":"user","message":{"role":"user","content":"first prompt"}}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"old answer"}]}}` + "\n" +
		`{"type":"user","message":{"role":"user","content":"[Share2Us] from device d, request r1:\n\nip?"}}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Checking."}]}}` + "\n" +
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"ok"}]}}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"LAN 192.0.2.10/24"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TranscriptTurnLastReply(path); got != "LAN 192.0.2.10/24" {
		t.Fatalf("got %q", got)
	}
	if err := os.WriteFile(path, []byte(lines+`{"type":"user","message":{"role":"user","content":"next"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TranscriptTurnLastReply(path); got != "" {
		t.Fatalf("a new turn with no reply yet: %q", got)
	}
	// A transcript larger than the tail bound: the reply is still found, from the tail.
	big := strings.Repeat(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"filler"}]}}`+"\n", transcriptTailMax/80)
	if err := os.WriteFile(path, []byte(big+lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TranscriptTurnLastReply(path); got != "LAN 192.0.2.10/24" {
		t.Fatalf("got %q from a large transcript", got)
	}
}

// 1b. A restored, never-typed lease belongs to another Claude process in the same session. A hand-over that resolves
// to this process types nothing (the other window's lease holds it) and gives back what it took.
func TestLeaseReview2_LeaseInAnotherProcessWindowDropsTheHandOver(t *testing.T) {
	r := newLeaseRig(t)
	r.setAlive(otherPID, true)
	saveLeases(t, lease.Lease{Request: "req-p", Session: "win-1", Window: leaseWin("win-1", otherPID), Agent: lease.Claude,
		PID: otherPID, ProcStart: 777, State: lease.Pending, Opened: time.Now(), Seq: 1})
	rt2 := r.restart()
	r.rt = rt2
	slots := r.typedSlots()
	r.staleDraftNow("my half-written draft")
	r.handOver(rt2, "req-p")
	if n := r.pastes("request req-p:"); n != 0 {
		t.Fatalf("typed %d times into the wrong process's window", n)
	}
	if got := r.inputText(); got != "my half-written draft" {
		t.Fatalf("input = %q, want the owner's draft back", got)
	}
	if got := r.typedSlots(); got != slots {
		t.Fatalf("slots used = %d, want %d (refunded)", got, slots)
	}
	if l := leaseOf(rt2, "req-p"); l.State != lease.Pending || l.Window != leaseWin("win-1", otherPID) {
		t.Fatalf("the other window's lease changed: %+v", l)
	}
}

// --- PR #223 review round 3 ---

// 3. A paste that errors and provably never lands (the same idle Claude pane shows an empty input after the settle)
// typed nothing: the owner's draft goes back at once and the lease types the task again later, entered once.
func TestLeaseReview3_ErroredPasteThatNeverLandedIsTypedAgain(t *testing.T) {
	r := newLeaseRig(t)
	old := pasteErrSettle
	pasteErrSettle = 50 * time.Millisecond
	t.Cleanup(func() { pasteErrSettle = old })
	var lost int
	r.z.pasteErrs, r.z.pasteErrLost = 1, true // the first paste reports an error and never lands
	r.z.onPasteErr = func() { lost++ }
	r.staleDraftNow("my half-written draft")
	r.handOver(r.rt, "req-a")
	if l := leaseOf(r.rt, "req-a"); l.State != lease.Pending || l.PasteSent {
		t.Fatalf("after the lost paste: %+v", l)
	}
	if got := r.inputText(); got != "my half-written draft" {
		t.Fatalf("input = %q, want the owner's draft back", got)
	}
	if r.z.enters() != 0 || len(r.c.of("req-a", "running")) != 0 {
		t.Fatal("entered a paste that never landed")
	}
	time.Sleep(lease.PasteRetryAfter + 100*time.Millisecond)
	for i := 0; i < 20 && r.z.enters() == 0; i++ {
		r.sweep(20 * time.Millisecond)
	}
	if r.z.enters() != 1 || lost != 1 || r.pastes("request req-a:") != 1 {
		t.Fatalf("enters %d, lost pastes %d, landed pastes %d", r.z.enters(), lost, r.pastes("request req-a:"))
	}
	if got := r.inputText(); got != "my half-written draft" {
		t.Fatalf("input = %q, want the draft back after the task", got)
	}
}

// 1. The `s2u agent hook` process exits right after its reply, before the event worker runs: its parent can no
// longer be looked up then. The caller was resolved (or its ancestry captured) on the reply path, so the event still
// reaches its window: with a fresh discovery, and with none (resolved in the worker from the captured ancestry).
func TestLeaseReview3_HookCallerThatExitsAfterTheReply(t *testing.T) {
	for _, warm := range []bool{true, false} {
		r := newLeaseRig(t)
		r.deliver("req-a")
		rt := r.rt
		var gone atomic.Bool
		rt.channelCaller.parent = func(pid int) (int, error) {
			if gone.Load() {
				return 0, errors.New("no such process")
			}
			if pid == rigPeer {
				return rigPID, nil
			}
			return 1, nil
		}
		rt.channelCaller.mu.Lock()
		rt.channelCaller.known, rt.channelCaller.sessions, rt.channelCaller.sessionsAt = nil, nil, time.Time{}
		rt.channelCaller.mu.Unlock()
		if warm {
			rt.channelCaller.warm()
		}
		tl := rt.leases()
		release := make(chan struct{})
		tl.post(func() { <-release }) // the worker is busy: the event is applied only after the hook has exited
		resp := rt.control()(daemonctl.Request{PeerPID: rigPeer, Op: "lease-hook",
			Args: map[string]string{"event": "user-prompt-submit", "session": "win-1", "prompt_id": "p1", "prompt": taskPrompt("req-a")}})
		if !resp.OK {
			t.Fatalf("warm=%v: refused: %+v", warm, resp)
		}
		gone.Store(true)
		close(release)
		tl.flush()
		if got := r.state("req-a"); got != lease.Owned {
			t.Fatalf("warm=%v: state = %s, want owned (the hook's event was dropped)", warm, got)
		}
	}
}
