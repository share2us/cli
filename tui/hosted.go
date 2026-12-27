// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/share2us/cli/internal/daemon"
	"github.com/share2us/cli/internal/hosted"
)

// HostedClient is what the session screen needs from the background service (daemonctl in production).
type HostedClient interface {
	View(session, process string, after uint64) (daemon.HostedView, error)
	Prompt(session, text string) error
	Interrupt(session string) error
	ClearGuard(session string) error
	Answer(session, id string, allow bool, answers map[string]string) error
}

// hostedPoll is how often the screen asks the service what happened.
var hostedPoll = 300 * time.Millisecond

// panelRows is the fixed height of the panel for questions waiting for the owner: it is always drawn, so nothing
// moves when a question comes or goes.
const panelRows = 6

// askArm is how long a question shows before its answer keys work, so a key meant for the prompt box, pressed
// as the question appears, does not answer it.
var askArm = time.Second

// hostedNow is the clock (tests move it).
var hostedNow = time.Now

// maxShownLines bounds the conversation the screen keeps.
const maxShownLines = 3000

type question struct {
	Question    string `json:"question"`
	Header      string `json:"header"`
	MultiSelect bool   `json:"multiSelect"`
	Options     []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

// HostedModel is the session screen.
type HostedModel struct {
	client  HostedClient
	session string
	width   int
	height  int

	vp      viewport.Model
	input   textinput.Model
	lines   []hosted.Line
	process string
	after   uint64
	view    daemon.HostedView
	polling bool
	status  string
	err     string
	ready   bool // the first view arrived

	// The question being answered: its id, Claude's questions, the one shown and the choices made so far.
	askID     string
	questions []question
	qIndex    int
	picked    map[int]bool
	answers   map[string]string
	typing    bool // the owner is typing an answer of their own into the input
	askShown  time.Time
	fullShown bool            // v put the waiting action in full into the conversation
	actionEnd int             // the conversation line just after that action (0: none)
	seenEnd   bool            // the conversation has shown the action's last line
	answered  map[string]bool // asks answered here that the service may still list for a moment
	confirmGC bool            // Ctrl+G pressed once: press again to clear the guard
}

type hostedViewMsg struct {
	v   daemon.HostedView
	err error
}
type hostedTickMsg struct{}
type hostedDoneMsg struct {
	what  string
	err   error
	askID string // an answer to this ask
}

var (
	promptStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("12")).Bold(true)
	toolStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	outputStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	doneStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Italic(true)
	askStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("11")).Bold(true)
	guardStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("208")).Bold(true)
)

// NewHostedModel is the screen for one hosted session.
func NewHostedModel(client HostedClient, session string) HostedModel {
	in := textinput.New()
	in.Placeholder = "Type a prompt for Claude and press Enter"
	in.Prompt = "> "
	in.CharLimit = 20000
	in.Focus()
	return HostedModel{client: client, session: session, vp: viewport.New(80, 10), input: in, width: 80, height: 24,
		status: "Connecting to the background service..."}
}

// RunHosted shows the screen until the owner quits.
func RunHosted(ctx context.Context, client HostedClient, session string, in io.Reader, out io.Writer) error {
	program := tea.NewProgram(NewHostedModel(client, session), tea.WithContext(ctx), tea.WithInput(in), tea.WithOutput(out),
		tea.WithAltScreen())
	_, err := program.Run()
	return err
}

func (m HostedModel) Init() tea.Cmd { return tea.Batch(textinput.Blink, m.poll()) }

func (m HostedModel) poll() tea.Cmd {
	client, session, process, after := m.client, m.session, m.process, m.after
	return func() tea.Msg {
		v, err := client.View(session, process, after)
		return hostedViewMsg{v: v, err: err}
	}
}

func (m HostedModel) do(what string, f func() error) tea.Cmd {
	return func() tea.Msg { return hostedDoneMsg{what: what, err: f()} }
}

