// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	clicore "github.com/share2us/cli-core"
)

const (
	pasteVerifyWindow = time.Second
	pasteVerifyPoll   = 25 * time.Millisecond
)

// tryTypedInject attempts guarded delivery into an idle Claude input box. It
// returns true once it has taken ownership of the hop. False means it typed
// nothing and the caller may use the normal channel/wait path.
func (rt *Runtime) tryTypedInject(ctx context.Context, client AgentClient, runner AgentRunner, deps Deps, req clicore.AgentRequest, binding Binding, session DiscoveredSession, shown, prompt, senderName, cwd string, waited time.Duration) bool {
	return rt.typedInject(ctx, client, runner, deps, req, binding, session, shown, prompt, senderName, cwd, waited, false)
}

// typedInject is tryTypedInject; force is the owner's "Force send" (owner 2026-12-08): type it now
// and press Enter twice, without waiting out a busy turn, a draft's age, an earlier open hop or the
// hourly limit. It still never types into a dialog or a screen that is not Claude's input (an Enter
// there could answer a permission prompt), still sets the owner's draft aside and puts it back,
// and still guards the hop.
func (rt *Runtime) typedInject(ctx context.Context, client AgentClient, runner AgentRunner, deps Deps, req clicore.AgentRequest, binding Binding, session DiscoveredSession, shown, prompt, senderName, cwd string, waited time.Duration, force bool) bool {
	// Terminal controls in sender-controlled text must never reach Zellij.
	// ESC is especially dangerous: it can end bracketed paste before our
	// post-paste screen check runs. Let the ordinary waiting path handle it.
	var safe bool
	if prompt, safe = safeTerminalText(prompt); !safe {
		return false
	}
	if senderName, safe = safeTerminalText(senderName); !safe {
		return false
	}
	// Claude channels are optional. A hook proof tied to this exact process is
	// sufficient for guarded terminal delivery when the organisation disables
	// development channels. Plain Claude never writes that proof.
	if binding.TypedDeliveryDisabled || binding.Zellij == nil || !TerminalTypedReady(req.TargetSessionID, session.PID) {
		return false
	}
	z := rt.paneDriver()
	processPane := func(pid int) *ZellijPane {
		if current := rt.processZellijPane(pid); current != nil {
			return current
		}
		return TerminalHookPane(req.TargetSessionID, pid)
	}
	pane, err := resolveZellijPaneWith(ctx, z, binding, session, processPane)
	if err != nil {
		deps.logf("agent-bridge: zellij pane unavailable for %s: %v", req.ID, err)
		return false
	}
	before, err := z.Dump(ctx, pane.Session, pane.Pane)
	if err != nil {
		return false
	}
	judged := before // the screen as read; `before` may be blanked below when it only holds a suggestion
	suggestion := false
	var stash setAside // the owner's stale draft, set aside just before the paste and typed back after
	staleText := ""
	if turnRunning(before) {
		// Never typed while a turn runs, even when forced (owner, 2026-12-22). Claude would queue it behind the
		// running turn and give its prompt hook that turn's id, so the owner's Stop could end the hop's guard
		// and it would then run unguarded. It is typed once the turn has ended.
		rt.noteTypedBlock(req.ID, "a turn is running in that window; it is typed as soon as that turn ends")
		return false
	}
	if !safeClaudeInput(before) && rt.suggestionCandidate(req.TargetSessionID, before) {
		before = "" // Claude's ghost-text suggestion, not anyone's draft: typing replaces it
		suggestion = true
	} else if st := parseClaudeScreen(before); !safeClaudeInput(before) && !st.InputEmpty {
		// The owner's unsent text. Delivered anyway once it has stayed the same for
		// draftStaleAfter (owner, 2026-11-30); the draft is kept safe and put back.
		draft, stale := rt.staleDraft(req.TargetSessionID, before)
		if !stale && force {
			draft, stale = forcedDraft(st)
		}
		if !stale {
			rt.noteTypedBlock(req.ID, typedBlockReason(before))
			return false
		}
		staleText = draft // saved to its file only once every check has passed, just before the input is cleared
	} else if !safeClaudeInput(before) {
		rt.noteTypedBlock(req.ID, typedBlockReason(before))
		return false
	}
	strict := false
	if cr, ok := runner.(ClaudeRunner); ok {
		strict = cr.Strict
	}
	result, aborted, accepted := rt.hub().beginTypedForProcess(req.TargetSessionID, ChannelDelivery{RequestID: req.ID, From: req.SenderDeviceID, Strict: strict}, session.PID)
	if !accepted && force {
		// Force send takes the window over: an earlier hop still open there is closed first.
		for _, id := range rt.hub().abandonAllTyped(req.TargetSessionID) {
			_ = EndTypedGuard(req.TargetSessionID, id)
		}
		result, aborted, accepted = rt.hub().beginTypedForProcess(req.TargetSessionID, ChannelDelivery{RequestID: req.ID, From: req.SenderDeviceID, Strict: strict}, session.PID)
	}
	if !accepted {
		// One hop is guarded per window at a time: the next is typed as soon as it finishes.
		rt.noteTypedBlock(req.ID, "the previous message to this session is still being worked on")
		return false
	}
	if err := beginTypedGuard(req.TargetSessionID, req.ID, session.PID, false); err != nil {
		rt.hub().withdraw(req.TargetSessionID, req.ID)
		return false // no persistent fail-closed marker: type nothing
	}
	// Recorded as started before a typed-delivery slot is taken: a start that cannot be recorded must not use up the
	// hourly limit on every retry.
	newly, err := rt.hopStarting(deps, req)
	if err != nil {
		// Perhaps still listed as waiting: typing it now could run it twice after a restart.
		rt.hub().withdraw(req.TargetSessionID, req.ID)
		_ = EndTypedGuard(req.TargetSessionID, req.ID)
		rt.hopNotStarted(deps, req, newly)
		if rt.pausedLog.allow(req.TargetSessionID+"|start-record", time.Now()) {
			deps.logf("agent-bridge: not typing %s: could not record that it started: %v (repeats are not logged for %s)", req.ID, err, pausedLogEvery)
		}
		return false
	}
	count, limitReason, limitErr := rt.reserveTypedDelivery(req.TargetSessionID)
	reserved := limitErr == nil && limitReason == "" // a slot was taken (a forced send past the cap takes none)
	if force && limitReason != "" {
		limitReason = "" // the owner asked for this one
	}
	if limitErr != nil || limitReason != "" {
		rt.hub().withdraw(req.TargetSessionID, req.ID)
		_ = EndTypedGuard(req.TargetSessionID, req.ID)
		rt.hopNotStarted(deps, req, newly) // nothing was typed
		if rt.pausedLog.allow(req.TargetSessionID+"|"+limitReason, time.Now()) {
			deps.logf("agent-bridge: typed delivery paused for %s: %s %v (repeats are not logged for %s)", req.TargetSessionID, limitReason, limitErr, pausedLogEvery)
		}
		if limitReason != "" {
			rt.noteTypedBlock(req.ID, "typing into the window is rate limited here ("+limitReason+")")
		}
		return false
	}
	visible := typedPromptText(req, senderName, prompt)
	if visible, safe = safeTerminalText(visible); !safe {
		rt.hub().withdraw(req.TargetSessionID, req.ID)
		_ = EndTypedGuard(req.TargetSessionID, req.ID)
		rt.hopNotStarted(deps, req, newly)
		return false
	}
	if cancelledBySender(ctx, client, req.ID) {
		rt.hub().withdraw(req.TargetSessionID, req.ID)
		_ = EndTypedGuard(req.TargetSessionID, req.ID)
		rt.hopNotStarted(deps, req, newly)
		return false // the hold path sees the cancel and drops it
	}
	// Every check says type now: only at this point is the pane scrolled to its live screen (a scrolled-up pane
	// shows frozen rows), so a prompt held back by any check does not pull the owner's view down on every poll.
	// The live screen must say the same, or nothing is typed this time and the next poll judges the live
	// screen. Nothing was typed, so the typed-delivery slot is given back.
	// The suggestion probe types a key and reads the screen, so it too runs only now that every refusal check
	// has passed. A draft (not a suggestion) is left alone this time and handled as a draft from the next poll.
	if suggestion && !rt.probeSuggestion(ctx, z, pane, req.TargetSessionID, judged) {
		if reserved {
			rt.refundTypedDelivery(req.TargetSessionID) // nothing was typed: it must not count
		}
		rt.hub().withdraw(req.TargetSessionID, req.ID)
		_ = EndTypedGuard(req.TargetSessionID, req.ID)
		rt.noteTypedBlock(req.ID, typedBlockReason(judged))
		rt.hopNotStarted(deps, req, newly)
		return false
	}
	if !liveScreenAgrees(ctx, z, pane, judged, suggestion) {
		if reserved {
			rt.refundTypedDelivery(req.TargetSessionID)
		}
		rt.hub().withdraw(req.TargetSessionID, req.ID)
		_ = EndTypedGuard(req.TargetSessionID, req.ID)
		rt.noteTypedBlock(req.ID, "the window changed while it was checked")
		rt.hopNotStarted(deps, req, newly)
		return false
	}
	if staleText != "" {
		// Only now, with every other check passed, is the owner's draft saved and taken out of the input. (Saved
		// earlier, every refused poll would leave another file behind.)
		kept, err := saveDraftStash(req.TargetSessionID, staleText)
		if err != nil {
			if reserved {
				rt.refundTypedDelivery(req.TargetSessionID)
			}
			rt.hub().withdraw(req.TargetSessionID, req.ID)
			_ = EndTypedGuard(req.TargetSessionID, req.ID)
			rt.noteTypedBlock(req.ID, typedBlockReason(judged))
			rt.hopNotStarted(deps, req, newly)
			return false
		}
		stash = kept
		if !clearClaudeInput(ctx, z, pane) {
			rt.putBackDraft(ctx, z, pane, req, stash)
			rt.hub().withdraw(req.TargetSessionID, req.ID)
			_ = EndTypedGuard(req.TargetSessionID, req.ID)
			rt.noteTypedBlock(req.ID, "its input holds unsent text that could not be set aside")
			rt.hopNotStarted(deps, req, newly) // nothing was typed: it waits again
			return false
		}
	}
	if err := z.Paste(ctx, pane.Session, pane.Pane, visible); err != nil {
		// An error does not mean nothing was typed: every zellij action gives up after 1 s and exits non-zero
		// while the queued paste still lands (zellij v0.46.1 route.rs ACTION_COMPLETION_TIMEOUT). Pasting again
		// or typing the draft back now could double the prompt or merge it with the draft, so the hop is
		// watched like an unconfirmed paste: Enter only if the input holds exactly this prompt, and back to
		// the wait if it stays empty (the draft typed back) or the pane is shown gone on two reads in a row.
		deps.logf("agent-bridge: paste for %s reported an error (it may still have landed): %v", req.ID, err)
		rt.watchUnverifiedPaste(ctx, client, runner, deps, req, shown, prompt, senderName, cwd, pane, result, aborted, waited,
			unverifiedPaste{visible: visible, allowEnter: true, draft: stash, pasteErr: true, current: func() (resolvedZellijPane, error) {
				return resolveZellijPaneWith(ctx, z, binding, session, processPane)
			}})
		return true
	}
	rt.notify("Share2Us", fmt.Sprintf("A prompt reached your open %s input (%d/%d typed deliveries this hour)", req.Tool, count, typedDeliveryCap))
	if !waitForPastedClaudeInput(ctx, z, pane, visible) {
		// Something changed after the empty-input check. Never press Enter and
		// keep the guard active: the pasted remote text may still be submitted
		// manually, and it must not run with the window's unrestricted policy.
		rt.watchUnverifiedPaste(ctx, client, runner, deps, req, shown, prompt, senderName, cwd, pane, result, aborted, waited,
			unverifiedPaste{visible: visible, allowEnter: true, draft: stash, current: func() (resolvedZellijPane, error) {
				return resolveZellijPaneWith(ctx, z, binding, session, processPane)
			}})
		return true
	}
	// The owner may exit Claude between the initial pane check and Enter. A
	// shell can display the same prompt marker, so revalidate both process and
	// pane identity immediately before sending the key.
	current, err := resolveZellijPaneWith(ctx, z, binding, session, processPane)
	if err != nil || current != pane {
		rt.watchUnverifiedPaste(ctx, client, runner, deps, req, shown, prompt, senderName, cwd, pane, result, aborted, waited,
			unverifiedPaste{visible: visible, allowEnter: true, draft: stash, current: func() (resolvedZellijPane, error) {
				return resolveZellijPaneWith(ctx, z, binding, session, processPane)
			}})
		return true
	}
	// Claim "running" BEFORE Enter: the server refuses it once the sender cancelled, and
	// refuses a cancel once it is running, so the two can never both win.
	running := typedDeliveredMsg(req.Tool)
	if isCancelledErr(client.AgentReportResult(ctx, req.ID, "running", running)) {
		rt.dropCancelledPaste(req, deps)
		return true
	}
	err = z.Enter(ctx, pane.Session, pane.Pane)
	if err == nil && force {
		time.Sleep(forceSecondEnterAfter)
		if err2 := z.Enter(ctx, pane.Session, pane.Pane); err2 != nil { // the second Enter, as the owner asked
			deps.logf("agent-bridge: second Enter for forced hop %s: %v", req.ID, err2)
		}
	}
	if err != nil {
		// send-keys may have reached zellij even when its client reports an
		// error. Retrying could run the same hop twice, so enter the same guarded
		// uncertain state and never paste this request again (nor press Enter again).
		rt.watchUnverifiedPaste(ctx, client, runner, deps, req, shown, prompt, senderName, cwd, pane, result, aborted, waited,
			unverifiedPaste{visible: visible, draft: stash})
		return true
	}
	if stash.text != "" {
		rt.putBackDraft(ctx, z, pane, req, stash)
	}
	rt.finishTypedInject(ctx, client, deps, req, shown, result, aborted, waited, pane)
	return true
}

