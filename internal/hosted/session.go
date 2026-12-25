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
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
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
	// Ref is the caller's own reference for the turn (OnStart sees it); the session does not use it.
	Ref string `json:"-"`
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

// Result subtypes the session itself produces.
const (
	// Exited: the agent process ended before the turn finished (a queued turn included).
	Exited = "exited"
	// NotStarted: OnStart refused the turn; it was never written to the agent.
	NotStarted = "not_started"
)

// Result is how a turn ended.
type Result struct {
	Turn      Turn
	Subtype   string // success, error_during_execution, error_max_turns, ..., Exited or NotStarted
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
	// OnStart is called for each prompt right before it is written to the agent, with
	// the session's lock held: it must be quick and must not call the session's methods.
	// A caller records there that the turn has started (it may run from now on). Returning
	// false refuses the turn: it is not written, and ends at once with a NotStarted result.
	OnStart func(Turn) bool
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
	out     *writer
	done    chan struct{}
	ctx     context.Context
	stop    context.CancelFunc
	results *resultQueue
	closing bool // Close ran: nothing more is written (under mu)

	mu        sync.Mutex
	sessionID string
	queue     []Turn
	// current is the prompt written to the agent and not yet ended. At most one is
	// outstanding, and it is written only while the agent is idle.
	current    *Turn
	curStarted bool    // its lifecycle "started" (or, without lifecycle events, its init) was seen
	curInit    bool    // its own init was seen
	curResult  *header // the result that answered it, waiting for its lifecycle end
	curGuarded bool    // whether the guard applied when that result came
	curEnded   string  // its lifecycle end state, when it came before the result
	curQueued  bool    // a lifecycle event for it was seen
	curFolded  *header // the result of the agent's turn it started in, if any
	// agent is a turn the agent started by itself and is running.
	agent *Turn
	// busy is true between one of the agent's inits and its result.
	busy bool
	// lastStarted is the owner of the last turn that started (a prompt only sent has
	// not), whose guard a turn the agent starts by itself inherits.
	lastStarted *Owner
	// interrupted is the id of the turn Interrupt was last called for, and interruptCtl
	// the id of that control request: a refusal clears the mark.
	interrupted  string
	interruptCtl string
	// pendingInterrupt is the id of a sent prompt to interrupt as soon as it starts.
	pendingInterrupt string
	// tasks are the agent's open tasks (Bash, subagents) with the owner whose guard they
	// carry. One still open when its turn ends runs in the background and wakes the agent
	// when it ends.
	tasks map[string]task
	// pending are the guarded background tasks that have ended and whose end Claude
	// has not yet reported in a turn of its own, oldest first. The guard is sticky
	// (owner, 2026-12-24): while any is pending every turn is guarded. One is cleared by
	// the result of Claude's turn for it (origin task-notification with its run id), or
	// all by the owner (ForgetBackground). Nothing tries to work out which other turn
	// may have taken a notification in.
	pending []task
	taskSeq uint64
	// ended are background tasks that ended, guarded or not, by run id: a wake-up turn
	// is credited to the task it reports. Bounded; an entry goes when credited.
	endedTasks map[string]Owner
	endedOrder []string // endedTasks' run ids, oldest first, for eviction
	// dropped are guarded foreground tasks dropped when their turn ended with no end
	// event; if Claude later lists one as background it gets its own guard back.
	dropped  map[string]task
	exitErr  error
	failure  error // why the session stopped the agent itself
	seq      uint64
	nextTurn uint64
	nextCtl  uint64
	history  []Event
	subs     map[*Subscription]struct{}
	controls map[string]chan controlReply
	// asks are the agent's control requests being answered, by request id.
	asks map[string]context.CancelFunc
}

