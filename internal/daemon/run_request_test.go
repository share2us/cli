// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
)

type runFake struct {
	approvalsFake
	asked []clicore.RunRequest
	st    clicore.ApprovalState
	err   error
}

func (f *runFake) RequestRun(_ context.Context, in clicore.RunRequest) (string, string, bool, error) {
	if f.err != nil {
		return "", "", false, f.err
	}
	f.asked = append(f.asked, in)
	return "r-1", "https://portal.example/approvals/r-1/", true, nil
}
func (f *runFake) GetConsent(context.Context, string) (clicore.ApprovalState, error) {
	return f.st, nil
}

// runZellij shows Claude's input until Enter is pressed, then a screen with the command's output.
type runZellij struct {
	*fakeZellij
	after string
}

func (z *runZellij) Dump(ctx context.Context, s, p string) (string, error) {
	if z.enters() > 0 {
		return z.after, nil
	}
	if z.live != nil {
		z.mu.Lock()
		text := z.live.text
		z.mu.Unlock()
		// A pasted "! cmd" puts the real Claude into bash mode: "!" prompt, "! for shell mode" footer.
		if strings.HasPrefix(text, "! ") {
			rule := strings.Repeat("─", 50)
			return "● earlier output\n" + rule + "\n!\u00a0 " + strings.TrimPrefix(text, "! ") + "\n" + rule + "\n  ! for shell mode\n", nil
		}
	}
	return z.fakeZellij.Dump(ctx, s, p)
}

func fastRun(t *testing.T) {
	t.Helper()
	of, om, ob, or, os, osm, oi := runPollFirst, runPollMax, runBusyWindow, runBusyRetry, runScreenPoll, runScreenMax, runIdleFor
	runPollFirst, runPollMax, runBusyWindow, runBusyRetry, runScreenPoll, runScreenMax, runIdleFor =
		time.Millisecond, time.Millisecond, 40*time.Millisecond, 5*time.Millisecond, time.Millisecond, 100*time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() {
		runPollFirst, runPollMax, runBusyWindow, runBusyRetry, runScreenPoll, runScreenMax, runIdleFor = of, om, ob, or, os, osm, oi
	})
}

// runHarness binds win-1 in a zellij pane whose Claude input holds `input`.
func runHarness(t *testing.T, input string, state clicore.ApprovalState) (*Runtime, *runFake, *runZellij) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fastRun(t)
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{text: input}
	rz := &runZellij{fakeZellij: z, after: claudeFixture("! echo hi\n  ⎿  hi there\n\n│ ❯  │")}
	runtime.zellij = rz
	f := &runFake{st: state}
	f.reportNotify = make(chan struct{}, 32)
	runtime.setApprovalBridge(f, map[string]AgentRunner{"claude": typedRunner(dir)}, keyedDeps())
	return runtime, f, rz
}

func suggest(t *testing.T, runtime *Runtime, command string) daemonctl.Response {
	t.Helper()
	resp, ok := runtime.approvalControl(daemonctl.Request{Op: "run-request", Args: map[string]string{
		"session": "win-1", "command": command, "reason": "check it", "expires_minutes": "5",
	}})
	if !ok {
		t.Fatal("run-request not served")
	}
	return resp
}

func TestApprovedRunIsTypedOnceAndOnlyCompletionReported(t *testing.T) {
	runtime, f, z := runHarness(t, "", clicore.ApprovalState{ID: "r-1", Kind: "run", Status: "approved"})
	runtime.approvals().mu.Lock()
	runtime.approvals().headless = map[string]string{"win-1": "req-9"}
	runtime.approvals().mu.Unlock()
	resp := suggest(t, runtime, "echo hi")
	if !resp.OK || len(f.asked) != 1 || f.asked[0].Command != "echo hi" || f.asked[0].Reason != "check it" || f.asked[0].ExpiresMinutes != 5 {
		t.Fatalf("filed %+v %+v", resp, f.asked)
	}
	waitIdle(t, runtime)
	if len(z.pasted) != 1 || z.pasted[0] != "! echo hi" || z.enters() != 1 {
		t.Fatalf("typed %v, enter=%d", z.pasted, z.enters())
	}
	// A run is not a typed delivery: its own counter, the typed cap is untouched.
	if n, reason, err := runtime.reserveTypedDelivery("win-1"); err != nil || reason != "" || n != 1 {
		t.Fatalf("typed counter = %d %q %v, want 1 (runs must not count)", n, reason, err)
	}
	var done string
	for _, r := range f.reportsSnapshot() {
		if r[0] == "done" {
			done = r[1]
		}
	}
	if !strings.Contains(done, "its output is in your session") || strings.Contains(done, "hi there") {
		t.Fatalf("final report = %q (the screen text must not be forwarded)", done)
	}
	if TypedGuardRequest("win-1") != "" {
		t.Fatal("the guard was left open")
	}
	// The remembered command is gone: a second approval poll can never run it again.
	if _, ok := runtime.runs().take("r-1"); ok {
		t.Fatal("command kept in memory after it ran")
	}
}

