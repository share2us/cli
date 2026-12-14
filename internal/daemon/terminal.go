// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	clicore "github.com/share2us/cli-core"
)

// Interactive terminal for an owner-approved run (ADR-059 step 4; the contract is
// docs/decisions/ADR-059-terminal-protocol.md).
//
// While an approved command is still running the daemon OFFERS a terminal. If the owner opens it in the
// portal, the daemon derives session keys (ephemeral P-256 ECDH, see clicore.TerminalSession), sends the
// pane's screen as encrypted frames and types the owner's text and whitelisted keys into the one pane the
// run was typed into. The relay only ever sees ciphertext.
//
// This process is the ONLY place the exact keystrokes and screens exist. Nothing in this file may log
// text, keys, screens, ciphertext or key material; log lines carry the session id, counts and a reason word.
//
// ADR-059 B (policy decided by the owner): owner terminals are OPT-IN PER MACHINE, off by default
// (daemon.owner_terminal, `s2u agent terminal allow|deny|status`). The daemon offers, derives keys and types
// only while this machine's own config has it on, re-read before every offer, identity check and keystroke.
// On an enabled machine the browser key is still unauthenticated to the daemon (a compromised API could
// substitute it), so enabling is a trust decision; see the protocol doc.
//
// Fail closed, always:
//   - every input must authenticate under the session key, carry a strictly increasing seq, be small, and
//     parse to exactly one known message; anything else is dropped;
//   - the pane and the Claude process identity (pid alive, same start time) are re-resolved every
//     termCheckEvery and immediately before EVERY paste or key, together with a screen check: if Claude's
//     own input box or a Claude dialog is on screen the command is over and the session closes ("finished");
//   - the daemon enforces its own caps (rate, count, text bytes) whatever the server does;
//   - typing happens under the same mutex that close takes, so nothing is typed after close returns;
//   - the session ends on owner close, expiry (10 min after opening, 30 min offered), the run finishing
//     (Claude's idle prompt back for runIdleFor), a pane change, a relay failure and daemon shutdown.

const (
	termMaxScreen    = 32 * 1024 // bytes of sealed screen frame (the API cap on a frame)
	termMaxText      = 256       // characters of one text input
	termMaxInputCT   = 1024      // bytes of one sealed input (the API cap)
	termMaxBatch     = 16        // inputs applied from one poll (each is still checked on its own)
	termMaxBadFrames = 256       // frames that fail to authenticate before the relay is treated as hostile
	termMaxPollFail  = 5
	termMaxPostFail  = 5
)

var (
	termOfferAfter  = 5 * time.Second        // the run must still be going after this to offer
	termScreenEvery = 300 * time.Millisecond // at most one screen frame per interval, only on change
	termCheckEvery  = 2 * time.Second        // identity re-check cadence
	termOpenLife    = 10 * time.Minute       // a session lives this long after the owner opens it
	termOfferLife   = 30 * time.Minute       // an unopened offer lives this long
	termPollWait    = 25                     // long-poll seconds
	termPollRetry   = time.Second
	runIdleFor      = 3 * time.Second // Claude's idle prompt must be back this long to call the run finished

	// Daemon-side caps, independent of anything the server enforces (ADR-059 review, 2026-12-11).
	termMaxInputs    = 2000      // authenticated inputs per session, then close "limit"
	termMaxTextBytes = 50 * 1024 // bytes of typed text per session, then close "limit"
	termRatePerSec   = 20        // inputs per termRateWindow; extra ones are dropped, not typed
	termRateWindow   = time.Second
)

// termKeys is the whole set of keys a browser may press, mapped to the zellij send-keys names.
var termKeys = map[string]string{
	"Enter": "Enter", "Backspace": "Backspace", "Tab": "Tab", "Escape": "Esc",
	"Up": "Up", "Down": "Down", "Left": "Left", "Right": "Right",
	"Ctrl-c": "Ctrl c", // no Ctrl-d: it would end a shell or a Python REPL the owner did not mean to leave
}

// terminalClient is what the terminal needs of the API client.
type terminalClient interface {
	OfferTerminal(ctx context.Context, approvalID string, in clicore.TerminalOffer) (string, error)
	PollTerminal(ctx context.Context, sessionID string, after uint64, waitSeconds int) (clicore.TerminalPoll, error)
	PostTerminalFrame(ctx context.Context, sessionID string, seq uint64, ct string) error
	CloseTerminal(ctx context.Context, sessionID, reason string) error
}

