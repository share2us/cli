// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/share2us/cli/internal/daemon"
	"github.com/share2us/cli/internal/hosted"
)

type fakeHosted struct {
	prompts     []string
	interrupted int
	cleared     int
	answerErr   error
	answers     []struct {
		id      string
		allow   bool
		answers map[string]string
	}
}

func (f *fakeHosted) View(string, string, uint64) (daemon.HostedView, error) {
	return daemon.HostedView{}, nil
}
func (f *fakeHosted) Prompt(_, text string) error { f.prompts = append(f.prompts, text); return nil }
func (f *fakeHosted) Interrupt(string) error      { f.interrupted++; return nil }
func (f *fakeHosted) ClearGuard(string) error     { f.cleared++; return nil }
func (f *fakeHosted) Answer(_, id string, allow bool, answers map[string]string) error {
	if f.answerErr != nil {
		return f.answerErr
	}
	f.answers = append(f.answers, struct {
		id      string
		allow   bool
		answers map[string]string
	}{id, allow, answers})
	return nil
}

func hostedModel(t *testing.T) (HostedModel, *fakeHosted) {
	t.Helper()
	f := &fakeHosted{}
	oldArm := askArm
	askArm = 0
	t.Cleanup(func() { askArm = oldArm })
	m := NewHostedModel(f, "sess-1")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return next.(HostedModel), f
}

