//go:build !windows

package epg

// Codex Review #5 regression tests: opening a guide must never block on a
// non-regular file that replaced it after the preliminary stat.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func codex5MakeFIFO(t *testing.T, path string) {
	t.Helper()
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
}

// TestCodex5OpenReadShareDeleteRejectsFIFO proves the guide open is
// non-blocking and rejects an object that is not a regular file.
func TestCodex5OpenReadShareDeleteRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "guide-fifo")
	codex5MakeFIFO(t, path)

	done := make(chan error, 1)
	go func() {
		file, err := openReadShareDelete(path)
		if err == nil {
			file.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("openReadShareDelete opened a FIFO as a guide")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("openReadShareDelete blocked opening a FIFO")
	}
}

// TestCodex5GuideFIFOReplacementDoesNotBlockReadDisk proves readDisk fails
// immediately when a FIFO replaces the guide between the preliminary stat and
// the open, instead of holding the shared directory lock forever.
func TestCodex5GuideFIFOReplacementDoesNotBlockReadDisk(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "https://guide.example.com/fifo.xml"}
	key := guideCacheKey(spec)
	guidePath := codex5WriteGuide(t, dir, key)

	m.testBeforeGuideOpen = func(path string) {
		if path != guidePath {
			return
		}
		if err := os.Remove(guidePath); err != nil {
			t.Errorf("remove guide before open: %v", err)
			return
		}
		if err := unix.Mkfifo(guidePath, 0o600); err != nil {
			t.Errorf("replace guide with FIFO: %v", err)
		}
	}

	type result struct{ guide *Guide }
	done := make(chan result, 1)
	go func() {
		guide, _, _ := m.readDisk(context.Background(), spec, key)
		done <- result{guide: guide}
	}()
	select {
	case got := <-done:
		if got.guide != nil {
			t.Fatal("readDisk parsed a guide that was replaced by a FIFO")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("readDisk blocked opening a FIFO that replaced the guide")
	}
}
