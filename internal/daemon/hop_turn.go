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
// So nothing a prompt hook says can tell whose turn is running. The rules here:
//
//   - While a hop is outstanding, every turn in its window is guarded (the daemon's check), the owner's own turn
//     it waits behind included.
//   - The hop ends only on proof from the transcript: its own user entry (with its promptId), or the running turn
//     taking it in (an absorbed_mid_turn remove, or a queued_command attachment), and then a Stop or Interrupt
//     for that turn. Anything in doubt keeps the guard.

// isHopPrompt: text is the delivered prompt of request (its header names the request).
func isHopPrompt(text, request string) bool {
	return request != "" && strings.Contains(text, "[Share2Us] from device ") && strings.Contains(text, ", request "+request+":")
}

// hopTrace is what a Claude transcript shows about a hop.
type hopTrace struct {
	Turn     string // the prompt id of the turn that ran it ("" if none has)
	Absorbed bool   // that turn was a running one that took it in, not its own
	Known    bool   // false when anything is in doubt: callers keep the guard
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
				return hopTrace{Turn: current, Absorbed: true, Known: true}
			}
		case "queue-operation":
			// Claude logs the absorb before the attachment that carries the text into the turn.
			if entry.Operation == "remove" && entry.Reason == "absorbed_mid_turn" && isHopPrompt(humanText(entry.Content), request) {
				if current == "" {
					return hopTrace{}
				}
				return hopTrace{Turn: current, Absorbed: true, Known: true}
			}
		}
	}
	if scanner.Err() != nil {
		return hopTrace{}
	}
	return hopTrace{Known: true}
}

// TranscriptHopTurn is the prompt id of the turn that ran request's delivered prompt ("" if none has yet).
func TranscriptHopTurn(path, request string) (promptID string, known bool) {
	t := transcriptHop(path, request)
	return t.Turn, t.Known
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
	Submitted bool   `json:"submitted,omitempty"` // its UserPromptSubmit fired: it is in a turn or Claude's queue
	PromptID  string `json:"prompt_id,omitempty"` // the turn the transcript proved ran it
	Absorbed  bool   `json:"absorbed,omitempty"`  // that turn was the owner's, which took it in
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

// boundPromptID is the turn the transcript proved runs the active hop ("" if none yet).
func boundPromptID(session, request string) string { return readHopBind(session, request).PromptID }

// ClaudeHopSubmitted is UserPromptSubmit for the active hop's prompt: it is now in a turn or in Claude's queue. It
// binds no prompt id (the one this hook carries may be the owner's running turn), and never touches a proof.
func ClaudeHopSubmitted(session, prompt string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || !isHopPrompt(prompt, record.Request) {
		return false
	}
	b := readHopBind(session, record.Request)
	if b.Submitted {
		return true
	}
	b.Submitted = true
	return writeHopBind(b) == nil
}

// TypedGuardSubmitted: the active hop was submitted (or proven to run), so it is not text sitting unsent.
func TypedGuardSubmitted(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok {
		return false
	}
	b := readHopBind(session, record.Request)
	return b.Submitted || b.PromptID != "" || record.PromptID != ""
}

// TypedGuardQueued: the active hop was typed while Claude was busy.
func TypedGuardQueued(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	return ok && record.Queued
}

// ClaudeHopProven returns the turn proven to run the active hop, trying the transcript when none is yet. A proof
// is written once and never replaced.
func ClaudeHopProven(session, transcriptPath string) string {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" {
		return ""
	}
	b := readHopBind(session, record.Request)
	if b.PromptID != "" {
		return b.PromptID
	}
	t := transcriptHop(transcriptPath, record.Request)
	if !t.Known || t.Turn == "" {
		return ""
	}
	b.PromptID, b.Absorbed = t.Turn, t.Absorbed
	if writeHopBind(b) != nil {
		return ""
	}
	return b.PromptID
}

// HopEnd is what a Claude turn ending (Stop or Interrupt) means for the active hop.
type HopEnd int

const (
	HopKeep    HopEnd = iota // not proven over: keep the guard
	HopEnded                 // this turn ran the hop
	HopAbandon               // the hop ran in another turn, which ended without a Stop, and now a later one ended
)

// ClaudeHopEnd decides what the end of turn promptID means. absorbed: the hop ran inside the owner's turn, so
// that turn's reply is the owner's, not the hop's.
func ClaudeHopEnd(session, transcriptPath, promptID string) (end HopEnd, absorbed bool) {
	if promptID == "" {
		return HopKeep, false
	}
	bound := ClaudeHopProven(session, transcriptPath)
	if bound == "" {
		return HopKeep, false
	}
	record, _ := readTerminalGuard(session, "active")
	if promptID == bound {
		return HopEnded, readHopBind(session, record.Request).Absorbed
	}
	return HopAbandon, false
}

// cancelDoubtWindow: after a cancel, a turn that isn't proven to be the hop's is refused for this long anyway (its
// own first tool call can come before its transcript entry). After that only the proven turn is.
var cancelDoubtWindow = 10 * time.Minute

type hopCancel struct {
	Session string    `json:"session"`
	Request string    `json:"request"`
	At      time.Time `json:"at"`
}

// MarkTypedHopCancelled records that request's sender cancelled it, before the daemon lets go of it.
func MarkTypedHopCancelled(session, request string) error {
	return writeGuardJSON(session, hopCancelKind(request), hopCancel{Session: session, Request: request, At: time.Now()})
}

// TypedHopCancelled: the active hop's sender cancelled it.
func TypedHopCancelled(session string) bool {
	_, ok := activeCancel(session)
	return ok
}

func activeCancel(session string) (hopCancel, bool) {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" {
		return hopCancel{}, false
	}
	var c hopCancel
	if readGuardJSON(session, hopCancelKind(record.Request), &c) != nil || c.Request != record.Request || c.Session != session {
		return hopCancel{}, false
	}
	return c, true
}

// CancelledHopRefuses: a tool call in turn promptID belongs to a cancelled hop and is refused, whatever the daemon
// (which let go of the hop) says. The proven turn always is; any turn is for cancelDoubtWindow after the cancel.
func CancelledHopRefuses(session, transcriptPath, promptID string) bool {
	c, ok := activeCancel(session)
	if !ok {
		return false
	}
	if bound := ClaudeHopProven(session, transcriptPath); bound != "" {
		return promptID == "" || promptID == bound
	}
	return time.Since(c.At) < cancelDoubtWindow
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