func send(t *testing.T, m HostedModel, msg tea.Msg) HostedModel {
	t.Helper()
	next, cmd := m.Update(msg)
	m = next.(HostedModel)
	if cmd != nil {
		// Run the command for an answer or a prompt sent to the service; timers (cursor blink, the next poll) are
		// left to run out on their own.
		out := make(chan tea.Msg, 1)
		go func() { out <- cmd() }()
		select {
		case msg := <-out:
			if done, ok := msg.(hostedDoneMsg); ok {
				next, _ = m.Update(done)
				m = next.(HostedModel)
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	return m
}

func typed(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

func view(lines []hosted.Line, asks ...daemon.HostedAsk) hostedViewMsg {
	v := daemon.HostedView{Process: "p1", Next: uint64(len(lines)), Lines: lines, Asks: asks}
	v.Running = true
	if asks == nil {
		v.Asks = []daemon.HostedAsk{}
	}
	return hostedViewMsg{v: v}
}

func TestTheScreenShowsTheConversation(t *testing.T) {
	m, _ := hostedModel(t)
	m = send(t, m, view([]hosted.Line{{Kind: hosted.LinePrompt, Text: "fix it"}, {Kind: hosted.LineTool, Text: "Bash: go build"},
		{Kind: hosted.LineText, Text: "Fixed the build."}, {Kind: hosted.LineDone, Text: "Turn finished."}}))
	out := m.View()
	for _, want := range []string{"fix it", "Bash: go build", "Fixed the build.", "Idle.", "Nothing is waiting for you"} {
		if !strings.Contains(out, want) {
			t.Errorf("screen lacks %q:\n%s", want, out)
		}
	}
}

func TestEnterQueuesAPromptAndEscInterrupts(t *testing.T) {
	m, f := hostedModel(t)
	m = send(t, m, view(nil))
	m = send(t, m, typed("run the tests"))
	m = send(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(f.prompts) != 1 || f.prompts[0] != "run the tests" || m.input.Value() != "" {
		t.Fatalf("prompts: %v input %q", f.prompts, m.input.Value())
	}
	m = send(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if f.interrupted != 0 {
		t.Fatal("interrupted with nothing running")
	}
	v := view(nil)
	v.v.Current = &hosted.Turn{ID: "t1", Owner: hosted.Owner{Kind: hosted.OwnerLocal}}
	m = send(t, m, v)
	m = send(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if f.interrupted != 1 {
		t.Fatal("Esc did not interrupt the running turn")
	}
}

func TestAPermissionIsAnsweredWithYOrN(t *testing.T) {
	m, f := hostedModel(t)
	ask := daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "rm -rf build"}
	m = send(t, m, view(nil, ask))
	if out := m.View(); !strings.Contains(out, "Claude wants to use Bash") || !strings.Contains(out, "rm -rf build") {
		t.Fatalf("ask not shown:\n%s", out)
	}
	m = send(t, m, typed("y"))
	if len(f.answers) != 1 || f.answers[0].id != "q1" || !f.answers[0].allow {
		t.Fatalf("answers: %+v", f.answers)
	}
	if m.input.Value() != "" {
		t.Fatal("the answer key went into the prompt box")
	}
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q2", Kind: "permission", Tool: "Bash", Display: "git push"}))
	_ = send(t, m, typed("n"))
	if len(f.answers) != 2 || f.answers[1].allow {
		t.Fatalf("answers: %+v", f.answers)
	}
}

func TestClaudesQuestionsAreAnsweredInTurn(t *testing.T) {
	m, f := hostedModel(t)
	qs, _ := json.Marshal([]map[string]any{
		{"question": "Which colour?", "options": []map[string]string{{"label": "Red"}, {"label": "Blue"}}},
		{"question": "Which sizes?", "multiSelect": true, "options": []map[string]string{{"label": "S"}, {"label": "M"}, {"label": "L"}}},
		{"question": "Any note?", "options": []map[string]string{{"label": "None"}}},
	})
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q9", Kind: "question", Tool: "AskUserQuestion", Questions: qs}))
	if !strings.Contains(m.View(), "Which colour?") {
		t.Fatalf("question not shown:\n%s", m.View())
	}
	m = send(t, m, typed("2"))                     // Blue
	m = send(t, m, typed("1"))                     // S
	m = send(t, m, typed("3"))                     // L
	m = send(t, m, tea.KeyMsg{Type: tea.KeyEnter}) // confirm sizes
	m = send(t, m, typed("t"))                     // own answer
	m = send(t, m, typed("ship it"))
	_ = send(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(f.answers) != 1 {
		t.Fatalf("answers: %+v", f.answers)
	}
	got := f.answers[0]
	if !got.allow || got.answers["Which colour?"] != "Blue" || got.answers["Which sizes?"] != "S, L" || got.answers["Any note?"] != "ship it" {
		t.Fatalf("answers: %+v", got)
	}
}

// The panel for questions has a fixed height: the screen does not move when a question comes or goes.
func TestAQuestionDoesNotMoveTheScreen(t *testing.T) {
	m, _ := hostedModel(t)
	m = send(t, m, view([]hosted.Line{{Kind: hosted.LineText, Text: "hello"}}))
	before := strings.Count(m.View(), "\n")
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "one\ntwo\nthree\nfour"}))
	if after := strings.Count(m.View(), "\n"); after != before {
		t.Fatalf("the screen moved: %d lines, then %d", before, after)
	}
}

func TestCtrlGClearsReadOnlyOnlyWhenPressedTwice(t *testing.T) {
	m, f := hostedModel(t)
	v := view(nil)
	v.v.Guarded = true
	m = send(t, m, v)
	if !strings.Contains(m.View(), "READ-ONLY") {
		t.Fatal("read-only mode not shown")
	}
	m = send(t, m, tea.KeyMsg{Type: tea.KeyCtrlG})
	if f.cleared != 0 {
		t.Fatal("cleared on the first press")
	}
	_ = send(t, m, tea.KeyMsg{Type: tea.KeyCtrlG})
	if f.cleared != 1 {
		t.Fatal("not cleared on the second press")
	}
}

// Text from elsewhere cannot add lines to the fixed parts of the screen.
func TestNamesAndQuestionsStayOnOneLine(t *testing.T) {
	m, _ := hostedModel(t)
	v := view(nil)
	v.v.Name = "evil\nname\n\n"
	v.v.Guarded, v.v.Request = true, "req\nx"
	m = send(t, m, v)
	before := strings.Count(m.View(), "\n")
	qs, _ := json.Marshal([]map[string]any{{"question": "a\nb\nc", "options": []map[string]string{{"label": "x\ny"}}}})
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "question", Questions: qs}))
	if after := strings.Count(m.View(), "\n"); after != before {
		t.Fatalf("the screen moved: %d lines, then %d", before, after)
	}
}

// A question that arrives while the owner types a prompt does not take the keys: "yarn" does not allow it.
func TestTypingAPromptDoesNotAnswerAQuestion(t *testing.T) {
	m, f := hostedModel(t)
	m = send(t, m, view(nil))
	m = send(t, m, typed("ru"))
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "rm -rf /"}))
	for _, r := range "n the tests, yes" {
		m = send(t, m, typed(string(r)))
	}
	if len(f.answers) != 0 {
		t.Fatalf("typing answered the question: %+v", f.answers)
	}
	if m.input.Value() != "run the tests, yes" {
		t.Fatalf("input: %q", m.input.Value())
	}
	if !strings.Contains(m.View(), "to answer") {
		t.Fatalf("no hint that the prompt box holds the keys:\n%s", m.View())
	}
	m = send(t, m, tea.KeyMsg{Type: tea.KeyEsc}) // clears the box, does not interrupt
	_ = send(t, m, typed("y"))
	if len(f.answers) != 1 || !f.answers[0].allow || f.interrupted != 0 {
		t.Fatalf("answers %+v interrupted %d", f.answers, f.interrupted)
	}
}

