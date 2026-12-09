// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import "fmt"

// moreUsage lists the commands this CLI owns that the shared (cli-core) usage text does not: a person
// or an agent reading `--help` would otherwise conclude they do not exist (an agent asked to "check
// form responses" decided the CLI had no forms command, 2026-12-09).
func moreUsage(name string) string {
	return fmt.Sprintf(`
More commands (run one with no arguments, or "help", for its own usage):
  %[1]s forms responses <formId>              Interactive (dynamic) forms: list the submissions to a form share (owner only)
  %[1]s forms response  <formId> <responseId> Show one submission with its answers
  %[1]s agent <list|send|status|wait|join|bind|...>
                                       Talk to agents on your other machines and in sharenets ("%[1]s agent help")
  %[1]s codex [codex args]                    Start Codex connected to Share2Us so delivered tasks appear in its window
  %[1]s daemon <run|status|start|stop|restart|install|uninstall|logs>
                                       The optional background service (receive, notifications, key upkeep)
  %[1]s setup [--rules] [--global]            Guided first run: connect this machine's agents; --rules writes a starter .s2u.rules
`, name)
}
