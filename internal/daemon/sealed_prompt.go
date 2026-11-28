// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"strconv"
	"strings"
)

// In a Secure ShareNet the server can't read the message a task is about, so it sends a
// reference line instead (ADR-054): "s2u-sealed-message/v1:<sharenet>:<channel>:<event id>".
// This device fetches that event and opens it with its sharenet key before the prompt
// reaches the session; the server only ever held ciphertext.

// SealedMessagePrefix starts a reference line in a channel task's prompt.
const SealedMessagePrefix = "s2u-sealed-message/v1:"

// SealedMessageUnopened stands in for a sealed message this device couldn't open.
const SealedMessageUnopened = "(The message is end-to-end encrypted and this device couldn't open it: it doesn't hold the Secure ShareNet key yet. Its owner can open the sharenet on this machine with `share2us sharenet` to receive the key.)"

// OpenSealedMessageFunc fetches one event of a sharenet channel and returns its opened text.
type OpenSealedMessageFunc func(ctx context.Context, sharenetID, channel string, eventID int64) (string, error)

// ParseSealedRef splits a reference line; ok is false for anything else.
func ParseSealedRef(line string) (sharenetID, channel string, eventID int64, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(line), SealedMessagePrefix)
	if !found {
		return "", "", 0, false
	}
	// <sharenet>:<channel>:<id>; the channel itself may contain a colon ("dm:<uuid>").
	first := strings.Index(rest, ":")
	last := strings.LastIndex(rest, ":")
	if first <= 0 || last <= first+1 || last == len(rest)-1 {
		return "", "", 0, false
	}
	id, err := strconv.ParseInt(rest[last+1:], 10, 64)
	if err != nil || id <= 0 {
		return "", "", 0, false
	}
	return rest[:first], rest[first+1 : last], id, true
}

// openSealedRefs replaces every reference line in a prompt with the message it stands for,
// or with SealedMessageUnopened when this device can't open it. Text the server wrote
// around it is kept as is.
func openSealedRefs(ctx context.Context, prompt string, open OpenSealedMessageFunc, logf func(string, ...any)) string {
	if !strings.Contains(prompt, SealedMessagePrefix) {
		return prompt
	}
	lines := strings.Split(prompt, "\n")
	for i, line := range lines {
		net, channel, id, ok := ParseSealedRef(line)
		if !ok {
			continue
		}
		text := ""
		if open != nil {
			t, err := open(ctx, net, channel, id)
			if err != nil && logf != nil {
				logf("agent-bridge: could not open sealed message %d in %s: %v", id, net, err)
			}
			text = strings.TrimSpace(t)
		}
		if text == "" {
			text = SealedMessageUnopened
		}
		lines[i] = text
	}
	return strings.Join(lines, "\n")
}
