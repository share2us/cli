// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"time"

	clicore "github.com/share2us/cli-core"
)

// A hop that waits on this machine (for a busy or open window, or for a channel to take it) has been accepted, but
// has not started. The wait lives in memory, so a daemon restart loses it; the server then hands the hop back
// (RequeueWaitingForTarget). Its nonce was already recorded, so until 2026-12-18 the new daemon refused it as a
// replay and the sender saw it fail. Now a waiting hop is "parked": its nonce is marked held on disk, and the hand-back
// is accepted once. It stops being held the moment it starts, before anything is typed, delivered or run, so a
// started hop still can never run twice.

// parkHop marks req as waiting here without having started.
func (rt *Runtime) parkHop(deps Deps, req clicore.AgentRequest) {
	rt.parkMu.Lock()
	if rt.parked == nil {
		rt.parked = map[string]bool{}
	}
	rt.parked[req.ID] = true
	rt.parkMu.Unlock()
	if deps.SenderPins != nil {
		if err := deps.SenderPins.MarkHeld(req, time.Now()); err != nil {
			deps.logf("agent-bridge: could not record that %s waits here (a restart would fail it): %v", req.ID, err)
		}
	}
}

// hopStarting is called right before req starts. An error means it must not start: the store still lists it as held,
// so after a restart its hand-back would be accepted and it could run twice.
func (rt *Runtime) hopStarting(deps Deps, req clicore.AgentRequest) error {
	rt.unpark(req.ID)
	if deps.SenderPins == nil {
		return nil
	}
	return deps.SenderPins.MarkStarted(req, time.Now())
}

// hopSettled ends a waiting hop that will not start (cancelled, expired).
func (rt *Runtime) hopSettled(deps Deps, req clicore.AgentRequest) {
	rt.unpark(req.ID)
	if deps.SenderPins != nil {
		_ = deps.SenderPins.MarkStarted(req, time.Now())
	}
}

func (rt *Runtime) unpark(id string) {
	rt.parkMu.Lock()
	delete(rt.parked, id)
	rt.parkMu.Unlock()
}

// hopParked reports whether req already waits in this daemon: a second hand-over of it is not a new task.
func (rt *Runtime) hopParked(id string) bool {
	rt.parkMu.Lock()
	defer rt.parkMu.Unlock()
	return rt.parked[id]
}
