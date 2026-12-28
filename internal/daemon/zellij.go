// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// zellijDriver is the narrow terminal-control surface used by live delivery.
// Tests provide a fake; the real driver always addresses a specific session
// and pane and bounds every command.
type zellijDriver interface {
	Sessions(context.Context) ([]string, error)
	Panes(context.Context, string) ([]zellijPaneInfo, error)
	Dump(context.Context, string, string) (string, error)
	Paste(context.Context, string, string, string) error
	Enter(context.Context, string, string) error
	// Key sends one key (a character, "Backspace", …) to a pane.
	Key(ctx context.Context, session, pane, key string) error
	// NewTab opens a new, named tab in a session. Used only to surface a loud
	// foreground warning when a bound pane cannot be located for a waiting prompt.
	NewTab(ctx context.Context, session, name string) error
	// NewCommandPane opens a NEW pane in a session that runs argv in a real PTY (cwd, name) and returns the
	// new pane's id. With tabID >= 0 it opens in that tab (zellij's stable tab id) without taking anyone's
	// focus; otherwise zellij puts it in the owner's current tab and focuses it. Used only by the owner-terminal
	// run (ADR-059).
	NewCommandPane(ctx context.Context, session string, tabID int, cwd, name string, argv []string) (string, error)
	// ClosePane closes one pane by id (best effort for callers).
	ClosePane(ctx context.Context, session, pane string) error
}

type zellijPaneInfo struct {
	ID      int    `json:"id"`
	Plugin  bool   `json:"is_plugin"`
	TabName string `json:"tab_name"`
	Title   string `json:"title"`
	Command string `json:"pane_command"` // the foreground process now
	// TerminalCommand is the argv the pane was LAUNCHED with (zellij 0.46 terminal_command); unlike
	// Command it does not change while the pane runs, so it is what a launched pane is identified by.
	TerminalCommand string `json:"terminal_command"`
	CWD             string `json:"pane_cwd"`
	Exited          bool   `json:"exited"`
	// Held: a command pane paused waiting for the owner (exited, or not started yet). zellij sets exited only
	// after the first run (v0.46.1: exited = is_held && !first_run), so a held pane is checked on its own: Enter
	// there re-runs the command, Esc drops to a shell, Ctrl-c closes it.
	Held              bool  `json:"is_held"`
	CursorCoordinates []int `json:"cursor_coordinates_in_pane"`
	// TabID is zellij's stable tab id (list-panes tab_id; absent in older zellij).
	TabID *int `json:"tab_id"`
}

func (p zellijPaneInfo) paneID() string { return strconv.Itoa(p.ID) }

type resolvedZellijPane struct {
	Session string
	Pane    string
	TabName string
	TabID   int // zellij's stable tab id, -1 when zellij did not report one
}

// ZellijLocation is safe display metadata for a pane whose process identity
// was revalidated. TabName is presentation only and is never used as an id.
type ZellijLocation struct {
	Session string
	Pane    string
	TabName string
}

// FindZellijLocation resolves a binding for CLI display using the same strict
// identity checks as delivery.
func FindZellijLocation(ctx context.Context, binding Binding, session DiscoveredSession) (ZellijLocation, bool) {
	pane, err := resolveZellijPane(ctx, newSystemZellij(), binding, session)
	if err != nil {
		return ZellijLocation{}, false
	}
	return ZellijLocation{Session: pane.Session, Pane: pane.Pane, TabName: pane.TabName}, true
}

type systemZellij struct{ executable string }

