// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// What Claude Code does with a prompt typed while a turn is running (checked live on Claude Code 2.1.354,
// 2026-12-22, with hooks that dumped their input):
//
//   - UserPromptSubmit fires at once, with the prompt_id of the turn that is RUNNING, not a new one.
//   - The transcript gets a "queue-operation" entry (operation "enqueue") holding the text.
//   - Then either the running turn absorbs it (a queue-operation with reason "absorbed_mid_turn", and a
//     "queued_command" attachment inside that turn, same prompt id), or it runs as its own turn after the
//     running one ends: a user entry with a NEW promptId, for which no UserPromptSubmit fires.
//
// So a hop's prompt hook can't say on its own whether the turn it names is the hop's. The model here:
//
//   - Every Claude hook records the prompt ids it sees. When the hop's UserPromptSubmit names an id seen before,
//     the hop is queued behind that (owner's) turn: tool calls from that id are the owner's, and any other id, or
//     none, counts as the hop's and is guarded. A new id is the hop's own turn, submitted into an idle window.
//   - Guarding needs nothing more (it fails closed). Ending the hop needs proof that the ending turn ran it: its
//     own fresh submit, or the transcript naming that turn (its own entry, or the running turn that absorbed it).

// isHopPrompt: text is the delivered prompt of request (its header names the request).
func isHopPrompt(text, request string) bool {
	return request != "" && strings.Contains(text, "[Share2Us] from device ") && strings.Contains(text, ", request "+request+":")
}

// hopTrace is what a Claude transcript shows about a hop.
type hopTrace struct {
	Turn    string // the prompt id of the turn that ran it ("" if none has)
	Known   bool   // false when anything is in doubt: callers keep the guard
	Removed bool   // it left Claude's queue without running (and wasn't queued again)
}