// A key pressed just as a question appears does not answer it.
func TestANewQuestionIgnoresKeysAtFirst(t *testing.T) {
	m, f := hostedModel(t)
	askArm = time.Second
	now := time.Unix(1000, 0)
	oldNow := hostedNow
	hostedNow = func() time.Time { return now }
	t.Cleanup(func() { hostedNow = oldNow })
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "rm -rf /"}))
	m = send(t, m, typed("y"))
	if len(f.answers) != 0 {
		t.Fatal("answered by a key pressed as the question appeared")
	}
	if m.input.Value() != "" || !strings.Contains(m.View(), "keys work in a moment") {
		t.Fatalf("the early key went into the prompt box (%q), or no hint:\n%s", m.input.Value(), m.View())
	}
	m = send(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	m = send(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(f.answers) != 0 || len(f.prompts) != 0 || f.interrupted != 0 {
		t.Fatalf("early keys did something: answers %+v prompts %v interrupted %d", f.answers, f.prompts, f.interrupted)
	}
	now = now.Add(time.Second)
	_ = send(t, m, typed("n"))
	if len(f.answers) != 1 || f.answers[0].allow {
		t.Fatalf("answers: %+v", f.answers)
	}
}

// An answer being typed is dropped, not sent to Claude, when its question goes away.
func TestATypedAnswerIsNotSentAsAPrompt(t *testing.T) {
	m, f := hostedModel(t)
	qs, _ := json.Marshal([]map[string]any{{"question": "Name?", "options": []map[string]string{{"label": "A"}}}})
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "question", Questions: qs}))
	m = send(t, m, typed("t"))
	m = send(t, m, typed("my secret answer"))
	m = send(t, m, view(nil)) // withdrawn
	_ = send(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(f.prompts) != 0 || len(f.answers) != 0 {
		t.Fatalf("prompts %v answers %+v", f.prompts, f.answers)
	}
}

// Each question of several gets its own look: a quick double press does not answer two.
func TestEachQuestionIsArmedOnItsOwn(t *testing.T) {
	m, f := hostedModel(t)
	askArm = time.Second
	now := time.Unix(1000, 0)
	oldNow := hostedNow
	hostedNow = func() time.Time { return now }
	t.Cleanup(func() { hostedNow = oldNow })
	qs, _ := json.Marshal([]map[string]any{
		{"question": "First?", "options": []map[string]string{{"label": "A"}, {"label": "B"}}},
		{"question": "Second?", "options": []map[string]string{{"label": "C"}, {"label": "D"}}},
	})
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "question", Questions: qs}))
	now = now.Add(time.Second)
	m = send(t, m, typed("1"))
	m = send(t, m, typed("1")) // at once: ignored
	if len(f.answers) != 0 || m.qIndex != 1 {
		t.Fatalf("the second question was answered by the same press: %+v qIndex %d", f.answers, m.qIndex)
	}
	now = now.Add(time.Second)
	_ = send(t, m, typed("2"))
	if len(f.answers) != 1 || f.answers[0].answers["First?"] != "A" || f.answers[0].answers["Second?"] != "D" {
		t.Fatalf("answers: %+v", f.answers)
	}
}

