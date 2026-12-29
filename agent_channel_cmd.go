// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/share2us/cli-core/daemonctl"

	"github.com/share2us/cli/internal/daemon"
)

// agentChannel is `s2u agent channel`: the MCP channel server Claude starts in
// a session launched with `s2u claude`. Not meant to be run by hand.
func (a app) agentChannel(ctx context.Context) int {
	srv := &daemon.ChannelServer{
		FindSession: func(ctx context.Context) (string, error) {
			s, err := daemon.FindOwnSession(ctx)
			if err != nil {
				return "", err
			}
			return s.SessionID, nil
		},
		Call:  daemonctl.Call,
		Logf:  func(format string, args ...any) { fmt.Fprintf(a.stderr, format+"\n", args...) },
		Tools: a.channelAgentTools(),
	}
	if err := srv.Serve(ctx, os.Stdin, a.stdout); err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintf(a.stderr, "share2us channel: %v\n", err)
		return 1
	}
	return 0
}

// hookInput is the part of a Claude hook's stdin the guardrail uses.
type hookInput struct {
	SessionID      string         `json:"session_id"`
	PromptID       string         `json:"prompt_id"`
	Prompt         string         `json:"prompt"`
	TranscriptPath string         `json:"transcript_path"`
	CWD            string         `json:"cwd"`
	ToolName       string         `json:"tool_name"`
	ToolUseID      string         `json:"tool_use_id"`
	ToolInput      map[string]any `json:"tool_input"`
	TurnID         string         `json:"turn_id"` // Codex
	// Source and Reason: Claude's Interrupt hook (source user/session/system; reason stop/permission_denied/...).
	Source string `json:"source"`
	Reason string `json:"reason"`
	// LastAssistantMessage: newer Claude Code passes the turn's final text to Stop hooks.
	LastAssistantMessage string `json:"last_assistant_message"`
}

// stopHookReply is a typed request's reply for its sender. Claude can run the Stop hook
// before the final message reaches the transcript file: reading too early returned "no
// report", or an EARLIER progress line as the answer (2026-11-26). So the hook's own
// last-message field wins when Claude passes it; otherwise the transcript is re-read
// until its last reply stops changing.
func stopHookReply(in hookInput, request string) string {
	if request == "" {
		return ""
	}
	if r := strings.TrimSpace(in.LastAssistantMessage); r != "" {
		return r
	}
	last, stable := "", 0
	for i := 0; i < stopReplyTries; i++ {
		r := daemon.TranscriptLastReply(in.TranscriptPath, request)
		if r != "" && r == last {
			if stable++; stable >= 2 {
				return r
			}
		} else {
			stable = 0
		}
		last = r
		time.Sleep(stopReplyWait)
	}
	return last
}

var (
	stopReplyTries = 12
	stopReplyWait  = 250 * time.Millisecond
)

