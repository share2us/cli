// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
)

// Owner-approved run (ADR-059): an agent suggests ONE shell command with
// `s2u agent suggest-run` (or the suggest_run MCP tool). The API shows its owner a Run card
// with a masked copy; the exact command stays in this process's memory, keyed by the approval
// id, and is never sent to the API or logged. When the owner presses Run in a signed-in portal
// session, the daemon types `! <command>` into the agent's own Claude window through the same
// guarded path as a typed delivery, then reports the screen's new output back to the sender.
//
// ADR-059 step 4 (terminal.go): a command that is still running after a few seconds (a sudo or y/N
// prompt) is offered to the owner as an interactive terminal on that one pane. Only an owner-opened
// session ever types into a non-Claude screen; the daemon itself never does.

const (
	runMaxCommand = 500
	runMaxReason  = 300
	runHourlyCap  = 10
	// runDefaultExpiry / runMaxExpiry bound how long a suggestion stays open (minutes).
	runDefaultExpiry = 30
	runMaxExpiry     = 240
	// runOutputMax keeps the reported output under maxReportedResult.
	runOutputMax = 3800
)

var (
	runPollFirst  = 2 * time.Second  // first poll gap of the approval status, backing off
	runPollMax    = 10 * time.Second // and its ceiling
	runBusyWindow = 60 * time.Second // how long to wait for an idle, empty input
	runBusyRetry  = 2 * time.Second
	runScreenPoll = 400 * time.Millisecond
	runScreenMax  = 120 * time.Second // how long to watch for the prompt to come back
)

// runClient is what the suggestion needs of the API client (status is read with GetConsent).
type runClient interface {
	RequestRun(ctx context.Context, in clicore.RunRequest) (string, string, bool, error)
	GetConsent(ctx context.Context, id string) (clicore.ApprovalState, error)
}

// pendingRun is what the daemon remembers about one suggestion. The command exists only here.
type pendingRun struct {
	command   string
	session   string
	requestID string
	agentID   string
	expires   time.Time
}

type runState struct {
	mu      sync.Mutex
	pending map[string]pendingRun
}

func (rt *Runtime) runs() *runState {
	rt.runsOnce.Do(func() { rt.runsState = &runState{pending: map[string]pendingRun{}} })
	return rt.runsState
}

// take removes and returns the command: it can be run once, and a second poller finds nothing.
func (s *runState) take(id string) (pendingRun, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[id]
	delete(s.pending, id)
	return p, ok
}

func (s *runState) forget(id string) { _, _ = s.take(id) }

// validRunCommand: one line, 1-500 characters, no NUL, CR, LF or other terminal controls (an
// ESC could end the bracketed paste early and everything after it would be typed as keys).
func validRunCommand(cmd string) error {
	if strings.TrimSpace(cmd) == "" {
		return errors.New("the command is empty")
	}
	if utf8.RuneCountInString(cmd) > runMaxCommand {
		return fmt.Errorf("the command is at most %d characters", runMaxCommand)
	}
	if strings.ContainsAny(cmd, "\x00\r\n") {
		return errors.New("the command must be one line (no NUL, CR or LF)")
	}
	if clean, ok := safeTerminalText(cmd); !ok || clean != cmd {
		return errors.New("the command contains terminal control characters")
	}
	return nil
}

func (rt *Runtime) runAPI() (runClient, AgentClient, bool) {
	s := rt.approvals()
	s.mu.Lock()
	c := s.client
	s.mu.Unlock()
	rc, ok := apiClient(c).(runClient)
	return rc, c, ok
}

