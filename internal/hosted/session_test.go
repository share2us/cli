// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package hosted

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary doubles as a fake agent: run with S2U_FAKE_AGENT=1 it speaks the
// stream-json protocol the way Claude Code 2.1.357 does (testdata and the probe recorded
// in the package doc), driven by words in the prompt:
//
//	SLOW     the turn runs until it is interrupted
//	STUBBORN an interrupt is refused, and the turn ends normally
//	EXIT     the process exits in the middle of the turn
//	AUTO     a background task outlives the turn and later wakes the agent
//	FOLD     as AUTO, and the next prompt is taken into the agent's wake-up turn
//	LOST     a background task ends without a notification or a wake-up
//	ASK      the agent asks the host can_use_tool and reports the answer
//	BIG      the agent writes one 2 MiB line
//	MIDTURN  the agent reports any prompt it was sent while the turn ran
//	FG       a foreground tool starts and ends inside the turn
//	DUP      as SLOW, and the interrupt is answered twice
//	CANCEL   the agent asks can_use_tool, withdraws it, and reports any answer to it
//	STALL    the agent stops reading its input after this turn
//	DIE      the agent exits after the result, before the lifecycle end
//	CHILD    the agent leaves a child holding its stdout, and exits
//	ESCAPE   as CHILD, and the child leaves the agent's process group
func TestMain(m *testing.M) {
	if os.Getenv("S2U_FAKE_AGENT") == "1" {
		fakeAgent()
		return
	}
	if os.Getenv("S2U_FAKE_CHILD") == "1" {
		time.Sleep(15 * time.Second) // holds the agent's stdout after the agent exits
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
	lines := make(chan map[string]any, 64)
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
	lifecycle := func(uuid, state string) {
		if os.Getenv("S2U_FAKE_NO_LIFECYCLE") == "1" {
			return // an older Claude Code
		}
		emit(map[string]any{"type": "command_lifecycle", "command_uuid": uuid, "state": state})
	}
	interruptReply := func(c map[string]any, ok bool) {
		if ok {
			emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success",
				"request_id": c["request_id"], "response": map[string]any{"still_queued": []any{}}}})
		} else {
			emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error",
				"request_id": c["request_id"], "error": "not now"}})
		}
	}
	isInterrupt := func(c map[string]any) bool {
		req, _ := c["request"].(map[string]any)
		return c["type"] == "control_request" && req["subtype"] == "interrupt"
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
		if isInterrupt(m) {
			interruptReply(m, true) // idle: nothing to stop
			continue
		}
		if m["type"] != "user" {
			continue
		}
		prompt := content(m)
		uuid, _ := m["uuid"].(string)
		lifecycle(uuid, "queued")
		lifecycle(uuid, "started")
		emit(map[string]any{"type": "system", "subtype": "init", "cwd": "."})
		emit(map[string]any{"type": "user", "uuid": uuid, "isReplay": true, "message": m["message"]})
		emit(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant",
			"content": []any{map[string]any{"type": "text", "text": "echo: " + prompt}}}})
		if strings.Contains(prompt, "EXIT") {
			os.Exit(3)
		}
		if strings.Contains(prompt, "FG") {
			emit(map[string]any{"type": "system", "subtype": "task_started", "task_id": "fg1", "is_backgrounded": false})
			emit(map[string]any{"type": "system", "subtype": "task_notification", "task_id": "fg1", "status": "completed"})
		}
		cancelNote := ""
		if strings.Contains(prompt, "CANCEL") {
			emit(map[string]any{"type": "control_request", "request_id": "c2",
				"request": map[string]any{"subtype": "can_use_tool", "tool_name": "Bash"}})
			time.Sleep(100 * time.Millisecond)
			emit(map[string]any{"type": "control_cancel_request", "request_id": "c2"})
			deadline := time.After(400 * time.Millisecond)
		watch:
			for {
				select {
				case c := <-lines:
					if c["type"] == "control_response" {
						cancelNote = " | answered after the cancel"
						continue
					}
					pending = append(pending, c)
				case <-deadline:
					break watch
				}
			}
		}
		if strings.Contains(prompt, "BIG") {
			emit(map[string]any{"type": "assistant", "pad": strings.Repeat("x", 2<<20)})
		}
		text := "done: " + prompt + cancelNote
		if strings.Contains(prompt, "AUTO") || strings.Contains(prompt, "LOST") || strings.Contains(prompt, "FOLD") {
			emit(map[string]any{"type": "system", "subtype": "background_tasks_changed",
				"tasks": []any{map[string]any{"task_id": "bg1", "run_id": "run-bg1"}}})
			emit(map[string]any{"type": "system", "subtype": "task_started", "task_id": "bg1", "run_id": "run-bg1", "is_backgrounded": true})
		}
		if strings.Contains(prompt, "ASK") {
			emit(map[string]any{"type": "control_request", "request_id": "c1",
				"request": map[string]any{"subtype": "can_use_tool", "tool_name": "Bash"}})
			for c := range lines {
				if c["type"] == "control_response" {
					resp, _ := c["response"].(map[string]any)
					inner, _ := resp["response"].(map[string]any)
					text += fmt.Sprintf(" | asked: %v %v %v", resp["subtype"], inner["behavior"], resp["error"])
					break
				}
				pending = append(pending, c)
			}
		}
		interrupted := false
		if strings.Contains(prompt, "SLOW") || strings.Contains(prompt, "STUBBORN") || strings.Contains(prompt, "MIDTURN") ||
			strings.Contains(prompt, "DUP") {
			deadline := time.After(200 * time.Millisecond)
			if strings.Contains(prompt, "SLOW") || strings.Contains(prompt, "DUP") {
				deadline = nil
			}
			var midturn []string
		wait:
			for {
				select {
				case c, ok := <-lines:
					if !ok {
						return
					}
					if isInterrupt(c) {
						if strings.Contains(prompt, "STUBBORN") {
							interruptReply(c, false)
							break wait
						}
						interruptReply(c, true)
						if strings.Contains(prompt, "DUP") {
							interruptReply(c, true)
							interruptReply(c, true)
						}
						interrupted = true
						break wait
					}
					if c["type"] == "user" {
						midturn = append(midturn, content(c))
					}
				case <-deadline:
					break wait
				}
			}
			if len(midturn) > 0 {
				text += " | absorbed: " + strings.Join(midturn, ",")
			}
		}
		answers := []any{uuid} // as Claude Code 2.1.357: a result names the prompts it answers
		if interrupted {
			emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true,
				"user_message_uuids": answers})
		} else {
			emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": text,
				"user_message_uuid": uuid, "user_message_uuids": answers})
		}
		if strings.Contains(prompt, "DIE") || strings.Contains(prompt, "CHILD") || strings.Contains(prompt, "ESCAPE") {
			if strings.Contains(prompt, "CHILD") || strings.Contains(prompt, "ESCAPE") {
				exe, _ := os.Executable()
				child := exec.Command(exe)
				child.Env = append(os.Environ(), "S2U_FAKE_AGENT=", "S2U_FAKE_CHILD=1")
				child.Stdout = os.Stdout
				if strings.Contains(prompt, "ESCAPE") {
					escapeGroup(child)
				}
				if child.Start() == nil {
					if f := os.Getenv("S2U_FAKE_CHILD_PIDFILE"); f != "" {
						_ = os.WriteFile(f, []byte(fmt.Sprint(child.Process.Pid)), 0o600)
					}
				}
			}
			os.Exit(0)
		}
		if interrupted {
			lifecycle(uuid, "cancelled")
		} else {
			lifecycle(uuid, "completed")
		}
		if strings.Contains(prompt, "AUTO") {
			time.Sleep(300 * time.Millisecond)
			emit(map[string]any{"type": "system", "subtype": "task_notification", "task_id": "bg1", "status": "completed"})
			emit(map[string]any{"type": "system", "subtype": "background_tasks_changed", "tasks": []any{}})
			// Prompts that came before this turn starts run after it (FOLD covers the other case).
		before:
			for {
				select {
				case c, ok := <-lines:
					if !ok {
						return
					}
					pending = append(pending, c)
				default:
					break before
				}
			}
			emit(map[string]any{"type": "system", "subtype": "init", "cwd": "."})
			// Claude would take a prompt sent now into this turn: report any that comes.
			wake := "background task finished"
			time.Sleep(150 * time.Millisecond)
		drain:
			for {
				select {
				case c, ok := <-lines:
					if !ok {
						return
					}
					if c["type"] == "user" {
						wake += " | absorbed: " + content(c)
					}
					pending = append(pending, c)
				default:
					break drain
				}
			}
			emit(map[string]any{"type": "result", "subtype": "success", "is_error": false,
				"result": wake, "origin": map[string]any{"kind": "task-notification", "runId": "run-bg1"}})
		}
		if strings.Contains(prompt, "FOLD") {
			time.Sleep(300 * time.Millisecond)
			emit(map[string]any{"type": "system", "subtype": "task_notification", "task_id": "bg1", "status": "completed"})
			emit(map[string]any{"type": "system", "subtype": "init", "cwd": "."})
			c, ok := next() // the prompt the host sent meanwhile joins this turn
			if !ok {
				return
			}
			u, _ := c["uuid"].(string)
			lifecycle(u, "queued")
			lifecycle(u, "started")
			emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "folded",
				"user_message_uuids": []any{u}})
			lifecycle(u, "completed")
		}
		if strings.Contains(prompt, "STALL") {
			select {} // never reads again; killed by Close
		}
		if strings.Contains(prompt, "LOST") {
			time.Sleep(100 * time.Millisecond)
			emit(map[string]any{"type": "system", "subtype": "background_tasks_changed", "tasks": []any{}})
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
	// A prompt queued while the agent's own turn runs waits for that turn to end.
	waitFor(t, func() bool { cur, ok := s.Current(); return ok && cur.Owner.Kind == OwnerAgent })
	later, _ := s.Enqueue(owner, "later")
	auto := r.next(t)
	if auto.Turn.Owner.Kind != OwnerAgent || !auto.Guarded || auto.Turn.Owner.Inherited == nil ||
		auto.Turn.Owner.Inherited.RequestID != "req-3" || auto.Text != "background task finished" {
		t.Fatalf("agent-started turn %+v, want it guarded as the task and nothing sent into it", auto)
	}
	if res := r.next(t); res.Turn.ID != later.ID || res.Guarded {
		t.Fatalf("owner turn after the background work ended: %+v, want it unguarded", res)
	}
}