// agentHook is `s2u agent hook <event>`, run by Claude in an `s2u claude`
// session. SessionStart proves the guard settings loaded; PreToolUse applies a
// delivered hop's guardrails; Stop verifies the request before ending the hop.
// A daemon failure during a typed hop fails closed using its on-disk marker.
func (a app) agentHook(args []string) int {
	if len(args) != 1 {
		fmt.Fprintf(a.stderr, "usage: %s agent hook <session-start|user-prompt-submit|pre-tool-use|stop|interrupt|session-end>\n", commandName)
		return 2
	}
	var in hookInput
	// UseNumber: a tool's input is re-encoded into the text an approval covers, and a float64 would round a large
	// integer argument, so two different calls could share one approval.
	dec := json.NewDecoder(io.LimitReader(os.Stdin, 8<<20))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil || in.SessionID == "" {
		switch args[0] {
		case "headless-pre-tool-use", daemon.CodexPreToolUseHook, daemon.HostedPreToolUseHook:
			fmt.Fprintln(a.stdout, hookDeny("Share2Us: the guard could not identify this tool call."))
		case daemon.CodexStopHook:
			fmt.Fprintln(a.stdout, "{}")
		}
		return 0
	}
	if args[0] == daemon.HostedSessionStartHook {
		// A hosted Claude checks in: the hooks the service gave it are loaded (deliveries wait for this).
		if hostedID := os.Getenv(daemon.HostedSessionEnv); hostedID != "" && hostedID == in.SessionID {
			hostedCheckIn(in.SessionID, daemonctl.Call, time.Sleep)
		}
		return 0
	}
	if args[0] == daemon.HostedPreToolUseHook {
		a.hostedPreToolUse(in, daemonctl.Call)
		return 0
	}
	if hostedID := os.Getenv(daemon.HostedSessionEnv); hostedID != "" && hostedID == in.SessionID {
		// A session the daemon hosts (ADR-062) has its own guard hook (hosted-pre-tool-use) and no window: the
		// window hooks from the user's settings have nothing to do for it.
		return 0
	}
	if args[0] == "headless-pre-tool-use" {
		if deny, reason := daemon.HeadlessGitDecision(os.Getenv("S2U_HEADLESS_GUARD_PROJECT"), in.ToolName, in.ToolInput); deny {
			fmt.Fprintln(a.stdout, hookDeny(reason))
		}
		return 0
	}
	switch args[0] {
	case daemon.CodexPreToolUseHook:
		a.codexPreToolUse(in, daemonctl.Call, time.Sleep)
		return 0
	case daemon.CodexSessionStartHook, daemon.CodexPromptHook, daemon.CodexStopHook:
		a.codexWindowHook(args[0], in, daemonctl.Call)
		return 0
	}
	switch args[0] {
	case "session-start", daemon.SessionStartHookV2:
		daemon.RecordWindowControl(in.SessionID)
		a.proveTerminalHook(in.SessionID)
		a.followFolderAgent(in.SessionID)
		if args[0] == daemon.SessionStartHookV2 {
			a.proveTerminalPromptHook(in.SessionID)
		}
		markChannelGuardReady(in.SessionID, daemonctl.Call, time.Sleep)
	case "user-prompt-submit":
		daemon.RecordWindowControl(in.SessionID)
		// A just-started Claude process may not appear in `claude agents` at
		// SessionStart yet. This later hook gives the guard one more chance.
		ensureChannelGuardReady(in.SessionID, daemonctl.Call)
		if in.PromptID != "" {
			a.proveTerminalPromptHook(in.SessionID)
		}
		_ = daemon.BindTypedPromptIDAfter(in.SessionID, in.Prompt, in.PromptID, daemon.RecordPromptSubmit(in.SessionID, in.PromptID))
	case "pre-tool-use", daemon.PreToolUseHookV2:
		if daemon.TypedHopNotStarted(in.SessionID, in.TranscriptPath) {
			return 0 // the owner's own turn; the queued hop hasn't been submitted yet
		}
		// guardedRequest is what holds the guard (fail closed when the daemon can't confirm the policy); activeRequest
		// is the hop this turn is proven to be, the only one a later-turn check may abandon.
		guardedRequest := daemon.TypedGuardRequest(in.SessionID)
		activeRequest := sharedHopTurn(in, guardedRequest, false, daemonctl.Call)
		if activeRequest != "" {
			bound := daemon.TypedGuardPromptID(in.SessionID)
			if bound != "" && in.PromptID == "" {
				fmt.Fprintln(a.stdout, hookDeny("Share2Us: the guarded turn has no prompt identity; tool use is blocked."))
				return 0
			}
			if bound != "" && in.PromptID != bound &&
				daemon.TranscriptToolIsLaterOwnerTurn(in.TranscriptPath, activeRequest, in.ToolUseID) {
				a.abandonTypedTurn(in.SessionID, activeRequest)
				activeRequest = "" // a different turn; still check for an active channel hop
			}
		}
		resp, ok := daemonctl.Call(daemonctl.Request{Op: "channel-guarded", Args: map[string]string{"session": in.SessionID}})
		if !ok || !resp.OK {
			failClosed := activeRequest
			if failClosed == "" && guardedRequest != "" && daemon.SharedHopJoinedTurn(in.SessionID) != "" {
				failClosed = guardedRequest // a Shared hop not yet placed: this turn may be running it
			}
			if failClosed != "" {
				// The daemon answered "nothing guards this session" (or is down). A marker that outlives that
				// is an orphan: clear it instead of blocking every tool call for hours.
				age := daemon.OrphanGuardAgeDaemonDown
				if ok {
					age = daemon.OrphanGuardAgeDaemonUp
				}
				if daemon.ClearOrphanTypedGuard(in.SessionID, failClosed, age) {
					return 0
				}
				fmt.Fprintln(a.stdout, hookDeny("Share2Us: the guarded delivered turn cannot verify its policy; tool use is blocked until the turn ends (a stale guard clears by itself after a few minutes; the owner can also run `"+commandName+" agent release "+failClosed+"`)."))
			}
			return 0
		}
		var g struct {
			Strict  bool   `json:"strict"`
			Request string `json:"request"`
			Channel bool   `json:"channel"`
		}
		_ = json.Unmarshal(resp.Data, &g)
		hold := approvalHoldShort
		if args[0] == daemon.PreToolUseHookV2 {
			hold = approvalHold
		}
		a.guardedToolUse(in, g.Strict, g.Request, withGuardHolder, hold, daemonctl.Call, false, func(awaiting string) {
			// The sender must learn its request hit a wall, not just read a vague "done" — and,
			// when the owner is still deciding, that it continues by itself if allowed.
			_, _ = daemonctl.Call(daemonctl.Request{Op: "channel-denied", Args: map[string]string{
				"session": in.SessionID, "what": daemon.DescribeToolUse(in.ToolName, in.ToolInput), "approval": awaiting}})
		})
	case "stop":
		a.proveTerminalHook(in.SessionID)
		request := sharedHopTurn(in, daemon.TypedGuardRequest(in.SessionID), true, daemonctl.Call)
		if request != "" {
			if bound := daemon.TypedGuardPromptID(in.SessionID); bound != "" {
				if in.PromptID != bound {
					if in.PromptID != "" {
						a.abandonTypedTurn(in.SessionID, request)
					}
					request = ""
				}
			} else if daemon.TypedHopNotStarted(in.SessionID, in.TranscriptPath) {
				request = "" // the owner's turn ended; the queued hop runs next
			} else {
				matches, known := daemon.TranscriptRequestState(in.TranscriptPath, request)
				if known && !matches {
					a.abandonTypedTurn(in.SessionID, request)
				}
				if !matches {
					request = ""
				}
			}
		}
		completeHookTurn(in.SessionID, request, stopHookReply(in, request), daemonctl.Call)
	case daemon.InterruptHook:
		// An Esc (or a permission dialog answered with Esc) ended a turn: Claude runs no Stop for it.
		typedTurnInterrupted(in, daemonctl.Call)
	case "session-end":
		a.endTerminalSession(in.SessionID)
	}
	return 0
}

