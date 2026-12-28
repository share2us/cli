// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/hosted"
)

// Hosted agent sessions (ADR-062): the daemon runs Claude itself, in stream-json mode, and owns its turn queue.
// Nothing is typed into a terminal for a hosted session. A delivered task is a queued turn under the read-only guard;
// the owner's own prompts are unguarded turns. Hosted sessions are kept in hosted.json and resumed after a daemon
// restart, and one whose Claude exits unexpectedly is started again (owner, 2026-12-18: keep it automatic).

// HostedSessionEnv names the hosted session in the environment of its Claude process (and so of its hooks).
const HostedSessionEnv = "S2U_HOSTED_SESSION"

// HostedPreToolUseHook is the hook a hosted session's Claude runs before each tool use.
const HostedPreToolUseHook = "hosted-pre-tool-use"

// HostedSessionStartHook checks a hosted Claude in with the service: its hooks are loaded.
const HostedSessionStartHook = "hosted-session-start"

// hostedRecord is a hosted session as kept on disk.
type hostedRecord struct {
	SessionID string    `json:"session_id"`
	Project   string    `json:"project"`
	Name      string    `json:"name,omitempty"`
	Created   time.Time `json:"created"`
	// Used: a turn has run, so Claude has the session on disk and a restart resumes it (--resume). Before that it is
	// started fresh under the same id (--session-id).
	Used bool `json:"used,omitempty"`
	// Stopped: its owner stopped it. It is kept so a request still addressed to it is refused, not run some other way.
	Stopped bool `json:"stopped,omitempty"`
}

// HostedInfo describes a hosted session for `s2u agent hosted`.
type HostedInfo struct {
	SessionID string    `json:"session_id"`
	Project   string    `json:"project"`
	Name      string    `json:"name,omitempty"`
	Running   bool      `json:"running"`
	Busy      bool      `json:"busy"`
	Queued    int       `json:"queued"`
	Guarded   bool      `json:"guarded"`
	Request   string    `json:"request,omitempty"` // the delivered request the guard is for
	Created   time.Time `json:"created"`
}

// hostedStart starts a hosted agent process. A variable so tests can run a fake agent.
var hostedStart = hosted.Start

// hostedHookExe is the s2u binary the guard hook runs, and hostedExtraArgs are added to every hosted Claude's flags
// (variables for the live test, which builds s2u and picks a model).
var (
	hostedHookExe   = os.Executable
	hostedExtraArgs []string
)

// hostedRestartWindow and hostedMaxRestarts bound automatic restarts: a Claude that keeps exiting is left stopped.
var (
	hostedRestartWindow = 10 * time.Minute
	hostedMaxRestarts   = 5
	hostedRestartDelay  = 2 * time.Second
)

type hostedHost struct {
	mu sync.Mutex
	// life ends when the service stops; ctx runs the Claude processes and ends only after closeAll, so a stop
	// closes them gracefully instead of killing them mid-turn.
	life     context.Context
	ctx      context.Context
	cancel   context.CancelFunc
	logf     func(string, ...any)
	strict   bool
	sessions map[string]*hostedEntry
	persist  bool
	closing  bool // closeAll ran: nothing is restarted
	// ready is closed once the saved sessions are restored; the owner's hosted ops wait for it.
	ready     chan struct{}
	readyOnce sync.Once
	// permit answers a hosted Claude's control requests (permission prompts); set once, before any launch.
	permit func(ctx context.Context, h *hostedHost, e *hostedEntry, self *hostedSelf, subtype string, raw json.RawMessage) (any, error)
	// viewed is when a screen last polled each session; asks are the questions waiting on screens (hosted_screen.go).
	viewed map[string]time.Time
	asks   map[string]*localAsk
}

// hostedTurn names one turn of one Claude process. Turn ids restart at t1 in every process, so after a restart
// "t3" alone could name another turn.
type hostedTurn struct {
	sess *hosted.Session
	id   string
	ref  string // its start hook's key, if it has one
}

