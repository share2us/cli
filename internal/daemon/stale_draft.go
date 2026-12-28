// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A prompt waiting on an open window whose input holds the owner's unsent text is delivered
// anyway once that text has stayed the same for draftStaleAfter (owner, 2026-11-30: agents
// queue prompts, so a draft nobody is typing need not block them). The draft is set aside
// first, the prompt typed and submitted (queued behind any running turn), and the draft typed
// back. Only a draft on one row, short enough to be read back exactly, is ever cleared: a
// wrapped or long draft can't be restored reliably, so it keeps the prompt waiting as before.
var draftStaleAfter = 15 * time.Second

// draftStashMax: the longest draft (in runes) that is set aside.
const draftStashMax = 200

type seenDraft struct {
	text  string
	since time.Time
}

// frozenBusyAfter: how long a "turn running" screen must stay exactly the same before the pane is scrolled to
// check it. A running Claude redraws its spinner and timer all the time; a screen that never changes is most
// likely a pane the owner scrolled up, which zellij stops updating, so the turn may long be over.
var frozenBusyAfter = 60 * time.Second

type seenBusy struct {
	screen         string
	since, checked time.Time
}

// frozenBusy reports whether a busy screen has stayed the same for frozenBusyAfter and was not checked within
// that time; it then counts as checked. At most one scroll per frozenBusyAfter per window.
func (rt *Runtime) frozenBusy(session, screen string) bool {
	rt.typedBlockMu.Lock()
	defer rt.typedBlockMu.Unlock()
	if rt.busySeen == nil {
		rt.busySeen = map[string]seenBusy{}
	}
	now := time.Now()
	b, ok := rt.busySeen[session]
	if !ok || b.screen != screen {
		rt.busySeen[session] = seenBusy{screen: screen, since: now, checked: b.checked}
		return false
	}
	if now.Sub(b.since) < frozenBusyAfter || now.Sub(b.checked) < frozenBusyAfter {
		return false
	}
	b.checked = now
	rt.busySeen[session] = b
	return true
}

// staleDraft returns the owner's draft when it can be set aside: one row, not too long, and
// unchanged for draftStaleAfter. It also records the text, so the clock starts on the first look.
func (rt *Runtime) staleDraft(session, screen string) (string, bool) {
	st := parseClaudeScreen(screen)
	if !claudeUIReady(screen) || st.Dialog || st.InputEmpty {
		return "", false
	}
	text := strings.TrimSpace(st.Input)
	if text == "" {
		return "", false
	}
	rt.typedBlockMu.Lock()
	if rt.draftSeen == nil {
		rt.draftSeen = map[string]seenDraft{}
	}
	d, ok := rt.draftSeen[session]
	if !ok || d.text != text {
		rt.draftSeen[session] = seenDraft{text: text, since: time.Now()}
		rt.typedBlockMu.Unlock()
		return "", false
	}
	rt.typedBlockMu.Unlock()
	if strings.Contains(text, "\n") || len([]rune(text)) > draftStashMax {
		return "", false
	}
	return text, time.Since(d.since) >= draftStaleAfter
}

// draftStashPath: where a set-aside draft is kept until it is back in the input, so a crash or
// a failed restore never loses it. Local only (0600); it is never sent anywhere.
func draftStashPath(session string) string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.TempDir()
	}
	safe := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == '.' || r < ' ' {
			return '_'
		}
		return r
	}, session)
	return filepath.Join(dir, "share2us", "draft-stash", safe+".txt")
}

func saveDraftStash(session, text string) error {
	p := draftStashPath(session)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(text), 0o600)
}

func dropDraftStash(session string) { _ = os.Remove(draftStashPath(session)) }

// keepDraftStash moves a draft that could not be put back out of the session's one stash slot, into a file of
// its own named after the request, and returns where it is. The slot is reused by the next set-aside draft,
// which would otherwise overwrite the one the owner was just told about. Falls back to the slot's path.
func keepDraftStash(session, request string) string {
	slot := draftStashPath(session)
	safe := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == '.' || r < ' ' {
			return '_'
		}
		return r
	}, request)
	kept := strings.TrimSuffix(slot, ".txt") + "-" + safe + ".txt"
	if os.Rename(slot, kept) != nil {
		return slot
	}
	return kept
}

// clearClaudeInput empties a one-row input (end of line, then delete to the start) and checks it.
func clearClaudeInput(ctx context.Context, z zellijDriver, pane resolvedZellijPane) bool {
	if z.Key(ctx, pane.Session, pane.Pane, "Ctrl e") != nil || z.Key(ctx, pane.Session, pane.Pane, "Ctrl u") != nil {
		return false
	}
	after, err := z.Dump(ctx, pane.Session, pane.Pane)
	if err != nil {
		return false
	}
	return parseClaudeScreen(after).InputEmpty
}

// restoreDraft types the owner's draft back (no Enter) once the input is empty again, and
// checks it reads back exactly.
func restoreDraft(ctx context.Context, z zellijDriver, pane resolvedZellijPane, text string) bool {
	deadline := time.Now().Add(2 * time.Second)
	for {
		screen, err := z.Dump(ctx, pane.Session, pane.Pane)
		if err != nil {
			return false
		}
		if parseClaudeScreen(screen).InputEmpty {
			break
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(pasteVerifyPoll)
	}
	if z.Paste(ctx, pane.Session, pane.Pane, text) != nil {
		return false
	}
	deadline = time.Now().Add(pasteVerifyWindow)
	for {
		screen, err := z.Dump(ctx, pane.Session, pane.Pane)
		if err != nil {
			return false
		}
		if strings.TrimSpace(parseClaudeScreen(screen).Input) == text {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(pasteVerifyPoll)
	}
}
