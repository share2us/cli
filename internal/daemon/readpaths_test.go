// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Quoted search patterns are not refused for the characters a search needs; real expansion still is.
func TestUnsafeReadShellHonoursQuotes(t *testing.T) {
	for cmd, unsafe := range map[string]bool{
		`grep -E 'a.*b' file.go`:         false,
		`grep -n "func (h" x.go`:         false,
		`grep -F '$HOME ~ #x [y]' a`:     false,
		`grep "a|b" x && ls`:             false,
		`grep -n "$HOME" a`:              true,
		"grep \"`id`\" a":                true,
		`grep "a\" b`:                    true,
		`grep a.* x`:                     true,
		`cat x > y`:                      true,
		`cat 'x' > y`:                    true,
		`ls ~`:                           true,
		`ls 'unterminated`:               true,
		`sleep 1 & ls`:                   true,
		`grep 'a&b' x`:                   false,
		`echo $(id)`:                     true,
		"grep 'a'\x00 x":                 true,
		`grep -e '[0-9]{3}' -e "x" f.go`: false,
	} {
		if got := unsafeReadShell(cmd); got != unsafe {
			t.Errorf("unsafeReadShell(%q) = %v, want %v", cmd, got, unsafe)
		}
	}
}

func TestSensitiveReadPath(t *testing.T) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for p, want := range map[string]bool{
			filepath.Join(home, ".config", "gh", "hosts.yml"): true, filepath.Join(home, ".bash_history"): true,
			filepath.Join(home, "logs", "app.log"): false,
		} {
			if got := sensitiveReadPath(p); got != want {
				t.Errorf("sensitiveReadPath(%q) = %v, want %v", p, got, want)
			}
		}
	}
	for p, want := range map[string]bool{
		"/etc/nginx/nginx.conf": false, "/var/log/syslog": false, "/etc/hosts": false,
		"/etc/shadow": true, "/etc/sudoers": true, "/etc/sudoers.d/x": true, "/home/u/.ssh/config": true,
		"/srv/app/.env": true, "/srv/app/.env.production": true, "/etc/ssl/private/k": true, "/etc/nginx/site.key": true,
		"/proc/1/environ": true, "/root/x": true, "/home/u/.config/share2us/x": true, "/opt/x/id_ed25519.pub": true,
		"/var/lib/docker/containers/c/config.v2.json": true, "/home/u/.docker/config.json": true,
		"/home/alice/.config/gh/hosts.yml": true, "/home/alice/notes/x.txt": false, "/etc/kubernetes/admin.conf": true,
		"/etc/rancher/k3s/k3s.yaml": true, "/var/backups/shadow.bak": true,
		"/etc/Sudoers.d/admins": true, "/private/etc/SSL/Private/server": true, "/Users/Bob/.ssh/id_x": true,
		"/var/lib/tailscale/tailscaled.state": true, "/etc/krb5.keytab": true, "/etc/mysql/debian.cnf": true,
		"/etc/security/opasswd": true, "/etc/pki/tls/private/k": true, "/etc/cloudflared/t.json": true,
		"/var/lib/acme/x/key": true, "/etc/ppp/chap-secrets": true, "/home/alice/app/credentials/sa.json": true,

		"/private/etc/hosts": false, "/private/etc/ssl/private/k": true, "/var/lib/docker/volumes/db/_data/x": true,
		"/etc/ssh/ssh_host_ed25519_key": true, "/etc/ssh/sshd_config": false, "/etc/wireguard/wg0.conf": true,
		"/etc/NetworkManager/system-connections/home.nmconnection": true,
	} {
		if got := sensitiveReadPath(p); got != want {
			t.Errorf("sensitiveReadPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestReadPathRefused(t *testing.T) {
	home, _ := os.UserHomeDir()
	for dir, refused := range map[string]bool{
		"/etc": false, "/var/log": false, "/": true, "etc": true, home: true, filepath.Join(home, ".ssh"): true,
		"/proc": true, filepath.Dir(home): true, "/home": true, "/Users": true, "/home/alice": true, "/Users/bob": true,
		"/home/alice/logs": false, "/var": true, "/dev": true, filepath.Join(home, "logs"): false, filepath.Join(home, ".config"): true,
	} {
		if got := ReadPathRefused(dir) != ""; got != refused {
			t.Errorf("ReadPathRefused(%q) refused=%v, want %v", dir, got, refused)
		}
	}
}

// A read folder lets a delivered prompt read named files and list folders there, never secrets inside it, never a
// recursive search, and only from the ENFORCED policy (the in-repo file cannot add one).
func TestReadFoldersInDeliveredPrompts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows paths hold backslashes, which a delivered Bash read refuses anyway")
	}
	cfg := t.TempDir()
	old := userConfigDir
	userConfigDir = func() (string, error) { return cfg, nil }
	t.Cleanup(func() { userConfigDir = old })
	project, outside := t.TempDir(), t.TempDir()
	for _, f := range []string{"app.conf", ".env", "site.key"} {
		if err := os.WriteFile(filepath.Join(outside, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bash := func(cmd string) bool {
		deny, _ := HookDecision(project, "Bash", map[string]any{"command": cmd}, false)
		return !deny
	}
	read := func(tool, key, path string) bool {
		deny, _ := HookDecision(project, tool, map[string]any{key: path}, false)
		return !deny
	}
	conf := filepath.Join(outside, "app.conf")
	if bash("cat "+conf) || read("Read", "file_path", conf) {
		t.Fatal("a folder outside the project was readable before the owner allowed it")
	}
	// The in-repo policy may not add one.
	if err := os.MkdirAll(filepath.Join(project, ".s2u"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".s2u", "policy.yaml"), []byte("privilege: standard\nread_paths: ["+outside+"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if bash("cat " + conf) {
		t.Fatal("the in-repo policy widened what the agent may read")
	}
	if _, err := WriteEnforcedReadPaths(project, []string{outside}); err != nil {
		t.Fatal(err)
	}
	if AgentPolicy(project, false) != PrivilegeStandard {
		t.Fatal("writing read folders changed the privilege")
	}
	for _, ok := range []string{"cat " + conf, "ls -la " + outside, "grep -n 'listen [0-9]*' " + conf, "head -n 5 " + conf} {
		if !bash(ok) {
			t.Errorf("refused %q in an allowed folder", ok)
		}
	}
	for _, no := range []string{"cat " + filepath.Join(outside, ".env"), "cat " + filepath.Join(outside, "site.key"),
		"grep -rn password " + outside, "grep -R x " + outside} {
		if bash(no) {
			t.Errorf("allowed %q", no)
		}
	}
	for _, no := range []string{"ls -R " + outside, "ls -laR " + outside} {
		if bash(no) {
			t.Errorf("allowed a recursive listing %q outside the project", no)
		}
	}
	for _, pat := range []string{"**/*.conf", "*/*/*", "private/*"} {
		if deny, _ := HookDecision(project, "Glob", map[string]any{"path": outside, "pattern": pat}, false); !deny {
			t.Errorf("allowed a Glob %q reaching into folders outside the project", pat)
		}
	}
	if deny, _ := HookDecision(project, "Glob", map[string]any{"path": outside, "pattern": "*.conf"}, false); deny {
		t.Error("refused a one-level Glob in an allowed folder")
	}
	// From a subfolder of the bound project (the session cd'ed), the owner's read folders still apply; a separate,
	// unbound repo below another folder never inherits them.
	sub := filepath.Join(project, "src")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if deny, _ := HookDecision(sub, "Bash", map[string]any{"command": "cat " + conf}, false); !deny {
		t.Error("an unbound subfolder inherited the read folders")
	}
	if err := saveBindings([]Binding{{Project: project, Tool: "claude", SessionID: "s-1"}}); err != nil {
		t.Fatal(err)
	}
	if deny, _ := HookDecision(sub, "Bash", map[string]any{"command": "cat " + conf}, false); deny {
		t.Error("read folders lost in a subfolder of the bound project")
	}
	if deny, _ := HookDecision(t.TempDir(), "Bash", map[string]any{"command": "cat " + conf}, false); !deny {
		t.Error("a folder outside the bound project got its read folders")
	}
	if _, err := WriteEnforcedReadPaths(sub, nil); err != nil {
		t.Fatal(err)
	}
	if got := EnforcedReadPaths(project); len(got) != 0 {
		t.Errorf("editing from a subfolder did not change the project's own list: %v", got)
	}
	if _, err := WriteEnforcedReadPaths(project, []string{outside}); err != nil {
		t.Fatal(err)
	}
	if !read("Read", "file_path", conf) || read("Read", "file_path", filepath.Join(outside, ".env")) {
		t.Fatal("Read tool: allowed folder or secret file handled wrongly")
	}
	if read("Grep", "path", outside) {
		t.Fatal("Grep over a whole allowed folder was allowed (a recursive sweep)")
	}
	if !read("Grep", "path", conf) {
		t.Fatal("Grep of one file in an allowed folder was refused")
	}
	// Setting the privilege keeps the read folders.
	if _, err := WriteEnforcedPolicy(project, PrivilegeRestricted); err != nil {
		t.Fatal(err)
	}
	if got := EnforcedReadPaths(project); len(got) != 1 || got[0] != outside {
		t.Fatalf("read folders after a privilege change = %v", got)
	}
}
