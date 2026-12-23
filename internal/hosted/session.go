// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

// Package hosted runs an agent session that Share2Us hosts itself (ADR-062): a Claude
// process in stream-json mode, fed one turn at a time from a queue Share2Us owns.
//
// Facts this relies on, checked with Claude Code 2.1.354 and 2.1.357 (2026-12-22/23):
//   - each of Claude's turns opens with a system/init event and ends with one result;
//   - a prompt written while a turn runs is taken into that turn, so a prompt is written
//     only while Claude is idle;
//   - with --replay-user-messages, a prompt sent with a uuid gets command_lifecycle
//     events (queued, started, then completed or, after an interrupt, cancelled)
//     carrying that uuid, so a result is matched to
//     the prompt it answers and not assumed from the order of events;
//   - a turn Claude starts by itself (a background task finished) has an init that no
//     "started" precedes, and its result carries origin.kind "task-notification";
//   - background_tasks_changed lists every background task still open;
//   - a control_request "interrupt" stops the running turn (result
//     error_during_execution); sent while idle it is answered and does nothing;
//   - --resume <session id> continues the session in a new process.
//
// The package knows nothing about the daemon, the guard or the API: the caller decides
// who a turn belongs to and what to do with its result.
package hosted

import (
	"bufio"
	"context"
	"crypto/rand"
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
	// task it ran finishes. It inherits the guard of the turn that caused it.
	OwnerAgent = "agent"
)

// Owner says whose turn it is.
type Owner struct {
	Kind      string `json:"kind"`
	RequestID string `json:"request_id,omitempty"` // OwnerTask: the delivered request
	From      string `json:"from,omitempty"`       // who sent it, for display
	// Inherited is set on an OwnerAgent turn: the owner of the turn that caused it.
	Inherited *Owner `json:"inherited,omitempty"`
}

// Guarded reports whether the read-only guard applies to a turn with this owner. It
// fails closed: only the owner's own kinds are unguarded, and any other or empty kind
// is guarded.
func (o Owner) Guarded() bool {
	switch o.Kind {
	case OwnerLocal, OwnerRemote:
		return false
	case OwnerAgent:
		return o.Inherited == nil || o.Inherited.Guarded()
	default:
		return true
	}
}

