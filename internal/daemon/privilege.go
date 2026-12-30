// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// Privilege is how much an injected run may do, chosen PER AGENT by the machine's
// owner (ADR-041 §6). It used to be one `--agent-strict` flag for every runner on
// the machine, which could not express the thing the design needs: a locked-down
// QA agent and a deploying devops agent side by side on one laptop.
//
// The P0 prototype is the evidence (docs/ideas/inbox/p0-orchestration-run.md, F1):
// Codex could not push, and the reason was not Codex — it was our adapter
// hardcoding `workspace-write` from a machine-wide flag. Agents may legitimately
// run with full privilege on their owner's laptop or an SSH session.
type Privilege string

const (
	// PrivilegeRestricted is read-only: Claude `plan`, Codex `read-only`,
	// Gemini `plan`. What `--agent-strict` used to mean.
	PrivilegeRestricted Privilege = "restricted"
	// PrivilegeStandard is the DEFAULT and is unchanged from ADR-036: edit inside
	// the workspace, no network, baseline denies (push/delete/network) enforced.
	PrivilegeStandard Privilege = "standard"
	// PrivilegePrivileged is the explicit opt-out an owner sets for an agent that
	// is supposed to deploy: network and pushes allowed, baseline denies dropped.
	// It never reaches a tool's "no guardrails at all" mode (Claude
	// bypassPermissions, Gemini yolo) — see privilegedNote in the adapters.
	PrivilegePrivileged Privilege = "privileged"
)

// rank orders privileges so the most restrictive can win a conflict.
func (p Privilege) rank() int {
	switch p {
	case PrivilegeRestricted:
		return 0
	case PrivilegePrivileged:
		return 2
	default:
		return 1
	}
}

// Valid reports whether p is a privilege we understand. An unknown value in a
// policy file is treated as absent rather than as an escalation.
func (p Privilege) Valid() bool {
	switch p {
	case PrivilegeRestricted, PrivilegeStandard, PrivilegePrivileged:
		return true
	}
	return false
}

// tightest returns the most restrictive of the given privileges, ignoring empties.
// Every source can TIGHTEN and only the enforced file can LOOSEN, which is what
// makes an in-repo policy safe to read at all (see AgentPolicy).
func tightest(ps ...Privilege) Privilege {
	out := PrivilegeStandard
	seen := false
	for _, p := range ps {
		if !p.Valid() {
			continue
		}
		if !seen || p.rank() < out.rank() {
			out, seen = p, true
		}
	}
	return out
}

// agentPolicyFile is the on-disk shape. Only `privilege` is read today; the file
// is where an agent's rules and disclosure policy will join it (ADR-041 §5).
type agentPolicyFile struct {
	// Project is written on create purely so a human can tell the directories
	// apart; nothing reads it.
	Project   string `yaml:"project,omitempty"`
	Privilege string `yaml:"privilege"`
	// ReadPaths are folders outside the project a delivered prompt may read without asking (owner, 2026-12-30):
	// a homelab agent reads /etc or /var/log all the time. Only the enforced file is read for them (the in-repo file
	// could widen what the agent may read), and sensitive paths stay refused inside them (sensitiveReadPath).
	ReadPaths stringList `yaml:"read_paths,omitempty"`
}

// EnforcedPolicyPath is where the policy the daemon OBEYS lives: outside the
// agent's writable tree, keyed by the project directory (ADR-041 §5, Q119).
//
// It is deliberately not inside the repo. An agent runs with write access to its
// own project, so a policy it can edit is a policy it can widen — and `.s2u/`
// inside a git clone also gets committed, which is fine for team defaults and
// wrong for anything enforced.
func EnforcedPolicyPath(projectDir string) (string, error) {
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "share2us", "agents", projectSlug(projectDir), "policy.yaml"), nil
}

// projectSlug keys a policy directory by project path: a readable basename for
// humans plus a hash so two clones with the same basename never collide.
func projectSlug(projectDir string) string {
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		abs = projectDir
	}
	sum := sha256.Sum256([]byte(abs))
	name := filepath.Base(abs)
	if name == "." || name == string(filepath.Separator) || name == "" {
		name = "project"
	}
	return name + "-" + hex.EncodeToString(sum[:])[:12]
}

// repoPolicyPath is the in-repo defaults file. It may only TIGHTEN (ADR-041 §5:
// "an in-repo .s2u/ may carry team defaults only").
func repoPolicyPath(projectDir string) string {
	if projectDir == "" {
		return ""
	}
	return filepath.Join(projectDir, ".s2u", "policy.yaml")
}