// putBackDraft types the owner's set-aside draft back into the input. If that can't be done
// exactly, the draft stays in its local stash file and the owner is told where it is.
func (rt *Runtime) putBackDraft(ctx context.Context, z zellijDriver, pane resolvedZellijPane, req clicore.AgentRequest, draft setAside) {
	if restoreDraft(ctx, z, pane, draft.text) {
		dropDraftStash(draft)
		return
	}
	rt.notify("Share2Us", "Your unsent text in the "+req.Tool+" window was set aside for a prompt and couldn't be put back. It is saved in "+draft.file+".")
}

func safeTerminalText(s string) (string, bool) {
	if strings.ContainsRune(s, '\x1b') {
		return "", false
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return -1
		}
		return r
	}, s), true
}

// Claude renders a bracketed multiline paste asynchronously: immediately after
// zellij reports success, dump-screen can still show the old dim suggestion or
// only the first visible prefix, before Claude folds it into one [Pasted text]
// marker. Give that render transition a short bound. Any unrelated owner text,
// dialog, busy state, dump failure, or timeout still fails closed without Enter.
func waitForPastedClaudeInput(ctx context.Context, z zellijDriver, pane resolvedZellijPane, visible string) bool {
	deadline := time.Now().Add(pasteVerifyWindow)
	want := withoutWhitespace(visible)
	for {
		after, err := z.Dump(ctx, pane.Session, pane.Pane)
		if err != nil {
			return false
		}
		if pastedClaudeInput(after, visible) {
			return true
		}
		state := parseClaudeScreen(after)
		got := withoutWhitespace(state.Input)
		transitioning := state.InputEmpty || (got != "" && strings.HasPrefix(want, got))
		if state.Busy || state.Dialog || !transitioning || !time.Now().Before(deadline) {
			return false
		}
		timer := time.NewTimer(pasteVerifyPoll)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return false
		}
	}
}

