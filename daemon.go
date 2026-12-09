// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli/internal/daemon"
)

// daemon is the sub-dispatcher for the optional background service (ADR-035).
// `run` is the long-lived process the service manager invokes; the rest are thin
// wrappers over the platform service manager, with `status`/`stop` also reaching
// a hand-started `run` over the control socket.
func (a app) daemon(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return a.daemonUsage()
	}
	switch args[0] {
	case "run":
		return a.daemonRun(ctx, args[1:])
	case "status":
		return a.daemonStatus()
	case "start":
		if err := daemon.ServiceStart(); err != nil {
			return a.fail("daemon start", err)
		}
		fmt.Fprintln(a.stdout, "Started.")
		return 0
	case "stop":
		return a.daemonStop()
	case "restart":
		return a.daemonRestart()
	case "install":
		return a.daemonInstall(args[1:])
	case "uninstall":
		if err := daemon.ServiceUninstall(a.stdout); err != nil {
			return a.fail("daemon uninstall", err)
		}
		return 0
	case "logs":
		if err := daemon.ServiceLogs(hasFlag(args[1:], "-f", "--follow")); err != nil {
			return a.fail("daemon logs", err)
		}
		return 0
	default:
		return a.daemonUsage()
	}
}

func (a app) daemonUsage() int {
	fmt.Fprintf(a.stderr, "usage: %s daemon <run|status|start|stop|restart|install|uninstall|logs>\n", commandName)
	fmt.Fprintf(a.stderr, "  run [--dest DIR] [--no-lan] [--no-notify] [--no-warn-tab] [--no-agent-bridge] [--no-auto-rotate] [--agent-strict]  run the receiver\n")
	fmt.Fprintf(a.stderr, "                                               (the agent bridge is on by default and stays idle\n")
	fmt.Fprintf(a.stderr, "                                                until a session is bound)\n")
	fmt.Fprintf(a.stderr, "  install [--dest DIR]                         install + start the per-user service\n")
	fmt.Fprintf(a.stderr, "                                               (asks where files land and whether to save\n")
	fmt.Fprintf(a.stderr, "                                                them automatically, since the service can't)\n")
	fmt.Fprintf(a.stderr, "  status | stop | start | restart | logs [-f] | uninstall\n")
	return 2
}