// policyWarn reports, once per file version, a policy file that does not parse (the daemon sets it to its log).
var policyWarn struct {
	mu   sync.Mutex
	f    func(format string, args ...any)
	seen map[string]string
}

// SetPolicyWarn sets where unparsable policy files are reported (the daemon's log); nil turns it off.
func SetPolicyWarn(f func(format string, args ...any)) {
	policyWarn.mu.Lock()
	defer policyWarn.mu.Unlock()
	policyWarn.f, policyWarn.seen = f, map[string]string{}
}

func warnPolicyOnce(path, problem string) {
	key := problem
	if info, err := os.Stat(path); err == nil {
		key += info.ModTime().String() + fmt.Sprint(info.Size())
	}
	policyWarn.mu.Lock()
	defer policyWarn.mu.Unlock()
	if policyWarn.f == nil || policyWarn.seen[path] == key {
		return
	}
	policyWarn.seen[path] = key
	policyWarn.f("agent policy: %s", problem)
}

// PolicyProblems lists, one clear line each, the policy files for projectDir (the enforced files for it and for the
// project its read folders come from, and the in-repo file) that exist but cannot be read or parsed, or name no
// valid privilege. Such a file makes the agent restricted until it is fixed.
func PolicyProblems(projectDir string) []string {
	var out []string
	seen := map[string]bool{}
	check := func(path string, required bool) {
		if path == "" || seen[path] {
			return
		}
		seen[path] = true
		if _, problem := parsePolicyFile(path, required); problem != "" {
			out = append(out, problem)
		}
	}
	if p, err := EnforcedPolicyPath(projectDir); err == nil {
		check(p, true)
	}
	if p, err := EnforcedPolicyPath(ReadPolicyProject(projectDir)); err == nil {
		check(p, true)
	}
	check(repoPolicyPath(projectDir), false)
	return out
}

// stringList reads a YAML list of strings, or one string as a one-item list (`read_paths: /var/log`).
type stringList []string

func (l *stringList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*l = nil
		if s := strings.TrimSpace(n.Value); s != "" && n.Tag != "!!null" {
			*l = stringList{s}
		}
		return nil
	}
	var list []string
	if err := n.Decode(&list); err != nil {
		return err
	}
	*l = list
	return nil
}

// renameFile replaces a file by another (a variable so tests can make a write fail at the last step).
var renameFile = os.Rename

// writePolicyAtomic replaces path with data all at once: a temporary file in the same folder (created 0600) is
// written, synced and renamed over it, and the folder is synced where the platform allows. os.WriteFile truncated
// first, so a failed or concurrent write left an empty policy. On failure the old policy stays and the temp file goes.
func writePolicyAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".policy-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameFile(name, path); err != nil {
		return err
	}
	done = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync() // not supported on every platform (Windows); the rename has happened either way
		_ = d.Close()
	}
	return nil
}

// readPolicyFile returns the privilege declared by a policy file, "" when the file is missing (or, unless required,
// names no privilege). A file that exists but cannot be read, parsed or understood fails CLOSED to restricted: a
// corrupt policy, or one emptied by a failed write, must not fall back to the standard default. The enforced file
// is required to name its privilege (every write does); the in-repo file may leave it out.
func readPolicyFile(path string, required bool) Privilege {
	p, problem := parsePolicyFile(path, required)
	if problem != "" {
		warnPolicyOnce(path, problem)
	}
	return p
}

// parsePolicyFile is readPolicyFile's work, with a one-line description of the problem when the file fails closed.
func parsePolicyFile(path string, required bool) (Privilege, string) {
	const fix = "; the agent is restricted (read-only) until you fix it or set a level again with `s2u agent policy LEVEL`"
	if path == "" {
		return "", ""
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ""
	}
	if err != nil {
		return PrivilegeRestricted, fmt.Sprintf("%s cannot be read (%v)%s", path, err, fix)
	}
	var f agentPolicyFile
	if err := yaml.Unmarshal(raw, &f); err != nil {
		return PrivilegeRestricted, fmt.Sprintf("%s does not parse (%v)%s", path, err, fix)
	}
	p := Privilege(strings.ToLower(strings.TrimSpace(f.Privilege)))
	if p == "" && !required {
		return "", ""
	}
	if !p.Valid() {
		return PrivilegeRestricted, fmt.Sprintf("%s names no valid privilege (%q)%s", path, f.Privilege, fix)
	}
	return p, ""
}