// startHook is one delivery's start callback: run as its turn is about to be written; false refuses the turn.
type startHook struct{ f func() bool }

type hostedEntry struct {
	rec  hostedRecord
	sess *hosted.Session
	// waiters get the result of a turn.
	waiters map[hostedTurn]chan hosted.Result
	// starting holds the start hooks of delivered requests' turns not yet written to Claude, by the turn's
	// Owner.Ref (one per enqueue, so deliveries sharing a request id never take each other's). A hook returning
	// false refuses the turn.
	starting map[string]*startHook
	// answered: the current process finished a turn (so its session is on disk); launched is when it started.
	answered bool
	launched time.Time
	resumed  bool // the current process was started with --resume
	// early keeps a result that came before its waiter was registered (the turn ran at once).
	early map[hostedTurn]hosted.Result
	// gone are turns whose request no longer waits (cancelled, overdue): their results are dropped.
	gone map[hostedTurn]bool
	// proven is the Claude process whose SessionStart hook checked in (so its guard hook is loaded too): delivered
	// requests go only to that process.
	proven   *hosted.Session
	stopped  bool // the owner stopped it: not restarted
	gaveUp   bool // it kept exiting and is left stopped until the next daemon start
	restarts []time.Time
}

func (rt *Runtime) hostedSessions() *hostedHost {
	rt.hostedOnce.Do(func() {
		life := rt.life
		if life == nil {
			life = context.Background()
		}
		ctx, cancel := context.WithCancel(context.WithoutCancel(life))
		rt.hosted = &hostedHost{life: life, ctx: ctx, cancel: cancel, logf: func(string, ...any) {}, sessions: map[string]*hostedEntry{},
			ready: make(chan struct{}), permit: rt.hostedControlRequest}
		if rt.life == nil {
			rt.hosted.opsReady() // not run by Run (tests, tools): nothing to restore first
		}
	})
	return rt.hosted
}

func hostedPath() (string, error) {
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "share2us", "agents", "hosted.json"), nil
}

// IsHostedSession reports whether the service hosts sessionID (it is saved as a hosted session). It reads the saved
// list, so it answers while the service is down too: a hosted session's binding must not move to a terminal window.
func IsHostedSession(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	list, _ := loadHostedRecords()
	for _, r := range list {
		if r.SessionID == sessionID {
			return !r.Stopped
		}
	}
	return false
}

func loadHostedRecords() ([]hostedRecord, error) {
	p, err := hostedPath()
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []hostedRecord
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list, nil
}

// saveLocked writes the hosted sessions the owner has not stopped.
func (h *hostedHost) saveLocked() {
	if !h.persist {
		return
	}
	list := []hostedRecord{}
	for _, e := range h.sessions {
		list = append(list, e.rec) // a stopped one too, marked Stopped
	}
	p, err := hostedPath()
	if err == nil {
		err = os.MkdirAll(filepath.Dir(p), 0o700)
	}
	if err == nil {
		var raw []byte
		raw, _ = json.MarshalIndent(list, "", "  ")
		tmp := p + ".tmp"
		if err = os.WriteFile(tmp, raw, 0o600); err == nil {
			err = renameReplace(tmp, p)
		}
	}
	if err != nil {
		h.logf("hosted: could not save the hosted sessions (a restart would not resume them): %v", err)
	}
}

// restore starts the hosted sessions saved by an earlier daemon, resuming each.
// configure sets what Run knows, before the control endpoint answers.
func (h *hostedHost) configure(logf func(string, ...any), persist, strict bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logf, h.persist, h.strict = logf, persist, strict
}

// opsReady lets the owner's hosted ops run (after restore).
func (h *hostedHost) opsReady() { h.readyOnce.Do(func() { close(h.ready) }) }

