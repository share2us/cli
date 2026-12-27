// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli/internal/hosted"
)

// permitApprovals is the approvals API for the permission-prompt tests (safe for the prompt's own goroutine).
type permitApprovals struct {
	fakeAgentClient
	grants  []clicore.ActionGrant
	mu      sync.Mutex
	created []clicore.ApprovalRequest
	status  string
	note    string
}

func (f *permitApprovals) CreateApproval(_ context.Context, in clicore.ApprovalRequest) (string, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, in)
	return "appr-p", "https://portal.example/approvals/appr-p/", true, nil
}

func (f *permitApprovals) GetApproval(context.Context, string) (clicore.ApprovalState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return clicore.ApprovalState{ID: "appr-p", Status: f.status, Scope: "command", Note: f.note}, nil
}

func (f *permitApprovals) ConsumeApproval(context.Context, string) error { return nil }
func (f *permitApprovals) ContinueApproval(context.Context, string) (string, error) {
	return "", nil
}
func (f *permitApprovals) ListActionGrants(context.Context) ([]clicore.ActionGrant, error) {
	return f.grants, nil
}

func (f *permitApprovals) set(status, note string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.note = status, note
}

func (f *permitApprovals) asked() []clicore.ApprovalRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.created)
}

// permitRuntime is a service hosting one fake Claude, bound as an agent, with the fake approvals API.
func permitRuntime(t *testing.T) (*Runtime, *hostedHost, string, *permitApprovals) {
	t.Helper()
	useFakeHosted(t)
	oldPoll, oldHold := hostedPermitPoll, hostedPermitHold
	hostedPermitPoll = 10 * time.Millisecond
	t.Cleanup(func() { hostedPermitPoll, hostedPermitHold = oldPoll, oldHold })
	ctx, cancel := context.WithCancel(context.Background())
	rt := &Runtime{life: ctx, notifier: NoopNotifier{}}
	h := rt.hostedSessions()
	h.configure(t.Logf, true, false)
	h.opsReady()
	t.Cleanup(func() { cancel(); h.closeAll(2 * time.Second) })
	project := t.TempDir()
	id, err := h.start(project, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := BindSessionInPane(project, "claude", "", id, nil); err != nil {
		t.Fatal(err)
	}
	f := &permitApprovals{}
	rt.setApprovalBridge(f, nil, keyedDeps())
	return rt, h, id, f
}

func ownerTurn(t *testing.T, h *hostedHost, id, prompt string) <-chan hosted.Result {
	t.Helper()
	_, ch, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, prompt, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func resultOf(t *testing.T, ch <-chan hosted.Result) hosted.Result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("the turn did not end")
		return hosted.Result{}
	}
}

