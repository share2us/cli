// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/share2us/cli/internal/daemon/lease"
)

// The final status of a typed task (done or failed, or its one late follow-up) must reach the server: the machine
// counts it as sent the moment it decides it. A send that fails is kept and retried with backoff, a bounded number
// of times, and the record is saved so a restart still sends it. It is kept after it went through too, for as long
// as the machine remembers the request as ended: when the server hands that request over again (it never heard the
// final), the stored final is sent again instead of the hand-over being dropped in silence.

// finalRecord is one request's final status for the sender.
type finalRecord struct {
	Request  string    `json:"request"`
	Status   string    `json:"status"` // "done" or "failed"
	Text     string    `json:"text"`   // already scanned sender text
	Sent     bool      `json:"sent"`   // the server took it (or refused it for good)
	Attempts int       `json:"attempts,omitempty"`
	Next     time.Time `json:"next,omitempty"` // when an unsent one is tried again
	At       time.Time `json:"at"`
}

var (
	// finalRetryBase and finalRetryMax bound the backoff between sends of a final the server did not take.
	finalRetryBase = 5 * time.Second
	finalRetryMax  = 10 * time.Minute
	// finalMaxAttempts bounds the sends of one final (about an hour and a half with the defaults).
	finalMaxAttempts = 12
	// finalSendTimeout bounds one send.
	finalSendTimeout = 15 * time.Second
)

const maxFinalRecords = lease.MaxEndedIDs

func finalBackoff(attempts int) time.Duration {
	d := finalRetryBase
	for i := 1; i < attempts && d < finalRetryMax; i++ {
		d *= 2
	}
	return min(d, finalRetryMax)
}

func typedFinalsPath(leases string) string {
	if leases == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(leases), "typed-finals.json")
}

// sendFinal sends a final status now and records it (retried later if the server did not take it).
func (t *typedLeases) sendFinal(ctx context.Context, client AgentClient, req, status, text string) {
	err := sendFinalOnce(ctx, client, req, status, text)
	now := time.Now()
	rec := &finalRecord{Request: req, Status: status, Text: text, At: now.UTC()}
	switch {
	case finalTaken(err):
		rec.Sent = true
	case client == nil:
		// No connection yet (restored before the bridge started): due at once when the bridge brings its client.
		t.logf("agent-bridge: the %s status of %s waits for the connection to the server", status, req)
	default:
		rec.Attempts, rec.Next = 1, now.Add(finalBackoff(1))
		t.logf("agent-bridge: the %s status of %s was not taken (it is sent again later): %v", status, req, err)
	}
	t.mu.Lock()
	t.finals[req] = rec
	t.mu.Unlock()
	t.saveFinals()
}

func sendFinalOnce(ctx context.Context, client AgentClient, req, status, text string) error {
	if client == nil {
		return errors.New("no connection to the server yet")
	}
	sctx, cancel := context.WithTimeout(ctx, finalSendTimeout)
	defer cancel()
	return client.AgentReportResult(sctx, req, status, text)
}

// finalTaken: the server has the final, or refuses it for good (the sender cancelled): either way, no retry.
func finalTaken(err error) bool { return err == nil || isCancelledErr(err) }

// finalsDue: some unsent final may be sent now.
func (t *typedLeases) finalsDue(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client == nil {
		return false
	}
	for _, r := range t.finals {
		if !r.Sent && !now.Before(r.Next) {
			return true
		}
	}
	return false
}

// kickFinals sends the due finals on a goroutine of their own (a slow server must not hold the sweep). One at a time;
// flush waits for it.
func (t *typedLeases) kickFinals(ctx context.Context) {
	if !t.finalsDue(time.Now()) {
		return
	}
	t.qmu.Lock()
	if t.finalsBusy {
		t.qmu.Unlock()
		return
	}
	t.finalsBusy = true
	t.rt.holding.Add(1)
	t.qmu.Unlock()
	go func() {
		defer t.rt.holding.Add(-1)
		t.retryFinals(ctx)
		t.qmu.Lock()
		t.finalsBusy = false
		t.qcond.Broadcast()
		t.qmu.Unlock()
	}()
}

