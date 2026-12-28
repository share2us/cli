// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// Every zellij action gives up after 1 s and exits non-zero, but the queued paste still lands (zellij v0.46.1,
// route.rs ACTION_COMPLETION_TIMEOUT). These tests model that and check that a prompt is never typed twice and
// never merged with the owner's draft.

func pastedSnapshot(z *fakeZellij) []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return slices.Clone(z.pasted)
}

func fastPasteError(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldP, oldS, oldR := injectHoldPoll, draftStaleAfter, unverifiedRecheck
	injectHoldPoll, draftStaleAfter, unverifiedRecheck = time.Millisecond, 0, []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
	oldE := pasteErrSettle
	pasteErrSettle = 20 * time.Millisecond
	t.Cleanup(func() { injectHoldPoll, draftStaleAfter, unverifiedRecheck, pasteErrSettle = oldP, oldS, oldR, oldE })
}

// The paste reports an error but landed: it is submitted once, never pasted again, and the owner's draft is
// typed back only after Enter (not into the prompt).
func TestPasteErrorThatLandedIsSubmittedOnce(t *testing.T) {
	fastPasteError(t)
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: "my half-written draft"}
	z.pasteErrs = 1
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-perr", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "running", "Delivered")
	waitFor(t, func() bool { return len(pastedSnapshot(z)) >= 2 })
	pasted := pastedSnapshot(z)
	if len(pasted) != 2 || pasted[1] != "my half-written draft" {
		t.Fatalf("pasted %q, want the prompt once, then the draft typed back", pasted)
	}
	if z.enters() != 1 {
		t.Fatalf("enter=%d, want the prompt submitted once", z.enters())
	}
	waitFor(t, func() bool { return stashedDrafts(t) == 0 })
}

// The paste reports an error and never arrived: the draft is typed back into the empty input, and the
// prompt goes back to the wait and is delivered later, once.
func TestPasteErrorThatNeverLandedGoesBackToTheWait(t *testing.T) {
	fastPasteError(t)
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: "my half-written draft"}
	z.pasteErrs, z.pasteErrLost = 1, true
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-plost", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "running", "Delivered")
	waitFor(t, func() bool { return len(pastedSnapshot(z)) >= 3 })
	pasted := pastedSnapshot(z)
	// The lost paste is not recorded: the draft back, then the prompt, then the draft back again.
	if len(pasted) != 3 || pasted[0] != "my half-written draft" || pasted[2] != "my half-written draft" || pasted[1] == pasted[0] {
		t.Fatalf("pasted %q, want draft, prompt, draft", pasted)
	}
	if z.enters() != 1 {
		t.Fatalf("enter=%d, want the prompt submitted once", z.enters())
	}
}

// An owner-approved command whose paste reports an error but landed still runs, once; it is never typed twice.
func TestRunPasteErrorThatLandedRunsOnce(t *testing.T) {
	runtime, f, z := runHarness(t, "", clicore.ApprovalState{ID: "r-1", Kind: "run", Status: "approved"})
	z.pasteErrs = 1
	runtime.approvals().mu.Lock()
	runtime.approvals().headless = map[string]string{"win-1": "req-9"}
	runtime.approvals().mu.Unlock()
	suggest(t, runtime, "echo hi")
	waitIdle(t, runtime)
	if pasted := pastedSnapshot(z.fakeZellij); len(pasted) != 1 || pasted[0] != "! echo hi" || z.enters() != 1 {
		t.Fatalf("typed %v, enter=%d", pasted, z.enters())
	}
	waitForReport(t, &f.fakeAgentClient, "done", "")
	z.mu.Lock()
	defer z.mu.Unlock()
	if !z.scrolledBeforePaste {
		t.Fatal("the command was typed without first scrolling the pane to its live screen")
	}
}

// The pane is scrolled to its live screen before the input is judged: while the owner has it scrolled up,
// zellij holds back Claude's output and dump-screen shows old rows.
func TestDeliveryScrollsThePaneToItsLiveScreenFirst(t *testing.T) {
	fastPasteError(t)
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-scroll", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "running", "Delivered")
	z.mu.Lock()
	ok := z.scrolledBeforePaste
	z.mu.Unlock()
	if !ok {
		t.Fatal("the prompt was typed without first scrolling the pane to its live screen")
	}
}

