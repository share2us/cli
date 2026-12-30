// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"
)

type fakeApprovalDaemon struct {
	err      string // approval-check's error, with a deny
	note     string
	decision string
	statuses []string
	calls    []string
	args     []map[string]string // each request's arguments
}

func (f *fakeApprovalDaemon) call(req daemonctl.Request) (daemonctl.Response, bool) {
	f.calls = append(f.calls, req.Op)
	f.args = append(f.args, req.Args)
	var v any
	switch req.Op {
	case "approval-check":
		v = map[string]string{"decision": f.decision, "id": "appr-1", "display": "ip -4 addr", "error": f.err}
	case "approval-status":
		st := "pending"
		if len(f.statuses) > 0 {
			st, f.statuses = f.statuses[0], f.statuses[1:]
		}
		v = map[string]string{"status": st, "note": f.note}
	default:
		v = map[string]string{}
	}
	b, _ := json.Marshal(v)
	return daemonctl.Response{OK: true, Data: b}, true
}

func TestAskOwner(t *testing.T) {
	in := hookInput{SessionID: "s", ToolName: "Bash", ToolInput: map[string]any{"command": "ip -4 addr"}}
	noSleep := func(time.Duration) {}
	old := approvalHold
	approvalHold = 50 * time.Millisecond
	defer func() { approvalHold = old }()

	if ok, _, _ := askOwner(in, "guard", approvalHold, (&fakeApprovalDaemon{decision: "allow"}).call, noSleep); !ok {
		t.Fatal("a grant didn't allow")
	}
	if ok, _, _ := askOwner(in, "guard", approvalHold, (&fakeApprovalDaemon{decision: "pending", statuses: []string{"pending", "approved"}}).call, noSleep); !ok {
		t.Fatal("an approval during the hold didn't allow")
	}
	ok, why, _ := askOwner(in, "guard", approvalHold, (&fakeApprovalDaemon{decision: "pending", statuses: []string{"denied"}, note: "not on prod"}).call, noSleep)
	if ok || !strings.Contains(why, "declined") || !strings.Contains(why, "not on prod") {
		t.Fatalf("deny: %v %q", ok, why)
	}
	f := &fakeApprovalDaemon{decision: "pending"}
	var url string
	ok, why, url = askOwner(in, "guard", approvalHold, f.call, func(time.Duration) { time.Sleep(10 * time.Millisecond) })
	_ = url
	if ok || !strings.Contains(why, "haven't answered yet") || f.calls[len(f.calls)-1] != "approval-park" {
		t.Fatalf("timeout: %v %q %v", ok, why, f.calls)
	}
	if ok, why, _ := askOwner(in, "guard", approvalHold, (&fakeApprovalDaemon{decision: "deny"}).call, noSleep); ok || why != "guard" {
		t.Fatalf("no binding: %v %q", ok, why)
	}
}

// The hook tells the agent why when the same action already waits for the owner for another turn.
func TestAskOwnerSaysWhenTheActionWaitsForAnotherTurn(t *testing.T) {
	in := hookInput{SessionID: "s", ToolName: "Bash", ToolInput: map[string]any{"command": "git push"}}
	d := &fakeApprovalDaemon{decision: "deny", err: "the same action is already waiting for the owner's answer for another turn; try it again once that is answered"}
	ok, why, _ := askOwner(in, "guard", approvalHold, d.call, func(time.Duration) {})
	if ok || !strings.Contains(why, "already waiting") {
		t.Fatalf("ok=%v why=%q", ok, why)
	}
}

// A request the hook joined was withdrawn by a hosted prompt of the session (they raced): the hook asks again, once,
// and the owner's answer to the new request counts. A second withdrawal is refused like an expiry.
func TestAskOwnerAsksAgainAfterAWithdrawnJoin(t *testing.T) {
	noSleep := func(time.Duration) {}
	in := hookInput{SessionID: "sess-1", ToolName: "Bash", ToolInput: map[string]any{"command": "ip -4 addr"}}
	f := &fakeApprovalDaemon{decision: "pending", statuses: []string{"withdrawn", "approved"}}
	if ok, why, _ := askOwner(in, "guard", approvalHold, f.call, noSleep); !ok {
		t.Fatalf("after a withdrawn join: %q (calls %q)", why, f.calls)
	}
	checks := 0
	for _, c := range f.calls {
		if c == "approval-check" {
			checks++
		}
	}
	if checks != 2 {
		t.Fatalf("approval-check calls = %d, want 2 (asked again once): %q", checks, f.calls)
	}
	f = &fakeApprovalDaemon{decision: "pending", statuses: []string{"withdrawn", "withdrawn"}}
	if ok, why, _ := askOwner(in, "guard", approvalHold, f.call, noSleep); ok || why != "guard" {
		t.Fatalf("withdrawn twice: ok=%v %q", ok, why)
	}
}

// The hook tells the daemon its working folder, so a grant can judge relative paths and recursive searches.
func TestAskOwnerSendsTheWorkingFolder(t *testing.T) {
	in := hookInput{SessionID: "s", CWD: "/work/proj/sub", ToolName: "Bash", ToolInput: map[string]any{"command": "rg foo"}}
	var got map[string]string
	call := func(req daemonctl.Request) (daemonctl.Response, bool) {
		if req.Op == "approval-check" {
			got = req.Args
		}
		b, _ := json.Marshal(map[string]string{"decision": "allow"})
		return daemonctl.Response{OK: true, Data: b}, true
	}
	if ok, _, _ := askOwner(in, "guard", approvalHold, call, func(time.Duration) {}); !ok || got["cwd"] != "/work/proj/sub" {
		t.Fatalf("approval-check args = %v (allowed %v), want cwd /work/proj/sub", got, ok)
	}
}
