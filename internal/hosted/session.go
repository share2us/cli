// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

// Package hosted runs an agent session that Share2Us hosts itself (ADR-062): a Claude
// process in stream-json mode, fed one turn at a time from a queue Share2Us owns.
//
// Facts this relies on, checked with Claude Code 2.1.354 and 2.1.357 (2026-12-22/23):
//   - each turn opens with a system/init event and ends with exactly one result event;
//   - a prompt written while a turn runs is absorbed into that turn, so nothing is written
//     until the running turn's result arrives;
//   - a control_request of subtype "interrupt" stops the running turn, which then ends
//     with a result of subtype error_during_execution;
//   - --resume <session id> continues the session in a new process.
//
// The package knows nothing about the daemon, the guard or the API: the caller decides
// who a turn belongs to and what to do with its result.
package hosted

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// Owner kinds of a turn.
const (
	// OwnerLocal is the owner at this machine, in the s2u session screen.
	OwnerLocal = "owner"
	// OwnerRemote is the owner from another of their devices (phone, portal).
	OwnerRemote = "remote"
	// OwnerTask is a delivered task (another device, an agent, a ShareNet member):
	// the read-only guard applies to its turn.
	OwnerTask = "task"
	// OwnerAgent is a turn the agent started by itself, for example when a background
	// task it ran finishes. It inherits the guard of the turn that ran before it.
	OwnerAgent = "agent"
)

// Owner says whose turn it is.
type Owner struct {
	Kind      string `json:"kind"`
	RequestID string `json:"request_id,omitempty"` // OwnerTask: the delivered request
	From      string `json:"from,omitempty"`       // who sent it, for display
	// Inherited is set on an OwnerAgent turn: the owner of the turn before it.
	Inherited *Owner `json:"inherited,omitempty"`
}

// Guarded reports whether the read-only guard applies to a turn with this owner.
func (o Owner) Guarded() bool {
	if o.Kind == OwnerAgent {
		return o.Inherited == nil || o.Inherited.Guarded()
	}
	return o.Kind == OwnerTask
}

// Turn is one prompt and the agent's work on it.
type Turn struct {
	ID       string    `json:"id"`
	Owner    Owner     `json:"owner"`
	Prompt   string    `json:"prompt"`
	Queued   time.Time `json:"queued"`
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
}

// Result is how a turn ended.
type Result struct {
	Turn      Turn
	Subtype   string // success, error_during_execution, error_max_turns, ... or "exited"
	IsError   bool
	Text      string // the final message, when the turn succeeded
	SessionID string
	// Interrupted is set when the turn ended after an Interrupt call.
	Interrupted bool
	// Guarded is whether the guard applied to the turn when it ended (see Session.Guard).
	Guarded bool
}

// Event is one line of the agent's output, tagged with the turn it belongs to.
type Event struct {
	Seq    uint64          `json:"seq"`
	TurnID string          `json:"turn_id,omitempty"`
	Type   string          `json:"type"`
	Sub    string          `json:"subtype,omitempty"`
	Raw    json.RawMessage `json:"raw"`
}

// Config starts a hosted session.
type Config struct {
	Command string   // the agent binary, "claude" when empty
	Args    []string // extra flags (model, settings, permission tool, permission mode)
	Dir     string   // the project directory
	Env     []string // the process environment; nil inherits the daemon's
	// SessionID resumes that session; empty starts a new one.
	SessionID string
	// OnResult is called, outside the session lock, once per finished turn.
	OnResult func(Result)
	// History is how many recent events a new subscriber is sent first.
	History int
}

// ErrClosed is returned once the agent process has exited.
var ErrClosed = errors.New("the hosted session has ended")