func (rt *Runtime) finishTypedInject(ctx context.Context, client AgentClient, deps Deps, req clicore.AgentRequest, shown string, result <-chan string, aborted <-chan struct{}, waited time.Duration, pane resolvedZellijPane) {
	rt.holding.Add(1)
	poll := approvalPoll
	go func() {
		defer rt.holding.Add(-1)
		deps.logf("agent-bridge: typed inject %s into open session %s", req.ID, req.TargetSessionID)
		hop := HopRecord{Time: time.Now().UTC(), RequestID: req.ID, Tool: req.Tool, From: req.SenderDeviceID,
			Target: req.TargetSessionID, RanIn: req.TargetSessionID, Mode: "typed", Prompt: shown}
		if waited > 0 {
			hop.Waited = waited.Round(time.Second).String()
		}
		deadline := time.NewTimer(time.Until(requestDeadline(req)))
		defer deadline.Stop()
		ticker := time.NewTicker(poll)
		defer ticker.Stop()
		approvals := approvalWatch{}
		stuck := typedStuckWatch{}
		var out string
		keepGuard := false
	wait:
		for {
			select {
			case out = <-result:
				break wait
			case <-aborted:
				msg := rt.hub().takeEndReason(req.ID)
				if msg == "" {
					msg = "The typed turn was interrupted by a later owner turn."
				}
				_ = EndTypedGuard(req.TargetSessionID, req.ID)
				hop.Status = "failed"
				_ = AppendHop(hop)
				_ = client.AgentReportResult(ctx, req.ID, "failed", msg)
				return
			case <-deadline.C:
				if answer, ok := pendingResult(result); ok {
					out = answer
					break wait
				}
				if reported, ok := rt.hub().takeTypedReport(req.ID); ok {
					// The turn may still be running: the answer goes out, but the typed-guard marker stays (as it
					// did for a timed-out hop) until the turn's end or the orphan sweep removes it.
					out, keepGuard = reported, true
					break wait
				}
				rt.hub().withdraw(req.TargetSessionID, req.ID)
				if answer, ok := pendingResult(result); ok {
					out = answer // the turn ended between the checks above; after withdraw nothing more can arrive
					break wait
				}
				hop.Status = "failed"
				_ = AppendHop(hop)
				_ = client.AgentReportResult(ctx, req.ID, "failed", "The typed agent turn did not finish within "+injectHoldMax.String()+".")
				return
			case <-ticker.C:
				if answer, ok := pendingResult(result); ok {
					// The hub handed over an answer in the same round the timer fired: it wins over anything below.
					out = answer
					break wait
				}
				if cancelledBySender(ctx, client, req.ID) {
					deps.logf("agent-bridge: typed inject %s cancelled while running", req.ID)
					rt.hub().withdraw(req.TargetSessionID, req.ID)
					hop.Status = "cancelled"
					_ = AppendHop(hop)
					rt.interruptTypedTurn(ctx, deps, req.TargetSessionID, req.ID, pane.Session, pane.Pane)
					return
				}
				approvals.check(ctx, rt, client, req, pane)
				if reason := rt.typedStuck(&stuck, req.ID, req.TargetSessionID, approvals.screen, approvals.screenOK); reason != "" {
					if reported, ok := rt.hub().takeTypedReport(req.ID); ok {
						// The agent answered it, but its turn end never reached the daemon (a failed hook call, or a
						// window that is gone or unreadable). Send the answer, not a failure. An Esc on a bound turn is
						// not detected here yet: that is the guard-lease manager's job (guard-lease.md, slice 2).
						deps.logf("agent-bridge: typed inject %s ended with its report (%s)", req.ID, reason)
						out = reported
						break wait
					}
					rt.hub().withdraw(req.TargetSessionID, req.ID)
					if answer, ok := pendingResult(result); ok {
						out = answer // as at the deadline: the turn ended in between
						break wait
					}
					deps.logf("agent-bridge: typed inject %s given up: %s", req.ID, reason)
					_ = EndTypedGuard(req.TargetSessionID, req.ID)
					hop.Status = "failed"
					_ = AppendHop(hop)
					_ = client.AgentReportResult(ctx, req.ID, "failed", reason)
					return
				}
			case <-ctx.Done():
				return
			}
		}
		hop.Status = "done"
		_ = AppendHop(hop)
		if strings.TrimSpace(out) == "" {
			out = noReportResult
		}
		out = approvals.annotate(out)
		if len(out) > maxReportedResult {
			out = capReply(out)
		}
		_ = client.AgentReportResult(ctx, req.ID, "done", out)
		if !keepGuard {
			_ = EndTypedGuard(req.TargetSessionID, req.ID)
		}
	}()
}

