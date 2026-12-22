// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/daemon"
)

func TestActiveTypedHopFailsClosedWithoutDaemon(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	if !daemon.BindTypedPromptID("session-1", "[Share2Us] from device test, request request-1:\n\nwork", "prompt-remote") {
		t.Fatal("remote prompt id was not bound")
	}
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	os.Stdin = reader
	if _, err := writer.WriteString(`{"session_id":"session-1","cwd":"/tmp","tool_name":"Bash","tool_input":{"command":"echo unsafe"}}`); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	var out bytes.Buffer
	if code := (app{stdout: &out}).agentHook([]string{"pre-tool-use"}); code != 0 {
		t.Fatalf("hook exit = %d", code)
	}
	if !strings.Contains(out.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("daemon-unreachable active hop was allowed: %q", out.String())
	}
}

func TestHeadlessHookDeniesSeparateGitdirEdit(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, "meta"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".git"), []byte("gitdir: ./meta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("S2U_HEADLESS_GUARD_PROJECT", project)
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := json.NewEncoder(writer).Encode(hookInput{SessionID: "headless-session", CWD: project, ToolName: "Edit",
		ToolInput: map[string]any{"file_path": filepath.Join(project, "meta", "config")}}); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	os.Stdin = reader
	var out bytes.Buffer
	if code := (app{stdout: &out}).agentHook([]string{"headless-pre-tool-use"}); code != 0 || !strings.Contains(out.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("headless metadata edit was allowed: exit=%d output=%q", code, out.String())
	}
}

