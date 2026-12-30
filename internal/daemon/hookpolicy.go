// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// The guardrails of a hop delivered into an open window (owner, 2026-09-29). A
// headless hop runs with --permission-mode and --disallowedTools; a prompt
// delivered live runs under the window's own mode, which may be auto. So the
// `s2u claude` session carries a PreToolUse hook (`s2u agent hook
// pre-tool-use`), and while a delivered hop is in progress in that session it
// applies the same policy: the compiled .s2u.rules denies, and read-only when
// the agent is restricted.

// fileEditTools are the tools Claude's Edit(...) rules cover.
var fileEditTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}

// hookFreeTools are local reads, search, and planning that a delivered hop may
// use without an approval. Subagents are excluded: their tool calls do not
// reliably inherit this session's guard.
var hookFreeTools = map[string]bool{
	"Read": true, "Glob": true, "Grep": true, "LS": true, "NotebookRead": true,
	"TodoWrite": true, "TodoRead": true, "ToolSearch": true,
}

var readToolPathKey = map[string]string{
	"Read": "file_path", "NotebookRead": "notebook_path",
	"Grep": "path", "Glob": "path", "LS": "path",
}

// HookDecision says whether the policy for cwd refuses this tool call, and why.
//
// Parity with a headless hop, whatever the window's mode (owner, 2026-09-29): a
// headless hop ran in acceptEdits (plan when restricted), so it could edit
// inside the project and run only the allowlisted reads, and anything else
// needed an approval nobody was there to give. A prompt delivered into an
// auto-mode window would otherwise run any command; this keeps it to what the
// headless hop could do.
func HookDecision(cwd, tool string, input map[string]any, forceRestricted bool) (deny bool, reason string) {
	return HookDecisionFrom(cwd, cwd, tool, input, forceRestricted)
}

// HookDecisionFrom is HookDecision for a command that runs in dir, which may differ from the project cwd (Codex's
// workdir): a read command's relative paths, and the folder it reads when it names none, are judged from dir; with dir
// unknown ("") a read command may name absolute paths only.
func HookDecisionFrom(cwd, dir, tool string, input map[string]any, forceRestricted bool) (deny bool, reason string) {
	return hookDecision(cwd, dir, false, tool, input, forceRestricted)
}

// HookDecisionRemote is HookDecision for a tool Codex runs on another machine (tool_target_is_remote): its folder is
// unknown, so relative paths are asked; the owner's read folders are this machine's, so none apply; and read paths
// are judged as spelled, inside the project or not, because this disk's links say nothing about that one.
// Edits keep this disk's checks (fail closed).
func HookDecisionRemote(cwd, tool string, input map[string]any, forceRestricted bool) (deny bool, reason string) {
	return hookDecision(cwd, "", true, tool, input, forceRestricted)
}

