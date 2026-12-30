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
	"sync"
	"time"
	"unicode"

	clicore "github.com/share2us/cli-core"
)

const (
	pasteVerifyWindow = time.Second
	pasteVerifyPoll   = 25 * time.Millisecond
)

// tryTypedInject attempts guarded delivery into an open Claude window. It returns true once the typed-lease manager
// has taken the hop. False means it typed nothing and the caller may use the normal channel/wait path.
func (rt *Runtime) tryTypedInject(ctx context.Context, client AgentClient, runner AgentRunner, deps Deps, req clicore.AgentRequest, binding Binding, session DiscoveredSession, shown, prompt, senderName, cwd string, waited time.Duration) bool {
	return rt.typedInject(ctx, client, runner, deps, req, binding, session, shown, prompt, senderName, cwd, waited, false)
}

// typedInject is tryTypedInject; force is the owner's "Force send" (owner 2026-12-08): type it now and press Enter
// twice, without waiting out a draft's age or the hourly limit. It still never types into a dialog or a screen that
// is not Claude's input (an Enter there could answer a permission prompt), still sets the owner's draft aside and puts
// it back, and is still guarded.
//
// A window whose turn is running is typed into too (owner 2026-12-30, guard-lease slice 2): Claude queues the task
// or hands it into the running turn, and the task is keyed by its request id, so it ends on its own report, never on
// "the next turn end". Once every check has passed, the task becomes a lease (lease_wiring.go): its marker is written,
// it is pasted and submitted, and from then on the lease manager owns it (its statuses, its guard, its end).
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
	cont := isContinuation(ctx) // set by continueAfterApproval only, never from the wire
	held, claimed := rt.leases().claimInject(req.ID, cont)
	if held {
		return true // already typed here, or waiting its turn to be (its lease owns it): never typed twice
	}
	if !claimed {
		deps.logf("agent-bridge: request %s is already being typed by another attempt", req.ID)
		return true // that attempt types it, or gives it back to the wait
	}
	defer rt.leases().releaseInject(req.ID)
	if cont {
		// Before any screen or draft work: a continuation waits while the task it continues is open, and stops for
		// good when it can never be typed here (its wait sends nothing more).
		switch st, why := rt.leases().continuationState(req.ID, req.TargetSessionID); st {
		case contLater:
			rt.noteTypedBlock(req.ID, why)
			return false
		case contEnded:
			deps.logf("agent-bridge: not continuing %s: %s", req.ID, why)
			return true
		}
	}
	if rt.hub().busyWith(req.TargetSessionID) {
		// A task delivered through the channel is still open there: one kind of task per window at a time.
		rt.noteTypedBlock(req.ID, "the previous message to this session is still being worked on")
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
	busy := windowBusy(before) // as the sweep reads it: a queued owner prompt makes the window busy too
	judged := before           // the screen as read; `before` may be blanked below when it only holds a suggestion
	suggestion := false
	var stash setAside // the owner's stale draft, set aside just before the paste and typed back after
	staleText := ""
	if !pasteableInput(before) && rt.suggestionCandidate(req.TargetSessionID, before) {
		before = "" // Claude's ghost-text suggestion, not anyone's draft: typing replaces it
		suggestion = true
	} else if st := parseClaudeScreen(before); !pasteableInput(before) && claudeUIReady(before) && !st.Dialog && !st.InputEmpty {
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
	} else if !pasteableInput(before) {
		rt.noteTypedBlock(req.ID, typedBlockReason(before))
		return false
	}
	strict := false
	if cr, ok := runner.(ClaudeRunner); ok {
		strict = cr.Strict
	}
	// Recorded as started before a typed-delivery slot is taken: a start that cannot be recorded must not use up the
	// hourly limit on every retry.
	newly, err := rt.hopStarting(deps, req)
	if err != nil {
		// Perhaps still listed as waiting: typing it now could run it twice after a restart.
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
		rt.hopNotStarted(deps, req, newly) // nothing was typed
		if rt.pausedLog.allow(req.TargetSessionID+"|"+limitReason, time.Now()) {
			deps.logf("agent-bridge: typed delivery paused for %s: %s %v (repeats are not logged for %s)", req.TargetSessionID, limitReason, limitErr, pausedLogEvery)
		}
		if limitReason != "" {
			rt.noteTypedBlock(req.ID, "typing into the window is rate limited here ("+limitReason+")")
		}
		return false
	}
	// notTyped gives back what this attempt took: nothing was typed, so it waits again.
	notTyped := func(reason string) bool {
		if reserved {
			rt.refundTypedDelivery(req.TargetSessionID) // nothing was typed: it must not count
		}
		rt.noteTypedBlock(req.ID, reason)
		rt.hopNotStarted(deps, req, newly)
		return false
	}
	visible := typedPromptText(req, senderName, prompt)
	if visible, safe = safeTerminalText(visible); !safe {
		return notTyped("")
	}
	if cancelledBySender(ctx, client, req.ID) {
		return notTyped("") // the hold path sees the cancel and drops it
	}
	// Every check says type now: only at this point is the pane scrolled to its live screen (a scrolled-up pane
	// shows frozen rows), so a prompt held back by any check does not pull the owner's view down on every poll.
	// The live screen must say the same, or nothing is typed this time and the next poll judges the live
	// screen. Nothing was typed, so the typed-delivery slot is given back.
	// The suggestion probe types a key and reads the screen, so it too runs only now that every refusal check
	// has passed. A draft (not a suggestion) is left alone this time and handled as a draft from the next poll.
	if suggestion && !rt.probeSuggestion(ctx, z, pane, req.TargetSessionID, judged) {
		return notTyped(typedBlockReason(judged))
	}
	if !liveScreenAgreesFor(ctx, z, pane, judged, suggestion, true) {
		return notTyped("the window changed while it was checked")
	}
	if staleText != "" {
		// Only now, with every other check passed, is the owner's draft saved and taken out of the input. (Saved
		// earlier, every refused poll would leave another file behind.)
		kept, err := saveDraftStash(req.TargetSessionID, staleText)
		if err != nil {
			return notTyped(typedBlockReason(judged))
		}
		stash = kept
		if !clearClaudeInput(ctx, z, pane) {
			rt.putBackDraft(ctx, z, pane, req, stash)
			return notTyped("its input holds unsent text that could not be set aside") // it waits again
		}
	}
	current := func() (resolvedZellijPane, error) {
		return resolveZellijPaneWith(ctx, z, binding, session, processPane)
	}
	d := &leaseDelivery{req: req, client: client, logf: deps.logf, shown: shown, waited: waited,
		deadline: requestDeadline(req), strict: strict, project: binding.Project, continuation: cont, visible: visible}
	if reserved {
		var once sync.Once
		d.refund = func() { once.Do(func() { rt.refundTypedDelivery(req.TargetSessionID) }) }
	}
	d.paste = func(ctx context.Context, deferred bool) pasteOutcome {
		if !deferred {
			out := rt.pasteTask(ctx, z, pane, current, client, deps, req, visible, stash, force, count, busy)
			d.queuedEnter = busy && out == pasteConfirmed
			return out
		}
		// Pumped later than this delivery's checks: the window is checked again, as for a new delivery, starting
		// with the session's binding as it is now. An owner draft that has stayed the same for draftStaleAfter is set
		// aside and put back after, as on the immediate path; a fresher one holds the task back until a later try.
		fresh, why, ok := currentTypedBinding(req.TargetSessionID)
		if why != "" {
			d.refused = why // turned off, or no longer bound: it can never be typed
			return pasteRefused
		}
		if !ok || !TerminalTypedReady(req.TargetSessionID, session.PID) {
			return pasteNotTyped // the bindings could not be read, or the window's hook proof is missing: later
		}
		current := func() (resolvedZellijPane, error) {
			return resolveZellijPaneWith(ctx, z, fresh, session, processPane)
		}
		now, err := current()
		if err != nil {
			return pasteNotTyped
		}
		screen, err := z.Dump(ctx, now.Session, now.Pane)
		if err != nil {
			return pasteNotTyped
		}
		staleText := ""
		suggestion := false
		if st := parseClaudeScreen(screen); !pasteableInput(screen) && claudeUIReady(screen) && !st.Dialog && !st.InputEmpty {
			// Text in the input: Claude's own ghost suggestion (the paste replaces it; it is never set aside or typed
			// back as real text), or the owner's draft. Only a draft proven by the probe is ever set aside.
			if rt.inputIsSuggestion(ctx, z, now, req.TargetSessionID, screen, false, false) {
				suggestion = true // already known to be a suggestion (the sweep probed it)
			} else {
				draft, stale := rt.staleDraft(req.TargetSessionID, screen)
				if !stale {
					return pasteNotTyped
				}
				if !rt.draftProven(req.TargetSessionID, draft) {
					// Stable for draftStaleAfter but never probed: it may be a suggestion. One key typed and removed
					// tells (a draft is left exactly as it was and recorded as one).
					if rt.probeSuggestion(ctx, z, now, req.TargetSessionID, screen) {
						suggestion = true
					} else if !rt.draftProven(req.TargetSessionID, draft) {
						return pasteNotTyped // the probe could not tell: later
					}
				}
				if !suggestion {
					staleText = draft
				}
			}
		} else if !pasteableInput(screen) {
			return pasteNotTyped
		}
		if !liveScreenAgreesFor(ctx, z, now, screen, suggestion, true) {
			return pasteNotTyped
		}
		var later setAside
		if staleText != "" {
			kept, err := saveDraftStash(req.TargetSessionID, staleText)
			if err != nil {
				return pasteNotTyped
			}
			later = kept
			if !clearClaudeInput(ctx, z, now) {
				rt.putBackDraft(ctx, z, now, req, later)
				return pasteNotTyped
			}
		}
		queued := windowBusy(screen)
		out := rt.pasteTask(ctx, z, now, current, client, deps, req, visible, later, force, count, queued)
		d.queuedEnter = queued && out == pasteConfirmed
		return out
	}
	switch rt.leases().deliver(ctx, d, session.PID, busy) {
	case deliverQueued:
		// The lease owns it but its paste waits its turn: nothing is typed now, so the owner's draft goes back.
		if stash.text != "" {
			rt.putBackDraft(ctx, z, pane, req, stash)
		}
	case deliverDropped:
		// Nothing was typed and nothing will be: the request ended here recently, or another process's lease holds
		// it. Give back what this attempt took; there is nothing to wait for.
		if stash.text != "" {
			rt.putBackDraft(ctx, z, pane, req, stash)
		}
		notTyped("")
		deps.logf("agent-bridge: not typing %s: it already ended here, or another window's task holds it", req.ID)
		return true
	case deliverEnded:
		// It ended here before (its final went out again): nothing typed now. The draft and the slot go back; the
		// start record stays, since the request did start here.
		if stash.text != "" {
			rt.putBackDraft(ctx, z, pane, req, stash)
		}
		if reserved {
			rt.refundTypedDelivery(req.TargetSessionID)
		}
		deps.logf("agent-bridge: not typing %s: it already ended here", req.ID)
		return true
	case deliverAlready:
		// A lease already owns it (typed or queued by another attempt): this one typed nothing. The draft and the
		// slot go back; the start record stays, since that lease's task did start.
		if stash.text != "" {
			rt.putBackDraft(ctx, z, pane, req, stash)
		}
		if reserved {
			rt.refundTypedDelivery(req.TargetSessionID)
		}
		deps.logf("agent-bridge: not typing %s: its lease already owns it", req.ID)
		return true
	case deliverBusy:
		if stash.text != "" {
			rt.putBackDraft(ctx, z, pane, req, stash)
		}
		return notTyped("another task is being typed into that window")
	case deliverLater:
		if stash.text != "" {
			rt.putBackDraft(ctx, z, pane, req, stash)
		}
		return notTyped("the task it continues is still open in that window")
	case deliverRefused:
		if stash.text != "" {
			rt.putBackDraft(ctx, z, pane, req, stash)
		}
		return notTyped("") // no persistent fail-closed marker: type nothing
	}
	deps.logf("agent-bridge: typed inject %s into open session %s", req.ID, req.TargetSessionID)
	return true
}

