// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
)

// A typed hop typed while a turn runs gets that turn's prompt id, so a Stop can't prove which turn was the hop's
// (live, Claude Code 2.1.358). A hop the agent reported ends with its report at the next turn end, whichever request
// the hook named, and the daemon lists it so the hook drops its marker.
func TestReportedTypedHopEndsAtTheNextTurnEnd(t *testing.T) {
	h := newChannelHub()
	result, _, ok := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	if !ok {
		t.Fatal("begin typed")
	}
	if !h.reportFromCaller("req-1", "the answer", 123) {
		t.Fatal("report refused")
	}
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("a report lifted the guard before its turn ended")
	}
	ended := h.turnEndedBy("s1", "", true, 123, "the owner's turn text", false)
	if len(ended) != 1 || ended[0] != "req-1" {
		t.Fatalf("ended = %v, want [req-1]", ended)
	}
	select {
	case got := <-result:
		if got != "the answer" {
			t.Fatalf("result = %q, want the report (never the turn's text)", got)
		}
	default:
		t.Fatal("reported hop not completed at the turn end")
	}
	if active, _ := h.guarded("s1"); active {
		t.Fatal("guard kept after the reported hop's turn ended")
	}
}

// Another Claude process's turn end never completes this process's reported hop.
func TestReportedTypedHopIgnoresAnotherProcessTurnEnd(t *testing.T) {
	h := newChannelHub()
	result, _, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.reportFromCaller("req-1", "the answer", 123)
	if ended := h.turnEndedBy("s1", "", true, 456, "", false); len(ended) != 0 {
		t.Fatalf("ended = %v", ended)
	}
	select {
	case <-result:
		t.Fatal("another process's Stop completed the hop")
	default:
	}
}

// An Interrupt for the hop's own turn ends it unreported, and its sender hears the turn was stopped. An Interrupt
// that does not name it (another turn, or a hop not proven to be that turn) keeps the guard.
func TestInterruptEndsOnlyTheNamedUnreportedHop(t *testing.T) {
	h := newChannelHub()
	result, aborted, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	if ended := h.turnEndedBy("s1", "", true, 123, "", true); len(ended) != 0 {
		t.Fatalf("an unnamed interrupt ended %v", ended)
	}
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("an unnamed interrupt lifted the guard")
	}
	ended := h.turnEndedBy("s1", "req-1", true, 123, "", true)
	if len(ended) != 1 || ended[0] != "req-1" {
		t.Fatalf("ended = %v", ended)
	}
	select {
	case <-aborted:
	default:
		t.Fatal("the hop's goroutine was not told to stop waiting")
	}
	if got := h.takeEndReason("req-1"); got != typedInterruptedReason {
		t.Fatalf("end reason = %q", got)
	}
	select {
	case <-result:
		t.Fatal("an interrupted hop was reported done")
	default:
	}
}

// A reported hop interrupted afterwards still sends its report (the work was done).
func TestInterruptAfterReportSendsTheReport(t *testing.T) {
	h := newChannelHub()
	result, _, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.reportFromCaller("req-1", "the answer", 123)
	h.turnEndedBy("s1", "", true, 123, "", true)
	select {
	case got := <-result:
		if got != "the answer" {
			t.Fatalf("result = %q", got)
		}
	default:
		t.Fatal("reported hop not completed by the interrupt")
	}
}

func TestTurnEndedOpListsEndedTypedHops(t *testing.T) {
	h := newChannelHub()
	h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.reportFromCaller("req-1", "the answer", 123)
	resp, handled := h.channelControl(daemonctl.Request{Op: "channel-turn-ended", Args: map[string]string{"session": "s1"}},
		func(int, string) int { return 123 })
	var ended []string
	_ = json.Unmarshal(resp.Data, &ended)
	if !handled || !resp.OK || len(ended) != 1 || ended[0] != "req-1" {
		t.Fatalf("resp = %+v ended = %v", resp, ended)
	}
}

func TestChannelLaunchConfigInterruptHookOnlyWhenSupported(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	paths := map[string]bool{}
	for _, interrupt := range []bool{true, false} {
		_, settings, err := WriteChannelLaunchConfig("/opt/s2u/share2us", interrupt)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(settings)
		var s struct {
			Hooks map[string]json.RawMessage `json:"hooks"`
		}
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		paths[settings] = true
		hook, ok := s.Hooks["Interrupt"]
		if ok != interrupt || (ok && !strings.Contains(string(hook), "agent hook interrupt")) {
			t.Fatalf("interrupt=%v: settings = %s", interrupt, b)
		}
	}
	if len(paths) != 2 {
		t.Fatal("both variants share one settings file: a launch without the hook would strip it from running windows")
	}
}

func TestVersionAtLeast(t *testing.T) {
	for out, want := range map[string]bool{
		"2.1.358 (Claude Code)": true,
		"2.1.335 (Claude Code)": true,
		"2.1.334 (Claude Code)": false,
		"2.2.0":                 true,
		"3.0.0":                 true,
		"1.9.999":               false,
		"":                      false,
		"garbage":               false,
		"2.1":                   false,
	} {
		if got := versionAtLeast(out, InterruptHookMinVersion); got != want {
			t.Errorf("versionAtLeast(%q) = %v, want %v", out, got, want)
		}
	}
}

// A typed Claude window is always asked to report by request id; the turn's last message is only the fallback.
func TestTypedPromptAsksForAReportByRequestID(t *testing.T) {
	req := clicore.AgentRequest{ID: "req-9", SenderDeviceID: "dev-1"}
	got := typedPromptText(req, "", "check nginx\n\nWhen you're done ... returns your final message to them automatically ...")
	if !strings.Contains(got, "`report` tool with request_id req-9") || !strings.HasSuffix(got, consentNote) {
		t.Fatalf("typed prompt = %q", got)
	}
}

