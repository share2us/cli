// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/share2us/cli-core/daemonctl"
)

// The Share2Us channel (owner, 2026-09-29): a Claude session started through
// `s2u claude` loads `s2u agent channel`, an MCP channel server. It polls the
// daemon for hops addressed to its session and pushes them INTO that open
// session, where its owner reads the prompt and the work. The hub below is the
// daemon's side of that: who is listening, what is queued for them, and what
// came back.

// ChannelDelivery is one hop handed to a session's channel.
type ChannelDelivery struct {
	RequestID string `json:"request_id"`
	Prompt    string `json:"prompt"`
	From      string `json:"from,omitempty"`
	// Strict: the daemon runs agents read-only (--agent-strict); the hook
	// enforces that too while this hop is in progress.
	Strict bool `json:"-"`
	// Kind "result": a notice that a request this session SENT finished. Not a task:
	// nothing is tracked, guarded or reported for it.
	Kind string `json:"kind,omitempty"`
}

// channelAlive is how recently a channel must have polled to count as listening.
const channelAlive = 5 * time.Second

type channelHub struct {
	mu           sync.Mutex
	seen         map[string]time.Time                    // session -> last poll
	seenPID      map[string]int                          // session -> Claude process behind last poll
	queue        map[string][]ChannelDelivery            // session -> not yet picked up
	picked       map[string]chan struct{}                // request -> closed when picked up
	result       map[string]chan string                  // request -> the result, once
	aborted      map[string]chan struct{}                // typed request -> closed if owner abandons the turn
	active       map[string]map[string]bool              // session -> requests in progress
	activePID    map[string]int                          // request -> Claude process running this hop
	owner        map[string]string                       // request -> session
	guard        map[string]bool                         // session -> SessionStart hook proved loaded
	guardPID     map[string]int                          // session -> Claude process whose hook registered
	proven       map[string]bool                         // session -> a channel-delivered request was answered via report
	channel      map[string]bool                         // request -> requires an explicit report, never Stop
	reported     map[string]string                       // request -> result, held until the guarded turn ends
	denied       map[string][]string                     // request -> tool uses the guard refused during it
	awaiting     map[string][]string                     // request -> refused uses its owner is still deciding (with the approval page)
	since        map[string]time.Time                    // request -> when it became active (shown by `s2u agent guards`)
	endReason    map[string]string                       // typed request -> why the daemon ended it (read once by the hop that waits on it)
	turns        map[string]int                          // channel request -> turns that ended since it was picked up without a report
	told         map[string]bool                         // channel request -> the owner was already notified that it holds the guard
	releaseAsk   map[string]string                       // consent request id -> the held request the owner was asked to release (guardask.go)
	asked        map[string]bool                         // held request -> the owner was asked in the app to release it
	askTried     map[string]time.Time                    // held request -> when an ask was last tried
	askErrs      map[string]int                          // consent request id -> consecutive failures reading its answer
	pidStart     map[string]uint64                       // channel request -> start marker of its Claude process (tells a reused pid apart)
	restored     map[string]bool                         // channel request restored after a restart, not yet handed over again (guardpersist.go)
	adoptBy      time.Time                               // restored requests not handed over by then become orphans
	requeued     bool                                    // the server was asked for its waiting tasks back since start
	restoredAt   time.Time                               // when holds were restored (bounds them when the bridge never runs)
	orphaned     map[string]bool                         // restored request the server did not hand back: guarded until its turn ends or the session idles
	tombstone    map[string]restoredEnd                  // restored request that ended before it was handed back: its final text, for adopt
	requeuedAt   time.Time                               // when the server took the requeue
	stopping     bool                                    // the daemon is stopping: saved holds are no longer removed
	lastSaved    map[string]savedHold                    // what was last written (kept while stopping)
	procSessions func() (map[int]map[string]bool, error) // pid -> sessions of running Claude processes (nil: claude agents)
	keepOnStop   map[string]bool                         // ended while stopping with its result never taken: kept on disk
	persist      func(holdsFile)                         // writes the held channel requests (nil: memory only, as in tests)
}

