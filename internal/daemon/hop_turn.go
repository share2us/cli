// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bufio"
	"bytes"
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
//     taking it in (an absorbed_mid_turn or delivered_to_agent remove, or a queued_command attachment), and then a
//     Stop or Interrupt for that turn. Anything in doubt keeps the guard.
//   - Esc or up-arrow puts queued text back into the input with a "popAll" queue-operation (the only removal
//     reasons seen in this host's transcripts are absorbed_mid_turn and delivered_to_agent).

// A long paste reaches Claude collapsed, and is submitted (and logged) wrapped: "\n\n<pasted_content id=\"x\">\n"
// + the text + "\n</pasted_content id=\"x\">\n" (checked live on 2.1.354, 2026-12-22; the prompt hook's text and the
// transcript entry are the same string, tabs turned into spaces).
var pastedOpen = regexp.MustCompile(`^<pasted_content id="[^"]*">\n?`)

// hopStart is text from where a delivered prompt's header would begin: past leading space and a paste wrapper.
func hopStart(text string) string {
	t := strings.TrimLeft(text, " \t\r\n")
	return strings.TrimPrefix(t, pastedOpen.FindString(t))
}

const hopHeaderPrefix = "[Share2Us] from device "

// isHopPrompt: text IS request's delivered prompt: it begins with its header (a header quoted further in, as in
// a pasted log or command output, is not the prompt).
func isHopPrompt(text, request string) bool {
	t := hopStart(text)
	if request == "" || !strings.HasPrefix(t, hopHeaderPrefix) {
		return false
	}
	first, _, _ := strings.Cut(t, "\n")
	return strings.Contains(first, ", request "+request+":")
}

// hopLineIn: some line of text begins request's header (a popAll joins every queued prompt it puts back).
func hopLineIn(text, request string) bool {
	for _, line := range strings.Split(text, "\n") {
		if isHopPrompt(line, request) {
			return true
		}
	}
	return false
}

// normWS drops all white space, for comparing texts Claude may have re-spaced.
func normWS(s string) string { return strings.Join(strings.Fields(s), "") }

// hopIn: text holds request's delivered prompt: it begins with it, or holds its exact text (expected, as its
// prompt hook saw it) among other queued prompts Claude merged with it.
func hopIn(text, request, expected string) bool {
	return isHopPrompt(text, request) || (expected != "" && strings.Contains(normWS(text), normWS(expected)))
}

// mergedHop: an entry of the hop's holds more than the hop. Compared with its prompt hook's text when known;
// otherwise only a pasted prompt can be checked (its wrapper must close the entry).
func mergedHop(text, expected string) bool {
	if expected != "" {
		return normWS(text) != normWS(expected)
	}
	t := strings.TrimSpace(text)
	open := pastedOpen.FindString(t)
	if open == "" {
		return false // can't tell: a reply that answered more than the hop is the accepted risk of a lost record
	}
	closing := "</" + strings.TrimPrefix(strings.TrimSuffix(open, "\n"), "<")
	return !strings.HasSuffix(t, closing) || strings.Count(t, "<pasted_content ") != 1
}

// hopTrace is what a Claude transcript shows about a hop.
type hopTrace struct {
	Turn     string // the prompt id of the turn that ran it ("" if none has)
	Absorbed bool   // that turn is not the hop's alone: a running turn took it in, or its entry holds other text too
	Known    bool   // false when anything is in doubt: callers keep the guard
	Removed  bool   // Claude put it back into the input (popAll) and it has not been queued again
	Enqueued bool   // it is in Claude's queue (enqueued, not since put back)
}

// hopScan is how far a window's transcript has been read for a hop, so each check reads only what was added
// (transcripts reach hundreds of MB). It is advisory: a stale copy written over a newer one only means reading a
// little again.
type hopScan struct {
	Session   string    `json:"session"`
	Request   string    `json:"request"`
	Path      string    `json:"path,omitempty"`
	Offset    int64     `json:"offset,omitempty"`
	Current   string    `json:"current,omitempty"` // the turn of the latest user entry read
	Removed   bool      `json:"removed,omitempty"`
	RemovedAt time.Time `json:"removed_at,omitempty"` // when Claude logged it put back into the input
	Enqueued  bool      `json:"enqueued,omitempty"`
	Turns     []string  `json:"turns,omitempty"` // the latest turns read, newest last
}

