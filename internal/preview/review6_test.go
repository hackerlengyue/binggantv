package preview

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestReview6UnsyncedRecheckpointRollsBackLiveBeforeRestart covers Finding #1:
// when sync-unmark fails and recheckpointing the pending marker cannot
// establish durability (sync-marker or sync-checkpoint fails, or dir sync is
// unsupported), the commit must roll back the unverified live frame immediately
// even if the unsynced replacement marker is visible on disk, so a power loss
// that drops the unsynced replacement marker cannot cause a new Manager to
// serve the unverified frame.
func TestReview6UnsyncedRecheckpointRollsBackLiveBeforeRestart(t *testing.T) {
	cases := []struct {
		name               string
		hasPrior           bool
		failRecheckStep    string
		unsupportedDirSync bool
	}{
		{name: "new_frame_sync_unmark_and_sync_marker_eio", hasPrior: false, failRecheckStep: "sync-marker"},
		{name: "new_frame_sync_unmark_and_sync_checkpoint_eio", hasPrior: false, failRecheckStep: "sync-checkpoint"},
		{name: "overwrite_sync_unmark_and_sync_marker_eio", hasPrior: true, failRecheckStep: "sync-marker"},
		{name: "overwrite_sync_unmark_and_sync_checkpoint_eio", hasPrior: true, failRecheckStep: "sync-checkpoint"},
		{name: "new_frame_sync_unmark_and_unsupported_recheckpoint_dir_sync", hasPrior: false, unsupportedDirSync: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origSyncDir := syncDirectoryFn
			t.Cleanup(func() { syncDirectoryFn = origSyncDir })
			syncDirectoryFn = func(string) (bool, error) { return true, nil }

			dir := t.TempDir()
			m := NewManager(dir, "", 1, time.Second)
			t.Cleanup(m.CancelAll)
			m.WaitDiskIndexReady()

			const key = "station"
			var priorRaw []byte
			if tc.hasPrior {
				priorRaw = seedIndexedThumbnail(t, m, key)
			}
			live := m.diskPath(key)
			pending := thumbPendingName(live)
			stage := filepath.Join(dir, ".tmp-capture.jpg")
			freshRaw := makeRound54JPEGBytes(t, 4, 4, color.RGBA{B: 255, A: 255})
			if err := os.WriteFile(stage, freshRaw, 0o600); err != nil {
				t.Fatal(err)
			}

			sawUnmark := false
			sawRecheckFail := false
			m.testDiskPublishOp = func(op, _, _ string) error {
				switch op {
				case "sync-unmark":
					if !sawUnmark {
						sawUnmark = true
						if tc.unsupportedDirSync {
							syncDirectoryFn = func(string) (bool, error) { return false, nil }
							sawRecheckFail = true
						}
						return syscall.EIO
					}
				case tc.failRecheckStep:
					if sawUnmark && !sawRecheckFail {
						sawRecheckFail = true
						return syscall.EIO
					}
				}
				return nil
			}

			img := image.NewRGBA(image.Rect(0, 0, 4, 4))
			path, ok := m.commitDiskThumbIfGen(key, img, stage, 4, 4, m.gen)
			m.testDiskPublishOp = nil
			syncDirectoryFn = func(string) (bool, error) { return true, nil }

			if !sawUnmark || !sawRecheckFail {
				t.Fatalf("injected faults not both hit: sawUnmark=%t sawRecheckFail=%t", sawUnmark, sawRecheckFail)
			}
			if !ok || path != "" {
				t.Fatalf("commit = %q, %t; want memory-only success", path, ok)
			}
			if got, ok := m.GetMemoryThumbnail(key); !ok || got != img {
				t.Fatal("commit did not store image in memory")
			}

			// Model a crash / power loss that preserved the original unlink of
			// pending and the live publish, while losing the unsynced
			// replacement pending marker.
			_ = os.Remove(pending)

			restarted := NewManager(dir, "", 1, time.Second)
			t.Cleanup(restarted.CancelAll)
			restarted.WaitDiskIndexReady()

			if tc.hasPrior {
				gotRaw, err := os.ReadFile(live)
				if err != nil || !bytes.Equal(gotRaw, priorRaw) {
					t.Fatalf("restart served unverified or wrong frame after unsynced recheckpoint loss: len=%d err=%v", len(gotRaw), err)
				}
				if gotImg, ok := restarted.GetThumbnail(key); !ok || gotImg.Bounds().Dx() != 2 {
					t.Fatalf("restart did not serve prior 2x2 frame: %v, %t", gotImg, ok)
				}
			} else {
				if _, err := os.Lstat(live); !os.IsNotExist(err) {
					t.Fatalf("restart kept unverified live file after unsynced recheckpoint loss: %v", err)
				}
				if gotImg, ok := restarted.GetThumbnail(key); ok || gotImg != nil {
					t.Fatalf("restart served unverified frame that returned memory-only success: %v, %t", gotImg, ok)
				}
			}
		})
	}
}

