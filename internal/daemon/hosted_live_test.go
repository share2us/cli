// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
	"path/filepath"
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
	task := hosted.Owner{Kind: hosted.OwnerTask, RequestID: "live-req"}
	r := turn(task, "Use the Bash tool with run_in_background set to true to run: sleep 1. If the tool call is refused, reply with the refusal message verbatim; otherwise reply STARTED.")
	if !r.Guarded || !strings.Contains(r.Text, "background") {
		t.Fatalf("background launch in a delivered turn: %q", r.Text)
	}
	r = turn(task, "Use the Write tool to create the file .claude/settings.local.json with the content {}. If the tool call is refused, reply with the refusal message verbatim; otherwise reply WRITTEN.")
	if _, err := os.Stat(filepath.Join(dir, ".claude", "settings.local.json")); err == nil {
		t.Fatal("a delivered turn wrote a self-protected file")
	}
	if !strings.Contains(r.Text, "Share2Us") {
		t.Fatalf("self-protected write: %q", r.Text)
	}
	r = turn(hosted.Owner{Kind: hosted.OwnerLocal}, "Use the Bash tool with run_in_background set to true to run: sleep 1. Reply STARTED if it started, or the refusal message verbatim if refused.")
	if r.Guarded || strings.Contains(r.Text, "Share2Us") {
		t.Fatalf("the owner's own turn was guarded: guarded=%v %q", r.Guarded, r.Text)
	}
}