// A hop whose prompt hook carries the id of the turn already running (the owner submitted just before the hop's
// Enter) is never bound to that turn: the owner's Stop or Esc must not end it.
func TestHopPromptSharingARunningTurnIsNeverBound(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if prev := RecordPromptSubmit("s1", "prompt-owner"); prev != "" {
		t.Fatalf("previous = %q", prev)
	}
	if err := BeginTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	prev := RecordPromptSubmit("s1", "prompt-owner")
	if BindTypedPromptIDAfter("s1", "[Share2Us] from device d, request req-1:\n\nwork", "prompt-owner", prev) {
		t.Fatal("hop bound to the owner's running turn")
	}
	if TypedGuardPromptID("s1") != "" || !TypedGuardShared("s1") {
		t.Fatalf("bound %q shared %v", TypedGuardPromptID("s1"), TypedGuardShared("s1"))
	}
	// A hop typed into an idle window gets a new id and binds.
	if err := BeginTypedGuard("s1", "req-2", 123); err != nil {
		t.Fatal(err)
	}
	prev = RecordPromptSubmit("s1", "prompt-hop")
	if !BindTypedPromptIDAfter("s1", "[Share2Us] from device d, request req-2:\n\nwork", "prompt-hop", prev) || TypedGuardShared("s1") {
		t.Fatal("hop with its own turn not bound")
	}
}

// Abandoning a hop the agent already reported (its Stop never reached the daemon, then a later turn ran) sends
// the report instead of a failure, scanned like a transcript reply.
func TestAbandoningAReportedHopSendsItsReport(t *testing.T) {
	h := newChannelHub()
	result, aborted, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.reportFromCaller("req-1", "the answer", 123)
	if !h.abandonTypedFromCaller("s1", "req-1", 123) {
		t.Fatal("abandon refused")
	}
	select {
	case got := <-result:
		if got != "the answer" {
			t.Fatalf("result = %q", got)
		}
	default:
		t.Fatal("no result")
	}
	select {
	case <-aborted:
		t.Fatal("a reported hop was failed as abandoned")
	default:
	}
	if active, _ := h.guarded("s1"); active {
		t.Fatal("still guarded")
	}
}

// A typed hop's report leaves the device only after the secret scan, like a transcript reply.
func TestTypedReportIsScannedForSecrets(t *testing.T) {
	h := newChannelHub()
	result, _, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.reportFromCaller("req-1", "here: export AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE", 123)
	h.turnEndedBy("s1", "", true, 123, "", false)
	got := <-result
	if strings.Contains(got, "AKIA") || !strings.Contains(got, "withheld") {
		t.Fatalf("result = %q", got)
	}
}

// An older daemon doesn't know channel-turn-interrupted: it refuses it instead of reading an Esc as a Stop.
func TestTurnInterruptedOp(t *testing.T) {
	h := newChannelHub()
	_, aborted, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	resp, handled := h.channelControl(daemonctl.Request{Op: "channel-turn-interrupted", Args: map[string]string{"session": "s1", "request_id": "req-1"}},
		func(int, string) int { return 123 })
	if !handled || !resp.OK {
		t.Fatalf("resp = %+v", resp)
	}
	select {
	case <-aborted:
	default:
		t.Fatal("interrupt did not end the named hop")
	}
}

// A Shared hop's turns, told apart with hook inputs only: the turn it joined keeps it unnamed; a turn no prompt hook
// announced is its own queued turn (bound to it); a later turn the owner started means it ran inside the joined turn.
func TestClassifySharedHopTurn(t *testing.T) {
	setup := func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		RecordPromptSubmit("s1", "P1")
		if err := BeginTypedGuard("s1", "req-1", 123); err != nil {
			t.Fatal(err)
		}
		BindTypedPromptIDAfter("s1", "[Share2Us] from device d, request req-1:\n\nwork", "P1", RecordPromptSubmit("s1", "P1"))
	}
	t.Run("joined turn", func(t *testing.T) {
		setup(t)
		if got := ClassifySharedHopTurn("s1", "P1"); got != SharedJoinedTurn || !TypedGuardShared("s1") {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("its own queued turn", func(t *testing.T) {
		setup(t)
		if got := ClassifySharedHopTurn("s1", "Q-unannounced"); got != SharedOwnTurn {
			t.Fatalf("got %v", got)
		}
		if TypedGuardPromptID("s1") != "Q-unannounced" || TypedGuardShared("s1") {
			t.Fatal("own turn not bound")
		}
	})
	t.Run("absorbed: a later owner turn", func(t *testing.T) {
		setup(t)
		RecordPromptSubmit("s1", "P2")
		if got := ClassifySharedHopTurn("s1", "P2"); got != SharedAbsorbed || TypedGuardPromptID("s1") != "" {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("not shared", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		BeginTypedGuard("s1", "req-1", 123)
		if got := ClassifySharedHopTurn("s1", "X"); got != SharedNotApplicable {
			t.Fatalf("got %v", got)
		}
	})
}

func TestTypedStuckOutcome(t *testing.T) {
	if st, text := typedStuckOutcome(typedIdleNeverStarted, true); st != "done" || text != AbsorbedHopReply {
		t.Fatalf("shared idle hop: %s %q", st, text)
	}
	if st, text := typedStuckOutcome(typedIdleNeverStarted, false); st != "failed" || text != typedIdleNeverStarted {
		t.Fatalf("plain idle hop: %s %q", st, text)
	}
	if st, _ := typedStuckOutcome("The Claude window for this session closed before the turn finished.", true); st != "failed" {
		t.Fatal("a closed window is a failure even for a shared hop")
	}
}
