// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	clicore "github.com/share2us/cli-core"
)

// Receiver-side hop verification (ADR-041 §5). This is the check that matters.
//
// The server verifies a hop's signature before queuing it, which stops a forgery
// at the edge — but a compromised server could simply skip that check, or queue
// a hop it wrote itself. The only defence against a lying server is a check on
// the RECEIVING machine, against a key the server cannot change after the fact.
//
// So the daemon pins each sender's signing key the first time it sees a signed
// hop from that sender (trust on first use, like SSH's known_hosts), and from
// then on:
//
//   - every hop from that sender must be signed, and verify against the PINNED
//     key — never against the key the server delivers alongside it;
//   - a hop arriving with a different key is refused: the server is either lying
//     or has been told something it should not believe;
//   - an UNSIGNED hop from a pinned sender is refused, which is what stops a
//     compromised server downgrading by stripping signatures off;
//   - a nonce already seen from that sender is refused, so a validly signed hop
//     cannot be replayed at this machine and run twice.
//
// Pinning on first delivery rather than at approval is not weaker: at approval
// time the key would also come from the server. What makes trust-on-first-use
// safe is not when the pin is taken but that it can never change afterwards.

var (
	// ErrSenderKeyChanged is a hop whose delivered key differs from the pinned one.
	ErrSenderKeyChanged = errors.New("the sender's signing key does not match the one this machine pinned")
	// ErrUnsignedFromPinned is an unsigned hop from a sender that has signed before.
	ErrUnsignedFromPinned = errors.New("this sender signs its hops, but this one is unsigned")
	// ErrHopReplayed is a nonce this machine has already run from this sender.
	ErrHopReplayed = errors.New("this hop has already been delivered once")
	// ErrUnsignedHop is an unsigned hop from a sender never seen before. Every
	// hop is signed now (ADR-041 §5, phase 7.6); the server refuses unsigned ones,
	// so one arriving here was written or stripped by something that should not
	// be trusted.
	ErrUnsignedHop = errors.New("this hop is unsigned; every hop must be signed")
)

// seenNonceTTL bounds how long a nonce is remembered. The server refuses a hop
// older than its freshness window at submission and the queue holds a hop for a
// day at most, so a month is comfortably longer than any hop can legitimately
// take to arrive, and the file stays small.
const seenNonceTTL = 30 * 24 * time.Hour

// heldHopMaxAge bounds a held hop: a wait ends after injectHoldMax (24h), so a hand-back older than that is not one.
var heldHopMaxAge = 24 * time.Hour

type pinnedSender struct {
	SigningPublicKey string    `json:"signing_public_key"`
	PinnedAt         time.Time `json:"pinned_at"`
}

type senderStore struct {
	Version int                     `json:"version"`
	Pinned  map[string]pinnedSender `json:"pinned"`
	// Seen maps "sender|nonce" to when it was run.
	Seen map[string]time.Time `json:"seen"`
	// Held lists seen hops that were accepted but have not started yet: they wait on this machine (for a busy or
	// open window, or for a channel to take them). A restart loses that wait and the server hands them back; one
	// listed here is accepted once more instead of being refused as a replay. Started hops are never listed.
	Held map[string]heldHop `json:"held,omitempty"`
}

// heldHop is a waiting hop's entry: when it was parked, and the file it brought, already placed in the session's
// inbox (a LAN-staged file is gone after the first handling, so the hand-back reuses this one).
type heldHop struct {
	At      time.Time `json:"at"`                // when it was first held: kept across restarts and retries, so its age is the hop's whole wait
	Request string    `json:"request,omitempty"` // the request it was held under: only that request's hand-back is accepted
	File    string    `json:"file,omitempty"`
	FileSHA string    `json:"file_sha,omitempty"`
	Taken   bool      `json:"taken,omitempty"`   // its hand-back was accepted; not held again until it is parked again
	Started bool      `json:"started,omitempty"` // it started (or may have): a copy is a replay
	Paused  bool      `json:"paused,omitempty"`  // it waited on a paused session, a wait with no end: no 24h bound
}

// acceptable reports whether a copy of this hop may be taken back now: it waits here, unstarted, not yet taken back,
// and within the longest a wait can last.
func (h heldHop) acceptable(now time.Time) bool {
	return !h.Taken && !h.Started && !h.expired(now)
}

