// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
	removedHop  = `{"type":"queue-operation","operation":"popAll","timestamp":"2099-01-01T00:00:00Z","content":"` + hopText + `"}`
	agentHop    = `{"type":"queue-operation","operation":"remove","reason":"delivered_to_agent","content":"` + hopText + `"}`
	oddHop      = `{"type":"queue-operation","operation":"remove","reason":"something_new","content":"` + hopText + `"}`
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
		"absorbed, turn unknown":               {[]string{enqueue, absorbed, attached}, "", true},
		"absorbed, attachment not yet written": {[]string{ownerTurn("P"), enqueue, absorbedHop}, "P", true},
		"put back into the input":              {[]string{ownerTurn("P"), enqueue, removedHop}, "", true},
		"handed to an agent in the running":    {[]string{ownerTurn("P"), enqueue, agentHop}, "P", true},
		"removed for an unknown reason":        {[]string{ownerTurn("P"), enqueue, oddHop}, "", true},
		"an old damaged line":                  {[]string{`{"type":"user","mess`, ownerTurn("P"), hopTurn("Q")}, "Q", true},
		"a damaged line naming the hop":        {[]string{ownerTurn("P"), `{"type":"user","content":"` + hopText + `"`, hopTurn("Q")}, "Q", true},
		"command output quoting the hop":       {[]string{ownerTurn("P"), `{"type":"user","message":{"role":"user","content":"<bash-stdout>` + hopText + `</bash-stdout>"}}`, enqueue}, "", true},
		"an owner prompt quoting the header":   {[]string{ownerTurn("P"), `{"type":"user","promptId":"R","message":{"role":"user","content":"see this log: ` + hopText + `"}}`}, "", true},
		"another hop's prompt naming this one": {[]string{ownerTurn("P"), `{"type":"user","promptId":"Q","message":{"role":"user","content":"[Share2Us] from device d, request req-9:\n\nlook at, request req-1: x"}}`}, "", true},
		"a pasted (wrapped) hop":               {[]string{ownerTurn("P"), `{"type":"user","promptId":"Q","message":{"role":"user","content":"\n\n<pasted_content id=\"ab\">\n` + hopText + `\n</pasted_content id=\"ab\">\n"}}`}, "Q", true},
		"hop entry with no prompt id":          {[]string{ownerTurn("P"), enqueue, dequeue, `{"type":"user","message":{"role":"user","content":"` + hopText + `"}}`}, "", true},
	} {
		id, known := TranscriptHopTurn(writeTranscript(t, c.lines...), "req-1")
		if id != c.id || known != c.known {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", name, id, known, c.id, c.known)
		}
	}
	partial := filepath.Join(t.TempDir(), "partial.jsonl")
	_ = os.WriteFile(partial, []byte(ownerTurn("P")+"\n"+`{"type":"user","promptId":"Q","mess`), 0o600)
	if _, known := TranscriptHopTurn(partial, "req-1"); known {
		t.Error("a line still being written is known")
	}
	if tr := transcriptHop(writeTranscript(t, ownerTurn("P"), enqueue, oddHop), "req-1", hopPrompt); tr.Removed {
		t.Error("an unknown removal counted as leaving the queue")
	}
	if tr := transcriptHop(writeTranscript(t, ownerTurn("P"), enqueue, removedHop), "req-1", hopPrompt); !tr.Removed {
		t.Error("popAll did not count as leaving the queue")
	}
	if _, known := TranscriptHopTurn(filepath.Join(t.TempDir(), "missing"), "req-1"); known {
		t.Error("an unreadable transcript is known")
	}
	if tr := transcriptHop(writeTranscript(t, ownerTurn("P"), enqueue, dequeue, hopTurn("Q")), "req-1", hopPrompt); tr.Absorbed {
		t.Error("a hop that ran as its own turn counted as absorbed")
	}
	if tr := transcriptHop(writeTranscript(t, ownerTurn("P"), enqueue, absorbedHop), "req-1", hopPrompt); !tr.Absorbed || tr.Turn != "P" {
		t.Errorf("absorbed: %+v", tr)
	}
	if tr := transcriptHop(writeTranscript(t, ownerTurn("P"), toolResult("P"), attached), "req-1", hopPrompt); !tr.Absorbed || tr.Turn != "P" {
		t.Errorf("attached: %+v", tr)
	}
	if id, _ := TranscriptHopTurn(writeTranscript(t, ownerTurn("P"), hopTurn("Q")), "req-2"); id != "" {
		t.Errorf("another request's prompt matched: %q", id)
	}
}