// The owner's prompt is sent right after the task's turn ends, before its background
// task finishes and the agent starts a turn by itself. The wake-up turn's result must
// not be taken as the answer to the owner's prompt, and the owner's prompt, which Claude
// runs after the wake-up turn, is not guarded by it.
func TestAWakeUpTurnIsNotMistakenForTheNextPrompt(t *testing.T) {
	s, r := start(t, Config{})
	first, _ := s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-4"}, "AUTO")
	later, _ := s.Enqueue(owner, "later")
	if res := r.next(t); res.Turn.ID != first.ID || !res.Guarded {
		t.Fatalf("result %+v", res)
	}
	auto := r.next(t)
	if auto.Turn.Owner.Kind != OwnerAgent || !auto.Guarded || auto.Text != "background task finished" ||
		auto.Turn.Owner.Inherited == nil || auto.Turn.Owner.Inherited.RequestID != "req-4" {
		t.Fatalf("wake-up turn %+v, want the agent's own turn under the task's guard", auto)
	}
	res := r.next(t)
	if res.Turn.ID != later.ID || res.Text != "done: later" || res.Guarded {
		t.Fatalf("owner turn %+v, want its own answer, unguarded", res)
	}
}

// Claude takes the owner's prompt into its own wake-up turn: that turn ran under the
// task's guard, and the prompt's result says so.
func TestAPromptTakenIntoAWakeUpTurnIsGuarded(t *testing.T) {
	s, r := start(t, Config{})
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-5"}, "FOLD")
	later, _ := s.Enqueue(owner, "later")
	r.next(t) // the task's turn
	var got Result
	for got.Turn.ID != later.ID {
		got = r.next(t)
		if !got.Guarded {
			t.Fatalf("turn %+v ran unguarded", got)
		}
	}
	if got.Text != "folded" {
		t.Fatalf("owner turn %+v", got)
	}
	if n := len(r.got); n != 2 {
		t.Fatalf("%d results for two Claude turns: one result went to two turns", n)
	}
	// Claude did not mark the turn as a task notification: the guard stays on.
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("guard lifted without a task-notification turn")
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
	if hist[1].Type != "result" || hist[1].TurnID != t1.ID || hist[2].Type != "command_lifecycle" {
		t.Fatalf("history %+v, want the last 3 events with turn %s's result", hist, t1.ID)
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
		h, ok := parseHeader([]byte(line))
		if !ok {
			t.Fatalf("unparsed: %s", line)
		}
		if h.Type == "system" && h.Subtype == "init" || h.Type == "result" || h.Type == "control_response" {
			kinds = append(kinds, h.Type+"/"+h.Subtype+h.ReplyID)
		}
	}
	want := "system/init result/success system/init control_response/int-1 result/error_during_execution"
	if got := strings.Join(kinds, " "); got != want {
		t.Fatalf("turn edges %q, want %q", got, want)
	}
}

func TestUnknownOwnerKindsAreGuarded(t *testing.T) {
	for _, o := range []Owner{{}, {Kind: "sharenet"}, {Kind: OwnerTask}, {Kind: OwnerAgent},
		{Kind: OwnerAgent, Inherited: &Owner{}}} {
		if !o.Guarded() {
			t.Errorf("%+v is unguarded", o)
		}
	}
	for _, o := range []Owner{{Kind: OwnerLocal}, {Kind: OwnerRemote}, {Kind: OwnerAgent, Inherited: &Owner{Kind: OwnerLocal}}} {
		if o.Guarded() {
			t.Errorf("%+v is guarded", o)
		}
	}
}

func TestQueuedTurnsEndWhenTheProcessExits(t *testing.T) {
	s, r := start(t, Config{})
	s.Enqueue(owner, "EXIT")
	q1, _ := s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-6"}, "one")
	q2, _ := s.Enqueue(owner, "two")
	r.next(t)
	for _, want := range []Turn{q1, q2} {
		res := r.next(t)
		if res.Turn.ID != want.ID || res.Subtype != "exited" || !res.IsError {
			t.Fatalf("queued turn result %+v, want %s exited", res, want.ID)
		}
	}
	if len(s.Queued()) != 0 {
		t.Fatal("turns left in the queue of an ended session")
	}
}

func TestAnOverlongLineEndsTheSessionInsteadOfHanging(t *testing.T) {
	s, r := start(t, Config{MaxLine: 1 << 20})
	t1, _ := s.Enqueue(owner, "BIG")
	res := r.next(t)
	if res.Turn.ID != t1.ID || res.Subtype != "exited" {
		t.Fatalf("result %+v", res)
	}
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("session never ended")
	}
	if err := s.Err(); err == nil || !strings.Contains(err.Error(), "reading the agent's output") {
		t.Fatalf("err = %v", err)
	}
}

