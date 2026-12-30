// SPDX-License-Identifier: GPL-3.0-only

package lease

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// FileVersion is the on-disk format version of the lease file.
const FileVersion = 1

type fileFormat struct {
	Version int     `json:"version"`
	Leases  []Lease `json:"leases"`
}

// Save writes leases (state, report text, owned id, flags) to path atomically: write a temp file in the same
// directory, sync it, then rename it over path. Pass Manager.Persisted(): the open leases plus ended ones kept for
// a late follow-up.
func Save(path string, ls []Lease) error {
	out := fileFormat{Version: FileVersion, Leases: []Lease{}}
	out.Leases = append(out.Leases, ls...)
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".leases-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	// The file holds report text: owner-only (CreateTemp already uses 0600; make it explicit).
	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := renameReplace(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// Load reads leases saved by Save. A missing file is no leases. Row 27: a pending lease whose paste was handed
// off comes back typed + unverified (the crash may have hit mid-paste, so it is never typed again); a pending
// lease never handed to Paste comes back pending.
func Load(path string) ([]Lease, error) {
	data, err := readFileRetry(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var in fileFormat
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, fmt.Errorf("lease file %s: %w", path, err)
	}
	if in.Version != FileVersion {
		return nil, fmt.Errorf("lease file %s: unsupported version %d", path, in.Version)
	}
	out := make([]Lease, 0, len(in.Leases))
	for _, l := range in.Leases {
		if l.Request == "" {
			continue
		}
		restorePending(&l)
		out = append(out, l)
	}
	return out, nil
}

// renameReplace and readFileRetry mirror internal/daemon/renameretry.go (this package cannot import daemon): on
// Windows a rename or read that lands while another handle has the file open fails with a sharing violation and
// is retried briefly; a missing file returns at once; other systems try once.
func renameReplace(from, to string) error {
	err := os.Rename(from, to)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	for i := 0; i < 20 && err != nil; i++ {
		if errors.Is(err, os.ErrNotExist) {
			return err
		}
		time.Sleep(time.Duration(5+i*5) * time.Millisecond)
		err = os.Rename(from, to)
	}
	return err
}

func readFileRetry(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil || runtime.GOOS != "windows" {
		return data, err
	}
	for i := 0; i < 20 && err != nil; i++ {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		time.Sleep(time.Duration(5+i*5) * time.Millisecond)
		data, err = os.ReadFile(path)
	}
	return data, err
}