type task struct {
	owner      Owner // the guard in force when it started: guards while open or pending
	credit     Owner // the turn that started it: its wake-up turn is credited to this
	background bool
	runID      string // Claude's run id, which its wake-up result names in origin.runId
	order      uint64 // when it was first seen, for a stable choice among tasks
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
	// The agent and every command it starts form one group, ended together.
	group := prepareGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stop()
		return nil, err
	}
	// Our own pipe, not StdoutPipe: a child of the agent (a background command) may hold
	// its write end after the agent exits, so the read end is closed by the waiter below
	// rather than at EOF, which may never come.
	stdout, outW, err := os.Pipe()
	if err != nil {
		stop()
		return nil, err
	}
	cmd.Stdout = outW
	if err := cmd.Start(); err != nil {
		stop()
		stdout.Close()
		outW.Close()
		return nil, fmt.Errorf("start %s: %w", cfg.Command, err)
	}
	outW.Close()
	group.attach(cmd)
	s := newSession(cfg, runCtx, stop)
	s.cmd = cmd
	s.out = newWriter(stdin, stop)
	exited := make(chan error, 1)
	readDone := make(chan struct{})
	go func() {
		err := cmd.Wait()
		// At once, while the group's number cannot yet be another program's: the session
		// is over, and so is any background command the agent left running.
		group.kill()
		exited <- err
		// Let the reader drain what the agent wrote, then unblock it.
		select {
		case <-readDone:
			return
		case <-time.After(outputDrain):
			closeOutput(stdout)
		}
		// A blocked read may not return when the pipe is closed (Windows): end the
		// session without it.
		select {
		case <-readDone:
		case <-time.After(outputDrain):
			s.ended(err)
		}
	}()
	go s.read(stdout, exited, readDone)
	return s, nil
}