func newChannelHub() *channelHub {
	return &channelHub{
		seen: map[string]time.Time{}, seenPID: map[string]int{}, queue: map[string][]ChannelDelivery{},
		picked: map[string]chan struct{}{}, result: map[string]chan string{}, aborted: map[string]chan struct{}{},
		active: map[string]map[string]bool{}, activePID: map[string]int{}, owner: map[string]string{},
		guard: map[string]bool{}, guardPID: map[string]int{}, proven: map[string]bool{}, channel: map[string]bool{},
		reported: map[string]string{}, denied: map[string][]string{}, awaiting: map[string][]string{}, since: map[string]time.Time{}, endReason: map[string]string{},
		turns: map[string]int{}, told: map[string]bool{}, releaseAsk: map[string]string{}, asked: map[string]bool{}, askTried: map[string]time.Time{}, askErrs: map[string]int{},
		pidStart: map[string]uint64{}, restored: map[string]bool{}, orphaned: map[string]bool{}, tombstone: map[string]restoredEnd{},
	}
}

func (h *channelHub) markGuardReady(session string, claudePID int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if session != "" && claudePID > 1 {
		h.guard[session] = true
		h.guardPID[session] = claudePID
		delete(h.proven, session)
	}
}

func (h *channelHub) guardRegistered(session string, claudePID int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return session != "" && claudePID > 1 && h.guard[session] && h.guardPID[session] == claudePID
}

// channelReady is separate from guardedAlive: polling and hooks do not prove
// Claude can receive notifications. A typed request's report proves only the
// report tool, not channel delivery; only a channel-delivered request can
// establish readiness. Each channel request still needs its own report.
func (h *channelHub) channelReady(session string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen, ok := h.seen[session]
	return ok && time.Since(seen) < channelAlive && h.guard[session] && h.guardPID[session] > 1 && h.seenPID[session] == h.guardPID[session] && h.proven[session]
}

// guardedAlive proves both halves started by `s2u claude` are present: the
// channel is polling now and its settings ran the SessionStart guard hook.
func (h *channelHub) guardedAlive(session string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen, ok := h.seen[session]
	return ok && time.Since(seen) < channelAlive && h.guard[session] && h.guardPID[session] > 1 && h.seenPID[session] == h.guardPID[session]
}

// alive reports whether a channel for session polled recently.
func (h *channelHub) alive(session string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.seen[session]
	return ok && time.Since(t) < channelAlive
}

// deliver queues d for session's channel. picked closes when the channel takes
// it; result yields what the agent explicitly reported for this request.
func (h *channelHub) deliver(session string, d ChannelDelivery) (picked <-chan struct{}, result <-chan string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.occupied(session) {
		return nil, nil, false
	}
	p, r := make(chan struct{}), make(chan string, 1)
	h.queue[session] = append(h.queue[session], d)
	h.picked[d.RequestID], h.result[d.RequestID], h.owner[d.RequestID] = p, r, session
	h.channel[d.RequestID] = true
	return p, r, true
}

// withdrawQueued takes back a delivery its channel has not picked up yet: true when it was still queued (it never
// reached Claude). False when it was picked meanwhile: it then stays, held and saved, as a running request.
func (h *channelHub) withdrawQueued(session, requestID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, waiting := h.picked[requestID]; !waiting {
		return false
	}
	q := h.queue[session][:0]
	for _, d := range h.queue[session] {
		if d.RequestID != requestID {
			q = append(q, d)
		}
	}
	h.queue[session] = q
	delete(h.picked, requestID)
	h.forget(requestID)
	return true
}

// beginTyped marks a hop active before any bytes are pasted. That makes the
// PreToolUse hook enforce its guardrails even if the owner submits the text in
// the small interval before the daemon's post-paste check. One session accepts
// exactly one queued or active hop.
func (h *channelHub) beginTyped(session string, d ChannelDelivery) (<-chan string, <-chan struct{}, bool) {
	return h.beginTypedForProcess(session, d, 0)
}

