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
		"removed from the queue another way":   {[]string{ownerTurn("P"), enqueue, removedHop}, "", true},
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
	if tr := transcriptHop(writeTranscript(t, ownerTurn("P"), enqueue, removedHop), "req-1"); !tr.Removed {
		t.Error("a hop removed from the queue was not seen as removed")
	}
	if tr := transcriptHop(writeTranscript(t, ownerTurn("P"), enqueue, removedHop, enqueue), "req-1"); tr.Removed {
		t.Error("a hop queued again counted as removed")
	}
	if id, _ := TranscriptHopTurn(writeTranscript(t, ownerTurn("P"), hopTurn("Q")), "req-2"); id != "" {
		t.Errorf("another request's prompt matched: %q", id)
	}
}

const hopPrompt = "[Share2Us] from device d, request req-1:\n\nwork"

func TestHopSubmitTellsQueuedFromOwn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginTypedGuard("s1", "req-1", 123)
	RecordClaudePrompt("s1", "P")
	if !ClaudeHopSubmitted("s1", "", hopPrompt, "P") {
		t.Fatal("not recorded")
	}
	if b := readHopBind("s1", "req-1"); b.Behind != "P" || b.PromptID != "" || b.Ambiguous {
		t.Fatalf("submitted behind a running turn: %+v", b)
	}
	if !ClaudeHopSubmitted("s1", "", hopPrompt, "H") {
		t.Fatal("not recorded")
	}
	if b := readHopBind("s1", "req-1"); b.PromptID != "H" || b.Behind != "" {
		t.Fatalf("submitted into an idle window: %+v", b)
	}
	// A window whose first prompt is the hop: SessionStart left an empty record, so the id is known to be new.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginTypedGuard("s1", "req-1", 123)
	StartClaudePrompts("s1")
	ClaudeHopSubmitted("s1", "", hopPrompt, "H")
	if b := readHopBind("s1", "req-1"); b.PromptID != "H" {
		t.Fatalf("first prompt of a window: %+v", b)
	}
	RecordClaudePrompt("s1", "H")
	StartClaudePrompts("s1") // a later SessionStart (e.g. /clear) keeps what was seen
	if seen, _ := claudePromptSeen("s1", "H"); !seen {
		t.Fatal("SessionStart forgot the ids already seen")
	}
	// Nothing on record and no transcript: the id is guarded, and nothing it does ends the hop.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginTypedGuard("s1", "req-1", 123)
	ClaudeHopSubmitted("s1", "", hopPrompt, "P")
	if b := readHopBind("s1", "req-1"); b.Behind != "P" || !b.Ambiguous {
		t.Fatalf("unknown: %+v", b)
	}
	if ClaudeHopRole("s1", "", "P") != HopTurn {
		t.Fatal("an ambiguous turn was not guarded")
	}
	if end, _ := ClaudeHopEnd("s1", "", "P"); end != HopKeep {
		t.Fatal("an ambiguous turn ended the hop")
	}
	if ClaudeHopSubmitted("s1", "", "an owner prompt", "X") {
		t.Fatal("an owner prompt counted as the hop's")
	}
}

func TestQueuedHopRolesAndEnd(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	RecordClaudePrompt("s1", "P")
	ClaudeHopSubmitted("s1", "", hopPrompt, "P")
	if ClaudeHopRole("s1", "", "P") != HopOwnerTurn {
		t.Fatal("the owner's running turn was guarded")
	}
	// Any other id, even before the transcript shows the hop's entry, is guarded.
	waiting := writeTranscript(t, ownerTurn("P"), enqueue)
	for _, id := range []string{"Q", ""} {
		if ClaudeHopRole("s1", waiting, id) != HopTurn {
			t.Fatalf("turn %q was not guarded", id)
		}
	}
	// The owner's turn ends, unreadable transcript or not: not the hop's.
	for _, tr := range []string{waiting, ""} {
		if end, _ := ClaudeHopEnd("s1", tr, "P"); end != HopKeep {
			t.Fatal("the owner turn's end ended the queued hop")
		}
	}
	if TypedGuardPromptID("s1") != "" {
		t.Fatal("bound before proof")
	}
	running := writeTranscript(t, ownerTurn("P"), enqueue, dequeue, hopTurn("Q"))
	if ClaudeHopRole("s1", running, "Q") != HopTurn || TypedGuardPromptID("s1") != "Q" {
		t.Fatal("the hop's own turn was not bound")
	}
	if end, abs := ClaudeHopEnd("s1", running, "Q"); end != HopEnded || abs {
		t.Fatalf("hop's own end: %v %v", end, abs)
	}
	if end, _ := ClaudeHopEnd("s1", running, "R"); end != HopAbandon {
		t.Fatal("a later turn's end did not abandon the finished hop")
	}
}