func TestOnResultMayInterruptTheNextTurn(t *testing.T) {
	exe, _ := os.Executable()
	var s *Session
	ready := make(chan struct{})
	got := make(chan Result, 8)
	var err error
	s, err = Start(context.Background(), Config{Command: exe, Env: append(os.Environ(), "S2U_FAKE_AGENT=1"),
		OnResult: func(res Result) {
			<-ready
			if res.Text == "done: first" {
				waitFor(t, func() bool { _, ok := s.Current(); return ok })
				if ok, err := s.Interrupt(context.Background()); !ok || err != nil {
					t.Errorf("interrupt from OnResult = %v, %v", ok, err)
				}
			}
			got <- res
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(2 * time.Second)
	s.Enqueue(owner, "first")
	slow, _ := s.Enqueue(owner, "SLOW")
	close(ready)
	for {
		select {
		case res := <-got:
			if res.Turn.ID == slow.ID {
				if !res.Interrupted {
					t.Fatalf("slow turn %+v", res)
				}
				return
			}
		case <-time.After(10 * time.Second):
			t.Fatal("deadlock: an Interrupt from OnResult never finished")
		}
	}
}

func TestTheAgentsControlRequestsAreAnswered(t *testing.T) {
	s, r := start(t, Config{OnControl: func(_ context.Context, subtype string, req json.RawMessage) (any, error) {
		if subtype != "can_use_tool" || !strings.Contains(string(req), `"tool_name":"Bash"`) {
			return nil, fmt.Errorf("unexpected %s %s", subtype, req)
		}
		return map[string]any{"behavior": "allow"}, nil
	}})
	s.Enqueue(owner, "ASK")
	if res := r.next(t); !strings.Contains(res.Text, "asked: success allow") {
		t.Fatalf("result %q", res.Text)
	}
	s2, r2 := start(t, Config{})
	s2.Enqueue(owner, "ASK")
	if res := r2.next(t); !strings.Contains(res.Text, "asked: error") || !strings.Contains(res.Text, "does not answer can_use_tool") {
		t.Fatalf("without a handler: %q", res.Text)
	}
}

func TestARefusedInterruptIsAnError(t *testing.T) {
	s, r := start(t, Config{})
	t1, _ := s.Enqueue(owner, "STUBBORN")
	waitFor(t, func() bool { _, ok := s.Current(); return ok })
	ok, err := s.Interrupt(context.Background())
	if !ok || err == nil || !strings.Contains(err.Error(), "not now") {
		t.Fatalf("interrupt = %v, %v; want the refusal", ok, err)
	}
	if res := r.next(t); res.Turn.ID != t1.ID || res.Subtype != "success" || res.Interrupted {
		t.Fatalf("result %+v, want it finished and not marked interrupted", res)
	}
}

// A guarded background task that ends without a notification leaves the guard on
// (sticky) until Claude reports a task-notification turn or the owner clears it.
func TestASilentlyEndedTaskKeepsTheGuardUntilTheOwnerClearsIt(t *testing.T) {
	s, r := start(t, Config{})
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-7"}, "LOST")
	r.next(t)
	waitFor(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.tasks) == 0 // background_tasks_changed [] has come
	})
	if res := r.next2(t, s, owner, "one"); !res.Guarded {
		t.Fatalf("owner turn %+v, want it guarded", res)
	}
	s.ForgetBackground()
	if res := r.next2(t, s, owner, "two"); res.Guarded {
		t.Fatalf("owner turn after the owner cleared the guard %+v", res)
	}
}

func TestForgetBackgroundLiftsAStuckGuard(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-8"}, bgStarted("k"))
	feed(s, notified("k"))
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("no guard for the ended, unreported task")
	}
	s.ForgetBackground()
	if _, guarded := s.Guard(); guarded {
		t.Fatal("guard still on after ForgetBackground")
	}
}

// The owner's clear drops only ended tasks: one still running keeps its guard, and its
// wake-up later is still credited to its request.
func TestForgetBackgroundKeepsARunningTasksGuard(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-19"}, bgStarted("long"))
	s.ForgetBackground()
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("ForgetBackground lifted the guard of a task still running")
	}
	runTurn(t, s, r, owner)
	feed(s, notified("long"), initLine, wakeResult("long"))
	res := r.next(t)
	if !res.Guarded || res.Turn.Owner.Inherited == nil || res.Turn.Owner.Inherited.RequestID != "req-19" {
		t.Fatalf("wake-up %+v, want it guarded and credited to req-19", res)
	}
}

// A background task the owner starts while a delivered task's guard is on is credited
// to the owner, not to the delivered request (whose guard still applies).
func TestATaskIsCreditedToTheTurnThatStartedIt(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-20"}, bgStarted("d"))
	feed(s, notified("d")) // pending: the guard is on
	runTurn(t, s, r, owner, bgStarted("mine"))
	feed(s, notified("mine"), initLine, wakeResult("mine"))
	res := r.next(t)
	if res.Turn.Owner.Inherited == nil || res.Turn.Owner.Inherited.Kind != OwnerLocal {
		t.Fatalf("wake-up %+v, want it credited to the owner", res)
	}
	if !res.Guarded {
		t.Fatalf("wake-up %+v, want it guarded (req-20 is still unreported)", res)
	}
}

// A guarded foreground task whose end event never comes is over when its turn ends;
// task_updated with a final status ends a task too.
func TestAForegroundTaskWithNoEndEventDoesNotKeepTheGuard(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-21"},
		`{"type":"system","subtype":"task_started","task_id":"fg","run_id":"run-fg","is_backgrounded":false}`)
	if _, guarded := s.Guard(); guarded {
		t.Fatal("a foreground task with no end event kept the guard after its turn")
	}
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-22"}, bgStarted("u"))
	feed(s, `{"type":"system","subtype":"task_updated","task_id":"u","patch":{"status":"completed"}}`)
	s.mu.Lock()
	_, open := s.tasks["u"]
	n := len(s.pending)
	s.mu.Unlock()
	if open || n != 1 {
		t.Fatalf("task_updated completed: open=%v pending=%d, want it ended and pending", open, n)
	}
}

// A guarded foreground task dropped at its turn's end that Claude later lists as
// background keeps its own guard and credit.
func TestADroppedForegroundTaskThatGoesOnInTheBackgroundKeepsItsGuard(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-23"},
		`{"type":"system","subtype":"task_started","task_id":"sub","run_id":"run-sub","is_backgrounded":false}`)
	runTurn(t, s, r, owner)
	feed(s, `{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"sub","run_id":"run-sub"}]}`)
	o, guarded := s.Guard()
	if !guarded {
		t.Fatalf("guard %+v off for a delegated task that went on in the background", o)
	}
}

// The remembered ended tasks are bounded by evicting the oldest, so a recent task's
// wake-up is still credited after many others.
func TestEndedTasksEvictTheOldest(t *testing.T) {
	s, r := newTestSession(t)
	for i := 0; i < maxEndedTasks+5; i++ {
		id := fmt.Sprint("n", i)
		feed(s, initLine, bgStarted(id), result("x"))
		r.next(t)
		feed(s, notified(id))
	}
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-24"}, bgStarted("last"))
	feed(s, notified("last"), initLine, wakeResult("last"))
	if res := r.next(t); res.Turn.Owner.Inherited == nil || res.Turn.Owner.Inherited.RequestID != "req-24" {
		t.Fatalf("wake-up %+v, want it credited to req-24", res)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.endedTasks) > maxEndedTasks || len(s.endedOrder) != len(s.endedTasks) {
		t.Fatalf("endedTasks %d, order %d", len(s.endedTasks), len(s.endedOrder))
	}
}

func TestAForegroundToolInATaskTurnDoesNotGuardTheNextTurn(t *testing.T) {
	s, r := start(t, Config{})
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-9"}, "FG")
	if res := r.next(t); !res.Guarded {
		t.Fatalf("task turn %+v", res)
	}
	if _, guarded := s.Guard(); guarded {
		t.Fatal("guarded while idle after a foreground tool")
	}
	if res := r.next2(t, s, owner, "next"); res.Guarded {
		t.Fatalf("owner turn after a task's foreground tool is guarded: %+v", res)
	}
}

