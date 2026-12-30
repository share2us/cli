// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/share2us/cli/internal/daemon"
)

// `s2u agent policy` and `s2u agent policy reads` say, in one line naming the file, when a policy file does not
// parse (the agent is restricted until it is fixed).
func TestAgentPolicyCommandsReportUnparsableFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData"))
	project := t.TempDir()
	path, err := daemon.EnforcedPolicyPath(project)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("privilege: standard\nread_paths: [unclosed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--project", project}, {"reads", "--project", project}} {
		var out, errb bytes.Buffer
		(app{stdout: &out, stderr: &errb}).agentPolicy(args)
		all := out.String() + errb.String()
		if !strings.Contains(all, path) || !strings.Contains(all, "does not parse") {
			t.Errorf("s2u agent policy %v did not report the unparsable file %s:\n%s", args, path, all)
		}
	}
}
