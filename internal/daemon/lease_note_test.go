// SPDX-License-Identifier: GPL-3.0-only

package daemon

import (
	"strings"
	"testing"

	"github.com/share2us/cli/internal/daemon/lease"
)

// The ended-early note goes first, so the final cap (after the denied-call prefix) can never drop it.
func TestEndedEarlyNoteSurvivesTheCap(t *testing.T) {
	out := lease.WithEndedEarlyNote(replyForSender(strings.Repeat("a ", maxReportedResult)))
	out = capReply(annotateDenied(out, []string{"Bash: rm -rf build"}, nil))
	if !strings.Contains(out, lease.EndedEarlyNote) {
		t.Fatalf("note dropped: %q", out[:120])
	}
}

// The lease machine caps a held report at the same size the hub caps a reported result.
func TestLeaseReportCapMatchesHub(t *testing.T) {
	if lease.MaxReportText != maxReportedResult {
		t.Fatalf("lease.MaxReportText = %d, maxReportedResult = %d", lease.MaxReportText, maxReportedResult)
	}
}
