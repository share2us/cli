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
		// review round 4
		"/srv/www/.htpasswd": true, "/etc/apache2/htpasswd": true, "/etc/nginx/.htpasswd": true, "/etc/postfix/sasl_passwd": true,
		"/etc/postfix/sasl_passwd.db": true, "/var/lib/samba/private/secrets.tdb": true, "/etc/openvpn/client.conf": true,
		"/var/lib/jenkins/.config/gh/hosts.yml": true, "/var/lib/jenkins/.bash_history": true, "/srv/app/.git/config": true,
		"/opt/svc/.cache/x": true, "/var/lib/jenkins/jobs/x/log": false, "/etc/postfix/main.cf": false,
		// review round 9
		"/srv/app/prod.env": true, "/srv/app/app.secret": true, "/etc/rsyncd.secrets": true, "/etc/x.secrets": true,
		"/etc/openldap/passwd.client": true, "/etc/cifs-credentials": true, "/etc/samba/creds/my-credentials.txt": true,
		"/etc/ldap.secret": true, "/etc/pam_ldap.secret": true, "/etc/wpa_supplicant/wpa_supplicant.conf": true,
		"/etc/environment": false, "/srv/app/envoy.yaml": false,
		// review round 7
		"/Users/bob/Library/Keychains/login.keychain-db": true, "/Users/bob/Library/Application Support/x/y": true,
		"/users/bob/library": true, "/Users/bob/Documents/Library/x": false, "/opt/Library/x": false,
		"/etc/pve/priv/authkey.key": true, "/etc/pve/priv/x": true, "/etc/ceph/ceph.client.admin.keyring": true,
		"/home/u/app/rclone.conf": true, "/srv/x/rclone.conf": true, "/etc/gitlab/gitlab.rb": true, "/etc/gitlab/initial_root_password": true,
		"/opt/gitlab/gitlab-secrets.json": true, "/var/lib/redis/dump.rdb": true, "/var/tmp/shadow.bak": true,
		"/etc/shadow.old": true, "/etc/gshadow-": true, "/tmp/gshadow.bak": true, "/etc/shadowsocks/config.json": false,
		// review round 6
		"/etc/master.passwd": true, "/etc/spwd.db": true, "/private/etc/pwd.db": true, "/etc/passwd": false,
		// review round 5
		"/mnt/c/Users/alice/AppData/Roaming/x.json": true, "/srv/win/appdata/local/x": true,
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
		"/var/lib/jenkins/.config": true,
	} {
		if got := ReadPathRefused(dir) != ""; got != refused {
			t.Errorf("ReadPathRefused(%q) refused=%v, want %v", dir, got, refused)
		}
	}
}

// A symlink to a home folder (or its parent) is the home folder; macOS and Windows ignore case in the spelling.
func TestReadPathRefusedFollowsLinksAndCase(t *testing.T) {
	if runtime.GOOS != "windows" {
		old := pathsIgnoreCase
		pathsIgnoreCase = true
		for _, dir := range []string{"/users/bob", "/USERS", "/uSers/alice", "/HOME/alice", "/VAR"} {
			if ReadPathRefused(dir) == "" {
				t.Errorf("ReadPathRefused(%q) allowed a home or broad folder spelled in another case", dir)
			}
		}
		pathsIgnoreCase = old
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home folder")
	}
	tmp := t.TempDir()
	for name, target := range map[string]string{"homelink": home, "homeslink": filepath.Dir(home)} {
		link := filepath.Join(tmp, name)
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink: %v", err)
		}
		if ReadPathRefused(link) == "" {
			t.Errorf("ReadPathRefused(%q -> %q) allowed a link to a home folder", link, target)
		}
	}
	if ReadPathRefused(tmp) != "" {
		t.Errorf("ReadPathRefused(%q) refused a plain folder", tmp)
	}
}