// runRequestOp files a suggestion for the agent bound to args["session"] and starts the
// bounded watcher that runs it if the owner approves.
func (rt *Runtime) runRequestOp(ctx context.Context, args map[string]string) daemonctl.Response {
	session := args["session"]
	command := args["command"]
	reason := strings.TrimSpace(args["reason"])
	if err := validRunCommand(command); err != nil {
		return daemonctl.Response{Err: err.Error()}
	}
	if utf8.RuneCountInString(reason) > runMaxReason {
		return daemonctl.Response{Err: fmt.Sprintf("the reason is at most %d characters", runMaxReason)}
	}
	if res, err := scanSecrets([]byte(command + "\n" + reason)); err != nil || res.Skipped || res.Truncated || res.HasHighConfidenceSecret() {
		// Text the scanner could not read (a NUL byte, invalid UTF-8, over its size limit) counts as a secret.
		return daemonctl.Response{Err: "refused: the command or reason looks like it contains a secret; your owner reads it in a browser and an email"}
	}
	list, _ := LoadBindings()
	b, bound := BindingForSession(list, session)
	if !bound || b.AgentID == "" {
		return daemonctl.Response{Err: "this session isn't bound to a Share2Us agent; run `s2u agent bind` in it first"}
	}
	rc, client, ok := rt.runAPI()
	if !ok {
		return daemonctl.Response{Err: "the background service isn't signed in to Share2Us yet"}
	}
	minutes, _ := strconv.Atoi(args["expires_minutes"])
	if minutes <= 0 {
		minutes = runDefaultExpiry
	}
	minutes = min(minutes, runMaxExpiry)
	requestID := rt.hub().activeRequest(session)
	if requestID == "" {
		requestID = rt.leases().turnOwner(session, "") // a typed task's turn
	}
	s := rt.approvals()
	s.mu.Lock()
	if requestID == "" {
		requestID = s.headless[session]
	}
	sender := s.senders[requestID]
	s.mu.Unlock()
	id, url, created, err := rc.RequestRun(ctx, clicore.RunRequest{
		AgentID: b.AgentID, SessionID: session, RequestID: requestID, SenderLabel: sender,
		Command: command, Reason: reason, ExpiresMinutes: minutes,
	})
	if err != nil {
		return daemonctl.Response{Err: err.Error()}
	}
	rs := rt.runs()
	rs.mu.Lock()
	_, tracked := rs.pending[id]
	if !tracked {
		rs.pending[id] = pendingRun{command: command, session: session, requestID: requestID, agentID: b.AgentID,
			expires: time.Now().Add(time.Duration(minutes) * time.Minute)}
	}
	rs.mu.Unlock()
	if !tracked {
		rt.holding.Add(1)
		go func() {
			defer rt.holding.Add(-1)
			rt.watchRun(rc, client, id)
		}()
	}
	if created {
		if requestID != "" {
			_ = client.AgentReportResult(ctx, requestID, "running",
				"Waiting for the target's owner to press Run on a suggested command (asked by email and in the Share2Us portal).")
		}
		rt.notify("Share2Us: your agent wants to run a command", "Review it and press Run or Dismiss: "+url)
	}
	return jsonResp(map[string]any{"id": id, "url": url, "created": created})
}

// watchRun polls the approval until it is decided or expires (2 s backing off to 10 s), then
// runs the command if, and only if, the owner approved a row of kind "run".
func (rt *Runtime) watchRun(rc runClient, client AgentClient, id string) {
	rs := rt.runs()
	rs.mu.Lock()
	p, ok := rs.pending[id]
	rs.mu.Unlock()
	if !ok {
		return
	}
	ctx, cancel := context.WithDeadline(context.Background(), p.expires.Add(time.Minute))
	defer cancel()
	gap := runPollFirst
	for {
		st, err := rc.GetConsent(ctx, id)
		switch {
		case err != nil && strings.Contains(err.Error(), "not_found"):
			rs.forget(id)
			return
		case err == nil && st.Kind != "run":
			log.Printf("agent run %s: dropped: the approval is not a run (kind %q)", id, st.Kind)
			rs.forget(id) // not a run row: never type anything for it
			return
		case err == nil && st.Status == "approved":
			log.Printf("agent run %s: approved, typing it into the session", id)
			if p, ok := rs.take(id); ok {
				rt.executeRun(ctx, client, id, p, st.EffectiveRunMode())
			}
			return
		case err == nil && (st.Status == "denied" || st.Status == "expired"):
			rs.forget(id)
			if p.requestID != "" {
				note := "Your owner dismissed the suggested command; it was not run."
				if st.Status == "expired" {
					note = "The suggested command expired without an answer; it was not run."
				}
				_ = client.AgentReportResult(ctx, p.requestID, "running", note)
			}
			return
		}
		if !time.Now().Before(p.expires) {
			rs.forget(id)
			return
		}
		select {
		case <-ctx.Done():
			rs.forget(id)
			return
		case <-time.After(gap):
		}
		gap = min(gap*2, runPollMax)
	}
}

type runOutcome int

const (
	runDone runOutcome = iota
	runBusy
	runFailed
)

