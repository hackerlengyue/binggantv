//go:build !windows

package fileops

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRestoreNoClobberFallbackTiers(t *testing.T) {
	tiers := []struct {
		name  string
		setup func(t *testing.T)
	}{
		{
			name: "native_no_replace",
			setup: func(t *testing.T) {
				// Use default native no-replace rename (renamex_np/renameat2).
			},
		},
		{
			name: "hardlink_fallback",
			setup: func(t *testing.T) {
				origRename := renameNoReplaceFn
				t.Cleanup(func() { renameNoReplaceFn = origRename })
				renameNoReplaceFn = func(src, dst string) error { return syscall.ENOTSUP }
			},
		},
		{
			name: "excl_copy_fallback_exfat",
			setup: func(t *testing.T) {
				origRename := renameNoReplaceFn
				origLink := linkFileFn
				t.Cleanup(func() {
					renameNoReplaceFn = origRename
					linkFileFn = origLink
				})
				renameNoReplaceFn = func(src, dst string) error { return syscall.ENOTSUP }
				linkFileFn = func(oldname, newname string) error { return syscall.ENOTSUP }
			},
		},
	}

	for _, tc := range tiers {
		t.Run(tc.name+"/free_dest", func(t *testing.T) {
			tc.setup(t)
			dir := t.TempDir()
			src := filepath.Join(dir, "backup.jpg")
			dst := filepath.Join(dir, "live.jpg")
			if err := os.WriteFile(src, []byte("recovered-bytes"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := RestoreNoClobber(src, dst); err != nil {
				t.Fatalf("RestoreNoClobber = %v", err)
			}
			if got, err := os.ReadFile(dst); err != nil || string(got) != "recovered-bytes" {
				t.Fatalf("dst = %q, %v", got, err)
			}
			if _, err := os.Stat(src); !os.IsNotExist(err) {
				t.Fatalf("src survived restore: %v", err)
			}
		})

		t.Run(tc.name+"/collision", func(t *testing.T) {
			tc.setup(t)
			dir := t.TempDir()
			src := filepath.Join(dir, "backup.jpg")
			dst := filepath.Join(dir, "live.jpg")
			if err := os.WriteFile(src, []byte("stale-backup"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte("live-winner"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := RestoreNoClobber(src, dst)
			if !errors.Is(err, os.ErrExist) {
				t.Fatalf("RestoreNoClobber collision = %v, want os.ErrExist", err)
			}
			if got, err := os.ReadFile(dst); err != nil || string(got) != "live-winner" {
				t.Fatalf("live dst clobbered: %q, %v", got, err)
			}
			if got, err := os.ReadFile(src); err != nil || string(got) != "stale-backup" {
				t.Fatalf("src disturbed on collision: %q, %v", got, err)
			}
		})
	}
}

// TestRestoreNoClobberIgnoresSourceUnlinkedDuringCleanup pins the TOCTOU
// window between the source-identity check and the unlink: when a concurrent
// cleaner removes src in that window, dst is already fully published, so the
// vanished source must not turn the restore into a reported failure.
func TestRestoreNoClobberIgnoresSourceUnlinkedDuringCleanup(t *testing.T) {
	tiers := []struct {
		name  string
		setup func(t *testing.T)
	}{
		{
			name: "hardlink_fallback",
			setup: func(t *testing.T) {
				origRename := renameNoReplaceFn
				t.Cleanup(func() { renameNoReplaceFn = origRename })
				renameNoReplaceFn = func(_, _ string) error { return syscall.ENOTSUP }
			},
		},
		{
			name: "excl_copy_fallback",
			setup: func(t *testing.T) {
				origRename, origLink := renameNoReplaceFn, linkFileFn
				t.Cleanup(func() { renameNoReplaceFn, linkFileFn = origRename, origLink })
				renameNoReplaceFn = func(_, _ string) error { return syscall.ENOTSUP }
				linkFileFn = func(_, _ string) error { return syscall.ENOTSUP }
			},
		},
	}
	for _, tc := range tiers {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			origRemove := removeFileFn
			t.Cleanup(func() { removeFileFn = origRemove })
			removeFileFn = func(string) error { return os.ErrNotExist }

			dir := t.TempDir()
			src := filepath.Join(dir, "backup.jpg")
			dst := filepath.Join(dir, "live.jpg")
			if err := os.WriteFile(src, []byte("recovered-bytes"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := RestoreNoClobber(src, dst); err != nil {
				t.Fatalf("a source unlinked during cleanup failed the restore: %v", err)
			}
			if got, err := os.ReadFile(dst); err != nil || string(got) != "recovered-bytes" {
				t.Fatalf("restored dst = %q, %v", got, err)
			}
		})
	}
}

func TestRestoreNoClobberCheckpointsBeforeExclusiveCopy(t *testing.T) {
	dir := t.TempDir()
	stage, live := filepath.Join(dir, "stage"), filepath.Join(dir, "live")
	const frame = "synced staging data"
	if err := os.WriteFile(stage, []byte(frame), 0o600); err != nil {
		t.Fatal(err)
	}
	origRename, origLink := renameNoReplaceFn, linkFileFn
	t.Cleanup(func() { renameNoReplaceFn, linkFileFn = origRename, origLink })
	renameNoReplaceFn = func(_, _ string) error { return syscall.ENOTSUP }
	linkFileFn = func(_, _ string) error { return syscall.ENOTSUP }

	stop := errors.New("checkpoint unavailable")
	err := RestoreNoClobberWithCopyCheckpoint(stage, live, func(info os.FileInfo) error {
		if info == nil {
			t.Fatal("checkpoint did not receive created destination FileInfo")
		}
		if info.Size() != 0 {
			t.Fatalf("exclusive copy wrote %d bytes before checkpoint", info.Size())
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("restore returned %v, want checkpoint error", err)
	}
	if _, err := os.Lstat(live); !os.IsNotExist(err) {
		t.Fatalf("failed checkpoint left empty destination behind: %v", err)
	}
	if got, err := os.ReadFile(stage); err != nil || string(got) != frame {
		t.Fatalf("failed checkpoint lost staging bytes: %q, %v", got, err)
	}
}

func TestRestoreNoClobberExclusiveCopyPreservesModTime(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, "stage.jpg")
	live := filepath.Join(dir, "live.jpg")
	const frame = "aged-backup-thumbnail"
	if err := os.WriteFile(stage, []byte(frame), 0o600); err != nil {
		t.Fatal(err)
	}
	wantModTime := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(stage, wantModTime, wantModTime); err != nil {
		t.Fatal(err)
	}

	origRename, origLink := renameNoReplaceFn, linkFileFn
	t.Cleanup(func() { renameNoReplaceFn, linkFileFn = origRename, origLink })
	renameNoReplaceFn = func(_, _ string) error { return syscall.ENOTSUP }
	linkFileFn = func(_, _ string) error { return syscall.ENOTSUP }

	checkpointCalled := false
	err := RestoreNoClobberWithCopyCheckpoint(stage, live, func(info os.FileInfo) error {
		if info == nil || info.Size() != 0 {
			t.Fatalf("unexpected FileInfo in checkpoint: %v", info)
		}
		checkpointCalled = true
		return nil
	})
	if err != nil {
		t.Fatalf("RestoreNoClobberWithCopyCheckpoint = %v", err)
	}
	if !checkpointCalled {
		t.Fatal("exclusive-copy fallback did not invoke checkpoint")
	}
	info, err := os.Lstat(live)
	if err != nil {
		t.Fatalf("stat restored live = %v", err)
	}
	if !info.ModTime().Equal(wantModTime) {
		t.Fatalf("restored live mtime = %v, want %v", info.ModTime(), wantModTime)
	}
	if got, err := os.ReadFile(live); err != nil || string(got) != frame {
		t.Fatalf("restored live bytes = %q, %v", got, err)
	}
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		t.Fatalf("stage file survived restore: %v", err)
	}
}

func TestRestoreNoClobberExclusiveCopyCollisionSkipsCheckpoint(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, "stage.jpg")
	live := filepath.Join(dir, "live.jpg")
	if err := os.WriteFile(stage, []byte("old-backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, []byte("external-winner"), 0o600); err != nil {
		t.Fatal(err)
	}

	origRename, origLink := renameNoReplaceFn, linkFileFn
	t.Cleanup(func() { renameNoReplaceFn, linkFileFn = origRename, origLink })
	renameNoReplaceFn = func(_, _ string) error { return syscall.ENOTSUP }
	linkFileFn = func(_, _ string) error { return syscall.ENOTSUP }

	checkpointCalled := false
	err := RestoreNoClobberWithCopyCheckpoint(stage, live, func(os.FileInfo) error {
		checkpointCalled = true
		return nil
	})
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("RestoreNoClobberWithCopyCheckpoint = %v, want os.ErrExist", err)
	}
	if checkpointCalled {
		t.Fatal("checkpoint was called despite O_EXCL collision with an existing destination")
	}
	if got, err := os.ReadFile(live); err != nil || string(got) != "external-winner" {
		t.Fatalf("existing destination clobbered: %q, %v", got, err)
	}
}

func TestReview8ExclusiveCopyRejectsReplacedDestination(t *testing.T) {
	dir := t.TempDir()
	stage, live := filepath.Join(dir, "stage"), filepath.Join(dir, "live")
	moved := filepath.Join(dir, "moved")
	sourceTime := time.Now().Add(-4 * time.Hour).Truncate(time.Second)
	winnerTime := sourceTime.Add(time.Hour)
	if err := os.WriteFile(stage, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stage, sourceTime, sourceTime); err != nil {
		t.Fatal(err)
	}
	origRename, origLink := renameNoReplaceFn, linkFileFn
	t.Cleanup(func() { renameNoReplaceFn, linkFileFn = origRename, origLink })
	renameNoReplaceFn = func(_, _ string) error { return syscall.ENOTSUP }
	linkFileFn = func(_, _ string) error { return syscall.ENOTSUP }
	called := false
	err := RestoreNoClobberWithCopyCheckpoint(stage, live, func(os.FileInfo) error {
		called = true
		if err := os.Rename(live, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(live, []byte("external winner"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(live, winnerTime, winnerTime); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	if !called || err == nil {
		t.Errorf("exclusive copy reported success after replacement: called=%t err=%v", called, err)
	}
	if info, err := os.Lstat(live); err != nil || !info.ModTime().Equal(winnerTime) {
		t.Errorf("external winner's timestamp changed: info=%v err=%v", info, err)
	}
	if got, err := os.ReadFile(live); err != nil || string(got) != "external winner" {
		t.Errorf("external winner's bytes changed: %q, %v", got, err)
	}
	if got, err := os.ReadFile(stage); err != nil || string(got) != "backup" {
		t.Errorf("failed restore lost staging data: %q, %v", got, err)
	}
}

func TestReview8ExclusiveCopyRecordsIntentBeforeCreatingLive(t *testing.T) {
	dir := t.TempDir()
	stage, live := filepath.Join(dir, "stage"), filepath.Join(dir, "live")
	if err := os.WriteFile(stage, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	origRename, origLink := renameNoReplaceFn, linkFileFn
	t.Cleanup(func() { renameNoReplaceFn, linkFileFn = origRename, origLink })
	renameNoReplaceFn = func(_, _ string) error { return syscall.ENOTSUP }
	linkFileFn = func(_, _ string) error { return syscall.ENOTSUP }

	prepared, checkpointed := false, false
	err := RestoreNoClobberWithCopyRecovery(stage, live, func() error {
		if _, err := os.Lstat(live); !os.IsNotExist(err) {
			t.Fatalf("live path exists before recovery can identify it: %v", err)
		}
		prepared = true
		return nil
	}, func(owner os.FileInfo) error {
		info, err := os.Lstat(live)
		if !prepared || err != nil || !os.SameFile(owner, info) || info.Size() != 0 {
			t.Fatalf("ownership checkpoint did not follow intent and creation: prepared=%t info=%v err=%v", prepared, info, err)
		}
		checkpointed = true
		return nil
	})
	if err != nil || !checkpointed {
		t.Fatalf("exclusive copy = %v, checkpointed = %t", err, checkpointed)
	}
	if got, err := os.ReadFile(live); err != nil || string(got) != "backup" {
		t.Fatalf("live = %q, %v", got, err)
	}
}
