// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/daemon"
	"github.com/share2us/cli/tui"
)

// agentHost: `s2u agent host [dir] [--name NAME]` starts a Claude session hosted by the background service (ADR-062)
// in dir (the current directory by default) and binds it as that folder's Claude agent. Delivered tasks then run as
// read-only turns in its queue; nothing is typed into a terminal.
func (a app) agentHost(args []string) int {
	dir, name := "", ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--name" && i+1 < len(args):
			name = args[i+1]
			i++
		case strings.HasPrefix(args[i], "-"):
			fmt.Fprintf(a.stderr, "usage: %s agent host [dir] [--name NAME]\n", commandName)
			return 2
		case dir == "":
			dir = args[i]
		default:
			fmt.Fprintf(a.stderr, "usage: %s agent host [dir] [--name NAME]\n", commandName)
			return 2
		}
	}
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(a.stderr, "cannot read the current directory: %v\n", err)
			return 1
		}
		dir = wd
	}
	// The daemon runs elsewhere: a relative path must be resolved against this shell's directory, not the daemon's.
	abs, err := filepath.Abs(dir)
	if err != nil {
		fmt.Fprintf(a.stderr, "cannot resolve %s: %v\n", dir, err)
		return 1
	}
	dir = abs
	resp, ok := daemonctl.Call(daemonctl.Request{Op: "hosted-start", Args: map[string]string{"project": dir, "name": name}})
	if !ok {
		fmt.Fprintf(a.stderr, "The background service is not running; start it first (%s daemon start).\n", commandName)
		return 1
	}
	if !resp.OK {
		fmt.Fprintf(a.stderr, "Could not host a session: %s\n", resp.Err)
		return 1
	}
	var out struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(resp.Data, &out)
	fmt.Fprintf(a.stdout, "Hosting Claude session %s in %s.\n", out.SessionID, dir)
	fmt.Fprintf(a.stdout, "Delivered tasks for this folder now run in it as read-only turns. See it with: %s agent hosted\n", commandName)
	return 0
}

// agentHosted: `s2u agent hosted [list|stop|clear-guard|prompt|interrupt]` manages hosted sessions.
func (a app) agentHosted(args []string) int {
	usage := func() int {
		fmt.Fprintf(a.stderr, "usage: %s agent hosted [list]\n", commandName)
		fmt.Fprintf(a.stderr, "       %s agent hosted open [session]          work in a hosted session (this folder's by default)\n", commandName)
		fmt.Fprintf(a.stderr, "       %s agent hosted stop <session>          end a hosted session (it is not resumed)\n", commandName)
		fmt.Fprintf(a.stderr, "       %s agent hosted clear-guard <session>   end the read-only guard left by a delivered\n", commandName)
		fmt.Fprintf(a.stderr, "                                                 task's finished background work\n")
		fmt.Fprintf(a.stderr, "       %s agent hosted prompt <session> TEXT   queue a prompt of your own\n", commandName)
		fmt.Fprintf(a.stderr, "       %s agent hosted interrupt <session>     stop the running turn\n", commandName)
		return 2
	}
	if len(args) == 0 || args[0] == "list" {
		return a.agentHostedList()
	}
	if args[0] == "open" {
		return a.agentHostedOpen(args[1:])
	}
	if len(args) < 2 {
		return usage()
	}
	op, session := args[0], args[1]
	call := func(op string, extra map[string]string) (daemonctl.Response, bool) {
		m := map[string]string{"session": session}
		for k, v := range extra {
			m[k] = v
		}
		resp, ok := daemonctl.Call(daemonctl.Request{Op: op, Args: m})
		if !ok {
			fmt.Fprintf(a.stderr, "The background service is not running.\n")
		}
		return resp, ok
	}
	switch op {
	case "stop":
		resp, ok := call("hosted-stop", nil)
		if !ok {
			return 1
		}
		if !resp.OK {
			fmt.Fprintf(a.stderr, "No hosted session %s.\n", session)
			return 1
		}
		fmt.Fprintf(a.stdout, "Stopped hosted session %s.\n", session)
	case "clear-guard":
		resp, ok := call("hosted-clear-guard", nil)
		if !ok {
			return 1
		}
		if !resp.OK {
			fmt.Fprintf(a.stderr, "No hosted session %s.\n", session)
			return 1
		}
		fmt.Fprintf(a.stdout, "Cleared the guard left by finished background work in %s. A task still running keeps its guard.\n", session)
	case "prompt":
		text := strings.TrimSpace(strings.Join(args[2:], " "))
		if text == "" {
			return usage()
		}
		resp, ok := call("hosted-prompt", map[string]string{"text": text})
		if !ok {
			return 1
		}
		if !resp.OK {
			fmt.Fprintf(a.stderr, "Could not queue the prompt: %s\n", resp.Err)
			return 1
		}
		fmt.Fprintf(a.stdout, "Queued in %s.\n", session)
	case "interrupt":
		resp, ok := call("hosted-interrupt", nil)
		if !ok {
			return 1
		}
		if resp.Err != "" {
			fmt.Fprintf(a.stderr, "Could not interrupt: %s\n", resp.Err)
			return 1
		}
		if !resp.OK {
			fmt.Fprintf(a.stdout, "Nothing is running in %s.\n", session)
			return 0
		}
		fmt.Fprintf(a.stdout, "Interrupted the running turn in %s.\n", session)
	default:
		return usage()
	}
	return 0
}

