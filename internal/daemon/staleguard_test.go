// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"strings"
	"testing"
	"time"
)

// A channel request is completed only by the agent's report. One answered some other way keeps the session guarded (the owner's
// own prompts included), so after a while, with a turn ended since, the owner is told once.
func TestStaleChannelGuardsAreReportedOnceAfterAgeAndATurn(t *testing.T) {
	h := newChannelHub()
	h.deliver("s1", ChannelDelivery{RequestID: "c1"})
	h.poll("s1", 111)
	now := time.Now()
	age := 30 * time.Minute

	if got := h.staleChannelGuards(now.Add(2*time.Hour), age); len(got) != 0 {
		t.Fatalf("reported a request no turn has ended for (it may still be running): %+v", got)
	}
	h.turnEndedForCaller("s1", "", true, 111, "") // a turn ended, and it was not the request's report
	if got := h.staleChannelGuards(now.Add(10*time.Minute), age); len(got) != 0 {
		t.Fatalf("reported a young request: %+v", got)
	}
	got := h.staleChannelGuards(now.Add(31*time.Minute), age)
	if len(got) != 1 || got[0].Request != "c1" || got[0].Turns != 1 || !got[0].Channel {
		t.Fatalf("stale guards = %+v", got)
	}
	if again := h.staleChannelGuards(now.Add(40*time.Minute), age); len(again) != 0 {
		t.Fatalf("the same request was reported twice: %+v", again)
	}
}

func TestStaleChannelGuardsIgnoreTypedHopsAndFinishedRequests(t *testing.T) {
	h := newChannelHub()
	h.beginTypedForProcess("s1", ChannelDelivery{RequestID: "t1"}, 111)
	h.turnEndedForCaller("s1", "", true, 111, "")
	if got := h.staleChannelGuards(time.Now().Add(3*time.Hour), time.Minute); len(got) != 0 {
		t.Fatalf("a typed hop was reported (it is watched for liveness instead): %+v", got)
	}
	h2 := newChannelHub()
	h2.deliver("s2", ChannelDelivery{RequestID: "c2"})
	h2.poll("s2", 222)
	h2.turnEndedForCaller("s2", "", true, 222, "")
	h2.Release("c2")
	if got := h2.staleChannelGuards(time.Now().Add(3*time.Hour), time.Minute); len(got) != 0 {
		t.Fatalf("a released request was reported: %+v", got)
	}
}

func TestTurnsAreCountedPerRequestAndShownInGuards(t *testing.T) {
	h := newChannelHub()
	h.deliver("s1", ChannelDelivery{RequestID: "c1"})
	h.poll("s1", 111)
	h.turnEndedForCaller("s1", "", true, 111, "")
	h.turnEndedForCaller("s1", "", true, 111, "")
	h.turnEndedForCaller("s1", "", true, 999, "") // another process's turn does not count for this request
	if g := h.Guards(); len(g) != 1 || g[0].Turns != 2 {
		t.Fatalf("guards = %+v, want 2 turns", g)
	}
}

func TestStaleGuardMessageNamesTheRequestAndTheWayOut(t *testing.T) {
	now := time.Now()
	title, body := staleGuardMessage(GuardInfo{Session: "bc844fdc-557e-4865", Request: "req-9", Since: now.Add(-47 * time.Minute)}, now, false)
	if title == "" || !strings.Contains(body, "bc844fdc") || !strings.Contains(body, "47m0s") || !strings.Contains(body, "s2u agent release req-9") {
		t.Fatalf("title %q body %q", title, body)
	}
}
