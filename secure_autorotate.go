package main

// Automatic Secure ShareNet key rotation by the background daemon (ADR-051, decision 9.60).
// When a member leaves, the server asks for a new key epoch and refuses posts until someone
// who holds the current key rotates. This is the daemon's side of that: on a device whose
// account can rotate and holds the key, do it with nobody at the keyboard.
//
// The safety rules are enforced here and in clicore.SecureNet (Unattended mode):
//   - only owner, manager and contributor accounts rotate; a viewer never does;
//   - a key this device has not reviewed (never seen, or changed) is never accepted: the
//     rotation is skipped, the user is told once, and it waits for `s2u keys sync` or a
//     review in the portal;
//   - a device without the current epoch key does nothing (another member's device will);
//   - a race with another device (HTTP 409) re-reads the state and backs off, never loops;
//   - nothing here logs key material, only sharenet names, account ids and counts.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	clicore "github.com/share2us/cli-core"
)

type rotateOutcome string

const (
	outcomeNotDue        rotateOutcome = "not due"
	outcomeDisabled      rotateOutcome = "auto-rotation off"
	outcomeSkipRole      rotateOutcome = "role cannot rotate"
	outcomeSkipBackoff   rotateOutcome = "backing off"
	outcomeSkipNoKey     rotateOutcome = "no current key here"
	outcomeSkipUntrusted rotateOutcome = "unreviewed member key"
	outcomeRaced         rotateOutcome = "another device rotated"
	outcomeRotated       rotateOutcome = "rotated"
	outcomeFailed        rotateOutcome = "failed"
)

const (
	rotateBackoffBase      = 5 * time.Minute
	rotateBackoffMax       = time.Hour
	rotateBackoffNoKey     = time.Hour
	rotateBackoffUntrusted = 15 * time.Minute
)

// rotateBackend is the slice of the key machinery the decision logic needs; the daemon
// uses the real client and SecureNet, the tests a fake.
type rotateBackend interface {
	ListSharenets(ctx context.Context) ([]clicore.SharenetSummary, error)
	SecureState(ctx context.Context, sharenetID string) (clicore.SecureState, error)
	Rotate(ctx context.Context, sharenetID string, restart bool) (int, error)
	HandOver(ctx context.Context, sharenetID string) (int, []error, error)
}

type realRotateBackend struct{ sn *clicore.SecureNet }

func (b realRotateBackend) ListSharenets(ctx context.Context) ([]clicore.SharenetSummary, error) {
	return b.sn.Keys.Client.ListSharenets(ctx)
}
func (b realRotateBackend) SecureState(ctx context.Context, id string) (clicore.SecureState, error) {
	return b.sn.Keys.Client.SecureState(ctx, id)
}
func (b realRotateBackend) Rotate(ctx context.Context, id string, restart bool) (int, error) {
	return b.sn.Rotate(ctx, id, restart)
}
func (b realRotateBackend) HandOver(ctx context.Context, id string) (int, []error, error) {
	return b.sn.HandOver(ctx, id)
}

// rotateTrack is what the daemon remembers per sharenet between ticks: when it may try
// again, how many tries failed, and what it last said (so a repeating condition logs once).
type rotateTrack struct {
	nextTry time.Time
	fails   int
	last    rotateOutcome
	lastKey string
	// told holds the accounts whose unreviewed key the user has already been told about,
	// from either the rotation or the hand-over path, so one member produces one log line
	// and one notification until the condition clears (rotated, or nothing is blocked).
	told map[string]bool
}

// tellOnce reports true the first time an account's unreviewed key is mentioned.
func (t *rotateTrack) tellOnce(account string) bool {
	if t.told[account] {
		return false
	}
	if t.told == nil {
		t.told = map[string]bool{}
	}
	t.told[account] = true
	return true
}

type autoRotator struct {
	be      rotateBackend
	enabled bool
	logf    func(format string, args ...any)
	notify  func(title, message string)
	now     func() time.Time
	jitter  func(time.Duration) time.Duration

	mu     sync.Mutex
	tracks map[string]*rotateTrack
}

