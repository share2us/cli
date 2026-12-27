// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/hosted"
)

// fakeHostedAgent is a minimal stream-json Claude: each prompt is one turn with lifecycle events, answered with
// "done: <prompt>". A prompt containing SLOW takes a second; one containing EXIT ends the process.
func fakeHostedAgent() {
	if os.Getenv("S2U_FAKE_FAIL_RESUME") == "1" {
		for _, a := range os.Args {
			if a == "--resume" {
				os.Exit(1) // "no conversation found"
			}
		}
	}
	if f := os.Getenv("S2U_FAKE_ARGS_FILE"); f != "" {
		_ = os.WriteFile(f, []byte(strings.Join(os.Args[1:], "\n")), 0o600)
	}
	var mu sync.Mutex
	emit := func(v map[string]any) {
		b, _ := json.Marshal(v)
		mu.Lock()
		fmt.Println(string(b))
		mu.Unlock()
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		var in map[string]any
		if json.Unmarshal(sc.Bytes(), &in) != nil {
			continue
		}
		switch in["type"] {
		case "control_request":
			emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": in["request_id"]}})
		case "user":
			uuid, _ := in["uuid"].(string)
			msg, _ := in["message"].(map[string]any)
			text, _ := msg["content"].(string)
			if f := os.Getenv("S2U_FAKE_PROMPTS_FILE"); f != "" {
				if fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
					_, _ = fh.WriteString(text + "\n")
					_ = fh.Close()
				}
			}
			emit(map[string]any{"type": "command_lifecycle", "command_uuid": uuid, "state": "queued"})
			emit(map[string]any{"type": "command_lifecycle", "command_uuid": uuid, "state": "started"})
			emit(map[string]any{"type": "system", "subtype": "init", "session_id": "fake"})
			if strings.Contains(text, "EXIT") {
				os.Exit(3)
			}
			if strings.Contains(text, "DIE") {
				time.Sleep(400 * time.Millisecond) // long enough to queue another turn behind it
				os.Exit(3)
			}
			if strings.Contains(text, "SLOW") {
				time.Sleep(time.Second)
			}
			reply := "done: " + text
			if _, arg, ok := strings.Cut(text, "ASK "); ok {
				// A permission prompt: "<tag> ASK <tool> <command>" asks for Bash (or the named tool) and reports the answer.
				arg, _, _ = strings.Cut(arg, "\n") // a delivered prompt wraps it in more lines
				name, command, _ := strings.Cut(strings.TrimSpace(arg), " ")
				reply = fakePermissionPrompt(sc, emit, name, command)
				if reply == "" {
					emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "session_id": "fake",
						"user_message_uuids": []string{uuid}})
					emit(map[string]any{"type": "command_lifecycle", "command_uuid": uuid, "state": "completed"})
					continue
				}
			}
			emit(map[string]any{"type": "result", "subtype": "success", "result": reply, "session_id": "fake",
				"user_message_uuids": []string{uuid}})
			emit(map[string]any{"type": "command_lifecycle", "command_uuid": uuid, "state": "completed"})
			if strings.Contains(text, "WAKE") {
				// Later, a turn of Claude's own (as when background work ends) asks for a permission.
				time.Sleep(500 * time.Millisecond)
				emit(map[string]any{"type": "system", "subtype": "init", "session_id": "fake"})
				answer := fakePermissionPrompt(sc, emit, "Bash", "rm -rf wake")
				emit(map[string]any{"type": "result", "subtype": "success", "result": "woke: " + answer, "session_id": "fake"})
			}
		}
	}
}

// fakePermissionPrompt sends a can_use_tool request and waits for its answer: "allowed" or "denied: <message>". An
// interrupt meanwhile withdraws the request and returns "" (the turn ends interrupted).
func fakePermissionPrompt(sc *bufio.Scanner, emit func(map[string]any), tool, command string) string {
	id := "perm-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	emit(map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{"subtype": "can_use_tool",
		"tool_name": tool, "input": map[string]any{"command": command}, "tool_use_id": "toolu_fake"}})
	for sc.Scan() {
		var in map[string]any
		if json.Unmarshal(sc.Bytes(), &in) != nil {
			continue
		}
		switch in["type"] {
		case "control_request": // an interrupt
			emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": in["request_id"]}})
			emit(map[string]any{"type": "control_cancel_request", "request_id": id})
			return ""
		case "control_response":
			resp, _ := in["response"].(map[string]any)
			if resp["request_id"] != id {
				continue
			}
			answer, _ := resp["response"].(map[string]any)
			if answer["behavior"] == "allow" {
				return "allowed"
			}
			msg, _ := answer["message"].(string)
			return "denied: " + msg
		}
	}
	return ""
}