// pasteableInput: Claude's own input UI shows an empty input and no dialog. A running turn is fine (owner
// 2026-12-30): Claude queues the task behind it or hands it into it.
func pasteableInput(screen string) bool {
	s := parseClaudeScreen(screen)
	return claudeUIReady(screen) && !s.Dialog && s.InputEmpty
}

// pasteTask types a lease's task (the lease's Paste effect, row 3/4). It pastes once and never again. It presses
// Enter only when the input holds exactly the task and the pane is still the same Claude; otherwise the paste is
// unconfirmed (the text may have landed) and the lease manager takes it from there. A paste that reports an error
// may still land (zellij v0.46.1 gives up on every action after 1 s while the queued paste still arrives), so the
// input is re-read for a short while before it is called unconfirmed. Bounded well inside lease.PasteTimeout.
//
// queued: the window's turn is running (or prompts are queued behind it), so Enter queues the task rather than starting
// it. No "running" claim is made then: the sender may still cancel it while it waits, and the lease claims "running"
// when its turn starts (lease.ReasonTurnStarted). Only a cancel already made stops it before Enter.
func (rt *Runtime) pasteTask(ctx context.Context, z zellijDriver, pane resolvedZellijPane, current func() (resolvedZellijPane, error),
	client AgentClient, deps Deps, req clicore.AgentRequest, visible string, stash setAside, force bool, count int, queued bool) pasteOutcome {
	keepDraft := func() {
		if stash.text != "" {
			rt.notify("Share2Us", "Your unsent text in the "+req.Tool+" window was set aside for a prompt and was not put back. It is saved in "+stash.file+".")
		}
	}
	err := z.Paste(ctx, pane.Session, pane.Pane, visible)
	if err != nil {
		deps.logf("agent-bridge: paste for %s reported an error (it may still have landed): %v", req.ID, err)
	} else {
		rt.notify("Share2Us", fmt.Sprintf("A prompt reached your open %s input (%d/%d typed deliveries this hour)", req.Tool, count, typedDeliveryCap))
	}
	// An errored paste may still land late (zellij queues it; Claude draws a bracketed paste late): it is watched for
	// up to pasteErrSettle (inside pasteTaskMax, itself inside the lease machine's PasteTimeout). Only reads of the
	// live screen across all of it can show that it never landed.
	var settle time.Duration
	var watch *landWatch
	if err != nil {
		settle = pasteErrSettle // the whole of it: a paste is retyped only after it provably never landed
		watch = &landWatch{}
	}
	started := time.Now()
	if (err != nil || !waitForPastedClaudeInput(ctx, z, pane, visible)) && !recheckOurInput(ctx, z, pane, visible, settle, watch) {
		if err != nil && pasteNeverLanded(ctx, z, pane, current, watch, started) {
			// The paste errored and, after the whole settle time, the same Claude pane is idle with a provably empty
			// input: nothing landed, so nothing was typed. The owner's draft goes back and the lease may type the
			// task again later. Text that may have landed stays unconfirmed (never typed twice).
			deps.logf("agent-bridge: paste for %s errored and never landed; it will be typed again", req.ID)
			if stash.text != "" {
				rt.putBackDraft(ctx, z, pane, req, stash)
			}
			return pasteNotTyped
		}
		keepDraft()
		return pasteUnconfirmed
	}
	// The owner may exit Claude between the initial pane check and Enter. A shell can display the same prompt
	// marker, so revalidate both process and pane identity immediately before sending the key. zellij too busy to
	// list its sessions is not a gone pane: that lookup is retried for the settle time plus the recheck schedule.
	lookup := settle
	for _, w := range unverifiedRecheck {
		lookup += w
	}
	cur, cerr := current()
	for cerr != nil && !paneShownGone(cerr) && time.Since(started) < lookup && ctx.Err() == nil {
		time.Sleep(recheckEvery())
		cur, cerr = current()
	}
	if cerr != nil || cur != pane {
		keepDraft()
		return pasteUnconfirmed
	}
	if ctx.Err() != nil {
		// Out of time (pasteTaskMax): the text may be in the input, but nothing more is done for it here.
		keepDraft()
		return pasteUnconfirmed
	}
	// Into an idle window: claim "running" BEFORE Enter: the server refuses it once the sender cancelled, and refuses a
	// cancel once it is running, so the two can never both win. Into a busy one the task only queues: it stays
	// "waiting" (cancellable) until its turn starts, so only a cancel already made is checked.
	if queued && cancelledBySender(ctx, client, req.ID) {
		deps.logf("agent-bridge: inject %s cancelled by its sender before submission", req.ID)
		keepDraft()
		return pasteCancelled
	}
	if !queued && isCancelledErr(client.AgentReportResult(ctx, req.ID, "running", typedDeliveredMsg(req.Tool))) {
		deps.logf("agent-bridge: inject %s cancelled by its sender before submission", req.ID)
		keepDraft()
		return pasteCancelled
	}
	err = z.Enter(ctx, pane.Session, pane.Pane)
	if err == nil && force {
		time.Sleep(forceSecondEnterAfter)
		if err2 := z.Enter(ctx, pane.Session, pane.Pane); err2 != nil { // the second Enter, as the owner asked
			deps.logf("agent-bridge: second Enter for forced hop %s: %v", req.ID, err2)
		}
	}
	if err != nil {
		// send-keys may have reached zellij even when its client reports an error. Pressing again could run the
		// same task twice, so it is unconfirmed (never pasted or entered again).
		keepDraft()
		return pasteUnconfirmed
	}
	if stash.text != "" {
		rt.putBackDraft(ctx, z, pane, req, stash)
	}
	return pasteConfirmed
}

