package daemon

import (
	"context"
	"strings"
	"testing"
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
