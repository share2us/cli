// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeZellij struct {
	sessions []string
	panes    map[string][]zellijPaneInfo
	screens  []string
	pasted   []string
	mu       sync.Mutex
	keys     []string
	entered  int
	onPaste  func()
	// pasteErrs: this many next pastes report an error (zellij's 1 s action timeout); pasteErrLost makes
	// such a paste never arrive, otherwise it still lands as zellij's queued paste does.
	pasteErrs int
	// scrolls counts ScrollToBottom calls; scrolledBeforePaste is set when one came before the first paste.
	scrolls             int
	scrolledBeforePaste bool
	rereadLast          bool
	scrollReadsNext     bool // the read after a scroll takes the next scripted screen
	lastScreen          string
	dumped              bool
	pasteErrLost        bool
	// pasteLate: an errored paste reaches the live input only after this many more reads (Claude draws a
	// bracketed paste late); 0 = at once.
	pasteLate int
	late      string
	// onPasteErr runs (unlocked) when a paste reports an error.
	onPasteErr func()
	// sessionsErr makes list-sessions fail (zellij busy); onScroll runs (locked) on ScrollToBottom.
	sessionsErr error
	onScroll    func()
	newTabs     []string // tab names opened via NewTab
	// live, when set, models Claude's input box instead of the fixed screens: keys, pastes
	// and Enter change it, and Dump renders it.
	live *liveInput
	// owner-terminal panes (NewCommandPane / ClosePane)
	newPanes   []fakeNewPane
	newPaneErr error
	// newPaneForce makes NewCommandPane answer with this pane id instead of the new one's.
	newPaneForce string
	closed       []string
}

// liveInput is a tiny model of Claude's input box for tests that depend on what the daemon
// types (clearing, pasting, restoring): one row of text, and whether a turn is running.
type liveInput struct {
	text string
	busy bool
}

func (l *liveInput) screen() string {
	s := "│ ❯ " + l.text + " │"
	if l.busy {
		s += "\nesc to interrupt"
	}
	return claudeFixture(s)
}

func claudeFixture(input string) string {
	return "────────────────────────\n" + input + "\n⏵⏵ auto mode on"
}

func (f *fakeZellij) Sessions(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessionsErr != nil {
		return nil, f.sessionsErr
	}
	return f.sessions, nil
}
func (f *fakeZellij) Panes(_ context.Context, session string) ([]zellijPaneInfo, error) {
	p, ok := f.panes[session]
	if !ok {
		return nil, errors.New("gone")
	}
	return p, nil
}
func (f *fakeZellij) Dump(context.Context, string, string) (string, error) {
	if f.live != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.late != "" {
			if f.pasteLate--; f.pasteLate < 0 {
				f.live.text += folded(f.late)
				f.late = ""
			}
		}
		return f.live.screen(), nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rereadLast && f.dumped {
		// The read right after a scroll: a scripted screen list models a pane that was not scrolled up.
		f.rereadLast = false
		return f.lastScreen, nil
	}
	if len(f.screens) == 0 {
		return "", errors.New("no screen")
	}
	s := f.screens[0]
	f.screens = f.screens[1:]
	f.lastScreen, f.dumped = s, true
	return s, nil
}

// folded is how Claude shows a paste in its input: a multi-line paste as one [Pasted text] marker.
func folded(text string) string {
	if strings.Contains(text, "\n") {
		return fmt.Sprintf("[Pasted text #1 +%d lines]", strings.Count(text, "\n"))
	}
	return text
}

func (f *fakeZellij) ScrollToBottom(context.Context, string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scrolls++
	if f.onScroll != nil {
		f.onScroll()
	}
	f.rereadLast = !f.scrollReadsNext
	return nil
}

func (f *fakeZellij) Paste(_ context.Context, _, _, text string) error {
	f.mu.Lock()
	if len(f.pasted) == 0 && f.scrolls > 0 {
		f.scrolledBeforePaste = true
	}
	failed := f.pasteErrs > 0
	if failed {
		f.pasteErrs--
	}
	lost := failed && f.pasteErrLost
	f.mu.Unlock()
	if failed && f.onPasteErr != nil {
		f.onPasteErr()
	}
	if lost {
		return errors.New("zellij: action timed out")
	}
	if f.live != nil {
		f.mu.Lock()
		if failed && f.pasteLate > 0 {
			f.late = text // lands a few reads later
		} else {
			f.live.text += folded(text)
		}
		f.mu.Unlock()
	}
	f.mu.Lock()
	f.pasted = append(f.pasted, text) // read by tests while the daemon is still delivering
	f.mu.Unlock()
	if f.onPaste != nil {
		f.onPaste()
	}
	if failed {
		return errors.New("zellij: action timed out") // ...but the text landed
	}
	return nil
}
func (f *fakeZellij) Enter(context.Context, string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.live != nil {
		f.live.text = "" // submitted (queued behind the turn when busy)
	}
	f.entered++
	return nil
}