// executeRun types the approved command into the agent's Claude window. It waits up to
// runBusyWindow for an idle, empty input and otherwise tells the sender the session is busy.
func (rt *Runtime) executeRun(parent context.Context, client AgentClient, id string, p pendingRun, mode string) {
	// The approval's polling deadline must not cut a typing attempt in half (a pasted command left in
	// the window, a cleanup that never runs): give the attempt its own bounded context.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), runBusyWindow+runScreenMax+termOfferLife+termOpenLife+time.Minute)
	defer cancel()
	report := func(status, text string) {
		if p.requestID != "" {
			_ = client.AgentReportResult(ctx, p.requestID, status, text)
		}
	}
	deadline := time.Now().Add(runBusyWindow)
	for {
		var out runOutcome
		var text string
		if mode == clicore.RunModeTerminal {
			// The owner chose "Run in a terminal": the command gets its own pane; Claude's is untouched.
			out, text = rt.runTerminalOnce(ctx, client, id, p)
		} else {
			out, text = rt.runOnce(ctx, client, id, p)
		}
		switch out {
		case runDone:
			report("done", text)
			return
		case runFailed:
			log.Printf("agent run %s: not run: %s", id, text)
			report("running", "Could not run the command: "+text)
			return
		}
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			log.Printf("agent run %s: not run: the session stayed busy for %s", id, runBusyWindow)
			report("running", "Could not run the command: the session is busy.")
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(runBusyRetry):
		}
	}
}

// runOnce is one attempt. runBusy means nothing was typed and a retry may succeed.
func (rt *Runtime) runOnce(ctx context.Context, client AgentClient, id string, p pendingRun) (runOutcome, string) {
	s := rt.approvals()
	s.mu.Lock()
	runner := s.runners["claude"]
	s.mu.Unlock()
	if runner == nil {
		return runFailed, "the Claude session adapter isn't available."
	}
	sessions, err := runner.Discover(ctx)
	if err != nil {
		log.Printf("agent run %s: busy: finding the Claude sessions failed: %v", id, err)
		return runBusy, ""
	}
	var found *DiscoveredSession
	for i := range sessions {
		if sessions[i].SessionID == p.session && sessions[i].Live && sessions[i].Tool == "claude" {
			found = &sessions[i]
		}
	}
	if found == nil {
		return runFailed, "the session is no longer open."
	}
	list, _ := LoadBindings()
	binding, bound := BindingForSession(list, p.session)
	if !bound || binding.AgentID != p.agentID || binding.Zellij == nil || binding.TypedDeliveryDisabled ||
		binding.Paused || !TerminalTypedReady(p.session, found.PID) {
		return runFailed, "this needs a Claude session started with s2u inside zellij, with typing allowed and not paused."
	}
	z := rt.paneDriver()
	processPane := func(pid int) *ZellijPane {
		if cur := rt.processZellijPane(pid); cur != nil {
			return cur
		}
		return TerminalHookPane(p.session, pid)
	}
	pane, err := resolveZellijPaneWith(ctx, z, binding, *found, processPane)
	if err != nil {
		log.Printf("agent run %s: pane identity: %v", id, err)
		return runFailed, "the session's terminal pane could not be identified safely."
	}
	before, err := z.Dump(ctx, pane.Session, pane.Pane)
	if err != nil {
		log.Printf("agent run %s: busy: reading the window failed: %v", id, err)
		return runBusy, ""
	}
	// Only Claude's own idle, empty input. Never a dialog, a password prompt or someone's draft.
	if !safeClaudeInput(before) {
		log.Printf("agent run %s: busy: Claude's input is not idle and empty", id)
		return runBusy, ""
	}
	if rt.hub().activeRequest(p.session) != "" || TypedGuardBusy(p.session, OrphanGuardAgeDaemonUp) {
		log.Printf("agent run %s: busy: a delivered task is active in the window", id)
		return runBusy, "" // a delivered task is being worked on in this window
	}
	guardID := "run:" + id
	if err := beginTypedGuard(p.session, guardID, found.PID, false); err != nil {
		log.Printf("agent run %s: busy: the typed guard could not begin: %v", id, err)
		return runBusy, ""
	}
	// Released right after Enter (below) so the agent's own tool calls are not blocked while the command
	// runs; the defer covers every earlier return. EndTypedGuard only removes this run's own marker.
	var releaseOnce sync.Once
	releaseGuard := func() { releaseOnce.Do(func() { _ = EndTypedGuard(p.session, guardID) }) }
	defer releaseGuard()
	// Scrolled to its live screen only now that the run is about to be typed, so busy retries do not pull the
	// owner's view down every time; the live screen must still show the same idle, empty input.
	if !liveScreenAgrees(ctx, z, pane, before, false) {
		log.Printf("agent run %s: busy: the live screen differs from the one checked", id)
		return runBusy, ""
	}
	if _, reason, err := rt.reserveRun(p.session); err != nil || reason != "" {
		return runFailed, "too many owner-approved commands this hour in this session."
	}
	typed := "! " + p.command
	// A paste error does not mean nothing was typed (zellij exits non-zero after 1 s while the queued paste
	// still lands), so the input is read either way: Enter only on exactly the command, else it is cleared.
	pasteErr := z.Paste(ctx, pane.Session, pane.Pane, typed)
	shown := waitForPastedRun(ctx, z, pane, p.command)
	// After a paste error the paste may still be queued in zellij: give it as long as a typed prompt gets
	// (pasteErrSettle) before clearing, so a late `! command` is not left behind in the owner's input.
	for deadline := time.Now().Add(pasteErrSettle); pasteErr != nil && !shown && time.Now().Before(deadline) && ctx.Err() == nil; {
		time.Sleep(pasteVerifyPoll) // a failed read returns at once: do not spin
		shown = waitForPastedRun(ctx, z, pane, p.command)
	}
	if !shown {
		if pasteErr != nil {
			// 30 s have passed: the input may now hold the owner's own typing. Only our command (or the part
			// of it that arrived) is cleared; anything else is theirs and left alone.
			clearOnlyOurCommand(ctx, z, pane, p.command)
			return runFailed, "typing into the window failed."
		}
		_ = clearClaudeInput(ctx, z, pane) // never press Enter on something that is not exactly the command
		return runFailed, "the window did not take the command exactly, so nothing was run."
	}
	cur, err := resolveZellijPaneWith(ctx, z, binding, *found, processPane)
	if err != nil || cur != pane {
		_ = clearClaudeInput(ctx, z, pane)
		return runFailed, "the window changed before the command was submitted, so nothing was run."
	}
	if p.requestID != "" {
		_ = client.AgentReportResult(ctx, p.requestID, "running", "Your owner pressed Run: running the suggested command in the session.")
	}
	if err := z.Enter(ctx, pane.Session, pane.Pane); err != nil {
		return runFailed, "pressing Enter failed; the command may or may not have started."
	}
	releaseGuard()
	// The inline path never offers an owner terminal: only run_terminal.go opens a session.
	return runDone, rt.collectRunOutput(ctx, z, pane, before, p.command)
}

