// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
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
					if req.Op != "channel-turn-ended" || req.Args["interrupted"] != "1" {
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
