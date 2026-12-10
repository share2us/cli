// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build !windows

package daemon

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

// The window control socket accepts "esc" and nothing else.
func TestWindowControlPressesEscapeOnly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	ln, sock, err := listenWindowControl()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan []byte, 4)
	go serveWindowControl(ln, func(b []byte) { got <- append([]byte(nil), b...) })

	if err := pressWindowEscape(context.Background(), "sess-1"); err == nil {
		t.Fatal("pressed Escape for a session with no recorded window")
	}
	t.Setenv(windowControlEnv, sock)
	RecordWindowControl("sess-1") // what the window's hook does
	if err := pressWindowEscape(context.Background(), "sess-1"); err != nil {
		t.Fatal(err)
	}
	if b := <-got; string(b) != "\x1b" {
		t.Fatalf("wrote %q, want ESC", b)
	}
	if fi, err := os.Stat(filepath.Dir(sock)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("control dir is not private: %v %v", fi.Mode(), err)
	}
}

// End to end: the tool runs in s2u's terminal, keys pass through, Escape arrives from the
// daemon side, and the exit code comes back.
func TestRunInWindowPassesThroughAndTakesEscape(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	master, slave, err := pty.Open() // stands in for the user's terminal
	if err != nil {
		t.Skip("no pty:", err)
	}
	defer master.Close()
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = slave, slave
	defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()

	// The child records its window socket like a hook would, reads the typed "a", drops a marker file so the test knows the
	// "a" has gone all the way through, then reads the Escape and prints both in hex. (The marker is what keeps the order
	// strict: the typed key and the daemon's Escape travel different paths, so sending them back to back raced.)
	cmd := exec.Command("sh", "-c", `printf %s "$S2U_WINDOW_CONTROL" > "$SOCKFILE"; stty raw -echo; a=$(dd bs=1 count=1 2>/dev/null | od -An -tx1 | tr -d ' \n'); : > "$SOCKFILE.first"; b=$(dd bs=1 count=1 2>/dev/null | od -An -tx1 | tr -d ' \n'); printf "GOT:%s%s\n" "$a" "$b"; exit 7`)
	sockFile := filepath.Join(t.TempDir(), "sock")
	cmd.Env = append(os.Environ(), "SOCKFILE="+sockFile)
	done := make(chan error, 1)
	go func() { done <- RunInWindow(cmd) }()

	var sock string
	for i := 0; i < 200 && sock == ""; i++ {
		if b, err := os.ReadFile(sockFile); err == nil && len(b) > 0 {
			sock = string(b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sock == "" {
		t.Fatal("the child never saw S2U_WINDOW_CONTROL")
	}
	time.Sleep(100 * time.Millisecond)                   // let the child reach raw mode
	if _, err := master.Write([]byte("a")); err != nil { // the user types
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ { // wait for the child to have READ the typed key, so the Escape cannot overtake it
		if _, err := os.Stat(sockFile + ".first"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(sockFile + ".first"); err != nil {
		t.Fatal("the typed key never reached the child")
	}
	t.Setenv(windowControlEnv, sock)
	RecordWindowControl("sess-2")
	if err := pressWindowEscape(context.Background(), "sess-2"); err != nil {
		t.Fatal(err)
	}
	out := make(chan string, 1)
	go func() {
		var sb strings.Builder
		buf := make([]byte, 256)
		for !strings.Contains(sb.String(), "\n") {
			n, err := master.Read(buf)
			sb.Write(buf[:n])
			if err != nil {
				break
			}
		}
		out <- sb.String()
	}()
	select {
	case s := <-out:
		if !strings.Contains(s, "GOT:611b") {
			t.Fatalf("child read %q, want the typed 'a' then ESC (611b)", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no output from the child")
	}
	select {
	case err := <-done:
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != 7 {
			t.Fatalf("exit = %v, want code 7", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunInWindow did not return")
	}
	go func() { _, _ = io.Copy(io.Discard, master) }()
}

// A cancelled hop in a window outside zellij is interrupted through the window's own socket,
// once its turn has started.
func TestCancelledHopOutsideZellijGetsEscapeThroughTheWindow(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	fastPolls(t)
	ln, sock, err := listenWindowControl()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan []byte, 4)
	go serveWindowControl(ln, func(b []byte) { got <- append([]byte(nil), b...) })
	t.Setenv(windowControlEnv, sock)
	RecordWindowControl("codex-1")
	if err := beginTypedGuard("codex-1", "req-w", os.Getpid(), true); err != nil {
		t.Fatal(err)
	}
	if !BindTypedPromptID("codex-1", "[Share2Us] from device laptop, request req-w: ...", "turn-1") {
		t.Fatal("bind")
	}
	rt().interruptTypedTurn(context.Background(), keyedDeps(), "codex-1", "req-w", "", "")
	select {
	case b := <-got:
		if string(b) != "\x1b" {
			t.Fatalf("wrote %q", b)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no Escape reached the window")
	}
}
