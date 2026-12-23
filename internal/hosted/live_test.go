// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package hosted

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestLiveClaude runs the host against a real Claude Code. It is off by default (it
// needs a signed-in claude and spends a little usage):
//
//	S2U_LIVE_CLAUDE=1 go test ./internal/hosted -run Live -v
func TestLiveClaude(t *testing.T) {
	if os.Getenv("S2U_LIVE_CLAUDE") != "1" {
		t.Skip("set S2U_LIVE_CLAUDE=1 to run against a real claude")
	}
	r := newResults()
	s, err := Start(context.Background(), Config{
		Dir:      t.TempDir(),
		Args:     []string{"--model", "haiku", "--permission-mode", "default"},
		OnResult: r.add,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(5 * time.Second)
	sub := s.Subscribe(1024)
	go func() {
		for ev := range sub.C {
			t.Logf("event %d turn=%s %s/%s", ev.Seq, ev.TurnID, ev.Type, ev.Sub)
		}
	}()
	wait := func() Result {
		select {
		case res := <-r.ch:
			t.Logf("result turn=%s owner=%s guarded=%v %s %q", res.Turn.ID, res.Turn.Owner.Kind, res.Guarded, res.Subtype, res.Text)
			return res
		case <-time.After(3 * time.Minute):
			t.Fatal("no result within 3 minutes")
			return Result{}
		}
	}

	// Two prompts queued at once run as two turns, in order.
	a, _ := s.Enqueue(Owner{Kind: OwnerLocal}, "Reply with exactly the word: alpha")
	b, _ := s.Enqueue(Owner{Kind: OwnerTask, RequestID: "live-1"}, "Reply with exactly the word: beta")
	if res := wait(); res.Turn.ID != a.ID || res.Subtype != "success" {
		t.Fatalf("first turn %+v", res)
	}
	if res := wait(); res.Turn.ID != b.ID || res.Subtype != "success" || !res.Guarded {
		t.Fatalf("second turn %+v", res)
	}

	// Interrupt stops a running command.
	slow, _ := s.Enqueue(Owner{Kind: OwnerLocal}, "Run this Bash command in the foreground now: sleep 60")
	time.Sleep(15 * time.Second)
	if ok, err := s.Interrupt(context.Background()); !ok || err != nil {
		t.Fatalf("interrupt %v %v", ok, err)
	}
	if res := wait(); res.Turn.ID != slow.ID || !res.Interrupted {
		t.Fatalf("interrupted turn %+v", res)
	}

	// A task's background command wakes the agent later, still under the task's guard.
	bg, _ := s.Enqueue(Owner{Kind: OwnerTask, RequestID: "live-2"},
		"Use the Bash tool with run_in_background set to true to run: sleep 5 && echo finished. "+
			"Then reply with the word started and end your turn without waiting.")
	if res := wait(); res.Turn.ID != bg.ID {
		t.Fatalf("background turn %+v", res)
	}
	_, guarded := s.Guard()
	t.Logf("guard right after the task's turn: %v", guarded)
	select {
	case res := <-r.ch:
		t.Logf("woken turn=%s owner=%+v inherited=%+v guarded=%v %q", res.Turn.ID, res.Turn.Owner, res.Turn.Owner.Inherited, res.Guarded, res.Text)
		if !res.Guarded {
			t.Fatal("the wake-up turn of a task's background command ran unguarded")
		}
	case <-time.After(90 * time.Second):
		t.Log("no wake-up turn within 90s (Claude did not start one by itself)")
	}
	_, guarded = s.Guard()
	t.Logf("guard after the wake-up: %v", guarded)
}