func (h *channelHub) beginTypedForProcess(session string, d ChannelDelivery, claudePID int) (<-chan string, <-chan struct{}, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.occupied(session) {
		return nil, nil, false
	}
	r := make(chan string, 1)
	abort := make(chan struct{})
	if h.active[session] == nil {
		h.active[session] = map[string]bool{}
	}
	h.active[session][d.RequestID] = d.Strict
	h.activePID[d.RequestID] = claudePID
	h.since[d.RequestID] = time.Now()
	h.result[d.RequestID], h.owner[d.RequestID] = r, session
	h.aborted[d.RequestID] = abort
	return r, abort, true
}

// abandonTyped ends only the typed request whose prompt is no longer the last
// human turn. It never reports success and cannot alter a channel delivery.
func (h *channelHub) abandonTyped(session, requestID string) bool {
	if session == "" || requestID == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.owner[requestID] != session || h.channel[requestID] {
		return true // idempotent after daemon restart or an earlier abandonment
	}
	if abort, ok := h.aborted[requestID]; ok {
		close(abort)
	}
	h.forget(requestID)
	return true
}

func (h *channelHub) abandonTypedFromCaller(session, requestID string, claudePID int) bool {
	if h.requestSession(requestID) != session || !h.requestOwnedByProcess(requestID, claudePID) {
		return false
	}
	h.mu.Lock()
	out, reported := h.reported[requestID]
	if reported && !h.channel[requestID] {
		// The agent answered it, so it ran (alone, queued, or inside another turn), and a hook only abandons at a
		// turn end or once a later turn runs: it is over. Its sender gets the report, not a failure.
		h.finishLocked(requestID, typedReportForSender(out))
		h.mu.Unlock()
		return true
	}
	h.mu.Unlock()
	return h.abandonTyped(session, requestID)
}

