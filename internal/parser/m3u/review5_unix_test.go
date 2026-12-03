//go:build darwin || linux

package m3u

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestReview5FinalMountCrossing(t *testing.T) {
	target := "/proc"
	if runtime.GOOS == "darwin" {
		target = "/System/Volumes/Preboot"
	}
	if _, err := os.Stat(target); err != nil {
		t.Skipf("mount fixture unavailable: %v", err)
	}
	// Simulate a mount arriving after the snapshot. In particular, the
	// /proc test must reach the final lookup instead of being rejected by
	// the initial filesystem allowlist.
	mounts := slices.DeleteFunc(playlistMountEntries(), func(entry playlistMountEntry) bool {
		return entry.mountPoint == target
	})
	if local, known := playlistMountTableLocal(target, mounts); !known || !local {
		t.Skipf("parent filesystem of %s is unavailable or outside the allowlist", target)
	}
	if _, err := playlistStatWithMounts(target, mounts); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("probe of mounted final component %s = %v, want permission error", target, err)
	}
}

func TestReview5DirectoryMountCrossing(t *testing.T) {
	mountPoint := "/dev/shm"
	if runtime.GOOS == "darwin" {
		mountPoint = "/System/Volumes/Preboot"
	}
	entries := playlistMountEntries()
	if !slices.ContainsFunc(entries, func(entry playlistMountEntry) bool {
		return entry.mountPoint == mountPoint
	}) {
		t.Skipf("mount fixture unavailable: %s", mountPoint)
	}
	target := filepath.Join(mountPoint, t.Name()+"-missing")
	if local, known := playlistMountTableLocal(target, entries); !known || !local {
		t.Skipf("mount fixture outside the allowlist: %s", mountPoint)
	}
	if _, err := playlistStatWithMounts(target, entries); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lookup below known mount = %v, want missing file", err)
	}
	entries = slices.DeleteFunc(entries, func(entry playlistMountEntry) bool {
		return entry.mountPoint == mountPoint
	})
	if _, err := playlistStatWithMounts(target, entries); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("lookup below unexpected mount = %v, want permission error", err)
	}
}
