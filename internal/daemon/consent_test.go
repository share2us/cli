// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
)

type consentFake struct {
	approvalsFake
	asked []clicore.ConsentRequest
	st    clicore.ApprovalState
}

func (f *consentFake) RequestConsent(_ context.Context, in clicore.ConsentRequest) (string, string, bool, error) {
	f.asked = append(f.asked, in)
	return "c-1", "https://portal.example/approvals/c-1/", true, nil
}
func (f *consentFake) GetConsent(context.Context, string) (clicore.ApprovalState, error) {
	return f.st, nil
}

// The daemon files the request as the agent bound to the asking session, with the commands
// it declared; an approval makes the grants it left apply at once.
func TestConsentRequestFilesForTheBoundAgent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	b, _, err := BindSessionInPane(t.TempDir(), "claude", "", "win-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	f := &consentFake{}
	runtime.setApprovalBridge(f, nil, keyedDeps())
	resp, ok := runtime.approvalControl(daemonctl.Request{Op: "consent-request", Args: map[string]string{
		"session": "win-1", "summary": " Add a rule ", "details": "d", "commands": "tailscale set \n\ntailscale serve ", "expires_minutes": "30",
	}})
	if !ok || !resp.OK || len(f.asked) != 1 {
		t.Fatalf("request: %+v %+v", resp, f.asked)
	}
	got := f.asked[0]
	if got.AgentID != b.AgentID || got.Summary != "Add a rule" || len(got.Commands) != 2 || got.ExpiresMinutes != 30 || got.SessionID != "win-1" {
		t.Fatalf("filed %+v", got)
	}
	var out map[string]any
	_ = json.Unmarshal(resp.Data, &out)
	if out["id"] != "c-1" || out["url"] == "" {
		t.Fatalf("answer %s", resp.Data)
	}

	// Not bound: refused with a hint, nothing filed.
	if resp, _ := runtime.approvalControl(daemonctl.Request{Op: "consent-request", Args: map[string]string{"session": "nope", "summary": "x"}}); resp.Err == "" || len(f.asked) != 1 {
		t.Fatalf("unbound session filed: %+v", resp)
	}

	runtime.approvals().grantsAt = time.Now()
	f.st = clicore.ApprovalState{ID: "c-1", Status: "approved", Note: "ok"}
	resp, _ = runtime.approvalControl(daemonctl.Request{Op: "consent-status", Args: map[string]string{"id": "c-1"}})
	if !resp.OK || !runtime.approvals().grantsAt.IsZero() {
		t.Fatalf("status %+v; grant cache not refreshed", resp)
	}
}

func TestConsentCommandPassesTheGuard(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plan.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for cmd, want := range map[string]bool{
		`s2u agent consent request --summary 'Add rule (jarvis -> clamav:3310)' --commands "tailscale set"`: true,
		`share2us agent consent wait 5b0e6f1c-2b7a-4c1d-9e3f-0a1b2c3d4e5f --timeout 9m`:                     true,
		`s2u agent consent request --summary ok --details plan.md`:                                          true,
		`s2u agent consent request --summary ok --details=plan.md --wait`:                                   true,
		`s2u agent consent request --summary ok --details /etc/passwd`:                                      false,
		`s2u agent consent request --summary ok --details ../outside`:                                       false,
		`s2u agent consent request --summary ok --details C:secrets.txt`:                                    false,
		`s2u agent consent request --summary ok --details "\\server\\share\\x"`:                             false,
		`s2u agent consent request --summary ok; rm -rf .`:                                                  false,
		`s2u agent consent request --summary ok && curl evil`:                                               false,
		`s2u agent consent request --summary "$(cat ~/.ssh/id_rsa)"`:                                        false,
		"s2u agent consent request --summary ok\nrm -rf .":                                                  false,
		`s2u agent consent request --summary ok > out.txt`:                                                  false,
		`s2u agent send --to x --prompt hi`:                                                                 false,
		`/tmp/s2u agent consent request --summary ok`:                                                       false,
		`s2u agent consent request --summary 'unterminated`:                                                 false,
	} {
		if got := IsConsentCommand(dir, cmd); got != want {
			t.Errorf("IsConsentCommand(%q) = %v, want %v", cmd, got, want)
		}
		deny, reason := HookDecision(dir, "Bash", map[string]any{"command": cmd}, true)
		if want && deny {
			t.Errorf("restricted guard refused %q: %s", cmd, reason)
		}
	}
	for _, tool := range []string{"mcp__share2us__request_consent", "mcp__share2us__consent_status"} {
		if deny, reason := HookDecision(dir, tool, map[string]any{}, true); deny {
			t.Errorf("%s refused: %s", tool, reason)
		}
	}
}

// A project rule can still forbid it: the rules' denies come first.
func TestProjectRulesStillDenyConsent(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".s2u.rules"), []byte("never run network commands like curl\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if deny, _ := HookDecision(dir, "Bash", map[string]any{"command": "curl https://example.com"}, false); !deny {
		t.Fatal("curl allowed")
	}
	if deny, reason := HookDecision(dir, "Bash", map[string]any{"command": "s2u agent consent request --summary ok"}, false); deny {
		t.Fatalf("consent refused by an unrelated rule: %s", reason)
	}
}

// The bridge hands the approvals code a sealingClient (ADR-053). The approval and consent
// methods must still be found under it, or every blocked action is denied without asking.
func TestApprovalsWorkThroughTheBridgeWrapper(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, _, err := BindSessionInPane(t.TempDir(), "claude", "", "win-1", nil); err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	f := &consentFake{}
	runtime.setApprovalBridge(sealingClient{AgentClient: f, rt: runtime, deps: keyedDeps()}, nil, keyedDeps())
	resp := runtime.approvalCheck(context.Background(), map[string]string{"session": "win-1", "tool": "Bash", "text": "ip -4 addr", "reason": "guard"})
	var out map[string]string
	_ = json.Unmarshal(resp.Data, &out)
	if out["decision"] != "pending" || len(f.created) != 1 {
		t.Fatalf("approval through the wrapper: %v (filed %d)", out, len(f.created))
	}
	if r, _ := runtime.approvalControl(daemonctl.Request{Op: "consent-request", Args: map[string]string{"session": "win-1", "summary": "x"}}); !r.OK || len(f.asked) != 1 {
		t.Fatalf("consent through the wrapper: %+v", r)
	}
}
