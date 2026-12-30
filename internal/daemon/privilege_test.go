// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeRepoPolicy puts an in-repo (agent-writable) policy in place.
func writeRepoPolicy(t *testing.T, project, body string) {
	t.Helper()
	dir := filepath.Join(project, ".s2u")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newProject gives each test its own project dir AND its own config dir, so the
// enforced policy of one test cannot leak into another (or into the developer's
// real ~/.config).
func newProject(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	return t.TempDir()
}

func TestAgentPolicyDefaultsToStandard(t *testing.T) {
	// No policy anywhere is the ADR-036 behaviour this replaced: work in the
	// workspace, no network. A missing file must never mean "privileged".
	if got := AgentPolicy(newProject(t), false); got != PrivilegeStandard {
		t.Fatalf("no policy => %s, want standard", got)
	}
}

func TestEnforcedPolicyCanRaiseAndLower(t *testing.T) {
	for _, want := range []Privilege{PrivilegeRestricted, PrivilegeStandard, PrivilegePrivileged} {
		project := newProject(t)
		if _, err := WriteEnforcedPolicy(project, want); err != nil {
			t.Fatal(err)
		}
		if got := AgentPolicy(project, false); got != want {
			t.Fatalf("enforced %s => %s", want, got)
		}
	}
}

// The asymmetry is the whole security property: the agent can write its own
// repo, so an in-repo policy must be able to tighten and never to loosen.
func TestInRepoPolicyMayTightenOnly(t *testing.T) {
	project := newProject(t)
	if _, err := WriteEnforcedPolicy(project, PrivilegePrivileged); err != nil {
		t.Fatal(err)
	}
	writeRepoPolicy(t, project, "privilege: restricted\n")
	if got := AgentPolicy(project, false); got != PrivilegeRestricted {
		t.Fatalf("in-repo tightening ignored: got %s, want restricted", got)
	}

	project2 := newProject(t)
	if _, err := WriteEnforcedPolicy(project2, PrivilegeStandard); err != nil {
		t.Fatal(err)
	}
	// This is the escalation attempt: an injected run writes its own policy file.
	writeRepoPolicy(t, project2, "privilege: privileged\n")
	if got := AgentPolicy(project2, false); got != PrivilegeStandard {
		t.Fatalf("an in-repo file promoted the agent to %s — it must only tighten", got)
	}
}

func TestForceRestrictedBeatsEverything(t *testing.T) {
	project := newProject(t)
	if _, err := WriteEnforcedPolicy(project, PrivilegePrivileged); err != nil {
		t.Fatal(err)
	}
	if got := AgentPolicy(project, true); got != PrivilegeRestricted {
		t.Fatalf("--agent-strict did not win: got %s", got)
	}
}

// An enforced policy that exists but cannot be read as a privilege (corrupt, cut short by a failed write, emptied)
// fails closed: restricted, never the standard default.
func TestMalformedPolicyFailsClosed(t *testing.T) {
	for _, body := range []string{
		"privilege: root\n",      // unknown level
		"privilege:\n",           // empty
		"{{{ not yaml at all",    // unparseable
		"something_else: true\n", // no privilege key
		"",                       // emptied (a truncated write)
	} {
		project := newProject(t)
		path, err := EnforcedPolicyPath(project)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := AgentPolicy(project, false); got != PrivilegeRestricted {
			t.Errorf("enforced policy %q resolved to %s, want restricted", body, got)
		}
	}
	// The in-repo file may only tighten: a corrupt or unknown one tightens; one without a privilege key says nothing.
	for body, want := range map[string]Privilege{
		"{{{ not yaml at all": PrivilegeRestricted, "privilege: root\n": PrivilegeRestricted,
		"something_else: true\n": PrivilegeStandard, "privilege: standard\n": PrivilegeStandard,
	} {
		project := newProject(t)
		writeRepoPolicy(t, project, body)
		if got := AgentPolicy(project, false); got != want {
			t.Errorf("in-repo policy %q resolved to %s, want %s", body, got, want)
		}
	}
}

// A policy write goes to a temporary file that replaces the policy only when complete: a failed write leaves the old
// policy in place and no stray file behind.
func TestPolicyWriteIsAtomic(t *testing.T) {
	project := newProject(t)
	path, err := WriteEnforcedPolicy(project, PrivilegeRestricted)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := renameFile
	renameFile = func(string, string) error { return os.ErrPermission }
	t.Cleanup(func() { renameFile = old })
	if _, err := WriteEnforcedPolicy(project, PrivilegePrivileged); err == nil {
		t.Error("a failed policy write reported success")
	}
	if _, err := WriteEnforcedReadPaths(project, []string{"/etc"}); err == nil {
		t.Error("a failed read-folder write reported success")
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Errorf("a failed write changed the policy: %q -> %q (%v)", before, after, err)
	}
	if got := AgentPolicy(project, false); got != PrivilegeRestricted {
		t.Errorf("after a failed write the privilege is %s, want restricted", got)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("stray files after a failed write: %v", names)
	}
	renameFile = old
	if _, err := WriteEnforcedPolicy(project, PrivilegePrivileged); err != nil {
		t.Fatal(err)
	}
	if got := AgentPolicy(project, false); got != PrivilegePrivileged {
		t.Errorf("after a good write the privilege is %s", got)
	}
}

func TestEnforcedPolicyLivesOutsideTheProject(t *testing.T) {
	project := newProject(t)
	path, err := EnforcedPolicyPath(project)
	if err != nil {
		t.Fatal(err)
	}
	// If the enforced policy were inside the project, the agent could edit the
	// thing that governs it (ADR-041 §5).
	if strings.HasPrefix(path, project) {
		t.Fatalf("enforced policy %q is inside the project %q", path, project)
	}
	if _, err := WriteEnforcedPolicy(project, PrivilegeStandard); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	wantPrivate(t, info.Mode(), "policy")
}

func TestTwoProjectsWithTheSameNameDoNotShareAPolicy(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	a := filepath.Join(root, "a", "docs")
	b := filepath.Join(root, "b", "docs")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := WriteEnforcedPolicy(a, PrivilegePrivileged); err != nil {
		t.Fatal(err)
	}
	if got := AgentPolicy(b, false); got != PrivilegeStandard {
		t.Fatalf("a second project named %q inherited %s", filepath.Base(b), got)
	}
}

// Privilege changes the deny list, not just the mode: this is what actually lets
// a devops agent push (p0-orchestration-run.md, F1).
func TestPrivilegedDropsBaselineDeniesButKeepsSelfProtection(t *testing.T) {
	std := CompileRules(nil, PrivilegeStandard)
	if !containsPattern(std.DisallowedTools, "Bash(git push:*)") {
		t.Fatal("standard privilege lost its baseline push deny")
	}

	priv := CompileRules(nil, PrivilegePrivileged)
	if containsPattern(priv.DisallowedTools, "Bash(git push:*)") {
		t.Fatal("privileged still denies git push, so a deploying agent cannot deploy")
	}
	for _, must := range selfProtection {
		if !containsPattern(priv.DisallowedTools, must) {
			t.Fatalf("privileged dropped self-protection %q — an agent could rewrite its own rules", must)
		}
	}
	// An explicit prohibition is still hard, whatever the privilege.
	explicit := CompileRules([]string{"never push"}, PrivilegePrivileged)
	if !containsPattern(explicit.DisallowedTools, "Bash(git push:*)") {
		t.Fatal("an explicit `never push` must still compile to a deny at privileged")
	}
}

func containsPattern(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// A policy file that does not parse is not silently replaced by a read-folder write, is reported once in the
// daemon log and to the policy commands, and `read_paths: /var/log` (one string) reads as a one-item list.
func TestPolicyParseProblems(t *testing.T) {
	project := newProject(t)
	path, err := EnforcedPolicyPath(project)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	bad := "privilege: standard\nread_paths: [unclosed\n"
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteEnforcedReadPaths(project, []string{"/etc"}); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("WriteEnforcedReadPaths over an unparsable file: err = %v, want an error naming %s", err, path)
	}
	if got, _ := os.ReadFile(path); string(got) != bad {
		t.Errorf("the unparsable file was overwritten: %q", got)
	}
	if probs := PolicyProblems(project); len(probs) != 1 || !strings.Contains(probs[0], path) {
		t.Errorf("PolicyProblems = %q, want one line naming %s", probs, path)
	}
	var logged []string
	SetPolicyWarn(func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) })
	t.Cleanup(func() { SetPolicyWarn(nil) })
	for i := 0; i < 3; i++ {
		if got := AgentPolicy(project, false); got != PrivilegeRestricted {
			t.Fatalf("unparsable policy resolved to %s", got)
		}
	}
	if len(logged) != 1 || !strings.Contains(logged[0], path) {
		t.Errorf("daemon log lines = %q, want one naming %s", logged, path)
	}
	// one string for read_paths
	if err := os.WriteFile(path, []byte("privilege: standard\nread_paths: /var/log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := EnforcedReadPaths(project); len(got) != 1 || got[0] != "/var/log" {
		t.Errorf("read_paths as one string = %v, want [/var/log]", got)
	}
	if got := AgentPolicy(project, false); got != PrivilegeStandard {
		t.Errorf("read_paths as one string made the policy %s", got)
	}
	if probs := PolicyProblems(project); len(probs) != 0 {
		t.Errorf("PolicyProblems for a good file = %q", probs)
	}
}