func TestInterruptedTypedTurnDoesNotLockLaterOwnerToolsWithoutDaemon(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	if !daemon.BindTypedPromptID("session-1", "[Share2Us] from device test, request request-1:\n\nwork", "prompt-remote") {
		t.Fatal("remote prompt id was not bound")
	}
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","uuid":"remote","parentUuid":"root","message":{"role":"user","content":"[Share2Us] from device test, request request-1:\n\nwork"}}`+"\n"+
		`{"type":"user","uuid":"owner","parentUuid":"root","message":{"role":"user","content":"my own next turn"}}`+"\n"+
		`{"type":"assistant","uuid":"owner-tool","parentUuid":"owner","message":{"role":"assistant","content":[{"type":"tool_use","id":"tool-owner"}]}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	for _, event := range []string{"pre-tool-use", "stop", "pre-tool-use"} {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		in := hookInput{SessionID: "session-1", PromptID: "prompt-owner", ToolUseID: "tool-owner", TranscriptPath: transcript, CWD: t.TempDir(), ToolName: "Bash",
			ToolInput: map[string]any{"command": "echo owner"}}
		if err := json.NewEncoder(writer).Encode(in); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		os.Stdin = reader
		var out bytes.Buffer
		if code := (app{stdout: &out}).agentHook([]string{event}); code != 0 || strings.Contains(out.String(), `"permissionDecision":"deny"`) {
			t.Fatalf("later owner %s was locked: exit=%d output=%q", event, code, out.String())
		}
		reader.Close()
	}
	if got := daemon.TypedGuardRequest("session-1"); got != "request-1" {
		t.Fatalf("unreachable daemon lost cancellation identity: %q", got)
	}
}

func TestCompactionAndQueuedMessageCannotReleaseGuardMidTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	if !daemon.BindTypedPromptID("session-1", "[Share2Us] from device test, request request-1:\n\nwork", "prompt-remote") {
		t.Fatal("remote prompt id was not bound")
	}
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	content := `{"type":"user","uuid":"remote","parentUuid":"root","message":{"role":"user","content":"[Share2Us] from device test, request request-1:\n\nwork"}}` + "\n" +
		`{"type":"user","uuid":"meta","parentUuid":"remote","isMeta":true,"message":{"role":"user","content":"internal context"}}` + "\n" +
		`{"type":"user","uuid":"compact","parentUuid":"meta","isCompactSummary":true,"message":{"role":"user","content":"compaction summary"}}` + "\n" +
		`{"type":"assistant","uuid":"remote-tool","parentUuid":"compact","message":{"role":"assistant","content":[{"type":"tool_use","id":"tool-remote"}]}}` + "\n" +
		`{"type":"user","uuid":"queued","parentUuid":"remote-tool","message":{"role":"user","content":"queued owner message"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	in := hookInput{SessionID: "session-1", PromptID: "prompt-owner", ToolUseID: "tool-remote", TranscriptPath: transcript,
		CWD: t.TempDir(), ToolName: "Bash", ToolInput: map[string]any{"command": "echo unsafe"}}
	if err := json.NewEncoder(writer).Encode(in); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	os.Stdin = reader
	var out bytes.Buffer
	if code := (app{stdout: &out}).agentHook([]string{"pre-tool-use"}); code != 0 || !strings.Contains(out.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("remote tool escaped after transcript entries: exit=%d output=%q", code, out.String())
	}
	if got := daemon.TypedGuardPromptID("session-1"); got != "prompt-remote" {
		t.Fatalf("compaction released guard: %q", got)
	}
}

func TestSubmitBindsPromptAndStopWaitsForDaemonAck(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	runHook := func(event string, in hookInput) {
		t.Helper()
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := json.NewEncoder(writer).Encode(in); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		os.Stdin = reader
		if code := (app{stdout: &bytes.Buffer{}}).agentHook([]string{event}); code != 0 {
			t.Fatalf("%s exit = %d", event, code)
		}
		reader.Close()
	}
	runHook("user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-remote",
		Prompt: "[Share2Us] from device test, request request-1:\n\nwork"})
	if !daemon.TypedGuardSubmitted("session-1") || daemon.TypedGuardPromptID("session-1") != "" {
		t.Fatal("a submit must be recorded without binding a turn (its id may be the owner's)")
	}
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","promptId":"prompt-remote","message":{"role":"user","content":"[Share2Us] from device test, request request-1:\n\nwork"}}`+"\n"+
		`{"type":"user","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runHook("stop", hookInput{SessionID: "session-1", PromptID: "prompt-remote", TranscriptPath: transcript})
	if daemon.TypedGuardPromptID("session-1") != "prompt-remote" {
		t.Fatal("the transcript did not prove the hop's turn")
	}
	if got := daemon.TypedGuardRequest("session-1"); got != "request-1" {
		t.Fatalf("unacknowledged Stop dropped marker: %q", got)
	}
	if !completeHookTurn("session-1", "request-1", "", func(req daemonctl.Request) (daemonctl.Response, bool) {
		if req.Op != "channel-turn-ended" || req.Args["request_id"] != "request-1" {
			t.Fatalf("wrong completion request: %+v", req)
		}
		return daemonctl.Response{OK: true}, true
	}) || daemon.TypedGuardRequest("session-1") != "" {
		t.Fatal("acknowledged Stop did not clear the marker")
	}
}

func TestGuardReadyRetriesUntilAcknowledged(t *testing.T) {
	tries, waits := 0, 0
	call := func(req daemonctl.Request) (daemonctl.Response, bool) {
		if req.Op != "channel-guard-ready" || req.Args["session"] != "s1" {
			t.Fatalf("wrong guard registration: %+v", req)
		}
		tries++
		return daemonctl.Response{OK: tries == 3}, true
	}
	if !markChannelGuardReady("s1", call, func(time.Duration) { waits++ }) || tries != 3 || waits != 2 {
		t.Fatalf("registration did not retry to an acknowledgement: tries=%d waits=%d", tries, waits)
	}
	tries = 0
	if markChannelGuardReady("s1", call, nil) || tries != 1 {
		t.Fatalf("later hook did not make exactly one attempt: tries=%d", tries)
	}
}

func TestOwnerPromptRegistersGuardOnlyWhenMissing(t *testing.T) {
	registered, registrationCalls := true, 0
	call := func(req daemonctl.Request) (daemonctl.Response, bool) {
		switch req.Op {
		case "channel-guard-registered":
			return daemonctl.Response{OK: registered}, true
		case "channel-guard-ready":
			registrationCalls++
			registered = true
			return daemonctl.Response{OK: true}, true
		default:
			t.Fatalf("unexpected channel op: %s", req.Op)
			return daemonctl.Response{}, false
		}
	}
	if !ensureChannelGuardReady("s1", call) || registrationCalls != 0 {
		t.Fatal("owner prompt re-registered an already proven hook")
	}
	registered = false // daemon restarted after SessionStart
	if !ensureChannelGuardReady("s1", call) || registrationCalls != 1 {
		t.Fatal("owner prompt did not recover missing daemon registration")
	}
}

// runClaudeHook feeds one hook event to the hook command and returns what it printed.
func runClaudeHook(t *testing.T, event string, in hookInput) string {
	t.Helper()
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := json.NewEncoder(writer).Encode(in); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	os.Stdin = reader
	var out bytes.Buffer
	if code := (app{stdout: &out}).agentHook([]string{event}); code != 0 {
		t.Fatalf("%s exit = %d", event, code)
	}
	return out.String()
}

func denied(out string) bool { return strings.Contains(out, `"permissionDecision":"deny"`) }

const testHop = `[Share2Us] from device test, request request-1:\n\nwork` // as it appears inside a JSON line

// Claude Code 2.1.354 (checked live 2026-12-22): a prompt typed while a turn runs fires UserPromptSubmit at once
// with the RUNNING turn's prompt_id. A queued hop bound to it was ended by the owner turn's Stop, and then ran as
// its own turn with no guard.
func TestQueuedHopIsNotEndedByTheOwnersTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginQueuedTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.jsonl")
	write := func(lines ...string) {
		t.Helper()
		if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	owner := `{"type":"user","promptId":"prompt-owner","message":{"role":"user","content":"owner work"}}`
	enqueue := `{"type":"queue-operation","operation":"enqueue","content":"` + testHop + `"}`
	write(owner, enqueue)
	runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-owner",
		Prompt: "[Share2Us] from device test, request request-1:\n\nwork", TranscriptPath: transcript})
	if got := daemon.TypedGuardPromptID("session-1"); got != "" {
		t.Fatalf("queued hop bound to the owner's turn %q", got)
	}
	// Every turn is guarded while the hop is outstanding, the owner's own included (no daemon here: denied).
	tool := hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript, CWD: dir,
		ToolName: "Bash", ToolInput: map[string]any{"command": "echo unsafe"}}
	if out := runClaudeHook(t, "pre-tool-use", tool); !denied(out) {
		t.Fatalf("a turn ran unguarded while the hop was outstanding: %q", out)
	}
	if req, abandoned, _ := typedStopRequest(hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript}); req != "" || abandoned != "" {
		t.Fatalf("the owner turn's Stop ended the queued hop: (%q, %q)", req, abandoned)
	}
	if typedTurnInterrupted(hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript},
		func(daemonctl.Request) (daemonctl.Response, bool) { return daemonctl.Response{OK: true}, true }) != "" ||
		daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatal("stopping the owner's turn ended the queued hop")
	}
	tool.PromptID = "prompt-hop"
	if out := runClaudeHook(t, "pre-tool-use", tool); !denied(out) {
		t.Fatalf("the hop's own turn ran unguarded before its entry was written: %q", out)
	}
	write(owner, enqueue, `{"type":"queue-operation","operation":"dequeue"}`,
		`{"type":"user","promptId":"prompt-hop","message":{"role":"user","content":"`+testHop+`"}}`)
	if out := runClaudeHook(t, "pre-tool-use", tool); !denied(out) || daemon.TypedGuardPromptID("session-1") != "prompt-hop" {
		t.Fatalf("the hop's own turn: %q, bound %q", out, daemon.TypedGuardPromptID("session-1"))
	}
	if req, _, abs := typedStopRequest(hookInput{SessionID: "session-1", PromptID: "prompt-hop", TranscriptPath: transcript}); req != "request-1" || abs {
		t.Fatalf("the hop's Stop ended %q (absorbed %v)", req, abs)
	}
}

// The owner submitted just before the hop's Enter, so the record isn't marked queued and the prompt hook names the
// owner's turn. Its end never ends the hop, even with the transcript unreadable.
func TestHopSubmittedBehindAnUnmarkedTurnIsKept(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-owner",
		Prompt: "[Share2Us] from device test, request request-1:\n\nwork"})
	in := hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: filepath.Join(t.TempDir(), "unreadable")}
	if req, abandoned, _ := typedStopRequest(in); req != "" || abandoned != "" {
		t.Fatalf("the owner turn's Stop ended the hop: (%q, %q)", req, abandoned)
	}
	if typedTurnInterrupted(in, func(daemonctl.Request) (daemonctl.Response, bool) { return daemonctl.Response{OK: true}, true }) != "" {
		t.Fatal("stopping the owner's turn ended the hop")
	}
	// Readable too: the hop sits in Claude's queue behind the owner's turn, whose prompt is the last human one.
	in.TranscriptPath = filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(in.TranscriptPath, []byte(strings.Join([]string{
		`{"type":"user","promptId":"prompt-owner","message":{"role":"user","content":"owner work"}}`,
		`{"type":"queue-operation","operation":"enqueue","content":"` + testHop + `"}`,
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if req, abandoned, _ := typedStopRequest(in); req != "" || abandoned != "" {
		t.Fatalf("the owner turn's Stop gave up a submitted hop: (%q, %q)", req, abandoned)
	}
}

// A hop pasted behind a running turn and not yet entered: that turn ending must not abandon it (its Enter may
// still come).
func TestQueuedHopNotYetEnteredIsKept(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginQueuedTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","promptId":"prompt-owner","message":{"role":"user","content":"owner work"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if req, abandoned, _ := typedStopRequest(hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript}); req != "" || abandoned != "" {
		t.Fatalf("(%q, %q)", req, abandoned)
	}
}

// A hop absorbed into the running turn ends with that turn; its reply is the owner's and is never sent on.
func TestHopAbsorbedMidTurnEndsWithThatTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginQueuedTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-owner",
		Prompt: "[Share2Us] from device test, request request-1:\n\nwork"})
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(transcript, []byte(strings.Join([]string{
		`{"type":"user","promptId":"prompt-owner","message":{"role":"user","content":"owner work"}}`,
		`{"type":"queue-operation","operation":"enqueue","content":"` + testHop + `"}`,
		`{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","content":"` + testHop + `"}`,
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	req, _, absorbed := typedStopRequest(hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript})
	if req != "request-1" || !absorbed {
		t.Fatalf("the turn that ran the hop ended (%q, absorbed=%v)", req, absorbed)
	}
	var asked daemonctl.Request
	if got := typedTurnInterrupted(hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript},
		func(r daemonctl.Request) (daemonctl.Response, bool) {
			asked = r
			return daemonctl.Response{OK: true}, true
		}); got != "request-1" ||
		asked.Op != "channel-turn-interrupted" || daemon.TypedGuardRequest("session-1") != "" {
		t.Fatalf("interrupting the hop's turn: ended %q, asked %+v", got, asked)
	}
}

