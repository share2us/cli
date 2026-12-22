// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const hopText = `[Share2Us] from device d, request req-1:\n\nwork`

// Transcript lines in the shapes Claude Code 2.1.354 wrote on 2026-12-22 (fields trimmed).
func ownerTurn(id string) string {
	return `{"type":"user","promptId":"` + id + `","message":{"role":"user","content":"owner work"}}`
}
func toolResult(id string) string {
	return `{"type":"user","promptId":"` + id + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}}`
}

const (
	enqueue     = `{"type":"queue-operation","operation":"enqueue","content":"` + hopText + `"}`
	dequeue     = `{"type":"queue-operation","operation":"dequeue"}`
	absorbed    = `{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","content":"` + hopText + `"}`
	absorbedHop = `{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","content":"` + hopText + `"}`
	removedHop  = `{"type":"queue-operation","operation":"remove","reason":"cleared","content":"` + hopText + `"}`
	attached    = `{"type":"attachment","attachment":{"type":"queued_command","prompt":"` + hopText + `","commandMode":"prompt"}}`
)

func hopTurn(id string) string {
	return `{"type":"user","promptId":"` + id + `","message":{"role":"user","content":"` + hopText + `"}}`
}

func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTranscriptHopTurn(t *testing.T) {
	for name, c := range map[string]struct {
		lines []string
		id    string
		known bool
	}{
		"queued, not run":                      {[]string{ownerTurn("P"), enqueue}, "", true},
		"queued, then its own turn":            {[]string{ownerTurn("P"), enqueue, dequeue, hopTurn("Q")}, "Q", true},
		"absorbed into the running":            {[]string{ownerTurn("P"), toolResult("P"), enqueue, absorbed, toolResult("P"), attached}, "P", true},
		"typed into an idle window":            {[]string{ownerTurn("P"), hopTurn("Q")}, "Q", true},
		"absorbed, turn unknown":               {[]string{enqueue, absorbed, attached}, "", false},
		"a half-written last line":             {[]string{ownerTurn("P"), enqueue, `{"type":"user","promptId":"Q","mess`}, "", false},
		"absorbed, attachment not yet written": {[]string{ownerTurn("P"), enqueue, absorbedHop}, "P", true},
		"removed from the queue another way":   {[]string{ownerTurn("P"), enqueue, removedHop}, "", false},
		"hop entry with no prompt id":          {[]string{ownerTurn("P"), enqueue, dequeue, `{"type":"user","message":{"role":"user","content":"` + hopText + `"}}`}, "", false},
	} {
		id, known := TranscriptHopTurn(writeTranscript(t, c.lines...), "req-1")
		if id != c.id || known != c.known {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", name, id, known, c.id, c.known)
		}
	}
	if _, known := TranscriptHopTurn(filepath.Join(t.TempDir(), "missing"), "req-1"); known {
		t.Error("an unreadable transcript is known")
	}
	if id, _ := TranscriptHopTurn(writeTranscript(t, ownerTurn("P"), hopTurn("Q")), "req-2"); id != "" {
		t.Errorf("another request's prompt matched: %q", id)
	}
}

// The prompt hook of a hop typed while Claude was busy carries the owner's running turn: it must not bind it.
func TestQueuedHopIsBoundFromTheTranscript(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := BeginQueuedTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	if BindClaudeTypedPromptID("s1", "[Share2Us] from device d, request req-1:\n\nwork", "P") || TypedGuardPromptID("s1") != "" {
		t.Fatal("a queued hop was bound to the turn running when it was typed")
	}
	waiting := writeTranscript(t, ownerTurn("P"), enqueue)
	if SyncTypedPromptID("s1", waiting) != "" || !ClaudeTypedHopNotStarted("s1", waiting) {
		t.Fatal("an enqueued hop counted as started")
	}
	running := writeTranscript(t, ownerTurn("P"), enqueue, dequeue, hopTurn("Q"))
	if got := SyncTypedPromptID("s1", running); got != "Q" || ClaudeTypedHopNotStarted("s1", running) {
		t.Fatalf("hop's own turn bound %q", got)
	}
	if ClaudeTypedHopNotStarted("s1", filepath.Join(t.TempDir(), "missing")) {
		t.Fatal("an unreadable transcript let the owner's turn go unguarded")
	}
}