// approvalPoll is how often a running typed turn's window is checked for Claude's
// approval dialog (todo ZT item 3: a turn blocked on approvals must not read as done).
var approvalPoll = 5 * time.Second

// approvalWatch tracks Claude's "Do you want to ...?" dialog during a typed turn.
type approvalWatch struct {
	showing, seen bool
	// The screen this tick read, shared with the stuck-hop watch so a tick dumps the window once.
	screen   string
	screenOK bool
}

func (w *approvalWatch) check(ctx context.Context, rt *Runtime, client AgentClient, req clicore.AgentRequest, pane resolvedZellijPane) {
	screen, err := rt.paneDriver().Dump(ctx, pane.Session, pane.Pane)
	w.screen, w.screenOK = screen, err == nil
	if err != nil {
		return
	}
	dialog := parseClaudeScreen(screen).Dialog
	switch {
	case dialog && !w.showing:
		w.showing, w.seen = true, true
		// "running", not "waiting": the turn has started, so it must not look cancellable.
		_ = client.AgentReportResult(ctx, req.ID, "running", "Waiting on approval: the "+req.Tool+" session is asking its owner to approve a step. The request continues once they answer.")
	case !dialog && w.showing:
		w.showing = false
		_ = client.AgentReportResult(ctx, req.ID, "running", typedDeliveredMsg(req.Tool))
	}
}