// clearOnlyOurCommand empties the input only when it holds the approved command or the start of it (a late or
// partial paste), never text the owner typed.
func clearOnlyOurCommand(ctx context.Context, z zellijDriver, pane resolvedZellijPane, command string) {
	screen, err := z.Dump(ctx, pane.Session, pane.Pane)
	if err != nil {
		return
	}
	input, ok := bashModeInput(screen)
	if !ok {
		input = parseClaudeScreen(screen).Input
	}
	got := withoutWhitespace(strings.TrimPrefix(strings.TrimSpace(input), "!"))
	if got != "" && strings.HasPrefix(withoutWhitespace(command), got) {
		_ = clearClaudeInput(ctx, z, pane)
	}
}

// waitForPastedRun: the input shows exactly the command (Claude may drop or keep the leading
// "!" when it switches to bash mode) before Enter is ever pressed.
func waitForPastedRun(ctx context.Context, z zellijDriver, pane resolvedZellijPane, command string) bool {
	want := withoutWhitespace(command)
	deadline := time.Now().Add(pasteVerifyWindow)
	for {
		after, err := z.Dump(ctx, pane.Session, pane.Pane)
		if err != nil {
			return false
		}
		// Typing "!" switches Claude into bash mode: its prompt character becomes "!" and its footer
		// "! for shell mode", which the normal prompt parser does not recognise (found against a
		// real Claude 2.1.341, 2026-12-10). Read that screen on its own terms.
		if input, ok := bashModeInput(after); ok && withoutWhitespace(input) == want {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(pasteVerifyPoll):
		}
	}
}

