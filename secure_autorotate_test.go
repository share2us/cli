package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

type fakeRotate struct {
	nets      []clicore.SharenetSummary
	states    []clicore.SecureState // returned in order, last one repeats
	stateErr  error
	rotateErr error
	handAdded int
	handSkip  []error
	handErr   error

	stateCalls, rotateCalls, handCalls int
}

func (f *fakeRotate) ListSharenets(context.Context) ([]clicore.SharenetSummary, error) {
	return f.nets, nil
}
func (f *fakeRotate) SecureState(context.Context, string) (clicore.SecureState, error) {
	i := min(f.stateCalls, len(f.states)-1)
	f.stateCalls++
	return f.states[i], f.stateErr
}
func (f *fakeRotate) Rotate(context.Context, string, bool) (int, error) {
	f.rotateCalls++
	return 8, f.rotateErr
}
func (f *fakeRotate) HandOver(context.Context, string) (int, []error, error) {
	f.handCalls++
	return f.handAdded, f.handSkip, f.handErr
}

type rotateHarness struct {
	r     *autoRotator
	logs  []string
	notes []string
	clock time.Time
}

func newHarness(f *fakeRotate, enabled bool) *rotateHarness {
	h := &rotateHarness{clock: time.Unix(1_800_000_000, 0)}
	h.r = newAutoRotator(f, enabled,
		func(format string, args ...any) { h.logs = append(h.logs, sprintf(format, args...)) },
		func(title, msg string) { h.notes = append(h.notes, title+": "+msg) })
	h.r.now = func() time.Time { return h.clock }
	h.r.jitter = func(d time.Duration) time.Duration { return d }
	return h
}

func sprintf(format string, args ...any) string {
	return strings.TrimSpace(fmt.Sprintf(format, args...))
}

var due = clicore.SecureState{Secure: true, CurrentEpoch: 3, NeedsRotation: true}

func TestAutoRotateDecisions(t *testing.T) {
	net := func(role string) []clicore.SharenetSummary {
		return []clicore.SharenetSummary{{ID: "sn1", Name: "Team", Role: role, Secure: true}}
	}
	cases := []struct {
		name        string
		role        string
		enabled     bool
		state       clicore.SecureState
		rotateErr   error
		want        rotateOutcome
		wantRotates int
		wantNotes   int
		wantLog     string
	}{
		{"owner rotates", "owner", true, due, nil, outcomeRotated, 1, 0, "rotated to key epoch 8"},
		{"manager rotates", "manager", true, due, nil, outcomeRotated, 1, 0, ""},
		{"contributor rotates", "contributor", true, due, nil, outcomeRotated, 1, 0, ""},
		{"nothing due", "owner", true, clicore.SecureState{Secure: true, CurrentEpoch: 3}, nil, outcomeNotDue, 0, 0, ""},
		{"viewer never rotates", "viewer", true, due, nil, outcomeSkipRole, 0, 0, "can't do it"},
		{"unknown role never rotates", "", true, due, nil, outcomeSkipRole, 0, 0, ""},
		{"switch off", "owner", false, due, nil, outcomeDisabled, 0, 0, "automatic rotation is off"},
		{"no current key here", "owner", true, due, clicore.ErrNoEpochKeyHere, outcomeSkipNoKey, 1, 0, "doesn't hold the current key"},
		{"member key unreviewed", "owner", true, due, &clicore.KeyUnknownError{AccountID: "acc-9"}, outcomeSkipUntrusted, 1, 1, "not rotating, member acc-9"},
		{"member key changed", "owner", true, due, &clicore.KeyChangedError{AccountID: "acc-9", Fingerprint: "11111 22222"}, outcomeSkipUntrusted, 1, 1, "has a new key"},
		{"unexpected failure", "owner", true, due, errors.New("boom"), outcomeFailed, 1, 0, "rotate failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRotate{nets: net(tc.role), states: []clicore.SecureState{tc.state}, rotateErr: tc.rotateErr}
			h := newHarness(f, tc.enabled)
			got := h.r.step(context.Background(), f.nets[0])
			if got != tc.want {
				t.Fatalf("outcome = %q, want %q (logs %v)", got, tc.want, h.logs)
			}
			if f.rotateCalls != tc.wantRotates {
				t.Fatalf("rotate calls = %d, want %d", f.rotateCalls, tc.wantRotates)
			}
			if len(h.notes) != tc.wantNotes {
				t.Fatalf("notifications = %v, want %d", h.notes, tc.wantNotes)
			}
			if tc.wantLog != "" && !strings.Contains(strings.Join(h.logs, "\n"), tc.wantLog) {
				t.Fatalf("logs %v missing %q", h.logs, tc.wantLog)
			}
		})
	}
}

