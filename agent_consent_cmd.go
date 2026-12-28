// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon"
)

// `s2u agent consent request|wait` (ADR-055, owner 2026-11-29): an agent that needs its
// owner's OK asks through Share2Us instead of in its window, which nobody may be watching.
// The owner answers on the portal page (push, email and in-app alert point there); only a
// signed-in portal session decides. Approving also grants the command prefixes the agent
// declared, for an hour.

const (
	consentMaxSummary = 300
	consentMaxDetails = 8000
)

// Exit codes of `consent wait` (and `request --wait`).
const (
	consentExitApproved = 0
	consentExitDenied   = 1
	consentExitExpired  = 2
)

var (
	consentPoll     = 5 * time.Second
	consentFindSelf = func(ctx context.Context) (string, error) {
		s, err := daemon.FindOwnSession(ctx)
		return s.SessionID, err
	}
	consentDaemonCall = daemonctl.Call
)

func (a app) agentConsentUsage() int {
	fmt.Fprintf(a.stderr, "usage: %s agent consent request --summary TEXT [--details FILE|-] [--commands \"prefix,prefix\"] [--expires 1h] [--wait] [--timeout 30m]\n", commandName)
	fmt.Fprintf(a.stderr, "       %s agent consent wait <id> [--timeout 30m]   (exit 0 approved, 1 denied, 2 expired or timed out)\n", commandName)
	fmt.Fprintln(a.stderr, "Run it inside the agent session that needs the OK. Your owner answers in the Share2Us portal;")
	fmt.Fprintln(a.stderr, "approving also lets this agent run commands starting with the --commands prefixes for an hour.")
	return 2
}

func (a app) agentConsent(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return a.agentConsentUsage()
	}
	switch args[0] {
	case "request":
		return a.agentConsentRequest(ctx, args[1:])
	case "wait":
		return a.agentConsentWait(ctx, args[1:])
	}
	return a.agentConsentUsage()
}

type consentRequestArgs struct {
	summary, details string
	commands         []string
	expires, timeout time.Duration
	wait             bool
}

func (a app) parseConsentRequest(args []string) (consentRequestArgs, error) {
	out := consentRequestArgs{expires: time.Hour, timeout: 30 * time.Minute}
	val := func(i *int, name string) (string, error) {
		if *i+1 >= len(args) {
			return "", fmt.Errorf("%s needs a value", name)
		}
		*i++
		return args[*i], nil
	}
	detailsFrom := ""
	for i := 0; i < len(args); i++ {
		arg, inline, hasInline := strings.Cut(args[i], "=")
		get := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			return val(&i, arg)
		}
		var err error
		switch arg {
		case "--summary":
			out.summary, err = get()
		case "--details":
			detailsFrom, err = get()
		case "--commands", "--command":
			var v string
			if v, err = get(); err == nil {
				for _, c := range strings.Split(v, ",") {
					if c = strings.TrimLeft(c, " \t"); strings.TrimSpace(c) != "" {
						if why := daemon.BroadGrantPrefix(c); why != "" {
							err = fmt.Errorf("--commands: %s", why)
							break
						}
						out.commands = append(out.commands, c)
					}
				}
			}
		case "--expires", "--timeout":
			var v string
			if v, err = get(); err == nil {
				var d time.Duration
				if d, err = time.ParseDuration(v); err == nil && d <= 0 {
					err = fmt.Errorf("%s must be positive", arg)
				}
				if arg == "--expires" {
					out.expires = d
				} else {
					out.timeout = d
				}
			}
		case "--wait":
			out.wait = true
		default:
			return out, fmt.Errorf("unknown argument %q", args[i])
		}
		if err != nil {
			return out, err
		}
	}
	out.summary = strings.TrimSpace(out.summary)
	if out.summary == "" {
		return out, fmt.Errorf("--summary is required: one line saying what you want to do")
	}
	if utf8.RuneCountInString(out.summary) > consentMaxSummary {
		return out, fmt.Errorf("--summary is at most %d characters; put the rest in --details", consentMaxSummary)
	}
	if out.expires < time.Minute || out.expires > 24*time.Hour {
		return out, fmt.Errorf("--expires is between 1m and 24h")
	}
	if len(out.commands) > 10 {
		return out, fmt.Errorf("at most 10 --commands prefixes")
	}
	if detailsFrom != "" {
		var b []byte
		var err error
		if detailsFrom == "-" {
			b, err = io.ReadAll(io.LimitReader(a.stdin, 64<<10))
		} else {
			b, err = os.ReadFile(detailsFrom)
		}
		if err != nil {
			return out, fmt.Errorf("read --details: %v", err)
		}
		out.details = string(b)
		if utf8.RuneCountInString(out.details) > consentMaxDetails {
			return out, fmt.Errorf("--details is at most %d characters", consentMaxDetails)
		}
	}
	return out, nil
}

// consentHasSecret: the owner reads the request in a browser and an email, so a credential
// must never be in it.
func consentHasSecret(texts ...string) bool {
	return textMayHoldSecret(strings.Join(texts, "\n"), true)
}