// endTypedFromCaller ends one typed request its own Claude process says is over (reason for its sender), without a
// turn end: nothing else in the session is completed or counted. A request the agent reported ends with its report.
func (h *channelHub) endTypedFromCaller(session, requestID, reason string, claudePID int) bool {
	if session == "" || requestID == "" || reason == "" ||
		h.requestSession(requestID) != session || !h.requestOwnedByProcess(requestID, claudePID) {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.channel[requestID] {
		return false
	}
	if out, reported := h.reported[requestID]; reported {
		h.finishLocked(requestID, typedReportForSender(out))
		return true
	}
	h.endLocked(requestID, reason)
	return true
}

// typedReportForSender: a typed window is asked to answer with the report tool, so the answer is scanned like a
// transcript reply before it leaves the device (a hit withholds it whole).
func typedReportForSender(out string) string {
	return replyForSender(out)
}

// typedInterruptedReason is what the sender of a typed hop hears when its turn was stopped in its window.
const typedInterruptedReason = "The turn was stopped in its window before the agent reported a result."

// occupied is called with h.mu held.
func (h *channelHub) occupied(session string) bool {
	if len(h.active[session]) != 0 {
		return true
	}
	// A result notice is not a task: one the window never collected (it closed, or its channel
	// stopped polling) used to keep the session busy for good, so no task could be typed into it.
	for _, d := range h.queue[session] {
		if d.Kind != ChannelKindResult {
			return true
		}
	}
	return false
}

// abandonAllTyped ends every typed request still open in session and returns their ids
// (Force send closes whatever was in the window before it).
func (h *channelHub) abandonAllTyped(session string) []string {
	h.mu.Lock()
	var ids []string
	for id := range h.active[session] {
		if !h.channel[id] {
			ids = append(ids, id)
		}
	}
	h.mu.Unlock()
	for _, id := range ids {
		h.abandonTyped(session, id)
	}
	return ids
}

// withdraw takes back a delivery its channel never picked up.
func (h *channelHub) withdraw(session, requestID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := h.queue[session][:0]
	for _, d := range h.queue[session] {
		if d.RequestID != requestID {
			q = append(q, d)
		}
	}
	h.queue[session] = q
	h.forget(requestID)
}

// poll is the channel asking for its session's hops: it marks the channel
// alive and hands over (and marks in progress) whatever is queued.
func (h *channelHub) poll(session string, claudePID int) []ChannelDelivery {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen[session] = time.Now()
	h.seenPID[session] = claudePID
	// A resumed Claude process may reuse the session ID while an old delivery
	// remains queued. Do not hand it a prompt until its own hook registers.
	if h.guard[session] && h.guardPID[session] != claudePID {
		return nil
	}
	out := h.queue[session]
	delete(h.queue, session)
	for _, d := range out {
		if d.Kind == ChannelKindResult {
			continue
		}
		if p, ok := h.picked[d.RequestID]; ok {
			close(p)
			delete(h.picked, d.RequestID)
		}
		if h.active[session] == nil {
			h.active[session] = map[string]bool{}
		}
		h.active[session][d.RequestID] = d.Strict
		h.activePID[d.RequestID] = claudePID
		h.since[d.RequestID] = time.Now()
	}
	if len(out) > 0 {
		h.saveLocked()
	}
	return out
}

const ChannelKindResult = "result"

// activeRequest is a request in progress in session ("" when none).
func (h *channelHub) activeRequest(session string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.active[session] {
		return id
	}
	return ""
}

// recordDenied notes a refused tool use against every request in progress in session;
// approval is the owner's approval page when they're still deciding (ADR-052).
func (h *channelHub) recordDenied(session, what, approval string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.active[session] {
		if approval != "" {
			if len(h.awaiting[id]) < 10 {
				h.awaiting[id] = append(h.awaiting[id], what+" (approve: "+approval+")")
			}
			continue
		}
		if len(h.denied[id]) < 10 {
			h.denied[id] = append(h.denied[id], what)
		}
	}
	h.saveLocked() // a restart must not turn a blocked turn into a plain success
}

// annotateDenied puts the guard's refusals first, so a turn that was blocked never reads
// as a plain success to its sender.
func annotateDenied(out string, denied, awaiting []string) string {
	prefix := ""
	if len(awaiting) > 0 {
		prefix += "Waiting for the target owner's approval: " + strings.Join(awaiting, "; ") +
			". They were asked by email and in the Share2Us portal. If they allow it, the task continues on the target and the sender gets a new result automatically; nothing needs to be resent.\n\n"
	}
	if len(denied) > 0 {
		prefix += "Blocked on the target: its Share2Us guard refused " + strings.Join(denied, "; ") +
			". The result below may be incomplete; the target's owner can run it, or allow it in that project's rules.\n\n"
	}
	return prefix + out
}

// DescribeToolUse is a short, single-line name for a tool call ("`share2us agent hops`").
func DescribeToolUse(tool string, input map[string]any) string {
	if cmd, ok := input["command"].(string); ok && tool == "Bash" {
		cmd = strings.Join(strings.Fields(cmd), " ")
		if r := []rune(cmd); len(r) > 80 {
			cmd = string(r[:80]) + "…"
		}
		return "`" + cmd + "`"
	}
	if p, ok := input["file_path"].(string); ok {
		return tool + " " + p
	}
	return tool
}

// notice queues a result notice for a session whose channel is listening now; false
// when nobody is listening (the desktop notification and the results log still have it).
func (h *channelHub) notice(session string, d ChannelDelivery) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.seen[session]; !ok || time.Since(t) > channelAlive {
		return false
	}
	d.Kind = ChannelKindResult
	// Keep at most maxQueuedNotices uncollected notices per session (the oldest go first; the
	// results log and the desktop notification still have them).
	q := h.queue[session]
	notices := 0
	for _, x := range q {
		if x.Kind == ChannelKindResult {
			notices++
		}
	}
	if notices >= maxQueuedNotices {
		for i, x := range q {
			if x.Kind == ChannelKindResult {
				q = append(q[:i:i], q[i+1:]...)
				break
			}
		}
	}
	h.queue[session] = append(q, d)
	return true
}

