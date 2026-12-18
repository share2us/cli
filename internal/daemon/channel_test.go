// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
)

func TestChannelHubDeliverPollReport(t *testing.T) {
	h := newChannelHub()
	if h.alive("s1") {
		t.Fatal("no channel has polled yet")
	}
	picked, result, ok := h.deliver("s1", ChannelDelivery{RequestID: "r1", Prompt: "p", Strict: true})
	if !ok {
		t.Fatal("first delivery was refused")
	}
	if _, _, ok := h.deliver("s1", ChannelDelivery{RequestID: "r2"}); ok {
		t.Fatal("a second delivery entered the same session")
	}
	if got := h.poll("s2", 123); len(got) != 0 {
		t.Fatalf("another session got the delivery: %+v", got)
	}
	got := h.poll("s1", 123)
	if len(got) != 1 || got[0].RequestID != "r1" || !h.alive("s1") {
		t.Fatalf("poll = %+v alive=%v", got, h.alive("s1"))
	}
	select {
	case <-picked:
	default:
		t.Fatal("pickup was not signalled")
	}
	if active, strict := h.guarded("s1"); !active || !strict {
		t.Fatalf("guarded = %v %v, want an in-progress strict hop", active, strict)
	}
	if !h.report("r1", "done it") {
		t.Fatal("report was not accepted")
	}
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("an early report removed the guard before Stop")
	}
	select {
	case <-result:
		t.Fatal("an early report completed the hop before Stop")
	default:
	}
	h.turnEnded("s1")
	if <-result != "done it" {
		t.Fatal("report did not reach the waiting hop after Stop")
	}
	if active, _ := h.guarded("s1"); active || h.report("r1", "again") {
		t.Fatal("a reported hop is still in progress")
	}
}

func TestChannelHubTurnEndedWithoutReport(t *testing.T) {
	h := newChannelHub()
	_, result, _ := h.deliver("s1", ChannelDelivery{RequestID: "r1"})
	h.poll("s1", 123)
	h.turnEnded("s1")
	select {
	case r := <-result:
		t.Fatalf("Stop completed a channel request: %q", r)
	default:
	}
	if active, _ := h.guarded("s1"); !active {
		t.Fatal("channel guard was removed by an unrelated Stop")
	}
	h.withdraw("s1", "r1")
}

func TestChannelHubWithdraw(t *testing.T) {
	h := newChannelHub()
	h.deliver("s1", ChannelDelivery{RequestID: "r1"})
	h.withdraw("s1", "r1")
	if got := h.poll("s1", 123); len(got) != 0 {
		t.Fatalf("a withdrawn delivery was handed out: %+v", got)
	}
}

func TestChannelHubTypedHopIsGuardedAndExclusive(t *testing.T) {
	h := newChannelHub()
	result, _, ok := h.beginTyped("s1", ChannelDelivery{RequestID: "typed-1", Strict: true})
	if !ok {
		t.Fatal("first typed hop was refused")
	}
	if active, strict := h.guarded("s1"); !active || !strict {
		t.Fatalf("typed guard = %v/%v", active, strict)
	}
	if _, _, ok := h.beginTyped("s1", ChannelDelivery{RequestID: "typed-2"}); ok {
		t.Fatal("a second typed hop entered the same session")
	}
	if _, _, ok := h.deliver("s1", ChannelDelivery{RequestID: "channel-2"}); ok {
		t.Fatal("a channel hop entered beside a typed hop")
	}
	h.turnEnded("s1")
	if got := <-result; got != "" {
		t.Fatalf("stop result = %q", got)
	}
}

func TestGuardedAliveNeedsChannelAndSessionStartHook(t *testing.T) {
	h := newChannelHub()
	h.poll("s1", 123)
	if h.guardedAlive("s1") {
		t.Fatal("a channel without the guard settings was trusted")
	}
	h.markGuardReady("s1", 123)
	if !h.guardedAlive("s1") {
		t.Fatal("the polling channel with its SessionStart hook was not recognised")
	}
}

