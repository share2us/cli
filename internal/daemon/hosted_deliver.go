// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"sync"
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
	if !h.deliverable(req.TargetSessionID) {
		return false // not running, or its guard hook has not checked in: held
	}
	// Waiting until it is written to Claude: a restart before then hands it back, and it runs once (hopheld.go).
	rt.parkHop(deps, req)
	d := &hostedDelivery{rt: rt, client: client, deps: deps, req: req, shown: shown, waited: waited,
		owner: hosted.Owner{Kind: hosted.OwnerTask, RequestID: req.ID, From: senderName},
		text:  deliveredPromptText(req, senderName, prompt)}
	d.hook = &startHook{f: d.onStart}
	turn, result, err := h.enqueue(req.TargetSessionID, d.owner, d.text, d.hook)
	if err != nil {
		// Left parked: the caller holds it (a hold already waiting keeps its own park).
		return false
	}
	deps.logf("agent-bridge: queued request %s as turn %s of hosted session %s", req.ID, turn.id, req.TargetSessionID)
	_ = client.AgentReportResult(ctx, req.ID, "running", "Queued in the hosted "+req.Tool+" session; it runs read-only, after the turns before it.")
	rt.holding.Add(1)
	go func() {
		defer rt.holding.Add(-1)
		d.await(ctx, turn, result)
	}()
	return true
}

// hostedDelivery is one delivered request on its way through a hosted session.
type hostedDelivery struct {
	rt     *Runtime
	client AgentClient
	deps   Deps
	req    clicore.AgentRequest
	shown  string
	text   string
	owner  hosted.Owner
	waited time.Duration

	hook *startHook // its turn's start callback, its own even when another delivery shares the request id

	mu      sync.Mutex
	started bool   // its turn was written to Claude
	release func() // ends its tie to the approvals store
}

// onStart runs as the turn is about to be written to Claude (session lock held, so only quick work). It records
// the start, so a later hand-back of this request is refused as a replay; if that cannot be recorded, the turn is
// refused instead of risking a second run after a restart. It also ties the session's approvals to the request,
// so an owner approval reaches its sender and a late one continues the task.
func (d *hostedDelivery) onStart() bool {
	if _, err := d.rt.hopStarting(d.deps, d.req); err != nil {
		d.deps.logf("hosted: could not record that %s started, so it is not run: %v", d.req.ID, err)
		return false
	}
	release := d.rt.runningHeadless(d.req.TargetSessionID, d.req.ID)
	d.mu.Lock()
	d.started, d.release = true, release
	d.mu.Unlock()
	return true
}

func (d *hostedDelivery) wasStarted() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.started
}

// settle ends the request's hop: no longer parked or held, its approvals no longer tied to it.
func (d *hostedDelivery) settle(turn hostedTurn) {
	d.mu.Lock()
	release := d.release
	d.release = nil
	d.mu.Unlock()
	if release != nil {
		release()
	}
	d.rt.hostedSessions().forget(d.req.TargetSessionID, turn)
	d.rt.hopSettled(d.deps, d.req)
}

// hostedRequeuePoll is how often a request whose session is being restarted checks whether it runs again.
var hostedRequeuePoll = 250 * time.Millisecond

