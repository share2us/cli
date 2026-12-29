// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"sort"
	"time"
)

// A delivered request keeps the read-only guard on its session until it is completed (the agent's report,
// or the end of its turn for a typed hop). The guard applies to the owner's own input in that session too,
// so a request that never completes (an agent that answered in the channel instead of calling report, or a
// session that was resumed or restarted) used to hold it for up to injectHoldMax (24 hours) with no way out
// and no message saying so. These helpers make that state visible and releasable (owner, 2026-12-09).

// GuardInfo describes one request that is holding a session's guard.
type GuardInfo struct {
	Session string    `json:"session"`
	Request string    `json:"request"`
	Channel bool      `json:"channel"`
	Since   time.Time `json:"since"`
	// Turns: turns that ended since a channel request was picked up, none of them its report.
	Turns int `json:"turns,omitempty"`
}

// holderInfo is the oldest request holding session's guard (zero value when none).
type holderInfo struct {
	ID      string
	Channel bool
	Since   time.Time
}

func (h *channelHub) holder(session string) holderInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	var best holderInfo
	for id := range h.active[session] {
		t := h.since[id]
		if best.ID == "" || (!t.IsZero() && t.Before(best.Since)) {
			best = holderInfo{ID: id, Channel: h.channel[id], Since: t}
		}
	}
	return best
}

// dropOtherProcess ends the requests of session that were running in a different Claude process than the
// caller once that process is gone (exited, or its pid reused): nothing can report them. Their senders are told
// what happened. A request whose process still runs (the session is open in two windows) keeps its guard: that
// process can still report it.
func (h *channelHub) dropOtherProcess(session string, claudePID int) {
	if session == "" || claudePID <= 1 {
		return
	}
	// This runs on every guarded tool call, so it only checks liveness (cheap). A process that is alive but switched
	// to another session in place is found by the guard sweep (dropMoved), off the hook's path.
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.active[session] {
		if pid := h.activePID[id]; pid > 1 && pid != claudePID && h.processGoneLocked(id, processAlive) {
			h.endLocked(id, "This session was resumed or restarted before the agent reported a result for the request.")
		}
	}
}

// dropMoved ends channel requests whose Claude process is alive but now holds another session (/resume inside the
// same window): it can no longer report them. Run from the guard sweep; it asks Claude only when something is held.
// Returns how many ended.
func (h *channelHub) dropMoved() int {
	h.mu.Lock()
	held := len(h.active) > 0
	lookup := h.procSessions
	h.mu.Unlock()
	if !held {
		return 0
	}
	if lookup == nil {
		lookup = func() (map[int]map[string]bool, error) { return discoverClaudePIDSessions(context.Background()) }
	}
	byPID, err := lookup()
	if err != nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for session, ids := range h.active {
		for id := range ids {
			pid := h.activePID[id]
			if pid <= 1 {
				continue
			}
			// Only a process listed with sessions, none of them this one, has moved. A typed hop is ended too
			// (endLocked tells its waiting goroutine why).
			if sessions, listed := byPID[pid]; listed && len(sessions) > 0 && !sessions[session] {
				h.endLocked(id, "This session was resumed or restarted before the agent reported a result for the request.")
				n++
			}
		}
	}
	return n
}

