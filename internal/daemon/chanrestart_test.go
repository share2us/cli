// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// waitHolding waits until no hold or delivery worker of runtime is running.
func waitHolding(t *testing.T, runtime *Runtime) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.holding.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if runtime.holding.Load() != 0 {
		t.Fatal("workers did not stop")
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(time.Millisecond)
	}
}

// shortPickup makes channel pickup and hold polling quick for a test.
func shortPickup(t *testing.T) {
	t.Helper()
	pickup, poll := channelPickup, injectHoldPoll
	channelPickup, injectHoldPoll = 200*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { channelPickup, injectHoldPoll = pickup, poll })
}

// lockedClient is fakeAgentClient behind a lock, for reports read while workers run.
type lockedClient struct {
	mu sync.Mutex
	fakeAgentClient
}

func (c *lockedClient) AgentReportResult(ctx context.Context, id, status, result string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fakeAgentClient.AgentReportResult(ctx, id, status, result)
}

func (c *lockedClient) statuses() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, r := range c.reports {
		out = append(out, r[0])
	}
	return out
}

func (c *lockedClient) last() (status, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.reports) == 0 {
		return "", ""
	}
	r := c.reports[len(c.reports)-1]
	return r[0], r[1]
}

// A hop that waited for an open window when the daemon stopped is handed back by the server after the restart. It
// used to be refused as a replay ("already been delivered once") and fail; now it is accepted and runs.
func TestWaitingHopHandedBackAfterRestartRuns(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	pollEvery := injectHoldPoll
	injectHoldPoll = 5 * time.Millisecond
	t.Cleanup(func() { injectHoldPoll = pollEvery })
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	deps := keyedDeps() // one pin store across both daemons, as on disk
	req := signedReq(t, clicore.AgentRequest{ID: "held", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"})

	first := rt()
	c1 := &lockedClient{}
	open := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true, Status: "busy"}}, heldFor: 1 << 30}}
	ctx1, stop1 := context.WithCancel(t.Context())
	first.handleInject(ctx1, c1, open, deps, req)
	waitUntil(t, "the hop to wait", func() bool { return first.hopParked("held") })
	stop1() // the daemon stops; the wait is lost
	waitHolding(t, first)

	second := rt()
	c2 := &lockedClient{}
	closed := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir}}}}
	second.handleInject(t.Context(), c2, closed, deps, req)
	waitUntil(t, "a final status", func() bool { s, _ := c2.last(); return s == "done" || s == "failed" })
	if s, text := c2.last(); s != "done" || closed.ran() != 1 {
		t.Fatalf("handed-back hop: %s %q ran=%d", s, text, closed.ran())
	}

	// It started, so another copy is a replay again.
	third := rt()
	c3 := &lockedClient{}
	third.handleInject(t.Context(), c3, closed, deps, req)
	if s, text := c3.last(); s != "failed" || !strings.Contains(text, "already been delivered once") || closed.ran() != 1 {
		t.Fatalf("a started hop was accepted again: %s %q ran=%d", s, text, closed.ran())
	}
}

// A hop that waited, then ran once its window closed, is a replay from then on: a later hand-back must not run it
// again.
func TestHopThatRanFromItsWaitIsAReplay(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	pollEvery := injectHoldPoll
	injectHoldPoll = 5 * time.Millisecond
	t.Cleanup(func() { injectHoldPoll = pollEvery })
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "waited", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"})
	// Open (busy) for the first few checks, then closed: the wait ends in a headless run.
	closing := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true, Status: "busy"}}, heldFor: 4}}
	c := &lockedClient{}
	first := rt()
	first.handleInject(t.Context(), c, closing, deps, req)
	waitUntil(t, "the run", func() bool { s, _ := c.last(); return s == "done" })
	waitHolding(t, first)
	if closing.ran() != 1 {
		t.Fatalf("ran %d", closing.ran())
	}
	c2 := &lockedClient{}
	rt().handleInject(t.Context(), c2, closing, deps, req)
	if s, text := c2.last(); s != "failed" || !strings.Contains(text, "already been delivered once") || closing.ran() != 1 {
		t.Fatalf("a hop that ran from its wait was accepted again: %s %q ran=%d", s, text, closing.ran())
	}
}