func (h *hostedHost) restore() int {
	list, err := loadHostedRecords()
	if err != nil {
		// Set it aside rather than overwrite it with the next save: the sessions it named are not lost for good.
		if p, perr := hostedPath(); perr == nil {
			bad := fmt.Sprintf("%s.unreadable-%d", p, time.Now().Unix())
			if os.Rename(p, bad) == nil {
				h.logf("hosted: the saved hosted sessions could not be read (%v); kept as %s, none resumed", err, bad)
				return 0
			}
		}
		h.logf("hosted: the saved hosted sessions could not be read (%v); none resumed, and they are not saved over", err)
		h.mu.Lock()
		h.persist = false
		h.mu.Unlock()
		return 0
	}
	n := 0
	for _, rec := range list {
		h.mu.Lock()
		e := newHostedEntry(rec)
		h.sessions[rec.SessionID] = e
		if rec.Stopped {
			e.stopped = true
			h.mu.Unlock()
			continue
		}
		err := h.launchLocked(e)
		if err != nil {
			h.logf("hosted: could not resume session %s in %s: %v", rec.SessionID, rec.Project, err)
			h.retryLocked(e, nil)
		}
		h.mu.Unlock()
		if err != nil {
			continue
		}
		n++
	}
	return n
}

// start hosts a new Claude session in project and returns its session id.
func (h *hostedHost) start(project, name string) (string, error) {
	return h.startBound(project, name, nil)
}

// startBound hosts a new Claude session in project. bind, when given, makes it the folder's agent before Claude is
// launched (so it starts with the folder's agent id) and returns how to undo that if the launch fails.
func (h *hostedHost) startBound(project, name string, bind func(project, sessionID string) (undo func(), err error)) (string, error) {
	if !filepath.IsAbs(project) {
		// The daemon's working directory is not the caller's: a relative path would name the wrong folder.
		return "", fmt.Errorf("%s is not an absolute path", project)
	}
	abs := filepath.Clean(project)
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", abs)
	}
	id, err := newSessionUUID()
	if err != nil {
		return "", err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range h.sessions {
		if !e.stopped && normalizeProject(e.rec.Project) == normalizeProject(abs) {
			// A second one would take the folder's binding and leave the first running where nothing reaches it.
			return "", fmt.Errorf("%s already has hosted session %s; stop it first (s2u agent hosted stop %s)", abs, e.rec.SessionID, e.rec.SessionID)
		}
	}
	undo := func() {}
	if bind != nil {
		if undo, err = bind(abs, id); err != nil {
			return "", err
		}
	}
	e := newHostedEntry(hostedRecord{SessionID: id, Project: abs, Name: name, Created: time.Now().UTC()})
	if err := h.launchLocked(e); err != nil {
		undo()
		return "", err
	}
	h.sessions[id] = e
	h.saveLocked()
	return id, nil
}

func newHostedEntry(rec hostedRecord) *hostedEntry {
	return &hostedEntry{rec: rec, waiters: map[hostedTurn]chan hosted.Result{}, starting: map[string]*startHook{},
		early: map[hostedTurn]hosted.Result{}, gone: map[hostedTurn]bool{}}
}

