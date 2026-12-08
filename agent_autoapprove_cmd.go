// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/share2us/cli-core/daemonctl"
)

// `s2u agent auto-approve` (owner 2026-12-08). An agent's auto-approve option ("let it run any
// command without asking", for a while or always) is the OWNER's to set, from the portal or the
// phone: a device token can never set it, or an agent could switch it on for itself.
//
//	s2u agent auto-approve                           where to set it (portal and phone)
//	s2u agent auto-approve --ask [--for 15m|--always] [--reason TEXT] [--wait]
//	                                                 from inside the agent session: ask the owner to turn it on

func (a app) agentAutoApproveUsage() int {
	fmt.Fprintf(a.stderr, "usage: %s agent auto-approve                       where to turn it on or off (portal, phone)\n", commandName)
	fmt.Fprintf(a.stderr, "       %s agent auto-approve --ask [--for 15m | --always] [--reason TEXT] [--wait]\n", commandName)
	fmt.Fprintln(a.stderr, "--ask runs inside the agent session: it asks your owner, who answers in the portal or on the phone.")
	return 2
}

func (a app) agentAutoApprove(ctx context.Context, args []string) int {
	ask, always, wait := false, false, false
	forDur, reason, timeout := 15*time.Minute, "", 30*time.Minute
	for i := 0; i < len(args); i++ {
		arg, inline, hasInline := strings.Cut(args[i], "=")
		val := func() (string, bool) {
			if hasInline {
				return inline, true
			}
			if i+1 >= len(args) {
				return "", false
			}
			i++
			return args[i], true
		}
		switch arg {
		case "--ask":
			ask = true
		case "--always":
			always = true
		case "--wait":
			wait = true
		case "--for", "--timeout":
			v, ok := val()
			d, err := time.ParseDuration(v)
			if !ok || err != nil || d <= 0 {
				return a.agentAutoApproveUsage()
			}
			if arg == "--for" {
				forDur = d
			} else {
				timeout = d
			}
		case "--reason":
			v, ok := val()
			if !ok {
				return a.agentAutoApproveUsage()
			}
			reason = v
		default:
			return a.agentAutoApproveUsage()
		}
	}
	if !ask {
		fmt.Fprintf(a.stdout, "Auto-approve is set by the agent's owner, so an agent can't switch it on for itself.\n")
		fmt.Fprintf(a.stdout, "  Portal: open the agent in its ShareNet, then Approvals: %s\n", portalApprovalsURL())
		fmt.Fprintf(a.stdout, "  Phone:  project > the agent > Approvals\n")
		fmt.Fprintf(a.stdout, "  Choices: Ask me | Any command for 15 minutes | Always any command.\n")
		fmt.Fprintf(a.stdout, "From inside the agent session you can ask for it: %s agent auto-approve --ask [--for 15m | --always]\n", commandName)
		return 0
	}
	mode, minutes := "timed", int(forDur/time.Minute)
	if always {
		mode, minutes = "always", 0
	}
	if mode == "timed" && (minutes < 1 || minutes > 1440) {
		fmt.Fprintln(a.stderr, "--for is between 1m and 24h")
		return 2
	}
	if reason == "" {
		reason = "The agent asked to run commands without asking each time."
	}
	if consentHasSecret(reason) {
		fmt.Fprintln(a.stderr, "Refused: the reason looks like it contains a secret (a key or token). Your owner reads it in a browser and an email.")
		return 1
	}
	session, err := consentFindSelf(ctx)
	if err != nil || session == "" {
		fmt.Fprintf(a.stderr, "%s agent auto-approve --ask runs inside the agent session (Claude, Codex or Gemini); none was found around this process.\n", commandName)
		return 1
	}
	resp, ok := consentDaemonCall(daemonctl.Request{Op: "consent-request", Args: map[string]string{
		"session": session, "summary": reason, "details": "",
		"expires_minutes": "60", "auto_approve_mode": mode, "auto_approve_minutes": strconv.Itoa(minutes),
	}})
	if !ok {
		fmt.Fprintf(a.stderr, "The Share2Us background service isn't running; start it with `%s daemon start`.\n", commandName)
		return 1
	}
	if resp.Err != "" || !resp.OK {
		fmt.Fprintf(a.stderr, "Could not ask your owner: %s\n", firstNonEmpty(resp.Err, "the background service refused"))
		return 1
	}
	var out struct {
		ID      string `json:"id"`
		URL     string `json:"url"`
		Created bool   `json:"created"`
	}
	_ = json.Unmarshal(resp.Data, &out)
	what := "for " + strconv.Itoa(minutes) + " minutes"
	if always {
		what = "always"
	}
	fmt.Fprintf(a.stdout, "Asked your owner to let this agent run any command without asking, %s.\nThey were notified (push, email, portal). Approve or deny: %s\n", what, out.URL)
	if !wait {
		fmt.Fprintf(a.stdout, "Put the link in your reply, then wait for the answer: %s agent consent wait %s\n", commandName, out.ID)
		return 0
	}
	return a.waitConsent(ctx, out.ID, timeout)
}
