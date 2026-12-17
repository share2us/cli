// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// guardAskSetup binds session win-1 to an agent, holds a channel request c1 on it, and returns the runtime and fake API.
func guardAskSetup(t *testing.T) (*Runtime, *consentFake) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, _, err := BindSessionInPane(t.TempDir(), "claude", "", "win-1", nil); err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	f := &consentFake{}
	runtime.setApprovalBridge(f, nil, keyedDeps())
	runtime.hub().deliver("win-1", ChannelDelivery{RequestID: "c1"})
	runtime.hub().poll("win-1", 111)
	return runtime, f
}

func heldBy(runtime *Runtime, id string) bool {
	for _, g := range runtime.hub().Guards() {
		if g.Request == id {
			return true
		}
	}
	return false
}

// A stale guard is filed as a consent request for the bound agent: it grants nothing, names the request, and the
// owner can answer it in the app, on the portal or by email.
func TestStaleGuardIsFiledAsAConsentThatGrantsNothing(t *testing.T) {
	runtime, f := guardAskSetup(t)
	now := time.Now()
	g := GuardInfo{Session: "win-1", Request: "c1", Channel: true, Since: now.Add(-15 * time.Minute), Turns: 1}
	if !runtime.askGuardRelease(context.Background(), g, now) {
		t.Fatal("the ask was not filed")
	}
	if len(f.asked) != 1 {
		t.Fatalf("filed %d requests", len(f.asked))
	}
	got := f.asked[0]
	if got.AgentID == "" || got.SessionID != "win-1" || len(got.Commands) != 0 || got.AutoApproveMode != "" || got.AutoApproveMinutes != 0 {
		t.Fatalf("the ask must grant nothing: %+v", got)
	}
	if got.RequestID != "" {
		t.Fatalf("the ask is linked to the held request, so an approval could resume it: %+v", got)
	}
	if !strings.Contains(got.Details, "Request: c1") || !strings.Contains(got.Details, "15m0s") || !strings.Contains(got.Details, "does not allow any command") {
		t.Fatalf("details %q", got.Details)
	}
	if strings.Contains(got.Summary+got.Details, "—") {
		t.Fatalf("an em dash in UI text: %q", got.Summary)
	}
}

func TestApprovingTheAskReleasesTheRequest(t *testing.T) {
	runtime, f := guardAskSetup(t)
	now := time.Now()
	runtime.askGuardRelease(context.Background(), GuardInfo{Session: "win-1", Request: "c1", Since: now.Add(-15 * time.Minute)}, now)
	logf := func(string, ...any) {}

	f.st = clicore.ApprovalState{ID: "c-1", Status: "pending"}
	runtime.settleGuardAsks(context.Background(), logf)
	if !heldBy(runtime, "c1") || len(runtime.hub().releaseAsks()) != 1 {
		t.Fatal("a pending ask released the request or was forgotten")
	}

	f.st = clicore.ApprovalState{ID: "c-1", Status: "approved"}
	runtime.settleGuardAsks(context.Background(), logf)
	if heldBy(runtime, "c1") {
		t.Fatal("the approved ask did not release the request")
	}
	if len(runtime.hub().releaseAsks()) != 0 {
		t.Fatal("the settled ask was kept")
	}
}

func TestDeniedOrExpiredAskLeavesTheRequestHeld(t *testing.T) {
	for _, status := range []string{"denied", "expired"} {
		runtime, f := guardAskSetup(t)
		now := time.Now()
		runtime.askGuardRelease(context.Background(), GuardInfo{Session: "win-1", Request: "c1", Since: now.Add(-15 * time.Minute)}, now)
		f.st = clicore.ApprovalState{ID: "c-1", Status: status}
		runtime.settleGuardAsks(context.Background(), func(string, ...any) {})
		if !heldBy(runtime, "c1") {
			t.Fatalf("%s released the request", status)
		}
		if len(runtime.hub().releaseAsks()) != 0 {
			t.Fatalf("%s: the ask was kept", status)
		}
	}
}

// Not bound to an agent (or not signed in): nothing is filed and the caller keeps the desktop notice.
func TestGuardAskNeedsABoundAgent(t *testing.T) {
	runtime, f := guardAskSetup(t)
	now := time.Now()
	if runtime.askGuardRelease(context.Background(), GuardInfo{Session: "unbound", Request: "c1", Since: now}, now) {
		t.Fatal("filed for a session that is not bound")
	}
	if len(f.asked) != 0 || len(runtime.hub().releaseAsks()) != 0 {
		t.Fatalf("filed %+v", f.asked)
	}
}
