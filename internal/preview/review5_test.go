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

// TestReview5RestartDoesNotServeUnverifiedFrameWhenRecheckpointSyncFails covers
// Finding #1: if syncing marker removal fails and recreating/syncing the
// pending marker also fails, the recovery marker must stay on disk (or the
// unverified frame must be rolled back immediately) so a restarted manager
// never serves a frame whose commit returned memory-only success.
func TestReview5RestartDoesNotServeUnverifiedFrameWhenRecheckpointSyncFails(t *testing.T) {
	cases := []struct {
		name      string
		hasPrior  bool
		failStep2 string
	}{
		{name: "new_frame_recheckpoint_sync_marker_eio", hasPrior: false, failStep2: "sync-marker"},
		{name: "overwrite_recheckpoint_sync_marker_eio", hasPrior: true, failStep2: "sync-marker"},
		{name: "new_frame_recheckpoint_create_eio", hasPrior: false, failStep2: "recheckpoint"},
		{name: "overwrite_recheckpoint_create_eio", hasPrior: true, failStep2: "recheckpoint"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setTestDirectorySyncSupport(t, true)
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
			stage := filepath.Join(dir, ".tmp-capture.jpg")
			freshRaw := makeRound54JPEGBytes(t, 4, 4, color.RGBA{B: 255, A: 255})
			if err := os.WriteFile(stage, freshRaw, 0o600); err != nil {
				t.Fatal(err)
			}

			sawUnmark := false
			sawStep2 := false
			m.testDiskPublishOp = func(op, _, _ string) error {
				switch op {
				case "sync-unmark":
					sawUnmark = true
					return syscall.EIO
				case tc.failStep2:
					// Only fail once sync-unmark has triggered recheckpoint so
					// the initial checkpoint succeeds and reaches finishThumbTxn.
					if sawUnmark {
						sawStep2 = true
						return syscall.EIO
					}
				}
				return nil
			}
			img := image.NewRGBA(image.Rect(0, 0, 4, 4))
			path, ok := m.commitDiskThumbIfGen(key, img, stage, 4, 4, m.gen)
			m.testDiskPublishOp = nil

			if !sawUnmark || !sawStep2 {
				t.Fatalf("injected faults not both hit: sawUnmark=%t sawStep2=%t", sawUnmark, sawStep2)
			}
			if !ok || path != "" {
				t.Fatalf("commit = %q, %t; want memory-only success", path, ok)
			}
			if got, ok := m.GetMemoryThumbnail(key); !ok || got != img {
				t.Fatal("commit did not store image in memory")
			}

			restarted := NewManager(dir, "", 1, time.Second)
			t.Cleanup(restarted.CancelAll)
			restarted.WaitDiskIndexReady()

			if tc.hasPrior {
				gotRaw, err := os.ReadFile(live)
				if err != nil || !bytes.Equal(gotRaw, priorRaw) {
					t.Fatalf("restart did not preserve prior frame: len=%d err=%v", len(gotRaw), err)
				}
				if gotImg, ok := restarted.GetThumbnail(key); !ok || gotImg.Bounds().Dx() != 2 {
					t.Fatalf("restart served wrong thumbnail after rollback: %v, %t", gotImg, ok)
				}
			} else {
				if _, err := os.Lstat(live); !os.IsNotExist(err) {
					t.Fatalf("restart kept unverified live file: %v", err)
				}
				if gotImg, ok := restarted.GetThumbnail(key); ok || gotImg != nil {
					t.Fatalf("restart served unverified frame that returned memory-only success: %v, %t", gotImg, ok)
				}
			}
		})
	}
}

// TestReview5QuotaEvictionPreservesLiveWhenBackupSyncFails covers Finding #2
// (quota eviction path): if syncing the directory after removing a backup
// fails with EIO, quota eviction must NOT proceed to delete the live file.
func TestReview5QuotaEvictionPreservesLiveWhenBackupSyncFails(t *testing.T) {
	dir := t.TempDir()
	if supported, err := syncDirectory(dir); err != nil {
		t.Fatal(err)
	} else if !supported {
		t.Skip("directory sync not supported on this platform")
	}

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

	injected := false
	m.testDiskPublishOp = func(op, _, _ string) error {
		if op == "sync-evict-backup" {
			injected = true
			return syscall.EIO
		}
		return nil
	}
	m.diskMu.Lock()
	m.evictDiskCacheLocked(filepath.Base(keepLive), 1, maxDiskCacheBytes)
	m.diskMu.Unlock()
	m.testDiskPublishOp = nil

	if !injected {
		t.Fatal("expected sync-evict-backup barrier to be invoked")
	}
	if got, err := os.ReadFile(oldLive); err != nil || !bytes.Equal(got, oldRaw) {
		t.Fatalf("live file was deleted after backup-removal dir sync failed: %d bytes, %v", len(got), err)
	}
	m.diskMu.RLock()
	_, stillIndexed := m.diskEntries[filepath.Base(oldLive)]
	m.diskMu.RUnlock()
	if !stillIndexed {
		t.Fatal("live file dropped from disk index even though eviction skipped it")
	}
}

