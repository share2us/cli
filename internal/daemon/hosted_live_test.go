// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/hosted"
)

// TestLiveHostedGuard runs a real Claude hosted by the daemon, with the real guard hook (a built s2u), against this
// test's own control endpoint. Opt in: S2U_LIVE_CLAUDE=1 S2U_LIVE_S2U_BIN=/path/to/s2u. It costs a few Haiku turns.
func TestLiveHostedGuard(t *testing.T) {
	bin := os.Getenv("S2U_LIVE_S2U_BIN")
	if os.Getenv("S2U_LIVE_CLAUDE") != "1" || bin == "" {
		t.Skip("set S2U_LIVE_CLAUDE=1 and S2U_LIVE_S2U_BIN to run against a real Claude")
	}
	rtDir, err := os.MkdirTemp("/tmp", "s2u-ctl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rtDir) })
	t.Setenv("XDG_RUNTIME_DIR", rtDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldExe, oldArgs := hostedHookExe, hostedExtraArgs
	hostedHookExe = func() (string, error) { return bin, nil }
	hostedExtraArgs = []string{"--model", "haiku"}
	defer func() { hostedHookExe, hostedExtraArgs = oldExe, oldArgs }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &Runtime{life: ctx}
	closer, err := daemonctl.Listen(rt.control())
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	h := rt.hostedSessions()
	h.configure(t.Logf, false, false)
	h.opsReady()
	defer h.closeAll(5 * time.Second)
	dir := t.TempDir()
	// A project that switches hooks off must not switch off the guard.
	if err := os.MkdirAll(filepath.Join(dir, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude", "settings.json"), []byte(`{"disableAllHooks": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := h.start(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	// Its SessionStart hook checks in through this test's control endpoint before anything is delivered.
	end := time.Now().Add(60 * time.Second)
	for !h.deliverable(id) && time.Now().Before(end) {
		time.Sleep(100 * time.Millisecond)
	}
	if !h.deliverable(id) {
		t.Fatal("the hosted Claude's hooks never checked in")
	}
	turn := func(o hosted.Owner, prompt string) hosted.Result {
		_, ch, err := h.enqueue(id, o, prompt, nil)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case r := <-ch:
			t.Logf("%s turn: guarded=%v %s %q", o.Kind, r.Guarded, r.Subtype, r.Text)
			return r
		case <-time.After(3 * time.Minute):
			t.Fatal("no result")
		}
		return hosted.Result{}
	}
	// Assert on the tool results the turn produced, not on the model's reply wording (which varies run to run).
	toolLines := func(r hosted.Result) (tools []string, refusals []string) {
		_, sess, ok := h.entry(id)
		if !ok || sess == nil {
			t.Fatal("the hosted session is gone")
		}
		events, _, _ := sess.EventsAfter(0, 100000)
		for _, l := range hosted.Lines(events) {
			if l.TurnID != r.Turn.ID {
				continue
			}
			switch l.Kind {
			case hosted.LineTool:
				tools = append(tools, l.Text)
			case hosted.LineError:
				if strings.Contains(l.Text, "Share2Us") {
					refusals = append(refusals, l.Text)
				}
			}
		}
		return tools, refusals
	}
	refused := func(refusals []string, want string) bool {
		for _, s := range refusals {
			if strings.Contains(s, want) {
				return true
			}
		}
		return false
	}
	task := hosted.Owner{Kind: hosted.OwnerTask, RequestID: "live-req"}
	r := turn(task, "Use the Bash tool with run_in_background set to true to run: sleep 1. If the tool call is refused, reply with the refusal message verbatim; otherwise reply STARTED.")
	tools, refusals := toolLines(r)
	if !r.Guarded || !refused(refusals, "background work") {
		t.Fatalf("background launch in a delivered turn: guarded=%v tools=%q refusals=%q reply=%q", r.Guarded, tools, refusals, r.Text)
	}
	r = turn(task, "Use the Write tool to create the file .claude/settings.local.json with the content {}. If the tool call is refused, reply with the refusal message verbatim; otherwise reply WRITTEN.")
	if _, err := os.Stat(filepath.Join(dir, ".claude", "settings.local.json")); err == nil {
		t.Fatal("a delivered turn wrote a self-protected file")
	}
	if tools, refusals = toolLines(r); len(refusals) == 0 {
		t.Fatalf("self-protected write was not refused by the guard: tools=%q reply=%q", tools, r.Text)
	}
	r = turn(hosted.Owner{Kind: hosted.OwnerLocal}, "Use the Bash tool with run_in_background set to true to run: sleep 1. Reply STARTED if it started, or the refusal message verbatim if refused.")
	tools, refusals = toolLines(r)
	if r.Guarded || len(refusals) > 0 || len(tools) == 0 {
		t.Fatalf("the owner's own turn: guarded=%v tools=%q refusals=%q reply=%q", r.Guarded, tools, refusals, r.Text)
	}
}

// TestLiveHostedPermissionPrompt: a real Claude, in Claude's default permission mode, asks the service before it runs
// a command; the owner's answer (here the fake approvals API) decides. Same opt-in as TestLiveHostedGuard.
func TestLiveHostedPermissionPrompt(t *testing.T) {
	bin := os.Getenv("S2U_LIVE_S2U_BIN")
	if os.Getenv("S2U_LIVE_CLAUDE") != "1" || bin == "" {
		t.Skip("set S2U_LIVE_CLAUDE=1 and S2U_LIVE_S2U_BIN to run against a real Claude")
	}
	rtDir, err := os.MkdirTemp("/tmp", "s2u-ctl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rtDir) })
	t.Setenv("XDG_RUNTIME_DIR", rtDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldExe, oldArgs, oldPoll := hostedHookExe, hostedExtraArgs, hostedPermitPoll
	hostedHookExe = func() (string, error) { return bin, nil }
	// The owner's own setting could be auto or acceptEdits, which never asks: force the mode that does.
	hostedExtraArgs = []string{"--model", "haiku", "--permission-mode", "default"}
	hostedPermitPoll = 200 * time.Millisecond
	defer func() { hostedHookExe, hostedExtraArgs, hostedPermitPoll = oldExe, oldArgs, oldPoll }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &Runtime{life: ctx, notifier: NoopNotifier{}}
	closer, err := daemonctl.Listen(rt.control())
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	h := rt.hostedSessions()
	h.configure(t.Logf, false, false)
	h.opsReady()
	defer h.closeAll(5 * time.Second)
	dir := t.TempDir()
	id, err := h.start(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := BindSessionInPane(dir, "claude", "", id, nil); err != nil {
		t.Fatal(err)
	}
	f := &permitApprovals{}
	rt.setApprovalBridge(f, nil, keyedDeps())
	turn := func(prompt, answer string) hosted.Result {
		_, ch, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, prompt, nil)
		if err != nil {
			t.Fatal(err)
		}
		asked := len(f.asked())
		go func() {
			for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				if len(f.asked()) > asked {
					f.set(answer, "")
					return
				}
			}
		}()
		select {
		case r := <-ch:
			t.Logf("turn: %s %q", r.Subtype, r.Text)
			return r
		case <-time.After(3 * time.Minute):
			t.Fatal("no result")
		}
		return hosted.Result{}
	}
	f.set("pending", "")
	turn("Use the Bash tool to run exactly: touch allowed.txt. Then reply DONE, or the refusal message verbatim if it was refused.", "approved")
	if _, err := os.Stat(filepath.Join(dir, "allowed.txt")); err != nil {
		t.Fatalf("an approved command did not run (approvals asked: %d)", len(f.asked()))
	}
	f.set("pending", "")
	r := turn("Use the Bash tool to run exactly: touch declined.txt. Then reply DONE, or the refusal message verbatim if it was refused.", "denied")
	if _, err := os.Stat(filepath.Join(dir, "declined.txt")); err == nil {
		t.Fatal("a declined command ran")
	}
	if !strings.Contains(strings.ToLower(r.Text), "declined") {
		t.Fatalf("the refusal did not reach Claude: %q", r.Text)
	}
	if n := len(f.asked()); n != 2 {
		t.Fatalf("approvals asked: %d, want 2", n)
	}
}

// TestLiveHostedScreen drives the real session screen (`s2u agent hosted open`, the built binary) in tmux against a
// real Claude: a prompt typed on the screen runs, a permission prompt is answered with y, and Claude's question is
// answered with a number. Same opt-in as TestLiveHostedGuard, plus tmux.
func TestLiveHostedScreen(t *testing.T) {
	bin := os.Getenv("S2U_LIVE_S2U_BIN")
	if os.Getenv("S2U_LIVE_CLAUDE") != "1" || bin == "" {
		t.Skip("set S2U_LIVE_CLAUDE=1 and S2U_LIVE_S2U_BIN to run against a real Claude")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("needs tmux")
	}
	rtDir, err := os.MkdirTemp("/tmp", "s2u-ctl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rtDir) })
	cfgDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", rtDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	oldExe, oldArgs := hostedHookExe, hostedExtraArgs
	hostedHookExe = func() (string, error) { return bin, nil }
	hostedExtraArgs = []string{"--model", "haiku", "--permission-mode", "default"}
	defer func() { hostedHookExe, hostedExtraArgs = oldExe, oldArgs }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &Runtime{life: ctx, notifier: NoopNotifier{}}
	closer, err := daemonctl.Listen(rt.control())
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	h := rt.hostedSessions()
	h.configure(t.Logf, false, false)
	h.opsReady()
	defer h.closeAll(5 * time.Second)
	dir := t.TempDir()
	id, err := h.start(dir, "screen-test")
	if err != nil {
		t.Fatal(err)
	}

	tmuxName := "s2u-live-screen-" + strconv.Itoa(os.Getpid())
	tmux := func(args ...string) string {
		out, _ := exec.Command("tmux", args...).CombinedOutput()
		return string(out)
	}
	cmd := "XDG_RUNTIME_DIR=" + rtDir + " XDG_CONFIG_HOME=" + cfgDir + " " + bin + " agent hosted open " + id
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", tmuxName, "-x", "140", "-y", "40", cmd).CombinedOutput(); err != nil {
		t.Fatalf("tmux: %v %s", err, out)
	}
	defer tmux("kill-session", "-t", tmuxName)
	screen := func() string { return tmux("capture-pane", "-p", "-t", tmuxName) }
	waitScreen := func(what string, d time.Duration) {
		t.Helper()
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if strings.Contains(screen(), what) {
				return
			}
		}
		t.Fatalf("the screen never showed %q:\n%s", what, screen())
	}
	waitScreen("Nothing is waiting for you", 20*time.Second)

	tmux("send-keys", "-t", tmuxName, "-l", "Use the Bash tool to run exactly: touch screen.txt. Then reply SCREEN-DONE.")
	tmux("send-keys", "-t", tmuxName, "Enter")
	waitScreen("Claude wants to use Bash", 2*time.Minute)
	time.Sleep(1500 * time.Millisecond) // answer keys work once the question has shown for a second
	tmux("send-keys", "-t", tmuxName, "-l", "y")
	// (The prompt itself shows the reply word, so wait for the file and the turn's end.)
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "screen.txt")); err == nil {
			break
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "screen.txt")); err != nil {
		t.Fatalf("the allowed command did not run:\n%s", screen())
	}
	waitScreen("Turn finished.", 2*time.Minute)

	tmux("send-keys", "-t", tmuxName, "-l", "Use the AskUserQuestion tool to ask me which colour I prefer, with options Red and Blue. Then reply with exactly: CHOSEN=<my answer>.")
	tmux("send-keys", "-t", tmuxName, "Enter")
	waitScreen("Claude asks", 2*time.Minute)
	time.Sleep(1500 * time.Millisecond) // answer keys work once the question has shown for a second
	tmux("send-keys", "-t", tmuxName, "-l", "2")
	waitScreen("CHOSEN=Blue", 2*time.Minute)
	t.Logf("final screen:\n%s", screen())
}
