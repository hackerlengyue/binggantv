//go:build windows

package preview

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Finding 9 (Windows): the file identity must come from the volume serial
// number and the 64-bit file index read through an open handle, so a distinct
// replacement with the same size and modification time never matches.
func TestReview10WindowsFileIdentityDistinguishesReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, thumbDiskName("station"))
	raw := []byte("rejected-frame-bytes")
	review9BWrite(t, path, raw)
	stamp, ok := thumbStampForPath(path)
	if !ok {
		t.Fatal("thumbStampForPath rejected a regular file")
	}
	if !stamp.hasID {
		t.Fatal("Windows file identity was not captured")
	}
	if stamp.dev == 0 && stamp.ino == 0 {
		t.Fatal("Windows file identity is empty")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	review9BWrite(t, path, []byte("replacement-frame!!!")[:len(raw)])
	stampTime := stamp.modTime
	if err := os.Chtimes(path, stampTime, stampTime); err != nil {
		t.Fatal(err)
	}
	if stamp.matchesPath(path) {
		t.Fatal("Windows stamp matched a distinct replacement with identical size and modification time")
	}
}

// Finding 10 (Windows): the lock file must be opened through the resolved path
// with its original case, while the in-process key comes from directory
// identity rather than the lowercased path.
func TestReview10WindowsDirectoryRefPreservesCaseAndUsesIdentity(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "PreviewCacheCase")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ref, err := thumbCacheDirRefOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(ref.path, "PreviewCacheCase") {
		t.Fatalf("lock path lost the directory's case: %q", ref.path)
	}
	if !strings.HasPrefix(ref.key, "id:") {
		t.Fatalf("in-process key = %q, want a directory identity", ref.key)
	}
	unlock, err := lockThumbCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if _, err := os.Lstat(filepath.Join(ref.path, thumbCacheLockName)); err != nil {
		t.Fatalf("lock file missing from the resolved path: %v", err)
	}
}