func newAutoRotator(be rotateBackend, enabled bool, logf func(string, ...any), notify func(string, string)) *autoRotator {
	return &autoRotator{
		be: be, enabled: enabled, logf: logf, notify: notify,
		now:    time.Now,
		jitter: func(d time.Duration) time.Duration { return d - d/5 + time.Duration(rand.Int64N(int64(d)*2/5+1)) },
		tracks: map[string]*rotateTrack{},
	}
}

func canRotateRole(role string) bool {
	switch role {
	case "owner", "manager", "contributor":
		return true
	}
	return false
}

func (r *autoRotator) track(id string) *rotateTrack {
	t := r.tracks[id]
	if t == nil {
		t = &rotateTrack{}
		r.tracks[id] = t
	}
	return t
}

// say logs a condition once per change, so a state that persists across ticks does not
// repeat every few minutes.
func (r *autoRotator) say(t *rotateTrack, o rotateOutcome, key, format string, args ...any) bool {
	if t.last == o && t.lastKey == key {
		return false
	}
	t.last, t.lastKey = o, key
	r.logf(format, args...)
	return true
}

func (r *autoRotator) backoff(t *rotateTrack, d time.Duration) {
	t.nextTry = r.now().Add(r.jitter(d))
}

func (r *autoRotator) fail(t *rotateTrack) {
	t.fails++
	d := rotateBackoffBase << min(t.fails-1, 4)
	if d > rotateBackoffMax {
		d = rotateBackoffMax
	}
	r.backoff(t, d)
}

// Run does one pass over every Secure ShareNet this account is in. A problem with one
// sharenet never stops the others; the returned error only summarises that some failed.
func (r *autoRotator) Run(ctx context.Context) error {
	nets, err := r.be.ListSharenets(ctx)
	if err != nil {
		return fmt.Errorf("secure keys: list sharenets: %w", err)
	}
	failed := 0
	for _, n := range nets {
		if !n.Secure {
			continue
		}
		if r.step(ctx, n) == outcomeFailed {
			failed++
		}
		if ctx.Err() != nil {
			break
		}
	}
	if failed > 0 {
		return fmt.Errorf("secure keys: %d sharenet(s) could not be synced (see above)", failed)
	}
	return nil
}

// step decides and does the key work for one sharenet and reports what happened.
func (r *autoRotator) step(ctx context.Context, n clicore.SharenetSummary) rotateOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.track(n.ID)

	st, err := r.be.SecureState(ctx, n.ID)
	if err != nil {
		r.say(t, outcomeFailed, "state", "secure keys: %s: cannot read the key state: %v", n.Name, err)
		return outcomeFailed
	}
	outcome := outcomeNotDue
	if st.NeedsRotation {
		outcome = r.rotate(ctx, n, st, t)
	} else {
		t.last, t.lastKey, t.fails = "", "", 0
	}
	if outcome == outcomeFailed {
		return outcome
	}
	failed, blocked := r.handOver(ctx, n, t)
	if failed {
		return outcomeFailed
	}
	// Nothing waits on an unreviewed key any more: forget who was told, so the next
	// time a key needs review the user hears about it again.
	if !blocked && (outcome == outcomeNotDue || outcome == outcomeRotated) {
		t.told = nil
	}
	return outcome
}

