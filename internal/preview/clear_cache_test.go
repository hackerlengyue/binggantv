package preview

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClearCacheSkipsInFlightTempFiles(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()

	fresh, err := os.CreateTemp(dir, ".tmp-active-*.jpg")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	stale := filepath.Join(dir, ".tmp-orphan.jpg")
	cached := mgr.diskPath("cached")
	for _, path := range []string{stale, cached} {
		if err := os.WriteFile(path, []byte("thumb"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-staleTempFileAge - time.Minute)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ClearCache(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fresh.Name()); err != nil {
		t.Errorf("active temp file was removed: %v", err)
	}
	for _, path := range []string{stale, cached} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("cache file %s survived: %v", path, err)
		}
	}
}
