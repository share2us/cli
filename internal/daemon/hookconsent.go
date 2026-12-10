// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"path/filepath"
	"strings"
)

// A delivered task may always ask its owner for an OK (ADR-055): `s2u agent consent request`
// and `wait` file and poll a request with the agent's own account and grant nothing by
// themselves. The summary is free text, so the plain-read rules (no parentheses, no `>`)
// would refuse most real requests; this accepts exactly one command whose words are bare
// safe characters, single-quoted text (literal in every shell), or double-quoted text with
// nothing the shell expands. Anything else (a second command, a pipe, a redirect, a
// substitution) is refused as before.

// consentShellWords splits cmd into words, or reports false if any part of it could make the
// shell do more than run one program with literal arguments.
func consentShellWords(cmd string) ([]string, bool) {
	var words []string
	var b strings.Builder
	started := false
	rs := []rune(cmd)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '\'':
			j := i + 1
			for j < len(rs) && rs[j] != '\'' {
				j++
			}
			if j >= len(rs) {
				return nil, false
			}
			b.WriteString(string(rs[i+1 : j]))
			started, i = true, j
		case r == '"':
			j := i + 1
			for j < len(rs) && rs[j] != '"' {
				if strings.ContainsRune("$`\\!", rs[j]) {
					return nil, false
				}
				j++
			}
			if j >= len(rs) {
				return nil, false
			}
			b.WriteString(string(rs[i+1 : j]))
			started, i = true, j
		case r == ' ' || r == '\t':
			if started {
				words = append(words, b.String())
				b.Reset()
				started = false
			}
		case consentSafeRune(r):
			b.WriteRune(r)
			started = true
		default:
			return nil, false
		}
	}
	if started {
		words = append(words, b.String())
	}
	return words, len(words) > 0
}

func consentSafeRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_./:=,@%+-", r)
}

// IsConsentCommand: cmd is one `s2u agent consent request|wait ...` whose --details file (if
// any) is inside the project.
func IsConsentCommand(cwd, cmd string) bool {
	words, ok := consentShellWords(strings.TrimSpace(cmd))
	if !ok || len(words) < 4 {
		return false
	}
	if prog := words[0]; prog != "s2u" && prog != "share2us" {
		return false
	}
	if words[1] != "agent" || words[2] != "consent" || (words[3] != "request" && words[3] != "wait") {
		return false
	}
	for i := 4; i < len(words); i++ {
		path := ""
		switch {
		case words[i] == "--details" && i+1 < len(words):
			path = words[i+1]
			i++
		case strings.HasPrefix(words[i], "--details="):
			path = strings.TrimPrefix(words[i], "--details=")
		default:
			continue
		}
		if path == "-" {
			continue // stdin: nothing can be redirected into it here
		}
		if path == "" || strings.HasPrefix(path, "~") || rootRelative(path) || !insideDir(cwd, filepath.Clean(path)) {
			return false
		}
	}
	return true
}

// rootRelative: a path that names a place by the drive or root, not by the project, yet isn't
// absolute on this OS. On Windows "/etc/passwd" and "\\x" are relative to the current drive's
// root and "C:x" to drive C's current directory; joining them under the project would wrongly
// call them inside it.
func rootRelative(path string) bool {
	if filepath.IsAbs(path) {
		return false
	}
	return strings.HasPrefix(path, "/") || strings.HasPrefix(path, "\\") || filepath.VolumeName(path) != "" || strings.Contains(path, ":")
}

// IsSuggestRunCommand: cmd is one `s2u agent suggest-run ...` (ADR-059). It only files a
// suggestion its owner may dismiss and returns at once, so it is always allowed; what it
// suggests runs only if the owner presses Run in the portal, never through this tool call.
func IsSuggestRunCommand(cmd string) bool {
	words, ok := consentShellWords(strings.TrimSpace(cmd))
	if !ok || len(words) < 3 {
		return false
	}
	if prog := words[0]; prog != "s2u" && prog != "share2us" {
		return false
	}
	return words[1] == "agent" && words[2] == "suggest-run"
}
