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
	"runtime"
	"sort"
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
	// Created orders a session's open typed-guard records (oldest first); a rewrite (binding the prompt id) keeps it.
	Created time.Time `json:"created,omitempty"`
}

func terminalGuardPath(session, kind string) (string, error) {
	if session == "" {
		return "", os.ErrInvalid
	}
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(terminalGuardDir(base), kind+"-"+guardHash(session)+".json"), nil
}

func terminalGuardDir(base string) string {
	return filepath.Join(base, "share2us", "agents", "terminal-guards")
}

func guardHash(s string) string {
	hash := sha256.Sum256([]byte(s))
	return hex.EncodeToString(hash[:])
}

// typedGuardPath is one typed hop's record: active-<sha(session)>-<sha(request)>.json. Each lease has its own file,
// so a second lease in the same window never overwrites the first one's fail-closed record. (Before slice 2b a
// session had one active-<sha(session)>.json; that legacy file is still read, see typedGuardEntries.)
func typedGuardPath(session, request string) (string, error) {
	if session == "" || request == "" {
		return "", os.ErrInvalid
	}
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(terminalGuardDir(base), "active-"+guardHash(session)+"-"+guardHash(request)+".json"), nil
}

func writeTerminalGuard(session, kind string, record terminalGuardRecord) error {
	path, err := terminalGuardPath(session, kind)
	if err != nil {
		return err
	}
	return writeGuardFile(path, record)
}

func writeGuardFile(path string, record terminalGuardRecord) error {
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
	return readGuardFile(path, session)
}

func readGuardFile(path, session string) (terminalGuardRecord, bool) {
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
	owned := func(r terminalGuardRecord) bool { return r.PID == pid }
	_ = removeGuardIf(session, "proof", owned)
	for _, e := range typedGuardEntries(session) {
		_ = removeGuardFileIf(e.path, session, owned)
	}
}

// removeGuardIf removes a guard record only while owns(record) holds. On Windows a remove can fail while another
// handle reads the record (a sharing violation); it is retried, re-reading the record each time, so a record a new
// owner wrote meanwhile (a resumed process, the next request) is never removed.
func removeGuardIf(session, kind string, owns func(terminalGuardRecord) bool) error {
	path, err := terminalGuardPath(session, kind)
	if err != nil {
		return err
	}
	return removeGuardFileIf(path, session, owns)
}