const hopPrompt = "[Share2Us] from device d, request req-1:\n\nwork"

func TestQueuedHopEndsOnlyOnProof(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	if TypedGuardSubmitted("s1") {
		t.Fatal("submitted before its prompt hook")
	}
	if !ClaudeHopSubmitted("s1", hopPrompt, "") || !TypedGuardSubmitted("s1") || TypedGuardPromptID("s1") != "" {
		t.Fatal("a submit must be recorded without binding a turn")
	}
	if ClaudeHopSubmitted("s1", "an owner prompt", "") {
		t.Fatal("an owner prompt counted as the hop's")
	}
	waiting := writeTranscript(t, ownerTurn("P"), enqueue)
	for _, tr := range []string{waiting, "", writeTranscript(t, ownerTurn("P"), enqueue, `{"type":"user","mess`)} {
		if end, _ := ClaudeHopEnd("s1", tr, "P"); end != HopKeep {
			t.Fatal("the end of a turn not proven to be the hop's ended it")
		}
	}
	running := writeTranscript(t, ownerTurn("P"), enqueue, dequeue, hopTurn("Q"))
	if end, abs := ClaudeHopEnd("s1", running, "Q"); end != HopEnded || abs {
		t.Fatalf("hop's own end: %v %v", end, abs)
	}
	if TypedGuardPromptID("s1") != "Q" {
		t.Fatal("proof not kept")
	}
	if end, _ := ClaudeHopEnd("s1", filepath.Join(t.TempDir(), "unreadable"), "Q"); end != HopEnded {
		t.Fatal("a proof was lost when the transcript became unreadable")
	}
	if end, _ := ClaudeHopEnd("s1", running, "R"); end != HopAbandon {
		t.Fatal("a later turn's end did not abandon the hop that ran")
	}
	if end, _ := ClaudeHopEnd("s1", running, ""); end != HopKeep {
		t.Fatal("an end with no prompt id ended the hop")
	}
	// A later prompt quoting the hop's header never replaces the proof.
	ClaudeHopSubmitted("s1", hopPrompt, "")
	if b := readHopBind("s1", "req-1"); b.PromptID != "Q" || b.Absorbed {
		t.Fatalf("proof replaced: %+v", b)
	}
}

func TestAbsorbedHopEndsWithTheOwnersTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	ClaudeHopSubmitted("s1", hopPrompt, "")
	tr := writeTranscript(t, ownerTurn("P"), toolResult("P"), enqueue, absorbedHop)
	if end, abs := ClaudeHopEnd("s1", tr, "P"); end != HopEnded || !abs {
		t.Fatalf("absorbed end: %v %v", end, abs)
	}
}

func TestCancelledHopRefusals(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	waiting := writeTranscript(t, ownerTurn("P"), enqueue)
	if CancelledHopRefuses("s1", waiting, "Q") {
		t.Fatal("refused before any cancel")
	}
	_ = MarkTypedHopCancelled("s1", "req-1")
	if CancelledHopRefuses("s1", waiting, "P") {
		t.Fatal("the owner's running turn (already in the transcript) was refused")
	}
	if !CancelledHopRefuses("s1", waiting, "Q") || !CancelledHopRefuses("s1", waiting, "") {
		t.Fatal("a turn not yet in the transcript (maybe the hop's, just started) was let through")
	}
	if !CancelledHopRefuses("s1", filepath.Join(t.TempDir(), "unreadable"), "P") {
		t.Fatal("an unreadable transcript let a turn through")
	}
	running := writeTranscript(t, ownerTurn("P"), enqueue, dequeue, hopTurn("Q"))
	if !CancelledHopRefuses("s1", running, "Q") || CancelledHopRefuses("s1", running, "R") {
		t.Fatal("once proven, only the hop's turn is refused")
	}
}