// TestReview5ClearCacheHonorsDirSyncBarriers covers Finding #2 (ClearCache
// path): a failed directory sync after backup removal must stop ClearCache
// before deleting live files or markers, a failed directory sync after live
// removal must stop ClearCache before deleting markers, and every sync error
// must be returned via errors.Join.
func TestReview5ClearCacheHonorsDirSyncBarriers(t *testing.T) {
	t.Run("backup_sync_eio_blocks_live_and_marker_removal", func(t *testing.T) {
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

		m.testDiskPublishOp = func(op, _, _ string) error {
			if op == "sync-clear-backups" {
				return syscall.EIO
			}
			return nil
		}
		err := m.ClearCache()
		m.testDiskPublishOp = nil

		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("ClearCache err = %v, want syscall.EIO", err)
		}
		if _, err := os.Lstat(live); err != nil {
			t.Fatalf("live file removed despite backup-removal dir sync failure: %v", err)
		}
		if _, err := os.Lstat(rejected); err != nil {
			t.Fatalf("rejected marker removed despite backup-removal dir sync failure: %v", err)
		}
		if m.diskKeysReady.Load() {
			t.Fatal("diskKeysReady remained true after incomplete ClearCache")
		}
		m.mu.Lock()
		_, stillRejected := m.diskRejected[filepath.Base(live)]
		m.mu.Unlock()
		if !stillRejected {
			t.Fatal("diskRejected cleared despite surviving rejected file")
		}
	})

	t.Run("live_sync_eio_blocks_marker_removal", func(t *testing.T) {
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
		rejected := thumbRejectedName(live)
		for p, data := range map[string][]byte{live: raw, rejected: nil} {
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

		m.testDiskPublishOp = func(op, _, _ string) error {
			if op == "sync-clear-live" {
				return syscall.EIO
			}
			return nil
		}
		err := m.ClearCache()
		m.testDiskPublishOp = nil

		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("ClearCache err = %v, want syscall.EIO", err)
		}
		if _, err := os.Lstat(rejected); err != nil {
			t.Fatalf("rejected marker removed despite live-removal dir sync failure: %v", err)
		}
		if m.diskKeysReady.Load() {
			t.Fatal("diskKeysReady remained true after incomplete ClearCache")
		}
		m.mu.Lock()
		_, stillRejected := m.diskRejected[filepath.Base(live)]
		m.mu.Unlock()
		if !stillRejected {
			t.Fatal("diskRejected cleared despite surviving rejected marker")
		}
	})

	t.Run("marker_sync_eio_reported", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return true, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		live := m.diskPath("station")
		rejected := thumbRejectedName(live)
		if err := os.WriteFile(rejected, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		m.testDiskPublishOp = func(op, _, _ string) error {
			if op == "sync-clear-markers" {
				return syscall.EIO
			}
			return nil
		}
		err := m.ClearCache()
		m.testDiskPublishOp = nil

		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("ClearCache err = %v, want syscall.EIO", err)
		}
		if m.diskKeysReady.Load() {
			t.Fatal("diskKeysReady remained true after marker sync failure")
		}
	})
}

