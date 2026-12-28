// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Window control: `s2u claude` / `s2u codex` run the tool inside a terminal they own and
// listen on a private socket that accepts exactly one command, "esc" (press Escape in the
// window). That is how a cancelled task is interrupted in a window that isn't in zellij.
// The socket's path reaches the window's hooks through this variable; a hook records it
// under the session id so the daemon can find it.
const windowControlEnv = "S2U_WINDOW_CONTROL"

func windowControlRecord(session string) (string, error) {
	if session == "" {
		return "", os.ErrInvalid
	}
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(session))
	return filepath.Join(base, "share2us", "agents", "windows", hex.EncodeToString(hash[:])+".sock-path"), nil
}

// RecordWindowControl is called by a window's hooks: it notes which control socket belongs
// to this session (nothing when the window wasn't started under s2u's terminal).
func RecordWindowControl(session string) {
	sock := os.Getenv(windowControlEnv)
	if sock == "" || session == "" {
		return
	}
	path, err := windowControlRecord(session)
	if err != nil {
		return
	}
	if cur, err := os.ReadFile(path); err == nil && string(cur) == sock {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		_ = os.WriteFile(path, []byte(sock), 0o600)
	}
}

func windowControlFor(session string) string {
	path, err := windowControlRecord(session)
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// pressWindowEscape asks the session's s2u-owned window to press Escape.
func pressWindowEscape(ctx context.Context, session string) error {
	sock := windowControlFor(session)
	if sock == "" {
		return os.ErrNotExist
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("esc\n")); err != nil {
		return err
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(reply) != "ok" {
		return fmt.Errorf("window control: %s", strings.TrimSpace(reply))
	}
	return nil
}

// pressEscape interrupts the session's window: through its zellij pane when known, else
// through the window's own control socket. It reports whether a key was sent.
func (rt *Runtime) pressEscape(ctx context.Context, session, zSession, zPane string) bool {
	if zSession != "" && zPane != "" {
		z := rt.paneDriver()
		if agentPaneLive(ctx, z, zSession, zPane) && z.Key(ctx, zSession, zPane, "Esc") == nil {
			return true
		}
	}
	return pressWindowEscape(ctx, session) == nil
}

// agentPaneLive checks the stored pane right before Esc is sent to it. zellij's send-keys exits 0 for a
// pane id that no longer exists (v0.46.1), so success proves nothing and the window's own control socket
// would never be tried; and on a held command pane Esc drops to a shell. Esc goes only to a live pane that
// runs the agent (Claude or Codex). It refuses only what the pane list shows: when the list cannot be read (zellij's 1 s action
// timeout under load) the Esc is sent as before, and the screen is not required to show a turn, because a
// missed interrupt is worse than an extra Esc.
func agentPaneLive(ctx context.Context, z zellijDriver, zSession, zPane string) bool {
	panes, err := z.Panes(ctx, zSession)
	if err != nil {
		return true
	}
	found := 0
	for _, p := range panes {
		if p.Plugin || p.paneID() != zPane {
			continue
		}
		// An empty command is zellij's own lookup timing out (100 ms): unknown, not "not Claude".
		if p.Exited || p.Held || (p.Command != "" && !isAgentPaneCommand(p.Command)) {
			return false
		}
		found++
	}
	return found == 1
}