// sharedHopTurn applies a turn to a hop whose prompt joined a turn already running (Shared: no prompt id is its own,
// checked live on Claude Code 2.1.358) and returns the typed request to name for this turn ("" for none). Claude runs
// such a prompt inside the joined turn, or after it as its own turn whose prompt id no hook announced. So:
//   - the joined turn keeps it guarded but never names it;
//   - a turn whose last human prompt in the transcript is the hop's is its own turn: it is bound to it and named;
//   - at the end of any other turn after the joined one (turnEnd), the hop never ran as its own turn: Claude took it
//     into the joined turn or it was cleared, so it ends with SharedHopNotRunReply (its report, if it sent one).
//
// Mid-turn nothing ends it, so a stray hook id can never end a hop still queued; anything unproven keeps the guard.
func sharedHopTurn(in hookInput, request string, turnEnd bool, call daemon.ChannelCaller) string {
	joined := daemon.SharedHopJoinedTurn(in.SessionID)
	if request == "" || joined == "" {
		return request
	}
	if in.PromptID == "" || in.PromptID == joined {
		return ""
	}
	matches, known := daemon.TranscriptRequestState(in.TranscriptPath, request)
	if matches && daemon.BindSharedHop(in.SessionID, in.PromptID) {
		return request
	}
	if known && !matches && turnEnd {
		resp, ok := call(daemonctl.Request{Op: "channel-end-typed", Args: map[string]string{
			"session": in.SessionID, "request_id": request, "reason": daemon.SharedHopNotRunReply}})
		if ok && resp.OK {
			_ = daemon.EndTypedGuard(in.SessionID, request)
		}
	}
	return ""
}

// typedTurnInterrupted is a turn end without a Stop. A typed hop the agent already reported ends with its report,
// as at a Stop. An unreported hop ends (its sender told the turn was stopped) only when the interrupted turn is the
// one its prompt started: its bound prompt id is this turn's. Anything else keeps the guard.
func typedTurnInterrupted(in hookInput, call daemon.ChannelCaller) bool {
	request := sharedHopTurn(in, daemon.TypedGuardRequest(in.SessionID), true, call)
	if bound := daemon.TypedGuardPromptID(in.SessionID); request != "" && (bound == "" || in.PromptID != bound) {
		request = ""
	}
	return endHookTurn(in.SessionID, "channel-turn-interrupted", map[string]string{"session": in.SessionID, "request_id": request}, call)
}

