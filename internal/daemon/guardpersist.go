// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Held channel requests survive a daemon restart (owner, 2026-12-18: "after daemon restart keep it functioning,
// always keep it automatic"). A channel request the agent is still working on lived only in the hub's memory, so a
// restart (an update, a crash, a reboot of the service) lifted its guard while the agent kept working, and the server
// put the task back in the queue (RequeueWaitingForTarget), from where it could be delivered into the same session a
// second time. Now every held channel request is written to disk. On start the daemon restores the ones whose Claude
// process is still the same one, so the guard is back before the first tool call is checked, and when the server
// hands the task over again the daemon attaches to the copy already running instead of delivering it again. Nothing
// here needs the owner: a hold whose process is gone, or that the server no longer sends back, ends by itself.

// savedHold is one held channel request on disk.
type savedHold struct {
	Request  string    `json:"request"`
	Session  string    `json:"session"`
	PID      int       `json:"pid"`
	PIDStart uint64    `json:"pid_start,omitempty"`
	Since    time.Time `json:"since"`
	Strict   bool      `json:"strict,omitempty"`
	Turns    int       `json:"turns,omitempty"`
	// Reported: the agent's result, when it reported before its turn ended (sent once the turn ends).
	Reported    string `json:"reported,omitempty"`
	HasReported bool   `json:"has_reported,omitempty"`
	// Ask: the consent request asking the owner to release it (guardask.go), so a restart does not ask twice.
	Ask string `json:"ask,omitempty"`
	// Denied / Awaiting: tool uses the guard refused, or that wait for the owner, during it (annotateDenied).
	Denied   []string `json:"denied,omitempty"`
	Awaiting []string `json:"awaiting,omitempty"`
	// Trial: when an unconfirmed trial delivery was picked up, so the next daemon resumes the trial (channelTrial).
	Trial time.Time `json:"trial,omitzero"`
}

// restoredEnd is a restored request that ended before the server handed it back: the text its hand-over reports.
// It is saved too, so a second restart before the hand-over still does not run the task again.
type restoredEnd struct {
	Request string `json:"request"`
	Session string `json:"session"`
	Text    string `json:"text"`
}

// savedReady is a window's channel readiness: its guard hook registered (SessionStart), and whether its process takes
// channel deliveries. Without it a restart left an open window unable to get live delivery until its next prompt.
// It is restored only for the same process (pid and start marker), which is what the registration proved.
type savedReady struct {
	Session   string `json:"session"`
	PID       int    `json:"pid"`
	PIDStart  uint64 `json:"pid_start"`
	Proven    bool   `json:"proven,omitempty"`
	NoChannel bool   `json:"no_channel,omitempty"`
}

// holdsFile is channel-holds.json: the held requests, the ended ones still waiting to be handed back, and the
// windows whose guard hook registered.
type holdsFile struct {
	Holds []savedHold   `json:"holds,omitempty"`
	Ended []restoredEnd `json:"ended,omitempty"`
	Ready []savedReady  `json:"ready,omitempty"`
	// ChannelsOffUntil: a window here dropped a trial channel delivery (channels blocked); no trials until then.
	ChannelsOffUntil time.Time `json:"channels_off_until,omitzero"`
}

// bridgelessGrace bounds restored holds when the agent bridge never asks the server for its tasks back (it is off,
// or nothing is bound): they become orphans this long after the restore.
var bridgelessGrace = 10 * time.Minute

// adoptGrace: how long after the first successful long-poll that follows the requeue a restored hold may wait to be
// handed over again. One that is not (the task was cancelled, finished or failed meanwhile) becomes an orphan: it
// keeps its guard until the turn running it ends or its session is idle, then ends (orphan handling below).
var adoptGrace = 3 * time.Minute

func channelHoldsPath() (string, error) {
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "share2us", "agents", "channel-holds.json"), nil
}

// saveChannelHolds writes the file atomically (0600: a reported result is the agent's text for its sender).
func saveChannelHolds(f holdsFile) error {
	path, err := channelHoldsPath()
	if err != nil {
		return err
	}
	if len(f.Holds) == 0 && len(f.Ended) == 0 && len(f.Ready) == 0 && !time.Now().Before(f.ChannelsOffUntil) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".holds-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return renameReplace(tmp.Name(), path)
}

