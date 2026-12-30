// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli/internal/daemon"
)

func runCodexHook(t *testing.T, project string, in hookInput, f *fakeApprovalDaemon) string {
	t.Helper()
	t.Setenv(daemon.CodexGuardProjectEnv, project)
	t.Setenv(daemon.CodexGuardSessionEnv, "codex-thread")
	t.Setenv(daemon.CodexGuardStrictEnv, "0")
	var out bytes.Buffer
	(app{stdout: &out}).codexPreToolUse(in, f.call, func(time.Duration) {})
	return out.String()
}

func TestCodexHook(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	// Codex always sends the folder the tool runs in (cwd); here, the project.
	bash := func(cmd string) hookInput {
		return hookInput{SessionID: "x", CWD: project, ToolName: "Bash", ToolInput: map[string]any{"command": cmd}}
	}
	patch := func(body string) hookInput {
		return hookInput{SessionID: "x", CWD: project, ToolName: "apply_patch", ToolInput: map[string]any{"command": body}}
	}
	denied := func(s string) bool { return strings.Contains(s, `"permissionDecision":"deny"`) }

	f := &fakeApprovalDaemon{}
	if out := runCodexHook(t, project, bash("ls"), f); out != "" || len(f.calls) != 0 {
		t.Fatalf("a plain read was not just allowed: %q %v", out, f.calls)
	}
	if out := runCodexHook(t, project, bash("ip -4 addr"), &fakeApprovalDaemon{decision: "allow"}); denied(out) {
		t.Fatalf("a granted command was refused: %q", out)
	}
	out := runCodexHook(t, project, bash("ip -4 addr"), &fakeApprovalDaemon{decision: "pending", statuses: []string{"approved"}})
	if denied(out) || !strings.Contains(out, "systemMessage") {
		t.Fatalf("an approval during the hold: %q", out)
	}
	if out := runCodexHook(t, project, bash("ip -4 addr"), &fakeApprovalDaemon{decision: "pending", statuses: []string{"denied"}}); !denied(out) || !strings.Contains(out, "declined") {
		t.Fatalf("a declined command: %q", out)
	}

	f = &fakeApprovalDaemon{decision: "allow"}
	selfEdit := patch("*** Begin Patch\n*** Add File: .codex/hooks.json\n+{}\n*** End Patch")
	if out := runCodexHook(t, project, selfEdit, f); !denied(out) || len(f.calls) != 0 {
		t.Fatalf("a .codex edit was askable or allowed: %q %v", out, f.calls)
	}
	if out := runCodexHook(t, project, patch("*** Begin Patch\n*** Update File: main.go\n*** End Patch"), &fakeApprovalDaemon{}); denied(out) {
		t.Fatalf("an edit inside the project was refused: %q", out)
	}
	f = &fakeApprovalDaemon{decision: "pending", statuses: []string{"approved"}}
	outside := filepath.Join(t.TempDir(), "elsewhere.txt")
	if out := runCodexHook(t, project, patch("*** Begin Patch\n*** Update File: main.go\n*** Delete File: "+outside+"\n*** End Patch"), f); denied(out) || f.calls[0] != "approval-check" {
		t.Fatalf("an outside edit wasn't asked for: %q %v", out, f.calls)
	}
	if out := runCodexHook(t, project, patch("no headers"), &fakeApprovalDaemon{decision: "allow"}); !denied(out) {
		t.Fatalf("a patch naming no file was allowed: %q", out)
	}
	if out := runCodexHook(t, "", bash("ls"), &fakeApprovalDaemon{decision: "allow"}); !denied(out) {
		t.Fatalf("no trusted project, still allowed: %q", out)
	}
}

func TestCodexWindowGuardsOnlyTheDeliveredTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	t.Setenv(daemon.CodexGuardProjectEnv, project)
	t.Setenv(daemon.CodexLiveEnv, "1")
	ip := func(turn string) hookInput {
		return hookInput{SessionID: "cx", TurnID: turn, ToolName: "Bash", ToolInput: map[string]any{"command": "ip -4 addr"}}
	}
	run := func(in hookInput, f *fakeApprovalDaemon) string {
		var out bytes.Buffer
		(app{stdout: &out}).codexPreToolUse(in, f.call, func(time.Duration) {})
		return out.String()
	}
	f := &fakeApprovalDaemon{decision: "deny"}
	if out := run(ip("turn-0"), f); out != "" || len(f.calls) != 0 {
		t.Fatalf("the owner's own turn was guarded: %q %v", out, f.calls)
	}
	if err := daemon.BeginTypedGuard("cx", "r1", 4242); err != nil {
		t.Fatal(err)
	}
	if !daemon.BindTypedPromptID("cx", "[Share2Us] from device laptop, request r1:\n\ncheck", "turn-1") {
		t.Fatal("bind")
	}
	if out := run(ip("turn-1"), &fakeApprovalDaemon{decision: "deny"}); !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("the delivered turn wasn't guarded: %q", out)
	}
	if out := run(ip("turn-2"), &fakeApprovalDaemon{decision: "deny"}); out != "" {
		t.Fatalf("a later owner turn was guarded: %q", out)
	}

	stop := func(turn string) (string, []string) {
		var out bytes.Buffer
		f := &fakeApprovalDaemon{}
		(app{stdout: &out}).codexWindowHook(daemon.CodexStopHook, hookInput{SessionID: "cx", TurnID: turn, LastAssistantMessage: "done"}, f.call)
		return strings.TrimSpace(out.String()), f.calls
	}
	if out, calls := stop("turn-2"); out != "{}" || len(calls) != 0 {
		t.Fatalf("owner turn stop: %q %v", out, calls)
	}
	if out, calls := stop("turn-1"); out != "{}" || len(calls) != 1 || calls[0] != "codex-turn-done" {
		t.Fatalf("hop turn stop: %q %v", out, calls)
	}
}