// termSupervisor owns the terminal of ONE run: it offers, serves one session and ends with the run.
type termSupervisor struct {
	api        terminalClient
	z          zellijDriver
	pane       resolvedZellijPane
	approvalID string
	sessionID  string // the Claude session (for logs only)
	recheck    func(context.Context) error
	signingKey func() (string, error)
	project    string      // base name of the bound project, for local notices only
	enabled    func() bool // daemon.owner_terminal on THIS machine (opt-in, default off)
	notify     func(title, message string)
	life       context.Context

	// Terminal mode (ADR-059 redesign 2026-12-11): the pane is one the daemon CREATED for the run, not
	// Claude's. The Claude-chrome screen checks do not apply; the guard is pane identity (recheck), the
	// hard rule that the target is never the Claude pane (forbidden), and the run's exit.
	terminalMode bool
	forbidden    resolvedZellijPane // the Claude pane: never a target in terminal mode
	paneLost     atomic.Bool        // the run's pane stopped being provably ours: close "pane_changed"
	exitKnown    atomic.Bool        // the command has exited ("[exited N]"): nothing more is typed
	ended        atomic.Bool        // a session was closed (owner close, expiry, limit, error, ...)
	everOpened   atomic.Bool        // the owner opened a session at some point

	finishOnce sync.Once
	finished   chan struct{} // closed when the run is over
	done       chan struct{} // closed when the supervisor has fully stopped
	liveFlag   sync.Mutex
	opened     bool // an owner-opened session is currently live
}

func (rt *Runtime) lifeCtx() context.Context {
	if rt.life != nil {
		return rt.life
	}
	return context.Background()
}

// newTerminalSupervisor returns nil when this daemon cannot offer a terminal (no terminal-capable API
// client or no signing key); the run then behaves exactly as before.
func (rt *Runtime) newTerminalSupervisor(client AgentClient, z zellijDriver, pane resolvedZellijPane, approvalID, session, project string, recheck func(context.Context) error) *termSupervisor {
	api, ok := apiClient(client).(terminalClient)
	if !ok {
		return nil
	}
	signer := rt.termSigningKey
	if signer == nil {
		signer = defaultTerminalSigningKey
	}
	enabled := rt.ownerTerminalOn
	if enabled == nil {
		enabled = ownerTerminalEnabledInConfig
	}
	return &termSupervisor{
		api: api, z: z, pane: pane, approvalID: approvalID, sessionID: session, recheck: recheck,
		project: project, enabled: enabled, notify: rt.notify,
		signingKey: signer, life: rt.lifeCtx(),
		finished: make(chan struct{}), done: make(chan struct{}),
	}
}

// ownerTerminalEnabledInConfig reads daemon.owner_terminal from this machine's own config file, fresh on
// every call. An unreadable config counts as off (fail closed).
func ownerTerminalEnabledInConfig() bool {
	cfg, err := clicore.LoadConfig()
	return err == nil && cfg.DaemonSettings().OwnerTerminal
}

func defaultTerminalSigningKey() (string, error) {
	cred, err := clicore.LoadCredential()
	if err != nil {
		return "", err
	}
	if cred.DeviceSigningPrivateKey == "" {
		return "", errors.New("this device has no signing key (sign in again)")
	}
	return cred.DeviceSigningPrivateKey, nil
}

func (s *termSupervisor) start(rt *Runtime) {
	rt.termWG.Add(1)
	go func() {
		defer rt.termWG.Done()
		defer close(s.done)
		s.run()
	}()
}

// finish tells the supervisor the run is over; it closes any session and stops.
func (s *termSupervisor) finish() { s.finishOnce.Do(func() { close(s.finished) }) }

// wait blocks until the supervisor has closed everything (bounded: closing is network I/O).
func (s *termSupervisor) wait() {
	select {
	case <-s.done:
	case <-time.After(15 * time.Second):
	}
}

// live reports whether an owner-opened session is open right now (it keeps the run's watch going).
func (s *termSupervisor) live() bool {
	s.liveFlag.Lock()
	defer s.liveFlag.Unlock()
	return s.opened
}