func (m HostedModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		m.fullShown, m.actionEnd, m.seenEnd = false, 0, false // rewrapped: show the action again
		return m, nil
	case hostedTickMsg:
		return m, m.poll()
	case hostedViewMsg:
		next := tea.Tick(hostedPoll, func(time.Time) tea.Msg { return hostedTickMsg{} })
		if msg.err != nil {
			m.err = "The background service did not answer: " + msg.err.Error()
			return m, next
		}
		m.err = ""
		m.apply(msg.v)
		return m, next
	case hostedDoneMsg:
		if msg.err != nil {
			m.err = msg.what + " failed: " + msg.err.Error()
			if msg.askID != "" {
				delete(m.answered, msg.askID) // not answered after all: show it again
			}
		} else {
			m.err, m.status = "", msg.what+"."
		}
		return m, nil
	case tea.KeyMsg:
		return m.key(msg)
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// apply takes in one view from the service.
func (m *HostedModel) apply(v daemon.HostedView) {
	if v.Process != m.process && m.process != "" {
		// A restarted Claude (or service) numbers its questions afresh: nothing from before applies.
		m.clearAsk()
		m.answered = nil
		m.lines = append(m.lines, hosted.Line{Kind: hosted.LineNote, Text: "Claude was restarted; the conversation continues."})
	}
	if v.Gap {
		m.lines = append(m.lines, hosted.Line{Kind: hosted.LineNote, Text: "(earlier output is no longer kept)"})
	}
	m.process, m.after, m.view, m.ready = v.Process, v.Next, v, true
	m.lines = append(m.lines, v.Lines...)
	if over := len(m.lines) - maxShownLines; over > 0 {
		m.lines = slices.Clone(m.lines[over:])
		m.fullShown, m.actionEnd, m.seenEnd = false, 0, false // the lines moved: show the action again
	}
	if m.askID != "" && !slices.ContainsFunc(v.Asks, func(a daemon.HostedAsk) bool { return a.ID == m.askID }) {
		m.clearAsk() // answered, or withdrawn by Claude
	}
	if m.askID == "" {
		for _, a := range v.Asks {
			if !m.answered[a.ID] { // a poll sent before an answer can still list it
				m.startAsk(a)
				break
			}
		}
	}
	for id := range m.answered {
		if !slices.ContainsFunc(v.Asks, func(a daemon.HostedAsk) bool { return a.ID == id }) {
			delete(m.answered, id)
		}
	}
	m.status = m.state()
	atBottom := m.vp.AtBottom()
	m.vp.SetContent(m.render())
	if atBottom || len(v.Lines) > 0 && m.vp.TotalLineCount() <= m.vp.Height {
		m.vp.GotoBottom()
	}
	m.noteSeen()
}

func (m *HostedModel) startAsk(a daemon.HostedAsk) {
	m.askID, m.qIndex, m.picked, m.answers, m.typing = a.ID, 0, map[int]bool{}, map[string]string{}, false
	m.askShown = hostedNow()
	m.fullShown, m.actionEnd, m.seenEnd = false, 0, false
	m.questions = nil
	if a.Kind == "question" {
		_ = json.Unmarshal(a.Questions, &m.questions)
	}
}

func (m *HostedModel) clearAsk() {
	if m.typing {
		m.input.SetValue("") // an answer of the owner's own is not a prompt for Claude
	}
	m.askID, m.questions, m.typing = "", nil, false
	m.input.Placeholder = "Type a prompt for Claude and press Enter"
}

func (m HostedModel) currentAsk() (daemon.HostedAsk, bool) {
	for _, a := range m.view.Asks {
		if a.ID == m.askID {
			return a, true
		}
	}
	return daemon.HostedAsk{}, false
}

func (m HostedModel) key(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.tooSmall() {
		// Not all of the screen is drawn: nothing may be answered or sent from what cannot be seen.
		if s := k.String(); s == "ctrl+c" || s == "ctrl+d" {
			return m, tea.Quit
		}
		return m, nil
	}
	if k.String() != "ctrl+g" {
		m.confirmGC = false
	}
	switch k.String() {
	case "ctrl+c", "ctrl+d":
		return m, tea.Quit
	case "pgup":
		m.vp.HalfPageUp()
		m.noteSeen()
		return m, nil
	case "pgdown":
		m.vp.HalfPageDown()
		m.noteSeen()
		return m, nil
	case "ctrl+g":
		if !m.view.Guarded {
			m.status = "The session is not read-only."
			return m, nil
		}
		if !m.confirmGC {
			m.confirmGC = true
			m.status = "Press Ctrl+G again to end read-only mode left by a delivered task's finished background work."
			return m, nil
		}
		m.confirmGC = false
		session := m.session
		return m, m.do("Cleared read-only mode", func() error { return m.client.ClearGuard(session) })
	}
	// Keys answer a waiting question only while the prompt box is empty and once the question has shown for
	// askArm: a prompt being typed when it arrives is not an answer.
	if m.askID != "" && !m.typing && m.input.Value() == "" {
		if a, ok := m.currentAsk(); ok {
			if !m.armed() {
				return m, nil // the question just appeared: the key is meant for neither it nor the prompt box
			}
			return m.answerKey(a, k)
		}
	}
	switch k.String() {
	case "esc":
		if m.typing {
			m.typing = false
			m.input.SetValue("")
			m.input.Placeholder = "Type a prompt for Claude and press Enter"
			return m, nil
		}
		if m.input.Value() != "" {
			m.input.SetValue("") // Esc clears a half-typed prompt before it interrupts anything
			return m, nil
		}
		if m.view.Current == nil {
			m.status = "Nothing is running."
			return m, nil
		}
		session := m.session
		return m, m.do("Interrupted the running turn", func() error { return m.client.Interrupt(session) })
	case "enter":
		text := strings.TrimSpace(m.input.Value())
		if text == "" {
			return m, nil
		}
		m.input.SetValue("")
		if m.typing {
			m.typing = false
			m.input.Placeholder = "Type a prompt for Claude and press Enter"
			return m.choose(text)
		}
		session := m.session
		return m, m.do("Queued your prompt", func() error { return m.client.Prompt(session, text) })
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(k)
	return m, cmd
}

// answerKey handles a key while a question waits for the owner.
func (m HostedModel) answerKey(a daemon.HostedAsk, k tea.KeyMsg) (tea.Model, tea.Cmd) {
	if a.Kind != "question" {
		switch k.String() {
		case "y":
			if !m.fits(a) && !m.fullShown {
				m.status = "Press v to see the whole action before you allow it."
				return m, nil
			}
			if !m.fits(a) && !m.seenEnd {
				m.status = "Scroll down (PgDn) to the end of the action before you allow it."
				return m, nil
			}
			return m.send("Allowed", true, nil)
		case "v":
			m.showFull(a)
			return m, nil
		case "n", "esc":
			return m.send("Declined", false, nil)
		}
		return m.toPromptBox(k)
	}
	if k.String() == "esc" {
		return m.send("Skipped the question", false, nil)
	}
	if m.qIndex >= len(m.questions) {
		return m.toPromptBox(k) // nothing to show (the service does not send such a question): Esc skips it
	}
	q := m.questions[m.qIndex]
	switch s := k.String(); {
	case s == "t":
		m.typing = true
		m.input.SetValue("")
		m.input.Placeholder = "Type your own answer and press Enter (Esc to go back)"
		return m, nil
	case len(s) == 1 && s[0] >= '1' && s[0] <= '9':
		n := int(s[0] - '1')
		if n >= len(q.Options) {
			return m, nil
		}
		if !q.MultiSelect {
			return m.choose(q.Options[n].Label)
		}
		m.picked[n] = !m.picked[n]
		return m, nil
	case s == "enter" && q.MultiSelect:
		var labels []string
		for i, o := range q.Options {
			if m.picked[i] {
				labels = append(labels, o.Label)
			}
		}
		if len(labels) == 0 {
			return m, nil
		}
		return m.choose(strings.Join(labels, ", "))
	}
	return m.toPromptBox(k)
}

// toPromptBox: a key that answers nothing starts a prompt instead of being lost (typed fast or pasted text, or a
// letter that is not an answer key). The question then waits until the box is sent or cleared.
func (m HostedModel) toPromptBox(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	if k.Type != tea.KeyRunes && k.Type != tea.KeySpace {
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(k)
	return m, cmd
}

// send answers the waiting question.
func (m HostedModel) send(what string, allow bool, answers map[string]string) (tea.Model, tea.Cmd) {
	session, id := m.session, m.askID
	if m.answered == nil {
		m.answered = map[string]bool{}
	}
	m.answered[id] = true
	m.clearAsk()
	client := m.client
	return m, func() tea.Msg {
		return hostedDoneMsg{what: what, err: client.Answer(session, id, allow, answers), askID: id}
	}
}

// choose records the answer to the question shown, and sends all answers after the last one.
func (m HostedModel) choose(answer string) (tea.Model, tea.Cmd) {
	if m.askID == "" || m.qIndex >= len(m.questions) {
		return m, nil
	}
	m.answers[m.questions[m.qIndex].Question] = answer
	m.qIndex++
	m.picked = map[int]bool{}
	m.askShown = hostedNow() // the next question gets its own look before its keys work
	if m.qIndex < len(m.questions) {
		return m, nil
	}
	return m.send("Answered", true, m.answers)
}

func (m HostedModel) state() string {
	switch {
	case !m.view.Running:
		return "Claude is not running (it is being restarted, or it stopped)."
	case m.view.Current != nil:
		s := "Working"
		if m.view.Current.Owner.Kind == hosted.OwnerTask {
			s = "Working on a delivered task"
			if m.view.Current.Owner.From != "" {
				s += " from " + oneLine(m.view.Current.Owner.From)
			}
		}
		return s + ". Esc interrupts."
	}
	return "Idle."
}

func (m *HostedModel) layout() {
	w := max(m.width, 20)
	h := m.height - 1 /* header */ - panelRows - 1 /* input */ - 1 /* status */ - 1 /* help */
	m.vp.Width, m.vp.Height = w, max(h, 3)
	m.input.Width = w - 3
	m.vp.SetContent(m.render())
}

// render is the conversation, wrapped to the screen's width.
func (m HostedModel) render() string {
	w := max(m.vp.Width, 20)
	var b strings.Builder
	for _, l := range m.lines {
		var s string
		switch l.Kind {
		case hosted.LinePrompt:
			s = promptStyle.Render("> ") + firstLines(l.Text, 8)
		case hosted.LineTool:
			s = toolStyle.Render("* " + firstLines(l.Text, 3))
		case hosted.LineOutput:
			s = outputStyle.Render(indent(firstLines(l.Text, 6)))
		case hosted.LineError:
			s = errorStyle.Render(indent(firstLines(l.Text, 6)))
		case hosted.LineDone:
			s = doneStyle.Render(l.Text) + "\n"
		case lineAction:
			s = askStyle.Render("The whole action Claude wants to run:") + "\n" + hardWrap(l.Text, w)
		case hosted.LineNote:
			s = doneStyle.Render(l.Text)
		default:
			s = l.Text
		}
		b.WriteString(lipgloss.NewStyle().Width(w).Render(s))
		b.WriteString("\n")
	}
	return b.String()
}

func (m HostedModel) View() string {
	if m.tooSmall() {
		msg := fmt.Sprintf("Make the window larger (at least %dx%d) to use the session screen. Ctrl+C quits.", minWidth, minHeight)
		return lipgloss.NewStyle().Width(max(m.width, 1)).Render(msg)
	}
	header := titleStyle.Render("Share2Us hosted session") + "  " + m.title()
	if m.view.Guarded {
		g := "  READ-ONLY"
		if m.view.Request != "" {
			g += " (delivered request " + oneLine(m.view.Request) + ")"
		}
		header += guardStyle.Render(g)
	}
	if n := len(m.view.Queue); n > 0 {
		header += helpStyle.Render(fmt.Sprintf("  %d queued", n))
	}
	status := statusStyle.Render(m.status)
	if m.err != "" {
		status = errorStyle.Render(m.err)
	}
	parts := []string{
		fitWidth(header, m.width),
		m.vp.View(),
		m.panel(),
		m.input.View(),
		fitWidth(status, m.width),
		fitWidth(helpStyle.Render(m.help()), m.width),
	}
	return strings.Join(parts, "\n")
}

func (m HostedModel) title() string {
	if m.view.Name != "" {
		return oneLine(m.view.Name)
	}
	if m.view.Project != "" {
		return oneLine(m.view.Project)
	}
	return oneLine(m.session)
}

// panel is the fixed-height area for what waits for the owner.
func (m HostedModel) panel() string {
	var rows []string
	a, ok := m.currentAsk()
	switch {
	case !m.ready:
		rows = []string{helpStyle.Render("Waiting for the background service...")}
	case !ok:
		rows = []string{helpStyle.Render("Nothing is waiting for you. Claude's permission prompts and questions appear here.")}
	case a.Kind != "question":
		shown := strings.Split(actionText(a.Display), "\n")
		if len(shown) > panelRows-2 {
			shown = append(shown[:panelRows-3], fmt.Sprintf("... (%d more lines)", len(shown)-(panelRows-3)))
		}
		rows = []string{askStyle.Render("Claude wants to use " + oneLine(a.Tool) + ":")}
		for _, l := range shown {
			rows = append(rows, "  "+l)
		}
		keys := "y allow   n or Esc decline"
		if !m.fits(a) {
			keys = "v show it all   n or Esc decline"
			if m.fullShown && !m.seenEnd {
				keys = "PgDn to the end of the action   n or Esc decline"
			}
			if m.fullShown && m.seenEnd {
				keys = "y allow (shown in full above)   n or Esc decline"
			}
		}
		rows = append(rows, helpStyle.Render(m.answerHint(keys)))
	case len(m.questions) == 0:
		rows = []string{askStyle.Render("Claude asked something this screen cannot show."), helpStyle.Render("Esc skip")}
	case m.qIndex < len(m.questions):
		q := m.questions[m.qIndex]
		title := "Claude asks: " + oneLine(q.Question)
		if len(m.questions) > 1 {
			title = fmt.Sprintf("Claude asks (%d of %d): %s", m.qIndex+1, len(m.questions), oneLine(q.Question))
		}
		rows = []string{askStyle.Render(title)}
		var opts []string
		for i, o := range q.Options {
			mark := " "
			if m.picked[i] {
				mark = "x"
			}
			label := strconv.Itoa(i+1) + ". " + oneLine(o.Label)
			if q.MultiSelect {
				label = "[" + mark + "] " + label
			}
			opts = append(opts, label)
		}
		rows = append(rows, "  "+strings.Join(opts, "   "))
		hint := "number chooses   t type your own answer   Esc skip"
		if q.MultiSelect {
			hint = "numbers pick   Enter confirms   t type your own answer   Esc skip"
		}
		rows = append(rows, helpStyle.Render(m.answerHint(hint)))
	}
	// Exactly panelRows single lines, whatever the text holds.
	flat := strings.Split(strings.Join(rows, "\n"), "\n")
	for len(flat) < panelRows {
		flat = append(flat, "")
	}
	flat = flat[:panelRows]
	for i, r := range flat {
		flat[i] = fitWidth(r, m.width)
	}
	return strings.Join(flat, "\n")
}

func (m HostedModel) help() string {
	if m.typing {
		return "Enter send answer   Esc back   Ctrl+C quit"
	}
	return "Enter send   Esc clear or interrupt   PgUp/PgDn scroll   Ctrl+G end read-only   Ctrl+C quit (Claude keeps running)"
}

func firstLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n... (%d more lines)", len(lines)-n)
}

func indent(s string) string { return "  " + strings.ReplaceAll(s, "\n", "\n  ") }

func fitWidth(s string, w int) string {
	if w <= 0 {
		return s
	}
	return lipgloss.NewStyle().MaxWidth(w).Render(s)
}

// clean drops control and text-direction characters from text that came from elsewhere.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) || r == 0x200e || r == 0x200f || r == 0x061c {
			return -1
		}
		return r
	}, s)
}