// Claude can merge several queued prompts into one turn: an entry holding more than the hop's own text answers
// the owner too, so it counts as absorbed and its reply is never sent on.
func TestMergedQueuedPromptsCountAsAbsorbed(t *testing.T) {
	merged := `{"type":"user","promptId":"Q","message":{"role":"user","content":"summarise my notes\n` + hopText + `"}}`
	tr := writeTranscript(t, ownerTurn("P"), enqueue, dequeue, merged)
	if h := transcriptHop(tr, "req-1", hopPrompt); h.Turn != "Q" || !h.Absorbed {
		t.Fatalf("merged entry: %+v", h)
	}
	if h := transcriptHop(writeTranscript(t, ownerTurn("P"), hopTurn("Q")), "req-1", ""); h.Turn != "Q" || h.Absorbed {
		t.Fatal("with the hop's text unknown (its submit record lost), its own turn counted as absorbed")
	}
}

func TestOverlongLinesAreSkippedUnlessTheHops(t *testing.T) {
	old := maxTranscriptLine
	maxTranscriptLine = 160
	defer func() { maxTranscriptLine = old }()
	big := `{"type":"user","promptId":"P","message":{"role":"user","content":[{"type":"tool_result","content":"` + strings.Repeat("x", 300) + `"}]}}`
	if id, known := TranscriptHopTurn(writeTranscript(t, ownerTurn("P"), big, hopTurn("Q")), "req-1"); id != "Q" || !known {
		t.Fatalf("a long tool result stopped the proof: (%q, %v)", id, known)
	}
	if id, known := TranscriptHopTurn(writeTranscript(t, ownerTurn("P"), `{"pad":"`+strings.Repeat("y", 200)+`",`+hopTurn("Q")[1:], enqueue), "req-1"); id != "" || !known {
		t.Fatalf("an overlong line naming the hop proved (or stalled) it: (%q, %v)", id, known)
	}
}