// A cancelled hop's turn is refused every tool, whatever the daemon answers (it has let go of the hop, and the
// marker may be old enough to look orphaned).
func TestCancelledHopIsRefusedItsTools(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginQueuedTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	if err := daemon.MarkTypedHopCancelled("session-1", "request-1"); err != nil {
		t.Fatal(err)
	}
	out := runClaudeHook(t, "pre-tool-use", hookInput{SessionID: "session-1", PromptID: "prompt-hop", CWD: t.TempDir(),
		ToolName: "Bash", ToolInput: map[string]any{"command": "echo x"}})
	if !denied(out) || !strings.Contains(out, "cancelled") {
		t.Fatalf("the cancelled hop's turn was not refused: %q", out)
	}
}

func TestInterruptKeepsTheGuardWithoutTheDaemon(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	_ = os.WriteFile(transcript, []byte(`{"type":"user","promptId":"prompt-hop","message":{"role":"user","content":"`+testHop+`"}}`+"\n"), 0o600)
	typedTurnInterrupted(hookInput{SessionID: "session-1", PromptID: "prompt-hop", TranscriptPath: transcript},
		func(daemonctl.Request) (daemonctl.Response, bool) { return daemonctl.Response{}, false })
	if daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatal("the marker went without the daemon's acknowledgement")
	}
}

