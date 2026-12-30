// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxReportText caps a held report. Same value as internal/daemon maxReportedResult (agentbridge.go); a test in
// package daemon pins the two together.
const MaxReportText = 4096

// LateKeep bounds how long an ended lease is kept (and persisted) for a late follow-up.
const LateKeep = 7 * 24 * time.Hour

// EndedKeep and MaxEndedIDs bound the recently-ended request ids that Deliver ignores.
const (
	EndedKeep   = LateKeep
	MaxEndedIDs = 1024
)

// PasteTimeout: an in-flight paste with no PasteResult this long after the caller started it (PasteStarted) counts
// as unconfirmed. PasteQueueTimeout bounds a Paste the caller never started (it waits behind other windows' pastes
// on the caller's one worker, each bounded inside PasteTimeout): only a lost effect gets that far. PasteTimeout is long
// enough for the caller's paste budget (half of it) to hold a whole errored-paste watch (30 s) and what follows it.
const (
	PasteTimeout      = 90 * time.Second
	PasteQueueTimeout = 10 * time.Minute
)

// PasteRetryAfter: a paste the caller could not start (PasteSkipped) waits this long before it is pumped again.
const PasteRetryAfter = 2 * time.Second

// Default timings (design "Checks used by the table"; staleGuardAfter in internal/daemon/guardrelease.go).
const (
	DefaultQuietAfter = 5 * time.Second
	DefaultIdleAfter  = 45 * time.Second
	DefaultStaleAfter = 10 * time.Minute
	// DefaultUnreadableAfter: a window that cannot be read this long ends its typed leases that never proved a turn
	// (Unreadable).
	DefaultUnreadableAfter = 10 * time.Minute
)

// Reasons sent with statuses (design state table).
const (
	ReasonDeadlineNotStarted = "the deadline passed before the task was typed into the window"
	ReasonNotConfirmed       = "delivery not confirmed"
	ReasonInterrupted        = "interrupted"
	ReasonNoReport           = "the agent did not report a result; ask the owner"
	ReasonWindowClosed       = "the window closed before the task reported"
	ReasonWindowUnreadable   = "the window can no longer be read, so Share2Us cannot tell whether the task runs"
	ReasonReleased           = "released by the owner before it reported"
	ReasonDeadline           = "stays read-only in that window until the task's turn ends"
	ReasonLateCancelled      = "arrived after the task was cancelled"
	ReasonLateDeadline       = "arrived after the deadline"
	ReasonLateFailed         = "arrived after the task was marked failed"
	ReasonLateReleased       = "arrived after the task was released"
	ReasonLateWindowClosed   = "arrived after the window closed"
	// ReasonTurnStarted marks the waiting status a lease sends when a turn carrying its task starts (the caller
	// claims "running" then for a task it queued behind a running turn). Never shown to the sender as text.
	ReasonTurnStarted = "its turn started"
	// ReasonNotSubmitted: the task's text was typed but never submitted (Enter not known to be pressed, no turn of it
	// seen) and is gone from the idle, empty input: it did not start (the caller gives its slot back).
	ReasonNotSubmitted = "the task was typed into the window but never submitted, so it did not start"
)

// Delivery is a request arriving for a window (rows 1, 2).
type Delivery struct {
	Request, Session, Window string
	Agent                    Agent
	PID                      int
	ProcStart                int64
	Busy                     bool      // the screen shows a running turn
	Dialog                   bool      // a dialog shows: the paste waits (Force send skips this)
	Strict                   bool      // the read-only guard applies (persisted with the lease)
	Project                  string    // the project the session was bound to (persisted; checks a late follow-up)
	Deadline                 time.Time // when the request's hold ends (persisted; the caller's deadline check)
}

// window is the per-window runtime view. None of it is persisted: a restored window starts with no running turn
// and its timers at the restore time.
type window struct {
	turn         string    // prompt id of the turn running now ("" = none known)
	busy         bool      // the screen showed a running turn (caller's read)
	dialog       bool      // a dialog shows
	lastStop     time.Time // last Stop (zero = none since the last turn start)
	lastActivity time.Time // last hook, paste, report or reminder: the idle clock
	guard        bool
	unknown      bool            // restored: no Screen/Deliver read yet, so busy/dialog are unknown (no paste, Idle or Quiet)
	unreadSince  time.Time       // first Unreadable since the last Screen read (zero = readable)
	seen         map[string]bool // prompt ids seen in this window (bounded), to tell an older turn's late Stop
	seenOrder    []string
}

// Manager holds every lease and applies the state table. It is not safe for concurrent use: the caller
// serializes events (the hub's mutex).
type Manager struct {
	now        func() time.Time
	QuietAfter time.Duration
	IdleAfter  time.Duration
	StaleAfter time.Duration
	// UnreadableAfter: how long a window may stay unreadable before its typed leases with no proven turn end.
	UnreadableAfter time.Duration

	leases    map[string]*Lease
	windows   map[string]*window
	seq       uint64
	holdPumps int // >0: pump does nothing (an event ends several leases first, then pumps once)

	// Recently ended request ids, oldest first: Deliver ignores them so an ended request is never typed again,
	// across Forget, Prune and restarts. Bounded by EndedKeep and MaxEndedIDs; persisted in the Snapshot.
	ended      map[string]time.Time
	endedOrder []string
}

// SetClock replaces the Manager's clock (tests drive the wiring's machine with a fake one).
func (m *Manager) SetClock(now func() time.Time) { m.now = now }

// NewManager returns an empty Manager using now as its clock.
func NewManager(now func() time.Time) *Manager {
	return &Manager{
		now:             now,
		QuietAfter:      DefaultQuietAfter,
		IdleAfter:       DefaultIdleAfter,
		StaleAfter:      DefaultStaleAfter,
		UnreadableAfter: DefaultUnreadableAfter,
		leases:          map[string]*Lease{},
		windows:         map[string]*window{},
		ended:           map[string]time.Time{},
	}
}

// --- queries ---

// Get returns a copy of the lease for req (ended leases included).
func (m *Manager) Get(req string) (Lease, bool) {
	l, ok := m.leases[req]
	if !ok {
		return Lease{}, false
	}
	return *l, true
}

// GuardOn reports whether the window guard is on.
func (m *Manager) GuardOn(win string) bool {
	w, ok := m.windows[win]
	return ok && w.guard
}

// OpenIn counts the window's open leases.
func (m *Manager) OpenIn(win string) int {
	n := 0
	for _, l := range m.leases {
		if l.Window == win && l.open() {
			n++
		}
	}
	return n
}

// Open returns copies of every open lease in delivery order (what Save persists).
func (m *Manager) Open() []Lease {
	var out []Lease
	for _, l := range m.ordered() {
		if l.open() {
			out = append(out, *l)
		}
	}
	return out
}

// Snapshot returns what Save writes: Persisted leases and the recently ended ids.
func (m *Manager) Snapshot() Snapshot {
	m.trimEnded()
	snap := Snapshot{Leases: m.Persisted()}
	for _, req := range m.endedOrder {
		snap.Ended = append(snap.Ended, EndedID{Request: req, At: m.ended[req]})
	}
	return snap
}

