// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"encoding/json"
	"os"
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

// A Shared hop in a later turn the owner started ran inside the turn it joined: it ends with the absorbed note
// (never the owner's turn text), so the owner's own turn is not guarded for it.
func TestSharedHopEndsAbsorbedInALaterOwnerTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	daemon.RecordPromptSubmit("session-1", "P1")
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	daemon.BindTypedPromptIDAfter("session-1", "[Share2Us] from device test, request request-1:\n\nwork", "P1", daemon.RecordPromptSubmit("session-1", "P1"))
	daemon.RecordPromptSubmit("session-1", "P2")
	var sent daemonctl.Request
	got := sharedHopTurn(hookInput{SessionID: "session-1", PromptID: "P2"}, "request-1", func(req daemonctl.Request) (daemonctl.Response, bool) {
		sent = req
		return daemonctl.Response{OK: true}, true
	})
	if got != "" || sent.Op != "channel-turn-ended" || sent.Args["request_id"] != "request-1" || sent.Args["reply"] != daemon.AbsorbedHopReply {
		t.Fatalf("got %q sent %+v", got, sent)
	}
	if daemon.TypedGuardRequest("session-1") != "" {
		t.Fatal("marker kept after the absorbed hop ended")
	}
}

// In its own queued turn (an id no prompt hook announced) a Shared hop is named, so its Stop sends its reply.
func TestSharedHopIsNamedInItsOwnTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	daemon.RecordPromptSubmit("session-1", "P1")
	if err := daemon.BeginTypedGuard("session-1", "request-1", 123); err != nil {
		t.Fatal(err)
	}
	daemon.BindTypedPromptIDAfter("session-1", "[Share2Us] from device test, request request-1:\n\nwork", "P1", daemon.RecordPromptSubmit("session-1", "P1"))
	never := func(req daemonctl.Request) (daemonctl.Response, bool) {
		t.Fatalf("unexpected call %+v", req)
		return daemonctl.Response{}, false
	}
	if got := sharedHopTurn(hookInput{SessionID: "session-1", PromptID: "P1"}, "request-1", never); got != "" {
		t.Fatalf("the joined turn named the hop: %q", got)
	}
	if got := sharedHopTurn(hookInput{SessionID: "session-1", PromptID: "Q"}, "request-1", never); got != "request-1" {
		t.Fatalf("its own turn did not name it: %q", got)
	}
}