func newSession(cfg Config, ctx context.Context, stop context.CancelFunc) *Session {
	return &Session{
		cfg: cfg, done: make(chan struct{}), ctx: ctx, stop: stop,
		results:    newResultQueue(cfg.OnResult),
		sessionID:  cfg.SessionID,
		subs:       map[*Subscription]struct{}{},
		controls:   map[string]chan controlReply{},
		asks:       map[string]context.CancelFunc{},
		tasks:      map[string]task{},
		endedTasks: map[string]Owner{},
		dropped:    map[string]task{},
	}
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

// ErrNoLifecycle ends a session whose Claude does not report prompt lifecycle events
// (Claude Code 2.1.357 does): results could not be matched to prompts.
var ErrNoLifecycle = errors.New("this Claude Code does not report prompt lifecycle events (update Claude Code)")

// failLocked ends the session for reason: the process is stopped, and every turn ends
// with reason as the error.
func (s *Session) failLocked(reason error) {
	if s.failure == nil {
		s.failure = reason
	}
	s.stop()
}

// ErrEmptyPrompt is returned for a prompt with nothing in it.
var ErrEmptyPrompt = errors.New("the prompt is empty")

// Enqueue adds a turn at the end of the queue and returns it with its id. It is sent
// to the agent as soon as the agent is idle and the turns before it have ended.
func (s *Session) Enqueue(owner Owner, prompt string) (Turn, error) {
	if strings.TrimSpace(prompt) == "" {
		return Turn{}, ErrEmptyPrompt
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closedLocked() {
		return Turn{}, ErrClosed
	}
	s.nextTurn++
	t := Turn{ID: "t" + strconv.FormatUint(s.nextTurn, 10), UUID: newUUID(), Owner: owner, Prompt: prompt,
		Queued: time.Now().UTC()}
	s.queue = append(s.queue, t)
	s.dispatchLocked()
	return t, nil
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
// the prompt sent to it once the agent has started on it.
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
//
// Once the prompt has started it is the running turn, also inside a turn that began as
// the agent's own (the prompt was taken into it): that turn's result is the prompt's.
func (s *Session) runningLocked() *Turn {
	if s.current != nil && s.curResult == nil && s.curFolded == nil && (s.curStarted || (s.busy && s.agent == nil)) {
		return s.current
	}
	return s.agent
}

// Guard is the running turn and whether the read-only guard applies to it. It fails
// closed: a turn is guarded when its owner is, when the prompt sent is a guarded one,
// when a guarded turn's background task is still open (its notification could be taken
// into this turn), or when such a task has just finished. With no turn running it
// reports the guard the next agent-started turn would get.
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
	if len(s.pending) > 0 {
		return s.pending[0].owner, true
	}
	var oldest *task
	for _, tk := range s.tasks {
		if tk.owner.Guarded() && (oldest == nil || tk.order < oldest.order) {
			tk := tk
			oldest = &tk
		}
	}
	if oldest != nil {
		return oldest.owner, true // an open guarded task, foreground or background
	}
	if r := s.runningLocked(); r != nil {
		return r.Owner, false
	}
	return Owner{Kind: OwnerLocal}, false
}

// ForgetBackground drops what the session knows of the agent's open background tasks
// and finished ones not yet taken in, which ends the guard they hold. It is for the
// owner's explicit action when the agent never reported a task's end.
// Active reports whether a turn is running, written or queued. Background work left running is not counted: it may
// run for as long as the owner likes (a dev server), and a restart only resumes the session without it.
func (s *Session) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current != nil || s.agent != nil || s.busy || len(s.queue) > 0
}

func (s *Session) ForgetBackground() {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Tasks still open keep their guard; only the ended, unreported ones go.
	s.pending = nil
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
// The request is queued for writing under the same lock that chooses the turn and
// sends prompts, so a turn that ends meanwhile cannot be followed by the next prompt
// ahead of the interrupt, which then finds Claude idle and does nothing.
func (s *Session) Interrupt(ctx context.Context) (bool, error) {
	return s.interrupt(ctx, "")
}

// Cancel stops one turn: a queued turn is withdrawn, a turn written but not started yet is interrupted as it
// starts, and a running one is interrupted. Any other turn is left alone, so a turn that has just ended never
// turns into an interrupt of the next one. It reports whether it acted on the turn. A turn folded into another
// prompt's answer is not interrupted (that would stop the other turn).
func (s *Session) Cancel(ctx context.Context, turnID string) (bool, error) {
	if turnID == "" {
		return false, nil
	}
	return s.interrupt(ctx, turnID)
}

func (s *Session) interrupt(ctx context.Context, only string) (bool, error) {
	s.mu.Lock()
	if only != "" {
		for i, t := range s.queue {
			if t.ID == only {
				s.queue = append(s.queue[:i], s.queue[i+1:]...)
				s.mu.Unlock()
				return true, nil
			}
		}
	}
	if s.closedLocked() {
		s.mu.Unlock()
		return false, nil
	}
	t := s.runningLocked()
	if t != nil && only != "" && t.ID != only {
		t = nil
	}
	if t == nil {
		if s.current != nil && (only == "" || s.current.ID == only) && s.curResult == nil && s.curFolded == nil && !s.curStarted {
			// Sent but not started yet: an interrupt now could reach an idle Claude and do
			// nothing, so it is held and sent when the prompt starts.
			s.interrupted, s.pendingInterrupt = s.current.ID, s.current.ID
			s.mu.Unlock()
			return true, nil
		}
		s.mu.Unlock()
		return false, nil
	}
	id := s.sendInterruptLocked(t.ID)
	ch := make(chan controlReply, 1)
	s.controls[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.controls, id)
		s.mu.Unlock()
	}()
	select {
	case r := <-ch:
		if r.Subtype == "error" {
			if r.Error == "" {
				r.Error = "refused"
			}
			return true, fmt.Errorf("the agent refused to interrupt: %s", r.Error)
		}
		return true, nil
	case <-s.done:
		return true, ErrClosed
	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// sendInterruptLocked queues an interrupt for the running turn and returns its request id.
func (s *Session) sendInterruptLocked(turnID string) string {
	s.nextCtl++
	id := "s2u-" + strconv.FormatUint(s.nextCtl, 10)
	s.interrupted, s.interruptCtl = turnID, id
	s.out.send(map[string]any{"type": "control_request", "request_id": id,
		"request": map[string]any{"subtype": "interrupt"}})
	return id
}

// startedLocked records that the outstanding prompt has started, and sends an
// interrupt held for it.
func (s *Session) startedLocked() {
	s.curStarted = true
	owner := s.current.Owner
	s.lastStarted = &owner
	if s.pendingInterrupt == s.current.ID {
		s.pendingInterrupt = ""
		s.sendInterruptLocked(s.current.ID)
	}
}

// answerControl replies to a control request the agent sent, unless the agent has
// withdrawn it meanwhile.
func (s *Session) answerControl(ctx context.Context, id, subtype string, request json.RawMessage) {
	var resp map[string]any
	if s.cfg.OnControl == nil {
		resp = map[string]any{"subtype": "error", "request_id": id,
			"error": "this Share2Us host does not answer " + subtype + " requests"}
	} else if v, err := s.cfg.OnControl(ctx, subtype, request); err != nil {
		resp = map[string]any{"subtype": "error", "request_id": id, "error": err.Error()}
	} else {
		resp = map[string]any{"subtype": "success", "request_id": id, "response": v}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cancel, open := s.asks[id]
	if !open {
		return // withdrawn (control_cancel_request) or the session ended
	}
	delete(s.asks, id)
	cancel()
	s.out.send(map[string]any{"type": "control_response", "response": resp})
}

// Close ends the session: stdin is closed once queued lines are written, and the
// process is killed if it has not exited after grace. It takes no lock, so it works
// even when the agent has stopped reading.
func (s *Session) Close(grace time.Duration) error {
	s.mu.Lock()
	// From now on nothing more is written: no queued turn starts (OnStart is not called for it), and it ends Exited
	// with the process.
	s.closing = true
	s.mu.Unlock()
	s.out.closeInput()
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
		return s.closing || s.exitErr != nil
	}
}

// dispatchLocked sends the next queued turn when the agent is idle and no prompt is
// outstanding. The write itself happens on the writer goroutine.
func (s *Session) dispatchLocked() {
	if s.current != nil || s.agent != nil || s.busy || len(s.queue) == 0 || s.closedLocked() {
		return
	}
	t := s.queue[0]
	s.queue = s.queue[1:]
	t.Started = time.Now().UTC()
	s.current = &t
	s.curStarted, s.curInit, s.curResult, s.curEnded = false, false, nil, ""
	s.curQueued, s.curFolded, s.curGuarded = false, nil, false
	if s.cfg.OnStart != nil && !s.cfg.OnStart(t) {
		s.current = nil
		s.endLocked(t, header{Subtype: NotStarted, IsError: true, Result: "the turn was refused before it was written"}, false)
		s.dispatchLocked()
		return
	}
	s.out.send(map[string]any{"type": "user", "uuid": t.UUID,
		"message": map[string]any{"role": "user", "content": t.Prompt}})
}

// closeOutput closes the agent's output pipe to unblock the reader (a variable for tests).
var closeOutput = func(f io.Closer) { _ = f.Close() }

func (s *Session) isDone() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// lifecycleWait is how long a sent prompt may go without any lifecycle event, counted
// from the end of a turn Claude ran after it was sent (so it has read its input),
// while Claude is idle, before the session is ended as unsupported. A slow start
// (resume, MCP servers) runs no turn and is not counted. Claude Code 2.1.357 sends
// "queued" as soon as it reads a prompt.
var lifecycleWait = 10 * time.Second

// answeredWait is how long a prompt that has its result waits for its lifecycle end
// before it is finished anyway, so a lost event cannot stall the queue.
var answeredWait = 5 * time.Second

// maxEndedTasks bounds the ended tasks remembered for crediting wake-up turns.
const maxEndedTasks = 256

// outputDrain is how long output is still read after the agent process exits.
const outputDrain = 2 * time.Second

func (s *Session) read(stdout io.ReadCloser, exited <-chan error, readDone chan<- struct{}) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), s.cfg.MaxLine)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		if h, ok := parseHeader(line); ok {
			s.handle(h, line)
		} // else not a stream-json event (a stray log line)
	}
	close(readDone)
	readErr := sc.Err()
	if readErr != nil {
		// The agent would block on a pipe nobody reads: end it.
		s.stop()
	}
	err := <-exited
	stdout.Close()
	if errors.Is(readErr, os.ErrClosed) {
		readErr = nil // closed by the waiter after the agent exited
	}
	switch {
	case readErr != nil:
		err = fmt.Errorf("reading the agent's output: %w", readErr)
	case err == nil:
		err = ErrClosed
	}
	s.ended(err)
}

