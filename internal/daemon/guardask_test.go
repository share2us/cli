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
	if !runtime.askGuardRelease(context.Background(), g, now, func(string, ...any) {}) {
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
	if !strings.Contains(got.Details, "Request: c1") || !strings.Contains(got.Details, g.Since.UTC().Format("2006-01-02 15:04 UTC")) || !strings.Contains(got.Details, "does not allow any command") {
		t.Fatalf("details %q", got.Details)
	}
	// A later sweep asks with the same text, so the API finds the open request instead of filing a second one.
	_, d1 := guardReleaseText(g, "proj", "bob", now)
	_, d2 := guardReleaseText(g, "proj", "bob", now.Add(20*time.Minute))
	if d1 != d2 {
		t.Fatalf("release text changes between sweeps:\n%q\n%q", d1, d2)
	}
	if strings.Contains(got.Summary+got.Details, "—") {
		t.Fatalf("an em dash in UI text: %q", got.Summary)
	}
}

func TestApprovingTheAskReleasesTheRequest(t *testing.T) {
	runtime, f := guardAskSetup(t)
	now := time.Now()
	runtime.askGuardRelease(context.Background(), GuardInfo{Session: "win-1", Request: "c1", Since: now.Add(-15 * time.Minute)}, now, func(string, ...any) {})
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
		runtime.askGuardRelease(context.Background(), GuardInfo{Session: "win-1", Request: "c1", Since: now.Add(-15 * time.Minute)}, now, func(string, ...any) {})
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
	if runtime.askGuardRelease(context.Background(), GuardInfo{Session: "unbound", Request: "c1", Since: now}, now, func(string, ...any) {}) {
		t.Fatal("filed for a session that is not bound")
	}
	if len(f.asked) != 0 || len(runtime.hub().releaseAsks()) != 0 {
		t.Fatalf("filed %+v", f.asked)
	}
}

type flakyConsent struct {
	consentFake
	fail error
}

func (f *flakyConsent) RequestConsent(ctx context.Context, in clicore.ConsentRequest) (string, string, bool, error) {
	if f.fail != nil {
		return "", "", false, f.fail
	}
	return f.consentFake.RequestConsent(ctx, in)
}

// A failed ask is not final: the request is tried again after the retry window, until it is filed.
func TestFailedAskIsRetriedUntilFiled(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, _, err := BindSessionInPane(t.TempDir(), "claude", "", "win-1", nil); err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	f := &flakyConsent{fail: context.DeadlineExceeded}
	runtime.setApprovalBridge(f, nil, keyedDeps())
	h := runtime.hub()
	h.deliver("win-1", ChannelDelivery{RequestID: "c1"})
	h.poll("win-1", 111)
	h.turnEndedForCaller("win-1", "", true, 111, "")
	now := time.Now().Add(15 * time.Minute)
	logged := 0
	logf := func(string, ...any) { logged++ }

	first := h.unaskedStaleGuards(now, 10*time.Minute, 5*time.Minute)
	if len(first) != 1 || runtime.askGuardRelease(context.Background(), first[0], now, logf) || logged != 1 {
		t.Fatalf("first try: %+v logged=%d", first, logged)
	}
	if got := h.unaskedStaleGuards(now.Add(time.Minute), 10*time.Minute, 5*time.Minute); len(got) != 0 {
		t.Fatalf("retried inside the window: %+v", got)
	}
	f.fail = nil
	retry := h.unaskedStaleGuards(now.Add(6*time.Minute), 10*time.Minute, 5*time.Minute)
	if len(retry) != 1 || !runtime.askGuardRelease(context.Background(), retry[0], now, logf) {
		t.Fatalf("retry: %+v", retry)
	}
	if got := h.unaskedStaleGuards(now.Add(20*time.Minute), 10*time.Minute, 5*time.Minute); len(got) != 0 {
		t.Fatalf("asked again after it was filed: %+v", got)
	}
}

// The held request ended another way (the agent reported, the owner released it by hand): the ask is dropped, and the
// owner's approval of an ask for a finished request does nothing.
func TestAskIsDroppedWhenTheRequestEndsAnotherWay(t *testing.T) {
	runtime, f := guardAskSetup(t)
	now := time.Now()
	runtime.askGuardRelease(context.Background(), GuardInfo{Session: "win-1", Request: "c1", Since: now.Add(-15 * time.Minute)}, now, func(string, ...any) {})
	if !runtime.hub().Release("c1") {
		t.Fatal("setup: the request was not active")
	}
	f.st = clicore.ApprovalState{ID: "c-1", Status: "pending"}
	runtime.settleGuardAsks(context.Background(), func(string, ...any) {})
	if len(runtime.hub().releaseAsks()) != 0 {
		t.Fatal("the ask for a finished request was kept")
	}
}

func TestPlainDuration(t *testing.T) {
	for in, want := range map[time.Duration]string{
		20 * time.Second: "under a minute", 10 * time.Minute: "10 minutes", time.Minute: "1 minute",
		time.Hour: "1 hour", 65 * time.Minute: "1 hour 5 minutes", 3 * time.Hour: "3 hours",
	} {
		if got := plainDuration(in); got != want {
			t.Errorf("%v: %q, want %q", in, got, want)
		}
	}
}

func TestStaleGuardMessageMentionsTheAppOnlyWhenAsked(t *testing.T) {
	now := time.Now()
	g := GuardInfo{Session: "bc844fdc-557e-4865", Request: "req-9", Since: now.Add(-12 * time.Minute)}
	_, plain := staleGuardMessage(g, now, false)
	_, asked := staleGuardMessage(g, now, true)
	if strings.Contains(plain, "app") || !strings.Contains(asked, "Share2Us app") {
		t.Fatalf("plain %q asked %q", plain, asked)
	}
	if !strings.HasSuffix(plain, "s2u agent release req-9") || !strings.HasSuffix(asked, "s2u agent release req-9") {
		t.Fatalf("the command must end the notice so it copies cleanly: %q / %q", plain, asked)
	}
}