func TestAbsorbedHopNeverSendsTheOwnersReply(t *testing.T) {
	in := hookInput{SessionID: "s", LastAssistantMessage: "a summary of the owner's private document"}
	if got := typedStopReply(in, "request-1", true); got != absorbedHopReply {
		t.Fatalf("absorbed reply %q", got)
	}
	if got := typedStopReply(in, "request-1", false); got != in.LastAssistantMessage {
		t.Fatalf("own-turn reply %q", got)
	}
}

// A hop typed but never submitted (its text was cleared): the owner turn's Stop proves it won't run, as before.
func TestUnsubmittedHopIsAbandonedByTheOwnersTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","promptId":"prompt-owner","message":{"role":"user","content":"owner work"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if req, abandoned, _ := typedStopRequest(hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript}); req != "" || abandoned != "request-1" {
		t.Fatalf("an unsubmitted hop: (%q, %q)", req, abandoned)
	}
}

// ageGuardFiles backdates every file under dir (the test's config home) by an hour, so a marker looks orphaned.
func ageGuardFiles(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			_ = os.Chtimes(p, old, old)
		}
		return nil
	})
}

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	ownerEntry = `{"type":"user","promptId":"prompt-owner","message":{"role":"user","content":"owner work"}}`
	hopEnqueue = `{"type":"queue-operation","operation":"enqueue","content":"` + testHop + `"}`
	hopRemoved = `{"type":"queue-operation","operation":"popAll","timestamp":"2099-01-01T00:00:00Z","content":"` + testHop + `"}`
	hopEntry   = `{"type":"user","promptId":"prompt-hop","message":{"role":"user","content":"` + testHop + `"}}`
	hopText    = "[Share2Us] from device test, request request-1:\n\nwork"
)

