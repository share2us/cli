// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// "Run in a terminal" (ADR-059 REDESIGN 2026-12-11). A `! command` typed into Claude has no stdin and
// Claude keeps its own input box on screen, so an owner who wants to answer a prompt (sudo, y/N) cannot.
// In terminal mode the daemon never touches Claude's pane: it opens a NEW pane in the same zellij session
// that runs the exact approved command in a real PTY, and binds the owner terminal (terminal.go) to THAT
// pane. The pane is identified by what the daemon created, never by what is on a screen.

// termWrapperScript runs the command with the user's shell, prints the exit line the run is recognised
// by, and then keeps the pane (and the owner's view of the result) for an hour or until it is closed.
// $0 = the pane marker, $1 = the shell, $2 = the command. `trap : INT` keeps Ctrl-c from killing this
// wrapper (children get the default handler back) so the exit line is still printed.
const termWrapperScript = `trap : INT; "$1" -c "$2"; c=$?; printf '\n[exited %d]\n' "$c"; exec sleep 3600`

// errPaneListFailed marks a verify failure caused by not being able to read the pane list (transient),
// as opposed to the pane provably being gone or not ours.
var errPaneListFailed = errors.New("the session's pane list could not be read")

var closePaneRetryGap = 300 * time.Millisecond

const termPaneMarkerPrefix = "s2u-run-"

var (
	termExitGrace  = 4 * time.Second        // how long the owner can read "[exited N]" before the session closes
	runPaneWatch   = 500 * time.Millisecond // cadence of the pane identity + exit check
	terminalExitRE = regexp.MustCompile(`^\[exited (\d{1,3})\]$`)
)

// terminalExitCode reads the wrapper's final line: the last non-empty line of the screen must be
// "[exited N]".
func terminalExitCode(screen string) (int, bool) {
	lines := strings.Split(ansiSequence.ReplaceAllString(screen, ""), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			continue
		}
		m := terminalExitRE.FindStringSubmatch(t)
		if m == nil {
			return 0, false
		}
		n, err := strconv.Atoi(m[1])
		return n, err == nil
	}
	return 0, false
}

// afterWrapperExec: once the wrapper printed its exit line it execs `sleep 3600`, so the pane's
// foreground process is that sleep. A command that merely PRINTS "[exited 0]" while it still runs does
// not satisfy this, so it cannot fake a finish.
func afterWrapperExec(foreground string) bool {
	f := strings.Fields(foreground)
	return len(f) == 2 && filepath.Base(f[0]) == "sleep" && f[1] == "3600"
}

func termShell() string {
	if sh := os.Getenv("SHELL"); filepath.IsAbs(sh) && !strings.ContainsAny(sh, " \t\r\n") && executable(sh) {
		return sh
	}
	return "/bin/sh"
}

func newPaneMarker() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return termPaneMarkerPrefix + hex.EncodeToString(b[:]), nil
}