// Mutation guard: only a row of kind "run" ever types anything. A consent or action row with
// the same id, even approved, must not.
func TestOnlyARunRowTypesAnything(t *testing.T) {
	for _, kind := range []string{"consent", "action", ""} {
		runtime, f, z := runHarness(t, "", clicore.ApprovalState{ID: "r-1", Kind: kind, Status: "approved"})
		suggest(t, runtime, "echo hi")
		waitIdle(t, runtime)
		if len(z.pasted) != 0 || z.enters() != 0 {
			t.Fatalf("kind %q typed %v enter=%d", kind, z.pasted, z.enters())
		}
		_ = f
	}
}

func TestDeniedOrExpiredRunTypesNothing(t *testing.T) {
	for _, status := range []string{"denied", "expired"} {
		runtime, f, z := runHarness(t, "", clicore.ApprovalState{ID: "r-1", Kind: "run", Status: status})
		suggest(t, runtime, "echo hi")
		waitIdle(t, runtime)
		if len(z.pasted) != 0 || z.enters() != 0 {
			t.Fatalf("%s typed %v", status, z.pasted)
		}
		if _, ok := runtime.runs().take("r-1"); ok {
			t.Fatalf("%s left the command in memory", status)
		}
		_ = f
	}
}

func TestBusyInputIsNeverTypedOverAndSenderIsTold(t *testing.T) {
	runtime, f, z := runHarness(t, "half-written owner draft", clicore.ApprovalState{ID: "r-1", Kind: "run", Status: "approved"})
	z.live.busy = false
	// The sender is the active request, so the report reaches it.
	runtime.approvals().mu.Lock()
	runtime.approvals().headless = map[string]string{"win-1": "req-9"}
	runtime.approvals().mu.Unlock()
	suggest(t, runtime, "echo hi")
	waitIdle(t, runtime)
	if len(z.pasted) != 0 || z.enters() != 0 {
		t.Fatalf("typed over a draft: %v", z.pasted)
	}
	waitForReport(t, &f.fakeAgentClient, "running", "the session is busy")
}

func TestRunRefusals(t *testing.T) {
	runtime, f, _ := runHarness(t, "", clicore.ApprovalState{Kind: "run", Status: "pending"})
	for name, cmd := range map[string]string{
		"secret":   "deploy AKIAIOSFODNN7EXAMPLE aws_secret_access_key=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"newline":  "ls\nrm -rf /",
		"carriage": "ls\rrm",
		"nul":      "ls\x00",
		"escape":   "ls \x1b[201~ rm",
		"empty":    "   ",
		"too long": strings.Repeat("a", 501),
	} {
		if resp := suggest(t, runtime, cmd); resp.Err == "" || len(f.asked) != 0 {
			t.Fatalf("%s: %+v, filed %d", name, resp, len(f.asked))
		}
	}
	// Unbound session.
	if resp, _ := runtime.approvalControl(daemonctl.Request{Op: "run-request", Args: map[string]string{"session": "nope", "command": "ls"}}); resp.Err == "" || len(f.asked) != 0 {
		t.Fatalf("unbound: %+v", resp)
	}
	// The API refusing (plan without the entitlement) is passed through and nothing is remembered.
	f.err = errors.New("terminal_not_in_plan")
	if resp := suggest(t, runtime, "ls"); !strings.Contains(resp.Err, "terminal_not_in_plan") {
		t.Fatalf("api refusal: %+v", resp)
	}
	if len(runtime.runs().pending) != 0 {
		t.Fatal("a refused suggestion was remembered")
	}
	waitIdle(t, runtime)
}

func TestRunHasItsOwnHourlyCap(t *testing.T) {
	path := t.TempDir() + "/u.json"
	now := time.Now()
	for i := 0; i < runHourlyCap; i++ {
		if _, reason, err := reserveUsageAt(path, "run:s", runHourlyCap, now); err != nil || reason != "" {
			t.Fatalf("run %d: %q %v", i, reason, err)
		}
	}
	if _, reason, _ := reserveUsageAt(path, "run:s", runHourlyCap, now); reason == "" {
		t.Fatal("11th run in an hour allowed")
	}
	if _, reason, _ := reserveTypedDeliveryAt(path, "s", now); reason != "" {
		t.Fatal("typed deliveries share the run counter")
	}
}

func TestSuggestRunPassesTheGuard(t *testing.T) {
	dir := t.TempDir()
	for cmd, want := range map[string]bool{
		`s2u agent suggest-run --cmd 'npm test' --why "tests"`: true,
		`share2us agent suggest-run --cmd 'ls -la'`:            true,
		`s2u agent suggest-run --cmd 'a' ; rm -rf /`:           false,
		`s2u agent suggest-run --cmd "$(whoami)"`:              false,
		`s2u agent suggest-run --cmd x | sh`:                   false,
		`s2u agent consent request --summary x`:                true, // unchanged
		`s2u agent send --to x --prompt y`:                     false,
		`echo s2u agent suggest-run`:                           false,
	} {
		deny, _ := HookDecision(dir, "Bash", map[string]any{"command": cmd}, true)
		if deny == want {
			t.Errorf("%q: denied=%v, want allowed=%v", cmd, deny, want)
		}
	}
	if deny, _ := HookDecision(dir, "mcp__"+ChannelServerName+"__suggest_run", map[string]any{}, true); deny {
		t.Error("the suggest_run tool was refused")
	}
	if deny, why := HookDecision(dir, "Bash", map[string]any{"command": "make build"}, true); !deny || !strings.Contains(why, "s2u agent suggest-run") {
		t.Errorf("refusal should point at suggest-run: %v %q", deny, why)
	}
}