// ended finishes every turn and subscription once the process has exited.
func (s *Session) ended(err error) {
	s.mu.Lock()
	if s.isDone() {
		s.mu.Unlock()
		return // the waiter already ended it
	}
	if s.failure != nil {
		err = s.failure
	}
	if err == nil {
		err = ErrClosed // a clean exit, ended by the waiter
	}
	s.exitErr = err
	if s.current != nil && (s.curResult != nil || s.curFolded != nil) {
		s.finishCurrentLocked("") // answered; only its lifecycle end was still to come
	}
	now := time.Now().UTC()
	for _, t := range []*Turn{s.agent, s.current} {
		if t != nil {
			done := *t
			done.Finished = now
			s.results.push(Result{Turn: done, Subtype: Exited, IsError: true,
				Text: "the agent process exited: " + err.Error(), SessionID: s.sessionID,
				Interrupted: s.interrupted == t.ID, Guarded: s.guardedLocked()})
		}
	}
	for _, t := range s.queue {
		s.results.push(Result{Turn: t, Subtype: Exited, IsError: true,
			Text: "the agent process exited before this prompt was sent: " + err.Error(), SessionID: s.sessionID,
			Guarded: t.Owner.Guarded()})
	}
	s.agent, s.current, s.queue = nil, nil, nil
	for id, cancel := range s.asks {
		cancel()
		delete(s.asks, id)
	}
	subs := s.subs
	s.subs = map[*Subscription]struct{}{}
	close(s.done)
	s.mu.Unlock()
	s.results.close()
	s.out.closeInput()
	for sub := range subs {
		sub.close()
	}
	s.stop()
}