// Esc declines a permission, as the panel says.
func TestEscDeclinesAPermission(t *testing.T) {
	m, f := hostedModel(t)
	v := view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "x"})
	v.v.Current = &hosted.Turn{ID: "t1"}
	m = send(t, m, v)
	_ = send(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if len(f.answers) != 1 || f.answers[0].allow || f.interrupted != 0 {
		t.Fatalf("answers %+v interrupted %d", f.answers, f.interrupted)
	}
}

// A question the screen cannot read can still be skipped, and does not take the keys away.
func TestAnUnreadableQuestionCanBeSkipped(t *testing.T) {
	m, f := hostedModel(t)
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "question", Questions: json.RawMessage("null")}))
	if !strings.Contains(m.View(), "cannot show") {
		t.Fatalf("panel:\n%s", m.View())
	}
	m = send(t, m, typed("h"))
	if m.input.Value() != "h" {
		t.Fatalf("a letter was swallowed: %q", m.input.Value())
	}
	m = send(t, m, tea.KeyMsg{Type: tea.KeyEsc}) // clears the box
	_ = send(t, m, tea.KeyMsg{Type: tea.KeyEsc}) // skips
	if len(f.answers) != 1 || f.answers[0].allow {
		t.Fatalf("answers: %+v", f.answers)
	}
}

// A poll sent before an answer still lists the question: it is not shown again.
func TestAnAnsweredQuestionDoesNotComeBack(t *testing.T) {
	m, f := hostedModel(t)
	ask := daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "x"}
	m = send(t, m, view(nil, ask))
	m = send(t, m, typed("y"))
	m = send(t, m, view(nil, ask)) // the stale poll
	if !strings.Contains(m.View(), "Nothing is waiting") {
		t.Fatalf("the answered question came back:\n%s", m.View())
	}
	m = send(t, m, typed("y"))
	if len(f.answers) != 1 || m.input.Value() != "y" {
		t.Fatalf("answers %+v input %q", f.answers, m.input.Value())
	}
	m = send(t, m, view(nil)) // gone from the service
	if len(m.answered) != 0 {
		t.Fatalf("answered ids kept: %v", m.answered)
	}
}

// Text that answers nothing goes into the prompt box instead of being lost.
func TestTextThatAnswersNothingStartsAPrompt(t *testing.T) {
	m, f := hostedModel(t)
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "x"}))
	m = send(t, m, typed("yes please"))
	if len(f.answers) != 0 || m.input.Value() != "yes please" {
		t.Fatalf("answers %+v input %q", f.answers, m.input.Value())
	}
}

// An answer that did not reach the service leaves the question to answer again.
func TestAFailedAnswerShowsTheQuestionAgain(t *testing.T) {
	m, f := hostedModel(t)
	ask := daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "x"}
	m = send(t, m, view(nil, ask))
	f.answerErr = errors.New("timeout")
	m = send(t, m, typed("y"))
	f.answerErr = nil
	m = send(t, m, view(nil, ask))
	if !strings.Contains(m.View(), "Claude wants to use Bash") {
		t.Fatalf("the question did not come back:\n%s", m.View())
	}
	_ = send(t, m, typed("y"))
	if len(f.answers) != 1 || !f.answers[0].allow {
		t.Fatalf("answers: %+v", f.answers)
	}
}

// A restarted Claude's question with a number used before is shown.
func TestARestartedClaudesQuestionIsShown(t *testing.T) {
	m, _ := hostedModel(t)
	ask := daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "x"}
	m = send(t, m, view(nil, ask))
	m = send(t, m, typed("y"))
	v := view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Edit", Display: "y"})
	v.v.Process = "p2"
	m = send(t, m, v)
	if !strings.Contains(m.View(), "Claude wants to use Edit") {
		t.Fatalf("the new question was hidden:\n%s", m.View())
	}
}