// Turn is one prompt and the agent's work on it.
type Turn struct {
	ID       string    `json:"id"`
	UUID     string    `json:"uuid,omitempty"` // sent with the prompt; Claude's lifecycle events carry it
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
	// Interrupted is set when Interrupt was called for this turn.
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

// ControlHandler answers a control request the agent sends (for example can_use_tool).
// It runs on its own goroutine and may block, for example while the owner decides.
// The returned value is sent as the response; an error is sent as an error response.
type ControlHandler func(ctx context.Context, subtype string, request json.RawMessage) (any, error)

// Config starts a hosted session.
type Config struct {
	Command string   // the agent binary, "claude" when empty
	Args    []string // extra flags (model, settings, permission mode)
	Dir     string   // the project directory
	Env     []string // the process environment; nil inherits the daemon's
	// SessionID resumes that session; empty starts a new one.
	SessionID string
	// OnResult is called once per finished turn, in order, on a goroutine of its own:
	// it may call the session's methods, including Interrupt.
	OnResult func(Result)
	// OnControl answers the agent's control requests; nil refuses them.
	OnControl ControlHandler
	// History is how many recent events a new subscriber is sent first.
	History int
	// MaxLine is the longest output line accepted; a longer one ends the session.
	MaxLine int
}

// ErrClosed is returned once the agent process has exited.
var ErrClosed = errors.New("the hosted session has ended")

// Session is a running hosted agent process and its turn queue.
type Session struct {
	cfg     Config
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	done    chan struct{}
	ctx     context.Context
	stop    context.CancelFunc
	results *resultQueue

	mu        sync.Mutex
	sessionID string
	queue     []Turn
	// current is the prompt written to the agent and not yet completed. At most one is
	// outstanding, and it is written only while the agent is idle.
	current    *Turn
	curStarted bool    // its lifecycle "started" (or, without lifecycle events, its init) was seen
	curInit    bool    // its own init was seen
	curResult  *header // the result that answered it, waiting for its "completed"
	curGuarded bool    // whether the guard applied when that result came
	// agent is a turn the agent started by itself and is running.
	agent *Turn
	// busy is true between one of the agent's inits and its result.
	busy bool
	// lifecycle is true once the agent has sent a command_lifecycle event.
	lifecycle bool
	turnSeq   uint64 // the seq of the agent's current (or last) init
	last      *Owner // the owner of the last prompt sent
	// interrupted is the id of the turn Interrupt was last called for.
	interrupted string
	// tasks are the agent's open tasks (Bash, subagents) with the owner whose guard they
	// carry. One still open when its turn ends runs in the background and wakes the agent
	// when it ends.
	tasks map[string]task
	// woken is the guarded owner of a background task that has finished: the turn that
	// takes in its notification runs guarded. It is cleared by the result of a turn that
	// started after the notification.
	woken    *Owner
	wokenSeq uint64
	exitErr  error
	seq      uint64
	nextTurn uint64
	nextCtl  uint64
	history  []Event
	subs     map[*Subscription]struct{}
	controls map[string]chan controlReply
	// writeMu orders writes to the agent. Lock order: mu, then writeMu.
	writeMu sync.Mutex
}

type task struct {
	owner      Owner
	background bool
}

// Start runs the agent process. It is stopped by ctx or Close.
func Start(ctx context.Context, cfg Config) (*Session, error) {
	if cfg.Command == "" {
		cfg.Command = "claude"
	}
	if cfg.History <= 0 {
		cfg.History = 500
	}
	if cfg.MaxLine <= 0 {
		cfg.MaxLine = 64 << 20
	}
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--replay-user-messages"}
	if cfg.SessionID != "" {
		args = append(args, "--resume", cfg.SessionID)
	}
	args = append(args, cfg.Args...)
	runCtx, stop := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, cfg.Command, args...)
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env
	cmd.WaitDelay = 5 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stop()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		stop()
		return nil, fmt.Errorf("start %s: %w", cfg.Command, err)
	}
	s := &Session{
		cfg: cfg, cmd: cmd, stdin: stdin, done: make(chan struct{}), ctx: runCtx, stop: stop,
		results:   newResultQueue(cfg.OnResult),
		sessionID: cfg.SessionID,
		subs:      map[*Subscription]struct{}{},
		controls:  map[string]chan controlReply{},
		tasks:     map[string]task{},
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
// to the agent as soon as the agent is idle and the turns before it have completed.
func (s *Session) Enqueue(owner Owner, prompt string) (Turn, error) {
	s.mu.Lock()
	if s.closedLocked() {
		s.mu.Unlock()
		return Turn{}, ErrClosed
	}
	s.nextTurn++
	t := Turn{ID: "t" + strconv.FormatUint(s.nextTurn, 10), UUID: newUUID(), Owner: owner, Prompt: prompt,
		Queued: time.Now().UTC()}
	s.queue = append(s.queue, t)
	send := s.dispatchLocked()
	s.mu.Unlock()
	return t, send()
}

// Withdraw removes a queued turn that has not been sent. It reports false when the turn
// was sent, finished or unknown.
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

// Current is the running turn, if any: the one the agent started by itself, or else
// the prompt sent to it.
func (s *Session) Current() (Turn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.runningLocked(); t != nil {
		return *t, true
	}
	return Turn{}, false
}

// runningLocked is the turn the agent is working on: its own, or the prompt sent to it
// once it has started (a prompt still in flight to an idle agent is not running yet).
func (s *Session) runningLocked() *Turn {
	if s.agent != nil {
		return s.agent
	}
	if s.current != nil && (s.curStarted || s.busy) {
		return s.current
	}
	return nil
}

// Guard is the running turn and whether the read-only guard applies to it. It fails
// closed: a turn is guarded when its owner is, when the prompt sent is a guarded one,
// when a guarded turn's task is still open (its notification could be taken into this
// turn), or when such a task has just finished. With no turn running it reports the
// guard the next agent-started turn would get.
func (s *Session) Guard() (Turn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var t Turn
	if r := s.runningLocked(); r != nil {
		t = *r
	}
	return t, s.guardedLocked()
}

func (s *Session) guardedLocked() bool {
	_, guarded := s.guardOwnerLocked()
	return guarded
}

// guardOwnerLocked is the guarded owner the guard comes from, if any, or else the
// running turn's own owner.
func (s *Session) guardOwnerLocked() (Owner, bool) {
	for _, t := range []*Turn{s.agent, s.current} {
		if t != nil && t.Owner.Guarded() {
			return t.Owner, true
		}
	}
	if s.woken != nil {
		return *s.woken, true
	}
	for _, tk := range s.tasks {
		if tk.owner.Guarded() {
			return tk.owner, true
		}
	}
	if r := s.runningLocked(); r != nil {
		return r.Owner, false
	}
	return Owner{Kind: OwnerLocal}, false
}

// ForgetBackground drops what the session knows of the agent's open background tasks
// and finished ones not yet taken in, which ends the guard they hold. It is for the
// owner's explicit action when the agent never reported a task's end.
func (s *Session) ForgetBackground() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks = map[string]task{}
	s.woken = nil
}