// next2 queues a prompt and returns its result.
func (r *results) next2(t *testing.T, s *Session, o Owner, prompt string) Result {
	t.Helper()
	turn, err := s.Enqueue(o, prompt)
	if err != nil {
		t.Fatal(err)
	}
	for {
		if res := r.next(t); res.Turn.ID == turn.ID {
			return res
		}
	}
}

func TestAStuckAgentCanStillBeInspectedAndClosed(t *testing.T) {
	s, r := start(t, Config{})
	s.Enqueue(owner, "STALL")
	// Far more than a pipe holds: its write blocks for good once the agent stops reading.
	s.Enqueue(owner, strings.Repeat("y", 4<<20))
	r.next(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Guard()
		s.Current()
		s.Interrupt(context.Background()) // nothing runs: returns at once
		s.Close(300 * time.Millisecond)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the session hung on an agent that stopped reading")
	}
	<-s.Done()
}

func TestADuplicateControlResponseIsIgnored(t *testing.T) {
	s, r := start(t, Config{})
	s.Enqueue(owner, "DUP")
	waitFor(t, func() bool { _, ok := s.Current(); return ok })
	if ok, err := s.Interrupt(context.Background()); !ok || err != nil {
		t.Fatalf("interrupt %v %v", ok, err)
	}
	r.next(t)
	if res := r.next2(t, s, owner, "after"); res.Text != "done: after" {
		t.Fatalf("session stalled after duplicate responses: %+v", res)
	}
}

func TestAWithdrawnControlRequestIsNotAnswered(t *testing.T) {
	released := make(chan struct{})
	s, r := start(t, Config{OnControl: func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
		<-ctx.Done() // the owner has not decided; the agent withdraws the question
		close(released)
		return map[string]any{"behavior": "allow"}, nil
	}})
	s.Enqueue(owner, "CANCEL")
	res := r.next(t)
	if strings.Contains(res.Text, "answered after the cancel") {
		t.Fatalf("a withdrawn request was answered: %q", res.Text)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler's context was not cancelled by control_cancel_request")
	}
}

func TestAnEmptyPromptIsRefused(t *testing.T) {
	s, _ := start(t, Config{})
	if _, err := s.Enqueue(owner, " \n\t"); err != ErrEmptyPrompt {
		t.Fatalf("err = %v", err)
	}
}

func TestHeaderToleratesUnexpectedFieldTypes(t *testing.T) {
	h, ok := parseHeader([]byte(`{"type":"result","subtype":"success","result":{"parts":[1]},"is_error":"no","session_id":7}`))
	if !ok || h.Type != "result" || h.Subtype != "success" || h.Result != `{"parts":[1]}` || h.IsError {
		t.Fatalf("result header %+v", h)
	}
	h, ok = parseHeader([]byte(`{"type":"control_response","response":{"subtype":"error","request_id":"s2u-1","error":{"code":3}}}`))
	if !ok || h.ReplyID != "s2u-1" || h.Reply.Subtype != "error" || h.Reply.Error != `{"code":3}` {
		t.Fatalf("control header %+v", h)
	}
}

// newTestSession is a session with no process, fed lines directly.
func newTestSession(t *testing.T) (*Session, *results) {
	t.Helper()
	r := newResults()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := newSession(Config{OnResult: r.add, History: 50}, ctx, cancel)
	s.out = newWriter(&recorder{}, func() {})
	return s, r
}

// recorder keeps what the session writes to the agent.
type recorder struct {
	mu    sync.Mutex
	lines []string
}

func (w *recorder) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.lines = append(w.lines, string(p))
	w.mu.Unlock()
	return len(p), nil
}
func (w *recorder) Close() error { return nil }

// written waits until the session has written a line containing want.
func written(t *testing.T, s *Session, want string) {
	t.Helper()
	waitFor(t, func() bool {
		rec := s.out.stdinForTest.(*recorder)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		for _, l := range rec.lines {
			if strings.Contains(l, want) {
				return true
			}
		}
		return false
	})
}

func feed(s *Session, lines ...string) {
	for _, l := range lines {
		if h, ok := parseHeader([]byte(l)); ok {
			s.handle(h, []byte(l))
		}
	}
}