// collectRunOutput watches the pane until Claude's prompt is back (screen settled and changed
// from before) or runScreenMax, and returns the new output with secrets withheld.
func (rt *Runtime) collectRunOutput(ctx context.Context, z zellijDriver, pane resolvedZellijPane, before, command string) string {
	end := time.Now().Add(runScreenMax)
	last := ""
	var idleSince time.Time
	for {
		select {
		case <-ctx.Done():
			return "Stopped watching for the output."
		case <-time.After(runScreenPoll):
		}
		screen, err := z.Dump(ctx, pane.Session, pane.Pane)
		if err != nil {
			return "Ran the command, but the window could not be read for its output."
		}
		// Claude's idle prompt must be back, and stay unchanged, for runIdleFor.
		if safeClaudeInput(screen) && screen != before {
			if screen != last || idleSince.IsZero() {
				idleSince = time.Now()
			}
			if time.Since(idleSince) >= runIdleFor {
				return finishRunOutput(screen, before, command, false)
			}
		} else {
			idleSince = time.Time{}
		}
		last = screen
		if !time.Now().Before(end) {
			return finishRunOutput(screen, before, command, true)
		}
	}
}

var runChromeLine = regexp.MustCompile(`^[\s─━│┃╭╮╰╯┌┐└┘═]*$`)

func finishRunOutput(_, _, _ string, timedOut bool) string {
	// The output is NOT forwarded: the command ran in the agent's own window, so the agent already
	// sees it there, while the sender of the task may be another account's agent (ADR-059 review,
	// 2026-12-10). Only the fact that it ran is reported.
	if timedOut {
		return "Your owner ran the command in your session. It was still running after " + runScreenMax.String() + "; its output is in your session."
	}
	return "Your owner ran the command in your session; its output is in your session."
}

// runScreenDelta is what the screen shows after the command line that was not there before,
// without Claude's own chrome (borders, prompt, mode line).
func runScreenDelta(screen, before, command string) string {
	lines := strings.Split(ansiSequence.ReplaceAllString(screen, ""), "\n")
	seen := map[string]int{}
	for _, l := range strings.Split(ansiSequence.ReplaceAllString(before, ""), "\n") {
		seen[strings.TrimSpace(l)]++
	}
	start := 0
	for i, l := range lines {
		if strings.Contains(l, strings.TrimSpace(command)) {
			start = i + 1
		}
	}
	var out []string
	for _, l := range lines[start:] {
		t := strings.TrimRight(l, " \t")
		if strings.TrimSpace(t) == "" || runChromeLine.MatchString(t) || strings.Contains(t, "❯") ||
			strings.Contains(t, "⏵⏵") || strings.Contains(t, "? for shortcuts") {
			continue
		}
		if start == 0 && seen[strings.TrimSpace(t)] > 0 {
			seen[strings.TrimSpace(t)]--
			continue
		}
		out = append(out, t)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// bashModeInput reads Claude's input box while it is in bash mode. The box is a pair of horizontal
// rules around the prompt line, which starts with "!" (not the usual "❯"), and the footer under
// the lower rule says "! for shell mode". The text may wrap over several lines; the continuation
// lines are indented. ok is false for anything else, including a dialog over the box.
func bashModeInput(screen string) (string, bool) {
	lines := strings.Split(ansiSequence.ReplaceAllString(screen, ""), "\n")
	// Only the bottom-most rule-bounded box counts. Anything above it is transcript, which an agent
	// can shape, so a lookalike box printed there must never satisfy the check.
	lower := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if claudeHorizontalRule(lines[i]) {
			lower = i
			break
		}
	}
	if lower < 1 {
		return "", false
	}
	upper := -1
	for i := lower - 1; i >= 0; i-- {
		if claudeHorizontalRule(lines[i]) {
			upper = i
			break
		}
	}
	if upper < 0 || upper+1 >= lower {
		return "", false
	}
	first := strings.TrimLeft(lines[upper+1], " ")
	if !strings.HasPrefix(first, "!") || (len(first) > 1 && first[1] != ' ' && !strings.HasPrefix(first[1:], "\u00a0")) {
		return "", false
	}
	text := []string{strings.TrimPrefix(first, "!")}
	for _, l := range lines[upper+2 : lower] {
		text = append(text, strings.TrimSpace(l))
	}
	footer := strings.ToLower(strings.Join(lines[lower+1:min(lower+4, len(lines))], "\n"))
	if !strings.Contains(footer, "! for shell mode") || strings.Contains(footer, "esc to cancel") || strings.Contains(footer, "enter to confirm") {
		return "", false
	}
	return strings.Join(strings.Fields(strings.Join(text, " ")), " "), true
}
