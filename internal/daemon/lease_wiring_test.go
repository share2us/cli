// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon/lease"
)

// Slice 2c wiring tests: the real delivery path (handleInject -> typedInject -> the lease manager), the real daemon
// control ops the window's hooks call, and the sweep, against a fake Zellij (liveInput models Claude's input box) and
// a fake server. They follow "Failing tests slice 2 starts from" in docs/design/guard-lease.md at the wiring level.

type leaseReport struct{ id, status, text string }

// leaseClient is the server: it records each report with its request id, can say a request was cancelled, and can
// refuse the "running" claim of a cancelled request (409 cancelled).
type leaseClient struct {
	fakeAgentClient
	mu        sync.Mutex
	got       []leaseReport
	cancelled map[string]bool
	// down: the next this many final reports (done, failed) do not reach the server (counted in lost, not recorded);
	// a negative value loses every one.
	down int
	lost int
	// stall, when set, makes every "waiting" report wait for it to close (or for the call's context to end): a
	// server that does not answer.
	stall chan struct{}
	// onStatusCheck, when set, runs (unlocked) at each AgentInjectStatus.
	onStatusCheck func(id string)
	// statusStall, when set, makes every AgentInjectStatus wait for it to close (or for the call's context to end).
	statusStall chan struct{}
}

