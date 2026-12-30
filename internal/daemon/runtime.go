// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	clicore "github.com/share2us/cli-core"
	"github.com/share2us/cli-core/daemonctl"
	"github.com/share2us/cli-core/lanid"
	"github.com/share2us/cli-core/lanshare"
)

// defaultInboxInterval matches the CLI's `receive --watch` cadence.
const defaultInboxInterval = 5 * time.Second

// Scheduler intervals for the maintenance jobs. Coarse on purpose: none of these
// is latency-sensitive.
const (
	trustRefreshEvery = 24 * time.Hour
	// Own-account devices change far more often than the ADR-034 trust list (a new
	// login adds one), and a sender is only recognized for direct LAN once it is
	// cached, so this refreshes on a shorter cadence. A restart refreshes at once.
	ownDevicesRefreshEvery = time.Hour
	// Secure ShareNet bookkeeping: hand the key to members who joined, rotate after one
	// left. Members wait at most this long when no other member's device is online.
	secureKeysSyncEvery = 5 * time.Minute
	guardSweepEvery     = 30 * time.Second
	updateCheckEvery    = 6 * time.Hour
	cleanupEvery        = 6 * time.Hour
	schedulerTick       = 30 * time.Second
	jobTimeout          = 60 * time.Second
)

// Options configures a daemon run. Zero values fall back to sensible defaults.
type Options struct {
	DestDir         string // where received files land ("" = lanshare/receiveInboxOnce default)
	LANDiscoverable bool   // run the background LAN receiver
	RunInbox        bool   // run the account-inbox poll (false under a PAT)
	Notify          bool   // post desktop notifications
	WarnTab         bool   // open a loud zellij tab when a bound pane can't be located for a waiting prompt
	Instance        string // mDNS advertised name ("" = hostname)
	Bind            string // LAN bind address ("" = all interfaces)
	Port            int    // LAN port (0 = auto)
	// IsTrustedSender reports whether a verified LAN sender key is a trusted
	// device (ADR-034). Replaces the old trust-by-IP, which a LAN attacker could
	// claim by taking the address (todo W-M5).
	IsTrustedSender func(senderKey []byte) bool
	// IsOwnAccountDevice reports whether a verified LAN sender key belongs to
	// another device on THIS account. The agent-file receiver admits such a
	// sender without a separate ADR-034 pairing (see acceptAgentFilePush); the
	// ordinary file receiver does not use it.
	IsOwnAccountDevice func(senderKey []byte) bool
	InboxInterval      time.Duration // inbox poll cadence (0 = default 5s)
	ApprovalPolicy     string        // LAN approval policy (clicore.ApprovalPolicy*)
	AgentBridge        bool          // ADR-036: register sessions + receive inject requests
}

