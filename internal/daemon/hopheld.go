// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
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
	rt.parkUndo(deps, req, false)
}

// parkUndo parks req, first undoing a start this attempt made (undo). Both happen under one lock, so a second
// hand-over never finds it neither started nor parked (and refuses it) while it is still waiting.
func (rt *Runtime) parkUndo(deps Deps, req clicore.AgentRequest, undo bool) {
	rt.parkMu.Lock()
	if undo {
		delete(rt.started, req.ID)
	}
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
		// Paused in the same write: an entry past the 24h bound would otherwise be pruned before it is marked.
		if err := deps.SenderPins.MarkHeld(req, time.Now(), file.Path, file.SHA, SessionPaused(req.TargetSessionID)); err != nil {
			deps.logf("agent-bridge: could not record that %s waits here (a restart would fail it): %v", req.ID, err)
		}
	}
}

// hopStarting is called right before req starts. An error means it must not start: the store may still list it as
// held, so after a restart its hand-back would be accepted and it could run twice. newly reports whether this call
// started it: only that attempt may undo it (hopNotStarted). A hop an earlier attempt may already have put in front of
// the session (an errored paste or Enter) stays started for good.
func (rt *Runtime) hopStarting(deps Deps, req clicore.AgentRequest) (newly bool, err error) {
	if deps.SenderPins != nil {
		err = deps.SenderPins.MarkStarted(req, time.Now())
	}
	// Started in memory even if the disk write failed: this daemon never parks or accepts it again either way.
	rt.unpark(req)
	rt.parkMu.Lock()
	if rt.started == nil {
		rt.started = map[string]bool{}
	}
	newly = !rt.started[req.ID]
	rt.started[req.ID] = true
	rt.parkMu.Unlock()
	return newly, err
}

// hopNotStarted undoes a start this attempt made (newly) for a hop known not to have reached the session by it
// (nothing was typed, the channel never picked it up): it waits again as held, and the next daemon may take its
// hand-back. A hop an earlier attempt left uncertain stays started; it waits, but its hand-back is refused.
func (rt *Runtime) hopNotStarted(deps Deps, req clicore.AgentRequest, newly bool) {
	rt.parkUndo(deps, req, newly)
}

// unstart forgets a start this attempt made (newly), so the wait it goes back to parks it again.
func (rt *Runtime) unstart(req clicore.AgentRequest, newly bool) {
	if !newly {
		return
	}
	rt.parkMu.Lock()
	delete(rt.started, req.ID)
	rt.parkMu.Unlock()
}

// keepHeldWhilePaused marks req's held entry as waiting on a paused session: such a wait has no end, so the entry does
// not age out after the usual 24 hours.
func (rt *Runtime) keepHeldWhilePaused(deps Deps, req clicore.AgentRequest) {
	if deps.SenderPins != nil {
		_ = deps.SenderPins.MarkPaused(req, time.Now())
	}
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

// placedFile is where a hop's file was placed in the session's inbox, and the SHA-256 of what was placed.
type placedFile struct{ Path, SHA string }

// noteHopFile remembers where req's file was placed and what it held, so a parked hop's hand-back can reuse it only
// while it is unchanged.
func (rt *Runtime) noteHopFile(id, path string) {
	sum := fileSHA(path)
	rt.parkMu.Lock()
	defer rt.parkMu.Unlock()
	if rt.hopFile == nil {
		rt.hopFile = map[string]placedFile{}
	}
	rt.hopFile[id] = placedFile{Path: path, SHA: sum}
}

func fileSHA(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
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

// hopHere reports whether req is already this daemon's: waiting, or in (or past) a delivery attempt. A second
// hand-over of it is not a new task, and is ignored rather than refused.
func (rt *Runtime) hopHere(id string) bool {
	rt.parkMu.Lock()
	defer rt.parkMu.Unlock()
	return rt.parked[id] || rt.started[id]
}

// heldFileUsable reports whether a held hop's placed file is still there, unchanged, to hand to the session again: a
// regular file directly in the inbox of the session's current directory, with the digest it was placed with.
// Otherwise (the session moved, the file is gone or was changed) it is fetched and placed again.
func heldFileUsable(file placedFile, cwd string) bool {
	if file.Path == "" || file.SHA == "" || cwd == "" {
		return false
	}
	inbox := filepath.Join(cwd, ".s2u-inbox")
	dir, err := os.Lstat(inbox)
	if err != nil || !dir.IsDir() { // a symlinked inbox is refused, as when placing
		return false
	}
	// The same directory, whichever path names it (a window's cwd and its binding may differ by a symlink).
	if parent, err := os.Stat(filepath.Dir(filepath.Clean(file.Path))); err != nil || !os.SameFile(parent, dir) {
		return false
	}
	st, err := os.Lstat(file.Path)
	return err == nil && st.Mode().IsRegular() && fileSHA(file.Path) == file.SHA
}
