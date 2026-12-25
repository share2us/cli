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
	"sync"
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

// hostedRecord is a hosted session as kept on disk.
type hostedRecord struct {
	SessionID string    `json:"session_id"`
	Project   string    `json:"project"`
	Name      string    `json:"name,omitempty"`
	Created   time.Time `json:"created"`
	// Used: a turn has run, so Claude has the session on disk and a restart resumes it (--resume). Before that it is
	// started fresh under the same id (--session-id).
	Used bool `json:"used,omitempty"`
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
}

type hostedEntry struct {
	rec  hostedRecord
	sess *hosted.Session
	// waiters get the result of a turn, by turn id.
	waiters map[string]chan hosted.Result
	// starting is called when a delivered request's turn is about to be written to Claude, by request id; false
	// refuses the turn.
	starting map[string]func() bool
	// early keeps a result that came before its waiter was registered (the turn ran at once).
	early    map[string]hosted.Result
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
		rt.hosted = &hostedHost{life: life, ctx: ctx, cancel: cancel, logf: func(string, ...any) {}, sessions: map[string]*hostedEntry{}}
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
		if !e.stopped {
			list = append(list, e.rec)
		}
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
func (h *hostedHost) restore() int {
	list, err := loadHostedRecords()
	if err != nil {
		h.logf("hosted: cannot read the hosted sessions: %v", err)
		return 0
	}
	n := 0
	for _, rec := range list {
		h.mu.Lock()
		e := &hostedEntry{rec: rec, waiters: map[string]chan hosted.Result{}, starting: map[string]func() bool{}, early: map[string]hosted.Result{}}
		h.sessions[rec.SessionID] = e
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
	e := &hostedEntry{rec: hostedRecord{SessionID: id, Project: abs, Name: name, Created: time.Now().UTC()},
		waiters: map[string]chan hosted.Result{}, starting: map[string]func() bool{}, early: map[string]hosted.Result{}}
	if err := h.launchLocked(e); err != nil {
		return "", err
	}
	h.sessions[id] = e
	h.saveLocked()
	return id, nil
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
	cfg := hosted.Config{
		Dir:  e.rec.Project,
		Args: append([]string{"--settings", settings}, hostedExtraArgs...),
		Env:  append(os.Environ(), HostedSessionEnv+"="+e.rec.SessionID),
		OnStart: func(t hosted.Turn) bool {
			// Called with the session's lock held: only look the callback up and run it.
			h.mu.Lock()
			f := e.starting[t.Owner.RequestID]
			delete(e.starting, t.Owner.RequestID)
			if !e.rec.Used {
				// From now on Claude may have saved the session under this id: a restart resumes it (a second
				// --session-id for it would be refused).
				e.rec.Used = true
				h.saveLocked()
			}
			h.mu.Unlock()
			return f == nil || f()
		},
		OnResult: func(r hosted.Result) { h.finished(e, r) },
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
	e.sess = sess
	go h.watch(e, sess)
	return nil
}

// hostedSettings is the inline settings document a hosted Claude gets: its own guard hook, which a delivered prompt
// cannot change (unlike a project settings file), and which does not depend on the user's hook install.
func hostedSettings(exe string) (string, error) {
	raw, err := json.Marshal(map[string]any{"hooks": map[string]any{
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
	h.retryLocked(e, sess)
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
func (h *hostedHost) finished(e *hostedEntry, r hosted.Result) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ch, ok := e.waiters[r.Turn.ID]; ok {
		delete(e.waiters, r.Turn.ID)
		ch <- r // buffered
	} else if r.Turn.Owner.Kind != hosted.OwnerAgent {
		e.early[r.Turn.ID] = r // its enqueue has not registered a waiter yet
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
func (h *hostedHost) hosts(sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.sessions[sessionID]
	return ok && !e.stopped && !e.gaveUp
}

// enqueue queues a turn and returns a channel for its result. onStart, for a delivered request, runs when the turn is
// written to Claude.
func (h *hostedHost) enqueue(sessionID string, owner hosted.Owner, prompt string, onStart func() bool) (hosted.Turn, <-chan hosted.Result, error) {
	e, sess, ok := h.entry(sessionID)
	if !ok {
		return hosted.Turn{}, nil, errors.New("no such hosted session")
	}
	if onStart != nil && owner.RequestID != "" {
		h.mu.Lock()
		e.starting[owner.RequestID] = onStart
		h.mu.Unlock()
	}
	// Not under h.mu: Enqueue may write the turn at once, and OnStart takes h.mu. A result that comes before the
	// waiter is registered is kept in early.
	t, err := sess.Enqueue(owner, prompt)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		delete(e.starting, owner.RequestID)
		return hosted.Turn{}, nil, err
	}
	ch := make(chan hosted.Result, 1)
	if r, ok := e.early[t.ID]; ok {
		delete(e.early, t.ID)
		ch <- r
	} else {
		e.waiters[t.ID] = ch
	}
	return t, ch, nil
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
	e.stopped = true
	delete(h.sessions, sessionID)
	h.saveLocked()
	sess := e.sess
	h.mu.Unlock()
	if sess != nil {
		_ = sess.Close(5 * time.Second)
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
func (h *hostedHost) forget(sessionID, turnID, requestID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.sessions[sessionID]; ok {
		delete(e.waiters, turnID)
		delete(e.early, turnID)
		delete(e.starting, requestID)
	}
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
	case "hosted-start":
		sid, err := h.start(req.Args["project"], req.Args["name"])
		if err != nil {
			return daemonctl.Response{Err: err.Error()}
		}
		// The hosted session is this folder's Claude agent from now on: delivered tasks go to it.
		if _, _, err := BindSession(h.projectOf(sid), "claude", req.Args["label"], sid); err != nil {
			h.logf("hosted: could not bind session %s: %v", sid, err)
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
		b, _ := json.Marshal(map[string]string{"turn": t.ID})
		return daemonctl.Response{OK: true, Data: b}
	case "hosted-interrupt":
		_, sess, ok := h.entry(id)
		if !ok {
			return daemonctl.Response{Err: "no such hosted session"}
		}
		ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
		defer cancel()
		did, err := sess.Interrupt(ctx)
		if err != nil {
			return daemonctl.Response{Err: err.Error()}
		}
		return daemonctl.Response{OK: did}
	case "hosted-guard":
		guarded, request, ok := h.guard(id)
		if !ok {
			return daemonctl.Response{Err: "not a hosted session"}
		}
		b, _ := json.Marshal(map[string]any{"guarded": guarded, "request": request, "strict": h.strict})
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

// LaunchesBackgroundWork reports whether a tool call asks to run in the background (Bash, Task and Agent take
// run_in_background), which in a guarded hosted turn is refused.
func LaunchesBackgroundWork(input map[string]any) bool {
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