func (s *termSupervisor) setLive(v bool) {
	s.liveFlag.Lock()
	s.opened = v
	s.liveFlag.Unlock()
}

func (s *termSupervisor) run() {
	if s.terminalMode {
		// The command runs in its own pane from the start: offer at once, no wait.
		select {
		case <-s.finished:
			return
		case <-s.life.Done():
			return
		default:
		}
	} else {
		select {
		case <-s.finished:
			return // the run ended within the offer delay: nothing to offer
		case <-s.life.Done():
			return
		case <-time.After(termOfferAfter):
		}
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(s.life))
	defer cancel()
	// Opt-in per machine (ADR-059): no offer, no keys, nothing typed unless the owner enabled it here.
	if !s.enabled() {
		return
	}
	if err := s.recheck(ctx); err != nil {
		return
	}
	// Offer only while something other than Claude is on the screen (a command still running or waiting).
	// Claude's idle prompt means the run is over; offering then would aim the owner at Claude's prompt.
	if screen, err := s.z.Dump(ctx, s.pane.Session, s.pane.Pane); err != nil || s.screenVerdict(screen) != "" {
		return
	}
	priv, err := s.signingKey()
	if err != nil {
		log.Printf("terminal %s: not offered: %v", s.approvalID, err)
		return
	}
	keys, err := clicore.NewTerminalKeyPair()
	if err != nil {
		return
	}
	sid, err := newTerminalSessionID()
	if err != nil {
		return
	}
	sig, err := clicore.SignTerminalOffer(sid, keys.PublicKey(), priv)
	if err != nil {
		log.Printf("terminal %s: not offered: signing failed", s.approvalID)
		return
	}
	got, err := s.api.OfferTerminal(ctx, s.approvalID, clicore.TerminalOffer{
		SessionID: sid, DaemonPub: base64.StdEncoding.EncodeToString(keys.PublicKey()), Signature: sig,
	})
	if err != nil {
		// terminal_not_in_plan (entitlement off), 409 (one already open) and the like: no terminal.
		log.Printf("terminal %s: not offered: %v", s.approvalID, err)
		return
	}
	if got != sid {
		log.Printf("terminal %s: the API stored a different session id; not using it", s.approvalID)
		_ = s.api.CloseTerminal(ctx, got, "id_mismatch")
		return
	}
	log.Printf("terminal %s: offered session %s", s.approvalID, sid)
	t := &termSession{sup: s, id: sid, keys: keys, offeredAt: time.Now()}
	t.serve(ctx, cancel)
}

// screenVerdict is "" when the pane may take input, else "finished". Inline mode: Claude's own chrome
// means the command is over. Terminal mode: the screen is the command's own, whatever it shows; the
// run's end is the exit marker, tracked by exitKnown: guardLocked refuses input once it is set, and the
// run's watcher closes the session "finished" after a short grace so the owner can read the result.
func (s *termSupervisor) screenVerdict(screen string) string {
	if s.terminalMode {
		return ""
	}
	return terminalScreenVerdict(screen)
}

// paneForbidden: in terminal mode the target must never be the Claude pane (or empty). Checked before
// every input, on top of the identity recheck, so a recheck that wrongly passed still cannot type there.
func (s *termSupervisor) paneForbidden() bool {
	if !s.terminalMode {
		return false
	}
	return s.pane.Pane == "" || s.pane.Session == "" || (s.pane.Session == s.forbidden.Session && s.pane.Pane == s.forbidden.Pane)
}

func newTerminalSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// termSession is one offered/open session. mu guards closed, sess and every keystroke: close takes it,
// so once closeWith returns nothing is typed.
type termSession struct {
	pump      sync.WaitGroup // the screen pump: serve waits for it so nothing outlives the session
	sup       *termSupervisor
	id        string
	keys      *clicore.TerminalKeyPair
	offeredAt time.Time

	mu       sync.Mutex
	sess     *clicore.TerminalSession
	openedAt time.Time
	closed   bool
	cancel   context.CancelFunc
	// Input accounting (all under mu). The poll cursor is NOT kept here: it is sess.LastReceived(), which
	// only moves for frames that authenticated, never for a seq the (untrusted) relay merely claims.
	nInputs   int
	textBytes int
	recent    []time.Time
	badFrames int
	announced bool   // the open notice was shown
	prevTitle string // pane title to restore
}