// launchLocked starts e's Claude process and watches it.
func (h *hostedHost) launchLocked(e *hostedEntry) error {
	exe, err := hostedHookExe()
	if err != nil {
		return err
	}
	settings, err := hostedSettings(exe)
	if err != nil {
		return err
	}
	self := &hostedSelf{} // which process a result comes from; set below, read under h.mu
	cfg := hosted.Config{
		Dir: e.rec.Project,
		// Claude's permission prompts come to the service on its stream (can_use_tool), not to a terminal. The mode is
		// always default: the owner's own default (auto, acceptEdits, bypassPermissions) would let a hosted Claude
		// use tools nobody was asked about. The flag wins over any defaultMode in the user's or the project's settings,
		// and it comes last so no extra flag can override it (Claude takes the last one).
		Args: append(append([]string{"--settings", settings, "--permission-prompt-tool", "stdio"}, hostedExtraArgs...),
			"--permission-mode", "default"),
		// The folder's agent id (ADR-050), so what it posts to a sharenet is the agent's, under its own grants.
		Env: append(AgentEnv(os.Environ(), e.rec.Project), HostedSessionEnv+"="+e.rec.SessionID),
		OnStart: func(t hosted.Turn) bool {
			// Called with the session's lock held: only look the callback up and run it.
			h.mu.Lock()
			if h.closing || h.life.Err() != nil {
				// The service is stopping: nothing more starts. A delivered request stays parked, so the next service
				// takes its hand-back and runs it then.
				h.mu.Unlock()
				return false
			}
			var f func() bool
			if hook := e.starting[t.Owner.Ref]; t.Owner.Ref != "" && hook != nil {
				f = hook.f
				delete(e.starting, t.Owner.Ref)
			}
			h.mu.Unlock()
			if f != nil && !f() {
				return false // refused: nothing reaches Claude
			}
			h.mu.Lock()
			if !e.rec.Used {
				// From now on Claude may have saved the session under this id: a restart resumes it (a second
				// --session-id for it would be refused).
				e.rec.Used = true
				h.saveLocked()
			}
			h.mu.Unlock()
			return true
		},
		OnResult: func(r hosted.Result) { h.finished(e, self, r) },
	}
	if h.permit != nil {
		permit := h.permit
		cfg.OnControl = func(ctx context.Context, subtype string, raw json.RawMessage) (any, error) {
			return permit(ctx, h, e, self, subtype, raw)
		}
	}
	if e.rec.Used {
		cfg.SessionID = e.rec.SessionID
	} else {
		cfg.Args = append(cfg.Args, "--session-id", e.rec.SessionID)
	}
	sess, err := hostedStart(h.ctx, cfg)
	if err != nil {
		return err
	}
	e.sess, self.sess = sess, sess
	e.answered, e.launched, e.resumed = false, time.Now(), e.rec.Used
	if hostedProofRequired {
		time.AfterFunc(hostedProofWait, func() {
			h.mu.Lock()
			missing := e.sess == sess && e.proven != sess && !e.stopped
			h.mu.Unlock()
			select {
			case <-sess.Done():
				return
			default:
			}
			if missing {
				h.logf("hosted: session %s: its Share2Us hooks did not check in (managed Claude settings may block them); delivered requests are held, not given to it", e.rec.SessionID)
			}
		})
	}
	// Results still kept for an earlier process can never be claimed now.
	for k := range e.early {
		if k.sess != sess {
			delete(e.early, k)
		}
	}
	for k := range e.gone {
		if k.sess != sess {
			delete(e.gone, k)
		}
	}
	go h.watch(e, sess)
	return nil
}

// hostedSettings is the inline settings document a hosted Claude gets: its own guard hook, which a delivered prompt
// cannot change (unlike a project settings file), and which does not depend on the user's hook install.
func hostedSettings(exe string) (string, error) {
	raw, err := json.Marshal(map[string]any{
		// Settings given on the command line outrank the project's and the user's: a project cannot switch the guard
		// off with disableAllHooks.
		"disableAllHooks": false,
		"hooks": map[string]any{
			// Checks in with the service at start: proof the hooks given here are loaded (deliveries wait for it).
			"SessionStart": []any{map[string]any{"hooks": []any{
				map[string]any{"type": "command", "command": claudeHookCommand(exe, HostedSessionStartHook), "timeout": 30}}}},
			// The hook may hold a blocked command while its owner is asked (ADR-052).
			"PreToolUse": []any{map[string]any{"matcher": "*", "hooks": []any{
				map[string]any{"type": "command", "command": claudeHookCommand(exe, HostedPreToolUseHook), "timeout": 240,
					"statusMessage": "Share2Us guard: if this needs approval, waiting for the owner (asked by email + portal)"}}}},
		}})
	return string(raw), err
}

