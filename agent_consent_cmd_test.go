// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/share2us/cli-core/daemonctl"
)

func consentApp(stdin string) (app, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return app{stdin: strings.NewReader(stdin), stdout: &out, stderr: &errOut}, &out, &errOut
}

func fakeConsentDaemon(t *testing.T, statuses ...string) *[]daemonctl.Request {
	t.Helper()
	var calls []daemonctl.Request
	oldCall, oldFind, oldPoll := consentDaemonCall, consentFindSelf, consentPoll
	t.Cleanup(func() { consentDaemonCall, consentFindSelf, consentPoll = oldCall, oldFind, oldPoll })
	consentPoll = time.Millisecond
	consentFindSelf = func(context.Context) (string, error) { return "win-1", nil }
	i := 0
	consentDaemonCall = func(r daemonctl.Request) (daemonctl.Response, bool) {
		calls = append(calls, r)
		if r.Op == "consent-request" {
			b, _ := json.Marshal(map[string]any{"id": "c-1", "url": "https://portal.example/approvals/c-1/", "created": true})
			return daemonctl.Response{OK: true, Data: b}, true
		}
		st := statuses[min(i, len(statuses)-1)]
		i++
		b, _ := json.Marshal(map[string]string{"status": st, "note": "fine"})
		return daemonctl.Response{OK: true, Data: b}, true
	}
	return &calls
}

func TestConsentRequestThenWait(t *testing.T) {
	calls := fakeConsentDaemon(t, "pending", "pending", "approved")
	a, out, errOut := consentApp("the exact diff")
	code := a.run(context.Background(), []string{"agent", "consent", "request", "--summary", "Add a rule", "--details", "-", "--commands", "tailscale set , tailscale serve", "--expires", "30m", "--wait"})
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	r := (*calls)[0]
	if r.Op != "consent-request" || r.Args["session"] != "win-1" || r.Args["details"] != "the exact diff" ||
		r.Args["commands"] != "tailscale set \ntailscale serve" || r.Args["expires_minutes"] != "30" {
		t.Fatalf("request args %+v", r.Args)
	}
	if !strings.Contains(out.String(), "https://portal.example/approvals/c-1/") || !strings.Contains(out.String(), "Approved") || !strings.Contains(out.String(), "fine") {
		t.Fatalf("output %s", out)
	}
}

func TestConsentWaitExitCodes(t *testing.T) {
	for status, want := range map[string]int{"approved": 0, "denied": 1, "expired": 2} {
		fakeConsentDaemon(t, status)
		a, out, _ := consentApp("")
		if code := a.run(context.Background(), []string{"agent", "consent", "wait", "c-1"}); code != want {
			t.Errorf("%s: exit %d (%s)", status, code, out)
		}
	}
	fakeConsentDaemon(t, "pending")
	a, out, _ := consentApp("")
	if code := a.run(context.Background(), []string{"agent", "consent", "wait", "c-1", "--timeout", "20ms"}); code != 2 || !strings.Contains(out.String(), "No answer yet") {
		t.Fatalf("timeout: %d %s", code, out)
	}
}

func TestConsentRequestRefusesSecretsAndBadInput(t *testing.T) {
	calls := fakeConsentDaemon(t, "approved")
	a, _, errOut := consentApp("token ghp_u8jzPde0IgxLd6GncfBAepfJBd0Kh8oOOL8d")
	if code := a.run(context.Background(), []string{"agent", "consent", "request", "--summary", "deploy", "--details", "-"}); code != 1 || !strings.Contains(errOut.String(), "secret") {
		t.Fatalf("secret: %d %s", code, errOut)
	}
	for _, args := range [][]string{
		{"request"},
		{"request", "--summary", strings.Repeat("x", 301)},
		{"request", "--summary", "ok", "--expires", "48h"},
		{"request", "--summary", "ok", "--bogus"},
		{"wait"},
	} {
		a, _, _ := consentApp("")
		if code := a.run(context.Background(), append([]string{"agent", "consent"}, args...)); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("daemon called for refused input: %+v", *calls)
	}
}
