// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/daemon"
)

// activeGuards asks the background service which delivered requests hold a session's guard.
func activeGuards() ([]daemon.GuardInfo, bool) {
	resp, ok := daemonctl.Call(daemonctl.Request{Op: "guards"})
	if !ok || !resp.OK {
		return nil, false
	}
	var list []daemon.GuardInfo
	if err := json.Unmarshal(resp.Data, &list); err != nil {
		return nil, false
	}
	return list, true
}

// agentGuards: `s2u agent guards` lists the delivered requests that are holding a session's read-only guard.
// A request holds it until the agent reports (or, for a typed turn, the turn ends); one that never completes
// keeps the guard on the owner's own input too, so this is where to see it (owner, 2026-12-09).
func (a app) agentGuards() int {
	list, ok := activeGuards()
	if !ok {
		fmt.Fprintf(a.stderr, "The background service is not running, so no delivered request holds a guard (%s daemon start).\n", commandName)
		return 0
	}
	if len(list) == 0 {
		fmt.Fprintln(a.stdout, "No delivered request is holding a guard.")
		return 0
	}
	for _, g := range list {
		kind := "typed"
		if g.Channel {
			kind = "channel"
		}
		age := "unknown age"
		if !g.Since.IsZero() {
			age = time.Since(g.Since).Round(time.Second).String()
		}
		turns := ""
		if g.Channel && g.Turns > 0 {
			turns = fmt.Sprintf(", %d turn(s) ended since without a report", g.Turns)
		}
		fmt.Fprintf(a.stdout, "%s  %-7s  session %s  held for %s%s\n", g.Request, kind, shortID(g.Session), age, turns)
	}
	fmt.Fprintf(a.stdout, "If one is finished, end its guard with: %s agent release <request-id>\n", commandName)
	return 0
}

// agentRelease: `s2u agent release <request-id>` ends a finished request's guard. It is the owner's decision (a
// guarded agent cannot run it: self-protection denies it), and the request's sender is told the owner released it.
func (a app) agentRelease(args []string) int {
	if len(args) != 1 || args[0] == "" {
		fmt.Fprintf(a.stderr, "usage: %s agent release <request-id>   (see: %s agent guards)\n", commandName, commandName)
		return 2
	}
	id := args[0]
	list, ok := activeGuards()
	if !ok {
		fmt.Fprintf(a.stderr, "The background service is not running; nothing to release.\n")
		return 1
	}
	var found *daemon.GuardInfo
	for i := range list {
		if list[i].Request == id {
			found = &list[i]
		}
	}
	if found == nil {
		fmt.Fprintf(a.stderr, "No delivered request %q is holding a guard (see: %s agent guards).\n", id, commandName)
		return 1
	}
	resp, ok := daemonctl.Call(daemonctl.Request{Op: "release-guard", Args: map[string]string{"request_id": id}})
	if !ok || !resp.OK {
		fmt.Fprintf(a.stderr, "The background service did not release %s.\n", id)
		return 1
	}
	if !found.Channel {
		_ = daemon.EndTypedGuard(found.Session, id) // the typed turn also leaves a marker the hook reads
	}
	fmt.Fprintf(a.stdout, "Released %s. Its sender was told you released it.\n", id)
	return 0
}

func shortID(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