// A delivered task's text with no live guard for it (an Esc put it back into the input after its hop ended) is
// refused at its prompt hook: run now, nothing would restrict it.
func TestStaleHopTextIsRefusedAtSubmit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	out := runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "p", Prompt: hopText})
	if !strings.Contains(out, `"decision":"block"`) {
		t.Fatalf("a stale task's text was let through: %q", out)
	}
	if out := runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "p", Prompt: "my own work"}); strings.Contains(out, "block") {
		t.Fatalf("an owner prompt was refused: %q", out)
	}
	_ = daemon.BeginTypedGuard("session-1", "request-1", 123)
	if out := runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "p", Prompt: hopText}); strings.Contains(out, "block") || !daemon.TypedGuardSubmitted("session-1") {
		t.Fatalf("the active hop's own submit: %q", out)
	}
}

// After a cancel the owner's running turn (already in the transcript) runs as usual, and the marker is never
// cleared as an orphan while the hop is still queued: when it runs, its turn is refused.
func TestCancelledQueuedHopKeepsItsMarker(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	_ = daemon.BeginQueuedTypedGuard("session-1", "request-1", 123)
	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.jsonl")
	writeLines(t, transcript, ownerEntry, hopEnqueue)
	runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-owner", Prompt: hopText, TranscriptPath: transcript})
	_ = daemon.MarkTypedHopCancelled("session-1", "request-1")
	ageGuardFiles(t, home)
	tool := hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript, CWD: dir,
		ToolName: "Bash", ToolInput: map[string]any{"command": "echo hi"}}
	if out := runClaudeHook(t, "pre-tool-use", tool); denied(out) {
		t.Fatalf("the owner's own turn was refused after the cancel: %q", out)
	}
	if daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatal("the cancelled hop's marker went while it was still queued")
	}
	runClaudeHook(t, "stop", hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript})
	if daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatal("the owner turn's Stop dropped the queued cancelled hop")
	}
	writeLines(t, transcript, ownerEntry, hopEnqueue, `{"type":"queue-operation","operation":"dequeue"}`, hopEntry)
	tool.PromptID = "prompt-hop"
	if out := runClaudeHook(t, "pre-tool-use", tool); !denied(out) || !strings.Contains(out, "cancelled") {
		t.Fatalf("the cancelled hop ran its tools: %q", out)
	}
	// Its own Stop ends it here: the daemon let go of it and was never asked.
	runClaudeHook(t, "stop", hookInput{SessionID: "session-1", PromptID: "prompt-hop", TranscriptPath: transcript})
	if daemon.TypedGuardRequest("session-1") != "" {
		t.Fatal("the cancelled hop's own Stop left its marker")
	}
}

