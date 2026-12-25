// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli/internal/hosted"
)

// hostedCancelWait bounds how long a cancelled or overdue task's interrupt may take.
var hostedCancelWait = 10 * time.Second

// deliverHosted queues a delivered request as a guarded turn of the hosted session it targets (ADR-062) and reports
// the turn's result to the sender. It reports false, having done nothing, when the session is not hosted here and
// running; the caller then delivers it another way or holds it.
func (rt *Runtime) deliverHosted(ctx context.Context, client AgentClient, deps Deps, req clicore.AgentRequest, shown, prompt, senderName string, waited time.Duration) bool {
	h := rt.hostedSessions()
	if _, _, ok := h.entry(req.TargetSessionID); !ok {
		return false
	}
	// Waiting until it is written to Claude: a restart before then hands it back, and it runs once (hopheld.go).
	rt.parkHop(deps, req)
	owner := hosted.Owner{Kind: hosted.OwnerTask, RequestID: req.ID, From: senderName}
	text := deliveredPromptText(req, senderName, prompt)
	onStart := func() {
		if _, err := rt.hopStarting(deps, req); err != nil {
			deps.logf("hosted: could not record that %s started (a restart could hand it back): %v", req.ID, err)
		}
	}
	turn, result, err := h.enqueue(req.TargetSessionID, owner, text, onStart)
	if err != nil {
		rt.unpark(req)
		return false
	}
	deps.logf("agent-bridge: queued request %s as turn %s of hosted session %s", req.ID, turn.ID, req.TargetSessionID)
	_ = client.AgentReportResult(ctx, req.ID, "running", "Queued in the hosted "+req.Tool+" session; it runs read-only, after the turns before it.")
	rt.holding.Add(1)
	go func() {
		defer rt.holding.Add(-1)
		rt.awaitHosted(ctx, client, deps, req, shown, turn, result, waited)
	}()
	return true
}

func (rt *Runtime) awaitHosted(ctx context.Context, client AgentClient, deps Deps, req clicore.AgentRequest, shown string, turn hosted.Turn, result <-chan hosted.Result, waited time.Duration) {
	hop := HopRecord{Time: time.Now().UTC(), RequestID: req.ID, Tool: req.Tool, From: req.SenderDeviceID,
		Target: req.TargetSessionID, RanIn: req.TargetSessionID, Mode: "hosted", Prompt: shown}
	if waited > 0 {
		hop.Waited = waited.Round(time.Second).String()
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	cancelled := watchCancel(watchCtx, client, req.ID)
	deadline := time.NewTimer(time.Until(requestDeadline(req)))
	defer deadline.Stop()
	select {
	case r := <-result:
		rt.reportHosted(ctx, client, deps, req, hop, r)
	case <-cancelled:
		rt.cancelHostedTurn(req.TargetSessionID, turn.ID)
		hop.Status = "cancelled"
		_ = AppendHop(hop)
	case <-deadline.C:
		rt.cancelHostedTurn(req.TargetSessionID, turn.ID)
		hop.Status = "failed"
		_ = AppendHop(hop)
		_ = client.AgentReportResult(ctx, req.ID, "failed", "The hosted session did not finish this request before its deadline; it was stopped.")
	case <-ctx.Done():
		// The daemon is stopping. A turn not yet written stays parked and is handed back to the next daemon; one
		// already running ends with this daemon's Claude and is not run twice.
	}
}

// cancelHostedTurn takes a turn out of the queue, or interrupts it when it is the one running.
func (rt *Runtime) cancelHostedTurn(sessionID, turnID string) {
	_, sess, ok := rt.hostedSessions().entry(sessionID)
	if !ok {
		return
	}
	if sess.Withdraw(turnID) {
		return
	}
	if cur, running := sess.Current(); running && cur.ID == turnID {
		ctx, cancel := context.WithTimeout(context.Background(), hostedCancelWait)
		defer cancel()
		_, _ = sess.Interrupt(ctx)
	}
}

// reportHosted sends a finished turn's result to the request's sender.
func (rt *Runtime) reportHosted(ctx context.Context, client AgentClient, deps Deps, req clicore.AgentRequest, hop HopRecord, r hosted.Result) {
	status, out := "done", replyForSender(r.Text)
	switch {
	case r.Subtype == "exited":
		status, out = "failed", "The hosted session ended before this request finished."
	case r.Interrupted:
		status, out = "failed", "The request was interrupted in the hosted session."
	case r.IsError:
		status = "failed"
		if out == "" {
			out = "The hosted session reported an error (" + r.Subtype + ")."
		}
	}
	if len(out) > maxReportedResult {
		out = out[:maxReportedResult]
	}
	hop.Status = status
	_ = AppendHop(hop)
	deps.logf("agent-bridge: hosted request %s finished (%s)", req.ID, status)
	if status == "done" {
		rt.notify("Share2Us", "A delivered request finished in your hosted "+req.Tool+" session")
	}
	_ = client.AgentReportResult(ctx, req.ID, status, out)
}
