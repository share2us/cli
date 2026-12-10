// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// ---- fakes: a relay that only stores ciphertext, and a pane that turns into a password prompt ----

type termFrame struct {
	seq uint64
	ct  string
}

type termRunFake struct {
	runFake
	mu         sync.Mutex
	offers     []clicore.TerminalOffer
	offerAppr  string
	offerErr   error
	wrongID    bool
	state      string
	browserPub string
	inputs     []clicore.TerminalInput
	frames     []termFrame
	closes     []string
	postErr    error
}

func (f *termRunFake) OfferTerminal(_ context.Context, approval string, in clicore.TerminalOffer) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offerErr != nil {
		return "", f.offerErr
	}
	f.offers = append(f.offers, in)
	f.offerAppr = approval
	f.state = "offered"
	if f.wrongID {
		return "some-other-id", nil
	}
	return in.SessionID, nil
}

func (f *termRunFake) PollTerminal(ctx context.Context, _ string, after uint64, _ int) (clicore.TerminalPoll, error) {
	select {
	case <-ctx.Done():
		return clicore.TerminalPoll{}, ctx.Err()
	case <-time.After(2 * time.Millisecond):
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := clicore.TerminalPoll{State: f.state, BrowserPub: f.browserPub}
	for _, in := range f.inputs {
		if in.Seq > after {
			out.Inputs = append(out.Inputs, in)
		}
	}
	return out, nil
}

func (f *termRunFake) PostTerminalFrame(_ context.Context, _ string, seq uint64, ct string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.postErr != nil {
		return f.postErr
	}
	f.frames = append(f.frames, termFrame{seq, ct})
	return nil
}

func (f *termRunFake) CloseTerminal(_ context.Context, _ string, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes = append(f.closes, reason)
	return nil
}

func (f *termRunFake) closeReasons() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.closes...)
}

func (f *termRunFake) frameCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.frames)
}

func (f *termRunFake) addInput(seq uint64, ct []byte) {
	f.mu.Lock()
	f.inputs = append(f.inputs, clicore.TerminalInput{Seq: seq, CT: base64.StdEncoding.EncodeToString(ct)})
	f.mu.Unlock()
}

// termZellij: until Enter is pressed it is the run fake; afterwards the pane shows `screen`.
type termZellij struct {
	*runZellij
	smu     sync.Mutex
	screen  string
	noPanes atomic.Bool
	hookN   int
	titles  []string
	hook    func()
}

func (z *termZellij) Dump(ctx context.Context, s, p string) (string, error) {
	if z.enters() > 0 {
		z.smu.Lock()
		defer z.smu.Unlock()
		return z.screen, nil
	}
	return z.runZellij.Dump(ctx, s, p)
}

func (z *termZellij) setScreen(s string) { z.smu.Lock(); z.screen = s; z.smu.Unlock() }

func (z *termZellij) Panes(ctx context.Context, s string) ([]zellijPaneInfo, error) {
	if z.noPanes.Load() {
		return nil, nil // the pane is gone
	}
	return z.fakeZellij.Panes(ctx, s)
}

// flipAfter makes the pane show `screen` once n keys have been typed; afterKeys runs fn at that point.
func (z *termZellij) flipAfter(n int, screen string) {
	z.afterKeys(n, func() { z.setScreen(screen) })
}

func (z *termZellij) afterKeys(n int, fn func()) {
	z.smu.Lock()
	z.hookN, z.hook = n, fn
	z.smu.Unlock()
}

func (z *termZellij) Key(ctx context.Context, s, p, key string) error {
	err := z.runZellij.Key(ctx, s, p, key)
	z.mu.Lock()
	typed := len(z.keys)
	z.mu.Unlock()
	z.smu.Lock()
	hook, n := z.hook, z.hookN
	z.smu.Unlock()
	if hook != nil && typed == n {
		hook()
	}
	return err
}

// RenamePane records pane titles (the "[owner terminal open]" marker and its restore).
func (z *termZellij) RenamePane(_ context.Context, _, _, name string) error {
	z.smu.Lock()
	z.titles = append(z.titles, name)
	z.smu.Unlock()
	return nil
}

func (z *termZellij) titleLog() []string {
	z.smu.Lock()
	defer z.smu.Unlock()
	return append([]string(nil), z.titles...)
}

func (z *termZellij) typed() (pasted, keys []string, enters int) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return append([]string(nil), z.pasted...), append([]string(nil), z.keys...), z.entered
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

type notifyLog struct {
	mu   sync.Mutex
	list []string
}

func (n *notifyLog) Info(title, message string) {
	n.mu.Lock()
	n.list = append(n.list, message)
	n.mu.Unlock()
}
func (n *notifyLog) SupportsActions() bool { return false }
func (n *notifyLog) all() string           { n.mu.Lock(); defer n.mu.Unlock(); return strings.Join(n.list, "\n") }

type termEnv struct {
	rt      *Runtime
	f       *termRunFake
	z       *termZellij
	signPub string
	swapped *atomic.Bool
	enabled *atomic.Bool // daemon.owner_terminal on this machine (tests turn it on by default)
	notes   *notifyLog
	alive   *atomic.Bool   // the Claude process is alive
	started *atomic.Uint64 // its start time
	logs    *lockedBuf
	cancel  context.CancelFunc
}

const passwordScreen = "$ sudo true\n[sudo] password for me: "