// Deps are the behaviours the daemon composes, injected from package main so this
// package stays free of the CLI's app god-struct and is unit-testable.
type Deps struct {
	// ReceiveOnce runs one account-inbox poll, saving new files to destDir, and
	// returns how many arrived. Wraps receiveInboxOnce.
	ReceiveOnce func(ctx context.Context, destDir string) (int, error)
	// RefreshTrust refreshes the server-signed LAN trust cache (best-effort).
	RefreshTrust func(ctx context.Context)
	// RefreshOwnDevices refreshes the cache of this account's own device LAN
	// fingerprints, used by IsOwnAccountDevice (best-effort). nil = not refreshed.
	RefreshOwnDevices func(ctx context.Context)
	// CheckUpdate returns whether a newer build exists plus a human upgrade line.
	CheckUpdate func(ctx context.Context) (available bool, message string)
	// Cleanup removes stale temp/staging files (best-effort).
	Cleanup func(ctx context.Context) error
	// SyncSecureKeys does the Secure ShareNet key work this device can (ADR-051):
	// hand the current key to waiting members and rotate where a member left. notify posts
	// a desktop notification (a no-op when notifications are off). nil = off.
	SyncSecureKeys func(ctx context.Context, notify func(title, message string)) error
	// SealTaskReply seals a reply to a task sent in projectID when its sharenet is Secure
	// (secure=false: send it as is). OpenTaskReply opens a sealed reply this device can read,
	// else returns a placeholder. Both optional (ADR-053).
	SealTaskReply func(ctx context.Context, projectID, requestID, reply string) (sealed string, secure bool, err error)
	OpenTaskReply func(ctx context.Context, requestID, result string) string
	// OpenSealedMessage opens a sealed sharenet message a channel task points at (a reply
	// in a Secure ShareNet agent DM, ADR-054). nil: such prompts carry a placeholder.
	OpenSealedMessage OpenSealedMessageFunc
	// AgentClient + AgentRunner drive the agent-session bridge (ADR-036); nil when
	// the bridge is off.
	AgentClient  AgentClient
	AgentRunners []AgentRunner
	// Unseal opens a prompt/envelope sealed to this device (ADR-036 E2E); nil = plaintext.
	Unseal func(sealed string) (string, error)
	// DownloadContent fetches an injected file's ciphertext by request id; nil = no files.
	DownloadContent func(ctx context.Context, id string) ([]byte, error)
	// OpenContentKey opens a sealed file content key with this device's key.
	OpenContentKey func(sealed string) ([]byte, error)
	// AgentFiles holds encrypted LAN pushes until a signed request claims them.
	AgentFiles *AgentFileStage
	// DeviceSessionID is this device's session id, used to tell our own agent
	// sessions from another device's when retiring unbound ones, and as the
	// target a signed hop must have been signed for.
	DeviceSessionID string
	// SenderPins pins each sender's signing key on first use and verifies every
	// later hop against it (ADR-041 §5). nil means the daemon refuses every hop.
	SenderPins *SenderPins
	// Logf writes an operational log line (to stderr/journal).
	Logf func(format string, args ...any)
}

// Runtime holds run state (start time, what it owns, the stop hook) so the
// control server can answer status/owns-receiver and honour a stop request.
type Runtime struct {
	pausedLog pausedLogGate // rate-limits the "typed delivery paused" log line
	// Owner approvals (ADR-052): grant cache, parked requests, the bridge for continuations.
	approvalsOnce    sync.Once
	approvalsState   *approvalState
	runsOnce         sync.Once // owner-approved run suggestions (ADR-059)
	runsState        *runState
	codexLiveOnce    sync.Once
	codexLiveSt      *codexLiveState
	taskProjectsOnce sync.Once
	taskProjectsSt   *taskProjects

	// typedBlocks: why the last typed attempt per request didn't happen (for its status).
	typedBlockMu sync.Mutex
	typedBlocks  map[string]string
	// inputSeen / draftKnown: per session, the input text last seen and the text found to be
	// a real draft (inputIsOnlySuggestion).
	inputSeen, draftKnown map[string]string
	suggestionKnown       map[string]string // session -> the input text a probe showed to be Claude's own ghost suggestion
	// draftSeen: per session, the owner's draft and since when it has stayed the same
	// (staleDraft).
	draftSeen map[string]seenDraft

	// sentMu guards the fast result-polling window after this device sends.
	sentMu        sync.Mutex
	sentFastUntil time.Time
	sentWake      chan struct{}

	notifier Notifier
	// refusals collapses repeated "declined" notifications per peer (§AJ #31).
	refusals  refusalNotices
	startedAt time.Time
	ownsLAN   bool
	ownsInbox bool
	warnTab   bool
	stop      context.CancelFunc
	// hopRunning is set while a hop's agent run is in progress, so `s2u update`
	// can leave the daemon alone rather than kill the run by restarting it.
	hopRunning atomic.Bool
	// holding counts hops waiting for a window to let their session go; they
	// live only in memory, so a restart would drop them.
	holding atomic.Int32
	// hopMu runs one hop at a time: two waiting hops for one session must not
	// start side by side when it frees up.
	hopMu sync.Mutex
	// channels is the daemon side of the Share2Us channel (channelhub.go).
	channels     *channelHub
	channelsOnce sync.Once
	// typedLeaseMgr owns the leases of tasks typed into Claude windows (lease_wiring.go).
	typedLeaseMgr *typedLeases
	leasesOnce    sync.Once
	channelCaller channelCallerVerifier
	idleMu        sync.Mutex
	parkMu        sync.Mutex                // guards parked, parkedNonce, hopFile, started (hopheld.go)
	parked        map[string]bool           // hops waiting here that have not started
	parkedNonce   map[string]string         // sender|nonce -> the waiting hop's request id
	hopFile       map[string]placedFile     // request id -> where its file was placed, and its digest
	started       map[string]bool           // hops that have started here: never parked again
	idleCheck     func(session string) bool // set by the agent bridge: is a session idle (its turn over)
	// zellij is the terminal driver for guarded live delivery. Tests install a
	// fake before first use; production constructs the system driver lazily.
	zellij      zellijDriver
	zellijOnce  sync.Once
	processPane func(int) *ZellijPane
	// typedMu serializes the persisted per-session delivery counter.
	typedMu sync.Mutex
	// life is the daemon's lifetime context (set by Run): terminal sessions close when it ends.
	life context.Context
	// hosted are the agent sessions this daemon runs itself (ADR-062, hosted.go).
	hosted     *hostedHost
	hostedOnce sync.Once
	// termWG counts running interactive-terminal supervisors; Run waits briefly for them on shutdown.
	termWG sync.WaitGroup
	// termSigningKey returns the device's Ed25519 signing private key (tests inject one).
	termSigningKey func() (string, error)
	// ownerTerminalOn reports whether THIS machine's config enables owner terminals (daemon.owner_terminal,
	// default off). Read fresh each time so `s2u agent terminal deny` takes effect at once. Tests inject one.
	ownerTerminalOn func() bool
}

