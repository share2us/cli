// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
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

// guardReleaseExpiresMinutes: how long the owner has to answer.
const guardReleaseExpiresMinutes = 12 * 60

func (h *channelHub) addReleaseAsk(consentID, requestID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releaseAsk[consentID] = requestID
}

func (h *channelHub) dropReleaseAsk(consentID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.releaseAsk, consentID)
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

// guardReleaseText is what the owner reads in the app, on the portal and in the email. The sender label is the
// other person's text, so it is only ever shown (the API and the apps escape it).
func guardReleaseText(g GuardInfo, sender string, now time.Time) (summary, details string) {
	held := now.Sub(g.Since).Round(time.Minute)
	summary = "Release a request that is still holding an agent"
	var b strings.Builder
	b.WriteString("A delivered request has kept an agent session read-only for ")
	b.WriteString(held.String())
	b.WriteString(", including your own prompts there. It is only finished when the agent reports it.")
	if sender != "" {
		b.WriteString("\nSent by: " + sender)
	}
	b.WriteString("\nRequest: " + g.Request)
	b.WriteString("\n\nApproving ends this request on the device (its sender is told you released it) and lifts the read-only guard. It does not allow any command.")
	return summary, b.String()
}

// askGuardRelease files the consent request for a stale guard. It returns false when it could not (the session is
// not bound to an agent, the service is not signed in, or the API refused), so the caller keeps the desktop notice.
func (rt *Runtime) askGuardRelease(ctx context.Context, g GuardInfo, now time.Time) bool {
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
	summary, details := guardReleaseText(g, sender, now)
	id, _, _, err := cc.RequestConsent(ctx, clicore.ConsentRequest{
		AgentID: b.AgentID, SessionID: g.Session, SenderLabel: sender,
		Summary: summary, Details: details, ExpiresMinutes: guardReleaseExpiresMinutes,
	})
	if err != nil || id == "" {
		return false
	}
	rt.hub().addReleaseAsk(id, g.Request)
	return true
}

// settleGuardAsks checks the open asks: an approval releases the request, a denial or expiry forgets the ask (the
// request stays as it is and is not asked about again). An API error keeps the ask for the next sweep.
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
		st, err := cc.GetConsent(ctx, id)
		if err != nil {
			continue
		}
		switch st.Status {
		case "approved":
			if rt.hub().Release(requestID) {
				logf("agent-bridge: the owner approved releasing request %s", requestID)
			}
			rt.hub().dropReleaseAsk(id)
		case "denied", "expired":
			rt.hub().dropReleaseAsk(id)
		}
	}
}
