// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
// A machine window is one Claude process in one session (leaseWin): a second process resumed into the same session
// id (`claude --resume` in another pane) is another window, so its hooks never settle or interrupt the first one's
// leases. The guard and the markers stay per session.
//
// Codex windows keep their own path (codex_live.go): the machine does not bind Codex turn ids yet (slice 3).

// leaseSweepEvery is how often open leases are swept: process liveness, a screen read (busy, dialog, input), the
// quiet and idle checks, deadlines, cancels and the stale release ask. A variable so tests can drive sweeps.
var leaseSweepEvery = 2 * time.Second

// pasteTaskMax bounds one lease paste end to end (paste, checks, rechecks, the running claim, Enter), well inside
// lease.PasteTimeout, so the machine never counts a paste still running as timed out and pumps another into the
// same pane. A variable so tests can shrink it.
var pasteTaskMax = lease.PasteTimeout / 2

// leaseSave writes the machine to disk; a variable so a test can make it slow.
var leaseSave = lease.Save

// typedDumpFailures: consecutive sweeps whose window pane cannot be found or read before its leases end (the old
// typed-stuck rule): a window nobody can see must not hold the owner's turns until the 24 h deadline.
var typedDumpFailures = 3

// leaseWin is the machine window of one Claude process in one session.
func leaseWin(session string, pid int) string { return session + "|" + strconv.Itoa(pid) }

// winSession is the session of a machine window.
func winSession(win string) string {
	if i := strings.LastIndexByte(win, '|'); i >= 0 {
		return win[:i]
	}
	return win
}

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
	// pasteNotTyped: nothing was typed (a deferred paste whose checks failed, or another paste runs in the pane).
	// The lease stays pending and is pasted later.
	pasteNotTyped
	// pasteRefused: nothing was typed and nothing can be: typed delivery was turned off for the session, or its
	// binding is gone (leaseDelivery.refused says which). The lease ends as not started.
	pasteRefused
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
	// paste types the task into the window (Enter included) and says how it went. deferred: the machine pumped it
	// later than the delivery that checked the window, so it re-checks the window first and types only into an
	// empty input (no draft is set aside then).
	paste func(ctx context.Context, deferred bool) pasteOutcome
	// entered: Share2Us pressed Enter on the task (the request was claimed "running"). Also recorded on the lease
	// (Entered), which survives a restart.
	entered bool
	// project: the project the session was bound to (recorded on the lease: a late follow-up from a resumed process
	// of the session must come from the same binding).
	project string
	// refund gives back the hourly typed-delivery slot this delivery reserved (nil when it took none). Called when
	// the lease ends without its text ever being typed.
	refund func()
	// refused: why a pasteRefused paste can never be typed. Set and read on the goroutine that ran the paste.
	refused string
	// approvalShowing / approvalSeen: Claude's approval dialog during the task (said to the sender, noted on done).
	approvalShowing, approvalSeen bool
	// continuation: the text continues a request whose task the owner unblocked by an approval (continueAfterApproval);
	// it may open a lease again for a request that ended here (lease.Manager.Continue).
	continuation bool
	// visible: the exact text typed (a cancel while it is queued clears it only when the input holds exactly this).
	visible string
	// queuedEnter: the paste pressed Enter with a turn running, so Claude queued the task behind it and no "running"
	// claim was made. Set and read on the goroutine that ran the paste (pasteDone turns it into runningDue).
	queuedEnter bool
	// runningDue: the task waits in Claude's queue; "running" is claimed when its turn starts (lease.ReasonTurnStarted).
	// Until then the sender may still cancel it. Under typedLeases.mu.
	runningDue bool
}

// typedLeases owns the lease machine for typed Claude windows. Events are applied under mu; effects run outside it,
// in order, on one worker (a paste a delivery starts runs on the delivering goroutine).
type typedLeases struct {
	rt   *Runtime
	mu   sync.Mutex
	m    *lease.Manager
	path string // the saved machine; "" keeps it in memory only

	dels      map[string]*leaseDelivery
	denied    map[string][]string
	awaiting  map[string][]string
	pasting   map[string]string    // session -> request whose paste (or reminder) runs now (no second one starts meanwhile)
	client    AgentClient          // the bridge's client: statuses of restored leases
	strict    bool                 // the bridge runs agents read-only (--agent-strict)
	held      []lease.SendStatus   // statuses with no client yet (restored before the bridge started): sent by setBridge
	unread    map[string]int       // window -> consecutive sweeps whose pane could not be found or read
	injecting map[string]bool      // requests a typed attempt is working on now (claimInject)
	goneAt    map[string]time.Time // request -> when its lease was first seen gone from the machine (forgetGone)

	// The machine is saved off the reply path: saveLocked marks it dirty and wakes the saver, which writes the
	// newest snapshot (coalesced). saveNow writes it at once (flush, shutdown, and around a paste: saveSync).
	// savedFP is the fingerprint of the last snapshot marked for saving: an event that changed nothing on disk (an
	// idle sweep) writes nothing.
	dirty   bool
	savedFP [sha256.Size]byte
	// persistOff: nothing is written to disk yet (no lease file, no guard markers). Run sets it before restoring and
	// clears it (enablePersist) only once this process holds the single-instance lock, so a second daemon that loses
	// the lock never rewrites the running one's files. What the restore would have written waits in
	// pendingMarks/pendingEffs.
	persistOff   bool
	badFile      bool // the lease file could not be loaded: it is moved aside (moveBadFile) before anything is saved
	pendingMarks []func()
	pendingEffs  []lease.Effect
	saveCh       chan struct{}
	saveMu       sync.Mutex
	evq          []func() // hook events, applied in order by one worker after the daemon has replied
	evBusy       bool
	netq         []func(context.Context) // calls to the server, in order, off the effect worker (postNet)
	netBusy      bool
	pastes       int // delivery pastes running on their own goroutines (deliver); flush waits for them

	// finals: each request's final status for the sender, kept to retry a failed send and to send it again when an
	// ended request is handed over again (lease_finals.go). finalsBusy: a retry pass runs (flush waits for it).
	finals     map[string]*finalRecord
	finalsBusy bool
	finalsMu   sync.Mutex // serializes writes of the finals file

	logf     func(string, ...any)
	lastPoll map[string]time.Time // request -> last cancel poll
	polling  map[string]bool      // request -> a cancel poll is queued or running (pollCancel)
	// detachedAt: when a restored lease was detached (no text here, never typed). It guards its window only for
	// detachedGuardMax after that: nothing of it can run there until the server hands it over again.
	detachedAt map[string]time.Time

	qmu     sync.Mutex
	qcond   *sync.Cond
	queue   []lease.Effect
	working bool
}