// The recorded Claude Code 2.1.357 transcript, replayed: a task's turn with a background
// command, the agent's wake-up turn, then the owner's prompt sent before that wake-up
// (as the host does when Claude is idle) and interrupted.
func TestRecordedLifecycleTranscriptIsAttributedCorrectly(t *testing.T) {
	raw, err := os.ReadFile("testdata/claude-2.1.357-lifecycle.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	s, r := newTestSession(t)
	task := Owner{Kind: OwnerTask, RequestID: "req-10"}
	t1, _ := s.Enqueue(task, "task")
	s.mu.Lock()
	s.current.UUID = "11111111-1111-4111-8111-111111111111"
	s.mu.Unlock()
	t2, _ := s.Enqueue(owner, "owner")
	s.mu.Lock()
	s.queue[0].UUID = "22222222-2222-4222-8222-222222222222"
	s.mu.Unlock()
	feed(s, strings.Split(strings.TrimSpace(string(raw)), "\n")...)
	got := []Result{r.next(t), r.next(t), r.next(t)}
	if got[0].Turn.ID != t1.ID || got[0].Subtype != "success" || !got[0].Guarded {
		t.Fatalf("task turn %+v", got[0])
	}
	if a := got[1].Turn.Owner; a.Kind != OwnerAgent || a.Inherited == nil || a.Inherited.RequestID != "req-10" || !got[1].Guarded {
		t.Fatalf("wake-up turn %+v", got[1])
	}
	if got[2].Turn.ID != t2.ID || got[2].Subtype != "error_during_execution" || got[2].Guarded {
		t.Fatalf("owner turn %+v, want its own interrupted result, unguarded", got[2])
	}
	select {
	case extra := <-r.ch:
		t.Fatalf("extra result %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

// Orders this Claude version does not use, handled anyway: the lifecycle end before the
// result, and the prompt's init before its "started".
func TestOtherEventOrdersAreAttributedCorrectly(t *testing.T) {
	s, r := newTestSession(t)
	t1, _ := s.Enqueue(owner, "one")
	u := s.current.UUID
	feed(s,
		`{"type":"command_lifecycle","command_uuid":"`+u+`","state":"queued"}`,
		`{"type":"system","subtype":"init"}`,
		`{"type":"command_lifecycle","command_uuid":"`+u+`","state":"started"}`,
		`{"type":"command_lifecycle","command_uuid":"`+u+`","state":"cancelled"}`,
		`{"type":"result","subtype":"error_during_execution","is_error":true,"user_message_uuids":["`+u+`"]}`,
	)
	res := r.next(t)
	if res.Turn.ID != t1.ID || res.Subtype != "error_during_execution" {
		t.Fatalf("result %+v, want the prompt's own result", res)
	}
	select {
	case extra := <-r.ch:
		t.Fatalf("phantom turn %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestAnAnswerIsKeptWhenTheAgentExitsBeforeItsLifecycleEnd(t *testing.T) {
	s, r := start(t, Config{})
	t1, _ := s.Enqueue(owner, "DIE")
	if res := r.next(t); res.Turn.ID != t1.ID || res.Subtype != "success" || res.Text != "done: DIE" {
		t.Fatalf("result %+v, want the answer that arrived", res)
	}
	<-s.Done()
}

func TestAChildHoldingTheAgentsOutputDoesNotHangTheSession(t *testing.T) {
	s, r := start(t, Config{})
	s.Enqueue(owner, "CHILD")
	r.next(t)
	select {
	case <-s.Done():
	case <-time.After(outputDrain + 8*time.Second):
		t.Fatal("the session never ended after the agent exited")
	}
	done := make(chan struct{})
	go func() { s.Close(time.Second); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung")
	}
}

func TestAnAnsweredPromptCannotBeInterrupted(t *testing.T) {
	s, _ := newTestSession(t)
	s.Enqueue(owner, "one")
	u := s.current.UUID
	feed(s,
		`{"type":"command_lifecycle","command_uuid":"`+u+`","state":"queued"}`,
		`{"type":"command_lifecycle","command_uuid":"`+u+`","state":"started"}`,
		`{"type":"system","subtype":"init"}`,
		`{"type":"result","subtype":"success","result":"hi"}`,
	)
	if cur, ok := s.Current(); ok {
		t.Fatalf("turn %s still shown as running after its result", cur.ID)
	}
	if ok, _ := s.Interrupt(context.Background()); ok {
		t.Fatal("interrupted a turn that had already answered")
	}
}

// An unknown shape of background_tasks_changed, or a task_started with no id, keeps
// the guard on instead of reading as "no background task".
func TestUnknownBackgroundTaskShapesKeepTheGuard(t *testing.T) {
	s, _ := newTestSession(t)
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-11"}, "task")
	u := s.current.UUID
	feed(s,
		`{"type":"command_lifecycle","command_uuid":"`+u+`","state":"queued"}`,
		`{"type":"command_lifecycle","command_uuid":"`+u+`","state":"started"}`,
		`{"type":"system","subtype":"init"}`,
		`{"type":"system","subtype":"task_started","task_id":"bg","run_id":"run-bg","is_backgrounded":true}`,
		`{"type":"system","subtype":"task_started","is_backgrounded":true}`,
		`{"type":"result","subtype":"success","result":"started"}`,
		`{"type":"command_lifecycle","command_uuid":"`+u+`","state":"completed"}`,
		`{"type":"system","subtype":"background_tasks_changed","tasks":[{"id":"bg"}]}`,
		`{"type":"system","subtype":"background_tasks_changed","tasks":null}`,
	)
	s.mu.Lock()
	n := len(s.tasks)
	s.mu.Unlock()
	if _, guarded := s.Guard(); !guarded || n != 2 {
		t.Fatalf("guarded=%v tasks=%d: an unknown list shape ended the task's guard", guarded, n)
	}
	feed(s, `{"type":"system","subtype":"background_tasks_changed","tasks":[]}`)
	s.mu.Lock()
	n = len(s.tasks)
	s.mu.Unlock()
	if n != 0 {
		t.Fatalf("tasks=%d after a list with none open", n)
	}
}

func lc(u, state string) string {
	return `{"type":"command_lifecycle","command_uuid":"` + u + `","state":"` + state + `"}`
}

const (
	initLine = `{"type":"system","subtype":"init"}`
)

func result(text string) string {
	return `{"type":"result","subtype":"success","result":"` + text + `"}`
}

func TestAWakeUpBeforeTheLifecycleEndDoesNotReplaceTheAnswer(t *testing.T) {
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	u := s.current.UUID
	feed(s, lc(u, "queued"), lc(u, "started"), initLine, result("answer"), initLine, result("wake"), lc(u, "completed"))
	b, a := r.next(t), r.next(t) // the wake-up's init ends the answered prompt first
	if a.Turn.Owner.Kind != OwnerAgent || a.Text != "wake" {
		t.Fatalf("wake-up result %+v", a)
	}
	if b.Turn.ID != p.ID || b.Text != "answer" {
		t.Fatalf("prompt result %+v, want its own answer", b)
	}
}

// A wake-up turn that starts while the owner's prompt is only sent inherits the guarded
// turn that last started, not the prompt.
func TestAWakeUpInheritsTheLastTurnThatStartedNotOneOnlySent(t *testing.T) {
	s, r := newTestSession(t)
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-12"}, "task")
	u := s.current.UUID
	feed(s, lc(u, "queued"), lc(u, "started"), initLine, result("ok"), lc(u, "completed"))
	r.next(t)
	s.Enqueue(owner, "mine") // sent, not started
	feed(s, initLine, result("wake"))
	res := r.next(t)
	if res.Turn.Owner.Kind != OwnerAgent || !res.Guarded || res.Turn.Owner.Inherited == nil ||
		res.Turn.Owner.Inherited.RequestID != "req-12" {
		t.Fatalf("wake-up turn %+v, want it under the task's guard", res)
	}
}

func TestInterruptingAPromptTakenIntoAWakeUpTurnMarksThePrompt(t *testing.T) {
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	u := s.current.UUID
	feed(s, lc(u, "queued"), initLine, lc(u, "started")) // the prompt joins the agent's turn
	s.mu.Lock()
	joined := s.agent != nil
	s.mu.Unlock()
	if !joined {
		t.Fatal("the init before the prompt's start did not open an agent turn")
	}
	if cur, ok := s.Current(); !ok || cur.ID != p.ID {
		t.Fatalf("running turn %+v, want the prompt", cur)
	}
	go s.Interrupt(context.Background())
	written(t, s, `"interrupt"`)
	feed(s, `{"type":"result","subtype":"error_during_execution","is_error":true,"user_message_uuids":["`+u+`"]}`, lc(u, "cancelled"))
	res := r.next(t)
	if res.Turn.ID != p.ID || !res.Interrupted {
		t.Fatalf("result %+v, want the prompt, interrupted", res)
	}
}

func TestAnInterruptBeforeThePromptStartsIsSentWhenItStarts(t *testing.T) {
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	u := s.current.UUID
	if ok, err := s.Interrupt(context.Background()); !ok || err != nil {
		t.Fatalf("interrupt of a sent prompt = %v, %v", ok, err)
	}
	feed(s, lc(u, "queued"), lc(u, "started"))
	written(t, s, `"interrupt"`)
	feed(s, initLine, `{"type":"result","subtype":"error_during_execution","is_error":true,"user_message_uuids":["`+u+`"]}`, lc(u, "cancelled"))
	if res := r.next(t); res.Turn.ID != p.ID || !res.Interrupted {
		t.Fatalf("result %+v", res)
	}
}

func TestAClaudeWithoutLifecycleEventsIsRefused(t *testing.T) {
	t.Setenv("S2U_FAKE_NO_LIFECYCLE", "1")
	s, r := start(t, Config{})
	s.Enqueue(owner, "one")
	res := r.next(t)
	if res.Subtype != "exited" || !strings.Contains(res.Text, "lifecycle") {
		t.Fatalf("result %+v, want the session refused", res)
	}
	<-s.Done()
	if s.Err() != ErrNoLifecycle {
		t.Fatalf("err = %v", s.Err())
	}
}

// The prompt's "started" comes during a wake-up turn, but Claude runs it as a turn of
// its own afterwards: the wake-up's result (naming no prompt) is not its answer.
func TestAPromptStartedDuringAWakeUpTurnGetsItsOwnAnswer(t *testing.T) {
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	u := s.current.UUID
	feed(s, lc(u, "queued"), initLine, lc(u, "started"), result("wake"), initLine,
		`{"type":"result","subtype":"success","result":"answer","user_message_uuids":["`+u+`"]}`, lc(u, "completed"))
	a, b := r.next(t), r.next(t)
	if a.Turn.Owner.Kind != OwnerAgent || a.Text != "wake" {
		t.Fatalf("first result %+v, want the wake-up turn's", a)
	}
	if b.Turn.ID != p.ID || b.Text != "answer" {
		t.Fatalf("prompt result %+v, want its own answer", b)
	}
	select {
	case extra := <-r.ch:
		t.Fatalf("phantom turn %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

// lines written to the agent containing want.
func countWritten(s *Session, want string) int {
	rec := s.out.stdinForTest.(*recorder)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	n := 0
	for _, l := range rec.lines {
		if strings.Contains(l, want) {
			n++
		}
	}
	return n
}

// taskWithBackgroundWork runs a guarded task turn whose background command finishes
// (task_notification) before the turn's lifecycle end, with the owner's prompt queued
// meanwhile. It returns the owner's queued turn.
func taskWithBackgroundWork(t *testing.T, s *Session, r *results) Turn {
	t.Helper()
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-13"}, "task")
	u := s.current.UUID
	feed(s, lc(u, "queued"), lc(u, "started"), initLine,
		`{"type":"system","subtype":"task_started","task_id":"bg","run_id":"run-bg","is_backgrounded":true}`)
	p, _ := s.Enqueue(owner, "OWNERPROMPT")
	feed(s, `{"type":"result","subtype":"success","result":"started","user_message_uuids":["`+u+`"]}`,
		`{"type":"system","subtype":"task_notification","task_id":"bg","status":"completed"}`,
		lc(u, "completed"))
	if res := r.next(t); !res.Guarded {
		t.Fatalf("task turn %+v", res)
	}
	return p
}

// A prompt taken into the agent's turn has its answer; the agent's next turn, before
// the prompt's lifecycle end, is tracked as the agent's own.
func TestAnAgentTurnAfterAnAnsweredPromptIsTracked(t *testing.T) {
	s, _ := newTestSession(t)
	s.Enqueue(owner, "p")
	u := s.current.UUID
	feed(s, lc(u, "queued"), initLine, lc(u, "started"),
		`{"type":"result","subtype":"success","result":"answer","user_message_uuids":["`+u+`"]}`, initLine)
	cur, ok := s.Current()
	if !ok || cur.Owner.Kind != OwnerAgent {
		t.Fatalf("running turn %+v %v, want the agent's own", cur, ok)
	}
}

// The task's background work finishes while the owner's own turn runs: that turn's
// result does not end the guard, since the agent may still start a turn for it.
func TestANotificationDuringAnotherTurnKeepsTheGuardForTheWakeUp(t *testing.T) {
	s, r := newTestSession(t)
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-14"}, "task")
	u := s.current.UUID
	feed(s, lc(u, "queued"), lc(u, "started"), initLine,
		`{"type":"system","subtype":"task_started","task_id":"bg","run_id":"run-bg","is_backgrounded":true}`,
		`{"type":"result","subtype":"success","result":"started","user_message_uuids":["`+u+`"]}`, lc(u, "completed"))
	r.next(t)
	p, _ := s.Enqueue(owner, "mine")
	v := p.UUID
	feed(s, lc(v, "queued"), lc(v, "started"), initLine,
		`{"type":"system","subtype":"task_notification","task_id":"bg","status":"completed"}`,
		`{"type":"result","subtype":"success","result":"mine","user_message_uuids":["`+v+`"]}`, lc(v, "completed"))
	if res := r.next(t); !res.Guarded {
		t.Fatalf("owner turn %+v, want it guarded (the notification came during it)", res)
	}
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("guard ended before the agent's turn for the task's notification")
	}
	feed(s, initLine, `{"type":"result","subtype":"success","result":"wake","origin":{"kind":"task-notification","runId":"run-bg"}}`)
	if wake := r.next(t); !wake.Guarded {
		t.Fatalf("wake-up turn %+v ran unguarded", wake)
	}
	if _, guarded := s.Guard(); guarded {
		t.Fatal("guard stuck after the wake-up turn")
	}
}

// The task's background work ends while Claude is idle and the owner's prompt is
// next. The prompt is sent at once and runs guarded, and so does every turn until
// Claude reports its own turn for the notification.
func TestTheGuardStaysOnUntilClaudeReportsTheTasksNotification(t *testing.T) {
	s, r := newTestSession(t)
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-13"}, "task")
	u := s.current.UUID
	feed(s, lc(u, "queued"), lc(u, "started"), initLine,
		`{"type":"system","subtype":"task_started","task_id":"bg","run_id":"run-bg","is_backgrounded":true}`)
	p, _ := s.Enqueue(owner, "OWNERPROMPT")
	feed(s, `{"type":"result","subtype":"success","result":"started","user_message_uuids":["`+u+`"]}`,
		`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`,
		`{"type":"system","subtype":"task_notification","task_id":"bg","status":"completed"}`,
		lc(u, "completed"))
	r.next(t)
	written(t, s, "OWNERPROMPT")
	v := p.UUID
	feed(s, lc(v, "queued"), lc(v, "started"), initLine,
		`{"type":"result","subtype":"success","result":"mine","user_message_uuids":["`+v+`"]}`, lc(v, "completed"))
	if res := r.next(t); res.Turn.ID != p.ID || !res.Guarded {
		t.Fatalf("owner turn %+v, want it guarded until Claude reports the notification", res)
	}
	feed(s, initLine, `{"type":"result","subtype":"success","result":"wake","origin":{"kind":"task-notification","runId":"run-bg"}}`)
	wake := r.next(t)
	if !wake.Guarded || wake.Turn.Owner.Inherited == nil || wake.Turn.Owner.Inherited.RequestID != "req-13" {
		t.Fatalf("wake-up turn %+v, want it under the task's guard", wake)
	}
	if _, guarded := s.Guard(); guarded {
		t.Fatal("guard still on after Claude reported the notification")
	}
}

// A prompt that has its answer but whose lifecycle end never comes does not stall the
// queue.
func TestALostLifecycleEndDoesNotStallTheQueue(t *testing.T) {
	old := answeredWait
	answeredWait = 100 * time.Millisecond
	defer func() { answeredWait = old }()
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	s.Enqueue(owner, "NEXTPROMPT")
	u := p.UUID
	feed(s, lc(u, "queued"), lc(u, "started"), initLine,
		`{"type":"result","subtype":"success","result":"answer","user_message_uuids":["`+u+`"]}`)
	if res := r.next(t); res.Turn.ID != p.ID || res.Text != "answer" {
		t.Fatalf("result %+v", res)
	}
	written(t, s, "NEXTPROMPT")
}

// A prompt that gets no lifecycle event, though Claude ran a turn after it was sent,
// ends the session as unsupported. A slow start, with no turn, does not.
func TestAPromptWithNoLifecycleEventsEndsTheSession(t *testing.T) {
	old := lifecycleWait
	lifecycleWait = 100 * time.Millisecond
	defer func() { lifecycleWait = old }()
	s, _ := newTestSession(t)
	s.Enqueue(owner, "p")
	time.Sleep(300 * time.Millisecond) // a slow start: nothing yet
	s.mu.Lock()
	early := s.failure
	s.mu.Unlock()
	if early != nil {
		t.Fatalf("a slow start ended the session: %v", early)
	}
	feed(s, initLine, result("answer, unnamed"))
	waitFor(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.failure == ErrNoLifecycle
	})
}

// The waiter may end the session after a clean exit (err nil) with a turn open.
func TestEndingWithNoErrorDoesNotPanic(t *testing.T) {
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	s.ended(nil)
	if res := r.next(t); res.Turn.ID != p.ID || res.Subtype != "exited" {
		t.Fatalf("result %+v", res)
	}
	if !errors.Is(s.Err(), ErrClosed) {
		t.Fatalf("Err() = %v, want ErrClosed", s.Err())
	}
}

// A prompt taken into the agent's turn, whose result names no prompt, gets that
// turn's answer when its lifecycle ends with none of its own.
func TestAPromptFoldedIntoAnUnnamedTurnGetsItsAnswer(t *testing.T) {
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	u := p.UUID
	feed(s, lc(u, "queued"), initLine, lc(u, "started"), result("both"), lc(u, "completed"))
	a, b := r.next(t), r.next(t)
	if a.Turn.Owner.Kind != OwnerAgent {
		t.Fatalf("first result %+v", a)
	}
	if b.Turn.ID != p.ID || b.Text != "both" {
		t.Fatalf("prompt result %+v, want the answer of the turn it was taken into", b)
	}
}

// A guarded task_started with no id can never be named again: it keeps the guard
// after its turn, until the owner clears it.
func TestATaskWithNoIDKeepsTheGuard(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-25"},
		`{"type":"system","subtype":"task_started","is_backgrounded":false}`)
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("a task with no id lost its guard at the end of its turn")
	}
}

// Dropped guarded foreground tasks are bounded by evicting the oldest, not by
// forgetting them all.
func TestDroppedTasksEvictTheOldest(t *testing.T) {
	s, r := newTestSession(t)
	d := Owner{Kind: OwnerTask, RequestID: "req-26"}
	for i := 0; i <= maxEndedTasks; i++ {
		runTurn(t, s, r, d, `{"type":"system","subtype":"task_started","task_id":"f`+fmt.Sprint(i)+`","is_backgrounded":false}`)
	}
	s.mu.Lock()
	_, kept := s.dropped[fmt.Sprint("f", maxEndedTasks-1)]
	n := len(s.dropped)
	s.mu.Unlock()
	if !kept || n > maxEndedTasks {
		t.Fatalf("recent dropped task kept=%v, size %d", kept, n)
	}
}

// A result of the agent's own turn that comes before the prompt's first lifecycle
// event does not end the session as unsupported.
func TestAnAgentTurnBeforeThePromptsLifecycleIsNotARefusal(t *testing.T) {
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	feed(s, initLine, result("wake"))
	if res := r.next(t); res.Turn.Owner.Kind != OwnerAgent {
		t.Fatalf("result %+v", res)
	}
	if s.closedLocked() || s.failure != nil {
		t.Fatalf("session refused: %v", s.failure)
	}
	u := p.UUID
	feed(s, lc(u, "queued"), lc(u, "started"), initLine,
		`{"type":"result","subtype":"success","result":"ok","user_message_uuids":["`+u+`"]}`, lc(u, "completed"))
	if res := r.next(t); res.Turn.ID != p.ID {
		t.Fatalf("result %+v", res)
	}
}

// The owner's prompt is taken into the agent's turn for a guarded task's notification.
// That turn's result ends the sticky guard, before the prompt's lifecycle end; the
// prompt still reports that it ran guarded.
func TestAPromptFoldedIntoTheNotificationTurnReportsTheGuard(t *testing.T) {
	s, r := newTestSession(t)
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-15"}, "task")
	u := s.current.UUID
	feed(s, lc(u, "queued"), lc(u, "started"), initLine,
		`{"type":"system","subtype":"task_started","task_id":"bg","run_id":"run-bg","is_backgrounded":true}`,
		`{"type":"result","subtype":"success","result":"started","user_message_uuids":["`+u+`"]}`, lc(u, "completed"),
		`{"type":"system","subtype":"task_notification","task_id":"bg","status":"completed"}`)
	r.next(t)
	p, _ := s.Enqueue(owner, "mine")
	v := p.UUID
	feed(s, lc(v, "queued"), initLine, lc(v, "started"),
		`{"type":"result","subtype":"success","result":"both","origin":{"kind":"task-notification","runId":"run-bg"},"user_message_uuids":["`+v+`"]}`,
		lc(v, "completed"))
	if res := r.next(t); res.Turn.ID != p.ID || !res.Guarded {
		t.Fatalf("folded prompt %+v, want it reported as guarded", res)
	}
	if _, guarded := s.Guard(); guarded {
		t.Fatal("guard still on after the notification turn")
	}
}

// runTurn feeds one complete prompt turn: lifecycle, init, extra events, result.
func runTurn(t *testing.T, s *Session, r *results, o Owner, extra ...string) Result {
	t.Helper()
	turn, err := s.Enqueue(o, "turn")
	if err != nil {
		t.Fatal(err)
	}
	u := turn.UUID
	lines := append([]string{lc(u, "queued"), lc(u, "started"), initLine}, extra...)
	lines = append(lines, `{"type":"result","subtype":"success","result":"ok","user_message_uuids":["`+u+`"]}`, lc(u, "completed"))
	feed(s, lines...)
	return r.next(t)
}

func bgStarted(id string) string {
	return `{"type":"system","subtype":"task_started","task_id":"` + id + `","run_id":"run-` + id + `","is_backgrounded":true}`
}

func notified(id string) string {
	return `{"type":"system","subtype":"task_notification","task_id":"` + id + `","status":"completed"}`
}

func wakeResult(id string) string {
	return `{"type":"result","subtype":"success","result":"wake ` + id + `","origin":{"kind":"task-notification","runId":"run-` + id + `"}}`
}

// The owner's own background task X is reported while a delivered task's task Y has
// ended unreported: X's report does not lift Y's guard, and is credited to the owner.
func TestAnotherTasksReportDoesNotLiftTheGuard(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, owner, bgStarted("x"))
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-16"}, bgStarted("y"))
	feed(s, notified("x"), initLine, notified("y"), wakeResult("x"))
	x := r.next(t)
	if x.Turn.Owner.Inherited == nil || x.Turn.Owner.Inherited.Kind != OwnerLocal || !x.Guarded {
		t.Fatalf("X's wake-up %+v, want it credited to the owner and run guarded (Y was pending)", x)
	}
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("X's report lifted the guard of Y, which is still unreported")
	}
	feed(s, initLine, wakeResult("y"))
	y := r.next(t)
	if y.Turn.Owner.Inherited == nil || y.Turn.Owner.Inherited.RequestID != "req-16" {
		t.Fatalf("Y's wake-up %+v", y)
	}
	if _, guarded := s.Guard(); guarded {
		t.Fatal("guard on after both reports")
	}
}

// Two delivered tasks' background work ends; each wake-up is credited to its own
// request, and the guard stays until both are reported.
func TestEachWakeUpIsCreditedToItsOwnTask(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-1"}, bgStarted("a"))
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-2"}, bgStarted("b"))
	feed(s, notified("a"), notified("b"), initLine, wakeResult("a"))
	if a := r.next(t); a.Turn.Owner.Inherited == nil || a.Turn.Owner.Inherited.RequestID != "req-1" {
		t.Fatalf("A's wake-up %+v, want it credited to req-1", a)
	}
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("guard lifted while B is unreported")
	}
	feed(s, initLine, wakeResult("b"))
	if b := r.next(t); b.Turn.Owner.Inherited == nil || b.Turn.Owner.Inherited.RequestID != "req-2" {
		t.Fatalf("B's wake-up %+v, want it credited to req-2", b)
	}
	if _, guarded := s.Guard(); guarded {
		t.Fatal("guard on after both reports")
	}
}

// A guarded foreground task whose end comes after its turn's result went on past its
// turn, so Claude may wake for it: it keeps the guard (fail closed), and its wake-up is
// credited to its request.
func TestALateForegroundEndKeepsTheGuard(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-17"},
		`{"type":"system","subtype":"task_started","task_id":"fg","run_id":"run-fg","is_backgrounded":false}`)
	runTurn(t, s, r, owner)
	feed(s, notified("fg"))
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("a guarded task that ended after its turn left no guard")
	}
	feed(s, initLine, wakeResult("fg"))
	res := r.next(t)
	if !res.Guarded || res.Turn.Owner.Inherited == nil || res.Turn.Owner.Inherited.RequestID != "req-17" {
		t.Fatalf("wake-up %+v, want it guarded and credited to req-17", res)
	}
}