func loadChannelHolds() holdsFile {
	path, err := channelHoldsPath()
	if err != nil {
		return holdsFile{}
	}
	data, err := readFileRetry(path)
	if err != nil {
		return holdsFile{}
	}
	var f holdsFile
	if json.Unmarshal(data, &f) != nil {
		return holdsFile{}
	}
	return f
}

// enablePersist makes the hub write its held channel requests through save from now on.
func (h *channelHub) enablePersist(save func(holdsFile)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.persist = save
	h.saveLocked()
}

// stopPersistingRemovals is for a stopping daemon: from now on a hold that ends stays on disk (its result may have
// nobody left to send it) while new reports are still saved, so the next daemon restores and finishes it.
func (h *channelHub) stopPersistingRemovals() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopping = true
}

// saveLocked hands the current held channel requests to persist. h.mu is held.
func (h *channelHub) saveLocked() {
	if h.persist == nil {
		return
	}
	asks := map[string]string{}
	for consent, req := range h.releaseAsk {
		asks[req] = consent
	}
	cur := map[string]savedHold{}
	for session, ids := range h.active {
		for id, strict := range ids {
			if !h.channel[id] {
				continue // a typed hop has its own marker (terminal_guard.go)
			}
			pid := h.activePID[id]
			if _, ok := h.pidStart[id]; !ok && pid > 1 {
				if st, ok := processStartTime(pid); ok {
					h.pidStart[id] = st
				}
			}
			rep, has := h.reported[id]
			cur[id] = savedHold{Request: id, Session: session, PID: pid, PIDStart: h.pidStart[id], Since: h.since[id],
				Strict: strict, Turns: h.turns[id], Reported: rep, HasReported: has, Ask: asks[id],
				Denied: h.denied[id], Awaiting: h.awaiting[id], Trial: h.trial[id]}
		}
	}
	if h.stopping {
		for id, old := range h.lastSaved {
			if _, ok := cur[id]; !ok && h.keepOnStop[id] {
				cur[id] = old // ended while stopping and its result never sent: the next daemon finishes it
			}
		}
	}
	h.lastSaved = cur
	var f holdsFile
	for _, s := range cur {
		f.Holds = append(f.Holds, s)
	}
	for _, e := range h.tombstone {
		f.Ended = append(f.Ended, e)
	}
	for session, ok := range h.guard {
		pid := h.guardPID[session]
		if !ok || pid <= 1 || !processAlive(pid) {
			continue
		}
		if _, known := h.guardStart[session]; !known {
			st, ok := processStartTime(pid)
			if !ok {
				continue // without a start marker a reused pid could inherit it: not saved
			}
			h.guardStart[session] = st
		}
		f.Ready = append(f.Ready, savedReady{Session: session, PID: pid, PIDStart: h.guardStart[session],
			Proven: h.proven[session], NoChannel: h.noChannel[session] == pid})
	}
	if time.Now().Before(h.channelsOffUntil) {
		f.ChannelsOffUntil = h.channelsOffUntil
	}
	h.persist(f)
}

// restoreEnded puts back the ended requests still waiting to be handed back (saved by an earlier daemon).
func (h *channelHub) restoreEnded(ended []restoredEnd) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range ended {
		if e.Request != "" && e.Session != "" {
			h.tombstone[e.Request] = e
		}
	}
	if len(h.tombstone) > 0 && h.restoredAt.IsZero() {
		h.restoredAt = time.Now()
	}
}

// restoreReady puts back the guard registrations (and channel proof) of windows whose Claude process is still the
// same one, so an open window keeps live delivery across a restart. It returns how many were restored.
func (h *channelHub) restoreReady(ready []savedReady, alive func(int) bool, start func(int) (uint64, bool)) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.restoreReadyLocked(ready, alive, start)
}

// restoreChannelsOff puts back the machine-wide "channels look off" mark.
func (h *channelHub) restoreChannelsOff(until time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if until.After(h.channelsOffUntil) {
		h.channelsOffUntil = until
	}
}

