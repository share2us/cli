package daemon

import (
	"errors"
	"os"
	"runtime"
	"time"
)

// renameReplace is os.Rename for the write-then-rename pattern. On Windows a rename over a file that
// another goroutine or process has open for reading fails with "Access is denied" (sharing violation),
// so it is retried briefly; everywhere else it is a plain rename.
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

// readFileRetry is os.ReadFile for a file that is replaced by write-then-rename. On Windows a read that
// lands while the file is being swapped fails with a sharing violation; that is not "the file is gone",
// so it is retried briefly. A genuinely missing file returns at once, and other systems read once.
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

// removeRetry is os.Remove for a file other goroutines or processes read (the typed-guard markers). On Windows a
// remove while another handle has it open fails with a sharing violation (Go opens files without delete sharing),
// which left a marker behind and kept blocking tool calls until the orphan sweep; it is retried briefly. A file that
// is already gone is not an error here either way.
func removeRetry(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if runtime.GOOS != "windows" {
		return err
	}
	for i := 0; i < 20 && err != nil; i++ {
		time.Sleep(time.Duration(5+i*5) * time.Millisecond)
		err = os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	return err
}