// Interrupting a folded prompt that already has its answer does nothing.
func TestAnAnsweredFoldedPromptCannotBeInterrupted(t *testing.T) {
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	u := p.UUID
	feed(s, lc(u, "queued"), initLine, lc(u, "started"), result("both"))
	r.next(t)
	if ok, _ := s.Interrupt(context.Background()); ok {
		t.Fatal("Interrupt reported success for an answered prompt")
	}
	feed(s, lc(u, "completed"))
	if res := r.next(t); res.Turn.ID != p.ID || res.Interrupted {
		t.Fatalf("result %+v, want it not interrupted", res)
	}
}

// A wake-up turn whose result names no run is credited to the guard in force when it
// started (a delivered task's unreported work), not to the owner's last prompt.
func TestAWakeUpNamingNoRunKeepsTheGuardItStartedUnder(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-18"}, bgStarted("z"))
	runTurn(t, s, r, owner)
	feed(s, notified("z"), initLine, `{"type":"result","subtype":"success","result":"wake","origin":{"kind":"task-notification"}}`)
	res := r.next(t)
	if res.Turn.Owner.Inherited == nil || res.Turn.Owner.Inherited.RequestID != "req-18" || !res.Guarded {
		t.Fatalf("wake-up %+v, want it under req-18's guard", res)
	}
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("a report naming no run lifted the guard")
	}
}

