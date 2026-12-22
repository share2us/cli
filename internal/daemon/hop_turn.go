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
// So the prompt id UserPromptSubmit gives a queued hop is the owner's turn. Binding it made that turn's Stop
// end the hop's guard before the hop had run, and its own turn then ran unguarded. A queued hop's turn is
// found in the transcript instead.

// isHopPrompt: text is the delivered prompt of request (its header names the request).
func isHopPrompt(text, request string) bool {
	return request != "" && strings.Contains(text, "[Share2Us] from device ") && strings.Contains(text, ", request "+request+":")
}

// TranscriptHopTurn is the prompt id of the turn running request's delivered prompt: the turn it started, or the
// turn that absorbed it. "" with known=true: it hasn't run yet (at most it is queued). known=false when anything
// is in doubt, and callers then keep the guard: the transcript can't be read, a line in it doesn't parse (it may
// be the hop's, half written), the hop's entry carries no prompt id, the turn that absorbed it has none, or the
// hop left Claude's queue some other way.
func TranscriptHopTurn(path, request string) (promptID string, known bool) {
	if path == "" || request == "" {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	current := ""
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
			return "", false
		}
		switch entry.Type {
		case "user":
			if entry.Message.Role != "user" {
				continue
			}
			if !entry.IsMeta && !entry.IsCompactSummary && isHopPrompt(humanText(entry.Message.Content), request) {
				if entry.PromptID == "" {
					return "", false
				}
				return entry.PromptID, true
			}
			if entry.PromptID != "" {
				current = entry.PromptID
			}
		case "attachment":
			if entry.Attachment.Type == "queued_command" && isHopPrompt(humanText(entry.Attachment.Prompt), request) {
				if current == "" {
					return "", false
				}
				return current, true
			}
		case "queue-operation":
			// Claude logs the absorb before the attachment that carries the text into the turn: from that line on,
			// the running turn is the hop's.
			if entry.Operation == "remove" && isHopPrompt(humanText(entry.Content), request) {
				if entry.Reason != "absorbed_mid_turn" || current == "" {
					return "", false
				}
				return current, true
			}
		}
	}
	if scanner.Err() != nil {
		return "", false
	}
	return "", true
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

// BindClaudeTypedPromptID is UserPromptSubmit's binding in a Claude window. A hop typed while Claude was busy is
// not bound there: that hook carries the running turn's id (see above). SyncTypedPromptID binds it from the
// transcript once it runs.
func BindClaudeTypedPromptID(session, prompt, promptID string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Queued {
		return false
	}
	return BindTypedPromptID(session, prompt, promptID)
}

// SyncTypedPromptID binds (or corrects) the active typed hop's prompt id from a Claude transcript, and returns
// the bound id. The transcript names the turn that really runs the hop, so it wins over an earlier binding.
//
// The binding is written to its own file, keyed by the request, never back into the active marker: the daemon
// may end the hop (or begin the next one) between this hook's read and its write, and a write-back would revive
// the ended marker or overwrite the new one. A binding left for an ended request names nothing anyone reads.
func SyncTypedPromptID(session, transcriptPath string) string {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" {
		return ""
	}
	bound := TypedGuardPromptID(session)
	id, known := TranscriptHopTurn(transcriptPath, record.Request)
	if known && id != "" && id != bound {
		if writeTerminalGuard(session, hopBindKind(record.Request), terminalGuardRecord{Session: session, Request: record.Request, PromptID: id}) != nil {
			return bound
		}
		return id
	}
	return bound
}

// hopBindKind names the file holding a request's transcript binding.
func hopBindKind(request string) string {
	h := sha256.Sum256([]byte(request))
	return "bind-" + hex.EncodeToString(h[:8])
}

// transcriptBinding is the prompt id SyncTypedPromptID found for request.
func transcriptBinding(session, request string) string {
	if request == "" {
		return ""
	}
	b, ok := readTerminalGuard(session, hopBindKind(request))
	if !ok || b.Request != request {
		return ""
	}
	return b.PromptID
}

// removeHopBindings drops every transcript binding of session (a new hop begins, or the session ends).
func removeHopBindings(session string) {
	path, err := terminalGuardPath(session, "bind-x")
	if err != nil {
		return
	}
	suffix := strings.TrimPrefix(filepath.Base(path), "bind-x")
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "bind-*"+suffix))
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// ClaudeTypedHopNotStarted: a hop typed while Claude was busy hasn't run yet, so the turn running now is the
// owner's. Only a readable transcript that shows no turn running it says so (an enqueue entry is not a start).
func ClaudeTypedHopNotStarted(session, transcriptPath string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || !record.Queued || record.Request == "" || TypedGuardPromptID(session) != "" {
		return false
	}
	id, known := TranscriptHopTurn(transcriptPath, record.Request)
	return known && id == ""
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

// TypedHopHasNotRun: the transcript proves the active hop hasn't run in any turn yet (it was typed, at most
// queued). No turn ending now can be the hop's, whatever id an earlier hook bound.
func TypedHopHasNotRun(session, transcriptPath string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" {
		return false
	}
	id, known := TranscriptHopTurn(transcriptPath, record.Request)
	return known && id == ""
}

// TypedHopTurnKnown: the transcript can say which turn runs the hop (or that none has yet). When it can't, a
// Stop must not conclude the hop was abandoned.
func TypedHopTurnKnown(session, transcriptPath string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" {
		return false
	}
	_, known := TranscriptHopTurn(transcriptPath, record.Request)
	return known
}
