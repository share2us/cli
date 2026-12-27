// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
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
	t.Cleanup(func() { injectHoldPoll, draftStaleAfter, unverifiedRecheck = oldP, oldS, oldR })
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
	waitFor(t, func() bool { _, err := os.Stat(draftStashPath("win-1")); return os.IsNotExist(err) })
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

// Esc goes only to a live Claude pane: zellij's send-keys exits 0 for a pane that is gone, and on a held
// command pane Esc drops to a shell.
func TestEscapeOnlyReachesALiveClaudePane(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for name, change := range map[string]func(p *zellijPaneInfo){
		"live":    func(*zellijPaneInfo) {},
		"gone":    func(p *zellijPaneInfo) { p.ID = 99 },
		"held":    func(p *zellijPaneInfo) { p.Held = true },
		"exited":  func(p *zellijPaneInfo) { p.Exited = true },
		"a shell": func(p *zellijPaneInfo) { p.Command = "zsh" },
	} {
		runtime, z, _ := typedRuntime(t)
		change(&z.panes["renamed"][0])
		runtime.pressEscape(context.Background(), "win-1", "renamed", "4")
		want := 0
		if name == "live" {
			want = 1
		}
		if n := escapes(z); n != want {
			t.Errorf("%s pane: %d Esc sent, want %d", name, n, want)
		}
	}
}