const maxSeenTurns = 64

// maxTranscriptLine: a longer line (a large tool result) is skipped unless it names the hop.
var maxTranscriptLine = 8 << 20

var (
	userEntryField   = []byte(`"type":"user"`)
	metaEntryField   = []byte(`"isMeta":true`)
	summaryField     = []byte(`"isCompactSummary":true`)
	promptIDFieldExp = regexp.MustCompile(`"promptId":"([^"\\]*)"`)
)

func (st *hopScan) noteTurn(id string) {
	if id == "" {
		return
	}
	st.Current = id
	if n := len(st.Turns); n > 0 && st.Turns[n-1] == id {
		return
	}
	st.Turns = append(st.Turns, id)
	if len(st.Turns) > maxSeenTurns {
		st.Turns = st.Turns[len(st.Turns)-maxSeenTurns:]
	}
}

func (st hopScan) seen(id string) bool {
	for _, t := range st.Turns {
		if t == id {
			return true
		}
	}
	return false
}

// readTranscriptLine reads one line. complete is false for a last line with no newline yet (being written). A line
// over maxTranscriptLine comes back as nil (long), with whether it contains needle.
func readTranscriptLine(r *bufio.Reader, needle []byte) (line []byte, n int64, complete, long, has bool, err error) {
	var tail []byte
	for {
		chunk, e := r.ReadSlice('\n')
		n += int64(len(chunk))
		if !long {
			line = append(line, chunk...)
			if len(line) > maxTranscriptLine {
				long, has = true, bytes.Contains(line, needle)
				tail, line = append([]byte(nil), line[max(0, len(line)-len(needle)):]...), nil
			}
		} else if !has {
			joined := append(tail, chunk...)
			has = bytes.Contains(joined, needle)
			tail = append([]byte(nil), joined[max(0, len(joined)-len(needle)):]...)
		}
		switch {
		case e == bufio.ErrBufferFull:
			continue
		case e == io.EOF:
			return line, n, false, long, has, nil
		case e != nil:
			return nil, n, false, false, false, e
		}
		if !long {
			has = bytes.Contains(line, needle)
		}
		return line, n, true, long, has, nil
	}
}

// scanTranscript continues st over path and returns what the transcript shows about request's delivered prompt,
// and the state to go on from. prompt is the hop's exact text as its prompt hook saw it ("" if unknown): an entry
// of the hop's holding anything else (Claude merged queued prompts into one turn) counts as absorbed, so its reply
// is never sent on. Only lines naming the hop are decoded; the rest only update the current turn. Known is false
// when anything is in doubt: a line still being written, a line naming the hop that can't be read, the hop's
// entry with no prompt id, or a turn that took it in with none.
func scanTranscript(path, request, prompt string, st hopScan) (hopTrace, hopScan) {
	if path == "" || request == "" {
		return hopTrace{}, st
	}
	f, err := os.Open(path)
	if err != nil {
		return hopTrace{}, st
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return hopTrace{}, st
	}
	if st.Path != path || info.Size() < st.Offset {
		st = hopScan{Session: st.Session, Request: st.Request, Path: path}
	}
	if _, err := f.Seek(st.Offset, io.SeekStart); err != nil {
		return hopTrace{}, st
	}
	needle := []byte(", request " + request + ":")
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, n, complete, long, has, err := readTranscriptLine(r, needle)
		if err != nil || (n > 0 && !complete) {
			return hopTrace{}, st // unreadable, or a line still being written: wait for it
		}
		if n == 0 {
			return hopTrace{Known: true, Removed: st.Removed, Enqueued: st.Enqueued}, st
		}
		switch {
		case long:
			// A complete line over the limit (a big tool result, or one naming the hop that can't be read) is
			// passed over: it proves nothing, so a hop it might have run stays guarded.
		case !has:
			if bytes.Contains(line, userEntryField) && !bytes.Contains(line, metaEntryField) && !bytes.Contains(line, summaryField) {
				if m := promptIDFieldExp.FindSubmatch(line); m != nil {
					st.noteTurn(string(m[1]))
				}
			}
		default:
			// A complete line naming the request that can't be read as one of the hop's (damaged, no prompt id,
			// command output quoting it) proves nothing and is passed over.
			if t, ok := hopLine(line, request, prompt, &st); ok && t.Turn != "" {
				st.Offset += n
				return t, st
			}
		}
		st.Offset += n
	}
}

// hopLine reads a line naming the hop. ok is false when it can't be read safely.
func hopLine(line []byte, request, prompt string, st *hopScan) (hopTrace, bool) {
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
		Timestamp time.Time       `json:"timestamp"`
	}
	if json.Unmarshal(line, &entry) != nil {
		return hopTrace{}, false
	}
	switch entry.Type {
	case "user":
		if entry.Message.Role != "user" || entry.IsMeta || entry.IsCompactSummary {
			return hopTrace{}, true
		}
		if text := humanText(entry.Message.Content); hopIn(text, request, prompt) {
			if entry.PromptID == "" {
				return hopTrace{}, false
			}
			return hopTrace{Turn: entry.PromptID, Absorbed: mergedHop(text, prompt), Known: true}, true
		}
		st.noteTurn(entry.PromptID)
	case "attachment":
		if entry.Attachment.Type == "queued_command" && hopIn(humanText(entry.Attachment.Prompt), request, prompt) {
			return absorbedBy(st.Current)
		}
	case "queue-operation":
		content := humanText(entry.Content)
		if entry.Operation == "popAll" {
			if hopIn(content, request, prompt) || hopLineIn(content, request) {
				// Esc or up-arrow put every queued prompt back into the input, the hop's among them.
				st.Removed, st.RemovedAt, st.Enqueued = true, entry.Timestamp, false
			}
			return hopTrace{}, true
		}
		if !hopIn(content, request, prompt) {
			return hopTrace{}, true
		}
		switch {
		case entry.Operation == "enqueue":
			st.Removed, st.Enqueued = false, true
		case entry.Operation == "remove" && (entry.Reason == "absorbed_mid_turn" || entry.Reason == "delivered_to_agent"):
			// Taken in by the running turn (logged before the attachment that carries it), or handed to an agent
			// working inside it. Any other reason is unknown: nothing is concluded from it.
			return absorbedBy(st.Current)
		}
	}
	return hopTrace{}, true
}

func absorbedBy(turn string) (hopTrace, bool) {
	if turn == "" {
		return hopTrace{}, false
	}
	return hopTrace{Turn: turn, Absorbed: true, Known: true}, true
}

// transcriptHop reads path from the start.
func transcriptHop(path, request, prompt string) hopTrace {
	t, _ := scanTranscript(path, request, prompt, hopScan{})
	return t
}