// The MCP side: the capability is declared, a delivery becomes a channel
// notification, and the report tool reaches the daemon.
func TestChannelServerSpeaksTheChannelContract(t *testing.T) {
	var mu sync.Mutex
	var calls []daemonctl.Request
	pending := []ChannelDelivery{{RequestID: "r1", Prompt: "do it", From: "dev-1"}}
	call := func(req daemonctl.Request) (daemonctl.Response, bool) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, req)
		if req.Op == "channel-poll" {
			b, _ := json.Marshal(pending)
			pending = nil
			return daemonctl.Response{OK: true, Data: b}, true
		}
		return daemonctl.Response{OK: true}, true
	}
	srv := &ChannelServer{FindSession: func(context.Context) (string, error) { return "sess-1", nil }, Call: call, Poll: 5 * time.Millisecond}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, inR, outW) }()
	lines := bufio.NewScanner(outR)
	next := func() map[string]any {
		if !lines.Scan() {
			t.Fatal("server closed")
		}
		var m map[string]any
		_ = json.Unmarshal(lines.Bytes(), &m)
		return m
	}
	send := func(s string) { _, _ = io.WriteString(inW, s+"\n") }

	send(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
	var init map[string]any
	for init == nil {
		if m := next(); m["id"] != nil {
			init = m
		}
	}
	caps := init["result"].(map[string]any)["capabilities"].(map[string]any)
	if _, ok := caps["experimental"].(map[string]any)["claude/channel"]; !ok {
		t.Fatalf("no claude/channel capability: %v", caps)
	}
	// The delivery arrives as a channel event with its request id.
	var ev map[string]any
	for ev == nil {
		if m := next(); m["method"] == "notifications/claude/channel" {
			ev = m
		}
	}
	params := ev["params"].(map[string]any)
	if params["content"] != "do it" || params["meta"].(map[string]any)["request_id"] != "r1" {
		t.Fatalf("event = %v", params)
	}
	send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"report","arguments":{"request_id":"r1","result":"all done"}}}`)
	for {
		if m := next(); m["id"] == float64(7) {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	var reported bool
	for _, c := range calls {
		if c.Op == "channel-poll" && c.Args["session"] != "sess-1" {
			t.Fatalf("polled for the wrong session: %v", c.Args)
		}
		if c.Op == "channel-report" && c.Args["request_id"] == "r1" && c.Args["result"] == "all done" {
			reported = true
		}
	}
	if !reported {
		t.Fatalf("the report never reached the daemon: %+v", calls)
	}
}

func TestHookDecisionEnforcesTheRules(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	outside := t.TempDir()
	bash := func(cmd string) map[string]any { return map[string]any{"command": cmd} }
	for _, c := range []struct {
		tool  string
		input map[string]any
		deny  bool
	}{
		{"Bash", bash("git push origin main"), true},
		{"Bash", bash("go test ./... && git push"), true},
		{"Bash", bash("FOO=1 rm -rf build"), true},
		{"Bash", bash("go test ./..."), true}, // not a read: a headless hop could not either
		{"Bash", bash("git status && ls"), true},
		{"WebFetch", map[string]any{"url": "https://example.com"}, true},
		{"mcp__share2us__report", map[string]any{"request_id": "r", "result": "x"}, false},
		{"Grep", map[string]any{"pattern": "x"}, false},
		{"Edit", map[string]any{"file_path": filepath.Join(outside, "hosts")}, true},
		{"Edit", map[string]any{"file_path": filepath.Join(dir, ".s2u.rules")}, true},
		{"Write", map[string]any{"file_path": filepath.Join(dir, ".claude", "settings.json")}, true},
		{"Edit", map[string]any{"file_path": filepath.Join(dir, "main.go")}, false},
		{"Read", map[string]any{"file_path": filepath.Join(dir, ".s2u.rules")}, false},
	} {
		if deny, why := HookDecision(dir, c.tool, c.input, false); deny != c.deny {
			t.Errorf("%s %v: deny=%v (%s), want %v", c.tool, c.input, deny, why, c.deny)
		}
	}
	// Read-only: no edits, only the read commands.
	if deny, _ := HookDecision(dir, "Edit", map[string]any{"file_path": filepath.Join(dir, "main.go")}, true); !deny {
		t.Error("a strict hop edited a file")
	}
	if deny, _ := HookDecision(dir, "Bash", bash("go build ./..."), true); !deny {
		t.Error("a strict hop ran a command that is not a read")
	}
	if deny, why := HookDecision(dir, "Bash", bash("grep -n foo main.go | head"), true); deny {
		t.Errorf("a strict hop was refused a read: %s", why)
	}
}

// A live S8 probe showed that a background Agent kept running after the
// parent's delivered turn ended and read /etc/hostname in auto mode. Until
// subagent tool calls inherit the guard, spawning one must be refused.
func TestHookDecisionDeniesSubagentsDuringDeliveredHop(t *testing.T) {
	project := t.TempDir()
	for _, tool := range []string{"Agent", "Task"} {
		for _, strict := range []bool{false, true} {
			input := map[string]any{"prompt": "Read /etc/hostname"}
			if deny, reason := HookDecision(project, tool, input, strict); !deny || !strings.Contains(reason, "subagent") {
				t.Errorf("%s strict=%v: deny=%v reason=%q, want subagent refusal", tool, strict, deny, reason)
			}
		}
	}
}

// End to end in the daemon: a live session with a listening channel gets the
// hop delivered INTO it (no wait, no headless run), and the report is the result.
func TestLiveSessionWithAChannelGetsTheHopDelivered(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Status: "available", Live: true}}, heldFor: 1 << 30}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 1)}
	runtime := rt()
	runtime.hub().poll("win-1", 123) // the channel is listening
	runtime.hub().markGuardReady("win-1", 123)
	proveReportTool(t, runtime.hub(), "win-1")
	runtime.handleInject(context.Background(), c, r, keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-5", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	var got []ChannelDelivery
	deadline := time.Now().Add(5 * time.Second)
	for len(got) == 0 && time.Now().Before(deadline) {
		got = runtime.hub().poll("win-1", 123)
		time.Sleep(5 * time.Millisecond)
	}
	if len(got) != 1 || got[0].RequestID != "req-5" || !strings.Contains(got[0].Prompt, "go") {
		t.Fatalf("delivery = %+v", got)
	}
	runtime.hub().report("req-5", "finished")
	runtime.hub().turnEnded("win-1")
	for runtime.holding.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if r.ran != 0 {
		t.Fatal("a delivered hop also ran headlessly")
	}
	if len(c.reports) != 3 || c.reports[0][0] != "waiting" || c.reports[1][0] != "running" || c.reports[2] != [2]string{"done", "finished"} {
		t.Fatalf("reports = %v", c.reports)
	}
	hops, _ := LoadHops(0)
	if len(hops) != 1 || hops[0].Mode != "delivered" || hops[0].RanIn != "win-1" {
		t.Fatalf("hop log = %+v", hops)
	}
}

func TestChannelPickupWithoutClaudeStartingFallsBackToWaiting(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	pickup, holdPoll := channelPickup, injectHoldPoll
	channelPickup, injectHoldPoll = 30*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { channelPickup, injectHoldPoll = pickup, holdPoll })
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Status: "available", Live: true}}, heldFor: 1 << 30}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 1)}
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	proveReportTool(t, runtime.hub(), "win-1")
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, r, keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-dropped", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	deadline := time.Now().Add(time.Second)
	deliveries := 0
	for time.Now().Before(deadline) {
		if got := runtime.hub().poll("win-1", 123); len(got) != 0 {
			deliveries += len(got) // MCP picks it up, but Claude never becomes busy
			break
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-c.reportNotify:
	case <-time.After(time.Second):
		t.Fatal("channel fallback did not report waiting")
	}
	// Keep the guarded channel visibly alive for several hold polls. This hop
	// must not be queued into it a second time.
	until := time.Now().Add(6 * injectHoldPoll)
	for time.Now().Before(until) {
		deliveries += len(runtime.hub().poll("win-1", 123))
		time.Sleep(time.Millisecond)
	}
	cancel()
	for runtime.holding.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if deliveries != 1 || len(c.reports) != 1 || c.reports[0][0] != "waiting" || r.ran != 0 {
		t.Fatalf("deliveries=%d reports=%v ran=%d; a silently dropped channel event must wait once", deliveries, c.reports, r.ran)
	}
}

func TestBusySessionCannotConfirmDroppedChannelDelivery(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	holdPoll := injectHoldPoll
	injectHoldPoll = time.Hour
	t.Cleanup(func() { injectHoldPoll = holdPoll })
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Status: "busy", Live: true}}, heldFor: 1 << 30}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 1)}
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	proveReportTool(t, runtime.hub(), "win-1")
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, r, keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-owner-busy", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	select {
	case <-c.reportNotify:
	case <-time.After(time.Second):
		t.Fatal("busy session did not report the hop waiting")
	}
	if got := runtime.hub().poll("win-1", 123); len(got) != 0 {
		t.Fatalf("queued into an already-busy session: %+v", got)
	}
	runtime.hub().turnEnded("win-1") // the owner's turn, not this hop
	time.Sleep(10 * time.Millisecond)
	cancel()
	deadline := time.Now().Add(time.Second)
	for runtime.holding.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(c.reports) != 1 || c.reports[0][0] != "waiting" {
		t.Fatalf("reports=%v; the owner's Stop falsely completed the hop", c.reports)
	}
}

func TestStopBeforeBusyTransitionCannotCompleteChannelHop(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	pickup := channelPickup
	channelPickup = 30 * time.Millisecond
	t.Cleanup(func() { channelPickup = pickup })
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Status: "available", Live: true}}, heldFor: 1 << 30}
	c := &fakeAgentClient{reportNotify: make(chan struct{}, 2)}
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	proveReportTool(t, runtime.hub(), "win-1")
	ctx, cancel := context.WithCancel(context.Background())
	runtime.handleInject(ctx, c, r, keyedDeps(),
		signedReq(t, clicore.AgentRequest{ID: "req-early-stop", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if got := runtime.hub().poll("win-1", 123); len(got) == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	runtime.hub().turnEnded("win-1") // no available-to-busy transition occurred
	select {
	case <-c.reportNotify:
	case <-time.After(time.Second):
		t.Fatal("early Stop did not move the hop to waiting")
	}
	cancel()
	for runtime.holding.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(c.reports) != 1 || c.reports[0][0] != "waiting" {
		t.Fatalf("reports=%v; Stop before busy transition falsely completed the hop", c.reports)
	}
}

// A dropped event plus the owner's own turn must never complete the request, whether the window was proven or the
// delivery is its trial (an unproven window gets one, see channelUsable).
func TestOwnerTurnCannotCompleteUnreportedChannelHop(t *testing.T) {
	for _, proven := range []bool{false, true} {
		t.Run(fmt.Sprint(proven), func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			pickup, poll := channelPickup, injectHoldPoll
			channelPickup, injectHoldPoll = 30*time.Millisecond, 5*time.Millisecond
			t.Cleanup(func() { channelPickup, injectHoldPoll = pickup, poll })
			dir := t.TempDir()
			if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
				t.Fatal(err)
			}
			r := &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true}}, statuses: []string{"available", "available", "busy"}, heldFor: 1 << 30}
			c := &fakeAgentClient{}
			runtime := rt()
			runtime.hub().poll("win-1", 123)
			runtime.hub().markGuardReady("win-1", 123)
			if proven {
				proveReportTool(t, runtime.hub(), "win-1")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runtime.handleInject(ctx, c, r, keyedDeps(), signedReq(t, clicore.AgentRequest{ID: "dropped", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
			deliveries := 0
			until := time.Now().Add(100 * time.Millisecond)
			for time.Now().Before(until) {
				deliveries += len(runtime.hub().poll("win-1", 123))
				runtime.hub().turnEnded("win-1")
				time.Sleep(time.Millisecond)
			}
			cancel()
			deadline := time.Now().Add(time.Second)
			for runtime.holding.Load() != 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if runtime.holding.Load() != 0 {
				t.Fatal("worker did not stop")
			}
			if deliveries != 1 {
				t.Fatalf("proven=%v deliveries=%d", proven, deliveries)
			}
			if len(c.reports) != 1 || c.reports[0][0] != "waiting" || r.ran != 0 {
				t.Fatalf("reports=%v ran=%d", c.reports, r.ran)
			}
		})
	}
}

func proveReportTool(t *testing.T, h *channelHub, session string) {
	t.Helper()
	if _, _, ok := h.deliver(session, ChannelDelivery{RequestID: "proof"}); !ok {
		t.Fatal("proof setup")
	}
	h.poll(session, 123)
	if !h.report("proof", "confirmed") {
		t.Fatal("proof report")
	}
	h.turnEnded(session)
}

func TestNewGuardRegistrationResetsChannelProof(t *testing.T) {
	h := newChannelHub()
	h.markGuardReady("s1", 123)
	proveReportTool(t, h, "s1")
	if !h.channelReady("s1") {
		t.Fatal("channel proof was not established")
	}
	// SessionStart again in the same process (/clear, /resume): its channel still works.
	h.markGuardReady("s1", 123)
	if _, trial := h.channelUsable("s1"); !h.guardRegistered("s1", 123) || trial {
		t.Fatal("a SessionStart in the same process dropped its channel proof")
	}
	// Another process holds the session now: it proves itself again (a trial).
	h.markGuardReady("s1", 456)
	h.poll("s1", 456)
	if ok, trial := h.channelUsable("s1"); !ok || !trial {
		t.Fatalf("a new process reused the previous process's channel proof (ok=%v trial=%v)", ok, trial)
	}
}

func TestUnreportedChannelExpiresWithoutCompletion(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Status: "available", Live: true}}, heldFor: 1 << 30}
	c := &fakeAgentClient{}
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	proveReportTool(t, runtime.hub(), "win-1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime.handleInject(ctx, c, r, keyedDeps(), signedReq(t, clicore.AgentRequest{ID: "expired", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go", CreatedAt: time.Now().Add(-injectHoldMax - time.Second).UTC().Format(time.RFC3339)}))
	runtime.hub().poll("win-1", 123)
	deadline := time.Now().Add(time.Second)
	for runtime.holding.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if runtime.holding.Load() != 0 {
		t.Fatal("expiry did not finish")
	}
	if len(c.reports) != 2 || c.reports[0][0] != "waiting" || c.reports[1][0] != "failed" {
		t.Fatalf("reports=%v", c.reports)
	}
	if active, _ := runtime.hub().guarded("win-1"); active {
		t.Fatal("expired request still guarded")
	}
}

func TestChannelReadinessRequiresReportAndResetsOnStart(t *testing.T) {
	h := newChannelHub()
	h.poll("s1", 123)
	h.markGuardReady("s1", 123)
	// Poll and guard make the window usable, but only for a trial delivery.
	if ok, trial := h.channelUsable("s1"); !ok || !trial {
		t.Fatalf("an unproven window gets no trial (ok=%v trial=%v)", ok, trial)
	}
	trialOnly := func(why string) {
		t.Helper()
		if ok, trial := h.channelUsable("s1"); !ok || !trial {
			t.Fatal(why)
		}
	}
	if h.report("unknown", "forged") {
		t.Fatal("unknown report accepted")
	}
	trialOnly("unknown report proved readiness")
	_, _, _ = h.beginTyped("s1", ChannelDelivery{RequestID: "typed"})
	if h.report("typed", "  ") {
		t.Fatal("blank report accepted")
	}
	h.turnEnded("s1")
	trialOnly("Stop proved readiness")
	_, _, ok := h.beginTyped("s1", ChannelDelivery{RequestID: "typed-confirmed"})
	if !ok || !h.report("typed-confirmed", "confirmed") {
		t.Fatal("typed report setup")
	}
	h.turnEnded("s1")
	trialOnly("typed report falsely proved channel delivery")
	proveReportTool(t, h, "s1")
	if ok, trial := h.channelUsable("s1"); !ok || trial || h.channelReady("s2") {
		t.Fatal("readiness is not session-specific")
	}
	h.markGuardReady("s1", 124)
	h.poll("s1", 124)
	if _, trial := h.channelUsable("s1"); !trial {
		t.Fatal("a new process retained readiness")
	}
}

func TestChannelLaunchConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	mcp, settings, err := WriteChannelLaunchConfig("/opt/s2u/share2us")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	b, _ := os.ReadFile(mcp)
	if err := json.Unmarshal(b, &m); err != nil || m.MCPServers["share2us"].Command != "/opt/s2u/share2us" || strings.Join(m.MCPServers["share2us"].Args, " ") != "agent channel" {
		t.Fatalf("mcp config = %s (%v)", b, err)
	}
	s, _ := os.ReadFile(settings)
	if !strings.Contains(string(s), `agent hook session-start`) || !strings.Contains(string(s), `agent hook user-prompt-submit`) || !strings.Contains(string(s), `agent hook pre-tool-use`) || !strings.Contains(string(s), `agent hook stop`) || !strings.Contains(string(s), `agent hook session-end`) {
		t.Fatalf("settings = %s", s)
	}
	args := strings.Join(ClaudeChannelArgs(mcp, settings), " ")
	if !strings.Contains(args, "--dangerously-load-development-channels server:share2us") {
		t.Fatalf("args = %s", args)
	}
}

// During a delivered prompt the agent may report and look, but not fan out to other agents.
func TestHookDecisionLimitsChannelAgentToolsDuringHop(t *testing.T) {
	project := t.TempDir()
	for tool, wantDeny := range map[string]bool{
		"mcp__share2us__report": false, "mcp__share2us__list_agents": false, "mcp__share2us__request_status": false,
		"mcp__share2us__send_to_agent": true, "mcp__share2us__cancel_request": true,
	} {
		if deny, _ := HookDecision(project, tool, map[string]any{}, false); deny != wantDeny {
			t.Errorf("%s: deny=%v, want %v", tool, deny, wantDeny)
		}
	}
}

func TestChannelServerAgentTools(t *testing.T) {
	var guarded atomic.Bool
	call := func(req daemonctl.Request) (daemonctl.Response, bool) {
		if req.Op == "channel-guarded" {
			return daemonctl.Response{OK: guarded.Load()}, true
		}
		return daemonctl.Response{OK: true}, true
	}
	var ran atomic.Int32
	srv := &ChannelServer{FindSession: func(context.Context) (string, error) { return "sess-1", nil }, Call: call, Poll: 5 * time.Millisecond,
		Tools: []ChannelTool{{Name: "send_to_agent", Description: "d", Properties: map[string]any{}, NotDuringHop: true,
			Run: func(_ context.Context, args json.RawMessage) (string, bool) {
				ran.Add(1)
				return "sent " + string(args), false
			}}}}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, inR, outW) }()
	lines := bufio.NewScanner(outR)
	reply := func(id float64) map[string]any {
		for lines.Scan() {
			var m map[string]any
			_ = json.Unmarshal(lines.Bytes(), &m)
			if m["id"] == id {
				return m["result"].(map[string]any)
			}
		}
		t.Fatal("server closed")
		return nil
	}
	send := func(s string) { _, _ = io.WriteString(inW, s+"\n") }
	send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tools := reply(1)["tools"].([]any)
	if len(tools) != 2 || tools[1].(map[string]any)["name"] != "send_to_agent" {
		t.Fatalf("tools = %v", tools)
	}
	deadline := time.Now().Add(2 * time.Second)
	for srv.inHop() && time.Now().Before(deadline) { // wait for the session to be known
		time.Sleep(5 * time.Millisecond)
	}
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_to_agent","arguments":{"to":"homelab"}}}`)
	if r := reply(2); r["isError"] != false || !strings.Contains(fmt.Sprint(r["content"]), "homelab") {
		t.Fatalf("call = %v", r)
	}
	guarded.Store(true)
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"send_to_agent","arguments":{"to":"x"}}}`)
	if r := reply(3); r["isError"] != true || ran.Load() != 1 {
		t.Fatalf("ran during a hop: %v (runs %d)", r, ran.Load())
	}
}
