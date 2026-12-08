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