// watch restarts a hosted session whose Claude exited, unless the owner stopped it or the daemon is stopping.
func (h *hostedHost) watch(e *hostedEntry, sess *hosted.Session) {
	<-sess.Done()
	exitErr := sess.Err() // before h.mu: the session's lock is never taken under h.mu
	h.mu.Lock()
	defer h.mu.Unlock()
	if e.sess != sess || h.stoppingLocked(e) {
		return
	}
	h.logf("hosted: session %s exited (%v)", e.rec.SessionID, exitErr)
	if !e.answered && time.Since(e.launched) < hostedQuickExit {
		// It ended at once without finishing a turn: maybe it was started the wrong way for what Claude has on disk
		// (--resume of a session Claude never saved, or --session-id of one it did). The next try uses the other way.
		e.rec.Used = !e.resumed
		h.saveLocked()
	}
	h.retryLocked(e, sess)
}

// shuttingDown reports whether the service is stopping: nothing more starts in any hosted session.
func (h *hostedHost) shuttingDown() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closing || (h.life != nil && h.life.Err() != nil)
}

// stoppingLocked: nothing is restarted for e any more.
func (h *hostedHost) stoppingLocked(e *hostedEntry) bool {
	return e.stopped || h.closing || h.life.Err() != nil
}

// retryLocked starts e's Claude again after a short delay, unless it has needed that hostedMaxRestarts times
// within hostedRestartWindow: then it is left stopped until the service restarts, and requests stop waiting for
// it. prev is the session that ended (nil when none ever started); a launch that fails counts as an exit.
func (h *hostedHost) retryLocked(e *hostedEntry, prev *hosted.Session) {
	now := time.Now()
	recent := e.restarts[:0]
	for _, t := range e.restarts {
		if now.Sub(t) < hostedRestartWindow {
			recent = append(recent, t)
		}
	}
	e.restarts = recent
	if len(e.restarts) >= hostedMaxRestarts {
		h.logf("hosted: session %s keeps failing; left stopped until the service restarts", e.rec.SessionID)
		e.gaveUp = true
		return
	}
	e.restarts = append(e.restarts, now)
	time.AfterFunc(hostedRestartDelay, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if e.sess != prev || h.stoppingLocked(e) {
			return
		}
		if err := h.launchLocked(e); err != nil {
			h.logf("hosted: could not start session %s again: %v", e.rec.SessionID, err)
			h.retryLocked(e, prev)
		}
	})
}

// finished hands a turn's result to whoever waits for it.
// hostedSelf is the process a launch's callbacks belong to.
type hostedSelf struct{ sess *hosted.Session }

func (h *hostedHost) finished(e *hostedEntry, self *hostedSelf, r hosted.Result) {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := hostedTurn{self.sess, r.Turn.ID, r.Turn.Owner.Ref}
	if self.sess == e.sess && r.Subtype != hosted.Exited && r.Subtype != hosted.NotStarted {
		e.answered = true
	}
	switch ch, ok := e.waiters[k]; {
	case ok:
		delete(e.waiters, k)
		ch <- r // buffered
	case e.gone[k]:
		delete(e.gone, k) // nobody waits for it any more
	case r.Turn.Owner.Kind != hosted.OwnerAgent && k.sess == e.sess:
		e.early[k] = r // its enqueue has not registered a waiter yet
	}
}

// entry returns the running hosted session with this id.
func (h *hostedHost) entry(sessionID string) (*hostedEntry, *hosted.Session, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.sessions[sessionID]
	if !ok || e.stopped || e.sess == nil {
		return nil, nil, false
	}
	select {
	case <-e.sess.Done():
		return nil, nil, false // being restarted
	default:
	}
	return e, e.sess, true
}

// hosts reports whether sessionID is a hosted session (running or being restarted).
// hostedQuickExit: a Claude that exits sooner than this without finishing a turn is started the other way next time.
var hostedQuickExit = 15 * time.Second

// hostedProofRequired: deliveries wait for the hosted Claude's hooks to check in. Off only in tests whose fake
// agent runs no hooks.
var hostedProofRequired = true

