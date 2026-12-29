// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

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
	ended := h.turnEndedBy("s1", "", true, 123, "the owner's turn text")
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
	if ended := h.turnEndedBy("s1", "", true, 456, ""); len(ended) != 0 {
		t.Fatalf("ended = %v", ended)
	}
	select {
	case <-result:
		t.Fatal("another process's Stop completed the hop")
	default:
	}
}

// A reported hop interrupted afterwards still sends its report (the work was done).
func TestInterruptAfterReportSendsTheReport(t *testing.T) {
	h := newChannelHub()
	result, _, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.reportFromCaller("req-1", "the answer", 123)
	h.turnEndedBy("s1", "", true, 123, "")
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
	h.turnEndedBy("s1", "", true, 123, "")
	var got string
	select {
	case got = <-result:
	default:
		t.Fatal("reported hop not completed")
	}
	if strings.Contains(got, "AKIA") || !strings.Contains(got, "withheld") {
		t.Fatalf("result = %q", got)
	}
}

// channel-turn-interrupted never ends an unreported typed hop, even one named: an Esc may have put its prompt back into
// the input. (An older daemon doesn't know the op and refuses it.)
func TestTurnInterruptedOpNeverEndsAnUnreportedHop(t *testing.T) {
	h := newChannelHub()
	result, aborted, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	resp, handled := h.channelControl(daemonctl.Request{Op: "channel-turn-interrupted", Args: map[string]string{"session": "s1", "request_id": "req-1"}},
		func(int, string) int { return 123 })
	if !handled || !resp.OK {
		t.Fatalf("resp = %+v", resp)
	}
	select {
	case <-aborted:
		t.Fatal("an interrupt ended an unreported hop")
	case <-result:
		t.Fatal("an interrupt completed an unreported hop")
	default:
	}
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("guard lifted by an interrupt")
	}
}

// A Shared hop keeps the window from counting as idle only while the input may hold its text (put back by an Esc);
// the owner's own draft does not hold it.
func TestSharedHopIdleWhileTheInputMayHoldIt(t *testing.T) {
	now := time.Now()
	w := &typedStuckWatch{}
	in := typedStuckInput{ScreenOK: true, MayReturn: true, InputMayBeHop: true}
	typedStuckReason(w, in, now)
	if got := typedStuckReason(w, in, now.Add(time.Hour)); got != "" {
		t.Fatalf("shared hop whose text may be in the input given up: %q", got)
	}
	in.InputMayBeHop = false
	typedStuckReason(w, in, now.Add(time.Hour))
	if got := typedStuckReason(w, in, now.Add(2*time.Hour)); got != typedIdleNeverStarted {
		t.Fatalf("shared hop, input without it: %q", got)
	}
	for input, want := range map[string]bool{
		"[Share2Us] from device d, request req-1:": true,
		"something about req-1":                    true,
		"[Pasted text #2 +14 lines]":               true,
		"my own draft":                             false,
	} {
		if got := inputMayHoldHop(input, "req-1"); got != want {
			t.Errorf("inputMayHoldHop(%q) = %v", input, got)
		}
	}
}

// A Shared hop the window sat idle without never ran as its own turn: it fails with the "ask the owner" note, never
// as a success (it may have been cleared, not run).
func TestTypedStuckOutcome(t *testing.T) {
	if text := typedStuckOutcome(typedIdleNeverStarted, true, false); text != SharedHopNotRunReply {
		t.Fatalf("shared idle hop: %q", text)
	}
	if text := typedStuckOutcome(typedIdleNeverStarted, false, true); text != typedInterruptedReason {
		t.Fatalf("interrupted idle hop: %q", text)
	}
	if text := typedStuckOutcome(typedIdleNeverStarted, false, false); text != typedIdleNeverStarted {
		t.Fatalf("plain idle hop: %q", text)
	}
	closed := "The Claude window for this session closed before the turn finished."
	if text := typedStuckOutcome(closed, true, true); text != closed {
		t.Fatal("a closed window keeps its own reason")
	}
}

// A hop given up by the idle rule after the agent reported it ends with that report (scanned), not a failure.
func TestTakeTypedReport(t *testing.T) {
	h := newChannelHub()
	h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	if _, ok := h.takeTypedReport("req-1"); ok {
		t.Fatal("an unreported hop has no report to take")
	}
	h.reportFromCaller("req-1", "the answer", 123)
	out, ok := h.takeTypedReport("req-1")
	if !ok || out != "the answer" {
		t.Fatalf("out = %q ok = %v", out, ok)
	}
	if active, _ := h.guarded("s1"); active {
		t.Fatal("still guarded after its report was taken")
	}
	h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-2"}, 123)
	h.reportFromCaller("req-2", "export AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE", 123)
	if out, _ := h.takeTypedReport("req-2"); strings.Contains(out, "AKIA") {
		t.Fatalf("unscanned report: %q", out)
	}
}

// The prompt lock serializes two prompt hooks of one session, and a lock left by a dead hook is taken over.
func TestSessionPromptLock(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	unlock := lockSessionPrompt("s1")
	got := make(chan time.Time, 1)
	go func() {
		u := lockSessionPrompt("s1")
		got <- time.Now()
		u()
	}()
	time.Sleep(150 * time.Millisecond)
	released := time.Now()
	unlock()
	select {
	case at := <-got:
		if at.Before(released) {
			t.Fatal("second hook did not wait for the lock")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second hook never got the lock")
	}
	path, _ := terminalGuardPath("s1", "promptlock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	_ = os.Chtimes(path, old, old)
	start := time.Now()
	lockSessionPrompt("s1")()
	if time.Since(start) > time.Second {
		t.Fatal("a stale lock was not taken over")
	}
}

// Concurrent prompt hooks: the owner's and the hop's (same running turn id) always end with the hop Shared.
func TestConcurrentPromptHooksStillMarkShared(t *testing.T) {
	for i := 0; i < 20; i++ {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		SubmitTypedPrompt("s1", "earlier", "P0")
		if err := BeginTypedGuard("s1", "req-1", 123); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { SubmitTypedPrompt("s1", "my own work", "P1"); close(done) }()
		SubmitTypedPrompt("s1", "[Share2Us] from device d, request req-1:\n\nwork", "P1")
		<-done
		if TypedGuardPromptID("s1") == "P1" {
			t.Fatal("hop bound to the owner's running turn")
		}
	}
}

// The hop's prompt hook ran first and bound it to the running turn's id; the owner's prompt hook then carries the
// same id, so the hop is unbound and marked Shared.
func TestOwnerPromptAfterTheHopsSharesIt(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	SubmitTypedPrompt("s1", "earlier", "P0")
	if err := BeginTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	if !SubmitTypedPrompt("s1", "[Share2Us] from device d, request req-1:\n\nwork", "P1") {
		t.Fatal("hop not bound")
	}
	SubmitTypedPrompt("s1", "my own work", "P1")
	if TypedGuardPromptID("s1") != "" || !TypedGuardShared("s1") || SharedHopJoinedTurn("s1") != "P1" {
		t.Fatal("hop kept bound to a turn another prompt shares")
	}
}