func fastTerm(t *testing.T) {
	t.Helper()
	oa, os_, oc, oo, ol, op, om := termOfferAfter, termScreenEvery, termCheckEvery, termOpenLife, termOfferLife, termPollRetry, runScreenMax
	termOfferAfter, termScreenEvery, termCheckEvery = 15*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
	termOpenLife, termOfferLife, termPollRetry = 5*time.Second, 5*time.Second, time.Millisecond
	runScreenMax = 3 * time.Second
	t.Cleanup(func() {
		termOfferAfter, termScreenEvery, termCheckEvery, termOpenLife, termOfferLife, termPollRetry, runScreenMax = oa, os_, oc, oo, ol, op, om
	})
}

// termHarness approves a run of `sudo true`; the pane then shows a password prompt (a run that is
// still going). Call tune(env) before the run starts to change timings; then env.start().
func termHarness(t *testing.T) *termEnv {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fastRun(t)
	fastTerm(t)
	logs := &lockedBuf{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	runtime, z, dir := typedRuntime(t)
	z.live = &liveInput{}
	tz := &termZellij{runZellij: &runZellij{fakeZellij: z}, screen: passwordScreen}
	runtime.zellij = tz
	swapped := &atomic.Bool{}
	runtime.processPane = func(int) *ZellijPane {
		if swapped.Load() {
			return &ZellijPane{Session: "elsewhere", Pane: "9"}
		}
		return &ZellijPane{Session: "stale-name", Pane: "4"}
	}
	alive, started := &atomic.Bool{}, &atomic.Uint64{}
	alive.Store(true)
	started.Store(1000)
	oldAlive, oldStart := processAlive, processStartTime
	processAlive = func(int) bool { return alive.Load() }
	processStartTime = func(int) (uint64, bool) { return started.Load(), true }
	t.Cleanup(func() { processAlive, processStartTime = oldAlive, oldStart })
	enabled := &atomic.Bool{}
	enabled.Store(true)
	runtime.ownerTerminalOn = enabled.Load
	notes := &notifyLog{}
	runtime.notifier = notes
	pair, _ := clicore.NewSigningKeyPair()
	runtime.termSigningKey = func() (string, error) { return pair.PrivateKey, nil }
	ctx, cancel := context.WithCancel(context.Background())
	runtime.life = ctx
	t.Cleanup(cancel)
	f := &termRunFake{runFake: runFake{st: clicore.ApprovalState{ID: "r-1", Kind: "run", Status: "approved"}}}
	f.reportNotify = make(chan struct{}, 64)
	runtime.setApprovalBridge(f, map[string]AgentRunner{"claude": typedRunner(dir)}, keyedDeps())
	// The run goroutine reads the (package-level) timings; let it finish before fastRun/fastTerm restore them.
	t.Cleanup(func() {
		cancel()
		deadline := time.Now().Add(15 * time.Second)
		for runtime.holding.Load() != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	})
	return &termEnv{rt: runtime, f: f, z: tz, signPub: pair.PublicKey, swapped: swapped, enabled: enabled, notes: notes, alive: alive, started: started, logs: logs, cancel: cancel}
}

func (e *termEnv) start(t *testing.T) {
	t.Helper()
	if resp := suggest(t, e.rt, "sudo true"); !resp.OK {
		t.Fatalf("suggest: %+v", resp)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// termBrowser plays the owner's browser: it verifies the offer, then speaks the protocol.
type termBrowser struct {
	t    *testing.T
	f    *termRunFake
	id   string
	sess *clicore.TerminalSession
	read int
	seen []map[string]any
}

func (e *termEnv) offered(t *testing.T) clicore.TerminalOffer {
	t.Helper()
	eventually(t, "the offer", func() bool { e.f.mu.Lock(); defer e.f.mu.Unlock(); return len(e.f.offers) > 0 })
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	return e.f.offers[0]
}

// open verifies the daemon's signature like the portal does, then opens the session.
func (e *termEnv) open(t *testing.T) *termBrowser {
	t.Helper()
	offer := e.offered(t)
	pub, err := base64.StdEncoding.DecodeString(offer.DaemonPub)
	if err != nil || len(pub) != 65 {
		t.Fatalf("daemon pub: %v len %d", err, len(pub))
	}
	if err := clicore.VerifyTerminalOffer(offer.SessionID, pub, offer.Signature, e.signPub); err != nil {
		t.Fatalf("offer signature: %v", err)
	}
	kp, _ := clicore.NewTerminalKeyPair()
	sess, err := clicore.NewTerminalSession(offer.SessionID, clicore.TerminalRoleBrowser, kp, pub)
	if err != nil {
		t.Fatal(err)
	}
	e.f.mu.Lock()
	e.f.browserPub = base64.StdEncoding.EncodeToString(kp.PublicKey())
	e.f.state = "open"
	e.f.mu.Unlock()
	return &termBrowser{t: t, f: e.f, id: offer.SessionID, sess: sess}
}

func (b *termBrowser) send(msg string) uint64 {
	b.t.Helper()
	seq, ct, err := b.sess.Seal([]byte(msg))
	if err != nil {
		b.t.Fatal(err)
	}
	b.f.addInput(seq, ct)
	return seq
}

// drain opens every new daemon frame.
func (b *termBrowser) drain() {
	b.f.mu.Lock()
	frames := append([]termFrame(nil), b.f.frames...)
	b.f.mu.Unlock()
	sort.Slice(frames, func(i, j int) bool { return frames[i].seq < frames[j].seq })
	for ; b.read < len(frames); b.read++ {
		raw, _ := base64.StdEncoding.DecodeString(frames[b.read].ct)
		pt, err := b.sess.Open(frames[b.read].seq, raw)
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(pt, &m) == nil {
			b.seen = append(b.seen, m)
		}
	}
}

func (b *termBrowser) waitScreen(contains string) {
	b.t.Helper()
	eventually(b.t, "a screen containing "+contains, func() bool {
		b.drain()
		for _, m := range b.seen {
			if m["t"] == "screen" && strings.Contains(m["ansi"].(string), contains) {
				return true
			}
		}
		return false
	})
}

func (b *termBrowser) waitClosed(reason string) {
	b.t.Helper()
	eventually(b.t, "closed frame "+reason, func() bool {
		b.drain()
		for _, m := range b.seen {
			if m["t"] == "closed" && m["reason"] == reason {
				return true
			}
		}
		return false
	})
}

func (b *termBrowser) screens() int {
	b.drain()
	n := 0
	for _, m := range b.seen {
		if m["t"] == "screen" {
			n++
		}
	}
	return n
}

func runTyped(z *termZellij) (pasted, keys []string) {
	p, k, _ := z.typed()
	if len(p) > 0 {
		p = p[1:] // the first paste is the run's own "! sudo true"
	}
	return p, k
}

func quiet(t *testing.T, e *termEnv) {
	t.Helper()
	e.cancel()
	waitIdle(t, e.rt)
}

// ---- tests ----

func TestTerminalPasswordPromptTypingAndKeys(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password for me")
	b.send(`{"t":"text","s":"hunter2"}`)
	b.send(`{"t":"key","k":"Enter"}`)
	b.send(`{"t":"key","k":"Ctrl-c"}`)
	b.send(`{"t":"key","k":"Backspace"}`)
	b.send(`{"t":"key","k":"Escape"}`)
	eventually(t, "keys typed", func() bool { _, k := runTyped(e.z); return len(k) >= 3 })
	p, k := runTyped(e.z)
	if len(p) != 1 || p[0] != "hunter2" {
		t.Fatalf("pasted %v", p)
	}
	if strings.Join(k, ",") != "Ctrl c,Backspace,Esc" {
		t.Fatalf("keys %v", k)
	}
	if _, _, enters := e.z.typed(); enters != 2 { // the run's own Enter and the owner's
		t.Fatalf("enters = %d", enters)
	}
	if e.f.approvalOfferID() != "r-1" {
		t.Fatalf("offered for approval %q", e.f.approvalOfferID())
	}
	quiet(t, e)
	// Never log keystrokes or screens.
	if out := e.logs.String(); strings.Contains(out, "hunter2") || strings.Contains(out, "password for me") {
		t.Fatalf("log leaks content: %s", out)
	}
}

func (f *termRunFake) approvalOfferID() string { f.mu.Lock(); defer f.mu.Unlock(); return f.offerAppr }

func TestTerminalReplayedAndOutOfOrderSeqIgnored(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	seq1, ct1, _ := b.sess.Seal([]byte(`{"t":"text","s":"a"}`))
	seq2, ct2, _ := b.sess.Seal([]byte(`{"t":"text","s":"b"}`))
	e.f.addInput(seq2, ct2)
	eventually(t, "b typed", func() bool { p, _ := runTyped(e.z); return len(p) == 1 })
	// The relay (or an attacker on it) replays seq2 and delivers the older seq1 late.
	e.f.addInput(seq2, ct2)
	e.f.addInput(seq1, ct1)
	b.send(`{"t":"text","s":"c"}`)
	eventually(t, "c typed", func() bool { p, _ := runTyped(e.z); return len(p) == 2 })
	time.Sleep(30 * time.Millisecond)
	if p, _ := runTyped(e.z); strings.Join(p, ",") != "b,c" {
		t.Fatalf("typed %v, want b,c once each and never a", p)
	}
	quiet(t, e)
}

func TestTerminalOversizeAndMalformedInputDropped(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	big, _ := json.Marshal(map[string]string{"t": "text", "s": strings.Repeat("x", 257)})
	max, _ := json.Marshal(map[string]string{"t": "text", "s": strings.Repeat("y", 256)})
	b.send(string(big))                                            // 257 characters
	b.send(`{"t":"text","s":"` + strings.Repeat("z", 2000) + `"}`) // sealed frame over 1 KB
	for _, bad := range []string{
		`{"t":"text","s":"a\u001b[201~b"}`,  // ESC would end the paste
		`{"t":"text","s":"line\nbreak"}`,    // newline: Enter is a key
		`{"t":"text","s":"cr\rx"}`,          // CR
		`{"t":"text","s":"nul\u0000"}`,      // NUL
		`{"t":"text","s":"sep x"}`,          // line separator
		`{"t":"text","s":""}`,               // empty
		`{"t":"key","k":"Ctrl-z"}`,          // not in the whitelist
		`{"t":"key","k":"F1"}`,              // not in the whitelist
		`{"t":"key","k":"Enter","s":"x"}`,   // extra field
		`{"t":"text","s":"x","k":"Enter"}`,  // extra field
		`{"t":"exec","s":"rm -rf /"}`,       // unknown message
		`{"t":"text","s":"x"} {"t":"text"}`, // trailing data
		`{"t":"text","s":"x","extra":1}`,    // unknown field
		`not json`,                          //
		`{"t":"key"}`,                       // key without name
	} {
		b.send(bad)
	}
	b.send(string(max)) // exactly the limit still works: proves the loop is alive
	eventually(t, "limit text typed", func() bool { p, _ := runTyped(e.z); return len(p) == 1 })
	time.Sleep(30 * time.Millisecond)
	p, k := runTyped(e.z)
	if len(p) != 1 || p[0] != strings.Repeat("y", 256) || len(k) != 0 {
		t.Fatalf("typed pasted=%d keys=%v", len(p), k)
	}
	quiet(t, e)
}

func TestTerminalFrameUnderAnotherKeyIgnored(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	// Same session id, but an attacker's own key pair (or a frame sealed for another session).
	offer := e.offered(t)
	pub, _ := base64.StdEncoding.DecodeString(offer.DaemonPub)
	evilKP, _ := clicore.NewTerminalKeyPair()
	evil, _ := clicore.NewTerminalSession(offer.SessionID, clicore.TerminalRoleBrowser, evilKP, pub)
	seq, ct, _ := evil.Seal([]byte(`{"t":"text","s":"evil"}`))
	e.f.addInput(seq, ct)
	otherKP, _ := clicore.NewTerminalKeyPair()
	otherSess, _ := clicore.NewTerminalSession("another-session", clicore.TerminalRoleBrowser, otherKP, pub)
	seq, ct, _ = otherSess.Seal([]byte(`{"t":"text","s":"evil2"}`))
	e.f.addInput(seq+100, ct)
	// A daemon-direction frame reflected back as an input.
	e.f.mu.Lock()
	fr := e.f.frames[0]
	e.f.mu.Unlock()
	raw, _ := base64.StdEncoding.DecodeString(fr.ct)
	e.f.addInput(fr.seq+200, raw)
	// The real owner still works afterwards (a forged seq did not lock them out).
	b.send(`{"t":"text","s":"real"}`)
	eventually(t, "real typed", func() bool { p, _ := runTyped(e.z); return len(p) >= 1 })
	time.Sleep(30 * time.Millisecond)
	if p, _ := runTyped(e.z); strings.Join(p, ",") != "real" {
		t.Fatalf("typed %v", p)
	}
	quiet(t, e)
}

func TestTerminalPaneReplacedClosesAndNothingIsTypedAfter(t *testing.T) {
	for name, swap := range map[string]func(e *termEnv){
		"process moved to another pane": func(e *termEnv) { e.swapped.Store(true) },
		"pane gone":                     func(e *termEnv) { e.z.noPanes.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			e := termHarness(t)
			e.start(t)
			b := e.open(t)
			b.waitScreen("password")
			b.send(`{"t":"text","s":"before"}`)
			eventually(t, "typed before", func() bool { p, _ := runTyped(e.z); return len(p) == 1 })
			swap(e)
			// Typed at the same moment as the swap: the batch re-check must stop it too.
			b.send(`{"t":"text","s":"after"}`)
			eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
			if r := e.f.closeReasons(); r[0] != "pane_changed" {
				t.Fatalf("close reasons %v", r)
			}
			b.waitClosed("pane_changed")
			p0, k0 := runTyped(e.z)
			b.send(`{"t":"text","s":"later"}`)
			b.send(`{"t":"key","k":"Enter"}`)
			time.Sleep(40 * time.Millisecond)
			p1, k1 := runTyped(e.z)
			if len(p1) != len(p0) || len(k1) != len(k0) {
				t.Fatalf("typed after close: %v %v", p1, k1)
			}
			for _, s := range p1 {
				if s == "after" || s == "later" {
					t.Fatalf("typed %q after the pane changed", s)
				}
			}
			quiet(t, e)
		})
	}
}

func TestTerminalOwnerCloseStopsTyping(t *testing.T) {
	t.Run("state closed with inputs queued", func(t *testing.T) {
		e := termHarness(t)
		e.start(t)
		b := e.open(t)
		b.waitScreen("password")
		e.f.mu.Lock()
		e.f.state = "closed"
		e.f.mu.Unlock()
		b.send(`{"t":"text","s":"late"}`)
		eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
		time.Sleep(30 * time.Millisecond)
		if p, k := runTyped(e.z); len(p) != 0 || len(k) != 0 {
			t.Fatalf("typed after owner close: %v %v", p, k)
		}
		quiet(t, e)
	})
	t.Run("close message", func(t *testing.T) {
		e := termHarness(t)
		e.start(t)
		b := e.open(t)
		b.waitScreen("password")
		b.send(`{"t":"close"}`)
		b.send(`{"t":"text","s":"late"}`)
		eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
		time.Sleep(30 * time.Millisecond)
		if p, _ := runTyped(e.z); len(p) != 0 {
			t.Fatalf("typed after close message: %v", p)
		}
		if r := e.f.closeReasons(); r[0] != "owner_closed" {
			t.Fatalf("reasons %v", r)
		}
		quiet(t, e)
	})
}

func TestTerminalExpiryClosesAndAcceptsNothing(t *testing.T) {
	e := termHarness(t)
	termOpenLife = 80 * time.Millisecond
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	eventually(t, "expired", func() bool { return len(e.f.closeReasons()) > 0 })
	b.waitClosed("expired")
	b.send(`{"t":"text","s":"too late"}`)
	time.Sleep(30 * time.Millisecond)
	if p, _ := runTyped(e.z); len(p) != 0 {
		t.Fatalf("typed after expiry: %v", p)
	}
	quiet(t, e)
}

func TestTerminalRunFinishingClosesIt(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	// Claude's idle prompt comes back (and differs from before the run).
	e.z.setScreen("● ran it\n" + claudeFixture("│ ❯  │"))
	b.waitClosed("finished")
	if r := e.f.closeReasons(); len(r) != 1 || r[0] != "finished" {
		t.Fatalf("reasons %v", r)
	}
	b.send(`{"t":"text","s":"late"}`)
	waitIdle(t, e.rt)
	if p, _ := runTyped(e.z); len(p) != 0 {
		t.Fatalf("typed after the run finished: %v", p)
	}
}

func TestTerminalDaemonShutdownClosesIt(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	e.cancel()
	b.waitClosed("daemon_shutdown")
	e.rt.termWG.Wait()
	b.send(`{"t":"text","s":"late"}`)
	time.Sleep(20 * time.Millisecond)
	if p, _ := runTyped(e.z); len(p) != 0 {
		t.Fatalf("typed after shutdown: %v", p)
	}
}

func TestTerminalLockedEntitlementOffersNothing(t *testing.T) {
	e := termHarness(t)
	e.f.offerErr = &clicore.APIError{Status: 403, Code: "terminal_not_in_plan"}
	e.start(t)
	eventually(t, "the offer attempt", func() bool { return strings.Contains(e.logs.String(), "not offered") })
	// The run itself is unaffected and ends normally.
	e.z.setScreen("● ran it\n" + claudeFixture("│ ❯  │"))
	waitIdle(t, e.rt)
	if e.f.frameCount() != 0 || len(e.f.closeReasons()) != 0 || len(e.f.offers) != 0 {
		t.Fatal("a locked plan still produced a session")
	}
	if p, k := runTyped(e.z); len(p) != 0 || len(k) != 0 {
		t.Fatalf("typed %v %v", p, k)
	}
}

func TestTerminalNotOfferedWhenRunEndsFirst(t *testing.T) {
	e := termHarness(t)
	termOfferAfter = 2 * time.Second
	e.z.setScreen("● ran it\n" + claudeFixture("│ ❯  │")) // finishes immediately
	e.start(t)
	waitIdle(t, e.rt)
	if len(e.f.offers) != 0 {
		t.Fatal("offered a terminal for a run that had already finished")
	}
}

func TestTerminalUnopenedOfferReadsNoInputs(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	offer := e.offered(t)
	pub, _ := base64.StdEncoding.DecodeString(offer.DaemonPub)
	kp, _ := clicore.NewTerminalKeyPair()
	sess, _ := clicore.NewTerminalSession(offer.SessionID, clicore.TerminalRoleBrowser, kp, pub)
	// Offered, never opened by the owner. Even a perfectly sealed input is not read.
	seq, ct, _ := sess.Seal([]byte(`{"t":"text","s":"nope"}`))
	e.f.addInput(seq, ct)
	time.Sleep(60 * time.Millisecond)
	if p, k := runTyped(e.z); len(p) != 0 || len(k) != 0 {
		t.Fatalf("typed into an unopened session: %v %v", p, k)
	}
	if e.f.frameCount() != 0 {
		t.Fatal("sent a screen before the owner opened it")
	}
	quiet(t, e)
}

func TestTerminalOfferIsSignedAndIdMustMatch(t *testing.T) {
	e := termHarness(t)
	e.f.wrongID = true
	e.start(t)
	eventually(t, "mismatch handled", func() bool { return len(e.f.closeReasons()) > 0 })
	if r := e.f.closeReasons(); r[0] != "id_mismatch" {
		t.Fatalf("reasons %v", r)
	}
	// The daemon never opens a session for an id it did not choose.
	e.f.mu.Lock()
	e.f.state, e.f.browserPub = "open", "AAAA"
	e.f.mu.Unlock()
	time.Sleep(30 * time.Millisecond)
	if e.f.frameCount() != 0 {
		t.Fatal("a session was served for a mismatched id")
	}
	quiet(t, e)
}

func TestTerminalMissingSigningKeyOffersNothing(t *testing.T) {
	e := termHarness(t)
	e.rt.termSigningKey = func() (string, error) { return "", errors.New("no key") }
	e.start(t)
	time.Sleep(80 * time.Millisecond)
	if len(e.f.offers) != 0 {
		t.Fatal("offered without a signing key")
	}
	quiet(t, e)
}

func TestTerminalBadBrowserKeyClosesFailClosed(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	e.offered(t)
	e.f.mu.Lock()
	e.f.browserPub, e.f.state = base64.StdEncoding.EncodeToString([]byte("not a point")), "open"
	e.f.mu.Unlock()
	eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
	if r := e.f.closeReasons(); r[0] != "bad_key" {
		t.Fatalf("reasons %v", r)
	}
	quiet(t, e)
}

func TestTerminalScreenOnlyOnChange(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	time.Sleep(60 * time.Millisecond) // many pump ticks (5 ms) with an unchanged screen
	if n := b.screens(); n != 1 {
		t.Fatalf("%d screen frames for one unchanged screen", n)
	}
	e.z.setScreen(passwordScreen + "x")
	eventually(t, "second screen", func() bool { return b.screens() == 2 })
	quiet(t, e)
}

func TestFitScreenFrameCapsTheSealedFrame(t *testing.T) {
	// Escape bytes grow 6x in JSON; the cap is on the sealed frame, so whole lines are dropped.
	line := strings.Repeat("\x1b[31mred\x1b[0m ", 20)
	screen := strings.Repeat(line+"\n", 400)
	msg := fitScreenFrame(screen)
	if len(msg)+16 > termMaxScreen {
		t.Fatalf("frame %d bytes", len(msg)+16)
	}
	var m struct {
		T    string
		Rows int
		ANSI string
	}
	if err := json.Unmarshal(msg, &m); err != nil || m.T != "screen" || m.Rows == 0 || !strings.HasSuffix(m.ANSI, "red\x1b[0m ") {
		t.Fatalf("unexpected frame: %v %+v", err, m.T)
	}
	// One enormous line cannot break the cap either.
	if msg := fitScreenFrame(strings.Repeat("a", 100000)); len(msg)+16 > termMaxScreen {
		t.Fatal("single huge line broke the cap")
	}
}

func TestValidTermText(t *testing.T) {
	for s, want := range map[string]bool{
		"hunter2": true, "pässwörd ✓": true, "a b": true, "y": true, strings.Repeat("é", 256): true,
		"": false, strings.Repeat("é", 257): false, "a\tb": false, "a\x7fb": false, "a\u0085b": false,
		"a\x1bb": false, "a\nb": false, "bad\xffutf": false, "a b": false,
	} {
		if got := validTermText(s); got != want {
			t.Errorf("validTermText(%q) = %v, want %v", s, got, want)
		}
	}
}

// ---- ADR-059 review fixes (2026-12-11): screen guard, per-input checks, pid identity, caps ----

// slowWatch (call before e.start) keeps the screen pump and watchdog from acting during the test, so the
// per-input check is the only thing that can stop the typing.
func slowWatch() { termScreenEvery, termCheckEvery = time.Hour, time.Hour }

const claudeDialogScreen = "────────────────────────────────\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n Esc to cancel\n"

// A screen that is Claude's own chrome, or a dialog, at the moment of typing closes the session with
// nothing typed. Mutation check: delete guardLocked's screen verdict and every case here types.
func TestTerminalNeverTypesIntoClaudesOwnScreen(t *testing.T) {
	for name, screen := range map[string]string{
		"idle Claude prompt (command ended)": claudeFixture("│ ❯  │"),
		"Claude input holding text":          claudeFixture("│ ❯ half a prompt │"),
		"Claude dialog":                      claudeDialogScreen,
	} {
		t.Run(name, func(t *testing.T) {
			e := termHarness(t)
			slowWatch()
			e.start(t)
			b := e.open(t)
			e.z.setScreen(screen)
			b.send(`{"t":"text","s":"hunter2"}`)
			b.send(`{"t":"key","k":"Enter"}`)
			eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
			if r := e.f.closeReasons(); r[0] != "finished" {
				t.Fatalf("close reasons %v", r)
			}
			if p, k := runTyped(e.z); len(p) != 0 || len(k) != 0 {
				t.Fatalf("typed into Claude: %v %v", p, k)
			}
			if _, _, enters := e.z.typed(); enters != 1 { // only the run's own Enter
				t.Fatalf("enters = %d", enters)
			}
			quiet(t, e)
		})
	}
}

// The watchdog/pump alone (nothing typed) also closes as soon as Claude's input box shows.
func TestTerminalClosesAtOnceWhenClaudesPromptReturnsWithoutIdleWait(t *testing.T) {
	e := termHarness(t)
	runIdleFor = time.Hour // the 3 s run-finished rule must not be what closes it
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	e.z.setScreen(claudeFixture("│ ❯ draft │"))
	b.waitClosed("finished")
	quiet(t, e)
}

// A command's own prompt (even "Do you want to continue? [Y/n]") and Claude's bash-mode box stay typeable.
func TestTerminalCommandPromptsAndBashModeStayTypeable(t *testing.T) {
	rule := strings.Repeat("─", 50)
	for name, screen := range map[string]string{
		"password":      passwordScreen,
		"apt question":  "Reading package lists...\nDo you want to continue? [Y/n] ",
		"bash mode box": "● earlier\n" + rule + "\n!\u00a0 sudo true\n" + rule + "\n  ! for shell mode\n",
		"shell with ❯":  "me@host ❯ sudo true\n[sudo] password: ",
	} {
		if v := terminalScreenVerdict(screen); v != "" {
			t.Errorf("%s: verdict %q, want typeable", name, v)
		}
	}
	for name, screen := range map[string]string{
		"idle": claudeFixture("│ ❯  │"), "text": claudeFixture("│ ❯ x │"), "dialog": claudeDialogScreen,
	} {
		if v := terminalScreenVerdict(screen); v != "finished" {
			t.Errorf("%s: verdict %q, want finished", name, v)
		}
	}
}

// The screen changes in the MIDDLE of a batch: keys before the change are typed, none after.
func TestTerminalScreenIsCheckedBeforeEveryInputNotPerBatch(t *testing.T) {
	e := termHarness(t)
	slowWatch()
	e.start(t)
	b := e.open(t)
	// The fake flips the screen to Claude's idle prompt after the second keystroke.
	e.z.flipAfter(2, claudeFixture("│ ❯  │"))
	for i := 0; i < 6; i++ {
		b.send(`{"t":"key","k":"Left"}`)
	}
	eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
	if _, k := runTyped(e.z); len(k) != 2 {
		t.Fatalf("typed %d keys, want exactly 2 before the screen flipped", len(k))
	}
	quiet(t, e)
}

// The identity is re-checked before each keystroke of one batch (a pane swap mid-batch stops the rest).
func TestTerminalIdentityIsCheckedBeforeEveryInputNotPerBatch(t *testing.T) {
	e := termHarness(t)
	slowWatch()
	e.start(t)
	b := e.open(t)
	e.z.afterKeys(2, func() { e.swapped.Store(true) })
	for i := 0; i < 6; i++ {
		b.send(`{"t":"key","k":"Left"}`)
	}
	eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
	if r := e.f.closeReasons(); r[0] != "pane_changed" {
		t.Fatalf("reasons %v", r)
	}
	if _, k := runTyped(e.z); len(k) != 2 {
		t.Fatalf("typed %d keys, want 2", len(k))
	}
	quiet(t, e)
}

func TestTerminalBatchIsAtMost16(t *testing.T) {
	if termMaxBatch > 16 {
		t.Fatalf("termMaxBatch = %d", termMaxBatch)
	}
}

// PID reuse: the Claude pid died, or lives under a different start time, so the session closes.
func TestTerminalClosesWhenTheClaudePidIsReusedOrGone(t *testing.T) {
	for name, change := range map[string]func(e *termEnv){
		"pid gone":              func(e *termEnv) { e.alive.Store(false) },
		"pid reused, new start": func(e *termEnv) { e.started.Store(2000) },
	} {
		t.Run(name, func(t *testing.T) {
			e := termHarness(t)
			slowWatch()
			e.start(t)
			b := e.open(t)
			change(e)
			b.send(`{"t":"text","s":"secret"}`)
			eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
			if r := e.f.closeReasons(); r[0] != "pane_changed" {
				t.Fatalf("reasons %v", r)
			}
			if p, _ := runTyped(e.z); len(p) != 0 {
				t.Fatalf("typed %v", p)
			}
			quiet(t, e)
		})
	}
}

func TestProcStatStartTimeParsing(t *testing.T) {
	line := "123 (cl (aude) x) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 424242 20 21"
	if v, ok := parseProcStatStart(line); !ok || v != 424242 {
		t.Fatalf("start = %d, %v", v, ok)
	}
	if _, ok := parseProcStatStart("garbage"); ok {
		t.Fatal("garbage parsed")
	}
}

// No start time available (unsupported platform): the terminal is never offered.
func TestTerminalNotOfferedWithoutAProcessStartTime(t *testing.T) {
	e := termHarness(t)
	processStartTime = func(int) (uint64, bool) { return 0, false }
	e.start(t)
	time.Sleep(150 * time.Millisecond)
	if len(e.f.offers) != 0 {
		t.Fatal("offered without a process identity")
	}
	quiet(t, e)
}

// Offer only if the screen at the 5 s mark is not Claude's idle prompt.
func TestTerminalNotOfferedWhenClaudesPromptIsShowing(t *testing.T) {
	e := termHarness(t)
	e.z.setScreen(claudeFixture("│ ❯  │"))
	e.start(t)
	time.Sleep(200 * time.Millisecond)
	e.f.mu.Lock()
	n := len(e.f.offers)
	e.f.mu.Unlock()
	if n != 0 {
		t.Fatal("offered while Claude's idle prompt was showing")
	}
	quiet(t, e)
}

func TestTerminalCtrlDIsNotAKey(t *testing.T) {
	if _, ok := termKeys["Ctrl-d"]; ok {
		t.Fatal("Ctrl-d must not be allowed")
	}
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	b.send(`{"t":"key","k":"Ctrl-d"}`)
	b.send(`{"t":"key","k":"Left"}`)
	eventually(t, "Left typed", func() bool { _, k := runTyped(e.z); return len(k) == 1 })
	if _, k := runTyped(e.z); k[0] != "Left" {
		t.Fatalf("keys %v", k)
	}
	quiet(t, e)
}

func TestTerminalRateCap(t *testing.T) {
	e := termHarness(t)
	termRateWindow = time.Hour
	t.Cleanup(func() { termRateWindow = time.Second })
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	for i := 0; i < 40; i++ {
		b.send(`{"t":"key","k":"Left"}`)
	}
	eventually(t, "20 typed", func() bool { _, k := runTyped(e.z); return len(k) >= 20 })
	time.Sleep(100 * time.Millisecond)
	if _, k := runTyped(e.z); len(k) != 20 {
		t.Fatalf("typed %d keys, want exactly the 20/s cap", len(k))
	}
	quiet(t, e)
}

func TestTerminalTotalCapsCloseWithLimit(t *testing.T) {
	t.Run("input count", func(t *testing.T) {
		e := termHarness(t)
		termMaxInputs, termRateWindow = 5, time.Millisecond
		t.Cleanup(func() { termMaxInputs, termRateWindow = 2000, time.Second })
		e.start(t)
		b := e.open(t)
		b.waitScreen("password")
		for i := 0; i < 10; i++ {
			b.send(`{"t":"key","k":"Left"}`)
		}
		eventually(t, "limit", func() bool { r := e.f.closeReasons(); return len(r) > 0 })
		if r := e.f.closeReasons(); r[0] != "limit" {
			t.Fatalf("reasons %v", r)
		}
		if _, k := runTyped(e.z); len(k) > 5 {
			t.Fatalf("typed %d keys past the cap of 5", len(k))
		}
		quiet(t, e)
	})
	t.Run("text bytes", func(t *testing.T) {
		e := termHarness(t)
		termMaxTextBytes, termRateWindow = 10, time.Millisecond
		t.Cleanup(func() { termMaxTextBytes, termRateWindow = 50*1024, time.Second })
		e.start(t)
		b := e.open(t)
		b.waitScreen("password")
		b.send(`{"t":"text","s":"123456"}`)
		b.send(`{"t":"text","s":"123456"}`)
		eventually(t, "limit", func() bool { return len(e.f.closeReasons()) > 0 })
		if r := e.f.closeReasons(); r[0] != "limit" {
			t.Fatalf("reasons %v", r)
		}
		if p, _ := runTyped(e.z); len(p) != 1 {
			t.Fatalf("typed %v, want only the first", p)
		}
		quiet(t, e)
	})
}

// The relay cursor follows authenticated frames only: a forged frame claiming a huge seq must not make
// the daemon skip the owner's real inputs.
func TestTerminalCursorIgnoresUnauthenticatedSeq(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	e.f.mu.Lock()
	e.f.inputs = append(e.f.inputs, clicore.TerminalInput{Seq: 1 << 40, CT: base64.StdEncoding.EncodeToString(make([]byte, 40))})
	e.f.mu.Unlock()
	time.Sleep(30 * time.Millisecond)
	b.send(`{"t":"text","s":"real"}`)
	eventually(t, "real input typed", func() bool { p, _ := runTyped(e.z); return len(p) == 1 })
	quiet(t, e)
}

// ---- opt-in per machine (ADR-059 B policy, 2026-12-11) ----

func TestTerminalDisabledByDefaultOffersNothingAndTypesNothing(t *testing.T) {
	e := termHarness(t)
	e.enabled.Store(false)
	e.start(t)
	time.Sleep(150 * time.Millisecond)
	e.f.mu.Lock()
	n := len(e.f.offers)
	e.f.mu.Unlock()
	if n != 0 {
		t.Fatal("offered while owner terminals are off")
	}
	if p, k := runTyped(e.z); len(p) != 0 || len(k) != 0 {
		t.Fatalf("typed %v %v", p, k)
	}
	quiet(t, e)
}

// The real default reads the config: with nothing configured it is off, with `allow` it is on.
func TestTerminalConfigDefaultIsOff(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	if ownerTerminalEnabledInConfig() {
		t.Fatal("on by default")
	}
	on := true
	if err := clicore.SaveConfig(clicore.Config{Daemon: &clicore.DaemonConfig{OwnerTerminal: &on}}); err != nil {
		t.Fatal(err)
	}
	if !ownerTerminalEnabledInConfig() {
		t.Fatal("not on after the config enabled it")
	}
}

func TestTerminalAllowedOffersAndNotifiesAndRetitlesThePane(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	b.send(`{"t":"text","s":"x"}`)
	eventually(t, "typed", func() bool { p, _ := runTyped(e.z); return len(p) == 1 })
	eventually(t, "open notice", func() bool { return strings.Contains(e.notes.all(), "Owner terminal OPEN:") })
	if got := e.z.titleLog(); len(got) == 0 || got[0] != "[owner terminal open]" {
		t.Fatalf("titles %v", got)
	}
	b.send(`{"t":"close"}`)
	eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
	eventually(t, "close notice", func() bool { return strings.Contains(e.notes.all(), "Owner terminal closed (owner_closed)") })
	eventually(t, "title restored", func() bool { got := e.z.titleLog(); return len(got) == 2 && got[1] != "[owner terminal open]" })
	if out := e.logs.String(); strings.Contains(out, "x\n") && strings.Contains(out, "password for me") {
		t.Fatalf("log leaks content")
	}
	quiet(t, e)
}

// deny mid-session: closes with "disabled" and nothing more is typed, even inputs already queued.
func TestTerminalDenyMidSessionClosesDisabledAndTypesNothingMore(t *testing.T) {
	e := termHarness(t)
	slowWatch() // so the per-input check, not the watchdog, is what must stop the typing
	e.start(t)
	b := e.open(t)
	b.send(`{"t":"text","s":"before"}`)
	eventually(t, "typed before", func() bool { p, _ := runTyped(e.z); return len(p) == 1 })
	e.enabled.Store(false)
	b.send(`{"t":"text","s":"after"}`)
	b.send(`{"t":"key","k":"Enter"}`)
	eventually(t, "closed", func() bool { return len(e.f.closeReasons()) > 0 })
	if r := e.f.closeReasons(); r[0] != "disabled" {
		t.Fatalf("reasons %v", r)
	}
	if p, k := runTyped(e.z); len(p) != 1 || len(k) != 0 {
		t.Fatalf("typed after deny: %v %v", p, k)
	}
	if _, _, enters := e.z.typed(); enters != 1 {
		t.Fatalf("enters = %d", enters)
	}
	quiet(t, e)
}

// With the watchdog alone (nothing typed) the session still closes promptly.
func TestTerminalDenyClosesWithoutAnyInput(t *testing.T) {
	e := termHarness(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	e.enabled.Store(false)
	b.waitClosed("disabled")
	quiet(t, e)
}
