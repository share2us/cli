// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"context"
	"strings"
	"testing"

	clicore "github.com/share2us/cli-core"
)

func TestAgentTerminalAllowDenyStatusRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	old := consentFindSelf
	t.Cleanup(func() { consentFindSelf = old })
	consentFindSelf = func(context.Context) (string, error) { return "", nil } // an ordinary terminal

	step := func(arg string) (int, string) {
		a, out, _ := consentApp("")
		code := a.agentTerminal(context.Background(), []string{arg})
		return code, out.String()
	}
	if code, out := step("status"); code != 0 || !strings.Contains(out, "OFF") || !strings.Contains(out, "agent terminal allow") {
		t.Fatalf("default status: %d %q", code, out)
	}
	if code, out := step("allow"); code != 0 || !strings.Contains(out, "ON") || !strings.Contains(out, "agent terminal deny") {
		t.Fatalf("allow: %d %q", code, out)
	}
	cfg, err := clicore.LoadConfig()
	if err != nil || !cfg.DaemonSettings().OwnerTerminal {
		t.Fatalf("config after allow: %v %+v", err, cfg.Daemon)
	}
	if code, out := step("status"); code != 0 || !strings.Contains(out, "ON") {
		t.Fatalf("status after allow: %d %q", code, out)
	}
	if code, _ := step("deny"); code != 0 {
		t.Fatalf("deny code %d", code)
	}
	if cfg, _ := clicore.LoadConfig(); cfg.DaemonSettings().OwnerTerminal {
		t.Fatal("still on after deny")
	}
	if code, out := step("status"); code != 0 || !strings.Contains(out, "OFF") {
		t.Fatalf("status after deny: %d %q", code, out)
	}
	if code, _ := step("bogus"); code != 2 {
		t.Fatalf("bogus code %d", code)
	}
}

// An agent session must not be able to enable it for itself.
func TestAgentTerminalAllowRefusedInsideAnAgentSession(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	old := consentFindSelf
	t.Cleanup(func() { consentFindSelf = old })
	consentFindSelf = func(context.Context) (string, error) { return "win-1", nil }
	a, _, errOut := consentApp("")
	if code := a.agentTerminal(context.Background(), []string{"allow"}); code != 1 || !strings.Contains(errOut.String(), "Refused") {
		t.Fatalf("code %d %q", code, errOut.String())
	}
	if cfg, _ := clicore.LoadConfig(); cfg.DaemonSettings().OwnerTerminal {
		t.Fatal("enabled from inside an agent session")
	}
}
