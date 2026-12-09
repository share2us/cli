// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// `--help` must name the commands the CLI owns, or an agent reading it concludes they do not exist.
func TestHelpListsForms(t *testing.T) {
	for _, arg := range []string{"--help", "help", "-h"} {
		var out, errb bytes.Buffer
		a := app{stdout: &out, stderr: &errb}
		if code := a.run(context.Background(), []string{arg}); code != 0 {
			t.Fatalf("%s exited %d", arg, code)
		}
		for _, want := range []string{"forms responses <formId>", "forms response  <formId> <responseId>", " agent <list|send", " daemon <run|status", " codex ", " setup "} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("%s output lacks %q", arg, want)
			}
		}
	}
}