// Persisted returns the leases Save writes: every open lease, plus ended leases still waiting for a possible late
// follow-up (cancelled or failed final, no follow-up sent, ended less than LateKeep ago), so a late report after a
// restart still reaches the sender.
func (m *Manager) Persisted() []Lease {
	var out []Lease
	for _, l := range m.ordered() {
		if l.open() || m.lateKept(l) {
			out = append(out, *l)
		}
	}
	return out
}

func (m *Manager) lateKept(l *Lease) bool {
	return !l.open() && l.PasteSent && lateAllowed(l) && !l.LateSent && !l.HasReport && m.now().Sub(l.EndedAt) < LateKeep
}

// Prune drops ended leases that can no longer get a late follow-up.
func (m *Manager) Prune() {
	for req, l := range m.leases {
		if !l.open() && !l.PasteInFlight && !m.lateKept(l) {
			delete(m.leases, req)
		}
	}
	m.trimEnded()
}

// rememberEnded records an ended request id (bounded).
func (m *Manager) rememberEnded(req string, at time.Time) {
	if _, ok := m.ended[req]; ok {
		return
	}
	m.ended[req] = at
	m.endedOrder = append(m.endedOrder, req)
	m.trimEnded()
}

// trimEnded drops ended ids older than EndedKeep and keeps at most MaxEndedIDs (oldest dropped first).
func (m *Manager) trimEnded() {
	for len(m.endedOrder) > 0 {
		oldest := m.endedOrder[0]
		if len(m.endedOrder) <= MaxEndedIDs && m.now().Sub(m.ended[oldest]) < EndedKeep {
			break
		}
		delete(m.ended, oldest)
		m.endedOrder = m.endedOrder[1:]
	}
}

// Forget drops an ended lease (the caller prunes ended leases once a late follow-up can no longer matter).
func (m *Manager) Forget(req string) {
	if l, ok := m.leases[req]; ok && !l.open() && !l.PasteInFlight {
		delete(m.leases, req)
	}
}

