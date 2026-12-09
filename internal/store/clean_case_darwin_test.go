//go:build darwin

package store

import (
	"os"
	"path/filepath"
	"testing"
)

// TestCE62_DarwinPathconfIndeterminateFallsBackToProbe proves that when Darwin's
// pathconf(_PC_CASE_SENSITIVE) returns (-1, nil) — as it does on SMB, exFAT,
// FAT32, and FUSE mounts — dirIsCaseInsensitive does NOT interpret -1 == 0 as
// case-sensitive, and instead probes the directory empirically.
func TestCE62_DarwinPathconfIndeterminateFallsBackToProbe(t *testing.T) {
	dir := t.TempDir()
	// Measure ground truth on this live temp dir first.
	want := dirIsCaseInsensitive(dir)

	orig := darwinPathconfFn
	t.Cleanup(func() { darwinPathconfFn = orig })

	// Inject POSIX indeterminate (-1, nil) return value.
	darwinPathconfFn = func(string, int) (int, error) {
		return -1, nil
	}
	// 1. Empty directory: temp-file probe must match ground truth.
	if got := dirIsCaseInsensitive(dir); got != want {
		t.Fatalf("CE-6.2 empty dir with pathconf=-1: got %v, want %v", got, want)
	}
	// 2. Non-empty directory with ASCII-letter entry: read-only Lstat/SameFile probe must match ground truth.
	if err := os.WriteFile(filepath.Join(dir, "SampleDB.sqlite"), []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if got := dirIsCaseInsensitive(dir); got != want {
		t.Fatalf("CE-6.2 populated dir with pathconf=-1: got %v, want %v", got, want)
	}
}