const maxQueuedNotices = 20

// report records the agent's result for a request (the channel's report tool).
func (h *channelHub) report(requestID, text string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.result[requestID]
	if !ok {
		return false
	}
	session := h.owner[requestID]
	if _, active := h.active[session][requestID]; !active || strings.TrimSpace(text) == "" {
		return false
	}
	if _, already := h.reported[requestID]; already {
		return false
	}
	if h.channel[requestID] {
		h.proven[session] = true
	}
	h.reported[requestID] = text
	h.saveLocked()
	return true
}

func (h *channelHub) reportFromCaller(requestID, text string, claudePID int) bool {
	if !h.requestOwnedByProcess(requestID, claudePID) {
		return false
	}
	return h.report(requestID, text)
}

// turnEnded releases the guard only after the turn ends. A report may be sent
// early in the turn and must not make subsequent tools unguarded. Channel
// requests require their own explicit report before any Stop can complete them.
func (h *channelHub) turnEnded(session string) {
	h.turnEndedForHook(session, "", false)
}

// turnEndedForHook requires the last human transcript prompt to match a typed
// request before that request can complete. Channel requests still require an
// explicit report, independently of Stop.
func (h *channelHub) turnEndedForHook(session, requestID string, verifyTyped bool) {
	h.turnEndedBy(session, requestID, verifyTyped, 0, "", false)
}

// reply is the agent's last transcript message for requestID, used as that typed
// request's result when the agent sent no channel report.
func (h *channelHub) turnEndedForCaller(session, requestID string, verifyTyped bool, claudePID int, reply string) []string {
	return h.turnEndedBy(session, requestID, verifyTyped, claudePID, reply, false)
}

// turnEndedBy ends what a turn end (a Stop, or an Interrupt when interrupted) completes, and returns the typed
// requests it ended, so the hook drops their on-disk markers.
//
// A typed request the agent reported ends at the first turn end after its report, whatever turn the hook took it
// for: only one main turn runs at a time, so that is the end of the turn that handled it (it may have run on its
// own, queued behind another turn, or inside it). Turn ids can't tell these apart: a prompt typed while a turn runs
// gets that turn's prompt_id (checked live on Claude Code 2.1.358, 2026-12-29).
//
// An unreported typed request ends only when the hook names it (requestID); after an interrupt its sender is told
// the turn was stopped.
func (h *channelHub) turnEndedBy(session, requestID string, verifyTyped bool, claudePID int, reply string, interrupted bool) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var ended []string
	for id := range h.active[session] {
		if claudePID > 1 && h.activePID[id] != claudePID {
			continue
		}
		out, reported := h.reported[id]
		if verifyTyped && !h.channel[id] && id != requestID && !reported {
			continue
		}
		if !h.channel[id] {
			ended = append(ended, id)
			if interrupted && !reported {
				h.endLocked(id, typedInterruptedReason)
				continue
			}
		}
		if h.channel[id] && !reported && h.orphaned[id] {
			h.forget(id) // its task is gone from the server; the turn that ran it is over now
			continue
		}
		if h.channel[id] && !reported {
			h.turns[id]++ // counted so the owner can be told when it is still holding the guard (staleChannelGuards)
			continue      // an unrelated owner turn is not this request's report
		}
		if !reported && id == requestID && reply != "" {
			out = replyForSender(reply)
		} else if reported && !h.channel[id] {
			out = typedReportForSender(out)
		}
		if r, ok := h.result[id]; ok {
			r <- annotateDenied(out, h.denied[id], h.awaiting[id])
		}
		h.forget(id)
	}
	h.saveLocked() // turns counted above
	return ended
}