func (rt *Runtime) processZellijPane(pid int) *ZellijPane {
	if rt.processPane != nil {
		return rt.processPane(pid)
	}
	return ProcessZellijPane(pid)
}

// hub returns the channel hub, made on first use.
func (rt *Runtime) hub() *channelHub {
	rt.channelsOnce.Do(func() { rt.channels = newChannelHub() })
	return rt.channels
}

func (rt *Runtime) paneDriver() zellijDriver {
	rt.zellijOnce.Do(func() {
		if rt.zellij == nil {
			rt.zellij = newSystemZellij()
		}
	})
	return rt.zellij
}

func (d Deps) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf(one, n)
	}
	return fmt.Sprintf(many, n)
}

// Run starts the daemon: the single-instance lock + control server, then the
// inbox poll, the LAN receiver, and the maintenance scheduler, each under ctx.
// It returns when ctx is cancelled (SIGTERM/SIGINT) or a fatal error occurs.
func Run(ctx context.Context, opts Options, deps Deps) error {
	if opts.InboxInterval <= 0 {
		opts.InboxInterval = defaultInboxInterval
	}
	var notifier Notifier = NoopNotifier{}
	if opts.Notify {
		notifier = NewNotifier()
	}
	// A cancelable child of the caller's ctx so a control "stop" request can shut
	// the daemon down cleanly, just like SIGTERM cancels the parent.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rt := &Runtime{
		notifier:  notifier,
		startedAt: time.Now().UTC(),
		ownsLAN:   opts.LANDiscoverable,
		ownsInbox: opts.RunInbox,
		warnTab:   opts.WarnTab,
		stop:      cancel,
		life:      ctx,
	}

	// Held channel requests from before a restart are back before the first tool call is checked (guardpersist.go).
	// Only memory changes here; nothing is written until this process holds the lock below.
	saved := loadChannelHolds()
	rt.hub().restoreEnded(saved.Ended)
	restoredHolds := rt.hub().restore(saved.Holds, processAlive, processStartTime)
	// Typed leases too, in memory only (dead windows' leases end): their markers and file are written only once this
	// process holds the lock (enablePersist below), so a second daemon that loses it never touches them.
	rt.leases().setBridge(nil, false, deps.logf)
	rt.leases().holdPersist()
	restoredLeases := rt.leases().restore()

	// Hosted sessions (ADR-062): configured before the control endpoint answers, and their ops wait until the saved
	// sessions are restored below (a host arriving first would not be saved, or would duplicate a saved one).
	hs := rt.hostedSessions()
	strict := false
	for _, r := range deps.AgentRunners {
		if c, ok := r.(ClaudeRunner); ok {
			strict = c.Strict // --agent-strict: guarded turns are read-only without exceptions
		}
	}
	hs.configure(deps.logf, true, strict)

	// Single-instance lock + control endpoint. Binding it is the lock.
	closer, err := daemonctl.Listen(rt.control())
	if err != nil {
		return err
	}
	defer closer.Close()
	rt.leases().enablePersist() // the restored markers are written again before the sweep or a delivery runs
	rt.hub().enablePersist(func(f holdsFile) {
		if err := saveChannelHolds(f); err != nil {
			deps.logf("agent-bridge: could not save the held requests (a restart would lift their guard): %v", err)
		}
	})
	if restoredLeases > 0 {
		deps.logf("agent-bridge: %d typed task(s) still open in a running Claude window were restored after a restart", restoredLeases)
	}
	if restoredHolds > 0 {
		deps.logf("agent-bridge: %d request(s) still held by a running Claude session were restored after a restart", restoredHolds)
	}
	// Hosted sessions are resumed while this process holds the lock, so only one daemon runs them; after the endpoint
	// is up, so each resumed Claude's guard hook can check in.
	if n := hs.restore(); n > 0 {
		deps.logf("hosted: resumed %d hosted session(s)", n)
	}
	hs.opsReady()

	deps.logf("share2us daemon started (inbox=%v lan=%v notify=%v)", opts.RunInbox, opts.LANDiscoverable, opts.Notify)
	if opts.AgentBridge && opts.LANDiscoverable && deps.Unseal != nil && deps.AgentClient != nil && len(deps.AgentRunners) > 0 && deps.AgentFiles == nil {
		stage, err := defaultAgentFileStage()
		if err != nil {
			deps.logf("agent-file LAN receiver is off: %v", err)
		} else {
			deps.AgentFiles = stage
		}
	}

	var wg sync.WaitGroup
	if opts.RunInbox {
		wg.Add(1)
		go func() { defer wg.Done(); rt.inboxLoop(ctx, opts, deps) }()
	}
	if opts.LANDiscoverable {
		wg.Add(1)
		go func() { defer wg.Done(); rt.lanLoop(ctx, opts, deps) }()
	}
	wg.Add(1)
	go func() { defer wg.Done(); rt.scheduler(ctx, opts, deps) }()
	wg.Add(1)
	go func() { defer wg.Done(); rt.leases().loop(ctx) }()
	if opts.AgentBridge && deps.AgentClient != nil && len(deps.AgentRunners) > 0 {
		// Belt and braces with handleInject: without a device key nothing can
		// be unsealed, so there is no point registering sessions the server
		// would then relay plaintext prompts to (§AJ #8).
		if deps.Unseal == nil {
			deps.logf("agent bridge is off: this device has no encryption key (sign in again with the CLI to create one)")
		} else {
			if opts.LANDiscoverable && deps.AgentFiles != nil {
				wg.Add(1)
				go func() { defer wg.Done(); rt.agentFileLANLoop(ctx, opts, deps) }()
			}
			wg.Add(1)
			go func() { defer wg.Done(); rt.watchSentResults(ctx, deps.AgentClient, deps) }()
			wg.Add(1)
			go func() { defer wg.Done(); rt.agentBridge(ctx, deps.AgentClient, deps.AgentRunners, deps) }()
		}
	}

	<-ctx.Done()
	deps.logf("share2us daemon stopping")
	// From here on a held request that ends is not removed from disk (its result may have no one left to send it), while
	// a report is still saved: the next daemon restores the hold, report included, and finishes it. The control
	// endpoint stays up until the process exits, so the guard keeps answering.
	rt.hub().stopPersistingRemovals()
	// Hosted sessions stay on disk and are resumed by the next daemon; their Claude processes end with this one.
	rt.hostedSessions().closeAll(5 * time.Second)
	wg.Wait()
	// Hold and delivery workers stop on ctx, and a few record on the way out that their hop is waiting again
	// (hopheld.go), so the next daemon takes its hand-back. Give them a moment to finish.
	holdDone := make(chan struct{})
	go func() {
		for rt.holding.Load() > 0 {
			time.Sleep(20 * time.Millisecond)
		}
		close(holdDone)
	}()
	select {
	case <-holdDone:
	case <-time.After(3 * time.Second):
	}
	// The typed leases are saved off the reply path: write the newest state before the process exits.
	rt.leases().saveNow()
	// Open terminal sessions close themselves when ctx ends (ADR-059 step 4); give them a moment to
	// tell the relay, so an owner's browser does not sit on a dead terminal.
	termDone := make(chan struct{})
	go func() { rt.termWG.Wait(); close(termDone) }()
	select {
	case <-termDone:
	case <-time.After(6 * time.Second):
	}
	return nil
}

// control returns the handler backing the control endpoint.
func (rt *Runtime) control() func(daemonctl.Request) daemonctl.Response {
	return func(req daemonctl.Request) daemonctl.Response {
		if resp, ok := rt.leaseControl(req); ok {
			return resp
		}
		if resp, ok := rt.hub().channelControl(req, rt.channelCaller.sessionPID); ok {
			return resp
		}
		if resp, ok := rt.approvalControl(req); ok {
			return resp
		}
		if req.Op == "codex-turn-done" {
			return daemonctl.Response{OK: rt.codexTurnFinished(req.Args["session"], req.Args["turn"], req.Args["reply"])}
		}
		switch req.Op {
		case "ping":
			return daemonctl.Response{OK: true}
		case "agent-sent":
			rt.SentRequest()
			return daemonctl.Response{OK: true}
		case "status":
			return daemonctl.Response{
				OK: true, PID: os.Getpid(), Version: clicore.FullVersion(),
				OwnsLAN: rt.ownsLAN, OwnsInbox: rt.ownsInbox,
				Since: rt.startedAt.Format(time.RFC3339),
			}
		case "owns-receiver":
			return daemonctl.Response{OK: rt.ownsLAN || rt.ownsInbox, OwnsLAN: rt.ownsLAN, OwnsInbox: rt.ownsInbox}
		case "detached":
			// OK means the CLI started this daemon in the background (no service
			// manager), so an update may restart it the same way.
			return daemonctl.Response{OK: os.Getenv("S2U_DAEMON_DETACHED") == "1"}
		case "busy":
			// OK means a hop is running or waiting right now (restarting would
			// kill the run, or drop the waiting hop).
			return daemonctl.Response{OK: rt.hopRunning.Load() || rt.holding.Load() > 0 || rt.hostedSessions().busy()}
		case "hosted-start", "hosted-list", "hosted-stop", "hosted-clear-guard", "hosted-prompt", "hosted-interrupt", "hosted-guard", "hosted-hook-ready", "hosted-view", "hosted-answer":
			return rt.hostedControl(req)
		case "guards":
			// Requests holding a session's delivered-request guard (`s2u agent guards`).
			b, _ := json.Marshal(rt.allGuards())
			return daemonctl.Response{OK: true, Data: b}
		case "release-guard":
			// The owner says a delivered request is finished (`s2u agent release <id>`).
			return daemonctl.Response{OK: rt.releaseRequest(req.Args["request_id"])}
		case "stop":
			if rt.stop != nil {
				rt.stop()
			}
			return daemonctl.Response{OK: true}
		default:
			return daemonctl.Response{Err: "unknown op"}
		}
	}
}

