// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/daemon"
)

func hostedGuardAnswer(guarded bool, request string) func(daemonctl.Request) (daemonctl.Response, bool) {
	return func(req daemonctl.Request) (daemonctl.Response, bool) {
		if req.Op != "hosted-guard" {
			return daemonctl.Response{}, false
		}
		b, _ := json.Marshal(map[string]any{"guarded": guarded, "request": request})
		return daemonctl.Response{OK: true, Data: b}, true
	}
}

func hostedHook(t *testing.T, call func(daemonctl.Request) (daemonctl.Response, bool), tool string, input map[string]any) string {
	t.Helper()
	var out bytes.Buffer
	in := hookInput{SessionID: "hosted-1", CWD: t.TempDir(), ToolName: tool, ToolInput: input}
	(app{stdout: &out}).hostedPreToolUse(in, call)
	return out.String()
}

func denied(out string) bool { return strings.Contains(out, `"permissionDecision":"deny"`) }

// The hosted guard fails closed: no answer from the daemon, nothing runs, the owner's turns included.
func TestTheHostedHookFailsClosedWithoutTheDaemon(t *testing.T) {
	down := func(daemonctl.Request) (daemonctl.Response, bool) { return daemonctl.Response{}, false }
	if out := hostedHook(t, down, "Bash", map[string]any{"command": "ls"}); !denied(out) {
		t.Fatalf("allowed with the daemon down: %q", out)
	}
	unknown := func(daemonctl.Request) (daemonctl.Response, bool) {
		return daemonctl.Response{Err: "not a hosted session"}, true
	}
	if out := hostedHook(t, unknown, "Bash", map[string]any{"command": "ls"}); !denied(out) {
		t.Fatalf("allowed for a session the daemon does not host: %q", out)
	}
}

// The owner's own turn is not guarded.
func TestTheHostedHookLeavesTheOwnersTurnAlone(t *testing.T) {
	if out := hostedHook(t, hostedGuardAnswer(false, ""), "Bash", map[string]any{"command": "s2u agent release x", "run_in_background": true}); out != "" {
		t.Fatalf("owner's turn got %q", out)
	}
}

// In a guarded turn background work is refused outright, self-protected commands are refused, and reads run.
func TestTheHostedHookGuardsADeliveredTurn(t *testing.T) {
	g := hostedGuardAnswer(true, "req-9")
	if out := hostedHook(t, g, "Bash", map[string]any{"command": "ls", "run_in_background": true}); !denied(out) || !strings.Contains(out, "background") {
		t.Fatalf("background launch: %q", out)
	}
	if out := hostedHook(t, g, "Task", map[string]any{"prompt": "x", "run_in_background": true}); !denied(out) {
		t.Fatalf("background subagent: %q", out)
	}
	if out := hostedHook(t, g, "Bash", map[string]any{"command": "s2u agent hosted clear-guard abc"}); !denied(out) || !strings.Contains(out, "req-9") || strings.Contains(out, "agent release") {
		t.Fatalf("self-protected command: %q", out)
	}
	if out := hostedHook(t, g, "Bash", map[string]any{"command": "ls"}); denied(out) {
		t.Fatalf("a read was refused: %q", out)
	}
}

// The window hooks step aside only for the hosted session itself: a hook for another session id (a nested Claude
// that inherited the variable) is handled as usual.
func TestWindowHooksStepAsideOnlyForTheHostedSession(t *testing.T) {
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, "meta"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".git"), []byte("gitdir: meta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("S2U_HEADLESS_GUARD_PROJECT", project)
	run := func(hostedID string) string {
		t.Setenv(daemon.HostedSessionEnv, hostedID)
		previous := os.Stdin
		defer func() { os.Stdin = previous }()
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		_ = json.NewEncoder(writer).Encode(hookInput{SessionID: "s-1", CWD: project, ToolName: "Edit",
			ToolInput: map[string]any{"file_path": filepath.Join(project, "meta", "config")}})
		writer.Close()
		os.Stdin = reader
		var out bytes.Buffer
		(app{stdout: &out}).agentHook([]string{"headless-pre-tool-use"})
		return out.String()
	}
	if out := run("other-session"); !denied(out) {
		t.Fatalf("a hook for another session was skipped: %q", out)
	}
	if out := run("s-1"); out != "" {
		t.Fatalf("the hosted session's own window hook ran: %q", out)
	}
}

