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
		if strings.Contains(prompt, "BIG") {
			emit(map[string]any{"type": "assistant", "pad": strings.Repeat("x", 2<<20)})
		}
		text := "done: " + prompt
		if strings.Contains(prompt, "AUTO") || strings.Contains(prompt, "LOST") || strings.Contains(prompt, "FOLD") {
			emit(map[string]any{"type": "system", "subtype": "background_tasks_changed",
				"tasks": []any{map[string]any{"task_id": "bg1"}}})
			emit(map[string]any{"type": "system", "subtype": "task_started", "task_id": "bg1", "is_backgrounded": true})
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
		if strings.Contains(prompt, "SLOW") || strings.Contains(prompt, "STUBBORN") || strings.Contains(prompt, "MIDTURN") {
			deadline := time.After(200 * time.Millisecond)
			if strings.Contains(prompt, "SLOW") {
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
		if interrupted {
			emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true})
		} else {
			emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": text})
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
				"result": wake, "origin": map[string]any{"kind": "task-notification"}})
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
			emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "folded"})
			lifecycle(u, "completed")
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
	again, _ := s.Enqueue(owner, "again")
	if res := r.next(t); res.Turn.ID != again.ID || res.Guarded {
		t.Fatalf("guard stuck after the wake-up was taken in: %+v", res)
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
	if res := r.next(t); res.Turn.ID != t1.ID || res.Subtype != "success" {
		t.Fatalf("result %+v", res)
	}
}

// A background task that ends without a task_notification is still dropped when
// background_tasks_changed no longer lists it, so its guard does not stick.
func TestABackgroundTaskThatEndsSilentlyDoesNotHoldTheGuardForever(t *testing.T) {
	s, r := start(t, Config{})
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-7"}, "LOST")
	r.next(t)
	if _, guarded := s.Guard(); !guarded {
		t.Fatal("guard lifted while the background task was open")
	}
	// The first owner turn after it may take in its end, so it is guarded; the next is not.
	s.Enqueue(owner, "one")
	r.next(t)
	two, _ := s.Enqueue(owner, "two")
	if res := r.next(t); res.Turn.ID != two.ID || res.Guarded {
		t.Fatalf("guard stuck: %+v", res)
	}
}

func TestForgetBackgroundLiftsAStuckGuard(t *testing.T) {
	s, r := start(t, Config{})
	s.Enqueue(Owner{Kind: OwnerTask, RequestID: "req-8"}, "AUTO")
	r.next(t)
	s.ForgetBackground()
	if _, guarded := s.Guard(); guarded {
		t.Fatal("guard still on after ForgetBackground")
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
