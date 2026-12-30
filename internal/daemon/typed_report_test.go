// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	clicore "github.com/share2us/cli-core"
)

// Only a Claude known to have the Interrupt hook gets it, and each variant has its own settings file, so a launch
// whose version probe failed never strips it from running windows.
func TestChannelLaunchConfigInterruptHookOnlyWhenSupported(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	paths := map[string]bool{}
	for _, interrupt := range []bool{true, false} {
		_, settings, err := WriteChannelLaunchConfig("/opt/s2u/share2us", interrupt)
		if err != nil {
			t.Fatal(err)
		}
		paths[settings] = true
		b, _ := os.ReadFile(settings)
		var s struct {
			Hooks map[string]json.RawMessage `json:"hooks"`
		}
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		hook, ok := s.Hooks["Interrupt"]
		if ok != interrupt || (ok && !strings.Contains(string(hook), "agent hook interrupt")) {
			t.Fatalf("interrupt=%v: settings = %s", interrupt, b)
		}
	}
	if len(paths) != 2 {
		t.Fatal("both variants share one settings file")
	}
}

func TestVersionAtLeast(t *testing.T) {
	for out, want := range map[string]bool{
		"2.1.358 (Claude Code)": true,
		"2.1.335 (Claude Code)": true,
		"2.1.334 (Claude Code)": false,
		"2.2.0":                 true,
		"3.0.0":                 true,
		"1.9.999":               false,
		"":                      false,
		"garbage":               false,
		"2.1":                   false,
	} {
		if got := versionAtLeast(out, InterruptHookMinVersion); got != want {
			t.Errorf("versionAtLeast(%q) = %v, want %v", out, got, want)
		}
	}
}

// A typed Claude window is always asked to report by request id; the turn's last message is only the fallback.
func TestTypedPromptAsksForAReportByRequestID(t *testing.T) {
	req := clicore.AgentRequest{ID: "req-9", SenderDeviceID: "dev-1"}
	got := typedPromptText(req, "", "check nginx\n\nWhen you're done ... returns your final message to them automatically ...")
	if !strings.Contains(got, "`report` tool with request_id req-9") || !strings.HasSuffix(got, consentNote) {
		t.Fatalf("typed prompt = %q", got)
	}
}

func TestPendingResult(t *testing.T) {
	r := make(chan string, 1)
	if _, ok := pendingResult(r); ok {
		t.Fatal("empty channel read as an answer")
	}
	r <- "the answer"
	if got, ok := pendingResult(r); !ok || got != "the answer" {
		t.Fatalf("got %q %v", got, ok)
	}
}

// A guard record is removed only while it still belongs to the caller: the next request's marker survives.
func TestRemoveGuardIfKeepsAnotherOwnersMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := BeginTypedGuard("s1", "req-new", 123); err != nil {
		t.Fatal(err)
	}
	if err := EndTypedGuard("s1", "req-old"); err != nil {
		t.Fatal(err)
	}
	EndTerminalSession("s1", 456)
	if got := TypedGuardRequest("s1"); got != "req-new" {
		t.Fatalf("marker = %q, want req-new kept", got)
	}
	EndTerminalSession("s1", 123)
	if got := TypedGuardRequest("s1"); got != "" {
		t.Fatalf("marker = %q, want removed by its own process", got)
	}
}