func TestAutoRotateSkipsNonSecureSharenets(t *testing.T) {
	f := &fakeRotate{nets: []clicore.SharenetSummary{{ID: "p", Name: "Plain", Role: "owner"}}, states: []clicore.SecureState{due}}
	h := newHarness(f, true)
	if err := h.r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.stateCalls != 0 || f.rotateCalls != 0 {
		t.Fatalf("touched a non-secure sharenet: state %d rotate %d", f.stateCalls, f.rotateCalls)
	}
}

func TestAutoRotateRaceReReadsAndStops(t *testing.T) {
	conflict := &clicore.APIError{Status: http.StatusConflict, Code: "wrong_epoch"}
	net := clicore.SharenetSummary{ID: "sn1", Name: "Team", Role: "owner", Secure: true}

	t.Run("other device already rotated", func(t *testing.T) {
		f := &fakeRotate{states: []clicore.SecureState{due, {Secure: true, CurrentEpoch: 4}}, rotateErr: conflict}
		h := newHarness(f, true)
		if got := h.r.step(context.Background(), net); got != outcomeRaced {
			t.Fatalf("outcome = %q", got)
		}
		if f.rotateCalls != 1 {
			t.Fatalf("rotate calls = %d, want exactly 1 (no retry loop)", f.rotateCalls)
		}
	})
	t.Run("still due after conflict backs off", func(t *testing.T) {
		f := &fakeRotate{states: []clicore.SecureState{due}, rotateErr: conflict}
		h := newHarness(f, true)
		h.r.step(context.Background(), net)
		h.r.step(context.Background(), net) // same instant: inside the backoff window
		if f.rotateCalls != 1 {
			t.Fatalf("rotate calls = %d, want 1 inside the backoff", f.rotateCalls)
		}
		h.clock = h.clock.Add(rotateBackoffBase + time.Second)
		h.r.step(context.Background(), net)
		if f.rotateCalls != 2 {
			t.Fatalf("rotate calls = %d, want 2 after the backoff", f.rotateCalls)
		}
	})
}

func TestAutoRotateLogsAConditionOnceAndNotifiesOnce(t *testing.T) {
	f := &fakeRotate{states: []clicore.SecureState{due}, rotateErr: &clicore.KeyUnknownError{AccountID: "acc-9"}}
	h := newHarness(f, true)
	net := clicore.SharenetSummary{ID: "sn1", Name: "Team", Role: "owner", Secure: true}
	for i := 0; i < 4; i++ {
		h.r.step(context.Background(), net)
		h.clock = h.clock.Add(rotateBackoffUntrusted + time.Minute)
	}
	if f.rotateCalls != 4 {
		t.Fatalf("rotate calls = %d, want one per elapsed backoff", f.rotateCalls)
	}
	if len(h.logs) != 1 || len(h.notes) != 1 {
		t.Fatalf("want one log and one notification, got logs %v notes %v", h.logs, h.notes)
	}
	// Once the member's key is reviewed the rotation goes through and the state resets.
	f.rotateErr = nil
	if got := h.r.step(context.Background(), net); got != outcomeRotated {
		t.Fatalf("outcome after review = %q", got)
	}
}

func TestAutoRotateFailureBackoffGrowsAndIsCapped(t *testing.T) {
	f := &fakeRotate{states: []clicore.SecureState{due}, rotateErr: errors.New("boom")}
	h := newHarness(f, true)
	net := clicore.SharenetSummary{ID: "sn1", Name: "Team", Role: "owner", Secure: true}
	var last time.Duration
	for i := 0; i < 8; i++ {
		h.r.step(context.Background(), net)
		wait := h.r.track("sn1").nextTry.Sub(h.clock)
		if wait < last {
			t.Fatalf("backoff shrank: %v then %v", last, wait)
		}
		if wait > rotateBackoffMax {
			t.Fatalf("backoff %v above the cap", wait)
		}
		last = wait
		h.clock = h.clock.Add(wait + time.Second)
	}
	if last != rotateBackoffMax {
		t.Fatalf("backoff = %v, want it capped at %v", last, rotateBackoffMax)
	}
}

