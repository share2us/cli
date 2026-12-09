// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"strings"
	"testing"
)

func TestWithGuardHolderNamesTheRequestAndTheWayOut(t *testing.T) {
	got := withGuardHolder("Share2Us: nope.", "req-42")
	if !strings.Contains(got, "req-42") || !strings.Contains(got, "agent release req-42") || !strings.HasPrefix(got, "Share2Us: nope.") {
		t.Fatalf("got %q", got)
	}
	if withGuardHolder("x", "") != "x" {
		t.Fatal("no holder must leave the reason alone")
	}
}
