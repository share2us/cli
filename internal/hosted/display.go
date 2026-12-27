// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package hosted

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// Line is one line of a session as its screen shows it, made from one or more output events.
type Line struct {
	Seq    uint64 `json:"seq"`
	TurnID string `json:"turn_id,omitempty"`
	// Kind is prompt (a turn's prompt), text (Claude's words), tool (a tool call), output (a tool's result), error
	// (a failed tool or turn), done (a turn's end) or note (anything else worth showing).
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Line kinds.
const (
	LinePrompt = "prompt"
	LineText   = "text"
	LineTool   = "tool"
	LineOutput = "output"
	LineError  = "error"
	LineDone   = "done"
	LineNote   = "note"
)

// maxLineText bounds one shown line: a tool's whole output is not sent to the screen.
const maxLineText = 2000

// EventsAfter returns the kept events after seq (at most max, oldest first), the seq to ask after next time, and
// whether events between seq and the first one returned are no longer kept.
func (s *Session) EventsAfter(seq uint64, max int) (events []Event, next uint64, gap bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next = seq
	if len(s.history) == 0 {
		return nil, next, false
	}
	i := sort.Search(len(s.history), func(i int) bool { return s.history[i].Seq > seq })
	if i == 0 && s.history[0].Seq > seq+1 {
		gap = true
	}
	end := len(s.history)
	if max > 0 && end-i > max {
		end = i + max
	}
	events = append([]Event(nil), s.history[i:end]...)
	if len(events) > 0 {
		next = events[len(events)-1].Seq
	}
	return events, next, gap
}

// Lines turns events into what a screen shows. Events it has nothing to show for are skipped.
func Lines(events []Event) []Line {
	var out []Line
	for _, ev := range events {
		for _, l := range summarize(ev) {
			l.Seq, l.TurnID = ev.Seq, ev.TurnID
			out = append(out, l)
		}
	}
	return out
}

type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Thinking  string          `json:"thinking"`
	ToolUseID string          `json:"tool_use_id"`
}

func summarize(ev Event) []Line {
	switch ev.Type {
	case "assistant", "user":
		var m struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			IsReplay bool `json:"isReplay"`
		}
		if json.Unmarshal(ev.Raw, &m) != nil {
			return nil
		}
		var text string
		if json.Unmarshal(m.Message.Content, &text) == nil {
			if ev.Type == "user" {
				return []Line{{Kind: LinePrompt, Text: clean(text)}}
			}
			return []Line{{Kind: LineText, Text: clean(text)}}
		}
		var blocks []contentBlock
		if json.Unmarshal(m.Message.Content, &blocks) != nil {
			return nil
		}
		var out []Line
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if strings.TrimSpace(b.Text) == "" {
					continue
				}
				kind := LineText
				if ev.Type == "user" {
					kind = LinePrompt
				}
				out = append(out, Line{Kind: kind, Text: clean(b.Text)})
			case "tool_use":
				out = append(out, Line{Kind: LineTool, Text: clean(b.Name + toolBrief(b.Input))})
			case "tool_result":
				kind := LineOutput
				if b.IsError {
					kind = LineError
				}
				out = append(out, Line{Kind: kind, Text: clean(resultText(b.Content))})
			}
		}
		return out
	case "result":
		var r struct {
			Subtype string `json:"subtype"`
			IsError bool   `json:"is_error"`
			Result  string `json:"result"`
		}
		if json.Unmarshal(ev.Raw, &r) != nil {
			return nil
		}
		if r.IsError || (r.Subtype != "" && r.Subtype != "success") {
			return []Line{{Kind: LineError, Text: clean("Turn ended: " + strings.ReplaceAll(r.Subtype, "_", " "))}}
		}
		return []Line{{Kind: LineDone, Text: "Turn finished."}}
	case "system":
		switch ev.Sub {
		case "task_started":
			return []Line{{Kind: LineNote, Text: "Background task started."}}
		case "compact_boundary":
			return []Line{{Kind: LineNote, Text: "Conversation compacted."}}
		}
	}
	return nil
}

// toolBrief is the part of a tool call's input worth a glance: the command, the file, the pattern or the URL.
func toolBrief(raw json.RawMessage) string {
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil {
		return ""
	}
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "query", "description", "prompt"} {
		if v, ok := in[k].(string); ok && strings.TrimSpace(v) != "" {
			return ": " + v
		}
	}
	return ""
}

func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// clean makes text safe to print: control and text-direction characters go (newlines and tabs stay), and it is cut
// to maxLineText.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r), r == '\u200b', r == '\ufeff':
			return -1
		}
		return r
	}, s)
	s = strings.TrimRight(s, "\n ")
	if r := []rune(s); len(r) > maxLineText {
		s = string(r[:maxLineText]) + fmt.Sprintf(" ... (%d more characters)", len(r)-maxLineText)
	}
	return s
}