// Guards lists every request currently holding a session's guard, oldest first.
func (h *channelHub) Guards() []GuardInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []GuardInfo
	for session, ids := range h.active {
		for id := range ids {
			out = append(out, GuardInfo{Session: session, Request: id, Channel: h.channel[id], Since: h.since[id], Turns: h.turns[id]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

// Release ends a request that is holding a guard because its owner says it is finished. The sender is told the owner
// released it, unless the agent already reported: then the sender gets that report (a typed hop's noted as ended
// early). Returns false when no such request is active.
func (h *channelHub) Release(requestID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	session, ok := h.owner[requestID]
	if !ok {
		return false
	}
	if _, active := h.active[session][requestID]; !active {
		return false
	}
	h.endLocked(requestID, "The owner released this request before the agent reported a result.")
	return true
}

// finishLocked hands the sender a final text and forgets the request. h.mu is held.
func (h *channelHub) finishLocked(requestID, text string) {
	if r, ok := h.result[requestID]; ok {
		select {
		case r <- annotateDenied(text, h.denied[requestID], h.awaiting[requestID]):
		default:
		}
	}
	h.forget(requestID)
}

// endLocked ends an active request for a reason the sender is told. A channel request the agent already reported
// (its turn had not ended yet) is answered with that report instead: the work was done, and the sender gets it. A channel request is answered through its result
// channel; a typed hop is told to stop waiting (its own goroutine reports it as failed with this reason, and clears the
// on-disk typed marker). h.mu is held.
func (h *channelHub) endLocked(requestID, reason string) {
	if h.channel[requestID] {
		if out, ok := h.reported[requestID]; ok {
			reason = out
		}
		h.finishLocked(requestID, reason)
		return
	}
	if out, ok := h.reported[requestID]; ok {
		// A typed hop the agent already answered: the sender gets that answer (noted as ended early), not a failure.
		h.finishLocked(requestID, typedReportForSender(out, typedEndedEarlyNote))
		return
	}
	if abort, ok := h.aborted[requestID]; ok {
		h.endReason[requestID] = reason
		close(abort)
		delete(h.aborted, requestID)
	}
	h.forget(requestID)
}

// takeEndReason returns (once) why the daemon ended a typed request, "" when it was an ordinary abandon.
func (h *channelHub) takeEndReason(requestID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.endReason[requestID]
	delete(h.endReason, requestID)
	return r
}

// ownerPID is the Claude process a request runs in (0 when not known).
func (h *channelHub) ownerPID(requestID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.activePID[requestID]
}

// dropDead ends every active CHANNEL request whose Claude process no longer exists: nothing can report it, and it
// would otherwise guard the session until injectHoldMax. (A typed hop watches its own window, see typedStuck.)
func (h *channelHub) dropDead(alive func(int) bool) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, ids := range h.active {
		for id := range ids {
			if h.channel[id] && h.processGoneLocked(id, alive) {
				h.endLocked(id, "The Claude session ended before the agent reported a result for the request.")
				n++
			}
		}
	}
	return n
}

// staleGuardAfter: how long a channel request must have held a guard (with a turn ended since) before the owner is told.
var staleGuardAfter = 10 * time.Minute

// staleChannelGuards returns the channel requests that have held a guard for at least minAge, with at least one turn
// ended since they were picked up, and that the owner has not been told about yet (each is returned once). A channel
// request is completed only by the agent's report; one whose agent answered some other way stays until released, and
// the guard applies to the owner's own prompts in that session too, so it is surfaced instead of left silent.
func (h *channelHub) staleChannelGuards(now time.Time, minAge time.Duration) []GuardInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []GuardInfo
	for session, ids := range h.active {
		for id := range ids {
			if !h.channel[id] || h.told[id] || h.turns[id] < 1 {
				continue
			}
			since := h.since[id]
			if since.IsZero() || now.Sub(since) < minAge {
				continue
			}
			h.told[id] = true
			out = append(out, GuardInfo{Session: session, Request: id, Channel: true, Since: since, Turns: h.turns[id]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

// staleGuardMessage is the desktop notification for a stale channel guard. asked: the owner was also asked in the app.
func staleGuardMessage(g GuardInfo, now time.Time, asked bool) (title, body string) {
	short := g.Session
	if len(short) > 8 {
		short = short[:8]
	}
	held := now.Sub(g.Since).Round(time.Minute)
	body = "A delivered request has kept session " + short + " read-only for " + held.String() + " (including your own prompts there). "
	if asked {
		body += "Approve its release in the Share2Us app or on the portal. If it is finished you can also run: s2u agent release " + g.Request
	} else {
		body += "If it is finished, run: s2u agent release " + g.Request
	}
	return "Share2Us: a request is still holding a guard", body
}
