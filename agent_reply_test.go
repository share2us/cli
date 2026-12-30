// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/share2us/cli/internal/daemon"
)

func TestWithReplyFooter(t *testing.T) {
	got := withReplyFooter("check nginx\n", false)
	if !strings.HasPrefix(got, "check nginx\n\n") || !strings.HasSuffix(got, replyFooter) {
		t.Fatalf("got %q", got)
	}
	if withReplyFooter(got, false) != got {
		t.Fatal("footer added twice")
	}
	if withReplyFooter("drop this", true) != "drop this" {
		t.Fatal("an inbox drop runs nothing, so it gets no reply instruction")
	}
}

func TestLaunchSettingsUseTheV2SessionHook(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	_, settings, err := daemon.WriteChannelLaunchConfig("/usr/bin/s2u", true)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(settings)
	// The long approval hold is only for the hook name that comes with the long timeout.
	if !strings.Contains(string(b), "agent hook "+daemon.PreToolUseHookV2) || !strings.Contains(string(b), `"timeout": 240`) {
		t.Fatalf("pre-tool-use hook without its timeout: %s", b)
	}
	if !strings.Contains(string(b), "agent hook "+daemon.SessionStartHookV2) || !strings.Contains(string(b), "agent hook user-prompt-submit") {
		t.Fatalf("settings = %s", b)
	}
}