func removeGuardFileIf(path, session string, owns func(terminalGuardRecord) bool) error {
	for i := 0; ; i++ {
		if record, ok := readGuardFile(path, session); !ok || !owns(record) {
			return nil
		}
		err := os.Remove(path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if runtime.GOOS != "windows" || i >= 20 {
			return err
		}
		time.Sleep(time.Duration(5+i*5) * time.Millisecond)
	}
}

// BeginTypedGuard persists the active hop before any remote text is pasted.
// If the daemon dies, the hook can still deny tool use until the turn ends.
// Each request gets its own record; the window stays guarded while any is open.
func BeginTypedGuard(session, request string, pid int) error {
	return beginTypedGuard(session, request, pid, false)
}

// AddTypedGuard writes a task's marker beside any others in the session (no replacing). Today's delivery uses
// BeginTypedGuard; this is for several open tasks per window (slice 2c).
func AddTypedGuard(session, request string, pid int) error {
	return writeTypedGuard(session, request, pid, false)
}

func writeTypedGuard(session, request string, pid int, queued bool) error {
	return writeTypedGuardAt(session, request, pid, queued, time.Now().UTC())
}

func writeTypedGuardAt(session, request string, pid int, queued bool, created time.Time) error {
	if request == "" || pid <= 1 {
		return os.ErrInvalid
	}
	path, err := typedGuardPath(session, request)
	if err != nil {
		return err
	}
	return writeGuardFile(path, terminalGuardRecord{Session: session, Request: request, PID: pid, Queued: queued,
		Created: created})
}

func beginTypedGuard(session, request string, pid int, queued bool) error {
	created := time.Now().UTC()
	if err := writeTypedGuardAt(session, request, pid, queued, created); err != nil {
		return err
	}
	sweepOlderTypedGuards(session, request, created)
	return nil
}

// sweepOlderTypedGuards: delivery still guards one typed task per window at a time (until slice 2c), so a new task
// replaces any other marker in the session, as the old single file did: a leftover (a daemon restart, a missed end)
// must not keep the window read-only after the task that replaced it ends. Only markers created strictly before this
// one (a legacy file has no creation time, so it always is) are removed: two begins racing on one window (write A,
// write B, A sweeps, B sweeps) then leave the newer marker instead of deleting each other's and failing open. A
// corrupt or unreadable marker is left to the orphan sweep.
func sweepOlderTypedGuards(session, request string, created time.Time) {
	for _, e := range typedGuardEntries(session) {
		if e.placeholder || e.record.Request == request || !sortsBefore(e.record, created, request) {
			continue
		}
		other := e.record.Request
		_ = removeGuardFileIf(e.path, session, func(r terminalGuardRecord) bool {
			return r.Request == other && sortsBefore(r, created, request)
		})
	}
}

// sortsBefore: r sorts before a record of request created at created, in typedGuardEntries' order (creation time,
// then request). Two begins in one clock tick then leave exactly one marker: the one that sorts last.
func sortsBefore(r terminalGuardRecord, created time.Time, request string) bool {
	if !r.Created.Equal(created) {
		return r.Created.Before(created)
	}
	return r.Request < request
}

// typedGuardEntry is one open typed-guard record and the file it lives in.
type typedGuardEntry struct {
	path   string
	record terminalGuardRecord
	// placeholder: the marker exists but its record is unknown (Request is "unreadable:<name>"). corrupt: it was read
	// but does not parse (or names no request), so only an orphan sweep may remove it; otherwise it could not be read
	// at all (held open on Windows, permissions) and is never removed here.
	placeholder, corrupt bool
}

// typedGuardEntries lists session's open typed-guard records, oldest first by their stored creation time. A legacy
// single-file record (written before slice 2b by an older daemon) counts as one more open record; it has no creation
// time, so it sorts first.
func typedGuardEntries(session string) []typedGuardEntry {
	if session == "" {
		return nil
	}
	base, err := userConfigDir()
	if err != nil {
		return nil
	}
	dir := terminalGuardDir(base)
	// Names are matched by prefix, not a glob over the full path: a config dir with '[' or '*' in it must not hide
	// every marker (the guard would fail open).
	prefix, legacy := "active-"+guardHash(session)+"-", "active-"+guardHash(session)+".json"
	names, err := os.ReadDir(dir)
	var out []typedGuardEntry
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// The markers cannot be listed (permissions, a held directory on Windows): assume one is open, fail closed.
		return []typedGuardEntry{{path: dir, placeholder: true,
			record: terminalGuardRecord{Session: session, Request: "unreadable:" + filepath.Base(dir)}}}
	}
	for _, n := range names {
		name := n.Name()
		if name != legacy && !(strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".json")) {
			continue
		}
		path := filepath.Join(dir, name)
		switch record, state := readTypedMarker(path); state {
		case markerOK:
			out = append(out, typedGuardEntry{path: path, record: record})
		case markerLocked, markerCorrupt:
			// A marker that exists but cannot be read (held open on Windows) or does not parse (truncated, no
			// request) still guards: fail closed. Its request is unknown, so nothing binds or ends it here; a later
			// read sees the real record, and an old corrupt one is cleared by the orphan sweep.
			out = append(out, typedGuardEntry{path: path, placeholder: true, corrupt: state == markerCorrupt,
				record: terminalGuardRecord{Session: session, Request: "unreadable:" + name}})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].record, out[j].record
		if !a.Created.Equal(b.Created) {
			return a.Created.Before(b.Created)
		}
		return a.Request < b.Request
	})
	return out
}

type markerState int

const (
	markerGone markerState = iota
	markerOK
	markerLocked  // exists but cannot be read
	markerCorrupt // read, but not a typed-guard record of this session with a request
)

// readTypedMarker reads a typed-guard marker file. Its record must name the session its file name carries
// (active-<sha(session)>[-<sha(request)>].json) and a request; anything else that was read is corrupt.
func readTypedMarker(path string) (terminalGuardRecord, markerState) {
	data, err := readFileRetry(path)
	if errors.Is(err, os.ErrNotExist) {
		return terminalGuardRecord{}, markerGone
	}
	if err != nil {
		return terminalGuardRecord{}, markerLocked
	}
	var record terminalGuardRecord
	if json.Unmarshal(data, &record) != nil || record.Request == "" || record.Session == "" ||
		markerSessionHash(filepath.Base(path)) != guardHash(record.Session) {
		return terminalGuardRecord{}, markerCorrupt
	}
	return record, markerOK
}