func newTypedLeases(rt *Runtime) *typedLeases {
	t := &typedLeases{
		rt: rt, m: lease.NewManager(time.Now), dels: map[string]*leaseDelivery{}, denied: map[string][]string{},
		awaiting: map[string][]string{}, pasting: map[string]string{}, lastPoll: map[string]time.Time{}, polling: map[string]bool{}, detachedAt: map[string]time.Time{},
		unread: map[string]int{}, injecting: map[string]bool{}, goneAt: map[string]time.Time{}, finals: map[string]*finalRecord{}, saveCh: make(chan struct{}, 1), logf: func(string, ...any) {},
	}
	t.qcond = sync.NewCond(&t.qmu)
	if p, err := typedLeasesPath(); err == nil {
		t.path = p
	}
	go t.saver()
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
	var held []lease.SendStatus
	if client != nil {
		t.client = client
		held, t.held = t.held, nil
	}
	t.strict = strict
	if logf != nil {
		t.logf = logf
	}
	t.mu.Unlock()
	effs := make([]lease.Effect, 0, len(held))
	for _, s := range held {
		effs = append(effs, s)
	}
	t.enqueue(effs...)
	t.kick()
	if client != nil {
		ctx := context.Background()
		if t.rt.life != nil {
			ctx = t.rt.life
		}
		t.kickFinals(ctx) // finals saved while there was no client go out now
	}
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

// saveLocked marks the machine changed, when what Save writes changed, and wakes the saver. The write itself is off
// the caller's path (a hook's reply must not wait for a disk sync); the guard's fail-closed part, the markers, is
// written synchronously, and so is the machine around a paste (saveSync).
//
// Change is told by a fingerprint of the snapshot, not a version counter: a counter needs every mutation in the
// machine to bump it, and one missed would leave a change off the disk; the fingerprint also sees changes that come
// with time alone (an ended id ageing out, a late follow-up no longer kept).
func (t *typedLeases) saveLocked() {
	if t.path == "" || t.persistOff || t.badFile {
		return
	}
	fp := t.snapshotFP()
	if !t.dirty && fp == t.savedFP {
		return // nothing Save writes changed (a failed write stays dirty and is tried again)
	}
	t.savedFP = fp
	t.dirty = true
	select {
	case t.saveCh <- struct{}{}:
	default: // a save is already due: it takes the newest snapshot
	}
}

// snapshotFP fingerprints what Save writes. Called under mu.
func (t *typedLeases) snapshotFP() [sha256.Size]byte {
	data, err := json.Marshal(t.m.Snapshot())
	if err != nil {
		return [sha256.Size]byte{} // cannot happen for these plain types
	}
	return sha256.Sum256(data)
}

// leaseAsyncSaves: the saver writes in the background (tests turn it off to stand for a daemon killed before its
// background save ran; only the synchronous saves then reach the disk).
var leaseAsyncSaves atomic.Bool

func init() { leaseAsyncSaves.Store(true) }

// saveSync writes the machine now, synced, when it changed. Called without mu, right before a paste runs (its lease
// is on disk as handed to Paste, so a crash mid-paste restores it as typed and unverified and it is never typed
// again) and right after its PasteResult (so a restart knows how the paste ended and whether Enter was pressed).
func (t *typedLeases) saveSync() { t.saveNow() }

// saver writes the machine whenever it changed (coalesced: one write for a burst of events).
func (t *typedLeases) saver() {
	for range t.saveCh {
		if leaseAsyncSaves.Load() {
			t.saveNow()
		}
	}
}

// saveNow writes the newest snapshot if the machine changed since the last write. Writes are serialized, and the
// snapshot is taken inside that, so an older snapshot never overwrites a newer one.
func (t *typedLeases) saveNow() {
	t.saveMu.Lock()
	defer t.saveMu.Unlock()
	t.mu.Lock()
	if !t.dirty || t.path == "" {
		t.mu.Unlock()
		return
	}
	t.dirty = false
	snap, path, logf := t.m.Snapshot(), t.path, t.logf
	t.mu.Unlock()
	if err := leaseSave(path, snap); err != nil {
		logf("agent-bridge: could not save the typed leases (a restart would lose their guard): %v", err)
		t.mu.Lock()
		t.dirty = true
		t.mu.Unlock()
	}
}

// post queues a hook event: the daemon replies to the hook at once and the worker applies it (caller check, secret
// scan, machine) in arrival order.
func (t *typedLeases) post(ev func()) {
	t.qmu.Lock()
	t.evq = append(t.evq, ev)
	start := !t.evBusy
	if start {
		t.evBusy = true
		t.rt.holding.Add(1)
	}
	t.qmu.Unlock()
	if start {
		go t.events()
	}
}

// statusSendTimeout bounds one network call the lease manager makes to the server for a status (a final status has
// its own, finalSendTimeout).
var statusSendTimeout = 15 * time.Second

// postNet queues a call to the server. Those run in order on a worker of their own, each bounded by
// statusSendTimeout, so a slow server never holds the effect worker that types pastes (a paste must finish inside
// lease.PasteTimeout).
func (t *typedLeases) postNet(call func(ctx context.Context)) {
	t.qmu.Lock()
	t.netq = append(t.netq, call)
	start := !t.netBusy
	if start {
		t.netBusy = true
		t.rt.holding.Add(1)
	}
	t.qmu.Unlock()
	if start {
		go t.netWork()
	}
}

func (t *typedLeases) netWork() {
	defer t.rt.holding.Add(-1)
	base := context.Background()
	if t.rt.life != nil {
		base = t.rt.life
	}
	for {
		t.qmu.Lock()
		if len(t.netq) == 0 {
			t.netBusy = false
			t.qcond.Broadcast()
			t.qmu.Unlock()
			return
		}
		call := t.netq[0]
		t.netq = t.netq[1:]
		t.qmu.Unlock()
		ctx, cancel := context.WithTimeout(base, statusSendTimeout)
		call(ctx)
		cancel()
	}
}

func (t *typedLeases) events() {
	defer t.rt.holding.Add(-1)
	for {
		t.qmu.Lock()
		if len(t.evq) == 0 {
			t.evBusy = false
			t.qcond.Broadcast()
			t.qmu.Unlock()
			return
		}
		ev := t.evq[0]
		t.evq = t.evq[1:]
		t.qmu.Unlock()
		ev()
	}
}

// --- queries ---

// openIn counts the open leases in a session (every process in it).
func (t *typedLeases) openIn(session string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	now := time.Now()
	for _, l := range t.m.Open() {
		if l.Session == session && t.holdsWindowLocked(l, now) {
			n++
		}
	}
	return n
}

// holdsWindowLocked: the open lease holds its session's window (the guard, channel deliveries, the hooks). A lease
// restored without its text and never typed stops holding it detachedGuardMax after the restore: nothing of it can
// run there until the server hands it over again. Called under mu.
func (t *typedLeases) holdsWindowLocked(l lease.Lease, now time.Time) bool {
	at, ok := t.detachedAt[l.Request]
	return !(ok && l.Detached && !l.PasteSent && now.Sub(at) >= detachedGuardMax)
}

// openInWin counts the open leases in one machine window (one process).
func (t *typedLeases) openInWin(win string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m.OpenIn(win)
}

// known: the machine has a lease for req (open or ended and kept).
func (t *typedLeases) known(req string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.m.Get(req)
	return ok
}

// holds: req's lease owns the request here (typed, or waiting for its turn to paste). A detached lease (restored
// with no text) does not: the server's next hand-over brings the text back to it.
// claimInject is the start of one typed attempt for req: held when a lease already owns it (nothing to do), claimed
// when this attempt may go on. Checked and claimed under one lock, so two attempts for the same request never run
// at once (the second sees held or busy). releaseInject ends a claim.
//
// A continuation (cont) is never held by an ended lease of its request (it opens it again); an open one holds it
// until it ends.
func (t *typedLeases) claimInject(req string, cont bool) (held, claimed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if l, ok := t.m.Get(req); ok && !l.Detached && l.State != lease.Ended && !cont {
		return true, false
	}
	if t.injecting[req] {
		return false, false
	}
	t.injecting[req] = true
	return false, true
}

func (t *typedLeases) releaseInject(req string) {
	t.mu.Lock()
	delete(t.injecting, req)
	t.mu.Unlock()
}

func (t *typedLeases) holds(req string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	l, ok := t.m.Get(req)
	return ok && !l.Detached && l.State != lease.Ended // an ended one is never typed again: see resendEnded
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
	now := time.Now()
	for _, l := range t.m.Open() {
		if l.Session != session || !t.holdsWindowLocked(l, now) {
			continue
		}
		if !on {
			holder = l
		}
		on = true
		strict = strict || t.strictLocked(l)
	}
	return on, strict, holder
}

// strictLocked: the lease runs under the read-only guard. Its own saved flag counts, so a restart never weakens it.
func (t *typedLeases) strictLocked(l lease.Lease) bool {
	if d := t.dels[l.Request]; d != nil && d.strict {
		return true
	}
	return l.Strict || t.strict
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

// turnOwner names the typed request whose task owns the session's running turn, for what that turn asks its owner
// (an approval, a consent, a suggested command, a refused tool use): the sender label, the "waiting on approval"
// status and the continuation after a late approval all follow it.
//
// With the hook's prompt id, only a turn provably the task's counts: the open lease that owns it (OwnedPromptID) or
// whose task began in it (BegunPromptID, a task queued in a busy window). Any other turn is "" (the owner's own, never
// credited to a remote task). Without a prompt id (a command run inside the session), it is the lease whose owned or
// begun turn is its window's running one. When a running turn is known and no lease proves it, it is the owner's:
// "". Only when no running turn is known at all is the session's only lease that is owned or begun taken.
func (t *typedLeases) turnOwner(session, promptID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	var running, proven []string
	turnKnown := false
	for _, l := range t.m.Open() {
		if l.Session != session || l.Detached || !t.holdsWindowLocked(l, now) {
			continue
		}
		if promptID != "" {
			if provesTurn(l, promptID) {
				return l.Request
			}
			continue
		}
		turn := t.m.Turn(l.Window)
		turnKnown = turnKnown || turn != ""
		if l.OwnedPromptID == "" && !l.Begun {
			continue
		}
		proven = append(proven, l.Request)
		if provesTurn(l, turn) {
			running = append(running, l.Request)
		}
	}
	switch {
	case len(running) == 1:
		return running[0]
	case !turnKnown && len(proven) == 1:
		return proven[0] // no running turn is known at all: the one task that ran here
	}
	return "" // a known running turn no lease proves (the owner's own), or more than one candidate
}

// provesTurn: the turn with prompt id id is provably l's task (owned by it, or the one its queued task began in).
func provesTurn(l lease.Lease, id string) bool {
	return id != "" && (l.OwnedPromptID == id || (l.Begun && l.BegunPromptID == id))
}

// recordDenied notes a tool use the guard refused, said to its sender, against the lease whose task provably owns the
// turn (provesTurn: owned, or begun in it), and no other: a refusal in the owner's own turn, or in a turn no lease
// owns, never reaches a remote sender.
func (t *typedLeases) recordDenied(win, promptID, what, approval string) {
	if promptID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.m.Open() {
		if l.Window != win || !provesTurn(l, promptID) {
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
	// deliverQueued: the lease owns the task but its paste waits its turn in the window (the machine pastes it
	// later, re-checking the window then); nothing was typed yet.
	deliverQueued
	// deliverDropped: nothing was typed and nothing will be here: a lease for it already exists in another process's
	// window (detached there, and not one this window may take over). The caller gives back what it took (draft,
	// slot, start record).
	deliverDropped
	// deliverEnded: the request already ended here (its final status was sent again). Nothing was typed; the caller
	// gives back the slot and the draft, but keeps the start record: the request did start here before.
	deliverEnded
	// deliverAlready: a lease already owns the request (another attempt typed or queued it). Nothing was typed by
	// this one; it gives back what it took (draft, slot) but leaves the request's start record to that lease.
	deliverAlready
	// deliverLater: a continuation whose request's lease is still open (or cancelled, or its paste in flight): nothing
	// was typed; it waits and is tried again.
	deliverLater
)

// deliver opens a lease for a task about to be typed into an open Claude window and types it at once (rows 1, 2:
// busy windows included, owner 2026-12-30). Every check that can refuse the paste has already passed; the marker is
// written before the lease exists, so the hook guards before any text can land. It returns once the lease exists:
// the paste runs on a goroutine of its own (the session's paste lock held until pasteDone), so a slow or uncertain
// paste never holds up the caller (the bridge's receive loop).
func (t *typedLeases) deliver(ctx context.Context, d *leaseDelivery, pid int, busy bool) deliverResult {
	session := d.req.TargetSessionID
	win := leaseWin(session, pid)
	start := int64(0)
	if st, ok := processStartTime(pid); ok {
		start = int64(st)
	}
	t.mu.Lock()
	if d.continuation {
		return t.deliverContinuation(ctx, d, win, pid, start, busy)
	}
	l, ok := t.m.Get(d.req.ID)
	// A detached lease (restored without its text, never pasted) in another process window of the same session and
	// project moves to this window: the session was resumed in a new Claude process, and nothing was ever typed.
	takeOver := ok && l.Detached && l.State == lease.Pending && !l.PasteSent
	rehome := takeOver && l.Window != win && l.Session == session && l.Project != "" && l.Project == d.project
	if ok && !(takeOver && (l.Window == win || rehome)) {
		t.mu.Unlock()
		if l.State == lease.Ended {
			t.resendEnded(ctx, d.req.ID) // handed over again: the server never heard its final
			return deliverEnded
		}
		if l.Detached {
			return deliverDropped // nothing typed here, and the lease that holds it is not this one to type
		}
		return deliverAlready // already a lease: never typed twice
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
	attached := false
	effs := t.applyLocked(func(m *lease.Manager) []lease.Effect {
		if l, ok := m.Get(d.req.ID); ok && l.Detached {
			// Restored without its text: the server handed it over again, so it is typed now (once), in this window.
			attached = true
			var effs []lease.Effect
			if l.Window != win {
				effs = m.Rehome(d.req.ID, win, pid, start)
			}
			return append(append(effs, m.Screen(win, busy, false)...), m.Attach(d.req.ID)...)
		}
		return m.Deliver(lease.Delivery{Request: d.req.ID, Session: session, Window: win, Agent: lease.Claude,
			PID: pid, ProcStart: start, Busy: busy, Strict: d.strict || t.strict, Project: d.project, Deadline: d.deadline})
	})
	if _, ok := t.m.Get(d.req.ID); !ok {
		// Ended recently (the machine never types an ended request again): no lease, so no marker either.
		delete(t.dels, d.req.ID)
		_ = EndTypedGuard(session, d.req.ID)
		t.mu.Unlock()
		t.resendEnded(ctx, d.req.ID)
		return deliverEnded
	}
	if attached {
		delete(t.detachedAt, d.req.ID) // attached again: it guards as any open lease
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
	return t.startDelivered(ctx, d, rest, mine)
}

// startDelivered finishes a delivery under mu (released here): the paste this delivery runs itself (mine) is marked
// started, the lease is saved, the other effects are queued and the paste starts on its own goroutine.
func (t *typedLeases) startDelivered(ctx context.Context, d *leaseDelivery, effs []lease.Effect, mine bool) deliverResult {
	session := d.req.TargetSessionID
	if mine {
		t.pasting[session] = d.req.ID
		if l, ok := t.m.Get(d.req.ID); ok {
			t.m.PasteStarted(d.req.ID, l.PasteGen) // runs now: PasteTimeout counts from here
		}
	}
	t.mu.Unlock()
	t.saveSync() // the new lease is on disk before any of its text can land
	t.enqueue(effs...)
	if !mine {
		return deliverQueued
	}
	t.qmu.Lock()
	t.pastes++
	t.qmu.Unlock()
	t.rt.holding.Add(1)
	base := context.WithoutCancel(ctx) // the caller returns now; the paste has its own bound
	if t.rt.life != nil {
		base = t.rt.life
	}
	go func() {
		defer t.rt.holding.Add(-1)
		pctx, cancel := context.WithTimeout(base, pasteTaskMax)
		out := d.paste(pctx, false)
		cancel()
		t.pasteDone(d.req.ID, session, out)
		t.qmu.Lock()
		t.pastes--
		t.qcond.Broadcast()
		t.qmu.Unlock()
	}()
	return deliverTaken
}

// contState says whether a continuation of a request may be typed now (continuationState).
type contState int

const (
	contReady contState = iota // nothing of the request is open here: type it
	contLater                  // its lease is still open, its paste in flight, or its final still being sent: wait
	contEnded                  // it can never be typed here: cancelled, past its deadline, or in another session
)

// continuationState checks, before any screen or draft work, whether a continuation of req may be typed into session.
func (t *typedLeases) continuationState(req, session string) (contState, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.continuationStateLocked(req, session)
}

func (t *typedLeases) continuationStateLocked(req, session string) (contState, string) {
	l, ok := t.m.Get(req)
	if !ok {
		return contReady, ""
	}
	switch {
	case l.Session != session:
		return contEnded, "its task ran in another session"
	case l.Final != lease.FinalNone || l.FinalStatus == lease.StatusCancelled:
		return contEnded, "its task was cancelled or ran past its deadline"
	case l.State != lease.Ended || l.PasteInFlight:
		return contLater, "the task it continues is still open in that window"
	}
	r := t.finals[req]
	if l.FinalSent && r == nil {
		return contLater, "the task it continues is still sending its final status"
	}
	if r != nil && !r.Sent {
		t.qmu.Lock()
		busy := t.finalsBusy
		t.qmu.Unlock()
		if busy {
			return contLater, "the task it continues is still sending its final status"
		}
	}
	return contReady, ""
}

// deliverContinuation is deliver for a continuation (d.continuation), called under mu (released here). An ended lease
// of the request opens again in this window (lease.Manager.Continue); an open one makes it wait (deliverLater); one
// that can never continue here ends the wait (deliverDropped).
//
// Reopening drops the request's earlier final and late follow-up records, sent or not: an unsent one must never reach
// the server now (the owner's approval reopened the request, and a stale done or failed would close it before the
// continuation ran); the continuation's own final is the request's real one. Dropping (rather than waiting for them to
// be sent) is the choice that cannot close the request early.
func (t *typedLeases) deliverContinuation(ctx context.Context, d *leaseDelivery, win string, pid int, start int64, busy bool) deliverResult {
	session := d.req.TargetSessionID
	switch st, _ := t.continuationStateLocked(d.req.ID, session); st {
	case contEnded:
		t.mu.Unlock()
		return deliverDropped
	case contLater:
		t.mu.Unlock()
		return deliverLater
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
		return deliverRefused
	}
	prev, hadPrev := t.dels[d.req.ID]
	t.dels[d.req.ID] = d
	opened := false
	effs := t.applyLocked(func(m *lease.Manager) []lease.Effect {
		effs, ok := m.Continue(lease.Delivery{Request: d.req.ID, Session: session, Window: win, Agent: lease.Claude,
			PID: pid, ProcStart: start, Busy: busy, Strict: d.strict || t.strict, Project: d.project, Deadline: d.deadline})
		opened = ok
		return effs
	})
	if !opened {
		if hadPrev {
			t.dels[d.req.ID] = prev
		} else {
			delete(t.dels, d.req.ID)
		}
		_ = EndTypedGuard(session, d.req.ID)
		t.mu.Unlock()
		return deliverLater
	}
	delete(t.detachedAt, d.req.ID)
	delete(t.denied, d.req.ID)
	delete(t.awaiting, d.req.ID)
	delete(t.finals, finalKey(d.req.ID, false)) // see above: never sent after the reopen
	delete(t.finals, finalKey(d.req.ID, true))
	defer t.saveFinals()
	var mine bool
	rest := effs[:0:0]
	for _, e := range effs {
		if p, ok := e.(lease.Paste); ok && p.Request == d.req.ID {
			mine = true
			continue
		}
		rest = append(rest, e)
	}
	return t.startDelivered(ctx, d, rest, mine)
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
		d.runningDue = d.queuedEnter // queued behind a running turn: "running" is claimed when its turn starts
	}
	why := ""
	if d := t.dels[req]; d != nil {
		why = d.refused
	}
	effs := t.applyLocked(func(m *lease.Manager) []lease.Effect {
		var effs []lease.Effect
		if out == pasteNotTyped {
			return m.PasteSkipped(req)
		}
		if out == pasteRefused {
			return m.Abandon(req, why)
		}
		if out == pasteCancelled {
			effs = append(effs, m.Cancel(req)...)
		}
		// Only what is known: Enter pressed on the confirmed text, or a cancel before Enter. An unconfirmed paste (an
		// Enter that errored may still have landed; the owner may have pressed it) stays unknown.
		if out == pasteConfirmed || out == pasteCancelled {
			m.MarkEntered(req, out == pasteConfirmed)
		}
		return append(effs, m.PasteResult(req, out == pasteConfirmed)...)
	})
	// Nothing was typed and the lease ended on it (cancelled or past its deadline while the paste was handed off):
	// the hourly slot it took goes back. (A pending lease that ends here is refunded by its failed status.)
	var refund func()
	if out == pasteNotTyped || out == pasteRefused {
		if l, ok := t.m.Get(req); (!ok || l.State == lease.Ended) && !l.PasteSent {
			if d := t.dels[req]; d != nil {
				refund = d.refund
			}
		}
	}
	t.mu.Unlock()
	if refund != nil {
		refund()
	}
	t.saveSync() // how the paste ended is on disk before anything else runs
	t.enqueue(effs...)
}

// userPrompt: UserPromptSubmit in a window (rows 5, 6). win is the caller's own process window.
func (t *typedLeases) userPrompt(win, promptID, prompt string) {
	if t.openInWin(win) == 0 {
		return
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.UserPromptSubmit(win, promptID, prompt, false) })
}

// hookEvent applies one window hook in the event worker, after the reply. callerPID was bound on the reply path
// (hookCaller): the caller's ancestry is captured there, while the short-lived hook process still exists, and resolved
// from the last discovery when that is fresh. The event touches only that Claude process's window.
func (t *typedLeases) hookEvent(session string, callerPID func() int, apply func(win string)) {
	t.post(func() {
		win, ok := t.callerWindow(session, callerPID())
		if !ok {
			t.logf("agent-bridge: ignored a hook for session %s from a process outside its Claude session", session)
			return
		}
		apply(win)
	})
}

// preToolUse: PreToolUse in a window (rows 7, 8).
func (t *typedLeases) preToolUse(win, promptID string) {
	if t.openInWin(win) == 0 {
		return
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.PreToolUse(win, promptID) })
}

// stop: a Stop hook (rows 12 to 16). The turn's last message leaves the device only through the secret scan, done
// here before the machine (or its file) ever holds it.
func (t *typedLeases) stop(win, promptID, lastMessage string) {
	if t.openInWin(win) == 0 {
		return
	}
	scanned := ""
	if strings.TrimSpace(lastMessage) != "" {
		scanned = replyForSender(lastMessage)
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Stop(win, promptID, scanned) })
}

// interrupt: an Interrupt hook (rows 20 to 22).
func (t *typedLeases) interrupt(win, promptID string) {
	if t.openInWin(win) == 0 {
		return
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Interrupt(win, promptID) })
}

// sessionEnd: a SessionEnd hook only triggers a liveness check (row 23).
func (t *typedLeases) sessionEnd(win string) {
	if t.openInWin(win) == 0 {
		return
	}
	t.fire(func(m *lease.Manager) []lease.Effect { return m.SessionEnd(win) })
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

// reportRaw queues a report the daemon has not scanned yet: the scan (cap plus margin, a hit withholds it whole) runs
// in the event worker, before the machine or its file holds the text.
func (t *typedLeases) reportRaw(req, text string) bool {
	if !t.known(req) {
		return false
	}
	t.post(func() { t.report(req, replyForSender(text)) })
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
	t.kickFinals(ctx) // finals the server did not take, when their retry is due
	t.mu.Lock()
	open := t.m.Open()
	t.mu.Unlock()
	if len(open) == 0 {
		t.fire(func(m *lease.Manager) []lease.Effect { m.Prune(); return m.Stale() })
		return
	}
	// Typed tasks are open, so their windows' hooks will call: keep the Claude process discovery fresh, so those
	// hooks' callers are resolved before the reply.
	t.rt.channelCaller.warm()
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
		// Failed by an unreadable window but lingering (it may run from Claude's queue): only its deadline remains.
		lingered := l.State == lease.Lingering && l.FinalSent && l.Final == lease.FinalNone
		if (l.FinalSent || l.Final != lease.FinalNone) && !lingered {
			continue
		}
		t.mu.Lock()
		d := t.dels[l.Request]
		// The request's own deadline, saved on the lease (so it survives a restart, detached leases included), or the
		// delivery's (the same one while this daemon holds it): the earlier of the two. The lease's opening plus
		// injectHoldMax only when neither is known (a lease saved before its deadline was recorded).
		deadline := l.Deadline
		if d != nil && !d.deadline.IsZero() && (deadline.IsZero() || d.deadline.Before(deadline)) {
			deadline = d.deadline
		}
		if deadline.IsZero() {
			deadline = l.Opened.Add(injectHoldMax)
		}
		client := t.client
		if d != nil && d.client != nil {
			client = d.client
		}
		poll := now.Sub(t.lastPoll[l.Request]) >= time.Duration(cancelPoll.Load()) && !t.polling[l.Request]
		if poll {
			t.lastPoll[l.Request] = now
		}
		t.mu.Unlock()
		req := l.Request
		if lingered {
			if now.After(deadline) {
				t.fire(func(m *lease.Manager) []lease.Effect { return m.Expire(req) })
			}
			continue
		}
		if now.After(deadline) {
			t.fire(func(m *lease.Manager) []lease.Effect { return m.Deadline(req) })
			continue
		}
		if poll && client != nil {
			t.pollCancel(client, req)
		}
	}
	t.fire(func(m *lease.Manager) []lease.Effect { m.Prune(); return m.Stale() })
	t.forgetGone(now)
}

// pollCancel asks the server whether the sender cancelled req, on the net worker (bounded by statusSendTimeout), so
// a server that does not answer never stalls the sweep. One poll per request at a time.
func (t *typedLeases) pollCancel(client AgentClient, req string) {
	t.mu.Lock()
	t.polling[req] = true
	t.mu.Unlock()
	t.postNet(func(ctx context.Context) {
		cancelled := cancelledBySender(ctx, client, req)
		t.mu.Lock()
		delete(t.polling, req)
		t.mu.Unlock()
		if cancelled {
			t.fire(func(m *lease.Manager) []lease.Effect { return m.Cancel(req) })
		}
	})
}

// detachedGuardMax bounds how long a restored, detached, never-typed lease keeps its window guarded (guarded).
var detachedGuardMax = 2 * time.Minute

// leaseDeliveryKeep: how long a delivery's runtime record outlives its lease in the machine. Its final status may
// still be queued for the effect worker, which needs the record (the sender's client, the hop details, the slot to
// give back).
const leaseDeliveryKeep = time.Minute

// forgetGone drops the runtime records of requests the machine no longer holds, once they have been gone for
// leaseDeliveryKeep.
func (t *typedLeases) forgetGone(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for req := range t.dels {
		if _, ok := t.m.Get(req); ok {
			delete(t.goneAt, req)
			continue
		}
		since, seen := t.goneAt[req]
		if !seen {
			t.goneAt[req] = now
			continue
		}
		if now.Sub(since) >= leaseDeliveryKeep {
			delete(t.dels, req)
			delete(t.denied, req)
			delete(t.awaiting, req)
			delete(t.lastPoll, req)
			delete(t.goneAt, req)
			delete(t.detachedAt, req)
		}
	}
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
	session := open[0].Session
	z := t.rt.paneDriver()
	pane, err := t.rt.leaseWindowPane(ctx, session, pid)
	screen := ""
	if err == nil {
		screen, err = z.Dump(ctx, pane.Session, pane.Pane)
	}
	if err != nil {
		// One failed read is never proof (invariant 6), but a window that cannot be found or read sweep after sweep
		// while its process lives is a window nobody can see: its leases end with that reason.
		t.mu.Lock()
		t.unread[win]++
		gone := t.unread[win] >= typedDumpFailures
		if gone {
			delete(t.unread, win)
		}
		t.mu.Unlock()
		if gone {
			t.logf("agent-bridge: the window of session %s could not be read %d times in a row (%v)", session, typedDumpFailures, err)
			effs := t.apply(func(m *lease.Manager) []lease.Effect { return m.Unreadable(win) })
			for _, e := range effs {
				// A task whose text was typed ended because nobody can see the window: it may still sit there and run.
				if st, ok := e.(lease.SendStatus); ok && st.Reason == lease.ReasonWindowUnreadable && st.PasteSent {
					t.logf("agent-bridge: gave up on typed request %s: the window of session %s could not be read", st.Request, session)
					t.rt.notify("Share2Us", "Share2Us gave up on a task typed into your Claude window: it could not read that window for a long time. The task may still be there and run; you can remove it.")
				}
			}
			t.enqueue(effs...)
		}
		return
	}
	t.mu.Lock()
	delete(t.unread, win)
	t.mu.Unlock()
	st := parseClaudeScreen(screen)
	busy := windowBusy(screen)
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Screen(win, busy, st.Dialog) })
	t.watchApprovals(ctx, win, st.Dialog)
	if busy || st.Dialog || !claudeUIReady(screen) {
		return
	}
	// The sweep never types into the window: no suggestion probe here (a key every sweep would land in the owner's
	// typing). A text already known to be Claude's suggestion counts as empty. So does a stable text the probe has not
	// judged yet, when a lease may be reminded and the text names none of the window's tasks: the reminder may then
	// be due, and typeReminder probes it (once, right before typing) and types nothing into a draft.
	input := ""
	if st.InputEmpty {
		t.rt.forgetSuggestion(session) // an empty input: whatever was remembered about it is void
	} else if !t.rt.inputIsSuggestion(ctx, z, pane, session, screen, false, false) &&
		!(t.mayRemind(win) && t.rt.suggestionCandidate(session, screen) && !t.namesALease(win, st.Input)) {
		input = st.Input
	}
	folded := foldedClaudePaste.MatchString(strings.TrimSpace(input))
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Quiet(win) })
	t.fire(func(m *lease.Manager) []lease.Effect { return m.Idle(win, input, folded) })
}

