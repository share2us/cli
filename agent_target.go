// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	clicore "github.com/share2us/cli-core"
)

// Resolving `agent send`'s target (owner, 2026-09-27): whatever `agent list` or
// `agent project` prints must work when pasted into `send`, and a sender should
// not have to look an id up anywhere else. An agent id is the stable address: a
// session id changes when the agent is bound to a new session.

// agentTarget is one reachable session, from either directory.
type agentTarget struct {
	AgentID, SessionID, DeviceID, DeviceName, Tool, Status, PublicKey string
	LastSeen                                                          string
	// Names the sender may address it by instead of an id: the session's name and the
	// local alias (`agent rename`).
	Names []string
	// LANFingerprint is the target device's lanid fingerprint (from the
	// directory), used to find and pin its agent-file receiver for a direct LAN
	// transfer. Empty means relay-only.
	LANFingerprint string
	// Delivery is how the session can take a prompt now (clicore.Delivery*), from its daemon.
	Delivery string
}

// deliveryNote says, at send time, when a prompt won't reach the session live: the same
// conditions the target's daemon will hold it for. "" when it is delivered at once (or
// the target runs an older CLI that doesn't report it).
func deliveryNote(delivery, tool, sessionID string) string {
	if tool == "" {
		tool = "agent"
	}
	switch delivery {
	case clicore.DeliveryPaused:
		return "Note: its owner paused deliveries to this agent, so the prompt waits until they resume."
	case clicore.DeliveryHeldNotS2UClaude:
		return "Note: that Claude window wasn't started with `s2u claude`, so Share2Us can't type into it: the prompt runs once Claude is exited there. For live delivery its owner can restart it with `s2u claude --resume " + sessionID + "`."
	case clicore.DeliveryHeldTypingOff:
		return "Note: typing into that " + tool + " window is turned off there (`s2u agent typed on`), so the prompt runs once the session is exited."
	case clicore.DeliveryHeldNoTerminal:
		return "Note: that " + tool + " session is open in a window Share2Us can't type into, so the prompt runs once it is exited there."
	}
	return ""
}

func targetsFromSessions(list []clicore.AgentSessionInfo) []agentTarget {
	config, _ := clicore.LoadConfig()
	out := make([]agentTarget, 0, len(list))
	for _, s := range list {
		out = append(out, agentTarget{
			Names:   []string{s.Name, config.AgentDisplayName(s.AgentID, s.Name)},
			AgentID: s.AgentID, SessionID: s.SessionID, DeviceID: s.DeviceID,
			DeviceName: s.DeviceName, Tool: s.Tool, Status: s.Status,
			PublicKey: s.DevicePublicKey, LastSeen: s.LastSeen, LANFingerprint: s.LANFingerprint,
			Delivery: s.Delivery,
		})
	}
	return out
}

func targetsFromProject(list []clicore.ProjectAgentAddress) []agentTarget {
	config, _ := clicore.LoadConfig()
	out := make([]agentTarget, 0, len(list))
	for _, s := range list {
		// A project agent has no personal name on the server: it is addressed by the
		// function it was invited with, or by the alias given it here.
		names := []string{s.Function, config.AgentDisplayName(s.AgentID, "")}
		// Cross-account project members have no LAN fingerprint here: a direct
		// LAN transfer to another account's device is not offered, so it uses the
		// relay. LANFingerprint stays empty.
		out = append(out, agentTarget{
			AgentID: s.AgentID, SessionID: s.SessionID, DeviceID: s.DeviceID, Names: names,
			Tool: s.Tool, Status: s.Status, PublicKey: s.DevicePublicKey, LastSeen: s.LastSeen,
			Delivery: s.Delivery,
		})
	}
	return out
}

// targetQuery is what the sender typed; any field may be a full id or a prefix.
type targetQuery struct{ Agent, Device, Session string }

