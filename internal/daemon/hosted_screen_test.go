// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
)

// keepScreenOpen polls the session like an open screen until the test ends.
func keepScreenOpen(t *testing.T, h *hostedHost, id string) {
	t.Helper()
	h.view(id, "", 0)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			case <-time.After(50 * time.Millisecond):
				h.view(id, "", 0)
			}
		}
	}()
	t.Cleanup(func() { close(done); <-stopped })
}

func screenView(t *testing.T, h *hostedHost, id string) HostedView {
	t.Helper()
	resp, _ := h.screenControl(daemonctl.Request{Op: "hosted-view", Args: map[string]string{"session": id}})
	if !resp.OK {
		t.Fatalf("view: %s", resp.Err)
	}
	var v HostedView
	if err := json.Unmarshal(resp.Data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func answer(t *testing.T, h *hostedHost, id, askID, decision, answers string) {
	t.Helper()
	resp, _ := h.screenControl(daemonctl.Request{Op: "hosted-answer", Args: map[string]string{"session": id, "id": askID,
		"decision": decision, "answers": answers}})
	if !resp.OK {
		t.Fatalf("answer: %s", resp.Err)
	}
}

func waitAsk(t *testing.T, h *hostedHost, id string) HostedAsk {
	t.Helper()
	var got HostedAsk
	waitUntil(t, "a question on the screen", func() bool {
		v := screenView(t, h, id)
		if len(v.Asks) == 0 {
			return false
		}
		got = v.Asks[0]
		return true
	})
	return got
}

func TestTheScreenSeesTheConversation(t *testing.T) {
	_, h, id, _ := permitRuntime(t)
	resultOf(t, ownerTurn(t, h, id, "hello there"))
	v := screenView(t, h, id)
	if !v.Running || v.Process == "" || v.Next == 0 {
		t.Fatalf("view: %+v", v.HostedInfo)
	}
	var texts []string
	for _, l := range v.Lines {
		texts = append(texts, l.Kind+":"+l.Text)
	}
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "done:Turn finished.") {
		t.Fatalf("lines: %s", joined)
	}
	// Asked again after the last event: nothing new.
	resp, _ := h.screenControl(daemonctl.Request{Op: "hosted-view", Args: map[string]string{"session": id, "process": v.Process,
		"after": jsonNum(v.Next)}})
	var again HostedView
	_ = json.Unmarshal(resp.Data, &again)
	if len(again.Lines) != 0 {
		t.Fatalf("seen again: %+v", again.Lines)
	}
	// A different process starts from its first event.
	resp, _ = h.screenControl(daemonctl.Request{Op: "hosted-view", Args: map[string]string{"session": id, "process": "older",
		"after": jsonNum(v.Next)}})
	_ = json.Unmarshal(resp.Data, &again)
	if len(again.Lines) == 0 {
		t.Fatal("a restarted Claude's events were skipped")
	}
}

func jsonNum(n uint64) string { b, _ := json.Marshal(n); return string(b) }

// With a screen open, the owner's own turn asks there, and no approval is filed.
func TestTheScreenAnswersTheOwnersPrompt(t *testing.T) {
	_, h, id, f := permitRuntime(t)
	keepScreenOpen(t, h, id)
	ch := ownerTurn(t, h, id, "ASK Bash rm -rf build")
	a := waitAsk(t, h, id)
	if a.Kind != askPermission || a.Tool != "Bash" || !strings.Contains(a.Display, "rm -rf build") {
		t.Fatalf("ask: %+v", a)
	}
	answer(t, h, id, a.ID, "allow", "")
	if r := resultOf(t, ch); r.Text != "allowed" {
		t.Fatalf("answer: %q", r.Text)
	}
	ch = ownerTurn(t, h, id, "ASK Bash git push")
	a = waitAsk(t, h, id)
	answer(t, h, id, a.ID, "deny", "")
	if r := resultOf(t, ch); !strings.Contains(r.Text, "declined this on the session screen") {
		t.Fatalf("answer: %q", r.Text)
	}
	if n := len(f.asked()); n != 0 {
		t.Fatalf("approvals filed with the screen open: %d", n)
	}
	if v := screenView(t, h, id); len(v.Asks) != 0 {
		t.Fatalf("answered questions still shown: %+v", v.Asks)
	}
}

// The screen closes before an answer: the question goes to the owner's approvals.
func TestAClosedScreenHandsTheQuestionToTheApprovals(t *testing.T) {
	_, h, id, f := permitRuntime(t)
	old := hostedScreenGone
	hostedScreenGone = 200 * time.Millisecond
	t.Cleanup(func() { hostedScreenGone = old })
	h.view(id, "", 0) // a screen polled once, then closed
	ch := ownerTurn(t, h, id, "ASK Bash rm -rf build")
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	if v := screenView(t, h, id); len(v.Asks) != 0 {
		t.Fatalf("still asked on the screen: %+v", v.Asks)
	}
	f.set("approved", "")
	if r := resultOf(t, ch); r.Text != "allowed" {
		t.Fatalf("answer: %q", r.Text)
	}
}

// A delivered task's prompt goes to the approvals even with the screen open: it is tied to its request.
func TestADeliveredTasksPromptSkipsTheScreen(t *testing.T) {
	rt, h, id, f := permitRuntime(t)
	h.mu.Lock()
	h.sessions[id].proven = h.sessions[id].sess
	h.mu.Unlock()
	keepScreenOpen(t, h, id)
	req := clicore.AgentRequest{ID: "req-s", Tool: "claude", TargetSessionID: id}
	client := &fakeAgentClient{}
	if !rt.deliverHosted(context.Background(), client, keyedDeps(), req, "x", "ASK Bash rm -rf build", "laptop", 0) {
		t.Fatal("not delivered")
	}
	waitUntil(t, "the approval", func() bool { return len(f.asked()) == 1 })
	if v := screenView(t, h, id); len(v.Asks) != 0 {
		t.Fatalf("a delivered task asked on the screen: %+v", v.Asks)
	}
	f.set("denied", "")
	// The delivered task reports before the test ends, so nothing still writes into the temporary folders.
	waitUntil(t, "the refusal", func() bool { return strings.Contains(client.last()[1], "declined") })
}

// Claude's question is answered on the screen: the answers go back in the tool's input.
func TestTheScreenAnswersClaudesQuestion(t *testing.T) {
	rt, h, id, _ := permitRuntime(t)
	keepScreenOpen(t, h, id)
	input := map[string]any{"questions": []any{map[string]any{"question": "Which colour?", "header": "Colour",
		"options": []any{map[string]any{"label": "Red"}, map[string]any{"label": "Blue"}}, "multiSelect": false}}}
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.hostedPermit(context.Background(), hostedPermitRequest{session: id, tool: "AskUserQuestion", input: input,
			running: func() bool { return true }})
	}()
	a := waitAsk(t, h, id)
	if a.Kind != askQuestion || !strings.Contains(string(a.Questions), "Which colour?") {
		t.Fatalf("ask: %+v", a)
	}
	answer(t, h, id, a.ID, "allow", `{"Which colour?":"Blue"}`)
	got := <-done
	updated, _ := got["updatedInput"].(map[string]any)
	answers, _ := updated["answers"].(map[string]string)
	if got["behavior"] != "allow" || answers["Which colour?"] != "Blue" || updated["questions"] == nil {
		t.Fatalf("answer: %v", got)
	}
}

