// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Codex adapter (ADR-036 P5). Codex has no `--json` discovery, so sessions are
// read from the rollout store at ~/.codex/sessions/<yyyy>/<mm>/<dd>/rollout-*.jsonl.
// Each rollout's first line is a `session_meta` record carrying the session id and
// the session's cwd. Injection uses `codex exec resume <id> <prompt>` (headless)
// under a restricted sandbox (never --dangerously-bypass-...).
//
// Verified 2026-09-07 against codex 0.152.0 on a live session:
//   - ~/.codex/session_index.jsonl is NOT the session store (5 entries vs 157
//     rollouts, and a `codex exec` session never appears in it) — reading it meant
//     discovery missed essentially every session. The rollout store is the source.
//   - `codex exec resume` accepts NEITHER `-C` nor `--sandbox`; it takes the cwd
//     from the process working directory and the sandbox via `-c sandbox_mode=`.
//     Resume also filters candidates by cwd (cf. its `--all` flag), so running in
//     the session's own directory is required, not just cosmetic.
//   - THE SANDBOX ALONE IS NOT A GUARDRAIL. With only sandbox_mode set, a denied
//     command is escalated through Codex's approval flow, and a host whose
//     config.toml enables auto-approval (e.g. approvals_reviewer = "auto_review")
//     silently re-runs it UNSANDBOXED — a read-only inject wrote a file in the
//     workspace. Pinning approval_policy=never makes the sandbox actually hold
//     ("read-only file system"). Both must be set on every injected run.

// codexRecentWindow bounds how recently a session must have been touched to still
// be advertised (Codex has no live status, so this stands in for "live-ish").
const codexRecentWindow = 48 * time.Hour

// codexMetaScanLimit bounds how far into a rollout we read looking for a display
// name, so discovery stays cheap on large transcripts.
const codexMetaScanLimit = 400

// codexRollout is the first line of a rollout file.
type codexRollout struct {
	Type    string `json:"type"`
	Payload struct {
		SessionID string `json:"session_id"`
		Cwd       string `json:"cwd"`
		// A sub-agent (e.g. Codex's "guardian" review) writes its own rollout
		// that repeats its parent's session_id; it is not a user session.
		ParentThreadID string `json:"parent_thread_id"`
		// "cli" for a user session, {"subagent": ...} for a sub-agent.
		Source  json.RawMessage `json:"source"`
		Role    string          `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"payload"`
}

// codexSubagentSource reports whether a rollout's source is a sub-agent object.
func codexSubagentSource(raw json.RawMessage) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return false // a plain string such as "cli", or absent
	}
	_, ok := obj["subagent"]
	return ok
}

// codexBusyWindow: a rollout written this recently belongs to a session that is
// working. Codex appends to the rollout continuously while it works (model
// output, tool calls, results), so a quiet file means a quiet session.
const codexBusyWindow = 20 * time.Second

// codexStatus derives presence (ADR-041 §8) for a Codex session, which has no
// status command of its own. Busy while its rollout is being written; otherwise
// available: the daemon runs a hop by resuming the session headlessly, so a
// session with no interactive window open can still receive work.
func codexStatus(modTime, now time.Time) string {
	if now.Sub(modTime) < codexBusyWindow {
		return "busy"
	}
	return "available"
}

// DiscoverCodex lists recent Codex sessions from the rollout store.
func DiscoverCodex(ctx context.Context) ([]DiscoveredSession, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return discoverCodexIn(filepath.Join(home, ".codex", "sessions"), time.Now())
}

// discoverCodexIn walks the rollout tree, keeping files touched inside the recent
// window. Only the header (plus a bounded prefix, for the name) is parsed.
func discoverCodexIn(root string, now time.Time) ([]DiscoveredSession, error) {
	var out []DiscoveredSession
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // best-effort: skip unreadable dirs
		}
		if d.IsDir() || !strings.HasPrefix(d.Name(), "rollout-") || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || now.Sub(info.ModTime()) > codexRecentWindow {
			return nil
		}
		if s, ok := parseCodexRollout(path); ok {
			s.Status = codexStatus(info.ModTime(), now)
			out = append(out, s)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return out, nil
}

