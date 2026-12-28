// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clicore "github.com/share2us/cli-core"
)

// paneZellij models a zellij session with Claude in pane 4 (idle) and, once the daemon opens it, the
// run's own pane (20). It records WHICH pane every input went to.
type paneZellij struct {
	*fakeZellij
	smu     sync.Mutex
	screens map[string]string // by pane id
	inputs  []string          // "paste:<pane>:<text>", "key:<pane>:<key>", "enter:<pane>"
	mutate  func([]zellijPaneInfo) []zellijPaneInfo
	failN   atomic.Int32 // the next N Panes calls fail (transient); a negative value fails them all
}

func (z *paneZellij) Dump(_ context.Context, _, pane string) (string, error) {
	z.smu.Lock()
	defer z.smu.Unlock()
	if pane == "4" {
		return claudeFixture("│ ❯  │"), nil
	}
	return z.screens[pane], nil
}

func (z *paneZellij) setScreen(pane, s string) { z.smu.Lock(); z.screens[pane] = s; z.smu.Unlock() }

func (z *paneZellij) Panes(_ context.Context, session string) ([]zellijPaneInfo, error) {
	if n := z.failN.Load(); n < 0 {
		return nil, errors.New("zellij unavailable")
	} else if n > 0 && z.failN.CompareAndSwap(n, n-1) {
		return nil, errors.New("zellij hiccup")
	}
	z.fakeZellij.mu.Lock()
	out := append([]zellijPaneInfo(nil), z.fakeZellij.panes[session]...)
	z.fakeZellij.mu.Unlock()
	z.smu.Lock()
	defer z.smu.Unlock()
	if z.mutate != nil {
		out = z.mutate(out)
	}
	return out, nil
}

func (z *paneZellij) record(s string) { z.smu.Lock(); z.inputs = append(z.inputs, s); z.smu.Unlock() }
func (z *paneZellij) Paste(_ context.Context, _, pane, text string) error {
	z.record("paste:" + pane + ":" + text)
	return nil
}
func (z *paneZellij) Enter(_ context.Context, _, pane string) error {
	z.record("enter:" + pane)
	return nil
}
func (z *paneZellij) Key(_ context.Context, _, pane, key string) error {
	z.record("key:" + pane + ":" + key)
	return nil
}
func (z *paneZellij) typedLog() []string {
	z.smu.Lock()
	defer z.smu.Unlock()
	return append([]string(nil), z.inputs...)
}
func (z *paneZellij) closedPanes() []string {
	z.fakeZellij.mu.Lock()
	defer z.fakeZellij.mu.Unlock()
	return append([]string(nil), z.fakeZellij.closed...)
}
func (z *paneZellij) madePanes() []fakeNewPane {
	z.fakeZellij.mu.Lock()
	defer z.fakeZellij.mu.Unlock()
	return append([]fakeNewPane(nil), z.fakeZellij.newPanes...)
}

// setForeground sets the pane's foreground command (the wrapper's trailing `sleep 3600` once it exits).
func (z *paneZellij) setMutate(f func([]zellijPaneInfo) []zellijPaneInfo) {
	z.smu.Lock()
	z.mutate = f
	z.smu.Unlock()
}

// terminalModeEnv is the owner-terminal harness with the approval set to run_mode=terminal.
func terminalModeEnv(t *testing.T) (*termEnv, *paneZellij) {
	t.Helper()
	e := termHarness(t)
	oa, og, ow := termOfferAfter, termExitGrace, runPaneWatch
	termOfferAfter, termExitGrace, runPaneWatch = time.Hour, 60*time.Millisecond, 2*time.Millisecond // offer must not wait
	t.Cleanup(func() { termOfferAfter, termExitGrace, runPaneWatch = oa, og, ow })
	pz := &paneZellij{fakeZellij: e.z.runZellij.fakeZellij, screens: map[string]string{"20": "[sudo] password for me: "}}
	e.rt.zellij = pz
	e.f.st.RunMode = clicore.RunModeTerminal
	e.rt.approvals().mu.Lock()
	e.rt.approvals().headless = map[string]string{"win-1": "req-9"} // so the sender's reports are observable
	e.rt.approvals().mu.Unlock()
	return e, pz
}

