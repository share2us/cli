// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon/lease"
)

// Slice 2c of the guard lease (docs/design/guard-lease.md): every task typed into a Claude window is a lease in one
// lease.Machine owned by the daemon. The machine is pure; this file feeds it the real events (the delivery and its
// paste, the window's hooks, the agent's report, screen reads, the clock, cancel, release, process liveness) and
// carries out what it returns (paste, reminder, Esc, statuses for the sender, the release ask). The window guard is
// the leases themselves: each open lease has its on-disk marker (the hook's fail-closed fallback), written before
// its text is typed and removed only when the machine ends it, so the guard never drops while any lease in the
// window is open. The machine is saved after every event and restored before the control endpoint answers.
//
// Codex windows keep their own path (codex_live.go): the machine does not bind Codex turn ids yet (slice 3).

// leaseSweepEvery is how often open leases are swept: process liveness, a screen read (busy, dialog, input), the
// quiet and idle checks, deadlines, cancels and the stale release ask. A variable so tests can drive sweeps.
var leaseSweepEvery = 2 * time.Second

// pasteOutcome is how a lease's paste ended.
type pasteOutcome int

const (
	// pasteConfirmed: the input held exactly the task and Enter was pressed.
	pasteConfirmed pasteOutcome = iota
	// pasteUnconfirmed: the text may have landed (an error, an input that never showed it, a moved pane, an Enter
	// that errored). It is never typed again (row 4).
	pasteUnconfirmed
	// pasteCancelled: the sender cancelled before Enter; the pasted text sits unsent in the input.
	pasteCancelled
)

// leaseDelivery is the runtime side of one lease: what the daemon needs to type it and to tell its sender. Not
// persisted: a restored lease has none, and its statuses go through the bridge's client.
type leaseDelivery struct {
	req      clicore.AgentRequest
	client   AgentClient
	logf     func(string, ...any)
	shown    string
	waited   time.Duration
	deadline time.Time
	strict   bool
	// paste types the task into the window (Enter included) and says how it went. It runs once.
	paste    func(context.Context) pasteOutcome
	pasteRan bool
	// entered: Share2Us pressed Enter on the task (the request was claimed "running").
	entered bool
	// approvalShowing / approvalSeen: Claude's approval dialog during the task (said to the sender, noted on done).
	approvalShowing, approvalSeen bool
}

// typedLeases owns the lease machine for typed Claude windows. Events are applied under mu; effects run outside it,
// in order, on one worker (a paste a delivery starts runs on the delivering goroutine).
type typedLeases struct {
	rt   *Runtime
	mu   sync.Mutex
	m    *lease.Manager
	path string // the saved machine; "" keeps it in memory only

	dels     map[string]*leaseDelivery
	denied   map[string][]string
	awaiting map[string][]string
	pasting  map[string]string // window -> request whose paste runs now (no second paste starts meanwhile)
	client   AgentClient       // the bridge's client: statuses of restored leases
	strict   bool              // the bridge runs agents read-only (--agent-strict): restored leases keep it
	logf     func(string, ...any)
	lastPoll map[string]time.Time // request -> last cancel poll

	qmu     sync.Mutex
	qcond   *sync.Cond
	queue   []lease.Effect
	working bool
}

func newTypedLeases(rt *Runtime) *typedLeases {
	t := &typedLeases{
		rt: rt, m: lease.NewManager(time.Now), dels: map[string]*leaseDelivery{}, denied: map[string][]string{},
		awaiting: map[string][]string{}, pasting: map[string]string{}, lastPoll: map[string]time.Time{},
		logf: func(string, ...any) {},
	}
	t.qcond = sync.NewCond(&t.qmu)
	if p, err := typedLeasesPath(); err == nil {
		t.path = p
	}
	return t
}

// leases returns the typed-lease manager, made on first use.
func (rt *Runtime) leases() *typedLeases {
	rt.leasesOnce.Do(func() { rt.typedLeaseMgr = newTypedLeases(rt) })
	return rt.typedLeaseMgr
}

func typedLeasesPath() (string, error) {
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "share2us", "agents", "typed-leases.json"), nil
}