func TestAbsorbedHopEndsWithTheOwnersTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	RecordClaudePrompt("s1", "P")
	ClaudeHopSubmitted("s1", "", hopPrompt, "P")
	tr := writeTranscript(t, ownerTurn("P"), toolResult("P"), enqueue, absorbedHop)
	if ClaudeHopRole("s1", tr, "P") != HopTurn {
		t.Fatal("the turn that took the hop in was not guarded")
	}
	if end, abs := ClaudeHopEnd("s1", tr, "P"); end != HopEnded || !abs {
		t.Fatalf("absorbed end: %v %v", end, abs)
	}
}

func TestHopRemovedFromTheQueueFreesTheOwner(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	RecordClaudePrompt("s1", "P")
	ClaudeHopSubmitted("s1", "", hopPrompt, "P")
	tr := writeTranscript(t, ownerTurn("P"), enqueue, removedHop, ownerTurn("R"))
	if ClaudeHopRole("s1", tr, "R") != HopOwnerTurn {
		t.Fatal("the owner's later turn was guarded after the hop left the queue")
	}
	if end, _ := ClaudeHopEnd("s1", tr, "R"); end != HopAbandon {
		t.Fatal("a hop that left the queue unrun was kept")
	}
}

func TestHopStateNeverRewritesTheMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	marker, _ := terminalGuardPath("s1", "active")
	before, _ := os.ReadFile(marker)
	RecordClaudePrompt("s1", "P")
	ClaudeHopSubmitted("s1", "", hopPrompt, "P")
	_ = MarkTypedHopCancelled("s1", "req-1")
	ClaudeHopRole("s1", writeTranscript(t, ownerTurn("P"), enqueue, dequeue, hopTurn("Q")), "Q")
	if after, _ := os.ReadFile(marker); string(after) != string(before) {
		t.Fatalf("the marker was rewritten: %s", after)
	}
	if !TypedHopCancelled("s1") {
		t.Fatal("cancel not recorded")
	}
	if err := EndTypedGuard("s1", "req-1"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{hopBindKind("req-1"), hopCancelKind("req-1")} {
		if p, _ := terminalGuardPath("s1", kind); fileExists(p) {
			t.Fatalf("%s left behind", kind)
		}
	}
	// State written for req-1 after it ended never applies to the next hop, and is cleared when it begins.
	_ = writeHopBind(hopBind{Session: "s1", Request: "req-1", Submitted: true, PromptID: "Q"})
	_ = MarkTypedHopCancelled("s1", "req-1")
	_ = BeginTypedGuard("s1", "req-2", 123)
	if TypedGuardPromptID("s1") != "" || TypedHopCancelled("s1") {
		t.Fatal("the next hop inherited the ended one's state")
	}
	if p, _ := terminalGuardPath("s1", hopBindKind("req-1")); fileExists(p) {
		t.Fatal("stale state left behind")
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
	if h.interruptedFromCaller("s1", "typed", 100) {
		t.Fatal("a hop the daemon no longer holds was acknowledged")
	}
	if h.interruptedFromCaller("s1", "never-held", 100) {
		t.Fatal("an unknown hop was acknowledged")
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

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestInterruptNeverEndsAChannelDelivery(t *testing.T) {
	h := newChannelHub()
	if _, _, ok := h.deliver("s1", ChannelDelivery{RequestID: "chan"}); !ok {
		t.Fatal("not delivered")
	}
	h.mu.Lock()
	h.activePID["chan"] = 100
	h.mu.Unlock()
	if h.interruptedFromCaller("s1", "chan", 100) || h.requestSession("chan") != "s1" {
		t.Fatal("the Interrupt op ended a channel delivery")
	}
}

// A hop whose prompt hook was missed is still ended by transcript proof of its own turn.
func TestTranscriptProofEndsAHopWithoutItsSubmit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	tr := writeTranscript(t, ownerTurn("P"), enqueue, dequeue, hopTurn("Q"))
	if end, _ := ClaudeHopEnd("s1", tr, "Q"); end != HopEnded {
		t.Fatalf("end %v", end)
	}
}
