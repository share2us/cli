// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// The hook proves it loaded in a particular Claude process independently of
// the optional MCP channel. Both records live outside the editable project.
type terminalGuardRecord struct {
	Session    string      `json:"session"`
	PID        int         `json:"pid,omitempty"`
	Zellij     *ZellijPane `json:"zellij,omitempty"`
	Request    string      `json:"request,omitempty"`
	PromptID   string      `json:"prompt_id,omitempty"`
	PromptHook bool        `json:"prompt_hook,omitempty"`
	// Queued: typed while Claude was busy, so it sits in Claude's queue until the current
	// (owner's) turn ends. Until it is submitted, that turn is not the hop's.
	Queued bool `json:"queued,omitempty"`
	// Shared: the hop's prompt hook carried the prompt id of a turn already running (the owner submitted a prompt
	// just before the hop's Enter), so Claude queued the hop or took it into that turn: no turn id is the hop's
	// (checked live on Claude Code 2.1.358, 2026-12-29). No turn is ever matched to it; it ends on its report and
	// the turn end after it, the owner's release, its window closing, or the window idle with an empty input.
	Shared bool `json:"shared,omitempty"`
	// SharedWith: the prompt id of the turn a Shared hop joined.
	SharedWith string `json:"shared_with,omitempty"`
	// Interrupted: an Esc stopped the hop's own turn before it reported (MarkTypedInterrupted).
	Interrupted bool `json:"interrupted,omitempty"`
}

func terminalGuardPath(session, kind string) (string, error) {
	if session == "" {
		return "", os.ErrInvalid
	}
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(session))
	return filepath.Join(base, "share2us", "agents", "terminal-guards", kind+"-"+hex.EncodeToString(hash[:])+".json"), nil
}

func writeTerminalGuard(session, kind string, record terminalGuardRecord) error {
	path, err := terminalGuardPath(session, kind)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".guard-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return renameReplace(tmp.Name(), path)
}

func readTerminalGuard(session, kind string) (terminalGuardRecord, bool) {
	path, err := terminalGuardPath(session, kind)
	if err != nil {
		return terminalGuardRecord{}, false
	}
	data, err := readFileRetry(path)
	if err != nil {
		return terminalGuardRecord{}, false
	}
	var record terminalGuardRecord
	if json.Unmarshal(data, &record) != nil || record.Session != session {
		return terminalGuardRecord{}, false
	}
	return record, true
}

// ProveTerminalHook is called from inside Claude's SessionStart or Stop hook.
// The PID comes from process ancestry, not from hook JSON supplied by Claude.
func ProveTerminalHook(session string, pid int, pane *ZellijPane) error {
	if pid <= 1 {
		return os.ErrInvalid
	}
	prior, ok := readTerminalGuard(session, "proof")
	return writeTerminalGuard(session, "proof", terminalGuardRecord{Session: session, PID: pid, Zellij: pane,
		PromptHook: ok && prior.PID == pid && prior.PromptHook})
}

// ProveTerminalPromptHook records that this exact process loaded the newer
// UserPromptSubmit hook needed to bind prompt ids. Old wrapper sessions must
// restart before accepting another typed hop.
func ProveTerminalPromptHook(session string, pid int, pane *ZellijPane) error {
	if pid <= 1 {
		return os.ErrInvalid
	}
	return writeTerminalGuard(session, "proof", terminalGuardRecord{Session: session, PID: pid, Zellij: pane, PromptHook: true})
}

// TerminalHookReady is deliberately independent of MCP channel polling.
func TerminalHookReady(session string, pid int) bool {
	record, ok := readTerminalGuard(session, "proof")
	return ok && pid > 1 && record.PID == pid
}

func TerminalTypedReady(session string, pid int) bool {
	record, ok := readTerminalGuard(session, "proof")
	return ok && pid > 1 && record.PID == pid && record.PromptHook
}

// TerminalHookPane is the two inherited Zellij identifiers attested by the
// hook. The service may be unable to read /proc/PID/environ under systemd's
// ProtectSystem=full; this stays tied to the same Claude session and PID.
func TerminalHookPane(session string, pid int) *ZellijPane {
	record, ok := readTerminalGuard(session, "proof")
	if !ok || pid <= 1 || record.PID != pid {
		return nil
	}
	return record.Zellij
}