func TestHopLeavingTheQueueIsTextAgain(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	tr := writeTranscript(t, ownerTurn("P"), enqueue)
	ClaudeHopSubmitted("s1", hopPrompt, tr)
	if !TypedGuardSubmittedNow("s1") || HopLeftQueue("s1") {
		t.Fatal("a queued hop is submitted")
	}
	if err := os.WriteFile(tr, []byte(strings.Join([]string{ownerTurn("P"), enqueue, removedHop}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The daemon's stuck watch refreshes from the transcript its prompt hook recorded.
	if TypedGuardSubmittedNow("s1") || !HopLeftQueue("s1") {
		t.Fatal("a hop taken out of the queue still counts as submitted")
	}
	// Sent again: submitted once more, and queued again.
	ClaudeHopSubmitted("s1", hopPrompt, tr)
	_ = os.WriteFile(tr, []byte(strings.Join([]string{ownerTurn("P"), enqueue, removedHop, enqueue}, "\n")+"\n"), 0o600)
	if !TypedGuardSubmittedNow("s1") || HopLeftQueue("s1") {
		t.Fatal("a hop sent again is not submitted")
	}
}

func TestStaleHopPrompt(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if StaleHopPrompt("s1", "plain owner prompt") {
		t.Fatal("an owner prompt is stale")
	}
	if !StaleHopPrompt("s1", hopPrompt) {
		t.Fatal("a task header with no guard was let through")
	}
	if StaleHopPrompt("s1", "see this log:\n"+hopPrompt) {
		t.Fatal("an owner prompt quoting a header further in was refused")
	}
	_ = BeginTypedGuard("s1", "req-1", 123)
	if StaleHopPrompt("s1", hopPrompt) {
		t.Fatal("the active hop's own prompt is stale")
	}
	_ = BeginTypedGuard("s1", "req-2", 123)
	if !StaleHopPrompt("s1", hopPrompt) {
		t.Fatal("an ended hop's prompt was let through while another hop is active")
	}
}

func TestCancelNeverInterruptsAnAbsorbedTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	ClaudeHopProven("s1", writeTranscript(t, ownerTurn("P"), toolResult("P"), enqueue, absorbedHop))
	if TypedGuardPromptID("s1") != "P" || typedTurnStarted("s1", "req-1") {
		t.Fatal("an absorbed hop's turn (the owner's) counted as the hop's own, to be interrupted")
	}
	_ = BeginQueuedTypedGuard("s1", "req-2", 123)
	ClaudeHopSubmitted("s1", strings.ReplaceAll(hopPrompt, "req-1", "req-2"), "")
	ClaudeHopProven("s1", writeTranscript(t, ownerTurn("P"), enqueue, dequeue, strings.ReplaceAll(hopTurn("Q"), "req-1", "req-2")))
	if !typedTurnStarted("s1", "req-2") {
		t.Fatal("a hop running as its own turn is not interrupted")
	}
}

func TestHopStateNeverRewritesTheMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	marker, _ := terminalGuardPath("s1", "active")
	before, _ := os.ReadFile(marker)
	ClaudeHopSubmitted("s1", hopPrompt, "")
	_ = MarkTypedHopCancelled("s1", "req-1")
	ClaudeHopProven("s1", writeTranscript(t, ownerTurn("P"), enqueue, dequeue, hopTurn("Q")))
	if after, _ := os.ReadFile(marker); string(after) != string(before) {
		t.Fatalf("the marker was rewritten: %s", after)
	}
	if !TypedHopCancelled("s1") || TypedGuardPromptID("s1") != "Q" {
		t.Fatal("state not recorded")
	}
	if err := EndTypedGuard("s1", "req-1"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range hopFileKinds("req-1") {
		if p, _ := terminalGuardPath("s1", kind); fileExists(p) {
			t.Fatalf("%s left behind", kind)
		}
	}
	// State written for req-1 after it ended never applies to the next hop, and is cleared when it begins.
	_ = writeHopBind(hopBind{Session: "s1", Request: "req-1", PromptID: "Q"})
	_ = writeGuardJSON("s1", hopSubmitKind("req-1"), hopSubmit{Session: "s1", Request: "req-1", Submitted: true})
	_ = MarkTypedHopCancelled("s1", "req-1")
	_ = BeginTypedGuard("s1", "req-2", 123)
	if TypedGuardPromptID("s1") != "" || TypedHopCancelled("s1") || TypedGuardSubmitted("s1") {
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

// A hop submitted behind a running turn (or put back into the input from Claude's queue) is not "never started":
// the stuck watch must not give it up while its text may still run.
func TestTypedStuckCountsASubmittedHop(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	ClaudeHopSubmitted("s1", hopPrompt, "")
	rt := &Runtime{}
	w := typedStuckWatch{idleSince: time.Now().Add(-time.Hour)}
	if r := rt.typedStuck(&w, "req-1", "s1", "│ ❯  │", true); r != "" {
		t.Fatalf("a submitted hop was given up: %s", r)
	}
}

// A hop Claude took out of its queue unrun is text again: the stuck watch gives it up once the window idles.
func TestTypedStuckGivesUpAHopThatLeftTheQueue(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	tr := writeTranscript(t, ownerTurn("P"), enqueue)
	ClaudeHopSubmitted("s1", hopPrompt, tr)
	_ = os.WriteFile(tr, []byte(strings.Join([]string{ownerTurn("P"), enqueue, removedHop}, "\n")+"\n"), 0o600)
	rt := &Runtime{}
	w := typedStuckWatch{idleSince: time.Now().Add(-time.Hour)}
	if r := rt.typedStuck(&w, "req-1", "s1", "│ ❯  │", true); r == "" {
		t.Fatal("a hop out of the queue, in an idle window, was never given up")
	}
}

// The daemon stopping (or the watch's deadline) never drops a cancelled Claude hop's marker: still queued, it
// would run unguarded, since no prompt hook fires when Claude dequeues it.
func TestCancelWatchKeepsACancelledMarkerWhenStopped(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	_ = MarkTypedHopCancelled("s1", "req-1")
	(&Runtime{}).interruptTypedTurn(ctx, Deps{}, "s1", "req-1", "", "")
	if TypedGuardRequest("s1") != "req-1" || !TypedHopCancelled("s1") {
		t.Fatal("the cancelled hop's marker went when the watch stopped")
	}
	_ = BeginQueuedTypedGuard("s2", "req-2", 123) // not a cancelled Claude hop (Codex): released as before
	(&Runtime{}).interruptTypedTurn(ctx, Deps{}, "s2", "req-2", "", "")
	if TypedGuardRequest("s2") != "" {
		t.Fatal("a marker with no cancel record was kept")
	}
}

// A new hop never replaces a cancelled one's marker: it would drop the cancel record.
func TestNewHopWaitsForACancelledOne(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	_ = MarkTypedHopCancelled("s1", "req-1")
	if err := BeginQueuedTypedGuard("s1", "req-2", 123); err == nil || TypedGuardRequest("s1") != "req-1" || !TypedHopCancelled("s1") {
		t.Fatalf("a new hop replaced the cancelled one: %v", err)
	}
	if err := BeginQueuedTypedGuard("s1", "req-1", 123); err != nil {
		t.Fatalf("the same hop again: %v", err)
	}
}

// The submit record and the proof are separate files with one writer each: a hook proving (or scanning) while the
// prompt hook records the submit never loses it.
func TestSubmitAndProofNeverOverwriteEachOther(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	tr := writeTranscript(t, ownerTurn("P"), toolResult("P"))
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); ClaudeHopProven("s1", tr) }()
		go func() { defer wg.Done(); ClaudeHopSubmitted("s1", hopPrompt, tr) }()
	}
	wg.Wait()
	if sub := readHopSubmit("s1", "req-1"); !sub.Submitted || sub.Prompt != hopPrompt || sub.Transcript != tr {
		t.Fatalf("submit record lost: %+v", sub)
	}
}

// Each check reads only what was added to the transcript; a rewritten (shorter) file is read again from the start.
func TestTranscriptScanIsIncremental(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	padded := enqueue + strings.Repeat(" ", 20)
	tr := writeTranscript(t, ownerTurn("P"), toolResult("P"), padded)
	ClaudeHopSubmitted("s1", hopPrompt, tr)
	if HopLeftQueue("s1") {
		t.Fatal("queued hop left")
	}
	info, _ := os.Stat(tr)
	if st := readHopScan("s1", "req-1"); st.Offset != info.Size() || st.Current != "P" || !st.seen("P") {
		t.Fatalf("scan state %+v (size %d)", st, info.Size())
	}
	// Bytes before the offset are never read again: rewritten there into another turn running the hop, they
	// change nothing (read again, they would prove turn Z).
	data, _ := os.ReadFile(tr)
	i := strings.Index(string(data), padded)
	other := hopTurn("Z")
	copy(data[i:], []byte(other+strings.Repeat(" ", len(padded)-len(other))))
	_ = os.WriteFile(tr, append(data, []byte(strings.Join([]string{dequeue, hopTurn("Q")}, "\n")+"\n")...), 0o600)
	if ClaudeHopProven("s1", "") != "Q" {
		t.Fatal("the hop's turn appended later was not proven from the recorded offset")
	}
	_ = BeginQueuedTypedGuard("s1", "req-2", 123)
	short := strings.ReplaceAll
	tr2 := writeTranscript(t, ownerTurn("P"))
	_ = writeGuardJSON("s1", hopScanKind("req-2"), hopScan{Session: "s1", Request: "req-2", Path: tr2, Offset: 1 << 20})
	_ = os.WriteFile(tr2, []byte(strings.Join([]string{ownerTurn("P"), enqueue, short(hopTurn("Q"), "req-1", "req-2")}, "\n")+"\n"), 0o600)
	if ClaudeHopProven("s1", tr2) != "Q" {
		t.Fatal("a file shorter than the recorded offset was not read again from the start")
	}
}

// A popAll joins every prompt it puts back; the hop's header begins one of its lines. Sent again after it, the hop
// is submitted, even before its new enqueue is logged.
func TestPopAllAndASendAfterIt(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", 123)
	popBoth := `{"type":"queue-operation","operation":"popAll","timestamp":"2000-01-01T00:00:00Z","content":"my own\n` + hopText + `"}`
	tr := writeTranscript(t, ownerTurn("P"), enqueue, popBoth)
	_ = writeGuardJSON("s1", hopSubmitKind("req-1"), hopSubmit{Session: "s1", Request: "req-1", Submitted: true, Prompt: hopPrompt, Transcript: tr, At: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)})
	if !HopLeftQueue("s1") || TypedGuardSubmittedNow("s1") {
		t.Fatal("a popAll holding the hop did not put it back")
	}
	_ = writeGuardJSON("s1", hopSubmitKind("req-1"), hopSubmit{Session: "s1", Request: "req-1", Submitted: true, Transcript: tr, At: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)})
	_ = os.Remove(func() string { p, _ := terminalGuardPath("s1", hopScanKind("req-1")); return p }())
	if !HopLeftQueue("s1") {
		t.Fatal("with its text unrecorded, a popAll holding the hop on a later line did not put it back")
	}
	ClaudeHopSubmitted("s1", hopPrompt, tr) // sent again now, after the popAll
	if HopLeftQueue("s1") || !TypedGuardSubmittedNow("s1") {
		t.Fatal("a hop sent again after a popAll still counts as put back")
	}
}