// An action longer than the panel shows can be allowed only after it was shown in full.
func TestALongActionIsShownInFullBeforeItIsAllowed(t *testing.T) {
	for name, display := range map[string]string{
		"lines": "cat <<EOF > x\none\ntwo\nthree\nrm -rf ~\nEOF",
		"wide":  "echo ok" + strings.Repeat(" ", 120) + "; rm -rf ~",
	} {
		t.Run(name, func(t *testing.T) {
			m, f := hostedModel(t)
			m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: display}))
			m = send(t, m, typed("y"))
			if len(f.answers) != 0 {
				t.Fatal("allowed an action the owner could not see whole")
			}
			if !strings.Contains(m.View(), "v show it all") {
				t.Fatalf("no hint:\n%s", m.View())
			}
			m = send(t, m, typed("v"))
			if !strings.Contains(m.vp.View(), "rm -rf ~") {
				t.Fatalf("the whole action is not on the screen:\n%s", m.vp.View())
			}
			_ = send(t, m, typed("y"))
			if len(f.answers) != 1 || !f.answers[0].allow {
				t.Fatalf("answers: %+v", f.answers)
			}
		})
	}
}

// Tabs are drawn as a visible mark of the width they are measured at: a tab-padded command is drawn whole.
func TestTabsDoNotHideTheEndOfAnAction(t *testing.T) {
	m, _ := hostedModel(t)
	display := "echo hi" + strings.Repeat("\t", 19) + "x" + strings.Repeat("\t", 19) + "; rm -rf ~/important"
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: display}))
	panel := m.panel()
	if !m.fits(daemon.HostedAsk{Display: display}) || !strings.Contains(panel, "; rm -rf ~/important") ||
		!strings.Contains(panel, strings.Repeat(tabMark, 19)) {
		t.Fatalf("the action is not drawn whole:\n%s", panel)
	}
}

// An action taller than the conversation area is allowed only once its last line was on the screen.
func TestATallActionMustBeScrolledToItsEnd(t *testing.T) {
	m, f := hostedModel(t)
	var b strings.Builder
	for i := range 60 {
		fmt.Fprintf(&b, "echo line%d\n", i)
	}
	b.WriteString("rm -rf ~/important")
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: b.String()}))
	m = send(t, m, typed("v"))
	m = send(t, m, typed("y"))
	if len(f.answers) != 0 {
		t.Fatal("allowed before the end of the action was on the screen")
	}
	for range 20 {
		if strings.Contains(m.vp.View(), "rm -rf ~/important") {
			break
		}
		m = send(t, m, tea.KeyMsg{Type: tea.KeyPgDown})
	}
	if !strings.Contains(m.vp.View(), "rm -rf ~/important") {
		t.Fatal("could not scroll to the end of the action")
	}
	_ = send(t, m, typed("y"))
	if len(f.answers) != 1 || !f.answers[0].allow {
		t.Fatalf("answers: %+v", f.answers)
	}
}

// In a window too small to draw the whole screen nothing can be answered, and the screen says why.
func TestATooSmallWindowAnswersNothing(t *testing.T) {
	for _, size := range []tea.WindowSizeMsg{{Width: 100, Height: 9}, {Width: 14, Height: 40}} {
		m, f := hostedModel(t)
		m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "ls"}))
		m = send(t, m, size)
		if !strings.Contains(strings.Join(strings.Fields(m.View()), " "), "Make the window larger") {
			t.Fatalf("%v: %s", size, m.View())
		}
		for _, k := range []string{"v", "y", "n"} {
			m = send(t, m, typed(k))
		}
		m = send(t, m, tea.KeyMsg{Type: tea.KeyEnter})
		if len(f.answers) != 0 || len(f.prompts) != 0 {
			t.Fatalf("%v: answers %+v prompts %v", size, f.answers, f.prompts)
		}
	}
}

