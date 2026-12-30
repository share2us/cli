// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// readableBy says whether a delivered prompt may read path: inside the project, or inside one of the owner's read
// folders (EnforcedReadPaths) when it is not a sensitive path. The path is resolved (symlinks followed) before the
// sensitive check, so a link inside /etc to ~/.ssh is still refused.
func readableBy(cwd string, readDirs []string, path string) bool {
	if insideDir(cwd, path) {
		return true
	}
	// Outside the project a `..` is not followed: after a folder link it leaves the link's target, not its folder.
	if len(readDirs) == 0 || !filepath.IsAbs(path) || hasDotDot(path) {
		return false
	}
	resolved, err := resolvedOrParent(path)
	if err != nil || sensitiveReadPath(filepath.Clean(path)) || sensitiveReadPath(resolved) {
		return false
	}
	for _, d := range readDirs {
		if insideDir(d, path) {
			return true
		}
	}
	return false
}

// sensitiveDirs: folders (anywhere in a path) that hold keys, tokens or Share2Us's own state. A read folder never
// opens them up. These lists (and the prefixes and name patterns in sensitiveReadPath) are best-effort: they name the
// usual places secrets live, not every place; the owner's read folders should still be narrow.
var sensitiveDirs = map[string]bool{
	".ssh": true, ".gnupg": true, ".aws": true, ".azure": true, ".kube": true, ".docker": true, ".password-store": true,
	"gcloud": true, ".terraform.d": true, "keyrings": true, "credentials": true, "secrets": true,
	"appdata": true, // Windows: app tokens and browser profiles
}

// secretStores: folders that are credential stores whoever named them; no grant opens one, above or below it. The
// other sensitiveDirs (`secrets`, `credentials`, `appdata`) are judged only below a granted folder. The portal
// mirrors this list.
var secretStores = map[string]bool{".ssh": true, ".aws": true, ".gnupg": true, ".kube": true, ".docker": true,
	".password-store": true, "gcloud": true, "keyrings": true, ".azure": true, ".terraform.d": true}

func secretStoreDir(name string) bool { return secretStores[name] }

// sensitiveFiles: file names that hold secrets wherever they are (best-effort, see sensitiveDirs).
var sensitiveFiles = map[string]bool{
	"shadow": true, "shadow-": true, "gshadow": true, "gshadow-": true, "sudoers": true, ".netrc": true,
	".git-credentials": true, ".pgpass": true, ".my.cnf": true, "credentials": true, "credentials.json": true,
	"id_rsa": true, "id_ecdsa": true, "id_ed25519": true, "id_dsa": true, "master.key": true, "secrets.yaml": true,
	"secrets.yml": true, "secrets.json": true, "token": true, ".npmrc": true, ".pypirc": true, "debian.cnf": true,
	"opasswd": true, "chap-secrets": true, "pap-secrets": true, "tailscaled.state": true, ".htpasswd": true, "htpasswd": true,
	"sasl_passwd": true, "sasl_passwd.db": true, "master.passwd": true, "spwd.db": true, "pwd.db": true,
	"rclone.conf": true, "initial_root_password": true, "gitlab-secrets.json": true, "passwd.client": true,
	"rsyncd.secrets": true, "cifs-credentials": true, "ldap.secret": true, "pam_ldap.secret": true,
}

// share2usStateDirs: Share2Us's state folders, lower case and `/`-separated: <base>/share2us for the daemon's config
// folder, the platform config and cache folders, the XDG data and state folders (or ~/.local/share, ~/.local/state)
// and, on Windows, %APPDATA% and %LOCALAPPDATA%.
func share2usStateDirs() []string {
	var bases []string
	for _, f := range []func() (string, error){userConfigDir, os.UserConfigDir, os.UserCacheDir} {
		if b, err := f(); err == nil && b != "" {
			bases = append(bases, b)
		}
	}
	home, _ := os.UserHomeDir()
	for env, def := range map[string]string{"XDG_DATA_HOME": ".local/share", "XDG_STATE_HOME": ".local/state"} {
		if b := os.Getenv(env); b != "" {
			bases = append(bases, b)
		} else if home != "" {
			bases = append(bases, filepath.Join(home, filepath.FromSlash(def)))
		}
	}
	for _, env := range []string{"APPDATA", "LOCALAPPDATA"} {
		if b := os.Getenv(env); b != "" {
			bases = append(bases, b)
		}
	}
	out := make([]string, 0, len(bases))
	for _, b := range bases {
		out = append(out, strings.ToLower(filepath.ToSlash(filepath.Join(filepath.Clean(b), "share2us"))))
	}
	return out
}