// Session is a running hosted agent process and its turn queue.
type Session struct {
	cfg   Config
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}

	mu          sync.Mutex
	sessionID   string
	queue       []Turn
	current     *Turn
	last        *Owner // the owner of the last turn that ran
	interrupted bool
	curSeq      uint64 // the event seq when the current turn started
	// tasks are the agent's tasks (Bash, subagents) that have started and not yet sent
	// their task_notification, with the owner of the turn that started them. One still
	// open when its turn ends runs in the background and wakes the agent when it ends.
	tasks map[string]Owner
	// woken is the guarded owner of a background task that has finished: the turn that
	// takes in its notification runs guarded. It is cleared by the result of a turn that
	// started after the notification, the latest point Claude can deliver it.
	woken    *Owner
	wokenSeq uint64
	exitErr  error
	seq      uint64
	nextTurn uint64
	nextCtl  uint64
	history  []Event
	subs     map[*Subscription]struct{}
	controls map[string]chan json.RawMessage
	writeMu  sync.Mutex
}

// Start runs the agent process. It is stopped by ctx or Close.
func Start(ctx context.Context, cfg Config) (*Session, error) {
	if cfg.Command == "" {
		cfg.Command = "claude"
	}
	if cfg.History <= 0 {
		cfg.History = 500
	}
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose"}
	if cfg.SessionID != "" {
		args = append(args, "--resume", cfg.SessionID)
	}
	args = append(args, cfg.Args...)
	cmd := exec.CommandContext(ctx, cfg.Command, args...)
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env
	cmd.WaitDelay = 5 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", cfg.Command, err)
	}
	s := &Session{
		cfg: cfg, cmd: cmd, stdin: stdin, done: make(chan struct{}),
		sessionID: cfg.SessionID,
		subs:      map[*Subscription]struct{}{},
		controls:  map[string]chan json.RawMessage{},
		tasks:     map[string]Owner{},
	}
	go s.read(stdout)
	return s, nil
}

// SessionID is the agent's session id, known after the first turn starts (or the one
// being resumed).
func (s *Session) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// Done is closed when the agent process has exited.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err is why the process exited, once Done is closed.
func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitErr
}

// Enqueue adds a turn at the end of the queue and returns it with its id. It is sent
// to the agent as soon as no turn is running.
func (s *Session) Enqueue(owner Owner, prompt string) (Turn, error) {
	s.mu.Lock()
	if s.exitErr != nil || s.closedLocked() {
		s.mu.Unlock()
		return Turn{}, ErrClosed
	}
	s.nextTurn++
	t := Turn{ID: "t" + strconv.FormatUint(s.nextTurn, 10), Owner: owner, Prompt: prompt, Queued: time.Now().UTC()}
	s.queue = append(s.queue, t)
	send := s.dispatchLocked()
	s.mu.Unlock()
	return t, send()
}

// Withdraw removes a queued turn that has not started. It reports false when the turn
// is running, finished or unknown.
func (s *Session) Withdraw(turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, t := range s.queue {
		if t.ID == turnID {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			return true
		}
	}
	return false
}

// Current is the running turn, if any.
func (s *Session) Current() (Turn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		return Turn{}, false
	}
	return *s.current, true
}

// Guard is the running turn and whether the read-only guard applies to it. It fails
// closed: a turn is guarded when its owner is, when a guarded turn's background task is
// still running (its notification could be taken into this turn), or when such a task
// has just finished. With no turn running it reports the guard the next agent-started
// turn would get.
func (s *Session) Guard() (Turn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var t Turn
	if s.current != nil {
		t = *s.current
	}
	return t, s.guardedLocked()
}

func (s *Session) guardedLocked() bool {
	if s.current != nil && s.current.Owner.Guarded() {
		return true
	}
	if s.woken != nil {
		return true
	}
	for _, o := range s.tasks {
		if o.Guarded() {
			return true
		}
	}
	return false
}

// guardOwnerLocked is the guarded owner the running turn's guard comes from, or the
// turn's own owner.
func (s *Session) guardOwnerLocked() Owner {
	if s.current != nil && s.current.Owner.Guarded() {
		return s.current.Owner
	}
	if s.woken != nil {
		return *s.woken
	}
	for _, o := range s.tasks {
		if o.Guarded() {
			return o
		}
	}
	if s.current != nil {
		return s.current.Owner
	}
	return Owner{Kind: OwnerLocal}
}