func (a app) agentHostedList() int {
	resp, ok := daemonctl.Call(daemonctl.Request{Op: "hosted-list"})
	if !ok {
		fmt.Fprintf(a.stderr, "The background service is not running, so no session is hosted (%s daemon start).\n", commandName)
		return 0
	}
	var list []daemon.HostedInfo
	if err := json.Unmarshal(resp.Data, &list); err != nil || !resp.OK {
		fmt.Fprintf(a.stderr, "Could not read the hosted sessions.\n")
		return 1
	}
	if len(list) == 0 {
		fmt.Fprintf(a.stdout, "No hosted sessions. Start one in a folder with: %s agent host\n", commandName)
		return 0
	}
	for _, h := range list {
		state := "stopped"
		switch {
		case h.Running && h.Busy:
			state = "busy"
		case h.Running:
			state = "idle"
		}
		guard := ""
		if h.Guarded {
			guard = "  read-only"
			if h.Request != "" {
				guard += " (request " + h.Request + ")"
			}
		}
		queued := ""
		if h.Queued > 0 {
			queued = fmt.Sprintf("  %d queued", h.Queued)
		}
		name := ""
		if h.Name != "" {
			name = "  " + printableName(h.Name)
		}
		fmt.Fprintf(a.stdout, "%s  %-5s  %s%s%s%s\n", h.SessionID, state, h.Project, name, queued, guard)
	}
	return 0
}

// printableName drops control and text-direction characters from a saved name before it is printed.
func printableName(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, s)
}

// agentHostedOpen: `s2u agent hosted open [session]` shows the session screen. Without a session it opens the one
// hosted for this folder, or the only one there is.
func (a app) agentHostedOpen(args []string) int {
	if !isTerminalWriter(a.stdout) || !isTerminalReader(a.input()) {
		fmt.Fprintf(a.stderr, "The session screen needs a terminal. Use %s agent hosted prompt|interrupt from scripts.\n", commandName)
		return 2
	}
	session := ""
	if len(args) > 0 {
		session = args[0]
	}
	if session == "" {
		resp, ok := daemonctl.Call(daemonctl.Request{Op: "hosted-list"})
		if !ok {
			fmt.Fprintf(a.stderr, "The background service is not running (%s daemon start).\n", commandName)
			return 1
		}
		var list []daemon.HostedInfo
		if err := json.Unmarshal(resp.Data, &list); err != nil || !resp.OK {
			fmt.Fprintf(a.stderr, "Could not read the hosted sessions.\n")
			return 1
		}
		wd, _ := os.Getwd()
		session = pickHostedSession(list, wd)
		if session == "" {
			if len(list) == 0 {
				fmt.Fprintf(a.stderr, "No hosted sessions. Start one in a folder with: %s agent host\n", commandName)
			} else {
				fmt.Fprintf(a.stderr, "Several sessions are hosted and none for this folder; name one (see %s agent hosted list).\n", commandName)
			}
			return 1
		}
	}
	if err := tui.RunHosted(context.Background(), daemonHostedClient{}, session, a.input(), a.stdout); err != nil {
		fmt.Fprintf(a.stderr, "The session screen stopped: %v\n", err)
		return 1
	}
	fmt.Fprintf(a.stdout, "Closed the screen. Claude keeps running in the hosted session %s.\n", session)
	return 0
}

// pickHostedSession is the session hosted for dir, or the only running one.
func pickHostedSession(list []daemon.HostedInfo, dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		for _, h := range list {
			if filepath.Clean(h.Project) == filepath.Clean(abs) {
				return h.SessionID
			}
		}
	}
	if len(list) == 1 {
		return list[0].SessionID
	}
	return ""
}

// daemonHostedClient is the session screen's link to the background service.
type daemonHostedClient struct{}

func (daemonHostedClient) call(op string, args map[string]string) (daemonctl.Response, error) {
	resp, ok := daemonctl.Call(daemonctl.Request{Op: op, Args: args})
	if !ok {
		return resp, errors.New("the background service is not running")
	}
	if !resp.OK {
		if resp.Err != "" {
			return resp, errors.New(resp.Err)
		}
		return resp, errors.New("refused")
	}
	return resp, nil
}

func (c daemonHostedClient) View(session, process string, after uint64) (daemon.HostedView, error) {
	var v daemon.HostedView
	resp, err := c.call("hosted-view", map[string]string{"session": session, "process": process, "after": strconv.FormatUint(after, 10)})
	if err != nil {
		return v, err
	}
	err = json.Unmarshal(resp.Data, &v)
	return v, err
}

func (c daemonHostedClient) Prompt(session, text string) error {
	_, err := c.call("hosted-prompt", map[string]string{"session": session, "text": text})
	return err
}

func (c daemonHostedClient) Interrupt(session string) error {
	_, err := c.call("hosted-interrupt", map[string]string{"session": session})
	return err
}

func (c daemonHostedClient) ClearGuard(session string) error {
	_, err := c.call("hosted-clear-guard", map[string]string{"session": session})
	return err
}

func (c daemonHostedClient) Answer(session, id string, allow bool, answers map[string]string) error {
	args := map[string]string{"session": session, "id": id, "decision": "deny"}
	if allow {
		args["decision"] = "allow"
	}
	if answers != nil {
		raw, err := json.Marshal(answers)
		if err != nil {
			return err
		}
		args["answers"] = string(raw)
	}
	_, err := c.call("hosted-answer", args)
	return err
}