// privateName: a file or folder name (lower case) shaped like a key, a certificate's key, a password store, an env
// file or a credentials file, wherever it is: id_rsa*, *.pem, *.key, *.p12, *.pfx, *.kdbx, *.keyring, *.env,
// *.secret(s), and any name holding "credentials". Best-effort, like the lists above.
func privateName(name string) bool {
	for _, p := range []string{"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	for _, s := range []string{".pem", ".key", ".p12", ".pfx", ".kdbx", ".keyring", ".env", ".secret", ".secrets"} {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return strings.Contains(name, "credentials")
}

// dotSegment: a dotfile or dot-folder name (`.ssh`, `.env`), not `.` or `..`.
func dotSegment(name string) bool {
	return strings.HasPrefix(name, ".") && strings.Trim(name, ".") != ""
}

// shadowCopy: the password databases and their backup copies (shadow.bak, shadow.old, gshadow-, shadow~).
var shadowCopy = regexp.MustCompile(`^g?shadow([-.~_].*)?$`)

// macLibrary: a Library folder directly in a macOS home (/users/<name>/library), lower case.
var macLibrary = regexp.MustCompile(`^/users/[^/]+/library(/|$)`)

// refusedPrefixes: system folders that hold secrets or process state (best-effort, like the lists above). A variable
// so a test can add a temporary folder as a stand-in for one (/root).
var refusedPrefixes = []string{"/proc", "/sys", "/root", "/etc/sudoers.d", "/etc/ssl/private", "/var/lib/sss", "/run/secrets",
	"/etc/wireguard", "/etc/NetworkManager/system-connections", "/var/lib/docker", "/var/lib/containers", "/etc/ipsec.d",
	"/etc/letsencrypt", "/etc/kubernetes", "/etc/rancher", "/var/lib/rancher", "/var/lib/kubelet", "/var/backups",
	"/etc/docker", "/var/lib/postgresql", "/var/lib/mysql", "/var/lib/tailscale", "/etc/pki", "/etc/cloudflared",
	"/var/lib/acme", "/etc/ppp", "/dev", "/var/lib/samba/private", "/etc/openvpn", "/etc/pve/priv", "/etc/gitlab",
	"/var/lib/redis", "/etc/wpa_supplicant"}

// homeRootPrefixes: the refused folders that are a user's home: a folder granted strictly below one covers its
// files (the name rules still apply below it). A variable for the same reason as refusedPrefixes.
var homeRootPrefixes = []string{"/root"}

// grantFolderRefused: is a folder (or file) path, as a grant's prefix, inside a refused system folder, so that the
// grant could cover nothing below it, or a home root itself? Judged as a harmless name below it would be.
func grantFolderRefused(p string) bool {
	p = filepath.Clean(strings.TrimSpace(p))
	// A leading slash counts on Windows too (`/proc`, `/root` as a grant names them).
	return (filepath.IsAbs(p) || strings.HasPrefix(filepath.ToSlash(p), "/")) && sensitivePathBelow(filepath.Join(p, "x"), p)
}

// sensitiveReadPath refuses secret-shaped paths: the folders and files above, .env files, private keys and
// certificates' keys, /proc and /sys (process environments), /root and /etc/sudoers.d, /etc/ssl/private.
func sensitiveReadPath(p string) bool {
	return sensitivePathBelow(p, "")
}

// sensitivePathBelow is sensitiveReadPath for a path inside a folder the owner granted: the name rules (dot-folders,
// secret names and folders) look only below that folder (`Edit ~/.config/nvim/` covers init.lua), and a system-folder
// rule (/root, /etc/ssl/private, Share2Us's state, ~/Library) applies unless the granted folder is itself inside it.
func sensitivePathBelow(p, granted string) bool {
	if p == "" {
		return true
	}
	// Compared in lower case: macOS and Windows file systems ignore case, so `/etc/SSL/Private` is the same folder.
	// On Linux this only refuses a few more look-alike names.
	slash := strings.ToLower(filepath.ToSlash(p))
	// macOS: /etc, /var and /tmp live under /private; a resolved path is checked as the familiar one too.
	trimmed := strings.TrimPrefix(slash, "/private")
	// For a folder the owner granted, the name rules look only below it, and a system-folder rule applies only when
	// the granted folder is not itself inside that system folder (`Edit /root/infra/` for an agent running as root).
	below := ""
	if granted != "" {
		gSlash := strings.ToLower(filepath.ToSlash(filepath.Clean(granted)))
		gTrim := strings.TrimPrefix(gSlash, "/private")
		if rest, ok := strings.CutPrefix(trimmed, strings.TrimRight(gTrim, "/")+"/"); ok {
			below = rest
		} else if rest, ok := strings.CutPrefix(slash, strings.TrimRight(gSlash, "/")+"/"); ok {
			below = rest
		} else {
			granted = "" // not below the grant: judged whole
		}
	}
	// The system folders (systemFolderRefused): only a home root lets a folder granted strictly below it use its files.
	if systemFolderRefused(p, granted) {
		return true
	}
	// Dotfiles and dot-folders hold shell history, tokens and app credentials (~/.config/gh, ~/.bash_history), in
	// every user's home and in service users' homes elsewhere (/var/lib/jenkins/.config/gh): refused anywhere outside
	// the project. The project's own dot-folders never reach here (readableBy allows the project first).
	namePart := trimmed
	if granted != "" {
		namePart = below
	}
	for _, part := range strings.Split(namePart, "/") {
		if dotSegment(part) {
			return true
		}
	}
	// A secret store (.ssh, .aws, .gnupg, gcloud, keyrings...) anywhere in the path, above or below the granted
	// folder: no grant opens one (`Read ~/.ssh/` never reaches known_hosts or config).
	for _, part := range strings.Split(trimmed, "/") {
		if secretStoreDir(part) {
			return true
		}
	}
	return secretNames(namePart)
}

// systemFolderRefused: sensitivePathBelow's folder rules, which hold whatever the names: refusedPrefixes (a home root
// only for a folder granted strictly below it), Share2Us's own state and macOS's ~/Library. Inside the project they
// still apply, with the project root as the granted folder (a project under /root is its owner's; one under /proc
// is not a place to read).
func systemFolderRefused(p, granted string) bool {
	slash := strings.ToLower(filepath.ToSlash(p))
	trimmed := strings.TrimPrefix(slash, "/private")
	within := func(c, prefix string) bool { return c == prefix || strings.HasPrefix(c, prefix+"/") }
	gSlash, gTrim := "", ""
	if granted != "" {
		gSlash = strings.ToLower(filepath.ToSlash(filepath.Clean(granted)))
		gTrim = strings.TrimPrefix(gSlash, "/private")
		_, ok1 := strings.CutPrefix(trimmed, strings.TrimRight(gTrim, "/")+"/")
		_, ok2 := strings.CutPrefix(slash, strings.TrimRight(gSlash, "/")+"/")
		if !ok1 && !ok2 {
			granted, gSlash, gTrim = "", "", "" // not below the grant: judged whole
		}
	}
	refused := func(prefix string) bool {
		if !within(slash, prefix) && !within(trimmed, prefix) {
			return false
		}
		if granted == "" {
			return true
		}
		for _, h := range homeRootPrefixes {
			if strings.ToLower(filepath.ToSlash(h)) == prefix &&
				(strings.HasPrefix(gSlash, prefix+"/") || strings.HasPrefix(gTrim, prefix+"/")) {
				return false
			}
		}
		return true
	}
	for _, prefix := range refusedPrefixes {
		if refused(strings.ToLower(filepath.ToSlash(prefix))) {
			return true
		}
	}
	// Share2Us's own state (bindings, policies, keys, logs), not any folder that happens to be called share2us.
	for _, d := range share2usStateDirs() {
		if refused(d) {
			return true
		}
	}
	// macOS: ~/Library holds keychains, cookies, mail, messages and every app's data, for every user.
	if macLibrary.MatchString(trimmed) {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if refused(strings.ToLower(filepath.ToSlash(filepath.Join(filepath.Clean(home), "Library")))) {
			return true
		}
	}
	return false
}

// secretNames: a lower-case, slash-separated path holds a secret-shaped name: a private key or token name
// (privateName), a secrets folder on the way (sensitiveDirs), or a secret file at its end (.env, .env.*, keys,
// keytabs, shadow copies).
func secretNames(namePart string) bool {
	parts := strings.Split(namePart, "/")
	for i, part := range parts {
		if privateName(part) {
			return true
		}
		last := i == len(parts)-1
		if sensitiveDirs[part] && !last {
			return true
		}
		if !last {
			continue
		}
		// Round 26: direnv, MCP, Wrangler and Terraform files that hold tokens, and Claude's local settings.
		if part == ".envrc" || part == ".mcp.json" || part == ".dev.vars" || strings.HasSuffix(part, ".tfvars") ||
			strings.HasSuffix(part, ".tfvars.json") || strings.HasPrefix(part, "terraform.tfstate") ||
			part == "settings.local.json" && i > 0 && parts[i-1] == ".claude" {
			return true
		}
		if sensitiveFiles[part] || sensitiveDirs[part] || part == ".env" || strings.HasPrefix(part, ".env.") ||
			strings.HasSuffix(part, ".key") || strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".p12") ||
			strings.HasSuffix(part, ".pfx") || strings.HasSuffix(part, ".kdbx") || strings.HasSuffix(part, "_key") ||
			strings.HasPrefix(part, "ssh_host_") || strings.HasSuffix(part, ".keytab") || strings.HasPrefix(part, "id_rsa") ||
			strings.HasPrefix(part, "id_ed25519") || strings.HasPrefix(part, "id_ecdsa") ||
			strings.HasSuffix(part, ".keyring") || shadowCopy.MatchString(part) {
			return true
		}
	}
	return false
}

// projectSecretPath: a path inside the project (rel, from its root) that is secret-shaped. Unlike outside it, a
// dotfile or dot-folder is an ordinary file here (`.gitignore`, `.github/workflows/ci.yml`); a secret name, a credential
// store (sensitiveDirs, in secretNames, holds every secretStores name) or Git's own metadata (`.git/config`, whose
// settings can run programs) is not.
func projectSecretPath(rel string) bool {
	slash := strings.ToLower(filepath.ToSlash(filepath.Clean(rel)))
	for _, part := range strings.Split(slash, "/") {
		if gitMetadataSegment(part) {
			return true
		}
	}
	return secretNames(slash)
}

// insideDirLexical: p is dir or below it, comparing cleaned spellings only (for validating a configured folder).
func insideDirLexical(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "."
}

// isDirectory: path is an existing folder (a missing path is not one).
func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