// useFakeHosted makes hosted sessions run fakeHostedAgent, and records each start's config (read with the returned
// snapshot function).
func useFakeHosted(t *testing.T) func() []hosted.Config {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var mu sync.Mutex
	var starts []hosted.Config
	old, oldDelay := hostedStart, hostedRestartDelay
	hostedRestartDelay = 50 * time.Millisecond
	hostedStart = func(ctx context.Context, cfg hosted.Config) (*hosted.Session, error) {
		mu.Lock()
		starts = append(starts, cfg)
		mu.Unlock()
		exe, _ := os.Executable()
		cfg.Command = exe
		cfg.Env = append(cfg.Env, "S2U_FAKE_HOSTED_AGENT=1")
		return hosted.Start(ctx, cfg)
	}
	oldProof := hostedProofRequired
	hostedProofRequired = false // the fake agent runs no hooks
	t.Cleanup(func() { hostedStart, hostedRestartDelay, hostedProofRequired = old, oldDelay, oldProof })
	return func() []hosted.Config {
		mu.Lock()
		defer mu.Unlock()
		return append([]hosted.Config(nil), starts...)
	}
}

func newHostedRuntime(t *testing.T) (*Runtime, *hostedHost) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	rt := &Runtime{life: ctx}
	h := rt.hostedSessions()
	h.configure(t.Logf, true, false)
	h.opsReady()
	t.Cleanup(func() {
		cancel()
		h.closeAll(2 * time.Second)
	})
	return rt, h
}

func (f *fakeAgentClient) statuses() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.reports))
	for i, r := range f.reports {
		out[i] = r[0]
	}
	return out
}

func (f *fakeAgentClient) last() [2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reports) == 0 {
		return [2]string{}
	}
	return f.reports[len(f.reports)-1]
}

// A delivered request for a hosted session runs as a guarded turn and its answer goes back to the sender.
func TestADeliveredRequestRunsAsAGuardedHostedTurn(t *testing.T) {
	useFakeHosted(t)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeAgentClient{}
	req := clicore.AgentRequest{ID: "req-1", Tool: "claude", TargetSessionID: id, SenderDeviceID: "dev-a"}
	if !rt.deliverHosted(context.Background(), client, Deps{Logf: t.Logf}, req, "look", "SLOW look at the code", "laptop", 0) {
		t.Fatal("not delivered to the hosted session")
	}
	waitUntil(t, "the turn to run", func() bool {
		guarded, request, ok := h.guard(id)
		return ok && guarded && request == "req-1"
	})
	headless := func() string {
		s := rt.approvals()
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.headless[id]
	}
	if got := headless(); got != "req-1" {
		t.Fatalf("approvals filed during the turn are tied to %q, want req-1", got)
	}
	waitUntil(t, "the report", func() bool { return client.last()[0] == "done" })
	if got := headless(); got != "" {
		t.Fatalf("approvals still tied to %q after the turn", got)
	}
	if got := client.last()[1]; !strings.Contains(got, "SLOW look at the code") || !strings.Contains(got, "request req-1") {
		t.Fatalf("reported %q, want the answer to the framed prompt", got)
	}
	if guarded, _, _ := h.guard(id); guarded {
		t.Fatal("guard still on after the delivered turn")
	}
	if st := client.statuses(); st[0] != "running" {
		t.Fatalf("statuses %v", st)
	}
}

// The owner's own prompt is not guarded; the hook's question is answered per session.
func TestTheHostedGuardOpAnswersPerTurn(t *testing.T) {
	useFakeHosted(t)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	ask := func() (guarded bool, ok bool) {
		resp := rt.hostedControl(daemonctl.Request{Op: "hosted-guard", Args: map[string]string{"session": id}})
		var g struct{ Guarded bool }
		_ = json.Unmarshal(resp.Data, &g)
		return g.Guarded, resp.OK
	}
	if _, ch, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "SLOW mine", nil); err != nil {
		t.Fatal(err)
	} else {
		waitUntil(t, "the owner's turn to run", func() bool {
			_, sess, _ := h.entry(id)
			_, busy := sess.Current()
			return busy
		})
		if g, ok := ask(); !ok || g {
			t.Fatalf("owner's turn: guarded=%v ok=%v", g, ok)
		}
		<-ch
	}
	if _, ok := ask(); ok {
		// fine: hosted, idle
	} else {
		t.Fatal("hosted session not recognised")
	}
	resp := rt.hostedControl(daemonctl.Request{Op: "hosted-guard", Args: map[string]string{"session": "nope"}})
	if resp.OK {
		t.Fatal("an unknown session was answered as hosted")
	}
}

// Hosted sessions are saved and resumed by the next daemon: fresh ones under the same id (--session-id), used ones
// with --resume.
func TestHostedSessionsAreResumedByTheNextDaemon(t *testing.T) {
	starts := useFakeHosted(t)
	_, h := newHostedRuntime(t)
	dir := t.TempDir()
	id, err := h.start(dir, "work")
	if err != nil {
		t.Fatal(err)
	}
	// Never print a Config: its Env is the process environment, secrets included.
	if cfg := starts()[0]; cfg.SessionID != "" || !contains(cfg.Args, "--session-id") || !contains(cfg.Args, id) {
		t.Fatalf("first start: resume %q, --session-id given %v; want --session-id %s", cfg.SessionID, contains(cfg.Args, "--session-id"), id)
	}
	_, ch, _ := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "hi", nil)
	<-ch
	h.closeAll(2 * time.Second)

	_, h2 := newHostedRuntime(t)
	if n := h2.restore(); n != 1 {
		t.Fatalf("restored %d", n)
	}
	all := starts()
	cfg := all[len(all)-1]
	if cfg.SessionID != id || contains(cfg.Args, "--session-id") || cfg.Dir != dir {
		t.Fatalf("resumed with resume %q, --session-id given %v, dir %q; want --resume %s in %s", cfg.SessionID, contains(cfg.Args, "--session-id"), cfg.Dir, id, dir)
	}
	if !contains(cfg.Env, HostedSessionEnv+"="+id) {
		t.Fatal("the hosted session id is not in its environment")
	}
}