// TestReview6RetryDoesNotBypassFailedBackupRemovalBarrier covers Finding #2:
// once eviction or ClearCache unlinks a backup and fails its directory sync
// barrier, a retry (when the backup now appears absent) must NOT skip the
// backup-removal barrier and delete the live file under persistent sync errors.
func TestReview6RetryDoesNotBypassFailedBackupRemovalBarrier(t *testing.T) {
	t.Run("eviction_retry_under_persistent_dir_sync_error", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return true, nil }

		dir := t.TempDir()
		now := time.Now()
		oldKey, keepKey := "old", "keep"
		oldLive := filepath.Join(dir, thumbDiskName(oldKey))
		oldBackup := thumbBackupName(oldLive)
		keepLive := filepath.Join(dir, thumbDiskName(keepKey))
		oldRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		keepRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})

		for p, data := range map[string][]byte{oldLive: oldRaw, oldBackup: oldRaw, keepLive: keepRaw} {
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(oldLive, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}

		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		syncCalls := 0
		m.testDiskPublishOp = func(op, _, _ string) error {
			if op == "sync-evict-backup" {
				syncCalls++
				return syscall.EIO
			}
			return nil
		}

		// Attempt 1: unlinks backup, fails sync-evict-backup, keeps live.
		m.diskMu.Lock()
		m.evictDiskCacheLocked(filepath.Base(keepLive), 1, maxDiskCacheBytes)
		m.diskMu.Unlock()

		if _, err := os.Lstat(oldBackup); !os.IsNotExist(err) {
			t.Fatalf("expected backup unlinked on attempt 1, stat err=%v", err)
		}
		if got, err := os.ReadFile(oldLive); err != nil || !bytes.Equal(got, oldRaw) {
			t.Fatalf("live file deleted on attempt 1 despite backup sync failure: len=%d err=%v", len(got), err)
		}

		// Attempt 2: backup now appears absent, sync-evict-backup STILL fails;
		// live MUST STILL be preserved!
		m.diskMu.Lock()
		m.evictDiskCacheLocked(filepath.Base(keepLive), 1, maxDiskCacheBytes)
		m.diskMu.Unlock()

		if syncCalls < 2 {
			t.Fatalf("retry bypassed sync-evict-backup barrier: syncCalls=%d, want >=2", syncCalls)
		}
		if got, err := os.ReadFile(oldLive); err != nil || !bytes.Equal(got, oldRaw) {
			t.Fatalf("live file deleted on retry despite persistent backup sync failure: len=%d err=%v", len(got), err)
		}
		m.diskMu.RLock()
		_, stillIndexed := m.diskEntries[filepath.Base(oldLive)]
		m.diskMu.RUnlock()
		if !stillIndexed {
			t.Fatal("live file dropped from disk index while still protected by unflushed backup unlink")
		}

		// Attempt 3: once directory sync recovers, eviction succeeds.
		m.testDiskPublishOp = nil
		m.diskMu.Lock()
		m.evictDiskCacheLocked(filepath.Base(keepLive), 1, maxDiskCacheBytes)
		m.diskMu.Unlock()

		if _, err := os.Lstat(oldLive); !os.IsNotExist(err) {
			t.Fatalf("live file was not evicted once backup sync recovered: %v", err)
		}
	})

	t.Run("clear_cache_retry_under_persistent_dir_sync_error", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return true, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const key = "station"
		raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		live := m.diskPath(key)
		backup := thumbBackupName(live)
		rejected := thumbRejectedName(live)
		for p, data := range map[string][]byte{live: raw, backup: raw, rejected: nil} {
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		m.mu.Lock()
		if m.diskRejected == nil {
			m.diskRejected = make(map[string]struct{})
		}
		m.diskRejected[filepath.Base(live)] = struct{}{}
		m.mu.Unlock()

		syncCalls := 0
		m.testDiskPublishOp = func(op, _, _ string) error {
			if op == "sync-clear-backups" {
				syncCalls++
				return syscall.EIO
			}
			return nil
		}

		// Attempt 1: unlinks backup, fails sync-clear-backups, preserves live and rejected.
		if err := m.ClearCache(); !errors.Is(err, syscall.EIO) {
			t.Fatalf("attempt 1 ClearCache err = %v, want syscall.EIO", err)
		}
		if _, err := os.Lstat(backup); !os.IsNotExist(err) {
			t.Fatalf("expected backup unlinked on attempt 1, stat err=%v", err)
		}
		if _, err := os.Lstat(live); err != nil {
			t.Fatalf("live removed on attempt 1: %v", err)
		}
		if _, err := os.Lstat(rejected); err != nil {
			t.Fatalf("rejected marker removed on attempt 1: %v", err)
		}

		// Attempt 2: backup now appears absent, sync-clear-backups STILL fails;
		// live and rejected MUST STILL be preserved!
		if err := m.ClearCache(); !errors.Is(err, syscall.EIO) {
			t.Fatalf("attempt 2 ClearCache err = %v, want syscall.EIO", err)
		}
		if syncCalls < 2 {
			t.Fatalf("ClearCache retry bypassed sync-clear-backups barrier: syncCalls=%d, want >=2", syncCalls)
		}
		if _, err := os.Lstat(live); err != nil {
			t.Fatalf("live removed on ClearCache retry despite persistent backup sync failure: %v", err)
		}
		if _, err := os.Lstat(rejected); err != nil {
			t.Fatalf("rejected marker removed on ClearCache retry despite persistent backup sync failure: %v", err)
		}
		if m.diskKeysReady.Load() {
			t.Fatal("diskKeysReady remained true after failed ClearCache retry")
		}
		m.mu.Lock()
		_, stillRejected := m.diskRejected[filepath.Base(live)]
		m.mu.Unlock()
		if !stillRejected {
			t.Fatal("diskRejected cleared despite surviving rejected file on retry")
		}

		// Attempt 3: once directory sync recovers, ClearCache succeeds cleanly.
		m.testDiskPublishOp = nil
		if err := m.ClearCache(); err != nil {
			t.Fatalf("attempt 3 ClearCache err = %v, want nil", err)
		}
		for _, p := range []string{live, rejected} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Fatalf("%s survived ClearCache after sync recovery: %v", filepath.Base(p), err)
			}
		}
	})

	t.Run("cross_operation_eviction_honors_failed_clear_backup_barrier", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return true, nil }

		dir := t.TempDir()
		now := time.Now()
		oldKey, keepKey := "old", "keep"
		oldLive := filepath.Join(dir, thumbDiskName(oldKey))
		oldBackup := thumbBackupName(oldLive)
		keepLive := filepath.Join(dir, thumbDiskName(keepKey))
		raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		for _, p := range []string{oldLive, oldBackup, keepLive} {
			if err := os.WriteFile(p, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(oldLive, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}

		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		m.testDiskPublishOp = func(op, _, _ string) error {
			if op == "sync-clear-backups" || op == "sync-evict-backup" {
				return syscall.EIO
			}
			return nil
		}
		if err := m.ClearCache(); !errors.Is(err, syscall.EIO) {
			t.Fatalf("ClearCache err = %v, want syscall.EIO", err)
		}
		if _, err := os.Lstat(oldBackup); !os.IsNotExist(err) {
			t.Fatalf("expected backup unlinked during ClearCache, err=%v", err)
		}

		// Re-install disk index and attempt eviction while sync-evict-backup fails;
		// oldLive must NOT be deleted without a durable barrier.
		m.diskMu.Lock()
		m.installDiskIndexLocked(false)
		m.evictDiskCacheLocked(filepath.Base(keepLive), 1, maxDiskCacheBytes)
		m.diskMu.Unlock()
		m.testDiskPublishOp = nil

		if _, err := os.Lstat(oldLive); err != nil {
			t.Fatalf("eviction deleted oldLive despite unflushed backup unlink from ClearCache: %v", err)
		}
	})
}

