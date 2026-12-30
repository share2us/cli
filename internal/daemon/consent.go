// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"strconv"
	"strings"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
)

// Consent requests (ADR-055, owner 2026-11-29): an agent asks its owner for an OK itself,
// with `s2u agent consent request` or the share2us MCP tool. The daemon knows which agent the
// session is and which delivered task it is working on, so it files the request; the owner
// answers on the portal approval page, and an approval grants the agent the command
// prefixes it declared, for an hour.

type consentClient interface {
	RequestConsent(ctx context.Context, in clicore.ConsentRequest) (string, string, bool, error)
	GetConsent(ctx context.Context, id string) (clicore.ApprovalState, error)
}

func (rt *Runtime) consentAPI() (consentClient, AgentClient, bool) {
	s := rt.approvals()
	s.mu.Lock()
	c := s.client
	s.mu.Unlock()
	cc, ok := apiClient(c).(consentClient)
	return cc, c, ok
}

// consentRequestOp files a request for the agent bound to args["session"].
func (rt *Runtime) consentRequestOp(ctx context.Context, args map[string]string) daemonctl.Response {
	// The owner reads all of it in a browser and an email; checked here too, so a client that skips `s2u agent
	// consent` cannot send a credential (or text the scanner cannot read).
	if res, err := scanSecrets([]byte(args["summary"] + "\n" + args["details"] + "\n" + args["commands"])); err != nil ||
		res.Skipped || res.Truncated || res.HasHighConfidenceSecret() {
		return daemonctl.Response{Err: "refused: the request looks like it contains a secret; your owner reads it in a browser and an email"}
	}
	session := args["session"]
	list, _ := LoadBindings()
	b, bound := BindingForSession(list, session)
	if !bound || b.AgentID == "" {
		return daemonctl.Response{Err: "this session isn't bound to a Share2Us agent; run `s2u agent bind` in it first"}
	}
	cc, client, ok := rt.consentAPI()
	if !ok {
		return daemonctl.Response{Err: "the background service isn't signed in to Share2Us yet"}
	}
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
	var commands []string
	for _, c := range strings.Split(args["commands"], "\n") {
		if strings.TrimSpace(c) != "" {
			commands = append(commands, c)
		}
	}
	minutes, _ := strconv.Atoi(args["expires_minutes"])
	autoMinutes, _ := strconv.Atoi(args["auto_approve_minutes"])
	summary := strings.TrimSpace(args["summary"])
	id, url, created, err := cc.RequestConsent(ctx, clicore.ConsentRequest{
		AgentID: b.AgentID, SessionID: session, RequestID: requestID, SenderLabel: sender,
		Summary: summary, Details: args["details"], Commands: commands, ExpiresMinutes: minutes,
		AutoApproveMode: args["auto_approve_mode"], AutoApproveMinutes: autoMinutes,
	})
	if err != nil {
		return daemonctl.Response{Err: err.Error()}
	}
	if created && requestID != "" {
		_ = client.AgentReportResult(ctx, requestID, "running",
			"Waiting for the target's owner to OK: "+summary+" (asked by email and in the Share2Us portal).")
	}
	if created {
		rt.notify("Share2Us: your agent asks for your OK", summary+" Review: "+url)
	}
	return jsonResp(map[string]any{"id": id, "url": url, "created": created})
}

// consentStatusOp polls one request. An approval refreshes the grant cache at once, so the
// commands it granted pass the guard on the agent's next try.
func (rt *Runtime) consentStatusOp(ctx context.Context, id string) daemonctl.Response {
	cc, _, ok := rt.consentAPI()
	if !ok || id == "" {
		return daemonctl.Response{Err: "the background service isn't signed in to Share2Us yet"}
	}
	st, err := cc.GetConsent(ctx, id)
	if err != nil {
		return daemonctl.Response{Err: err.Error()}
	}
	if st.Status == "approved" {
		rt.forgetGrants()
	}
	return jsonResp(map[string]string{"status": st.Status, "note": st.Note})
}
