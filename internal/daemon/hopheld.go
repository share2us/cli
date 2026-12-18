// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"os"
	"path/filepath"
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
	if rt.started[req.ID] {
		// It may already have reached the session (an Enter that errored, a paste left unverified): it waits again in
		// this daemon, but stays a replay for the next one.
		rt.parkMu.Unlock()
		return
	}
	if rt.parked == nil {
		rt.parked = map[string]bool{}
	}
	rt.parked[req.ID] = true
	if key := nonceKey(req); key != "" {
		if rt.parkedNonce == nil {
			rt.parkedNonce = map[string]string{}
		}
		rt.parkedNonce[key] = req.ID
	}
	file := rt.hopFile[req.ID]
	rt.parkMu.Unlock()
	if deps.SenderPins != nil {
		if err := deps.SenderPins.MarkHeld(req, time.Now(), file); err != nil {
			deps.logf("agent-bridge: could not record that %s waits here (a restart would fail it): %v", req.ID, err)
		}
	}
}

// hopStarting is called right before req starts. An error means it must not start: the store still lists it as held,
// so after a restart its hand-back would be accepted and it could run twice.
func (rt *Runtime) hopStarting(deps Deps, req clicore.AgentRequest) error {
	// Off the held list on disk first, then out of the parked set: in between, a second hand-over of it is still seen
	// as waiting here (hopParked, nonceParkedBy) and ignored or refused, never accepted beside it.
	var err error
	if deps.SenderPins != nil {
		err = deps.SenderPins.MarkStarted(req, time.Now())
	}
	// Started in memory even if the disk write failed: this daemon never parks or accepts it again either way.
	rt.unpark(req)
	rt.parkMu.Lock()
	if rt.started == nil {
		rt.started = map[string]bool{}
	}
	rt.started[req.ID] = true
	rt.parkMu.Unlock()
	return err
}

// hopNotStarted undoes hopStarting for a hop that is known not to have reached the session (nothing was typed, the
// channel never picked it up): it waits again, and the next daemon may take its hand-back.
func (rt *Runtime) hopNotStarted(deps Deps, req clicore.AgentRequest) {
	rt.unstart(req)
	rt.parkHop(deps, req)
}

// unstart forgets that req started, so the wait it goes back to parks it again (it never reached the session).
func (rt *Runtime) unstart(req clicore.AgentRequest) {
	rt.parkMu.Lock()
	delete(rt.started, req.ID)
	rt.parkMu.Unlock()
}

// hopSettled ends a waiting hop that will not start (cancelled, expired).
func (rt *Runtime) hopSettled(deps Deps, req clicore.AgentRequest) {
	rt.unpark(req)
	rt.parkMu.Lock()
	delete(rt.hopFile, req.ID)
	delete(rt.started, req.ID)
	rt.parkMu.Unlock()
	if deps.SenderPins != nil {
		_ = deps.SenderPins.MarkStarted(req, time.Now())
	}
}

func (rt *Runtime) unpark(req clicore.AgentRequest) {
	rt.parkMu.Lock()
	delete(rt.parked, req.ID)
	if key := nonceKey(req); key != "" && rt.parkedNonce[key] == req.ID {
		delete(rt.parkedNonce, key)
	}
	rt.parkMu.Unlock()
}

// noteHopFile remembers where req's file was placed, so a parked hop's hand-back can reuse it.
func (rt *Runtime) noteHopFile(id, path string) {
	rt.parkMu.Lock()
	defer rt.parkMu.Unlock()
	if rt.hopFile == nil {
		rt.hopFile = map[string]string{}
	}
	rt.hopFile[id] = path
}

// nonceParkedBy is the request id of the hop waiting here with req's sender and nonce ("" when none). A held nonce is
// accepted again only for a hand-back after a restart: while its first copy still waits here, another request
// carrying the same signed hop is a replay.
func (rt *Runtime) nonceParkedBy(req clicore.AgentRequest) string {
	key := nonceKey(req)
	if key == "" {
		return ""
	}
	rt.parkMu.Lock()
	defer rt.parkMu.Unlock()
	return rt.parkedNonce[key]
}

// hopParked reports whether req already waits in this daemon: a second hand-over of it is not a new task.
func (rt *Runtime) hopParked(id string) bool {
	rt.parkMu.Lock()
	defer rt.parkMu.Unlock()
	return rt.parked[id]
}

// heldFileUsable reports whether a held hop's placed file is still there to hand to the session again: a regular file
// directly in the inbox of the session's current directory. Otherwise (the session moved, the file is gone) it is
// fetched and placed again.
func heldFileUsable(path, cwd string) bool {
	inbox := filepath.Join(cwd, ".s2u-inbox")
	if path == "" || cwd == "" || filepath.Dir(filepath.Clean(path)) != inbox {
		return false
	}
	if dir, err := os.Lstat(inbox); err != nil || !dir.IsDir() { // a symlinked inbox is refused, as when placing
		return false
	}
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular()
}
