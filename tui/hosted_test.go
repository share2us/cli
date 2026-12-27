// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package tui

import (
	"encoding/json"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/share2us/cli/internal/daemon"
	"github.com/share2us/cli/internal/hosted"
)

type fakeHosted struct {
	prompts     []string
	interrupted int
	cleared     int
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
	m := NewHostedModel(f, "sess-1")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return next.(HostedModel), f
}

func send(t *testing.T, m HostedModel, msg tea.Msg) HostedModel {
	t.Helper()
	next, cmd := m.Update(msg)
	m = next.(HostedModel)
	if cmd != nil {
		if out := cmd(); out != nil {
			if done, ok := out.(hostedDoneMsg); ok {
				next, _ = m.Update(done)
				m = next.(HostedModel)
			}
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