// hostedProofWait is how long after a launch a missing check-in is reported in the log.
var hostedProofWait = 60 * time.Second

func (h *hostedHost) hookReady(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.sessions[sessionID]; ok && e.sess != nil {
		e.proven = e.sess
	}
}

// deliverable: the session runs, and its Claude's hooks have checked in. Until then the Share2Us guard may not be
// running in it (managed settings can block hooks given on the command line), so nothing delivered is given to it.
func (h *hostedHost) deliverable(sessionID string) bool {
	_, sess, ok := h.entry(sessionID)
	if !ok {
		return false
	}
	if !hostedProofRequired {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.sessions[sessionID]
	return e != nil && e.proven == sess
}

func (h *hostedHost) hosts(sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.sessions[sessionID]
	return ok && !e.stopped && !e.gaveUp
}

// enqueue queues a turn and returns a channel for its result. onStart, for a delivered request, runs when the turn is
// written to Claude.
func (h *hostedHost) enqueue(sessionID string, owner hosted.Owner, prompt string, onStart *startHook) (hostedTurn, <-chan hosted.Result, error) {
	e, sess, ok := h.entry(sessionID)
	if !ok {
		return hostedTurn{}, nil, errors.New("no such hosted session")
	}
	if onStart != nil {
		owner.Ref = newTurnRef()
		h.mu.Lock()
		e.starting[owner.Ref] = onStart
		h.mu.Unlock()
	}
	// Not under h.mu: Enqueue may write the turn at once, and OnStart takes h.mu. A result that comes before the
	// waiter is registered is kept in early.
	t, err := sess.Enqueue(owner, prompt)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		delete(e.starting, owner.Ref)
		return hostedTurn{}, nil, err
	}
	k := hostedTurn{sess, t.ID, owner.Ref}
	ch := make(chan hosted.Result, 1)
	if r, ok := e.early[k]; ok {
		delete(e.early, k)
		ch <- r
	} else {
		e.waiters[k] = ch
	}
	return k, ch, nil
}

// guard reports whether the running (or next) turn of a hosted session is guarded, and the delivered request it is
// for. ok is false when the session is not hosted here.
func (h *hostedHost) guard(sessionID string) (guarded bool, request string, ok bool) {
	_, sess, found := h.entry(sessionID)
	if !found {
		return false, "", false
	}
	t, g := sess.Guard()
	o := t.Owner
	request = o.RequestID
	if request == "" && o.Inherited != nil {
		request = o.Inherited.RequestID
	}
	return g, request, true
}

func (h *hostedHost) list() []HostedInfo {
	type snap struct {
		rec  hostedRecord
		sess *hosted.Session
	}
	h.mu.Lock()
	entries := make([]snap, 0, len(h.sessions))
	for _, e := range h.sessions {
		if !e.stopped {
			entries = append(entries, snap{e.rec, e.sess}) // copied under h.mu: a restart replaces e.sess
		}
	}
	h.mu.Unlock()
	out := make([]HostedInfo, 0, len(entries))
	for _, e := range entries {
		info := HostedInfo{SessionID: e.rec.SessionID, Project: e.rec.Project, Name: e.rec.Name, Created: e.rec.Created}
		if s := e.sess; s != nil {
			select {
			case <-s.Done():
			default:
				info.Running = true
				_, info.Busy = s.Current()
				info.Queued = len(s.Queued())
			}
			if info.Running {
				info.Guarded, info.Request, _ = h.guard(e.rec.SessionID)
			}
		}
		out = append(out, info)
	}
	return out
}

// stop ends a hosted session for good: it is not restarted or resumed.
func (h *hostedHost) stop(sessionID string) bool {
	h.mu.Lock()
	e, ok := h.sessions[sessionID]
	if !ok || e.stopped {
		h.mu.Unlock()
		return false
	}
	e.stopped, e.rec.Stopped = true, true
	h.saveLocked()
	sess := e.sess
	h.mu.Unlock()
	if sess != nil {
		// In the background: the control op answers within its short deadline, and Claude gets its grace to exit.
		go func() { _ = sess.Close(5 * time.Second) }()
	}
	return true
}

