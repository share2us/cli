// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"context"
	"os/exec"
	"sync"
	"time"
)

// channelCallerVerifier binds each control socket's kernel-attested peer PID
// to its NEAREST live agent session. Caching by the exact peer process (not by
// the claimed session) keeps a nested Claude session from claiming its parent.
type channelCallerVerifier struct {
	mu       sync.Mutex
	known    map[int]verifiedCaller
	discover func(context.Context) (map[int]DiscoveredSession, error)
	parent   func(int) (int, error)

	// sessions: the last discovery (every running Claude process and its session), reused for callerCacheLifetime.
	// Hook callers are resolved from it against an ancestry captured while they were connected (callerChain).
	sessions   map[int]DiscoveredSession
	sessionsAt time.Time
}

// chainLink is one process in a hook caller's ancestry, with its start time when the OS gives one.
type chainLink struct {
	pid        int
	start      uint64
	startKnown bool
}

// chain captures a caller's ancestry (the caller first) while it is still connected: only parent lookups and start
// times, no process listing, so it is cheap enough for the reply path. A short-lived hook process may exit right
// after the reply; its ancestry is what later proves which Claude process it ran in.
func (v *channelCallerVerifier) chain(peerPID int) []chainLink {
	parent := v.parent
	if parent == nil {
		parent = parentPID
	}
	var links []chainLink
	for pid, i := peerPID, 0; pid > 1 && i < maxAncestry; i++ {
		start, known := processStartTime(pid)
		links = append(links, chainLink{pid: pid, start: start, startKnown: known})
		next, err := parent(pid)
		if err != nil || next == pid {
			break
		}
		pid = next
	}
	return links
}

// codexSessionLookup asks whether a process is a Codex session (codexSessionOf; a variable so a test can count and
// fake it).
var codexSessionLookup = codexSessionOf

// codexNearer: a process nearer to the caller than links[at] is a Codex session. Run off the reply path.
func codexNearer(links []chainLink, at int) bool {
	for i := 0; i < at && i < len(links); i++ {
		if _, ok := codexSessionLookup(links[i].pid); ok {
			return true
		}
	}
	return false
}

// cachedChainMatch resolves a captured ancestry from the last discovery while that is fresh, from cached sessions
// only (no per-process lookups: it runs on the reply path). Only a match decides: with no fresh discovery, or no
// match in it (a Claude process started since, or a Codex one), the caller resolves it with chainSessionPID, off the
// reply path. A match is confirmed off the reply path too (codexNearer, with the matched link's index at).
func (v *channelCallerVerifier) cachedChainMatch(links []chainLink, session string) (pid, at int, decided bool) {
	v.mu.Lock()
	sessions, fresh := v.sessions, time.Since(v.sessionsAt) < callerCacheLifetime
	v.mu.Unlock()
	if !fresh || sessions == nil {
		return 0, -1, false
	}
	pid, at = matchChainAt(links, sessions, session, false)
	return pid, at, pid > 1
}

// chainSessionPID resolves a captured ancestry with a fresh discovery of the running Claude processes, and per-process
// Codex lookups (slow: never on a reply path). Zero is a denial.
func (v *channelCallerVerifier) chainSessionPID(links []chainLink, session string) int {
	sessions, err := v.refreshSessions()
	if err != nil {
		return 0
	}
	return matchChain(links, sessions, session, true)
}

// refreshSessions runs a discovery and keeps it for the cached resolutions (warmed by the lease sweep while typed
// tasks are open, so a hook's caller is usually resolved before its reply).
func (v *channelCallerVerifier) refreshSessions() (map[int]DiscoveredSession, error) {
	discover := v.discover
	if discover == nil {
		discover = discoverClaudeDefault
	}
	sessions, err := discover(context.Background())
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	v.sessions, v.sessionsAt = sessions, time.Now()
	v.mu.Unlock()
	return sessions, nil
}

// warm refreshes the discovery when it is older than half its lifetime.
func (v *channelCallerVerifier) warm() {
	v.mu.Lock()
	stale := time.Since(v.sessionsAt) >= callerCacheLifetime/2
	v.mu.Unlock()
	if stale {
		_, _ = v.refreshSessions()
	}
}

