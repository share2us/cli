// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/share2us/cli-core/daemonctl"
)

// Permission prompts of a hosted Claude (ADR-062 P1, slice 3). The process runs with --permission-prompt-tool stdio:
// whenever Claude would ask its user for permission it sends a can_use_tool control request on its stream instead,
// and waits, for as long as it takes, for the answer. Nobody watches a terminal for a hosted session, so the service
// answers:
//   - in a guarded turn (a delivered task, or any turn while the sticky guard holds) the guard hook has already
//     run. Self-protected files, background work and questions are refused; the rest goes to the owner, tied to the
//     delivered request. Nothing is allowed here just because the guard allows it: Claude asks only when its own
//     rules want a person to decide.
//   - in the owner's own turn every prompt goes to the owner's approvals (ADR-052): phone, portal or email, with the
//     same grants that cover guarded actions.
// The turn waits while the owner decides. The wait ends when they answer, when the turn is no longer the running one
// (interrupted, cancelled, past its deadline), or after hostedPermitHold.

// hostedPermitHold is the longest a permission prompt waits for the owner.
var hostedPermitHold = 30 * time.Minute

// hostedRefileMargin is the least time left in the hold for a prompt to ask again after a withdrawn join.
var hostedRefileMargin = time.Minute

// hostedPermitPoll is how often a waiting prompt checks the owner's answer.
var hostedPermitPoll = 2 * time.Second

// canUseTool is the part of Claude's can_use_tool control request the service reads.
type canUseTool struct {
	Request struct {
		Subtype   string         `json:"subtype"`
		ToolName  string         `json:"tool_name"`
		Input     map[string]any `json:"input"`
		ToolUseID string         `json:"tool_use_id"`
	} `json:"request"`
}

// hostedPermitRequest is one permission prompt, with what the service knew about the turn when it came.
type hostedPermitRequest struct {
	session string // the hosted session id
	project string // its folder
	tool    string
	input   map[string]any
	guarded bool   // the guard applied to the turn
	request string // the delivered request the guard is for, if any
	turnID  string // the running turn's id, "" when none was running
	// running reports whether that turn is still the one running in the same process.
	running func() bool
	// refiled: this prompt already asked again after a request it joined was withdrawn (it asks again only once),
	// within the hold that ends at deadline.
	refiled  bool
	deadline time.Time
}

func permitAllow(input map[string]any) map[string]any {
	if input == nil {
		input = map[string]any{}
	}
	return map[string]any{"behavior": "allow", "updatedInput": input}
}

func permitDeny(message string) map[string]any {
	return map[string]any{"behavior": "deny", "message": message}
}

// hostedControlRequest answers a hosted Claude's control request. Only can_use_tool is answered; anything else is refused,
// so Claude falls back to its own behaviour for it.
func (rt *Runtime) hostedControlRequest(ctx context.Context, h *hostedHost, e *hostedEntry, self *hostedSelf, subtype string, raw json.RawMessage) (any, error) {
	if subtype != "can_use_tool" {
		return nil, errors.New("Share2Us does not answer " + subtype + " requests for a hosted session")
	}
	var in canUseTool
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // large integers reach the tool, and the approval's hash, exactly as Claude sent them
	if err := dec.Decode(&in); err != nil {
		return permitDeny("Share2Us could not read this permission request, so it is refused."), nil
	}
	h.mu.Lock()
	sess, project := self.sess, e.rec.Project
	sessionID := e.rec.SessionID
	h.mu.Unlock()
	// Fails closed: with no process to ask, the prompt is treated as a guarded turn's.
	p := hostedPermitRequest{session: sessionID, project: project, tool: in.Request.ToolName, input: in.Request.Input,
		guarded: true, running: func() bool { return false }}
	if sess != nil {
		t, guarded := sess.Guard()
		p.guarded, p.request = guarded, t.Owner.RequestID
		if p.request == "" && t.Owner.Inherited != nil {
			p.request = t.Owner.Inherited.RequestID
		}
		if p.request != "" && !rt.stillRunning(sessionID, p.request) {
			// A turn Claude started by itself inherits the guard of the last turn that started, which may be a
			// delivered request that has finished. Its approval must not reopen that request's reply: it is filed for
			// no request (still guarded).
			p.request = ""
		}
		if cur, ok := sess.Current(); ok {
			p.turnID = cur.ID
			p.running = func() bool {
				now, ok := sess.Current()
				return ok && now.ID == cur.ID
			}
		}
	}
	return rt.hostedPermit(ctx, p), nil
}

