// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon/lease"
)

// PR #223 review round 12: one test (or more) per finding, at the wiring level.

func (r *leaseRig) askApproval(f *approvalsFake, prompt, text string) string {
	r.t.Helper()
	resp := r.rt.approvalCheck(context.Background(), map[string]string{"session": "win-1", "prompt_id": prompt,
		"tool": "Bash", "text": text, "reason": "guard"})
	var out map[string]string
	if json.Unmarshal(resp.Data, &out) != nil || out["decision"] != "pending" || len(f.created) == 0 {
		r.t.Fatalf("approval-check: %s", resp.Data)
	}
	return f.created[len(f.created)-1].RequestID
}

// queuedTask delivers req into a busy window: typed, queued, never owned.
func (r *leaseRig) queuedTask(req string) {
	r.t.Helper()
	r.busy(true)
	r.deliver(req)
	if l := leaseOf(r.rt, req); l.State != lease.Typed || l.Begun {
		r.t.Fatalf("setup: %+v", l)
	}
}

// 1a. With a prompt id, only a turn provably the task's is credited to it: the owner's own turn, with a queued remote
// task the only lease in the session, files an approval for no request.
func TestLeaseReview12_OwnersTurnIsNeverCreditedToAQueuedTask(t *testing.T) {
	r := newLeaseRig(t)
	r.queuedTask("req-a")
	f := &approvalsFake{}
	r.rt.setApprovalBridge(f, nil, keyedDeps())
	if got := r.askApproval(f, "p-owner", "ip -4 addr"); got != "" {
		t.Fatalf("the owner's ask was filed for %q", got)
	}
}

// 1b. ...and the turn its queued task began in (BegunPromptID) is the task's.
func TestLeaseReview12_BegunTurnIsTheQueuedTasks(t *testing.T) {
	r := newLeaseRig(t)
	r.queuedTask("req-a")
	r.stop("p0", "")
	r.ups("p9", taskPrompt("req-a"))
	f := &approvalsFake{}
	r.rt.setApprovalBridge(f, nil, keyedDeps())
	if got := r.askApproval(f, "p9", "ip -4 addr"); got != "req-a" {
		t.Fatalf("filed for %q, want req-a", got)
	}
}

// 1c. Without a prompt id, a queued task that never began is not credited either.
func TestLeaseReview12_NoPromptIDNeedsABegunOrOwnedTask(t *testing.T) {
	r := newLeaseRig(t)
	r.queuedTask("req-a")
	f := &consentFake{}
	r.rt.setApprovalBridge(f, nil, keyedDeps())
	resp, ok := r.rt.approvalControl(daemonctl.Request{Op: "consent-request", Args: map[string]string{
		"session": "win-1", "summary": "Add a rule", "details": "d", "expires_minutes": "30"}})
	if !ok || !resp.OK || len(f.asked) != 1 {
		t.Fatalf("request: %+v", resp)
	}
	if f.asked[0].RequestID != "" {
		t.Fatalf("filed for %q, want none", f.asked[0].RequestID)
	}
}

// 2a. A prompt carrying the queued task that joins the running turn (no new turn) still begins it: "running" is
// claimed.
func TestLeaseReview12_TaskJoiningTheRunningTurnBegins(t *testing.T) {
	r := newLeaseRig(t)
	r.queuedTask("req-a")
	r.ups("p0", "the owner's prompt") // the running turn, now known
	r.ups("p0", taskPrompt("req-a"))  // the task's text joins it
	if got := r.c.of("req-a", "running"); len(got) != 1 {
		t.Fatalf("running = %q, want one claim", got)
	}
}

// 2b. A turn no prompt hook announced (its first tool use), after the turn running at the Enter ended, begins it.
func TestLeaseReview12_UnannouncedTurnAfterTheEnterBegins(t *testing.T) {
	r := newLeaseRig(t)
	r.queuedTask("req-a")
	r.call(rigPeer, "channel-guarded", map[string]string{"session": "win-1", "prompt_id": "p-old"})
	if got := r.c.of("req-a", "running"); len(got) != 0 {
		t.Fatalf("the turn running at its Enter began it: %q", got)
	}
	r.stop("p-old", "")
	r.call(rigPeer, "channel-guarded", map[string]string{"session": "win-1", "prompt_id": "p-new"})
	if got := r.c.of("req-a", "running"); len(got) != 1 {
		t.Fatalf("running = %q, want one claim", got)
	}
	if l := leaseOf(r.rt, "req-a"); l.BegunPromptID != "p-new" {
		t.Fatalf("begun in %q", l.BegunPromptID)
	}
}

// 2c. ...and so does its Stop, when that turn showed no hook before.
func TestLeaseReview12_UnannouncedTurnsStopBegins(t *testing.T) {
	r := newLeaseRig(t)
	r.queuedTask("req-a")
	r.stop("p-old", "") // the turn running at its Enter
	if got := r.c.of("req-a", "running"); len(got) != 0 {
		t.Fatalf("the turn running at its Enter began it: %q", got)
	}
	r.stop("p-new", "")
	if l := leaseOf(r.rt, "req-a"); !l.Begun || l.BegunPromptID != "p-new" {
		t.Fatalf("lease = begun %v in %q", l.Begun, l.BegunPromptID)
	}
}

// 2d. A cancel of a submitted typed task whose start is unknown (a restart lost the queue's watch) treats it as
// possibly running: no Esc, and the owner is told.
func TestLeaseReview12_CancelOfAnUnknownStartTellsTheOwner(t *testing.T) {
	r := newLeaseRig(t)
	saveLeases(t, lease.Lease{Request: "req-a", Session: "win-1", Window: rigWin(), Agent: lease.Claude, PID: rigPID,
		ProcStart: 777, State: lease.Typed, PasteSent: true, Entered: lease.EnterYes, Project: rigProject(t),
		Opened: time.Now(), Seq: 1})
	n := &lockedNotifier{}
	rt2 := r.restartWith(n, false)
	r.c.cancel("req-a")
	rt2.leases().sweep(context.Background())
	rt2.leases().flush()
	if l := leaseOf(rt2, "req-a"); l.State != lease.Lingering {
		t.Fatalf("state %s", l.State)
	}
	if !n.has("may already be running") || r.escs() != 0 {
		t.Fatalf("owner told %q, Esc %d", n.msgs, r.escs())
	}
}

// 3. A refusal in the turn a queued task began in is said to that task's sender.
func TestLeaseReview12_RefusalInABegunTurnIsRecorded(t *testing.T) {
	r := newLeaseRig(t)
	r.queuedTask("req-a")
	r.stop("p0", "")
	r.ups("p9", taskPrompt("req-a"))
	r.call(rigPeer, "channel-denied", map[string]string{"session": "win-1", "prompt_id": "p9", "what": "Bash: rm -rf build"})
	tl := r.rt.leases()
	tl.mu.Lock()
	got := tl.denied["req-a"]
	tl.mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("denied = %q, want the refusal recorded", got)
	}
}
