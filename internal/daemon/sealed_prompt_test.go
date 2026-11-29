// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	clicore "github.com/share2us/cli-core"
)

func TestParseSealedRef(t *testing.T) {
	net, ch, id, ok := ParseSealedRef("s2u-sealed-message/v1:net-1:dm:9f2c:42")
	if !ok || net != "net-1" || ch != "dm:9f2c" || id != 42 {
		t.Fatalf("parse = %q %q %d %v", net, ch, id, ok)
	}
	for _, bad := range []string{"", "hello", "s2u-sealed-message/v1:", "s2u-sealed-message/v1:net:ch:", "s2u-sealed-message/v1:net:ch:x", "s2u-sealed-message/v1::ch:1", "s2u-sealed-message/v1:net:0"} {
		if _, _, _, ok := ParseSealedRef(bad); ok {
			t.Fatalf("%q parsed", bad)
		}
	}
}

func TestOpenSealedRefsReplacesOnlyReferences(t *testing.T) {
	prompt := "(A private direct message to you.)\n\ns2u-sealed-message/v1:net-1:dm:abc:7\n\nTo read it, run `share2us secret get x`."
	got := openSealedRefs(context.Background(), prompt, func(_ context.Context, net, ch string, id int64) (string, error) {
		if net != "net-1" || ch != "dm:abc" || id != 7 {
			t.Fatalf("open(%q, %q, %d)", net, ch, id)
		}
		return "use eu-west-1", nil
	}, nil)
	if !strings.Contains(got, "use eu-west-1") || strings.Contains(got, SealedMessagePrefix) || !strings.HasPrefix(got, "(A private direct message") || !strings.HasSuffix(got, "secret get x`.") {
		t.Fatalf("opened prompt = %q", got)
	}
	// Can't open: a clear placeholder, never the raw reference.
	for _, open := range []OpenSealedMessageFunc{nil, func(context.Context, string, string, int64) (string, error) { return "", errors.New("no key") }} {
		got := openSealedRefs(context.Background(), prompt, open, nil)
		if !strings.Contains(got, SealedMessageUnopened) || strings.Contains(got, SealedMessagePrefix) {
			t.Fatalf("unopened prompt = %q", got)
		}
	}
	if p := "plain prompt"; openSealedRefs(context.Background(), p, nil, nil) != p {
		t.Fatal("a prompt without references changed")
	}
}

func TestDeliveryState(t *testing.T) {
	live := DiscoveredSession{SessionID: "s", Tool: "claude", Live: true}
	pane := &ZellijPane{}
	for name, c := range map[string]struct {
		b       Binding
		s       DiscoveredSession
		channel bool
		want    string
	}{
		"paused":          {Binding{Paused: true, Zellij: pane}, live, true, clicore.DeliveryPaused},
		"no window open":  {Binding{}, DiscoveredSession{Tool: "claude"}, false, clicore.DeliveryBackground},
		"s2u claude":      {Binding{}, live, true, clicore.DeliveryLive},
		"typing off":      {Binding{TypedDeliveryDisabled: true, Zellij: pane}, live, false, clicore.DeliveryHeldTypingOff},
		"no terminal":     {Binding{}, live, false, clicore.DeliveryHeldNoTerminal},
		"plain claude":    {Binding{Zellij: pane}, live, false, clicore.DeliveryHeldNotS2UClaude},
		"codex in zellij": {Binding{Zellij: pane}, DiscoveredSession{Tool: "codex", Live: true}, false, clicore.DeliveryLive},
	} {
		if got := deliveryState(c.b, c.s, c.channel); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