// setBridge gives the manager the bridge's client (for leases restored after a restart) and its strict mode.
func (t *typedLeases) setBridge(client AgentClient, strict bool, logf func(string, ...any)) {
	t.mu.Lock()
	if client != nil {
		t.client = client
	}
	t.strict = strict
	if logf != nil {
		t.logf = logf
	}
	t.mu.Unlock()
	t.kick()
}

// --- applying events ---

// apply runs one machine event under the lock, removes the markers of every lease it ended, and saves the machine.
func (t *typedLeases) apply(ev func(*lease.Manager) []lease.Effect) []lease.Effect {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.applyLocked(ev)
}

func (t *typedLeases) applyLocked(ev func(*lease.Manager) []lease.Effect) []lease.Effect {
	before := t.m.Open()
	effs := ev(t.m)
	open := map[string]bool{}
	for _, l := range t.m.Open() {
		open[l.Request] = true
	}
	for _, l := range before {
		if !open[l.Request] {
			// Ended by the machine: its window keeps the guard only through its other leases' markers.
			_ = EndTypedGuard(l.Session, l.Request)
		}
	}
	t.saveLocked()
	return effs
}

// fire applies an event and queues its effects.
func (t *typedLeases) fire(ev func(*lease.Manager) []lease.Effect) {
	t.enqueue(t.apply(ev)...)
}

func (t *typedLeases) saveLocked() {
	if t.path == "" {
		return
	}
	if err := lease.Save(t.path, t.m.Snapshot()); err != nil {
		t.logf("agent-bridge: could not save the typed leases (a restart would lose their guard): %v", err)
	}
}

// --- queries ---

// openIn counts the open leases in a window.
func (t *typedLeases) openIn(session string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m.OpenIn(session)
}

// known: the machine has a lease for req (open or ended and kept).
func (t *typedLeases) known(req string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.m.Get(req)
	return ok
}

// isOpen: req's lease still holds its window's guard.
func (t *typedLeases) isOpen(req string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	l, ok := t.m.Get(req)
	return ok && l.State != lease.Ended
}

// guarded is the window guard for the hook: on while any lease is open, with the oldest lease named and the
// strictest mode of the open ones.
func (t *typedLeases) guarded(session string) (on, strict bool, holder lease.Lease) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.m.Open() {
		if l.Window != session {
			continue
		}
		if !on {
			holder = l
		}
		on = true
		strict = strict || t.strictLocked(l.Request)
	}
	return on, strict, holder
}

func (t *typedLeases) strictLocked(req string) bool {
	if d := t.dels[req]; d != nil {
		return d.strict
	}
	return t.strict
}

// guards lists the open leases for `s2u agent guards`.
func (t *typedLeases) guards() []GuardInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []GuardInfo
	for _, l := range t.m.Open() {
		out = append(out, GuardInfo{Session: l.Session, Request: l.Request, Since: l.Opened})
	}
	return out
}

// lease returns a copy of req's lease.
func (t *typedLeases) lease(req string) (lease.Lease, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m.Get(req)
}

// recordDenied notes a tool use the guard refused against every open lease in the window (said to its sender).
func (t *typedLeases) recordDenied(session, what, approval string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.m.Open() {
		if l.Window != session {
			continue
		}
		if approval != "" {
			if len(t.awaiting[l.Request]) < 10 {
				t.awaiting[l.Request] = append(t.awaiting[l.Request], what+" (approve: "+approval+")")
			}
			continue
		}
		if len(t.denied[l.Request]) < 10 {
			t.denied[l.Request] = append(t.denied[l.Request], what)
		}
	}
}

// --- events from the daemon ---

// deliverResult is what deliver did with a task.
type deliverResult int

const (
	// deliverTaken: the lease owns the task now (typed, or known already: never typed twice).
	deliverTaken deliverResult = iota
	// deliverBusy: another task is being typed into the window right now; nothing was done, try again.
	deliverBusy
	// deliverRefused: its guard marker could not be written; nothing was typed.
	deliverRefused
)