// verifyOwnedPane proves `pane` is still the pane this run created: present once in the session's list,
// a terminal (not a plugin), not exited, launched with OUR marker and the exact approved command, and
// not the Claude pane. It returns the pane's current info.
// forClose accepts a pane zellij holds after its command ended (exited or held): it must still be closed, or
// Enter there would run the approved command again. Typing into one is always refused.
func verifyOwnedPane(ctx context.Context, z zellijDriver, pane, claude resolvedZellijPane, marker, command string, forClose bool) (zellijPaneInfo, error) {
	if pane.Session == "" || pane.Pane == "" || (pane.Session == claude.Session && pane.Pane == claude.Pane) {
		return zellijPaneInfo{}, errors.New("not a pane this run created")
	}
	panes, err := z.Panes(ctx, pane.Session)
	if err != nil {
		return zellijPaneInfo{}, fmt.Errorf("%w: %v", errPaneListFailed, err)
	}
	var found []zellijPaneInfo
	for _, p := range panes {
		if !p.Plugin && p.paneID() == pane.Pane {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return zellijPaneInfo{}, errors.New("the run's pane is gone or ambiguous")
	}
	p := found[0]
	if (p.Exited || p.Held) && !forClose { // held: paused for the owner; Enter there would run the command again
		return zellijPaneInfo{}, errors.New("the run's pane has exited")
	}
	if !strings.Contains(p.TerminalCommand, marker) || !strings.Contains(p.TerminalCommand, command) {
		return zellijPaneInfo{}, errors.New("the pane is not running the approved command")
	}
	return p, nil
}

// runTerminalOnce opens the run's own pane and serves it until the command ends or the terminal closes.
func (rt *Runtime) runTerminalOnce(ctx context.Context, client AgentClient, id string, p pendingRun) (runOutcome, string) {
	enabled := rt.ownerTerminalOn
	if enabled == nil {
		enabled = ownerTerminalEnabledInConfig
	}
	if !enabled() { // opt-in per machine, fresh from config; off => nothing runs
		log.Printf("agent run %s: not run: owner terminals are off on this machine", id)
		return runFailed, "terminals are off on this machine, so it was not run."
	}
	s := rt.approvals()
	s.mu.Lock()
	runner := s.runners["claude"]
	s.mu.Unlock()
	if runner == nil {
		return runFailed, "the Claude session adapter isn't available."
	}
	sessions, err := runner.Discover(ctx)
	if err != nil {
		return runFailed, "finding the Claude session failed."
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
	if !bound || binding.AgentID != p.agentID || binding.Zellij == nil {
		return runFailed, "this needs a Claude session started with s2u inside zellij."
	}
	z := rt.paneDriver()
	processPane := func(pid int) *ZellijPane {
		if cur := rt.processZellijPane(pid); cur != nil {
			return cur
		}
		return TerminalHookPane(p.session, pid)
	}
	claude, err := resolveZellijPaneWith(ctx, z, binding, *found, processPane)
	if err != nil {
		log.Printf("agent run %s: pane identity: %v", id, err)
		return runFailed, "the session's terminal pane could not be identified safely."
	}
	if _, reason, err := rt.reserveRun(p.session); err != nil || reason != "" {
		return runFailed, "too many owner-approved commands this hour in this session."
	}
	marker, err := newPaneMarker()
	if err != nil {
		return runFailed, "could not start a terminal."
	}
	cwd := ""
	if st, err := os.Stat(binding.Project); err == nil && st.IsDir() {
		cwd = binding.Project
	}
	argv := []string{"/bin/sh", "-c", termWrapperScript, marker, termShell(), p.command}
	newID, err := z.NewCommandPane(ctx, claude.Session, claude.TabID, cwd, "s2u run", argv)
	if err != nil || newID == "" {
		log.Printf("agent run %s: new pane failed", id)
		return runFailed, "opening a terminal pane failed."
	}
	pane := resolvedZellijPane{Session: claude.Session, Pane: newID}
	verify := func(c context.Context) (zellijPaneInfo, error) {
		return verifyOwnedPane(c, z, pane, claude, marker, p.command, false)
	}
	verifyToClose := func(c context.Context) (zellijPaneInfo, error) {
		return verifyOwnedPane(c, z, pane, claude, marker, p.command, true)
	}
	closePane := func() {
		// Re-prove it is still ours first: never close a pane we cannot identify. A transient list/verify
		// failure must not leak the pane, so retry; if verify still fails only for a transient reason (the
		// list could not be read), fall back to the pane id this daemon created. A verify that answers
		// "gone" or "not our command" means there is nothing of ours to close; an exited or held pane of ours
		// is closed (Enter there would run the command again).
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		var lastErr error
		for i := 0; i < 3; i++ {
			if _, lastErr = verifyToClose(cctx); lastErr == nil {
				if err := z.ClosePane(cctx, pane.Session, pane.Pane); err == nil {
					return
				}
			} else if !errors.Is(lastErr, errPaneListFailed) {
				return
			}
			select {
			case <-cctx.Done():
				i = 3
			case <-time.After(closePaneRetryGap):
			}
		}
		if errors.Is(lastErr, errPaneListFailed) && pane.Pane == newID && pane.Session == claude.Session && pane.Pane != claude.Pane {
			_ = z.ClosePane(cctx, pane.Session, pane.Pane)
		}
	}
	// zellij may take a moment to list a new pane.
	var verr error
	for i := 0; i < 20; i++ {
		if _, verr = verify(ctx); verr == nil {
			break
		}
		select {
		case <-ctx.Done():
			return runFailed, "stopped."
		case <-time.After(runPaneWatch):
		}
	}
	if verr != nil {
		log.Printf("agent run %s: the new pane could not be verified: %v", id, verr)
		return runFailed, "the new terminal pane could not be verified."
	}
	if p.requestID != "" {
		_ = client.AgentReportResult(ctx, p.requestID, "running", "Your owner pressed Run in a terminal: the command is running in its own terminal.")
	}
	recheck := func(c context.Context) error { _, err := verify(c); return err }
	sup := rt.newTerminalSupervisor(client, z, pane, id, p.session, filepath.Base(binding.Project), recheck)
	if sup != nil {
		sup.terminalMode = true
		sup.forbidden = claude
		sup.start(rt)
	}
	code, exited := rt.watchTerminalPane(ctx, z, pane, verify, sup)
	if sup != nil {
		sup.finish()
		sup.wait()
	}
	closePane()
	if exited {
		return runDone, fmt.Sprintf("Your owner ran the command in a terminal; it exited with status %d.", code)
	}
	return runDone, "Your owner ran the command in a terminal and closed it before it finished."
}

// watchTerminalPane returns when the command exited (after the read grace), the owner's terminal
// session ended, the pane is no longer provably ours, or the overall limit passed.
func (rt *Runtime) watchTerminalPane(ctx context.Context, z zellijDriver, pane resolvedZellijPane, verify func(context.Context) (zellijPaneInfo, error), sup *termSupervisor) (int, bool) {
	limit := time.NewTimer(termOfferLife + termOpenLife)
	defer limit.Stop()
	tick := time.NewTicker(runPaneWatch)
	defer tick.Stop()
	failed := 0
	for {
		select {
		case <-ctx.Done():
			return 0, false
		case <-rt.lifeCtx().Done():
			return 0, false
		case <-limit.C:
			return 0, false
		case <-tick.C:
		}
		if sup != nil && sup.ended.Load() {
			return 0, false // the owner closed it, it expired, hit a limit or failed
		}
		info, err := verify(ctx)
		if err != nil {
			// One failed Panes/verify call can be transient: only the second in a row means the pane is lost.
			if failed++; failed < 2 {
				continue
			}
			if sup != nil {
				sup.paneLost.Store(true) // close the owner's session as "pane_changed", not "finished"
			}
			return 0, false
		}
		failed = 0
		screen, err := z.Dump(ctx, pane.Session, pane.Pane)
		if err != nil {
			continue
		}
		code, ok := terminalExitCode(screen)
		if !ok || !afterWrapperExec(info.Command) {
			continue
		}
		if sup != nil {
			sup.exitKnown.Store(true) // nothing more is typed from here on
		}
		select { // let the owner read it; their session may close first
		case <-ctx.Done():
		case <-time.After(termExitGrace):
		}
		return code, true
	}
}