// A Claude that exits unexpectedly is started again; a stopped session is not, and is forgotten.
func TestAnExitedHostedSessionIsRestartedButAStoppedOneIsNot(t *testing.T) {
	starts := useFakeHosted(t)
	_, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	_, ch, _ := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "EXIT", nil)
	if r := <-ch; r.Subtype != "exited" {
		t.Fatalf("result %+v", r)
	}
	waitUntil(t, "the restart", func() bool {
		_, sess, ok := h.entry(id)
		if !ok {
			return false
		}
		select {
		case <-sess.Done():
			return false
		default:
			return len(starts()) == 2
		}
	})
	if !h.stop(id) {
		t.Fatal("stop failed")
	}
	time.Sleep(200 * time.Millisecond)
	if len(starts()) != 2 || h.hosts(id) {
		t.Fatalf("starts %d, hosted %v after stop", len(starts()), h.hosts(id))
	}
	if list, _ := loadHostedRecords(); len(list) != 1 || !list[0].Stopped {
		t.Fatalf("the stopped session is not kept as stopped (%d records)", len(list))
	}
	// The next service does not start it again.
	_, h2 := newHostedRuntime(t)
	if n := h2.restore(); n != 0 || h2.hosts(id) || h2.state(id) != hostedStoppedOne {
		t.Fatalf("restored %d, hosted %v, state %v", n, h2.hosts(id), h2.state(id))
	}
}

// A session that keeps exiting is left stopped, and delivered requests are no longer held for it.
func TestAHostedSessionThatKeepsExitingIsGivenUp(t *testing.T) {
	useFakeHosted(t)
	old := hostedMaxRestarts
	hostedMaxRestarts = 1
	defer func() { hostedMaxRestarts = old }()
	_, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		waitUntil(t, "the session to run", func() bool { _, _, ok := h.entry(id); return ok })
		_, ch, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "EXIT", nil)
		if err != nil {
			t.Fatal(err)
		}
		<-ch
	}
	waitUntil(t, "giving up", func() bool { return !h.hosts(id) })
	if list, _ := loadHostedRecords(); len(list) != 1 {
		t.Fatalf("a given-up session is no longer saved (the next start would not retry it): %+v", len(list))
	}
}

// A cancelled request that has not started is taken out of the queue and never runs.
func TestACancelledQueuedHostedRequestNeverRuns(t *testing.T) {
	useFakeHosted(t)
	old := cancelPoll
	cancelPoll = 50 * time.Millisecond
	defer func() { cancelPoll = old }()
	prompts := filepath.Join(t.TempDir(), "prompts")
	t.Setenv("S2U_FAKE_PROMPTS_FILE", prompts)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	_, first, _ := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "SLOW owner first", nil)
	client := &hostedCancelClient{cancelled: map[string]bool{"req-2": true}}
	req := clicore.AgentRequest{ID: "req-2", Tool: "claude", TargetSessionID: id}
	if !rt.deliverHosted(context.Background(), client, Deps{Logf: t.Logf}, req, "x", "never run me", "", 0) {
		t.Fatal("not delivered")
	}
	waitUntil(t, "the withdrawal", func() bool {
		_, sess, _ := h.entry(id)
		return len(sess.Queued()) == 0
	})
	<-first
	time.Sleep(300 * time.Millisecond)
	raw, _ := os.ReadFile(prompts)
	if strings.Contains(string(raw), "never run me") {
		t.Fatal("the cancelled request reached Claude")
	}
	for _, r := range client.reports() {
		if r == "done" {
			t.Fatal("the cancelled request ran")
		}
	}
	rt.parkMu.Lock()
	parked, started := rt.parked[req.ID], rt.started[req.ID]
	rt.parkMu.Unlock()
	if parked || started {
		t.Fatalf("the cancelled request was not settled: parked %v, started %v", parked, started)
	}
}

// A guarded tool call that asks to run in the background is recognised.
func TestLaunchesBackgroundWork(t *testing.T) {
	for _, c := range []struct {
		in   map[string]any
		want bool
	}{
		{map[string]any{"command": "ls"}, false},
		{map[string]any{"run_in_background": false}, false},
		{map[string]any{"run_in_background": true}, true},
		{map[string]any{"run_in_background": "true"}, true},
		{map[string]any{"run_in_background": json.Number("1")}, true},
	} {
		if got := LaunchesBackgroundWork("Bash", c.in); got != c.want {
			t.Errorf("%v: %v", c.in, got)
		}
	}
	for _, tool := range []string{"Monitor", "ScheduleWakeup", "CronCreate", "RemoteTrigger"} {
		if !LaunchesBackgroundWork(tool, map[string]any{}) {
			t.Errorf("%s is not refused in a delivered turn", tool)
		}
	}
	if LaunchesBackgroundWork("Read", map[string]any{"file_path": "x"}) {
		t.Error("a plain read counts as background work")
	}
}