// Queued is a copy of the turns waiting to run, in order.
func (s *Session) Queued() []Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Turn(nil), s.queue...)
}

// Interrupt stops the running turn. It returns once the agent has acknowledged the
// request; the turn's result follows. It reports false when no turn was running.
func (s *Session) Interrupt(ctx context.Context) (bool, error) {
	s.mu.Lock()
	if s.current == nil {
		s.mu.Unlock()
		return false, nil
	}
	s.interrupted = true
	s.mu.Unlock()
	if _, err := s.control(ctx, map[string]any{"subtype": "interrupt"}); err != nil {
		return true, err
	}
	return true, nil
}

// control sends a control request and waits for its response.
func (s *Session) control(ctx context.Context, request map[string]any) (json.RawMessage, error) {
	s.mu.Lock()
	if s.closedLocked() {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	s.nextCtl++
	id := "s2u-" + strconv.FormatUint(s.nextCtl, 10)
	ch := make(chan json.RawMessage, 1)
	s.controls[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.controls, id)
		s.mu.Unlock()
	}()
	if err := s.write(map[string]any{"type": "control_request", "request_id": id, "request": request}); err != nil {
		return nil, err
	}
	select {
	case resp := <-ch:
		return resp, nil
	case <-s.done:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close ends the session: stdin is closed so the agent finishes, and the process is
// killed if it has not exited after grace.
func (s *Session) Close(grace time.Duration) error {
	s.writeMu.Lock()
	_ = s.stdin.Close()
	s.writeMu.Unlock()
	select {
	case <-s.done:
	case <-time.After(grace):
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		<-s.done
	}
	return nil
}

func (s *Session) closedLocked() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// dispatchLocked makes the next queued turn the running one when none runs, and
// returns the write that sends it, to be called after s.mu is released: a large prompt
// must not hold the lock the output reader needs. If the write fails the process is
// going away, and its exit ends the turn.
func (s *Session) dispatchLocked() func() error {
	if s.current != nil || len(s.queue) == 0 {
		return func() error { return nil }
	}
	t := s.queue[0]
	s.queue = s.queue[1:]
	t.Started = time.Now().UTC()
	s.current = &t
	s.curSeq = s.seq
	s.interrupted = false
	owner := t.Owner
	s.last = &owner
	msg := map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": t.Prompt}}
	return func() error { return s.write(msg) }
}

func (s *Session) write(v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.stdin.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("write to the hosted session: %w", err)
	}
	return nil
}

type header struct {
	Type      string `json:"type"`
	TaskID    string `json:"task_id"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	IsError   bool   `json:"is_error"`
	Result    string `json:"result"`
	Response  struct {
		RequestID string          `json:"request_id"`
		Response  json.RawMessage `json:"response"`
	} `json:"response"`
}

func (s *Session) read(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		var h header
		if json.Unmarshal(line, &h) != nil || h.Type == "" {
			continue // not a stream-json event (a stray log line)
		}
		s.handle(h, line)
	}
	err := s.cmd.Wait()
	if err == nil {
		err = ErrClosed
	}
	s.mu.Lock()
	s.exitErr = err
	var res *Result
	if s.current != nil {
		t := *s.current
		t.Finished = time.Now().UTC()
		res = &Result{Turn: t, Subtype: "exited", IsError: true, Text: "the agent process exited: " + err.Error(),
			SessionID: s.sessionID, Interrupted: s.interrupted, Guarded: s.guardedLocked()}
		s.current = nil
	}
	subs := s.subs
	s.subs = map[*Subscription]struct{}{}
	close(s.done)
	s.mu.Unlock()
	for sub := range subs {
		sub.close()
	}
	if res != nil && s.cfg.OnResult != nil {
		s.cfg.OnResult(*res)
	}
}

func (s *Session) handle(h header, line []byte) {
	s.mu.Lock()
	if h.SessionID != "" {
		s.sessionID = h.SessionID
	}
	if h.Type == "control_response" {
		if ch, ok := s.controls[h.Response.RequestID]; ok {
			ch <- h.Response.Response
		}
		s.mu.Unlock()
		return
	}
	if h.Type == "system" && h.Subtype == "init" && s.current == nil {
		// A turn the agent started itself (a background task finished). Nothing is sent
		// until it ends, and it keeps the guard of the turn before it.
		inherit := s.last
		if s.woken != nil {
			inherit = s.woken
		}
		s.nextTurn++
		t := Turn{ID: "t" + strconv.FormatUint(s.nextTurn, 10), Owner: Owner{Kind: OwnerAgent, Inherited: inherit},
			Queued: time.Now().UTC(), Started: time.Now().UTC()}
		s.current = &t
		s.curSeq = s.seq
		s.interrupted = false
	}
	if h.Type == "system" && h.TaskID != "" {
		switch h.Subtype {
		case "task_started":
			s.tasks[h.TaskID] = s.guardOwnerLocked()
		case "task_notification":
			if o, ok := s.tasks[h.TaskID]; ok {
				delete(s.tasks, h.TaskID)
				if o.Guarded() {
					s.woken, s.wokenSeq = &o, s.seq+1 // the seq this event gets
				}
			}
		}
	}
	turnID := ""
	if s.current != nil {
		turnID = s.current.ID
	}
	s.seq++
	ev := Event{Seq: s.seq, TurnID: turnID, Type: h.Type, Sub: h.Subtype, Raw: json.RawMessage(line)}
	s.history = append(s.history, ev)
	if over := len(s.history) - s.cfg.History; over > 0 {
		s.history = append(s.history[:0:0], s.history[over:]...)
	}
	for sub := range s.subs {
		if !sub.offer(ev) {
			delete(s.subs, sub) // too slow: dropped rather than stalling the session
			sub.close()
		}
	}
	var res *Result
	send := func() error { return nil }
	if h.Type == "result" && s.current != nil {
		t := *s.current
		t.Finished = time.Now().UTC()
		res = &Result{Turn: t, Subtype: h.Subtype, IsError: h.IsError, Text: h.Result, SessionID: s.sessionID,
			Interrupted: s.interrupted, Guarded: s.guardedLocked()}
		if s.woken != nil && s.curSeq >= s.wokenSeq {
			s.woken = nil
		}
		s.current = nil
		send = s.dispatchLocked()
	}
	s.mu.Unlock()
	if res != nil && s.cfg.OnResult != nil {
		s.cfg.OnResult(*res)
	}
	_ = send() // a failed write surfaces as the process exiting
}

// Subscription receives the session's events: first the recent history, then live.
type Subscription struct {
	C    <-chan Event
	ch   chan Event
	once sync.Once
	s    *Session
}

// Subscribe starts receiving events. A subscriber that falls more than buffer events
// behind is dropped and its channel closed.
func (s *Session) Subscribe(buffer int) *Subscription {
	if buffer <= 0 {
		buffer = 256
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan Event, buffer+len(s.history))
	sub := &Subscription{C: ch, ch: ch, s: s}
	for _, ev := range s.history {
		ch <- ev
	}
	if s.closedLocked() {
		sub.close()
		return sub
	}
	s.subs[sub] = struct{}{}
	return sub
}

// Stop ends the subscription.
func (sub *Subscription) Stop() {
	sub.s.mu.Lock()
	delete(sub.s.subs, sub)
	sub.s.mu.Unlock()
	sub.close()
}

func (sub *Subscription) offer(ev Event) bool {
	select {
	case sub.ch <- ev:
		return true
	default:
		return false
	}
}

func (sub *Subscription) close() { sub.once.Do(func() { close(sub.ch) }) }
