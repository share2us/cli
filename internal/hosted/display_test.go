// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package hosted

import (
	"encoding/json"
	"strings"
	"testing"
)

func ev(seq uint64, typ, sub, raw string) Event {
	return Event{Seq: seq, TurnID: "t1", Type: typ, Sub: sub, Raw: json.RawMessage(raw)}
}

func TestLinesShowWhatHappened(t *testing.T) {
	got := Lines([]Event{
		ev(1, "user", "", `{"type":"user","message":{"role":"user","content":"fix the build"}}`),
		ev(2, "system", "init", `{"type":"system","subtype":"init"}`),
		ev(3, "assistant", "", `{"type":"assistant","message":{"content":[{"type":"text","text":"Looking."},{"type":"tool_use","name":"Bash","input":{"command":"go build ./..."}}]}}`),
		ev(4, "user", "", `{"type":"user","message":{"content":[{"type":"tool_result","content":"ok","is_error":false}]}}`),
		ev(5, "user", "", `{"type":"user","message":{"content":[{"type":"tool_result","content":[{"type":"text","text":"denied"}],"is_error":true}]}}`),
		ev(6, "result", "success", `{"type":"result","subtype":"success","result":"done"}`),
		ev(7, "result", "error_max_turns", `{"type":"result","subtype":"error_max_turns","is_error":true}`),
	})
	want := []struct{ kind, text string }{
		{LinePrompt, "fix the build"},
		{LineText, "Looking."},
		{LineTool, "Bash: go build ./..."},
		{LineOutput, "ok"},
		{LineError, "denied"},
		{LineDone, "Turn finished."},
		{LineError, "Turn ended: error max turns"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d lines: %+v", len(got), got)
	}
	for i, w := range want {
		if got[i].Kind != w.kind || got[i].Text != w.text || got[i].TurnID != "t1" {
			t.Errorf("line %d: %+v, want %s %q", i, got[i], w.kind, w.text)
		}
	}
}

func TestLinesAreSafeToPrint(t *testing.T) {
	long := strings.Repeat("x", maxLineText+50)
	got := Lines([]Event{
		ev(1, "assistant", "", `{"type":"assistant","message":{"content":[{"type":"text","text":"a\u001b[31mred\u202ebidi\u0007"}]}}`),
		ev(2, "assistant", "", `{"type":"assistant","message":{"content":"`+long+`"}}`),
		ev(3, "assistant", "", `not json`),
	})
	if len(got) != 2 {
		t.Fatalf("lines: %+v", got)
	}
	if strings.ContainsAny(got[0].Text, "\u001b\u202e\u0007") {
		t.Fatalf("control characters kept: %q", got[0].Text)
	}
	if !strings.Contains(got[1].Text, "(50 more characters)") || len([]rune(got[1].Text)) > maxLineText+40 {
		t.Fatalf("long text not cut: %d", len(got[1].Text))
	}
}

func TestEventsAfterPagesAndReportsGaps(t *testing.T) {
	s := &Session{cfg: Config{History: 5}}
	for i := uint64(1); i <= 8; i++ {
		s.history = append(s.history, Event{Seq: i})
	}
	s.history = s.history[3:] // 4..8 kept
	evs, next, gap := s.EventsAfter(0, 0)
	if !gap || len(evs) != 5 || evs[0].Seq != 4 || next != 8 {
		t.Fatalf("from the start: gap=%v n=%d next=%d", gap, len(evs), next)
	}
	evs, next, gap = s.EventsAfter(5, 2)
	if gap || len(evs) != 2 || evs[0].Seq != 6 || next != 7 {
		t.Fatalf("paged: gap=%v n=%d next=%d", gap, len(evs), next)
	}
	evs, next, gap = s.EventsAfter(8, 0)
	if gap || len(evs) != 0 || next != 8 {
		t.Fatalf("caught up: gap=%v n=%d next=%d", gap, len(evs), next)
	}
	evs, _, gap = s.EventsAfter(3, 0)
	if gap || len(evs) != 5 {
		t.Fatalf("just before the oldest kept: gap=%v n=%d", gap, len(evs))
	}
}