// The hosted commands are the owner's: a guarded turn cannot run them.
func TestHostedCommandsAreSelfProtected(t *testing.T) {
	for _, cmd := range []string{"s2u agent host", "s2u agent hosted clear-guard abc", "share2us agent hosted prompt abc hi"} {
		if !SelfProtected(t.TempDir(), "Bash", map[string]any{"command": cmd}) {
			t.Errorf("%q is not self-protected", cmd)
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// hostedCancelClient reports the listed requests as cancelled by their sender.
type hostedCancelClient struct {
	fakeAgentClient
	cancelled map[string]bool
}

func (c *hostedCancelClient) AgentInjectStatus(_ context.Context, id string) (clicore.AgentInjectState, error) {
	if c.cancelled[id] {
		return clicore.AgentInjectState{Status: "cancelled"}, nil
	}
	return clicore.AgentInjectState{Status: "running"}, nil
}

func (c *hostedCancelClient) reports() []string { return c.statuses() }

// A session whose Claude exits during its first turn has saved the session under its id: it is resumed, not
// started again with --session-id (Claude would refuse that id).
func TestAHostedSessionThatExitsInItsFirstTurnIsResumed(t *testing.T) {
	starts := useFakeHosted(t)
	_, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "EXIT", nil); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the restart", func() bool { h.list(); return len(starts()) == 2 })
	if cfg := starts()[1]; cfg.SessionID != id || contains(cfg.Args, "--session-id") {
		t.Fatalf("restart: resume %q, --session-id given %v; want --resume %s", cfg.SessionID, contains(cfg.Args, "--session-id"), id)
	}
}

// A delivered request still queued when Claude exits never reached it: it runs after the restart instead of failing.
func TestARequestQueuedWhenClaudeExitsRunsAfterTheRestart(t *testing.T) {
	useFakeHosted(t)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "DIE", nil); err != nil {
		t.Fatal(err)
	}
	client := &fakeAgentClient{}
	req := clicore.AgentRequest{ID: "req-q", Tool: "claude", TargetSessionID: id}
	if !rt.deliverHosted(context.Background(), client, Deps{Logf: t.Logf}, req, "x", "queued behind", "", 0) {
		t.Fatal("not delivered")
	}
	end := time.Now().Add(10 * time.Second)
	for client.last()[0] != "done" && client.last()[0] != "failed" && time.Now().Before(end) {
		h.list() // races a restart (run with -race)
		time.Sleep(20 * time.Millisecond)
	}
	if st := client.last(); st[0] != "done" || !strings.Contains(st[1], "queued behind") {
		t.Fatalf("report %v, want the request run after the restart", st)
	}
}

// A request whose start cannot be recorded is not run: after a restart its hand-back would be accepted again.
func TestAHostedRequestWhoseStartCannotBeRecordedIsNotRun(t *testing.T) {
	useFakeHosted(t)
	prompts := filepath.Join(t.TempDir(), "prompts")
	t.Setenv("S2U_FAKE_PROMPTS_FILE", prompts)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	pins := filepath.Join(t.TempDir(), "pinned_senders.json")
	if err := os.WriteFile(pins, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &fakeAgentClient{}
	req := clicore.AgentRequest{ID: "req-n", Tool: "claude", TargetSessionID: id, SenderDeviceID: "dev", Nonce: "n-1"}
	deps := Deps{Logf: t.Logf, SenderPins: &SenderPins{path: pins}}
	if !rt.deliverHosted(context.Background(), client, deps, req, "x", "must not run", "", 0) {
		t.Fatal("not delivered")
	}
	waitUntil(t, "the report", func() bool { return client.last()[0] == "failed" })
	if raw, _ := os.ReadFile(prompts); strings.Contains(string(raw), "must not run") {
		t.Fatal("the request reached Claude")
	}
}

// A hosted Claude that cannot be launched at all is retried, then given up, so requests stop waiting for it.
func TestAHostedSessionThatCannotLaunchIsGivenUp(t *testing.T) {
	useFakeHosted(t)
	_, h1 := newHostedRuntime(t)
	id, err := h1.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	h1.closeAll(2 * time.Second)
	var mu sync.Mutex
	tries := 0
	hostedStart = func(context.Context, hosted.Config) (*hosted.Session, error) {
		mu.Lock()
		tries++
		mu.Unlock()
		return nil, errors.New("claude: not found")
	}
	old := hostedMaxRestarts
	hostedMaxRestarts = 2
	defer func() { hostedMaxRestarts = old }()
	_, h2 := newHostedRuntime(t)
	if n := h2.restore(); n != 0 {
		t.Fatalf("restored %d", n)
	}
	waitUntil(t, "giving up", func() bool { return !h2.hosts(id) })
	mu.Lock()
	defer mu.Unlock()
	if tries != 3 {
		t.Fatalf("launch tried %d times, want 1 + 2 retries", tries)
	}
}

// Stopping the service closes hosted Claudes gracefully (input closed, then waited for); they are not killed the
// moment the service's context ends.
func TestStoppingTheServiceClosesHostedSessionsGracefully(t *testing.T) {
	useFakeHosted(t)
	ctx, cancel := context.WithCancel(context.Background())
	rt := &Runtime{life: ctx}
	h := rt.hostedSessions()
	h.logf = t.Logf
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	_, sess, _ := h.entry(id)
	cancel()
	select {
	case <-sess.Done():
		t.Fatal("the hosted Claude was killed when the service's context ended")
	case <-time.After(300 * time.Millisecond):
	}
	h.closeAll(2 * time.Second)
	select {
	case <-sess.Done():
	default:
		t.Fatal("closeAll returned with the session still running")
	}
	if err := sess.Err(); err != hosted.ErrClosed {
		t.Fatalf("ended with %v, want a clean exit (not killed)", err)
	}
}

// The daemon's working directory is not the caller's, so a relative folder is refused.
func TestAHostedSessionNeedsAnAbsoluteFolder(t *testing.T) {
	useFakeHosted(t)
	_, h := newHostedRuntime(t)
	if _, err := h.start(".", ""); err == nil {
		t.Fatal("a relative folder was hosted")
	}
}

// Turn ids restart in every Claude process: a result kept from an earlier process is never handed to a turn of the
// current one, and a cancel for an earlier process's turn leaves the current one alone.
func TestATurnOfAnEarlierProcessIsNotConfusedWithACurrentOne(t *testing.T) {
	useFakeHosted(t)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	e, _, _ := h.entry(id)
	old := &hostedSelf{sess: new(hosted.Session)}
	h.finished(e, old, hosted.Result{Turn: hosted.Turn{ID: "t1", Owner: hosted.Owner{Kind: hosted.OwnerTask}}, Text: "stale"})
	turn, ch, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "SLOW fresh", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.id != "t1" {
		t.Fatalf("the test needs the current process's first turn, got %s", turn.id)
	}
	d := &hostedDelivery{rt: rt, deps: Deps{Logf: t.Logf}, req: clicore.AgentRequest{ID: "r", TargetSessionID: id}}
	d.cancelTurn(hostedTurn{sess: old.sess, id: "t1"})
	select {
	case r := <-ch:
		if r.Text != "done: SLOW fresh" || r.Interrupted {
			t.Fatalf("got %q (interrupted %v), want the current turn's own answer", r.Text, r.Interrupted)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result")
	}
}

// A closing session starts no queued turn: a delivered request behind the running turn is not marked started (the
// next daemon takes its hand-back) and never reaches Claude.
func TestAClosingHostedSessionStartsNoQueuedRequest(t *testing.T) {
	useFakeHosted(t)
	prompts := filepath.Join(t.TempDir(), "prompts")
	t.Setenv("S2U_FAKE_PROMPTS_FILE", prompts)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "SLOW mine", nil); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the owner's turn", func() bool { _, s, ok := h.entry(id); _, busy := s.Current(); return ok && busy })
	req := clicore.AgentRequest{ID: "req-c", Tool: "claude", TargetSessionID: id}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !rt.deliverHosted(ctx, &fakeAgentClient{}, Deps{Logf: t.Logf}, req, "x", "behind the close", "", 0) {
		t.Fatal("not delivered")
	}
	h.closeAll(5 * time.Second)
	rt.parkMu.Lock()
	started := rt.started[req.ID]
	rt.parkMu.Unlock()
	if started {
		t.Fatal("the queued request was marked started while the session closed")
	}
	if raw, _ := os.ReadFile(prompts); strings.Contains(string(raw), "behind the close") {
		t.Fatal("the queued request reached Claude")
	}
}

// A first turn that is refused leaves the session unused: Claude never saved it, so a restart must not --resume it.
func TestARefusedFirstTurnLeavesTheSessionUnused(t *testing.T) {
	useFakeHosted(t)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	pins := filepath.Join(t.TempDir(), "pinned_senders.json")
	if err := os.WriteFile(pins, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &fakeAgentClient{}
	req := clicore.AgentRequest{ID: "req-u", Tool: "claude", TargetSessionID: id, SenderDeviceID: "dev", Nonce: "n-1"}
	if !rt.deliverHosted(context.Background(), client, Deps{Logf: t.Logf, SenderPins: &SenderPins{path: pins}}, req, "x", "refused", "", 0) {
		t.Fatal("not delivered")
	}
	waitUntil(t, "the report", func() bool { return client.last()[0] == "failed" })
	if list, _ := loadHostedRecords(); len(list) != 1 || list[0].Used {
		t.Fatalf("after a refused first turn the session is marked used (%d records)", len(list))
	}
}

// When the folder cannot be bound to the hosted session, hosting fails and nothing is left running.
func TestHostingFailsWhenTheFolderCannotBeBound(t *testing.T) {
	useFakeHosted(t)
	rt, h := newHostedRuntime(t)
	p, err := BindingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p, 0o700); err != nil { // a directory where the file should be: it cannot be written
		t.Fatal(err)
	}
	resp := rt.hostedControl(daemonctl.Request{Op: "hosted-start", Args: map[string]string{"project": t.TempDir()}})
	if resp.OK {
		t.Fatal("hosting reported success without a binding")
	}
	if len(h.list()) != 0 {
		t.Fatal("a session was left running")
	}
}

// IsHostedSession answers from the saved list (the service may be down): a hosted session's binding must not move.
func TestIsHostedSessionReadsTheSavedList(t *testing.T) {
	useFakeHosted(t)
	_, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !IsHostedSession(id) || IsHostedSession("other") || IsHostedSession("") {
		t.Fatal("IsHostedSession wrong while hosted")
	}
	h.stop(id)
	if IsHostedSession(id) {
		t.Fatal("a stopped session still counts as hosted")
	}
}

// The guard hook cannot be switched off by the project: the inline settings keep hooks on.
func TestHostedSettingsKeepHooksOn(t *testing.T) {
	raw, err := hostedSettings("/usr/bin/s2u")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	if v, ok := m["disableAllHooks"].(bool); !ok || v {
		t.Fatalf("disableAllHooks = %v, want false", m["disableAllHooks"])
	}
}

// Two deliveries of one request (a continuation after an approval) each keep their own start hook: settling the
// first does not remove the second's, so the second is recorded and tied to the request when it starts.
func TestDeliveriesSharingARequestKeepTheirOwnStartHooks(t *testing.T) {
	useFakeHosted(t)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeAgentClient{}
	req := clicore.AgentRequest{ID: "req-r", Tool: "claude", TargetSessionID: id}
	// The first ends (and settles) while the owner's turn runs and the second still waits in the queue.
	if !rt.deliverHosted(context.Background(), client, Deps{Logf: t.Logf}, req, "x", "one", "", 0) {
		t.Fatal("not delivered")
	}
	if _, _, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "SLOW mine", nil); err != nil {
		t.Fatal(err)
	}
	if !rt.deliverHosted(context.Background(), client, Deps{Logf: t.Logf}, req, "x", "SLOW two", "", 0) {
		t.Fatal("not delivered")
	}
	waitUntil(t, "the second turn", func() bool {
		_, s, ok := h.entry(id)
		if !ok {
			return false
		}
		cur, busy := s.Current()
		return busy && strings.Contains(cur.Prompt, "SLOW two")
	})
	s := rt.approvals()
	s.mu.Lock()
	tied := s.headless[id]
	s.mu.Unlock()
	if tied != "req-r" {
		t.Fatalf("the second delivery's approvals are tied to %q, want req-r", tied)
	}
}

// A folder hosts one session at a time: a second would take the binding and strand the first.
func TestAFolderHostsOneSessionAtATime(t *testing.T) {
	useFakeHosted(t)
	_, h := newHostedRuntime(t)
	dir := t.TempDir()
	id, err := h.start(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.start(dir, ""); err == nil {
		t.Fatal("a second hosted session was started in the same folder")
	}
	h.stop(id)
	if _, err := h.start(dir, ""); err != nil {
		t.Fatalf("after stopping the first: %v", err)
	}
}

// A hosted Claude starts with its folder's agent id (ADR-050), and a failed launch puts the folder's binding back.
func TestAHostedSessionStartsWithItsFoldersAgentID(t *testing.T) {
	starts := useFakeHosted(t)
	t.Setenv(AgentEnvVar, "inherited-wrong-id")
	rt, _ := newHostedRuntime(t)
	dir := t.TempDir()
	resp := rt.hostedControl(daemonctl.Request{Op: "hosted-start", Args: map[string]string{"project": dir}})
	if !resp.OK {
		t.Fatalf("host: %s", resp.Err)
	}
	list, _ := LoadBindings()
	b, ok := BindingFor(list, dir, "claude")
	if !ok || b.AgentID == "" {
		t.Fatal("the folder was not bound")
	}
	var got []string
	for _, kv := range starts()[0].Env {
		if strings.HasPrefix(kv, AgentEnvVar+"=") {
			got = append(got, kv)
		}
	}
	if len(got) != 1 || got[0] != AgentEnvVar+"="+b.AgentID {
		t.Fatalf("agent id in the hosted env: %d entries, want exactly the folder's", len(got))
	}

	// A launch that fails leaves an unbound folder unbound.
	other := t.TempDir()
	hostedStart = func(context.Context, hosted.Config) (*hosted.Session, error) { return nil, errors.New("no claude") }
	if resp := rt.hostedControl(daemonctl.Request{Op: "hosted-start", Args: map[string]string{"project": other}}); resp.OK {
		t.Fatal("host succeeded without Claude")
	}
	list, _ = LoadBindings()
	if _, ok := BindingFor(list, other, "claude"); ok {
		t.Fatal("a failed host left the folder bound")
	}
}

// While a hosted turn runs the service reports busy, so an update does not restart it mid-turn.
func TestAHostedTurnMakesTheServiceBusy(t *testing.T) {
	useFakeHosted(t)
	_, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if h.busy() {
		t.Fatal("busy while idle")
	}
	_, ch, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "SLOW mine", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !h.busy() {
		t.Fatal("not busy with a turn under way")
	}
	<-ch
	waitUntil(t, "idle", func() bool { return !h.busy() })
}

// Nothing delivered is given to a hosted Claude until its hooks have checked in, and each new process must check
// in again (its predecessor's check-in proves nothing about it).
func TestDeliveriesWaitForTheHostedHooksToCheckIn(t *testing.T) {
	starts := useFakeHosted(t)
	hostedProofRequired = true
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	req := clicore.AgentRequest{ID: "req-p", Tool: "claude", TargetSessionID: id}
	if rt.deliverHosted(context.Background(), &fakeAgentClient{}, Deps{Logf: t.Logf}, req, "x", "early", "", 0) {
		t.Fatal("delivered before the hooks checked in")
	}
	if resp := rt.hostedControl(daemonctl.Request{Op: "hosted-hook-ready", Args: map[string]string{"session": id}}); !resp.OK {
		t.Fatal(resp.Err)
	}
	if !h.deliverable(id) {
		t.Fatal("not deliverable after the check-in")
	}
	if _, _, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "EXIT", nil); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the restart", func() bool { _, _, ok := h.entry(id); return ok && len(starts()) == 2 })
	if h.deliverable(id) {
		t.Fatal("the restarted process counts as checked in")
	}
}

// Until the saved sessions are restored the owner's hosted ops are refused at once (a control op must answer within
// its short deadline); the hooks' questions are answered.
func TestHostedOpsWaitForTheRestore(t *testing.T) {
	useFakeHosted(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &Runtime{life: ctx}
	h := rt.hostedSessions()
	began := time.Now()
	if resp := rt.hostedControl(daemonctl.Request{Op: "hosted-start", Args: map[string]string{"project": t.TempDir()}}); resp.OK || !strings.Contains(resp.Err, "starting") {
		t.Fatalf("host before the restore: ok=%v %q", resp.OK, resp.Err)
	}
	if time.Since(began) > 200*time.Millisecond {
		t.Fatal("the host waited for the restore (a control op has 400 ms)")
	}
	start := time.Now()
	if resp := rt.hostedControl(daemonctl.Request{Op: "hosted-guard", Args: map[string]string{"session": "x"}}); resp.OK {
		t.Fatal("guard question answered OK for an unknown session")
	}
	if time.Since(start) > 50*time.Millisecond {
		t.Fatal("the guard question waited for the restore")
	}
	h.opsReady()
	if resp := rt.hostedControl(daemonctl.Request{Op: "hosted-list"}); !resp.OK {
		t.Fatalf("list after the restore: %q", resp.Err)
	}
}

// An unreadable saved list is set aside, not overwritten by the next save.
func TestAnUnreadableSavedListIsKept(t *testing.T) {
	useFakeHosted(t)
	p, err := hostedPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`[{"session_id": "a", "proj`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, h := newHostedRuntime(t)
	if n := h.restore(); n != 0 {
		t.Fatalf("restored %d", n)
	}
	if _, err := h.start(t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	kept, _ := filepath.Glob(p + ".unreadable-*")
	if len(kept) != 1 {
		t.Fatalf("set-aside copies: %v", kept)
	}
	if raw, _ := os.ReadFile(kept[0]); !strings.Contains(string(raw), `"session_id": "a"`) {
		t.Fatal("the set-aside copy lost its contents")
	}
}

// A Claude that exits at once without finishing a turn is started the other way next time: a --resume of a session
// Claude never saved is followed by --session-id, and the other way round.
func TestAQuickExitTriesTheOtherWayOfStarting(t *testing.T) {
	starts := useFakeHosted(t)
	t.Setenv("S2U_FAKE_FAIL_RESUME", "1")
	_, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "EXIT", nil); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "two restarts", func() bool { return len(starts()) >= 3 })
	all := starts()
	if all[1].SessionID != id || all[2].SessionID != "" || !contains(all[2].Args, "--session-id") {
		t.Fatalf("starts: resume %q then resume %q (--session-id %v); want --resume, then --session-id after it failed",
			all[1].SessionID, all[2].SessionID, contains(all[2].Args, "--session-id"))
	}
	waitUntil(t, "it runs", func() bool { _, _, ok := h.entry(id); return ok })
	if !h.hosts(id) {
		t.Fatal("given up")
	}
}

// The owner's commands go through the real control socket, where cli-core gives each op 400 ms: start, prompt,
// interrupt, list and stop must all answer within it (stop and interrupt finish in the background).
func TestHostedCommandsAnswerOverTheControlSocket(t *testing.T) {
	useFakeHosted(t)
	rtDir := t.TempDir() // Windows: the endpoint is not a socket file, so any directory does
	if runtime.GOOS != "windows" {
		// A Unix socket path has a short length limit: keep it under /tmp.
		d, err := os.MkdirTemp("/tmp", "s2u-ctl-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		rtDir = d
	}
	t.Setenv("XDG_RUNTIME_DIR", rtDir)
	rt, h := newHostedRuntime(t)
	closer, err := daemonctl.Listen(rt.control())
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	call := func(op string, args map[string]string) daemonctl.Response {
		t.Helper()
		resp, ok := daemonctl.Call(daemonctl.Request{Op: op, Args: args})
		if !ok {
			t.Fatalf("%s: no answer within the control deadline", op)
		}
		return resp
	}
	resp := call("hosted-start", map[string]string{"project": t.TempDir()})
	if !resp.OK {
		t.Fatalf("start: %s", resp.Err)
	}
	var started struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(resp.Data, &started)
	id := started.SessionID
	if resp := call("hosted-prompt", map[string]string{"session": id, "text": "SLOW mine"}); !resp.OK {
		t.Fatalf("prompt: %s", resp.Err)
	}
	waitUntil(t, "the turn", func() bool { _, s, ok := h.entry(id); _, busy := s.Current(); return ok && busy })
	if resp := call("hosted-interrupt", map[string]string{"session": id}); !resp.OK {
		t.Fatalf("interrupt: %s", resp.Err)
	}
	if resp := call("hosted-list", nil); !resp.OK {
		t.Fatalf("list: %s", resp.Err)
	}
	if resp := call("hosted-stop", map[string]string{"session": id}); !resp.OK {
		t.Fatalf("stop: %s", resp.Err)
	}
}

// When the service stops during a delivered turn, its sender is told it did not finish (the next service refuses
// its hand-back as a replay, so nothing else would tell them).
func TestTheSenderIsToldWhenTheServiceStopsMidTurn(t *testing.T) {
	useFakeHosted(t)
	rt, h := newHostedRuntime(t)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeAgentClient{}
	ctx, cancel := context.WithCancel(context.Background())
	req := clicore.AgentRequest{ID: "req-s", Tool: "claude", TargetSessionID: id}
	if !rt.deliverHosted(ctx, client, Deps{Logf: t.Logf}, req, "x", "SLOW working", "", 0) {
		t.Fatal("not delivered")
	}
	waitUntil(t, "the turn", func() bool { g, r, _ := h.guard(id); return g && r == "req-s" })
	cancel()
	waitUntil(t, "the report", func() bool { return client.last()[0] == "failed" })
	if !strings.Contains(client.last()[1], "stopped") {
		t.Fatalf("report %q", client.last()[1])
	}
}

// A running hosted session is advertised as taking prompts at once, unless its owner paused deliveries.
func TestAHostedSessionIsAdvertisedAsLive(t *testing.T) {
	s := DiscoveredSession{SessionID: "h", Tool: "claude", Live: false}
	if got := advertisedDelivery(Binding{}, s, false, hostedActive); got != clicore.DeliveryLive {
		t.Fatalf("hosted: %q", got)
	}
	if got := advertisedDelivery(Binding{Paused: true}, s, false, hostedActive); got != clicore.DeliveryPaused {
		t.Fatalf("paused hosted: %q", got)
	}
	if got := advertisedDelivery(Binding{}, s, false, hostedNone); got != clicore.DeliveryBackground {
		t.Fatalf("not hosted: %q", got)
	}
}

// Once the service is stopping, a queued delivered request is not started (it stays parked for the next service).
func TestARequestRefusedAtShutdownStaysParked(t *testing.T) {
	useFakeHosted(t)
	life, stop := context.WithCancel(context.Background())
	rt := &Runtime{life: life}
	h := rt.hostedSessions()
	h.configure(t.Logf, true, false)
	h.opsReady()
	defer h.closeAll(2 * time.Second)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "SLOW mine", nil); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the owner's turn", func() bool { _, s, ok := h.entry(id); _, busy := s.Current(); return ok && busy })
	req := clicore.AgentRequest{ID: "req-c", Tool: "claude", TargetSessionID: id}
	// Its wait has not seen the stop yet (its own context is still live) when the refused turn's result arrives:
	// the order a shutdown can produce when both happen at once.
	if !rt.deliverHosted(context.Background(), &fakeAgentClient{}, Deps{Logf: t.Logf}, req, "x", "at close", "", 0) {
		t.Fatal("not delivered")
	}
	stop()
	time.Sleep(1500 * time.Millisecond) // the owner's turn ends; the request's turn is refused
	rt.parkMu.Lock()
	started, parked := rt.started[req.ID], rt.parked[req.ID]
	rt.parkMu.Unlock()
	if started || !parked {
		t.Fatalf("started=%v parked=%v: an unstarted request must stay parked for the next service", started, parked)
	}
}

func TestNothingStartsOnceTheServiceIsStopping(t *testing.T) {
	useFakeHosted(t)
	prompts := filepath.Join(t.TempDir(), "prompts")
	t.Setenv("S2U_FAKE_PROMPTS_FILE", prompts)
	ctx, cancel := context.WithCancel(context.Background())
	rt := &Runtime{life: ctx}
	h := rt.hostedSessions()
	h.configure(t.Logf, true, false)
	h.opsReady()
	defer h.closeAll(2 * time.Second)
	id, err := h.start(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, "SLOW mine", nil); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the owner's turn", func() bool { _, s, ok := h.entry(id); _, busy := s.Current(); return ok && busy })
	req := clicore.AgentRequest{ID: "req-x", Tool: "claude", TargetSessionID: id}
	if !rt.deliverHosted(ctx, &fakeAgentClient{}, Deps{Logf: t.Logf}, req, "x", "after the stop", "", 0) {
		t.Fatal("not delivered")
	}
	cancel() // the service stops; the owner's turn ends before closeAll
	time.Sleep(1500 * time.Millisecond)
	rt.parkMu.Lock()
	started, parked := rt.started[req.ID], rt.parked[req.ID]
	rt.parkMu.Unlock()
	if started {
		t.Fatal("a queued request started while the service was stopping")
	}
	if !parked {
		t.Fatal("the request is no longer parked, so the next service would refuse its hand-back")
	}
	if raw, _ := os.ReadFile(prompts); strings.Contains(string(raw), "after the stop") {
		t.Fatal("it reached Claude")
	}
}