// deliver opens a lease for a task about to be typed into an open Claude window and types it at once (rows 1, 2:
// busy windows included, owner 2026-12-30). Every check that can refuse the paste has already passed; the marker is
// written before the lease exists, so the hook guards before any text can land.
func (t *typedLeases) deliver(ctx context.Context, d *leaseDelivery, pid int, busy bool) deliverResult {
	session := d.req.TargetSessionID
	t.mu.Lock()
	if _, ok := t.m.Get(d.req.ID); ok {
		t.mu.Unlock()
		return deliverTaken // already a lease: never typed twice
	}
	if t.pasting[session] != "" {
		t.mu.Unlock()
		return deliverBusy
	}
	if t.client == nil {
		t.client = d.client
	}
	if err := AddTypedGuard(session, d.req.ID, pid); err != nil {
		t.mu.Unlock()
		return deliverRefused // no fail-closed marker: type nothing
	}
	t.dels[d.req.ID] = d
	start := int64(0)
	if st, ok := processStartTime(pid); ok {
		start = int64(st)
	}
	effs := t.applyLocked(func(m *lease.Manager) []lease.Effect {
		return m.Deliver(lease.Delivery{Request: d.req.ID, Session: session, Window: session, Agent: lease.Claude,
			PID: pid, ProcStart: start, Busy: busy})
	})
	if _, ok := t.m.Get(d.req.ID); !ok {
		// Ended recently (the machine never types an ended request again): no lease, so no marker either.
		delete(t.dels, d.req.ID)
		_ = EndTypedGuard(session, d.req.ID)
		t.mu.Unlock()
		return deliverTaken
	}
	var mine bool
	rest := effs[:0:0]
	for _, e := range effs {
		if p, ok := e.(lease.Paste); ok && p.Request == d.req.ID {
			mine = true
			continue
		}
		rest = append(rest, e)
	}
	if mine {
		t.pasting[session] = d.req.ID
		d.pasteRan = true
	}
	t.mu.Unlock()
	t.enqueue(rest...)
	if mine {
		t.pasteDone(d.req.ID, session, d.paste(ctx))
	}
	return deliverTaken
}

// pasteDone feeds a paste's outcome to the machine (rows 3, 4). A cancel the server reported at the running claim is
// the sender's cancel (row 34 does not apply: the text is in the input), then an unconfirmed paste.
func (t *typedLeases) pasteDone(req, session string, out pasteOutcome) {
	t.mu.Lock()
	if t.pasting[session] == req {
		delete(t.pasting, session)
	}
	if d := t.dels[req]; d != nil && out == pasteConfirmed {
		d.entered = true
	}
	effs := t.applyLocked(func(m *lease.Manager) []lease.Effect {
		var effs []lease.Effect
		if out == pasteCancelled {
			effs = append(effs, m.Cancel(req)...)
		}
		return append(effs, m.PasteResult(req, out == pasteConfirmed)...)
	})
	t.mu.Unlock()
	t.enqueue(effs...)
}

// userPrompt: UserPromptSubmit in a window (rows 5, 6).
func (t *typedLeases) userPrompt(session, promptID, prompt string) {
	if t.openIn(session) == 0 {
		return
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.UserPromptSubmit(session, promptID, prompt, false) })
}

// preToolUse: PreToolUse in a window (rows 7, 8).
func (t *typedLeases) preToolUse(session, promptID string) {
	if t.openIn(session) == 0 {
		return
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.PreToolUse(session, promptID) })
}

// stop: a Stop hook (rows 12 to 16). The turn's last message leaves the device only through the secret scan, done
// here before the machine (or its file) ever holds it.
func (t *typedLeases) stop(session, promptID, lastMessage string) {
	if t.openIn(session) == 0 {
		return
	}
	scanned := ""
	if strings.TrimSpace(lastMessage) != "" {
		scanned = replyForSender(lastMessage)
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Stop(session, promptID, scanned) })
}

// interrupt: an Interrupt hook (rows 20 to 22).
func (t *typedLeases) interrupt(session, promptID string) {
	if t.openIn(session) == 0 {
		return
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Interrupt(session, promptID) })
}

// sessionEnd: a SessionEnd hook only triggers a liveness check (row 23).
func (t *typedLeases) sessionEnd(session string) {
	if t.openIn(session) == 0 {
		return
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.SessionEnd(session) })
}

// report: the agent's report for a request (rows 9 to 11). text is already scanned for the sender. False when no
// lease has that request.
func (t *typedLeases) report(req, scanned string) bool {
	if !t.known(req) {
		return false
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Report(req, scanned) })
	return true
}

// release ends a lease because its owner said so (rows 29 to 31). False when no open lease has that request.
func (t *typedLeases) release(req string) bool {
	if !t.isOpen(req) {
		return false
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Release(req) })
	return true
}