func (r *autoRotator) rotate(ctx context.Context, n clicore.SharenetSummary, st clicore.SecureState, t *rotateTrack) rotateOutcome {
	if !r.enabled {
		r.say(t, outcomeDisabled, "", "secure keys: %s: a member left and the key needs rotating; automatic rotation is off (daemon.auto_rotate_keys), run `%s keys sync`", n.Name, commandName)
		return outcomeDisabled
	}
	if !canRotateRole(n.Role) {
		r.say(t, outcomeSkipRole, n.Role, "secure keys: %s: the key needs rotating; your role (%s) can't do it, a member who can will", n.Name, n.Role)
		return outcomeSkipRole
	}
	if r.now().Before(t.nextTry) {
		return outcomeSkipBackoff
	}
	epoch, err := r.be.Rotate(ctx, n.ID, false)
	switch {
	case err == nil:
		t.fails = 0
		t.nextTry = time.Time{}
		t.last, t.lastKey = "", ""
		r.logf("secure keys: %s: a member left, rotated to key epoch %d", n.Name, epoch)
		return outcomeRotated
	case errors.Is(err, clicore.ErrNoEpochKeyHere):
		r.backoff(t, rotateBackoffNoKey)
		r.say(t, outcomeSkipNoKey, "", "secure keys: %s: the key needs rotating but this device doesn't hold the current key; a member's device that does will rotate it", n.Name)
		return outcomeSkipNoKey
	}
	var changed *clicore.KeyChangedError
	var unknown *clicore.KeyUnknownError
	switch {
	case errors.As(err, &changed):
		return r.untrusted(n, t, changed.AccountID, "has a new key")
	case errors.As(err, &unknown):
		return r.untrusted(n, t, unknown.AccountID, "has not been reviewed on this device")
	}
	var apiErr *clicore.APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
		// Another device rotated (or a member joined) between our read and write: re-read once
		// and let the next tick decide; no retry here.
		if again, rerr := r.be.SecureState(ctx, n.ID); rerr == nil && !again.NeedsRotation {
			t.fails = 0
			r.logf("secure keys: %s: another device rotated the key first (epoch %d)", n.Name, again.CurrentEpoch)
			return outcomeRaced
		}
		r.fail(t)
		r.say(t, outcomeRaced, "conflict", "secure keys: %s: the key changed while rotating (%s); will look again later", n.Name, apiErr.Code)
		return outcomeRaced
	}
	r.fail(t)
	r.say(t, outcomeFailed, "rotate", "secure keys: %s: rotate failed: %v", n.Name, err)
	return outcomeFailed
}

// untrusted: a member's key was never reviewed here, or changed. The daemon never accepts
// a key by itself, so the rotation waits for the user; they are told once.
func (r *autoRotator) untrusted(n clicore.SharenetSummary, t *rotateTrack, account, why string) rotateOutcome {
	r.backoff(t, rotateBackoffUntrusted)
	first := t.tellOnce(account)
	if first {
		r.logf("secure keys: %s: not rotating, member %s %s; review their key with `%s keys members %s` and `%s keys trust`, or in the portal",
			n.Name, account, why, commandName, n.ID, commandName)
	}
	if first && r.notify != nil {
		r.notify("Share2Us: review a key",
			fmt.Sprintf("A member of %s needs their key reviewed before the key can be rotated, and posting is paused until then. Run `%s keys members %s`.", n.Name, commandName, n.ID))
	}
	return outcomeSkipUntrusted
}

// handOver gives the current key to members waiting for it (existing behaviour of the
// periodic sync). It reports whether it failed and whether a member's unreviewed key held
// the hand-over back.
func (r *autoRotator) handOver(ctx context.Context, n clicore.SharenetSummary, t *rotateTrack) (failed, blocked bool) {
	added, skipped, err := r.be.HandOver(ctx, n.ID)
	if err != nil {
		r.say(t, outcomeFailed, "handover", "secure keys: %s: hand over failed: %v", n.Name, err)
		return true, false
	}
	if added > 0 {
		r.logf("secure keys: %s: handed the key to %d member(s)", n.Name, added)
	}
	for _, s := range skipped {
		var changed *clicore.KeyChangedError
		var unknown *clicore.KeyUnknownError
		acct := ""
		switch {
		case errors.As(s, &changed):
			acct = changed.AccountID
		case errors.As(s, &unknown):
			acct = unknown.AccountID
		}
		blocked = true
		if !t.tellOnce(acct) {
			continue
		}
		r.logf("secure keys: %s: not handing the key to member %s until their key is reviewed (`%s keys members %s`)", n.Name, acct, commandName, n.ID)
		if r.notify != nil {
			r.notify("Share2Us: review a key", fmt.Sprintf("A new member of %s is waiting for the key; review their key first. Run `%s keys members %s`.", n.Name, commandName, n.ID))
		}
	}
	return false, blocked
}