// transcriptHop reads what the transcript shows about request's delivered prompt. Known is false when a line
// doesn't parse (it may be the hop's, half written), the hop's entry has no prompt id, or the turn that absorbed
// it has none.
func transcriptHop(path, request string) hopTrace {
	if path == "" || request == "" {
		return hopTrace{}
	}
	f, err := os.Open(path)
	if err != nil {
		return hopTrace{}
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	current, removed := "", false
	for scanner.Scan() {
		var entry struct {
			Type             string `json:"type"`
			PromptID         string `json:"promptId"`
			IsMeta           bool   `json:"isMeta"`
			IsCompactSummary bool   `json:"isCompactSummary"`
			Message          struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			Attachment struct {
				Type   string          `json:"type"`
				Prompt json.RawMessage `json:"prompt"`
			} `json:"attachment"`
			Operation string          `json:"operation"`
			Reason    string          `json:"reason"`
			Content   json.RawMessage `json:"content"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) != nil {
			return hopTrace{}
		}
		switch entry.Type {
		case "user":
			if entry.Message.Role != "user" {
				continue
			}
			if !entry.IsMeta && !entry.IsCompactSummary && isHopPrompt(humanText(entry.Message.Content), request) {
				if entry.PromptID == "" {
					return hopTrace{}
				}
				return hopTrace{Turn: entry.PromptID, Known: true}
			}
			if entry.PromptID != "" {
				current = entry.PromptID
			}
		case "attachment":
			if entry.Attachment.Type == "queued_command" && isHopPrompt(humanText(entry.Attachment.Prompt), request) {
				if current == "" {
					return hopTrace{}
				}
				return hopTrace{Turn: current, Known: true}
			}
		case "queue-operation":
			if !isHopPrompt(humanText(entry.Content), request) {
				continue
			}
			switch entry.Operation {
			case "enqueue":
				removed = false
			case "remove":
				// Claude logs the absorb before the attachment that carries the text into the turn.
				if entry.Reason == "absorbed_mid_turn" {
					if current == "" {
						return hopTrace{}
					}
					return hopTrace{Turn: current, Known: true}
				}
				removed = true
			}
		}
	}
	if scanner.Err() != nil {
		return hopTrace{}
	}
	return hopTrace{Known: true, Removed: removed}
}

// TranscriptHopTurn is the prompt id of the turn that ran request's delivered prompt ("" if none has yet).
func TranscriptHopTurn(path, request string) (promptID string, known bool) {
	t := transcriptHop(path, request)
	return t.Turn, t.Known
}

// transcriptHasPrompt: some entry of the transcript belongs to the turn promptID (it is running or has run).
func transcriptHasPrompt(path, promptID string) (has, known bool) {
	b, err := os.ReadFile(path)
	if path == "" || promptID == "" || err != nil {
		return false, false
	}
	return strings.Contains(string(b), `"promptId":"`+promptID+`"`), true
}

// humanText is a message's text: a plain string, or its text blocks (tool results left out).
func humanText(raw json.RawMessage) string {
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
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// hopBind is what Claude's hooks learned about the active hop. It lives in its own file, keyed by the request,
// never in the active marker: the daemon may end the hop (or begin the next one) between a hook's read and its
// write, and a write-back would revive the ended marker or overwrite the new one. A file left for an ended request
// names nothing anyone reads.
type hopBind struct {
	Session   string `json:"session"`
	Request   string `json:"request"`
	Submitted bool   `json:"submitted,omitempty"`
	PromptID  string `json:"prompt_id,omitempty"` // the turn proven to run the hop
	Behind    string `json:"behind,omitempty"`    // the turn running when the hop was submitted (queued behind it)
	Ambiguous bool   `json:"ambiguous,omitempty"` // couldn't tell whether Behind was the hop's own turn: guard it too
	Absorbed  bool   `json:"absorbed,omitempty"`  // the turn it was queued behind took it in
}

func readHopBind(session, request string) hopBind {
	var b hopBind
	if request == "" || readGuardJSON(session, hopBindKind(request), &b) != nil || b.Session != session || b.Request != request {
		return hopBind{Session: session, Request: request}
	}
	return b
}

func writeHopBind(b hopBind) error { return writeGuardJSON(b.Session, hopBindKind(b.Request), b) }

// hopBindKind names the file holding a request's hook state.
func hopBindKind(request string) string {
	h := sha256.Sum256([]byte(request))
	return "bind-" + hex.EncodeToString(h[:8])
}

func hopCancelKind(request string) string {
	h := sha256.Sum256([]byte(request))
	return "cancel-" + hex.EncodeToString(h[:8])
}

// removeHopFiles drops every hook-state and cancel file of session (a new hop begins).
func removeHopFiles(session string) {
	path, err := terminalGuardPath(session, "x")
	if err != nil {
		return
	}
	suffix := strings.TrimPrefix(filepath.Base(path), "x")
	for _, prefix := range []string{"bind-*", "cancel-*"} {
		matches, _ := filepath.Glob(filepath.Join(filepath.Dir(path), prefix+suffix))
		for _, m := range matches {
			_ = os.Remove(m)
		}
	}
}

// boundPromptID is the turn proven to run the active hop, from Claude's hooks ("" if none yet).
func boundPromptID(session, request string) string { return readHopBind(session, request).PromptID }

const seenPrompts = 32

// RecordClaudePrompt notes a prompt id a Claude hook saw in session.
func RecordClaudePrompt(session, promptID string) {
	if session == "" || promptID == "" {
		return
	}
	var seen struct {
		Session string   `json:"session"`
		IDs     []string `json:"ids"`
	}
	if readGuardJSON(session, "seen", &seen) != nil || seen.Session != session {
		seen.IDs = nil
	}
	for _, id := range seen.IDs {
		if id == promptID {
			return
		}
	}
	seen.Session = session
	seen.IDs = append(seen.IDs, promptID)
	if len(seen.IDs) > seenPrompts {
		seen.IDs = seen.IDs[len(seen.IDs)-seenPrompts:]
	}
	_ = writeGuardJSON(session, "seen", seen)
}

// StartClaudePrompts runs at SessionStart: from here on every prompt id in the window is recorded, so an empty
// record means "none seen yet", not "unknown". What was already recorded is kept (a /clear restarts the session
// in the same window).
func StartClaudePrompts(session string) {
	if session == "" {
		return
	}
	var seen struct {
		Session string `json:"session"`
	}
	if readGuardJSON(session, "seen", &seen) == nil && seen.Session == session {
		return
	}
	_ = writeGuardJSON(session, "seen", struct {
		Session string   `json:"session"`
		IDs     []string `json:"ids"`
	}{Session: session, IDs: []string{}})
}

func claudePromptSeen(session, promptID string) (seen, ok bool) {
	var s struct {
		Session string   `json:"session"`
		IDs     []string `json:"ids"`
	}
	if readGuardJSON(session, "seen", &s) != nil || s.Session != session {
		return false, false
	}
	for _, id := range s.IDs {
		if id == promptID {
			return true, true
		}
	}
	return false, true
}

// ClaudeHopSubmitted is UserPromptSubmit for the active hop's prompt, run BEFORE RecordClaudePrompt. An id an
// earlier hook saw is the turn the hop was queued behind; a new one is the hop's own. If neither our record nor
// the transcript can say, the id is guarded and nothing it does ends the hop.
func ClaudeHopSubmitted(session, transcriptPath, prompt, promptID string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || !isHopPrompt(prompt, record.Request) {
		return false
	}
	b := hopBind{Session: session, Request: record.Request, Submitted: true}
	if promptID == "" {
		b.Ambiguous = true
	} else {
		seen, known := claudePromptSeen(session, promptID)
		if !known {
			seen, known = transcriptHasPrompt(transcriptPath, promptID)
		}
		switch {
		case !known:
			b.Behind, b.Ambiguous = promptID, true
		case seen:
			b.Behind = promptID
		default:
			b.PromptID = promptID
		}
	}
	return writeHopBind(b) == nil
}

// HopRole is what a Claude tool call is, for the active hop.
type HopRole int

const (
	HopNone         HopRole = iota // no typed hop in this session
	HopNotSubmitted                // its text was typed but never submitted
	HopOwnerTurn                   // the owner's turn it is queued behind (or one after it left the queue unrun)
	HopTurn                        // the hop's turn, or one that can't be told from it: guarded
	HopLaterTurn                   // a turn other than the one proven to run it
)

// ClaudeHopRole classifies a tool call by its prompt id.
func ClaudeHopRole(session, transcriptPath, promptID string) HopRole {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" {
		return HopNone
	}
	b := readHopBind(session, record.Request)
	if !b.Submitted {
		return HopNotSubmitted
	}
	if b.PromptID == "" {
		b = proveFromTranscript(b, transcriptPath)
	}
	if b.PromptID != "" {
		if promptID == "" || promptID == b.PromptID {
			return HopTurn
		}
		return HopLaterTurn
	}
	if promptID != "" && promptID == b.Behind && !b.Ambiguous {
		return HopOwnerTurn
	}
	if promptID != "" && promptID != b.Behind && transcriptHop(transcriptPath, b.Request).Removed {
		return HopOwnerTurn // the hop left the queue without running: this later turn is the owner's own
	}
	return HopTurn
}

// proveFromTranscript binds the hop's turn once the transcript names it.
func proveFromTranscript(b hopBind, transcriptPath string) hopBind {
	t := transcriptHop(transcriptPath, b.Request)
	if !t.Known || t.Turn == "" {
		return b
	}
	b.PromptID, b.Absorbed = t.Turn, t.Turn == b.Behind
	_ = writeHopBind(b)
	return b
}

// HopEnd is what a Claude turn ending (Stop or Interrupt) means for the active hop.
type HopEnd int

const (
	HopKeep    HopEnd = iota // not proven over: keep the guard
	HopEnded                 // this turn ran the hop
	HopAbandon               // proven never to finish: the hop ran in another turn, or left the queue unrun
)

// ClaudeHopEnd decides what the end of turn promptID means. absorbed: the hop ran inside the owner's turn, so
// that turn's reply is the owner's, not the hop's.
func ClaudeHopEnd(session, transcriptPath, promptID string) (end HopEnd, absorbed bool) {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" || promptID == "" {
		return HopKeep, false
	}
	// Only proof ends it: the hop's own submit, or the transcript (which may show it ran even if its prompt hook
	// was missed).
	b := readHopBind(session, record.Request)
	if b.PromptID == "" {
		b = proveFromTranscript(b, transcriptPath)
	}
	if b.PromptID != "" {
		if promptID == b.PromptID {
			return HopEnded, b.Absorbed
		}
		return HopAbandon, false
	}
	if t := transcriptHop(transcriptPath, b.Request); t.Known && t.Removed {
		return HopAbandon, false
	}
	return HopKeep, false
}

// MarkTypedHopCancelled records that request's sender cancelled it, before the daemon lets go of it: its turn's
// tools are refused from then on, whatever the daemon answers.
func MarkTypedHopCancelled(session, request string) error {
	return writeGuardJSON(session, hopCancelKind(request), hopBind{Session: session, Request: request})
}

// TypedHopCancelled: the active hop's sender cancelled it.
func TypedHopCancelled(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" {
		return false
	}
	var b hopBind
	return readGuardJSON(session, hopCancelKind(record.Request), &b) == nil && b.Request == record.Request
}

// InterruptHookMinVersion is the first Claude Code with the Interrupt hook (an Esc that ends a turn runs no Stop).
var InterruptHookMinVersion = [3]int{2, 1, 335}

// ClaudeHasInterruptHook asks the installed claude for its version. Only a version known to have the Interrupt
// hook gets one in its settings: an older Claude is never handed a hook event it doesn't know.
func ClaudeHasInterruptHook(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "claude", "--version").Output()
	return err == nil && versionAtLeast(string(out), InterruptHookMinVersion)
}

// versionAtLeast reads "2.1.354 (Claude Code)".
func versionAtLeast(out string, min [3]int) bool {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return false
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) != 3 {
		return false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		if n != min[i] {
			return n > min[i]
		}
	}
	return true
}