// parseCodexRollout reads a rollout's session_meta header and derives a display
// name from the first real user message (synthetic <...> context blocks skipped).
func parseCodexRollout(path string) (DiscoveredSession, bool) {
	f, err := os.Open(path)
	if err != nil {
		return DiscoveredSession{}, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	if !sc.Scan() {
		return DiscoveredSession{}, false
	}
	var head codexRollout
	if err := json.Unmarshal(sc.Bytes(), &head); err != nil || head.Type != "session_meta" || head.Payload.SessionID == "" {
		return DiscoveredSession{}, false
	}
	if head.Payload.ParentThreadID != "" || codexSubagentSource(head.Payload.Source) {
		return DiscoveredSession{}, false // a sub-agent's rollout, not a session to advertise or bind
	}
	s := DiscoveredSession{
		SessionID: head.Payload.SessionID,
		Tool:      "codex",
		Project:   head.Payload.Cwd,
		Status:    "unknown",
	}
	for i := 0; i < codexMetaScanLimit && sc.Scan(); i++ {
		var rec codexRollout
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil || rec.Payload.Role != "user" || len(rec.Payload.Content) == 0 {
			continue
		}
		text := strings.TrimSpace(rec.Payload.Content[0].Text)
		if text == "" || strings.HasPrefix(text, "<") || strings.HasPrefix(text, "# AGENTS.md instructions") {
			continue // synthetic context block (or injected AGENTS.md), not something the user typed
		}
		s.Name = codexTruncate(text, 60)
		break
	}
	if s.Name == "" {
		s.Name = filepath.Base(head.Payload.Cwd)
	}
	return s, true
}

func codexTruncate(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// RunCodexInject resumes a Codex session non-interactively with the injected
// prompt, under a workspace-write sandbox (writes confined to the workspace, no
// network — which blocks push/deploy/fetch). Never bypasses the sandbox.
//
// Codex has no per-tool deny layer to compile .s2u.rules into, so the rules ride
// in the prompt (best-effort) and the sandbox is the hard gate.
func RunCodexInject(ctx context.Context, sessionID, cwd, prompt string, forceRestricted bool) (string, error) {
	priv := AgentPolicy(cwd, forceRestricted)
	if preamble := CompileRules(LoadRules(cwd), priv).PromptPreamble(); preamble != "" {
		prompt = preamble + "\n" + prompt
	}
	cctx, cancel := context.WithTimeout(ctx, injectRunTimeout)
	defer cancel()
	// The answer is read from --output-last-message, never from the terminal stream:
	// `codex exec` prints its startup banner (and progress) on stderr, and taking the
	// combined output made the banner line the "result".
	outDir, derr := os.MkdirTemp("", "s2u-codex-")
	if derr != nil {
		return "", derr
	}
	defer os.RemoveAll(outDir)
	lastMsg := filepath.Join(outDir, "last-message.txt")
	cmd := exec.CommandContext(cctx, "codex", buildCodexInjectArgs(sessionID, prompt, codexSandbox(priv), codexHookArgs(), lastMsg)...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	SetAgentEnv(cmd, cwd) // also strips an inherited value when cwd is empty
	cmd.Env = codexGuardEnv(cmd.Env, cwd, sessionID, forceRestricted)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil && strings.Contains(stdout.String()+stderr.String(), "already has an active writer") {
		return codexOpenWindowMsg(sessionID), err
	}
	written, _ := os.ReadFile(lastMsg)
	return codexAnswer(string(written), stdout.String(), stderr.String(), err)
}

// codexBannerPrefix starts the header `codex exec` prints before anything else.
const codexBannerPrefix = "OpenAI Codex v"

// codexAnswer picks the reply from a finished `codex exec resume`: the last-message file
// first, then stdout (where codex prints the final message when it is not a terminal).
// A banner, or nothing, is never an answer: that is a retryable failure, not a "done".
func codexAnswer(lastMessage, stdout, stderr string, runErr error) (string, error) {
	for _, c := range []string{lastMessage, stdout} {
		c = strings.TrimSpace(c)
		if c != "" && !strings.HasPrefix(c, codexBannerPrefix) {
			return c, runErr
		}
	}
	if runErr != nil {
		// Failed run: surface codex's own error text, minus the startup header.
		if tail := codexErrorTail(stderr); tail != "" {
			return tail, runErr
		}
		return "", runErr
	}
	return "", errCodexNoAnswer
}

// errCodexNoAnswer: codex exited cleanly but wrote no answer we can read.
var errCodexNoAnswer = errors.New("Codex finished but its answer could not be read (only its startup header came back). Send the task again.")

// codexErrorTail drops the startup banner block and keeps the last few lines of stderr.
func codexErrorTail(stderr string) string {
	var keep []string
	for _, l := range strings.Split(stderr, "\n") {
		l = strings.TrimRight(l, " \r")
		if l == "" || strings.HasPrefix(l, codexBannerPrefix) || strings.HasPrefix(l, "--------") ||
			strings.HasPrefix(l, "workdir:") || strings.HasPrefix(l, "model:") || strings.HasPrefix(l, "provider:") ||
			strings.HasPrefix(l, "approval:") || strings.HasPrefix(l, "sandbox:") || strings.HasPrefix(l, "reasoning ") ||
			strings.HasPrefix(l, "session id:") {
			continue
		}
		keep = append(keep, l)
	}
	if len(keep) > 8 {
		keep = keep[len(keep)-8:]
	}
	return strings.Join(keep, "\n")
}

// codexOpenWindowMsg: the session is open in a plain `codex` window, which owns it; a
// background run can't join it (Codex refuses a second writer).
func codexOpenWindowMsg(sessionID string) string {
	return "This Codex session is open in a window that wasn't started with `s2u codex`, so the task couldn't run beside it. " +
		"On that machine, restart the window with `s2u codex resume " + sessionID + "` (tasks then arrive in it live), or close it, then send again."
}

// buildCodexInjectArgs assembles the codex args. The sandbox is the hard gate;
// `-c sandbox_mode=` is the only way to set it on `resume`, and it is only load
// bearing together with approval_policy=never (see the escalation note above).
// There is no cwd flag — the caller sets the process directory.
// --skip-git-repo-check keeps injection working in a project that is not a git
// repo (codex otherwise refuses headlessly).
// guard is the owner-approval hook (codexHookArgs), empty when this Codex can't run it.
func buildCodexInjectArgs(sessionID, prompt, sandbox string, guard []string, lastMessageFile string) []string {
	args := []string{
		"exec", "resume",
		"-c", "sandbox_mode=" + sandbox,
		// Without this the sandbox is advisory: a denied command escalates to the
		// approval flow, which the host's config may auto-approve, re-running it
		// with no sandbox at all. Verified 2026-09-07.
		"-c", "approval_policy=never",
		"--skip-git-repo-check",
	}
	args = append(args, guard...)
	if lastMessageFile != "" {
		args = append(args, "--output-last-message", lastMessageFile)
	}
	return append(args, sessionID, prompt)
}

// codexSandbox picks the sandbox from the agent's privilege (ADR-041 §6).
//
// This is the function the P0 prototype tripped over (F1). `workspace-write`
// gives Codex no network and no writes to .git, so a Codex agent could not
// commit, push or call `gh` — and that was OUR hardcoding, not a fact about
// Codex. An owner who runs an agent as their deployer sets `privileged`, and it
// gets `danger-full-access`: the sandbox is the ONLY gate Codex has, so for this
// tool the privilege must move the sandbox itself.
//
// `approval_policy=never` still rides alongside on every run (see
// buildCodexInjectArgs): without it a denied command escalates into an approval
// flow the host may auto-approve, re-running it unsandboxed.
func codexSandbox(priv Privilege) string {
	switch priv {
	case PrivilegeRestricted:
		return "read-only"
	case PrivilegePrivileged:
		return "danger-full-access"
	default:
		return "workspace-write"
	}
}

// CodexRunner adapts the Codex CLI. Strict is the daemon-wide safety override
// (`--agent-strict`); without it each project's own policy decides (AgentPolicy).
type CodexRunner struct{ Strict bool }

func (CodexRunner) Tool() string { return "codex" }
func (CodexRunner) Discover(ctx context.Context) ([]DiscoveredSession, error) {
	return DiscoverCodex(ctx)
}
func (r CodexRunner) Run(ctx context.Context, sessionID, cwd, prompt string) (string, error) {
	return RunCodexInject(ctx, sessionID, cwd, prompt, r.Strict)
}
