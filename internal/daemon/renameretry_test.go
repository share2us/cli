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

func TestReadFileRetry(t *testing.T) {
	p := filepath.Join(t.TempDir(), "g.json")
	if _, err := readFileRetry(p); !os.IsNotExist(err) {
		t.Fatalf("a missing file must report not-exist at once, got %v", err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := readFileRetry(p); err != nil || string(b) != "x" {
		t.Fatalf("got %q %v", b, err)
	}
}