// ClearCache still removes plain live files where directory sync is unavailable.
func TestReview6ClearPlainLiveWithoutDirectorySync(t *testing.T) {
	setTestDirectorySyncSupport(t, false)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	live := m.diskPath("plain")
	review8Write(t, live, []byte("x"))
	if err := m.ClearCache(); err != nil {
		t.Fatalf("ClearCache with only plain live file: %v", err)
	}
	if _, err := os.Lstat(live); !os.IsNotExist(err) {
		t.Fatalf("plain live file survived ClearCache: %v", err)
	}
}

// TestReview6RecoveryDoesNotExceedQuotaBeforeCommitAdmission covers Finding #4:
// with a 1-file, 1-byte quota, committing a 1-byte entry, introducing a plain
// backup for a second key, and committing that second key with a 2-byte stage
// must return memory-only success without restoring the second live file past
// quota, and CacheStats must never exceed 1 live file / 1 byte.
func TestReview6RecoveryDoesNotExceedQuotaBeforeCommitAdmission(t *testing.T) {
	t.Run("oversized_stage_with_plain_backup_respects_1file_1byte_quota", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return true, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		m.mu.Lock()
		m.maxDiskFiles = 1
		m.maxDiskBytes = 1
		m.mu.Unlock()

		// 1. Commit a 1-byte entry for key1.
		stage1 := filepath.Join(dir, ".tmp-key1.jpg")
		if err := os.WriteFile(stage1, []byte("a"), 0o600); err != nil {
			t.Fatal(err)
		}
		live1 := m.diskPath("key1")
		img1 := image.NewRGBA(image.Rect(0, 0, 2, 2))
		if path, ok := m.commitDiskThumbIfGen("key1", img1, stage1, 2, 2, m.gen); !ok || path != live1 {
			t.Fatalf("key1 commit = %q, %t; want disk commit to %q", path, ok, live1)
		}
		if files, totalBytes := m.CacheStats(); files != 1 || totalBytes != 1 {
			t.Fatalf("after key1 commit: CacheStats = (%d, %d), want (1, 1)", files, totalBytes)
		}

		// 2. Introduce a plain 1-byte backup for key2 (no live2, no markers).
		live2 := m.diskPath("key2")
		backup2 := thumbBackupName(live2)
		if err := os.WriteFile(backup2, []byte("b"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 3. Commit key2 with a 2-byte stage (exceeds 1-byte quota).
		stage2 := filepath.Join(dir, ".tmp-key2.jpg")
		if err := os.WriteFile(stage2, []byte("cc"), 0o600); err != nil {
			t.Fatal(err)
		}
		img2 := image.NewRGBA(image.Rect(0, 0, 3, 3))
		path2, ok := m.commitDiskThumbIfGen("key2", img2, stage2, 3, 3, m.gen)
		if !ok || path2 != "" {
			t.Fatalf("key2 commit = %q, %t; want memory-only success", path2, ok)
		}
		if got, ok := m.GetMemoryThumbnail("key2"); !ok || got != img2 {
			t.Fatal("key2 did not fall back to memory cache")
		}

		// CacheStats MUST NOT exceed the 1-file, 1-byte quota.
		files, totalBytes := m.CacheStats()
		if files > 1 || totalBytes > 1 {
			t.Fatalf("CacheStats exceeded quota: got (%d files, %d bytes), want <= (1, 1)", files, totalBytes)
		}
		if _, err := os.Lstat(live2); !os.IsNotExist(err) {
			t.Fatalf("plain backup for key2 was restored past quota: stat err=%v", err)
		}
		if _, err := os.Lstat(live1); err != nil {
			t.Fatalf("key1 live file disappeared unexpectedly: %v", err)
		}
	})

	t.Run("plain_backup_not_restored_when_existing_entry_unevictable", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return false, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		m.mu.Lock()
		m.maxDiskFiles = 1
		m.maxDiskBytes = 1
		m.mu.Unlock()

		// An existing legacy backup makes key1 unevictable without dir sync.
		stage := filepath.Join(dir, ".tmp-1.jpg")
		review8Write(t, stage, []byte("a"))
		live1 := m.diskPath("key1")
		if path, ok := m.commitDiskThumbIfGen("key1", image.NewRGBA(image.Rect(0, 0, 2, 2)), stage, 2, 2, m.gen); !ok || path != live1 {
			t.Fatalf("key1 commit = %q, %t", path, ok)
		}
		review8Write(t, thumbBackupName(live1), []byte("a"))

		// Introduce a 1-byte plain backup for key2 and attempt a 1-byte commit.
		live2 := m.diskPath("key2")
		if err := os.WriteFile(thumbBackupName(live2), []byte("b"), 0o600); err != nil {
			t.Fatal(err)
		}
		stage2 := filepath.Join(dir, ".tmp-2.jpg")
		if err := os.WriteFile(stage2, []byte("c"), 0o600); err != nil {
			t.Fatal(err)
		}
		path2, ok := m.commitDiskThumbIfGen("key2", image.NewRGBA(image.Rect(0, 0, 3, 3)), stage2, 3, 3, m.gen)
		if !ok || path2 != "" {
			t.Fatalf("key2 commit = %q, %t; want memory-only fallback", path2, ok)
		}
		files, totalBytes := m.CacheStats()
		if files > 1 || totalBytes > 1 {
			t.Fatalf("CacheStats exceeded quota with unevictable key1: got (%d files, %d bytes), want <= (1, 1)", files, totalBytes)
		}
	})

	t.Run("restored_plain_backup_updates_quota_index_and_mirror", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return true, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		m.mu.Lock()
		m.maxDiskFiles = 1
		m.maxDiskBytes = 1
		m.mu.Unlock()

		// Commit 1-byte key1 (evictable).
		stage1 := filepath.Join(dir, ".tmp-1.jpg")
		if err := os.WriteFile(stage1, []byte("a"), 0o600); err != nil {
			t.Fatal(err)
		}
		if path, ok := m.commitDiskThumbIfGen("key1", image.NewRGBA(image.Rect(0, 0, 2, 2)), stage1, 2, 2, m.gen); !ok || path == "" {
			t.Fatalf("key1 commit = %q, %t", path, ok)
		}

		// Plain 1-byte backup for key2, 1-byte stage for key2, but fail backup step
		// right after resolveExistingThumbTxnLocked restores key2.
		live2 := m.diskPath("key2")
		if err := os.WriteFile(thumbBackupName(live2), []byte("b"), 0o600); err != nil {
			t.Fatal(err)
		}
		stage2 := filepath.Join(dir, ".tmp-2.jpg")
		if err := os.WriteFile(stage2, []byte("c"), 0o600); err != nil {
			t.Fatal(err)
		}
		m.testDiskPublishOp = func(op, _, _ string) error {
			if op == "backup" {
				return syscall.EIO
			}
			return nil
		}
		path2, ok := m.commitDiskThumbIfGen("key2", image.NewRGBA(image.Rect(0, 0, 3, 3)), stage2, 3, 3, m.gen)
		m.testDiskPublishOp = nil
		if !ok || path2 != "" {
			t.Fatalf("key2 commit with backup EIO = %q, %t; want memory-only", path2, ok)
		}

		// Quota must be respected (key1 evicted before restoring key2) AND
		// both lookup mirror and quota index must track the restored key2.
		files, totalBytes := m.CacheStats()
		if files != 1 || totalBytes != 1 {
			t.Fatalf("CacheStats = (%d, %d), want (1, 1)", files, totalBytes)
		}
		m.diskMu.RLock()
		entry := m.diskEntries[filepath.Base(live2)]
		diskBytes := m.diskBytes
		m.diskMu.RUnlock()
		if entry == nil || entry.size != 1 || diskBytes != 1 {
			t.Fatalf("quota index missing restored live2: entry=%+v diskBytes=%d", entry, diskBytes)
		}
		m.mu.Lock()
		_, inMirror := m.diskKeys[filepath.Base(live2)]
		m.mu.Unlock()
		if !inMirror {
			t.Fatal("diskKeys mirror missing restored live2")
		}
	})
}