// 7. Glob `**` walks every depth even without a slash; outside the project it is a tree walk.
// 10. With the machine-wide strict override on, per-project read folders do not apply.
func TestGlobStarStarAndStrictIgnoreReadFolders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows paths hold backslashes, which a delivered Bash read refuses anyway")
	}
	cfg := t.TempDir()
	old := userConfigDir
	userConfigDir = func() (string, error) { return cfg, nil }
	t.Cleanup(func() { userConfigDir = old })
	project, outside := t.TempDir(), t.TempDir()
	conf := filepath.Join(outside, "app.conf")
	if err := os.WriteFile(conf, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteEnforcedReadPaths(project, []string{outside}); err != nil {
		t.Fatal(err)
	}
	for _, pat := range []string{"**", "**.conf"} {
		if deny, _ := HookDecision(project, "Glob", map[string]any{"path": outside, "pattern": pat}, false); !deny {
			t.Errorf("allowed Glob %q outside the project", pat)
		}
	}
	if deny, _ := HookDecision(project, "Glob", map[string]any{"path": project, "pattern": "**"}, false); deny {
		t.Error("refused Glob ** inside the project")
	}
	if deny, _ := HookDecision(project, "Bash", map[string]any{"command": "cat " + conf}, false); deny {
		t.Fatal("the read folder did not apply without the strict override")
	}
	if deny, _ := HookDecision(project, "Bash", map[string]any{"command": "cat " + conf}, true); !deny {
		t.Error("the strict override still let a read folder through (Bash)")
	}
	if deny, _ := HookDecision(project, "Read", map[string]any{"file_path": conf}, true); !deny {
		t.Error("the strict override still let a read folder through (Read)")
	}
	// The project's own dot-folders are governed by the in-project rules, not the read-folder dot rule.
	if err := os.MkdirAll(filepath.Join(project, ".github"), 0o700); err != nil {
		t.Fatal(err)
	}
	wf := filepath.Join(project, ".github", "ci.yml")
	if err := os.WriteFile(wf, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if deny, _ := HookDecision(project, "Read", map[string]any{"file_path": wf}, false); deny {
		t.Error("refused a dot-folder file inside the project")
	}
	if deny, _ := HookDecision(project, "Bash", map[string]any{"command": "cat " + wf}, false); deny {
		t.Error("refused cat of a dot-folder file inside the project")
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
	// Claude's Glob runs ripgrep --files --glob, where a pattern without a slash (`*.conf`, `*`) matches at any depth:
	// outside the project every Glob is a tree walk.
	for _, pat := range []string{"*.conf", "*", "app.conf"} {
		if deny, _ := HookDecision(project, "Glob", map[string]any{"path": outside, "pattern": pat}, false); !deny {
			t.Errorf("allowed Glob %q in a read folder outside the project", pat)
		}
	}
	if deny, _ := HookDecision(project, "Glob", map[string]any{"path": project, "pattern": "*.go"}, false); deny {
		t.Error("refused a Glob inside the project")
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

// Windows profiles: C:\Users, a profile in it, the same seen from WSL (/mnt/c/Users), and the daemon user's own
// profile and its parents, in any case. A folder inside a profile is fine.
func TestReadPathRefusedWindowsProfiles(t *testing.T) {
	t.Setenv("USERPROFILE", "/srv/winprofiles/me")
	for dir, refused := range map[string]bool{
		`C:\Users`: true, `C:\Users\alice`: true, `c:\users\Alice`: true, "C:/Users/alice": true, `D:\`: true,
		"/mnt/c/Users/alice": true, "/mnt/C/USERS": true, "/mnt/d/users/bob": true, "/mnt/c": true,
		"/srv/winprofiles/me": true, "/srv/winprofiles": true, "/SRV/WinProfiles/Me": true,
		`C:\Users\alice\logs`: false, "/mnt/c/Users/alice/logs": false, "/srv/winprofiles/me/logs": false, "/mnt/data/logs": false,
	} {
		if got := readPathRefused(dir) != ""; got != refused {
			t.Errorf("readPathRefused(%q) refused=%v, want %v", dir, got, refused)
		}
	}
}

// A separate repository nested inside a bound project does not inherit the project's read folders; a plain
// subfolder does.
func TestNestedRepoDoesNotInheritReadFolders(t *testing.T) {
	cfg := t.TempDir()
	old := userConfigDir
	userConfigDir = func() (string, error) { return cfg, nil }
	t.Cleanup(func() { userConfigDir = old })
	project := t.TempDir()
	nested := filepath.Join(project, "vendor", "other")
	deeper := filepath.Join(nested, "src")
	plain := filepath.Join(project, "src", "pkg")
	for _, d := range []string{filepath.Join(nested, ".git"), deeper, plain, filepath.Join(project, ".git")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveBindings([]Binding{{Project: project, Tool: "claude", SessionID: "s-1"}}); err != nil {
		t.Fatal(err)
	}
	if got := ReadPolicyProject(plain); got != project {
		t.Errorf("plain subfolder: ReadPolicyProject = %q, want the project %q", got, project)
	}
	for _, d := range []string{nested, deeper} {
		if got := ReadPolicyProject(d); got != filepath.Clean(d) {
			t.Errorf("nested repo %q: ReadPolicyProject = %q, want itself", d, got)
		}
	}
	// a .git FILE (a worktree or submodule) marks a repository root too
	sub := filepath.Join(project, "mod")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadPolicyProject(sub); got != sub {
		t.Errorf("submodule: ReadPolicyProject = %q, want itself", got)
	}
}

// The daemon user's own ~/Library holds keychains, cookies and app data on macOS.
func TestOwnLibraryIsSensitive(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home folder")
	}
	for p, want := range map[string]bool{
		filepath.Join(home, "Library", "Cookies", "Cookies.binarycookies"): true, filepath.Join(home, "Library"): true,
		filepath.Join(home, "work", "Library", "x"): false,
	} {
		if got := sensitiveReadPath(p); got != want {
			t.Errorf("sensitiveReadPath(%q) = %v, want %v", p, got, want)
		}
	}
}

// Only Share2Us's own state folders are secret, not any folder called share2us (the owner's workspace).
func TestShare2usStateFoldersOnly(t *testing.T) {
	cfg := t.TempDir()
	old := userConfigDir
	userConfigDir = func() (string, error) { return cfg, nil }
	t.Cleanup(func() { userConfigDir = old })
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	for p, want := range map[string]bool{
		"/srv/work/Projects/share2us/README.md":         false,
		"/srv/work/share2us/repos/cli/main.go":          false,
		filepath.Join(cfg, "share2us", "bindings.json"): true,
		filepath.Join(cfg, "share2us"):                  true,
		filepath.Join(data, "share2us", "x"):            true,
	} {
		if got := sensitiveReadPath(p); got != want {
			t.Errorf("sensitiveReadPath(%q) = %v, want %v", p, got, want)
		}
	}
	if c, err := os.UserCacheDir(); err == nil {
		if !sensitiveReadPath(filepath.Join(c, "share2us", "daemon.log")) {
			t.Error("the Share2Us cache folder is readable")
		}
	}
}