// A hop that already ran is still refused as a replay after a restart.
func TestStartedHopIsStillAReplayAfterRestart(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "ran", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	r := &fakeRunner{out: "ok"}
	c := &lockedClient{}
	rt().handleInject(t.Context(), c, r, deps, req)
	if s, _ := c.last(); s != "done" {
		t.Fatalf("first run: %v", c.statuses())
	}
	c2 := &lockedClient{}
	rt().handleInject(t.Context(), c2, r, deps, req)
	if s, text := c2.last(); s != "failed" || !strings.Contains(text, "already been delivered once") {
		t.Fatalf("replay accepted: %s %q", s, text)
	}
}

// The server handing over a hop this daemon is still holding is not a second task: it is neither refused (which
// failed the waiting hop) nor held twice.
func TestSecondHandOverOfWaitingHopIsIgnored(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	pollEvery := injectHoldPoll
	injectHoldPoll = 5 * time.Millisecond
	t.Cleanup(func() { injectHoldPoll = pollEvery })
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "held", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"})
	runtime := rt()
	c := &lockedClient{}
	open := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true, Status: "busy"}}, heldFor: 1 << 30}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime.handleInject(ctx, c, open, deps, req)
	waitUntil(t, "the hop to wait", func() bool { return runtime.hopParked("held") })
	holding := runtime.holding.Load()
	runtime.handleInject(ctx, c, open, deps, req)
	time.Sleep(20 * time.Millisecond)
	for _, s := range c.statuses() {
		if s == "failed" {
			t.Fatalf("the waiting hop was failed by its second hand-over: %v", c.statuses())
		}
	}
	if runtime.holding.Load() != holding {
		t.Fatalf("held twice: %d workers, was %d", runtime.holding.Load(), holding)
	}
	cancel()
	waitHolding(t, runtime)
}

// While a hop waits here, another request carrying the same signed hop (same sender and nonce) is a replay: the held
// nonce is accepted again only for the hand-back after a restart.
func TestSameHopUnderAnotherRequestIsRefusedWhileItWaits(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	pollEvery := injectHoldPoll
	injectHoldPoll = 5 * time.Millisecond
	t.Cleanup(func() { injectHoldPoll = pollEvery })
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "held", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"})
	runtime := rt()
	c := &lockedClient{}
	open := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true, Status: "busy"}}, heldFor: 1 << 30}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime.handleInject(ctx, c, open, deps, req)
	waitUntil(t, "the hop to wait", func() bool { return runtime.hopParked("held") })
	copyReq := req
	copyReq.ID = "copy"
	c2 := &lockedClient{}
	runtime.handleInject(ctx, c2, open, deps, copyReq)
	if s, text := c2.last(); s != "failed" || !strings.Contains(text, "already been delivered once") {
		t.Fatalf("the copy was accepted beside the waiting hop: %s %q", s, text)
	}
	if !runtime.hopParked("held") {
		t.Fatal("the original stopped waiting")
	}
	cancel()
	waitHolding(t, runtime)
}

