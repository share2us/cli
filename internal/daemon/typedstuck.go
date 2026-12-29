// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"strings"
	"sync"
	"time"
)

// A typed hop is marked active BEFORE its text is pasted, and it ends only when its turn's Stop hook matches it. If the
// window dies or is replaced, or the pasted text never starts a turn, nothing would end it, and until injectHoldMax (24h)
// it guarded the whole session, owner's own input included (splashark, 2026-12-09: hop ec848875 pasted at 11:56:37, no
// turn ever ran, the guard stayed until the daemon restarted at 17:04). The watch below ends such a hop.

// typedIdleGrace: how long the window must sit idle, with the prompt never started, before the hop is given up. A hop
// queued behind the owner's own long turn is not idle (the screen is busy), so it is never given up for waiting.
var typedIdleGrace = 45 * time.Second

// typedIdleNeverStarted is typedStuckReason's answer for a window that sat idle without the hop's prompt starting.
const typedIdleNeverStarted = "The window for this session is idle and the prompt never started a turn (it was cleared or not submitted)."

// SharedHopNotRunReply ends an unreported hop whose prompt joined the owner's running turn, once the window sits idle
// without it: Claude ran it inside that turn, after it, merged with the owner's next prompt, or it was cleared, and no
// turn's text can be told apart from the owner's, so none is sent on (owner decision 2026-12-29). Not a success.
const SharedHopNotRunReply = "Your task was typed while the owner's own turn was running in that window, so its reply can't be told apart from the owner's work and is not sent back (the agent did not report it). Ask the owner for the result."

// typedDumpFailures: consecutive unreadable screens before the window is treated as gone.
var typedDumpFailures = 3

type typedStuckWatch struct {
	idleSince time.Time
	dumpFails int
}

type typedStuckInput struct {
	OwnerPID    int
	Alive       func(int) bool
	PromptBound bool // the hook saw the hop's prompt start a turn
	ScreenOK    bool // the window's screen could be read
	Busy        bool
	Dialog      bool
	// MayReturn: the hop's text may be back in the input (its prompt joined a running turn, or an Esc stopped its own
	// turn). While the input may hold it (InputMayBeHop) the window is not idle: that text could still be submitted.
	// Anything else in the input (the owner's own draft) doesn't hold it.
	MayReturn     bool
	InputMayBeHop bool
}

// typedStuckReason returns why a typed hop should be given up ("" while it is fine). Pure, so it is testable.
func typedStuckReason(w *typedStuckWatch, in typedStuckInput, now time.Time) string {
	if in.OwnerPID > 1 && in.Alive != nil && !in.Alive(in.OwnerPID) {
		return "The Claude window for this session closed before the turn finished."
	}
	if in.PromptBound {
		w.idleSince, w.dumpFails = time.Time{}, 0
		return ""
	}
	if !in.ScreenOK {
		w.dumpFails++
		if w.dumpFails >= typedDumpFailures {
			return "The window for this session can no longer be read, so the prompt never started a turn."
		}
		return ""
	}
	w.dumpFails = 0
	if in.Busy || in.Dialog || (in.MayReturn && in.InputMayBeHop) {
		w.idleSince = time.Time{}
		return ""
	}
	if w.idleSince.IsZero() {
		w.idleSince = now
		return ""
	}
	if now.Sub(w.idleSince) >= typedIdleGrace {
		return typedIdleNeverStarted
	}
	return ""
}

// typedStuckOutcome is the text a given-up hop reports: an unreported Shared hop the window sat idle without gets
// SharedHopNotRunReply; one whose own turn an Esc stopped gets typedInterruptedReason.
func typedStuckOutcome(reason string, shared, interrupted bool) string {
	switch {
	case reason != typedIdleNeverStarted:
		return reason
	case shared:
		return SharedHopNotRunReply
	case interrupted:
		return typedInterruptedReason
	}
	return reason
}

// inputMayHoldHop: the input could be the hop's text put back by an Esc: its header or request id is in it, or it is
// a folded paste (Claude shows a long paste as "[Pasted text #N +L lines]", which hides what it is).
func inputMayHoldHop(input, requestID string) bool {
	return strings.Contains(input, "[Share2Us]") || strings.Contains(input, requestID) || strings.Contains(input, "[Pasted text")
}

// typedStuck applies typedStuckReason to the window screen this tick already read (see approvalWatch).
func (rt *Runtime) typedStuck(w *typedStuckWatch, requestID, session, screen string, screenOK bool) string {
	in := typedStuckInput{OwnerPID: rt.hub().ownerPID(requestID), Alive: processAlive, PromptBound: TypedGuardPromptID(session) != "",
		ScreenOK: screenOK, MayReturn: TypedGuardShared(session) || TypedGuardInterrupted(session)}
	if screenOK {
		st := parseClaudeScreen(screen)
		in.Busy, in.Dialog = st.Busy, st.Dialog
		in.InputMayBeHop = !st.InputEmpty && inputMayHoldHop(st.Input, requestID)
	}
	return typedStuckReason(w, in, time.Now())
}

// pausedLogEvery: the "typed delivery paused" line is logged once per session and reason in this window. The pause is
// retried every few seconds, which wrote it 469 times in 24 minutes (splashark, 2026-12-04).
const pausedLogEvery = 10 * time.Minute

type pausedLogGate struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// allow reports whether key may be logged at now, and records it when it may.
func (g *pausedLogGate) allow(key string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == nil {
		g.last = map[string]time.Time{}
	}
	if at, ok := g.last[key]; ok && now.Sub(at) < pausedLogEvery {
		return false
	}
	g.last[key] = now
	return true
}