// guarded reports whether a delivered hop is in progress in session, so the
// PreToolUse hook applies the hop's guardrails to what the agent does now, and
// whether any of them must run read-only.
func (h *channelHub) guarded(session string) (active, strict bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.active[session] {
		strict = strict || s
	}
	return len(h.active[session]) > 0, strict
}

func (h *channelHub) requestSession(requestID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.owner[requestID]
}

func (h *channelHub) requestOwnedByProcess(requestID string, claudePID int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return claudePID > 1 && h.activePID[requestID] == claudePID
}

// forget drops every record of a request. Callers hold h.mu.
func (h *channelHub) forget(requestID string) {
	wasChannel := h.channel[requestID]
	delete(h.channel, requestID)
	delete(h.aborted, requestID)
	delete(h.reported, requestID)
	delete(h.denied, requestID)
	delete(h.awaiting, requestID)
	delete(h.activePID, requestID)
	delete(h.since, requestID)
	delete(h.turns, requestID)
	delete(h.told, requestID)
	delete(h.asked, requestID)
	delete(h.askTried, requestID)
	delete(h.pidStart, requestID)
	if h.stopping && wasChannel {
		// The daemon is stopping: keep the hold on disk only when its result was never taken (nobody will send it).
		if r := h.result[requestID]; r != nil && len(r) > 0 {
			if h.keepOnStop == nil {
				h.keepOnStop = map[string]bool{}
			}
			h.keepOnStop[requestID] = true
		}
	}
	if h.restored[requestID] {
		// Ended before the server handed it back: keep its final text, so the hand-over reports that instead of
		// delivering the task again. Nobody reads a restored request's result before it is adopted, so whatever
		// was sent to it (the real result) is taken back out here.
		text := "The request ended while Share2Us on the target device restarted."
		if r := h.result[requestID]; r != nil {
			select {
			case v := <-r:
				text = v
			default:
			}
		}
		h.tombstone[requestID] = restoredEnd{Request: requestID, Session: h.owner[requestID], Text: text}
	}
	delete(h.restored, requestID)
	delete(h.orphaned, requestID)
	// An ask about a request that ended is moot: forget it (it is not settled into a release of a later request).
	for consent, req := range h.releaseAsk {
		if req == requestID {
			delete(h.releaseAsk, consent)
			delete(h.askErrs, consent)
		}
	}
	if s, ok := h.owner[requestID]; ok {
		delete(h.active[s], requestID)
		if len(h.active[s]) == 0 {
			delete(h.active, s)
		}
	}
	delete(h.picked, requestID)
	delete(h.result, requestID)
	delete(h.owner, requestID)
	h.saveLocked()
}