func finalReport(e *termEnv) string {
	for _, r := range e.f.reportsSnapshot() {
		if r[0] == "done" {
			return r[1]
		}
	}
	return ""
}

func TestTerminalModeHappyPathPromptTypedInNewPaneAndExitCloses(t *testing.T) {
	e, z := terminalModeEnv(t)
	e.start(t)
	b := e.open(t) // offered at once: termOfferAfter is an hour
	b.waitScreen("password for me")
	b.send(`{"t":"text","s":"hunter2"}`)
	b.send(`{"t":"key","k":"Enter"}`)
	eventually(t, "typed", func() bool { return len(z.typedLog()) >= 2 })
	for _, in := range z.typedLog() {
		if !strings.HasPrefix(in, "paste:20:") && !strings.HasPrefix(in, "enter:20") {
			t.Fatalf("input went somewhere else than the run's pane: %q", in)
		}
	}
	if got := z.typedLog(); got[0] != "paste:20:hunter2" || got[1] != "enter:20" {
		t.Fatalf("typed %v", got)
	}
	// The command exits: the wrapper prints its line and execs `sleep 3600`.
	z.setMutate(func(p []zellijPaneInfo) []zellijPaneInfo {
		for i := range p {
			if p[i].ID == 20 {
				p[i].Command = "sleep 3600"
			}
		}
		return p
	})
	z.setScreen("20", "[sudo] password for me: \n\n[exited 0]\n")
	b.waitScreen("[exited 0]") // the owner sees the result before the session closes
	b.waitClosed("finished")
	eventually(t, "pane closed", func() bool { return len(z.closedPanes()) == 1 })
	if got := z.closedPanes()[0]; got != "renamed/20" {
		t.Fatalf("closed %q", got)
	}
	eventually(t, "report", func() bool { return finalReport(e) != "" })
	rep := finalReport(e)
	if !strings.Contains(rep, "status 0") || strings.Contains(rep, "password") || strings.Contains(rep, "hunter2") {
		t.Fatalf("report %q: only the fact and exit code may be reported", rep)
	}
	made := z.madePanes()
	if len(made) != 1 || made[0].session != "renamed" || made[0].cwd == "" || made[0].argv[0] != "/bin/sh" ||
		made[0].argv[len(made[0].argv)-1] != "sudo true" || made[0].argv[2] != termWrapperScript ||
		!strings.HasPrefix(made[0].argv[3], termPaneMarkerPrefix) {
		t.Fatalf("pane made: %+v", made)
	}
	// Claude's window was never typed into: the inline path did not run.
	e.z.runZellij.fakeZellij.mu.Lock()
	pasted, entered := len(e.z.runZellij.fakeZellij.pasted), e.z.runZellij.fakeZellij.entered
	e.z.runZellij.fakeZellij.mu.Unlock()
	if pasted != 0 || entered != 0 {
		t.Fatalf("Claude's pane was typed into (%d pastes, %d enters)", pasted, entered)
	}
	quiet(t, e)
	if out := e.logs.String(); strings.Contains(out, "hunter2") || strings.Contains(out, "password for me") {
		t.Fatalf("log leaks content: %s", out)
	}
}

func TestTerminalModePaneSwappedReusedOrGoneClosesAndTypesNothing(t *testing.T) {
	cases := map[string]func([]zellijPaneInfo) []zellijPaneInfo{
		"another command now runs in that id": func(p []zellijPaneInfo) []zellijPaneInfo {
			for i := range p {
				if p[i].ID == 20 {
					p[i].TerminalCommand = "/bin/sh -c other"
				}
			}
			return p
		},
		"marker right but command different": func(p []zellijPaneInfo) []zellijPaneInfo {
			for i := range p {
				if p[i].ID == 20 {
					p[i].TerminalCommand = strings.ReplaceAll(p[i].TerminalCommand, "sudo true", "rm -rf x")
				}
			}
			return p
		},
		"gone": func(p []zellijPaneInfo) []zellijPaneInfo {
			var out []zellijPaneInfo
			for _, x := range p {
				if x.ID != 20 {
					out = append(out, x)
				}
			}
			return out
		},
		"now a plugin": func(p []zellijPaneInfo) []zellijPaneInfo {
			for i := range p {
				if p[i].ID == 20 {
					p[i].Plugin = true
				}
			}
			return p
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			e, z := terminalModeEnv(t)
			e.start(t)
			b := e.open(t)
			b.waitScreen("password")
			z.setMutate(mut)
			b.send(`{"t":"text","s":"secret"}`)
			b.send(`{"t":"key","k":"Enter"}`)
			b.waitClosed("pane_changed")
			time.Sleep(30 * time.Millisecond)
			if got := z.typedLog(); len(got) != 0 {
				t.Fatalf("typed into a pane that was no longer the run's: %v", got)
			}
			if got := z.closedPanes(); len(got) != 0 {
				t.Fatalf("closed a pane that could not be identified: %v", got)
			}
			quiet(t, e)
		})
	}
}

