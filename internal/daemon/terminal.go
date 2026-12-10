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
// Fail closed, always:
//   - every input must authenticate under the session key, carry a strictly increasing seq, be small, and
//     parse to exactly one known message; anything else is dropped;
//   - the pane and the Claude process identity are re-resolved every termCheckEvery and before every input
//     batch; any mismatch closes the session and nothing more is typed;
//   - typing happens under the same mutex that close takes, so nothing is typed after close returns;
//   - the session ends on owner close, expiry (10 min after opening, 30 min offered), the run finishing
//     (Claude's idle prompt back for runIdleFor), a pane change, a relay failure and daemon shutdown.

const (
	termMaxScreen   = 32 * 1024 // bytes of sealed screen frame (the API cap on a frame)
	termMaxText     = 256       // characters of one text input
	termMaxInputCT  = 1024      // bytes of one sealed input (the API cap)
	termMaxBatch    = 64        // inputs applied from one poll
	termMaxPollFail = 5
	termMaxPostFail = 5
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
)

// termKeys is the whole set of keys a browser may press, mapped to the zellij send-keys names.
var termKeys = map[string]string{
	"Enter": "Enter", "Backspace": "Backspace", "Tab": "Tab", "Escape": "Esc",
	"Up": "Up", "Down": "Down", "Left": "Left", "Right": "Right",
	"Ctrl-c": "Ctrl c", "Ctrl-d": "Ctrl d",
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
	life       context.Context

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
func (rt *Runtime) newTerminalSupervisor(client AgentClient, z zellijDriver, pane resolvedZellijPane, approvalID, session string, recheck func(context.Context) error) *termSupervisor {
	api, ok := apiClient(client).(terminalClient)
	if !ok {
		return nil
	}
	signer := rt.termSigningKey
	if signer == nil {
		signer = defaultTerminalSigningKey
	}
	return &termSupervisor{
		api: api, z: z, pane: pane, approvalID: approvalID, sessionID: session, recheck: recheck,
		signingKey: signer, life: rt.lifeCtx(),
		finished: make(chan struct{}), done: make(chan struct{}),
	}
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
	select {
	case <-s.finished:
		return // the run ended within the offer delay: nothing to offer
	case <-s.life.Done():
		return
	case <-time.After(termOfferAfter):
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(s.life))
	defer cancel()
	if err := s.recheck(ctx); err != nil {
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
	sup       *termSupervisor
	id        string
	keys      *clicore.TerminalKeyPair
	offeredAt time.Time

	mu       sync.Mutex
	sess     *clicore.TerminalSession
	openedAt time.Time
	closed   bool
	cancel   context.CancelFunc
	cursor   uint64 // highest relayed input seq seen (poll cursor only; acceptance is clicore's rule)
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
	t.sup.setLive(false)
	t.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if ct != nil {
		_ = t.sup.api.PostTerminalFrame(ctx, t.id, seq, base64.StdEncoding.EncodeToString(ct))
	}
	_ = t.sup.api.CloseTerminal(ctx, t.id, reason)
	log.Printf("terminal %s: closed (%s)", t.id, reason)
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
}

func (t *termSession) watchdog(ctx context.Context) {
	tick := time.NewTicker(termCheckEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.sup.finished:
			t.closeWith("finished")
			return
		case <-t.sup.life.Done():
			t.closeWith("daemon_shutdown")
			return
		case <-tick.C:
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
	}
}

func (t *termSession) pollLoop(ctx context.Context) {
	fails := 0
	for ctx.Err() == nil && !t.isClosed() {
		t.mu.Lock()
		cursor := t.cursor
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
		if !t.ensureSession(ctx, st.BrowserPub) {
			return
		}
		t.applyBatch(ctx, st.Inputs)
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
	log.Printf("terminal %s: opened by the owner", t.id)
	go t.screenPump(ctx)
	return true
}

type termInput struct {
	T string  `json:"t"`
	S *string `json:"s,omitempty"`
	K *string `json:"k,omitempty"`
}

// applyBatch opens, validates and types one poll's inputs. Identity is re-checked first; a mismatch
// closes the session before anything is typed.
func (t *termSession) applyBatch(ctx context.Context, inputs []clicore.TerminalInput) {
	if len(inputs) == 0 {
		return
	}
	sort.Slice(inputs, func(i, j int) bool { return inputs[i].Seq < inputs[j].Seq })
	if len(inputs) > termMaxBatch {
		inputs = inputs[:termMaxBatch]
	}
	t.mu.Lock()
	for _, in := range inputs {
		if in.Seq > t.cursor {
			t.cursor = in.Seq
		}
	}
	t.mu.Unlock()
	if err := t.sup.recheck(ctx); err != nil {
		t.closeWith("pane_changed")
		return
	}
	dropped := 0
	for _, in := range inputs {
		closeNow, ok := t.applyOne(ctx, in)
		if !ok {
			dropped++
		}
		if closeNow {
			t.closeWith("owner_closed")
			return
		}
	}
	if dropped > 0 {
		log.Printf("terminal %s: dropped %d input(s)", t.id, dropped)
	}
}

// applyOne handles one frame. ok=false means it was dropped. Typing happens under mu with the closed
// check, so a close that has returned is never followed by a keystroke.
func (t *termSession) applyOne(ctx context.Context, in clicore.TerminalInput) (closeNow, ok bool) {
	if len(in.CT) > base64.StdEncoding.EncodedLen(termMaxInputCT) {
		return false, false
	}
	ct, err := base64.StdEncoding.DecodeString(in.CT)
	if err != nil || len(ct) > termMaxInputCT {
		return false, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.sess == nil {
		return false, false
	}
	pt, err := t.sess.Open(in.Seq, ct)
	if err != nil {
		return false, false // replay, wrong key/direction/session, tampered, oversize
	}
	var msg termInput
	dec := json.NewDecoder(strings.NewReader(string(pt)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&msg); err != nil || dec.More() {
		return false, false
	}
	pane := t.sup.pane
	switch {
	case msg.T == "close" && msg.S == nil && msg.K == nil:
		return true, true
	case msg.T == "text" && msg.S != nil && msg.K == nil:
		if !validTermText(*msg.S) {
			return false, false
		}
		return false, t.sup.z.Paste(ctx, pane.Session, pane.Pane, *msg.S) == nil
	case msg.T == "key" && msg.K != nil && msg.S == nil:
		name, allowed := termKeys[*msg.K]
		if !allowed {
			return false, false
		}
		if name == "Enter" {
			return false, t.sup.z.Enter(ctx, pane.Session, pane.Pane) == nil
		}
		return false, t.sup.z.Key(ctx, pane.Session, pane.Pane, name) == nil
	}
	return false, false
}

// validTermText: 1-256 printable characters. Control characters (including ESC, which could end a
// bracketed paste early, CR and LF; Enter is a key), line/paragraph separators and invalid UTF-8 are refused.
func validTermText(s string) bool {
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > termMaxText {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == ' ' || r == ' ' || r == utf8.RuneError {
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
