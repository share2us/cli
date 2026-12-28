package daemon

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"
)

// A secret in a run request is refused even when the reason makes the scanner skip the text (a NUL byte, invalid
// UTF-8): text the scanner could not read counts as a secret, as in hasSecret.
func TestRunRequestRefusesTextTheScannerSkipped(t *testing.T) {
	for name, reason := range map[string]string{"nul": "deploy\x00now", "invalid utf-8": "deploy \xff now"} {
		t.Run(name, func(t *testing.T) {
			resp := rt().runRequestOp(context.Background(), map[string]string{
				"session": "win-1", "command": "aws s3 ls --key AKIAIOSFODNN7EXAMPLE", "reason": reason})
			if !strings.Contains(resp.Err, "contains a secret") {
				t.Fatalf("not refused as a possible secret: %+v", resp)
			}
		})
	}
}

// A transcript reply the scanner skipped (NUL) or only partly read (over its size limit) is withheld whole.
func TestReplyForSenderWithholdsTextTheScannerCouldNotRead(t *testing.T) {
	for name, reply := range map[string]string{
		"nul":       "key AKIAIOSFODNN7EXAMPLE\x00",
		"truncated": strings.Repeat("a", 6<<20) + "\nAKIAIOSFODNN7EXAMPLE",
	} {
		t.Run(name, func(t *testing.T) {
			if got := replyForSender(reply); got == reply || strings.Contains(got, "AKIA") {
				t.Fatalf("reply passed through (%d bytes)", len(got))
			}
		})
	}
}

// A long reply cut to the result limit is cut on a character boundary, so a multi-byte character across the limit
// does not leave invalid UTF-8 that would make a harmless reply look unreadable and be withheld.
func TestCappedReplyWithAMultiByteCharacterAtTheCutIsDelivered(t *testing.T) {
	for shift := 0; shift < 4; shift++ {
		reply := strings.Repeat("a", maxReportedResult-shift) + strings.Repeat("→ next ", 50)
		capped := capReply(reply)
		if len(capped) > maxReportedResult || !utf8.ValidString(capped) {
			t.Fatalf("shift %d: %d bytes, valid=%v", shift, len(capped), utf8.ValidString(capped))
		}
		if got := replyForSender(capped); got != capped {
			t.Fatalf("shift %d: harmless reply withheld", shift)
		}
	}
}

// A consent request filed straight on the daemon socket is checked by the daemon too.
func TestConsentRequestOpRefusesSecretsAndUnreadableText(t *testing.T) {
	for name, args := range map[string]map[string]string{
		"key in details":  {"session": "win-1", "summary": "deploy", "details": "use AKIAIOSFODNN7EXAMPLE"},
		"key in commands": {"session": "win-1", "summary": "deploy", "commands": "aws --key AKIAIOSFODNN7EXAMPLE"},
		"nul in summary":  {"session": "win-1", "summary": "deploy\x00"},
	} {
		t.Run(name, func(t *testing.T) {
			if resp := rt().consentRequestOp(context.Background(), args); !strings.Contains(resp.Err, "contains a secret") {
				t.Fatalf("not refused: %+v", resp)
			}
		})
	}
}

// A secret the result cap would split is still caught: the reply is scanned whole, then capped.
func TestReplyIsScannedBeforeItIsCapped(t *testing.T) {
	// The key ID straddles the cap: what is left after the cut (AKIAIOSFOD) matches nothing on its own.
	reply := strings.Repeat("a", maxReportedResult-11) + " AKIAIOSFODNN7EXAMPLE and more"
	if got := replyForSender(reply); strings.Contains(got, "AKIAIOSFOD") {
		t.Fatalf("part of the key reached the sender (%d bytes)", len(got))
	}
}

// Text past what the sender receives (beyond the cap plus the scan margin) cannot withhold the reply: a long log,
// or a weak match deep in it, still delivers the first part.
func TestReplyTailPastTheCapDoesNotWithholdIt(t *testing.T) {
	for name, tail := range map[string]string{
		"huge log":            strings.Repeat("log line\n", 700000), // over the scanner's 5 MB limit
		"secret far past cap": strings.Repeat("b", 20000) + " AKIAIOSFODNN7EXAMPLE",
	} {
		t.Run(name, func(t *testing.T) {
			reply := strings.Repeat("a", maxReportedResult+replyScanMargin+10) + tail
			got := replyForSender(reply)
			if got != capReply(reply) {
				t.Fatalf("withheld: %.80q", got)
			}
		})
	}
}