// A waiting hop's file came over the LAN, and the stage is consumed on first handling. Its hand-back after a restart
// reuses the file already in the inbox: no download (the relay has no copy), and no second copy.
func TestHandedBackHopReusesItsPlacedFile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	pollEvery := injectHoldPoll
	injectHoldPoll = 5 * time.Millisecond
	t.Cleanup(func() { injectHoldPoll = pollEvery })
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	stage, err := newAgentFileStage(filepath.Join(t.TempDir(), "pending"))
	if err != nil {
		t.Fatal(err)
	}
	ck, err := clicore.NewContentKey()
	if err != nil {
		t.Fatal(err)
	}
	var encrypted bytes.Buffer
	if err := clicore.EncryptStream(&encrypted, bytes.NewReader([]byte("direct bytes")), ck); err != nil {
		t.Fatal(err)
	}
	deps := keyedDeps()
	deps.AgentFiles = stage
	deps.OpenContentKey = func(string) ([]byte, error) { return ck, nil }
	deps.DownloadContent = func(context.Context, string) ([]byte, error) { return nil, errors.New("no relay object") }
	req := signedReq(t, clicore.AgentRequest{ID: "lan", Tool: "claude", TargetSessionID: "win-1",
		SealedPrompt: `{"prompt":"read it","file_name":"note.txt","sender_lan_fingerprint":"` + testStageFingerprint + `"}`,
		HasFile:      true, SealedFileKey: "sealed-key"})
	if err := stage.reserve(req.Nonce, testStageFingerprint, int64(encrypted.Len())); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage.dir, req.Nonce), encrypted.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	first := rt()
	open := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true, Status: "busy"}}, heldFor: 1 << 30}}
	ctx1, stop1 := context.WithCancel(t.Context())
	first.handleInject(ctx1, &lockedClient{}, open, deps, req)
	waitUntil(t, "the hop to wait", func() bool { return first.hopParked("lan") })
	stop1()
	waitHolding(t, first)

	second := rt()
	c2 := &lockedClient{}
	closed := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir}}}}
	second.handleInject(t.Context(), c2, closed, deps, req)
	waitUntil(t, "a final status", func() bool { s, _ := c2.last(); return s == "done" || s == "failed" })
	if s, text := c2.last(); s != "done" || closed.ran() != 1 {
		t.Fatalf("handed-back hop with a LAN file: %s %q ran=%d", s, text, closed.ran())
	}
	entries, _ := os.ReadDir(filepath.Join(dir, ".s2u-inbox"))
	if len(entries) != 1 {
		t.Fatalf("inbox = %v, want the one placed file", entries)
	}
}