func newSystemZellij() *systemZellij {
	path, _ := exec.LookPath("zellij")
	// Snap's launcher refuses to run in some service/sandbox contexts, while
	// the versioned binary speaks to the same user socket directly.
	if strings.HasPrefix(path, "/snap/bin/") {
		if direct := "/snap/zellij/current/bin/zellij"; executable(direct) {
			path = direct
		}
	}
	return &systemZellij{executable: path}
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func (z *systemZellij) run(ctx context.Context, args ...string) ([]byte, error) {
	if z.executable == "" {
		return nil, errors.New("zellij is not installed")
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(cctx, z.executable, args...).Output()
}

func (z *systemZellij) Sessions(ctx context.Context) ([]string, error) {
	raw, err := z.run(ctx, "list-sessions", "--no-formatting")
	if err != nil {
		return nil, err
	}
	return parseZellijSessions(string(raw)), nil
}

func parseZellijSessions(raw string) []string {
	var sessions []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, "(EXITED") {
			continue
		}
		if i := strings.Index(line, " [Created "); i > 0 {
			line = line[:i]
		}
		if line != "" {
			sessions = append(sessions, line)
		}
	}
	return sessions
}

func (z *systemZellij) Panes(ctx context.Context, session string) ([]zellijPaneInfo, error) {
	raw, err := z.run(ctx, "--session", session, "action", "list-panes", "--all", "--json")
	if err != nil {
		return nil, err
	}
	var panes []zellijPaneInfo
	if err := json.Unmarshal(raw, &panes); err != nil {
		return nil, err
	}
	return panes, nil
}

func (z *systemZellij) Dump(ctx context.Context, session, pane string) (string, error) {
	raw, err := z.run(ctx, "--session", session, "action", "dump-screen", "--ansi", "--pane-id", "terminal_"+pane)
	return string(raw), err
}

func (z *systemZellij) Paste(ctx context.Context, session, pane, text string) error {
	_, err := z.run(ctx, "--session", session, "action", "paste", "--pane-id", "terminal_"+pane, "--", text)
	return err
}

func (z *systemZellij) Enter(ctx context.Context, session, pane string) error {
	_, err := z.run(ctx, "--session", session, "action", "send-keys", "--pane-id", "terminal_"+pane, "Enter")
	return err
}

func (z *systemZellij) Key(ctx context.Context, session, pane, key string) error {
	_, err := z.run(ctx, "--session", session, "action", "send-keys", "--pane-id", "terminal_"+pane, key)
	return err
}

func (z *systemZellij) NewTab(ctx context.Context, session, name string) error {
	_, err := z.run(ctx, "--session", session, "action", "new-tab", "--name", name)
	return err
}

var newPaneID = regexp.MustCompile(`^terminal_(\d+)$`)

// NewCommandPane runs `zellij run` (verified against zellij 0.46: it prints the created pane id as
// terminal_<n>). --no-focus is NOT used: it places the pane relative to the pane the command was issued
// from, and the daemon is not in one ("Target pane not found", verified zellij 0.46.0 2026-12-11).
func (z *systemZellij) NewCommandPane(ctx context.Context, session string, tabID int, cwd, name string, argv []string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("no command")
	}
	args := []string{"--session", session, "run", "--name", name}
	if tabID >= 0 && z.placesByTab(ctx) {
		// Beside the Claude pane it serves, without moving the owner's focus (zellij v0.46.1 route.rs
		// new_pane_routing: --tab-id with --no-focus is TabIndexNoFocus, which needs no client). Verified
		// live 2026-12-28: without it the pane opened in the owner's current tab and took focus.
		args = append(args, "--tab-id", strconv.Itoa(tabID), "--no-focus")
	}
	if cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	args = append(append(args, "--"), argv...)
	raw, err := z.run(ctx, args...)
	if err != nil {
		return "", err
	}
	m := newPaneID.FindStringSubmatch(strings.TrimSpace(string(raw)))
	if m == nil {
		return "", errors.New("zellij did not report the new pane id")
	}
	return m[1], nil
}

// placesByTab: whether this zellij's run takes both --tab-id and --no-focus. Read from the tagged sources:
// 0.44.0 has neither, 0.44.1 has --tab-id only, 0.45.0 has both. Asked each time (runs are rare), so an
// upgrade while the daemon runs is picked up; an unreadable version keeps the plain placement.
func (z *systemZellij) placesByTab(ctx context.Context) bool {
	raw, err := z.run(ctx, "--version")
	if err != nil {
		return false
	}
	return zellijAtLeast(string(raw), 0, 45)
}

