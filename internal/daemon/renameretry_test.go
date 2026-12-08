package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRenameReplaceOverwrites(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "a.json")
	tmp := dst + ".tmp"
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := renameReplace(tmp, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "new" {
		t.Fatalf("got %q", b)
	}
	if err := renameReplace(filepath.Join(dir, "missing"), dst); err == nil {
		t.Fatal("a missing source must still fail")
	}
}
