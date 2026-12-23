// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package hosted

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary doubles as a fake agent: run with S2U_FAKE_AGENT=1 it speaks the
// stream-json protocol the way Claude Code 2.1.357 does (testdata), driven by words
// in the prompt:
//
//	SLOW   the turn runs until it is interrupted
//	EXIT   the process exits in the middle of the turn
//	AUTO   after the result, the agent starts a turn by itself
//	MIDTURN the agent reports, on its next result, any user line it saw mid-turn
func TestMain(m *testing.M) {
	if os.Getenv("S2U_FAKE_AGENT") == "1" {
		fakeAgent()
		return
	}
	os.Exit(m.Run())
}

func fakeAgent() {
	session := "fake-session"
	for i, a := range os.Args {
		if a == "--resume" && i+1 < len(os.Args) {
			session = os.Args[i+1]
		}
	}
	out := bufio.NewWriter(os.Stdout)
	emit := func(v map[string]any) {
		v["session_id"] = session
		b, _ := json.Marshal(v)
		out.Write(append(b, '\n'))
		out.Flush()
	}
	fmt.Fprintln(out, "a stray line that is not json")
	out.Flush()
	lines := make(chan map[string]any)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(nil, 8<<20)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				lines <- m
			}
		}
		close(lines)
	}()
	content := func(m map[string]any) string {
		msg, _ := m["message"].(map[string]any)
		s, _ := msg["content"].(string)
		return s
	}
	var pending []map[string]any
	next := func() (map[string]any, bool) {
		if len(pending) > 0 {
			m := pending[0]
			pending = pending[1:]
			return m, true
		}
		m, ok := <-lines
		return m, ok
	}
	for {
		m, ok := next()
		if !ok {
			return
		}
		if m["type"] != "user" {
			continue
		}
		prompt := content(m)
		emit(map[string]any{"type": "system", "subtype": "init", "cwd": ".", "permissionMode": "default"})
		emit(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant",
			"content": []any{map[string]any{"type": "text", "text": "echo: " + prompt}}}})
		if strings.Contains(prompt, "EXIT") {
			os.Exit(3)
		}
		var midturn []string
		if strings.Contains(prompt, "SLOW") || strings.Contains(prompt, "MIDTURN") {
			deadline := time.After(200 * time.Millisecond)
			if strings.Contains(prompt, "SLOW") {
				deadline = nil
			}
		wait:
			for {
				select {
				case c, ok := <-lines:
					if !ok {
						return
					}
					if c["type"] == "control_request" {
						req, _ := c["request"].(map[string]any)
						if req["subtype"] == "interrupt" {
							emit(map[string]any{"type": "control_response", "response": map[string]any{
								"subtype": "success", "request_id": c["request_id"],
								"response": map[string]any{"still_queued": []any{}}}})
							emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true,
								"terminal_reason": "aborted_tools"})
							break wait
						}
					}
					if c["type"] == "user" {
						midturn = append(midturn, content(c))
					}
				case <-deadline:
					break wait
				}
			}
			if strings.Contains(prompt, "SLOW") {
				continue
			}
		}
		if strings.Contains(prompt, "AUTO") {
			// A Bash command run in the background: still open when the turn ends.
			emit(map[string]any{"type": "system", "subtype": "task_started", "task_id": "bg1", "is_backgrounded": true})
		}
		text := "done: " + prompt
		if len(midturn) > 0 {
			text += " | absorbed: " + strings.Join(midturn, ",")
		}
		emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": text})
		if strings.Contains(prompt, "AUTO") {
			time.Sleep(300 * time.Millisecond)
			emit(map[string]any{"type": "system", "subtype": "task_notification", "task_id": "bg1", "status": "completed"})
			emit(map[string]any{"type": "system", "subtype": "init", "cwd": "."})
			emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "background task finished"})
		}
	}
}

type results struct {
	mu  sync.Mutex
	got []Result
	ch  chan Result
}

func newResults() *results { return &results{ch: make(chan Result, 64)} }

func (r *results) add(res Result) {
	r.mu.Lock()
	r.got = append(r.got, res)
	r.mu.Unlock()
	r.ch <- res
}

func (r *results) next(t *testing.T) Result {
	t.Helper()
	select {
	case res := <-r.ch:
		return res
	case <-time.After(10 * time.Second):
		t.Fatal("no result within 10s")
		return Result{}
	}
}

func start(t *testing.T, cfg Config) (*Session, *results) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r := newResults()
	cfg.Command = exe
	cfg.Env = append(os.Environ(), "S2U_FAKE_AGENT=1")
	cfg.OnResult = r.add
	s, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(2 * time.Second) })
	return s, r
}

