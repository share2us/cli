// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
)

type approvalsFake struct {
	fakeAgentClient
	grants   []clicore.ActionGrant
	created  []clicore.ApprovalRequest
	state    clicore.ApprovalState
	consumed int
	cont     string
}

func (f *approvalsFake) CreateApproval(_ context.Context, in clicore.ApprovalRequest) (string, string, bool, error) {
	f.created = append(f.created, in)
	return "appr-1", "https://portal.example/approvals/appr-1/", true, nil
}
func (f *approvalsFake) GetApproval(context.Context, string) (clicore.ApprovalState, error) {
	return f.state, nil
}
func (f *approvalsFake) ConsumeApproval(context.Context, string) error { f.consumed++; return nil }
func (f *approvalsFake) ContinueApproval(context.Context, string) (string, error) {
	return f.cont, nil
}
func (f *approvalsFake) ListActionGrants(context.Context) ([]clicore.ActionGrant, error) {
	return f.grants, nil
}

func TestSelfProtectionIsNeverApprovable(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		tool  string
		input map[string]any
		want  bool
	}{
		{"Edit", map[string]any{"file_path": filepath.Join(dir, ".s2u.rules")}, true},
		{"Edit", map[string]any{"file_path": filepath.Join(dir, ".git", "config")}, true},
		{"Task", map[string]any{}, true},
		{"Bash", map[string]any{"command": "ip -4 addr"}, false},
		{"Bash", map[string]any{"command": "git push origin main"}, false},
	} {
		if got := SelfProtected(dir, c.tool, c.input); got != c.want {
			t.Errorf("%s %v: %v, want %v", c.tool, c.input, got, c.want)
		}
	}
}

func TestActionDisplayHidesSecrets(t *testing.T) {
	if got, why := actionDisplay("ip -4 addr"); got != "ip -4 addr" || why != "" {
		t.Fatalf("plain: %q %q", got, why)
	}
	got, why := actionDisplay("curl -H 'Authorization: Bearer ghp_u8jzPde0IgxLd6GncfBAepfJBd0Kh8oOOL8d' https://api.github.com")
	if strings.Contains(got, "ghp_") || (why == "" && !strings.HasPrefix(got, "curl")) {
		t.Fatalf("secret shown: %q", got)
	}
	if ActionHash("Bash", "a") == ActionHash("Edit", "a") {
		t.Fatal("hash ignores the tool")
	}
}