func TestIdleHopIsBoundAtSubmitAndCorrectedByTheTranscript(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := BeginTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	if !BindClaudeTypedPromptID("s1", "[Share2Us] from device d, request req-1:\n\nwork", "P") {
		t.Fatal("a hop typed into an idle window was not bound at submit")
	}
	if got := SyncTypedPromptID("s1", writeTranscript(t, ownerTurn("P"), hopTurn("Q"))); got != "Q" {
		t.Fatalf("the transcript's turn did not win: %q", got)
	}
}

func TestVersionAtLeast(t *testing.T) {
	for out, want := range map[string]bool{
		"2.1.354 (Claude Code)": true, "2.1.335 (Claude Code)": true, "2.1.334 (Claude Code)": false,
		"2.2.0": true, "3.0.1": true, "2.0.999": false, "": false, "v2.1.400": false, "2.1": false,
	} {
		if got := versionAtLeast(out, InterruptHookMinVersion); got != want {
			t.Errorf("%q: %v, want %v", out, got, want)
		}
	}
}

func TestInterruptedTypedTurnEndsWithItsReason(t *testing.T) {
	h := newChannelHub()
	_, aborted, ok := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "typed"}, 100)
	if !ok {
		t.Fatal("not accepted")
	}
	if h.interruptedFromCaller("s1", "typed", 200) {
		t.Fatal("another process ended the hop")
	}
	if !h.interruptedFromCaller("s1", "typed", 100) {
		t.Fatal("not ended")
	}
	select {
	case <-aborted:
	default:
		t.Fatal("the hop's goroutine was not told")
	}
	if got := h.takeEndReason("typed"); got != typedInterruptedReason {
		t.Fatalf("reason %q", got)
	}
	if !h.interruptedFromCaller("s1", "typed", 100) {
		t.Fatal("not idempotent")
	}
}

func TestLaunchConfigAddsInterruptHookOnlyWhenAsked(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, want := range []bool{false, true} {
		_, settings, err := WriteChannelLaunchConfig("/opt/s2u/share2us", want)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(settings)
		if got := strings.Contains(string(b), `"Interrupt"`) && strings.Contains(string(b), "agent hook interrupt"); got != want {
			t.Errorf("interrupt=%v wrote %s", want, b)
		}
	}
}

// The transcript binding lives in its own file: a hook that read the marker before the daemon ended the hop (or
// began the next) must not write the old marker back.
func TestTranscriptBindingNeverRewritesTheMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := BeginQueuedTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatal(err)
	}
	marker, _ := terminalGuardPath("s1", "active")
	before, _ := os.ReadFile(marker)
	running := writeTranscript(t, ownerTurn("P"), enqueue, dequeue, hopTurn("Q"))
	if got := SyncTypedPromptID("s1", running); got != "Q" || TypedGuardPromptID("s1") != "Q" {
		t.Fatalf("bound %q", got)
	}
	if after, _ := os.ReadFile(marker); string(after) != string(before) {
		t.Fatalf("the marker was rewritten: %s", after)
	}
	if err := EndTypedGuard("s1", "req-1"); err != nil {
		t.Fatal(err)
	}
	if SyncTypedPromptID("s1", running) != "" || TypedGuardRequest("s1") != "" {
		t.Fatal("an ended hop came back")
	}
	// A binding written for req-1 after it ended never applies to the next hop.
	_ = writeTerminalGuard("s1", hopBindKind("req-1"), terminalGuardRecord{Session: "s1", Request: "req-1", PromptID: "Q"})
	if err := BeginTypedGuard("s1", "req-2", 123); err != nil {
		t.Fatal(err)
	}
	if got := TypedGuardPromptID("s1"); got != "" {
		t.Fatalf("the next hop inherited %q", got)
	}
	if stale, _ := terminalGuardPath("s1", hopBindKind("req-1")); fileExists(stale) {
		t.Fatal("the ended hop's binding was left behind")
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }
