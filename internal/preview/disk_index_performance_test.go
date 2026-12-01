package preview

import (
	"image"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestThumbnailReplacementsAndEvictionUseDiskIndex(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	write := func(path string, size int, stamp time.Time) {
		t.Helper()
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, thumbDiskName("old")), 10, now.Add(-time.Hour))
	write(filepath.Join(dir, thumbDiskName("replace")), 10, now.Add(-2*time.Hour))
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()

	scans := 0
	mgr.mu.Lock()
	mgr.testScanDiskNames = func(dir string) (map[string]struct{}, error) {
		scans++
		return scanDiskThumbNames(dir)
	}
	mgr.maxDiskFiles = 2
	mgr.maxDiskBytes = 26
	gen := mgr.gen
	mgr.mu.Unlock()

	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	commit := func(key string, size int, stamp time.Time) string {
		t.Helper()
		tmp := filepath.Join(dir, ".tmp-capture.jpg")
		write(tmp, size, stamp)
		path, ok := mgr.commitDiskThumbIfGen(key, img, tmp, 1, 1, gen)
		if !ok || path == "" {
			t.Fatalf("thumbnail commit for %q failed (path %q)", key, path)
		}
		return path
	}
	assertTotals := func(files int, bytes int64) {
		t.Helper()
		if len(mgr.diskEntries) != files || mgr.diskBytes != bytes {
			t.Fatalf("index has %d files and %d bytes, want %d files and %d bytes", len(mgr.diskEntries), mgr.diskBytes, files, bytes)
		}
	}
	assertTotals(2, 20)

	replaced := commit("replace", 16, now.Add(time.Minute))
	assertTotals(2, 26)
	commit("replace", 14, now.Add(2*time.Minute))
	assertTotals(2, 24)

	// The new entry has the earliest timestamp. The eviction must skip it
	// and use the updated timestamps of the two existing entries.
	added := commit("new", 12, now.Add(-3*time.Hour))
	assertTotals(2, 26)
	if _, err := os.Stat(filepath.Join(dir, thumbDiskName("old"))); !os.IsNotExist(err) {
		t.Fatalf("oldest eligible thumbnail survived: %v", err)
	}
	for _, path := range []string{replaced, added} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("thumbnail %s did not survive eviction: %v", filepath.Base(path), err)
		}
	}
	if scans != 0 {
		t.Fatalf("replacement and eviction caused %d directory scans, want 0", scans)
	}

	if err := os.Remove(added); err != nil {
		t.Fatal(err)
	}
	for i := mgr.diskSinceReconcile; i < diskCacheReconcileEvery; i++ {
		commit("replace", 14, now)
	}
	assertTotals(1, 14)
	if scans != 1 {
		t.Fatalf("periodic reconciliation ran %d scans, want 1", scans)
	}
}

func TestThumbnailDecodeCannotRestoreEvictedDiskIndexEntry(t *testing.T) {
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	path := filepath.Join(dir, thumbDiskName("loaded"))
	other := filepath.Join(dir, thumbDiskName("kept"))
	for _, file := range []string{path, other} {
		if err := os.WriteFile(file, []byte("thumbnail"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()

	mgr.mu.Lock()
	snap := thumbDiskSnapshot{gen: mgr.gen, keyVer: mgr.thumbVer[filepath.Base(path)], epoch: mgr.thumbVerEpoch}
	mgr.mu.Unlock()
	mgr.diskMu.Lock()
	mgr.evictDiskCacheLocked(filepath.Base(other), 1, maxDiskCacheBytes)
	mgr.diskMu.Unlock()

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file still exists after eviction: %v", err)
	}
	if _, ok := mgr.finishDiskThumbLoad("loaded", img, path, time.Now(), snap); ok {
		t.Fatal("decode started before eviction restored the disk entry")
	}
	mgr.mu.Lock()
	_, indexed := mgr.diskKeys[filepath.Base(path)]
	mgr.mu.Unlock()
	if indexed {
		t.Fatal("evicted file remains indexed")
	}
}