// Queued is a copy of the turns waiting to be sent, in order.
func (s *Session) Queued() []Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Turn(nil), s.queue...)
}

// Interrupt stops the running turn. It returns once the agent has acknowledged the
// request; the turn's result follows. It reports false when no turn was running.
//
// The request is written before any later prompt can be: the running turn is chosen
// and the write slot taken under the same lock, so a turn that ends meanwhile cannot
// be followed by the next prompt ahead of the interrupt, which then finds Claude idle
// and does nothing.
func (s *Session) Interrupt(ctx context.Context) (bool, error) {
	s.mu.Lock()
	t := s.runningLocked()
	if t == nil || s.closedLocked() {
		s.mu.Unlock()
		return false, nil
	}
	s.interrupted = t.ID
	id, ch := s.registerControlLocked()
	s.writeMu.Lock()
	s.mu.Unlock()
	err := s.writeHeld(map[string]any{"type": "control_request", "request_id": id,
		"request": map[string]any{"subtype": "interrupt"}})
	s.writeMu.Unlock()
	if err != nil {
		s.dropControl(id)
		return true, err
	}
	_, err = s.awaitControl(ctx, id, ch)
	return true, err
}

type controlReply struct {
	Subtype  string          `json:"subtype"`
	Response json.RawMessage `json:"response"`
	Error    string          `json:"error"`
}

func (s *Session) registerControlLocked() (string, chan controlReply) {
	s.nextCtl++
	id := "s2u-" + strconv.FormatUint(s.nextCtl, 10)
	ch := make(chan controlReply, 1)
	s.controls[id] = ch
	return id, ch
}

func (s *Session) dropControl(id string) {
	s.mu.Lock()
	delete(s.controls, id)
	s.mu.Unlock()
}

func (s *Session) awaitControl(ctx context.Context, id string, ch chan controlReply) (json.RawMessage, error) {
	defer s.dropControl(id)
	select {
	case r := <-ch:
		if r.Subtype == "error" {
			if r.Error == "" {
				r.Error = "refused"
			}
			return nil, fmt.Errorf("the agent refused the request: %s", r.Error)
		}
		return r.Response, nil
	case <-s.done:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// answerControl replies to a control request the agent sent.
func (s *Session) answerControl(id, subtype string, request json.RawMessage) {
	var resp map[string]any
	if s.cfg.OnControl == nil {
		resp = map[string]any{"subtype": "error", "request_id": id,
			"error": "this Share2Us host does not answer " + subtype + " requests"}
	} else if v, err := s.cfg.OnControl(s.ctx, subtype, request); err != nil {
		resp = map[string]any{"subtype": "error", "request_id": id, "error": err.Error()}
	} else {
		resp = map[string]any{"subtype": "success", "request_id": id, "response": v}
	}
	_ = s.write(map[string]any{"type": "control_response", "response": resp})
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
		s.stop()
		<-s.done
	}
	return nil
}

func (s *Session) closedLocked() bool {
	select {
	case <-s.done:
		return true
	default:
		return s.exitErr != nil
	}
}

// dispatchLocked makes the next queued turn the outstanding one when the agent is idle
// and none is outstanding, and returns the write that sends it, to be called after s.mu
// is released: a large prompt must not hold the lock the output reader needs. If the
// write fails the process is going away, and its exit ends the turn.
func (s *Session) dispatchLocked() func() error {
	if s.current != nil || s.agent != nil || s.busy || len(s.queue) == 0 || s.closedLocked() {
		return func() error { return nil }
	}
	t := s.queue[0]
	s.queue = s.queue[1:]
	t.Started = time.Now().UTC()
	s.current = &t
	s.curStarted, s.curInit, s.curResult = false, false, nil
	owner := t.Owner
	s.last = &owner
	msg := map[string]any{"type": "user", "uuid": t.UUID,
		"message": map[string]any{"role": "user", "content": t.Prompt}}
	return func() error { return s.write(msg) }
}

func (s *Session) write(v any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.writeHeld(v)
}

// writeHeld writes one line; the caller holds writeMu.
func (s *Session) writeHeld(v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := s.stdin.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("write to the hosted session: %w", err)
	}
	return nil
}