// --- the sweep ---

// loop sweeps the open leases until ctx ends.
func (t *typedLeases) loop(ctx context.Context) {
	tick := time.NewTicker(leaseSweepEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			t.sweep(ctx)
		}
	}
}

// sweep raises the clock- and screen-driven events for every window with open leases.
func (t *typedLeases) sweep(ctx context.Context) {
	t.mu.Lock()
	open := t.m.Open()
	t.mu.Unlock()
	if len(open) == 0 {
		t.fire(func(m *lease.Manager) []lease.Effect { m.Prune(); return m.Stale() })
		return
	}
	byWin := map[string][]lease.Lease{}
	var wins []string
	for _, l := range open {
		if _, ok := byWin[l.Window]; !ok {
			wins = append(wins, l.Window)
		}
		byWin[l.Window] = append(byWin[l.Window], l)
	}
	sort.Strings(wins)
	for _, win := range wins {
		t.sweepWindow(ctx, win, byWin[win])
	}
	now := time.Now()
	for _, l := range open {
		if l.FinalSent || l.Final != lease.FinalNone {
			continue
		}
		t.mu.Lock()
		d := t.dels[l.Request]
		deadline := l.Opened.Add(injectHoldMax)
		if d != nil && !d.deadline.IsZero() {
			deadline = d.deadline
		}
		client := t.client
		if d != nil && d.client != nil {
			client = d.client
		}
		poll := now.Sub(t.lastPoll[l.Request]) >= time.Duration(cancelPoll.Load())
		if poll {
			t.lastPoll[l.Request] = now
		}
		t.mu.Unlock()
		req := l.Request
		if now.After(deadline) {
			t.fire(func(m *lease.Manager) []lease.Effect { return m.Deadline(req) })
			continue
		}
		if poll && client != nil && cancelledBySender(ctx, client, req) {
			t.fire(func(m *lease.Manager) []lease.Effect { return m.Cancel(req) })
		}
	}
	t.fire(func(m *lease.Manager) []lease.Effect { m.Prune(); return m.Stale() })
	t.mu.Lock()
	for req := range t.dels {
		if _, ok := t.m.Get(req); !ok {
			delete(t.dels, req)
			delete(t.denied, req)
			delete(t.awaiting, req)
			delete(t.lastPoll, req)
		}
	}
	t.mu.Unlock()
}

// sweepWindow checks one window: its processes, then its screen. A screen that cannot be read changes nothing
// (invariant 6: a failed read is never proof).
func (t *typedLeases) sweepWindow(ctx context.Context, win string, open []lease.Lease) {
	procs := map[[2]int64]bool{}
	pid := 0
	for _, l := range open {
		k := [2]int64{int64(l.PID), l.ProcStart}
		if procs[k] {
			continue
		}
		procs[k] = true
		if !leaseProcessAlive(l.PID, l.ProcStart) {
			p, s := l.PID, l.ProcStart
			t.fire(func(m *lease.Manager) []lease.Effect { return m.ProcessGone(win, p, s) })
			continue
		}
		pid = l.PID
	}
	if pid <= 1 {
		return
	}
	z := t.rt.paneDriver()
	pane, err := t.rt.leaseWindowPane(ctx, win, pid)
	if err != nil {
		return
	}
	screen, err := z.Dump(ctx, pane.Session, pane.Pane)
	if err != nil {
		return
	}
	st := parseClaudeScreen(screen)
	busy := st.Busy || turnRunning(screen) || queuedPrompts(screen)
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Screen(win, busy, st.Dialog) })
	t.watchApprovals(ctx, win, st.Dialog)
	if busy || st.Dialog || !claudeUIReady(screen) {
		return
	}
	input := ""
	if !st.InputEmpty {
		input = st.Input
	}
	folded := foldedClaudePaste.MatchString(strings.TrimSpace(input))
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Quiet(win) })
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Idle(win, input, folded) })
}

// queuedPrompts: Claude lists prompts queued behind the running turn ("⎿ Queued"); the window is busy then.
func queuedPrompts(screen string) bool {
	for _, line := range strings.Split(strings.ToLower(activeClaudeUI(screen)), "\n") {
		if strings.Contains(line, "⎿") && strings.Contains(line, "queued") {
			return true
		}
	}
	return false
}