func TestHostedClaudeSendsPermissionPromptsToTheService(t *testing.T) {
	starts := useFakeHosted(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &Runtime{life: ctx}
	h := rt.hostedSessions()
	h.configure(t.Logf, true, false)
	h.opsReady()
	defer h.closeAll(2 * time.Second)
	if _, err := h.start(t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	args := starts()[0].Args
	i := slices.Index(args, "--permission-prompt-tool")
	if i < 0 || i+1 >= len(args) || args[i+1] != "stdio" {
		t.Fatalf("permission prompts are not routed to the service: %q", args)
	}
	if starts()[0].OnControl == nil {
		t.Fatal("nothing answers the hosted Claude's permission prompts")
	}
}

// The owner's own turn: the prompt becomes an owner approval, and the owner's answer reaches Claude.
func TestAnOwnerTurnsPermissionPromptAsksTheOwner(t *testing.T) {
	_, h, id, f := permitRuntime(t)
	ch := ownerTurn(t, h, id, "ASK Bash rm -rf build")
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	got := f.asked()[0]
	if got.Tool != "Bash" || !strings.Contains(got.DisplayText, "rm -rf build") || !strings.Contains(got.Reason, "Your own hosted Claude session") {
		t.Fatalf("approval: %+v", got)
	}
	f.set("approved", "")
	if r := resultOf(t, ch); r.Text != "allowed" {
		t.Fatalf("answer: %q", r.Text)
	}

	ch = ownerTurn(t, h, id, "ASK Bash git push --force")
	waitUntil(t, "the second approval", func() bool { return len(f.asked()) == 2 })
	f.set("denied", "not today")
	if r := resultOf(t, ch); !strings.HasPrefix(r.Text, "denied:") || !strings.Contains(r.Text, "declined") || !strings.Contains(r.Text, "not today") {
		t.Fatalf("answer: %q", r.Text)
	}
}

// A delivered task's turn: what the guard allows is not asked again; the rest asks the owner, tied to the request.
func TestADeliveredTurnsPromptFollowsTheGuard(t *testing.T) {
	rt, h, id, f := permitRuntime(t)
	h.mu.Lock()
	h.sessions[id].proven = h.sessions[id].sess
	h.mu.Unlock()
	client := &fakeAgentClient{}
	req := clicore.AgentRequest{ID: "req-p", Tool: "claude", TargetSessionID: id}
	if !rt.deliverHosted(context.Background(), client, keyedDeps(), req, "x", "ASK Bash ls -la", "laptop", 0) {
		t.Fatal("not delivered")
	}
	// Claude asks only when its own rules want a person: that is the owner's call even when the guard would allow it.
	waitUntil(t, "the first approval", func() bool { return len(f.asked()) == 1 })
	f.set("approved", "")
	waitUntil(t, "the delivered turn to end", func() bool { return strings.Contains(client.last()[1], "allowed") })
	f.set("pending", "")

	req2 := clicore.AgentRequest{ID: "req-q", Tool: "claude", TargetSessionID: id}
	if !rt.deliverHosted(context.Background(), client, keyedDeps(), req2, "x", "ASK Bash rm -rf build", "laptop", 0) {
		t.Fatal("not delivered")
	}
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 2 })
	if got := f.asked()[1]; got.RequestID != "req-q" || !strings.Contains(got.Reason, "delivered task") {
		t.Fatalf("approval not tied to the request: %+v", got)
	}
	f.set("denied", "")
	waitUntil(t, "the refusal", func() bool { return strings.Contains(client.last()[1], "declined") })
}

func TestPromptsThatNeverReachTheOwner(t *testing.T) {
	_, h, id, f := permitRuntime(t)
	if r := resultOf(t, ownerTurn(t, h, id, "ASK AskUserQuestion which")); !strings.Contains(r.Text, "nobody can answer questions") {
		t.Fatalf("a question: %q", r.Text)
	}
	if n := len(f.asked()); n != 0 {
		t.Fatalf("asked the owner %d times", n)
	}
}

// A guarded prompt for a protected file or background work is refused outright, even in a turn the guard did not
// block (the guard hook may have been bypassed).
func TestGuardedPromptsForProtectedThingsAreRefused(t *testing.T) {
	rt := &Runtime{notifier: NoopNotifier{}}
	dir := t.TempDir()
	for _, c := range []struct {
		tool  string
		input map[string]any
		want  string
	}{
		{"Edit", map[string]any{"file_path": dir + "/.claude/settings.json"}, "protects the machine owner's settings"},
		{"Bash", map[string]any{"command": "sleep 100", "run_in_background": true}, "background work"},
		{"Monitor", map[string]any{}, "background work"},
	} {
		got := rt.hostedPermit(context.Background(), hostedPermitRequest{session: "s", project: dir, tool: c.tool, input: c.input,
			guarded: true, running: func() bool { return true }})
		if got["behavior"] != "deny" || !strings.Contains(got["message"].(string), c.want) {
			t.Errorf("%s: %v", c.tool, got)
		}
	}
}

