// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"encoding/json"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/hosted"
)

// The `s2u` session screen (ADR-062 P1, slice 4) is a separate process that polls the service: hosted-view returns
// what happened since the screen last asked, the session's state and the questions waiting for the owner;
// hosted-answer answers one. While a screen is open on a session, the owner's own turns ask there (permission prompts
// and Claude's questions); with no screen they go to the owner's approvals, as before. A delivered task's prompts
// always go to the approvals, tied to its request.

// hostedScreenFresh is how recently a screen must have polled to count as open.
var hostedScreenFresh = 5 * time.Second

// hostedScreenGone is how long a question asked on a screen waits for that screen to come back before it goes to
// the owner's approvals instead.
var hostedScreenGone = 10 * time.Second

// hostedViewMax is the most events one hosted-view answer carries; the screen asks again for the rest.
const hostedViewMax = 200

// Kinds of a question asked on the screen.
const (
	askPermission = "permission"
	askQuestion   = "question"
)

// HostedAsk is a question waiting on the screen.
type HostedAsk struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"` // permission or question
	Tool    string    `json:"tool"`
	Display string    `json:"display"` // what the tool would do, for a permission
	TurnID  string    `json:"turn_id,omitempty"`
	Since   time.Time `json:"since"`
	// Questions is Claude's AskUserQuestion input (question, header, options, multiSelect), for a question.
	Questions json.RawMessage `json:"questions,omitempty"`
}

// HostedView is one hosted-view answer.
type HostedView struct {
	HostedInfo
	// Process changes when Claude was restarted: event numbers start again, so the screen asks from the start.
	Process string        `json:"process"`
	Lines   []hosted.Line `json:"lines"`
	Next    uint64        `json:"next"` // ask after this next time
	Gap     bool          `json:"gap"`  // events before these are no longer kept
	Current *hosted.Turn  `json:"current,omitempty"`
	Queue   []hosted.Turn `json:"queue,omitempty"`
	Asks    []HostedAsk   `json:"asks"`
}

type localAnswer struct {
	allow   bool
	message string
	answers map[string]string // a question's answers, by question text
}

type localAsk struct {
	HostedAsk
	session string
	answer  chan localAnswer // buffered: the first answer wins
}

var localAskSeq atomic.Uint64

// screenOpen reports whether a screen polled this session recently.
func (h *hostedHost) screenOpen(session string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.viewed[session]
	return ok && time.Since(t) < hostedScreenFresh
}

// lastViewed is when a screen last polled this session (zero if never).
func (h *hostedHost) lastViewed(session string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.viewed[session]
}

// addAsk puts a question on the session's screen; drop takes it off.
func (h *hostedHost) addAsk(session string, a HostedAsk) (*localAsk, func()) {
	a.ID = "q" + strconv.FormatUint(localAskSeq.Add(1), 10)
	a.Since = time.Now().UTC()
	la := &localAsk{HostedAsk: a, session: session, answer: make(chan localAnswer, 1)}
	h.mu.Lock()
	if h.asks == nil {
		h.asks = map[string]*localAsk{}
	}
	h.asks[a.ID] = la
	h.mu.Unlock()
	return la, func() {
		h.mu.Lock()
		delete(h.asks, a.ID)
		h.mu.Unlock()
	}
}

// answerAsk answers a waiting question of this session; false if there is none by that id.
func (h *hostedHost) answerAsk(session, id string, ans localAnswer) bool {
	h.mu.Lock()
	la, ok := h.asks[id]
	if ok && la.session == session {
		delete(h.asks, id)
	}
	h.mu.Unlock()
	if !ok || la.session != session {
		return false
	}
	select {
	case la.answer <- ans:
	default:
	}
	return true
}

// view is a screen's poll: it marks the screen open and returns what happened after `after` in process `process`.
func (h *hostedHost) view(session, process string, after uint64) (HostedView, bool) {
	h.mu.Lock()
	e, ok := h.sessions[session]
	if !ok || e.stopped {
		h.mu.Unlock()
		return HostedView{}, false
	}
	start := time.Now()
	sess, launched := e.sess, e.launched
	var asks []HostedAsk
	for _, a := range h.asks {
		if a.session == session {
			asks = append(asks, a.HostedAsk)
		}
	}
	h.mu.Unlock()
	v := HostedView{Asks: asks, Process: strconv.FormatInt(launched.UnixNano(), 36)}
	for _, info := range h.list() {
		if info.SessionID == session {
			v.HostedInfo = info
		}
	}
	if v.Asks == nil {
		v.Asks = []HostedAsk{}
	}
	// The screen counts as open only when it got its view in time: a view built too slowly misses the control
	// deadline, the screen never sees it, and a question waiting on it would wait for nobody.
	defer h.markViewed(session, start)
	if sess == nil {
		return v, true
	}
	if process != v.Process {
		after = 0 // another Claude process: its events are numbered from 1
	}
	events, next, gap := sess.EventsAfter(after, hostedViewMax)
	v.Lines, v.Next, v.Gap = hosted.Lines(events), next, gap
	if v.Lines == nil {
		v.Lines = []hosted.Line{}
	}
	if cur, ok := sess.Current(); ok {
		v.Current = &cur
	}
	v.Queue = sess.Queued()
	return v, true
}

// screenControl answers the screen's ops; ok is false for other ops.
func (h *hostedHost) screenControl(req daemonctl.Request) (daemonctl.Response, bool) {
	id := req.Args["session"]
	switch req.Op {
	case "hosted-view":
		after, _ := strconv.ParseUint(req.Args["after"], 10, 64)
		v, ok := h.view(id, req.Args["process"], after)
		if !ok {
			return daemonctl.Response{Err: "no such hosted session"}, true
		}
		b, err := json.Marshal(v)
		if err != nil {
			return daemonctl.Response{Err: err.Error()}, true
		}
		return daemonctl.Response{OK: true, Data: b}, true
	case "hosted-answer":
		ans := localAnswer{allow: req.Args["decision"] == "allow", message: req.Args["message"]}
		if raw := req.Args["answers"]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &ans.answers); err != nil {
				return daemonctl.Response{Err: "the answers could not be read"}, true
			}
		}
		if !h.answerAsk(id, req.Args["id"], ans) {
			return daemonctl.Response{Err: "that question is no longer waiting"}, true
		}
		return daemonctl.Response{OK: true}, true
	}
	return daemonctl.Response{}, false
}

// hostedViewInTime is how long a view may take and still count as seen; the control deadline is 400 ms.
var hostedViewInTime = 250 * time.Millisecond

func (h *hostedHost) markViewed(session string, start time.Time) {
	if time.Since(start) > hostedViewInTime {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.viewed == nil {
		h.viewed = map[string]time.Time{}
	}
	h.viewed[session] = time.Now()
}
