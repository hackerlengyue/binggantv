//go:build !windows

package preview

import (
	"image/color"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReview4StartupFailsClosedWhenEntriesCannotBeInspected(t *testing.T) {
	dir := t.TempDir()
	const key = "station"
	live := filepath.Join(dir, thumbDiskName(key))
	if err := os.WriteFile(live, makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(thumbPendingName(live), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := os.Chmod(dir, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadDir(dir); err != nil {
		t.Fatalf("test needs directory enumeration: %v", err)
	}
	if _, err := os.Lstat(thumbPendingName(live)); !os.IsPermission(err) {
		t.Skipf("directory search permission is not enforced: %v", err)
	}
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if m.recoveryOK.Load() {
		t.Error("startup opened disk access after failing to inspect an enumerated entry")
	}
	if img, ok := m.GetThumbnail(key); ok || img != nil {
		t.Error("interrupted thumbnail became readable when search permission returned")
	}
}