// watchApprovals tells the senders of the window's typed tasks when Claude shows (and stops showing) its approval
// dialog, so a blocked task does not read as stuck or plainly done.
func (t *typedLeases) watchApprovals(ctx context.Context, win string, dialog bool) {
	type note struct {
		client AgentClient
		req    clicore.AgentRequest
		text   string
	}
	var notes []note
	t.mu.Lock()
	for _, l := range t.m.Open() {
		d := t.dels[l.Request]
		if l.Window != win || d == nil || !d.entered || l.FinalSent {
			continue
		}
		switch {
		case dialog && !d.approvalShowing:
			d.approvalShowing, d.approvalSeen = true, true
			notes = append(notes, note{d.client, d.req, "Waiting on approval: the " + d.req.Tool + " session is asking its owner to approve a step. The request continues once they answer."})
		case !dialog && d.approvalShowing:
			d.approvalShowing = false
			notes = append(notes, note{d.client, d.req, typedDeliveredMsg(d.req.Tool)})
		}
	}
	t.mu.Unlock()
	for _, n := range notes {
		if n.client != nil {
			_ = n.client.AgentReportResult(ctx, n.req.ID, "running", n.text)
		}
	}
}

// leaseProcessAlive: the lease's Claude process still runs (pid alive, and the same start time when known).
func leaseProcessAlive(pid int, start int64) bool {
	if pid <= 1 || !processAlive(pid) {
		return false
	}
	if start != 0 {
		if st, ok := processStartTime(pid); ok && int64(st) != start {
			return false
		}
	}
	return true
}

// leaseWindowPane finds the Zellij pane of a lease's window from its binding and process, the way delivery does.
func (rt *Runtime) leaseWindowPane(ctx context.Context, session string, pid int) (resolvedZellijPane, error) {
	list, err := LoadBindings()
	if err != nil {
		return resolvedZellijPane{}, err
	}
	b, ok := BindingForSession(list, session)
	if !ok {
		return resolvedZellijPane{}, errors.New("session is not bound")
	}
	processPane := func(p int) *ZellijPane {
		if current := rt.processZellijPane(p); current != nil {
			return current
		}
		return TerminalHookPane(session, p)
	}
	s := DiscoveredSession{SessionID: session, Tool: "claude", PID: pid, Project: b.Project, Live: true}
	return resolveZellijPaneWith(ctx, rt.paneDriver(), b, s, processPane)
}

// --- restart ---

// restore loads the saved machine (rows 26 to 28): the markers of every lease still open are written again before
// the control endpoint answers a hook, and leases whose process is gone end now. Their statuses go out once the
// bridge's client is known.
func (t *typedLeases) restore() int {
	if t.path == "" {
		return 0
	}
	snap, err := lease.Load(t.path)
	if err != nil {
		t.logf("agent-bridge: could not read the saved typed leases: %v", err)
		return 0
	}
	t.mu.Lock()
	effs := t.m.Restore(snap, func(l lease.Lease) bool { return leaseProcessAlive(l.PID, l.ProcStart) })
	n := 0
	for _, l := range t.m.Open() {
		if err := AddTypedGuard(l.Session, l.Request, l.PID); err != nil {
			t.logf("agent-bridge: could not restore the guard marker of request %s: %v", l.Request, err)
		}
		n++
	}
	for _, l := range snap.Leases {
		if got, ok := t.m.Get(l.Request); !ok || got.State == lease.Ended {
			_ = EndTypedGuard(l.Session, l.Request)
		}
	}
	t.saveLocked()
	t.mu.Unlock()
	t.enqueue(effs...)
	return n
}

// --- carrying out effects ---

// enqueue hands effects to the worker, in order.
func (t *typedLeases) enqueue(effs ...lease.Effect) {
	if len(effs) == 0 {
		return
	}
	t.qmu.Lock()
	t.queue = append(t.queue, effs...)
	t.qmu.Unlock()
	t.kick()
}

// kick starts the worker when there is work and none runs. Statuses wait for the bridge's client: a restored
// lease's effects queue until the bridge starts.
func (t *typedLeases) kick() {
	t.qmu.Lock()
	defer t.qmu.Unlock()
	if t.working || len(t.queue) == 0 {
		return
	}
	t.working = true
	t.rt.holding.Add(1)
	go t.work()
}

