// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	Absorbed bool   // that turn is not the hop's alone: a running turn took it in, or its entry holds other text too
	Known    bool   // false when anything is in doubt: callers keep the guard
	Removed  bool   // its last queue event took it out of Claude's queue unrun
	TurnSeen bool   // the transcript has an entry of the turn asked about (it isn't a turn yet to start)
}

// maxTranscriptLine: a longer line (a large tool result) is skipped unless it may be the hop's.
var maxTranscriptLine = 8 << 20

// transcriptLines calls fn with each complete line of path, and with the final line when it has no newline
// (final=true). A line over maxTranscriptLine is passed as nil with whether it contains needle.
func transcriptLines(path, needle string, fn func(line []byte, final, long, hasNeedle bool) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		var line []byte
		long, has := false, false
		var tail []byte
		for {
			chunk, err := r.ReadSlice('\n')
			if !long {
				line = append(line, chunk...)
				if len(line) > maxTranscriptLine {
					long, has = true, strings.Contains(string(line), needle)
					tail, line = append([]byte(nil), line[max(0, len(line)-len(needle)):]...), nil
				}
			} else if !has {
				joined := append(tail, chunk...)
				has = strings.Contains(string(joined), needle)
				tail = append([]byte(nil), joined[max(0, len(joined)-len(needle)):]...)
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			if err == io.EOF {
				if len(line) == 0 && !long {
					return nil
				}
				fn(line, true, long, has)
				return nil
			}
			if err != nil {
				return err
			}
			break
		}
		if !fn(line, false, long, has) {
			return nil
		}
	}
}

// transcriptHop reads what the transcript shows about request's delivered prompt. prompt is the hop's exact text
// as its prompt hook saw it ("" if unknown): an entry holding anything else (Claude merged queued prompts into
// one turn) counts as absorbed, so its reply is never sent on. turn, when set, is checked for TurnSeen. Known is
// false when anything is in doubt: a line that may be the hop's can't be read, the hop's entry has no prompt id,
// or the turn that absorbed it has none.
func transcriptHop(path, request, prompt, turn string) hopTrace {
	if path == "" || request == "" {
		return hopTrace{}
	}
	needle := ", request " + request + ":"
	var out hopTrace
	current, removed, doubt, done, badTail := "", false, false, false, false
	err := transcriptLines(path, needle, func(line []byte, final, long, hasNeedle bool) bool {
		if long {
			if hasNeedle {
				doubt = true
				return false
			}
			return true // a large tool result, not the hop
		}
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
		if json.Unmarshal(line, &entry) != nil {
			if final || strings.Contains(string(line), needle) {
				doubt = true // a line being written, or the hop's own unreadable: wait
				return false
			}
			badTail = true // an old damaged line that isn't the hop's, unless nothing follows it
			return true
		}
		badTail = false
		if turn != "" && entry.PromptID == turn {
			out.TurnSeen = true
		}
		switch entry.Type {
		case "user":
			if entry.Message.Role != "user" {
				return true
			}
			if text := humanText(entry.Message.Content); !entry.IsMeta && !entry.IsCompactSummary && isHopPrompt(text, request) {
				if entry.PromptID == "" {
					doubt = true
					return false
				}
				out.Turn, out.Absorbed, done = entry.PromptID, prompt == "" || strings.TrimSpace(text) != strings.TrimSpace(prompt), true
				return false
			}
			if entry.PromptID != "" {
				current = entry.PromptID
			}
		case "attachment":
			if entry.Attachment.Type == "queued_command" && isHopPrompt(humanText(entry.Attachment.Prompt), request) {
				if current == "" {
					doubt = true
					return false
				}
				out.Turn, out.Absorbed, done = current, true, true
				return false
			}
		case "queue-operation":
			if !isHopPrompt(humanText(entry.Content), request) {
				return true
			}
			switch {
			case entry.Operation == "enqueue":
				removed = false
			case entry.Operation == "remove" && entry.Reason == "absorbed_mid_turn":
				// Claude logs the absorb before the attachment that carries the text into the turn.
				if current == "" {
					doubt = true
					return false
				}
				out.Turn, out.Absorbed, done = current, true, true
				return false
			case entry.Operation == "remove":
				removed = true
			}
		}
		return true
	})
	if err != nil || doubt || (badTail && !done) {
		return hopTrace{}
	}
	out.Known = true
	if !done {
		out.Removed = removed
	}
	return out
}