// hostedPermit decides one permission prompt; see the comment at the top of this file.
func (rt *Runtime) hostedPermit(ctx context.Context, p hostedPermitRequest) map[string]any {
	if !p.guarded && !p.refiled {
		// The owner's own turn, with a session screen open: asked there (slice 4). If the screen goes away before an
		// answer, it goes to the owner's approvals below.
		if answer, decided := rt.askOnScreen(ctx, p); decided {
			return answer
		}
	}
	if p.tool == "AskUserQuestion" {
		return permitDeny("Share2Us: nobody can answer questions in this hosted session now (no session screen is open, or this is a delivered task). Decide yourself with what you know, or end your turn and say what you need.")
	}
	if p.guarded {
		if LaunchesBackgroundWork(p.tool, p.input) {
			return permitDeny("Share2Us: a delivered task cannot start background work or schedule later work; run it in the foreground.")
		}
		if SelfProtected(p.project, p.tool, p.input) {
			return permitDeny("Share2Us: a delivered task cannot change this; it protects the machine owner's settings.")
		}
		// Not allowed here just because the guard would allow it: Claude asks only when its own rules want a person
		// to decide (the owner's ask rules, the paths Claude protects), and that answer is the owner's.
	}
	text := ActionText(p.tool, p.input)
	// A can_use_tool request does not say which folder the shell is in (it carries tool_name, input, tool_use_id and
	// permission_suggestions only; Claude Code 2.1.358), and the launch folder is not it after a cd. For a delivered
	// task no "cwd" is sent, so a timed grant fails closed (resolvedFrom): no recursive search, no git, no relative path
	// judged as inside the project. In the owner's own turn the guard is not defending against a remote sender, so the
	// grant is judged from the session's project.
	args := map[string]string{"session": p.session, "tool": p.tool, "text": text, "for_request": ""}
	if p.guarded {
		args["reason"] = "A delivered task in your hosted Claude session asked to use this tool."
		args["for_request"] = p.request
	} else {
		args["cwd"] = p.project
		args["owner_turn"] = "1"
		args["reason"] = "Your own hosted Claude session asked to use this tool. If you allow it for a time or always, " +
			"tasks delivered to this agent may also run it in that time."
	}
	resp := rt.approvalCheck(ctx, args)
	var check struct{ Decision, ID, Display, Error, Created string }
	if json.Unmarshal(resp.Data, &check) != nil {
		return permitDeny("Share2Us could not ask the owner of this machine, so this is refused.")
	}
	switch check.Decision {
	case "allow":
		return permitAllow(p.input)
	case "pending":
	default:
		msg := "Share2Us could not ask the owner of this machine for approval, so this is refused."
		if check.Error != "" {
			msg = "Share2Us could not ask the owner of this machine for approval (" + strings.TrimSuffix(check.Error, ".") + "), so this is refused."
		}
		return permitDeny(msg)
	}
	// Stopping without an answer withdraws the request if this is the last hosted prompt waiting on it (see
	// leaveApproval); leave reports whether it was withdrawn. Any other way out only stops waiting.
	left := false
	leave := func(withdraw bool) bool {
		if left {
			return false
		}
		left = true
		return rt.leaveApproval(ctx, check.ID, withdraw)
	}
	defer leave(false)
	withdraw := func() bool { return leave(true) }
	if p.deadline.IsZero() {
		p.deadline = time.Now().Add(hostedPermitHold)
	}
	timer := time.NewTimer(time.Until(p.deadline)) // asking again keeps the first ask's hold
	defer timer.Stop()
	tick := time.NewTicker(hostedPermitPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			// Claude withdrew the request, or the session ended: the answer is not read.
			withdraw()
			return permitDeny("Share2Us: this permission request was withdrawn.")
		case <-timer.C:
			if !withdraw() {
				// Not withdrawn: the owner may have answered since the last look (the server refuses to withdraw an
				// answered request). Honour an approval that came in just in time.
				if st := rt.approvalStatusOp(ctx, check.ID); statusOf(st) == "approved" {
					return permitAllow(p.input)
				}
			}
			return permitDeny("Share2Us: the owner of this machine was asked (phone, portal and email) to allow `" + check.Display +
				"` but has not answered in time. Don't try it another way: finish what you can, say it needs the owner's approval, and end your turn.")
		case <-tick.C:
			if p.turnID != "" && !p.running() {
				withdraw()
				return permitDeny("Share2Us: the turn that asked for this has ended.")
			}
			st := rt.approvalStatusOp(ctx, check.ID)
			var s struct{ Status, Note string }
			if json.Unmarshal(st.Data, &s) != nil {
				continue
			}
			note := ""
			if n := strings.TrimSpace(s.Note); n != "" {
				note = " The owner's note: " + n
			}
			switch s.Status {
			case "approved":
				return permitAllow(p.input)
			case "denied":
				return permitDeny("Share2Us: the owner of this machine declined `" + check.Display + "`." + note +
					" Don't try it another way; finish what you can without it and say what you couldn't do.")
			case "used":
				return permitDeny("Share2Us: the owner allowed `" + check.Display + "` once, and another call already used it. Ask again if it is still needed.")
			case "expired", "withdrawn":
				// Only with time left to wait for an answer (a minute at least), or the owner is asked about a request
				// withdrawn again at once.
				if check.Created != "1" && !p.refiled && time.Until(p.deadline) > hostedRefileMargin {
					// The request this prompt joined was withdrawn by the prompt that filed it (or ran out) while this
					// one still waits: ask the owner again, once, instead of refusing what nobody refused.
					leave(false)
					p.refiled = true
					return rt.hostedPermit(ctx, p)
				}
				return permitDeny("Share2Us: the owner's approval for `" + check.Display + "` expired before it was used.")
			}
		}
	}
}

