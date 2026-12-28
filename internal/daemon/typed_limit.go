// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Owner 2026-12-07: a second message right after the first must just be typed and queued by
// Claude, so there is no cooldown between deliveries (it used to be 5 minutes, which held every
// follow-up as "busy" on an idle window). The hourly cap stays only as a backstop against a
// runaway sender spending the owner's tokens.
const (
	typedDeliveryCap      = 30
	typedDeliveryWindow   = time.Hour
	typedDeliveryCooldown = 0 * time.Minute
)

// typedUsage survives a daemon restart; restarting the service must not reset
// a member's ability to spend the owner's attention and tokens by typing.
type typedUsage map[string][]time.Time

func typedUsagePath() (string, error) {
	bindings, err := BindingsPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(bindings), "typed-usage.json"), nil
}

// reserveTypedDeliveryAt counts an attempt immediately before Paste. An
// uncertain paste may still be submitted by the owner, so it keeps its slot.
// A corrupt/unwritable counter fails closed: channel or waiting delivery may
// still proceed, but automatic typing does not.
func reserveTypedDeliveryAt(path, session string, now time.Time) (count int, reason string, err error) {
	return reserveUsageAt(path, session, typedDeliveryCap, now)
}

// reserveUsageAt is reserveTypedDeliveryAt with the cap as a parameter: an owner-approved run
// (ADR-059) counts under its own key and cap, never against the 30/hour typed deliveries.
func reserveUsageAt(path, session string, limit int, now time.Time) (count int, reason string, err error) {
	if session == "" {
		return 0, "session required", os.ErrInvalid
	}
	usage := typedUsage{}
	if raw, readErr := os.ReadFile(path); readErr == nil {
		if err := json.Unmarshal(raw, &usage); err != nil {
			return 0, "", fmt.Errorf("parse typed delivery counter: %w", err)
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return 0, "", readErr
	}
	if usage == nil {
		usage = typedUsage{}
	}
	// Trim every session so old bindings do not accumulate indefinitely.
	for id, times := range usage {
		kept := times[:0]
		for _, at := range times {
			if at.After(now) || now.Sub(at) < typedDeliveryWindow {
				kept = append(kept, at)
			}
		}
		if len(kept) == 0 {
			delete(usage, id)
		} else {
			usage[id] = kept
		}
	}
	times := usage[session]
	if len(times) >= limit {
		return len(times), "hourly cap reached", nil
	}
	if typedDeliveryCooldown > 0 && len(times) != 0 && now.Sub(times[len(times)-1]) < typedDeliveryCooldown {
		return len(times), "cooldown active", nil
	}
	usage[session] = append(times, now.UTC())
	if err := writeTypedUsage(path, usage); err != nil {
		return 0, "", err
	}
	return len(usage[session]), "", nil
}

func (rt *Runtime) reserveTypedDelivery(session string) (int, string, error) {
	rt.typedMu.Lock()
	defer rt.typedMu.Unlock()
	path, err := typedUsagePath()
	if err != nil {
		return 0, "", err
	}
	return reserveTypedDeliveryAt(path, session, time.Now())
}

// reserveRun counts one owner-approved run for the session against runHourlyCap (10/hour).
func (rt *Runtime) reserveRun(session string) (int, string, error) {
	rt.typedMu.Lock()
	defer rt.typedMu.Unlock()
	path, err := typedUsagePath()
	if err != nil {
		return 0, "", err
	}
	return reserveUsageAt(path, "run:"+session, runHourlyCap, time.Now())
}

func writeTypedUsage(path string, usage typedUsage) error {
	raw, err := json.Marshal(usage)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".typed-usage-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameReplace(tmp.Name(), path); err != nil {
		return err
	}
	return nil
}

// refundTypedDelivery gives back the slot just reserved for session when nothing was typed after all (a late
// refusal: the input was a draft, or the live screen differed), so such checks never use up the hourly cap.
func (rt *Runtime) refundTypedDelivery(session string) {
	rt.typedMu.Lock()
	defer rt.typedMu.Unlock()
	path, err := typedUsagePath()
	if err != nil {
		return
	}
	usage := typedUsage{}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &usage) != nil {
		return
	}
	times := usage[session]
	if len(times) == 0 {
		return
	}
	if usage[session] = times[:len(times)-1]; len(usage[session]) == 0 {
		delete(usage, session)
	}
	_ = writeTypedUsage(path, usage)
}
