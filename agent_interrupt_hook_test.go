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

	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/daemon"
)

// The Interrupt hook names the typed hop only when the interrupted turn is the one its prompt started.
func TestInterruptHookNamesOnlyTheHopsOwnTurn(t *testing.T) {
	for _, tc := range []struct {
		name, promptID, want string
	}{
		{"its own turn", "prompt-hop", "request-1"},
		{"another turn", "prompt-owner", ""},
		{"no prompt id", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
				t.Fatal(err)
			}
			if !daemon.BindTypedPromptID("session-1", "[Share2Us] from device test, request request-1:\n\nwork", "prompt-hop") {
				t.Fatal("bind")
			}
			var named string
			typedTurnInterrupted(hookInput{SessionID: "session-1", PromptID: tc.promptID, Source: "user", Reason: "stop"},
				func(req daemonctl.Request) (daemonctl.Response, bool) {
					if req.Op != "channel-turn-interrupted" {
						t.Fatalf("wrong call %+v", req)
					}
					named = req.Args["request_id"]
					return daemonctl.Response{OK: true, Data: []byte("null")}, true
				})
			if named != tc.want {
				t.Fatalf("named %q, want %q", named, tc.want)
			}
			// Nothing the daemon listed as ended: the marker stays (an interrupt alone is no proof).
			if daemon.TypedGuardRequest("session-1") != "request-1" {
				t.Fatal("the interrupt hook dropped the marker without the daemon ending the hop")
			}
		})
	}
}

// An unbound hop (its prompt never started a turn here) is never named by an interrupt.
func TestInterruptHookNeverNamesAnUnboundHop(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	typedTurnInterrupted(hookInput{SessionID: "session-1", PromptID: "prompt-owner"}, func(req daemonctl.Request) (daemonctl.Response, bool) {
		if req.Args["request_id"] != "" {
			t.Fatalf("unbound hop named: %+v", req)
		}
		return daemonctl.Response{OK: true}, true
	})
}

// The daemon lists the typed hops a turn end completed (a reported one, whatever the hook named): their markers go.
func TestTurnEndDropsTheMarkersTheDaemonEnded(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	if !completeHookTurn("session-1", "", "", func(req daemonctl.Request) (daemonctl.Response, bool) {
		return daemonctl.Response{OK: true, Data: []byte(`["request-1"]`)}, true
	}) {
		t.Fatal("turn end not acknowledged")
	}
	if got := daemon.TypedGuardRequest("session-1"); got != "" {
		t.Fatalf("marker kept for a hop the daemon ended: %q", got)
	}
}

// The prompt hook marks a hop whose prompt carries the running turn's id (the owner submitted just before the hop's
// Enter) as shared, so that turn's Stop or Esc can't end it.
func TestPromptHookMarksAHopJoiningARunningTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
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
	runHook("user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-owner", Prompt: "my own work"})
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	runHook("user-prompt-submit", hookInput{SessionID: "session-1", PromptID: "prompt-owner",
		Prompt: "[Share2Us] from device test, request request-1:\n\nwork"})
	if daemon.TypedGuardPromptID("session-1") != "" || !daemon.TypedGuardShared("session-1") {
		t.Fatal("a hop joining the owner's running turn was bound to it")
	}
	var named string
	typedTurnInterrupted(hookInput{SessionID: "session-1", PromptID: "prompt-owner"}, func(req daemonctl.Request) (daemonctl.Response, bool) {
		named = req.Args["request_id"]
		return daemonctl.Response{OK: true}, true
	})
	if named != "" {
		t.Fatalf("the owner's Esc named the shared hop %q", named)
	}
}

func writeTranscript(t *testing.T, lastHuman string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	b, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": lastHuman}})
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sharedHopSetup(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	daemon.RecordPromptSubmit("session-1", "P1")
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	daemon.BindTypedPromptIDAfter("session-1", hopText, "P1", daemon.RecordPromptSubmit("session-1", "P1"))
}

const hopText = "[Share2Us] from device test, request request-1:\n\nwork"

func noCall(t *testing.T) daemon.ChannelCaller {
	return func(req daemonctl.Request) (daemonctl.Response, bool) {
		t.Fatalf("unexpected call %+v", req)
		return daemonctl.Response{}, false
	}
}

// The turn a Shared hop joined never names it; a turn whose last human prompt is the hop's is its own (bound, named).
func TestSharedHopIsNamedInItsOwnTurn(t *testing.T) {
	sharedHopSetup(t)
	if got := sharedHopTurn(hookInput{SessionID: "session-1", PromptID: "P1", TranscriptPath: writeTranscript(t, "my own work")}, "request-1", true, noCall(t)); got != "" {
		t.Fatalf("the joined turn named the hop: %q", got)
	}
	if got := sharedHopTurn(hookInput{SessionID: "session-1", PromptID: "Q", TranscriptPath: writeTranscript(t, hopText)}, "request-1", true, noCall(t)); got != "request-1" {
		t.Fatalf("its own turn did not name it: %q", got)
	}
	if daemon.TypedGuardPromptID("session-1") != "Q" {
		t.Fatal("own turn not bound")
	}
}

// A later turn whose last human prompt is not the hop's: mid-turn nothing ends it (a stray id must not end a hop
// still queued); at that turn's end the hop never ran as its own turn and ends with the "ask the owner" note.
func TestSharedHopNotRunEndsOnlyAtATurnEnd(t *testing.T) {
	sharedHopSetup(t)
	other := hookInput{SessionID: "session-1", PromptID: "P2", TranscriptPath: writeTranscript(t, "the owner's next prompt")}
	if got := sharedHopTurn(other, "request-1", false, noCall(t)); got != "" || daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatalf("mid-turn: got %q, marker %q", got, daemon.TypedGuardRequest("session-1"))
	}
	var sent daemonctl.Request
	got := sharedHopTurn(other, "request-1", true, func(req daemonctl.Request) (daemonctl.Response, bool) {
		sent = req
		return daemonctl.Response{OK: true}, true
	})
	if got != "" || sent.Op != "channel-end-typed" || sent.Args["request_id"] != "request-1" || sent.Args["reason"] != daemon.SharedHopNotRunReply {
		t.Fatalf("got %q sent %+v", got, sent)
	}
	if daemon.TypedGuardRequest("session-1") != "" {
		t.Fatal("marker kept after the hop ended")
	}
}

// An unreadable transcript proves nothing: the hop stays guarded and unnamed.
func TestSharedHopUnknownTranscriptKeepsTheGuard(t *testing.T) {
	sharedHopSetup(t)
	if got := sharedHopTurn(hookInput{SessionID: "session-1", PromptID: "P2", TranscriptPath: "/nonexistent"}, "request-1", true, noCall(t)); got != "" {
		t.Fatalf("got %q", got)
	}
	if daemon.TypedGuardRequest("session-1") != "request-1" {
		t.Fatal("marker dropped without proof")
	}
}

// In the turn a Shared hop joined the hop is unnamed but still guarding: without the daemon a tool call is refused.
func TestSharedHopFailsClosedWithoutDaemon(t *testing.T) {
	sharedHopSetup(t)
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	os.Stdin = reader
	if _, err := writer.WriteString(`{"session_id":"session-1","prompt_id":"P1","cwd":"/tmp","tool_name":"Bash","tool_input":{"command":"echo unsafe"}}`); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	var out bytes.Buffer
	if code := (app{stdout: &out}).agentHook([]string{"pre-tool-use"}); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(out.String(), "cannot verify its policy") {
		t.Fatalf("tool call allowed with a Shared hop guarding and no daemon: %q", out.String())
	}
}