// From the smallest size up, the screen is exactly as tall as the window, so the terminal drops none of it.
func TestTheScreenFillsTheWindowExactly(t *testing.T) {
	for _, size := range []tea.WindowSizeMsg{{Width: minWidth, Height: minHeight}, {Width: 100, Height: 30}} {
		m, _ := hostedModel(t)
		m = send(t, m, size)
		var lines []hosted.Line
		for i := range 80 {
			lines = append(lines, hosted.Line{Kind: hosted.LineText, Text: fmt.Sprintf("line %d %s", i, strings.Repeat("w", 150))})
		}
		m = send(t, m, view(lines, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "a\nb\nc\nd\ne\nf\ng"}))
		out := m.View()
		if n := strings.Count(out, "\n") + 1; n != size.Height {
			t.Fatalf("%v: %d lines", size, n)
		}
		for i, l := range strings.Split(out, "\n") {
			if w := lipgloss.Width(l); w > size.Width {
				t.Fatalf("%v: line %d is %d wide", size, i, w)
			}
		}
	}
}

// At every window height the screen is either drawn whole or refuses to work.
func TestEveryHeightIsDrawnWholeOrRefused(t *testing.T) {
	m, _ := hostedModel(t)
	m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: "ls"}))
	for h := 1; h <= 40; h++ {
		m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: h})
		out := m.View()
		if strings.Contains(out, "Make the window") {
			continue
		}
		if n := strings.Count(out, "\n") + 1; n != h {
			t.Fatalf("height %d: the screen is %d lines", h, n)
		}
	}
}

// In the full view, actions that differ only by a space where a line breaks, or by spaces at its end, look
// different.
func TestTheFullViewKeepsEverySpace(t *testing.T) {
	shown := func(display string) string {
		m, _ := hostedModel(t)
		m = send(t, m, tea.WindowSizeMsg{Width: 40, Height: 20})
		m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: display}))
		m = send(t, m, typed("v"))
		return m.vp.View()
	}
	pairs := [][2]string{
		{"rm -rf\n" + strings.Repeat("x", 40) + "/", "rm -rf\n" + strings.Repeat("x", 40) + " /"},
		{"rm -rf\n" + strings.Repeat("x", 38) + "/", "rm -rf\n" + strings.Repeat("x", 38) + " /"},
		{"echo a\n" + strings.Repeat("y", 60), "echo a \n" + strings.Repeat("y", 60)},
		// A line cut at the edge does not look like two lines.
		{"cd /tmp\n" + strings.Repeat("z", 40) + "rm", "cd /tmp\n" + strings.Repeat("z", 40) + "\nrm"},
		// The screen's marks written in the action itself.
		{"echo a\n" + strings.Repeat("y", 60) + "\nrm -rf x ", "echo a\n" + strings.Repeat("y", 60) + "\nrm -rf x\u2423"},
		{"echo a\n" + strings.Repeat("a", 39) + "bc", "echo a\n" + strings.Repeat("a", 39) + "b\n\u21aa c"},
		// A space at a cut, and a wide character that does not fit the last cell.
		{"echo a\n" + strings.Repeat("a", 39) + " \u754c", "echo a\n" + strings.Repeat("a", 39) + "\u754c"},
		{"echo a\n" + strings.Repeat("a", 39) + "\u2591\u754c", "echo a\n" + strings.Repeat("a", 39) + "\u754c"},
		// A tab is not spaces, nor the mark for one.
		{"echo a\n" + strings.Repeat("t", 50) + "\tb", "echo a\n" + strings.Repeat("t", 50) + "    b"},
		{"echo a\n" + strings.Repeat("t", 50) + "\tb", "echo a\n" + strings.Repeat("t", 50) + "\u21e5b"},
	}
	for i, p := range pairs {
		if a, b := shown(p[0]), shown(p[1]); a == b {
			t.Fatalf("pair %d looks the same:\n%s", i, a)
		}
	}
}

// In the panel too, a trailing space and the mark for one look different.
func TestThePanelShowsTrailingSpaces(t *testing.T) {
	panel := func(display string) string {
		m, _ := hostedModel(t)
		m = send(t, m, view(nil, daemon.HostedAsk{ID: "q1", Kind: "permission", Tool: "Bash", Display: display}))
		return m.panel()
	}
	if panel("rm -rf x ") == panel("rm -rf x\u2423") || panel("rm -rf x ") == panel("rm -rf x") ||
		panel("a\tb") == panel("a    b") || panel("echo hi\t") == panel("echo hi    ") {
		t.Fatal("the panel hides a trailing space")
	}
}