// Codex puts the folder a command runs in (its workdir, resolved) in the hook's cwd: the guard's read check and the
// owner's grants judge relative paths from it, and with none (a remote tool) nothing is judged from the project root.
func TestCodexHookUsesTheCommandsFolder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project, outside := t.TempDir(), t.TempDir()
	sub := filepath.Join(project, "src")
	for _, d := range []string{sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	bash := func(cwd, cmd string) hookInput {
		return hookInput{SessionID: "x", CWD: cwd, ToolName: "Bash", ToolInput: map[string]any{"command": cmd}}
	}
	denied := func(s string) bool { return strings.Contains(s, `"permissionDecision":"deny"`) }
	sentCWD := func(f *fakeApprovalDaemon) string {
		for i, op := range f.calls {
			if op == "approval-check" {
				return f.args[i]["cwd"]
			}
		}
		return "<not asked>"
	}

	f := &fakeApprovalDaemon{decision: "deny"}
	runCodexHook(t, project, bash(sub, "ip -4 addr"), f)
	if got := sentCWD(f); got != sub {
		t.Errorf("the grant check got cwd %q, want the command's folder %q", got, sub)
	}
	f = &fakeApprovalDaemon{decision: "deny"}
	remote := bash(sub, "ip -4 addr")
	remote.ToolTargetIsRemote = true
	runCodexHook(t, project, remote, f)
	if got := sentCWD(f); got != "" {
		t.Errorf("a remote tool's grant check got cwd %q, want none", got)
	}
	// The read check: from a folder outside the project, a relative path and a bare listing are outside it.
	for _, cmd := range []string{"cat secret.txt", "ls", "grep -r x"} {
		if out := runCodexHook(t, project, bash(outside, cmd), &fakeApprovalDaemon{decision: "deny"}); !denied(out) {
			t.Errorf("%q run in %s was allowed as a read inside the project: %q", cmd, outside, out)
		}
	}
	for _, cmd := range []string{"ls", "cat main.go"} {
		if out := runCodexHook(t, project, bash(sub, cmd), &fakeApprovalDaemon{decision: "deny"}); denied(out) {
			t.Errorf("%q run in %s (inside the project) was refused: %q", cmd, sub, out)
		}
	}
	// A patch's relative paths are relative to the same folder.
	p := hookInput{SessionID: "x", CWD: outside, ToolName: "apply_patch", ToolInput: map[string]any{"command": "*** Begin Patch\n*** Update File: secret.txt\n*** End Patch"}}
	if out := runCodexHook(t, project, p, &fakeApprovalDaemon{decision: "deny"}); !denied(out) {
		t.Errorf("a patch to a relative path in a folder outside the project was allowed: %q", out)
	}
	p.CWD, p.ToolTargetIsRemote = project, true
	if out := runCodexHook(t, project, p, &fakeApprovalDaemon{decision: "allow"}); !denied(out) {
		t.Errorf("a remote patch to a relative path (folder unknown) was allowed: %q", out)
	}
	p.ToolTargetIsRemote = false
	if out := runCodexHook(t, project, p, &fakeApprovalDaemon{decision: "deny"}); denied(out) {
		t.Errorf("a patch to a relative path inside the project was refused: %q", out)
	}
}

// The Codex hook passes its strict override to the grant check.
func TestCodexHookSendsStrict(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	in := hookInput{SessionID: "x", CWD: project, ToolName: "Bash", ToolInput: map[string]any{"command": "ip -4 addr"}}
	for _, strict := range []string{"0", "1"} {
		t.Setenv(daemon.CodexGuardProjectEnv, project)
		t.Setenv(daemon.CodexGuardSessionEnv, "codex-thread")
		t.Setenv(daemon.CodexGuardStrictEnv, strict)
		f := &fakeApprovalDaemon{decision: "deny"}
		var out bytes.Buffer
		(app{stdout: &out}).codexPreToolUse(in, f.call, func(time.Duration) {})
		got := "<not asked>"
		for i, op := range f.calls {
			if op == "approval-check" {
				got = f.args[i]["strict"]
			}
		}
		if want := map[string]string{"0": "", "1": "1"}[strict]; got != want {
			t.Errorf("strict env %s: the grant check got strict %q, want %q", strict, got, want)
		}
	}
}

// Review round 23: a Codex tool on a remote machine reads no local read folder and asks the grant check strictly.
func TestCodexRemoteToolUsesNoLocalReadFolders(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project, outside := t.TempDir(), t.TempDir()
	if _, err := daemon.WriteEnforcedReadPaths(project, []string{outside}); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(outside, "app.conf")
	if err := os.WriteFile(conf, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	denied := func(s string) bool { return strings.Contains(s, `"permissionDecision":"deny"`) }
	in := hookInput{SessionID: "x", CWD: project, ToolName: "Bash", ToolInput: map[string]any{"command": "cat " + conf}}
	if out := runCodexHook(t, project, in, &fakeApprovalDaemon{decision: "deny"}); denied(out) {
		t.Fatalf("locally, a file in a read folder was refused: %q", out)
	}
	in.ToolTargetIsRemote = true
	f := &fakeApprovalDaemon{decision: "deny"}
	if out := runCodexHook(t, project, in, f); !denied(out) {
		t.Errorf("a remote read of a local read folder was allowed: %q", out)
	}
	for i, op := range f.calls {
		if op == "approval-check" && f.args[i]["strict"] != "1" {
			t.Errorf("the remote grant check was not strict: %v", f.args[i])
		}
	}
}