func (d *hostedDelivery) await(ctx context.Context, turn hostedTurn, result <-chan hosted.Result) {
	req, h := d.req, d.rt.hostedSessions()
	hop := HopRecord{Time: time.Now().UTC(), RequestID: req.ID, Tool: req.Tool, From: req.SenderDeviceID,
		Target: req.TargetSessionID, RanIn: req.TargetSessionID, Mode: "hosted", Prompt: d.shown}
	if d.waited > 0 {
		hop.Waited = d.waited.Round(time.Second).String()
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	cancelled := watchCancel(watchCtx, d.client, req.ID)
	deadline := time.NewTimer(time.Until(requestDeadline(req)))
	defer deadline.Stop()
	var retry <-chan time.Time
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		select {
		case r := <-result:
			if (r.Subtype == hosted.NotStarted || r.Subtype == hosted.Exited) && !d.wasStarted() &&
				(ctx.Err() != nil || h.shuttingDown()) {
				// The service is stopping and this request never reached Claude: it stays parked, so the next service
				// takes its hand-back and runs it then. Settling it here would mark it a replay and drop it.
				d.rt.hostedSessions().forget(req.TargetSessionID, turn)
				return
			}
			if r.Subtype == hosted.Exited && !d.wasStarted() && h.hosts(req.TargetSessionID) {
				// Claude exited before this request reached it: it waits for the restart and is queued again.
				d.rt.hostedSessions().forget(req.TargetSessionID, turn)
				result = nil
				ticker = time.NewTicker(hostedRequeuePoll)
				retry = ticker.C
				continue
			}
			d.report(ctx, hop, r)
			d.settle(turn)
			return
		case <-retry:
			if !h.hosts(req.TargetSessionID) {
				hop.Status = "failed"
				_ = AppendHop(hop)
				_ = d.client.AgentReportResult(ctx, req.ID, "failed", "The hosted session stopped before this request started.")
				d.settle(turn)
				return
			}
			if !h.deliverable(req.TargetSessionID) {
				continue // still being restarted, or its hooks have not checked in
			}
			t, ch, err := h.enqueue(req.TargetSessionID, d.owner, d.text, d.hook)
			if err != nil {
				continue
			}
			ticker.Stop()
			ticker, retry = nil, nil
			turn, result = t, ch
		case <-cancelled:
			d.cancelTurn(turn)
			hop.Status = "cancelled"
			_ = AppendHop(hop)
			d.settle(turn)
			return
		case <-deadline.C:
			d.cancelTurn(turn)
			hop.Status = "failed"
			_ = AppendHop(hop)
			_ = d.client.AgentReportResult(ctx, req.ID, "failed", "The hosted session did not finish this request before its deadline; it was stopped.")
			d.settle(turn)
			return
		case <-ctx.Done():
			// The daemon is stopping. A turn not yet written stays parked and is handed back to the next daemon. One
			// already written ends with this daemon's Claude and is not run twice: its sender is told so now.
			if d.wasStarted() {
				rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				hop.Status = "failed"
				_ = AppendHop(hop)
				_ = d.client.AgentReportResult(rctx, req.ID, "failed", "The Share2Us service on the target device stopped while this request was running in its hosted session; it did not finish.")
				cancel()
				d.settle(turn)
			}
			return
		}
	}
}

// cancelTurn stops this request's turn and no other: it is withdrawn if queued, interrupted if written or running.
// A turn of an earlier Claude process is gone already (the same id may name another turn of the current one).
func (d *hostedDelivery) cancelTurn(turn hostedTurn) {
	_, sess, ok := d.rt.hostedSessions().entry(d.req.TargetSessionID)
	if !ok || sess != turn.sess {
		return
	}
	turnID := turn.id
	ctx, cancel := context.WithTimeout(context.Background(), hostedCancelWait)
	defer cancel()
	if _, err := sess.Cancel(ctx, turnID); err != nil {
		d.deps.logf("hosted: could not stop request %s: %v", d.req.ID, err)
	}
}

// report sends a finished turn's result to the request's sender.
func (d *hostedDelivery) report(ctx context.Context, hop HopRecord, r hosted.Result) {
	req := d.req
	status, out := "done", replyForSender(r.Text)
	switch {
	case r.Subtype == hosted.NotStarted:
		status, out = "failed", "Share2Us could not record that this request started, so it was not run."
	case r.Subtype == hosted.Exited:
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
	d.deps.logf("agent-bridge: hosted request %s finished (%s)", req.ID, status)
	if status == "done" {
		d.rt.notify("Share2Us", "A delivered request finished in your hosted "+req.Tool+" session")
	}
	_ = d.client.AgentReportResult(ctx, req.ID, status, out)
}

// refuseHosted ends a request addressed to a hosted session that will not run it (stopped by its owner, or given up
// after failing to start). It is never run some other way, such as headless.
func (rt *Runtime) refuseHosted(ctx context.Context, client AgentClient, deps Deps, req clicore.AgentRequest, shown string, st hostedState) {
	why := "The hosted session this request was sent to was stopped by its owner, so it did not run."
	if st == hostedGivenUp {
		why = "The hosted session this request was sent to could not be started, so it did not run."
	}
	deps.logf("agent-bridge: request %s refused: hosted session %s is not running", req.ID, req.TargetSessionID)
	rt.hopSettled(deps, req)
	_ = AppendHop(HopRecord{Time: time.Now().UTC(), RequestID: req.ID, Tool: req.Tool, From: req.SenderDeviceID,
		Target: req.TargetSessionID, Mode: "hosted", Status: "failed", Prompt: shown})
	_ = client.AgentReportResult(ctx, req.ID, "failed", why)
}
