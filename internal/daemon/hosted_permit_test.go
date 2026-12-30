// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/hosted"
)

// permitApprovals is the approvals API for the permission-prompt tests (safe for the prompt's own goroutine).
type permitApprovals struct {
	fakeAgentClient
	getErr  error // GetApproval fails with it
	grants  []clicore.ActionGrant
	mu      sync.Mutex
	created []clicore.ApprovalRequest
	status  string
	note    string
	scope   string // "command" when empty
	// Like the server: an identical pending ask (same command hash) gets the pending approval back, not a new one.
	merge     bool
	consumed  bool
	continued int
	cancelled []string
	onCancel  func()  // called as a withdraw reaches the server, before it is applied
	cancelErr []error // errors the next withdraws fail with, in order
}

func (f *permitApprovals) CancelApproval(_ context.Context, id string) error {
	if f.onCancel != nil {
		f.onCancel()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cancelErr) > 0 {
		err := f.cancelErr[0]
		f.cancelErr = f.cancelErr[1:]
		if err != nil {
			return err
		}
	}
	if f.status != "pending" && f.status != "" {
		return &clicore.APIError{Status: 409, Code: "not_pending"} // like the server: an answered request is not withdrawn
	}
	f.cancelled = append(f.cancelled, id)
	f.status = "expired"
	return nil
}

func (f *permitApprovals) withdrawn() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cancelled)
}

func (f *permitApprovals) CreateApproval(_ context.Context, in clicore.ApprovalRequest) (string, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.merge && len(f.created) > 0 && f.created[0].CommandHash == in.CommandHash && f.status != "denied" && f.status != "expired" {
		return "appr-p", "https://portal.example/approvals/appr-p/", false, nil
	}
	f.created = append(f.created, in)
	if f.status == "expired" {
		f.status, f.consumed = "pending", false // a new request waits for its own answer
	}
	return "appr-p", "https://portal.example/approvals/appr-p/", true, nil
}

func (f *permitApprovals) GetApproval(context.Context, string) (clicore.ApprovalState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return clicore.ApprovalState{}, f.getErr
	}
	scope := f.scope
	if scope == "" {
		scope = "command"
	}
	st := clicore.ApprovalState{ID: "appr-p", Status: f.status, Scope: scope, Note: f.note, Consumed: f.consumed}
	if len(f.created) > 0 {
		st.RequestID = f.created[0].RequestID
	}
	return st, nil
}

// ConsumeApproval is atomic, like the server's: only the first consume of an approval succeeds.
func (f *permitApprovals) ConsumeApproval(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.consumed {
		return errors.New("already used")
	}
	f.consumed = true
	return nil
}