// landWatch records, for an errored paste, what every recheck read of the live screen showed: whether each one was
// the idle Claude with an empty input, how many there were, and when the last one ran.
type landWatch struct {
	reads    int
	notEmpty bool // some read showed text, a turn, a queued prompt or a dialog (or could not be read)
	last     time.Time
}

func (w *landWatch) see(screen string, err error) {
	if w == nil {
		return
	}
	w.reads++
	w.last = time.Now()
	if err != nil || !idleEmpty(screen) {
		w.notEmpty = true
	}
}

// idleEmpty: Claude's input is empty, with no dialog, no running turn and no queued prompt.
func idleEmpty(screen string) bool {
	return pasteableInput(screen) && !windowBusy(screen)
}

// landWatchMinReads is how many live-screen reads must all show an idle, empty input before an errored paste counts
// as never landed (one read is never proof).
const landWatchMinReads = 3

// pasteNeverLanded: an errored paste provably did not land and no one submitted it. Every live-screen read across
// the whole pasteErrSettle since the paste (at least landWatchMinReads of them) showed the same Claude pane idle with
// an empty input, and a last read now says the same. Anything less (fewer reads, a shorter watch cut by the paste's
// budget, one read with text) leaves it unconfirmed: never typed twice.
func pasteNeverLanded(ctx context.Context, z zellijDriver, pane resolvedZellijPane, current func() (resolvedZellijPane, error), w *landWatch, pasted time.Time) bool {
	if ctx.Err() != nil || w == nil || w.notEmpty || w.reads < landWatchMinReads || w.last.Sub(pasted) < pasteErrSettle {
		return false
	}
	if cur, err := current(); err != nil || cur != pane {
		return false
	}
	toLiveScreen(ctx, z, pane)
	screen, err := z.Dump(ctx, pane.Session, pane.Pane)
	return err == nil && idleEmpty(screen)
}

