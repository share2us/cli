// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package hosted

import (
	"encoding/json"
	"io"
	"slices"
	"sync"
)

// header is what the session reads from one output line. It is decoded field by field,
// so one field of an unexpected type (after a Claude update) does not drop the event.
type header struct {
	Type           string
	Subtype        string
	SessionID      string
	IsError        bool
	Result         string
	TaskID         string
	IsBackgrounded bool
	CommandUUID    string
	State          string
	RequestID      string // control_request, control_cancel_request
	ReqSubtype     string // control_request: request.subtype
	Reply          controlReply
	ReplyID        string // control_response: response.request_id
	Tasks          []taskRef
	tasksSet       bool
	UserUUIDs      []string // result: the prompts it answers
	Origin         string   // result: origin.kind, "task-notification" for a wake-up turn
	OriginRunID    string   // result: origin.runId, the task run a wake-up turn reports
	RunID          string   // task events: the task's run id
	PatchStatus    string   // task_updated: patch.status
}

type taskRef struct{ ID, RunID string }

type controlReply struct {
	Subtype  string
	Response json.RawMessage
	Error    string
}

func parseHeader(line []byte) (header, bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(line, &top) != nil {
		return header{}, false
	}
	h := header{
		Type:           str(top["type"]),
		Subtype:        str(top["subtype"]),
		SessionID:      str(top["session_id"]),
		IsError:        boolean(top["is_error"]),
		Result:         text(top["result"]),
		TaskID:         str(top["task_id"]),
		IsBackgrounded: boolean(top["is_backgrounded"]),
		CommandUUID:    str(top["command_uuid"]),
		State:          str(top["state"]),
		RequestID:      str(top["request_id"]),
		RunID:          str(top["run_id"]),
		PatchStatus:    str(object(top["patch"])["status"]),
	}
	if h.Type == "" {
		return h, false
	}
	var uuids []string
	if json.Unmarshal(top["user_message_uuids"], &uuids) == nil {
		h.UserUUIDs = append(h.UserUUIDs, uuids...)
	}
	if u := str(top["user_message_uuid"]); u != "" && !slices.Contains(h.UserUUIDs, u) {
		h.UserUUIDs = append(h.UserUUIDs, u)
	}
	if req := object(top["request"]); req != nil {
		h.ReqSubtype = str(req["subtype"])
	}
	if o := object(top["origin"]); o != nil {
		h.Origin = str(o["kind"])
		h.OriginRunID = str(o["runId"])
	}
	if resp := object(top["response"]); resp != nil {
		h.ReplyID = str(resp["request_id"])
		h.Reply = controlReply{Subtype: str(resp["subtype"]), Response: resp["response"], Error: text(resp["error"])}
	}
	if raw, ok := top["tasks"]; ok {
		// Trusted only when it is a list whose every item names its task: a shape this
		// version does not know must not read as "no background task open".
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) == nil && list != nil {
			h.tasksSet = true
			for _, item := range list {
				obj := object(item)
				id := str(obj["task_id"])
				if id == "" {
					h.tasksSet, h.Tasks = false, nil
					break
				}
				h.Tasks = append(h.Tasks, taskRef{ID: id, RunID: str(obj["run_id"])})
			}
		}
	}
	return h, true
}

func str(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// text is a string field, or the JSON of a value that is not a string.
func text(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

func boolean(raw json.RawMessage) bool {
	var b bool
	return json.Unmarshal(raw, &b) == nil && b
}

func object(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// writer sends lines to the agent's stdin in order, on its own goroutine, so neither the
// output reader nor a caller holding the session lock ever blocks on a full pipe.
type writer struct {
	stdinForTest io.Writer
	mu           sync.Mutex
	lines        [][]byte
	closing      bool
	wake         chan struct{}
}

func newWriter(stdin io.WriteCloser, onError func()) *writer {
	w := &writer{wake: make(chan struct{}, 1), stdinForTest: stdin}
	go func() {
		defer stdin.Close()
		for range w.wake {
			for {
				w.mu.Lock()
				if len(w.lines) == 0 {
					closing := w.closing
					w.mu.Unlock()
					if closing {
						return
					}
					break
				}
				line := w.lines[0]
				w.lines = w.lines[1:]
				w.mu.Unlock()
				if _, err := stdin.Write(line); err != nil {
					onError() // the agent is gone or stuck; its exit ends the session
					return
				}
			}
		}
	}()
	return w
}

// send queues v as one line. It never blocks.
func (w *writer) send(v any) {
	line, err := json.Marshal(v)
	if err != nil {
		return
	}
	w.mu.Lock()
	if !w.closing {
		w.lines = append(w.lines, append(line, '\n'))
	}
	w.mu.Unlock()
	w.signal()
}

// closeInput closes stdin once the queued lines are written.
func (w *writer) closeInput() {
	w.mu.Lock()
	w.closing = true
	w.mu.Unlock()
	w.signal()
}

func (w *writer) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// resultQueue hands results to OnResult in order, on its own goroutine, so a callback
// that calls back into the session cannot stall the output reader.
type resultQueue struct {
	mu     sync.Mutex
	items  []Result
	closed bool
	wake   chan struct{}
}

func newResultQueue(fn func(Result)) *resultQueue {
	q := &resultQueue{wake: make(chan struct{}, 1)}
	go func() {
		for range q.wake {
			for {
				q.mu.Lock()
				if len(q.items) == 0 {
					closed := q.closed
					q.mu.Unlock()
					if closed {
						return
					}
					break
				}
				r := q.items[0]
				q.items = q.items[1:]
				q.mu.Unlock()
				if fn != nil {
					fn(r)
				}
			}
		}
	}()
	return q
}

func (q *resultQueue) push(r Result) {
	q.mu.Lock()
	q.items = append(q.items, r)
	q.mu.Unlock()
	q.signal()
}

func (q *resultQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

func (q *resultQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}