func (t *termSession) cursorOf() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sess == nil {
		return 0
	}
	return t.sess.LastReceived()
}

func (t *termSession) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// closeWith ends the session once. Under mu it seals a final "closed" frame (when a browser key was
// derived and the owner did not close it themselves), marks it closed and shuts the crypto session, so no
// later input is typed or opened. Network calls happen after, bounded and uncancellable by shutdown.
func (t *termSession) closeWith(reason string) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	var seq uint64
	var ct []byte
	if t.sess != nil && reason != "owner_closed" {
		msg, _ := json.Marshal(map[string]string{"t": "closed", "reason": reason})
		if s, c, err := t.sess.Seal(msg); err == nil {
			seq, ct = s, c
		}
	}
	if t.sess != nil {
		t.sess.Close()
	}
	t.closed = true
	t.mu.Unlock()
	t.sup.ended.Store(true)
	t.sup.setLive(false)
	t.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if ct != nil {
		_ = t.sup.api.PostTerminalFrame(ctx, t.id, seq, base64.StdEncoding.EncodeToString(ct))
	}
	_ = t.sup.api.CloseTerminal(ctx, t.id, reason)
	log.Printf("terminal %s: closed (%s)", t.id, reason)
	t.announceClose(reason)
}

// paneRenamer is implemented by a zellij driver that can retitle a pane (best effort, optional).
type paneRenamer interface {
	RenamePane(ctx context.Context, session, pane, name string) error
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// announceOpen tells the person at this machine, locally, that an owner terminal is open: a notification
// and (best effort, never fatal) a pane title. Ids only; never content.
func (t *termSession) announceOpen(ctx context.Context) {
	t.mu.Lock()
	t.announced = true
	t.mu.Unlock()
	if t.sup.notify != nil {
		t.sup.notify("Share2Us", fmt.Sprintf("Owner terminal OPEN: %s, session %s", t.sup.project, shortID(t.id)))
	}
	if r, ok := t.sup.z.(paneRenamer); ok {
		pane := t.sup.pane
		if infos, err := t.sup.z.Panes(ctx, pane.Session); err == nil {
			for _, p := range infos {
				if !p.Plugin && p.paneID() == pane.Pane {
					t.mu.Lock()
					t.prevTitle = p.Title
					t.mu.Unlock()
				}
			}
		}
		_ = r.RenamePane(ctx, pane.Session, pane.Pane, "[owner terminal open]")
	}
}

func (t *termSession) announceClose(reason string) {
	t.mu.Lock()
	announced, prev := t.announced, t.prevTitle
	t.mu.Unlock()
	if !announced {
		return // never opened: nothing was shown
	}
	if r, ok := t.sup.z.(paneRenamer); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pane := t.sup.pane
		_ = r.RenamePane(ctx, pane.Session, pane.Pane, prev)
	}
	if t.sup.notify != nil {
		t.sup.notify("Share2Us", fmt.Sprintf("Owner terminal closed (%s): %s, session %s", reason, t.sup.project, shortID(t.id)))
	}
}

// serve runs the poll loop in this goroutine and the watchdog and screen pump beside it. It returns when
// the session is closed.
func (t *termSession) serve(ctx context.Context, cancel context.CancelFunc) {
	t.mu.Lock()
	t.cancel = cancel
	t.mu.Unlock()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); t.watchdog(ctx) }()
	t.pollLoop(ctx)
	t.closeWith("error") // no-op when something already closed it with a real reason
	wg.Wait()
	t.pump.Wait()
}