// statusOf is the status in an approvalStatusOp response ("" when unreadable).
func statusOf(r daemonctl.Response) string {
	var s struct{ Status string }
	_ = json.Unmarshal(r.Data, &s)
	return s.Status
}

// stillRunning reports whether requestID is the delivered request running headless in session (between its turn
// starting and its hop settling).
func (rt *Runtime) stillRunning(session, requestID string) bool {
	s := rt.approvals()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headless[session] == requestID
}

// askOnScreen asks the owner on the session's screen, if one is open. decided is false when no screen is open, or the
// screen went away before an answer: the caller then asks the owner's approvals instead.
func (rt *Runtime) askOnScreen(ctx context.Context, p hostedPermitRequest) (map[string]any, bool) {
	h := rt.hostedSessions()
	if !h.screenOpen(p.session) {
		return nil, false
	}
	a := HostedAsk{Kind: askPermission, Tool: p.tool, TurnID: p.turnID}
	if p.tool == "AskUserQuestion" {
		a.Kind = askQuestion
		raw, err := json.Marshal(p.input["questions"])
		var qs []struct {
			Question string `json:"question"`
		}
		showable := err == nil && json.Unmarshal(raw, &qs) == nil && len(qs) > 0
		for _, q := range qs {
			showable = showable && strings.TrimSpace(q.Question) != ""
		}
		if !showable {
			return nil, false // nothing the screen could show: refused as with no screen
		}
		a.Questions = raw
	} else {
		display, why := actionDisplay(ActionText(p.tool, p.input))
		if why != "" {
			return nil, false // an action the owner cannot see is not approved on the screen either (the approvals refuse it)
		}
		a.Display = display
	}
	la, drop := h.addAsk(p.session, a)
	defer drop()
	timer := time.NewTimer(hostedPermitHold)
	defer timer.Stop()
	tick := time.NewTicker(hostedPermitPoll)
	defer tick.Stop()
	for {
		select {
		case ans := <-la.answer:
			note := ""
			if m := strings.TrimSpace(ans.message); m != "" {
				note = " The owner's note: " + m
			}
			if a.Kind == askQuestion {
				if !ans.allow || len(ans.answers) == 0 {
					return permitDeny("Share2Us: the owner chose not to answer." + note + " Decide yourself with what you know."), true
				}
				updated := maps.Clone(p.input)
				if updated == nil {
					updated = map[string]any{}
				}
				updated["answers"] = ans.answers
				return permitAllow(updated), true
			}
			if ans.allow {
				return permitAllow(p.input), true
			}
			return permitDeny("Share2Us: the owner of this machine declined this on the session screen." + note +
				" Don't try it another way; finish what you can without it and say what you couldn't do."), true
		case <-ctx.Done():
			return permitDeny("Share2Us: this permission request was withdrawn."), true
		case <-timer.C:
			return permitDeny("Share2Us: the owner did not answer on the session screen. Don't try it another way: finish what you can and end your turn."), true
		case <-tick.C:
			if p.turnID != "" && !p.running() {
				return permitDeny("Share2Us: the turn that asked for this has ended."), true
			}
			if time.Since(h.lastViewed(p.session)) > hostedScreenGone {
				return nil, false // the screen was closed: the owner's approvals take it from here
			}
		}
	}
}