// EndTerminalSession clears only records owned by the Claude process that
// exited. Another process may have resumed the same session ID and be running
// a guarded hop, even while the daemon is unavailable.
func EndTerminalSession(session string, pid int) {
	if pid <= 1 {
		return
	}
	for _, kind := range []string{"proof", "active"} {
		record, ok := readTerminalGuard(session, kind)
		if !ok || record.PID != pid {
			continue
		}
		if path, err := terminalGuardPath(session, kind); err == nil {
			_ = os.Remove(path)
		}
	}
}

// BeginTypedGuard persists the active hop before any remote text is pasted.
// If the daemon dies, the hook can still deny tool use until the turn ends.
func BeginTypedGuard(session, request string, pid int) error {
	return beginTypedGuard(session, request, pid, false)
}

func beginTypedGuard(session, request string, pid int, queued bool) error {
	if request == "" || pid <= 1 {
		return os.ErrInvalid
	}
	return writeTerminalGuard(session, "active", terminalGuardRecord{Session: session, Request: request, PID: pid, Queued: queued})
}

// TypedHopNotStarted: the typed hop was queued behind the owner's turn and Claude hasn't
// submitted it yet (no prompt id bound, and its header isn't in the transcript). The turn
// running now is the owner's: the hop's restrictions and turn-end checks don't apply yet.
// An unreadable transcript counts as started (fail closed).
func TypedHopNotStarted(session, transcriptPath string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || !record.Queued || record.PromptID != "" || record.Request == "" || transcriptPath == "" {
		return false
	}
	b, err := os.ReadFile(transcriptPath)
	if err != nil {
		return false
	}
	return !strings.Contains(string(b), ", request "+record.Request+":")
}

func TypedGuardRequest(session string) string {
	record, ok := readTerminalGuard(session, "active")
	if !ok {
		return ""
	}
	return record.Request
}

// BindTypedPromptID is called by UserPromptSubmit for the exact pasted
// Share2Us prompt. Claude carries this prompt_id through its tool hooks even
// when internal transcript entries are appended during the turn.
func BindTypedPromptID(session, prompt, promptID string) bool {
	return BindTypedPromptIDAfter(session, prompt, promptID, "")
}

// BindTypedPromptIDAfter binds like BindTypedPromptID, where previous is the prompt id the session's last prompt
// hook carried (RecordPromptSubmit). The same id again means the hop's prompt joined a turn already running: it is
// marked Shared and never bound.
func BindTypedPromptIDAfter(session, prompt, promptID, previous string) bool {
	if promptID == "" {
		return false
	}
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" || record.PromptID != "" || record.Shared ||
		!strings.Contains(prompt, "[Share2Us] from device ") ||
		!strings.Contains(prompt, ", request "+record.Request+":") {
		return false
	}
	if promptID == previous {
		record.Shared, record.SharedWith = true, promptID
		_ = writeTerminalGuard(session, "active", record)
		return false
	}
	record.PromptID, record.Interrupted = promptID, false
	return writeTerminalGuard(session, "active", record) == nil
}

// SubmitTypedPrompt is the prompt hook's step: it records promptID as the session's latest and binds the active hop
// when this is its prompt (BindTypedPromptIDAfter), as one step under a per-session lock, so two prompt hooks
// running at once (the owner's and a hop's, submitted within milliseconds) can't both read the older id.
//
// The two hooks may run in either order. When the hop's runs first it binds to the running turn's id; the other
// prompt's hook then carries the same id, which shows the hop shared that turn: it is unbound and marked Shared.
func SubmitTypedPrompt(session, prompt, promptID string) bool {
	unlock := lockSessionPrompt(session)
	defer unlock()
	previous := RecordPromptSubmit(session, promptID)
	if record, ok := readTerminalGuard(session, "active"); ok && promptID != "" && record.PromptID == promptID &&
		!strings.Contains(prompt, ", request "+record.Request+":") {
		record.PromptID, record.Shared, record.SharedWith, record.Interrupted = "", true, promptID, false
		_ = writeTerminalGuard(session, "active", record)
		return false
	}
	return BindTypedPromptIDAfter(session, prompt, promptID, previous)
}

// promptLockStale: a lock file older than this was left by a hook that died; it is taken over.
const promptLockStale = 5 * time.Second