func (f *fakeZellij) enters() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entered
}
func (f *fakeZellij) Key(_ context.Context, _, _, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = append(f.keys, key)
	if f.live != nil {
		switch key {
		case "Ctrl u":
			f.live.text = ""
		case "Ctrl e":
		case "Backspace":
			if r := []rune(f.live.text); len(r) > 0 {
				f.live.text = string(r[:len(r)-1])
			}
		default:
			if len([]rune(key)) == 1 {
				f.live.text += key
			}
		}
	}
	return nil
}

func (f *fakeZellij) NewTab(_ context.Context, _, name string) error {
	f.newTabs = append(f.newTabs, name)
	return nil
}

// NewCommandPane / ClosePane: a recorded fake. Tests set newPaneErr or read newPanes/closed.
type fakeNewPane struct {
	session, cwd, name string
	tabID              int
	argv               []string
	id                 string
}

func (f *fakeZellij) NewCommandPane(_ context.Context, session string, tabID int, cwd, name string, argv []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.newPaneErr != nil {
		return "", f.newPaneErr
	}
	id := fmt.Sprint(20 + len(f.newPanes))
	if f.newPaneForce != "" {
		id = f.newPaneForce // a misbehaving zellij answering with some other pane's id
	}
	f.newPanes = append(f.newPanes, fakeNewPane{session: session, tabID: tabID, cwd: cwd, name: name, argv: append([]string(nil), argv...), id: id})
	if f.panes != nil {
		// the pane list is what the daemon re-reads to verify identity
		f.panes[session] = append(f.panes[session], zellijPaneInfo{ID: 20 + len(f.newPanes) - 1, CWD: cwd, Title: name,
			TerminalCommand: strings.Join(argv, " "), Command: "/bin/sh"})
	}
	return id, nil
}

func (f *fakeZellij) ClosePane(_ context.Context, session, pane string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, session+"/"+pane)
	return nil
}

func TestParseClaudeScreen(t *testing.T) {
	tests := []struct {
		name string
		in   string
		safe bool
	}{
		{"empty", claudeFixture("│ ❯  │"), true},
		{"dim suggestion", claudeFixture("│ ❯ \x1b[2mTry \"fix typecheck errors\"\x1b[22m │"), true},
		{"owner text", claudeFixture("│ ❯ do not touch this │"), false},
		{"busy", claudeFixture("│ ❯  │\nesc to interrupt"), false},
		{"dialog", claudeFixture("Do you want to continue?\n  1. Yes\n  2. No\n│ ❯  │"), false},
		// Captured read-only from Claude Code 2.1.284 in the owner's scratch
		// pane. Its empty input uses a non-breaking space and a bare ANSI reset,
		// not the bordered form used by the synthetic fixtures above.
		{"real idle ansi", "\x1b[38;5;244m────────────────\n\x1b[m❯\u00a0\n\x1b[38;5;220m⏵⏵ auto mode on\x1b[m", true},
		{"shell prompt", "❯\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := safeClaudeInput(tt.in); got != tt.safe {
				t.Fatalf("safe = %v, want %v; state=%+v", got, tt.safe, parseClaudeScreen(tt.in))
			}
		})
	}
}

func TestClaudeStateIgnoresTranscriptWords(t *testing.T) {
	for _, transcript := range []string{"Do you want to continue?", "The UI said esc to interrupt"} {
		screen := transcript + "\nold answer\n────────────────────────\n❯\u00a0\n────────────────────────\n⏵⏵ auto mode on"
		if !safeClaudeInput(screen) {
			t.Fatalf("transcript %q made the idle input unsafe: %+v", transcript, parseClaudeScreen(screen))
		}
	}
	if safeClaudeInput("old answer\n────────────────────────\n❯\u00a0\nesc to interrupt\n────────────────────────") {
		t.Fatal("active busy status was ignored")
	}
}

func TestPastedClaudeInput(t *testing.T) {
	if !pastedClaudeInput(claudeFixture("│ ❯ [Share2Us] request r1 │"), "[Share2Us] request r1") {
		t.Fatal("exact pasted text was not recognised")
	}
	if !pastedClaudeInput(claudeFixture("│ ❯ [Pasted text +30 lines] │"), "many\nlines") {
		t.Fatal("folded paste was not recognised")
	}
	if !pastedClaudeInput(claudeFixture("\x1b[m❯\u00a0[Pasted text #1 +3 lines]"), "many\nlines") {
		t.Fatal("real Claude 2.1.284 folded paste was not recognised")
	}
	if pastedClaudeInput(claudeFixture("│ ❯ owner text [Pasted text +30 lines] │"), "many\nlines") {
		t.Fatal("mixed owner input was accepted")
	}
	unfolded := "────────────────────────\n❯ [Share2Us] from device d1, request r1:\n\n  fix\n────────────────────────\n⏵⏵ auto mode on"
	if !pastedClaudeInput(claudeFixture(unfolded), "[Share2Us] from device d1, request r1:\n\nfix") {
		t.Fatalf("unfolded multiline paste was not recognised: %+v", parseClaudeScreen(unfolded))
	}
	mixed := "────────────────────────\n❯ [Share2Us] from device d1, request r1:\n\n  owner text fix\n────────────────────────"
	if pastedClaudeInput(claudeFixture(mixed), "[Share2Us] from device d1, request r1:\n\nfix") {
		t.Fatal("owner text in an unfolded paste was accepted")
	}
}