func TestTerminalModeNeverTargetsClaudesPane(t *testing.T) {
	// zellij answers the new-pane call with Claude's own pane id: nothing may be typed or closed there.
	e, z := terminalModeEnv(t)
	z.fakeZellij.newPaneForce = "4"
	e.start(t)
	eventually(t, "a report", func() bool {
		for _, r := range e.f.reportsSnapshot() {
			if strings.Contains(r[1], "could not be verified") {
				return true
			}
		}
		return false
	})
	waitIdle(t, e.rt)
	if got := z.typedLog(); len(got) != 0 {
		t.Fatalf("typed %v", got)
	}
	if got := z.closedPanes(); len(got) != 0 {
		t.Fatalf("closed %v", got)
	}
	e.f.mu.Lock()
	offers := len(e.f.offers)
	e.f.mu.Unlock()
	if offers != 0 {
		t.Fatal("a terminal was offered for Claude's pane")
	}
}

// Mutation guard: even a supervisor whose identity recheck wrongly says "fine" refuses to type into the
// Claude pane (the explicit pane != Claude pane assertion before every input).
func TestTerminalGuardRefusesClaudePaneEvenIfRecheckPasses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pane  resolvedZellijPane
		blank bool
		want  string
	}{
		{"claude pane", resolvedZellijPane{Session: "renamed", Pane: "4"}, false, "pane_changed"},
		{"empty pane id", resolvedZellijPane{Session: "renamed", Pane: ""}, false, "pane_changed"},
		{"own pane", resolvedZellijPane{Session: "renamed", Pane: "20"}, false, ""},
		{"same id other session", resolvedZellijPane{Session: "other", Pane: "4"}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &termSupervisor{terminalMode: true, forbidden: resolvedZellijPane{Session: "renamed", Pane: "4"},
				pane: tc.pane, enabled: func() bool { return true }, recheck: func(context.Context) error { return nil },
				z: &paneZellij{fakeZellij: &fakeZellij{}, screens: map[string]string{}}}
			ts := &termSession{sup: s}
			if got := ts.guardLocked(context.Background()); got != tc.want {
				t.Fatalf("guard = %q, want %q", got, tc.want)
			}
		})
	}
	// Once the command has exited nothing more is typed.
	s := &termSupervisor{terminalMode: true, forbidden: resolvedZellijPane{Session: "renamed", Pane: "4"},
		pane: resolvedZellijPane{Session: "renamed", Pane: "20"}, enabled: func() bool { return true },
		recheck: func(context.Context) error { return nil }, z: &paneZellij{fakeZellij: &fakeZellij{}, screens: map[string]string{}}}
	s.exitKnown.Store(true)
	if got := (&termSession{sup: s}).guardLocked(context.Background()); got != "finished" {
		t.Fatalf("guard after exit = %q", got)
	}
}

func TestTerminalModeOffMeansNotRunAndNothingTouched(t *testing.T) {
	e, z := terminalModeEnv(t)
	e.enabled.Store(false)
	e.start(t)
	eventually(t, "the not-run report", func() bool {
		for _, r := range e.f.reportsSnapshot() {
			if strings.Contains(r[1], "terminals are off on this machine") {
				return true
			}
		}
		return false
	})
	waitIdle(t, e.rt)
	if len(z.madePanes()) != 0 || len(z.typedLog()) != 0 {
		t.Fatalf("something ran: %v %v", z.madePanes(), z.typedLog())
	}
	e.z.runZellij.fakeZellij.mu.Lock()
	pasted, entered := len(e.z.runZellij.fakeZellij.pasted), e.z.runZellij.fakeZellij.entered
	e.z.runZellij.fakeZellij.mu.Unlock()
	if pasted != 0 || entered != 0 {
		t.Fatal("fell back to typing into Claude when terminals were off")
	}
}