// guardedToolUse applies the read-only policy to a tool call in a guarded turn. Anything but self-protection can be
// allowed by the agent's owner (ADR-052): a grant covers it, or the owner is asked and the command waits for the answer
// (up to hold). denied is told when the call is refused, with the approval link when the owner is still deciding.
// guardedToolUse applies the read-only policy to a guarded turn's tool call and asks the owner about a blocked one.
// grantAllow: when the owner allows it (now, or by a grant), answer "allow" so Claude runs it without its own
// permission prompt. A hosted session needs that: it runs with no terminal, so nobody could answer that prompt.
func (a app) guardedToolUse(in hookInput, strict bool, request string, holder func(reason, request string) string, hold time.Duration,
	call func(daemonctl.Request) (daemonctl.Response, bool), grantAllow bool, denied func(awaiting string)) {
	deny, reason := daemon.HookDecision(in.CWD, in.ToolName, in.ToolInput, strict)
	if !deny {
		return
	}
	reason = holder(reason, request)
	awaiting := ""
	if !daemon.SelfProtected(in.CWD, in.ToolName, in.ToolInput) {
		allowed, why, url := askOwner(in, reason, hold, call, time.Sleep)
		if allowed {
			out := map[string]any{}
			if why != "" { // allowed by the owner just now: say so in the window
				out["systemMessage"] = why
			}
			if grantAllow {
				msg := why
				if msg == "" {
					msg = "Share2Us: allowed by its owner."
				}
				out["hookSpecificOutput"] = map[string]any{"hookEventName": "PreToolUse",
					"permissionDecision": "allow", "permissionDecisionReason": msg}
			}
			if len(out) > 0 {
				raw, _ := json.Marshal(out)
				fmt.Fprintln(a.stdout, string(raw))
			}
			return
		}
		reason, awaiting = why, url
	}
	if denied != nil {
		denied(awaiting)
	}
	fmt.Fprintln(a.stdout, hookDeny(reason))
}

// hostedCheckInBudget is how long hostedCheckIn keeps trying, in sleeps between attempts. With twelve attempts of
// at most 400 ms each on top, it stays well inside the SessionStart hook's 30 s timeout (hostedSettings).
const hostedCheckInBudget = 20 * time.Second

// hostedCheckIn tells the service a hosted Claude's hooks are loaded, retrying (the service may be busy restoring
// sessions) for up to about 20 seconds: deliveries to it wait for this.
func hostedCheckIn(sessionID string, call func(daemonctl.Request) (daemonctl.Response, bool), sleep func(time.Duration)) bool {
	wait, slept := 200*time.Millisecond, time.Duration(0)
	for i := 0; i < 12; i++ {
		if resp, ok := call(daemonctl.Request{Op: "hosted-hook-ready", Args: map[string]string{"session": sessionID}}); ok && resp.OK {
			return true
		}
		if i == 11 || slept+wait > hostedCheckInBudget {
			break // no sleep after the last attempt
		}
		sleep(wait)
		slept += wait
		if wait < 3*time.Second {
			wait *= 2
		}
	}
	return false
}

// hostedPreToolUse is the guard of a session the daemon hosts (ADR-062). The daemon knows whose turn runs: the
// owner's own turns are not guarded; a delivered task's turn, and every turn while its background work is open or
// unreported, is. It fails closed: when the daemon cannot answer, nothing runs.
func (a app) hostedPreToolUse(in hookInput, call func(daemonctl.Request) (daemonctl.Response, bool)) {
	resp, ok := call(daemonctl.Request{Op: "hosted-guard", Args: map[string]string{"session": in.SessionID}})
	if !ok || !resp.OK {
		fmt.Fprintln(a.stdout, hookDeny("Share2Us: the hosted session's guard cannot be checked (the background service is not answering), so tool use is blocked."))
		return
	}
	var g struct {
		Guarded bool   `json:"guarded"`
		Request string `json:"request"`
		Strict  bool   `json:"strict"`
	}
	if err := json.Unmarshal(resp.Data, &g); err != nil {
		fmt.Fprintln(a.stdout, hookDeny("Share2Us: the hosted session's guard answer could not be read, so tool use is blocked."))
		return
	}
	if !g.Guarded {
		return
	}
	if daemon.LaunchesBackgroundWork(in.ToolName, in.ToolInput) {
		// Background work outlives the turn and wakes the agent later: in a delivered task it would keep the guard
		// on every turn after it (ADR-062 sticky guard). Not allowed, not even with an approval.
		fmt.Fprintln(a.stdout, hookDeny(withHostedGuardHolder("Share2Us: a delivered task cannot start background work or schedule later work; run it in the foreground.", g.Request)))
		return
	}
	a.guardedToolUse(in, g.Strict, g.Request, withHostedGuardHolder, approvalHold, call, true, nil)
}