// AgentPolicy resolves the privilege for one injected run in projectDir.
//
// Three sources, and the rule between them is asymmetric on purpose:
//   - the ENFORCED file (outside the tree) may loosen or tighten — it is the
//     owner speaking;
//   - the IN-REPO file may only tighten, because the agent can write it;
//   - forceRestricted (the daemon's `--agent-strict`) always wins, as a
//     machine-wide safety override.
//
// With no files at all this returns PrivilegeStandard, which is exactly what
// ADR-036 did before this existed.
func AgentPolicy(projectDir string, forceRestricted bool) Privilege {
	if forceRestricted {
		return PrivilegeRestricted
	}
	enforced := PrivilegeStandard
	if path, err := EnforcedPolicyPath(projectDir); err == nil {
		if p := readPolicyFile(path, true); p.Valid() {
			enforced = p
		}
	}
	return tightest(enforced, readPolicyFile(repoPolicyPath(projectDir), false))
}

// WriteEnforcedPolicy records an agent's privilege for projectDir. This is the
// owner's act, run from their own shell — never something an injected run can do
// (the enforced file sits outside the project the agent can write).
func WriteEnforcedPolicy(projectDir string, p Privilege) (string, error) {
	if !p.Valid() {
		return "", os.ErrInvalid
	}
	path, err := EnforcedPolicyPath(projectDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	abs, aerr := filepath.Abs(projectDir)
	if aerr != nil {
		abs = projectDir
	}
	f := readEnforcedFile(path)
	f.Project, f.Privilege = abs, string(p)
	out, err := yaml.Marshal(f)
	if err != nil {
		return "", err
	}
	header := "# Share2Us agent policy (ADR-041 §6). The daemon reads this; the agent cannot.\n" +
		"# privilege: restricted | standard | privileged\n"
	if err := writePolicyAtomic(path, append([]byte(header), out...)); err != nil {
		return "", err
	}
	return path, nil
}

// readEnforcedFile returns the enforced policy file's contents (zero value when missing or malformed).
func readEnforcedFile(path string) agentPolicyFile {
	var f agentPolicyFile
	if raw, err := os.ReadFile(path); err == nil {
		_ = yaml.Unmarshal(raw, &f)
	}
	return f
}

// ReadPolicyProject is the project whose read folders apply in dir: the bound agent project that contains dir (the
// longest, when bindings nest), else dir itself. A session that cd'ed into a subfolder keeps its project's folders,
// and a separate repo below a project never inherits them unless it is that project's own session.
func ReadPolicyProject(dir string) string {
	// `--project .` from a subfolder: absolute first, so it maps to the bound root and the .git walk below ends.
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	dir = filepath.Clean(dir)
	best := ""
	if list, err := LoadBindings(); err == nil {
		for _, b := range list {
			p := filepath.Clean(b.Project)
			if b.Project == "" || len(p) <= len(best) {
				continue
			}
			if p == dir || insideDirLexical(dir, p) {
				best = p
			}
		}
	}
	if best == "" {
		return dir
	}
	// A repository root (a .git folder, or a .git file for a worktree or submodule) between dir and the bound project
	// is a separate repo: it does not inherit the project's read folders.
	for d := dir; d != best && insideDirLexical(d, best); d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return dir
		}
	}
	return best
}

// EnforcedReadPaths returns the folders outside the project its agent may read without asking (see
// ReadPolicyProject for which project's). Only absolute, clean entries are kept; anything else is ignored.
func EnforcedReadPaths(dir string) []string {
	path, err := EnforcedPolicyPath(ReadPolicyProject(dir))
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range readEnforcedFile(path).ReadPaths {
		if filepath.IsAbs(p) && filepath.Clean(p) == p && ReadPathRefused(p) == "" {
			out = append(out, p)
		}
	}
	return out
}