func (h heldHop) expired(now time.Time) bool { return !h.Paused && now.Sub(h.At) > heldHopMaxAge }

// UnmarshalJSON never fails: an entry it cannot read (an earlier format) is just not held, which is the safe
// direction (the hop is then refused as a replay), while a parse error would make the whole store unreadable and
// refuse every hop.
func (h *heldHop) UnmarshalJSON(b []byte) error {
	type plain heldHop
	var v plain
	if json.Unmarshal(b, &v) == nil && !v.At.IsZero() {
		*h = heldHop(v)
	}
	return nil
}

// SenderPins is the on-disk store of pinned sender keys and seen nonces. It is
// shared by concurrent inject handlers, so every read-modify-write holds mu.
type SenderPins struct {
	mu   sync.Mutex
	path string
}

// SenderPinsPath lives beside the bindings and enforced policies, outside any
// project, so an injected run cannot rewrite who this machine trusts.
func SenderPinsPath() (string, error) {
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "share2us", "agents", "pinned_senders.json"), nil
}

// NewSenderPins opens (lazily) the store at its default path.
func NewSenderPins() (*SenderPins, error) {
	p, err := SenderPinsPath()
	if err != nil {
		return nil, err
	}
	return &SenderPins{path: p}, nil
}

func (s *SenderPins) load() (senderStore, error) {
	st := senderStore{Version: 1, Pinned: map[string]pinnedSender{}, Seen: map[string]time.Time{}, Held: map[string]heldHop{}}
	raw, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	// A store we cannot parse must not silently become "nobody is pinned": that
	// would let every downgrade and key change through. Refuse to proceed.
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, err
	}
	if st.Pinned == nil {
		st.Pinned = map[string]pinnedSender{}
	}
	if st.Seen == nil {
		st.Seen = map[string]time.Time{}
	}
	if st.Held == nil {
		st.Held = map[string]heldHop{}
	}
	for k, h := range st.Held {
		if h.At.IsZero() {
			delete(st.Held, k) // unreadable entry (see heldHop.UnmarshalJSON)
		}
	}
	return st, nil
}

