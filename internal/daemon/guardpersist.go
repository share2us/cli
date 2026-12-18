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
}

// adoptGrace: how long after the server was asked for its waiting tasks back a restored hold may wait to be handed
// over again. One that is not (the task was cancelled, finished or expired meanwhile) is ended.
var adoptGrace = 3 * time.Minute

func channelHoldsPath() (string, error) {
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "share2us", "agents", "channel-holds.json"), nil
}

// saveChannelHolds writes holds atomically (0600: a reported result is the agent's text for its sender).
func saveChannelHolds(holds []savedHold) error {
	path, err := channelHoldsPath()
	if err != nil {
		return err
	}
	if len(holds) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(holds)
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

func loadChannelHolds() []savedHold {
	path, err := channelHoldsPath()
	if err != nil {
		return nil
	}
	data, err := readFileRetry(path)
	if err != nil {
		return nil
	}
	var holds []savedHold
	if json.Unmarshal(data, &holds) != nil {
		return nil
	}
	return holds
}

// enablePersist makes the hub write its held channel requests through save from now on.
func (h *channelHub) enablePersist(save func([]savedHold)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.persist = save
	h.saveLocked()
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
	var out []savedHold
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
			out = append(out, savedHold{Request: id, Session: session, PID: pid, PIDStart: h.pidStart[id], Since: h.since[id],
				Strict: strict, Turns: h.turns[id], Reported: rep, HasReported: has, Ask: asks[id]})
		}
	}
	h.persist(out)
}

// restore puts back the held requests whose Claude process is still the one that took them. Each waits to be
// adopted (adopt) when the server hands its task over again. It returns how many were restored.
func (h *channelHub) restore(holds []savedHold, alive func(int) bool, start func(int) (uint64, bool)) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, s := range holds {
		if s.Request == "" || s.Session == "" || s.PID <= 1 || !alive(s.PID) {
			continue
		}
		if s.PIDStart != 0 {
			if st, ok := start(s.PID); ok && st != s.PIDStart {
				continue // the pid now belongs to another process
			}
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
		h.restored[s.Request] = true
		n++
	}
	return n
}

// adopt hands a restored request's result channel to the task the server just handed over again, so the daemon waits
// for its report instead of delivering it a second time. ok=false: not a restored request of this session.
func (h *channelHub) adopt(requestID, session string) (<-chan string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.restored[requestID] || h.owner[requestID] != session {
		return nil, false
	}
	delete(h.restored, requestID)
	return h.result[requestID], true
}

// noteRequeued records that the server was just asked for this device's waiting tasks back: restored holds it does
// not hand over within adoptGrace are ended by dropUnadopted.
func (h *channelHub) noteRequeued(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.adoptBy = now.Add(adoptGrace)
}

// dropUnadopted ends the restored holds the server did not hand back in time: their task ended while the daemon was
// down (or is no longer this device's), so nothing will report them. Returns how many.
func (h *channelHub) dropUnadopted(now time.Time) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.adoptBy.IsZero() || now.Before(h.adoptBy) {
		return 0
	}
	n := 0
	for id := range h.restored {
		h.forget(id)
		n++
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
