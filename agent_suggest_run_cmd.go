// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/share2us/cli-core/daemonctl"
)

// `s2u agent suggest-run --cmd "..." [--why "..."] [--expires N]` (ADR-059): an agent suggests
// ONE shell command for its owner to run in this very session. The owner presses Run or Dismiss
// in the Share2Us portal (only a signed-in portal session decides); Run types `! <command>`
// into the agent's own window and the output comes back to the sender. It prints the portal
// link and returns at once: nothing here runs the command or waits for the answer.

const (
	suggestRunMaxCommand = 500
	suggestRunMaxReason  = 300
	suggestRunMaxExpires = 240
)

func (a app) agentSuggestRunUsage() int {
	fmt.Fprintf(a.stderr, "usage: %s agent suggest-run --cmd \"COMMAND\" [--why \"REASON\"] [--expires MINUTES]\n", commandName)
	fmt.Fprintln(a.stderr, "Run it inside the agent session that wants the command run. One line, at most 500 characters.")
	fmt.Fprintln(a.stderr, "Your owner presses Run or Dismiss in the Share2Us portal; it returns at once and runs nothing itself.")
	return 2
}

type suggestRunArgs struct {
	command, reason string
	expires         int
}

func parseSuggestRun(args []string) (suggestRunArgs, error) {
	out := suggestRunArgs{expires: 30}
	for i := 0; i < len(args); i++ {
		arg, inline, hasInline := strings.Cut(args[i], "=")
		get := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value", arg)
			}
			i++
			return args[i], nil
		}
		var err error
		switch arg {
		case "--cmd", "--command":
			out.command, err = get()
		case "--why", "--reason":
			out.reason, err = get()
		case "--expires":
			var v string
			if v, err = get(); err == nil {
				n, perr := strconv.Atoi(v)
				if perr != nil || n < 1 || n > suggestRunMaxExpires {
					err = fmt.Errorf("--expires is a number of minutes from 1 to %d", suggestRunMaxExpires)
				}
				out.expires = n
			}
		default:
			return out, fmt.Errorf("unknown argument %q", args[i])
		}
		if err != nil {
			return out, err
		}
	}
	out.reason = strings.TrimSpace(out.reason)
	if strings.TrimSpace(out.command) == "" {
		return out, fmt.Errorf("--cmd is required: the one-line command you want your owner to run")
	}
	if utf8.RuneCountInString(out.command) > suggestRunMaxCommand {
		return out, fmt.Errorf("--cmd is at most %d characters", suggestRunMaxCommand)
	}
	if strings.ContainsAny(out.command, "\x00\r\n") {
		return out, fmt.Errorf("--cmd must be a single line")
	}
	if utf8.RuneCountInString(out.reason) > suggestRunMaxReason {
		return out, fmt.Errorf("--why is at most %d characters", suggestRunMaxReason)
	}
	return out, nil
}

func (a app) agentSuggestRun(ctx context.Context, args []string) int {
	in, err := parseSuggestRun(args)
	if err != nil {
		fmt.Fprintf(a.stderr, "%s agent suggest-run: %v\n", commandName, err)
		return a.agentSuggestRunUsage()
	}
	if consentHasSecret(in.command, in.reason) {
		fmt.Fprintln(a.stderr, "Refused: the command or reason looks like it contains a secret (a key or token). Your owner reads it in a browser and an email; take the secret out and try again.")
		return 1
	}
	session, err := consentFindSelf(ctx)
	if err != nil || session == "" {
		fmt.Fprintf(a.stderr, "%s agent suggest-run runs inside the agent session that wants the command run (Claude); none was found around this process.\n", commandName)
		return 1
	}
	resp, ok := consentDaemonCall(daemonctl.Request{Op: "run-request", Args: map[string]string{
		"session": session, "command": in.command, "reason": in.reason, "expires_minutes": strconv.Itoa(in.expires),
	}})
	if !ok {
		fmt.Fprintf(a.stderr, "The Share2Us background service isn't running; start it with `%s daemon start`.\n", commandName)
		return 1
	}
	if resp.Err != "" || !resp.OK {
		msg := firstNonEmpty(resp.Err, "the background service refused")
		if strings.Contains(msg, "terminal_not_in_plan") {
			msg = "your plan doesn't include running agent commands from the portal"
		}
		fmt.Fprintf(a.stderr, "Could not suggest the command: %s\n", msg)
		return 1
	}
	var out struct {
		ID      string `json:"id"`
		URL     string `json:"url"`
		Created bool   `json:"created"`
	}
	_ = json.Unmarshal(resp.Data, &out)
	verb := "Suggested to your owner"
	if !out.Created {
		verb = "Already suggested to your owner (same command, still open)"
	}
	fmt.Fprintf(a.stdout, "%s: %s\nThey were notified (push, email, portal) and decide here: %s\n", verb, in.command, out.URL)
	fmt.Fprintln(a.stdout, "If they press Run, it is typed into this session and its output is reported back. Nothing ran yet; carry on without waiting.")
	return 0
}