// oneLine is clean text on one line, for the header and the panel's fixed rows.
func oneLine(s string) string { return strings.Join(strings.Fields(clean(s)), " ") }

// armed: the waiting question's answer keys work now.
func (m HostedModel) armed() bool {
	return m.input.Value() == "" && hostedNow().Sub(m.askShown) >= askArm
}

func (m HostedModel) answerHint(keys string) string {
	if m.input.Value() != "" && !m.typing {
		return "Send or clear the prompt box (Enter or Esc) to answer"
	}
	if !m.typing && hostedNow().Sub(m.askShown) < askArm {
		return "Read the question; its keys work in a moment"
	}
	return keys
}

// The smallest terminal the screen draws whole in: below it the header, the conversation or the panel would be cut.
const (
	minWidth  = 40
	minHeight = 16
)

func (m HostedModel) tooSmall() bool { return m.width < minWidth || m.height < minHeight }

// lineAction is a conversation line holding a waiting action in full (shown with v).
const lineAction = "action"

// fits: the waiting action shows whole in the panel, with nothing cut.
func (m HostedModel) fits(a daemon.HostedAsk) bool {
	lines := strings.Split(actionText(a.Display), "\n")
	if len(lines) > panelRows-2 {
		return false
	}
	for _, l := range lines {
		if lipgloss.Width("  "+l) > m.width {
			return false
		}
	}
	return true
}