// removeCorruptGuardFile removes path only while it still reads as corrupt, re-checking on each Windows retry: a
// marker that has since been rewritten with a real record, or that cannot be read at all, is left alone.
// markerSessionHash is the sha(session) part of a typed-guard marker's file name ("" if the name is not one).
func markerSessionHash(name string) string {
	rest, ok := strings.CutPrefix(name, "active-")
	if !ok || !strings.HasSuffix(rest, ".json") || len(rest) < 64 {
		return ""
	}
	return rest[:64]
}

func removeCorruptGuardFile(path string) error {
	for i := 0; ; i++ {
		if _, state := readTypedMarker(path); state != markerCorrupt {
			return nil
		}
		err := os.Remove(path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if runtime.GOOS != "windows" || i >= 20 {
			return err
		}
		time.Sleep(time.Duration(5+i*5) * time.Millisecond)
	}
}

// typedGuardEntryFor is request's open record in session (its own file, or the legacy file if that holds request).
func typedGuardEntryFor(session, request string) (typedGuardEntry, bool) {
	if request == "" {
		return typedGuardEntry{}, false
	}
	for _, e := range typedGuardEntries(session) {
		if e.record.Request == request {
			return e, true
		}
	}
	return typedGuardEntry{}, false
}

// TypedGuard is the hook's view of one open typed-guard record.
type TypedGuard struct {
	Request  string
	PromptID string
	Queued   bool
	// Placeholder: the marker exists but its record is unknown (Request is "unreadable:<name>"). It counts for the
	// deny, but is never bound, completed or abandoned.
	Placeholder bool
}

// TypedGuardBusy: session has a typed-guard marker that keeps `agent run` out. A marker that does not parse counts
// only while it is younger than orphanAge (the orphan sweeps remove it after that), so it cannot block runs forever;
// a real record, or a marker that cannot be read at all, always counts.
func TypedGuardBusy(session string, orphanAge time.Duration) bool {
	for _, e := range typedGuardEntries(session) {
		if !e.corrupt || !olderThan(e.path, orphanAge) {
			return true
		}
	}
	return false
}

// olderThan: path is a regular file last written at least age ago.
func olderThan(path string, age time.Duration) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) >= age
}

// SweepCorruptTypedGuards removes every session's typed-guard markers that do not parse and are older than minAge
// (the daemon's guard sweep), and returns how many it removed. A marker that cannot be read is never removed.
func SweepCorruptTypedGuards(minAge time.Duration) int {
	base, err := userConfigDir()
	if err != nil {
		return 0
	}
	dir := terminalGuardDir(base)
	names, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, entry := range names {
		if markerSessionHash(entry.Name()) == "" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if !olderThan(path, minAge) {
			continue
		}
		if _, state := readTypedMarker(path); state != markerCorrupt {
			continue
		}
		if removeCorruptGuardFile(path) == nil {
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				n++
			}
		}
	}
	return n
}

// TypedGuards lists session's open typed-guard records, oldest first.
func TypedGuards(session string) []TypedGuard {
	var out []TypedGuard
	for _, e := range typedGuardEntries(session) {
		out = append(out, TypedGuard{Request: e.record.Request, PromptID: e.record.PromptID, Queued: e.record.Queued,
			Placeholder: e.placeholder})
	}
	return out
}

// TypedGuardRequests lists the requests with an open typed-guard record in session, oldest first.
func TypedGuardRequests(session string) []string {
	var out []string
	for _, e := range typedGuardEntries(session) {
		out = append(out, e.record.Request)
	}
	return out
}

// TypedGuardRequest is the oldest open typed-guard request in session ("" when none). Use TypedGuardRequests or
// TypedGuardOpen where more than one may be open.
func TypedGuardRequest(session string) string {
	if entries := typedGuardEntries(session); len(entries) > 0 {
		return entries[0].record.Request
	}
	return ""
}

// TypedGuardOpen: request still has its typed-guard record in session.
func TypedGuardOpen(session, request string) bool {
	_, ok := typedGuardEntryFor(session, request)
	return ok
}

