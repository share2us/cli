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

// typedTurnStarted: the window submitted this hop (its prompt hook bound the prompt id), so
// the running turn is the hop's, not the owner's.
func typedTurnStarted(session, request string) bool {
	return TypedGuardRequest(session) == request && TypedGuardPromptID(session) != ""
}

// interruptTypedTurn stops a cancelled hop in an open window with one Escape, which is how
// Claude Code and Codex interrupt a turn (two would open Claude's rewind menu). A hop still
// queued behind the owner's own turn is never interrupted early (that would stop the owner's
// work): it is watched and interrupted as soon as it starts.
//
// It reports whether the hop is over: interrupted, or its turn ended. When the Escape could not
// reach the window, or the hop had not started when watching stopped, it may still run, so its
// typed guard is kept (the caller keeps the request guarded) and false is returned.
func (rt *Runtime) interruptTypedTurn(ctx context.Context, deps Deps, session, request, zSession, zPane string) bool {
	keep := false
	defer func() {
		if !keep {
			_ = EndTypedGuard(session, request)
		}
	}()
	deadline := time.Now().Add(injectHoldMax)
	t := time.NewTicker(startPoll)
	defer t.Stop()
	for {
		if TypedGuardRequest(session) != request {
			return true // the turn ended or the window closed
		}
		if typedTurnStarted(session, request) {
			if rt.pressEscape(ctx, session, zSession, zPane) {
				deps.logf("agent-bridge: interrupted cancelled hop %s in session %s", request, session)
				return true
			}
			deps.logf("agent-bridge: cancelled hop %s: no way to reach the window of session %s; it stays guarded until its turn ends", request, session)
			keep = true
			return false
		}
		// Not started yet, and we stop watching (the daemon is stopping, or the hold ran out): the prompt may still be
		// submitted later, so it stays guarded (the orphan check clears a marker nobody holds any more).
		if time.Now().After(deadline) {
			keep = true
			return false
		}
		select {
		case <-ctx.Done():
			keep = true
			return false
		case <-t.C:
		}
	}
}

// cancelledButRunningNote is what the owner is told when a cancelled task could not be interrupted.
func cancelledButRunningNote(tool string) string {
	return "A task in your " + tool + " window was cancelled by its sender, but Share2Us could not interrupt it. It stays read-only until that turn ends; press Esc there to stop it."
}
