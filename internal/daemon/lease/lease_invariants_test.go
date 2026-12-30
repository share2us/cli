// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
	"time"
)

// Invariants checked after every event of a random sequence (design "Invariants", with owner decision 2026-12-30
// for invariant 5: exactly one final status, plus at most one late follow-up):
//   - the window guard is on exactly while any lease in that window is open, and the GuardChanged stream agrees;
//   - every ended lease got exactly one final status; no request gets two finals or two late follow-ups, and a
//     late follow-up only follows a final;
//   - a task is pasted at most once (restarts included) and reminded at most once;
//   - Esc is pressed only for an owned lease that was the only open lease in its window;
//   - Stop and Quiet never end an unreported lease that has no proven turn (pending, typed, interrupted, reminded).

var (
	fuzzReqs    = []string{"R0", "R1", "R2", "R3", "R4"}
	fuzzWindows = []string{"W1", "W2"}
	fuzzIDs     = []string{"P0", "P1", "P2", "P3"}
)

func fuzzWindow(req string) string { return fuzzWindows[int(req[1]-'0')%2] }

type invChecker struct {
	t         *testing.T
	h         *harness
	guard     map[string]bool
	finals    map[string]int
	lates     map[string]int
	pastes    map[string]int
	reminds   map[string]int
	trace     []string
	delivered map[string]bool
}

func (c *invChecker) fail(format string, a ...any) {
	c.t.Helper()
	c.t.Fatalf("%s\ntrace:\n%v", fmt.Sprintf(format, a...), c.trace)
}

func (c *invChecker) absorb(effs []Effect) {
	for _, e := range effs {
		switch v := e.(type) {
		case GuardChanged:
			c.guard[v.Window] = v.On
		case SendStatus:
			if v.LateFollowUp {
				c.lates[v.Request]++
				if c.finals[v.Request] == 0 {
					c.fail("late follow-up for %s before any final", v.Request)
				}
			} else if v.Status != StatusWaiting {
				c.finals[v.Request]++
			}
		case Paste:
			c.pastes[v.Request]++
		case TypeText:
			c.reminds[v.Request]++
		}
	}
}

func (c *invChecker) check() {
	c.t.Helper()
	for _, w := range fuzzWindows {
		open := c.h.m.OpenIn(w) > 0
		if c.h.m.GuardOn(w) != open {
			c.fail("GuardOn(%s)=%v but open leases=%v", w, c.h.m.GuardOn(w), open)
		}
		if c.guard[w] != open {
			c.fail("guard effects say %s on=%v but open leases=%v", w, c.guard[w], open)
		}
	}
	for _, r := range fuzzReqs {
		if c.finals[r] > 1 {
			c.fail("%s got %d final statuses", r, c.finals[r])
		}
		if c.lates[r] > 1 {
			c.fail("%s got %d late follow-ups", r, c.lates[r])
		}
		if c.pastes[r] > 1 {
			c.fail("%s pasted %d times", r, c.pastes[r])
		}
		if c.reminds[r] > 1 {
			c.fail("%s reminded %d times", r, c.reminds[r])
		}
		if l, ok := c.h.m.Get(r); ok && l.State == Ended && c.finals[r] != 1 {
			c.fail("%s ended with %d final statuses", r, c.finals[r])
		}
	}
}

func snapshotStates(m *Manager) map[string]Lease {
	out := map[string]Lease{}
	for _, r := range fuzzReqs {
		if l, ok := m.Get(r); ok {
			out[r] = l
		}
	}
	return out
}

