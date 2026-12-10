// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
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
// caller: that process is gone, so nothing can report them. Their senders are told what happened.
func (h *channelHub) dropOtherProcess(session string, claudePID int) {
	if session == "" || claudePID <= 1 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.active[session] {
		if pid := h.activePID[id]; pid > 1 && pid != claudePID {
			h.endLocked(id, "This session was resumed or restarted before the agent reported a result for the request.")
		}
	}
}

// Guards lists every request currently holding a session's guard, oldest first.
func (h *channelHub) Guards() []GuardInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []GuardInfo
	for session, ids := range h.active {
		for id := range ids {
			out = append(out, GuardInfo{Session: session, Request: id, Channel: h.channel[id], Since: h.since[id]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

// Release ends a request that is holding a guard because its owner says it is finished. The sender is told
// the owner released it; nothing is reported as the agent's result. Returns false when no such request is active.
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

// endLocked ends an active request for a reason the sender is told. A channel request is answered through its result
// channel; a typed hop is told to stop waiting (its own goroutine reports it as failed with this reason, and clears the
// on-disk typed marker). h.mu is held.
func (h *channelHub) endLocked(requestID, reason string) {
	if h.channel[requestID] {
		h.finishLocked(requestID, reason)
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
			if pid := h.activePID[id]; h.channel[id] && pid > 1 && !alive(pid) {
				h.endLocked(id, "The Claude session ended before the agent reported a result for the request.")
				n++
			}
		}
	}
	return n
}