// daemonRun is the resident process. It composes the existing receive/trust/
// update helpers and hands them to the daemon runtime, installing a
// SIGTERM/SIGINT-cancelled context (the CLI otherwise never cancels ctx).
func (a app) daemonRun(ctx context.Context, args []string) int {
	opts, err := parseDaemonRunArgs(args)
	if err != nil {
		fmt.Fprintln(a.stderr, err)
		return 2
	}

	cfg, _ := clicore.LoadConfig()
	settings := cfg.DaemonSettings()
	destDir := opts.dest
	if destDir == "" {
		destDir = settings.DestDir
	}

	// Agent-file pushes are also admitted from another device on this same account
	// (not only ADR-034 trusted devices). The set is empty until the first refresh
	// below, so this is inert until the daemon has pulled the account's devices.
	ownDevices := newOwnAccountDevices()

	runOpts := daemon.Options{
		DestDir:            destDir,
		LANDiscoverable:    settings.LANDiscoverable && !opts.noLAN,
		Notify:             settings.Notify && !opts.noNotify,
		WarnTab:            !opts.noWarnTab,
		ApprovalPolicy:     settings.ApprovalPolicy,
		IsTrustedSender:    trustedSender,
		IsOwnAccountDevice: ownDevices.contains,
	}

	// The daemon runs LAN receive with no account — the LAN listener needs no
	// login (ADR-028 offline mode). Account-inbox receive additionally needs the
	// device key, which a PAT cannot provide (ADR-035). So: if we can log in and
	// get a device key, run the inbox too; otherwise fall back to LAN-only with a
	// note. Only refuse to start when there is genuinely nothing to do.
	client, credential, ok := a.authClient()
	switch {
	case !ok:
		fmt.Fprintf(a.stderr, "note: not logged in; running LAN receive only (run `%s login` to also receive account shares)\n", commandName)
	default:
		deviceCred, keyErr := ensureDeviceKey(ctx, client, credential)
		if keyErr == nil {
			runOpts.RunInbox = true
			credential = deviceCred
		} else {
			fmt.Fprintf(a.stderr, "note: account-inbox receive is off (%v)\n", keyErr)
		}
	}
	if !runOpts.RunInbox && !runOpts.LANDiscoverable {
		fmt.Fprintln(a.stderr, "nothing to do: account-inbox receive is unavailable (login needed) and LAN is disabled")
		return 4
	}

	logw := daemon.LogWriter(a.stderr)
	logf := func(format string, args ...any) {
		fmt.Fprintf(logw, format+"\n", args...)
	}
	deps := daemon.Deps{
		ReceiveOnce: func(c context.Context, dir string) (int, error) {
			// The daemon's destination is always the configured FOLDER, never a
			// single file the user named (§AG two-node run, 2026-09-10).
			return receiveInboxOnce(c, client, credential, dir, true, a.stdout)
		},
		RefreshTrust: a.refreshTrustList,
		RefreshOwnDevices: func(c context.Context) {
			bindings, err := daemon.LoadBindings()
			if err == nil && len(bindings) > 0 {
				ownDevices.refresh(c, client)
			}
		},
		CheckUpdate:       a.daemonUpdateCheck,
		Cleanup:           func(c context.Context) error { return cleanupStaging(destDir) },
		SyncSecureKeys:    a.daemonSyncSecureKeys(settings.AutoRotateKeys && !opts.noAutoRotate, logf),
		SealTaskReply:     a.sealTaskReply,
		OpenTaskReply:     a.openTaskReply,
		OpenSealedMessage: a.openSealedMessage,
		Logf:              logf,
	}

	// Agent-session bridge (ADR-036): register this machine's coding-agent sessions
	// and receive relayed inject requests. Needs the authenticated device client.
	// ON by default (owner, 2026-09-27): it makes no network calls until a session
	// is bound, so a machine with no agents pays nothing. --no-agent-bridge opts
	// out; --agent-bridge is still accepted. Setup problems are reported only when
	// someone actually uses agents here (a binding exists, or they asked for it).
	bindings, _ := daemon.LoadBindings()
	wantsBridge := opts.agentBridge || len(bindings) > 0
	if !opts.noAgentBridge {
		hasDeviceKey := credential.DevicePublicKey != "" && credential.DevicePrivateKey != ""
		switch {
		case client == nil:
			if wantsBridge {
				fmt.Fprintln(a.stderr, "note: the agent bridge needs an interactive login; it is off")
			}
		case !hasDeviceKey:
			if !wantsBridge {
				break
			}
			// A session from before device keys existed. Prompts are sealed to
			// the device key; with none, nothing can be verified, so the bridge
			// stays off rather than running plaintext from the server (§AJ #8).
			fmt.Fprintf(a.stderr, "note: this device has no encryption key, so the agent bridge is off; run `%s login` again to create one\n", commandName)
		default:
			runOpts.AgentBridge = true
			deps.AgentClient = client
			deps.DeviceSessionID = credential.DeviceSessionID
			// Receiver-side verification (ADR-041 §5). If the pin store cannot be
			// opened the daemon refuses every hop rather than running unverified ones.
			if pins, perr := daemon.NewSenderPins(); perr == nil {
				deps.SenderPins = pins
			} else {
				fmt.Fprintf(a.stderr, "note: cannot open the sender pin store, so incoming prompts will be refused: %v\n", perr)
			}
			// Register this device's signing key so the hops it SENDS are signed.
			if wantsBridge {
				if _, kerr := ensureSigningKey(context.Background(), client, credential); kerr != nil {
					fmt.Fprintf(a.stderr, "note: this device's hops will go unsigned: %v\n", kerr)
				}
			}
			deps.AgentRunners = []daemon.AgentRunner{
				daemon.ClaudeRunner{Strict: opts.agentStrict},
				daemon.CodexRunner{Strict: opts.agentStrict},
				daemon.GeminiRunner{Strict: opts.agentStrict},
			}
			// E2E: unseal injected prompts with this device's key (ADR-036 P4).
			{
				pub, priv := credential.DevicePublicKey, credential.DevicePrivateKey
				deps.Unseal = func(sealed string) (string, error) {
					b, err := clicore.OpenSealedForDevice(sealed, pub, priv)
					if err != nil {
						return "", err
					}
					return string(b), nil
				}
				deps.OpenContentKey = func(sealed string) ([]byte, error) {
					return clicore.OpenSealedContentKey(sealed, pub, priv)
				}
				cl := client
				deps.DownloadContent = func(c context.Context, id string) ([]byte, error) {
					var buf bytes.Buffer
					if err := cl.AgentDownloadContent(c, id, &buf); err != nil {
						return nil, err
					}
					return buf.Bytes(), nil
				}
			}
		}
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := daemon.Run(ctx, runOpts, deps); err != nil {
		if errors.Is(err, daemonctl.ErrAlreadyRunning) {
			fmt.Fprintln(a.stderr, "a share2us daemon is already running for this user")
			return 1
		}
		return a.fail("daemon run", err)
	}
	return 0
}

func (a app) daemonStatus() int {
	resp, ok := daemonctl.Query("status")
	if !ok || !resp.OK {
		fmt.Fprintln(a.stdout, "not running")
		return 3
	}
	fmt.Fprintf(a.stdout, "running (pid %d, %s)\n", resp.PID, resp.Version)
	if cur := clicore.FullVersion(); cur != "dev" && resp.Version != "" && resp.Version != cur {
		fmt.Fprintf(a.stdout, "  note: this program is %s but the service is still running %s; run `%s daemon restart` (or `%s update`)\n", cur, resp.Version, commandName, commandName)
	}
	fmt.Fprintf(a.stdout, "  inbox receive: %s\n", onOff(resp.OwnsInbox))
	fmt.Fprintf(a.stdout, "  LAN receiver:  %s\n", onOff(resp.OwnsLAN))
	if daemon.LingerSupported() {
		fmt.Fprintf(a.stdout, "  keeps running after logout: %s\n", yesNo(daemon.LingerEnabled()))
	}
	if list, err := daemon.LoadBindings(); err == nil && len(list) > 0 {
		fmt.Fprintf(a.stdout, "  agent bridge:  on (%d bound session(s))\n", len(list))
	} else {
		fmt.Fprintf(a.stdout, "  agent bridge:  idle (no bound sessions)\n")
	}
	if resp.Since != "" {
		fmt.Fprintf(a.stdout, "  since:         %s\n", resp.Since)
	}
	return 0
}

func (a app) daemonStop() int {
	// Prefer the control socket so a hand-started `run` also stops; fall back to
	// the service manager for an installed unit.
	if resp, ok := daemonctl.Query("stop"); ok && resp.OK {
		fmt.Fprintln(a.stdout, "Stopped.")
		return 0
	}
	if err := daemon.ServiceStop(); err != nil {
		fmt.Fprintln(a.stdout, "not running")
		return 3
	}
	fmt.Fprintln(a.stdout, "Stopped.")
	return 0
}

// daemonRestart picks up a new build after an update: stop whatever runs (service or
// hand-started), then start it again the way `agent bind` would.
func (a app) daemonRestart() int {
	if code := a.daemonStop(); code != 0 && code != 3 {
		return code
	}
	deadline := time.Now().Add(5 * time.Second)
	for daemonRunning() && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	if _, err := a.ensureDaemon(); err != nil {
		return a.fail("daemon restart", err)
	}
	if resp, ok := daemonctl.Query("status"); ok && resp.OK {
		fmt.Fprintf(a.stdout, "Running (pid %d, %s).\n", resp.PID, resp.Version)
	}
	return 0
}

func (a app) daemonInstall(args []string) int {
	opts, err := parseDaemonRunArgs(args)
	if err != nil {
		fmt.Fprintln(a.stderr, err)
		return 2
	}
	if !daemon.ServiceSupported() {
		fmt.Fprintln(a.stderr, daemon.ErrServiceUnsupported)
		return 1
	}
	exe, err := a.currentExecutable()
	if err != nil {
		return a.fail("resolve executable", err)
	}
	dest := opts.dest
	if dest != "" {
		if abs, err := filepath.Abs(dest); err == nil {
			dest = abs
		}
	}
	// The daemon is HEADLESS, so it can never put the first-arrival question to
	// anybody (§AG D2). Install is the one moment in its life when a human is
	// definitely present, so it is asked here and the answer is stored -- the
	// service then starts with a decided setting instead of silently holding
	// files, or silently writing them, forever.
	a.askReceiveSettingsForDaemon(dest)
	if err := daemon.ServiceInstall(exe, dest, a.stdout); err != nil {
		return a.fail("daemon install", err)
	}
	return 0
}

// askReceiveSettingsForDaemon puts the receive questions to the person running
// `daemon install`, and records the answers so the resident service never has to
// ask. Silent when there is no terminal (an unattended install) or when the
// questions are already answered: an install script must not hang on a prompt,
// and re-asking somebody who has already chosen is noise.
//
// A --dest on the command line answers the folder question by itself.
func (a app) askReceiveSettingsForDaemon(dest string) {
	if !a.inputIsTTY() {
		return
	}
	config, err := clicore.LoadConfig()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return // config trouble is reported by the install itself; don't double up
	}
	settings := config.ReceiveSettings()
	reader := bufio.NewReader(a.input())

	if !settings.AutoAnswered {
		fmt.Fprintf(a.stderr, "Download files sent to this device automatically? [y/N] ")
		line, _ := reader.ReadString('\n')
		auto := isAffirmative(line)
		if err := clicore.SetReceiveAuto(auto); err != nil {
			fmt.Fprintf(a.stderr, "warning: could not save that answer: %v\n", err)
		} else if !auto {
			fmt.Fprintf(a.stderr, "Files will wait until you run `%s receive`.\n", commandName)
		}
	}

	// Only worth asking once we know files will actually be written somewhere.
	if dest != "" {
		return
	}
	if config, err = clicore.LoadConfig(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	settings = config.ReceiveSettings()
	if !settings.Auto {
		return
	}
	fmt.Fprintf(a.stderr, "Receive folder [%s]: ", settings.Dir)
	line, _ := reader.ReadString('\n')
	if chosen := strings.TrimSpace(line); chosen != "" {
		if err := clicore.SetReceiveDir(chosen); err != nil {
			fmt.Fprintf(a.stderr, "warning: could not save that folder: %v\n", err)
		}
	}
}

// isAffirmative reads a [y/N] answer. Anything that is not clearly a yes is a
// no: this gates whether files land on disk without anyone watching.
func isAffirmative(line string) bool {
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

// daemonUpdateCheck reports whether a newer build exists, with the right upgrade
// line for a managed install. It shares the 24h update-check cache with the
// interactive path so the two never double-check.
func (a app) daemonUpdateCheck(ctx context.Context) (bool, string) {
	cache, err := clicore.LoadUpdateCheckCache()
	if err == nil && !cache.LastCheckedAt.IsZero() && time.Since(cache.LastCheckedAt) < updateCheckInterval {
		return false, ""
	}
	apiBase, _, err := resolveAPIBase()
	if err != nil {
		return false, ""
	}
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	info, err := clicore.NewClient(apiBase, "").CheckUpdateChannel(checkCtx, clicore.FullVersion(), runtime.GOOS, runtime.GOARCH, a.updateChannelFor(""))
	if err != nil {
		return false, ""
	}
	_ = clicore.SaveUpdateCheckCache(clicore.UpdateCheckCache{LastCheckedAt: time.Now().UTC(), LatestVersion: info.LatestVersion})
	if !info.UpdateAvailable || strings.TrimSpace(info.LatestVersion) == "" {
		return false, ""
	}
	how := commandName + " update"
	if m, ok := managedInstall(); ok {
		how = m.upgradeCommand
	}
	return true, fmt.Sprintf("%s %s is available. Run: %s", commandName, info.LatestVersion, how)
}

type daemonRunOpts struct {
	dest          string
	noLAN         bool
	noNotify      bool
	noWarnTab     bool
	agentBridge   bool
	noAgentBridge bool
	noAutoRotate  bool
	agentStrict   bool
}

func parseDaemonRunArgs(args []string) (daemonRunOpts, error) {
	var o daemonRunOpts
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--dest" || arg == "-o":
			if i+1 >= len(args) {
				return o, errors.New("--dest needs a directory")
			}
			i++
			o.dest = args[i]
		case strings.HasPrefix(arg, "--dest="):
			o.dest = strings.TrimPrefix(arg, "--dest=")
		case arg == "--no-lan":
			o.noLAN = true
		case arg == "--no-notify":
			o.noNotify = true
		case arg == "--no-warn-tab":
			o.noWarnTab = true
		case arg == "--agent-bridge":
			o.agentBridge = true
		case arg == "--no-agent-bridge":
			o.noAgentBridge = true
		case arg == "--no-auto-rotate":
			o.noAutoRotate = true
		case arg == "--agent-strict":
			o.agentStrict = true
		case arg == "--foreground":
			// accepted and ignored: `run` is always foreground; the service
			// manager backgrounds it.
		default:
			return o, fmt.Errorf("unknown flag %q", arg)
		}
	}
	return o, nil
}

// cleanupStaging removes stale decrypt-staging temp files (".<name>.tmp-*", left
// by an interrupted inbox receive) older than 24h under destDir and the cache
// objects dir. Name- and age-gated so it never touches a user's own files.
func cleanupStaging(destDir string) error {
	dirs := []string{}
	if destDir != "" {
		dirs = append(dirs, destDir)
	}
	if obj, err := clicore.CacheObjectsDir(); err == nil {
		dirs = append(dirs, obj)
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, ".") || !strings.Contains(name, ".tmp-") {
				continue
			}
			info, err := e.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	return nil
}

func hasFlag(args []string, names ...string) bool {
	for _, a := range args {
		for _, n := range names {
			if a == n {
				return true
			}
		}
	}
	return false
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
