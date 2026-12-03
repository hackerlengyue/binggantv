//go:build !windows

package fileops

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Finding 5: the exclusive-copy fallback opens the source descriptor, so a
// concurrent replacement at the source pathname must never be unlinked.
func TestReview9BExclusiveCopyKeepsReplacementSource(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "stage"), filepath.Join(dir, "live")
	original := []byte("original-backup")
	replacement := []byte("concurrent-replacement")
	if err := os.WriteFile(src, original, 0o600); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, "moved")
	origRename, origLink := renameNoReplaceFn, linkFileFn
	t.Cleanup(func() { renameNoReplaceFn, linkFileFn = origRename, origLink })
	renameNoReplaceFn = func(_, _ string) error { return syscall.ENOTSUP }
	linkFileFn = func(_, _ string) error { return syscall.ENOTSUP }

	err := RestoreNoClobberWithCopyCheckpoint(src, dst, func(os.FileInfo) error {
		if err := os.Rename(src, moved); err != nil {
			return err
		}
		return os.WriteFile(src, replacement, 0o600)
	})
	if err != nil {
		t.Fatalf("restore = %v", err)
	}
	if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("concurrent replacement at the source path was lost: %q, %v", got, err)
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("restored destination = %q, %v", got, err)
	}
	if got, err := os.ReadFile(moved); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("moved original = %q, %v", got, err)
	}
}

// Finding 8: the timestamp helper must work through the descriptor alone. Once
// the path no longer names the file, a path-based implementation fails, so this
// exercises the same guarantee the Linux copy fallback needs in a chroot that
// does not mount procfs.
func TestReview9BDescriptorTimestampWorksWithoutPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "copied")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write([]byte("thumbnail")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	want := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := setFileModTimeByDescriptor(f, want); err != nil {
		t.Fatalf("setFileModTimeByDescriptor on an unlinked file = %v", err)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(want) {
		t.Fatalf("descriptor mtime = %v, want %v", info.ModTime(), want)
	}
}
