//go:build linux

package subtitle

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestWave4LaneK1eRenameNoReplaceNeverFallsBack verifies an unsupported
// RENAME_NOREPLACE is an error, not a racy Lstat+Rename: the destination and
// the source both stay untouched so the caller keeps its candidate parked.
func TestWave4LaneK1eRenameNoReplaceNeverFallsBack(t *testing.T) {
	for _, unsupported := range []error{unix.EINVAL, unix.ENOSYS, unix.EOPNOTSUPP} {
		if !asrRenameNoReplaceUnsupported(unsupported) {
			t.Fatalf("%v not classified as unsupported", unsupported)
		}
	}
	if asrRenameNoReplaceUnsupported(unix.ENOENT) {
		t.Fatal("ENOENT classified as unsupported")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "payload"), []byte("candidate"), 0o600); err != nil {
		t.Fatal(err)
	}

	old := asrRenameat2Fn
	t.Cleanup(func() { asrRenameat2Fn = old })
	for _, unsupported := range []error{unix.EINVAL, unix.ENOSYS, unix.EOPNOTSUPP} {
		sentinel := unsupported
		asrRenameat2Fn = func(int, string, int, string, uint) error { return sentinel }
		err := renameNoReplace(src, dst)
		if err == nil {
			t.Fatalf("%v: renameNoReplace silently succeeded", sentinel)
		}
		if !errors.Is(err, sentinel) {
			t.Fatalf("%v: renameNoReplace error = %v, want it to wrap the unsupported error", sentinel, err)
		}
		if _, statErr := os.Lstat(dst); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%v: racy fallback created the destination", sentinel)
		}
		if _, statErr := os.Lstat(src); statErr != nil {
			t.Fatalf("%v: candidate was consumed by the fallback: %v", sentinel, statErr)
		}
	}
}