// closeAll ends every hosted session when the daemon stops; they stay on disk and are resumed by the next daemon.
func (h *hostedHost) closeAll(grace time.Duration) {
	h.mu.Lock()
	h.closing = true
	var list []*hosted.Session
	for _, e := range h.sessions {
		if e.sess != nil {
			list = append(list, e.sess)
		}
	}
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range list {
		wg.Add(1)
		go func() { defer wg.Done(); _ = s.Close(grace) }()
	}
	wg.Wait()
	h.cancel()
}

// forget drops what a delivered request left in its session: a waiter whose turn will not end (it was withdrawn),
// and a start callback for a turn never written.
func (h *hostedHost) forget(sessionID string, turn hostedTurn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.sessions[sessionID]; ok {
		if _, waiting := e.waiters[turn]; waiting {
			e.gone[turn] = true // a result may still come (an interrupted turn): drop it
		}
		delete(e.waiters, turn)
		delete(e.early, turn)
		if turn.ref != "" {
			delete(e.starting, turn.ref) // its own hook only
		}
	}
}

var turnRefs atomic.Uint64

func newTurnRef() string { return "d" + strconv.FormatUint(turnRefs.Add(1), 10) }

// hostedState is what a request addressed to a session can expect from the service.
type hostedState int

const (
	hostedNone       hostedState = iota // not a hosted session
	hostedActive                        // running, or being restarted: deliver or hold
	hostedGivenUp                       // it kept failing and is left stopped until the service restarts
	hostedStoppedOne                    // its owner stopped it
)

func (h *hostedHost) state(sessionID string) hostedState {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.sessions[sessionID]
	switch {
	case !ok:
		return hostedNone
	case e.stopped:
		return hostedStoppedOne
	case e.gaveUp:
		return hostedGivenUp
	}
	return hostedActive
}

// busy: a hosted session has a turn running or queued. A restart (after an update) would cut it off.
func (h *hostedHost) busy() bool {
	h.mu.Lock()
	var list []*hosted.Session
	for _, e := range h.sessions {
		if !e.stopped && e.sess != nil {
			list = append(list, e.sess)
		}
	}
	h.mu.Unlock()
	for _, s := range list {
		if s.Active() {
			return true
		}
	}
	return false
}

func newSessionUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// hostedControl answers the hosted-* control ops: the owner's commands (`s2u agent host`, `s2u agent hosted`) and the
// hosted guard hook's question. The guard ops are self-protected (rules.go): a guarded turn cannot run them.
func (rt *Runtime) hostedControl(req daemonctl.Request) daemonctl.Response {
	h := rt.hostedSessions()
	id := req.Args["session"]
	switch req.Op {
	case "hosted-guard", "hosted-hook-ready":
		// The hooks' questions are answered at once (a guard question about a session not restored yet is "not
		// hosted": denied).
	default:
		// Not waited for: a control op must answer within its short deadline (cli-core daemonctl), or the caller
		// reports a failure for something done afterwards.
		select {
		case <-h.ready:
		default:
			return daemonctl.Response{Err: "the background service is still starting; try again in a moment"}
		}
	}
	switch req.Op {
	case "hosted-hook-ready":
		// A hosted Claude's SessionStart hook: its guard hooks are loaded. Deliveries wait for this.
		h.hookReady(id)
		return daemonctl.Response{OK: true}
	case "hosted-start":
		// The hosted session is this folder's Claude agent from now on: delivered tasks go to it. Bound before Claude
		// starts, so it starts with the folder's agent id; a failed bind fails the host.
		sid, err := h.startBound(req.Args["project"], req.Args["name"], bindHostedFolder)
		if err != nil {
			return daemonctl.Response{Err: err.Error()}
		}
		b, _ := json.Marshal(map[string]string{"session_id": sid})
		return daemonctl.Response{OK: true, Data: b}
	case "hosted-list":
		b, _ := json.Marshal(h.list())
		return daemonctl.Response{OK: true, Data: b}
	case "hosted-stop":
		return daemonctl.Response{OK: h.stop(id)}
	case "hosted-clear-guard":
		_, sess, ok := h.entry(id)
		if ok {
			sess.ForgetBackground()
		}
		return daemonctl.Response{OK: ok}
	case "hosted-prompt":
		t, _, err := h.enqueue(id, hosted.Owner{Kind: hosted.OwnerLocal}, req.Args["text"], nil)
		if err != nil {
			return daemonctl.Response{Err: err.Error()}
		}
		b, _ := json.Marshal(map[string]string{"turn": t.id})
		return daemonctl.Response{OK: true, Data: b}
	case "hosted-interrupt":
		_, sess, ok := h.entry(id)
		if !ok {
			return daemonctl.Response{Err: "no such hosted session"}
		}
		// Sent in the background: the control op must answer within its short deadline, and Claude's reply to an
		// interrupt can take longer. The turn ends interrupted (see `s2u agent hosted list`).
		cur, busy := sess.Current()
		if !busy {
			return daemonctl.Response{Err: "nothing is running in it"}
		}
		go func() {
			ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
			defer cancel()
			// That turn only: if it ends first, the next one is not interrupted instead.
			if _, err := sess.Cancel(ctx, cur.ID); err != nil {
				h.logf("hosted: interrupt of session %s: %v", id, err)
			}
		}()
		return daemonctl.Response{OK: true}
	case "hosted-view", "hosted-answer":
		resp, _ := h.screenControl(req)
		return resp
	case "hosted-guard":
		guarded, request, ok := h.guard(id)
		if !ok {
			return daemonctl.Response{Err: "not a hosted session"}
		}
		h.mu.Lock()
		strict := h.strict
		h.mu.Unlock()
		b, _ := json.Marshal(map[string]any{"guarded": guarded, "request": request, "strict": strict})
		return daemonctl.Response{OK: true, Data: b}
	}
	return daemonctl.Response{Err: "unknown op"}
}

func (h *hostedHost) projectOf(sessionID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.sessions[sessionID]; ok {
		return e.rec.Project
	}
	return ""
}

// LaunchesBackgroundWork reports whether a tool call starts work that outlives the turn: one asking to run in the
// background (Bash, Task and Agent take run_in_background), or a tool that schedules or watches for a later wake-up.
// In a guarded hosted turn it is refused.
func LaunchesBackgroundWork(tool string, input map[string]any) bool {
	if laterWorkTools[tool] {
		return true
	}
	switch v := input["run_in_background"].(type) {
	case bool:
		return v
	case string:
		return v != "" && v != "false"
	case nil:
		return false
	default:
		return true // an unexpected shape: fail closed
	}
}

// laterWorkTools start work that wakes Claude, or runs a prompt, later: a delivered task may not leave any behind,
// with or without an approval.
var laterWorkTools = map[string]bool{
	"Monitor": true, "ScheduleWakeup": true, "CronCreate": true, "RemoteTrigger": true,
}

// bindHostedFolder makes sessionID the Claude agent of project and returns how to put the earlier binding back.
func bindHostedFolder(project, sessionID string) (func(), error) {
	list, err := LoadBindings()
	if err != nil {
		return nil, err
	}
	old, had := BindingFor(list, project, "claude")
	if _, _, err := BindSession(project, "claude", "", sessionID); err != nil {
		return nil, fmt.Errorf("could not make it this folder's Claude agent: %w", err)
	}
	return func() {
		if !had {
			_, _ = Unbind(project, "claude")
			return
		}
		_, _, _ = setSession(old.Project, "claude", old.SessionID, old.Zellij, false)
	}, nil
}