func TestAutoRotateHandsOverAndReportsUnreviewedPending(t *testing.T) {
	f := &fakeRotate{
		states:    []clicore.SecureState{{Secure: true, CurrentEpoch: 3}},
		handAdded: 2,
		handSkip:  []error{&clicore.KeyUnknownError{AccountID: "acc-7"}},
	}
	h := newHarness(f, false) // handing the key over is not governed by the rotation switch
	net := clicore.SharenetSummary{ID: "sn1", Name: "Team", Role: "viewer", Secure: true}
	h.r.step(context.Background(), net)
	joined := strings.Join(h.logs, "\n")
	if !strings.Contains(joined, "handed the key to 2 member(s)") || !strings.Contains(joined, "acc-7") {
		t.Fatalf("logs = %v", h.logs)
	}
	if len(h.notes) != 1 {
		t.Fatalf("notes = %v", h.notes)
	}
}

func TestAutoRotateLogsNoKeyMaterial(t *testing.T) {
	f := &fakeRotate{states: []clicore.SecureState{due}, rotateErr: &clicore.KeyChangedError{AccountID: "acc-9", Fingerprint: "12345 67890"}}
	h := newHarness(f, true)
	h.r.step(context.Background(), clicore.SharenetSummary{ID: "sn1", Name: "Team", Role: "owner", Secure: true})
	for _, l := range append(h.logs, h.notes...) {
		if strings.Contains(l, "12345") {
			t.Fatalf("log line carries a fingerprint: %q", l)
		}
	}
}

func TestAutoRotateStateErrorIsReportedNotFatal(t *testing.T) {
	f := &fakeRotate{nets: []clicore.SharenetSummary{{ID: "sn1", Name: "Team", Role: "owner", Secure: true}}, states: []clicore.SecureState{{}}, stateErr: errors.New("offline")}
	h := newHarness(f, true)
	if err := h.r.Run(context.Background()); err == nil {
		t.Fatal("want a summary error")
	}
	if f.rotateCalls != 0 {
		t.Fatal("rotated without a readable state")
	}
}

// The same unreviewed member blocks both the rotation and the hand-over (a member who
// joined after the key was made and is still pending): one log line and one notification,
// not two per pass and not again every backoff window (found by the staging E2E,
// develop/e2e-secure-rotation).
func TestAutoRotateTellsAboutOneUnreviewedMemberOnce(t *testing.T) {
	unknown := &clicore.KeyUnknownError{AccountID: "acc-9"}
	f := &fakeRotate{states: []clicore.SecureState{due}, rotateErr: unknown, handSkip: []error{unknown}}
	h := newHarness(f, true)
	net := clicore.SharenetSummary{ID: "sn1", Name: "Team", Role: "owner", Secure: true}
	for i := 0; i < 4; i++ {
		h.r.step(context.Background(), net)
		h.clock = h.clock.Add(rotateBackoffUntrusted + time.Minute)
	}
	if len(h.logs) != 1 || len(h.notes) != 1 {
		t.Fatalf("want one log and one notification for one member, got logs %v notes %v", h.logs, h.notes)
	}
	// Hand-over only (nothing to rotate): still once across passes, and again after it clears.
	f2 := &fakeRotate{states: []clicore.SecureState{{Secure: true, CurrentEpoch: 3}}, handSkip: []error{unknown}}
	h2 := newHarness(f2, true)
	for i := 0; i < 3; i++ {
		h2.r.step(context.Background(), net)
	}
	if len(h2.logs) != 1 || len(h2.notes) != 1 {
		t.Fatalf("hand-over only: want one log and one notification, got logs %v notes %v", h2.logs, h2.notes)
	}
	f2.handSkip = nil
	h2.r.step(context.Background(), net) // reviewed: nothing blocked, the memory resets
	f2.handSkip = []error{unknown}
	h2.r.step(context.Background(), net)
	if len(h2.notes) != 2 {
		t.Fatalf("a later unreviewed key should be told again, notes %v", h2.notes)
	}
}