type header struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	SessionID   string `json:"session_id"`
	IsError     bool   `json:"is_error"`
	Result      string `json:"result"`
	TaskID      string `json:"task_id"`
	CommandUUID string `json:"command_uuid"`
	State       string `json:"state"`
	RequestID   string `json:"request_id"`
	Request     struct {
		Subtype string `json:"subtype"`
	} `json:"request"`
	Response struct {
		controlReply
		RequestID string `json:"request_id"`
	} `json:"response"`
	Tasks []struct {
		TaskID string `json:"task_id"`
	} `json:"tasks"`
}

func (s *Session) read(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), s.cfg.MaxLine)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		var h header
		if json.Unmarshal(line, &h) != nil || h.Type == "" {
			continue // not a stream-json event (a stray log line)
		}
		s.handle(h, line)
	}
	readErr := sc.Err()
	if readErr != nil {
		// The agent would block on a pipe nobody reads: end it.
		s.stop()
	}
	err := s.cmd.Wait()
	switch {
	case readErr != nil:
		err = fmt.Errorf("reading the agent's output: %w", readErr)
	case err == nil:
		err = ErrClosed
	}
	s.mu.Lock()
	s.exitErr = err
	var ended []Result
	now := time.Now().UTC()
	for _, t := range []*Turn{s.agent, s.current} {
		if t != nil {
			done := *t
			done.Finished = now
			ended = append(ended, Result{Turn: done, Subtype: "exited", IsError: true,
				Text: "the agent process exited: " + err.Error(), SessionID: s.sessionID,
				Interrupted: s.interrupted == t.ID, Guarded: s.guardedLocked()})
		}
	}
	for _, t := range s.queue {
		ended = append(ended, Result{Turn: t, Subtype: "exited", IsError: true,
			Text: "the agent process exited before this prompt was sent: " + err.Error(), SessionID: s.sessionID,
			Guarded: t.Owner.Guarded()})
	}
	s.agent, s.current, s.queue = nil, nil, nil
	subs := s.subs
	s.subs = map[*Subscription]struct{}{}
	for _, r := range ended {
		s.results.push(r)
	}
	close(s.done)
	s.mu.Unlock()
	s.results.close()
	for sub := range subs {
		sub.close()
	}
	s.stop()
}