func (s *Session) handle(h header, line []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isDone() {
		return // ended without the reader (output read after the drain time)
	}
	if h.SessionID != "" {
		s.sessionID = h.SessionID
	}
	switch h.Type {
	case "control_response":
		if h.ReplyID == s.interruptCtl && h.Reply.Subtype == "error" {
			s.interrupted = "" // refused: the turn goes on, and is not reported as interrupted
		}
		if ch, ok := s.controls[h.ReplyID]; ok {
			delete(s.controls, h.ReplyID) // a second response for the id is ignored
			select {
			case ch <- h.Reply:
			default:
			}
		}
		return
	case "control_request":
		if h.RequestID != "" {
			if _, dup := s.asks[h.RequestID]; !dup {
				ctx, cancel := context.WithCancel(s.ctx)
				s.asks[h.RequestID] = cancel
				go s.answerControl(ctx, h.RequestID, h.ReqSubtype, json.RawMessage(line))
			}
		}
	case "control_cancel_request":
		if cancel, ok := s.asks[h.RequestID]; ok {
			delete(s.asks, h.RequestID)
			cancel()
		}
	case "command_lifecycle":
		s.lifecycleLocked(h)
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
	s.dispatchLocked()
}

func (s *Session) lifecycleLocked(h header) {
	if s.current == nil || h.CommandUUID != s.current.UUID {
		return
	}
	s.curQueued = true
	switch h.State {
	case "queued":
	case "started":
		if !s.curStarted {
			s.startedLocked()
		}
	default:
		// completed, cancelled (after an interrupt), or a state this version does not
		// know: the prompt is over. Its result comes first (Claude Code 2.1.357); if it
		// has not come and a turn is still running, wait for that turn's result.
		if s.curResult == nil && s.busy {
			s.curEnded = h.State
			return
		}
		s.finishCurrentLocked(h.State)
	}
}

func (s *Session) systemLocked(h header) {
	switch h.Subtype {
	case "init":
		s.busy = true
		// Only an init after the prompt's "started" is the prompt's: anything else is a
		// turn the agent started by itself.
		if s.current != nil && s.curResult != nil {
			// A new turn: the answered prompt's own turn is over, whether or not its
			// lifecycle end came.
			s.finishCurrentLocked("")
		}
		ours := s.current != nil && !s.curInit && s.curStarted && s.curResult == nil && s.curFolded == nil
		if ours {
			s.curInit = true
			return
		}
		if s.agent == nil {
			// A turn the agent started by itself. It runs under the guard of the task
			// whose end woke it, else of the last prompt sent.
			s.agent = s.agentTurnLocked()
			owner := s.agent.Owner
			s.lastStarted = &owner
		}
	case "task_started":
		id := h.TaskID
		if id == "" {
			// Unknown shape: keep its guard until a background_tasks_changed that
			// lists no such task.
			id = "unknown-" + strconv.FormatUint(s.seq+1, 10)
		}
		s.taskSeenLocked(id, h.RunID, h.IsBackgrounded)
	case "task_notification":
		s.taskEndedLocked(h.TaskID)
	case "task_updated":
		switch h.PatchStatus {
		case "completed", "failed", "stopped", "killed", "cancelled":
			s.taskEndedLocked(h.TaskID)
		}
	case "background_tasks_changed":
		if !h.tasksSet {
			return
		}
		open := map[string]bool{}
		for _, ref := range h.Tasks {
			open[ref.ID] = true
			s.taskSeenLocked(ref.ID, ref.RunID, true)
		}
		for id, tk := range s.tasks {
			if !open[id] && tk.background {
				s.taskEndedLocked(id)
			}
		}
	}
}

func (s *Session) agentTurnLocked() *Turn {
	inherit := s.lastStarted // nil, guarded, when no turn has started
	if o, guarded := s.guardOwnerLocked(); guarded {
		inherit = &o // the guard in force, which caused it or may have
	}
	s.nextTurn++
	now := time.Now().UTC()
	return &Turn{ID: "t" + strconv.FormatUint(s.nextTurn, 10), Owner: Owner{Kind: OwnerAgent, Inherited: inherit},
		Queued: now, Started: now}
}

// taskSeenLocked records a task, first seen with the guard in force; background is set
// once Claude says so (is_backgrounded, or listed in background_tasks_changed).
func (s *Session) taskSeenLocked(id, runID string, background bool) {
	tk, ok := s.tasks[id]
	if !ok {
		if old, was := s.dropped[id]; was && background {
			tk, ok = old, true // a dropped foreground task that went on in the background
			delete(s.dropped, id)
		}
	}
	if !ok {
		s.taskSeq++
		o, _ := s.guardOwnerLocked()
		credit := Owner{Kind: OwnerLocal}
		if r := s.runningLocked(); r != nil {
			credit = r.Owner
		} else if s.lastStarted != nil {
			credit = *s.lastStarted
		}
		if credit.Kind == OwnerAgent && credit.Inherited != nil {
			credit = *credit.Inherited
		}
		tk = task{owner: o, credit: credit, order: s.taskSeq}
	}
	tk.background = tk.background || background
	if runID != "" {
		tk.runID = runID
	}
	s.tasks[id] = tk
}

// taskEndedLocked forgets an ended task. A guarded background task leaves the sticky
// guard behind until Claude reports it; a foreground tool leaves nothing (Claude does
// not wake for it).
func (s *Session) taskEndedLocked(id string) {
	tk, ok := s.tasks[id]
	if !ok {
		if tk, ok = s.dropped[id]; !ok {
			return
		}
		// A foreground task dropped at its turn's end, ending only now: it went on
		// after its turn, so Claude may wake for it. Fail closed: treat it as
		// background work.
		delete(s.dropped, id)
		tk.background = true
	}
	delete(s.tasks, id)
	if tk.background && tk.runID != "" {
		if _, dup := s.endedTasks[tk.runID]; !dup {
			if len(s.endedOrder) >= maxEndedTasks {
				delete(s.endedTasks, s.endedOrder[0])
				s.endedOrder = s.endedOrder[1:]
			}
			s.endedOrder = append(s.endedOrder, tk.runID)
		}
		s.endedTasks[tk.runID] = tk.credit
	}
	if tk.owner.Guarded() && tk.background {
		s.pending = append(s.pending, tk)
	}
}

func (s *Session) resultLocked(h header) {
	s.busy = false
	// A foreground task with no end event by the end of its turn is over: Claude does
	// not wake for it. Background ones go on.
	for id, tk := range s.tasks {
		if !tk.background && strings.HasPrefix(id, "unknown-") && tk.owner.Guarded() {
			// No later event can name it: it may go on in the background under a
			// real id, so keep its guard until the owner clears it (fail closed).
			delete(s.tasks, id)
			s.pending = append(s.pending, tk)
			continue
		}
		if !tk.background {
			delete(s.tasks, id)
			if tk.owner.Guarded() {
				if len(s.dropped) >= maxEndedTasks {
					oldest := ""
					for k, d := range s.dropped {
						if oldest == "" || d.order < s.dropped[oldest].order {
							oldest = k
						}
					}
					delete(s.dropped, oldest)
				}
				s.dropped[id] = tk
			}
		}
	}
	if s.current != nil && !s.curQueued && slices.Contains(h.UserUUIDs, s.current.UUID) {
		// The prompt was answered with no lifecycle event for it: unsupported.
		s.failLocked(ErrNoLifecycle)
		return
	}
	// A result names the prompts it answers (user_message_uuids). One that names none
	// is the agent's own turn, unless no such turn runs and the prompt has started.
	// A result after the prompt's own answer is never its answer.
	ours := s.current != nil && s.curResult == nil &&
		(slices.Contains(h.UserUUIDs, s.current.UUID) || len(h.UserUUIDs) == 0 && s.curStarted && s.agent == nil && s.curFolded == nil)
	if !ours {
		// The agent's own turn ended (or a result no prompt explains: treated the same).
		if s.current != nil && s.curFolded != nil {
			// Another turn ended after the one the prompt was taken into: that one
			// was its answer.
			s.finishCurrentLocked("")
		}
		if s.current != nil && s.curStarted && s.curResult == nil && !s.curInit {
			// The prompt started inside this turn. If no answer of its own comes,
			// this is the turn that answered it, under the guard it ran with.
			hh := h
			s.curFolded, s.curGuarded = &hh, s.guardedLocked()
			s.finishAnsweredLaterLocked()
		}
		if s.current != nil && !s.curQueued {
			// Claude ran a turn after the prompt was sent and has said nothing about it.
			id := s.current.ID
			time.AfterFunc(lifecycleWait, func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.current != nil && s.current.ID == id && !s.curQueued && !s.busy && s.agent == nil {
					s.failLocked(ErrNoLifecycle)
				}
			})
		}
		t := s.agent
		if t == nil {
			t = s.agentTurnLocked()
		}
		if o, ok := s.endedTasks[h.OriginRunID]; ok && h.Origin == "task-notification" {
			// Credited to the turn that started the task it reports, not to whichever
			// guard was in force. Its Guarded flag still reflects every guard in force.
			t.Owner.Inherited = &o
		}
		s.endLocked(*t, h, s.guardedLocked())
		s.agent = nil
		if s.current != nil && s.curEnded != "" {
			// The prompt ended (cancelled while queued) during the agent's own turn.
			s.finishCurrentLocked(s.curEnded)
		}
	} else {
		// The prompt started in this turn, so the result is its answer, also when the
		// turn began as the agent's own (an init before "started", or the prompt taken
		// into a wake-up turn). One result, one turn: the prompt's, with the agent turn's
		// guard counted in.
		hh := h
		s.curResult, s.curGuarded = &hh, s.guardedLocked()
		s.agent = nil
		if s.curEnded != "" {
			s.finishCurrentLocked(s.curEnded)
		} else {
			s.finishAnsweredLaterLocked()
		}
	}
	// Claude's turn for a task's notification names the task's run: that pending task
	// is reported. A result naming no run clears nothing.
	if h.Origin == "task-notification" && h.OriginRunID != "" {
		s.pending = slices.DeleteFunc(s.pending, func(tk task) bool { return tk.runID == h.OriginRunID })
		if _, ok := s.endedTasks[h.OriginRunID]; ok {
			delete(s.endedTasks, h.OriginRunID)
			s.endedOrder = slices.DeleteFunc(s.endedOrder, func(id string) bool { return id == h.OriginRunID })
		}
	}
}