func (t *termSession) watchdog(ctx context.Context) {
	tick := time.NewTicker(termCheckEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.sup.finished:
			if t.sup.paneLost.Load() {
				t.closeWith("pane_changed")
				return
			}
			t.closeWith("finished")
			return
		case <-t.sup.life.Done():
			t.closeWith("daemon_shutdown")
			return
		case <-tick.C:
		}
		if !t.sup.enabled() {
			t.closeWith("disabled")
			return
		}
		t.mu.Lock()
		opened, openedAt := t.sess != nil, t.openedAt
		t.mu.Unlock()
		switch {
		case opened && time.Since(openedAt) >= termOpenLife:
			t.closeWith("expired")
			return
		case !opened && time.Since(t.offeredAt) >= termOfferLife:
			t.closeWith("offer_expired")
			return
		}
		if err := t.sup.recheck(ctx); err != nil {
			t.closeWith("pane_changed")
			return
		}
		pane := t.sup.pane
		if t.sup.paneForbidden() {
			t.closeWith("pane_changed")
			return
		}
		if screen, err := t.sup.z.Dump(ctx, pane.Session, pane.Pane); err == nil && t.sup.screenVerdict(screen) != "" {
			t.closeWith("finished") // also covers an unopened offer
			return
		}
	}
}

func (t *termSession) pollLoop(ctx context.Context) {
	fails := 0
	for ctx.Err() == nil && !t.isClosed() {
		t.mu.Lock()
		var cursor uint64
		if t.sess != nil {
			cursor = t.sess.LastReceived()
		}
		t.mu.Unlock()
		pctx, pcancel := context.WithTimeout(ctx, time.Duration(termPollWait+10)*time.Second)
		st, err := t.sup.api.PollTerminal(pctx, t.id, cursor, termPollWait)
		pcancel()
		if ctx.Err() != nil || t.isClosed() {
			return
		}
		if err != nil {
			fails++
			if fails >= termMaxPollFail {
				t.closeWith("relay_error")
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(termPollRetry):
			}
			continue
		}
		fails = 0
		if st.State == "closed" {
			t.closeWith("owner_closed") // nothing in this poll is applied
			return
		}
		if st.State != "open" {
			continue // still offered: inputs are not read before the owner has opened it
		}
		if !t.sup.enabled() {
			t.closeWith("disabled") // no key is derived and nothing in this poll is applied
			return
		}
		if !t.ensureSession(ctx, st.BrowserPub) {
			return
		}
		t.applyBatch(ctx, st.Inputs)
		if len(st.Inputs) > 0 && t.cursorOf() == cursor {
			// Nothing authenticated, so the cursor stood still and the relay would hand the same
			// frames straight back: wait instead of spinning.
			select {
			case <-ctx.Done():
				return
			case <-time.After(termPollRetry):
			}
		}
	}
}

// ensureSession derives the session keys the first time the owner's key shows up. false means close.
func (t *termSession) ensureSession(ctx context.Context, browserPub string) bool {
	t.mu.Lock()
	have := t.sess != nil
	t.mu.Unlock()
	if have {
		return true // the browser key is fixed at the first poll that carried it
	}
	raw, err := base64.StdEncoding.DecodeString(browserPub)
	if err != nil || len(raw) != 65 {
		if browserPub == "" {
			return true // open but the key is not here yet: wait
		}
		t.closeWith("bad_key")
		return false
	}
	sess, err := clicore.NewTerminalSession(t.id, clicore.TerminalRoleDaemon, t.keys, raw)
	if err != nil {
		t.closeWith("bad_key")
		return false
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return false
	}
	t.sess = sess
	t.openedAt = time.Now()
	t.mu.Unlock()
	t.sup.setLive(true)
	t.sup.everOpened.Store(true)
	log.Printf("terminal %s: opened by the owner", t.id)
	t.announceOpen(ctx)
	t.pump.Add(1)
	go func() { defer t.pump.Done(); t.screenPump(ctx) }()
	return true
}

type termInput struct {
	T string  `json:"t"`
	S *string `json:"s,omitempty"`
	K *string `json:"k,omitempty"`
}

// applyBatch opens, validates and types one poll's inputs (at most termMaxBatch). The pane/process
// identity and the screen are checked again immediately before EVERY keystroke inside applyOne, so a
// swap or a finished command cannot slip through while a batch is being typed.
func (t *termSession) applyBatch(ctx context.Context, inputs []clicore.TerminalInput) {
	if len(inputs) == 0 {
		return
	}
	sort.Slice(inputs, func(i, j int) bool { return inputs[i].Seq < inputs[j].Seq })
	if len(inputs) > termMaxBatch {
		inputs = inputs[:termMaxBatch] // the rest stay behind the cursor and come back next poll
	}
	dropped := 0
	for _, in := range inputs {
		reason, ok := t.applyOne(ctx, in)
		if !ok {
			dropped++
		}
		if reason != "" {
			t.closeWith(reason)
			return
		}
	}
	if dropped > 0 {
		log.Printf("terminal %s: dropped %d input(s)", t.id, dropped)
	}
	t.mu.Lock()
	bad := t.badFrames
	t.mu.Unlock()
	if bad > termMaxBadFrames {
		t.closeWith("relay_error")
	}
}

