// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/share2us/cli-core/daemonctl"
)

func TestSuggestRunFilesAndReturnsAtOnce(t *testing.T) {
	calls := fakeConsentDaemon(t)
	consentDaemonCall = func(r daemonctl.Request) (daemonctl.Response, bool) {
		*calls = append(*calls, r)
		b, _ := json.Marshal(map[string]any{"id": "c-1", "url": "https://portal.example/approvals/c-1/", "created": true})
		return daemonctl.Response{OK: true, Data: b}, true
	}
	a, out, errOut := consentApp("")
	code := a.run(context.Background(), []string{"agent", "suggest-run", "--cmd", "npm test", "--why", "see the failures", "--expires", "45"})
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	if len(*calls) != 1 {
		t.Fatalf("calls = %d, want one (no polling)", len(*calls))
	}
	r := (*calls)[0]
	if r.Op != "run-request" || r.Args["session"] != "win-1" || r.Args["command"] != "npm test" ||
		r.Args["reason"] != "see the failures" || r.Args["expires_minutes"] != "45" {
		t.Fatalf("args %+v", r)
	}
	if !strings.Contains(out.String(), "https://portal.example/approvals/c-1/") || !strings.Contains(out.String(), "Nothing ran yet") {
		t.Fatalf("output %s", out)
	}
}

func TestSuggestRunRefusals(t *testing.T) {
	for name, args := range map[string][]string{
		"no command":   {"agent", "suggest-run"},
		"two lines":    {"agent", "suggest-run", "--cmd", "ls\nrm -rf /"},
		"too long":     {"agent", "suggest-run", "--cmd", strings.Repeat("a", 501)},
		"long reason":  {"agent", "suggest-run", "--cmd", "ls", "--why", strings.Repeat("a", 301)},
		"bad expiry":   {"agent", "suggest-run", "--cmd", "ls", "--expires", "241"},
		"unknown flag": {"agent", "suggest-run", "--cmd", "ls", "--now"},
		"secret":       {"agent", "suggest-run", "--cmd", "deploy AKIAIOSFODNN7EXAMPLE aws_secret_access_key=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
	} {
		calls := fakeConsentDaemon(t)
		a, _, _ := consentApp("")
		if code := a.run(context.Background(), args); code == 0 || len(*calls) != 0 {
			t.Errorf("%s: exit %d, daemon calls %d", name, code, len(*calls))
		}
	}
}

func TestSuggestRunExplainsAPlanRefusal(t *testing.T) {
	fakeConsentDaemon(t)
	consentDaemonCall = func(daemonctl.Request) (daemonctl.Response, bool) {
		return daemonctl.Response{Err: "terminal_not_in_plan"}, true
	}
	a, _, errOut := consentApp("")
	if code := a.run(context.Background(), []string{"agent", "suggest-run", "--cmd", "ls"}); code != 1 || !strings.Contains(errOut.String(), "plan") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

func TestSuggestRunToolValidates(t *testing.T) {
	a, _, _ := consentApp("")
	for _, tool := range a.channelAgentTools() {
		if tool.Name != "suggest_run" {
			continue
		}
		if text, isErr := tool.Run(context.Background(), json.RawMessage(`{"command":"  "}`)); !isErr || !strings.Contains(text, "command") {
			t.Fatalf("empty command: %q %v", text, isErr)
		}
		return
	}
	t.Fatal("suggest_run tool missing")
}