// Claude may invoke SessionStart before its process appears in `claude agents`.
// Only an acknowledged registration proves this hook to the daemon.
func markChannelGuardReady(session string, call daemon.ChannelCaller, wait func(time.Duration)) bool {
	for attempt := 0; attempt < 3; attempt++ {
		resp, ok := call(daemonctl.Request{Op: "channel-guard-ready", Args: map[string]string{"session": session}})
		if ok && resp.OK {
			return true
		}
		if wait == nil {
			break
		}
		if attempt < 2 {
			wait(time.Duration(attempt+1) * 500 * time.Millisecond)
		}
	}
	return false
}

// Most owner prompts need no process discovery. Register again only if the
// daemon missed SessionStart or restarted since this Claude session began.
func ensureChannelGuardReady(session string, call daemon.ChannelCaller) bool {
	if resp, ok := call(daemonctl.Request{Op: "channel-guard-registered", Args: map[string]string{"session": session}}); ok && resp.OK {
		return true
	}
	return markChannelGuardReady(session, call, nil)
}

// The local typed marker is the fail-closed fallback if the daemon vanishes
// or refuses the Stop control. Clearing it before an acknowledgement would
// leave the daemon's request active while the hook stops enforcing it.
//
// reply is the agent's last message from the transcript: the typed turn's result when the
// agent didn't report through the channel.
func completeHookTurn(session, request, reply string, call daemon.ChannelCaller) bool {
	args := map[string]string{"session": session, "request_id": request}
	if request != "" && reply != "" {
		args["reply"] = reply
	}
	return endHookTurn(session, "channel-turn-ended", args, call)
}

// endHookTurn tells the daemon a turn ended and drops the markers of the typed requests it ended: the one the hook
// named, and any the agent reported during this turn (the daemon lists them).
func endHookTurn(session, op string, args map[string]string, call daemon.ChannelCaller) bool {
	resp, ok := call(daemonctl.Request{Op: op, Args: args})
	if !ok || !resp.OK {
		return false
	}
	var ended []string
	_ = json.Unmarshal(resp.Data, &ended)
	if args["request_id"] != "" && op == "channel-turn-ended" {
		ended = append(ended, args["request_id"])
	}
	for _, request := range ended {
		_ = daemon.EndTypedGuard(session, request)
	}
	return true
}

// A distinct Claude prompt_id means the typed turn is no longer the turn
// executing tools. Only an acknowledged daemon cancellation clears the marker;
// without the daemon, the later turn bypasses that stale marker by prompt id.
func (a app) abandonTypedTurn(session, request string) {
	resp, ok := daemonctl.Call(daemonctl.Request{Op: "channel-abandon-typed", Args: map[string]string{
		"session": session, "request_id": request,
	}})
	if ok && resp.OK {
		_ = daemon.EndTypedGuard(session, request)
	}
}

func (a app) proveTerminalHook(sessionID string) {
	s, err := daemon.FindOwnSession(context.Background())
	if err == nil && s.Tool == "claude" && s.SessionID == sessionID {
		_ = daemon.ProveTerminalHook(sessionID, s.PID, daemon.CurrentZellijPane())
	}
}

// approvalHold is how long a blocked command waits for its owner's answer before the agent
// is told to carry on without it (Share2Us continues the task if it is allowed later). The
// PreToolUse hook timeout (WriteChannelLaunchConfig) must stay above this.
var (
	approvalHold = 3 * time.Minute
	// approvalHoldShort is for windows whose hook runs under Claude's default timeout
	// (older launches): safely below the 60 s some Claude versions use.
	approvalHoldShort = 40 * time.Second
	approvalPoll      = 2 * time.Second
)