// minPrefix keeps a typo from matching by accident: shorter than this, an id
// must be given in full.
const minPrefix = 6

func idMatches(full, q string) bool {
	if q == "" {
		return true
	}
	return full == q || (len(q) >= minPrefix && strings.HasPrefix(full, q))
}

// errNoTarget marks "nothing matched", as opposed to "several did": only then is
// it worth asking whether the agent is merely offline.
var errNoTarget = errors.New("no reachable agent matches")

// pickTarget returns the one target the query names, or an error saying why not:
// nothing matches, or more than one does (listing them, in full).
func pickTarget(targets []agentTarget, q targetQuery) (agentTarget, error) {
	var hits []agentTarget
	for _, t := range targets {
		if t.Status == "offline" {
			continue // listed only to explain a miss; not a target
		}
		if idMatches(t.AgentID, q.Agent) && idMatches(t.DeviceID, q.Device) && idMatches(t.SessionID, q.Session) {
			hits = append(hits, t)
		}
	}
	if len(hits) == 0 && q.Agent != "" && q.Device == "" && q.Session == "" {
		hits = targetsByName(targets, q.Agent)
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		if q.Agent == "" && q.Session != "" {
			return agentTarget{}, fmt.Errorf("%w. A session id changes when the agent is bound to a new session, so address it by agent id instead: --agent AGENT-ID", errNoTarget)
		}
		return agentTarget{}, errNoTarget
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d reachable sessions match; give more of an id:", len(hits))
	for _, t := range hits {
		fmt.Fprintf(&b, "\n  %s", targetFlags(t))
	}
	return agentTarget{}, fmt.Errorf("%s", b.String())
}

// targetsByName matches an agent by its name or alias, else by its device's name (so
// "homelab" finds the one agent on homelab). Case-insensitive, exact.
func targetsByName(targets []agentTarget, name string) []agentTarget {
	name = strings.TrimSpace(name)
	var byName, byDevice []agentTarget
	for _, t := range targets {
		if t.Status == "offline" {
			continue
		}
		for _, n := range t.Names {
			if n != "" && strings.EqualFold(n, name) {
				byName = append(byName, t)
				break
			}
		}
		if t.DeviceName != "" && strings.EqualFold(t.DeviceName, name) {
			byDevice = append(byDevice, t)
		}
	}
	if len(byName) > 0 {
		return byName
	}
	return byDevice
}

// targetFlags is how a target is written on the command line, in full.
func targetFlags(t agentTarget) string {
	if t.AgentID != "" {
		return fmt.Sprintf("--agent %s  (--device %s --session %s)", t.AgentID, t.DeviceID, t.SessionID)
	}
	return fmt.Sprintf("--device %s --session %s", t.DeviceID, t.SessionID)
}

// offlineNote explains a miss when the agent exists but its daemon has stopped
// heartbeating: the listing that includes offline sessions has it. "" when it
// does not, so the caller keeps its "no such agent" message.
func offlineNote(listed []agentTarget, q targetQuery, now time.Time) string {
	for _, t := range listed {
		if t.Status != "offline" || !idMatches(t.AgentID, q.Agent) || !idMatches(t.DeviceID, q.Device) || !idMatches(t.SessionID, q.Session) {
			continue
		}
		who := t.AgentID
		if who == "" {
			who = "session " + t.SessionID
		}
		when := "a while ago"
		if seen, err := time.Parse(time.RFC3339, t.LastSeen); err == nil {
			when = agoString(now.Sub(seen)) + " ago"
		}
		where := ""
		if t.DeviceName != "" {
			where = " on " + t.DeviceName
		}
		return fmt.Sprintf("%s is offline: last seen %s%s. A hop cannot reach it until its machine's Share2Us service is running again.", who, when, where)
	}
	return ""
}

func agoString(d time.Duration) string {
	switch {
	case d < 2*time.Minute:
		return "a minute"
	case d < 2*time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	default:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	}
}