// channelControl accepts a state-changing channel op only from a process inside
// the Claude session it names. The control token alone authenticates the user,
// not the session: another same-user process can read it too.
func (h *channelHub) channelControl(req daemonctl.Request, callerSessionPID func(int, string) int) (daemonctl.Response, bool) {
	callerPID := func(session string) int {
		if session == "" || callerSessionPID == nil {
			return 0
		}
		return callerSessionPID(req.PeerPID, session)
	}
	switch req.Op {
	case "channel-poll":
		session := req.Args["session"]
		pid := callerPID(session)
		if pid <= 1 {
			return daemonctl.Response{Err: "caller is not in the claimed Claude session"}, true
		}
		b, _ := json.Marshal(h.poll(session, pid))
		return daemonctl.Response{OK: true, Data: b}, true
	case "channel-report":
		pid := callerPID(h.requestSession(req.Args["request_id"]))
		if pid <= 1 {
			return daemonctl.Response{Err: "caller does not own this request"}, true
		}
		return daemonctl.Response{OK: h.reportFromCaller(req.Args["request_id"], req.Args["result"], pid)}, true
	case "channel-turn-ended", "channel-turn-interrupted":
		// channel-turn-interrupted: an Interrupt hook (Esc), a turn end with no Stop. Its own op, so a daemon
		// older than the hook refuses it instead of reading it as a Stop with an empty reply.
		session := req.Args["session"]
		pid := callerPID(session)
		if pid <= 1 {
			return daemonctl.Response{Err: "caller is not in the claimed Claude session"}, true
		}
		if requestID := req.Args["request_id"]; requestID != "" &&
			(h.requestSession(requestID) != session || !h.requestOwnedByProcess(requestID, pid)) {
			return daemonctl.Response{Err: "caller does not own this request"}, true
		}
		ended := h.turnEndedBy(session, req.Args["request_id"], true, pid, req.Args["reply"], req.Op == "channel-turn-interrupted")
		b, _ := json.Marshal(ended)
		return daemonctl.Response{OK: true, Data: b}, true
	case "channel-end-typed":
		pid := callerPID(req.Args["session"])
		if pid <= 1 {
			return daemonctl.Response{Err: "caller is not in the claimed Claude session"}, true
		}
		return daemonctl.Response{OK: h.endTypedFromCaller(req.Args["session"], req.Args["request_id"], req.Args["reason"], pid)}, true
	case "channel-abandon-typed":
		pid := callerPID(req.Args["session"])
		if pid <= 1 {
			return daemonctl.Response{Err: "caller is not in the claimed Claude session"}, true
		}
		return daemonctl.Response{OK: h.abandonTypedFromCaller(req.Args["session"], req.Args["request_id"], pid)}, true
	case "channel-alive":
		return daemonctl.Response{OK: h.guardedAlive(req.Args["session"])}, true
	case "channel-ready":
		return daemonctl.Response{OK: h.channelReady(req.Args["session"])}, true
	case "channel-guard-ready":
		pid := callerPID(req.Args["session"])
		if pid <= 1 {
			return daemonctl.Response{Err: "caller is not in the claimed Claude session"}, true
		}
		h.markGuardReady(req.Args["session"], pid)
		return daemonctl.Response{OK: req.Args["session"] != ""}, true
	case "channel-guard-registered":
		session := req.Args["session"]
		return daemonctl.Response{OK: h.guardRegistered(session, callerPID(session))}, true
	case "channel-denied":
		h.recordDenied(req.Args["session"], req.Args["what"], req.Args["approval"])
		return daemonctl.Response{OK: true}, true
	case "channel-guarded":
		session := req.Args["session"]
		// A guard entry owned by an earlier Claude process (the session was resumed or restarted) can never be
		// completed by this one, so it must not keep guarding the owner's own input.
		h.dropOtherProcess(session, callerPID(session))
		h.dropDead(processAlive)
		active, strict := h.guarded(session)
		holder := h.holder(session)
		b, _ := json.Marshal(map[string]any{"strict": strict, "request": holder.ID, "channel": holder.Channel, "since": holder.Since})
		return daemonctl.Response{OK: active, Data: b}, true
	}
	return daemonctl.Response{}, false
}

// replyForSender keeps a transcript reply from carrying a secret off this device: the
// agent never chose to send it (unlike a channel report), so a hit withholds it whole. A reply the scanner could
// not read in full (a NUL byte, invalid UTF-8, over its size limit) is withheld too.
// replyScanMargin: bytes past the result cap that replyForSender still scans (longer than any single-line key).
const replyScanMargin = 1024

func replyForSender(reply string) string {
	// Scan what is sent plus a margin, so a key the cap splits is still recognised, but text the sender never
	// receives (a long log's tail) can neither withhold the reply nor make the scan slow.
	res, err := scanSecrets([]byte(capTo(reply, maxReportedResult+replyScanMargin)))
	if err != nil || res.Skipped || res.Truncated || len(res.Findings) > 0 {
		return "The session finished, but its reply was withheld because it looks like it contains a secret. Ask its owner for the result."
	}
	// Scanned whole, cut afterwards: a credential the cut splits would no longer be recognised.
	return capReply(reply)
}