// A prompt taken into a guarded task's notification turn, whose result names no
// prompt, reports the guard it ran under although the report lifts the guard.
func TestAFoldedPromptKeepsTheGuardItRanUnder(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-27"}, bgStarted("bg"))
	feed(s, notified("bg"))
	p, _ := s.Enqueue(owner, "p")
	u := p.UUID
	feed(s, lc(u, "queued"), initLine, lc(u, "started"), wakeResult("bg"), lc(u, "completed"))
	r.next(t)
	if res := r.next(t); res.Turn.ID != p.ID || !res.Guarded {
		t.Fatalf("folded prompt %+v, want it reported as guarded", res)
	}
}

// Once the turn a prompt was taken into has ended, the prompt is no longer running: a
// following wake-up is its own turn, and the prompt keeps the folded answer.
func TestAFoldedPromptIsNotTheRunningTurnAfterItsAnswer(t *testing.T) {
	s, r := newTestSession(t)
	runTurn(t, s, r, Owner{Kind: OwnerTask, RequestID: "req-28"}, bgStarted("bg"))
	p, _ := s.Enqueue(owner, "p")
	u := p.UUID
	feed(s, lc(u, "queued"), initLine, lc(u, "started"), result("both"))
	r.next(t)
	if cur, ok := s.Current(); ok && cur.ID == p.ID {
		t.Fatalf("the answered folded prompt is still reported as running")
	}
	feed(s, notified("bg"), initLine, wakeResult("bg"))
	var gotPrompt, gotWake bool
	for i := 0; i < 2; i++ {
		res := r.next(t)
		switch {
		case res.Turn.ID == p.ID:
			gotPrompt = res.Text == "both"
		case res.Turn.Owner.Kind == OwnerAgent:
			gotWake = res.Turn.Owner.Inherited != nil && res.Turn.Owner.Inherited.RequestID == "req-28"
		}
	}
	if !gotPrompt || !gotWake {
		t.Fatalf("prompt answered %v, wake-up credited %v", gotPrompt, gotWake)
	}
}