// guardLocked is called with mu held, immediately before a Paste or Key. It returns "" when typing is
// allowed, else the reason to close the session. It re-resolves the pane and Claude process identity and
// reads the screen: if Claude's own input box (idle, with text, busy) or one of its dialogs is showing,
// the command is over and whatever the owner types would land in Claude's prompt, so the session closes.
func (t *termSession) guardLocked(ctx context.Context) string {
	if !t.sup.enabled() {
		return "disabled"
	}
	if t.sup.paneForbidden() {
		return "pane_changed"
	}
	if t.sup.exitKnown.Load() {
		return "finished"
	}
	if err := t.sup.recheck(ctx); err != nil {
		return "pane_changed"
	}
	pane := t.sup.pane
	screen, err := t.sup.z.Dump(ctx, pane.Session, pane.Pane)
	if err != nil {
		return "screen_unreadable" // cannot see what we would type into: fail closed
	}
	return t.sup.screenVerdict(screen)
}

// terminalScreenVerdict is "" when the screen is NOT Claude's own chrome (a command waiting for input, or
// Claude's bash-mode box with its "! for shell mode" footer), else "finished". Claude's normal "❯" input
// box (empty or holding text) means the command is over; so does a Claude dialog, which is a boxed block
// between horizontal rules. A bare "Do you want to continue? [Y/n]" from a command has no rules and is
// still the command's own question, so it stays typeable.
func terminalScreenVerdict(screen string) string {
	if claudeUIReady(screen) {
		return "finished"
	}
	if parseClaudeScreen(screen).Dialog {
		lines := strings.Split(ansiSequence.ReplaceAllString(screen, ""), "\n")
		for i := len(lines) - 1; i >= 0 && i >= len(lines)-15; i-- {
			if claudeHorizontalRule(lines[i]) {
				return "finished"
			}
		}
	}
	return ""
}

