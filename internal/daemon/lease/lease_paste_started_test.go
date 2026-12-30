// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"testing"
	"time"
)

// PR #223 review round 6, finding 2: PasteTimeout runs from when the caller starts a paste (PasteStarted), so pastes
// queued for three windows behind a slow one are not timed out while they wait; one never started is bounded by
// PasteQueueTimeout.
func TestLease_PasteTimeoutRunsFromPasteStarted(t *testing.T) {
	h := newHarness(t)
	wins := []string{"w1", "w2", "w3"}
	for i, w := range wins {
		req := "R" + w
		effs := h.do(h.m.Deliver(Delivery{Request: req, Window: w, Agent: Claude, PID: 40 + i, ProcStart: 7}))
		if pastesOf(effs, req) != 1 {
			t.Fatalf("%s not pasted: %+v", req, effs)
		}
	}
	l1, _ := h.m.Get("Rw1")
	h.do(h.m.PasteStarted("Rw1", l1.PasteGen))
	h.adv(PasteTimeout + time.Second)
	for _, w := range wins {
		h.do(h.m.Screen(w, false, false))
	}
	if l, _ := h.m.Get("Rw1"); l.PasteInFlight || !l.Unverified {
		t.Fatalf("the started paste did not time out: %+v", l)
	}
	for _, req := range []string{"Rw2", "Rw3"} {
		if l, _ := h.m.Get(req); !l.PasteInFlight {
			t.Fatalf("%s timed out before it started: %+v", req, l)
		}
	}
	l2, _ := h.m.Get("Rw2")
	h.do(h.m.PasteStarted("Rw2", l2.PasteGen+1)) // a stale generation starts nothing
	h.do(h.m.PasteStarted("Rw2", l2.PasteGen))
	h.adv(PasteTimeout - time.Second)
	h.do(h.m.Screen("w2", false, false))
	if l, _ := h.m.Get("Rw2"); !l.PasteInFlight {
		t.Fatal("timed out before PasteTimeout from its start")
	}
	h.adv(2 * time.Second)
	h.do(h.m.Screen("w2", false, false))
	if l, _ := h.m.Get("Rw2"); l.PasteInFlight || !l.Unverified {
		t.Fatalf("not timed out PasteTimeout after its start: %+v", l)
	}
	// Rw3 was never started (a lost effect): PasteQueueTimeout from its emission bounds it.
	h.adv(PasteQueueTimeout)
	h.do(h.m.Screen("w3", false, false))
	if l, _ := h.m.Get("Rw3"); l.PasteInFlight || !l.Unverified {
		t.Fatalf("a never-started paste is not bounded: %+v", l)
	}
}

// Entered and Project are persisted with the lease.
func TestLease_EnteredAndProjectSurviveARestart(t *testing.T) {
	h := newHarness(t)
	h.do(h.m.Deliver(Delivery{Request: "A", Window: W, Agent: Claude, PID: 42, ProcStart: 7, Project: "/p"}))
	h.do(h.m.PasteResult("A", true))
	h.m.MarkEntered("A", true)
	path := h.dir + "/leases.json"
	if err := Save(path, h.m.Snapshot()); err != nil {
		t.Fatal(err)
	}
	snap, err := Load(path)
	if err != nil || len(snap.Leases) != 1 {
		t.Fatalf("load: %v %+v", err, snap)
	}
	if l := snap.Leases[0]; l.Entered != EnterYes || l.Project != "/p" {
		t.Fatalf("restored %+v", l)
	}
	if st := stamp(&snap.Leases[0], SendStatus{}); st.Entered != EnterYes {
		t.Fatalf("stamp lost Entered: %+v", st)
	}
}