// annotate tells the sender that the turn needed approvals, so a turn that was blocked
// or partly refused doesn't read as a plain success.
func (w *approvalWatch) annotate(out string) string {
	if !w.seen {
		return out
	}
	return out + "\n\n(Note: the session asked its owner to approve steps during this turn; some may have been declined.)"
}

// noReportResult is the result of a turn that ended without a channel report and without
// a final agent message in the transcript (it should be rare: the Stop hook passes the
// last reply along).
const noReportResult = "Done, but no report: the agent ended its turn without a reply. Its work is in the session."

// unverifiedRecheck is how soon the input is re-read after an unconfirmed paste (Claude
// can take a moment to fold a long paste into its [Pasted text] marker), before falling
// back to the ordinary hold poll.
var unverifiedRecheck = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// stuckAfterChecks: re-reads that found someone else's text in the input before the
// sender is told the delivery is stuck.
const stuckAfterChecks = 4

// unverifiedPaste is what watchUnverifiedPaste needs to finish a delivery safely.
type unverifiedPaste struct {
	// visible is the exact text Share2Us typed.
	visible string
	// allowEnter is false once an Enter may already have reached the pane (send-keys
	// reported an error): pressing again could run the request twice.
	allowEnter bool
	// current re-resolves the pane right before Enter (the owner may have quit Claude).
	current func() (resolvedZellijPane, error)
	// draft is the owner's text set aside for this prompt ("" when none). It is typed back once the input is
	// empty again (after our Enter, or when the text never arrived); if the hop ends another way it stays in
	// its stash file and the owner is told where.
	draft setAside
	// pasteErr: zellij reported an error for the paste, so whether it arrived is unknown. An empty input then
	// only counts as "never arrived" once the live screen shows it on pasteErrEmptyReads reads spanning at
	// least pasteErrSettle (Claude draws a bracketed paste late; a scrolled pane shows frozen rows), and a
	// pane that is gone sends the hop back to the wait instead of watching it until it expires.
	pasteErr bool
}

// pasteErrEmptyReads and pasteErrSettle: how sure an empty input must be before a paste that reported an
// error is taken as never arrived and the prompt goes back to the wait.
var (
	pasteErrEmptyReads = 3
	pasteErrSettle     = 30 * time.Second
)