func TestAnAnswerForAnotherSessionOrAGoneQuestionIsRefused(t *testing.T) {
	_, h, id, _ := permitRuntime(t)
	la, drop := h.addAsk(id, HostedAsk{Kind: askPermission, Tool: "Bash"})
	defer drop()
	resp, _ := h.screenControl(daemonctl.Request{Op: "hosted-answer", Args: map[string]string{"session": "other", "id": la.ID, "decision": "allow"}})
	if resp.OK {
		t.Fatal("answered another session's question")
	}
	// The refused answer did not take the question away from its own session.
	if !h.answerAsk(id, la.ID, localAnswer{allow: true}) {
		t.Fatal("a refused answer for another session removed the question")
	}
	resp, _ = h.screenControl(daemonctl.Request{Op: "hosted-answer", Args: map[string]string{"session": id, "id": "q-none", "decision": "allow"}})
	if resp.OK {
		t.Fatal("answered a question that is not waiting")
	}
}

// A view built too slowly for the control deadline does not count the screen as open.
func TestASlowViewDoesNotCountAsSeen(t *testing.T) {
	_, h, id, _ := permitRuntime(t)
	old := hostedViewInTime
	hostedViewInTime = -1
	h.view(id, "", 0)
	hostedViewInTime = old
	if h.screenOpen(id) {
		t.Fatal("a view that missed the deadline counted as seen")
	}
	h.view(id, "", 0)
	if !h.screenOpen(id) {
		t.Fatal("a view in time did not count")
	}
}

// A question with nothing the screen could show is refused as with no screen, not left on the screen.
func TestAnEmptyQuestionIsNotPutOnTheScreen(t *testing.T) {
	rt, h, id, _ := permitRuntime(t)
	keepScreenOpen(t, h, id)
	for _, input := range []map[string]any{{}, {"questions": []any{}}, {"questions": "x"}, {"questions": []any{map[string]any{"question": " "}}}} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second) // put on the screen, it would wait
		got := rt.hostedPermit(ctx, hostedPermitRequest{session: id, tool: "AskUserQuestion", input: input,
			running: func() bool { return true }})
		timedOut := ctx.Err() != nil
		cancel()
		if got["behavior"] != "deny" || timedOut {
			t.Fatalf("%v: %v", input, got)
		}
	}
	if v := screenView(t, h, id); len(v.Asks) != 0 {
		t.Fatalf("asks: %+v", v.Asks)
	}
}

// An action too long to show is not put on the screen: it goes to the approvals, which refuse it.
func TestAnActionTooLongToShowIsNotAllowedOnTheScreen(t *testing.T) {
	_, h, id, f := permitRuntime(t)
	keepScreenOpen(t, h, id)
	ch := ownerTurn(t, h, id, "ASK Bash echo "+strings.Repeat("a", 5000))
	r := resultOf(t, ch)
	if r.Text == "allowed" {
		t.Fatal("allowed an action nobody could see")
	}
	if v := screenView(t, h, id); len(v.Asks) != 0 || len(f.asked()) != 0 {
		t.Fatalf("asks %+v approvals %d", v.Asks, len(f.asked()))
	}
}
