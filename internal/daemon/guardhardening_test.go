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
		dir + "/x::/../.claude/settings.json", // an earlier `x::` must not cut the path short
		"/work/a::b/.claude/settings.json",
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
		"apply_patch <<'EOF'\n" + body + "\nEOF":   true,
		"apply_patch <<EOF\n" + body + "\nEOF":     false, // unquoted: the shell rewrites the body before apply_patch sees it
		"apply_patch <<\"EOF\"\n" + body + "\nEOF": true,
		"apply_patch <<EOF\n*** Begin Patch\n*** Add File: .claude/set\\\ntings.json\n+x\n*** End Patch\nEOF": false, // backslash-newline joins the lines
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
		{"Bash", "./scripts/", "./scripts/deploy.sh", true},
		{"Edit", `Edit C:\proj`, `Edit C:\proj\a.go`, true},
		{"Edit", `Edit C:\proj`, `Edit C:\proj\..\x`, false},
		// a grant already on file for a broad program covers only that exact text
		{"Bash", "git", "git -c core.sshCommand=evil push", false},
		{"Bash", "bash -c", "bash -c 'rm -rf ~'", false},
		{"Bash", "env", "env FOO=1 sh", false},
		{"Bash", "git", "git", true},
		{"Bash", "./scripts/", "./scripts/../../tmp/evil.sh", false},
		{"Bash", "bash scripts/", "bash scripts/a/../../x.sh", false},
		{"Bash", "git log", "git log main..HEAD", true},
		{"Bash", "cat", "cat =(id)", false},
		{"Bash", "ls", "ls ${HOME}", false},
		{"Bash", "ls", "ls (id)", false},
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
	for _, p := range []string{"bash -c", "sh -c", "env FOO=1", "FOO=1 bash", "sudo rm", "python3 -c", "node -e", "git -c", "git -ccore.x=y",
		"find .", "cmd", "powershell -Command", "bash.exe", `C:\Windows\System32\cmd.exe`, "perl -e", "xargs rm",
		"bash -lc", "sh -ec", "python3 -Sc", "perl -ne", "node -pe", "node --eval=1", "git -C dir -c core.sshCommand=x",
		"git --config-env=a=B status", "git --exec-path=/tmp status", "npm", "make", "curl", "docker", "go"} {
		if BroadGrantPrefix(p) == "" {
			t.Errorf("%q should be refused", p)
		}
	}
	for _, p := range []string{"git status", "npm test", "go test ./...", "ls", "tailscale set", "bash scripts/deploy.sh", "python3 -m pytest", "node build.js", "git push origin", "git -C dir status", "npm test", "make build", "curl https://example.com/x", "go test", ""} {
		if why := BroadGrantPrefix(p); why != "" {
			t.Errorf("%q refused: %s", p, why)
		}
	}
}

// The bindings, agent policies and guard files live where the platform keeps config, not only under ~/.config.
func TestPlatformConfigDirIsSelfProtected(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	dir := t.TempDir()
	for _, p := range []string{cfg + "/share2us/bindings.json", cfg + "/share2us/agents/a/policy.yaml", cfg + "/share2us//x"} {
		if !SelfProtected(dir, "Edit", map[string]any{"file_path": p}) {
			t.Errorf("not protected: %s", p)
		}
	}
	if SelfProtected(dir, "Edit", map[string]any{"file_path": cfg + "/other/app.conf"}) {
		t.Error("another app's config was protected")
	}
}

// Same normalisation as the globs: relative paths, case and trailing dots do not get out of the config dir.
func TestConfigDirProtectionNormalizesThePath(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	for _, p := range []string{cfg + "/SHARE2US/bindings.json", cfg + "/share2us./policy.yaml", cfg + "/x/../share2us/policy.yaml"} {
		if !SelfProtected(cfg, "Edit", map[string]any{"file_path": p}) {
			t.Errorf("not protected: %s", p)
		}
	}
	if !SelfProtected(cfg, "Edit", map[string]any{"file_path": "share2us/bindings.json"}) {
		t.Error("a relative path into the config dir was not protected")
	}
}