func (s *Session) handle(h header, line []byte) {
	s.mu.Lock()
	if h.SessionID != "" {
		s.sessionID = h.SessionID
	}
	switch h.Type {
	case "control_response":
		if ch, ok := s.controls[h.Response.RequestID]; ok {
			ch <- h.Response.controlReply
		}
		s.mu.Unlock()
		return
	case "control_request":
		go s.answerControl(h.RequestID, h.Request.Subtype, line)
	case "command_lifecycle":
		s.lifecycle = true
		if s.current != nil && h.CommandUUID == s.current.UUID {
			switch h.State {
			case "queued":
			case "started":
				s.curStarted = true
			default:
				// completed, cancelled (after an interrupt), or a state this version does
				// not know: the prompt is over either way.
				s.finishCurrentLocked()
			}
		}
	case "system":
		s.systemLocked(h)
	}
	turnID := ""
	if t := s.runningLocked(); t != nil {
		turnID = t.ID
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
	if h.Type == "result" {
		s.resultLocked(h)
	}
	send := s.dispatchLocked()
	s.mu.Unlock()
	_ = send() // a failed write surfaces as the process exiting
}

func (s *Session) systemLocked(h header) {
	switch h.Subtype {
	case "init":
		s.busy = true
		s.turnSeq = s.seq + 1 // the seq this event gets
		ours := s.current != nil && !s.curInit && (s.curStarted || !s.lifecycle)
		if ours {
			s.curInit, s.curStarted = true, true
			return
		}
		if s.agent == nil {
			// A turn the agent started by itself. It runs under the guard of the task
			// whose end woke it, else of the last prompt sent.
			inherit := s.last
			if s.woken != nil {
				inherit = s.woken
			}
			s.nextTurn++
			now := time.Now().UTC()
			s.agent = &Turn{ID: "t" + strconv.FormatUint(s.nextTurn, 10),
				Owner: Owner{Kind: OwnerAgent, Inherited: inherit}, Queued: now, Started: now}
		}
	case "task_started":
		if h.TaskID != "" {
			o, _ := s.guardOwnerLocked()
			s.tasks[h.TaskID] = task{owner: o, background: s.tasks[h.TaskID].background}
		}
	case "task_notification":
		s.taskEndedLocked(h.TaskID)
	case "background_tasks_changed":
		open := map[string]bool{}
		for _, t := range h.Tasks {
			open[t.TaskID] = true
			if tk, ok := s.tasks[t.TaskID]; ok {
				tk.background = true
				s.tasks[t.TaskID] = tk
			} else if t.TaskID != "" {
				o, _ := s.guardOwnerLocked()
				s.tasks[t.TaskID] = task{owner: o, background: true}
			}
		}
		for id, tk := range s.tasks {
			if !open[id] && (tk.background || !s.busy) {
				s.taskEndedLocked(id)
			}
		}
	}
}

func (s *Session) taskEndedLocked(id string) {
	tk, ok := s.tasks[id]
	if !ok {
		return
	}
	delete(s.tasks, id)
	if tk.owner.Guarded() {
		o := tk.owner
		s.woken, s.wokenSeq = &o, s.seq+1 // the seq this event gets
	}
}

func (s *Session) resultLocked(h header) {
	s.busy = false
	ours := s.current != nil && s.curStarted
	if s.agent != nil || !ours {
		// The agent's own turn ended (or a result no prompt explains: treated the same).
		t := s.agent
		if t == nil {
			inherit := s.last
			if s.woken != nil {
				inherit = s.woken
			}
			s.nextTurn++
			t = &Turn{ID: "t" + strconv.FormatUint(s.nextTurn, 10), Owner: Owner{Kind: OwnerAgent, Inherited: inherit},
				Queued: time.Now().UTC(), Started: time.Now().UTC()}
		}
		s.endLocked(*t, h, s.guardedLocked())
		s.agent = nil
	}
	if ours {
		hh := h
		s.curResult, s.curGuarded = &hh, s.guardedLocked()
		if !s.lifecycle {
			s.finishCurrentLocked()
		}
	}
	if s.woken != nil && s.turnSeq >= s.wokenSeq {
		s.woken = nil
	}
}

// finishCurrentLocked ends the outstanding prompt with the result that answered it.
func (s *Session) finishCurrentLocked() {
	if s.current == nil {
		return
	}
	h := header{Subtype: "success"}
	guarded := s.guardedLocked()
	if s.curResult != nil {
		h, guarded = *s.curResult, guarded || s.curGuarded
	}
	s.endLocked(*s.current, h, guarded)
	s.current, s.curResult = nil, nil
	s.curStarted, s.curInit = false, false
}

func (s *Session) endLocked(t Turn, h header, guarded bool) {
	t.Finished = time.Now().UTC()
	s.results.push(Result{Turn: t, Subtype: h.Subtype, IsError: h.IsError, Text: h.Result, SessionID: s.sessionID,
		Interrupted: s.interrupted == t.ID, Guarded: guarded || t.Owner.Guarded()})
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

// resultQueue hands results to OnResult in order, on its own goroutine, so a callback
// that calls back into the session cannot stall the output reader.
type resultQueue struct {
	mu     sync.Mutex
	items  []Result
	closed bool
	wake   chan struct{}
}

func newResultQueue(fn func(Result)) *resultQueue {
	q := &resultQueue{wake: make(chan struct{}, 1)}
	go func() {
		for range q.wake {
			for {
				q.mu.Lock()
				if len(q.items) == 0 {
					closed := q.closed
					q.mu.Unlock()
					if closed {
						return
					}
					break
				}
				r := q.items[0]
				q.items = q.items[1:]
				q.mu.Unlock()
				if fn != nil {
					fn(r)
				}
			}
		}
	}()
	return q
}

func (q *resultQueue) push(r Result) {
	q.mu.Lock()
	q.items = append(q.items, r)
	q.mu.Unlock()
	q.signal()
}

func (q *resultQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

func (q *resultQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