// namesALease: text mentions the request id of an open lease in the window (its task text, or its reminder).
func (t *typedLeases) namesALease(win, text string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.m.Open() {
		if l.Window == win && strings.Contains(text, l.Request) {
			return true
		}
	}
	return false
}

// mayRemind: some open lease in the window could get its reminder at the next idle (unreported, typed, never
// reminded). Only then may an unjudged stable text be taken for a suggestion (typeReminder probes it).
func (t *typedLeases) mayRemind(win string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.m.Open() {
		if l.Window == win && l.Remindable() { // never one that may not have been submitted (it gets no reminder)
			return true
		}
	}
	return false
}

// windowBusy: the screen shows a running turn, or prompts queued behind one. The sweep and a delivery read a window
// the same way: a busy window's paste can never own a turn (it may be the owner's queued one).
func windowBusy(screen string) bool {
	return parseClaudeScreen(screen).Busy || turnRunning(screen) || queuedPrompts(screen)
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

// watchApprovals tells the sender of the task that owns the window's running turn (its proven prompt id) when
// Claude shows (and stops showing) its approval dialog, so a blocked task does not read as stuck or plainly done. A
// dialog in any other turn (the owner's own, or one no lease owns) is never told to a remote sender.
func (t *typedLeases) watchApprovals(ctx context.Context, win string, dialog bool) {
	type note struct {
		client AgentClient
		req    clicore.AgentRequest
		text   string
	}
	var notes []note
	t.mu.Lock()
	turn := t.m.Turn(win)
	for _, l := range t.m.Open() {
		d := t.dels[l.Request]
		if l.Window != win || d == nil || !d.entered || l.FinalSent {
			continue
		}
		if dialog && !d.approvalShowing && (turn == "" || l.OwnedPromptID != turn) {
			continue // not this task's turn: the dialog is not its sender's business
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
			t.postNet(func(ctx context.Context) { _ = n.client.AgentReportResult(ctx, n.req.ID, "running", n.text) })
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
	t.loadFinals() // finals not yet taken by the server are sent once the bridge has its client
	snap, err := lease.Load(t.path)
	if err != nil {
		// Never overwritten: the file (corrupt, or written by another version) is moved aside first, and nothing is
		// saved until it is. The session markers on disk keep guarding until the normal orphan rules judge them with
		// this daemon up.
		t.logf("agent-bridge: could not read the saved typed leases: %v", err)
		t.mu.Lock()
		t.badFile = true
		off := t.persistOff
		t.mu.Unlock()
		if !off {
			t.moveBadFile()
		}
		return 0
	}
	t.mu.Lock()
	effs := t.m.Restore(snap, func(l lease.Lease) bool { return leaseProcessAlive(l.PID, l.ProcStart) })
	n := 0
	var marks []func()
	for _, l := range t.m.Open() {
		marks = append(marks, func() {
			if err := AddTypedGuard(l.Session, l.Request, l.PID); err != nil {
				t.logf("agent-bridge: could not restore the guard marker of request %s: %v", l.Request, err)
			}
		})
		// Its text was never typed and is not kept on disk: it waits for the server's next hand-over (or its
		// deadline, which ends it as not started).
		if l.State == lease.Pending && !l.PasteSent {
			effs = append(effs, t.m.Detach(l.Request)...)
			t.detachedAt[l.Request] = time.Now()
		}
		n++
	}
	for _, l := range snap.Leases {
		if got, ok := t.m.Get(l.Request); !ok || got.State == lease.Ended {
			marks = append(marks, func() { _ = EndTypedGuard(l.Session, l.Request) })
		}
	}
	if t.persistOff {
		// Memory only: written by enablePersist once this process holds the lock.
		t.pendingMarks = append(t.pendingMarks, marks...)
		t.pendingEffs = append(t.pendingEffs, effs...)
		t.mu.Unlock()
		return n
	}
	for _, mark := range marks {
		mark()
	}
	t.saveLocked()
	t.mu.Unlock()
	t.enqueue(effs...)
	return n
}

// moveBadFile renames a lease file that could not be loaded to typed-leases.json.bad-<time> and logs it; saving
// starts only once it is out of the way. If it cannot be moved, nothing is saved this run (the file is never
// overwritten).
func (t *typedLeases) moveBadFile() {
	t.mu.Lock()
	path := t.path
	t.mu.Unlock()
	aside := path + ".bad-" + time.Now().UTC().Format("20060102T150405Z")
	if err := os.Rename(path, aside); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.logf("agent-bridge: could not move the unreadable typed-lease file aside (%v); typed leases are not saved this run", err)
		return
	}
	t.logf("agent-bridge: the unreadable typed-lease file was moved to %s; its tasks' markers keep guarding until they are judged orphaned", aside)
	t.mu.Lock()
	t.badFile = false
	t.dirty = true
	t.saveLocked()
	t.mu.Unlock()
}

// holdPersist keeps everything in memory (no lease file, no guard markers) until enablePersist. Run calls it before
// restoring, while another daemon may still hold the lock.
func (t *typedLeases) holdPersist() {
	t.mu.Lock()
	t.persistOff = true
	t.mu.Unlock()
}

// enablePersist starts writing: the restored leases' guard markers, the lease file, and the restore's effects. Run
// calls it once daemonctl.Listen succeeded (this process holds the single-instance lock).
func (t *typedLeases) enablePersist() {
	t.mu.Lock()
	if !t.persistOff {
		t.mu.Unlock()
		return
	}
	t.persistOff = false
	if t.badFile {
		t.mu.Unlock()
		t.moveBadFile()
		t.mu.Lock()
	}
	marks, effs := t.pendingMarks, t.pendingEffs
	t.pendingMarks, t.pendingEffs = nil, nil
	for _, mark := range marks {
		mark()
	}
	t.dirty = true // the restore's result is written once, whatever the fingerprint says
	t.saveLocked()
	t.mu.Unlock()
	t.enqueue(effs...)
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
	for t.working || len(t.queue) > 0 || t.evBusy || len(t.evq) > 0 || t.finalsBusy || t.netBusy || len(t.netq) > 0 || t.pastes > 0 {
		t.qcond.Wait()
	}
	t.qmu.Unlock()
	t.saveNow()
}

func (t *typedLeases) exec(ctx context.Context, e lease.Effect) {
	switch e := e.(type) {
	case lease.SendStatus:
		// Off this worker: a slow server must not delay a paste. Statuses keep their order on the net worker, and
		// one that follows a reminder is queued only after the reminder ran (ReminderFailed already applied).
		t.postNet(func(ctx context.Context) { t.sendStatus(ctx, e) })
	case lease.Paste:
		session := winSession(e.Window)
		t.mu.Lock()
		if l, ok := t.m.Get(e.Request); !ok || !l.PasteInFlight || l.PasteGen != e.Gen {
			// Stale: the paste timed out, was cancelled or abandoned, or a newer Paste replaced it while this one
			// waited in the queue. Nothing is typed for it.
			t.mu.Unlock()
			t.logf("agent-bridge: skipped a stale paste of %s", e.Request)
			return
		}
		d := t.dels[e.Request]
		other := t.pasting[session]
		run := d != nil && d.paste != nil && (other == "" || other == e.Request)
		if run {
			t.pasting[session] = e.Request
			// It may have waited behind other windows' pastes on this worker: its PasteTimeout starts only now.
			t.m.PasteStarted(e.Request, e.Gen)
		}
		t.mu.Unlock()
		if !run {
			// Nothing is typed: another paste runs in this pane, or there is no text here. Never counted as typed.
			if d == nil || d.paste == nil {
				t.logf("agent-bridge: request %s has no text to type here; it waits for the server to hand it over again", e.Request)
				t.fire(func(m *lease.Manager) []lease.Effect {
					return append(m.PasteSkipped(e.Request), m.Detach(e.Request)...)
				})
			} else {
				t.pasteDone(e.Request, session, pasteNotTyped)
			}
			return
		}
		t.saveSync() // handed to Paste, on disk, before any of its text can land
		pctx, cancel := context.WithTimeout(ctx, pasteTaskMax)
		out := d.paste(pctx, true)
		cancel()
		t.pasteDone(e.Request, session, out)
	case lease.TypeText:
		t.typeReminder(ctx, e)
	case lease.PressEsc:
		t.pressEsc(ctx, e)
	case lease.CheckLiveness:
		if !leaseProcessAlive(e.PID, e.ProcStart) {
			t.fire(func(m *lease.Manager) []lease.Effect { return m.ProcessGone(e.Window, e.PID, e.ProcStart) })
		}
	case lease.AskRelease:
		t.postNet(func(ctx context.Context) { t.askRelease(ctx, e) })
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

// reminderLock prefixes the session paste lock (typedLeases.pasting) while Share2Us types something other than a
// task into the window (a reminder, or clears a cancelled queued task): no task paste starts meanwhile.
const reminderLock = "\x00typing:"

// typeReminder types the one reminder for an unreported lease (row 17) into the empty input and submits it. It holds
// the session's paste lock throughout (a task's paste never runs into it; a delivery meanwhile is busy), and fails
// when another paste holds it. The window is read again first: it must show Claude's input, empty, with no dialog and
// no running turn. When nothing was typed the machine is told (ReminderFailed), so the lease is not counted as
// reminded.
func (t *typedLeases) typeReminder(ctx context.Context, e lease.TypeText) {
	failed := func(why string, args ...any) {
		t.logf("agent-bridge: report reminder for %s not typed: "+why, append([]any{e.Request}, args...)...)
		t.fire(func(m *lease.Manager) []lease.Effect { return m.ReminderFailed(e.Request) })
	}
	session := winSession(e.Window)
	key := reminderLock + e.Request
	t.mu.Lock()
	if t.pasting[session] != "" {
		t.mu.Unlock()
		failed("another paste runs in the window")
		return
	}
	t.pasting[session] = key
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		if t.pasting[session] == key {
			delete(t.pasting, session)
		}
		t.mu.Unlock()
	}()
	pid := t.windowPID(e.Window)
	pane, err := t.rt.leaseWindowPane(ctx, winSession(e.Window), pid)
	if err != nil {
		failed("%v", err)
		return
	}
	z := t.rt.paneDriver()
	text, safe := safeTerminalText(e.Text)
	if !safe {
		failed("unsafe text")
		return
	}
	screen, err := z.Dump(ctx, pane.Session, pane.Pane)
	if err != nil {
		failed("%v", err)
		return
	}
	st := parseClaudeScreen(screen)
	empty := pasteableInput(screen) ||
		(claudeUIReady(screen) && !st.Dialog && t.rt.inputIsSuggestion(ctx, z, pane, winSession(e.Window), screen, true, true))
	if !empty || st.Busy || turnRunning(screen) || queuedPrompts(screen) {
		failed("the window is not idle with an empty input")
		return
	}
	// zellij can report an error for a paste that still lands, so an error alone decides nothing: the input does.
	perr := z.Paste(ctx, pane.Session, pane.Pane, text)
	if waitForPastedClaudeInput(ctx, z, pane, text) {
		_ = z.Enter(ctx, pane.Session, pane.Pane)
		return
	}
	// Not confirmed: Enter is not pressed and the reminder is not counted (ReminderFailed). Text that landed is
	// cleared only when the input holds exactly the reminder (provably ours, never an owner draft); when it may
	// still sit there, the owner is told.
	why := "it did not show in the input"
	if perr != nil {
		why = perr.Error()
	}
	after, derr := z.Dump(ctx, pane.Session, pane.Pane)
	switch {
	case derr == nil && pasteableInput(after):
		failed("%s; nothing landed", why)
	case derr == nil && ourInputExactly(after, text, false) && clearClaudeInput(ctx, z, pane):
		failed("%s; the reminder was cleared from the input", why)
	default:
		failed("%s; it may be left in the input", why)
		t.rt.notify("Share2Us", "A Share2Us report reminder may be left unsent in your Claude input. You can clear it.")
	}
}

// pressEsc presses Escape once in the window (row 36: a cancelled task that owns the window's running turn). The
// machine decided it when the cancel came; by the time the effect runs that turn may have ended and the owner's own
// one begun. So the key goes only into the lease's own pane, and only while, at the moment of the key: the window's
// running turn is still the lease's proven one, it is the window's only open lease, no paste runs or waits in the
// session (its paste lock is held through the key, so none starts), and a fresh read of the pane shows a turn
// running. There is no session-level fallback: when the pane cannot be resolved or read, or nothing confirms the
// turn, no Esc is pressed and the owner is told the task may still be running.
func (t *typedLeases) pressEsc(ctx context.Context, e lease.PressEsc) {
	session := winSession(e.Window)
	key := reminderLock + e.Request
	t.mu.Lock()
	free := t.pasting[session] == ""
	if free {
		t.pasting[session] = key
	}
	t.mu.Unlock()
	if free {
		defer func() {
			t.mu.Lock()
			if t.pasting[session] == key {
				delete(t.pasting, session)
			}
			t.mu.Unlock()
		}()
	}
	// alone: "" when the Esc may go now; otherwise why not. ownsTurn false: its turn is over (nothing to stop).
	alone := func() (why string, ownsTurn bool) {
		t.mu.Lock()
		defer t.mu.Unlock()
		l, ok := t.m.Get(e.Request)
		if !ok || l.State == lease.Ended || l.OwnedPromptID == "" || t.m.Turn(e.Window) != l.OwnedPromptID {
			return "its turn is over", false
		}
		if t.m.OpenIn(e.Window) != 1 {
			return "other tasks are open in its window", true
		}
		for _, o := range t.m.Open() {
			if o.Session == session && (o.PasteInFlight || (o.State == lease.Pending && !o.PasteSent)) {
				return "a paste runs or waits in the session", true // the Esc could land in it
			}
		}
		return "", true
	}
	mayStillRun := func(why string) {
		t.logf("agent-bridge: cancelled request %s: no Esc in session %s (%s)", e.Request, session, why)
		t.rt.notify("Share2Us", "A task in your Claude window was cancelled by its sender, but Share2Us could not safely stop it. It may still be running; stop it yourself if it should not finish.")
	}
	check := func() bool {
		why, owns := alone()
		if why == "" && !free {
			why = "a paste runs in the session"
		}
		switch {
		case why == "":
			return true
		case owns:
			mayStillRun(why)
		default:
			t.logf("agent-bridge: cancelled request %s: %s in session %s; no Esc", e.Request, why, session)
		}
		return false
	}
	if !check() {
		return
	}
	pane, err := t.rt.leaseWindowPane(ctx, session, t.windowPID(e.Window))
	if err != nil {
		mayStillRun("its pane could not be found")
		return
	}
	z := t.rt.paneDriver()
	screen, derr := z.Dump(ctx, pane.Session, pane.Pane)
	if derr != nil || !(parseClaudeScreen(screen).Busy || turnRunning(screen)) {
		mayStillRun("no running turn shows in its pane")
		return
	}
	if !check() {
		return
	}
	if !agentPaneLive(ctx, z, pane.Session, pane.Pane) || z.Key(ctx, pane.Session, pane.Pane, "Esc") != nil {
		mayStillRun("the key could not be sent to its pane")
		return
	}
	t.logf("agent-bridge: interrupted cancelled request %s in session %s", e.Request, session)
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
	// The lease facts come from the status (stamped when it was created): the lease may be pruned by now. Only the
	// reminder's outcome is read live, since a reminder that could not be typed (ReminderFailed) clears it after.
	reminded, enter, pasteSent := s.Reminded, s.Entered, s.PasteSent
	if l, ok := t.m.Get(s.Request); ok {
		// Live where the lease still exists: a paste handed off when the cancel came may have been skipped since.
		reminded, enter, pasteSent = l.Reminded, l.Entered, l.PasteSent
	}
	// A task queued behind a running turn: its turn starting claims "running" (once); a cancel before that is a
	// cancel of text that was submitted but never started.
	runningDue := false
	if d != nil && (s.Reason == lease.ReasonTurnStarted || s.Status == lease.StatusCancelled) {
		runningDue, d.runningDue = d.runningDue, false
	}
	denied, awaiting := t.denied[s.Request], t.awaiting[s.Request]
	if d != nil && d.entered {
		enter = lease.EnterYes // this daemon pressed Enter on the confirmed text (otherwise the lease's record holds)
	}
	approvals := d != nil && d.approvalSeen
	t.mu.Unlock()
	if d != nil && d.client != nil {
		client = d.client
	}
	if client == nil && s.Status == lease.StatusWaiting && !s.LateFollowUp {
		// Restored before the bridge started: kept until setBridge brings the client (the machine already counts
		// it as sent, so it must not be lost). A final status (done, failed, a late follow-up) is not held here: it
		// goes to the finals outbox below, saved unsent, so a daemon that stops before the bridge starts still sends
		// it after the next start. A cancel sends nothing.
		t.mu.Lock()
		t.held = append(t.held, s)
		t.mu.Unlock()
		t.logf("agent-bridge: the %s status of %s waits for the connection to the server", s.Status, s.Request)
		return
	}
	hop := HopRecord{Time: time.Now().UTC(), RequestID: s.Request, Tool: "claude", Target: s.Session, RanIn: s.Session, Mode: "typed"}
	if d != nil {
		hop.Tool, hop.From, hop.Prompt = d.req.Tool, d.req.SenderDeviceID, d.shown
		if d.waited > 0 {
			hop.Waited = d.waited.Round(time.Second).String()
		}
	}
	switch {
	case s.LateFollowUp:
		text := "(Share2Us: this answer " + s.Reason + ".)\n\n" + s.Text
		t.sendFinal(ctx, client, s.Request, "done", capReply(text), true)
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
		t.sendFinal(ctx, client, s.Request, "done", out, false)
	case s.Status == lease.StatusFailed:
		if (!s.PasteSent || s.Reason == lease.ReasonNotSubmitted) && d != nil && d.refund != nil {
			d.refund() // never typed or never submitted (deadline, typed delivery turned off, text cleared): slot back
		}
		hop.Status = "failed"
		_ = AppendHop(hop)
		t.sendFinal(ctx, client, s.Request, "failed", leaseFailedText(s.Reason), false)
	case s.Status == lease.StatusCancelled:
		// The server already has the cancel; nothing to report. A task whose text sits unsent in the input is the
		// owner's to clear.
		hop.Status = "cancelled"
		_ = AppendHop(hop)
		if !pasteSent && d != nil && d.refund != nil {
			d.refund() // cancelled before its text was ever typed
		}
		if enter == lease.EnterNo && pasteSent { // unknown (a paste a crash cut off): nothing is claimed
			t.rt.notify("Share2Us", "A prompt in your "+hop.Tool+" input was cancelled by its sender and was NOT submitted. You can clear it.")
		}
		switch {
		case runningDue && d != nil:
			t.cancelQueued(ctx, s, d, hop.Tool)
		case enter == lease.EnterYes && pasteSent && !s.Begun && !s.Owned:
			// Submitted, and whether its turn began is not known (a restart lost the queue's watch, or no hook told):
			// it may be running. No Esc (no turn is provably its own); the owner decides.
			t.rt.notify("Share2Us", "A prompt submitted to your "+hop.Tool+" window was cancelled by its sender, but it may already be running there. Stop it yourself if it should not finish.")
		}
	case s.Status == lease.StatusWaiting && s.Reason == lease.ReasonTurnStarted:
		if !runningDue {
			return // typed into an idle window ("running" was claimed before Enter), or cancelled while it queued
		}
		if isCancelledErr(client.AgentReportResult(ctx, s.Request, "running", typedDeliveredMsg(hop.Tool))) {
			// Cancelled at the server while it queued, and it has just started: a cancel of a task that runs now.
			req := s.Request
			t.fire(func(m *lease.Manager) []lease.Effect { return m.Cancel(req) })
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
			if !reminded {
				return // the reminder could not be typed (ReminderFailed): nothing to say yet
			}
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

// cancelQueued handles a cancel of a task that was submitted into a busy window but never started (it waits in
// Claude's queue, or still sits in the input). Text is cleared only when the input holds exactly the task Share2Us
// typed (provably ours, never an owner draft) and no other paste runs in the window; otherwise the owner is told it
// may still run.
func (t *typedLeases) cancelQueued(ctx context.Context, s lease.SendStatus, d *leaseDelivery, tool string) {
	session := winSession(s.Window)
	t.mu.Lock()
	free := t.pasting[session] == ""
	if free {
		t.pasting[session] = reminderLock + s.Request
	}
	t.mu.Unlock()
	cleared := false
	if free {
		if pane, err := t.rt.leaseWindowPane(ctx, session, winPID(s.Window)); err == nil {
			z := t.rt.paneDriver()
			if screen, err := z.Dump(ctx, pane.Session, pane.Pane); err == nil && d.visible != "" && ourInputExactly(screen, d.visible, false) {
				cleared = clearClaudeInput(ctx, z, pane)
			}
		}
		t.mu.Lock()
		if t.pasting[session] == reminderLock+s.Request {
			delete(t.pasting, session)
		}
		t.mu.Unlock()
	}
	if cleared {
		t.logf("agent-bridge: cleared cancelled request %s from the input of session %s before it started", s.Request, session)
		return
	}
	t.rt.notify("Share2Us", "A prompt queued in your "+tool+" window was cancelled by its sender before it started. It may still run there; you can remove it.")
}

// winPID is the Claude process of a machine window (leaseWin).
func winPID(win string) int {
	if i := strings.LastIndexByte(win, '|'); i >= 0 {
		if pid, err := strconv.Atoi(win[i+1:]); err == nil {
			return pid
		}
	}
	return 0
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
	// hookCaller is for the events applied after the reply: the hook process may be gone by then, so its ancestry
	// (parents and start times, cheap) is captured now, and resolved now too when the last discovery is fresh.
	hookCaller := func(session string) func() int {
		if session == "" {
			return func() int { return 0 }
		}
		links := rt.channelCaller.chain(req.PeerPID)
		if pid, at, ok := rt.channelCaller.cachedChainMatch(links, session); ok {
			return func() int {
				if codexNearer(links, at) {
					return 0 // a nested Codex session is nearer: never its parent's window
				}
				return pid
			}
		}
		// Not in the last discovery (none fresh, a Claude process started since, a Codex one): discovered now, in
		// the worker, against the ancestry captured above.
		return func() int { return rt.channelCaller.chainSessionPID(links, session) }
	}
	switch req.Op {
	case "lease-hook":
		session := req.Args["session"]
		if t.openIn(session) == 0 {
			// Nothing typed into this window is open: nothing to feed. Not OK, so a SessionEnd hook clears the exiting
			// process's leftover markers itself.
			return daemonctl.Response{OK: false}, true
		}
		// Answered at once (the hook's call times out fast); the caller check, the secret scan of a last message and
		// the machine run after the reply, in arrival order. A caller outside the session is ignored there.
		id := req.Args["prompt_id"]
		var apply func(win string)
		switch req.Args["event"] {
		case "user-prompt-submit":
			prompt := req.Args["prompt"]
			apply = func(win string) { t.userPrompt(win, id, prompt) }
		case "stop":
			last := req.Args["last_message"]
			apply = func(win string) { t.stop(win, id, last) }
		case "interrupt":
			apply = func(win string) { t.interrupt(win, id) }
		case "session-end":
			apply = func(win string) { t.sessionEnd(win) }
		default:
			return daemonctl.Response{Err: "unknown lease event"}, true
		}
		t.hookEvent(session, hookCaller(session), apply)
		return daemonctl.Response{OK: true}, true
	case "channel-report":
		id := req.Args["request_id"]
		l, ok := t.lease(id)
		if !ok {
			return daemonctl.Response{}, false // a channel request (or none): the hub answers
		}
		if pid := callerPID(l.Session); pid <= 1 || (pid != l.PID && !lateFollowUpFrom(l)) {
			return daemonctl.Response{Err: "caller does not own this request"}, true
		}
		text := req.Args["result"]
		if strings.TrimSpace(text) == "" {
			return daemonctl.Response{OK: false}, true
		}
		// Scanned (cap plus margin) after the reply, before the machine or its file holds it; a hit withholds it whole.
		return daemonctl.Response{OK: t.reportRaw(id, text)}, true
	case "channel-guarded":
		session := req.Args["session"]
		on, strict, holder := t.guarded(session)
		if !on {
			return daemonctl.Response{}, false
		}
		if id := req.Args["prompt_id"]; id != "" {
			t.hookEvent(session, hookCaller(session), func(win string) { t.preToolUse(win, id) })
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
		session := req.Args["session"]
		if t.openIn(session) > 0 {
			promptID, what, approval := req.Args["prompt_id"], req.Args["what"], req.Args["approval"]
			t.hookEvent(session, hookCaller(session), func(win string) { t.recordDenied(win, promptID, what, approval) })
		}
		return daemonctl.Response{}, false // the hub records it for its own requests too
	}
	return daemonctl.Response{}, false
}

// lateFollowUpFrom: an ended lease kept for a late follow-up may take it from any verified Claude process of its
// session (the caller check already proved that), not only the process it was typed into: the owner may have
// resumed the session in a new window after the old one closed. The session must still be bound to the same project
// it was delivered in. An open lease stays with its own process.
func lateFollowUpFrom(l lease.Lease) bool {
	if l.State != lease.Ended || l.Project == "" {
		return false
	}
	list, err := LoadBindings()
	if err != nil {
		return false
	}
	b, found := BindingForSession(list, l.Session)
	return found && b.Project == l.Project
}

// callerWindow is the machine window of a hook's Claude process in session: false when the caller is not a Claude
// process of that session, or is a process whose start time differs from the one its leases were typed into (the
// pid was reused). A process with no leases gets its own (empty) window: its events touch no other process's leases.
func (t *typedLeases) callerWindow(session string, pid int) (string, bool) {
	if pid <= 1 {
		return "", false
	}
	win := leaseWin(session, pid)
	start, known := processStartTime(pid)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.m.Open() {
		if l.Window == win && l.ProcStart != 0 && known && int64(start) != l.ProcStart {
			return "", false
		}
	}
	return win, true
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