// TestReview5StartupDoesNotSweepRetainedBackupWithoutDirSync covers Finding #3:
// on platforms/filesystems without directory sync (such as Windows), startup
// must NOT sweep an aged backup beside a regular unmarked live file because
// durability of the replacement cannot be established.
func TestReview5StartupDoesNotSweepRetainedBackupWithoutDirSync(t *testing.T) {
	origSyncDir := syncDirectoryFn
	t.Cleanup(func() { syncDirectoryFn = origSyncDir })

	dir := t.TempDir()
	const key = "station"
	oldRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	newRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})

	// Simulate Windows unsupported directory sync.
	syncDirectoryFn = func(string) (bool, error) { return false, nil }

	// Seed legacy state from a version that retained a backup on refresh.
	live := filepath.Join(dir, thumbDiskName(key))
	backup := thumbBackupName(live)
	review8Write(t, live, newRaw)
	review8Write(t, backup, oldRaw)

	// Age both the retained backup and an unrelated stale temp past maxAge.
	aged := time.Now().Add(-2 * staleTempFileAge)
	if err := os.Chtimes(backup, aged, aged); err != nil {
		t.Fatal(err)
	}
	plainTemp := filepath.Join(dir, ".tmp-unrelated.jpg")
	if err := os.WriteFile(plainTemp, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(plainTemp, aged, aged); err != nil {
		t.Fatal(err)
	}

	// Restart under simulated Windows unsupported directory sync.
	m2 := NewManager(dir, "", 1, time.Second)
	m2.WaitDiskIndexReady()
	m2.CancelAll()
	waitReview4(t, m2)

	if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, oldRaw) {
		t.Fatalf("startup swept retained backup without directory sync: %d bytes, %v", len(got), err)
	}
	if _, err := os.Lstat(plainTemp); !os.IsNotExist(err) {
		t.Fatalf("unrelated stale temp survived startup sweep: %v", err)
	}

	// Restart when directory sync fails with EIO must also keep the backup.
	syncDirectoryFn = func(string) (bool, error) { return false, syscall.EIO }
	m3 := NewManager(dir, "", 1, time.Second)
	m3.WaitDiskIndexReady()
	m3.CancelAll()
	waitReview4(t, m3)

	if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, oldRaw) {
		t.Fatalf("startup swept retained backup after dir sync EIO: %d bytes, %v", len(got), err)
	}

	// Once real directory sync is available and succeeds, startup may reclaim
	// the aged obsolete backup.
	syncDirectoryFn = origSyncDir
	if supported, err := syncDirectory(dir); err == nil && supported {
		m4 := NewManager(dir, "", 1, time.Second)
		m4.WaitDiskIndexReady()
		m4.CancelAll()
		waitReview4(t, m4)
		if _, err := os.Lstat(backup); !os.IsNotExist(err) {
			t.Fatalf("aged obsolete backup survived startup with working dir sync: %v", err)
		}
	}
}