// zellijAtLeast parses `zellij --version` output ("zellij 0.46.1") and compares major.minor.
func zellijAtLeast(out string, major, minor int) bool {
	f := strings.Fields(out)
	if len(f) < 2 {
		return false
	}
	parts := strings.SplitN(f[1], ".", 3)
	if len(parts) < 2 {
		return false
	}
	ma, err1 := strconv.Atoi(parts[0])
	mi, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return ma > major || (ma == major && mi >= minor)
}

func (z *systemZellij) ClosePane(ctx context.Context, session, pane string) error {
	_, err := z.run(ctx, "--session", session, "action", "close-pane", "--pane-id", "terminal_"+pane)
	return err
}

// ScrollToBottom brings a pane back to its live screen (zellij action scroll-to-bottom --pane-id).
func (z *systemZellij) ScrollToBottom(ctx context.Context, session, pane string) error {
	_, err := z.run(ctx, "--session", session, "action", "scroll-to-bottom", "--pane-id", "terminal_"+pane)
	return err
}

// paneScroller is implemented by a zellij driver that can scroll a pane to its live screen.
type paneScroller interface {
	ScrollToBottom(ctx context.Context, session, pane string) error
}

// liveScreenAgrees scrolls the pane to its live screen and reads it again; true when that screen passes the
// same checks as `judged` (the screen the decision to type was made on): Claude's own input UI, no turn
// running, no dialog, and the same input. An empty input must still be empty. suggestion: `judged` held only
// Claude's ghost suggestion (already probed), which may since have gone or been redrawn as empty.
func liveScreenAgrees(ctx context.Context, z zellijDriver, pane resolvedZellijPane, judged string, suggestion bool) bool {
	toLiveScreen(ctx, z, pane)
	now, err := z.Dump(ctx, pane.Session, pane.Pane)
	if err != nil || turnRunning(now) || !claudeUIReady(now) {
		return false
	}
	a, b := parseClaudeScreen(judged), parseClaudeScreen(now)
	switch {
	case b.Busy || b.Dialog:
		return false
	case b.InputEmpty:
		return a.InputEmpty || suggestion
	default:
		return !a.InputEmpty && a.Input == b.Input
	}
}

// toLiveScreen scrolls the pane down before its screen is judged. While a pane is scrolled up, zellij
// holds back everything the program writes and shows the old rows (v0.46.1 tab/mod.rs handle_pty_bytes
// buffers into pending_vte_events), so dump-screen would show a stale Claude, for example an idle input
// while a turn runs. Done only once Share2Us has decided to type into the window, which the owner sees anyway.
// Best effort: the zellij call can time out and still land, and the next checks read the screen again.
func toLiveScreen(ctx context.Context, z zellijDriver, pane resolvedZellijPane) {
	if s, ok := z.(paneScroller); ok {
		_ = s.ScrollToBottom(ctx, pane.Session, pane.Pane)
	}
}

// RenamePane retitles one pane by id (zellij action rename-pane --pane-id). Used only for the
// "[owner terminal open]" marker; callers ignore failures.
func (z *systemZellij) RenamePane(ctx context.Context, session, pane, name string) error {
	_, err := z.run(ctx, "--session", session, "action", "rename-pane", "--pane-id", pane, name)
	return err
}

// resolveZellijPane proves that the bound Claude process still owns exactly
// one matching pane. The recorded session name is deliberately not used to
// address zellij because it can be stale after a rename.
func resolveZellijPane(ctx context.Context, z zellijDriver, binding Binding, session DiscoveredSession) (resolvedZellijPane, error) {
	return resolveZellijPaneWith(ctx, z, binding, session, ProcessZellijPane)
}

