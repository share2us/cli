// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"os"
	"path/filepath"
	"strings"
)

// readableBy says whether a delivered prompt may read path: inside the project, or inside one of the owner's read
// folders (EnforcedReadPaths) when it is not a sensitive path. The path is resolved (symlinks followed) before the
// sensitive check, so a link inside /etc to ~/.ssh is still refused.
func readableBy(cwd string, readDirs []string, path string) bool {
	if insideDir(cwd, path) {
		return true
	}
	if len(readDirs) == 0 || !filepath.IsAbs(path) {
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
// opens them up.
var sensitiveDirs = map[string]bool{
	".ssh": true, ".gnupg": true, ".aws": true, ".azure": true, ".kube": true, ".docker": true, ".password-store": true,
	"gcloud": true, "share2us": true, ".terraform.d": true, "keyrings": true, "credentials": true, "secrets": true,
}

// sensitiveFiles: file names that hold secrets wherever they are.
var sensitiveFiles = map[string]bool{
	"shadow": true, "shadow-": true, "gshadow": true, "gshadow-": true, "sudoers": true, ".netrc": true,
	".git-credentials": true, ".pgpass": true, ".my.cnf": true, "credentials": true, "credentials.json": true,
	"id_rsa": true, "id_ecdsa": true, "id_ed25519": true, "id_dsa": true, "master.key": true, "secrets.yaml": true,
	"secrets.yml": true, "secrets.json": true, "token": true, ".npmrc": true, ".pypirc": true, "debian.cnf": true,
	"opasswd": true, "chap-secrets": true, "pap-secrets": true, "tailscaled.state": true,
}

// sensitiveReadPath refuses secret-shaped paths: the folders and files above, .env files, private keys and
// certificates' keys, /proc and /sys (process environments), /root and /etc/sudoers.d, /etc/ssl/private.
func sensitiveReadPath(p string) bool {
	if p == "" {
		return true
	}
	// Compared in lower case: macOS and Windows file systems ignore case, so `/etc/SSL/Private` is the same folder.
	// On Linux this only refuses a few more look-alike names.
	slash := strings.ToLower(filepath.ToSlash(p))
	// macOS: /etc, /var and /tmp live under /private; a resolved path is checked as the familiar one too.
	trimmed := strings.TrimPrefix(slash, "/private")
	for _, prefix := range []string{"/proc", "/sys", "/root", "/etc/sudoers.d", "/etc/ssl/private", "/var/lib/sss", "/run/secrets",
		"/etc/wireguard", "/etc/NetworkManager/system-connections", "/var/lib/docker", "/var/lib/containers", "/etc/ipsec.d",
		"/etc/letsencrypt", "/etc/kubernetes", "/etc/rancher", "/var/lib/rancher", "/var/lib/kubelet", "/var/backups",
		"/etc/docker", "/var/lib/postgresql", "/var/lib/mysql", "/var/lib/tailscale", "/etc/pki", "/etc/cloudflared",
		"/var/lib/acme", "/etc/ppp", "/dev"} {
		prefix = strings.ToLower(prefix)
		for _, cand := range []string{slash, trimmed} {
			if cand == prefix || strings.HasPrefix(cand, prefix+"/") {
				return true
			}
		}
	}
	// Inside any home folder, dotfiles and dot-folders hold shell history, tokens and app credentials (~/.config/gh,
	// ~/.bash_history): refused, for every user, not only the one running the daemon.
	homes := []string{"/home/", "/users/"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homes = append(homes, strings.ToLower(filepath.ToSlash(filepath.Clean(home)))+"/")
	}
	for _, h := range homes {
		rest, ok := strings.CutPrefix(trimmed, h)
		if !ok {
			continue
		}
		parts := strings.Split(rest, "/")
		if h == "/home/" || h == "/users/" {
			parts = parts[1:] // the user's own folder name
		}
		for _, part := range parts {
			if strings.HasPrefix(part, ".") {
				return true
			}
		}
	}
	parts := strings.Split(strings.ToLower(slash), "/")
	for i, part := range parts {
		last := i == len(parts)-1
		if sensitiveDirs[part] && !last {
			return true
		}
		if !last {
			continue
		}
		if sensitiveFiles[part] || sensitiveDirs[part] || part == ".env" || strings.HasPrefix(part, ".env.") ||
			strings.HasSuffix(part, ".key") || strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".p12") ||
			strings.HasSuffix(part, ".pfx") || strings.HasSuffix(part, ".kdbx") || strings.HasSuffix(part, "_key") ||
			strings.HasPrefix(part, "ssh_host_") || strings.HasSuffix(part, ".keytab") || strings.HasPrefix(part, "id_rsa") ||
			strings.HasPrefix(part, "id_ed25519") || strings.HasPrefix(part, "id_ecdsa") {
			return true
		}
	}
	return false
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
