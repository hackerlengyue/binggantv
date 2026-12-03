//go:build linux

package fileops

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Finding 8: the exclusive-copy fallback must preserve timestamps through the
// destination descriptor without depending on /proc/self/fd, so it keeps
// working in a Linux chroot that does not mount procfs.
func TestReview9BExclusiveCopyPreservesTimestampWithoutProcFd(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "stage.jpg"), filepath.Join(dir, "live.jpg")
	if err := os.WriteFile(src, []byte("aged-backup-thumbnail"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(src, want, want); err != nil {
		t.Fatal(err)
	}
	origRename, origLink := renameNoReplaceFn, linkFileFn
	t.Cleanup(func() { renameNoReplaceFn, linkFileFn = origRename, origLink })
	renameNoReplaceFn = func(_, _ string) error { return syscall.ENOTSUP }
	linkFileFn = func(_, _ string) error { return syscall.ENOTSUP }

	if err := RestoreNoClobber(src, dst); err != nil {
		t.Fatalf("restore without a path-based timestamp syscall = %v", err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("stat restored destination = %v", err)
	}
	if !info.ModTime().Equal(want) {
		t.Fatalf("restored destination mtime = %v, want %v", info.ModTime(), want)
	}
}
