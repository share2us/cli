// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"sync"
	"time"
)

// pausedLogEvery: the "typed delivery paused" line is logged once per session and reason in this window. The pause is
// retried every few seconds, which wrote it 469 times in 24 minutes (splashark, 2026-12-04).
const pausedLogEvery = 10 * time.Minute

type pausedLogGate struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// allow reports whether key may be logged at now, and records it when it may.
func (g *pausedLogGate) allow(key string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == nil {
		g.last = map[string]time.Time{}
	}
	if at, ok := g.last[key]; ok && now.Sub(at) < pausedLogEvery {
		return false
	}
	g.last[key] = now
	return true
}