// Input the hook cannot read (too large, malformed, no session) is refused, not let through unchecked.
func TestTheHostedHookFailsClosedOnUnreadableInput(t *testing.T) {
	previous := os.Stdin
	defer func() { os.Stdin = previous }()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	_, _ = writer.WriteString(`{"session_id": "x", "tool_input": {"content": "` + "\n")
	writer.Close()
	os.Stdin = reader
	var out bytes.Buffer
	(app{stdout: &out}).agentHook([]string{daemon.HostedPreToolUseHook})
	if !denied(out.String()) {
		t.Fatalf("unreadable input was let through: %q", out.String())
	}
}

// In a hosted session nobody can answer Claude's own permission prompt, so an action the owner allows is answered
// "allow" by the hook; in a window (the channel path) Claude's own prompt still applies.
func TestTheHostedHookAllowsWhatTheOwnerAllowed(t *testing.T) {
	call := func(req daemonctl.Request) (daemonctl.Response, bool) {
		switch req.Op {
		case "hosted-guard":
			b, _ := json.Marshal(map[string]any{"guarded": true, "request": "req-1"})
			return daemonctl.Response{OK: true, Data: b}, true
		case "approval-check":
			b, _ := json.Marshal(map[string]any{"decision": "allow"})
			return daemonctl.Response{OK: true, Data: b}, true
		}
		return daemonctl.Response{}, false
	}
	out := hostedHook(t, call, "Bash", map[string]any{"command": "npm test"})
	if !strings.Contains(out, `"permissionDecision":"allow"`) {
		t.Fatalf("an owner-allowed call was not answered allow: %q", out)
	}
	var buf bytes.Buffer
	(app{stdout: &buf}).guardedToolUse(hookInput{SessionID: "s", CWD: t.TempDir(), ToolName: "Bash",
		ToolInput: map[string]any{"command": "npm test"}}, false, "req-1", withGuardHolder, 0, call, false, nil)
	if strings.Contains(buf.String(), `"permissionDecision"`) {
		t.Fatalf("the window path answered for Claude's own permission check: %q", buf.String())
	}
}

// The check-in is retried until the service answers (it may be busy restoring other sessions).
func TestTheHostedCheckInIsRetried(t *testing.T) {
	calls := 0
	call := func(req daemonctl.Request) (daemonctl.Response, bool) {
		calls++
		if req.Op != "hosted-hook-ready" || calls < 3 {
			return daemonctl.Response{}, false
		}
		return daemonctl.Response{OK: true}, true
	}
	if !hostedCheckIn("s", call, func(time.Duration) {}) || calls != 3 {
		t.Fatalf("checked in after %d calls", calls)
	}
	var slept time.Duration
	attempts := 0
	counting := func(daemonctl.Request) (daemonctl.Response, bool) { attempts++; return daemonctl.Response{}, false }
	if hostedCheckIn("s", counting, func(d time.Duration) { slept += d }) {
		t.Fatal("reported a check-in nobody answered")
	}
	// Every attempt may take a full daemonctl deadline (400 ms); all of it must end before the hook's 30 s timeout.
	if worst := slept + time.Duration(attempts)*400*time.Millisecond; worst >= 28*time.Second {
		t.Fatalf("check-in may run %v, past the SessionStart hook's 30 s timeout", worst)
	}
	if attempts < 6 {
		t.Fatalf("gave up after %d attempts", attempts)
	}
}

// Review round 18: a guarded turn's read check uses the bound project as the root and the hook's cwd only as the
// folder the command runs in, so after a `cd /etc` nothing there counts as inside the project.
func TestGuardedToolUseJudgesFromTheBoundProject(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := daemon.BindSessionInPane(project, "claude", "", "sess-1", nil); err != nil {
		t.Fatal(err)
	}
	run := func(cwd, cmd string) string {
		var buf bytes.Buffer
		f := &fakeApprovalDaemon{decision: "deny"}
		(app{stdout: &buf}).guardedToolUse(hookInput{SessionID: "sess-1", CWD: cwd, ToolName: "Bash",
			ToolInput: map[string]any{"command": cmd}}, false, "req-1", withGuardHolder, 0, f.call, false, nil)
		return buf.String()
	}
	for _, cmd := range []string{"cat secret.txt", "ls", "grep -r x"} {
		if out := run(outside, cmd); !strings.Contains(out, `"permissionDecision":"deny"`) {
			t.Errorf("%q after a cd to %s was allowed as a read inside the project: %q", cmd, outside, out)
		}
	}
	for _, c := range []struct{ cwd, cmd string }{{project, "ls"}, {filepath.Join(project, "src"), "ls"}, {project, "cat src/a.go"}} {
		if out := run(c.cwd, c.cmd); strings.Contains(out, `"permissionDecision":"deny"`) {
			t.Errorf("%q in %s (inside the project) was refused: %q", c.cmd, c.cwd, out)
		}
	}
}