var owner = Owner{Kind: OwnerLocal}

func TestTurnsRunOneAtATimeInOrder(t *testing.T) {
	s, r := start(t, Config{})
	task := Owner{Kind: OwnerTask, RequestID: "req-1", From: "laptop"}
	// The second and third prompts are queued while the first turn runs; none of them
	// may reach the agent before the turn before it has ended.
	t1, _ := s.Enqueue(owner, "first MIDTURN")
	t2, _ := s.Enqueue(task, "second")
	t3, _ := s.Enqueue(owner, "third")
	if q := s.Queued(); len(q) != 2 || q[0].ID != t2.ID || q[1].ID != t3.ID {
		t.Fatalf("queue = %+v, want the second and third turns", q)
	}
	for _, want := range []Turn{t1, t2, t3} {
		res := r.next(t)
		if res.Turn.ID != want.ID || res.Subtype != "success" {
			t.Fatalf("result %+v, want turn %s success", res, want.ID)
		}
		if res.Text != "done: "+want.Prompt {
			t.Fatalf("turn %s text %q: a queued prompt reached the agent while a turn ran", want.ID, res.Text)
		}
		if res.Turn.Owner != want.Owner {
			t.Fatalf("turn %s owner %+v, want %+v", want.ID, res.Turn.Owner, want.Owner)
		}
	}
	if !task.Guarded() || owner.Guarded() {
		t.Fatal("a task turn must be guarded and an owner turn not")
	}
	if got := s.SessionID(); got != "fake-session" {
		t.Fatalf("session id %q", got)
	}
}

func TestInterruptEndsTheRunningTurnAndTheNextOneStarts(t *testing.T) {
	s, r := start(t, Config{})
	slow, _ := s.Enqueue(owner, "SLOW")
	next, _ := s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-2"}, "after")
	waitFor(t, func() bool { cur, ok := s.Current(); return ok && cur.ID == slow.ID })
	ok, err := s.Interrupt(context.Background())
	if !ok || err != nil {
		t.Fatalf("interrupt = %v, %v", ok, err)
	}
	res := r.next(t)
	if res.Turn.ID != slow.ID || !res.Interrupted || res.Subtype != "error_during_execution" {
		t.Fatalf("interrupted result %+v", res)
	}
	res = r.next(t)
	if res.Turn.ID != next.ID || res.Interrupted || res.Text != "done: after" {
		t.Fatalf("next result %+v", res)
	}
	if ok, _ := s.Interrupt(context.Background()); ok {
		t.Fatal("interrupt with no turn running reported true")
	}
}