// Esc goes only to a pane that is still there and not exited or held: zellij's send-keys exits 0 for a pane that is gone, and on a held
// command pane Esc drops to a shell.
func TestEscapeOnlyReachesALiveClaudePane(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for name, change := range map[string]func(p *zellijPaneInfo){
		"live":       func(*zellijPaneInfo) {},
		"gone":       func(p *zellijPaneInfo) { p.ID = 99 },
		"held":       func(p *zellijPaneInfo) { p.Held = true },
		"exited":     func(p *zellijPaneInfo) { p.Exited = true },
		"a shell":    func(p *zellijPaneInfo) { p.Command = "zsh" },
		"unlisted":   func(*zellijPaneInfo) {},                   // list-panes fails (zellij's 1 s timeout): Esc is still sent
		"no command": func(p *zellijPaneInfo) { p.Command = "" }, // zellij's 100 ms command lookup timed out
		"codex":      func(p *zellijPaneInfo) { p.Command = "codex" },
		"npm codex":  func(p *zellijPaneInfo) { p.Command = "node /usr/lib/node_modules/@openai/codex/bin/codex.js" },
	} {
		runtime, z, _ := typedRuntime(t)
		change(&z.panes["renamed"][0])
		session := "renamed"
		if name == "unlisted" {
			session = "no-such-listing"
		}
		runtime.pressEscape(context.Background(), "win-1", session, "4")
		want := 0
		if name != "gone" && name != "held" && name != "exited" {
			want = 1 // what runs in the pane is not checked: only gone, exited or held panes are refused
		}
		if n := escapes(z); n != want {
			t.Errorf("%s pane: %d Esc sent, want %d", name, n, want)
		}
	}
}

// A paste that reported an error and shows up late (Claude draws it after a couple of reads) is not taken as
// "never arrived" on the first empty read: it is not typed again, the draft is not typed into it, and it is
// submitted once.
func TestLatePasteAfterAnErrorIsNotTypedTwice(t *testing.T) {
	fastPasteError(t)
	pasteErrSettle = 200 * time.Millisecond
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: "my half-written draft"}
	z.pasteErrs, z.pasteLate = 1, 2
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-late", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "running", "Delivered")
	waitFor(t, func() bool { return len(pastedSnapshot(z)) >= 2 })
	time.Sleep(50 * time.Millisecond) // a second paste of the prompt would show up here
	pasted := pastedSnapshot(z)
	if len(pasted) != 2 || pasted[1] != "my half-written draft" {
		t.Fatalf("pasted %q, want the prompt once, then the draft typed back after it", pasted)
	}
	if z.enters() != 1 {
		t.Fatalf("enter=%d, want the prompt submitted once", z.enters())
	}
}

// A paste error on a pane that is gone is a real failure: once two reads in a row show the pane gone, the
// guard is released and the prompt goes back to the wait instead of being watched until it expires.
func TestPasteErrorOnAGonePaneGoesBackToTheWait(t *testing.T) {
	fastPasteError(t)
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{}
	z.pasteErrs, z.pasteErrLost = 1, true
	gone := false
	z.onPasteErr = func() { z.mu.Lock(); defer z.mu.Unlock(); z.panes["renamed"] = nil; gone = true }
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-gone", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitFor(t, func() bool { z.mu.Lock(); defer z.mu.Unlock(); return gone })
	waitFor(t, func() bool { return TypedGuardRequest("win-1") == "" })
	cancel()
	waitIdle(t, runtime)
}