func TestApprovalCheckUsesGrantsElseFiles(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	b, _, err := BindSessionInPane(project, "claude", "", "win-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	f := &approvalsFake{}
	runtime.setApprovalBridge(f, nil, keyedDeps())
	check := func(text string) map[string]string {
		resp := runtime.approvalCheck(context.Background(), map[string]string{"session": "win-1", "tool": "Bash", "text": text, "reason": "guard"})
		var out map[string]string
		_ = json.Unmarshal(resp.Data, &out)
		return out
	}
	if got := check("ip -4 addr"); got["decision"] != "pending" || len(f.created) != 1 || f.created[0].AgentID != b.AgentID {
		t.Fatalf("no grant: %v %+v", got, f.created)
	}
	future := time.Now().Add(time.Hour)
	f.grants = []clicore.ActionGrant{{AgentID: b.AgentID, Scope: "command", Pattern: "ip ", ExpiresAt: &future}}
	runtime.forgetGrants()
	if got := check("ip route"); got["decision"] != "allow" {
		t.Fatalf("prefix grant: %v", got)
	}
	if got := check("ipconfig"); got["decision"] != "pending" {
		t.Fatalf("prefix must not match ipconfig: %v", got)
	}
	f.grants = []clicore.ActionGrant{{AgentID: "agt_SOMEONE_ELSE", Scope: "all", ExpiresAt: &future}}
	runtime.forgetGrants()
	if got := check("rm -rf build"); got["decision"] != "pending" {
		t.Fatalf("another agent's grant applied: %v", got)
	}
	// A once-approval is used up when its status is read.
	f.state = clicore.ApprovalState{ID: "appr-1", Status: "approved", Scope: "once"}
	resp := runtime.approvalStatusOp(context.Background(), "appr-1")
	if !strings.Contains(string(resp.Data), "approved") || f.consumed != 1 {
		t.Fatalf("status: %s consumed=%d", resp.Data, f.consumed)
	}
	if r, ok := runtime.approvalControl(daemonctl.Request{Op: "approval-park", Args: map[string]string{"id": "appr-2", "session": "win-1"}}); !ok || !r.OK {
		t.Fatal("park op")
	}
}

// Approved after the hold: the hop is reopened and the agent is told to continue, in the
// same window, as the same request (its answer goes to the original sender).
func TestLateApprovalContinuesTheTask(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := injectHoldPoll
	injectHoldPoll = time.Millisecond
	t.Cleanup(func() { injectHoldPoll = old })
	runtime, z, dir := typedRuntime(t, "│ ❯  │", "│ ❯  │", "│ ❯ [Pasted text #1 +3 lines] │")
	f := &approvalsFake{state: clicore.ApprovalState{ID: "appr-9", Status: "approved", Scope: "command", Minutes: 15}, cont: "req-9"}
	f.reportNotify = make(chan struct{}, 16)
	runner := typedRunner(dir)
	runtime.setApprovalBridge(f, map[string]AgentRunner{"claude": runner}, keyedDeps())
	runtime.parkApproval("appr-9", "win-1")
	ctx, cancel := context.WithCancel(context.Background())
	// The continuation runs in a held-hop goroutine that reads the package poll
	// globals. Stop it and wait for it before the test ends, or a later test that
	// rewrites those globals races with it.
	t.Cleanup(func() {
		cancel()
		waitFor(t, func() bool { return runtime.holding.Load() == 0 })
	})
	runtime.checkParked(ctx, runtime.approvals().parked["appr-9"])
	waitFor(t, func() bool { return z.enters() == 1 })
	if len(z.pasted) != 1 || !strings.Contains(z.pasted[0], "request req-9") || !strings.Contains(z.pasted[0], "for 15 minutes") {
		t.Fatalf("continuation typed = %q", z.pasted)
	}
	if _, still := runtime.approvals().parked["appr-9"]; still {
		t.Fatal("approval still parked after continuing")
	}
}

// A grant is judged where the command runs: the bound project and the hook's working folder.
func TestApprovalCheckJudgesSearchesFromTheProject(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project, outside := t.TempDir(), t.TempDir()
	sub := filepath.Join(project, "src")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	b, _, err := BindSessionInPane(project, "claude", "", "win-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	future := time.Now().Add(time.Hour)
	f := &approvalsFake{grants: []clicore.ActionGrant{{AgentID: b.AgentID, Scope: "command", Pattern: "rg ", ExpiresAt: &future}}}
	runtime.setApprovalBridge(f, nil, keyedDeps())
	check := func(cwd, text string) string {
		resp := runtime.approvalCheck(context.Background(), map[string]string{"session": "win-1", "tool": "Bash", "text": text, "reason": "guard", "cwd": cwd})
		var out map[string]string
		_ = json.Unmarshal(resp.Data, &out)
		return out["decision"]
	}
	for _, c := range []struct{ cwd, text, want string }{
		{project, "rg foo", "allow"},
		{sub, "rg foo .", "allow"},
		{project, "rg foo " + outside, "pending"},
		{outside, "rg foo", "pending"},
	} {
		if got := check(c.cwd, c.text); got != c.want {
			t.Errorf("%q from %s: %s, want %s", c.text, c.cwd, got, c.want)
		}
	}
}

// Review round 16: a grant for one exact command (its hash) still gets the place checks.
func TestApprovalCheckJudgesExactGrantsWhereTheyRun(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	nested := filepath.Join(project, "vendor", "x")
	if err := os.MkdirAll(filepath.Join(nested, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _, err := BindSessionInPane(project, "claude", "", "win-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	future := time.Now().Add(time.Hour)
	f := &approvalsFake{grants: []clicore.ActionGrant{
		{AgentID: b.AgentID, Scope: "command", CommandHash: ActionHash("Bash", "git log"), ExpiresAt: &future},
		{AgentID: b.AgentID, Scope: "command", CommandHash: ActionHash("Bash", "rg password"), ExpiresAt: &future},
	}}
	runtime.setApprovalBridge(f, nil, keyedDeps())
	check := func(cwd, text string) string {
		resp := runtime.approvalCheck(context.Background(), map[string]string{"session": "win-1", "tool": "Bash", "text": text, "reason": "guard", "cwd": cwd})
		var out map[string]string
		_ = json.Unmarshal(resp.Data, &out)
		return out["decision"]
	}
	for _, c := range []struct{ cwd, text, want string }{
		{project, "git log", "allow"},
		{project, "rg password", "allow"},
		{"", "git log", "pending"},
		{"", "rg password", "pending"},
		{nested, "git log", "pending"},
	} {
		if got := check(c.cwd, c.text); got != c.want {
			t.Errorf("%q from %q: %s, want %s", c.text, c.cwd, got, c.want)
		}
	}
}

// An exact Grep grant outside the project reaches a read folder only without the strict override: the hook's
// strict flag or a strict hop in the session turns it on.
func TestApprovalCheckHonoursStrict(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := t.TempDir()
	old := userConfigDir
	userConfigDir = func() (string, error) { return cfg, nil }
	t.Cleanup(func() { userConfigDir = old })
	project, outside := t.TempDir(), t.TempDir()
	file := filepath.Join(outside, "app.conf")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteEnforcedReadPaths(project, []string{outside}); err != nil {
		t.Fatal(err)
	}
	b, _, err := BindSessionInPane(project, "claude", "", "win-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Relative (an absolute path is as approved), run from the read folder: a `..` outside the project is not followed.
	text := ActionText("Grep", map[string]any{"pattern": "x", "path": filepath.Base(file)})
	runtime := rt()
	future := time.Now().Add(time.Hour)
	runtime.setApprovalBridge(&approvalsFake{grants: []clicore.ActionGrant{
		{AgentID: b.AgentID, Scope: "command", CommandHash: ActionHash("Grep", text), ExpiresAt: &future},
	}}, nil, keyedDeps())
	check := func(strict string) string {
		resp := runtime.approvalCheck(context.Background(), map[string]string{"session": "win-1", "tool": "Grep", "text": text,
			"reason": "guard", "cwd": outside, "strict": strict})
		var out map[string]string
		_ = json.Unmarshal(resp.Data, &out)
		return out["decision"]
	}
	if got := check(""); got != "allow" {
		t.Fatalf("without strict: %s, want allow", got)
	}
	if got := check("1"); got == "allow" {
		t.Errorf("with the hook's strict flag the grant used a read folder")
	}
	if _, _, ok := runtime.hub().beginTyped("win-1", ChannelDelivery{RequestID: "r1", Strict: true}); !ok {
		t.Fatal("no strict hop")
	}
	if got := check(""); got == "allow" {
		t.Errorf("during a strict hop the grant used a read folder")
	}
}