func TestWithdrawRemovesOnlyAQueuedTurn(t *testing.T) {
	s, r := start(t, Config{})
	running, _ := s.Enqueue(owner, "SLOW")
	queued, _ := s.Enqueue(owner, "never")
	waitFor(t, func() bool { _, ok := s.Current(); return ok })
	if s.Withdraw(running.ID) {
		t.Fatal("withdrew the running turn")
	}
	if !s.Withdraw(queued.ID) || len(s.Queued()) != 0 {
		t.Fatal("could not withdraw the queued turn")
	}
	if _, err := s.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res := r.next(t); res.Turn.ID != running.ID {
		t.Fatalf("result %+v", res)
	}
	select {
	case res := <-r.ch:
		t.Fatalf("the withdrawn turn ran: %+v", res)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestATaskBackgroundWorkWakesTheAgentUnderTheTasksGuard(t *testing.T) {
	s, r := start(t, Config{})
	task := Owner{Kind: OwnerTask, RequestID: "req-3"}
	first, _ := s.Enqueue(task, "AUTO")
	if res := r.next(t); res.Turn.ID != first.ID || !res.Guarded {
		t.Fatalf("result %+v", res)
	}
	// No turn runs, but the task's background command does: the guard holds.
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("guard lifted while the task's background command still runs")
	}
	auto := r.next(t)
	if auto.Turn.Owner.Kind != OwnerAgent || !auto.Guarded || auto.Turn.Owner.Inherited == nil ||
		auto.Turn.Owner.Inherited.RequestID != "req-3" {
		t.Fatalf("agent-started turn %+v, want it guarded as the task", auto)
	}
	later, _ := s.Enqueue(owner, "later")
	if res := r.next(t); res.Turn.ID != later.ID || res.Guarded {
		t.Fatalf("owner turn after the background work ended: %+v, want it unguarded", res)
	}
}

// The owner's prompt is sent right after the task's turn ends, before its background
// task finishes. Claude may then take the task's notification into the owner's turn,
// so everything up to the turn that started after the notification runs guarded.
func TestAnOwnerTurnThatMayAbsorbATasksWakeUpIsGuarded(t *testing.T) {
	s, r := start(t, Config{})
	first, _ := s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-4"}, "AUTO")
	s.Enqueue(owner, "later")
	if res := r.next(t); res.Turn.ID != first.ID {
		t.Fatalf("result %+v", res)
	}
	var sawLater bool
	for !sawLater {
		res := r.next(t)
		if !res.Guarded {
			t.Fatalf("turn %+v ran unguarded while the task's background work could be in it", res)
		}
		if res.Turn.Owner.Kind == OwnerAgent && (res.Turn.Owner.Inherited == nil || res.Turn.Owner.Inherited.RequestID != "req-4") {
			t.Fatalf("agent-started turn %+v, want it shown as the task's", res.Turn.Owner)
		}
		sawLater = strings.Contains(res.Text, "done: later")
	}
	_, guarded := s.Guard()
	again, _ := s.Enqueue(owner, "again")
	if res := r.next(t); guarded || res.Turn.ID != again.ID || res.Guarded {
		t.Fatalf("guard stuck after the wake-up was taken in: idle guard %v, result %+v", guarded, res)
	}
}

func TestProcessExitEndsTheRunningTurn(t *testing.T) {
	s, r := start(t, Config{})
	t1, _ := s.Enqueue(owner, "EXIT")
	res := r.next(t)
	if res.Turn.ID != t1.ID || res.Subtype != "exited" || !res.IsError {
		t.Fatalf("result %+v", res)
	}
	<-s.Done()
	if _, err := s.Enqueue(owner, "too late"); err != ErrClosed {
		t.Fatalf("enqueue after exit = %v", err)
	}
}

func TestResumePassesTheSessionID(t *testing.T) {
	s, r := start(t, Config{SessionID: "resumed-id"})
	if got := s.SessionID(); got != "resumed-id" {
		t.Fatalf("session id before the first turn %q", got)
	}
	s.Enqueue(owner, "hi")
	if res := r.next(t); res.SessionID != "resumed-id" {
		t.Fatalf("result session %q", res.SessionID)
	}
}

func TestSubscribersGetHistoryThenLiveEventsTaggedWithTheTurn(t *testing.T) {
	s, r := start(t, Config{History: 3})
	t1, _ := s.Enqueue(owner, "one")
	r.next(t)
	sub := s.Subscribe(16)
	defer sub.Stop()
	var hist []Event
	for len(hist) < 3 {
		hist = append(hist, <-sub.C)
	}
	if hist[2].Type != "result" || hist[2].TurnID != t1.ID {
		t.Fatalf("history %+v, want the last 3 events ending with turn %s's result", hist, t1.ID)
	}
	t2, _ := s.Enqueue(owner, "two")
	for {
		ev := <-sub.C
		if ev.Type == "assistant" {
			if ev.TurnID != t2.ID || !strings.Contains(string(ev.Raw), "echo: two") {
				t.Fatalf("live event %+v", ev)
			}
			break
		}
	}
}

func TestASlowSubscriberIsDroppedNotWaitedFor(t *testing.T) {
	s, r := start(t, Config{History: 1})
	sub := s.Subscribe(1) // never read
	for i := 0; i < 3; i++ {
		s.Enqueue(owner, fmt.Sprint("turn ", i))
	}
	for i := 0; i < 3; i++ {
		r.next(t)
	}
	n := 0
	for range sub.C { // closed once dropped
		n++
	}
	if n > 2 {
		t.Fatalf("got %d events on a 1-event buffer", n)
	}
}

func TestRecordedClaudeStreamParses(t *testing.T) {
	raw, err := os.ReadFile("testdata/claude-2.1.357.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var h header
		if err := json.Unmarshal([]byte(line), &h); err != nil {
			t.Fatal(err)
		}
		if h.Type == "system" && h.Subtype == "init" || h.Type == "result" || h.Type == "control_response" {
			kinds = append(kinds, h.Type+"/"+h.Subtype+h.Response.RequestID)
		}
	}
	want := "system/init result/success system/init control_response/int-1 result/error_during_execution"
	if got := strings.Join(kinds, " "); got != want {
		t.Fatalf("turn edges %q, want %q", got, want)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	end := time.Now().Add(10 * time.Second)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 10s")
}