// errPaneLookup marks a pane resolution that failed because zellij could not be asked (its 1 s action
// timeout under load), as opposed to an answer that shows the pane gone or changed.
var errPaneLookup = errors.New("zellij could not be asked")

// paneShownGone: the pane lookup was answered and the pane is not there (or is not the same Claude).
func paneShownGone(err error) bool { return err != nil && !errors.Is(err, errPaneLookup) }

// paneMovedOrGone: a resolution (cur, err) shows that `was` is no longer this Claude's pane. A renamed tab
// is the same pane; a lookup zellij could not answer proves nothing.
func paneMovedOrGone(was, cur resolvedZellijPane, err error) bool {
	if err != nil {
		return paneShownGone(err)
	}
	return cur.Session != was.Session || cur.Pane != was.Pane
}

func resolveZellijPaneWith(ctx context.Context, z zellijDriver, binding Binding, session DiscoveredSession, processPane func(int) *ZellijPane) (resolvedZellijPane, error) {
	if binding.Zellij == nil || session.PID <= 1 || binding.SessionID != session.SessionID || session.Tool != "claude" {
		return resolvedZellijPane{}, errors.New("bound session has no live zellij identity")
	}
	currentPane := processPane(session.PID)
	if currentPane == nil || *currentPane != *binding.Zellij {
		return resolvedZellijPane{}, errors.New("session process no longer matches its bound zellij pane")
	}
	sessions, err := z.Sessions(ctx)
	if err != nil {
		return resolvedZellijPane{}, fmt.Errorf("%w: %v", errPaneLookup, err)
	}
	var matches []resolvedZellijPane
	// unsure: a live pane with our id that could be our Claude, but zellij left out its pane_cwd or pane_command
	// (each has its own 100 ms lookup, dropped on timeout under load). Exited or held panes never count: their
	// process is gone, so zellij cannot report a cwd for them.
	unsure := false
	for _, zsession := range sessions {
		panes, err := z.Panes(ctx, zsession)
		if err != nil {
			// Fail closed. If even one listed session cannot be inspected, it
			// could contain another pane with the same id/project identity.
			return resolvedZellijPane{}, fmt.Errorf("inspect zellij session %q: %w: %v", zsession, errPaneLookup, err)
		}
		for _, pane := range panes {
			if !pane.Plugin && !pane.Exited && !pane.Held && pane.paneID() == binding.Zellij.Pane &&
				(pane.CWD == "" || pane.Command == "") && (pane.Command == "" || isClaudePaneCommand(pane.Command)) {
				unsure = true
			}
			if pane.Plugin || pane.Exited || pane.Held || pane.paneID() != binding.Zellij.Pane || !SameProject(pane.CWD, binding.Project) || !isClaudePaneCommand(pane.Command) {
				continue
			}
			tabID := -1
			if pane.TabID != nil {
				tabID = *pane.TabID
			}
			matches = append(matches, resolvedZellijPane{Session: zsession, Pane: pane.paneID(), TabName: pane.TabName, TabID: tabID})
		}
	}
	if len(matches) == 0 && unsure {
		return resolvedZellijPane{}, fmt.Errorf("%w: a pane's cwd or command was not reported", errPaneLookup)
	}
	if len(matches) != 1 {
		return resolvedZellijPane{}, fmt.Errorf("zellij pane match is ambiguous: found %d", len(matches))
	}
	return matches[0], nil
}

func isClaudePaneCommand(command string) bool {
	wrapper := ""
	if exe, err := os.Executable(); err == nil {
		wrapper = strings.ToLower(filepath.Base(exe))
	}
	return isClaudePaneCommandFor(command, wrapper)
}

func isClaudePaneCommandFor(command, currentExecutable string) bool {
	return isToolPaneCommandFor(command, "claude", currentExecutable)
}

func isToolPaneCommandFor(command, tool, currentExecutable string) bool {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.Trim(fields[0], "'\"")))
	if base == tool || base == tool+".exe" {
		return true
	}
	knownWrapper := base == "s2u" || base == "s2u.exe" || base == "share2us" || base == "share2us.exe" || base == strings.ToLower(currentExecutable)
	return knownWrapper && len(fields) > 1 && strings.Trim(fields[1], "'\"") == tool
}