func TestClaudePaneCommand(t *testing.T) {
	for _, command := range []string{"claude --resume id", "/usr/bin/claude", "s2u claude --resume id", "share2us claude", "/tmp/s2u-zellij-live claude"} {
		if !isClaudePaneCommandFor(command, "s2u-zellij-live") {
			t.Errorf("rejected %q", command)
		}
	}
	for _, command := range []string{"bash", "codex", "echo claude"} {
		if isClaudePaneCommandFor(command, "s2u-zellij-live") {
			t.Errorf("accepted %q", command)
		}
	}
}

func TestParseActiveZellijSessions(t *testing.T) {
	raw := "share2us [Created 2h ago] (current)\nold [Created 2d ago] (EXITED - attach to resurrect)\nother [Created now]\n"
	got := parseZellijSessions(raw)
	if len(got) != 2 || got[0] != "share2us" || got[1] != "other" {
		t.Fatalf("active sessions = %v", got)
	}
}

func TestResolveZellijPaneRequiresOneExactLiveMatch(t *testing.T) {
	dir := t.TempDir()
	binding := Binding{SessionID: "session-1", Project: dir, Tool: "claude", Zellij: &ZellijPane{Session: "stale-name", Pane: "4"}}
	session := DiscoveredSession{SessionID: "session-1", Project: dir, Tool: "claude", PID: 123, Live: true}
	z := &fakeZellij{sessions: []string{"renamed", "other"}, panes: map[string][]zellijPaneInfo{
		"renamed": {{ID: 4, CWD: dir, Command: "claude --resume session-1", TabName: "work"}},
		"other":   {{ID: 4, CWD: "/elsewhere", Command: "claude"}},
	}}
	process := func(pid int) *ZellijPane {
		if pid != 123 {
			t.Fatalf("pid = %d", pid)
		}
		return &ZellijPane{Session: "stale-name", Pane: "4"}
	}
	got, err := resolveZellijPaneWith(context.Background(), z, binding, session, process)
	if err != nil || got.Session != "renamed" || got.Pane != "4" || got.TabName != "work" {
		t.Fatalf("resolved = %+v, %v", got, err)
	}

	z.panes["other"] = []zellijPaneInfo{{ID: 4, CWD: dir, Command: "claude"}}
	if _, err := resolveZellijPaneWith(context.Background(), z, binding, session, process); err == nil {
		t.Fatal("duplicate pane ids across sessions were accepted")
	}
	z.panes["other"] = nil
	z.panes["renamed"][0].Exited = true
	if _, err := resolveZellijPaneWith(context.Background(), z, binding, session, process); err == nil {
		t.Fatal("exited pane was accepted")
	}
	z.panes["renamed"][0].Exited = false
	z.panes["renamed"][0].Held = true // paused before its first run: zellij leaves exited false
	if _, err := resolveZellijPaneWith(context.Background(), z, binding, session, process); err == nil {
		t.Fatal("held pane was accepted")
	}
	z.panes["renamed"][0].Held = false
	wrongProcess := func(int) *ZellijPane { return &ZellijPane{Session: "another", Pane: "4"} }
	if _, err := resolveZellijPaneWith(context.Background(), z, binding, session, wrongProcess); err == nil {
		t.Fatal("a process that moved panes was accepted")
	}
}

func TestResolveZellijPaneFailsClosedWhenAnySessionIsUnreadable(t *testing.T) {
	dir := t.TempDir()
	binding := Binding{SessionID: "session-1", Project: dir, Tool: "claude", Zellij: &ZellijPane{Session: "bound", Pane: "4"}}
	session := DiscoveredSession{SessionID: "session-1", Project: dir, Tool: "claude", PID: 123, Live: true}
	z := &fakeZellij{sessions: []string{"matching", "unreadable"}, panes: map[string][]zellijPaneInfo{
		"matching": {{ID: 4, CWD: dir, Command: "claude --resume session-1"}},
	}}
	process := func(int) *ZellijPane { return &ZellijPane{Session: "bound", Pane: "4"} }
	if _, err := resolveZellijPaneWith(context.Background(), z, binding, session, process); err == nil {
		t.Fatal("a match was trusted while another listed session could not be inspected")
	}
}

