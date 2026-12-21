// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	clicore "github.com/share2us/cli-core"
)

// Releasing a held guard by approval (owner, 2026-12-17). A delivered channel request keeps its session read-only
// until the agent reports it; one answered some other way holds the guard until the owner releases it. The only
// prompt used to be a desktop notification, which a headless machine never shows, so the agent sat blocked and told
// the owner to run `s2u agent release` by hand (thread of 2026-12-16). Now the daemon files an ordinary consent
// request for it (ADR-055): the API alerts the owner in the Share2Us app (push) and on the portal, and emails them
// if no phone answers. Approving it releases the request; denying or letting it expire leaves things as they were.
// The consent grants nothing (no command prefixes, no auto-approve): it only ends the request the owner was asked about.

const (
	// guardReleaseExpiresMinutes: how long the owner has to answer.
	guardReleaseExpiresMinutes = 12 * 60
	// guardAskRetry: a failed ask (the API was down, or the agent has too many open requests) is retried this often.
	guardAskRetry = 5 * time.Minute
	// guardAskMaxErrors: consecutive failures to read an ask's answer (about 30 minutes of sweeps) before it is dropped.
	guardAskMaxErrors = 60
	// guardAskCallTimeout bounds each API call of the sweep.
	guardAskCallTimeout = 15 * time.Second
)

// addReleaseAsk records that the owner was asked to release requestID through consent request consentID.
func (h *channelHub) addReleaseAsk(consentID, requestID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releaseAsk[consentID] = requestID
	h.asked[requestID] = true
	h.saveLocked()
}

func (h *channelHub) dropReleaseAsk(consentID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.releaseAsk, consentID)
	delete(h.askErrs, consentID)
	h.saveLocked()
}

// releaseAsks is a copy of the open asks (consent request id -> held request id).
func (h *channelHub) releaseAsks() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]string, len(h.releaseAsk))
	for id, req := range h.releaseAsk {
		out[id] = req
	}
	return out
}

// hasAsk reports whether the owner was asked, in the app, to release requestID.
func (h *channelHub) hasAsk(requestID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.asked[requestID]
}

// requestActive reports whether requestID still holds a session's guard.
func (h *channelHub) requestActive(requestID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	session, ok := h.owner[requestID]
	if !ok {
		return false
	}
	_, active := h.active[session][requestID]
	return active
}