func TestCancelledHopThatLeftTheQueueEnds(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = daemon.BeginQueuedTypedGuard("session-1", "request-1", 123)
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeLines(t, transcript, ownerEntry, hopEnqueue)
	runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-owner", Prompt: hopText, TranscriptPath: transcript})
	_ = daemon.MarkTypedHopCancelled("session-1", "request-1")
	writeLines(t, transcript, ownerEntry, hopEnqueue, hopRemoved)
	runClaudeHook(t, "stop", hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript})
	if daemon.TypedGuardRequest("session-1") != "" {
		t.Fatal("a cancelled hop out of the queue kept its marker")
	}
}

// A hop taken out of Claude's queue unrun (an Esc put it back into the input) is given up by the next turn that
// ends without it; its text, if sent again later, is refused at submit.
func TestHopThatLeftTheQueueIsAbandoned(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = daemon.BeginQueuedTypedGuard("session-1", "request-1", 123)
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeLines(t, transcript, ownerEntry, hopEnqueue)
	runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-owner", Prompt: hopText, TranscriptPath: transcript})
	writeLines(t, transcript, ownerEntry, hopEnqueue, hopRemoved, `{"type":"user","promptId":"prompt-later","message":{"role":"user","content":"other"}}`)
	if req, abandoned, _ := typedStopRequest(hookInput{SessionID: "session-1", PromptID: "prompt-later", TranscriptPath: transcript}); req != "" || abandoned != "request-1" {
		t.Fatalf("(%q, %q)", req, abandoned)
	}
}

// The hop's own turn ends it even when its prompt hook's record was lost and it ran no tools.
func TestHopEndsOnItsOwnStopWithoutItsSubmit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = daemon.BeginTypedGuard("session-1", "request-1", 123)
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeLines(t, transcript, ownerEntry, hopEntry)
	if req, abandoned, _ := typedStopRequest(hookInput{SessionID: "session-1", PromptID: "prompt-hop", TranscriptPath: transcript}); req != "request-1" || abandoned != "" {
		t.Fatalf("(%q, %q)", req, abandoned)
	}
}