// finishAnsweredLaterLocked finishes the answered prompt after answeredWait if its
// lifecycle end has not come by then.
func (s *Session) finishAnsweredLaterLocked() {
	id := s.current.ID
	time.AfterFunc(answeredWait, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.current != nil && s.current.ID == id && (s.curResult != nil || s.curFolded != nil) {
			s.finishCurrentLocked("") // its lifecycle end never came
			s.dispatchLocked()
		}
	})
}

// finishCurrentLocked ends the outstanding prompt with the result that answered it, or,
// when none did, with its lifecycle end state.
func (s *Session) finishCurrentLocked(state string) {
	if s.current == nil {
		return
	}
	guarded := s.guardedLocked()
	var h header
	if s.curResult != nil {
		h, guarded = *s.curResult, guarded || s.curGuarded
	} else if s.curFolded != nil && (state == "" || state == "completed") {
		h, guarded = *s.curFolded, guarded || s.curGuarded // the agent's turn it was taken into
	} else {
		if state == "" {
			state = "completed"
		}
		h = header{Subtype: state, IsError: state != "completed"}
	}
	s.endLocked(*s.current, h, guarded)
	if s.pendingInterrupt == s.current.ID {
		s.pendingInterrupt = ""
	}
	s.current, s.curResult, s.curEnded, s.curFolded = nil, nil, "", nil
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

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