// watchUnverifiedPaste owns a hop after Paste succeeded but safe submission could not be
// proved yet. It never pastes again and never submits anyone else's text. It re-reads the
// input with a short backoff and presses Enter once, only when the input holds exactly
// the text Share2Us typed and the pane is still the same Claude. Text that differs is
// left alone; after a few checks the sender is told the delivery is stuck. The guard
// stays active until the turn ends, the owner clears the input, or the request expires.
func (rt *Runtime) watchUnverifiedPaste(ctx context.Context, client AgentClient, runner AgentRunner, deps Deps, req clicore.AgentRequest, shown, prompt, senderName, cwd string, pane resolvedZellijPane, result <-chan string, aborted <-chan struct{}, waited time.Duration, u unverifiedPaste) {
	rt.holding.Add(1)
	if u.allowEnter {
		_ = client.AgentReportResult(ctx, req.ID, "waiting", "Waiting: the text reached the Claude input but could not be confirmed yet. Share2Us presses Enter only if the input holds exactly this request.")
	} else {
		// Enter may already have reached the window, so this may be running: never offer
		// it as cancellable ("waiting" is).
		_ = client.AgentReportResult(ctx, req.ID, "running", "Typed into the open "+req.Tool+" window; Share2Us could not confirm the Enter key, so it will not press it again.")
	}
	recheck, holdPoll := append([]time.Duration(nil), unverifiedRecheck...), injectHoldPoll
	go func() {
		defer rt.holding.Add(-1)
		deadline := requestDeadline(req)
		// entered: Enter can no longer be pressed by us. pressed: WE pressed it here (a
		// cleared input then means the turn ran, not that the owner discarded our text).
		checks, unclean, entered, pressed, stuckReported := 0, 0, !u.allowEnter, false, false
		approvals := approvalWatch{}
		draft := u.draft
		started, emptyReads, goneReads := time.Now(), 0, 0
		// finishDone sends the hop's answer: its turn ended (submitted by Share2Us below, or by the owner), or the
		// agent had already reported it when the attempt was about to be given up.
		finishDone := func(out string, keepGuard bool) {
			hop := HopRecord{Time: time.Now().UTC(), RequestID: req.ID, Tool: req.Tool, From: req.SenderDeviceID,
				Target: req.TargetSessionID, RanIn: req.TargetSessionID, Mode: "typed", Status: "done", Prompt: shown}
			if waited > 0 {
				hop.Waited = waited.Round(time.Second).String()
			}
			_ = AppendHop(hop)
			if strings.TrimSpace(out) == "" {
				out = noReportResult
			}
			out = approvals.annotate(out)
			if len(out) > maxReportedResult {
				out = capReply(out)
			}
			_ = client.AgentReportResult(ctx, req.ID, "done", out)
			if !keepGuard {
				_ = EndTypedGuard(req.TargetSessionID, req.ID)
			}
		}
		// backToWait releases this attempt and returns the prompt to the ordinary wait/retry path. A hop the agent
		// already reported ran: it ends with that report instead (typing it again would run the task twice).
		backToWait := func(putBack bool) {
			if out, ok := rt.hub().takeTypedReport(req.ID); ok {
				if putBack && draft.text != "" && u.allowEnter {
					rt.putBackDraft(ctx, rt.paneDriver(), pane, req, draft) // the input is the owner's again
					draft = setAside{}
				}
				finishDone(out, false)
				return
			}
			rt.hub().withdraw(req.TargetSessionID, req.ID)
			if out, ok := pendingResult(result); ok {
				finishDone(out, false) // the turn ended in between: typing it again would run it twice
				return
			}
			_ = EndTypedGuard(req.TargetSessionID, req.ID)
			if putBack && draft.text != "" && u.allowEnter {
				// Our text never arrived (or was cleared): the input is the owner's again.
				rt.putBackDraft(ctx, rt.paneDriver(), pane, req, draft)
				draft = setAside{}
			}
			rt.holdInject(ctx, client, runner, deps, req, shown, prompt, senderName, cwd)
		}
		// keepDraft: the hop ends with the draft still set aside; it stays in its stash file.
		keepDraft := func() {
			if draft.text != "" {
				rt.notify("Share2Us", "Your unsent text in the "+req.Tool+" window was set aside for a prompt and was not put back. It is saved in "+draft.file+".")
				draft = setAside{}
			}
		}
		defer keepDraft()
		next := func() time.Duration {
			if checks < len(recheck) {
				return recheck[checks]
			}
			return holdPoll
		}
		timer := time.NewTimer(next())
		defer timer.Stop()
		for {
			select {
			case <-aborted:
				// As on the verified path: the daemon may have ended it (a release, a dead session) with its own
				// reason, and the typed-guard marker must go with it, or every later tool call stays blocked.
				msg := rt.hub().takeEndReason(req.ID)
				if msg == "" {
					msg = "The typed turn was interrupted by a later owner turn."
				}
				_ = EndTypedGuard(req.TargetSessionID, req.ID)
				_ = AppendHop(HopRecord{Time: time.Now().UTC(), RequestID: req.ID, Tool: req.Tool, From: req.SenderDeviceID,
					Target: req.TargetSessionID, Mode: "typed", Status: "failed", Prompt: shown})
				_ = client.AgentReportResult(ctx, req.ID, "failed", msg)
				return
			case out := <-result:
				// The turn ended (submitted by Share2Us below, or by the owner).
				finishDone(out, false)
				return
			case <-timer.C:
				if len(result) > 0 {
					continue // an answer is waiting (handed over in the same round): the next pass takes it
				}
				checks++
				if entered {
					approvals.check(ctx, rt, client, req, pane)
				}
				if !entered && cancelledBySender(ctx, client, req.ID) {
					rt.dropCancelledPaste(req, deps)
					return
				}
				if u.pasteErr && !entered && u.current != nil {
					if cur, cerr := u.current(); paneMovedOrGone(pane, cur, cerr) {
						if goneReads++; goneReads >= 2 {
							backToWait(false) // the pane is gone: the draft cannot go back there (keepDraft tells the owner)
							return
						}
					} else {
						goneReads = 0
					}
				}
				screen, err := rt.paneDriver().Dump(ctx, pane.Session, pane.Pane)
				if err == nil {
					state := parseClaudeScreen(screen)
					holdEmpty := false // an empty input not yet trusted after a paste error
					if u.pasteErr && !entered && !state.Busy && state.InputEmpty {
						// Judge "never arrived" on the live screen only, and only when it holds.
						if liveScreenAgrees(ctx, rt.paneDriver(), pane, screen, false) {
							emptyReads++
						} else {
							emptyReads = 0
						}
						holdEmpty = emptyReads < pasteErrEmptyReads || time.Since(started) < pasteErrSettle
					} else {
						emptyReads = 0
					}
					switch {
					case !entered && u.visible != "" && ourInputExactly(screen, u.visible, checks <= len(recheck) || (u.pasteErr && time.Since(started) < pasteErrSettle)):
						// Exactly our text and nothing else: safe to submit, once.
						if u.current != nil {
							if cur, cerr := u.current(); cerr != nil || cur != pane {
								break // a different process or pane now: never press Enter there
							}
						}
						entered = true
						if isCancelledErr(client.AgentReportResult(ctx, req.ID, "running", typedDeliveredMsg(req.Tool))) {
							rt.dropCancelledPaste(req, deps)
							return
						}
						if rt.paneDriver().Enter(ctx, pane.Session, pane.Pane) == nil {
							pressed = true
							deps.logf("agent-bridge: typed inject %s submitted after re-check", req.ID)
							if draft.text != "" {
								rt.putBackDraft(ctx, rt.paneDriver(), pane, req, draft) // as on the verified path
								draft = setAside{}
							}
						}
					case !pressed && !state.Busy && state.InputEmpty && !holdEmpty:
						// The owner cleared the unsubmitted text (or, after an uncertain
						// Enter, nothing is pending). Release the guard and return to the
						// ordinary wait/retry path.
						backToWait(true)
						return
					case !entered && !state.Busy && !state.InputEmpty:
						unclean++
						if unclean >= stuckAfterChecks && !stuckReported {
							stuckReported = true
							_ = client.AgentReportResult(ctx, req.ID, "waiting", "Stuck: input not clean. The Claude input holds other text, so Share2Us will not submit it. Clear it or submit it in that window.")
						}
					}
				}
				if time.Now().After(deadline) {
					if out, ok := rt.hub().takeTypedReport(req.ID); ok {
						finishDone(out, true) // the turn may still run: the marker stays, as for a timed-out hop
						return
					}
					rt.hub().withdraw(req.TargetSessionID, req.ID)
					if out, ok := pendingResult(result); ok {
						finishDone(out, false)
						return
					}
					_ = AppendHop(HopRecord{Time: time.Now().UTC(), RequestID: req.ID, Tool: req.Tool, From: req.SenderDeviceID,
						Target: req.TargetSessionID, Mode: "expired", Status: "failed", Prompt: shown})
					_ = client.AgentReportResult(ctx, req.ID, "failed", "The Claude input was not submitted or cleared within "+injectHoldMax.String()+".")
					return
				}
				timer.Reset(next())
			case <-ctx.Done():
				return
			}
		}
	}()
}