// askOwner checks the agent's grants, else files an approval request and holds. It returns
// whether to allow, and otherwise the refusal text for the agent.
// The third result is the approval page when the owner hasn't decided yet (the request is
// parked and continues if allowed).
func askOwner(in hookInput, reason string, hold time.Duration, call func(daemonctl.Request) (daemonctl.Response, bool), sleep func(time.Duration)) (bool, string, string) {
	return askOwnerOnce(in, reason, hold, call, sleep, false)
}

// askOwnerOnce is askOwner; reasked is set on its one second ask after a withdrawn join.
func askOwnerOnce(in hookInput, reason string, hold time.Duration, call func(daemonctl.Request) (daemonctl.Response, bool), sleep func(time.Duration), reasked bool) (bool, string, string) {
	text := daemon.ActionText(in.ToolName, in.ToolInput)
	// The guard's message speaks to the agent ("run it yourself"); the owner sees the why only.
	ownerReason := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(reason, "Share2Us: "), " Run it yourself if you want it."))
	ownerReason = strings.ReplaceAll(ownerReason, ", or ask with s2u agent suggest-run.", ".")
	resp, ok := call(daemonctl.Request{Op: "approval-check", Args: map[string]string{
		"session": in.SessionID, "tool": in.ToolName, "text": text, "reason": ownerReason}})
	var check struct {
		Decision, ID, URL, Display, Error string
	}
	if !ok || !resp.OK || json.Unmarshal(resp.Data, &check) != nil {
		return false, reason, ""
	}
	switch check.Decision {
	case "allow":
		return true, "", ""
	case "pending":
	default:
		if strings.HasPrefix(check.Error, "not sent to the owner") || strings.HasPrefix(check.Error, "the same action is already waiting") {
			return false, reason + " (" + check.Error + ".)", ""
		}
		return false, reason, ""
	}
	deadline := time.Now().Add(hold)
	for time.Now().Before(deadline) {
		sleep(approvalPoll)
		st, ok := call(daemonctl.Request{Op: "approval-status", Args: map[string]string{"id": check.ID}})
		var s struct{ Status, Note string }
		if !ok || json.Unmarshal(st.Data, &s) != nil {
			continue
		}
		note := ""
		if n := strings.TrimSpace(s.Note); n != "" {
			note = " The owner's note: " + n
		}
		switch s.Status {
		case "approved":
			return true, "Share2Us: the owner allowed `" + check.Display + "`." + note, ""
		case "denied":
			return false, "Share2Us: the owner of this machine declined `" + check.Display + "`." + note + " Don't try it another way; finish what you can without it and say what you couldn't do.", ""
		case "withdrawn":
			// A hosted prompt of this session withdrew the request this ask had joined (the two raced): ask again,
			// once, for the time left, instead of refusing what the owner never refused.
			if left := time.Until(deadline); !reasked && left > 0 {
				return askOwnerOnce(in, reason, left, call, sleep, true)
			}
			return false, reason, ""
		case "expired", "used":
			return false, reason, ""
		}
	}
	_, _ = call(daemonctl.Request{Op: "approval-park", Args: map[string]string{"id": check.ID, "session": in.SessionID}})
	return false, "Share2Us: this needs the machine owner's approval, and they've been asked (by email and in the Share2Us portal) but haven't answered yet. Don't retry it another way: finish what you can, say it is waiting for the owner's approval, and end your turn. If they allow it, Share2Us continues this task here.", check.URL
}

// followFolderAgent: a window started with `s2u claude` in a folder whose Claude agent is
// bound becomes that agent when the bound session is no longer open (a resume in another
// tab, a new session after /clear), keeping the agent id (todo ZW-10). It never takes over
// from a bound session that is still open in another window.
func (a app) followFolderAgent(sessionID string) {
	ctx := context.Background()
	s, err := daemon.FindOwnSession(ctx)
	if err != nil || s.Tool != "claude" || s.SessionID != sessionID {
		return
	}
	list, err := daemon.LoadBindings()
	if err != nil {
		return
	}
	b, ok := daemon.BindingFor(list, s.Project, "claude")
	if !ok || b.SessionID == "" || b.SessionID == sessionID {
		return
	}
	if daemon.IsHostedSession(b.SessionID) {
		return // the folder's agent is a session the service hosts (ADR-062): it has no window to lose
	}
	if live, err := (daemon.ClaudeRunner{}).Discover(ctx); err == nil {
		for _, d := range live {
			if d.SessionID == b.SessionID && d.Live {
				return // the agent's own window is still open: leave it
			}
		}
	}
	_, _, _ = daemon.BindSessionInPane(b.Project, "claude", b.Label, sessionID, daemon.CurrentZellijPane())
}