func (h *channelHub) restoreReadyLocked(ready []savedReady, alive func(int) bool, start func(int) (uint64, bool)) int {
	n := 0
	for _, r := range ready {
		if r.Session == "" || r.PID <= 1 || r.PIDStart == 0 || !alive(r.PID) {
			continue
		}
		if st, ok := start(r.PID); !ok || st != r.PIDStart {
			continue // the pid now belongs to another process, or cannot be told apart
		}
		if h.guard[r.Session] {
			continue // registered again since the start
		}
		h.guard[r.Session] = true
		h.guardPID[r.Session] = r.PID
		h.guardStart[r.Session] = r.PIDStart
		if r.Proven {
			h.proven[r.Session] = true
		}
		if r.NoChannel {
			h.noChannel[r.Session] = r.PID
		}
		n++
	}
	return n
}

// restore puts back the held requests whose Claude process is still the one that took them. Each waits to be
// adopted (adopt) when the server hands its task over again. It returns how many were restored.
func (h *channelHub) restore(holds []savedHold, alive func(int) bool, start func(int) (uint64, bool)) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, s := range holds {
		if s.Request == "" || s.Session == "" {
			continue
		}
		gone := s.PID <= 1 || !alive(s.PID)
		if !gone && s.PIDStart != 0 {
			if st, ok := start(s.PID); ok && st != s.PIDStart {
				gone = true // the pid now belongs to another process
			}
		}
		if gone {
			// Its session ended while the daemon was down. The server still has the task waiting and will hand it
			// back: answer that with how it ended, never by running it again.
			text := "The Claude session ended before the agent reported a result for the request."
			if s.HasReported {
				text = annotateDenied(s.Reported, s.Denied, s.Awaiting)
			}
			h.tombstone[s.Request] = restoredEnd{Request: s.Request, Session: s.Session, Text: text}
			continue
		}
		if _, exists := h.owner[s.Request]; exists {
			continue
		}
		if h.active[s.Session] == nil {
			h.active[s.Session] = map[string]bool{}
		}
		h.active[s.Session][s.Request] = s.Strict
		h.activePID[s.Request] = s.PID
		if s.PIDStart != 0 {
			h.pidStart[s.Request] = s.PIDStart
		}
		h.owner[s.Request] = s.Session
		h.channel[s.Request] = true
		h.since[s.Request] = s.Since
		h.turns[s.Request] = s.Turns
		h.result[s.Request] = make(chan string, 1)
		if s.HasReported {
			h.reported[s.Request] = s.Reported
		}
		if s.Ask != "" {
			h.releaseAsk[s.Ask] = s.Request
			h.asked[s.Request] = true
		}
		if len(s.Denied) > 0 {
			h.denied[s.Request] = s.Denied
		}
		if len(s.Awaiting) > 0 {
			h.awaiting[s.Request] = s.Awaiting
		}
		if !s.Trial.IsZero() {
			h.trial[s.Request] = s.Trial
		}
		h.restored[s.Request] = true
		n++
	}
	if n > 0 || len(h.tombstone) > 0 {
		h.restoredAt = time.Now()
	}
	return n
}

// adopt hands a restored request's result channel to the task the server just handed over again, so the daemon waits
// for its report instead of delivering it a second time. ok=false: not a restored request of this session.
func (h *channelHub) adopt(requestID, session string) (<-chan string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.tombstone[requestID]; ok && t.Session == session {
		delete(h.tombstone, requestID)
		h.saveLocked()
		r := make(chan string, 1)
		r <- t.Text
		return r, true // ended already: the waiter reports its final text at once
	}
	if !h.restored[requestID] || h.owner[requestID] != session {
		return nil, false
	}
	delete(h.restored, requestID)
	delete(h.orphaned, requestID)
	return h.result[requestID], true
}

// noteRequeued records that the server was asked for this device's waiting tasks back. The grace for handing them
// over starts at the next successful long-poll (notePolled), so a server that flaps after the requeue does not
// expire holds it is about to return.
func (h *channelHub) noteRequeued() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requeued = true
	h.requeuedAt = time.Now()
}