// textMayHoldSecret scans text that is about to leave this device. It fails closed: a scan error, or text the scanner
// skipped or only partly read (a NUL byte, invalid UTF-8, over its size limit), counts as a secret. highOnly counts
// only high-confidence findings (texts an owner reads, where a false positive would block a harmless request).
func textMayHoldSecret(text string, highOnly bool) bool {
	res, err := clicore.ScanBytesForSecrets([]byte(text), clicore.SecretScanOptions{})
	if err != nil || res.Skipped || res.Truncated {
		return true
	}
	if highOnly {
		return res.HasHighConfidenceSecret()
	}
	return len(res.Findings) > 0
}

func (a app) agentConsentRequest(ctx context.Context, args []string) int {
	in, err := a.parseConsentRequest(args)
	if err != nil {
		fmt.Fprintf(a.stderr, "%s agent consent request: %v\n", commandName, err)
		return a.agentConsentUsage()
	}
	if consentHasSecret(in.summary, in.details, strings.Join(in.commands, "\n")) {
		fmt.Fprintln(a.stderr, "Refused: the request looks like it contains a secret (a key or token). Your owner reads it in a browser and an email; take the secret out and try again.")
		return 1
	}
	session, err := consentFindSelf(ctx)
	if err != nil || session == "" {
		fmt.Fprintf(a.stderr, "%s agent consent request runs inside the agent session that needs the OK (Claude, Codex or Gemini); none was found around this process.\n", commandName)
		return 1
	}
	resp, ok := consentDaemonCall(daemonctl.Request{Op: "consent-request", Args: map[string]string{
		"session": session, "summary": in.summary, "details": in.details,
		"commands": strings.Join(in.commands, "\n"), "expires_minutes": strconv.Itoa(int(in.expires / time.Minute)),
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
	verb := "Asked your owner"
	if !out.Created {
		verb = "Already asked your owner (same request, still open)"
	}
	fmt.Fprintf(a.stdout, "%s: %s\nThey were notified (push, email, portal). Approve or deny: %s\n", verb, in.summary, out.URL)
	if len(in.commands) > 0 {
		fmt.Fprintf(a.stdout, "If approved, commands starting with %s are allowed for this agent for an hour.\n", strings.Join(quoteAll(in.commands), ", "))
	}
	if !in.wait {
		fmt.Fprintf(a.stdout, "Put the link in your reply, then wait for the answer: %s agent consent wait %s\n", commandName, out.ID)
		return 0
	}
	return a.waitConsent(ctx, out.ID, in.timeout)
}

func quoteAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strconv.Quote(s)
	}
	return out
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func (a app) agentConsentWait(ctx context.Context, args []string) int {
	id, timeout := "", 30*time.Minute
	for i := 0; i < len(args); i++ {
		arg, inline, hasInline := strings.Cut(args[i], "=")
		switch {
		case arg == "--timeout":
			v := inline
			if !hasInline {
				if i+1 >= len(args) {
					return a.agentConsentUsage()
				}
				i++
				v = args[i]
			}
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				return a.agentConsentUsage()
			}
			timeout = d
		case strings.HasPrefix(args[i], "-") || id != "":
			return a.agentConsentUsage()
		default:
			id = strings.TrimSpace(args[i])
		}
	}
	if id == "" {
		return a.agentConsentUsage()
	}
	return a.waitConsent(ctx, id, timeout)
}

// waitConsent polls until the owner decides, the request expires, or timeout passes.
func (a app) waitConsent(ctx context.Context, id string, timeout time.Duration) int {
	deadline := time.Now().Add(timeout)
	for {
		resp, ok := consentDaemonCall(daemonctl.Request{Op: "consent-status", Args: map[string]string{"id": id}})
		if ok && resp.OK && resp.Err == "" {
			var st struct{ Status, Note string }
			_ = json.Unmarshal(resp.Data, &st)
			note := ""
			if strings.TrimSpace(st.Note) != "" {
				note = "\nYour owner's note: " + strings.TrimSpace(st.Note)
			}
			switch st.Status {
			case "approved":
				fmt.Fprintf(a.stdout, "Approved by your owner. Go ahead.%s\n", note)
				return consentExitApproved
			case "denied":
				fmt.Fprintf(a.stdout, "Denied by your owner. Don't do it; say so in your reply.%s\n", note)
				return consentExitDenied
			case "expired":
				fmt.Fprintln(a.stdout, "The request expired without an answer. Don't do it; say so in your reply.")
				return consentExitExpired
			}
		} else if ok && resp.Err != "" && strings.Contains(resp.Err, "not_found") {
			fmt.Fprintf(a.stderr, "No consent request %s for this device.\n", id)
			return consentExitExpired
		}
		if !time.Now().Before(deadline) {
			fmt.Fprintf(a.stdout, "No answer yet after %s. Check again later: %s agent consent wait %s\n", timeout, commandName, id)
			return consentExitExpired
		}
		select {
		case <-ctx.Done():
			return consentExitExpired
		case <-time.After(consentPoll):
		}
	}
}
