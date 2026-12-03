//go:build !windows

package preview

import (
	"bytes"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Finding 2: when the shared lock file cannot be opened (for example a 0400
// lock file in an otherwise writable directory), the startup fallback must be
// scan-only. It must never delete or rewrite a frame it did not inspect under
// the lock; transaction-marked frames are refused at read time instead.
func TestReview10ReadOnlyLockFallbackDoesNotMutateCache(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open the lock file despite its mode")
	}
	dir := t.TempDir()
	const key = "station"
	live := filepath.Join(dir, thumbDiskName(key))
	pending := thumbPendingName(live)
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	review9BWrite(t, live, raw)
	review9BWrite(t, pending, nil)
	lockPath := filepath.Join(dir, thumbCacheLockName)
	review9BWrite(t, lockPath, nil)
	if err := os.Chmod(lockPath, 0o400); err != nil {
		t.Fatal(err)
	}
	if f, err := os.OpenFile(lockPath, os.O_RDWR, 0); err == nil {
		_ = f.Close()
		t.Skip("lock file write permission is not enforced")
	}

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	if !m.recoveryOK.Load() {
		t.Fatal("read-only fallback did not inspect the cache directory")
	}
	if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("unlocked fallback mutated the live frame: %d bytes, %v", len(got), err)
	}
	if _, err := os.Lstat(pending); err != nil {
		t.Fatalf("unlocked fallback removed a transaction marker: %v", err)
	}
	if thumbPathExists(thumbRejectedName(live)) {
		t.Fatal("unlocked fallback wrote a rejection marker")
	}
	if img, ok := m.GetThumbnail(key); ok || img != nil {
		t.Fatal("transaction-marked frame was served without the shared lock")
	}
}

// Finding 10: the in-process lock key must be directory identity, not a
// normalized path, while OS operations keep the resolved path case. Different
// spellings of the same directory (a symlink) must share one mutex.
func TestReview10DirectoryRefUsesIdentity(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "PreviewCacheCase")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ref, err := thumbCacheDirRefOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ref.path != resolved {
		t.Fatalf("lock path = %q, want resolved path %q", ref.path, resolved)
	}
	if !strings.HasSuffix(ref.path, "PreviewCacheCase") {
		t.Fatalf("resolved lock path lost the directory's case: %q", ref.path)
	}
	if !strings.HasPrefix(ref.key, "id:") {
		t.Fatalf("in-process key = %q, want a directory identity", ref.key)
	}

	link := filepath.Join(t.TempDir(), "preview-cache-link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	linked, err := thumbCacheDirRefOf(link)
	if err != nil {
		t.Fatal(err)
	}
	if linked.key != ref.key {
		t.Fatalf("symlinked directory key = %q, want %q", linked.key, ref.key)
	}
}