// dropCancelledPaste ends a typed hop the sender cancelled before Enter was pressed. The
// pasted text stays in the input (clearing someone's input box is not ours to do); the
// owner is told it was not submitted.
func (rt *Runtime) dropCancelledPaste(req clicore.AgentRequest, deps Deps) {
	rt.hub().withdraw(req.TargetSessionID, req.ID)
	_ = EndTypedGuard(req.TargetSessionID, req.ID)
	deps.logf("agent-bridge: inject %s cancelled by its sender before submission", req.ID)
	rt.notify("Share2Us", "A prompt in your "+req.Tool+" input was cancelled by its sender and was NOT submitted. You can clear it.")
	_ = AppendHop(HopRecord{Time: time.Now().UTC(), RequestID: req.ID, Tool: req.Tool, From: req.SenderDeviceID,
		Target: req.TargetSessionID, Mode: "typed", Status: "cancelled"})
}

// suggestionCandidate: the input holds one-row text that has stayed the same since the last look and is not
// already known to be the owner's draft, so it may be Claude's Tab-to-accept suggestion. They look the same in a
// screen dump (no dim attribute survives); probeSuggestion tells them apart once every other check has passed.
func (rt *Runtime) suggestionCandidate(session, screen string) bool {
	st := parseClaudeScreen(screen)
	if !claudeUIReady(screen) || st.Busy || st.Dialog || st.InputEmpty || st.Input == "" {
		return false
	}
	text := strings.TrimSpace(st.Input)
	rt.typedBlockMu.Lock()
	defer rt.typedBlockMu.Unlock()
	if rt.inputSeen == nil {
		rt.inputSeen, rt.draftKnown = map[string]string{}, map[string]string{}
	}
	stable := rt.inputSeen[session] == text
	rt.inputSeen[session] = text
	return stable && rt.draftKnown[session] != text
}

// probeSuggestion asks the input: one typed character replaces a suggestion but is appended to a draft. The
// character is removed at once either way, so a draft is left exactly as it was, and a draft is recorded so it
// is never probed twice. The probe reads the screen back, so it scrolls to the live one first: on a scrolled-up
// pane the key would never show and a suggestion would be taken for a draft. Not probed if the live input
// differs from what was judged.
func (rt *Runtime) probeSuggestion(ctx context.Context, z zellijDriver, pane resolvedZellijPane, session, screen string) bool {
	text := strings.TrimSpace(parseClaudeScreen(screen).Input)
	toLiveScreen(ctx, z, pane)
	if live, err := z.Dump(ctx, pane.Session, pane.Pane); err != nil || strings.TrimSpace(parseClaudeScreen(live).Input) != text {
		return false
	}
	if z.Key(ctx, pane.Session, pane.Pane, "x") != nil {
		return false
	}
	time.Sleep(suggestionProbeWait)
	after, err := z.Dump(ctx, pane.Session, pane.Pane)
	_ = z.Key(ctx, pane.Session, pane.Pane, "Backspace")
	if err != nil {
		return false
	}
	if strings.TrimSpace(parseClaudeScreen(after).Input) == "x" {
		return true
	}
	rt.typedBlockMu.Lock()
	rt.draftKnown[session] = text
	rt.typedBlockMu.Unlock()
	return false
}

var suggestionProbeWait = 300 * time.Millisecond

func (rt *Runtime) noteTypedBlock(id, reason string) {
	if reason == "" {
		return
	}
	rt.typedBlockMu.Lock()
	defer rt.typedBlockMu.Unlock()
	if rt.typedBlocks == nil {
		rt.typedBlocks = map[string]string{}
	}
	rt.typedBlocks[id] = reason
}