// matchChain is the NEAREST agent process in the ancestry (a nested session never claims its parent's): its pid
// when it is a Claude process of session whose start time is still the one captured (the pid was not reused).
//
// lookupCodex also asks each process whether it is a Codex session (codexSessionOf, which can run lsof): only off the
// reply path. Without it, a chain whose nearest agent is a Codex process is simply not matched.
func matchChain(links []chainLink, sessions map[int]DiscoveredSession, session string, lookupCodex bool) int {
	pid, _ := matchChainAt(links, sessions, session, lookupCodex)
	return pid
}

// matchChainAt is matchChain with the index of the matched link (-1 when none).
func matchChainAt(links []chainLink, sessions map[int]DiscoveredSession, session string, lookupCodex bool) (int, int) {
	for i, l := range links {
		s, ok := sessions[l.pid]
		if !ok && lookupCodex {
			s, ok = codexSessionLookup(l.pid)
		}
		if !ok {
			continue
		}
		if s.Tool != "claude" || s.SessionID != session || l.pid <= 1 {
			return 0, -1
		}
		if l.startKnown {
			if now, known := processStartTime(l.pid); known && now != l.start {
				return 0, -1
			}
		}
		return l.pid, i
	}
	return 0, -1
}

type verifiedCaller struct {
	session   string
	claudePID int
	parent    int
	expires   time.Time
}

const callerCacheLifetime = 10 * time.Second
const callerMissLifetime = 500 * time.Millisecond
const maxCallerCacheEntries = 1024

// discoverClaudeDefault lists the running Claude processes for the cached hook-caller resolutions (a variable so the
// tests never run the machine's real claude).
var discoverClaudeDefault = discoverClaudeProcesses

func discoverClaudeProcesses(ctx context.Context) (map[int]DiscoveredSession, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "claude", "agents", "--json").Output()
	if err != nil {
		return nil, err
	}
	return claudeSessionsByPID(out)
}

// discoverClaudePIDSessions is every session each running Claude process holds.
func discoverClaudePIDSessions(ctx context.Context) (map[int]map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "claude", "agents", "--json").Output()
	if err != nil {
		return nil, err
	}
	return claudePIDSessions(out)
}

func (v *channelCallerVerifier) inSession(peerPID int, session string) bool {
	return v.sessionPID(peerPID, session) > 1
}

// sessionPID returns the nearest Claude process PID only when it owns session.
// Zero is a denial, including unsupported transports and discovery failures.
func (v *channelCallerVerifier) sessionPID(peerPID int, session string) int {
	if peerPID <= 1 || session == "" {
		return 0
	}
	parent := v.parent
	if parent == nil {
		parent = parentPID
	}
	directParent, err := parent(peerPID)
	if err != nil {
		return 0
	}
	v.mu.Lock()
	if known, ok := v.known[peerPID]; ok && known.parent == directParent && time.Now().Before(known.expires) {
		v.mu.Unlock()
		if known.session == session {
			return known.claudePID
		}
		return 0
	}
	v.mu.Unlock()

	// A slow or failing discovery must not block unrelated sessions' polls.
	discover := v.discover
	if discover == nil {
		discover = discoverClaudeProcesses
	}
	sessions, discoverErr := discover(context.Background())
	var matched DiscoveredSession
	if discoverErr == nil {
		matched, _ = ownSession(peerPID, func(pid int) (DiscoveredSession, bool) {
			if s, ok := sessions[pid]; ok {
				return s, true
			}
			return codexSessionOf(pid)
		}, parent)
	}
	verifiedSession := ""
	verifiedPID := 0
	lifetime := callerMissLifetime
	if matched.Tool == "claude" && matched.PID > 1 {
		verifiedSession = matched.SessionID
		verifiedPID = matched.PID
		lifetime = callerCacheLifetime
	}
	v.mu.Lock()
	if v.known == nil {
		v.known = make(map[int]verifiedCaller)
	}
	if len(v.known) >= maxCallerCacheEntries {
		for pid, entry := range v.known {
			if time.Now().After(entry.expires) {
				delete(v.known, pid)
			}
		}
		if len(v.known) >= maxCallerCacheEntries {
			v.known = make(map[int]verifiedCaller) // force fresh attestation next time
		}
	}
	v.known[peerPID] = verifiedCaller{session: verifiedSession, claudePID: verifiedPID, parent: directParent, expires: time.Now().Add(lifetime)}
	v.mu.Unlock()
	if verifiedSession == session {
		return verifiedPID
	}
	return 0
}