// A hop in Claude's queue counts as submitted even when its prompt hook's record was lost.
func TestEnqueuedHopIsSubmittedWithoutItsRecord(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginTypedGuard("s1", "req-1", 123)
	ClaudeHopProven("s1", writeTranscript(t, ownerTurn("P"), enqueue))
	if !TypedGuardSubmitted("s1") {
		t.Fatal("an enqueued hop is not submitted")
	}
}

// A proof that can't be stored never moves the read position past the hop's entry.
func TestScanPositionNeverPassesAnUnstoredProof(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	_ = BeginTypedGuard("s1", "req-1", 123)
	tr := writeTranscript(t, ownerTurn("P"), hopTurn("Q"))
	bind, _ := terminalGuardPath("s1", hopBindKind("req-1"))
	if err := os.MkdirAll(bind, 0o700); err != nil { // a directory where the proof goes: its write fails
		t.Fatal(err)
	}
	if ClaudeHopProven("s1", tr) != "" {
		t.Fatal("proven without a stored proof")
	}
	if st := readHopScan("s1", "req-1"); st.Offset != 0 {
		t.Fatalf("the read position moved past the unstored proof: %d", st.Offset)
	}
	_ = os.Remove(bind)
	if ClaudeHopProven("s1", tr) != "Q" {
		t.Fatal("the proof was lost")
	}
}

