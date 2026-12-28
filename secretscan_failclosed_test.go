package main

import (
	"strings"
	"testing"
)

// Text leaving the device (sharenet say/dm, a consent request) counts as a secret when the scanner could not read
// it in full, and a real key is caught at both confidence settings.
func TestTextMayHoldSecretFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		text string
		want bool
	}{
		"plain":         {"deploy the api", false},
		"key":           {"key AKIAIOSFODNN7EXAMPLE", true},
		"nul":           {"key AKIAIOSFODNN7EXAMPLE\x00", true},
		"invalid utf-8": {"deploy \xff now", true},
		"truncated":     {strings.Repeat("a", 6<<20), true},
	} {
		for _, high := range []bool{true, false} {
			if got := textMayHoldSecret(tc.text, high); got != tc.want {
				t.Errorf("%s (highOnly=%v): got %v, want %v", name, high, got, tc.want)
			}
		}
	}
}
