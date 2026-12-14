// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	clicore "github.com/share2us/cli-core"
)

// `s2u agent terminal allow|deny|status` (ADR-059). Owner terminals are OPT-IN PER MACHINE and off by
// default: the background service makes no terminal offer, derives no keys and types nothing for the
// owner's Run card unless this machine's own config (daemon.owner_terminal) says so. The service re-reads
// the setting before every offer and every keystroke, so `deny` ends an open session at once.

func (a app) agentTerminalUsage() int {
	fmt.Fprintf(a.stderr, "usage: %s agent terminal <allow|deny|status>\n", commandName)
	fmt.Fprintln(a.stderr, "  allow    let your owner open an interactive terminal for a Run command on THIS machine")
	fmt.Fprintln(a.stderr, "  deny     turn it off (an open terminal closes at once); this is the default")
	fmt.Fprintln(a.stderr, "  status   whether this machine accepts owner terminals")
	return 2
}

func (a app) agentTerminal(ctx context.Context, args []string) int {
	if len(args) != 1 {
		return a.agentTerminalUsage()
	}
	cfg, err := clicore.LoadConfig()
	if errors.Is(err, os.ErrNotExist) {
		cfg, err = clicore.Config{}, nil // no config file yet: every default applies (owner terminals off)
	}
	if err != nil {
		fmt.Fprintf(a.stderr, "could not read the config: %v\n", err)
		return 1
	}
	switch args[0] {
	case "status":
		a.printTerminalStatus(cfg.DaemonSettings().OwnerTerminal)
		return 0
	case "allow", "deny":
		on := args[0] == "allow"
		// An agent must never switch this on for itself: refuse from inside an agent session.
		if on {
			if session, err := consentFindSelf(ctx); err == nil && session != "" {
				fmt.Fprintf(a.stderr, "Refused: run `%s agent terminal allow` yourself in an ordinary terminal, not inside an agent session.\n", commandName)
				return 1
			}
		}
		if cfg.Daemon == nil {
			cfg.Daemon = &clicore.DaemonConfig{}
		}
		cfg.Daemon.OwnerTerminal = &on
		if err := clicore.SaveConfig(cfg); err != nil {
			fmt.Fprintf(a.stderr, "could not save the config: %v\n", err)
			return 1
		}
		a.printTerminalStatus(on)
		if on {
			fmt.Fprintln(a.stdout, "Only turn this on if you trust your Share2Us account and the Share2Us service: on this machine the")
			fmt.Fprintln(a.stdout, "browser's key is not authenticated by the background service, so the owner terminal is a trust decision.")
		}
		return 0
	}
	return a.agentTerminalUsage()
}

func (a app) printTerminalStatus(on bool) {
	if on {
		fmt.Fprintln(a.stdout, "Owner terminals: ON for this machine. Your owner can open a terminal for a Run command they approved.")
		fmt.Fprintf(a.stdout, "Turn it off: %s agent terminal deny\n", commandName)
		return
	}
	fmt.Fprintln(a.stdout, "Owner terminals: OFF for this machine (the default). Nothing is offered and nothing is typed for your owner.")
	fmt.Fprintf(a.stdout, "Turn it on: %s agent terminal allow\n", commandName)
}