// TranscriptHopTurn is the prompt id of the turn that ran request's delivered prompt ("" if none has yet).
func TranscriptHopTurn(path, request string) (promptID string, known bool) {
	t := transcriptHop(path, request, "")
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

// What the hooks learn about the active hop lives in files of its own, keyed by the request and never in the active
// marker (a write-back there could revive an ended marker or overwrite the next one). Each has one kind of writer,
// so no read-modify-write races another: the submit record only the prompt hook writes, the proof is written once
// (any two provers read the same transcript), and the scan state is advisory. A file left for an ended request
// names nothing anyone reads.

// hopSubmit is written by the hop's UserPromptSubmit only.
type hopSubmit struct {
	Session    string    `json:"session"`
	Request    string    `json:"request"`
	Submitted  bool      `json:"submitted,omitempty"`  // it is in a turn or Claude's queue
	Prompt     string    `json:"prompt,omitempty"`     // its exact text
	Transcript string    `json:"transcript,omitempty"` // the window's transcript, for the daemon's own checks
	At         time.Time `json:"at,omitempty"`         // its latest submit (it may be sent again after a popAll)
}

// hopBind is the proof: the turn the transcript showed running the hop. Written once, never replaced.
type hopBind struct {
	Session  string `json:"session"`
	Request  string `json:"request"`
	PromptID string `json:"prompt_id,omitempty"`
	Absorbed bool   `json:"absorbed,omitempty"` // that turn wasn't the hop's alone, so its reply isn't the hop's
}

func hopKind(prefix, request string) string {
	h := sha256.Sum256([]byte(request))
	return prefix + "-" + hex.EncodeToString(h[:8])
}

func hopBindKind(request string) string   { return hopKind("bind", request) }
func hopCancelKind(request string) string { return hopKind("cancel", request) }
func hopSubmitKind(request string) string { return hopKind("sub", request) }
func hopScanKind(request string) string   { return hopKind("scan", request) }

// hopFileKinds are every per-request file of a hop.
func hopFileKinds(request string) []string {
	return []string{hopBindKind(request), hopCancelKind(request), hopSubmitKind(request), hopScanKind(request)}
}

func readHopBind(session, request string) hopBind {
	var b hopBind
	if request == "" || readGuardJSON(session, hopBindKind(request), &b) != nil || b.Session != session || b.Request != request {
		return hopBind{Session: session, Request: request}
	}
	return b
}

func writeHopBind(b hopBind) error { return writeGuardJSON(b.Session, hopBindKind(b.Request), b) }

func readHopSubmit(session, request string) hopSubmit {
	var b hopSubmit
	if request == "" || readGuardJSON(session, hopSubmitKind(request), &b) != nil || b.Session != session || b.Request != request {
		return hopSubmit{Session: session, Request: request}
	}
	return b
}

func readHopScan(session, request string) hopScan {
	var b hopScan
	if request == "" || readGuardJSON(session, hopScanKind(request), &b) != nil || b.Session != session || b.Request != request {
		return hopScan{Session: session, Request: request}
	}
	return b
}

// removeHopFiles drops every per-request file of session (a new hop begins).
func removeHopFiles(session string) {
	path, err := terminalGuardPath(session, "x")
	if err != nil {
		return
	}
	suffix := strings.TrimPrefix(filepath.Base(path), "x")
	for _, prefix := range []string{"bind-*", "cancel-*", "sub-*", "scan-*"} {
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
	b := readHopSubmit(session, record.Request)
	b.Submitted, b.Prompt, b.At = true, prompt, time.Now().UTC()
	if b.Transcript == "" {
		b.Transcript = transcriptPath
	}
	return writeGuardJSON(session, hopSubmitKind(record.Request), b) == nil
}

// CancelledHopPrompt: prompt is the active hop's, and its sender cancelled it: its submit is refused.
func CancelledHopPrompt(session, prompt string) bool {
	request := TypedGuardRequest(session)
	return isHopPrompt(prompt, request) && TypedHopCancelled(session)
}

// putBack: the transcript's latest word on the hop is Claude putting it back into the input, and it was not
// submitted again after that.
func putBack(sub hopSubmit, st hopScan) bool {
	return st.Removed && !st.RemovedAt.IsZero() && !sub.At.After(st.RemovedAt)
}

// StaleHopPrompt: prompt carries a Share2Us delivered-task header that is not the active hop's (one that already
// ended, put back into the input by an Esc, or recalled from history). Its UserPromptSubmit is refused: run now,
// nothing would guard it.
func StaleHopPrompt(session, prompt string) bool {
	if !hopHeader.MatchString(hopStart(prompt)) {
		return false
	}
	record, ok := readTerminalGuard(session, "active")
	return !ok || record.Request == "" || !isHopPrompt(prompt, record.Request)
}

var hopHeader = regexp.MustCompile(`^\[Share2Us\] from device [^\n]*, request [^\s:]+:`)

// TypedGuardSubmitted: the active hop was submitted (and not since put back into the input), or proven to run, so
// it is not text sitting unsent.
func TypedGuardSubmitted(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok {
		return false
	}
	if record.PromptID != "" || readHopBind(session, record.Request).PromptID != "" {
		return true
	}
	sub, st := readHopSubmit(session, record.Request), readHopScan(session, record.Request)
	return st.Enqueued || (sub.Submitted && !putBack(sub, st))
}

// TypedGuardAbsorbed: the turn proven to run the active hop is not the hop's alone.
func TypedGuardAbsorbed(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	return ok && readHopBind(session, record.Request).Absorbed
}

// TypedGuardQueued: the active hop was typed while Claude was busy.
func TypedGuardQueued(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	return ok && record.Queued
}

// hopRefresh reads what was added to the window's transcript (transcriptPath, or the one a hook recorded) and
// writes a proof once it shows the turn that ran the active hop.
func hopRefresh(session, transcriptPath string) (request string, b hopBind, t hopTrace, st hopScan) {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.Request == "" {
		return "", hopBind{}, hopTrace{}, hopScan{}
	}
	request = record.Request
	b = readHopBind(session, request)
	st = readHopScan(session, request)
	if b.PromptID != "" {
		return request, b, hopTrace{Turn: b.PromptID, Absorbed: b.Absorbed, Known: true}, st
	}
	sub := readHopSubmit(session, request)
	if transcriptPath == "" {
		transcriptPath = st.Path
	}
	if transcriptPath == "" {
		transcriptPath = sub.Transcript
	}
	before := st
	t, st = scanTranscript(transcriptPath, request, sub.Prompt, st)
	if t.Known && t.Turn != "" {
		// The proof is stored before the read position moves past it: lost in between, it would never be read again.
		if proof := readHopBind(session, request); proof.PromptID != "" {
			return request, proof, hopTrace{Turn: proof.PromptID, Absorbed: proof.Absorbed, Known: true}, st
		}
		b.PromptID, b.Absorbed = t.Turn, t.Absorbed
		if writeHopBind(b) != nil {
			return request, hopBind{Session: session, Request: request}, hopTrace{}, before
		}
	}
	if st.Path != before.Path || st.Offset != before.Offset || st.Removed != before.Removed || st.Current != before.Current || st.Enqueued != before.Enqueued {
		_ = writeGuardJSON(session, hopScanKind(request), st)
	}
	return request, b, t, st
}

// ClaudeHopProven returns the turn proven to run the active hop, trying the transcript when none is yet.
func ClaudeHopProven(session, transcriptPath string) string {
	_, b, _, _ := hopRefresh(session, transcriptPath)
	return b.PromptID
}

// HopLeftQueue: Claude put the active hop back into the input (popAll) and it has not been queued or run since.
// It refreshes from the transcript a hook recorded.
func HopLeftQueue(session string) bool {
	request, b, t, st := hopRefresh(session, "")
	return request != "" && b.PromptID == "" && t.Known && putBack(readHopSubmit(session, request), st)
}

// HopMayStillRun: the active hop is submitted (in Claude's queue) but not proven to have run, and the Claude
// process that holds that queue is alive. Its marker is never cleared as an orphan: when Claude dequeues it no
// prompt hook fires, so nothing else would guard it.
func HopMayStillRun(session string) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || record.PID <= 1 || !processAlive(record.PID) {
		return false
	}
	return ClaudeHopProven(session, "") == "" && TypedGuardSubmitted(session)
}

// SettleCancelledHop ends a cancelled hop's marker that can no longer run: the Claude process that held it is gone
// or the session now runs in another (its queue went with it), it was put back into the input or never submitted
// (its submit is refused now), or its turn ran and the window is idle again. pid is the session's Claude now;
// idle, that its window shows no running turn. True when there is no cancelled marker left.
func SettleCancelledHop(session string, pid int, idle bool) bool {
	record, ok := readTerminalGuard(session, "active")
	if !ok || !TypedHopCancelled(session) {
		return true
	}
	gone := record.PID <= 1 || !processAlive(record.PID) || (pid > 1 && pid != record.PID)
	if gone || HopLeftQueue(session) || (idle && (!TypedGuardSubmittedNow(session) || ClaudeHopProven(session, "") != "")) {
		return EndTypedGuard(session, record.Request) == nil
	}
	return false
}

// TypedGuardSubmittedNow is TypedGuardSubmitted after refreshing from the window's transcript, for the daemon.
func TypedGuardSubmittedNow(session string) bool {
	hopRefresh(session, "")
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
	_, b, t, st := hopRefresh(session, transcriptPath)
	if b.PromptID != "" {
		return promptID == "" || promptID == b.PromptID
	}
	return promptID == "" || !t.Known || !st.seen(promptID)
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
