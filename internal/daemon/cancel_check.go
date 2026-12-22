// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"time"

	clicore "github.com/share2us/cli-core"
)

// agentStatusClient is the optional read of a request's status (the real client has it).
type agentStatusClient interface {
	AgentInjectStatus(ctx context.Context, id string) (clicore.AgentInjectState, error)
}

// cancelledBySender reports whether the sender withdrew this request (s2u agent cancel).
// Read-only, and fails open to "not cancelled": an unreachable server must not drop a
// hop, and a cancel that raced delivery is still refused by the server's 409 later.
func cancelledBySender(ctx context.Context, client AgentClient, id string) bool {
	sc, ok := client.(agentStatusClient)
	if !ok {
		return false
	}
	st, err := sc.AgentInjectStatus(ctx, id)
	return err == nil && st.Status == "cancelled"
}

// forceRequested: the target agent's owner pressed Force send on this held request.
func forceRequested(ctx context.Context, client AgentClient, id string) bool {
	sc, ok := client.(agentStatusClient)
	if !ok {
		return false
	}
	st, err := sc.AgentInjectStatus(ctx, id)
	return err == nil && st.ForceRequested && st.Status != "cancelled"
}

// cancelPoll is how often a running task checks whether someone cancelled it (from the
// portal's task card, or `s2u agent cancel`).
var cancelPoll = 5 * time.Second

// watchCancel closes the returned channel when the request is cancelled while ctx lives.
func watchCancel(ctx context.Context, client AgentClient, id string) <-chan struct{} {
	out := make(chan struct{})
	go func() {
		t := time.NewTicker(cancelPoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if cancelledBySender(ctx, client, id) {
					close(out)
					return
				}
			}
		}
	}()
	return out
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// startPoll is how often a cancelled hop that is still queued behind the owner's turn is
// checked for having started, so it can be interrupted the moment it does.
var startPoll = 500 * time.Millisecond

// typedTurnStarted: the transcript proved the hop is running as its own turn, so an Escape stops the hop and
// nothing of the owner's. A hop Claude took into the owner's running turn is never interrupted: that turn is the
// owner's work, and its tools are refused instead until it ends.
func typedTurnStarted(session, request string) bool {
	return TypedGuardRequest(session) == request && TypedGuardPromptID(session) != "" && !TypedGuardAbsorbed(session)
}

// interruptTypedTurn stops a cancelled hop in an open window with one Escape, which is how
// Claude Code and Codex interrupt a turn (two would open Claude's rewind menu). A hop still
// queued behind the owner's own turn is never interrupted early (that would stop the owner's
// work): it is watched and interrupted as soon as it starts. Its marker stays until then, until
// its turn's own hook ends it, or until it leaves Claude's queue unrun.
func (rt *Runtime) interruptTypedTurn(ctx context.Context, deps Deps, session, request, zSession, zPane string) {
	// A Claude hop marked cancelled keeps its marker when this watch stops (the daemon stopping, or the deadline):
	// the window's hooks refuse its turn and end the marker themselves once its turn is over. Without the marker a
	// still-queued hop would run unguarded, since no prompt hook fires when Claude dequeues it.
	release := func() {
		if !TypedHopCancelled(session) {
			_ = EndTypedGuard(session, request)
		}
	}
	deadline := time.Now().Add(injectHoldMax)
	t := time.NewTicker(startPoll)
	defer t.Stop()
	for {
		if TypedGuardRequest(session) != request {
			return // the turn ended or the window closed
		}
		if HopLeftQueue(session) {
			_ = EndTypedGuard(session, request) // put back into the input unrun; sent again, it is refused at submit
			return
		}
		if typedTurnStarted(session, request) {
			if rt.pressEscape(ctx, session, zSession, zPane) {
				deps.logf("agent-bridge: interrupted cancelled hop %s in session %s", request, session)
			} else {
				deps.logf("agent-bridge: cancelled hop %s: no way to reach the window of session %s", request, session)
			}
			release() // a Claude hop's marker goes when its Interrupt (or a later turn's Stop) proves the turn over
			return
		}
		if time.Now().After(deadline) {
			release()
			return
		}
		select {
		case <-ctx.Done():
			release()
			return
		case <-t.C:
		}
	}
}