// retryFinals sends every due final once more.
func (t *typedLeases) retryFinals(ctx context.Context) {
	now := time.Now()
	t.mu.Lock()
	client := t.client
	var due []finalRecord
	for _, r := range t.finals {
		if !r.Sent && !now.Before(r.Next) {
			due = append(due, *r)
		}
	}
	t.mu.Unlock()
	if len(due) == 0 || client == nil {
		return
	}
	sort.Slice(due, func(i, j int) bool { return due[i].At.Before(due[j].At) })
	for _, r := range due {
		if ctx.Err() != nil {
			break
		}
		err := sendFinalOnce(ctx, client, r.Request, r.Status, r.Text)
		t.mu.Lock()
		cur := t.finals[r.Request]
		if cur == nil || cur.At != r.At {
			t.mu.Unlock()
			continue // replaced meanwhile (a late follow-up): that one is sent on its own
		}
		switch {
		case finalTaken(err):
			cur.Sent = true
		case cur.Attempts+1 >= finalMaxAttempts:
			cur.Sent = true // bounded: given up, kept so a later hand-over sends it again
			t.logf("agent-bridge: gave up sending the %s status of %s after %d tries: %v", cur.Status, cur.Request, cur.Attempts+1, err)
		default:
			cur.Attempts++
			cur.Next = time.Now().Add(finalBackoff(cur.Attempts))
		}
		t.mu.Unlock()
	}
	t.saveFinals()
}

// resendEnded: req ended here (the machine remembers it). Its stored final, if any, is sent again (the server handed
// the request over again, so it never heard it). True when req ended here: it is never typed again either way.
func (t *typedLeases) resendEnded(ctx context.Context, req string) bool {
	t.mu.Lock()
	if !t.m.EndedRecently(req) {
		t.mu.Unlock()
		return false
	}
	r := t.finals[req]
	if r != nil {
		r.Sent, r.Attempts, r.Next = false, 0, time.Time{}
	}
	t.mu.Unlock()
	if r == nil {
		t.logf("agent-bridge: request %s already ended here and has no final status to send again; not typed", req)
		return true
	}
	t.logf("agent-bridge: request %s already ended here; sending its %s status again", req, r.Status)
	t.saveFinals()
	t.kickFinals(ctx)
	return true
}

// finalsSnapshotHook, when set (tests), runs right after saveFinals took its snapshot.
var finalsSnapshotHook func()

// saveFinals writes the final records (trimmed to the ended-id window).
//
// The snapshot is taken inside finalsMu, so writes land in the order their snapshots were taken: an older snapshot
// can never overwrite a newer one.
func (t *typedLeases) saveFinals() {
	t.finalsMu.Lock()
	defer t.finalsMu.Unlock()
	t.mu.Lock()
	path := typedFinalsPath(t.path)
	cut := time.Now().Add(-lease.EndedKeep)
	list := make([]finalRecord, 0, len(t.finals))
	for req, r := range t.finals {
		if r.Sent && r.At.Before(cut) {
			delete(t.finals, req)
			continue
		}
		list = append(list, *r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].At.After(list[j].At) })
	if len(list) > maxFinalRecords {
		for _, r := range list[maxFinalRecords:] {
			delete(t.finals, r.Request)
		}
		list = list[:maxFinalRecords]
	}
	logf := t.logf
	t.mu.Unlock()
	if finalsSnapshotHook != nil {
		finalsSnapshotHook()
	}
	if path == "" {
		return
	}
	data, err := json.Marshal(list)
	if err == nil {
		err = lease.WriteOwnerOnly(path, data)
	}
	if err != nil {
		logf("agent-bridge: could not save the typed tasks' final statuses: %v", err)
	}
}

// loadFinals reads the saved final records (at restore).
func (t *typedLeases) loadFinals() {
	path := typedFinalsPath(t.path)
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			t.logf("agent-bridge: could not read the typed tasks' final statuses: %v", err)
		}
		return
	}
	var list []finalRecord
	if err := json.Unmarshal(data, &list); err != nil {
		t.logf("agent-bridge: could not read the typed tasks' final statuses: %v", err)
		return
	}
	t.mu.Lock()
	for i := range list {
		r := list[i]
		if r.Request == "" {
			continue
		}
		if !r.Sent {
			r.Next = time.Time{} // a restart is a good moment: tried again at once (its count still bounds it)
		}
		t.finals[r.Request] = &r
	}
	t.mu.Unlock()
}