// Opt-in acceptance check against a disposable real Claude pane. The task is
// deliberately one word: this is the case Claude leaves unfolded instead of
// replacing it with a [Pasted text ...] marker.
//
// S2U_LIVE_ZELLIJ_SESSION=name S2U_LIVE_ZELLIJ_PANE=1 go test ./internal/daemon -run LiveZellijOneWord -v
func TestLiveZellijOneWordPaste(t *testing.T) {
	session, paneID := os.Getenv("S2U_LIVE_ZELLIJ_SESSION"), os.Getenv("S2U_LIVE_ZELLIJ_PANE")
	if session == "" || paneID == "" {
		t.Skip("set S2U_LIVE_ZELLIJ_SESSION and S2U_LIVE_ZELLIJ_PANE for a disposable idle Claude pane")
	}
	z := newSystemZellij()
	pane := resolvedZellijPane{Session: session, Pane: paneID}
	before, err := z.Dump(t.Context(), session, paneID)
	if err != nil {
		t.Fatal(err)
	}
	state := parseClaudeScreen(before)
	idle := !state.Busy && !state.Dialog && state.InputEmpty
	// Claude 2.1.284 sometimes renders its untouched suggestion without the
	// expected dim SGR bytes in dump-screen. For this opt-in live check only,
	// accept that known placeholder when the real cursor is still parked at the
	// prompt (owner text would move it right).
	if !idle && !state.Busy && !state.Dialog && strings.HasPrefix(state.Input, `Try "`) {
		if panes, err := z.Panes(t.Context(), session); err == nil {
			for _, p := range panes {
				if p.paneID() == paneID && len(p.CursorCoordinates) == 2 && p.CursorCoordinates[0] <= 3 {
					idle = true
				}
			}
		}
	}
	if !idle {
		t.Fatalf("Claude pane is not idle: %+v", state)
	}
	visible := "[Share2Us] from device live-test, request live-one-word:\n\nok"
	if err := z.Paste(t.Context(), session, paneID, visible); err != nil {
		t.Fatal(err)
	}
	if !waitForPastedClaudeInput(t.Context(), z, pane, visible) {
		after, _ := z.Dump(t.Context(), session, paneID)
		got := parseClaudeScreen(after)
		t.Fatalf("one-word prompt was not verified in the real input: %+v normalized=%q want=%q", got, withoutWhitespace(got.Input), withoutWhitespace(visible))
	}
	if err := z.Enter(t.Context(), session, paneID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		after, err := z.Dump(t.Context(), session, paneID)
		if err == nil && !pastedClaudeInput(after, visible) {
			t.Log("one-word prompt was verified and submitted in the real Claude pane")
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("Enter did not submit the verified one-word prompt")
}

// systemZellij.NewCommandPane against a scripted zellij: an old zellij that refuses --tab-id is asked
// again without it (clap refused it before anything ran), but no other failure is ever retried, because
// a zellij action that times out can still have opened the pane.
func TestNewCommandPaneFallsBackOnlyWhenTheFlagIsUnknown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stands in for zellij")
	}
	for name, tc := range map[string]struct {
		script string
		calls  int
		wantOK bool
		placed bool
	}{
		"current zellij": {script: `echo terminal_7`, calls: 1, wantOK: true, placed: true},
		"0.44.0 refuses --tab-id": {script: `case "$*" in *--tab-id*) echo "error: unexpected argument '--tab-id' found" >&2; exit 2;; esac; echo terminal_7`,
			calls: 2, wantOK: true},
		"timed out, may have landed": {script: `echo "Action timed out" >&2; exit 1`, calls: 1},
		"other argument error":       {script: `echo "error: the argument '--tab-id <TAB_ID>' cannot be used with '--x'" >&2; exit 2`, calls: 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "calls")
			exe := filepath.Join(dir, "zellij")
			body := "#!/bin/sh\necho \"$*\" >> " + log + "\n" + tc.script + "\n"
			if err := os.WriteFile(exe, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			z := &systemZellij{executable: exe}
			id, err := z.NewCommandPane(context.Background(), "s", 2, "", "s2u run", []string{"true"})
			raw, _ := os.ReadFile(log)
			calls := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(calls) != tc.calls {
				t.Fatalf("zellij ran %d times, want %d: %q", len(calls), tc.calls, calls)
			}
			if (err == nil) != tc.wantOK || (tc.wantOK && id != "7") {
				t.Fatalf("id %q err %v", id, err)
			}
			if tc.wantOK && strings.Contains(calls[len(calls)-1], "--tab-id 2 --no-focus") != tc.placed {
				t.Fatalf("last call %q, placed want %v", calls[len(calls)-1], tc.placed)
			}
		})
	}
}