func (t *typedLeases) work() {
	defer t.rt.holding.Add(-1)
	ctx := context.Background()
	if t.rt.life != nil {
		ctx = t.rt.life
	}
	for {
		t.qmu.Lock()
		if len(t.queue) == 0 {
			t.working = false
			t.qcond.Broadcast()
			t.qmu.Unlock()
			return
		}
		e := t.queue[0]
		t.queue = t.queue[1:]
		t.qmu.Unlock()
		t.exec(ctx, e)
	}
}

// flush waits until every queued effect has run (tests, and the sweep's own ordering).
func (t *typedLeases) flush() {
	t.qmu.Lock()
	defer t.qmu.Unlock()
	for t.working || len(t.queue) > 0 {
		t.qcond.Wait()
	}
}

func (t *typedLeases) exec(ctx context.Context, e lease.Effect) {
	switch e := e.(type) {
	case lease.SendStatus:
		t.sendStatus(ctx, e)
	case lease.Paste:
		t.mu.Lock()
		d := t.dels[e.Request]
		run := d != nil && d.paste != nil && !d.pasteRan
		if run {
			d.pasteRan = true
			t.pasting[e.Window] = e.Request
		}
		t.mu.Unlock()
		out := pasteUnconfirmed
		if run {
			out = d.paste(ctx)
		} else {
			t.logf("agent-bridge: request %s has no text to type here; it counts as not confirmed", e.Request)
		}
		t.pasteDone(e.Request, e.Window, out)
	case lease.TypeText:
		t.typeReminder(ctx, e)
	case lease.PressEsc:
		t.pressEsc(ctx, e)
	case lease.CheckLiveness:
		if !leaseProcessAlive(e.PID, e.ProcStart) {
			t.fire(func(m *lease.Manager) []lease.Effect { return m.ProcessGone(e.Window, e.PID, e.ProcStart) })
		}
	case lease.AskRelease:
		t.askRelease(ctx, e)
	case lease.GuardChanged:
		t.logf("agent-bridge: guard of session %s %s", e.Window, map[bool]string{true: "on", false: "off"}[e.On])
	}
}

// windowPID is the process of the window's newest open lease (0 when none).
func (t *typedLeases) windowPID(win string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	pid := 0
	for _, l := range t.m.Open() {
		if l.Window == win {
			pid = l.PID
		}
	}
	return pid
}

// typeReminder types the one reminder for an unreported lease (row 17) into the empty input and submits it.
func (t *typedLeases) typeReminder(ctx context.Context, e lease.TypeText) {
	pid := t.windowPID(e.Window)
	pane, err := t.rt.leaseWindowPane(ctx, e.Window, pid)
	if err != nil {
		t.logf("agent-bridge: could not type the report reminder for %s: %v", e.Request, err)
		return
	}
	z := t.rt.paneDriver()
	text, safe := safeTerminalText(e.Text)
	if !safe {
		return
	}
	if err := z.Paste(ctx, pane.Session, pane.Pane, text); err != nil {
		t.logf("agent-bridge: report reminder for %s: %v", e.Request, err)
		return
	}
	if !waitForPastedClaudeInput(ctx, z, pane, text) {
		t.logf("agent-bridge: report reminder for %s did not show in the input; Enter not pressed", e.Request)
		return
	}
	_ = z.Enter(ctx, pane.Session, pane.Pane)
}

// pressEsc presses Escape once in the window (row 36: a cancelled task that owns the window's running turn).
func (t *typedLeases) pressEsc(ctx context.Context, e lease.PressEsc) {
	zs, zp := "", ""
	if pane, err := t.rt.leaseWindowPane(ctx, e.Window, t.windowPID(e.Window)); err == nil {
		zs, zp = pane.Session, pane.Pane
	}
	if t.rt.pressEscape(ctx, e.Window, zs, zp) {
		t.logf("agent-bridge: interrupted cancelled request %s in session %s", e.Request, e.Window)
	} else {
		t.logf("agent-bridge: cancelled request %s: no way to reach the window of session %s", e.Request, e.Window)
	}
}