// recheckOurInput re-reads the input a few times after a paste that could not be confirmed at once (Claude can take a
// moment to fold a long paste into its [Pasted text] marker; an errored paste may land late): true once it holds
// exactly the text Share2Us typed. It follows unverifiedRecheck, then recheckEvery, for at least settle, all cut to the
// paste's budget (recheckEnd): a recheck that would fall past the end runs AT the end instead, so the last one always
// runs.
//
// watch, when set (an errored paste), scrolls to the live screen before each read and records what each read showed
// (pasteNeverLanded).
func recheckOurInput(ctx context.Context, z zellijDriver, pane resolvedZellijPane, visible string, settle time.Duration, watch *landWatch) bool {
	start := time.Now()
	end := recheckEnd(ctx, start, settle)
	at := start
	for i := 0; ; i++ {
		wait := recheckEvery()
		if i < len(unverifiedRecheck) {
			wait = unverifiedRecheck[i]
		}
		at = at.Add(wait)
		last := !at.Before(end)
		if last {
			at = end
		}
		timer := time.NewTimer(max(time.Until(at), 0))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return false
		}
		if watch != nil {
			toLiveScreen(ctx, z, pane)
		}
		screen, err := z.Dump(ctx, pane.Session, pane.Pane)
		watch.see(screen, err)
		if err == nil && ourInputExactly(screen, visible, true) {
			return true
		}
		if last {
			return false
		}
	}
}