func TestTerminalModeExitLineMustBeLastAndFromTheWrapper(t *testing.T) {
	for screen, want := range map[string]bool{
		"out\n[exited 0]\n\n":         true,
		"\x1b[m[exited 130]":          true,
		"[exited 0]\nstill going":     false,
		"progress [exited 0] done":    false,
		"":                            false,
		"[exited 1000]":               false,
		"[exited -1]":                 false,
		"x\n  [exited 2]  \n  \n\n\n": true,
	} {
		if _, ok := terminalExitCode(screen); ok != want {
			t.Errorf("terminalExitCode(%q) ok=%v, want %v", screen, ok, want)
		}
	}
	// A command that only PRINTS the line while it still runs (foreground is not the wrapper's sleep)
	// does not finish the run.
	e, z := terminalModeEnv(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	z.setScreen("20", "[exited 0]\n")
	time.Sleep(200 * time.Millisecond)
	if r := e.f.closeReasons(); len(r) != 0 {
		t.Fatalf("a printed exit line ended the run: %v", r)
	}
	if got := finalReport(e); got != "" {
		t.Fatalf("report %q", got)
	}
	quiet(t, e)
}

func TestTerminalModeOwnerCloseClosesThePane(t *testing.T) {
	e, z := terminalModeEnv(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password")
	b.send(`{"t":"close"}`)
	eventually(t, "pane closed", func() bool { return len(z.closedPanes()) == 1 })
	eventually(t, "report", func() bool { return finalReport(e) != "" })
	if r := finalReport(e); !strings.Contains(r, "closed it before it finished") || strings.Contains(r, "password") {
		t.Fatalf("report %q", r)
	}
	quiet(t, e)
}

func TestRunModeDefaultsToInlineAndUnknownFailsToInline(t *testing.T) {
	for _, mode := range []string{"", "inline", "bogus", "TERMINAL"} {
		runtime, _, z := runHarness(t, "", clicore.ApprovalState{ID: "r-1", Kind: "run", Status: "approved", RunMode: mode})
		pz := &paneZellij{fakeZellij: z.fakeZellij, screens: map[string]string{}}
		_ = pz
		suggest(t, runtime, "echo hi")
		waitIdle(t, runtime)
		if len(z.pasted) != 1 || z.pasted[0] != "! echo hi" {
			t.Fatalf("mode %q typed %v", mode, z.pasted)
		}
		if len(z.newPanes) != 0 {
			t.Fatalf("mode %q opened a pane", mode)
		}
	}
}

// The inline run's typed guard is released right after Enter, not when the screen goes idle.
func TestInlineRunReleasesTheTypedGuardRightAfterEnter(t *testing.T) {
	runtime, _, z := runHarness(t, "", clicore.ApprovalState{ID: "r-1", Kind: "run", Status: "approved"})
	runScreenMax = 2 * time.Second
	z.after = "● still running something long\n"
	suggest(t, runtime, "sleep 99")
	eventually(t, "enter pressed", func() bool { return z.enters() > 0 })
	time.Sleep(20 * time.Millisecond)
	if runtime.holding.Load() == 0 {
		t.Fatal("test is not exercising the in-progress window")
	}
	if got := TypedGuardRequest("win-1"); got != "" {
		t.Fatalf("typed guard %q is still held while the command runs", got)
	}
	runtime.life = nil
	waitIdle(t, runtime)
}

// watchTerminalPane: one failed verify is transient (the watch goes on and sees the exit), two in a row
// mean the pane is lost.
func TestWatchTerminalPaneToleratesOneFailedVerifyButNotTwo(t *testing.T) {
	old := runPaneWatch
	runPaneWatch = time.Millisecond
	t.Cleanup(func() { runPaneWatch = old })
	pane := resolvedZellijPane{Session: "s", Pane: "20"}
	for _, tc := range []struct {
		name   string
		fails  int
		exited bool
	}{{"one failure", 1, true}, {"two failures", 2, false}} {
		t.Run(tc.name, func(t *testing.T) {
			z := &paneZellij{fakeZellij: &fakeZellij{}, screens: map[string]string{"20": "out\n[exited 0]\n"}}
			calls := 0
			verify := func(context.Context) (zellijPaneInfo, error) {
				calls++
				if calls <= tc.fails {
					return zellijPaneInfo{}, errPaneListFailed
				}
				return zellijPaneInfo{Command: "sleep 3600"}, nil
			}
			rt := &Runtime{}
			oldg := termExitGrace
			termExitGrace = time.Millisecond
			t.Cleanup(func() { termExitGrace = oldg })
			code, exited := rt.watchTerminalPane(context.Background(), z, pane, verify, nil)
			if exited != tc.exited || (exited && code != 0) {
				t.Fatalf("code=%d exited=%v, want exited=%v", code, exited, tc.exited)
			}
		})
	}
}

// When the pane list stays unreadable the session closes as pane_changed, and the daemon still closes
// the pane it created (by its known id) instead of leaking it.
func TestTerminalModePaneListDownStillClosesTheCreatedPane(t *testing.T) {
	old := closePaneRetryGap
	closePaneRetryGap = time.Millisecond
	t.Cleanup(func() { closePaneRetryGap = old })
	e, z := terminalModeEnv(t)
	e.start(t)
	b := e.open(t)
	b.waitScreen("password for me")
	z.failN.Store(-1)
	b.waitClosed("pane_changed")
	eventually(t, "pane closed", func() bool { return len(z.closedPanes()) >= 1 })
	if got := z.closedPanes()[0]; got != "renamed/20" {
		t.Fatalf("closed %q", got)
	}
	quiet(t, e)
}

// A pane of ours that zellij holds after the command ended (exited, or held with exited still false on its first
// run) is never typed into, and it is closed: Enter there would run the approved command again.
func TestTerminalModeExitedOrHeldPaneIsClosedNotTyped(t *testing.T) {
	for name, mark := range map[string]func(*zellijPaneInfo){
		"exited": func(p *zellijPaneInfo) { p.Exited = true },
		"held":   func(p *zellijPaneInfo) { p.Held = true },
	} {
		t.Run(name, func(t *testing.T) {
			e, z := terminalModeEnv(t)
			e.start(t)
			b := e.open(t)
			b.waitScreen("password")
			z.setMutate(func(p []zellijPaneInfo) []zellijPaneInfo {
				for i := range p {
					if p[i].ID == 20 {
						mark(&p[i])
					}
				}
				return p
			})
			b.send(`{"t":"text","s":"secret"}`)
			b.send(`{"t":"key","k":"Enter"}`)
			b.waitClosed("pane_changed")
			eventually(t, "pane closed", func() bool { return len(z.closedPanes()) == 1 })
			if got := z.typedLog(); len(got) != 0 {
				t.Fatalf("typed into a pane whose command had ended: %v", got)
			}
			if got := z.closedPanes()[0]; got != "renamed/20" {
				t.Fatalf("closed %q", got)
			}
			quiet(t, e)
		})
	}
}

// The run's pane opens in the Claude pane's own tab (zellij's stable tab id) without taking focus, not in
// whatever tab the owner happens to be looking at. Older zellij (no tab_id) keeps the plain placement.
func TestTerminalModeRunPaneOpensInClaudesTab(t *testing.T) {
	for name, tc := range map[string]struct {
		tab  *int
		want int
	}{"claude's tab": {tab: func() *int { v := 3; return &v }(), want: 3}, "older zellij": {want: -1}} {
		t.Run(name, func(t *testing.T) {
			e, z := terminalModeEnv(t)
			z.fakeZellij.mu.Lock()
			for i := range z.fakeZellij.panes["renamed"] {
				z.fakeZellij.panes["renamed"][i].TabID = tc.tab
			}
			z.fakeZellij.mu.Unlock()
			e.start(t)
			e.open(t)
			eventually(t, "new pane", func() bool {
				z.fakeZellij.mu.Lock()
				defer z.fakeZellij.mu.Unlock()
				return len(z.fakeZellij.newPanes) == 1
			})
			z.fakeZellij.mu.Lock()
			got := z.fakeZellij.newPanes[0].tabID
			z.fakeZellij.mu.Unlock()
			if got != tc.want {
				t.Fatalf("run pane tab = %d, want %d", got, tc.want)
			}
		})
	}
}