// applyOne handles one frame. ok=false means it was dropped; a non-empty reason means close the session
// with it. Typing happens under mu with the closed check, so a close that has returned is never followed
// by a keystroke.
func (t *termSession) applyOne(ctx context.Context, in clicore.TerminalInput) (closeReason string, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.sess == nil {
		return "", false
	}
	if len(in.CT) > base64.StdEncoding.EncodedLen(termMaxInputCT) {
		t.badFrames++
		return "", false
	}
	ct, err := base64.StdEncoding.DecodeString(in.CT)
	if err != nil || len(ct) > termMaxInputCT {
		t.badFrames++
		return "", false
	}
	pt, err := t.sess.Open(in.Seq, ct)
	if err != nil {
		t.badFrames++
		return "", false // replay, wrong key/direction/session, tampered, oversize
	}
	var msg termInput
	dec := json.NewDecoder(strings.NewReader(string(pt)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&msg); err != nil || dec.More() {
		return "", false
	}
	pane := t.sup.pane
	switch {
	case msg.T == "close" && msg.S == nil && msg.K == nil:
		return "owner_closed", true
	case msg.T == "text" && msg.S != nil && msg.K == nil:
		if !validTermText(*msg.S) {
			return "", false
		}
		if admit, r := t.admitLocked(len(*msg.S)); !admit {
			return r, false
		}
		if r := t.guardLocked(ctx); r != "" {
			return r, false
		}
		return "", t.sup.z.Paste(ctx, pane.Session, pane.Pane, *msg.S) == nil
	case msg.T == "key" && msg.K != nil && msg.S == nil:
		name, allowed := termKeys[*msg.K]
		if !allowed {
			return "", false
		}
		if admit, r := t.admitLocked(0); !admit {
			return r, false
		}
		if r := t.guardLocked(ctx); r != "" {
			return r, false
		}
		if name == "Enter" {
			return "", t.sup.z.Enter(ctx, pane.Session, pane.Pane) == nil
		}
		return "", t.sup.z.Key(ctx, pane.Session, pane.Pane, name) == nil
	}
	return "", false
}

// admitLocked applies the daemon's own caps to one authenticated input about to be typed. admit=false
// with reason "limit" means the session's total budget is spent (close it); admit=false with no reason
// means it came too fast and is dropped.
func (t *termSession) admitLocked(textBytes int) (admit bool, reason string) {
	if t.nInputs >= termMaxInputs || t.textBytes+textBytes > termMaxTextBytes {
		return false, "limit"
	}
	now := time.Now()
	keep := t.recent[:0]
	for _, at := range t.recent {
		if now.Sub(at) < termRateWindow {
			keep = append(keep, at)
		}
	}
	t.recent = keep
	if len(t.recent) >= termRatePerSec {
		return false, ""
	}
	t.recent = append(t.recent, now)
	t.nInputs++
	t.textBytes += textBytes
	return true, ""
}

// validTermText: 1-256 printable characters. Format characters (Unicode Cf: bidi overrides, zero-width
// space/joiners, U+FEFF, soft hyphen) are refused so nothing invisible lands in a password or command.
// Control characters (including ESC, which could end a
// bracketed paste early, CR and LF; Enter is a key), line/paragraph separators and invalid UTF-8 are refused.
func validTermText(s string) bool {
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > termMaxText {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == ' ' || r == ' ' || r == utf8.RuneError {
			return false
		}
	}
	return true
}

// screenPump sends the pane's screen, only when it changed and at most every termScreenEvery.
func (t *termSession) screenPump(ctx context.Context) {
	tick := time.NewTicker(termScreenEvery)
	defer tick.Stop()
	last, fails := "", 0
	first := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if t.isClosed() {
			return
		}
		pane := t.sup.pane
		screen, err := t.sup.z.Dump(ctx, pane.Session, pane.Pane)
		if err != nil {
			fails++
			if fails >= termMaxPostFail {
				t.closeWith("screen_unreadable")
				return
			}
			continue
		}
		if t.sup.screenVerdict(screen) != "" {
			t.closeWith("finished") // Claude's own prompt or a dialog is showing: the command is over
			return
		}
		if !first && screen == last {
			continue
		}
		msg := fitScreenFrame(screen)
		t.mu.Lock()
		if t.closed || t.sess == nil {
			t.mu.Unlock()
			return
		}
		seq, ct, serr := t.sess.Seal(msg)
		t.mu.Unlock()
		if serr != nil {
			return
		}
		if err := t.sup.api.PostTerminalFrame(ctx, t.id, seq, base64.StdEncoding.EncodeToString(ct)); err != nil {
			if ctx.Err() != nil {
				return
			}
			fails++
			if fails >= termMaxPostFail {
				t.closeWith("relay_error")
				return
			}
			last, first = "", true // resend the current screen on the next tick
			continue
		}
		fails, first, last = 0, false, screen
	}
}

// fitScreenFrame renders the screen message, dropping the oldest lines until the sealed frame (JSON plus
// the 16-byte tag) fits the 32 KB cap. Whole lines go, never half an escape sequence.
func fitScreenFrame(screen string) []byte {
	lines := strings.Split(strings.TrimRight(screen, "\n"), "\n")
	for {
		ansi := strings.Join(lines, "\n")
		rows, cols := len(lines), 0
		for _, l := range lines {
			if w := utf8.RuneCountInString(ansiSequence.ReplaceAllString(l, "")); w > cols {
				cols = w
			}
		}
		msg, _ := json.Marshal(struct {
			T    string `json:"t"`
			Cols int    `json:"cols"`
			Rows int    `json:"rows"`
			ANSI string `json:"ansi"`
		}{"screen", cols, rows, ansi})
		if len(msg)+16 <= termMaxScreen || len(lines) <= 1 {
			if len(msg)+16 > termMaxScreen { // one enormous line: send an empty screen rather than break the cap
				msg, _ = json.Marshal(map[string]any{"t": "screen", "cols": 0, "rows": 0, "ansi": ""})
			}
			return msg
		}
		lines = lines[1:]
	}
}