// takeTypedBlock returns (and clears) why the last typed attempt for id didn't happen.
func (rt *Runtime) takeTypedBlock(id string) string {
	rt.typedBlockMu.Lock()
	defer rt.typedBlockMu.Unlock()
	r := rt.typedBlocks[id]
	delete(rt.typedBlocks, id)
	return r
}

// typedReplyNote closes a typed prompt. Without it the agent saw a bare message, decided
// it had no way to answer the sender, and told its owner to relay the result by hand
// (bug report 2026-11-26), although the Stop hook returns its last reply.
const typedReplyNote = "(Share2Us: your final reply in this turn is sent back to the sender automatically. Just answer here; there is nothing to report or relay. If the share2us report tool is available, you may use it with this request id instead.)"

// foldedPasteLines reads Claude's "[Pasted text #N +L lines]" marker.
var foldedPasteLines = regexp.MustCompile(`^\[Pasted text[^]]*\+(\d+) lines\]$`)

// ourInputExactly: the Claude input holds exactly the text Share2Us typed. Claude may show
// a long paste as a folded marker; that counts only early (right after our paste, before
// the owner could plausibly replace it) and only when its line count is ours, because any
// later paste by the owner folds into the same kind of marker.
func ourInputExactly(screen, visible string, early bool) bool {
	s := parseClaudeScreen(screen)
	if !claudeUIReady(screen) || s.Busy || s.Dialog || s.Input == "" {
		return false
	}
	if withoutWhitespace(s.Input) == withoutWhitespace(visible) {
		return true
	}
	if !early {
		return false
	}
	m := foldedPasteLines.FindStringSubmatch(strings.TrimSpace(s.Input))
	if m == nil {
		return false
	}
	n, err := strconv.Atoi(m[1])
	lines := strings.Count(visible, "\n") + 1
	return err == nil && (n == lines || n == lines-1)
}

// isCancelledErr: the server refused a report because the sender cancelled the request.
func isCancelledErr(err error) bool {
	var apiErr *clicore.APIError
	return errors.As(err, &apiErr) && apiErr.Status == 409 && apiErr.Code == "cancelled"
}

// pendingResult reads an answer already waiting on a hop's result channel, without blocking. A select that took a
// timer may have skipped it in the same round; the hub has already forgotten the request by then.
func pendingResult(result <-chan string) (string, bool) {
	select {
	case out := <-result:
		return out, true
	default:
		return "", false
	}
}

// reportNote asks a Claude window (it has the share2us channel's report tool) to answer the request by id. The
// turn's last message stays the fallback.
func reportNote(requestID string) string {
	return "(Share2Us: when this task is done, call the share2us `report` tool with request_id " + requestID +
		" and your answer for the sender. If that tool isn't available, your final reply is sent back instead. Don't ask your user to relay it.)"
}

// typedPromptText is a hop typed into a Claude window: the delivered text, with the report instruction.
func typedPromptText(req clicore.AgentRequest, senderName, prompt string) string {
	return deliveredText(req, senderName, prompt, reportNote(req.ID))
}

// deliveredPromptText is a hop as the receiving session sees it: the header the guard hooks
// recognise (request id), then the prompt and the reply instruction.
func deliveredPromptText(req clicore.AgentRequest, senderName, prompt string) string {
	note := ""
	if !strings.Contains(prompt, "returns your final message to them automatically") {
		note = typedReplyNote // an older sender didn't add its own reply instruction
	}
	return deliveredText(req, senderName, prompt, note)
}

func deliveredText(req clicore.AgentRequest, senderName, prompt, note string) string {
	sender := req.SenderDeviceID
	if name := strings.TrimSpace(senderName); name != "" {
		sender = fmt.Sprintf("%q (%s)", name, req.SenderDeviceID)
		if req.SenderDeviceID == "" { // a channel task has no sending device
			sender = fmt.Sprintf("%q (sharenet @mention)", name)
		}
	}
	visible := fmt.Sprintf("[Share2Us] from device %s, request %s:\n\n%s", sender, req.ID, prompt)
	if note != "" {
		visible += "\n\n" + note
	}
	return visible + "\n\n" + consentNote
}

// consentNote tells the receiving agent how to get its owner's OK (ADR-055) instead of asking
// in a window nobody may be watching.
const consentNote = "(If this needs your owner's OK, don't ask here: run `s2u agent consent request --summary \"...\"`, put its link in your reply, and `s2u agent consent wait <id>`.)"

func typedDeliveredMsg(tool string) string {
	return "Delivered by typing into the open " + tool + " window (Zellij)."
}

func requestDeadline(req clicore.AgentRequest) time.Time {
	deadline := time.Now().Add(injectHoldMax)
	if created, err := time.Parse(time.RFC3339, req.CreatedAt); err == nil {
		deadline = created.Add(injectHoldMax)
	}
	return deadline
}

// forceSecondEnterAfter: the pause before Force send's second Enter, so Claude has taken the first.
var forceSecondEnterAfter = 400 * time.Millisecond

// forcedDraft is the owner's unsent text for Force send: it can be set aside only when it is the
// kind the stash holds (one short line); anything else is never destroyed.
func forcedDraft(st claudeScreenState) (string, bool) {
	text := strings.TrimSpace(st.Input)
	if text == "" || strings.Contains(text, "\n") || len([]rune(text)) > draftStashMax {
		return "", false
	}
	return text, true
}