func (s *SenderPins) save(st senderStore, now time.Time) error {
	for k, at := range st.Seen {
		if now.Sub(at) > seenNonceTTL {
			delete(st.Seen, k)
		}
	}
	for k, h := range st.Held {
		if _, ok := st.Seen[k]; !ok || h.expired(now) {
			delete(st.Held, k) // its nonce aged out, or its wait would have expired: nothing to hand back any more
		}
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	out, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	// Write-then-rename, so a crash mid-write cannot leave a truncated store —
	// which load() would, correctly, refuse to trust.
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return renameReplace(tmp, s.path)
}

// VerifyDelivered decides whether a delivered hop may run on this machine. It
// returns nil to run it, or the reason it must not. On success it records the
// nonce (and, on a sender's first signed hop, pins its key), so calling it twice
// for the same hop refuses the second — which is the point.
//
// selfDeviceID is THIS device's session id: the target the sender signed for.
func (s *SenderPins) VerifyDelivered(req clicore.AgentRequest, selfDeviceID string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	st, err := s.load()
	if err != nil {
		return err
	}
	pin, pinned := st.Pinned[req.SenderDeviceID]

	if req.Signature == "" {
		if pinned {
			return ErrUnsignedFromPinned
		}
		return ErrUnsignedHop
	}

	key := pin.SigningPublicKey
	if !pinned {
		key = req.SenderSigningPublicKey
		if key == "" {
			return clicore.ErrHopSignature
		}
	} else if req.SenderSigningPublicKey != "" && req.SenderSigningPublicKey != pin.SigningPublicKey {
		return ErrSenderKeyChanged
	}

	issuedAt, err := time.Parse(time.RFC3339, req.IssuedAt)
	if err != nil {
		return clicore.ErrHopSignature
	}
	claims := clicore.HopClaims{
		SenderDeviceID:  req.SenderDeviceID,
		TargetDeviceID:  selfDeviceID,
		TargetSessionID: req.TargetSessionID,
		Tool:            req.Tool,
		SealedPrompt:    req.SealedPrompt,
		SealedFileKey:   req.SealedFileKey,
		GoalID:          req.GoalID,
		IssuedAt:        issuedAt,
		Nonce:           req.Nonce,
		ProjectID:       req.ProjectID,
		SenderAgentID:   req.SenderAgentID,
		TargetAgentID:   req.TargetAgentID,
	}
	// Signature only, not freshness: a hop can wait in the queue for hours while
	// this machine is off, and the server already refused anything stale at
	// submission. Replay is caught by the nonce below instead.
	if err := clicore.VerifyHop(claims, req.Signature, key); err != nil {
		return err
	}
	seenKey := req.SenderDeviceID + "|" + req.Nonce
	if _, dup := st.Seen[seenKey]; dup {
		h, held := st.Held[seenKey]
		if !held || !h.acceptable(now) || h.Request != req.ID {
			// Never held, already taken back, or held longer than its wait could last (cancelled or expired while
			// this machine was off): a copy is a replay.
			return ErrHopReplayed
		}
		// It waited here without starting when the daemon stopped, and the server handed it back: accept it this
		// once. It is not held again until the new daemon parks it again (MarkHeld), so a second copy is refused.
		h.Taken = true
		st.Held[seenKey] = h
	}

	st.Seen[seenKey] = now
	if !pinned {
		st.Pinned[req.SenderDeviceID] = pinnedSender{SigningPublicKey: key, PinnedAt: now}
	}
	return s.save(st, now)
}

// MarkHeld records that an accepted hop waits on this machine without having started, so the server may hand it back
// after a restart (VerifyDelivered then accepts it once more). Unsigned hops have no nonce and need nothing.
func (s *SenderPins) MarkHeld(req clicore.AgentRequest, now time.Time, file, fileSHA string, paused bool) error {
	return s.updateHeld(req, now, true, func(h *heldHop) {
		h.Request, h.File, h.FileSHA, h.Taken, h.Started, h.Paused = req.ID, file, fileSHA, false, false, paused
		// Its wait began when it was sent, as the hold loop counts it (requestDeadline), not when it reached here.
		if created, err := time.Parse(time.RFC3339, req.CreatedAt); err == nil && created.Before(h.At) {
			h.At = created
		}
	})
}

// HeldFile is where a held hop's file was placed and its digest (empty when none, or the hop cannot be taken back).
func (s *SenderPins) HeldFile(req clicore.AgentRequest) (path, sha string) {
	if req.Nonce == "" {
		return "", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.load()
	if err != nil {
		return "", ""
	}
	if h := st.Held[nonceKey(req)]; h.acceptable(time.Now()) && h.Request == req.ID {
		return h.File, h.FileSHA
	}
	return "", ""
}

func nonceKey(req clicore.AgentRequest) string {
	if req.Nonce == "" {
		return ""
	}
	return req.SenderDeviceID + "|" + req.Nonce
}

// MarkStarted records that a hop is about to start (be typed, delivered or run): from now on a copy is a replay. It
// must succeed before the hop starts; a hop still listed as held could otherwise run twice after a restart.
func (s *SenderPins) MarkStarted(req clicore.AgentRequest, now time.Time) error {
	return s.updateHeld(req, now, false, func(h *heldHop) { h.Started, h.Taken = true, false })
}

// MarkPaused records that a held hop waits on a paused session, so it keeps its held entry past the 24h bound.
func (s *SenderPins) MarkPaused(req clicore.AgentRequest, now time.Time) error {
	return s.updateHeld(req, now, false, func(h *heldHop) { h.Paused = true })
}

// updateHeld changes req's held entry with change and saves it when it changed. create makes the entry when there is
// none (parking); otherwise a hop with no entry is left alone (it is not held, so it is refused anyway).
func (s *SenderPins) updateHeld(req clicore.AgentRequest, now time.Time, create bool, change func(*heldHop)) error {
	if req.Nonce == "" {
		return nil
	}
	key := nonceKey(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.load()
	if err != nil {
		return err
	}
	if _, seen := st.Seen[key]; !seen {
		return nil // never accepted here (or aged out): nothing to mark
	}
	cur, was := st.Held[key]
	if !was && !create {
		return nil
	}
	next := cur
	if !was {
		next = heldHop{At: now}
	}
	change(&next)
	if was && next == cur {
		return nil
	}
	st.Held[key] = next
	return s.save(st, now)
}