// unaskedStaleGuards returns the channel requests that have held a guard for at least minAge with a turn ended since,
// that the owner has not been asked about yet, and that were not tried within retryAfter (a failed ask is retried, unlike
// the desktop notice, which is shown once).
func (h *channelHub) unaskedStaleGuards(now time.Time, minAge, retryAfter time.Duration) []GuardInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []GuardInfo
	for session, ids := range h.active {
		for id := range ids {
			if !h.channel[id] || h.asked[id] || h.turns[id] < 1 {
				continue
			}
			since := h.since[id]
			if since.IsZero() || now.Sub(since) < minAge {
				continue
			}
			if t, tried := h.askTried[id]; tried && now.Sub(t) < retryAfter {
				continue
			}
			h.askTried[id] = now
			out = append(out, GuardInfo{Session: session, Request: id, Channel: true, Since: since, Turns: h.turns[id]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

// plainDuration is a duration in words for the owner ("10 minutes", "1 hour 5 minutes").
func plainDuration(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	if m < 1 {
		return "under a minute"
	}
	plural := func(n int, unit string) string {
		if n == 1 {
			return fmt.Sprintf("1 %s", unit)
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	if m < 60 {
		return plural(m, "minute")
	}
	if m%60 == 0 {
		return plural(m/60, "hour")
	}
	return plural(m/60, "hour") + " " + plural(m%60, "minute")
}

// guardReleaseText is what the owner reads in the app, on the portal and in the email. The sender label is the
// other person's text, so it is only ever shown (the API and the apps escape it).
func guardReleaseText(g GuardInfo, project, sender string, now time.Time) (summary, details string) {
	summary = "Release a request that is still holding an agent"
	var b strings.Builder
	if project != "" {
		b.WriteString("The agent in " + project)
	} else {
		b.WriteString("An agent")
	}
	// The text must not change between sweeps: the API answers a repeated ask with the same text with the open
	// request, so an ask whose answer was lost (a timeout after the server filed it) is found again, not filed twice.
	b.WriteString(" has been read-only since " + g.Since.UTC().Format("2006-01-02 15:04 UTC") + " because a request sent to it is not finished. That includes your own prompts there. A request is finished when the agent reports it. The agent may still be working on it.")
	if sender != "" {
		b.WriteString("\nSent by: " + sender)
	}
	b.WriteString("\nRequest: " + g.Request)
	b.WriteString("\n\nApproving ends this request on the device (its sender is told you released it) and lifts the read-only guard, even if the agent is still working on it. It does not allow any command.")
	return summary, b.String()
}

// askGuardRelease files the consent request for a stale guard. It returns false when it could not (the session is
// not bound to an agent, the service is not signed in, or the API refused); it is retried later, and the desktop
// notice still shows meanwhile.
func (rt *Runtime) askGuardRelease(ctx context.Context, g GuardInfo, now time.Time, logf func(string, ...any)) bool {
	list, _ := LoadBindings()
	b, bound := BindingForSession(list, g.Session)
	if !bound || b.AgentID == "" {
		return false
	}
	cc, _, ok := rt.consentAPI()
	if !ok {
		return false
	}
	s := rt.approvals()
	s.mu.Lock()
	sender := s.senders[g.Request]
	s.mu.Unlock()
	project := ""
	if b.Project != "" {
		project = filepath.Base(b.Project)
	}
	summary, details := guardReleaseText(g, project, sender, now)
	// Each call has its own bound: the sweep's whole budget must not go to one slow answer.
	ctx, cancel := context.WithTimeout(ctx, guardAskCallTimeout)
	defer cancel()
	id, _, _, err := cc.RequestConsent(ctx, clicore.ConsentRequest{
		AgentID: b.AgentID, SessionID: g.Session, SenderLabel: sender,
		Summary: summary, Details: details, ExpiresMinutes: guardReleaseExpiresMinutes,
	})
	if err != nil || id == "" {
		if err != nil {
			logf("agent-bridge: could not ask the owner to release request %s (will retry): %v", g.Request, err)
		}
		return false
	}
	rt.hub().addReleaseAsk(id, g.Request)
	return true
}

// settleGuardAsks checks the open asks. An approval releases the request. Any other final answer forgets the ask (the
// request stays as it is and is not asked about again). An ask whose request already ended another way (the agent's
// report, a manual release, a dead session) is dropped. An API error keeps the ask, up to guardAskMaxErrors in a row.
func (rt *Runtime) settleGuardAsks(ctx context.Context, logf func(string, ...any)) {
	asks := rt.hub().releaseAsks()
	if len(asks) == 0 {
		return
	}
	cc, _, ok := rt.consentAPI()
	if !ok {
		return
	}
	for id, requestID := range asks {
		if !rt.hub().requestActive(requestID) {
			rt.hub().dropReleaseAsk(id)
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, guardAskCallTimeout)
		st, err := cc.GetConsent(cctx, id)
		cancel()
		if err != nil {
			if rt.hub().noteAskError(id) >= guardAskMaxErrors {
				logf("agent-bridge: giving up on the answer to releasing request %s: %v", requestID, err)
				rt.hub().dropReleaseAsk(id)
			}
			continue
		}
		rt.hub().clearAskErrors(id)
		switch st.Status {
		case "approved":
			if rt.hub().Release(requestID) {
				logf("agent-bridge: the owner approved releasing request %s", requestID)
			}
			rt.hub().dropReleaseAsk(id)
		case "pending", "":
			// still waiting for the owner
		default:
			// denied, expired, cancelled, or a status this version does not know: the ask is over. The request
			// stays as it is and is not asked about again.
			rt.hub().dropReleaseAsk(id)
		}
	}
}

func (h *channelHub) noteAskError(consentID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.askErrs[consentID]++
	return h.askErrs[consentID]
}

func (h *channelHub) clearAskErrors(consentID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.askErrs, consentID)
}