// Review round 19: Grep, Glob and LS with no path search the session's current folder, not the bound project.
func TestGuardedSearchWithNoPathUsesTheCurrentFolder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project, outside := t.TempDir(), t.TempDir()
	if _, _, err := daemon.BindSessionInPane(project, "claude", "", "sess-2", nil); err != nil {
		t.Fatal(err)
	}
	run := func(cwd, tool string, input map[string]any) string {
		var buf bytes.Buffer
		f := &fakeApprovalDaemon{decision: "deny"}
		(app{stdout: &buf}).guardedToolUse(hookInput{SessionID: "sess-2", CWD: cwd, ToolName: tool, ToolInput: input},
			false, "req-1", withGuardHolder, 0, f.call, false, nil)
		return buf.String()
	}
	denied := func(s string) bool { return strings.Contains(s, `"permissionDecision":"deny"`) }
	for _, c := range []struct {
		tool  string
		input map[string]any
	}{
		{"Grep", map[string]any{"pattern": "password"}},
		{"Glob", map[string]any{"pattern": "*.conf"}},
		{"LS", map[string]any{}},
	} {
		if out := run(outside, c.tool, c.input); !denied(out) {
			t.Errorf("%s with no path from %s (outside the project) was allowed: %q", c.tool, outside, out)
		}
		if out := run(project, c.tool, c.input); denied(out) {
			t.Errorf("%s with no path in the project was refused: %q", c.tool, out)
		}
	}
}

// Review round 20: a relative Grep path is relative to the session's current folder, not the bound project.
func TestGuardedRelativeGrepPathUsesTheCurrentFolder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project, outside := t.TempDir(), t.TempDir()
	sub := filepath.Join(project, "src")
	for _, d := range []string{filepath.Join(outside, "ssh"), filepath.Join(project, "ssh"), filepath.Join(sub, "pkg")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := daemon.BindSessionInPane(project, "claude", "", "sess-3", nil); err != nil {
		t.Fatal(err)
	}
	run := func(cwd, path string) string {
		var buf bytes.Buffer
		f := &fakeApprovalDaemon{decision: "deny"}
		(app{stdout: &buf}).guardedToolUse(hookInput{SessionID: "sess-3", CWD: cwd, ToolName: "Grep",
			ToolInput: map[string]any{"pattern": "x", "path": path}}, false, "req-1", withGuardHolder, 0, f.call, false, nil)
		return buf.String()
	}
	if out := run(outside, "ssh"); !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Errorf("Grep path ssh from %s (outside the project) was allowed: %q", outside, out)
	}
	if out := run(sub, "pkg"); strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Errorf("Grep path pkg from %s (inside the project) was refused: %q", sub, out)
	}
}

// Review round 21: a guarded turn whose bindings cannot be read is refused, not judged from the hook's cwd.
func TestGuardedToolUseRefusesWhenBindingsAreUnreadable(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := daemon.BindingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	f := &fakeApprovalDaemon{decision: "allow"}
	(app{stdout: &buf}).guardedToolUse(hookInput{SessionID: "sess-4", CWD: t.TempDir(), ToolName: "Bash",
		ToolInput: map[string]any{"command": "ls"}}, false, "req-1", withGuardHolder, 0, f.call, false, nil)
	if !strings.Contains(buf.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("a guarded turn with unreadable bindings was not refused: %q", buf.String())
	}
}

// Review round 22: the Claude guard passes its strict override to the grant check.
func TestGuardedToolUseSendsStrict(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	if _, _, err := daemon.BindSessionInPane(project, "claude", "", "sess-s", nil); err != nil {
		t.Fatal(err)
	}
	for _, strict := range []bool{false, true} {
		var buf bytes.Buffer
		f := &fakeApprovalDaemon{decision: "deny"}
		(app{stdout: &buf}).guardedToolUse(hookInput{SessionID: "sess-s", CWD: project, ToolName: "Bash",
			ToolInput: map[string]any{"command": "ip -4 addr"}}, strict, "req-1", withGuardHolder, 0, f.call, false, nil)
		got := "<not asked>"
		for i, op := range f.calls {
			if op == "approval-check" {
				got = f.args[i]["strict"]
			}
		}
		if want := map[bool]string{false: "", true: "1"}[strict]; got != want {
			t.Errorf("strict %v: the grant check got strict %q, want %q", strict, got, want)
		}
	}
}