// ReadPathRefused says why dir may not be added as a read folder ("" when it may). The folder is judged as spelled and,
// when it exists, as resolved (a link to /home/alice is /home/alice); macOS and Windows ignore case (/users/bob).
func ReadPathRefused(dir string) string {
	if !filepath.IsAbs(dir) {
		return "use an absolute path"
	}
	clean := filepath.Clean(dir)
	if why := readPathRefused(clean); why != "" {
		return why
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != clean {
		return readPathRefused(filepath.Clean(resolved))
	}
	return ""
}

// windowsProfileFolder: a drive (`c:`, `/mnt/c`), its Users folder or a profile directly in it, lower-cased, `/`-separated.
var windowsProfileFolder = regexp.MustCompile(`^([a-z]:|/mnt/[a-z])(/users(/[^/]+)?)?$`)

// pathsIgnoreCase: the platform's file systems ignore case (a variable so tests can check the folding anywhere).
var pathsIgnoreCase = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// foldCase lower-cases a path where the file system ignores case, so a check cannot be dodged by spelling.
func foldCase(p string) string {
	if pathsIgnoreCase {
		return strings.ToLower(p)
	}
	return p
}

func readPathRefused(clean string) string {
	if why := readPathBreadth(clean); why != "" {
		return why
	}
	if sensitiveReadPath(clean) {
		return "that folder holds secrets, so it stays refused"
	}
	return ""
}

// readPathBreadth: readPathRefused's rules for a folder too broad to read as a whole, without the secret-path rule.
func readPathBreadth(clean string) string {
	if clean == filepath.VolumeName(clean)+string(filepath.Separator) {
		return "the whole disk is too broad; name the folders, for example /etc or /var/log"
	}
	// Windows profiles, also as WSL sees them, in any case: a drive, its Users folder or a profile in it.
	if windowsProfileFolder.MatchString(strings.TrimRight(strings.ToLower(strings.ReplaceAll(clean, `\`, "/")), "/")) {
		return "that folder is a drive, its Users folder or a user's profile (keys and tokens); name a folder inside a profile"
	}
	folded := foldCase(clean)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if h := foldCase(filepath.Clean(home)); folded == h || insideDirLexical(h, folded) {
			return "that folder holds your home folder (keys and tokens); name a folder inside it"
		}
	}
	if profile := os.Getenv("USERPROFILE"); profile != "" {
		low := func(p string) string { return strings.ToLower(filepath.Clean(p)) }
		if p := low(profile); low(clean) == p || insideDirLexical(p, low(clean)) {
			return "that folder holds your Windows profile (keys and tokens); name a folder inside it"
		}
	}
	for _, homes := range []string{"/home", "/Users", "/root"} {
		homes = foldCase(homes)
		if folded == homes || insideDirLexical(homes, folded) {
			return "that folder holds users' home folders; name a folder inside one"
		}
		if homes != "/root" && filepath.Dir(folded) == homes {
			return "that is a whole home folder (it holds keys and tokens); name a folder inside it"
		}
	}
	for _, broad := range []string{"/var", "/usr", "/opt", "/srv", "/mnt", "/media", "/private", "/private/var", "/run"} {
		if folded == foldCase(broad) {
			return "that folder is too broad; name the folder you need inside it (for example /var/log)"
		}
	}
	return ""
}

// readPathTooBroad: the breadth rules of readPathRefused (a disk, the homes folder, a whole home or profile, /var),
// as spelled and resolved. A grant's folder is judged by these; its secrets are judged below it (sensitivePathBelow),
// so `Edit ~/.config/nvim/` stays a folder that can be granted.
func readPathTooBroad(dir string) string {
	if !filepath.IsAbs(dir) && !strings.HasPrefix(filepath.ToSlash(dir), "/") {
		return ""
	}
	clean := filepath.Clean(dir)
	if why := readPathBreadth(clean); why != "" {
		return why
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != clean {
		return readPathBreadth(filepath.Clean(resolved))
	}
	return ""
}

// WriteEnforcedReadPaths stores the read folders for projectDir, keeping its privilege. The owner's act, from their
// own shell, like WriteEnforcedPolicy.
func WriteEnforcedReadPaths(projectDir string, dirs []string) (string, error) {
	for _, d := range dirs {
		if ReadPathRefused(d) != "" {
			return "", os.ErrInvalid
		}
	}
	projectDir = ReadPolicyProject(projectDir)
	path, err := EnforcedPolicyPath(projectDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	// Never write over a file that does not parse: the owner's hand edit would be lost.
	if raw, rerr := os.ReadFile(path); rerr == nil {
		var probe agentPolicyFile
		if uerr := yaml.Unmarshal(raw, &probe); uerr != nil {
			return "", fmt.Errorf("%s does not parse (%v); fix or remove it, then try again", path, uerr)
		}
	}
	f := readEnforcedFile(path)
	// Keep the privilege as it reads now: standard when there is no file yet, restricted when it is unreadable.
	f.Privilege = string(PrivilegeStandard)
	if p := readPolicyFile(path, true); p != "" {
		f.Privilege = string(p)
	}
	if abs, aerr := filepath.Abs(projectDir); aerr == nil {
		f.Project = abs
	}
	f.ReadPaths = dirs
	out, err := yaml.Marshal(f)
	if err != nil {
		return "", err
	}
	header := "# Share2Us agent policy (ADR-041 §6). The daemon reads this; the agent cannot.\n" +
		"# privilege: restricted | standard | privileged\n" +
		"# read_paths: folders outside the project the agent may read without asking\n"
	if err := writePolicyAtomic(path, append([]byte(header), out...)); err != nil {
		return "", err
	}
	return path, nil
}