// recheckReserveMax bounds the part of a paste's budget kept after its last recheck (the pane lookup, the "running"
// claim and Enter, or the never-landed check): a quarter of what is left when the rechecks start, at most this.
var recheckReserveMax = 2 * time.Second

// recheckEnd is when the last recheck runs: after the whole schedule (or settle, if longer), but never so late that
// what follows it does not fit before ctx's deadline (pasteTaskMax).
func recheckEnd(ctx context.Context, start time.Time, settle time.Duration) time.Time {
	var sched time.Duration
	for _, w := range unverifiedRecheck {
		sched += w
	}
	end := start.Add(max(settle, sched))
	if dl, ok := ctx.Deadline(); ok {
		reserve := min(recheckReserveMax, max(dl.Sub(start), 0)/4)
		if cut := dl.Add(-reserve); cut.Before(end) {
			end = cut
		}
	}
	return end
}

// recheckEvery is the pause between the extra input checks after the scheduled ones (the last scheduled pause).
func recheckEvery() time.Duration {
	if n := len(unverifiedRecheck); n > 0 {
		return unverifiedRecheck[n-1]
	}
	return 250 * time.Millisecond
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
		// A running turn is fine: a task may be typed into a busy window (owner 2026-12-30).
		if state.Dialog || !transitioning || !time.Now().Before(deadline) {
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

// noReportResult is the result of a turn that ended without a report and without a final agent message (it should be
// rare: the Stop hook passes the last reply along).
const noReportResult = "Done, but no report: the agent ended its turn without a reply. Its work is in the session."

// unverifiedRecheck is how soon the input is re-read after a paste that could not be confirmed at once (Claude can
// take a moment to fold a long paste into its [Pasted text] marker). It is cut to the paste's budget (pasteTaskMax,
// inside lease.PasteTimeout) by recheckEnd, with the last recheck moved to the end of that budget so it always runs.
var unverifiedRecheck = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// pasteErrSettle: how long an owner-approved run waits for a paste that reported an error to land (run_request.go).
var pasteErrSettle = 30 * time.Second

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
	if rt.draftKnown == nil {
		rt.draftKnown = map[string]string{}
	}
	rt.draftKnown[session] = text
	rt.typedBlockMu.Unlock()
	return false
}

var suggestionProbeWait = 300 * time.Millisecond

// draftProven: the probe showed that text in the session's input is the owner's draft, not a suggestion.
func (rt *Runtime) draftProven(session, text string) bool {
	rt.typedBlockMu.Lock()
	defer rt.typedBlockMu.Unlock()
	return text != "" && rt.draftKnown[session] == text
}

// currentTypedBinding reloads a session's binding for a deferred paste. why is set when typed delivery can never
// happen for it (turned off, or the binding is gone); ok is false when the bindings could not be read (try later).
func currentTypedBinding(session string) (b Binding, why string, ok bool) {
	list, err := LoadBindings()
	if err != nil {
		return Binding{}, "", false
	}
	b, found := BindingForSession(list, session)
	switch {
	case !found:
		return b, "the session is no longer bound to Share2Us, so the task was never typed", true
	case b.TypedDeliveryDisabled || b.Zellij == nil:
		return b, "typed delivery was turned off for the session, so the task was never typed", true
	}
	return b, "", true
}

// inputIsSuggestion: the text in Claude's input is its own ghost suggestion, not anyone's draft (zellij's dump drops
// the dim colour that tells them apart). A stable text that is not a known draft is probed (one key typed and
// removed) only when probe is set. The answer is remembered for that text only while the input keeps it: a changed or
// empty input forgets it (forgetSuggestion). fresh ignores the remembered answer and probes again (right before a
// reminder is typed: the owner may have accepted the same suggestion with Tab, which leaves a real draft with the
// same text).
func (rt *Runtime) inputIsSuggestion(ctx context.Context, z zellijDriver, pane resolvedZellijPane, session, screen string, probe, fresh bool) bool {
	text := strings.TrimSpace(parseClaudeScreen(screen).Input)
	if text == "" {
		rt.forgetSuggestion(session)
		return false
	}
	rt.typedBlockMu.Lock()
	known := rt.suggestionKnown[session]
	if known != text || fresh {
		delete(rt.suggestionKnown, session) // the input changed (or is judged again): the old answer is void
	}
	rt.typedBlockMu.Unlock()
	if known == text && !fresh {
		return true
	}
	if !probe || !rt.suggestionCandidate(session, screen) || !rt.probeSuggestion(ctx, z, pane, session, screen) {
		return false
	}
	rt.typedBlockMu.Lock()
	if rt.suggestionKnown == nil {
		rt.suggestionKnown = map[string]string{}
	}
	rt.suggestionKnown[session] = text
	rt.typedBlockMu.Unlock()
	return true
}

// forgetSuggestion drops the remembered suggestion of a session (its input is empty or holds something else now).
func (rt *Runtime) forgetSuggestion(session string) {
	rt.typedBlockMu.Lock()
	delete(rt.suggestionKnown, session)
	rt.typedBlockMu.Unlock()
}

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
	if !claudeUIReady(screen) || s.Dialog || s.Input == "" { // a running turn is fine (owner 2026-12-30)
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