// noteNoHandBack: the server answered that it will never hand tasks back (refused bridge, an older server). Restored
// holds start their grace now; there is no long-poll to wait for.
func (h *channelHub) noteNoHandBack(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requeued = true
	if h.adoptBy.IsZero() {
		h.adoptBy = now.Add(adoptGrace)
	}
}

// notePolled is a successful long-poll: after a requeue, the requeued tasks arrive from now on.
func (h *channelHub) notePolled(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.requeued && h.adoptBy.IsZero() {
		h.adoptBy = now.Add(adoptGrace)
	}
}

// dropUnadopted turns the restored holds the server did not hand back in time into orphans: their task ended while
// the daemon was down (or is no longer this device's). An orphan keeps the guard until the turn running it ends or
// its session is idle (releaseOrphans), since the agent may still be working on the remote prompt. It also forgets
// the final texts kept for hand-overs that never came. Returns how many became orphans.
func (h *channelHub) dropUnadopted(now time.Time) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	expired := !h.adoptBy.IsZero() && !now.Before(h.adoptBy)
	if !h.requeued && !h.restoredAt.IsZero() && !now.Before(h.restoredAt.Add(bridgelessGrace)) {
		expired = true // the bridge never asked: nothing will hand these back
	}
	if h.requeued && h.adoptBy.IsZero() && !h.requeuedAt.IsZero() && !now.Before(h.requeuedAt.Add(bridgelessGrace)) {
		expired = true // requeued, but no long-poll has succeeded since: do not hold the guard forever
	}
	if !expired {
		return 0
	}
	// The final texts kept for hand-overs are only dropped once the server really had its chance to hand them back
	// (a requeue and a long-poll, plus the grace), never on the bridgeless bound: a requeue may still come.
	if !h.adoptBy.IsZero() && !now.Before(h.adoptBy) && len(h.tombstone) > 0 {
		h.tombstone = map[string]restoredEnd{}
		h.saveLocked()
	}
	n := 0
	for id := range h.restored {
		if !h.orphaned[id] {
			h.orphaned[id] = true
			n++
		}
	}
	return n
}

// releaseOrphans ends the orphans whose session is idle (the turn that ran them is over). idle may be nil (no way to
// tell): orphans then end at their turn's end or when their process exits. Returns how many ended.
func (h *channelHub) releaseOrphans(idle func(session string) bool) int {
	if idle == nil {
		return 0
	}
	h.mu.Lock()
	sessions := map[string]string{}
	for id := range h.orphaned {
		sessions[id] = h.owner[id]
	}
	h.mu.Unlock()
	n := 0
	for id, session := range sessions {
		if session == "" || !idle(session) {
			continue
		}
		h.mu.Lock()
		if h.orphaned[id] {
			if out, ok := h.reported[id]; ok {
				h.finishLocked(id, out) // the agent's own report (with its refusals), not a restart notice
			} else {
				h.forget(id)
			}
			n++
		}
		h.mu.Unlock()
	}
	return n
}

// processGone: the Claude process behind a request has exited, or its pid now belongs to another process. h.mu is held.
func (h *channelHub) processGoneLocked(id string, alive func(int) bool) bool {
	pid := h.activePID[id]
	if pid <= 1 {
		return false
	}
	if !alive(pid) {
		return true
	}
	if want, ok := h.pidStart[id]; ok && want != 0 {
		if st, ok := processStartTime(pid); ok && st != want {
			return true
		}
	}
	return false
}

// hasReport: the agent already reported requestID (its turn may not have ended).
func (h *channelHub) hasReport(requestID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.reported[requestID]
	return ok
}

// completeReported sends a reported request's result and ends it, as its turn end would have.
func (h *channelHub) completeReported(requestID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	out, ok := h.reported[requestID]
	if !ok {
		return false
	}
	if r, ok := h.result[requestID]; ok {
		select {
		case r <- annotateDenied(out, h.denied[requestID], h.awaiting[requestID]):
		default:
		}
	}
	h.forget(requestID)
	return true
}
