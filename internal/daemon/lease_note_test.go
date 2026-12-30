// SPDX-License-Identifier: GPL-3.0-only

package daemon

import (
	"testing"

	"github.com/share2us/cli/internal/daemon/lease"
)

// The lease machine (slice 2a) carries its own copy of the ended-early note, since it cannot import this package.
// Pin both copies and the note-first layout together.
func TestLeaseEndedEarlyNoteMatchesHub(t *testing.T) {
	if lease.EndedEarlyNote != typedEndedEarlyNote {
		t.Fatalf("lease.EndedEarlyNote = %q, hub = %q", lease.EndedEarlyNote, typedEndedEarlyNote)
	}
	report := "the agent's answer"
	if got, want := lease.WithEndedEarlyNote(replyForSender(report)), typedReportForSender(report, typedEndedEarlyNote); got != want {
		t.Fatalf("WithEndedEarlyNote = %q, typedReportForSender = %q", got, want)
	}
}

// The lease machine caps a held report at the same size the hub caps a reported result.
func TestLeaseReportCapMatchesHub(t *testing.T) {
	if lease.MaxReportText != maxReportedResult {
		t.Fatalf("lease.MaxReportText = %d, maxReportedResult = %d", lease.MaxReportText, maxReportedResult)
	}
}
