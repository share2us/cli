// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/share2us/cli/internal/daemon"
)

// agentRetire is `s2u agent retire <agent-id|label> [--yes]` (§ZS): the agent leaves every
// project of every sharenet, its unfinished tasks are cancelled, the server refuses its id
// from now on, and its bindings on this machine are removed (other machines' daemons drop
// theirs when the server refuses it). Permanent: a new agent needs `s2u agent bind`.
func (a app) agentRetire(ctx context.Context, args []string) int {
	usage := func() int {
		fmt.Fprintf(a.stderr, "usage: %s agent retire <agent-id|label> [--yes]\n", commandName)
		return 2
	}
	yes, target := false, ""
	for _, arg := range args {
		switch {
		case arg == "--yes" || arg == "-y":
			yes = true
		case strings.HasPrefix(arg, "-"):
			return usage()
		case target == "":
			target = strings.TrimSpace(arg)
		default:
			return usage()
		}
	}
	if target == "" {
		return usage()
	}
	agentID, label := target, ""
	if !strings.HasPrefix(target, "agt_") {
		id, l, ok := a.agentIDForLabel(target)
		if !ok {
			fmt.Fprintf(a.stderr, "no agent on this machine is called %q; pass its agent id (agt_...), shown by `%s agent bindings` or in the portal\n", target, commandName)
			return 1
		}
		agentID, label = id, l
	}
	if !yes {
		if !isTerminalReader(a.input()) {
			fmt.Fprintln(a.stderr, "retiring an agent is permanent; re-run with --yes to confirm")
			return 1
		}
		name := agentID
		if label != "" {
			name = label + " (" + agentID + ")"
		}
		fmt.Fprintf(a.stderr, "Retire %s for good? It leaves every sharenet project, its unfinished tasks are cancelled and its id can't be used again. [y/N] ", name)
		if !a.readYesNo() {
			fmt.Fprintln(a.stderr, "Not retired.")
			return 1
		}
	}
	client, _, ok := a.authClient()
	if !ok {
		fmt.Fprintf(a.stderr, "not logged in; run %s login\n", commandName)
		return 1
	}
	res, err := client.RetireAgent(ctx, agentID)
	if err != nil {
		return a.fail("retire the agent", err)
	}
	n, _ := daemon.UnbindAgent(agentID)
	fmt.Fprintf(a.stdout, "✓ Retired %s: removed from %d project(s), %d unfinished task(s) cancelled, %d local binding(s) removed.\n",
		agentID, len(res.Projects), res.TasksCancelled, n)
	return 0
}

// agentIDForLabel finds the agent id of a local binding by its label or project folder name.
func (a app) agentIDForLabel(name string) (id, label string, ok bool) {
	list, err := daemon.LoadBindings()
	if err != nil {
		return "", "", false
	}
	var hits []daemon.Binding
	for _, b := range list {
		if b.AgentID != "" && (strings.EqualFold(b.Label, name) || strings.EqualFold(filepath.Base(b.Project), name)) {
			hits = append(hits, b)
		}
	}
	if len(hits) == 0 {
		return "", "", false
	}
	for _, h := range hits[1:] {
		if h.AgentID != hits[0].AgentID {
			return "", "", false // ambiguous: ask for the id
		}
	}
	return hits[0].AgentID, hits[0].Label, true
}
