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

func shortTrial(t *testing.T) {
	t.Helper()
	pickup, poll, wait, startPoll := channelPickup, injectHoldPoll, channelStartWait, channelStartPoll
	channelPickup, injectHoldPoll, channelStartWait, channelStartPoll = 200*time.Millisecond, 5*time.Millisecond, 60*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		channelPickup, injectHoldPoll, channelStartWait, channelStartPoll = pickup, poll, wait, startPoll
	})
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

// The first-answer deadlock (found 2026-12-18): an unproven window never got a channel delivery, and only a
// channel delivery could prove it. Now its first delivery is a trial; when the idle window turns busy, the
// request runs there and the window is proven.
func TestUnprovenWindowGetsTrialChannelDelivery(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortTrial(t)
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true}},
		statuses: []string{"available", "available", "busy"}, heldFor: 1 << 30}}
	c := &lockedClient{}
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime.handleInject(ctx, c, r, keyedDeps(), signedReq(t, clicore.AgentRequest{ID: "first", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	if got := runtime.hub().poll("win-1", 123); len(got) != 1 || got[0].RequestID != "first" {
		t.Fatalf("the unproven window got no trial delivery: %v", got)
	}
	waitUntil(t, "the request to be guarded and waiting", func() bool { s, _ := c.last(); return s == "waiting" })
	if _, trial := runtime.hub().channelUsable("win-1"); !trial {
		t.Fatal("a busy window proved the channel: it may be the owner's own turn")
	}
	if !runtime.hub().report("first", "done here") {
		t.Fatal("report refused")
	}
	runtime.hub().turnEnded("win-1")
	waitUntil(t, "the result", func() bool { s, _ := c.last(); return s == "done" })
	if ok, trial := runtime.hub().channelUsable("win-1"); !ok || trial {
		t.Fatal("the request's own report did not prove the window")
	}
	if r.ran() != 0 {
		t.Fatalf("the request also ran headless (%d)", r.ran())
	}
	waitHolding(t, runtime)
}

// Activity from the window during a trial may be the owner's own turn: it proves nothing, but the prompt may be
// running, so the request stays a guarded channel request (never dropped, never delivered another way).
func TestOwnerActivityDuringTrialProvesNothing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortTrial(t)
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true}},
		statuses: []string{"available"}, heldFor: 1 << 30}}
	c := &lockedClient{}
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime.handleInject(ctx, c, r, keyedDeps(), signedReq(t, clicore.AgentRequest{ID: "first", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	if got := runtime.hub().poll("win-1", 123); len(got) != 1 {
		t.Fatalf("no trial delivery: %v", got)
	}
	time.Sleep(10 * time.Millisecond)
	runtime.hub().noteActivity("win-1", 123) // a tool call: perhaps the owner's
	time.Sleep(3 * channelStartWait)
	if active, _ := runtime.hub().guarded("win-1"); !active {
		t.Fatal("the possibly running request lost its guard")
	}
	if ok, trial := runtime.hub().channelUsable("win-1"); !ok || !trial {
		t.Fatalf("activity changed the window's channel state (ok=%v trial=%v)", ok, trial)
	}
	if runtime.hopParked("first") || r.ran() != 0 {
		t.Fatal("the request taken by the channel was set up for another delivery")
	}
	cancel()
	waitHolding(t, runtime)
}

// A daemon stopping during a trial keeps the hold as it is (saved, adopted after the restart): the window is not
// marked as dropping channel messages, and the hop is not parked for another delivery.
func TestDaemonStoppingDuringTrialKeepsTheHold(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortTrial(t)
	channelStartWait = time.Hour
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true}},
		statuses: []string{"available"}, heldFor: 1 << 30}}
	c := &lockedClient{}
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	ctx, cancel := context.WithCancel(t.Context())
	runtime.handleInject(ctx, c, r, keyedDeps(), signedReq(t, clicore.AgentRequest{ID: "first", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	if got := runtime.hub().poll("win-1", 123); len(got) != 1 {
		t.Fatalf("no trial delivery: %v", got)
	}
	time.Sleep(10 * time.Millisecond)
	cancel()
	waitHolding(t, runtime)
	if !runtime.hub().requestActive("first") {
		t.Fatal("the hold was dropped while stopping")
	}
	runtime.hub().poll("win-1", 123)
	if ok, _ := runtime.hub().channelUsable("win-1"); !ok {
		t.Fatal("stopping marked the window as dropping channel messages")
	}
	if runtime.hopParked("first") {
		t.Fatal("stopping parked the taken hop for another delivery")
	}
}

// A window whose Claude takes the prompt off the channel but starts no turn (channels off by policy) is not used
// again: the hop waits for the window instead, and the next one is not offered to the channel.
func TestTrialChannelDeliveryThatNeverStartsFallsBack(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortTrial(t)
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true}},
		statuses: []string{"available"}, heldFor: 1 << 30}}
	c := &lockedClient{}
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deps := keyedDeps()
	runtime.handleInject(ctx, c, r, deps, signedReq(t, clicore.AgentRequest{ID: "first", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	if got := runtime.hub().poll("win-1", 123); len(got) != 1 {
		t.Fatalf("no trial delivery: %v", got)
	}
	waitUntil(t, "the trial to fail", func() bool { ok, _ := runtime.hub().channelUsable("win-1"); return !ok })
	waitUntil(t, "the hop to wait for the window", func() bool { return runtime.hopParked("first") })
	// Channels are blocked for the account, so other windows here get no trial either for a while.
	runtime.hub().markGuardReady("win-9", 777)
	runtime.hub().poll("win-9", 777)
	if ok, _ := runtime.hub().channelUsable("win-9"); ok {
		t.Fatal("another window was offered a trial right after one was dropped")
	}
	if active, _ := runtime.hub().guarded("win-1"); active {
		t.Fatal("the failed trial still guards the window")
	}
	runtime.handleInject(ctx, c, r, deps, signedReq(t, clicore.AgentRequest{ID: "second", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	for i := 0; i < 20; i++ {
		if got := runtime.hub().poll("win-1", 123); len(got) != 0 {
			t.Fatalf("the channel was offered another delivery: %v", got)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if r.ran() != 0 {
		t.Fatalf("ran headless beside the open window (%d)", r.ran())
	}
	cancel()
	waitHolding(t, runtime)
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
	if err := pins.MarkHeld(req, now, ""); err != nil {
		t.Fatal(err)
	}
	if err := pins.VerifyDelivered(req, self, now); err != nil {
		t.Fatalf("held hop refused: %v", err)
	}
	if err := pins.VerifyDelivered(req, self, now); err != ErrHopReplayed {
		t.Fatalf("held hop accepted twice: %v", err)
	}
	if err := pins.MarkHeld(req, now, ""); err != nil {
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
	if err := pins.MarkHeld(other, now, ""); err != nil {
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

type fileRecorder struct {
	mu   sync.Mutex
	last holdsFile
}

func (r *fileRecorder) save(f holdsFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last = f
}

func (r *fileRecorder) get() holdsFile {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// After a restart an open window kept no guard registration, so it got no live delivery until its next prompt.
// Now the registration and its channel proof are saved and restored for the same Claude process.
func TestWindowReadinessSurvivesRestart(t *testing.T) {
	t.Cleanup(setProcHooks(allAlive, startOf(42)))
	rec := &fileRecorder{}
	h := newChannelHub()
	h.enablePersist(rec.save)
	h.markGuardReady("win-1", 123)
	h.markGuardReady("win-2", 124)
	h.poll("win-1", 123)
	proveReportTool(t, h, "win-1")
	h.markNoChannel("win-2")
	saved := rec.get().Ready
	if len(saved) != 2 {
		t.Fatalf("saved readiness = %+v", saved)
	}

	next := newChannelHub()
	if n := next.restoreReady(saved, allAlive, startOf(42)); n != 2 {
		t.Fatalf("restored %d", n)
	}
	next.poll("win-1", 123)
	next.poll("win-2", 124)
	if ok, trial := next.channelUsable("win-1"); !ok || trial {
		t.Fatalf("proven window after restart: ok=%v trial=%v", ok, trial)
	}
	if ok, _ := next.channelUsable("win-2"); ok {
		t.Fatal("a window whose channel failed its trial is offered the channel again after a restart")
	}
	if !next.guardRegistered("win-1", 123) {
		t.Fatal("guard registration lost")
	}

	// A pid now used by another process, or a dead one, inherits nothing.
	reused := newChannelHub()
	if n := reused.restoreReady(saved, allAlive, startOf(43)); n != 0 {
		t.Fatalf("restored %d for a reused pid", n)
	}
	dead := newChannelHub()
	if n := dead.restoreReady(saved, func(int) bool { return false }, startOf(42)); n != 0 {
		t.Fatalf("restored %d for a dead process", n)
	}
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

// The owner's own turn during a trial (the channel message dropped) guards their work for at most that turn: once a
// turn ended without the request's report and the window is idle, the trial is abandoned. The sender is told, the
// guard lifts, and the task is not delivered another way (it may have been the one that ran).
func TestTrialAbandonedAfterAnUnreportedTurn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortTrial(t)
	dir := t.TempDir()
	if _, _, err := BindSession(dir, "claude", "", "win-1"); err != nil {
		t.Fatal(err)
	}
	r := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Project: dir, Live: true, Idle: true}},
		statuses: []string{"available"}, heldFor: 1 << 30}}
	c := &lockedClient{}
	runtime := rt()
	runtime.hub().poll("win-1", 123)
	runtime.hub().markGuardReady("win-1", 123)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime.handleInject(ctx, c, r, keyedDeps(), signedReq(t, clicore.AgentRequest{ID: "first", Tool: "claude", TargetSessionID: "win-1", SealedPrompt: "go"}))
	if got := runtime.hub().poll("win-1", 123); len(got) != 1 {
		t.Fatalf("no trial delivery: %v", got)
	}
	time.Sleep(10 * time.Millisecond)
	runtime.hub().noteActivity("win-1", 123)                     // the owner's tool call
	runtime.hub().turnEndedForCaller("win-1", "", true, 123, "") // their turn ends, with no report for the request
	waitUntil(t, "the trial to be abandoned", func() bool { s, _ := c.last(); return s == "failed" })
	if _, text := c.last(); !strings.Contains(text, "did not confirm") {
		t.Fatalf("sender told %q", text)
	}
	if active, _ := runtime.hub().guarded("win-1"); active {
		t.Fatal("the abandoned trial still guards the owner's window")
	}
	if ok, _ := runtime.hub().channelUsable("win-1"); ok {
		t.Fatal("the window that did not confirm is offered the channel again")
	}
	if runtime.hopParked("first") || r.ran() != 0 {
		t.Fatal("the abandoned task was set up for another delivery")
	}
	cancel()
	waitHolding(t, runtime)
}

// A restart during a trial resumes it: the saved hold carries the trial, and the adopted request is still watched,
// so a dropped delivery does not hold the window's guard until the request's deadline.
func TestTrialResumesAfterRestart(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortTrial(t)
	t.Cleanup(setProcHooks(allAlive, startOf(42)))
	rec := &fileRecorder{}
	h := newChannelHub()
	h.enablePersist(rec.save)
	h.poll("win-1", 123)
	h.markGuardReady("win-1", 123)
	if _, _, ok := h.deliver("win-1", ChannelDelivery{RequestID: "t1", Trial: true}); !ok {
		t.Fatal("deliver")
	}
	h.poll("win-1", 123)
	saved := rec.get().Holds
	if len(saved) != 1 || saved[0].Trial.IsZero() {
		t.Fatalf("the trial was not saved with the hold: %+v", saved)
	}

	next := rt()
	if n := next.hub().restore(saved, allAlive, startOf(42)); n != 1 {
		t.Fatalf("restored %d", n)
	}
	next.hub().restoreReady(rec.get().Ready, allAlive, startOf(42))
	r := &safeSessions{f: &sessionFake{discovered: []DiscoveredSession{{SessionID: "win-1", Tool: "claude", Live: true}}, statuses: []string{"available"}, heldFor: 1 << 30}}
	c := &lockedClient{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	next.handleInject(ctx, c, r, keyedDeps(), clicore.AgentRequest{ID: "t1", Tool: "claude", TargetSessionID: "win-1", Kind: "channel", CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	waitUntil(t, "the resumed trial to end", func() bool { s, _ := c.last(); return s == "failed" })
	if active, _ := next.hub().guarded("win-1"); active {
		t.Fatal("the dropped trial kept guarding after the restart")
	}
	if r.ran() != 0 {
		t.Fatal("the adopted trial ran another way")
	}
	cancel()
	waitHolding(t, next)
}

// A daemon stopping before the channel picks a delivery up takes it back and parks it: it never reached Claude, so
// the server's hand-back after the restart is accepted.
func TestStopBeforePickupParksTheHop(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	shortTrial(t)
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