func runInvariants(t *testing.T, ops []byte) {
	h := newHarness(t)
	c := &invChecker{t: t, h: h, guard: map[string]bool{}, finals: map[string]int{}, lates: map[string]int{},
		pastes: map[string]int{}, reminds: map[string]int{}, delivered: map[string]bool{}}
	for i := 0; i+1 < len(ops); i += 2 {
		op, arg := ops[i], ops[i+1]
		req := fuzzReqs[int(arg)%len(fuzzReqs)]
		win := fuzzWindow(req)
		id := fuzzIDs[int(arg>>3)%len(fuzzIDs)]
		flag := arg&0x80 != 0
		before := snapshotStates(h.m)
		var effs []Effect
		var name string
		switch op % 22 {
		case 0, 1:
			name = "Deliver"
			// A request id is delivered once; the daemon (not this machine) dedups across restarts, which drop
			// ended leases.
			if c.delivered[req] {
				break
			}
			c.delivered[req] = true
			effs = h.m.Deliver(Delivery{Request: req, Window: win, Agent: Claude, PID: 1 + int((arg>>5)&1), ProcStart: 2, Busy: flag, Dialog: arg&0x40 != 0})
		case 2:
			name = "PasteResult"
			effs = h.m.PasteResult(req, !flag)
		case 3:
			name = "UPS"
			prompt := "owner prompt"
			if arg&0x40 != 0 {
				prompt = "task request_id " + req
			}
			effs = h.m.UserPromptSubmit(win, id, prompt, flag)
		case 4:
			name = "PreToolUse"
			effs = h.m.PreToolUse(win, id)
		case 5, 6:
			name = "Report"
			effs = h.m.Report(req, "rep-"+req)
		case 7:
			name = "Stop"
			effs = h.m.Stop(win, id, "last")
		case 8:
			name = "Quiet"
			effs = h.m.Quiet(win)
		case 9:
			name = "Idle"
			input := ""
			if flag {
				input = "draft " + req
			}
			effs = h.m.Idle(win, input, arg&0x40 != 0)
		case 10:
			name = "Interrupt"
			effs = h.m.Interrupt(win, id)
		case 11:
			name = "SessionEnd"
			effs = h.m.SessionEnd(win)
		case 12:
			name = "ProcessGone"
			effs = h.m.ProcessGone(win, 1+int((arg>>5)&1), 2)
		case 13:
			name = "Release"
			effs = h.m.Release(req)
		case 14:
			name = "ForceSend"
			effs = h.m.ForceSend(req)
		case 15:
			name = "Cancel"
			effs = h.m.Cancel(req)
		case 16:
			name = "Deadline"
			effs = h.m.Deadline(req)
		case 17:
			name = "Stale"
			effs = h.m.Stale()
		case 18:
			name = "Screen"
			effs = h.m.Screen(win, flag, arg&0x40 != 0)
		case 19:
			name = "Restart"
			path := filepath.Join(h.dir, "leases.json")
			if err := Save(path, h.m.Persisted()); err != nil {
				t.Fatal(err)
			}
			ls, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			h.m = NewManager(h.clock)
			c.guard = map[string]bool{} // a new daemon starts with no guards up
			effs = h.m.Restore(ls, func(l Lease) bool { return !flag || l.PID != 1+int((arg>>5)&1) })
		default:
			name = "Advance"
			h.adv(time.Duration(arg%64) * time.Second)
		}
		c.trace = append(c.trace, fmt.Sprintf("%s(%s,%s,%s,%v)", name, req, win, id, flag))
		c.absorb(effs)
		// Esc only for an owned lease that was its window's only open lease.
		for _, e := range effs {
			if esc, ok := e.(PressEsc); ok {
				l := before[esc.Request]
				open := 0
				for _, b := range before {
					if b.Window == l.Window && b.State != Ended {
						open++
					}
				}
				if l.State != Owned || open != 1 {
					c.fail("Esc for %s from state %s with %d open leases", esc.Request, l.State, open)
				}
			}
		}
		// Stop / Quiet never end an unreported lease without a proven turn.
		if name == "Stop" || name == "Quiet" {
			for r, b := range before {
				switch b.State {
				case Pending, Typed, Interrupted, Reminded:
					if l, _ := h.m.Get(r); l.State == Ended {
						c.fail("%s on %s ended unreported %s lease %s", name, win, b.State, r)
					}
				}
			}
		}
		c.check()
	}
}

func TestLease_RandomSequencesKeepInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(20261230))
	for i := 0; i < 1500; i++ {
		ops := make([]byte, 2*(10+rng.Intn(80)))
		rng.Read(ops)
		t.Run(fmt.Sprint(i), func(t *testing.T) { runInvariants(t, ops) })
	}
}

func FuzzLeaseInvariants(f *testing.F) {
	f.Add([]byte{0, 0, 2, 0, 3, 8, 5, 0, 7, 8, 20, 10, 8, 0})
	f.Add([]byte{3, 0, 0, 0x80, 2, 0, 15, 0, 5, 0, 19, 0, 9, 0, 20, 63, 9, 0})
	f.Add([]byte{0, 1, 2, 1, 3, 1, 15, 1, 10, 1, 12, 1})
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 400 {
			ops = ops[:400]
		}
		runInvariants(t, ops)
	})
}