func TestRunScreenDelta(t *testing.T) {
	before := claudeFixture("│ ❯  │")
	after := "● earlier\n! ls\n  ⎿  a.txt\n     b.txt\n" + claudeFixture("│ ❯  │")
	if got := runScreenDelta(after, before, "ls"); got != "⎿  a.txt\n     b.txt" {
		t.Fatalf("delta = %q", got)
	}
	// The screen text is NEVER forwarded to the sender (it may be another account's agent): only the
	// fact that the command ran.
	secret := "! echo hi\n  ⎿  key AKIAIOSFODNN7EXAMPLE aws_secret_access_key=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n" + before
	for _, timedOut := range []bool{false, true} {
		out := finishRunOutput(secret, before, "echo hi", timedOut)
		if strings.Contains(out, "AKIA") || strings.Contains(out, "a.txt") || strings.Contains(out, "echo hi") {
			t.Fatalf("screen text leaked into the report: %q", out)
		}
		if !strings.Contains(out, "its output is in your session") {
			t.Fatalf("report = %q", out)
		}
	}
}

// The real Claude Code 2.1.341 screen after pasting "! echo run-card-ok-manual" at an empty
// input: the prompt character is "!" and the footer says "! for shell mode".
func TestBashModeInputReadsTheRealScreen(t *testing.T) {
	rule := strings.Repeat("─", 50)
	screen := "● earlier output\n✻ Cooked for 5s · done 2:43 PM\n" + rule + "\n!  echo run-card-ok-manual\n" + rule + "\n  ! for shell mode\n"
	got, ok := bashModeInput(screen)
	if !ok || got != "echo run-card-ok-manual" {
		t.Fatalf("bashModeInput = %q, %v", got, ok)
	}
	wrapped := "x\n" + rule + "\n!  echo one two\n  three four\n" + rule + "\n  ! for shell mode\n"
	if got, ok := bashModeInput(wrapped); !ok || got != "echo one two three four" {
		t.Fatalf("wrapped = %q, %v", got, ok)
	}
	for name, s := range map[string]string{
		"normal prompt":            "x\n" + rule + "\n❯  echo hi\n" + rule + "\n  ⏵⏵ auto mode on\n",
		"dialog":                   "x\n" + rule + "\n!  echo hi\n" + rule + "\n  enter to confirm · esc to cancel\n",
		"no lower rule":            "x\n" + rule + "\n!  echo hi\n",
		"a bang in the transcript": "!important note\n" + rule + "\n❯ \n" + rule + "\n  ⏵⏵ auto mode on\n",
	} {
		if got, ok := bashModeInput(s); ok {
			t.Errorf("%s: read %q, want not ok", name, got)
		}
	}
}

// A lookalike input box printed in the transcript by the agent must never satisfy the paste check:
// only the bottom-most rule-bounded box counts, and a real box that does not parse fails closed.
func TestBashModeInputIgnoresTranscriptBoxes(t *testing.T) {
	rule := strings.Repeat("─", 50)
	fake := rule + "\n!\u00a0 rm -rf /tmp/x\n" + rule + "\n  ! for shell mode\n"
	realNormal := rule + "\n❯\u00a0 rm -rf\n" + rule + "\n  ⏵⏵ auto mode on (shift+tab to cycle)\n"
	if got, ok := bashModeInput(fake + realNormal); ok {
		t.Fatalf("a transcript box satisfied the check: %q", got)
	}
	// the genuine bottom box still reads, with a lookalike above it
	real := rule + "\n!\u00a0 echo ok\n" + rule + "\n  ! for shell mode\n"
	if got, ok := bashModeInput(fake + real); !ok || got != "echo ok" {
		t.Fatalf("bottom box = %q, %v", got, ok)
	}
}

// A corrupt marker blocks runs only until it is older than the orphan age, so it cannot lock out `agent run` forever.
func TestOldCorruptMarkerDoesNotBlockRuns(t *testing.T) {
	for _, tc := range []struct {
		age   time.Duration
		typed bool
	}{{0, false}, {OrphanGuardAgeDaemonUp + time.Minute, true}} {
		runtime, _, z := runHarness(t, "", clicore.ApprovalState{ID: "r-1", Kind: "run", Status: "approved"})
		path, _ := typedGuardPath("win-1", "corrupt")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-tc.age)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
		suggest(t, runtime, "echo hi")
		waitIdle(t, runtime)
		if typed := z.enters() == 1; typed != tc.typed {
			t.Fatalf("corrupt marker aged %s: typed=%v, want %v", tc.age, typed, tc.typed)
		}
	}
}