// TypedHopNotStarted: the typed hop was queued behind the owner's turn and Claude hasn't
// submitted it yet (no prompt id bound, and its header isn't in the transcript). The turn
// running now is the owner's: the hop's restrictions and turn-end checks don't apply yet.
// An unreadable transcript counts as started (fail closed).
func TypedHopNotStarted(session, request, transcriptPath string) bool {
	e, ok := typedGuardEntryFor(session, request)
	return ok && recordNotStarted(e.record, transcriptPath)
}

func recordNotStarted(record terminalGuardRecord, transcriptPath string) bool {
	if !record.Queued || record.PromptID != "" || record.Request == "" || transcriptPath == "" {
		return false
	}
	b, err := os.ReadFile(transcriptPath)
	if err != nil {
		return false
	}
	return !strings.Contains(string(b), ", request "+record.Request+":")
}

// BindTypedPromptID is called by UserPromptSubmit for the exact pasted
// Share2Us prompt. Claude carries this prompt_id through its tool hooks even
// when internal transcript entries are appended during the turn. Only the
// unbound record whose request header the prompt carries is bound.
func BindTypedPromptID(session, prompt, promptID string) bool {
	if promptID == "" || !strings.Contains(prompt, "[Share2Us] from device ") {
		return false
	}
	for _, e := range typedGuardEntries(session) {
		record := e.record
		if e.placeholder || record.PromptID != "" || !strings.Contains(prompt, ", request "+record.Request+":") {
			continue
		}
		record.PromptID = promptID
		// One prompt binds one marker (the oldest that matches): every reader of "the task bound to this turn"
		// (the Stop hook, Codex's turn-finished) handles one. Several tasks in one turn are slice 2c's lease
		// manager, which ends them by their own reports.
		return writeGuardFile(e.path, record) == nil
	}
	return false
}

// TypedGuardPromptID is the prompt id bound to request's record ("" when unbound or not open).
func TypedGuardPromptID(session, request string) string {
	e, ok := typedGuardEntryFor(session, request)
	if !ok {
		return ""
	}
	return e.record.PromptID
}

// TypedGuardBound: some open record in session is bound to promptID.
func TypedGuardBound(session, promptID string) bool {
	return typedGuardBoundEntry(session, promptID) != nil
}

func typedGuardBoundEntry(session, promptID string) *typedGuardEntry {
	if promptID == "" {
		return nil
	}
	for _, e := range typedGuardEntries(session) {
		if e.record.PromptID == promptID {
			return &e
		}
	}
	return nil
}

// EndTypedGuard removes only request's record (its own file, and the legacy single file if that holds request),
// re-checking the owner on every Windows retry. Other leases' records in the session stay.
func EndTypedGuard(session, request string) error {
	if request == "" {
		return nil
	}
	owns := func(r terminalGuardRecord) bool { return r.Request == request }
	path, err := typedGuardPath(session, request)
	if err != nil {
		return err
	}
	errNew := removeGuardFileIf(path, session, owns)
	errLegacy := removeGuardIf(session, "active", owns)
	return errors.Join(errNew, errLegacy)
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

// ClearOrphanTypedGuard removes session's typed-guard records for request (its own file, and the legacy file if that
// holds request too) whose file is older than minAge, and reports whether none is left. A younger record, a request
// with no record, or a marker that cannot be read is left alone. request may be an "unreadable:<name>" placeholder:
// that marker is removed only if it is corrupt (it was read but does not parse), never if it could not be read. Each
// record is judged on its own: other leases' records in the session are untouched.
func ClearOrphanTypedGuard(session, request string, minAge time.Duration) bool {
	if request == "" {
		return false
	}
	found := false
	for _, e := range typedGuardEntries(session) {
		if e.record.Request != request {
			continue
		}
		found = true
		if !olderThan(e.path, minAge) {
			continue
		}
		switch {
		case e.corrupt:
			_ = removeCorruptGuardFile(e.path)
		case !e.placeholder:
			_ = removeGuardFileIf(e.path, session, func(r terminalGuardRecord) bool { return r.Request == request })
		}
	}
	if !found {
		return false
	}
	// Cleared only if no marker for request is really left: an unreadable one stays in place and must keep guarding.
	for _, e := range typedGuardEntries(session) {
		if e.record.Request == request {
			return false
		}
	}
	return true
}