// inPlace: path is inside dir, by where it leads on this disk, or as spelled for a remote tool.
func inPlace(dir, path string, remote bool) bool {
	if !remote {
		return insideDir(dir, path)
	}
	// A remote disk's links are unknown, so a `..` (which may follow one) is not judged there.
	if dir == "" || !filepath.IsAbs(path) || hasDotDot(path) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// readableAt is readableBy, or for a remote tool inside the project as spelled: the owner's read folders are on this
// machine, so none apply there.
func readableAt(cwd string, readDirs []string, path string, remote bool) bool {
	if remote {
		return inPlace(cwd, path, true)
	}
	return readableBy(cwd, readDirs, path)
}

func hookDecision(cwd, dir string, remote bool, tool string, input map[string]any, forceRestricted bool) (deny bool, reason string) {
	priv := AgentPolicy(cwd, forceRestricted)
	policy := CompileRules(LoadRules(cwd), priv)
	for _, rule := range policy.DisallowedTools {
		// The protected-file globs are judged from the project root in the edit branch below (protectedProjectPath).
		if selfProtectionEdit(rule) {
			continue
		}
		if ruleMatches(rule, tool, input) {
			if rule == "Bash(git status:*)" || rule == "Bash(git blame:*)" {
				// Never allowed in a delivered prompt, whatever the privilege: they can run a program named in the
				// repository's own config (core.fsmonitor). Say that, not a generic "project rules" refusal.
				return true, "Share2Us: git status and git blame can run programs named in the repository's configuration, so they are not available to delivered prompts. Run it yourself if you want it."
			}
			return true, "Share2Us: this project's rules for delivered prompts do not allow " + describeRule(rule) + "."
		}
	}
	switch {
	case strings.HasPrefix(tool, "mcp__"+ChannelServerName+"__"):
		switch strings.TrimPrefix(tool, "mcp__"+ChannelServerName+"__") {
		case "report", "list_agents", "request_status", "channel_read", "request_consent", "consent_status", "suggest_run":
			return false, ""
		}
		return true, "Share2Us: a delivered prompt may not send to or cancel other agents' requests; report back to its sender instead."
	case tool == "Agent" || tool == "Task":
		return true, "Share2Us: a delivered prompt may not start a subagent because its tool calls may run outside this turn's guard."
	case fileEditTools[tool]:
		if priv == PrivilegeRestricted {
			return true, "Share2Us: this agent is read-only for delivered prompts, so it may not edit files."
		}
		paths := editPaths(input)
		if len(paths) == 0 {
			return true, "Share2Us: a delivered prompt must identify the file it edits."
		}
		for _, path := range paths {
			// A remote tool's edits keep this disk's checks too (fail closed): only its reads are judged as spelled.
			if !insideDir(cwd, path) {
				return true, "Share2Us: a delivered prompt may edit files only inside this project (" + cwd + ")."
			}
			if protectedProjectPath(cwd, cwd, path) {
				return true, "Share2Us: a delivered prompt may not edit agent instructions, hooks, auto-run files or Share2Us's settings."
			}
			if insideGitMetadata(cwd, path) {
				return true, "Share2Us: a delivered prompt may not edit Git metadata, which can change what allowed Git commands execute."
			}
		}
		return false, ""
	case tool == "Bash" && IsConsentCommand(cwd, bashCommand(input)):
		// Asking the owner for an OK is always allowed (ADR-055); it grants nothing itself.
		return false, ""
	case tool == "Bash" && IsSuggestRunCommand(bashCommand(input)):
		// Suggesting a command to the owner is always allowed (ADR-059); it runs nothing itself.
		return false, ""
	case tool == "Bash" && priv == PrivilegePrivileged:
		// The owner set this agent to privileged (network and pushes, for deploying):
		// only the deny rules above apply, as in a headless privileged hop. It used to
		// stay on the read-only list here, so privileged changed nothing for typed hops.
		return false, ""
	case tool == "Bash":
		allowed := policy.AllowedTools
		if priv == PrivilegeRestricted {
			// Plan mode made a headless restricted hop read-only, so the compiled
			// policy lists no reads for it; here the read list is the gate.
			allowed = hopReadOnly
		}
		cmd, _ := input["command"].(string)
		readDirs := readDirsFor(cwd, forceRestricted)
		// unsafeReadShell and the exact-grant whitelist both: no zsh `^` or `=word` glob gets past the read check.
		if unsafeReadShell(cmd) || !shellTextReadable(cmd) {
			return true, "Share2Us: delivered prompts may run only plain read commands without shell expansion, substitution, backgrounding or redirection."
		}
		parts, ok := splitShellQuoted(cmd)
		if !ok {
			return true, "Share2Us: delivered prompts may run only plain read commands; this one has an unbalanced quote."
		}
		for _, part := range parts {
			if !anyRuleMatches(allowed, "Bash", map[string]any{"command": part}) || !readCommandInsideAt(cwd, dir, remote, readDirs, part) {
				return true, "Share2Us: a delivered prompt may run only read-only commands (ls, cat, grep and similar; not git status, which can run repository-configured programs); `" + part + "` would need your approval, or ask with s2u agent suggest-run. Run it yourself if you want it."
			}
		}
		return false, ""
	case readToolPathKey[tool] != "":
		path, _ := input[readToolPathKey[tool]].(string)
		if path == "" && tool != "Read" && tool != "NotebookRead" {
			// Grep, Glob and LS with no path search the folder the session is in, not the project root; unknown, it
			// is asked.
			if dir == "" {
				return true, "Share2Us: a delivered prompt must name the folder it searches here."
			}
			path = dir
		}
		// A relative path is relative to the folder the session is in, not the project root; unknown, it is asked.
		if path != "" && !filepath.IsAbs(path) && !strings.HasPrefix(path, "~") {
			if dir == "" {
				return true, "Share2Us: a delivered prompt must name an absolute path here."
			}
			path = joinRaw(dir, path)
		}
		// Grep searches a whole folder: outside the project it may name a file only (see readCommandInside).
		// Claude's Glob runs ripgrep --files --glob, where even a pattern without a slash (`*.conf`, `*`) matches at
		// every depth: outside the project any Glob walks the whole folder, so it is refused there. Claude's LS lists
		// recursively too (about 1000 entries), so it is the same tree walk.
		searchesTree := !inPlace(cwd, path, remote) && (tool == "Grep" && isDirectory(path) || tool == "Glob" || tool == "LS")
		if strings.HasPrefix(path, "~") || strings.ContainsAny(path, "*?[]{}") || searchesTree || !readableAt(cwd, readDirsFor(cwd, forceRestricted), path, remote) {
			return true, "Share2Us: delivered prompts may read only inside this project (" + cwd + ") and the folders its owner allowed (s2u agent policy reads)."
		}
		// Glob's pattern is matched from its path, but an absolute, home or `..` pattern reaches past it
		// (`/etc/**`, `../../**`) and lists names outside the project.
		if tool == "Glob" {
			pat, _ := input["pattern"].(string)
			// Braces, extglobs and escapes can spell `..` or `/etc` in ways a plain check misses (`.{.,x}/*`,
			// `@(..|x)/*`, `\.\./*`), so a pattern using them is refused outright.
			if strings.ContainsAny(pat, "{}()\\") {
				return true, "Share2Us: delivered prompts may use only simple Glob patterns (no braces, groups or escapes) inside this project (" + cwd + ")."
			}
			if globEscapes.MatchString(pat) || dotDotSegment.MatchString(pat) {
				return true, "Share2Us: delivered prompts may read only inside this project (" + cwd + ")."
			}
		}
		return false, ""
	case hookFreeTools[tool]:
		return false, ""
	}
	return true, "Share2Us: a delivered prompt may not use " + tool + " without your approval. Use it yourself if you want it."
}

// globEscapes: a Glob pattern that is absolute, home-relative or on a drive.
var globEscapes = regexp.MustCompile(`^\s*([/~]|[A-Za-z]:)`)

// HeadlessGitDecision is the non-removable Git boundary for unattended Claude
// runs. Literal --disallowedTools paths cannot describe symlink aliases or a
// linked worktree's gitdir, so a PreToolUse hook checks the resolved target.
func HeadlessGitDecision(project, tool string, input map[string]any) (bool, string) {
	if project == "" || !filepath.IsAbs(project) {
		return true, "Share2Us: the headless Git guard has no trusted project path."
	}
	if fileEditTools[tool] {
		paths := editPaths(input)
		if len(paths) == 0 {
			return true, "Share2Us: a delivered prompt must identify the file it edits."
		}
		for _, path := range paths {
			if !insideDir(project, path) || insideGitMetadata(project, path) {
				return true, "Share2Us: a delivered prompt may not edit Git metadata or files outside its project."
			}
		}
	}
	if tool == "Bash" {
		cmd, _ := input["command"].(string)
		for _, part := range splitShell(cmd) {
			if bashMatches("git status:*", part) || bashMatches("git blame:*", part) {
				return true, "Share2Us: git status and git blame may execute configured programs and are unavailable in delivered prompts."
			}
		}
	}
	return false, ""
}

// insideDir reports whether a path resolves to dir or below it. Resolve the
// nearest existing parent too, so a new file below an escaping symlink is not
// accepted as an in-project path.
func insideDir(dir, path string) bool {
	if dir == "" || path == "" {
		return false
	}
	if !filepath.IsAbs(path) {
		path = joinRaw(dir, path)
	}
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	resolved, err := resolvedOrParent(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(base, resolved)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// insideGitMetadata checks the resolved target, not just the spelling of the
// requested path. An in-project symlink to .git must not bypass self-protection.
func insideGitMetadata(dir, path string) bool {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return true
	}
	resolved, err := resolvedOrParent(path)
	if err != nil {
		return true
	}
	rel, err := filepath.Rel(base, resolved)
	if err != nil {
		return true
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if gitMetadataSegment(part) {
			return true
		}
	}
	gitDirs, err := projectGitDirs(base)
	if err != nil {
		return true // malformed Git metadata fails closed for edit calls
	}
	for _, gitDir := range gitDirs {
		if pathWithin(gitDir, resolved) {
			return true
		}
	}
	return false
}

func gitMetadataSegment(part string) bool {
	part = strings.ToLower(strings.TrimRight(part, ". "))
	if part == ".git" {
		return true
	}
	// Windows may expose .git through an 8.3 alias. Denying GIT~N is
	// conservative on other platforms too and avoids depending on FS settings.
	if strings.HasPrefix(part, "git~") && len(part) > len("git~") {
		for _, r := range part[len("git~"):] {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	return false
}

func editPaths(input map[string]any) []string {
	var paths []string
	for _, key := range []string{"file_path", "notebook_path"} {
		if raw, present := input[key]; present {
			path, ok := raw.(string)
			if !ok || path == "" {
				return nil
			}
			paths = append(paths, path)
		}
	}
	return paths
}

func pathWithin(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// projectGitDirs includes a linked worktree's actual gitdir and common dir.
// Parsing the .git pointer ourselves avoids invoking Git on mutable config.
func projectGitDirs(project string) ([]string, error) {
	marker := filepath.Join(project, ".git")
	info, err := os.Stat(marker)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	gitDir := marker
	if !info.IsDir() {
		raw, err := smallGitPointer(marker, "gitdir:")
		if err != nil {
			return nil, err
		}
		gitDir = raw
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(project, gitDir)
		}
	}
	gitDir, err = resolvedOrParent(gitDir)
	if err != nil {
		return nil, err
	}
	dirs := []string{gitDir}
	common := filepath.Join(gitDir, "commondir")
	if _, err := os.Stat(common); os.IsNotExist(err) {
		return dirs, nil
	} else if err != nil {
		return nil, err
	}
	commonDir, err := smallGitPointer(common, "")
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDir, commonDir)
	}
	commonDir, err = resolvedOrParent(commonDir)
	if err != nil {
		return nil, err
	}
	return append(dirs, commonDir), nil
}

func smallGitPointer(path, prefix string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Size() > 4096 || info.IsDir() {
		return "", os.ErrInvalid
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(raw))
	if prefix != "" {
		if !strings.HasPrefix(value, prefix) {
			return "", os.ErrInvalid
		}
		value = strings.TrimSpace(strings.TrimPrefix(value, prefix))
	}
	if value == "" || strings.ContainsAny(value, "\x00\r\n") {
		return "", os.ErrInvalid
	}
	return value, nil
}

// joinRaw: dir and a relative p joined without cleaning, so a `..` in p is still there for physicalClean (filepath.Join
// would drop `link/..` lexically).
func joinRaw(dir, p string) string {
	if p == "" {
		return dir
	}
	return strings.TrimRight(dir, `/\`) + string(filepath.Separator) + p
}

// hasDotDot: p has a `..` segment (with either separator).
func hasDotDot(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// physicalClean: absolute p cleaned as the kernel walks it: a `..` goes to the parent of where its prefix really is,
// links followed (`/srv/app/current/../x` with current -> /srv/releases/v3 is /srv/releases/x). Without a `..` it is
// filepath.Clean. A prefix that does not exist is taken as spelled (it holds no link yet).
func physicalClean(p string) string {
	if !hasDotDot(p) {
		return filepath.Clean(p)
	}
	vol := filepath.VolumeName(p)
	cur := vol + string(filepath.Separator)
	for _, seg := range strings.FieldsFunc(p[len(vol):], func(r rune) bool { return r == '/' || r == filepath.Separator }) {
		switch seg {
		case ".":
		case "..":
			if r, err := filepath.EvalSymlinks(cur); err == nil {
				cur = r
			}
			cur = filepath.Dir(cur)
		default:
			cur = filepath.Join(cur, seg)
		}
	}
	return cur
}

func resolvedOrParent(path string) (string, error) {
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = joinRaw(wd, path)
	}
	// Each `..` leaves the folder its prefix really is (`current/..` with current a link), not the lexical parent.
	path = physicalClean(path)
	current := path
	for {
		if _, err := os.Lstat(current); err == nil {
			root, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			rel, err := filepath.Rel(current, path)
			if err != nil {
				return "", err
			}
			return filepath.Join(root, rel), nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", os.ErrNotExist
		}
		current = parent
	}
}

func anyRuleMatches(rules []string, tool string, input map[string]any) bool {
	for _, r := range rules {
		if ruleMatches(r, tool, input) {
			return true
		}
	}
	return false
}

// ruleMatches applies one Claude permission pattern: "Tool", "Bash(cmd)",
// "Bash(prefix:*)", or "Edit(glob)" (which covers every file-editing tool).
func ruleMatches(rule, tool string, input map[string]any) bool {
	name, spec, hasSpec := strings.Cut(rule, "(")
	if hasSpec {
		spec = strings.TrimSuffix(spec, ")")
	}
	switch {
	case name == "Bash" && tool == "Bash":
		if !hasSpec {
			return true
		}
		cmd, _ := input["command"].(string)
		// A chained command is refused when any piece of it is.
		for _, part := range splitShell(cmd) {
			if bashMatches(spec, part) {
				return true
			}
		}
		return false
	case name == "Edit" && fileEditTools[tool]:
		if !hasSpec {
			return true
		}
		for _, path := range editPaths(input) {
			if globMatch(spec, path) {
				return true
			}
		}
		return false
	case !hasSpec:
		return name == tool
	}
	return false
}

func bashMatches(spec, cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if prefix, ok := strings.CutSuffix(spec, ":*"); ok {
		return cmd == prefix || strings.HasPrefix(cmd, prefix+" ")
	}
	return cmd == spec
}

// splitShell splits a command line at &&, ||, ;, | and newlines, so each piece
// is checked on its own.
var shellSeparators = regexp.MustCompile(`&&|\|\||[;|\n]`)

func splitShell(cmd string) []string {
	var out []string
	for _, p := range shellSeparators.Split(cmd, -1) {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// splitShellQuoted splits on ; | & and newlines OUTSIDE quotes, so a quoted search pattern
// like "gateway|wan" stays one argument. Only the allow path uses it: deny matching keeps
// splitShell, which splitting more makes stricter. ok=false on an unbalanced quote.
func splitShellQuoted(cmd string) ([]string, bool) {
	var out []string
	var b strings.Builder
	var quote rune
	flush := func() {
		if p := strings.TrimSpace(b.String()); p != "" {
			out = append(out, p)
		}
		b.Reset()
	}
	rs := []rune(cmd)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote == '\'':
			// Inside single quotes a backslash is a plain character.
			if r == quote {
				quote = 0
			}
			b.WriteRune(r)
		case r == '\\':
			// Outside single quotes a backslash escapes the next character: `\;` is no separator and `"\""` no
			// closing quote. Both are kept, for the part's own word splitting.
			if i+1 >= len(rs) {
				return nil, false
			}
			b.WriteRune(r)
			i++
			b.WriteRune(rs[i])
		case quote == '"':
			if r == quote {
				quote = 0
			}
			b.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
			b.WriteRune(r)
		case r == ';' || r == '|' || r == '&' || r == '\n':
			flush()
		default:
			b.WriteRune(r)
		}
	}
	if quote != 0 {
		return nil, false
	}
	flush()
	return out, true
}

// normalizeMatchPath makes a path comparable for the protection globs: the tool resolves `//`, `/./` and `x/../`
// itself, so a match on the raw text let `.claude//settings.json` slip past `**/.claude/settings.json`. Also drops
// the Windows spellings of the same file (trailing dots and spaces, an `::$DATA` stream).
func normalizeMatchPath(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	p = path.Clean(p)
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		// An NTFS stream or attribute on any segment (`settings.json::$DATA`, `.claude::$INDEX_ALLOCATION`).
		if j := strings.Index(seg, "::"); j > 0 {
			seg = seg[:j]
		}
		if seg != "." && seg != ".." {
			seg = strings.TrimRight(seg, ". ")
		}
		parts[i] = seg
	}
	return strings.Join(parts, "/")
}

// globMatch matches a path against a pattern where ** spans directories and *
// and ? stay inside one path segment.
func globMatch(pattern, p string) bool {
	norm := normalizeMatchPath(p)
	var b strings.Builder
	b.WriteString("^(?i)")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch {
		case c == '*' && i+1 < len(pattern) && pattern[i+1] == '*':
			i++
			if i+1 < len(pattern) && pattern[i+1] == '/' {
				i++
				b.WriteString("(?:.*/)?")
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return false
	}
	// A relative pattern such as **/x matches anywhere in an absolute path.
	return re.MatchString(norm) || re.MatchString(strings.TrimPrefix(norm, "/"))
}

// describeRule turns a pattern into words for the refusal.
func describeRule(rule string) string {
	name, spec, ok := strings.Cut(rule, "(")
	if !ok {
		return "the " + name + " tool"
	}
	spec = strings.TrimSuffix(strings.TrimSuffix(spec, ")"), ":*")
	if name == "Bash" {
		return "running `" + spec + "`"
	}
	return "editing " + spec
}

func bashCommand(input map[string]any) string {
	cmd, _ := input["command"].(string)
	return cmd
}

// readDirsFor: the owner's read folders for cwd, or none when the machine-wide strict override (--agent-strict) is on,
// which keeps every delivered prompt inside its project whatever a project's policy lists.
func readDirsFor(cwd string, forceRestricted bool) []string {
	if forceRestricted {
		return nil
	}
	return EnforcedReadPaths(cwd)
}