// The prompt waits while the owner decides, but not past its turn: an interrupt ends the wait.
func TestAnInterruptEndsAWaitingPrompt(t *testing.T) {
	_, h, id, f := permitRuntime(t)
	ch := ownerTurn(t, h, id, "ASK Bash rm -rf build")
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	_, sess, _ := h.entry(id)
	cur, _ := sess.Current()
	if _, err := sess.Cancel(context.Background(), cur.ID); err != nil {
		t.Fatal(err)
	}
	if r := resultOf(t, ch); !r.Interrupted && !r.IsError {
		t.Fatalf("the turn went on: %+v", r)
	}
	// The next turn is not held up by the withdrawn prompt.
	if r := resultOf(t, ownerTurn(t, h, id, "after")); r.Text != "done: after" {
		t.Fatalf("next turn: %q", r.Text)
	}
}

// Nobody answers: the prompt is refused after the hold, with a message Claude can act on.
func TestAnUnansweredPromptIsRefusedAfterTheHold(t *testing.T) {
	_, h, id, f := permitRuntime(t)
	hostedPermitHold = 200 * time.Millisecond
	r := resultOf(t, ownerTurn(t, h, id, "ASK Bash rm -rf build"))
	if !strings.Contains(r.Text, "has not answered") || len(f.asked()) != 1 {
		t.Fatalf("answer: %q", r.Text)
	}
}

// Claude may not withdraw a prompt when its turn is interrupted: the wait still ends once the turn is not running.
func TestAPromptOfAnEndedTurnStopsWaiting(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := hostedPermitPoll
	hostedPermitPoll = 5 * time.Millisecond
	defer func() { hostedPermitPoll = old }()
	project := t.TempDir()
	if _, _, err := BindSessionInPane(project, "claude", "", "sess-e", nil); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{notifier: NoopNotifier{}}
	f := &permitApprovals{}
	rt.setApprovalBridge(f, nil, keyedDeps())
	var mu sync.Mutex
	running := true
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(context.Background(), hostedPermitRequest{session: "sess-e", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, turnID: "t1",
			running: func() bool { mu.Lock(); defer mu.Unlock(); return running }})
	}()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	mu.Lock()
	running = false
	mu.Unlock()
	select {
	case got := <-done:
		if got["behavior"] != "deny" || !strings.Contains(got["message"].(string), "has ended") {
			t.Fatalf("answer: %v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("still waiting for the owner after its turn ended")
	}
}

// An owner turn's prompt is the owner's own: never filed under a delivered request that is still settling, so its
// sender is not shown the owner's command.
func TestAnOwnerTurnsApprovalIsNeverADeliveredRequests(t *testing.T) {
	rt, h, id, f := permitRuntime(t)
	release := rt.runningHeadless(id, "req-settling") // a delivered request not yet settled
	defer release()
	rt.noteHopSender("req-settling", "laptop")
	ch := ownerTurn(t, h, id, "ASK Bash rm -rf build")
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	if got := f.asked()[0]; got.RequestID != "" || got.SenderLabel != "" || !strings.Contains(got.Reason, "may also run it") {
		t.Fatalf("owner approval: %+v", got)
	}
	f.set("approved", "")
	resultOf(t, ch)
}

// The input goes back to Claude exactly as it came, large integers included.
func TestAnAllowedPromptKeepsItsInputExact(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	b, _, err := BindSessionInPane(project, "claude", "", "sess-n", nil)
	if err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{notifier: NoopNotifier{}}
	future := time.Now().Add(time.Hour)
	rt.setApprovalBridge(&permitApprovals{grants: []clicore.ActionGrant{{AgentID: b.AgentID, Scope: "all", ExpiresAt: &future}}}, nil, keyedDeps())
	h := &hostedHost{}
	e := newHostedEntry(hostedRecord{SessionID: "sess-n", Project: project})
	raw := []byte(`{"type":"control_request","request_id":"r","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"seq 1 3","n":9007199254740993}}}`)
	got, err := rt.hostedControlRequest(context.Background(), h, e, &hostedSelf{}, "can_use_tool", raw)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(got)
	if !strings.Contains(string(out), `"behavior":"allow"`) || !strings.Contains(string(out), "9007199254740993") {
		t.Fatalf("answer: %s", out)
	}
}