// A folded prompt whose lifecycle end never comes does not stall the queue.
func TestAFoldedPromptWithALostEndDoesNotStallTheQueue(t *testing.T) {
	old := answeredWait
	answeredWait = 100 * time.Millisecond
	defer func() { answeredWait = old }()
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	s.Enqueue(owner, "NEXTPROMPT")
	u := p.UUID
	feed(s, lc(u, "queued"), initLine, lc(u, "started"), result("both"))
	r.next(t)
	if res := r.next(t); res.Turn.ID != p.ID || res.Text != "both" {
		t.Fatalf("result %+v", res)
	}
	written(t, s, "NEXTPROMPT")
}

// OnStart sees each prompt, in order, before it is written to the agent.
func TestOnStartRunsBeforeEachPromptIsWritten(t *testing.T) {
	var mu sync.Mutex
	var started []string
	s, r := start(t, Config{OnStart: func(tu Turn) bool {
		mu.Lock()
		started = append(started, tu.Prompt)
		mu.Unlock()
		return true
	}})
	s.Enqueue(owner, "one")
	s.Enqueue(owner, "two")
	r.next(t)
	r.next(t)
	mu.Lock()
	defer mu.Unlock()
	if len(started) != 2 || started[0] != "one" || started[1] != "two" {
		t.Fatalf("OnStart saw %v", started)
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

// Cancel acts on its own turn only: queued, written-but-not-started, or running. It never interrupts another turn.
func TestCancelStopsOnlyItsOwnTurn(t *testing.T) {
	s, r := start(t, Config{})
	slow, _ := s.Enqueue(owner, "SLOW")
	queued, _ := s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-q"}, "never")
	waitFor(t, func() bool { cur, ok := s.Current(); return ok && cur.ID == slow.ID })
	if ok, err := s.Cancel(context.Background(), "t-none"); ok || err != nil {
		t.Fatalf("cancel of an unknown turn = %v, %v", ok, err)
	}
	if ok, _ := s.Cancel(context.Background(), queued.ID); !ok || len(s.Queued()) != 0 {
		t.Fatal("the queued turn was not withdrawn")
	}
	if ok, err := s.Cancel(context.Background(), slow.ID); !ok || err != nil {
		t.Fatalf("cancel of the running turn = %v, %v", ok, err)
	}
	if res := r.next(t); res.Turn.ID != slow.ID || !res.Interrupted {
		t.Fatalf("result %+v", res)
	}
	// The turn has ended: cancelling it again must not interrupt the next one.
	next, _ := s.Enqueue(owner, "SLOW next")
	waitFor(t, func() bool { cur, ok := s.Current(); return ok && cur.ID == next.ID })
	if ok, _ := s.Cancel(context.Background(), slow.ID); ok {
		t.Fatal("cancel of an ended turn acted")
	}
	if cur, ok := s.Current(); !ok || cur.ID != next.ID {
		t.Fatal("the next turn stopped")
	}
	select {
	case res := <-r.ch:
		t.Fatalf("the next turn ended: %+v", res)
	case <-time.After(300 * time.Millisecond):
	}
	_, _ = s.Interrupt(context.Background())
}

// A turn written to the agent but not started yet is cancelled as it starts.
func TestCancelOfAWrittenTurnIsSentWhenItStarts(t *testing.T) {
	s, r := newTestSession(t)
	p, _ := s.Enqueue(owner, "p")
	u := s.current.UUID
	if _, running := s.Current(); running {
		t.Fatal("the test needs a turn that has not started")
	}
	if ok, err := s.Cancel(context.Background(), p.ID); !ok || err != nil {
		t.Fatalf("cancel = %v, %v", ok, err)
	}
	feed(s, lc(u, "queued"), lc(u, "started"))
	written(t, s, `"interrupt"`)
	feed(s, initLine, `{"type":"result","subtype":"error_during_execution","is_error":true,"user_message_uuids":["`+u+`"]}`, lc(u, "cancelled"))
	if res := r.next(t); res.Turn.ID != p.ID || !res.Interrupted {
		t.Fatalf("result %+v", res)
	}
}

// OnStart may refuse a turn: it is never written and ends NotStarted, and the next turn runs.
func TestOnStartCanRefuseATurn(t *testing.T) {
	s, r := start(t, Config{OnStart: func(tu Turn) bool { return tu.Prompt != "refuse me" }})
	a, _ := s.Enqueue(owner, "refuse me")
	b, _ := s.Enqueue(owner, "fine")
	if res := r.next(t); res.Turn.ID != a.ID || res.Subtype != NotStarted || !res.IsError {
		t.Fatalf("refused turn: %+v", res)
	}
	if res := r.next(t); res.Turn.ID != b.ID || res.Text != "done: fine" {
		t.Fatalf("next turn: %+v", res)
	}
}