// TestReview5RetainedBackupQuotaFailsClosedToMemoryOnly covers Finding #4:
// when a 1-file disk quota cannot be satisfied because the existing live entry
// has a retained backup (e.g. under simulated Windows unsupported-dir-sync),
// a second capture must fail closed into memory-only mode instead of creating
// 2 live files above the quota ceiling.
func TestReview5RetainedBackupQuotaFailsClosedToMemoryOnly(t *testing.T) {
	origSyncDir := syncDirectoryFn
	t.Cleanup(func() { syncDirectoryFn = origSyncDir })
	syncDirectoryFn = func(string) (bool, error) { return false, nil }

	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	m.WaitDiskIndexReady()
	m.mu.Lock()
	m.maxDiskFiles = 1
	m.mu.Unlock()

	raw1a := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	raw1b := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	raw2 := makeRound54JPEGBytes(t, 4, 4, color.RGBA{B: 255, A: 255})

	writeStage := func(name string, raw []byte) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Capture key1 and seed a legacy backup to exercise safe eviction.
	live1 := m.diskPath("key1")
	if path, ok := m.commitDiskThumbIfGen("key1", image.NewRGBA(image.Rect(0, 0, 2, 2)), writeStage(".tmp-1a.jpg", raw1a), 2, 2, m.gen); !ok || path != live1 {
		t.Fatalf("first key1 commit = %q, %t", path, ok)
	}
	review8Write(t, thumbBackupName(live1), raw1b)

	// Second distinct key under 1-file quota must fall back to memory-only.
	img2 := image.NewRGBA(image.Rect(0, 0, 4, 4))
	stage2 := writeStage(".tmp-2.jpg", raw2)
	path2, ok := m.commitDiskThumbIfGen("key2", img2, stage2, 4, 4, m.gen)
	if !ok || path2 != "" {
		t.Fatalf("key2 commit = %q, %t; want memory-only fallback", path2, ok)
	}
	if got, ok := m.GetMemoryThumbnail("key2"); !ok || got != img2 {
		t.Fatal("key2 did not fall back to memory cache")
	}
	if _, err := os.Lstat(m.diskPath("key2")); !os.IsNotExist(err) {
		t.Fatalf("key2 created a second live file above 1-file quota: %v", err)
	}
	if _, err := os.Lstat(stage2); !os.IsNotExist(err) {
		t.Fatalf("stage file for memory-only fallback was not cleaned up: %v", err)
	}
	names, err := scanDiskThumbNames(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 {
		t.Fatalf("live thumbnail count = %d, want 1 (%v)", len(names), names)
	}
	m.CancelAll()
	waitReview4(t, m)

	// After restart (fresh empty diskRetainedBackups), key1's backup still
	// prevents safe eviction without dir sync, so key2 must still fail closed.
	m2 := NewManager(dir, "", 1, time.Second)
	m2.WaitDiskIndexReady()
	m2.mu.Lock()
	m2.maxDiskFiles = 1
	m2.mu.Unlock()

	stage2b := writeStage(".tmp-2b.jpg", raw2)
	path2b, ok := m2.commitDiskThumbIfGen("key2", img2, stage2b, 4, 4, m2.gen)
	if !ok || path2b != "" {
		t.Fatalf("post-restart key2 commit = %q, %t; want memory-only fallback", path2b, ok)
	}
	names, err = scanDiskThumbNames(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 {
		t.Fatalf("post-restart live thumbnail count = %d, want 1 (%v)", len(names), names)
	}
	m2.CancelAll()
	waitReview4(t, m2)
}

// TestReview5StartupEvictionDoesNotDropPreQueuedCapture covers Finding #5:
// a RequestThumbnail queued before startup finishes must not be silently
// dropped when startup quota eviction evicts its target and bumps thumbVer.
func TestReview5StartupEvictionDoesNotDropPreQueuedCapture(t *testing.T) {
	t.Run("startup_eviction_proceeds_to_capture", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Now()
		const oldKey = "old-station"
		const newerKey = "newer-station"
		oldLive := filepath.Join(dir, thumbDiskName(oldKey))
		newerLive := filepath.Join(dir, thumbDiskName(newerKey))
		raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		if err := os.WriteFile(oldLive, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(newerLive, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(oldLive, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(newerLive, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}

		release := make(chan struct{})
		m := newManagerWithHooks(dir, review4CaptureShim(t), 1, 5*time.Second, func() { <-release }, nil)
		t.Cleanup(m.CancelAll)
		m.mu.Lock()
		m.maxDiskFiles = 1
		m.mu.Unlock()

		results := make(chan ThumbnailResult, 1)
		m.RequestThumbnail(t.Context(), ThumbnailRequest{Key: oldKey, StreamURL: "https://example.test/stream"}, func(r ThumbnailResult) {
			results <- r
		})

		close(release)
		waitReview4(t, m)

		select {
		case r := <-results:
			if r.Err != nil || r.Image == nil {
				t.Fatalf("capture after startup eviction failed: %+v", r)
			}
			if r.Image.Bounds().Dx() != 3 {
				t.Fatalf("expected freshly captured 3x3 frame, got %v", r.Image.Bounds())
			}
		default:
			t.Fatal("pre-queued request was silently dropped after startup quota eviction")
		}
	})

	t.Run("explicit_invalidation_during_startup_still_drops_stale_request", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Now()
		const oldKey = "old-station"
		const newerKey = "newer-station"
		oldLive := filepath.Join(dir, thumbDiskName(oldKey))
		newerLive := filepath.Join(dir, thumbDiskName(newerKey))
		raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		if err := os.WriteFile(oldLive, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(newerLive, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(oldLive, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(newerLive, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}

		release := make(chan struct{})
		m := newManagerWithHooks(dir, review4CaptureShim(t), 1, 5*time.Second, func() { <-release }, nil)
		t.Cleanup(m.CancelAll)
		m.mu.Lock()
		m.maxDiskFiles = 1
		m.mu.Unlock()

		results := make(chan ThumbnailResult, 1)
		m.RequestThumbnail(t.Context(), ThumbnailRequest{Key: oldKey, StreamURL: "https://example.test/old"}, func(r ThumbnailResult) {
			results <- r
		})
		// Explicitly invalidate the key while startup is still paused.
		m.mu.Lock()
		m.markStaleLocked(oldKey)
		m.bumpThumbInvalidVerLocked(oldKey)
		m.mu.Unlock()

		close(release)
		waitReview4(t, m)

		select {
		case r := <-results:
			t.Fatalf("explicitly invalidated request unexpectedly ran: %+v", r)
		default:
		}
	})
}

// TestReview5StartupRestorePreservesAgedBackupModTime verifies end-to-end that
// restoring an aged backup at startup keeps the backup's original mtime so
// staleness checks still classify the restored thumbnail as stale.
func TestReview5StartupRestorePreservesAgedBackupModTime(t *testing.T) {
	dir := t.TempDir()
	const key = "aged-station"
	live := filepath.Join(dir, thumbDiskName(key))
	backup := thumbBackupName(live)
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	if err := os.WriteFile(backup, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	aged := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(backup, aged, aged); err != nil {
		t.Fatal(err)
	}

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	info, err := os.Lstat(live)
	if err != nil {
		t.Fatalf("restored live file missing: %v", err)
	}
	if !info.ModTime().Equal(aged) {
		t.Fatalf("restored live mtime = %v, want %v", info.ModTime(), aged)
	}
	if !m.IsThumbnailStale(key, time.Hour) {
		t.Fatal("restored 2-hour-old thumbnail appeared fresh to IsThumbnailStale")
	}
}