func (c *leaseClient) AgentReportResult(ctx context.Context, id, status, result string) error {
	c.mu.Lock()
	stall := c.stall
	c.mu.Unlock()
	if stall != nil && status == "waiting" {
		select {
		case <-stall:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if (status == "done" || status == "failed") && c.down != 0 {
		if c.down > 0 {
			c.down--
		}
		c.lost++
		return errors.New("server unreachable")
	}
	if status == "running" && c.cancelled[id] {
		return &clicore.APIError{Status: 409, Code: "cancelled"}
	}
	c.got = append(c.got, leaseReport{id, status, result})
	return nil
}

func (c *leaseClient) AgentInjectStatus(ctx context.Context, id string) (clicore.AgentInjectState, error) {
	c.mu.Lock()
	hook, stall := c.onStatusCheck, c.statusStall
	c.mu.Unlock()
	if stall != nil {
		select {
		case <-stall:
		case <-ctx.Done():
			return clicore.AgentInjectState{}, ctx.Err()
		}
	}
	if hook != nil {
		hook(id)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancelled[id] {
		return clicore.AgentInjectState{Status: "cancelled"}, nil
	}
	return clicore.AgentInjectState{Status: "running"}, nil
}

func (c *leaseClient) cancel(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelled[id] = true
}

// of returns the reports for id with the given status.
func (c *leaseClient) of(id, status string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, r := range c.got {
		if r.id == id && r.status == status {
			out = append(out, r.text)
		}
	}
	return out
}

// finals counts the final statuses (done, failed) sent for id.
func (c *leaseClient) finals(id string) int {
	return len(c.of(id, "done")) + len(c.of(id, "failed"))
}

type leaseRig struct {
	t       *testing.T
	rt      *Runtime
	z       *fakeZellij
	dir     string
	c       *leaseClient
	aliveMu sync.Mutex
	alive   map[int]bool
}

const (
	rigPID  = 123 // the Claude process of window win-1
	rigPeer = 124 // a hook process inside it
)

func newLeaseRig(t *testing.T) *leaseRig {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{}
	r := &leaseRig{t: t, rt: runtime, z: z, dir: dir, c: &leaseClient{cancelled: map[string]bool{}}, alive: map[int]bool{rigPID: true}}
	t.Cleanup(setProcHooks(func(pid int) bool {
		r.aliveMu.Lock()
		defer r.aliveMu.Unlock()
		return r.alive[pid]
	}, func(int) (uint64, bool) { return 777, true }))
	r.wireCaller(runtime)
	oldRecheck := unverifiedRecheck
	unverifiedRecheck = []time.Duration{time.Millisecond, time.Millisecond}
	oldPoll := cancelPoll.Load()
	cancelPoll.Store(int64(time.Nanosecond))
	t.Cleanup(func() {
		runtime.leases().flush()
		unverifiedRecheck = oldRecheck
		cancelPoll.Store(oldPoll)
	})
	r.timings(runtime, time.Millisecond, time.Hour)
	return r
}

func (r *leaseRig) wireCaller(rt *Runtime) {
	rt.channelCaller.discover = func(context.Context) (map[int]DiscoveredSession, error) {
		return map[int]DiscoveredSession{rigPID: {PID: rigPID, SessionID: "win-1", Tool: "claude"}}, nil
	}
	rt.channelCaller.parent = func(pid int) (int, error) {
		if pid == rigPeer {
			return rigPID, nil
		}
		return 1, nil
	}
}

// timings sets the machine's quiet and idle periods (the design's 5 s and 45 s) for a test.
func (r *leaseRig) timings(rt *Runtime, quiet, idle time.Duration) {
	t := rt.leases()
	t.mu.Lock()
	t.m.QuietAfter, t.m.IdleAfter = quiet, idle
	t.mu.Unlock()
}

func (r *leaseRig) setAlive(pid int, alive bool) {
	r.aliveMu.Lock()
	defer r.aliveMu.Unlock()
	r.alive[pid] = alive
}

// deliver hands a task to the daemon as the server would, through handleInject.
func (r *leaseRig) deliver(id string) {
	r.t.Helper()
	r.rt.handleInject(context.Background(), r.c, typedRunner(r.dir), keyedDeps(),
		signedReq(r.t, clicore.AgentRequest{ID: id, Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "task " + id}))
	r.rt.leases().flush()
	if !r.rt.leases().known(id) {
		r.t.Fatalf("%s was not typed (reports %v)", id, r.c.got)
	}
}

func (r *leaseRig) call(peer int, op string, args map[string]string) daemonctl.Response {
	resp := r.rt.control()(daemonctl.Request{PeerPID: peer, Op: op, Args: args})
	r.rt.leases().flush()
	return resp
}

// hook runs a window hook op as the hook command sends it.
func (r *leaseRig) hook(event, promptID string, extra ...string) daemonctl.Response {
	args := map[string]string{"event": event, "session": "win-1", "prompt_id": promptID}
	for i := 0; i+1 < len(extra); i += 2 {
		args[extra[i]] = extra[i+1]
	}
	return r.call(rigPeer, "lease-hook", args)
}

// ups is UserPromptSubmit; prompt carries the request id when it is the typed task's own prompt.
func (r *leaseRig) ups(promptID, prompt string) {
	r.hook("user-prompt-submit", promptID, "prompt", prompt)
}
func (r *leaseRig) stop(promptID, last string) {
	r.hook("stop", promptID, "last_message", last)
}
func (r *leaseRig) interrupt(promptID string) { r.hook("interrupt", promptID) }

func (r *leaseRig) report(id, text string) {
	r.t.Helper()
	if resp := r.call(rigPeer, "channel-report", map[string]string{"request_id": id, "result": text}); !resp.OK {
		r.t.Fatalf("report %s refused: %+v", id, resp)
	}
}

// guarded asks the daemon what the PreToolUse hook asks.
func (r *leaseRig) guarded() bool {
	return r.call(rigPeer, "channel-guarded", map[string]string{"session": "win-1"}).OK
}

// sweep runs one lease sweep after the given pause (the machine's clock is real time).
func (r *leaseRig) sweep(pause time.Duration) {
	time.Sleep(pause)
	r.rt.leases().sweep(context.Background())
	r.rt.leases().flush()
}

func (r *leaseRig) busy(on bool) {
	r.z.mu.Lock()
	r.z.live.busy = on
	r.z.mu.Unlock()
}

func (r *leaseRig) input(text string) {
	r.z.mu.Lock()
	r.z.live.text = text
	r.z.mu.Unlock()
}

func (r *leaseRig) state(id string) lease.State {
	l, ok := r.rt.leases().lease(id)
	if !ok {
		return ""
	}
	return l.State
}

func (r *leaseRig) pastes(sub string) int {
	r.z.mu.Lock()
	defer r.z.mu.Unlock()
	n := 0
	for _, p := range r.z.pasted {
		if strings.Contains(p, sub) {
			n++
		}
	}
	return n
}

func (r *leaseRig) escs() int {
	r.z.mu.Lock()
	defer r.z.mu.Unlock()
	n := 0
	for _, k := range r.z.keys {
		if k == "Esc" {
			n++
		}
	}
	return n
}

func taskPrompt(id string) string {
	return "[Share2Us] from device dev-a, request " + id + ":\n\ntask " + id
}

// 1. Two tasks, one Stop: the reported one ends with its report, the other stays open and keeps the guard.
func TestLeaseWiring_AbsorbedIntoRunningTurn_OneStopTwoLeases(t *testing.T) {
	r := newLeaseRig(t)
	r.deliver("req-a")
	r.ups("p1", taskPrompt("req-a")) // req-a owns turn p1
	r.busy(true)
	r.deliver("req-b") // typed into the busy window (owner 2026-12-30)
	if r.pastes("request req-b:") != 1 || r.z.enters() != 2 {
		t.Fatalf("req-b not typed into the busy window: pastes %d, enters %d", r.pastes("request req-b:"), r.z.enters())
	}
	r.ups("p1", taskPrompt("req-b")) // absorbed: the running turn's id
	r.report("req-a", "answer a")
	r.stop("p1", "")
	if got := r.c.of("req-a", "done"); len(got) != 1 || got[0] != "answer a" {
		t.Fatalf("req-a done = %q", got)
	}
	if r.state("req-b") == lease.Ended || r.c.finals("req-b") != 0 {
		t.Fatalf("req-b ended with req-a's Stop: %s", r.state("req-b"))
	}
	if !r.guarded() || !TypedGuardOpen("win-1", "req-b") || TypedGuardOpen("win-1", "req-a") {
		t.Fatal("the window guard must stay on req-b's marker only")
	}
}

// 2. A task typed into a busy window runs later under an id no UserPromptSubmit announced: it ends only on its
// report, then quiet.
func TestLeaseWiring_QueuedLaterTurn_UnannouncedPromptID(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-b")
	r.busy(false)
	r.stop("p0", "the owner's turn") // the owner's turn ends
	r.sweep(5 * time.Millisecond)
	if r.state("req-b") == lease.Ended {
		t.Fatal("ended on the owner's turn end")
	}
	r.call(rigPeer, "channel-guarded", map[string]string{"session": "win-1", "prompt_id": "p2"}) // PreToolUse, new id
	r.report("req-b", "answer b")
	r.stop("p2", "")
	r.sweep(5 * time.Millisecond)
	if got := r.c.of("req-b", "done"); len(got) != 1 || got[0] != "answer b" {
		t.Fatalf("req-b done = %q", got)
	}
	if r.guarded() {
		t.Fatal("guard still on with no open lease")
	}
}

// 3. An Esc ends a reported task (done + the ended-early note) and moves an unreported one to interrupted.
func TestLeaseWiring_EscWithLeasesOpen(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.deliver("req-b")
	r.report("req-a", "answer a")
	r.interrupt("p1")
	if got := r.c.of("req-a", "done"); len(got) != 1 || !strings.Contains(got[0], lease.EndedEarlyNote) || !strings.HasSuffix(got[0], "answer a") {
		t.Fatalf("req-a done = %q", got)
	}
	if r.state("req-b") != lease.Interrupted || !r.guarded() {
		t.Fatalf("req-b = %s, guarded %v", r.state("req-b"), r.guarded())
	}
	if got := r.c.of("req-b", "running"); len(got) == 0 || !strings.Contains(got[len(got)-1], "interrupted") {
		t.Fatalf("req-b statuses = %q", got)
	}
}

// 4. The owner's own turns stay guarded until the last lease in the window ends.
func TestLeaseWiring_GuardOnWhileAnyLeaseOpen(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.deliver("req-b")
	r.report("req-a", "a")
	r.report("req-b", "b")
	if !r.guarded() {
		t.Fatal("not guarded with two open leases")
	}
	if !r.rt.releaseRequest("req-a") {
		t.Fatal("release refused")
	}
	r.rt.leases().flush()
	if !r.guarded() || len(TypedGuards("win-1")) != 1 {
		t.Fatalf("guard dropped with req-b open (markers %v)", TypedGuards("win-1"))
	}
	r.stop("p1", "")
	r.busy(false)
	r.sweep(5 * time.Millisecond)
	if r.guarded() || len(TypedGuards("win-1")) != 0 {
		t.Fatalf("guard still on after the last lease ended (markers %v)", TypedGuards("win-1"))
	}
}

// 5. A turn end never ends an unreported task, whatever its prompt id.
func TestLeaseWiring_UnreportedNeverEndsOnTurnEnd(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.busy(false)
	for _, id := range []string{"p1", "p2", ""} {
		r.stop(id, "some text")
		r.sweep(5 * time.Millisecond)
	}
	r.interrupt("p3")
	r.stop("p4", "")
	r.sweep(5 * time.Millisecond)
	if r.state("req-a") == lease.Ended || r.c.finals("req-a") != 0 || !r.guarded() {
		t.Fatalf("unreported lease ended on a turn end: %s, finals %d", r.state("req-a"), r.c.finals("req-a"))
	}
}

// 6. A reported task stays open while a new turn starts within the quiet period (its text may still be queued).
func TestLeaseWiring_ReportedHoldsWhileQueuedTurnStarts(t *testing.T) {
	r := newLeaseRig(t)
	r.timings(r.rt, 50*time.Millisecond, time.Hour)
	r.busy(true)
	r.deliver("req-a")
	r.report("req-a", "a")
	r.stop("p1", "")
	r.ups("p2", "the owner's next prompt") // a new turn starts before quiet
	r.busy(false)
	r.sweep(60 * time.Millisecond)
	if r.state("req-a") != lease.Reported || r.c.finals("req-a") != 0 {
		t.Fatalf("ended while a new turn ran: %s", r.state("req-a"))
	}
	r.stop("p2", "")
	r.sweep(60 * time.Millisecond)
	if got := r.c.of("req-a", "done"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("done = %q", got)
	}
}

// 7. A task typed into an idle window owns its turn: its report then its own Stop end it with no note.
func TestLeaseWiring_OwnStop_DoneWithoutNote(t *testing.T) {
	r := newLeaseRig(t)
	r.deliver("req-a")
	r.ups("p1", taskPrompt("req-a"))
	if r.state("req-a") != lease.Owned {
		t.Fatalf("state = %s, want owned", r.state("req-a"))
	}
	r.report("req-a", "the answer")
	r.stop("p1", "")
	if got := r.c.of("req-a", "done"); len(got) != 1 || got[0] != "the answer" {
		t.Fatalf("done = %q", got)
	}
}

// 8. Release, process gone, deadline and Interrupt (test 3) on a reported task each send done with the note.
func TestLeaseWiring_EndedEarly_DoneWithNote(t *testing.T) {
	for name, end := range map[string]func(r *leaseRig){
		"release": func(r *leaseRig) {
			if !r.call(rigPeer, "release-guard", map[string]string{"request_id": "req-a"}).OK {
				r.t.Fatal("release refused")
			}
		},
		"process gone": func(r *leaseRig) { r.setAlive(rigPID, false); r.sweep(0) },
		"deadline": func(r *leaseRig) {
			l := r.rt.leases()
			l.mu.Lock()
			l.dels["req-a"].deadline = time.Now().Add(-time.Second)
			l.mu.Unlock()
			r.sweep(0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLeaseRig(t)
			r.busy(true)
			r.deliver("req-a")
			r.report("req-a", "the answer")
			end(r)
			got := r.c.of("req-a", "done")
			if len(got) != 1 || !strings.Contains(got[0], lease.EndedEarlyNote) || !strings.HasSuffix(got[0], "the answer") {
				t.Fatalf("done = %q", got)
			}
			if r.c.finals("req-a") != 1 {
				t.Fatalf("finals = %d", r.c.finals("req-a"))
			}
		})
	}
}

// 9. Cancelling a task that owns no proven turn never presses Esc.
func TestLeaseWiring_CancelUnbound_NoEsc(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.c.cancel("req-a")
	r.sweep(0)
	if r.state("req-a") != lease.Lingering || r.escs() != 0 {
		t.Fatalf("state %s, Esc pressed %d", r.state("req-a"), r.escs())
	}
	if !r.guarded() {
		t.Fatal("a cancelled task whose text may still run must keep the guard")
	}
}

// 10. Cancelling the only task, owning the running turn: one Esc, then lingering until that turn's Interrupt.
func TestLeaseWiring_CancelOwnedSoleLease_EscOnce(t *testing.T) {
	r := newLeaseRig(t)
	r.deliver("req-a")
	r.ups("p1", taskPrompt("req-a"))
	r.busy(true)
	r.c.cancel("req-a")
	r.sweep(0)
	r.sweep(0)
	if r.escs() != 1 || r.state("req-a") != lease.Lingering || !r.guarded() {
		t.Fatalf("Esc %d, state %s", r.escs(), r.state("req-a"))
	}
	r.interrupt("p1")
	if r.state("req-a") != lease.Ended || r.guarded() || TypedGuardOpen("win-1", "req-a") {
		t.Fatalf("state %s after its Interrupt", r.state("req-a"))
	}
	if r.c.finals("req-a") != 0 {
		t.Fatal("a cancelled request got a final status from the daemon")
	}
}

// 11. An unconfirmed paste is never typed again: not on a hand-back, not after a restart.
func TestLeaseWiring_UnconfirmedPaste_NeverRetyped(t *testing.T) {
	r := newLeaseRig(t)
	var tries int
	// Every paste reports an error, and the input then holds more than our text (the owner typed beside it): it
	// may have landed, so it is unconfirmed and never typed again. (A paste that provably never landed is typed
	// again: TestLeaseReview3_ErroredPasteThatNeverLandedIsTypedAgain.)
	r.z.pasteErrs = 5
	r.z.onPasteErr = func() {
		tries++
		r.z.mu.Lock()
		r.z.live.text = "owner words "
		r.z.mu.Unlock()
	}
	r.deliver("req-a")
	if got := r.c.of("req-a", "waiting"); len(got) == 0 || !strings.Contains(got[len(got)-1], "could not be confirmed") {
		t.Fatalf("waiting = %q", got)
	}
	if r.state("req-a") != lease.Typed || r.z.enters() != 0 {
		t.Fatalf("state %s, enters %d", r.state("req-a"), r.z.enters())
	}
	r.deliver("req-a") // the server hands it back
	rt2 := r.restart()
	rt2.leases().sweep(context.Background())
	rt2.leases().flush()
	if tries != 1 {
		t.Fatalf("typed %d times", tries)
	}
}

// restart starts a second daemon on the same disk and windows, restoring the saved leases.
func (r *leaseRig) restart() *Runtime {
	r.t.Helper()
	r.rt.leases().flush()
	rt2 := &Runtime{notifier: NoopNotifier{}}
	rt2.zellij = r.z
	rt2.processPane = r.rt.processPane
	r.wireCaller(rt2)
	rt2.leases().setBridge(r.c, false, nil)
	rt2.leases().restore()
	r.timings(rt2, time.Millisecond, time.Hour)
	r.t.Cleanup(func() { rt2.leases().flush() })
	return rt2
}

// 12. A held report and the guard survive a daemon restart; the report goes out when the turn ends.
func TestLeaseWiring_RestartRestoresReportAndGuard(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.report("req-a", "held answer")
	_ = EndTypedGuard("win-1", "req-a") // a crash may lose the marker too: the restore writes it again
	rt2 := r.restart()
	if !TypedGuardOpen("win-1", "req-a") {
		t.Fatal("the marker was not restored")
	}
	if !rt2.control()(daemonctl.Request{PeerPID: rigPeer, Op: "channel-guarded", Args: map[string]string{"session": "win-1"}}).OK {
		t.Fatal("the restored daemon does not guard the window")
	}
	rt2.control()(daemonctl.Request{PeerPID: rigPeer, Op: "lease-hook", Args: map[string]string{"event": "stop", "session": "win-1", "prompt_id": "p9"}})
	r.busy(false)
	time.Sleep(5 * time.Millisecond)
	rt2.leases().sweep(context.Background())
	rt2.leases().flush()
	if got := r.c.of("req-a", "done"); len(got) != 1 || got[0] != "held answer" {
		t.Fatalf("done = %q", got)
	}
	if TypedGuardOpen("win-1", "req-a") {
		t.Fatal("marker left after the lease ended")
	}
}

// 13. Idle: an owner draft does not hold a task's end; the request id in the input does.
func TestLeaseWiring_IdleIgnoresOwnerDraft_HoldsOnRequestID(t *testing.T) {
	r := newLeaseRig(t)
	r.timings(r.rt, time.Millisecond, 10*time.Millisecond)
	r.busy(true)
	r.deliver("req-a")
	r.deliver("req-b")
	r.c.cancel("req-a")
	r.c.cancel("req-b")
	r.sweep(0)
	r.busy(false)
	r.input("my own draft, and request req-b is still here")
	r.sweep(20 * time.Millisecond)
	if r.state("req-a") != lease.Ended {
		t.Fatalf("req-a = %s: an owner draft held it", r.state("req-a"))
	}
	if r.state("req-b") != lease.Lingering || !r.guarded() {
		t.Fatalf("req-b = %s: its request id in the input must hold it", r.state("req-b"))
	}
}

// 14. At the deadline: one failed status, the guard kept; a later report goes out once as a late follow-up.
func TestLeaseWiring_DeadlineFailsOnceThenLingers(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	l := r.rt.leases()
	l.mu.Lock()
	l.dels["req-a"].deadline = time.Now().Add(-time.Second)
	l.mu.Unlock()
	r.sweep(0)
	r.sweep(0)
	if got := r.c.of("req-a", "failed"); len(got) != 1 || !strings.Contains(got[0], "read-only") {
		t.Fatalf("failed = %q", got)
	}
	if !r.guarded() || r.state("req-a") != lease.Lingering {
		t.Fatalf("state %s, guarded %v", r.state("req-a"), r.guarded())
	}
	r.report("req-a", "late answer")
	r.stop("p1", "")
	r.busy(false)
	r.sweep(5 * time.Millisecond)
	got := r.c.of("req-a", "done")
	if len(got) != 1 || !strings.Contains(got[0], lease.ReasonLateDeadline) || !strings.HasSuffix(got[0], "late answer") {
		t.Fatalf("late follow-up = %q", got)
	}
	if len(r.c.of("req-a", "failed")) != 1 || r.guarded() {
		t.Fatal("more than one failed, or the guard stayed")
	}
}

// 15. SessionEnd only triggers a liveness check: a live process changes nothing, a dead one ends the task.
func TestLeaseWiring_SessionEndOnlyChecksLiveness(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.hook("session-end", "")
	if r.state("req-a") == lease.Ended || !r.guarded() {
		t.Fatal("SessionEnd with a live process ended the task")
	}
	r.setAlive(rigPID, false)
	r.hook("session-end", "")
	if got := r.c.of("req-a", "failed"); len(got) != 1 || !strings.Contains(got[0], "window closed") {
		t.Fatalf("failed = %q", got)
	}
	if r.guarded() || TypedGuardOpen("win-1", "req-a") {
		t.Fatal("guard kept for a dead window")
	}
}

// 16. Force send types its task into a window with another open task and closes nothing.
func TestLeaseWiring_ForceSendDoesNotCloseOtherLeases(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	req := signedReq(t, clicore.AgentRequest{ID: "req-f", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "forced"})
	list, _ := LoadBindings()
	b, _ := BindingForSession(list, "win-1")
	if !r.rt.typedInject(context.Background(), r.c, typedRunner(r.dir), keyedDeps(), req, b, typedRunner(r.dir).discovered[0], "forced", "forced", "", r.dir, 0, true) {
		t.Fatal("force send not typed")
	}
	r.rt.leases().flush()
	if r.state("req-a") == lease.Ended || r.state("req-f") == "" || r.c.finals("req-a") != 0 {
		t.Fatalf("req-a %s, req-f %s", r.state("req-a"), r.state("req-f"))
	}
}

// 18. A task with no report at idle gets one reminder typed into the window; it fails only after the reminded
// turn also ends without one.
func TestLeaseWiring_UnreportedLease_GetsOneReminderThenFails(t *testing.T) {
	r := newLeaseRig(t)
	r.timings(r.rt, time.Millisecond, 10*time.Millisecond)
	r.busy(true)
	r.deliver("req-a")
	r.busy(false)
	r.stop("p1", "the owner's answer, never forwarded")
	r.sweep(20 * time.Millisecond)
	if n := r.pastes("has no report yet"); n != 1 || r.state("req-a") != lease.Reminded {
		t.Fatalf("reminders typed %d, state %s", n, r.state("req-a"))
	}
	if r.c.finals("req-a") != 0 {
		t.Fatal("failed before the reminded turn")
	}
	r.ups("p2", lease.ReminderText("req-a"))
	r.stop("p2", "")
	r.sweep(20 * time.Millisecond)
	r.sweep(20 * time.Millisecond)
	got := r.c.of("req-a", "failed")
	if len(got) != 1 || !strings.Contains(got[0], "did not report") || strings.Contains(got[0], "never forwarded") {
		t.Fatalf("failed = %q", got)
	}
	if n := r.pastes("has no report yet"); n != 1 {
		t.Fatalf("reminders typed %d", n)
	}
}

// 19. A report after a cancel goes out once, as a late follow-up.
func TestLeaseWiring_ReportAfterCancel_SentAsLateFollowUp(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.c.cancel("req-a")
	r.sweep(0)
	r.report("req-a", "done anyway")
	r.stop("p1", "")
	r.busy(false)
	r.sweep(5 * time.Millisecond)
	got := r.c.of("req-a", "done")
	if len(got) != 1 || !strings.Contains(got[0], lease.ReasonLateCancelled) || !strings.HasSuffix(got[0], "done anyway") {
		t.Fatalf("late follow-up = %q", got)
	}
	if r.guarded() {
		t.Fatal("guard kept after the late follow-up")
	}
}

// Report text and the Stop's last message leave the device only through the secret scan.
func TestLeaseWiring_ReportAndLastMessageAreSecretScanned(t *testing.T) {
	const secret = "export AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE"
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	r.report("req-a", "here: "+secret)
	r.stop("p1", "")
	r.busy(false)
	r.sweep(5 * time.Millisecond)
	if got := r.c.of("req-a", "done"); len(got) != 1 || strings.Contains(got[0], "AKIA") || !strings.Contains(got[0], "withheld") {
		t.Fatalf("report = %q", got)
	}
	// Row 13: an owned task with no report ends with its turn's last message, scanned the same way.
	r.deliver("req-b")
	r.ups("p2", taskPrompt("req-b"))
	r.stop("p2", "the key is "+secret)
	r.sweep(5 * time.Millisecond)
	if got := r.c.of("req-b", "done"); len(got) != 1 || strings.Contains(got[0], "AKIA") || !strings.Contains(got[0], "withheld") {
		t.Fatalf("last message = %q", got)
	}
	data, _ := json.Marshal(r.rt.leases().m.Snapshot())
	if strings.Contains(string(data), "AKIA") {
		t.Fatal("the raw secret reached the lease file")
	}
}

// Only a process inside the window's Claude session may feed its leases or report its tasks.
func TestLeaseWiring_HookOpsNeedTheWindowsProcess(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	// The hook is answered at once (its call times out fast); the caller is checked before the event is applied,
	// and a foreign one is ignored there.
	r.call(999, "lease-hook", map[string]string{"event": "interrupt", "session": "win-1", "prompt_id": "p1"})
	if resp := r.call(999, "channel-report", map[string]string{"request_id": "req-a", "result": "forged"}); resp.OK {
		t.Fatal("a foreign process reported the task")
	}
	if r.state("req-a") != lease.Typed {
		t.Fatalf("state = %s", r.state("req-a"))
	}
}

// A cancel the server reports at the running claim (before Enter) leaves the text unsent and the task lingering,
// guarded, with no Esc.
func TestLeaseWiring_CancelBeforeEnter(t *testing.T) {
	r := newLeaseRig(t)
	r.c.cancel("req-a")
	// The pre-paste cancel check must not see it yet: cancel only at the running claim.
	r.c.mu.Lock()
	delete(r.c.cancelled, "req-a")
	r.c.mu.Unlock()
	r.z.onPaste = func() { r.c.cancel("req-a") }
	r.deliver("req-a")
	if r.z.enters() != 0 || r.escs() != 0 || r.state("req-a") != lease.Lingering || !r.guarded() {
		t.Fatalf("enters %d, Esc %d, state %s", r.z.enters(), r.escs(), r.state("req-a"))
	}
}

// A hand-back of a typed task after a restart is not typed again.
func TestLeaseWiring_HandBackOfTypedTaskIsIgnored(t *testing.T) {
	r := newLeaseRig(t)
	r.busy(true)
	r.deliver("req-a")
	rt2 := r.restart()
	deps := keyedDeps()
	deps.Logf = t.Logf
	rt2.handleInject(context.Background(), r.c, typedRunner(r.dir), deps,
		signedReq(t, clicore.AgentRequest{ID: "req-a", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "task req-a"}))
	rt2.leases().flush()
	t.Logf("reports: %v", r.c.got)
	if n := r.pastes("request req-a:"); n != 1 {
		t.Fatalf("typed %d times", n)
	}
	if got := r.c.of("req-a", "failed"); len(got) != 0 {
		t.Fatalf("the hand-back was refused as a failure: %q", got)
	}
}