// A renamed tab, or zellij leaving out a pane's command or cwd under load, is not "the pane is gone".
func TestPaneLookupGapsAreNotAGonePane(t *testing.T) {
	was := resolvedZellijPane{Session: "s", Pane: "4", TabName: "old"}
	if paneMovedOrGone(was, resolvedZellijPane{Session: "s", Pane: "4", TabName: "new"}, nil) {
		t.Fatal("a renamed tab counted as a gone pane")
	}
	if !paneMovedOrGone(was, resolvedZellijPane{Session: "s", Pane: "5"}, nil) {
		t.Fatal("another pane did not count as moved")
	}
	dir := t.TempDir()
	binding := Binding{SessionID: "session-1", Project: dir, Tool: "claude", Zellij: &ZellijPane{Session: "s", Pane: "4"}}
	session := DiscoveredSession{SessionID: "session-1", Project: dir, Tool: "claude", PID: 123, Live: true}
	process := func(int) *ZellijPane { return &ZellijPane{Session: "s", Pane: "4"} }
	for name, c := range map[string]struct {
		pane zellijPaneInfo
		gone bool
	}{
		"command left out":     {zellijPaneInfo{ID: 4, CWD: dir}, false},
		"cwd left out":         {zellijPaneInfo{ID: 4, Command: "claude"}, false},
		"held, no cwd":         {zellijPaneInfo{ID: 4, Command: "claude", Held: true}, true},
		"exited, no cwd":       {zellijPaneInfo{ID: 4, Command: "claude", Exited: true}, true},
		"a shell, no cwd":      {zellijPaneInfo{ID: 4, Command: "zsh"}, true},
		"elsewhere, all shown": {zellijPaneInfo{ID: 4, CWD: "/elsewhere", Command: "claude"}, true},
	} {
		z := &fakeZellij{sessions: []string{"s"}, panes: map[string][]zellijPaneInfo{"s": {c.pane}}}
		_, err := resolveZellijPaneWith(context.Background(), z, binding, session, process)
		if err == nil || paneShownGone(err) != c.gone {
			t.Errorf("%s: err=%v, shown gone=%v, want %v", name, err, paneShownGone(err), c.gone)
		}
	}
}

// A prompt waiting behind a running turn does not scroll the owner's pane on every poll: the pane is scrolled
// only once Share2Us has decided to type.
func TestWaitingPromptDoesNotScrollThePane(t *testing.T) {
	fastPasteError(t)
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{busy: true}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-wait", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	time.Sleep(50 * time.Millisecond) // many hold polls at 1 ms
	cancel()
	waitIdle(t, runtime)
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.scrolls != 0 || len(z.pasted) != 0 {
		t.Fatalf("scrolled %d times and typed %q while a turn ran", z.scrolls, z.pasted)
	}
}

// zellij too busy to answer list-sessions after a paste error is not "the pane is gone": the paste may still
// land, so it is watched, submitted once, and the draft comes back only after it.
func TestPasteErrorWithZellijBusyIsWatchedNotRetried(t *testing.T) {
	fastPasteError(t)
	unverifiedRecheck = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: "my half-written draft"}
	z.pasteErrs = 1
	z.onPasteErr = func() {
		z.mu.Lock()
		z.sessionsErr = errors.New("zellij: action timed out")
		z.mu.Unlock()
		go func() {
			time.Sleep(40 * time.Millisecond)
			z.mu.Lock()
			z.sessionsErr = nil
			z.mu.Unlock()
		}()
	}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 32)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-busy", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "running", "Delivered")
	waitFor(t, func() bool { return len(pastedSnapshot(z)) >= 2 })
	time.Sleep(30 * time.Millisecond)
	if pasted := pastedSnapshot(z); len(pasted) != 2 || pasted[1] != "my half-written draft" {
		t.Fatalf("pasted %q, want the prompt once, then the draft typed back after it", pasted)
	}
	if z.enters() != 1 {
		t.Fatalf("enter=%d, want the prompt submitted once", z.enters())
	}
}

// A "turn running" screen that never changes (a pane the owner scrolled up, which zellij stops updating) is
// checked on the live screen, at most once per frozenBusyAfter; the prompt is then delivered.
func TestFrozenBusyScreenIsCheckedOnTheLiveScreen(t *testing.T) {
	fastPasteError(t)
	old := frozenBusyAfter
	frozenBusyAfter = 20 * time.Millisecond
	t.Cleanup(func() { frozenBusyAfter = old })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{busy: true}
	z.onScroll = func() { z.live.busy = false } // the live screen: the turn ended long ago
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-frozen", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitForReport(t, c, "running", "Delivered")
	if z.enters() != 1 {
		t.Fatalf("enter=%d", z.enters())
	}
}