// lockSessionPrompt takes the session's prompt lock (an exclusively created file, portable across systems), waiting
// up to a few seconds. It never blocks a prompt for good: past the wait it goes on unlocked.
func lockSessionPrompt(session string) func() {
	path, err := terminalGuardPath(session, "promptlock")
	if err != nil {
		return func() {}
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	deadline := time.Now().Add(3 * time.Second)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { _ = os.Remove(path) }
		}
		if info, statErr := os.Stat(path); statErr == nil && time.Since(info.ModTime()) > promptLockStale {
			_ = os.Remove(path)
			continue
		}
		if time.Now().After(deadline) {
			return func() {}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// MarkTypedInterrupted: an Esc stopped the hop's own turn before it reported. Claude may put its prompt back into
// the input, so the hop is not ended: it is unbound and marked Interrupted. If its text is submitted again it binds
// to the new turn and is guarded as before; otherwise it ends once the window is idle and the input can't hold it.
func MarkTypedInterrupted(session, request string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request != request || request == "" {
		return false
	}
	record.PromptID, record.Interrupted = "", true
	return writeTerminalGuard(session, "active", record) == nil
}

// TypedGuardInterrupted: see MarkTypedInterrupted.
func TypedGuardInterrupted(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	return ok && record.Interrupted && record.PromptID == ""
}

// RecordPromptSubmit keeps the prompt id of the session's latest prompt hook and returns the one before it.
func RecordPromptSubmit(session, promptID string) (previous string) {
	if last, ok := readTerminalGuard(session, "lastprompt"); ok {
		previous = last.PromptID
	}
	if promptID != "" {
		_ = writeTerminalGuard(session, "lastprompt", terminalGuardRecord{Session: session, PromptID: promptID})
	}
	return previous
}

// TypedGuardShared: the active hop joined a turn already running (see terminalGuardRecord.Shared).
func TypedGuardShared(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	return ok && record.Shared
}

// SharedHopJoinedTurn is the prompt id of the turn a Shared hop joined ("" when there is none).
func SharedHopJoinedTurn(session string) string {
	record, ok := readTerminalGuard(session, "active")
	if !ok || !record.Shared {
		return ""
	}
	return record.SharedWith
}

func TypedGuardPromptID(session string) string {
	record, ok := readTerminalGuard(session, "active")
	if !ok {
		return ""
	}
	return record.PromptID
}

// EndTypedGuard only removes the marker for the request that owned it.
func EndTypedGuard(session, request string) error {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request != request || request == "" {
		return nil
	}
	path, err := terminalGuardPath(session, "active")
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// TranscriptRequestState distinguishes the delivered turn from a later owner
// turn. An unreadable transcript is unknown and must never release the guard.
func TranscriptRequestState(path, request string) (matches, known bool) {
	if path == "" || request == "" {
		return false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	last := ""
	for scanner.Scan() {
		var entry struct {
			Type             string `json:"type"`
			IsMeta           bool   `json:"isMeta"`
			IsCompactSummary bool   `json:"isCompactSummary"`
			Message          struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) != nil || entry.Type != "user" || entry.Message.Role != "user" || entry.IsMeta || entry.IsCompactSummary {
			continue
		}
		var content string
		if json.Unmarshal(entry.Message.Content, &content) == nil {
			last, known = content, true
			continue
		}
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(entry.Message.Content, &blocks) == nil {
			parts := make([]string, 0, len(blocks))
			human := false
			for _, block := range blocks {
				if block.Type == "tool_result" {
					continue
				}
				human = true
				parts = append(parts, block.Text)
			}
			if human {
				last, known = strings.Join(parts, "\n"), true
			}
		}
	}
	if scanner.Err() != nil || !known {
		return false, false
	}
	return strings.Contains(last, "[Share2Us] from device ") && strings.Contains(last, ", request "+request+":"), true
}

func TranscriptHasLastUserRequest(path, request string) bool {
	matches, _ := TranscriptRequestState(path, request)
	return matches
}

// TranscriptToolIsLaterOwnerTurn is deliberately stricter than comparing the
// newest user-role entry. Compaction, meta context, and a prompt queued while
// Claude is busy can all appear after the delivered prompt. Only release when
// the *current tool call* is a descendant of a different human prompt, not of
// the delivered one. The transcript is asynchronous, so missing ids fail closed.
func TranscriptToolIsLaterOwnerTurn(path, request, toolUseID string) bool {
	if path == "" || request == "" || toolUseID == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	type node struct {
		parent string
		human  bool
		index  int
	}
	nodes := map[string]node{}
	remote, toolNode, remoteIndex := "", "", 0
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	for index := 1; scanner.Scan(); index++ {
		var entry struct {
			Type             string `json:"type"`
			UUID             string `json:"uuid"`
			ParentUUID       string `json:"parentUuid"`
			IsMeta           bool   `json:"isMeta"`
			IsCompactSummary bool   `json:"isCompactSummary"`
			Message          struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) != nil {
			return false
		}
		if entry.UUID == "" {
			continue
		}
		n := node{parent: entry.ParentUUID, index: index}
		if entry.Type == "user" && entry.Message.Role == "user" && !entry.IsMeta && !entry.IsCompactSummary {
			var content string
			if json.Unmarshal(entry.Message.Content, &content) == nil {
				n.human = true
				if strings.Contains(content, "[Share2Us] from device ") && strings.Contains(content, ", request "+request+":") {
					remote = entry.UUID
					remoteIndex = index
				}
			} else {
				var blocks []struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(entry.Message.Content, &blocks) == nil {
					for _, block := range blocks {
						if block.Type != "tool_result" {
							n.human = true
							break
						}
					}
				}
			}
		}
		if entry.Type == "assistant" {
			var blocks []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			}
			if json.Unmarshal(entry.Message.Content, &blocks) == nil {
				for _, block := range blocks {
					if block.Type == "tool_use" && block.ID == toolUseID {
						toolNode = entry.UUID
					}
				}
			}
		}
		nodes[entry.UUID] = n
	}
	if scanner.Err() != nil || remote == "" || toolNode == "" {
		return false
	}
	for id, steps := toolNode, 0; id != "" && steps <= len(nodes); steps++ {
		if id == remote {
			return false
		}
		n, ok := nodes[id]
		if !ok {
			return false
		}
		if n.human {
			return n.index > remoteIndex
		}
		id = n.parent
	}
	return false
}

// TranscriptLastReply returns the agent's last text reply after the delivered request's
// prompt, so a typed turn that ended without a channel report still sends the sender
// the agent's answer. Empty when the request's prompt or a reply after it isn't found.
func TranscriptLastReply(path, request string) string {
	if path == "" || request == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	marker := ", request " + request + ":"
	seen, reply := false, ""
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	for scanner.Scan() {
		var entry struct {
			Type    string `json:"type"`
			IsMeta  bool   `json:"isMeta"`
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) != nil || entry.IsMeta {
			continue
		}
		text := transcriptText(entry.Message.Content)
		switch {
		case entry.Type == "user" && entry.Message.Role == "user":
			if strings.Contains(text, "[Share2Us] from device ") && strings.Contains(text, marker) {
				seen, reply = true, "" // the delivered prompt: replies start after it
			} else if seen && strings.TrimSpace(text) != "" && !strings.Contains(string(entry.Message.Content), `"tool_result"`) {
				return reply // a later human prompt: the delivered turn is over (replyForSender scans, then caps)
			}
		case seen && entry.Type == "assistant" && strings.TrimSpace(text) != "":
			reply = strings.TrimSpace(text)
		}
	}
	return reply
}

// capReply keeps a reply within what a result may carry, cut on a character boundary: a split multi-byte character
// would leave invalid UTF-8, which the secret scanner refuses to read (and replyForSender then withholds).
func capReply(s string) string {
	return capTo(s, maxReportedResult)
}

// capTo cuts s to at most n bytes on a character boundary.
func capTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// transcriptText joins the text blocks of a transcript message (a plain string or an
// array of content blocks; tool calls and results are skipped).
func transcriptText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Orphaned typed guards (RCA 2026-12-11, a session whose every tool call was blocked for hours). The marker file
// outlives whatever created it: a daemon that was stopped, a run whose process ended mid-way, an unbound agent.
// The hook denies while the file exists, so it must also be able to notice that nothing holds the guard any more.
const (
	// A running daemon that does NOT know the request (it answered "not guarded") for this long means the file
	// is an orphan. The window covers the moment between writing the file and registering the hop.
	OrphanGuardAgeDaemonUp = 2 * time.Minute
	// With no daemon reachable nobody can complete the turn; give it a long grace, then stop blocking.
	OrphanGuardAgeDaemonDown = 30 * time.Minute
)

// ClearOrphanTypedGuard removes session's typed-guard marker for request when its file is older than minAge, and
// reports whether it did. A younger marker, a different request, or an unreadable file is left alone.
func ClearOrphanTypedGuard(session, request string, minAge time.Duration) bool {
	if request == "" {
		return false
	}
	path, err := terminalGuardPath(session, "active")
	if err != nil {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || time.Since(info.ModTime()) < minAge {
		return false
	}
	if TypedGuardRequest(session) != request {
		return false
	}
	return EndTypedGuard(session, request) == nil
}