func (a app) proveTerminalPromptHook(sessionID string) {
	s, err := daemon.FindOwnSession(context.Background())
	if err == nil && s.Tool == "claude" && s.SessionID == sessionID {
		_ = daemon.ProveTerminalPromptHook(sessionID, s.PID, daemon.CurrentZellijPane())
	}
}

func (a app) endTerminalSession(sessionID string) {
	s, err := daemon.FindOwnSession(context.Background())
	if err == nil && s.Tool == "claude" && s.SessionID == sessionID {
		daemon.EndTerminalSession(sessionID, s.PID)
	}
}

// codexPreToolUse guards a headless Codex run the daemon started: the rules of a delivered
// Claude turn and the same ask-the-owner hold (ADR-052). The project, session and strict mode
// come from the run's environment, which the delivered prompt can't change. Every way out
// that isn't an allow prints a deny: Codex runs the tool on a hook error.
func (a app) codexPreToolUse(in hookInput, call func(daemonctl.Request) (daemonctl.Response, bool), sleep func(time.Duration)) {
	// In an `s2u codex` window only a delivered hop's turn is guarded; the owner's own turns
	// run under their own Codex settings.
	if os.Getenv(daemon.CodexLiveEnv) == "1" && !daemon.CodexTurnGuarded(in.SessionID, in.TurnID, in.TranscriptPath) {
		return
	}
	project := os.Getenv(daemon.CodexGuardProjectEnv)
	if project == "" {
		fmt.Fprintln(a.stdout, hookDeny("Share2Us: the Codex guard has no trusted project path; tool use is blocked."))
		return
	}
	if s := os.Getenv(daemon.CodexGuardSessionEnv); s != "" {
		in.SessionID = s
	}
	strict := os.Getenv(daemon.CodexGuardStrictEnv) == "1"
	checks, err := daemon.CodexToolCalls(project, in.ToolName, in.ToolInput)
	if err != nil {
		fmt.Fprintln(a.stdout, hookDeny(err.Error()))
		return
	}
	var allowedNow []string
	// One hold for the whole call (a patch can touch several files): the hook must answer
	// before Codex's timeout, which would let the tool run.
	deadline := time.Now().Add(approvalHold)
	for _, c := range checks {
		deny, reason := daemon.HookDecision(project, c.Tool, c.Input, strict)
		if !deny {
			continue
		}
		if daemon.SelfProtected(project, c.Tool, c.Input) {
			fmt.Fprintln(a.stdout, hookDeny(reason))
			return
		}
		one := in
		one.ToolName, one.ToolInput, one.CWD = c.Tool, c.Input, project
		hold := time.Until(deadline)
		if hold < approvalPoll {
			fmt.Fprintln(a.stdout, hookDeny(reason))
			return
		}
		allowed, why, _ := askOwner(one, reason, hold, call, sleep)
		if !allowed {
			fmt.Fprintln(a.stdout, hookDeny(why))
			return
		}
		if why != "" {
			allowedNow = append(allowedNow, why)
		}
	}
	if len(allowedNow) > 0 {
		out, _ := json.Marshal(map[string]any{"systemMessage": strings.Join(allowedNow, " ")})
		fmt.Fprintln(a.stdout, string(out))
	}
}

func hookDeny(reason string) string {
	out, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": reason,
	}})
	return string(out)
}

