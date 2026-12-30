// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
		{"Bash", "rg ", "rg --pre ./evil.sh x .", false},
		{"Bash", "rg ", "rg -z foo .", false},
		{"Bash", "rg ", "rg --pretty foo src", true},
		{"Bash", "sort ", "sort --compress-program=prog big.txt", false},
		{"Bash", "sort ", "sort -o out.txt in.txt", false},
		{"Bash", "sort ", "sort -rn in.txt", true},
		{"Bash", "go test ", "go test -exec prog ./...", false},
		{"Bash", "go test ", "go test -toolexec=prog ./...", false},
		{"Bash", "go test ", "go test -run TestX ./...", true},
		{"Bash", "git log ", "git log --output=/home/u/.bashrc", false},
		{"Bash", "git log ", "git log --pretty=oneline -5", true},
		{"Bash", "grep ", "grep -o foo x.txt", true},
		{"Bash", "go env ", "go env -w GOFLAGS=-toolexec=/tmp/x", false},
		{"Bash", "ls; rm ", "ls; rm -rf ~", false},
		{"Bash", "ls; rm ", "ls; rm ", true},
		{"Bash", "grep ", "grep --color=auto foo x", true},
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
	for _, p := range []string{"FOO=1 ", "FOO=1 BAR=2", "/", "/usr/bin/", "./", "../", "~/bin/", `C:\\Windows\\`} {
		if BroadGrantPrefix(p) == "" {
			t.Errorf("BroadGrantPrefix(%q) allowed a prefix that names no program", p)
		}
	}
	for _, p := range []string{"/usr/bin/ls ", "FOO=1 make test", "./scripts/check.sh "} {
		if why := BroadGrantPrefix(p); why != "" {
			t.Errorf("BroadGrantPrefix(%q) = %q, want allowed", p, why)
		}
	}
	for _, p := range []string{"bash", "sh", "env", "xargs", "python3", "node", "git", "find", "/usr/bin/bash", "sudo"} {
		if BroadGrantPrefix(p) == "" {
			t.Errorf("%q should be refused", p)
		}
	}
	for _, p := range []string{"bash -c", "sh -c", "env FOO=1", "FOO=1 bash", "sudo rm", "python3 -c", "node -e", "git -c", "git -ccore.x=y",
		"find .", "cmd", "powershell -Command", "bash.exe", `C:\Windows\System32\cmd.exe`, "perl -e", "xargs rm",
		"bash -lc", "sh -ec", "python3 -Sc", "perl -ne", "node -pe", "node --eval=1", "git -C dir -c core.sshCommand=x",
		"git --config-env=a=B status", "git --exec-path=/tmp status", "npm", "make", "curl", "docker", "go",
		"npm run", "npm exec", "pnpm exec", "yarn dlx", "go run", "cargo run", "docker run", "docker exec", "kubectl exec", "pip install",
		"flock /tmp/x", "strace", "su", "chroot", "nsenter", "tmux", "parallel", "stdbuf", "java", "sqlite3", "psql", "osascript", "tar", "rsync", "script"} {
		if BroadGrantPrefix(p) == "" {
			t.Errorf("%q should be refused", p)
		}
	}
	for _, p := range []string{"git status", "npm test", "go test ./...", "ls", "tailscale set", "bash scripts/deploy.sh", "python3 -m pytest", "node build.js", "git push origin", "git -C dir status", "npm test", "make build", "curl https://example.com/x", "go test", "go build", "npm run test", "npm run lint", "cargo test", "docker ps", "pip list", ""} {
		if why := BroadGrantPrefix(p); why != "" {
			t.Errorf("%q refused: %s", p, why)
		}
	}
}

// The bindings, agent policies and guard files live where the platform keeps config, not only under ~/.config.
func TestPlatformConfigDirIsSelfProtected(t *testing.T) {
	cfg := t.TempDir()
	useConfigDir(t, cfg)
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
	useConfigDir(t, cfg)
	for _, p := range []string{cfg + "/SHARE2US/bindings.json", cfg + "/share2us./policy.yaml", cfg + "/x/../share2us/policy.yaml"} {
		if !SelfProtected(cfg, "Edit", map[string]any{"file_path": p}) {
			t.Errorf("not protected: %s", p)
		}
	}
	if !SelfProtected(cfg, "Edit", map[string]any{"file_path": "share2us/bindings.json"}) {
		t.Error("a relative path into the config dir was not protected")
	}
}

// useConfigDir points the daemon's config dir at dir for one test. os.UserConfigDir ignores XDG_CONFIG_HOME on macOS and
// Windows, so the variable is overridden instead (see config_dir.go).
func useConfigDir(t *testing.T, dir string) {
	t.Helper()
	old := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = old })
}

// A symlink that leads into the config dir is the config dir.
func TestConfigDirProtectionFollowsSymlinks(t *testing.T) {
	cfg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cfg, "share2us"), 0o700); err != nil {
		t.Fatal(err)
	}
	useConfigDir(t, cfg)
	proj := t.TempDir()
	if err := os.Symlink(filepath.Join(cfg, "share2us"), filepath.Join(proj, "cfg")); err != nil {
		t.Skip("symlinks unavailable: ", err)
	}
	if !SelfProtected(proj, "Edit", map[string]any{"file_path": filepath.Join(proj, "cfg", "bindings.json")}) {
		t.Error("an edit through a symlink into the config dir was not protected")
	}
}

// Options that make git run a program stay out of a git grant, whatever the subcommand.
func TestGitGrantDoesNotCoverProgramOptions(t *testing.T) {
	for text, want := range map[string]bool{
		"git fetch origin":                         true,
		"git fetch --upload-pack='sh -c id' repo":  false,
		"git fetch --receive-pack=x repo":          false,
		"git clone -c core.sshCommand=x repo":      false,
		"git diff --ext-diff":                      false,
		"git log --exec=x":                         false,
		"git fetch --config-env=core.pager=X repo": false,
	} {
		if got := grantPrefixCovers("Bash", "git "+strings.Fields(text)[1], text); got != want {
			t.Errorf("%q covered = %v, want %v", text, got, want)
		}
	}
}

func TestNTFSStreamOnADirectoryIsStripped(t *testing.T) {
	dir := t.TempDir()
	if !SelfProtected(dir, "Edit", map[string]any{"file_path": dir + "/.claude::$INDEX_ALLOCATION/settings.json"}) {
		t.Error(".claude::$INDEX_ALLOCATION/settings.json not protected")
	}
}