func TestMergedDetectionWithoutTheRecord(t *testing.T) {
	wrapped := "\n\n<pasted_content id=\"ab\">\n" + hopPrompt + "\n</pasted_content id=\"ab\">\n"
	if mergedHop(wrapped, "") || !mergedHop(wrapped+"and my own work", "") {
		t.Fatal("pasted-prompt merge check")
	}
	if !hopIn("my own work\n"+wrapped, "req-1", wrapped) || hopIn("my own work\n"+wrapped, "req-1", "") {
		t.Fatal("a merged entry is found only through the recorded prompt")
	}
}

func TestCancelledHopSettles(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	me := os.Getpid()
	_ = BeginQueuedTypedGuard("s1", "req-1", me)
	tr := writeTranscript(t, ownerTurn("P"), enqueue)
	ClaudeHopSubmitted("s1", hopPrompt, tr)
	_ = MarkTypedHopCancelled("s1", "req-1")
	if SettleCancelledHop("s1", me, false) || SettleCancelledHop("s1", me, true) {
		t.Fatal("a cancelled hop still queued in a live window was let go")
	}
	if !SettleCancelledHop("s1", me+1, false) || TypedGuardRequest("s1") != "" {
		t.Fatal("a cancelled hop of another Claude process (resumed elsewhere) was kept")
	}
	_ = BeginTypedGuard("s1", "req-1", me)
	_ = MarkTypedHopCancelled("s1", "req-1")
	if !SettleCancelledHop("s1", me, true) {
		t.Fatal("a cancelled hop never submitted, in an idle window, was kept")
	}
}

func TestHopMayStillRun(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", os.Getpid())
	if HopMayStillRun("s1") {
		t.Fatal("unsubmitted")
	}
	ClaudeHopSubmitted("s1", hopPrompt, writeTranscript(t, ownerTurn("P"), enqueue))
	if !HopMayStillRun("s1") {
		t.Fatal("a queued hop in a live window may still run")
	}
}

// A new hop settles a cancelled one that can no longer run: here, the session now runs in another Claude process.
func TestNewHopSettlesACancelledOneOfAnotherProcess(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_ = BeginQueuedTypedGuard("s1", "req-1", os.Getpid())
	ClaudeHopSubmitted("s1", hopPrompt, writeTranscript(t, ownerTurn("P"), enqueue))
	_ = MarkTypedHopCancelled("s1", "req-1")
	if err := BeginQueuedTypedGuard("s1", "req-2", os.Getpid()); err == nil {
		t.Fatal("replaced a cancelled hop still queued in the same live process")
	}
	if err := BeginQueuedTypedGuard("s1", "req-2", os.Getpid()+1); err != nil || TypedGuardRequest("s1") != "req-2" {
		t.Fatalf("a cancelled hop of a process no longer the session's blocked the next: %v", err)
	}
}