// TranscriptHopTurn is the prompt id of the turn that ran request's delivered prompt ("" if none has yet).
func TranscriptHopTurn(path, request string) (promptID string, known bool) {
	t := transcriptHop(path, request, "", "")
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
	Session    string `json:"session"`
	Request    string `json:"request"`
	Submitted  bool   `json:"submitted,omitempty"`  // its UserPromptSubmit fired: it is in a turn or Claude's queue
	Prompt     string `json:"prompt,omitempty"`     // its exact text, as its prompt hook saw it
	PromptID   string `json:"prompt_id,omitempty"`  // the turn the transcript proved ran it
	Absorbed   bool   `json:"absorbed,omitempty"`   // that turn wasn't the hop's alone, so its reply isn't the hop's
	Left       bool   `json:"left,omitempty"`       // the transcript last showed it taken out of Claude's queue unrun
	Transcript string `json:"transcript,omitempty"` // the window's transcript, for the daemon's own checks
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
func ClaudeHopSubmitted(session, prompt, transcriptPath string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || !isHopPrompt(prompt, record.Request) {
		return false
	}
	b := readHopBind(session, record.Request)
	if b.Submitted && b.Prompt != "" && (b.Transcript != "" || transcriptPath == "") {
		return true
	}
	b.Submitted = true
	if b.Prompt == "" {
		b.Prompt = prompt
	}
	if b.Transcript == "" {
		b.Transcript = transcriptPath
	}
	return writeHopBind(b) == nil
}

// StaleHopPrompt: prompt carries a Share2Us delivered-task header that is not the active hop's (one that already
// ended, put back into the input by an Esc, or recalled from history). Its UserPromptSubmit is refused: run now,
// nothing would guard it.
func StaleHopPrompt(session, prompt string) bool {
	if !strings.Contains(prompt, "[Share2Us] from device ") || !hopHeader.MatchString(prompt) {
		return false
	}
	record, ok := readTerminalGuard(session, "active")
	return !ok || record.Request == "" || !isHopPrompt(prompt, record.Request)
}

var hopHeader = regexp.MustCompile(`\[Share2Us\] from device [^\n]*, request [^\s:]+:`)

// TypedGuardSubmitted: the active hop was submitted (or proven to run), so it is not text sitting unsent.
func TypedGuardSubmitted(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok {
		return false
	}
	b := readHopBind(session, record.Request)
	return b.Submitted || b.PromptID != "" || record.PromptID != ""
}

// TypedGuardAbsorbed: the turn proven to run the active hop is the owner's, which took it in.
func TypedGuardAbsorbed(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	return ok && readHopBind(session, record.Request).Absorbed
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
	if transcriptPath == "" {
		transcriptPath = b.Transcript
	}
	t := transcriptHop(transcriptPath, record.Request, b.Prompt, "")
	if !t.Known {
		return ""
	}
	changed := false
	if b.Transcript == "" && transcriptPath != "" {
		b.Transcript, changed = transcriptPath, true
	}
	if t.Removed != b.Left {
		b.Left, changed = t.Removed, true
	}
	if t.Removed && b.Submitted {
		// It left Claude's queue unrun (an Esc put it back into the input, or it was cleared): it is text again,
		// not a submitted prompt, so the window's stuck watch and the unsent-text rules apply to it once more.
		b.Submitted, changed = false, true
	}
	if t.Turn != "" {
		b.PromptID, b.Absorbed, b.Left, changed = t.Turn, t.Absorbed, false, true
	}
	if changed && (writeHopBind(b) != nil || t.Turn == "") {
		return ""
	}
	return b.PromptID
}

// HopLeftQueue: the active hop was taken out of Claude's queue without running (an Esc put it back into the
// input, or it was cleared) and has not run since. It refreshes from the transcript a hook recorded.
func HopLeftQueue(session string) bool {
	ClaudeHopProven(session, "")
	record, ok := readTerminalGuard(session, "active")
	if !ok {
		return false
	}
	b := readHopBind(session, record.Request)
	return b.Left && b.PromptID == ""
}

// TypedGuardSubmittedNow is TypedGuardSubmitted after refreshing from the window's transcript, for the daemon.
func TypedGuardSubmittedNow(session string) bool {
	ClaudeHopProven(session, "")
	return TypedGuardSubmitted(session)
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

// CancelledHopRefuses: a tool call in turn promptID may belong to a cancelled hop, so it is refused whatever the
// daemon (which let go of the hop) says. Once proven, only the hop's turn is. Before that, only a turn the
// transcript already shows is let through: the hop hasn't run, so that turn isn't the hop's. A turn not yet in the
// transcript may be the hop's own, just started.
func CancelledHopRefuses(session, transcriptPath, promptID string) bool {
	if _, ok := activeCancel(session); !ok {
		return false
	}
	if bound := ClaudeHopProven(session, transcriptPath); bound != "" {
		return promptID == "" || promptID == bound
	}
	record, _ := readTerminalGuard(session, "active")
	t := transcriptHop(transcriptPath, record.Request, readHopBind(session, record.Request).Prompt, promptID)
	return promptID == "" || !t.TurnSeen // an unreadable transcript shows no turn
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