func (m *Manager) ordered() []*Lease {
	out := make([]*Lease, 0, len(m.leases))
	for _, l := range m.leases {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

func (m *Manager) inWindow(win string) []*Lease {
	var out []*Lease
	for _, l := range m.ordered() {
		if l.Window == win && l.open() {
			out = append(out, l)
		}
	}
	return out
}

func (m *Manager) win(name string) *window {
	w, ok := m.windows[name]
	if !ok {
		w = &window{lastActivity: m.now()}
		m.windows[name] = w
	}
	return w
}

// --- shared transitions ---

// syncGuard applies the window rule: on while any lease in the window is open.
func (m *Manager) syncGuard(win string, effs []Effect) []Effect {
	w := m.win(win)
	on := m.OpenIn(win) > 0
	if on != w.guard {
		w.guard = on
		effs = append(effs, GuardChanged{Window: win, On: on})
	}
	return effs
}

// final sends the request's one final status; later calls are no-ops.
func (m *Manager) final(l *Lease, s SendStatus, effs []Effect) []Effect {
	if l.FinalSent {
		return effs
	}
	l.FinalSent = true
	l.FinalStatus = s.Status
	l.FinalReason = s.Reason
	return append(effs, stamp(l, s))
}

// stamp fills a status with the lease facts its sender-side handling needs, as they are when it is created: the
// caller runs it later, when the lease may already be pruned.
func stamp(l *Lease, s SendStatus) SendStatus {
	s.Request = l.Request
	s.Session, s.Window = l.Session, l.Window
	s.PasteSent, s.Reminded = l.PasteSent, l.Reminded
	s.Entered = l.Entered
	s.Begun, s.Owned = l.Begun, l.OwnedPromptID != ""
	return s
}

// lateAllowed: only a cancelled or failed final gets a late follow-up; a done final never does.
func lateAllowed(l *Lease) bool {
	return l.FinalSent && (l.FinalStatus == StatusCancelled || l.FinalStatus == StatusFailed)
}

// late sends a held report as the one late follow-up on an already final request, with a reason matching how
// it went final.
func (m *Manager) late(l *Lease, effs []Effect) []Effect {
	if !l.HasReport || l.LateSent || !lateAllowed(l) {
		return effs
	}
	l.LateSent = true
	var reason string
	switch {
	case l.FinalStatus == StatusCancelled:
		reason = ReasonLateCancelled
	case l.Final == FinalDeadline:
		reason = ReasonLateDeadline
	case l.FinalReason == ReasonReleased:
		reason = ReasonLateReleased
	case l.FinalReason == ReasonWindowClosed:
		reason = ReasonLateWindowClosed
	default:
		reason = ReasonLateFailed
	}
	return append(effs, stamp(l, SendStatus{Status: StatusDone, Text: l.Report, Reason: reason, LateFollowUp: true}))
}

func (m *Manager) end(l *Lease, effs []Effect) []Effect {
	l.EndedAt = m.now()
	m.rememberEnded(l.Request, l.EndedAt)
	l.State = Ended // a paste still in flight keeps the window's paste lock until its PasteResult
	effs = m.syncGuard(l.Window, effs)
	return m.pump(l.Window, effs)
}

// endReported ends a reported lease with its report; note says it ended some other way than its own turn end.
// A reported lease cancelled after it reported (row 38, owner 2026-12-30) already got "cancelled": its report goes
// out as the late follow-up instead.
func (m *Manager) endReported(l *Lease, note bool, effs []Effect) []Effect {
	if l.FinalSent {
		effs = m.late(l, effs)
	} else {
		effs = m.final(l, SendStatus{Status: StatusDone, Text: l.Report, Note: note}, effs)
	}
	return m.end(l, effs)
}

// endLingering ends a lingering lease; a report it holds goes out as the late follow-up.
func (m *Manager) endLingering(l *Lease, effs []Effect) []Effect {
	effs = m.late(l, effs)
	return m.end(l, effs)
}

// turnFinished: the reported lease's own turn already finished (a turn end seen after the report, or the report
// came after its own Stop). Ending it now is not "ended early", so no note.
func turnFinished(l *Lease) bool { return l.ReportTurnDone || l.turnEnded || l.OwnStopped }

// endEarly ends a lease some other way than its turn (process gone, release): reported -> done + note, owned after
// its own Stop -> done with its last message (row 13), lingering -> nothing (or its late follow-up), anything else
// -> failed with reason.
func (m *Manager) endEarly(l *Lease, reason string, effs []Effect) []Effect {
	if l.State == Owned && l.OwnStopped {
		// Its own turn already finished (row 13): it is done with its last message, as at the next quiet.
		effs = m.final(l, SendStatus{Status: StatusDone, Text: l.LastMessage, NoReport: true}, effs)
		return m.end(l, effs)
	}
	switch l.State {
	case Reported:
		return m.endReported(l, !turnFinished(l), effs)
	case Lingering:
		return m.endLingering(l, effs)
	default:
		effs = m.final(l, SendStatus{Status: StatusFailed, Reason: reason}, effs)
		return m.end(l, effs)
	}
}

// pump pastes the window's oldest pending lease when the paste lock is free and no dialog shows (a forced lease
// skips the dialog). A lease is pasted at most once.
func (m *Manager) pump(win string, effs []Effect) []Effect {
	w := m.win(win)
	if m.holdPumps > 0 || w.unknown || m.pasteLocked(win) {
		return effs
	}
	open := m.inWindow(win)
	for _, l := range open {
		if l.State != Pending || l.PasteSent || l.Detached || m.now().Before(l.notBefore) {
			continue
		}
		if w.dialog && !l.force {
			continue // waits for the dialog; a forced lease behind it may still go
		}
		l.PasteSent = true
		l.PasteInFlight = true
		l.pastedAt = m.now()
		l.started = false
		// Owned is possible only for a paste into an idle window: no turn running and no other open lease.
		l.eligible = w.turn == "" && !w.busy && len(open) == 1
		w.lastActivity = m.now()
		l.PasteGen++
		return append(effs, Paste{Request: l.Request, Window: win, Gen: l.PasteGen})
	}
	return effs
}

// pasteLocked: a paste is running in the window. Ended leases count: the lock is held until that lease's
// PasteResult, so the next lease is never pasted into the middle of a running paste.
func (m *Manager) pasteLocked(win string) bool {
	for _, l := range m.leases {
		if l.Window == win && l.PasteInFlight {
			return true
		}
	}
	return false
}

// turnStarted records a new turn in the window (UserPromptSubmit with a new id, or an unannounced id seen on
// PreToolUse/Stop). The quiet wait restarts (row 15: quiet needs no running turn), but a reported lease keeps its
// sticky ReportTurnDone, so it still ends at the next quiet without the note. An interrupted lease's text may be
// the one running (row 8).
func (m *Manager) turnStarted(win, id string) {
	w := m.win(win)
	w.turn = id
	w.lastStop = time.Time{}
	m.markSeen(w, id)
	for _, l := range m.inWindow(win) {
		l.eligible = false // the first new turn after the paste spends it
		l.turnEnded = false
		l.candCut = false // a new turn after the cut: the confirmed paste is typed (row 8)
		if l.State == Interrupted {
			l.State = Typed
		}
	}
}

// markSeen records a prompt id as seen in the window, keeping the last maxSeen.
func (m *Manager) markSeen(w *window, id string) {
	if id == "" || w.seen[id] {
		return
	}
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	w.seen[id] = true
	w.seenOrder = append(w.seenOrder, id)
	if len(w.seenOrder) > maxSeen {
		delete(w.seen, w.seenOrder[0])
		w.seenOrder = w.seenOrder[1:]
	}
}

const maxSeen = 64

func (m *Manager) touch(win string) { m.win(win).lastActivity = m.now() }

// --- events ---

// Deliver: rows 1 and 2. A request already known is ignored (never typed twice).
func (m *Manager) Deliver(d Delivery) []Effect {
	if _, ok := m.leases[d.Request]; ok {
		return nil
	}
	if _, ok := m.ended[d.Request]; ok {
		return nil // ended recently: never typed again
	}
	m.seq++
	l := &Lease{
		Request: d.Request, Session: d.Session, Window: d.Window, Agent: d.Agent,
		PID: d.PID, ProcStart: d.ProcStart, State: Pending, Opened: m.now(), Seq: m.seq, Strict: d.Strict,
		Project: d.Project, Deadline: d.Deadline,
	}
	if l.Agent == "" {
		l.Agent = Claude
	}
	m.leases[d.Request] = l
	w := m.win(d.Window)
	w.busy = d.Busy
	w.dialog = d.Dialog
	w.unknown = false
	effs := m.syncGuard(d.Window, nil)
	effs = append(effs, stamp(l, SendStatus{Status: StatusWaiting}))
	return m.pump(d.Window, effs)
}

// Continue: the owner approved an action the request's task was blocked on, and the continuation (new text the owner
// allowed, not the task typed a second time) is to be typed into the session as part of the same request. Unlike
// Deliver, a request that ended here opens again: a fresh pending lease in d.Window, with no report, no final and no
// proven turn. False (nothing changed) for a lease of another session, one whose paste is in flight, one cancelled or
// past its deadline, and one still open (its report or final is still to come): the continuation waits for it.
func (m *Manager) Continue(d Delivery) ([]Effect, bool) {
	if l, ok := m.leases[d.Request]; ok {
		if l.Session != d.Session || l.PasteInFlight || l.Final != FinalNone || l.open() {
			return nil, false
		}
		delete(m.leases, d.Request) // ended: it holds no guard
		m.forgetEnded(d.Request)
		return m.Deliver(d), true
	}
	m.forgetEnded(d.Request)
	return m.Deliver(d), true
}

// forgetEnded drops req from the recently ended ids (Continue opens it again).
func (m *Manager) forgetEnded(req string) {
	if _, ok := m.ended[req]; !ok {
		return
	}
	delete(m.ended, req)
	for i, r := range m.endedOrder {
		if r == req {
			m.endedOrder = append(m.endedOrder[:i], m.endedOrder[i+1:]...)
			break
		}
	}
}

// Screen updates the caller's read of the window (busy, dialog) and pastes a waiting lease if it now can.
func (m *Manager) Screen(win string, busy, dialog bool) []Effect {
	w := m.win(win)
	w.busy, w.dialog = busy, dialog
	w.unknown = false
	w.unreadSince = time.Time{} // read again: the unreadable clock starts over
	effs := m.pasteTimeouts(win)
	return m.pump(win, effs)
}

// pasteTimeouts treats an in-flight paste with no PasteResult for PasteTimeout as unconfirmed (row 4: typed +
// unverified, never retyped) and clears its lock. Checked on Screen, Idle and Stale ticks with the injected clock.
func (m *Manager) pasteTimeouts(win string) []Effect {
	var effs []Effect
	for _, l := range m.ordered() {
		limit := PasteQueueTimeout
		if l.started {
			limit = PasteTimeout
		}
		if l.Window == win && l.PasteInFlight && m.now().Sub(l.pastedAt) >= limit {
			m.holdPumps++
			effs = append(effs, m.PasteResult(l.Request, false)...)
			m.holdPumps--
		}
	}
	return effs
}

// PasteStarted: the caller started the paste with generation gen (it may have waited behind other pastes). The
// PasteTimeout clock runs from now. A stale generation, or a paste no longer in flight, changes nothing.
func (m *Manager) PasteStarted(req string, gen uint64) []Effect {
	l, ok := m.leases[req]
	if !ok || !l.PasteInFlight || l.PasteGen != gen {
		return nil
	}
	l.pastedAt = m.now()
	l.started = true
	return nil
}

// MarkEntered records whether Enter was pressed on the lease's task (persisted with the lease).
func (m *Manager) MarkEntered(req string, entered bool) {
	if l, ok := m.leases[req]; ok {
		l.Entered = EnterNo
		if entered {
			l.Entered = EnterYes
		}
	}
}

// PasteResult: rows 3 and 4.
func (m *Manager) PasteResult(req string, ok bool) []Effect {
	l, found := m.leases[req]
	if !found || !l.PasteInFlight {
		return nil
	}
	l.PasteInFlight = false
	m.touch(l.Window)
	var effs []Effect
	if l.State == Pending {
		l.State = Typed
		if !ok {
			// The text may have landed: never pasted again, and never owned (an owner prompt could be bound).
			l.Unverified = true
			l.eligible = false
			l.candidate = ""
			l.candStopped = false
			l.candLastMsg = ""
			l.candCut = false
			effs = append(effs, stamp(l, SendStatus{Status: StatusWaiting, Reason: ReasonNotConfirmed}))
		} else if l.candCut {
			l.candCut = false
			l.State = Interrupted // as for a typed lease (row 21): then the reminder path
			effs = append(effs, stamp(l, SendStatus{Status: StatusWaiting, Reason: ReasonInterrupted}))
		} else if l.candidate != "" {
			l.State = Owned
			l.OwnedPromptID = l.candidate
			if l.candStopped {
				// Its own Stop came before PasteResult: row 13 (done with that message after quiet).
				l.OwnStopped = true
				l.LastMessage = l.candLastMsg
			}
		}
		if ok && l.begunEarly && l.State == Typed {
			effs = m.begin(l, l.begunEarlyID, effs) // its turn started before the paste was confirmed
		}
		l.begunEarly, l.begunEarlyID = false, ""
	}
	return m.pump(l.Window, effs)
}

// UserPromptSubmit: rows 5 and 6. prompt is the hook's prompt text. running says the hook carried the running
// turn's id (the caller's lock-protected view); the machine also treats a repeat of the turn it knows as joining.
//
// Live check 2026-12-30 (Claude Code 2.1.358): a <task-notification> turn also fires UserPromptSubmit with a new
// id, so a new id alone is not ours. An eligible lease becomes owned only when the prompt text carries its request
// id; a new-id prompt without it leaves the lease eligible for the next one.
func (m *Manager) UserPromptSubmit(win, id, prompt string, running bool) []Effect {
	w := m.win(win)
	m.touch(win)
	// The hooks that start no new turn here (no id, text joining the running turn, a late hook of an older turn) still
	// show a typed task's text running: it begins, whichever turn it joined.
	early := id == "" || running || (w.turn != "" && id == w.turn) || w.seen[id]
	effs := m.beginCarried(win, id, prompt, early)
	if id == "" {
		return effs // no prompt id: it can neither start a provable turn nor bind an owned lease
	}
	if running || (w.turn != "" && id == w.turn) {
		return effs // row 6: text joined the running turn; not provable whose
	}
	if id != "" && w.seen[id] {
		return effs // a late hook of an older turn: it must not restart that turn
	}
	// Eligibility is spent on the first new turn after the paste, whether it carries the request id or not
	// (review round 8): a later prompt with the id, such as the reminder, must never make the lease owned.
	var eligible []*Lease
	for _, l := range m.inWindow(win) {
		if l.eligible {
			eligible = append(eligible, l)
		}
	}
	m.turnStarted(win, id) // clears eligible on every lease in the window
	for _, l := range eligible {
		if !strings.Contains(prompt, l.Request) {
			continue
		}
		switch {
		case l.State == Typed:
			l.State = Owned
			l.OwnedPromptID = id
		case l.State == Pending && l.PasteInFlight:
			l.candidate = id // bound if PasteResult confirms the paste
		}
	}
	return append(effs, m.beginCarried(win, id, prompt, true)...) // the leases not owned just now (still typed) begin
}

// beginCarried: a prompt carrying a typed (not owned) lease's task started that task. A task queued behind a running
// turn can never be owned, so this is the sign that it runs; said once (ReasonTurnStarted), so the caller can claim
// "running" for a task it queued. An eligible lease is left out unless all is set: it may become owned by this very
// prompt (its "running" was claimed before Enter).
func (m *Manager) beginCarried(win, id, prompt string, all bool) []Effect {
	var effs []Effect
	for _, l := range m.inWindow(win) {
		if l.Begun || l.Reminded || !strings.Contains(prompt, l.Request) || (l.eligible && !all) {
			continue
		}
		switch {
		case l.State == Pending && l.PasteInFlight:
			l.begunEarly, l.begunEarlyID = true, id // told when PasteResult confirms the paste
		case l.PasteSent && !l.PasteInFlight && l.State == Typed:
			effs = m.begin(l, id, effs)
		}
	}
	return effs
}

// begin marks a typed lease's task as running under the turn id (once).
func (m *Manager) begin(l *Lease, id string, effs []Effect) []Effect {
	if l.Begun {
		return effs
	}
	l.Begun, l.BegunPromptID = true, id
	return append(effs, stamp(l, SendStatus{Status: StatusWaiting, Reason: ReasonTurnStarted}))
}

// PreToolUse: row 7, and row 8 when it shows a prompt id no UserPromptSubmit announced.
func (m *Manager) PreToolUse(win, id string) []Effect {
	w := m.win(win)
	m.touch(win)
	if id != "" && id != w.turn && !w.seen[id] { // a seen id that is not running is a late hook of an older turn
		m.turnStarted(win, id) // its prompt is unseen: no typed task begins in it (only a prompt carrying it does)
	}
	return nil
}

// Report: rows 9 to 11. The text is held until the lease ends (owner 2026-12-30). text is the sender text the
// caller has ALREADY secret-scanned (the replyForSender equivalent, which scans cap+margin then cuts); the machine
// and the lease file never see the raw report. capText here is only a safety cap on that already-scanned text.
func (m *Manager) Report(req, text string) []Effect {
	l, ok := m.leases[req]
	if !ok {
		return nil
	}
	if l.State == Pending && !l.PasteSent {
		return nil // never typed: the agent cannot have this task; the lease stays pending and is still typed
	}
	text = capText(text, MaxReportText)
	w := m.win(l.Window)
	// The report's own turn already ended: its own Stop came (row 13 pending), or no turn runs and a Stop was
	// seen since the paste. Then the next quiet ends it as done without the ended-early note.
	ended := l.OwnStopped || (w.turn == "" && !w.lastStop.IsZero() && !w.lastStop.Before(l.pastedAt))
	m.touch(l.Window)
	switch l.State {
	case Pending, Typed, Owned, Interrupted, Reminded:
		l.eligible = false // it left Pending/Typed: it can no longer become owned
		l.State = Reported
		l.HasReport = true
		l.Report = text
		l.OwnStopped = false
		l.turnEnded = ended
		l.ReportTurnDone = ended
		return nil
	case Lingering:
		if !l.HasReport {
			l.HasReport = true
			l.Report = text
			l.turnEnded = ended
			l.ReportTurnDone = ended
		}
	case Ended:
		// Ended without a report after a cancelled or failed final: the report is the one late follow-up.
		if !l.HasReport && l.PasteSent && lateAllowed(l) { // a never-pasted task cannot have a report
			l.HasReport = true
			l.Report = text
			return m.late(l, nil)
		}
	}
	return nil // a second report keeps the first
}

// Stop: rows 12 to 16 (and 36 for a lingering owned lease). lastMessage is the Stop's last_assistant_message
// after the caller's secret scan, the same contract as Report text (replyForSender: scan cap+margin, then cut);
// the machine caps it to MaxReportText as a safety cap, and only that scanned text is held or persisted.
func (m *Manager) Stop(win, id, lastMessage string) []Effect {
	w := m.win(win)
	m.touch(win)
	lastMessage = capText(lastMessage, MaxReportText) // already scanned by the caller; held and persisted capped
	// An older turn's late Stop (an id seen starting before the running one) does not end the running turn: it
	// ends only a lease that owns that id. A Stop with an id never seen is the running turn's end (a queued or
	// merged turn runs under an id no hook announced, live check 2026-12-30).
	older := id != "" && w.turn != "" && id != w.turn && w.seen[id]
	var effs []Effect
	if !older {
		w.turn = ""
		w.lastStop = m.now()
	}
	m.markSeen(w, id)
	for _, l := range m.inWindow(win) {
		own := id != "" && l.OwnedPromptID == id
		if older && !own {
			continue
		}
		switch l.State {
		case Reported:
			if own {
				effs = m.endReported(l, false, effs) // row 12
			} else {
				// Row 14, ends at quiet. Also an owned lease: a prompt typed within about 1 s can merge into the
				// owned turn, which then ends under a different, never-announced id (live check 2026-12-30). And
				// several queued prompts can run as one turn under the last one's id, so one Stop covers many.
				l.turnEnded = true
				l.ReportTurnDone = true
			}
		case Owned:
			if own {
				l.OwnStopped = true // row 13, ends at quiet
				l.LastMessage = lastMessage
			}
		case Pending:
			if id != "" && l.PasteInFlight && l.candidate == id {
				l.candStopped = true // applied if PasteResult makes it owned
				l.candLastMsg = lastMessage
			}
		case Lingering:
			if own {
				// Row 36: its proven turn ended. It ends at the next quiet, like an owned lease (row 13): a
				// queued or merged prompt starting within the quiet period may still belong to it.
				l.OwnStopped = true
				l.LastMessage = lastMessage
			} else if l.HasReport {
				l.turnEnded = true // reported (deadline after report, or report after cancel): ends at quiet
				l.ReportTurnDone = true
			}
		}
		// Typed, interrupted, reminded, pending: a turn end never ends an unreported lease (row 16).
	}
	return effs
}

func (m *Manager) quiet(w *window) bool {
	return w.turn == "" && !w.lastStop.IsZero() && m.now().Sub(w.lastStop) >= m.QuietAfter
}

// Quiet: the 5 s check after a Stop (rows 13, 14, 15). The machine ignores a call made before the quiet period has
// passed or after a new turn started.
//
// Hooks alone are not proof of quiet: a thinking model can take more than 5 s to its first hook (live check
// 2026-12-30). The caller must raise Quiet only when the screen is also not busy (no spinner, no queued prompts
// shown); the machine adds the hook-side check.
func (m *Manager) Quiet(win string) []Effect {
	w := m.win(win)
	if w.unknown || !m.quiet(w) {
		return nil
	}
	var effs []Effect
	for _, l := range m.inWindow(win) {
		effs = m.quietLease(l, effs)
	}
	return effs
}

func (m *Manager) quietLease(l *Lease, effs []Effect) []Effect {
	switch {
	case l.State == Reported && (l.turnEnded || l.ReportTurnDone):
		return m.endReported(l, false, effs)
	case l.State == Lingering && l.HasReport && (l.turnEnded || l.ReportTurnDone):
		return m.endLingering(l, effs)
	case l.State == Lingering && l.OwnStopped:
		return m.endLingering(l, effs) // cancelled/deadline after its own Stop: its turn is over once quiet
	case l.State == Owned && l.OwnStopped:
		effs = m.final(l, SendStatus{Status: StatusDone, Text: l.LastMessage, NoReport: true}, effs)
		return m.end(l, effs)
	}
	return effs
}

// Idle: rows 17 to 19. input is the text in the window's input box; a lease whose request id shows there is
// held, an owner draft without it is not; a folded paste holds every lease. The caller raises Idle only when its
// screen read says not busy (as for Quiet); the machine enforces that with the last Screen/Deliver read and adds
// its own idle clock: no turn running and no activity for the idle period. No paste starts during the pass, so no
// reminder is typed while a paste is in flight; the window is pumped once at the end.
func (m *Manager) Idle(win, input string, folded bool) []Effect {
	w := m.win(win)
	if timedOut := m.pasteTimeouts(win); len(timedOut) > 0 {
		// A timed-out paste counts as activity (its idle clock restarts); the pending queue may move on.
		return m.pump(win, timedOut)
	}
	if folded || w.unknown || w.busy || w.dialog || w.turn != "" || m.now().Sub(w.lastActivity) < m.IdleAfter {
		return nil
	}
	if m.pasteLocked(win) {
		return nil
	}
	m.holdPumps++ // no return inside the pass; released before the single pump below
	var effs []Effect
	reminded := false
	for _, l := range m.inWindow(win) {
		// The request id in the input holds the lease (its task text may not be submitted yet). Not for a lease
		// already reminded: the id there may be the reminder itself, typed but not sent, and a reminded lease
		// must still fail when idle comes again.
		if input != "" && !l.Reminded && strings.Contains(input, l.Request) {
			continue
		}
		// Idle implies quiet: no turn runs and nothing happened for the idle period. That holds after a restart too,
		// when the window's last Stop time is lost (runtime only) but the lease's persisted turn flags are not.
		effs = m.quietLease(l, effs)
		if !l.open() {
			continue
		}
		switch l.State {
		case Typed, Owned, Interrupted:
			if !submitted(l) && !l.Begun && l.OwnedPromptID == "" {
				// Never known to be submitted and no turn of it seen: a reminder would ask for a task that may never
				// have run. Its text is not in the input (checked above); in an idle, empty input it is gone, so it did
				// not start. Any other text (the owner's) keeps it waiting.
				if strings.TrimSpace(input) == "" {
					effs = m.final(l, SendStatus{Status: StatusFailed, Reason: ReasonNotSubmitted}, effs)
					effs = m.end(l, effs)
				}
				break
			}
			// The reminder is typed only into an EMPTY input box (the caller strips dim suggestion text first):
			// typing into an owner draft would submit the owner's half-written text. It waits for a later Idle.
			if !l.Reminded && (strings.TrimSpace(input) != "" || reminded) {
				break // also at most one reminder per window per Idle pass; the rest wait for the next pass
			}
			// Interrupted behaves like typed here: after an Esc a queued text is not put back in the input, it
			// still runs as its own turn (live check 2026-12-30). An owned lease whose turn ended under another id
			// (a prompt merged into it) lands here too.
			if l.Reminded {
				effs = m.final(l, SendStatus{Status: StatusFailed, Reason: ReasonNoReport}, effs)
				effs = m.end(l, effs)
				break
			}
			l.RemindFrom = l.State
			l.State = Reminded
			l.Reminded = true
			l.eligible = false
			reminded = true
			effs = append(effs,
				TypeText{Request: l.Request, Window: win, Text: ReminderText(l.Request)},
				stamp(l, SendStatus{Status: StatusWaiting, Reason: "reminded to report"}))
		case Reminded:
			effs = m.final(l, SendStatus{Status: StatusFailed, Reason: ReasonNoReport}, effs)
			effs = m.end(l, effs)
		case Lingering:
			effs = m.endLingering(l, effs)
		case Reported:
			// Reported, no turn end seen (e.g. lost over a restart) and the window idle: the turn that made the
			// report is over, but not by a Stop the daemon saw, so the note goes with it.
			effs = m.endReported(l, !turnFinished(l), effs)
		}
	}
	if reminded {
		m.touch(win) // the reminded turn gets a full idle period
	}
	m.holdPumps--
	return m.pump(win, effs)
}

// Interrupt: rows 20 to 22 (and 36). Codex runs no hook on Esc, so a Codex lease ignores it.
func (m *Manager) Interrupt(win, id string) []Effect {
	w := m.win(win)
	quietBefore := m.quiet(w) // an own-stopped owned lease settles as row 13 only once the window was quiet
	m.touch(win)
	w.turn = ""
	w.lastStop = time.Time{}
	var effs []Effect
	for _, l := range m.inWindow(win) {
		if l.Agent == Codex {
			continue
		}
		l.eligible = false // a turn ran (and was cut) since the paste: it can no longer prove ownership
		switch l.State {
		case Pending:
			// Its candidate turn was cut before PasteResult (unless that turn had already stopped and the window
			// stayed quiet: then this Interrupt is not about it, as for an owned lease below). The confirmed paste
			// is never owned by the cut turn; it takes the interrupted path instead.
			if l.candidate != "" && !(l.candStopped && quietBefore) {
				l.candidate = ""
				l.candStopped = false
				l.candLastMsg = ""
				l.candCut = true
			}
		case Reported:
			effs = m.endReported(l, !turnFinished(l), effs)
		case Owned:
			if l.OwnStopped && quietBefore {
				effs = m.quietLease(l, effs) // its own turn ended and the window stayed quiet: row 13
				continue
			}
			// Not quiet yet: a queued or merged prompt may still belong to it (row 21).
			l.OwnStopped = false
			l.State = Interrupted
			effs = append(effs, stamp(l, SendStatus{Status: StatusWaiting, Reason: ReasonInterrupted}))
		case Typed, Reminded:
			l.State = Interrupted
			effs = append(effs, stamp(l, SendStatus{Status: StatusWaiting, Reason: ReasonInterrupted}))
		case Lingering:
			// Its own proven turn, or a lingering lease that already reported: the reporting turn is over.
			if (id != "" && l.OwnedPromptID == id) || l.HasReport {
				effs = m.endLingering(l, effs)
			}
		}
	}
	return effs
}

// SessionEnd: row 23. Nothing changes; the caller checks the process.
func (m *Manager) SessionEnd(win string) []Effect {
	var effs []Effect
	seen := map[[2]int64]bool{}
	for _, l := range m.inWindow(win) {
		k := [2]int64{int64(l.PID), l.ProcStart}
		if seen[k] {
			continue
		}
		seen[k] = true
		effs = append(effs, CheckLiveness{Window: win, PID: l.PID, ProcStart: l.ProcStart})
	}
	return effs
}

// ProcessGone: rows 24, 25, per lease: only the leases delivered to that process (pid + start time) end. The
// guard goes off once no lease in the window is open.
func (m *Manager) ProcessGone(win string, pid int, procStart int64) []Effect {
	var effs []Effect
	// End every lease of the dead process before any paste can start (none may target the dead pane), then
	// release its paste lock, then pump once for leases of a newer process in the window.
	m.holdPumps++
	for _, l := range m.inWindow(win) {
		if l.PID == pid && l.ProcStart == procStart {
			effs = m.endEarly(l, ReasonWindowClosed, effs)
		}
	}
	for _, l := range m.leases {
		if l.Window == win && l.PID == pid && l.ProcStart == procStart {
			l.PasteInFlight = false // the process is gone; no paste can still be landing in it
		}
	}
	m.holdPumps--
	if m.OpenIn(win) > 0 {
		// The window now belongs to the surviving process: what the daemon knew of its turns and screen came from
		// the dead one. Forget it and wait for a fresh Screen/Deliver read before pasting, Idle or Quiet.
		w := m.win(win)
		w.turn, w.busy, w.lastStop = "", false, time.Time{}
		w.seen, w.seenOrder = nil, nil
		w.unknown = true
		return m.pump(win, effs)
	}
	if !m.pasteLocked(win) {
		delete(m.windows, win)
	}
	return effs
}

// Unreadable: the caller could no longer find or read the window (its pane is gone or unreachable for several
// sweeps in a row) while its process lives on. Pending leases whose text was never pasted end at once: they fail with
// ReasonWindowUnreadable, one final status each. A lease whose text was typed but never proved a turn of its own
// (typed, unconfirmed, interrupted, reminded or lingering, neither owned nor begun) gives up once the window has
// stayed unreadable for UnreadableAfter (from the first Unreadable since the last Screen read): one that was never
// submitted (Entered not yes) ends the same way; one that was submitted fails but lingers with its guard (it may
// still run from Claude's queue) until its process exits or its deadline passes. An owned or reported lease keeps its marker
// while its process lives (until its deadline, or the stale-release ask). An in-flight paste keeps its lock until its
// result.
func (m *Manager) Unreadable(win string) []Effect {
	w := m.win(win)
	if w.unreadSince.IsZero() {
		w.unreadSince = m.now()
	}
	long := m.now().Sub(w.unreadSince) >= m.UnreadableAfter
	var effs []Effect
	m.holdPumps++
	for _, l := range m.inWindow(win) {
		switch {
		case neverStarted(l):
			effs = m.endEarly(l, ReasonWindowUnreadable, effs)
		case !long || !unprovenTyped(l):
		case submitted(l):
			// Submitted, never proven to start: it may sit queued in the window and run later. Failed now, but it
			// lingers with its guard until its process exits or its deadline passes (Expire).
			if l.State != Lingering {
				effs = m.final(l, SendStatus{Status: StatusFailed, Reason: ReasonWindowUnreadable}, effs)
				l.State = Lingering
			}
		default:
			effs = m.endEarly(l, ReasonWindowUnreadable, effs)
		}
	}
	m.holdPumps--
	return effs
}

// submitted: Enter is known to have been pressed on the lease's task. A confirmed PasteResult says so (MarkEntered
// may also record it); an unconfirmed paste (Unverified) or one cancelled before Enter does not.
func submitted(l *Lease) bool { return l.Submitted() }

// Submitted: Enter is known to have been pressed on the task (see submitted).
func (l Lease) Submitted() bool {
	return l.Entered == EnterYes || (l.Entered == EnterUnknown && l.PasteSent && !l.PasteInFlight && !l.Unverified)
}

// Remindable: an unreported task that may get the one reminder (row 17): known to be submitted, or proven to have run.
func (l Lease) Remindable() bool {
	return !l.Reminded && (l.State == Typed || l.State == Owned || l.State == Interrupted) &&
		(l.Submitted() || l.Begun || l.OwnedPromptID != "")
}

// unprovenTyped: the lease's text was handed to a paste that has finished, and no turn was ever proven to be its own
// (neither owned nor begun).
func unprovenTyped(l *Lease) bool {
	if l.OwnedPromptID != "" || l.Begun || l.PasteInFlight || l.HasReport {
		return false
	}
	switch l.State {
	case Typed, Interrupted, Reminded, Lingering:
		return true
	}
	return false
}

// Expire ends a lease that lingers after an unreadable window failed it (Unreadable) once its request's deadline has
// passed (the caller's clock): nothing more can be said for it, and it must not hold its window past the deadline. A
// lease lingering after a cancel or its own deadline is not this one's (it waits for its turn, rows 35 to 40).
func (m *Manager) Expire(req string) []Effect {
	l, ok := m.leases[req]
	if !ok || l.State != Lingering || !l.FinalSent || l.Final != FinalNone || l.FinalReason != ReasonWindowUnreadable {
		return nil
	}
	return m.endLingering(l, nil)
}

// neverStarted: the lease's text was never handed to a paste, so nothing of it can run.
func neverStarted(l *Lease) bool {
	return l.State == Pending && !l.PasteSent && !l.PasteInFlight
}

// Release: rows 29 to 31 (manual or an approved release ask), per lease.
func (m *Manager) Release(req string) []Effect {
	l, ok := m.leases[req]
	if !ok || !l.open() {
		return nil
	}
	return m.endEarly(l, ReasonReleased, nil)
}

// ForceSend: rows 32, 33. Only a pending lease not yet pasted; it skips the dialog wait and closes nothing else.
func (m *Manager) ForceSend(req string) []Effect {
	l, ok := m.leases[req]
	if !ok || l.State != Pending || l.PasteSent {
		return nil
	}
	l.force = true
	return m.pump(l.Window, nil)
}

// Cancel: rows 34 to 38.
func (m *Manager) Cancel(req string) []Effect {
	l, ok := m.leases[req]
	if !ok || !l.open() || l.Final != FinalNone {
		return nil
	}
	l.Final = FinalCancelled
	l.eligible = false // a cancelled lease never becomes owned
	cancelled := SendStatus{Status: StatusCancelled}
	switch l.State {
	case Pending:
		if !l.PasteSent {
			effs := m.final(l, cancelled, nil) // row 34: nothing was typed
			return m.end(l, effs)
		}
		l.State = Lingering // the paste may be landing
		return m.final(l, cancelled, nil)
	case Typed, Interrupted, Reminded:
		l.State = Lingering // row 35, no Esc
		return m.final(l, cancelled, nil)
	case Owned:
		if l.OwnStopped && m.quiet(m.win(l.Window)) {
			return m.quietLease(l, nil) // its own turn ended and the window is quiet: row 13
		}
		// Rows 36/37. With its own Stop seen but no quiet yet, no Esc (its turn is over) and it lingers until the
		// next quiet, since a queued or merged prompt may still belong to it.
		l.State = Lingering
		effs := m.final(l, cancelled, nil)
		w := m.win(l.Window)
		// Row 36: Esc only for a proven turn that is still running and has the window to itself.
		if !l.EscSent && m.OpenIn(l.Window) == 1 && w.turn != "" && w.turn == l.OwnedPromptID && !l.OwnStopped {
			l.EscSent = true
			effs = append(effs, PressEsc{Request: req, Window: l.Window})
		}
		return effs // row 37
	case Reported:
		// Row 38, owner 2026-12-30: cancelled now (the request is final on the server); the held report goes out
		// as the late follow-up when the lease ends, which is at once if its turn already ended and it is quiet.
		effs := m.final(l, cancelled, nil)
		if turnFinished(l) && m.quiet(m.win(l.Window)) {
			return m.endReported(l, false, effs)
		}
		return effs
	}
	return nil
}

// Deadline: rows 39, 40.
func (m *Manager) Deadline(req string) []Effect {
	l, ok := m.leases[req]
	if !ok || !l.open() || l.Final != FinalNone {
		return nil
	}
	l.Final = FinalDeadline
	l.eligible = false // a lease past its deadline never becomes owned
	if l.State == Reported {
		// Row 39: done + note now, but the turn may still run, so the lease lingers (guard on) until it ends.
		effs := m.final(l, SendStatus{Status: StatusDone, Text: l.Report, Note: !turnFinished(l)}, nil)
		if turnFinished(l) && m.quiet(m.win(l.Window)) {
			return m.end(l, effs)
		}
		l.State = Lingering
		return effs
	}
	if l.State == Owned && l.OwnStopped && m.quiet(m.win(l.Window)) {
		return m.quietLease(l, nil) // its own turn ended and the window is quiet: row 13
	}
	if l.State == Pending && !l.PasteSent {
		// Never typed: nothing can run, so nothing to linger for.
		effs := m.final(l, SendStatus{Status: StatusFailed, Reason: ReasonDeadlineNotStarted}, nil)
		return m.end(l, effs)
	}
	effs := m.final(l, SendStatus{Status: StatusFailed, Reason: ReasonDeadline}, nil)
	l.State = Lingering // row 40
	return effs
}

// EndedRecently: req ended here and is still remembered (Deliver ignores it).
func (m *Manager) EndedRecently(req string) bool {
	if l, ok := m.leases[req]; ok {
		return l.State == Ended
	}
	_, ok := m.ended[req]
	return ok
}

// Abandon: the caller can no longer type a pending lease's text at all (typed delivery was turned off for the
// session, or its binding is gone). A lease whose text was never typed ends as not started, with reason and one
// final status. A lease whose paste may have landed is left to the usual rows.
//
// A lease that went final while its paste was handed off (cancelled or past its deadline: lingering, or already
// ended) is no longer pending: nothing was typed for it, so it is handled as a skipped paste (the in-flight flags
// clear, a lingering lease ends) rather than left in flight to time out as unconfirmed.
func (m *Manager) Abandon(req, reason string) []Effect {
	l, ok := m.leases[req]
	if !ok {
		return nil
	}
	if !l.open() || l.State != Pending {
		if l.PasteInFlight {
			return m.PasteSkipped(req)
		}
		return nil
	}
	if l.PasteInFlight {
		// Its paste was handed to the caller, which reports it never started.
		l.PasteInFlight = false
		l.PasteSent = false
	}
	if l.PasteSent {
		return nil
	}
	effs := m.final(l, SendStatus{Status: StatusFailed, Reason: reason}, nil)
	return m.end(l, effs)
}

// Rehome moves a detached lease that was never handed to a paste to another process window of its session (the
// session was resumed in a new Claude process after a restart, and the server handed the request over again there).
// Nothing was ever typed for it, so it may be typed in the new window; both windows' guards follow.
func (m *Manager) Rehome(req, win string, pid int, procStart int64) []Effect {
	l, ok := m.leases[req]
	if !ok || !l.open() || l.State != Pending || !l.Detached || l.PasteSent || l.PasteInFlight || l.Window == win {
		return nil
	}
	old := l.Window
	l.Window, l.PID, l.ProcStart = win, pid, procStart
	m.win(win)
	effs := m.syncGuard(old, nil)
	return m.syncGuard(win, effs)
}

// Stale: row 41. One release ask per lease open past StaleAfter; no state change.
func (m *Manager) Stale() []Effect {
	var effs []Effect
	wins := make([]string, 0, len(m.windows))
	for win := range m.windows {
		wins = append(wins, win)
	}
	sort.Strings(wins) // deterministic effect order
	for _, win := range wins {
		if timedOut := m.pasteTimeouts(win); len(timedOut) > 0 {
			effs = m.pump(win, append(effs, timedOut...)) // the lock cleared: the next pending lease may go
		}
	}
	for _, l := range m.ordered() {
		if !l.open() || l.ReleaseAsked || m.now().Sub(l.Opened) < m.StaleAfter {
			continue
		}
		switch l.State {
		case Pending, Typed, Owned, Interrupted, Reported, Lingering, Reminded: // owned/reported (owner), stuck pending
			l.ReleaseAsked = true
			effs = append(effs, AskRelease{Request: l.Request, Window: l.Window})
		}
	}
	return effs
}

// Turn is the prompt id of the turn running in the window now ("" when none is known).
func (m *Manager) Turn(win string) string { return m.win(win).turn }

// Detach marks a pending, never-pasted lease as having no text the caller can type (its delivery was lost over a
// restart): it is not pasted until Attach, and its deadline ends it as not started (never as unconfirmed).
func (m *Manager) Detach(req string) []Effect {
	l, ok := m.leases[req]
	if !ok || l.State != Pending || l.PasteSent {
		return nil
	}
	l.Detached = true
	return nil
}

// Attach gives a detached lease its text again (the server handed the request over once more): it is pasted like
// any pending lease.
func (m *Manager) Attach(req string) []Effect {
	l, ok := m.leases[req]
	if !ok || l.State != Pending || !l.Detached {
		return nil
	}
	l.Detached = false
	return m.pump(l.Window, nil)
}

// PasteSkipped: the caller did not start a Paste (its checks failed, or another paste runs in the pane), so nothing
// was typed. The lease is pending again, unsent, and is pumped again after PasteRetryAfter; the paste lock clears.
//
// A lease that went final while its paste was handed off (cancelled or past its deadline, now lingering) has nothing
// that can run, so it ends; one that already ended just frees the lock.
func (m *Manager) PasteSkipped(req string) []Effect {
	l, ok := m.leases[req]
	if !ok || !l.PasteInFlight {
		return nil
	}
	if l.candidate != "" {
		// A turn already started with this task's prompt (the owner pressed Enter on it): it was typed after all.
		// Never typed again: it is an unconfirmed paste.
		return m.PasteResult(req, false)
	}
	l.PasteInFlight = false
	l.PasteSent = false
	switch l.State {
	case Pending:
		l.notBefore = m.now().Add(PasteRetryAfter)
		return m.pump(l.Window, nil)
	case Lingering:
		return m.endLingering(l, nil)
	}
	return m.pump(l.Window, nil)
}

// ReminderFailed: the caller could not type the reminder TypeText asked for (row 17), so nothing was typed. The
// lease goes back to the state it was reminded from and may be reminded at a later idle; the window's idle clock
// restarts.
func (m *Manager) ReminderFailed(req string) []Effect {
	l, ok := m.leases[req]
	if !ok || l.State != Reminded {
		return nil
	}
	from := l.RemindFrom
	if from == "" {
		from = Typed
	}
	l.State = from
	l.Reminded = false
	l.RemindFrom = ""
	m.touch(l.Window)
	return nil
}

// Restore loads leases saved by a previous daemon (rows 26 to 28): pending becomes typed + unverified (the crash
// may have hit mid-paste; never retype), the guard goes back on before any hook is answered, and leases whose
// process is gone end as rows 24/25. alive checks pid + start time.
func (m *Manager) Restore(snap Snapshot, alive func(Lease) bool) []Effect {
	ls := snap.Leases
	var effs []Effect
	// Recently ended ids, from the saved set and the saved ended leases, oldest first and within EndedKeep, so
	// trims drop the oldest.
	ended := append([]EndedID(nil), snap.Ended...)
	for _, l := range ls {
		if l.State == Ended && l.Request != "" {
			ended = append(ended, EndedID{Request: l.Request, At: l.EndedAt})
		}
	}
	sort.SliceStable(ended, func(i, j int) bool { return ended[i].At.Before(ended[j].At) })
	for _, e := range ended {
		if e.Request != "" && m.now().Sub(e.At) < EndedKeep {
			m.rememberEnded(e.Request, e.At)
		}
	}
	dead := map[string]bool{}
	for i := range ls {
		l := ls[i]
		if l.Request == "" {
			continue
		}
		if l.Seq > m.seq {
			m.seq = l.Seq
		}
		if l.State == Ended {
			// Kept only for a late follow-up: no guard, no liveness.
			l.PasteInFlight = false
			if m.lateKept(&l) {
				m.leases[l.Request] = &l
			}
			continue
		}
		restorePending(&l)
		l.PasteInFlight = false // the old daemon's paste call is gone; its lease is typed + unverified now
		// A never-pasted pending lease is typed at the caller's next Screen/Deliver for the window (with a fresh
		// dialog read); Restore itself pastes nothing.
		m.leases[l.Request] = &l
		m.win(l.Window).unknown = true // no paste, Idle or Quiet until a fresh Screen/Deliver read
		if !alive(l) {
			dead[l.Request] = true
		}
	}
	for _, l := range m.ordered() {
		if l.open() {
			effs = m.syncGuard(l.Window, effs)
		}
	}
	// End the dead processes' leases with pastes held, as ProcessGone does; Restore never pumps.
	m.holdPumps++
	for _, l := range m.ordered() {
		if dead[l.Request] && l.open() {
			effs = m.endEarly(l, ReasonWindowClosed, effs)
			l.PasteInFlight = false
		}
	}
	m.holdPumps--
	return effs
}

// restorePending applies row 27 to a saved lease: a pending lease whose paste was handed off (sent or in
// flight) may have landed, so it becomes typed + unverified and is never retyped; a pending lease never handed to
// Paste stays pending and is typed normally.
func restorePending(l *Lease) {
	if l.State == Pending && (l.PasteSent || l.PasteInFlight) {
		l.State = Typed
		l.Unverified = true
		l.PasteSent = true
	}
}

// capText cuts s to at most n bytes on a rune boundary.
func capText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