var (
	ansiSequence      = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	foldedClaudePaste = regexp.MustCompile(`^\[Pasted text[^]]*\]$`)
)

type claudeScreenState struct {
	Busy       bool
	Dialog     bool
	Input      string
	InputEmpty bool
	InputDim   bool
}

func parseClaudeScreen(screen string) claudeScreenState {
	active := strings.ToLower(activeClaudeUI(screen))
	state := claudeScreenState{
		Busy: strings.Contains(active, "esc to interrupt"),
		Dialog: strings.Contains(active, "do you want") || strings.Contains(active, "enter to confirm") ||
			strings.Contains(active, "press enter to confirm") || strings.Contains(active, "esc to cancel"),
	}
	if line, ok := lastPromptLine(screen); ok {
		state.Input, state.InputDim = promptInput(line)
		if !state.InputDim {
			state.Input = claudeInputText(screen, state.Input)
		}
		state.InputEmpty = state.Input == "" || state.InputDim
	}
	return state
}

// turnRunning: Claude shows "esc to interrupt" outside its input box. The input rows (the prompt line down to the
// divider below it, or only the prompt line without one) are left out, so a draft or suggestion that merely quotes
// the phrase doesn't make an idle window look busy.
func turnRunning(screen string) bool {
	lines := strings.Split(strings.ToLower(activeClaudeUI(screen)), "\n")
	from, to := len(lines), len(lines) // the input rows, [from, to)
	if p := lastPromptIndex(lines); p >= 0 {
		from, to = p, p+1
		for j := p + 1; j < len(lines); j++ {
			if claudeHorizontalRule(lines[j]) {
				to = j
				break
			}
		}
	}
	for i, line := range lines {
		if (i < from || i >= to) && strings.Contains(line, "esc to interrupt") {
			return true
		}
	}
	return false
}

func safeClaudeInput(screen string) bool {
	s := parseClaudeScreen(screen)
	return claudeUIReady(screen) && !s.Busy && !s.Dialog && s.InputEmpty
}

// typedBlockReason says why the window can't take a typed prompt right now, for the
// sender's status. The input text is quoted (briefly) so a misread screen is visible.
func typedBlockReason(screen string) string {
	s := parseClaudeScreen(screen)
	switch {
	case !claudeUIReady(screen):
		return "Claude's input box isn't on screen (another view is open)"
	case s.Dialog:
		return "Claude is showing a dialog that needs an answer"
	case !s.InputEmpty:
		in := strings.Join(strings.Fields(s.Input), " ")
		if r := []rune(in); len(r) > 40 {
			in = string(r[:40]) + "…"
		}
		return fmt.Sprintf("its input holds unsent text (%q); typing would merge with it", in)
	case s.Busy:
		return "Claude is working on a turn"
	}
	return ""
}

func pastedClaudeInput(screen, prompt string) bool {
	s := parseClaudeScreen(screen)
	// Busy is fine: a prompt typed during a turn is queued behind it.
	if !claudeUIReady(screen) || s.Dialog || s.Input == "" {
		return false
	}
	if withoutWhitespace(s.Input) == withoutWhitespace(prompt) {
		return true
	}
	return foldedClaudePaste.MatchString(strings.TrimSpace(s.Input))
}

// A shell prompt can also use ❯. Require Claude's own input divider and
// status/help chrome around the active input, not just a matching prompt glyph.
func claudeUIReady(screen string) bool {
	lines := strings.Split(ansiSequence.ReplaceAllString(screen, ""), "\n")
	prompt := lastPromptIndex(lines)
	if prompt < 0 {
		return false
	}
	divider := false
	for i := prompt - 1; i >= 0 && i >= prompt-12; i-- {
		if claudeHorizontalRule(lines[i]) {
			divider = true
			break
		}
	}
	if !divider {
		return false
	}
	active := strings.ToLower(activeClaudeUI(screen))
	return strings.Contains(active, "mode on") || strings.Contains(active, "? for shortcuts")
}