func (f *permitApprovals) ContinueApproval(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.continued++
	return "req-parked", nil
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
	// The owner's own default mode (auto, bypassPermissions) never asks: a hosted Claude always runs in default.
	// The last one counts, so check that it is the last; and nothing may skip permissions.
	mode := ""
	for i, a := range args {
		if a == "--permission-mode" && i+1 < len(args) {
			mode = args[i+1]
		}
		if a == "--dangerously-skip-permissions" || a == "--allow-dangerously-skip-permissions" {
			t.Fatalf("a hosted Claude skips permissions: %q", args)
		}
	}
	if mode != "default" {
		t.Fatalf("a hosted Claude does not run in the default permission mode: %q", args)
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
	waitUntil(t, "the withdrawn approval", func() bool { return slices.Equal(f.withdrawn(), []string{"appr-p"}) })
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
	if got := f.withdrawn(); !slices.Equal(got, []string{"appr-p"}) {
		t.Fatalf("withdrawn after the hold: %q", got)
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
		if w := f.withdrawn(); !slices.Equal(w, []string{"appr-p"}) {
			t.Fatalf("withdrawn after the turn ended: %q", w)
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

// Two identical prompts (parallel tool calls) share the server's one pending approval: a once-approval lets only one
// of them run.
func TestAOnceApprovalRunsOnlyOnce(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := hostedPermitPoll
	hostedPermitPoll = 5 * time.Millisecond
	defer func() { hostedPermitPoll = old }()
	project := t.TempDir()
	if _, _, err := BindSessionInPane(project, "claude", "", "sess-o", nil); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{notifier: NoopNotifier{}}
	f := &permitApprovals{merge: true, scope: "once", status: "pending"}
	rt.setApprovalBridge(f, nil, keyedDeps())
	ask := func() map[string]any {
		return rt.hostedPermit(context.Background(), hostedPermitRequest{session: "sess-o", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}
	answers := make(chan map[string]any, 2)
	go func() { answers <- ask() }()
	go func() { answers <- ask() }()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	time.Sleep(50 * time.Millisecond) // both wait on it
	f.set("approved", "")
	allowed := 0
	for range 2 {
		if (<-answers)["behavior"] == "allow" {
			allowed++
		}
	}
	if allowed != 1 {
		t.Fatalf("a once-approval allowed %d calls", allowed)
	}
}

// A pending approval the server hands back for another turn's ask is not this ask's.
func TestAPendingApprovalOfAnotherTurnIsNotJoined(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	if _, _, err := BindSessionInPane(project, "claude", "", "sess-j", nil); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{notifier: NoopNotifier{}}
	f := &permitApprovals{merge: true, status: "pending"}
	rt.setApprovalBridge(f, nil, keyedDeps())
	input := map[string]any{"command": "rm -rf build"}
	first := make(chan struct{})
	go func() {
		defer close(first)
		rt.hostedPermit(context.Background(), hostedPermitRequest{session: "sess-j", project: project, tool: "Bash", input: input,
			guarded: true, request: "req-r", running: func() bool { return true }})
	}()
	defer func() { f.set("denied", ""); <-first }() // its wait ends before the next test changes the poll interval
	waitUntil(t, "the delivered task's approval", func() bool { return len(f.asked()) == 1 })
	answer := make(chan map[string]any, 1)
	go func() {
		answer <- rt.hostedPermit(context.Background(), hostedPermitRequest{session: "sess-j", project: project, tool: "Bash", input: input,
			running: func() bool { return true }})
	}()
	var got map[string]any
	select {
	case got = <-answer:
	case <-time.After(3 * time.Second):
		f.set("denied", "")
		t.Fatal("the owner's turn joined a delivered task's pending approval and waits on it")
	}
	if got["behavior"] != "deny" || !strings.Contains(got["message"].(string), "already waiting") {
		t.Fatalf("the owner's turn joined a delivered task's approval: %v", got)
	}
}

// A parked approval already used by another ask does not continue its task as approved.
func TestAParkedOnceApprovalUsedElsewhereDoesNotContinue(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	rt := &Runtime{notifier: NoopNotifier{}}
	f := &permitApprovals{status: "approved", scope: "once", consumed: true}
	rt.setApprovalBridge(f, nil, keyedDeps())
	rt.checkParked(context.Background(), parkedApproval{ID: "appr-p", Session: "sess-x", Since: time.Now()})
	f.mu.Lock()
	n := f.continued
	f.mu.Unlock()
	if n != 0 {
		t.Fatal("a used once-approval continued a parked task")
	}
}

// An approval the server says is approved but already used is not used again.
func TestAUsedOnceApprovalIsNotAllowedAgain(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := hostedPermitPoll
	hostedPermitPoll = 5 * time.Millisecond
	defer func() { hostedPermitPoll = old }()
	project := t.TempDir()
	if _, _, err := BindSessionInPane(project, "claude", "", "sess-u", nil); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{notifier: NoopNotifier{}}
	f := &permitApprovals{status: "pending", scope: "once"}
	rt.setApprovalBridge(f, nil, keyedDeps())
	answer := make(chan map[string]any, 1)
	go func() {
		answer <- rt.hostedPermit(context.Background(), hostedPermitRequest{session: "sess-u", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	f.mu.Lock()
	f.status, f.consumed = "approved", true // approved, and already used by another ask
	f.mu.Unlock()
	select {
	case got := <-answer:
		if got["behavior"] != "deny" || !strings.Contains(got["message"].(string), "already used") {
			t.Fatalf("answer: %v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no answer")
	}
}

// A turn Claude starts by itself after a delivered request finished inherits that request's guard, but its prompt
// must not reopen the finished request (its reply would turn back into "waiting").
func TestAPromptAfterADeliveredRequestFinishedIsNotFiledUnderIt(t *testing.T) {
	rt, h, id, f := permitRuntime(t)
	h.mu.Lock()
	h.sessions[id].proven = h.sessions[id].sess
	h.mu.Unlock()
	client := &fakeAgentClient{}
	req := clicore.AgentRequest{ID: "req-done", Tool: "claude", TargetSessionID: id}
	if !rt.deliverHosted(context.Background(), client, keyedDeps(), req, "x", "WAKE later", "laptop", 0) {
		t.Fatal("not delivered")
	}
	waitUntil(t, "the request to finish", func() bool { return strings.Contains(client.last()[1], "WAKE later") })
	waitUntil(t, "the wake-up turn's approval", func() bool { return len(f.asked()) == 1 })
	if got := f.asked()[0]; got.RequestID != "" {
		t.Fatalf("filed under the finished request %q", got.RequestID)
	}
	// The "waiting for the owner" progress goes through the approvals client.
	if last := f.last(); last[0] == "running" || strings.Contains(last[1], "Waiting") {
		t.Fatalf("the finished request's reply was reopened: %q", last)
	}
	f.set("denied", "")
}

// The guard hook's ask (no for_request) does not join a pending approval filed for another turn either.
func TestTheHookDoesNotJoinAnotherTurnsApproval(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	if _, _, err := BindSessionInPane(project, "claude", "", "sess-h", nil); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{notifier: NoopNotifier{}}
	f := &permitApprovals{merge: true, status: "pending"}
	rt.setApprovalBridge(f, nil, keyedDeps())
	// A hosted prompt of the owner's own turn left its approval pending.
	if _, _, _, err := f.CreateApproval(context.Background(), clicore.ApprovalRequest{CommandHash: ActionHash("Bash", "git push")}); err != nil {
		t.Fatal(err)
	}
	release := rt.runningHeadless("sess-h", "req-r") // a delivered request now asks for the same action
	defer release()
	resp := rt.approvalCheck(context.Background(), map[string]string{"session": "sess-h", "tool": "Bash", "text": "git push", "reason": "guard"})
	if !strings.Contains(string(resp.Data), `"deny"`) || !strings.Contains(string(resp.Data), "another turn") {
		t.Fatalf("the hook joined the owner's approval: %s", resp.Data)
	}
}

// The guard hook keeps its old joining: a task resent as a new request joins the approval its earlier request left
// pending (an earlier request's, not one filed for no request).
func TestAResentTaskStillJoinsItsEarlierApproval(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	if _, _, err := BindSessionInPane(project, "claude", "", "sess-r", nil); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{notifier: NoopNotifier{}}
	f := &permitApprovals{merge: true, status: "pending"}
	rt.setApprovalBridge(f, nil, keyedDeps())
	if _, _, _, err := f.CreateApproval(context.Background(), clicore.ApprovalRequest{RequestID: "req-x", CommandHash: ActionHash("Bash", "git push")}); err != nil {
		t.Fatal(err)
	}
	release := rt.runningHeadless("sess-r", "req-y")
	defer release()
	resp := rt.approvalCheck(context.Background(), map[string]string{"session": "sess-r", "tool": "Bash", "text": "git push", "reason": "guard"})
	if !strings.Contains(string(resp.Data), `"pending"`) {
		t.Fatalf("a resent task could not join its earlier approval: %s", resp.Data)
	}
}

// On the hook path, an ask for no request does not join a delivered request's pending approval either (the
// request's task would never be continued), and a failed check joins as before instead of refusing.
func TestTheHookSharesNoApprovalBetweenARequestAndNone(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	if _, _, err := BindSessionInPane(project, "claude", "", "sess-z", nil); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{notifier: NoopNotifier{}}
	f := &permitApprovals{merge: true, status: "pending"}
	rt.setApprovalBridge(f, nil, keyedDeps())
	if _, _, _, err := f.CreateApproval(context.Background(), clicore.ApprovalRequest{RequestID: "req-x", CommandHash: ActionHash("Bash", "git push")}); err != nil {
		t.Fatal(err)
	}
	ask := func() string {
		resp := rt.approvalCheck(context.Background(), map[string]string{"session": "sess-z", "tool": "Bash", "text": "git push", "reason": "guard"})
		return string(resp.Data)
	}
	if got := ask(); !strings.Contains(got, "another turn") { // no request is running: the ask is for none
		t.Fatalf("an ask for no request joined a delivered request's approval: %s", got)
	}
	f.mu.Lock()
	f.getErr = errors.New("503")
	f.mu.Unlock()
	release := rt.runningHeadless("sess-z", "req-y")
	defer release()
	if got := ask(); !strings.Contains(got, `"pending"`) {
		t.Fatalf("a failed check refused the hook's ask: %s", got)
	}
}

// Two prompts of a turn wait on one request (the second joined it): it is withdrawn only when the last of them stops,
// whichever filed it.
func TestAnApprovalIsWithdrawnWhenItsLastPromptStops(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	ask := func(ctx context.Context) map[string]any {
		return rt.hostedPermit(ctx, hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}
	filer, stopFiler := context.WithCancel(context.Background())
	defer stopFiler()
	first := make(chan map[string]any, 1)
	go func() { first <- ask(filer) }()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	joiner, stopJoiner := context.WithCancel(context.Background())
	defer stopJoiner()
	second := make(chan map[string]any, 1)
	go func() { second <- ask(joiner) }()
	waitUntil(t, "the second prompt to join", func() bool { return rt.waitersOn("appr-p") == 2 })
	stopFiler()
	<-first
	if w := f.withdrawn(); len(w) != 0 {
		t.Fatalf("withdrawn while another prompt still waits on it: %q", w)
	}
	stopJoiner()
	<-second
	if w := f.withdrawn(); !slices.Equal(w, []string{"appr-p"}) {
		t.Fatalf("the last prompt to stop did not withdraw it: %q", w)
	}
}

// A request withdrawn under a prompt that joined it (it raced the filer's withdraw): that prompt asks the owner
// again, once, instead of refusing as expired what nobody refused.
func TestAPromptWhoseJoinedRequestWasWithdrawnAsksAgain(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	f.set("pending", "")
	f.created = []clicore.ApprovalRequest{{CommandHash: ActionHash("Bash", "rm -rf build")}} // filed by a prompt now gone
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(context.Background(), hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the prompt to join", func() bool { return rt.waitersOn("appr-p") == 1 })
	f.set("expired", "") // the filer withdrew it
	waitUntil(t, "a new request", func() bool { return len(f.asked()) == 2 })
	f.set("approved", "")
	if got := <-done; got["behavior"] != "allow" {
		t.Fatalf("answer after asking again: %v", got)
	}
}

// A request the guard hook joined is left pending when the hosted prompt that filed it stops: the hook may park it
// and continue its task on a late approval.
func TestAnApprovalTheHookJoinedIsNotWithdrawn(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(ctx, hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	// The hook asks for the same action (no for_request): the server hands it the pending request.
	if d := statusOfDecision(rt.approvalCheck(context.Background(), map[string]string{"session": "sess-w", "tool": "Bash", "text": "rm -rf build"})); d != "pending" {
		t.Fatalf("hook ask: %q", d)
	}
	stop()
	<-done
	if w := f.withdrawn(); len(w) != 0 {
		t.Fatalf("a request the hook joined was withdrawn: %q", w)
	}
}

func withdrawRuntime(t *testing.T) (*Runtime, string, *permitApprovals) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old, oldMargin := hostedPermitPoll, hostedRefileMargin
	hostedPermitPoll, hostedRefileMargin = 5*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { hostedPermitPoll, hostedRefileMargin = old, oldMargin })
	project := t.TempDir()
	if _, _, err := BindSessionInPane(project, "claude", "", "sess-w", nil); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{notifier: NoopNotifier{}}
	f := &permitApprovals{merge: true, status: "pending"}
	rt.setApprovalBridge(f, nil, keyedDeps())
	return rt, project, f
}

func (rt *Runtime) waitersOn(id string) int {
	s := rt.approvals()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waiters[id]
}

func statusOfDecision(r daemonctl.Response) string {
	var d struct{ Decision string }
	_ = json.Unmarshal(r.Data, &d)
	return d.Decision
}

// The owner approves just as the hold runs out (after the last look): the server will not withdraw an answered
// request, and the prompt honours the approval instead of refusing it.
func TestAnApprovalThatLandsAsTheHoldEndsIsHonoured(t *testing.T) {
	_, h, id, f := permitRuntime(t)
	hostedPermitPoll = time.Hour // no look before the hold ends
	hostedPermitHold = 300 * time.Millisecond
	f.set("pending", "")
	ch := ownerTurn(t, h, id, "ASK Bash rm -rf build")
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	f.set("approved", "")
	if r := resultOf(t, ch); r.Text != "allowed" {
		t.Fatalf("answer: %q", r.Text)
	}
	if w := f.withdrawn(); len(w) != 0 {
		t.Fatalf("an approved request was withdrawn: %q", w)
	}
}

// The hook joins in the gap before the hosted prompt that filed the request has recorded it: still never withdrawn.
func TestAHookJoinBeforeTheFilingIsRecordedStillKeepsTheApproval(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	s := rt.approvals()
	s.mu.Lock()
	s.hookJoined["appr-p"] = time.Now() // the hook joined first
	s.mu.Unlock()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(ctx, hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	stop()
	<-done
	if w := f.withdrawn(); len(w) != 0 {
		t.Fatalf("a request the hook joined was withdrawn: %q", w)
	}
}

// A request this service withdrew reads as "withdrawn" to an ask still polling it; one that ran out reads "expired".
func TestAWithdrawnApprovalReadsAsWithdrawn(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(ctx, hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	stop()
	<-done
	if got := statusOf(rt.approvalStatusOp(context.Background(), "appr-p")); got != "withdrawn" {
		t.Fatalf("status of a withdrawn request = %q", got)
	}
	if got := statusOf(rt.approvalStatusOp(context.Background(), "appr-other")); got != "expired" {
		t.Fatalf("status of a request that ran out = %q", got)
	}
}

// The withdraw is noted before the server is told: an ask polling the request while the withdraw is on its way reads
// "withdrawn", not "expired".
func TestAWithdrawIsNotedBeforeTheServerIsTold(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	var noted bool
	f.onCancel = func() {
		s := rt.approvals()
		s.mu.Lock()
		_, noted = s.withdrawn["appr-p"]
		s.mu.Unlock()
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(ctx, hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	stop()
	<-done
	if !noted {
		t.Fatal("the withdraw was not noted before the server was told")
	}
}

// Asking again after a withdrawn join keeps the first ask's hold: the prompt never waits longer than one hold.
func TestAskingAgainKeepsTheFirstHold(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	old := hostedPermitHold
	hostedPermitHold = time.Second
	t.Cleanup(func() { hostedPermitHold = old })
	f.set("pending", "")
	f.created = []clicore.ApprovalRequest{{CommandHash: ActionHash("Bash", "rm -rf build")}} // filed by a prompt now gone
	start := time.Now()
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(context.Background(), hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the prompt to join", func() bool { return rt.waitersOn("appr-p") == 1 })
	time.Sleep(700 * time.Millisecond)
	f.set("expired", "") // withdrawn late in the hold: it asks again, for what is left
	waitUntil(t, "a new request", func() bool { return len(f.asked()) == 2 })
	got := <-done
	if got["behavior"] != "deny" {
		t.Fatalf("answer: %v", got)
	}
	if d := time.Since(start); d > 1450*time.Millisecond {
		t.Fatalf("the prompt waited %v, longer than one hold", d)
	}
}

// A joined request withdrawn with too little of the hold left: the prompt refuses instead of asking the owner about a
// request it would withdraw again at once.
func TestNoAskingAgainAtTheEndOfTheHold(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	old := hostedPermitHold
	hostedPermitHold = 300 * time.Millisecond
	t.Cleanup(func() { hostedPermitHold = old })
	hostedRefileMargin = time.Hour // never enough left
	f.set("pending", "")
	f.created = []clicore.ApprovalRequest{{CommandHash: ActionHash("Bash", "rm -rf build")}}
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(context.Background(), hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the prompt to join", func() bool { return rt.waitersOn("appr-p") == 1 })
	f.set("expired", "")
	if got := <-done; got["behavior"] != "deny" {
		t.Fatalf("answer: %v", got)
	}
	if n := len(f.asked()); n != 1 {
		t.Fatalf("asked the owner again with no time left: %d requests", n)
	}
}

// A withdraw the server did not get (a network error) is tried again in the background; a refusal is not.
func TestAWithdrawThatDidNotReachTheServerIsTriedAgain(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	old := withdrawRetries
	withdrawRetries = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	t.Cleanup(func() { withdrawRetries = old })
	f.cancelErr = []error{errors.New("connection reset"), &clicore.APIError{Status: 502}}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(ctx, hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	stop()
	<-done
	waitUntil(t, "the withdraw on its third try", func() bool { return slices.Equal(f.withdrawn(), []string{"appr-p"}) })
}

// A background retry is skipped once someone waits on the request again.
func TestAWithdrawRetryStopsWhenTheRequestIsJoinedAgain(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	old := withdrawRetries
	withdrawRetries = []time.Duration{time.Second} // after the hook has joined, even under -race
	t.Cleanup(func() { withdrawRetries = old })
	f.cancelErr = []error{errors.New("connection reset")}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(ctx, hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	stop()
	<-done
	// The hook joins the still-pending request before the retry.
	if d := statusOfDecision(rt.approvalCheck(context.Background(), map[string]string{"session": "sess-w", "tool": "Bash", "text": "rm -rf build"})); d != "pending" {
		t.Fatalf("hook ask: %q", d)
	}
	if n := len(f.asked()); n != 1 {
		t.Fatalf("the hook did not join the pending request (%d requests)", n)
	}
	time.Sleep(1500 * time.Millisecond)
	if w := f.withdrawn(); len(w) != 0 {
		t.Fatalf("the retry withdrew a request the hook joined: %q", w)
	}
}

// A withdraw whose answer was lost: the next try is refused because the request is already withdrawn, and the
// request stays noted as withdrawn (an ask polling it asks again, not refuses).
func TestAWithdrawWhoseAnswerWasLostStaysNoted(t *testing.T) {
	rt, project, f := withdrawRuntime(t)
	old := withdrawRetries
	withdrawRetries = []time.Duration{10 * time.Millisecond}
	t.Cleanup(func() { withdrawRetries = old })
	f.onCancel = func() {
		f.mu.Lock()
		if len(f.cancelErr) > 0 {
			f.status = "expired" // the first try reached the server; its answer is lost below
		}
		f.mu.Unlock()
	}
	f.cancelErr = []error{errors.New("connection reset")}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(ctx, hostedPermitRequest{session: "sess-w", project: project, tool: "Bash",
			input: map[string]any{"command": "rm -rf build"}, running: func() bool { return true }})
	}()
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	stop()
	<-done
	time.Sleep(200 * time.Millisecond) // the retry ran, and was refused as not pending
	if got := statusOf(rt.approvalStatusOp(context.Background(), "appr-p")); got != "withdrawn" {
		t.Fatalf("status after a lost answer = %q, want withdrawn", got)
	}
}

// Review round 23 (PR #222 round 24): a can_use_tool request carries no folder (tool_name, input, tool_use_id,
// permission_suggestions only). In the owner's own turn an exact grant is judged from the session's project; a delivered
// task's prompt still has no folder, so a grant for git or a recursive search does not cover it.
func TestHostedOwnerTurnGrantsAreJudgedFromTheProject(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _, err := BindSessionInPane(project, "claude", "", "hosted-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	future := time.Now().Add(time.Hour)
	runtime.setApprovalBridge(&approvalsFake{grants: []clicore.ActionGrant{
		{AgentID: b.AgentID, Scope: "command", CommandHash: ActionHash("Bash", "git log"), ExpiresAt: &future},
		{AgentID: b.AgentID, Scope: "command", CommandHash: ActionHash("Bash", "rg password"), ExpiresAt: &future},
	}}, nil, keyedDeps())
	for _, cmd := range []string{"git log", "rg password"} {
		for _, guarded := range []bool{false, true} {
			p := hostedPermitRequest{session: "hosted-1", project: project, tool: "Bash", input: map[string]any{"command": cmd},
				guarded: guarded, running: func() bool { return false }, deadline: time.Now()}
			got := runtime.hostedPermit(context.Background(), p)["behavior"]
			if want := map[bool]string{false: "allow", true: "deny"}[guarded]; got != want {
				t.Errorf("%q (guarded %v): %v, want %s", cmd, guarded, got, want)
			}
		}
	}
}
