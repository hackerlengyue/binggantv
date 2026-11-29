package epg

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRound62WarmFromDiskDiscardsSupersededEntry verifies that when a cache
// invalidation (ClearCache or DeleteCacheEntry) advances the key generation
// while warmFromDisk is reading from disk, warmFromDisk returns (nil, false)
// instead of handing the stale entry back to runLoad to republish.
func TestRound62WarmFromDiskDiscardsSupersededEntry(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "http://example.test/guide.xml"}
	key := guideCacheKey(spec)
	xmlBody := []byte(`<?xml version="1.0"?><tv><channel id="c1"><display-name>C1</display-name></channel><programme start="20261128100000 +0000" stop="20261128110000 +0000" channel="c1"><title>Old</title></programme></tv>`)
	if err := os.WriteFile(filepath.Join(dir, key+".xml"), xmlBody, 0o600); err != nil {
		t.Fatal(err)
	}

	m.warmDiskHook = func() {
		// Invalidate the key while warmFromDisk is mid-read.
		m.DeleteCacheEntry(spec.URL)
	}

	got, ok := m.warmFromDisk(context.Background(), spec, key)
	if ok || got != nil {
		t.Fatalf("warmFromDisk returned superseded entry (%v, %t); want (nil, false)", got, ok)
	}
}

// TestRound62RemoveObsoleteSidecarsPreservesHopsBackup verifies that
// removeObsoleteSidecarsLocked never deletes key.hops.bak before the
// replacement guide atomically replaces dst.
func TestRound62RemoveObsoleteSidecarsPreservesHopsBackup(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	key := "deadbeef"
	bakPath := filepath.Join(dir, key+hopsBackupSuffix)
	stalePath := filepath.Join(dir, key+".obsolete")
	if err := os.WriteFile(bakPath, []byte(`{"https://a.test":"http://proxy:8080"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stalePath, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}

	m.diskMu.Lock()
	_ = m.removeObsoleteSidecarsLocked(key, false)
	m.diskMu.Unlock()

	if _, err := os.Stat(bakPath); err != nil {
		t.Fatalf("removeObsoleteSidecarsLocked removed %s prematurely: %v", bakPath, err)
	}
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("removeObsoleteSidecarsLocked did not remove %s: err=%v", stalePath, err)
	}
}