// activeClaudeUI excludes prior transcript from state detection. Claude draws a
// horizontal rule immediately before its current input/status area; words such
// as "do you want" or "esc to interrupt" above it are merely conversation.
func activeClaudeUI(screen string) string {
	lines := strings.Split(ansiSequence.ReplaceAllString(screen, ""), "\n")
	prompt := lastPromptIndex(lines)
	if prompt < 0 {
		// A permission dialog can replace the prompt. Keep a small tail rather
		// than treating the entire transcript as live UI.
		start := len(lines) - 12
		if start < 0 {
			start = 0
		}
		return strings.Join(lines[start:], "\n")
	}
	start := prompt - 12
	if start < 0 {
		start = 0
	}
	for i := prompt - 1; i >= 0; i-- {
		if claudeHorizontalRule(lines[i]) {
			start = i + 1
			break
		}
	}
	return strings.Join(lines[start:], "\n")
}

// claudeInputText reconstructs an unfolded multiline paste. A normal Claude
// input is bounded below by a horizontal rule. Without that boundary (as in
// partial dumps and simple fixtures), only the prompt line is trusted.
func claudeInputText(screen, first string) string {
	lines := strings.Split(ansiSequence.ReplaceAllString(screen, ""), "\n")
	prompt := lastPromptIndex(lines)
	if prompt < 0 {
		return first
	}
	end := -1
	for i := prompt + 1; i < len(lines); i++ {
		if claudeHorizontalRule(lines[i]) {
			end = i
			break
		}
	}
	if end < 0 {
		return first
	}
	parts := []string{first}
	for _, line := range lines[prompt+1 : end] {
		line = strings.TrimSpace(strings.TrimRight(line, "│"))
		if line != "" {
			parts = append(parts, line)
		}
	}
	return strings.Join(parts, "\n")
}

func lastPromptIndex(lines []string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], "❯") {
			return i
		}
	}
	return -1
}

func claudeHorizontalRule(line string) bool {
	return strings.Count(line, "─") >= 5
}

func withoutWhitespace(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

func lastPromptLine(screen string) (string, bool) {
	lines := strings.Split(screen, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(ansiSequence.ReplaceAllString(lines[i], ""), "❯") {
			return lines[i], true
		}
	}
	return "", false
}

// promptInput returns visible text after the input marker and whether every
// non-space character is dim (Claude's suggestion placeholder).
func promptInput(line string) (string, bool) {
	plain := ansiSequence.ReplaceAllString(line, "")
	marker := strings.LastIndex(plain, "❯")
	if marker < 0 {
		return "", false
	}
	want := strings.TrimSpace(strings.TrimRight(plain[marker+len("❯"):], "│"))
	if want == "" {
		return "", false
	}
	// Track SGR dim state while collecting visible bytes after the marker.
	rawMarker := strings.LastIndex(line, "❯")
	if rawMarker < 0 {
		return want, false
	}
	dim, saw, allDim := false, false, true
	rest := line[rawMarker+len("❯"):]
	for len(rest) > 0 {
		if loc := ansiSequence.FindStringIndex(rest); loc != nil && loc[0] == 0 {
			seq := rest[:loc[1]]
			if strings.HasSuffix(seq, "m") {
				params := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b["), "m")
				for _, p := range strings.Split(params, ";") {
					switch p {
					case "", "0", "22":
						dim = false
					case "2":
						dim = true
					}
				}
			}
			rest = rest[loc[1]:]
			continue
		}
		r, n := utf8.DecodeRuneInString(rest)
		rest = rest[n:]
		if !strings.ContainsRune(" \t│", r) {
			saw = true
			allDim = allDim && dim
		}
	}
	return want, saw && allDim
}
