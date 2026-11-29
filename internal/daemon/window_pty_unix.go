// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build !windows

package daemon

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/term"
)

// RunInWindow runs an agent tool in a terminal s2u owns: your keys and its screen pass
// through unchanged, and the window can be told to press Escape (window control). Without a
// real terminal, or with S2U_NO_PTY=1, it simply runs the tool.
func RunInWindow(cmd *exec.Cmd) error {
	stdin, stdout := os.Stdin, os.Stdout
	in := int(stdin.Fd())
	if os.Getenv("S2U_NO_PTY") == "1" || !term.IsTerminal(in) || !term.IsTerminal(int(stdout.Fd())) {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, os.Stderr
		return cmd.Run()
	}
	ln, sock, err := listenWindowControl()
	if err == nil {
		defer func() { _ = ln.Close(); _ = os.Remove(sock) }()
		cmd.Env = append(cmdEnv(cmd), windowControlEnv+"="+sock)
	}
	ptmx, err := pty.Start(cmd)
	if err != nil {
		return err
	}
	defer ptmx.Close()
	var wmu sync.Mutex // keystrokes and control writes never interleave mid-sequence
	write := func(b []byte) { wmu.Lock(); _, _ = ptmx.Write(b); wmu.Unlock() }

	resize := make(chan os.Signal, 1)
	signal.Notify(resize, syscall.SIGWINCH)
	done := make(chan struct{})
	var resizing sync.WaitGroup
	// Runs before ptmx.Close (deferred earlier): the resize goroutine must be gone first.
	defer func() { signal.Stop(resize); close(done); resizing.Wait() }()
	resizing.Add(1)
	go func() {
		defer resizing.Done()
		for {
			select {
			case <-done:
				return
			case <-resize:
				_ = pty.InheritSize(stdin, ptmx)
			}
		}
	}()
	resize <- syscall.SIGWINCH
	// Asked to quit (terminal closed, kill): pass it to the tool and let it exit, so the
	// deferred restore puts the terminal back in its normal mode.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(quit)
	go func() {
		select {
		case sig := <-quit:
			if cmd.Process != nil {
				_ = cmd.Process.Signal(sig)
			}
		case <-done:
		}
	}()

	if old, err := term.MakeRaw(in); err == nil {
		defer func() { _ = term.Restore(in, old) }()
	}
	if ln != nil {
		go serveWindowControl(ln, write)
	}
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := stdin.Read(buf)
			if n > 0 {
				write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	_, _ = io.Copy(stdout, ptmx) // ends when the tool exits (EIO on the pty)
	return cmd.Wait()
}

func cmdEnv(cmd *exec.Cmd) []string {
	if cmd.Env != nil {
		return cmd.Env
	}
	return os.Environ()
}

// listenWindowControl opens the window's socket in a private per-user directory.
func listenWindowControl() (net.Listener, string, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = os.TempDir()
	}
	name := fmt.Sprintf("s2u-windows-%d", os.Getuid())
	dir := filepath.Join(base, name)
	// A Unix socket path must stay under ~104 bytes (macOS temp folders are long).
	if len(filepath.Join(dir, "w0000000.sock")) > 100 {
		dir = filepath.Join("/tmp", name)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	// The directory must be ours and private: anyone who can reach the socket can press Escape.
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 || !ownedByMe(fi) {
		return nil, "", errors.New("window control directory is not private")
	}
	sock := filepath.Join(dir, fmt.Sprintf("w%d.sock", os.Getpid()))
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, "", err
	}
	_ = os.Chmod(sock, 0o600)
	return ln, sock, nil
}

func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// serveWindowControl accepts one command per connection: "esc" presses Escape. Nothing
// else is accepted, so the socket can't be used to type into the agent.
func serveWindowControl(ln net.Listener, write func([]byte)) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			line, err := bufio.NewReader(io.LimitReader(c, 64)).ReadString('\n')
			if err != nil && line == "" {
				return
			}
			if strings.TrimSpace(line) == "esc" {
				write([]byte{0x1b})
				_, _ = c.Write([]byte("ok\n"))
				return
			}
			_, _ = c.Write([]byte("unknown command\n"))
		}(conn)
	}
}
