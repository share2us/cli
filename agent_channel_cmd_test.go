// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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

// Without the daemon, an interrupted typed task's marker keeps the window read-only (fail closed): no hook ends a
// typed task (guard lease, slice 2), so an owner turn after an Esc cannot run tools while the task may still be open.
// The orphan clearing lifts it once the marker is old enough.
func TestInterruptedTypedTurnStaysGuardedWithoutDaemon(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	for _, event := range []string{"interrupt", "stop", "pre-tool-use"} {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		in := hookInput{SessionID: "session-1", PromptID: "prompt-owner", ToolUseID: "tool-owner", CWD: t.TempDir(), ToolName: "Bash",
			ToolInput: map[string]any{"command": "echo owner"}}
		if err := json.NewEncoder(writer).Encode(in); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		os.Stdin = reader
		var out bytes.Buffer
		code := (app{stdout: &out}).agentHook([]string{event})
		reader.Close()
		if event == "pre-tool-use" && (code != 0 || !strings.Contains(out.String(), `"permissionDecision":"deny"`)) {
			t.Fatalf("owner tool ran beside an open typed task: exit=%d output=%q", code, out.String())
		}
	}
	if got := daemon.TypedGuardRequest("session-1"); got != "request-1" {
		t.Fatalf("a hook ended the typed task: %q", got)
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
	if got := daemon.TypedGuardPromptID("session-1", "request-1"); got != "prompt-remote" {
		t.Fatalf("compaction released guard: %q", got)
	}
}

// The window's hooks hand their events to the daemon's typed leases: the request text on UserPromptSubmit and the
// Stop's last message (scanned by the daemon, never here). Without the daemon a Stop keeps every marker.
func TestHooksFeedTheLeasesAndStopNeverClearsAMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	var sent []daemonctl.Request
	call := func(req daemonctl.Request) (daemonctl.Response, bool) {
		sent = append(sent, req)
		return daemonctl.Response{OK: true}, true
	}
	in := hookInput{SessionID: "session-1", PromptID: "prompt-remote", Prompt: "[Share2Us] from device test, request request-1:\n\nwork",
		LastAssistantMessage: "the reply"}
	if !leaseHook("user-prompt-submit", in, call) || !leaseHook("stop", in, call) || !leaseHook("interrupt", in, call) {
		t.Fatal("lease hook not acknowledged")
	}
	if len(sent) != 3 || sent[0].Op != "lease-hook" || sent[0].Args["prompt"] != in.Prompt || sent[0].Args["prompt_id"] != "prompt-remote" ||
		sent[1].Args["event"] != "stop" || sent[1].Args["last_message"] != "the reply" || sent[2].Args["last_message"] != "" {
		t.Fatalf("sent %+v", sent)
	}
	if !completeHookTurn("session-1", func(req daemonctl.Request) (daemonctl.Response, bool) {
		if req.Op != "channel-turn-ended" || req.Args["request_id"] != "" {
			t.Fatalf("wrong completion request: %+v", req)
		}
		return daemonctl.Response{OK: true}, true
	}) {
		t.Fatal("channel turn end not acknowledged")
	}
	if daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatal("a hook cleared the typed task's marker: only the daemon's lease ends it")
	}
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(writer).Encode(hookInput{SessionID: "session-1", PromptID: "prompt-remote"}); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	os.Stdin = reader
	if code := (app{stdout: &bytes.Buffer{}}).agentHook([]string{"stop"}); code != 0 {
		t.Fatalf("stop exit = %d", code)
	}
	reader.Close()
	if daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatal("a Stop without the daemon dropped the marker")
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

// A marker that does not parse is an "unreadable:" placeholder: it still denies tool use, and no hook (not even the
// orphan clearing a PreToolUse does without the daemon's leases) ever removes it.
func TestPlaceholderMarkerIsNeverAbandoned(t *testing.T) {
	setConfigHome(t, t.TempDir())
	config, err := os.UserConfigDir() // the root the daemon package uses on every OS (setConfigHome points it here)
	if err != nil {
		t.Fatal(err)
	}
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	dir := filepath.Join(config, "share2us", "agents", "terminal-guards")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "active-"+sum("session-1")+"-"+sum("request-1")+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","uuid":"owner","parentUuid":"root","message":{"role":"user","content":"my own turn"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	for _, event := range []string{"pre-tool-use", "stop"} {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		in := hookInput{SessionID: "session-1", PromptID: "prompt-owner", ToolUseID: "tool-owner", TranscriptPath: transcript,
			CWD: t.TempDir(), ToolName: "Bash", ToolInput: map[string]any{"command": "echo owner"}}
		if err := json.NewEncoder(writer).Encode(in); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		os.Stdin = reader
		var out bytes.Buffer
		(app{stdout: &out}).agentHook([]string{event})
		reader.Close()
		if event == "pre-tool-use" && !strings.Contains(out.String(), `"permissionDecision":"deny"`) {
			t.Fatalf("a placeholder marker did not deny tool use: %q", out.String())
		}
	}
	if len(daemon.TypedGuardRequests("session-1")) != 1 {
		t.Fatal("the placeholder marker was removed")
	}
}

// A Stop whose last_assistant_message is empty in a window with a typed task sends the transcript's last reply of the
// turn (the daemon scans it like any text for a sender).
func TestStopFallsBackToTheTranscriptsLastReply(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","message":{"role":"user","content":"[Share2Us] from device d, request request-1:\n\nip?"}}`+"\n"+
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"LAN 192.0.2.10/24"}]}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent []daemonctl.Request
	old := stopLeaseCall
	stopLeaseCall = func(req daemonctl.Request) (daemonctl.Response, bool) {
		sent = append(sent, req)
		return daemonctl.Response{OK: true}, true
	}
	t.Cleanup(func() { stopLeaseCall = old })
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(writer).Encode(hookInput{SessionID: "session-1", PromptID: "p1", TranscriptPath: transcript}); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	os.Stdin = reader
	(app{stdout: &bytes.Buffer{}}).agentHook([]string{"stop"})
	reader.Close()
	if len(sent) != 1 || sent[0].Args["event"] != "stop" || sent[0].Args["last_message"] != "LAN 192.0.2.10/24" {
		t.Fatalf("sent %+v", sent)
	}
}

// SessionEnd removes the exiting process's markers only when the daemon answered that it holds no typed task there;
// a failed or timed-out call, or an error answer, keeps them (fail closed).
func TestSessionEndKeepsMarkersUnlessTheDaemonAnswers(t *testing.T) {
	for name, c := range map[string]struct {
		resp   daemonctl.Response
		ok     bool
		marker bool
	}{
		"no daemon or timeout": {daemonctl.Response{}, false, true},
		"error answer":         {daemonctl.Response{Err: "busy"}, true, true},
		"daemon holds leases":  {daemonctl.Response{OK: true}, true, true},
		"daemon holds none":    {daemonctl.Response{OK: false}, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
				t.Fatal(err)
			}
			endTerminalSessionWith("session-1", 123, func(daemonctl.Request) (daemonctl.Response, bool) { return c.resp, c.ok })
			if got := daemon.TypedGuardRequest("session-1") != ""; got != c.marker {
				t.Fatalf("marker kept = %v, want %v", got, c.marker)
			}
		})
	}
}