func TestHeldNonceIsAcceptedOnce(t *testing.T) {
	deps := keyedDeps()
	pins := deps.SenderPins
	req := signedReq(t, clicore.AgentRequest{ID: "n", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	now := time.Now()
	if err := pins.VerifyDelivered(req, self, now); err != nil {
		t.Fatal(err)
	}
	if err := pins.MarkHeld(req, now, "", "", false); err != nil {
		t.Fatal(err)
	}
	if err := pins.VerifyDelivered(req, self, now); err != nil {
		t.Fatalf("held hop refused: %v", err)
	}
	if err := pins.VerifyDelivered(req, self, now); err != ErrHopReplayed {
		t.Fatalf("held hop accepted twice: %v", err)
	}
	if err := pins.MarkHeld(req, now, "", "", false); err != nil {
		t.Fatal(err)
	}
	if err := pins.MarkStarted(req, now); err != nil {
		t.Fatal(err)
	}
	if err := pins.VerifyDelivered(req, self, now); err != ErrHopReplayed {
		t.Fatalf("started hop accepted: %v", err)
	}
	// A nonce never seen here cannot be marked held (so it cannot skip the first check either).
	other := signedReq(t, clicore.AgentRequest{ID: "m", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	if err := pins.MarkHeld(other, now, "", "", false); err != nil {
		t.Fatal(err)
	}
	if err := pins.VerifyDelivered(other, self, now); err != nil {
		t.Fatal(err)
	}
	if err := pins.VerifyDelivered(other, self, now); err != ErrHopReplayed {
		t.Fatalf("unseen nonce was marked held: %v", err)
	}
}

// safeSessions is sessionFake behind a lock: several hold and delivery workers discover at once here.
type safeSessions struct {
	mu sync.Mutex
	f  *sessionFake
}

func (s *safeSessions) Tool() string { return "claude" }
func (s *safeSessions) Discover(ctx context.Context) ([]DiscoveredSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f.Discover(ctx)
}
func (s *safeSessions) Run(ctx context.Context, a, b, c string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f.Run(ctx, a, b, c)
}
func (s *safeSessions) RunSession(ctx context.Context, id, a, b string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f.RunSession(ctx, id, a, b)
}
func (s *safeSessions) ran() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f.ran
}

// A held entry this version cannot read is dropped (the hop is then refused, the safe direction); it must not make
// the store unreadable, which would refuse every hop.
func TestUnreadableHeldEntryDoesNotBreakThePinStore(t *testing.T) {
	deps := keyedDeps()
	pins := deps.SenderPins
	if err := os.WriteFile(pins.path, []byte(`{"version":1,"pinned":{},"seen":{},"held":{"x|y":"2026-12-18T10:01:30Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	req := signedReq(t, clicore.AgentRequest{ID: "n", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	if err := pins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatalf("an unreadable held entry broke the store: %v", err)
	}
}

// A daemon stopping before the channel picks a delivery up takes it back and parks it: it never reached Claude, so
// the server's hand-back after the restart is accepted.
func TestStopBeforePickupParksTheHop(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortPickup(t)
	channelPickup = time.Hour
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true}},
		statuses: []string{"available"}, heldFor: 1 << 30}}
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "q", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"})
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	proveReportTool(t, runtime.hub(), "win-1")
	ctx, cancel := context.WithCancel(t.Context())
	runtime.handleInject(ctx, &lockedClient{}, r, deps, req)
	cancel()
	waitHolding(t, runtime)
	if runtime.hub().requestActive("q") || len(runtime.hub().poll("win-1", 123)) != 0 {
		t.Fatal("the unpicked delivery was left queued or active")
	}
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatalf("the hand-back of an unpicked delivery was refused: %v", err)
	}
}

// A hop that started (its Enter may have reached the window even though it errored, or its paste is unverified) and
// then waits again in this daemon stays a replay for the next one: only a hop known not to have reached the session
// is held again.
func TestStartedHopIsNotHeldAgain(t *testing.T) {
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "s", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	runtime.parkHop(deps, req)
	if _, err := runtime.hopStarting(deps, req); err != nil {
		t.Fatal(err)
	}
	runtime.parkHop(deps, req) // the uncertain-Enter path waits for the window again
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != ErrHopReplayed {
		t.Fatalf("a started hop was held again: %v", err)
	}
	// Nothing reached the session (the paste failed): it may be handed back.
	other := signedReq(t, clicore.AgentRequest{ID: "u", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	if err := deps.SenderPins.VerifyDelivered(other, self, time.Now()); err != nil {
		t.Fatal(err)
	}
	newly, err := runtime.hopStarting(deps, other)
	if err != nil || !newly {
		t.Fatal(newly, err)
	}
	runtime.hopNotStarted(deps, other, newly)
	if err := deps.SenderPins.VerifyDelivered(other, self, time.Now()); err != nil {
		t.Fatalf("a hop that never reached the session was refused: %v", err)
	}
}

// A channel delivery refused because the window is occupied never reached Claude: it waits as held, so the hand-back
// after a restart is accepted.
func TestChannelHopRefusedByAnOccupiedWindowStaysHeld(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortPickup(t)
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true, Status: "available"}}, heldFor: 1 << 30}}
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "h", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"})
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	proveReportTool(t, runtime.hub(), "win-1")
	if _, _, ok := runtime.hub().deliver("win-1", ChannelDelivery{RequestID: "other"}); !ok { // the window is busy with another
		t.Fatal("setup")
	}
	ctx, cancel := context.WithCancel(t.Context())
	runtime.handleInject(ctx, &lockedClient{}, r, deps, req)
	waitUntil(t, "the hop to wait", func() bool { return runtime.hopParked("h") })
	cancel()
	waitHolding(t, runtime)
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatalf("the hand-back of a hop the channel never took was refused: %v", err)
	}
}

// heldRunner refuses every headless run: a window opened the session meanwhile.
type heldRunner struct{ safeSessions }

func (h *heldRunner) RunSession(context.Context, string, string, string) (string, string, error) {
	return "", "", ErrSessionHeld
}

// A headless run refused because a window opened the session never ran: it waits as held again.
func TestRefusedHeadlessRunStaysHeld(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortPickup(t)
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &heldRunner{safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir}}}}}
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "hr", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"})
	runtime := rt()
	ctx, cancel := context.WithCancel(t.Context())
	runtime.handleInject(ctx, &lockedClient{}, r, deps, req)
	waitUntil(t, "the hop to wait again", func() bool { return runtime.hopParked("hr") })
	cancel()
	waitHolding(t, runtime)
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatalf("the hand-back of a refused headless run was refused: %v", err)
	}
}

// A held hop is accepted back only while its wait could still be running: one held longer than that was cancelled
// or expired while this machine was off, and its copy is a replay.
func TestStaleHeldHopIsAReplay(t *testing.T) {
	deps := keyedDeps()
	pins := deps.SenderPins
	req := signedReq(t, clicore.AgentRequest{ID: "old", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	then := time.Now().Add(-heldHopMaxAge - time.Hour)
	if err := pins.VerifyDelivered(req, self, then); err != nil {
		t.Fatal(err)
	}
	if err := pins.MarkHeld(req, then, "", "", false); err != nil {
		t.Fatal(err)
	}
	if err := pins.VerifyDelivered(req, self, time.Now()); err != ErrHopReplayed {
		t.Fatalf("a hop held past its wait was accepted: %v", err)
	}
}

// A request adopted after a restart was picked up and may have run: if the old daemon stopped before recording that,
// the adopting daemon does, so a later copy is a replay.
func TestAdoptedHopIsMarkedStarted(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(setProcHooks(allAlive, startOf(42)))
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "ad", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"})
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.MarkHeld(req, time.Now(), "", "", false); err != nil { // picked, but the old daemon died first
		t.Fatal(err)
	}
	runtime := rt()
	if n := runtime.hub().restore([]savedHold{{Request: "ad", Session: "win-1", PID: 123, Since: time.Now()}}, allAlive, startOf(42)); n != 1 {
		t.Fatalf("restored %d", n)
	}
	ctx, cancel := context.WithCancel(t.Context())
	r := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Live: true}}, heldFor: 1 << 30}}
	runtime.handleInject(ctx, &lockedClient{}, r, deps, req)
	cancel()
	waitHolding(t, runtime)
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != ErrHopReplayed {
		t.Fatalf("a copy of an adopted hop was accepted: %v", err)
	}
}

// A held file is reused only from the inbox of the session's current directory.
func TestHeldFileReusedOnlyFromTheCurrentInbox(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	for _, d := range []string{dir, other} {
		if err := os.MkdirAll(filepath.Join(d, ".s2u-inbox"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mine, theirs := filepath.Join(dir, ".s2u-inbox", "a.txt"), filepath.Join(other, ".s2u-inbox", "a.txt")
	for _, f := range []string{mine, theirs} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sum := fileSHA(mine)
	if !heldFileUsable(placedFile{mine, sum}, dir) {
		t.Fatal("the file in the session's own inbox was not reused")
	}
	if heldFileUsable(placedFile{theirs, sum}, dir) || heldFileUsable(placedFile{filepath.Join(dir, "a.txt"), sum}, dir) {
		t.Fatal("a file outside the session's inbox was reused")
	}
	// An inbox replaced by a symlink is not followed.
	linked := t.TempDir()
	if err := os.Symlink(filepath.Join(other, ".s2u-inbox"), filepath.Join(linked, ".s2u-inbox")); err != nil {
		t.Skip("no symlinks here")
	}
	if heldFileUsable(placedFile{filepath.Join(linked, ".s2u-inbox", "a.txt"), sum}, linked) {
		t.Fatal("a file through a symlinked inbox was reused")
	}
	// A file changed since it was placed is not reused.
	if err := os.WriteFile(mine, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if heldFileUsable(placedFile{mine, sum}, dir) {
		t.Fatal("a changed file was reused")
	}
}

// A held hop's age counts from when it was first held, across restarts: re-parking a handed-back hop does not give
// it a new 24 hours.
func TestHeldAgeSurvivesReParking(t *testing.T) {
	deps := keyedDeps()
	pins := deps.SenderPins
	req := signedReq(t, clicore.AgentRequest{ID: "age", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	start := time.Now().Add(-20 * time.Hour)
	if err := pins.VerifyDelivered(req, self, start); err != nil {
		t.Fatal(err)
	}
	if err := pins.MarkHeld(req, start, "", "", false); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := pins.VerifyDelivered(req, self, now); err != nil { // the first restart's hand-back
		t.Fatal(err)
	}
	if err := pins.MarkHeld(req, now, "", "", false); err != nil { // parked again by the new daemon
		t.Fatal(err)
	}
	if err := pins.VerifyDelivered(req, self, now.Add(10*time.Hour)); err != ErrHopReplayed {
		t.Fatalf("a hop held 30 hours in all was accepted: %v", err)
	}
}

// A headless run queued behind another run is still waiting: it is marked started only once it holds the run lock.
func TestQueuedHeadlessRunStaysHeld(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "q2", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	runtime.hopMu.Lock() // another hop is running; this one came straight from the server (no window wait)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.runInject(ctx, &lockedClient{}, &safeSessions{f: &sessionFake{}}, deps, req, "", "go", "", t.TempDir(), 0)
	}()
	time.Sleep(50 * time.Millisecond)
	// The daemon stops: the running hop ends and releases the lock, and the queued one must leave without starting.
	cancel()
	runtime.hopMu.Unlock()
	<-done
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatalf("a hop queued for the run lock was not left held: %v", err)
	}
}

// Only the attempt that started a hop may undo it: a later attempt that is known not to have reached the session
// (a refused headless run, a refused channel queue) leaves a start an earlier, uncertain attempt made (an errored
// paste) in place, so the hop's hand-back stays refused.
func TestLaterAttemptKeepsAnUncertainStart(t *testing.T) {
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "u2", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	runtime.parkHop(deps, req)
	if newly, err := runtime.hopStarting(deps, req); err != nil || !newly { // the paste errored: left started
		t.Fatal(newly, err)
	}
	newly, err := runtime.hopStarting(deps, req) // a later headless attempt
	if err != nil || newly {
		t.Fatalf("a second start counted as new: %v %v", newly, err)
	}
	runtime.hopNotStarted(deps, req, newly) // that attempt was refused before running
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != ErrHopReplayed {
		t.Fatalf("an uncertain start was undone by a later attempt: %v", err)
	}
}

// A start that is undone keeps the hop's first held time: retries do not give it a new 24 hours.
func TestHeldAgeSurvivesAnUndoneStart(t *testing.T) {
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "a2", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	start := time.Now().Add(-20 * time.Hour)
	if err := deps.SenderPins.VerifyDelivered(req, self, start); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.MarkHeld(req, start, "", "", false); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := deps.SenderPins.MarkStarted(req, now); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.MarkHeld(req, now, "", "", false); err != nil { // the channel never took it
		t.Fatal(err)
	}
	if err := deps.SenderPins.VerifyDelivered(req, self, now.Add(10*time.Hour)); err != ErrHopReplayed {
		t.Fatalf("a hop waiting 30 hours in all was accepted: %v", err)
	}
}

// A hop waiting on a paused session has no 24h bound: its hand-back after a long pause is accepted.
func TestPausedHeldHopOutlivesTheBound(t *testing.T) {
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "p", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	start := time.Now().Add(-30 * time.Hour)
	if err := deps.SenderPins.VerifyDelivered(req, self, start); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.MarkHeld(req, start, "", "", false); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.MarkPaused(req, start); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatalf("the hand-back of a hop paused for 30 hours was refused: %v", err)
	}
}

// A held hop is taken back only under the request it was held as: the same signed hop under another request id is a
// replay.
func TestHeldHopTakenBackOnlyUnderItsRequest(t *testing.T) {
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "r1", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.MarkHeld(req, time.Now(), "", "", false); err != nil {
		t.Fatal(err)
	}
	copyReq := req
	copyReq.ID = "r2"
	if err := deps.SenderPins.VerifyDelivered(copyReq, self, time.Now()); err != ErrHopReplayed {
		t.Fatalf("the held hop was taken back under another request: %v", err)
	}
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatalf("its own hand-back was refused: %v", err)
	}
}

// A hop that arrives while its session is paused is held as paused from the start.
func TestHopArrivingWhilePausedIsHeldAsPaused(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortPickup(t)
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := SetPaused(dir, true); err != nil {
		t.Fatal(err)
	}
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "pz", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"})
	runtime := rt()
	ctx, cancel := context.WithCancel(t.Context())
	runtime.handleInject(ctx, &lockedClient{}, &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir}}}}, deps, req)
	waitUntil(t, "the hop to wait", func() bool { return runtime.hopParked("pz") })
	cancel()
	waitHolding(t, runtime)
	// 30 hours later, the hand-back is still accepted: a paused wait has no 24h bound.
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now().Add(30*time.Hour)); err != nil {
		t.Fatalf("a paused hop's hand-back was refused: %v", err)
	}
}

// Resuming a paused session takes the paused mark off a held hop: from then on its wait has the 24h bound again.
func TestResumedHopIsBoundAgain(t *testing.T) {
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "rz", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	now := time.Now()
	if err := deps.SenderPins.VerifyDelivered(req, self, now); err != nil {
		t.Fatal(err)
	}
	_ = deps.SenderPins.MarkHeld(req, now, "", "", false)
	_ = deps.SenderPins.MarkPaused(req, now)
	_ = deps.SenderPins.MarkHeld(req, now, "", "", false) // resumed
	if err := deps.SenderPins.VerifyDelivered(req, self, now.Add(30*time.Hour)); err != ErrHopReplayed {
		t.Fatalf("a resumed hop kept its unbounded wait: %v", err)
	}
}

// A held hop's wait counts from when it was sent, like the hold loop's: a hop that reached this machine late is not
// given a fresh 24 hours.
func TestHeldAgeCountsFromWhenItWasSent(t *testing.T) {
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "late", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	req.CreatedAt = time.Now().Add(-20 * time.Hour).UTC().Format(time.RFC3339)
	now := time.Now()
	if err := deps.SenderPins.VerifyDelivered(req, self, now); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.MarkHeld(req, now, "", "", false); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.VerifyDelivered(req, self, now.Add(10*time.Hour)); err != ErrHopReplayed {
		t.Fatalf("a hop sent 30 hours ago was taken back: %v", err)
	}
}

// The held file is reused when the session's directory is named through a symlink.
func TestHeldFileReusedThroughASymlinkedProject(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "proj")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks here")
	}
	if err := os.MkdirAll(filepath.Join(real, ".s2u-inbox"), 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(real, ".s2u-inbox", "a.txt")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !heldFileUsable(placedFile{f, fileSHA(f)}, link) {
		t.Fatal("the file placed under the real path was not reused through the symlinked project")
	}
}

// A paused hop past the 24h bound keeps its held entry when it is parked again after a hand-back, so a second restart
// still takes it back.
func TestPausedHopSurvivesASecondRestart(t *testing.T) {
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "p2", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	start := time.Now().Add(-30 * time.Hour)
	if err := deps.SenderPins.VerifyDelivered(req, self, start); err != nil {
		t.Fatal(err)
	}
	if err := deps.SenderPins.MarkHeld(req, start, "", "", true); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := deps.SenderPins.VerifyDelivered(req, self, now); err != nil { // the first restart
		t.Fatal(err)
	}
	if err := deps.SenderPins.MarkHeld(req, now, "", "", true); err != nil { // parked again, still paused
		t.Fatal(err)
	}
	if err := deps.SenderPins.VerifyDelivered(req, self, now.Add(time.Hour)); err != nil {
		t.Fatalf("the second restart's hand-back of a paused hop was refused: %v", err)
	}
}

// A hand-over of a hop this daemon is in the middle of delivering is ignored, not refused: it is still this
// daemon's.
func TestHandOverDuringADeliveryAttemptIsIgnored(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	deps := keyedDeps()
	req := signedReq(t, clicore.AgentRequest{ID: "mid", Tool: "claude", TargetSessionID: "s1", SealedPrompt: "go"})
	if err := deps.SenderPins.VerifyDelivered(req, self, time.Now()); err != nil {
		t.Fatal(err)
	}
	runtime := rt()
	runtime.parkHop(deps, req)
	if _, err := runtime.hopStarting(deps, req); err != nil { // an attempt is under way
		t.Fatal(err)
	}
	c := &lockedClient{}
	runtime.handleInject(t.Context(), c, &safeSessions{f: &sessionFake{}}, deps, req)
	if s, _ := c.last(); s == "failed" {
		t.Fatal("a hand-over during a delivery attempt was refused")
	}
}