// askRelease asks the owner, in the app, to release a lease open past the stale period (row 41), and says so on the
// desktop.
func (t *typedLeases) askRelease(ctx context.Context, e lease.AskRelease) {
	l, ok := t.lease(e.Request)
	if !ok {
		return
	}
	now := time.Now()
	g := GuardInfo{Session: l.Session, Request: l.Request, Since: l.Opened}
	asked := t.rt.askGuardRelease(ctx, g, now, t.logf)
	title, body := staleGuardMessage(g, now, asked)
	t.logf("agent-bridge: typed request %s has held the guard of session %s for %s", l.Request, l.Session, now.Sub(l.Opened).Round(time.Minute))
	t.rt.notify(title, body)
}

// sendStatus tells the sender what the machine decided. Report and last-message text arrive already scanned.
func (t *typedLeases) sendStatus(ctx context.Context, s lease.SendStatus) {
	t.mu.Lock()
	d := t.dels[s.Request]
	client := t.client
	l, _ := t.m.Get(s.Request)
	denied, awaiting := t.denied[s.Request], t.awaiting[s.Request]
	entered := d != nil && d.entered
	approvals := d != nil && d.approvalSeen
	t.mu.Unlock()
	if d != nil && d.client != nil {
		client = d.client
	}
	if client == nil {
		t.logf("agent-bridge: no connection to tell the sender of %s (%s)", s.Request, s.Status)
		return
	}
	hop := HopRecord{Time: time.Now().UTC(), RequestID: s.Request, Tool: "claude", Target: l.Session, RanIn: l.Session, Mode: "typed"}
	if d != nil {
		hop.Tool, hop.From, hop.Prompt = d.req.Tool, d.req.SenderDeviceID, d.shown
		if d.waited > 0 {
			hop.Waited = d.waited.Round(time.Second).String()
		}
	}
	switch {
	case s.LateFollowUp:
		text := "(Share2Us: this answer " + s.Reason + ".)\n\n" + s.Text
		if err := client.AgentReportResult(ctx, s.Request, "done", capReply(text)); err != nil {
			t.logf("agent-bridge: the late answer for %s was not taken: %v", s.Request, err)
		}
	case s.Status == lease.StatusDone:
		out := s.Text
		if strings.TrimSpace(out) == "" {
			out = noReportResult
		}
		if s.Note {
			out = lease.WithEndedEarlyNote(out)
		}
		if approvals {
			out += "\n\n(Note: the session asked its owner to approve steps during this turn; some may have been declined.)"
		}
		out = annotateDenied(out, denied, awaiting)
		if len(out) > maxReportedResult {
			out = capReply(out)
		}
		hop.Status = "done"
		_ = AppendHop(hop)
		_ = client.AgentReportResult(ctx, s.Request, "done", out)
	case s.Status == lease.StatusFailed:
		hop.Status = "failed"
		_ = AppendHop(hop)
		_ = client.AgentReportResult(ctx, s.Request, "failed", leaseFailedText(s.Reason))
	case s.Status == lease.StatusCancelled:
		// The server already has the cancel; nothing to report. A task whose text sits unsent in the input is the
		// owner's to clear.
		hop.Status = "cancelled"
		_ = AppendHop(hop)
		if !entered && l.PasteSent {
			t.rt.notify("Share2Us", "A prompt in your "+hop.Tool+" input was cancelled by its sender and was NOT submitted. You can clear it.")
		}
	case s.Status == lease.StatusWaiting:
		if s.Reason == "" {
			return // a new lease: the delivery already said it is waiting, and claims "running" before Enter
		}
		status, text := "running", ""
		switch s.Reason {
		case lease.ReasonNotConfirmed:
			// No Enter was confirmed: it may still be cancelled.
			status, text = "waiting", "Waiting: the text was typed into the open "+hop.Tool+" window but could not be confirmed, so Share2Us did not submit it and will not type it again. It runs if it is submitted there."
		case lease.ReasonInterrupted:
			text = "The turn in the " + hop.Tool + " window was interrupted before the agent reported this task; Share2Us waits for its report."
		default:
			text = "The " + hop.Tool + " window went idle without a report for this task; Share2Us reminded the agent once."
		}
		_ = client.AgentReportResult(ctx, s.Request, status, text)
	}
}

// leaseFailedText is a failed status's text for the sender.
func leaseFailedText(reason string) string {
	if reason == "" {
		return "The typed task did not finish."
	}
	return strings.ToUpper(reason[:1]) + reason[1:] + "."
}