// showFull puts the whole waiting action into the conversation, scrolled to its start.
func (m *HostedModel) showFull(a daemon.HostedAsk) {
	start := m.vp.TotalLineCount()
	m.lines = append(m.lines, hosted.Line{Kind: lineAction, Text: actionText(a.Display)})
	m.vp.SetContent(m.render())
	m.actionEnd = m.vp.TotalLineCount() - 1 // the content ends with a newline
	m.vp.SetYOffset(start)
	m.fullShown, m.seenEnd = true, false
	m.noteSeen()
	m.status = "The whole action is shown above. Scroll to its end (PgDn), then y allows it."
	if m.seenEnd {
		m.status = "The whole action is shown above. y allows it, n declines."
	}
}

// actionText is a waiting action as the screen draws it: tabs become spaces, so what is measured is what is shown.
func actionText(s string) string {
	// The screen's own marks, written in the action itself, are spelled out first (the service already spells out a
	// literal "<U+...>", so these cannot be confused with text either).
	s = markEscaper.Replace(clean(s))
	lines := strings.Split(strings.ReplaceAll(s, "\t", tabMark), "\n")
	for i, l := range lines {
		// Spaces at the end of a line cannot be seen: mark each one.
		body := strings.TrimRight(l, " ")
		lines[i] = body + strings.Repeat(trailingSpace, len(l)-len(body))
	}
	return strings.Join(lines, "\n")
}