// Every set-aside draft gets a file of its own, so a later one (from this hop or another in the window) can
// never overwrite one the owner may be told about.
func TestEachSetAsideDraftHasItsOwnFile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	first, err := saveDraftStash("win-1", "first draft")
	if err != nil {
		t.Fatal(err)
	}
	second, err := saveDraftStash("win-1", "second draft")
	if err != nil {
		t.Fatal(err)
	}
	if first.file == second.file {
		t.Fatalf("both drafts went to %s", first.file)
	}
	if b, err := os.ReadFile(first.file); err != nil || string(b) != "first draft" {
		t.Fatalf("first draft at %s = %q, %v", first.file, b, err)
	}
	if fi, err := os.Stat(first.file); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("first draft file mode = %v, %v", fi, err)
	}
}

// stashedDrafts counts the set-aside draft files still kept.
func stashedDrafts(t *testing.T) int {
	t.Helper()
	entries, _ := os.ReadDir(draftStashDir())
	return len(entries)
}

// A prompt refused by a late check (here: its sender cancelled it) does not scroll the owner's pane: the
// pane is scrolled only once every check has passed.
func TestRefusedPromptDoesNotScrollThePane(t *testing.T) {
	fastPasteError(t)
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{}
	c := &flipClient{fakeAgentClient: fakeAgentClient{reportNotify: make(chan struct{}, 64)}}
	c.cancel.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-refused", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	time.Sleep(50 * time.Millisecond)
	cancel()
	waitIdle(t, runtime)
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.scrolls != 0 || len(z.pasted) != 0 {
		t.Fatalf("scrolled %d times and typed %q for a cancelled prompt", z.scrolls, z.pasted)
	}
}

// An approved command whose paste reported an error and arrives only after the usual 1 s check is still found
// and run once, not cleared too early and left behind in the owner's input.
func TestRunLatePasteAfterAnErrorRunsOnce(t *testing.T) {
	runtime, f, z := runHarness(t, "", clicore.ApprovalState{ID: "r-1", Kind: "run", Status: "approved"})
	z.pasteErrs, z.pasteLate = 1, 60 // about 1.5 s of reads: after the first pasteVerifyWindow
	runtime.approvals().mu.Lock()
	runtime.approvals().headless = map[string]string{"win-1": "req-9"}
	runtime.approvals().mu.Unlock()
	suggest(t, runtime, "echo hi")
	waitIdle(t, runtime)
	if pasted := pastedSnapshot(z.fakeZellij); len(pasted) != 1 || z.enters() != 1 {
		t.Fatalf("typed %v, enter=%d, want it found late and run once", pasted, z.enters())
	}
	waitForReport(t, &f.fakeAgentClient, "done", "")
}

// The screen read after scrolling must pass the same checks: Claude's own input UI (divider and footer), no
// turn, no dialog, the same input.
func TestLiveScreenMustPassTheSameChecks(t *testing.T) {
	pane := resolvedZellijPane{Session: "s", Pane: "4"}
	idle := claudeFixture("│ ❯  │")
	for name, c := range map[string]struct {
		live       string
		judged     string
		suggestion bool
		want       bool
	}{
		"same idle":               {idle, idle, false, true},
		"no Claude footer":        {"│ ❯  │", idle, false, false},
		"turn running":            {claudeFixture("│ ❯  │\nesc to interrupt"), idle, false, false},
		"text appeared":           {claudeFixture("│ ❯ hello │"), idle, false, false},
		"same draft":              {claudeFixture("│ ❯ draft │"), claudeFixture("│ ❯ draft │"), false, true},
		"draft gone":              {idle, claudeFixture("│ ❯ draft │"), false, false},
		"suggestion gone":         {idle, claudeFixture("│ ❯ ! ip │"), true, true},
		"suggestion now owner's?": {claudeFixture("│ ❯ other │"), claudeFixture("│ ❯ ! ip │"), true, false},
	} {
		z := &fakeZellij{screens: []string{c.live}, scrollReadsNext: true}
		if got := liveScreenAgrees(context.Background(), z, pane, c.judged, c.suggestion); got != c.want {
			t.Errorf("%s: agrees=%v, want %v", name, got, c.want)
		}
	}
}

