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

// Abandoning a hop the agent already reported (its turn was found to be over without a matching Stop) sends the
// report, not a failure. The guard ends as for any abandon.
func TestAbandoningAReportedHopSendsItsReport(t *testing.T) {
	h := newChannelHub()
	result, aborted, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.reportFromCaller("req-1", "the answer", 123)
	if !h.abandonTypedFromCaller("s1", "req-1", 123) {
		t.Fatal("abandon refused")
	}
	select {
	case got := <-result:
		if !strings.Contains(got, "the answer") || !strings.Contains(got, typedEndedEarlyNote) {
			t.Fatalf("result = %q", got)
		}
	default:
		t.Fatal("no result")
	}
	select {
	case <-aborted:
		t.Fatal("a reported hop was failed as abandoned")
	default:
	}
	if active, _ := h.guarded("s1"); active {
		t.Fatal("still guarded")
	}
}

// An unreported hop is abandoned as before (a failure; no result).
func TestAbandoningAnUnreportedHopStillFails(t *testing.T) {
	h := newChannelHub()
	result, aborted, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.abandonTypedFromCaller("s1", "req-1", 123)
	select {
	case <-aborted:
	default:
		t.Fatal("not abandoned")
	}
	select {
	case <-result:
		t.Fatal("an unreported abandoned hop was reported done")
	default:
	}
}

// A typed hop's report leaves the device only after the secret scan, like a transcript reply.
func TestTypedReportIsScannedForSecrets(t *testing.T) {
	h := newChannelHub()
	result, _, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.reportFromCaller("req-1", "here: export AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE", 123)
	h.turnEndedForCaller("s1", "req-1", true, 123, "")
	var got string
	select {
	case got = <-result:
	default:
		t.Fatal("reported hop not completed")
	}
	if strings.Contains(got, "AKIA") || !strings.Contains(got, "withheld") {
		t.Fatalf("result = %q", got)
	}
}

// A hop given up by the idle rule after the agent reported it ends with that report (scanned), not a failure.
func TestTakeTypedReport(t *testing.T) {
	h := newChannelHub()
	h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	if _, ok := h.takeTypedReport("req-1"); ok {
		t.Fatal("an unreported hop has no report to take")
	}
	h.reportFromCaller("req-1", "the answer", 123)
	out, ok := h.takeTypedReport("req-1")
	if !ok || !strings.Contains(out, "the answer") || !strings.Contains(out, typedEndedEarlyNote) {
		t.Fatalf("out = %q ok = %v", out, ok)
	}
	if active, _ := h.guarded("s1"); active {
		t.Fatal("still guarded after its report was taken")
	}
	h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-2"}, 123)
	h.reportFromCaller("req-2", "export AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE", 123)
	if out, _ := h.takeTypedReport("req-2"); strings.Contains(out, "AKIA") {
		t.Fatalf("unscanned report: %q", out)
	}
}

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

// Every other way a typed hop ends (owner release, Force send, its session ending or restarting) sends the answer the
// agent already reported, noted as ended early, not a failure.
func TestOtherEndsOfAReportedHopSendItsReport(t *testing.T) {
	for name, end := range map[string]func(h *channelHub){
		"release":    func(h *channelHub) { h.Release("req-1") },
		"force send": func(h *channelHub) { h.abandonAllTyped("s1") },
		"session ended": func(h *channelHub) {
			h.mu.Lock()
			h.endLocked("req-1", "The Claude session ended before the agent reported a result for the request.")
			h.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newChannelHub()
			result, aborted, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
			h.reportFromCaller("req-1", "the answer", 123)
			end(h)
			select {
			case got := <-result:
				if !strings.Contains(got, "the answer") || !strings.Contains(got, typedEndedEarlyNote) || strings.Contains(got, "before the agent reported") {
					t.Fatalf("result = %q", got)
				}
			default:
				t.Fatal("no result")
			}
			select {
			case <-aborted:
				t.Fatal("failed instead of sending the report")
			default:
			}
			if active, _ := h.guarded("s1"); active {
				t.Fatal("still guarded")
			}
		})
	}
}

// Its own turn's Stop sends a report as is, with no note.
func TestReportAtItsOwnStopHasNoNote(t *testing.T) {
	h := newChannelHub()
	result, _, _ := h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "req-1"}, 123)
	h.reportFromCaller("req-1", "the answer", 123)
	h.turnEndedForCaller("s1", "req-1", true, 123, "last message")
	if got := <-result; got != "the answer" {
		t.Fatalf("result = %q", got)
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

// A long report keeps its ended-early note through the final cap.
func TestEndedEarlyNoteSurvivesTheCap(t *testing.T) {
	out := typedReportForSender(strings.Repeat("a ", maxReportedResult), typedEndedEarlyNote)
	// As the delivery path builds it: a denied-call prefix in front, then the final cap.
	out = capReply(annotateDenied(out, []string{"Bash: rm -rf build"}, nil))
	if !strings.Contains(out, typedEndedEarlyNote) {
		t.Fatalf("note dropped: %q", out[:120])
	}
}