// inboxLoop polls the account inbox on opts.InboxInterval, notifying on arrivals.
func (rt *Runtime) inboxLoop(ctx context.Context, opts Options, deps Deps) {
	poll := func() {
		pctx, cancel := context.WithTimeout(ctx, jobTimeout)
		defer cancel()
		n, err := deps.ReceiveOnce(pctx, opts.DestDir)
		if err != nil {
			deps.logf("inbox poll: %v", err)
			return
		}
		if n > 0 {
			rt.notify("Share2Us", plural(n, "Received %d file", "Received %d files"))
		}
	}
	poll() // immediate first poll, like the tray receiver
	t := time.NewTicker(opts.InboxInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			poll()
		}
	}
}

// lanLoop runs the persistent discoverable LAN receiver. lanshare.Receive with
// Loop:true returns only when ctx is cancelled (or on a fatal listen error).
func (rt *Runtime) lanLoop(ctx context.Context, opts Options, deps Deps) {
	instance := opts.Instance
	if instance == "" {
		instance, _ = os.Hostname()
	}
	var mdns io.Closer
	// Publish a device card (ADR-038), for the same reason the `--receive`
	// listener does: without Identity the certificate carries no card, so a peer
	// scanning the network learns an address and nothing else. Local-first
	// routing (ADR-040) matches on the identity a peer PROVES it holds, so a
	// cardless daemon can never be matched and a send to this machine uploads
	// even when the sender is in the same room. Best-effort.
	identity, identityErr := lanid.Identity()
	if identityErr != nil {
		deps.logf("LAN receiver has no device identity (%v); senders cannot recognise this device", identityErr)
		identity = nil
	}
	ropts := lanshare.ReceiveOptions{
		Bind:            opts.Bind,
		Port:            opts.Port,
		NoPassword:      true,
		IsTrustedSender: opts.IsTrustedSender,
		Identity:        identity,
		DeviceName:      instance,
		DestDir:         opts.DestDir,
		Loop:            true,
		OnRequest:       rt.approve(opts.ApprovalPolicy, deps),
		OnListen: func(info lanshare.ListenInfo) {
			if c, err := lanshare.Advertise(instance, info); err == nil {
				mdns = c
			}
			deps.logf("LAN receiver listening on :%d as %q", info.Port, instance)
		},
		OnReceived: func(r lanshare.ReceiveResult) {
			deps.logf("received %s (%d bytes) from %s", r.Name, r.Bytes, r.PeerIP)
			rt.notify("Share2Us", "Received "+r.Name)
		},
	}
	_, err := lanshare.Receive(ctx, ropts)
	if mdns != nil {
		_ = mdns.Close()
	}
	if err != nil && ctx.Err() == nil {
		deps.logf("LAN receiver stopped: %v", err)
	}
}