// After a run's paste error and the wait, only our command (or its start) is cleared; text the owner typed in
// the meantime is left alone.
func TestRunPasteErrorClearsOnlyOurCommand(t *testing.T) {
	for name, c := range map[string]struct {
		input   string
		cleared bool
	}{
		"owner's text":     {"my own note", false},
		"our command":      {"! echo hi", true},
		"start of it":      {"! ech", true},
		"empty":            {"", false},
		"ours plus theirs": {"! echo hi and more", false},
	} {
		_, _, z := runHarness(t, c.input, clicore.ApprovalState{})
		clearOnlyOurCommand(context.Background(), z, resolvedZellijPane{Session: "renamed", Pane: "4"}, "echo hi")
		z.mu.Lock()
		got := z.live.text
		z.mu.Unlock()
		if cleared := got == "" && c.input != ""; cleared != c.cleared {
			t.Errorf("%s: input now %q, cleared=%v, want %v", name, got, cleared, c.cleared)
		}
	}
}

// A ghost suggestion is probed (a key typed and removed) only once every other check has passed: a prompt held
// back by another check (here: an earlier hop in this window is still open) neither probes nor scrolls.
func TestHeldBackPromptDoesNotProbeTheSuggestion(t *testing.T) {
	fastPasteError(t)
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: "! ip -4 addr"} // stable text: a suggestion candidate on every look
	if _, _, ok := runtime.hub().beginTypedForProcess("win-1", ChannelDelivery{RequestID: "req-earlier"}, 123); !ok {
		t.Fatal("could not open the earlier hop")
	}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-held", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	time.Sleep(50 * time.Millisecond)
	cancel()
	waitIdle(t, runtime)
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.scrolls != 0 || len(z.keys) != 0 {
		t.Fatalf("scrolled %d times and sent keys %v for a held-back prompt", z.scrolls, z.keys)
	}
}

// A late refusal that types nothing (the probe found the owner's draft, not a suggestion) gives back its
// typed-delivery slot, so a waiting prompt cannot use up the hourly cap by looking at a draft.
func TestDraftProbeDoesNotUseATypedSlot(t *testing.T) {
	fastPasteError(t)
	old := draftStaleAfter
	draftStaleAfter = time.Hour // the draft is never set aside here
	t.Cleanup(func() { draftStaleAfter = old })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: "my draft"}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-probe", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	waitFor(t, func() bool { z.mu.Lock(); defer z.mu.Unlock(); return len(z.keys) >= 2 }) // probed: x, Backspace
	time.Sleep(30 * time.Millisecond)
	cancel()
	waitIdle(t, runtime)
	if n, reason, err := runtime.reserveTypedDelivery("win-1"); err != nil || reason != "" || n != 1 {
		t.Fatalf("typed counter = %d %q %v, want 1 (the probe must not use a slot)", n, reason, err)
	}
}

// A prompt held back while the owner's stale draft is in the input (here: an earlier hop in this window is
// still open) saves no draft file: it is saved only just before the input is cleared.
func TestHeldBackPromptLeavesNoDraftFiles(t *testing.T) {
	fastPasteError(t) // draftStaleAfter = 0: the draft is stale at once
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: "my draft"}
	runtime.typedBlockMu.Lock() // already probed: the owner's draft, not a suggestion
	runtime.inputSeen, runtime.draftKnown = map[string]string{"win-1": "my draft"}, map[string]string{"win-1": "my draft"}
	runtime.typedBlockMu.Unlock()
	if _, _, ok := runtime.hub().beginTypedForProcess("win-1", ChannelDelivery{RequestID: "req-earlier"}, 123); !ok {
		t.Fatal("could not open the earlier hop")
	}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, typedRunner(dir), keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-behind", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "ping"}))
	time.Sleep(50 * time.Millisecond) // many hold polls at 1 ms
	cancel()
	waitIdle(t, runtime)
	if n := stashedDrafts(t); n != 0 {
		t.Fatalf("%d draft files left behind by a held-back prompt", n)
	}
}