// claude is `s2u claude [claude args...]`: start Claude Code with the share2us
// channel and the guardrail hooks, so prompts sent to this session's agent
// appear in this window instead of waiting for it to close.
func (a app) claude(ctx context.Context, args []string) int {
	exe, err := os.Executable()
	if err != nil {
		return a.fail("find this program", err)
	}
	mcp, settings, err := daemon.WriteChannelLaunchConfig(exe, daemon.ClaudeHasInterruptHook(ctx))
	if err != nil {
		return a.fail("write the channel config", err)
	}
	_, _ = installClaudeSkill() // keep /s2u current with this build; best effort
	cmd := exec.CommandContext(ctx, "claude", append(daemon.ClaudeChannelArgs(mcp, settings), args...)...)
	// The agent bound to this directory knows who it is, so its posts into a
	// sharenet project are held to its owner's grant (ADR-050).
	if cwd, err := os.Getwd(); err == nil {
		daemon.SetAgentEnv(cmd, cwd)
	}
	// Ctrl-C belongs to Claude; this wrapper only waits for it. In a terminal s2u owns, so
	// a cancelled task can be interrupted with Escape even outside zellij.
	signal.Ignore(os.Interrupt)
	if err := daemon.RunInWindow(cmd); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		if errors.Is(err, exec.ErrNotFound) {
			fmt.Fprintln(a.stderr, "Claude Code is not installed (no `claude` on PATH).")
			return 1
		}
		return a.fail("run claude", err)
	}
	return 0
}

// channelHint reports the available delivery path. A verified Zellij pane can
// receive guarded prompts even when this organisation disables Claude channels.
func (a app) channelHint(sess daemon.DiscoveredSession) {
	if sess.Tool == "codex" {
		a.codexHint(sess)
		return
	}
	if sess.Tool != "claude" {
		return
	}
	if resp, ok := daemonctl.Call(daemonctl.Request{Op: "channel-ready", Args: map[string]string{"session": sess.SessionID}}); ok && resp.OK {
		fmt.Fprintln(a.stdout, "Prompts sent to this agent can appear in this window through the Share2Us channel.")
		return
	}
	if bindings, err := daemon.LoadBindings(); err == nil {
		if binding, ok := daemon.BindingForSession(bindings, sess.SessionID); ok &&
			daemon.TerminalTypedReady(sess.SessionID, sess.PID) {
			if pane, ok := daemon.FindZellijLocation(context.Background(), binding, sess); ok {
				fmt.Fprintf(a.stdout, "Prompts sent to this agent appear in this window through guarded Zellij delivery (tab %q, pane terminal_%s).\n", pane.TabName, pane.Pane)
				return
			}
		}
	}
	if sess.PID <= 1 {
		fmt.Fprintln(a.stdout, "Prompts wait until this session is live and its hooks are verified.")
		return
	}
	fmt.Fprintln(a.stdout, "Prompts sent to this agent wait while this window is open, and run in this session once you exit Claude.")
	fmt.Fprintln(a.stdout, "To get them in this window instead, start Claude with Share2Us next time:")
	fmt.Fprintf(a.stdout, "  s2u claude --resume %s\n", sess.SessionID)
	if exe, err := os.Executable(); err == nil {
		if mcp, settings, err := daemon.WriteChannelLaunchConfig(exe, daemon.ClaudeHasInterruptHook(context.Background())); err == nil {
			fmt.Fprintln(a.stdout, "or, the same with claude itself:")
			fmt.Fprintf(a.stdout, "  claude %s --resume %s\n", shellJoin(daemon.ClaudeChannelArgs(mcp, settings)), sess.SessionID)
		}
	}
	fmt.Fprintln(a.stdout, "(That loads the share2us channel, a Claude Code research preview. On a Team or Enterprise plan an admin must allow channels first.)")
}

// shellJoin quotes args that need it, for a line to paste into a shell.
func shellJoin(args []string) string {
	out := ""
	for i, a := range args {
		if i > 0 {
			out += " "
		}
		if a == "" || strings.ContainsAny(a, " \t'\"$`\\") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		out += a
	}
	return out
}

// withGuardHolder says which request is holding the guard and how its owner ends it, so a refusal that outlives
// its request is diagnosable instead of reading as the agent being unhelpful.
// withHostedGuardHolder names the delivered request a hosted session's turn is guarded for. The guard ends with the
// turn (or, for background work, when Claude reports it); there is nothing to release.
func withHostedGuardHolder(reason, request string) string {
	if request == "" {
		return reason + " (This turn runs read-only for a delivered request.)"
	}
	return reason + " (This turn runs read-only for delivered request " + request + ".)"
}

func withGuardHolder(reason, request string) string {
	if request == "" {
		return reason
	}
	return reason + " (This session is under the guard of delivered request " + request + ". If that request is finished, its owner can release it with `s2u agent release " + request + "`.)"
}