// scheduler runs the maintenance jobs on a coarse ticker, each panic-isolated and
// ctx-bounded so one failing job never wedges the loop.
func (rt *Runtime) scheduler(ctx context.Context, opts Options, deps Deps) {
	jobs := []job{
		{name: "trust-refresh", every: trustRefreshEvery, run: func(c context.Context) error {
			if deps.RefreshTrust != nil {
				deps.RefreshTrust(c)
			}
			return nil
		}},
		{name: "own-devices-refresh", every: ownDevicesRefreshEvery, run: func(c context.Context) error {
			if opts.AgentBridge && opts.LANDiscoverable && deps.RefreshOwnDevices != nil {
				deps.RefreshOwnDevices(c)
			}
			return nil
		}},
		{name: "guard-sweep", every: guardSweepEvery, run: func(c context.Context) error {
			// A channel request whose Claude process died can never be reported; end it instead of guarding for 24h.
			if n := rt.hub().dropDead(processAlive); n > 0 {
				deps.logf("agent-bridge: ended %d request(s) whose Claude session no longer exists", n)
			}
			if n := rt.hub().dropMoved(); n > 0 {
				deps.logf("agent-bridge: ended %d request(s) whose Claude process moved to another session", n)
			}
			if n := rt.hub().dropUnadopted(time.Now()); n > 0 {
				deps.logf("agent-bridge: %d restored request(s) are no longer waiting on the server; their guard ends with the running turn", n)
			}
			if n := rt.hub().releaseOrphans(rt.sessionIdleFunc()); n > 0 {
				deps.logf("agent-bridge: released %d restored request(s) whose session is idle", n)
			}
			// A typed-guard marker that does not parse would otherwise block that window until a tool call clears it.
			if n := SweepCorruptTypedGuards(OrphanGuardAgeDaemonUp); n > 0 {
				deps.logf("agent-bridge: removed %d corrupt typed-guard marker(s)", n)
			}
			now := time.Now()
			// Ask in the app, on the portal and by email: a headless machine shows no desktop notice. A failed ask is retried.
			for _, g := range rt.hub().unaskedStaleGuards(now, staleGuardAfter, guardAskRetry) {
				rt.askGuardRelease(c, g, now, deps.logf)
			}
			for _, g := range rt.hub().staleChannelGuards(now, staleGuardAfter) {
				title, body := staleGuardMessage(g, now, rt.hub().hasAsk(g.Request))
				deps.logf("agent-bridge: request %s has held the guard of session %s for %s (%d turn(s) ended since)", g.Request, g.Session, now.Sub(g.Since).Round(time.Minute), g.Turns)
				rt.notify(title, body)
			}
			rt.settleGuardAsks(c, deps.logf)
			return nil
		}},
		{name: "secure-keys-sync", every: secureKeysSyncEvery, run: func(c context.Context) error {
			if deps.SyncSecureKeys != nil {
				return deps.SyncSecureKeys(c, rt.notify)
			}
			return nil
		}},
		{name: "update-check", every: updateCheckEvery, run: func(c context.Context) error {
			if deps.CheckUpdate == nil {
				return nil
			}
			if available, msg := deps.CheckUpdate(c); available && msg != "" {
				rt.notify("Share2Us update", msg)
			}
			return nil
		}},
		{name: "cleanup", every: cleanupEvery, run: func(c context.Context) error {
			if deps.AgentFiles != nil {
				if err := deps.AgentFiles.sweep(time.Now()); err != nil {
					return err
				}
			}
			if deps.Cleanup != nil {
				return deps.Cleanup(c)
			}
			return nil
		}},
	}
	// Run each once at startup (last set in the past), then on its interval.
	now := time.Now()
	for i := range jobs {
		jobs[i].last = now.Add(-jobs[i].every)
	}
	t := time.NewTicker(schedulerTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			for i := range jobs {
				if now.Sub(jobs[i].last) < jobs[i].every {
					continue
				}
				jobs[i].last = now
				rt.runJob(ctx, deps, jobs[i])
			}
		}
	}
}

type job struct {
	name  string
	every time.Duration
	last  time.Time
	run   func(context.Context) error
}

func (rt *Runtime) runJob(ctx context.Context, deps Deps, j job) {
	defer func() {
		if r := recover(); r != nil {
			deps.logf("job %s panicked: %v", j.name, r)
		}
	}()
	jctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	if err := j.run(jctx); err != nil {
		deps.logf("job %s: %v", j.name, err)
	}
}

func (rt *Runtime) notify(title, message string) {
	if rt.notifier != nil {
		rt.notifier.Info(title, message)
	}
}

func (rt *Runtime) setIdleCheck(f func(string) bool) {
	rt.idleMu.Lock()
	defer rt.idleMu.Unlock()
	rt.idleCheck = f
}

func (rt *Runtime) sessionIdleFunc() func(string) bool {
	rt.idleMu.Lock()
	defer rt.idleMu.Unlock()
	return rt.idleCheck
}