// An Esc on a cancelled hop's own turn ends its marker here: the daemon let go of it and is not asked.
func TestCancelledInterruptEndsLocally(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = daemon.BeginTypedGuard("session-1", "request-1", 123)
	_ = daemon.MarkTypedHopCancelled("session-1", "request-1")
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeLines(t, transcript, ownerEntry, hopEntry)
	asked := false
	typedTurnInterrupted(hookInput{SessionID: "session-1", PromptID: "prompt-hop", TranscriptPath: transcript},
		func(daemonctl.Request) (daemonctl.Response, bool) { asked = true; return daemonctl.Response{}, false })
	if asked || daemon.TypedGuardRequest("session-1") != "" {
		t.Fatalf("asked the daemon %v, marker %q", asked, daemon.TypedGuardRequest("session-1"))
	}
}

// While a cancelled hop is pending, a turn's Stop still finishes a channel delivery that ran in that turn.
func TestCancelledHopStopStillFinishesAChannelDelivery(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = daemon.BeginQueuedTypedGuard("session-1", "request-1", 123)
	_ = daemon.MarkTypedHopCancelled("session-1", "request-1")
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeLines(t, transcript, ownerEntry, hopEnqueue)
	var ops []string
	(app{stdout: &bytes.Buffer{}}).claudeStop(hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript},
		func(r daemonctl.Request) (daemonctl.Response, bool) {
			ops = append(ops, r.Op+":"+r.Args["request_id"])
			return daemonctl.Response{OK: true}, true
		})
	if len(ops) != 1 || ops[0] != "channel-turn-ended:" {
		t.Fatalf("daemon calls %v", ops)
	}
	if daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatal("the queued cancelled hop's marker went")
	}
}

// The owner's own turn is guarded while a hop waits behind it, but its refused commands never reach the hop's
// sender: only the hop's proven turn reports to it.
func TestOwnersRefusalsAreNotReportedToTheHop(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if !reportsDenial("session-1", "channel-req", "p") {
		t.Fatal("no typed hop: a channel hop hears of its refusals")
	}
	_ = daemon.BeginQueuedTypedGuard("session-1", "request-1", 123)
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeLines(t, transcript, ownerEntry, hopEnqueue)
	daemon.ClaudeHopProven("session-1", transcript)
	if reportsDenial("session-1", "request-1", "prompt-owner") || reportsDenial("session-1", "request-1", "") {
		t.Fatal("the owner's refused command would be sent to the hop's sender")
	}
	writeLines(t, transcript, ownerEntry, hopEnqueue, `{"type":"queue-operation","operation":"dequeue"}`, hopEntry)
	daemon.ClaudeHopProven("session-1", transcript)
	if !reportsDenial("session-1", "request-1", "prompt-hop") || reportsDenial("session-1", "request-1", "prompt-owner") {
		t.Fatal("only the hop's own proven turn reports to it")
	}
}

func TestCancelledHopTextIsRefusedAtSubmit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = daemon.BeginTypedGuard("session-1", "request-1", 123)
	_ = daemon.MarkTypedHopCancelled("session-1", "request-1")
	out := runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "p", Prompt: hopText})
	if !strings.Contains(out, `"decision":"block"`) || daemon.TypedGuardSubmitted("session-1") {
		t.Fatalf("a cancelled hop's text was sent: %q", out)
	}
}

// A submitted hop not yet run, in a live Claude, is never cleared as an orphan: dequeued, nothing would guard it.
func TestQueuedHopIsNeverClearedAsAnOrphan(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	_ = daemon.BeginQueuedTypedGuard("session-1", "request-1", os.Getpid())
	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.jsonl")
	writeLines(t, transcript, ownerEntry, hopEnqueue)
	runClaudeHook(t, "user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-owner", Prompt: hopText, TranscriptPath: transcript})
	ageGuardFiles(t, home)
	out := runClaudeHook(t, "pre-tool-use", hookInput{SessionID: "session-1", PromptID: "prompt-owner", TranscriptPath: transcript, CWD: dir,
		ToolName: "Bash", ToolInput: map[string]any{"command": "echo hi"}})
	if !denied(out) || daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatalf("a queued hop's marker was cleared as an orphan: %q", out)
	}
}