// --- the daemon ops the window's hooks call ---

// leaseControl handles the hook ops that feed the machine, and the shared ops whose answer depends on it. ok=false
// leaves the op to the other handlers. Every op that changes a lease must come from a process inside the Claude
// session it names (the control token alone does not prove that).
func (rt *Runtime) leaseControl(req daemonctl.Request) (daemonctl.Response, bool) {
	t := rt.leases()
	callerPID := func(session string) int {
		if session == "" {
			return 0
		}
		return rt.channelCaller.sessionPID(req.PeerPID, session)
	}
	switch req.Op {
	case "lease-hook":
		session := req.Args["session"]
		if t.openIn(session) == 0 {
			// Nothing typed into this window is open: nothing to feed. Not OK, so a SessionEnd hook clears the exiting
			// process's leftover markers itself.
			return daemonctl.Response{OK: false}, true
		}
		if callerPID(session) <= 1 {
			return daemonctl.Response{Err: "caller is not in the claimed Claude session"}, true
		}
		id := req.Args["prompt_id"]
		switch req.Args["event"] {
		case "user-prompt-submit":
			t.userPrompt(session, id, req.Args["prompt"])
		case "stop":
			t.stop(session, id, req.Args["last_message"])
		case "interrupt":
			t.interrupt(session, id)
		case "session-end":
			t.sessionEnd(session)
		default:
			return daemonctl.Response{Err: "unknown lease event"}, true
		}
		return daemonctl.Response{OK: true}, true
	case "channel-report":
		id := req.Args["request_id"]
		l, ok := t.lease(id)
		if !ok {
			return daemonctl.Response{}, false // a channel request (or none): the hub answers
		}
		if pid := callerPID(l.Session); pid <= 1 || pid != l.PID {
			return daemonctl.Response{Err: "caller does not own this request"}, true
		}
		text := req.Args["result"]
		if strings.TrimSpace(text) == "" {
			return daemonctl.Response{OK: false}, true
		}
		// Scanned (cap plus margin) before the machine or its file holds it; a hit withholds it whole.
		return daemonctl.Response{OK: t.report(id, replyForSender(text))}, true
	case "channel-guarded":
		session := req.Args["session"]
		on, strict, holder := t.guarded(session)
		if !on {
			return daemonctl.Response{}, false
		}
		if id := req.Args["prompt_id"]; id != "" && callerPID(session) > 1 {
			t.preToolUse(session, id)
		}
		// The hub still drops its own dead requests and may hold a channel request beside the leases.
		resp, _ := rt.hub().channelControl(req, rt.channelCaller.sessionPID)
		if resp.OK {
			var h guardedAnswer
			if json.Unmarshal(resp.Data, &h) == nil {
				strict = strict || h.Strict
			}
		}
		return daemonctl.Response{OK: true, Data: marshalGuarded(guardedAnswer{Strict: strict, Request: holder.Request, Since: holder.Opened})}, true
	case "channel-denied":
		t.recordDenied(req.Args["session"], req.Args["what"], req.Args["approval"])
		return daemonctl.Response{}, false // the hub records it for its own requests too
	}
	return daemonctl.Response{}, false
}

// guardedAnswer is the "channel-guarded" answer's data.
type guardedAnswer struct {
	Strict  bool      `json:"strict"`
	Request string    `json:"request"`
	Channel bool      `json:"channel"`
	Since   time.Time `json:"since"`
}

func marshalGuarded(a guardedAnswer) json.RawMessage {
	b, _ := json.Marshal(a)
	return b
}

// releaseRequest ends a request holding a guard because its owner says it is finished (a channel request in the
// hub, or a typed lease).
func (rt *Runtime) releaseRequest(id string) bool {
	if rt.hub().Release(id) {
		return true
	}
	return rt.leases().release(id)
}

// requestHoldsGuard: a channel request or a typed lease still holds a session's guard.
func (rt *Runtime) requestHoldsGuard(id string) bool {
	return rt.hub().requestActive(id) || rt.leases().isOpen(id)
}

// allGuards lists every request holding a session's guard, oldest first.
func (rt *Runtime) allGuards() []GuardInfo {
	out := append(rt.hub().Guards(), rt.leases().guards()...)
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}