// trailingSpace marks a space at the end of an action's line.
const trailingSpace = "\u2423"

// continued starts each row of an action's line that did not fit the width.
const continued = "\u21aa "

// filler fills the cell a wide character left empty at the end of a cut row: it would otherwise look like a space.
const filler = "\u2591"

// tabMark is how a tab is drawn: one visible cell, so a tab never looks like spaces (and measures what it draws).
const tabMark = "\u21e5"

var markEscaper = strings.NewReplacer(trailingSpace, "<U+2423>", "\u21aa", "<U+21AA>", filler, "<U+2591>", tabMark, "<U+21E5>")

// hardWrap cuts each line of an action at exactly the width, keeping every space, and starts each continued row
// with a marker, so two different actions never look the same (word wrapping drops the space it breaks at).
func hardWrap(s string, width int) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		row, rowW, limit := "", 0, width
		for _, r := range line {
			rw := lipgloss.Width(string(r))
			if rowW+rw > limit && row != "" {
				out = append(out, endRow(row, limit-rowW))
				row, rowW, limit = continued, lipgloss.Width(continued), width
			}
			row += string(r)
			rowW += rw
		}
		out = append(out, row)
	}
	return strings.Join(out, "\n")
}

// noteSeen records that the conversation has shown the waiting action's last line.
func (m *HostedModel) noteSeen() {
	if m.actionEnd > 0 && !m.seenEnd && m.vp.YOffset+m.vp.Height >= m.actionEnd {
		m.seenEnd = true
		m.status = "The whole action was shown. y allows it, n declines."
	}
}

// endRow finishes a cut row: spaces at its end become visible marks, and cells a wide character could not use are
// filled, so the row's end shows exactly where the text goes on.
func endRow(row string, free int) string {
	body := strings.TrimRight(row, " ")
	return body + strings.Repeat(trailingSpace, len(row)-len(body)) + strings.Repeat(filler, free)
}
