package preview

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestReview7Finding1NoSpeculativePublishWithoutDurablePendingMarker verifies
// that when directory sync is unsupported (e.g. Windows returning (false, nil)),
// commitDiskThumbMetaIfGen never publishes a frame to the live path that the
// same commit subsequently rejects on a generation mismatch without a durable
// pending marker.
func TestReview7Finding1NoSpeculativePublishWithoutDurablePendingMarker(t *testing.T) {
	t.Run("no_rejected_frame_served_after_crash_without_unsynced_marker", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return false, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const key = "station"
		oldRaw := seedIndexedThumbnail(t, m, key)
		live := m.diskPath(key)
		pending := thumbPendingName(live)
		newRaw := makeRound54JPEGBytes(t, 4, 4, color.RGBA{B: 255, A: 255})
		stage := filepath.Join(dir, ".tmp-win-publish.jpg")
		if err := os.WriteFile(stage, newRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		m.mu.Lock()
		gen := m.gen
		m.mu.Unlock()

		// Snapshot live contents right after publish to model a crash image
		// containing the live rename while dropping the unsynced pending marker.
		var crashLive []byte
		var once sync.Once
		done := make(chan struct{})
		m.testAfterThumbPublish = func() {
			crashLive, _ = os.ReadFile(live)
			once.Do(func() {
				go func() {
					m.CancelAll()
					close(done)
				}()
			})
			<-done
		}
		// Prevent rollback from succeeding if the buggy path speculatively
		// published and then rejected the commit.
		m.testDiskPublishOp = func(op, _, _ string) error {
			switch op {
			case "restore", "quarantine", "remove":
				return syscall.EIO
			}
			return nil
		}

		path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 4, 4)), stage, 4, 4, gen)
		m.testAfterThumbPublish = nil
		m.testDiskPublishOp = nil

		if !ok {
			// If the commit rejected the frame, a crash image right after
			// publish (without any unsynced marker) must NEVER contain the
			// rejected frame.
			if bytes.Equal(crashLive, newRaw) {
				t.Fatalf("commit rejected frame (path=%q, ok=%t) after publishing it without a durable pending marker", path, ok)
			}
			// Also verify a fresh manager after dropping unsynced markers does
			// not serve the rejected frame.
			_ = os.Remove(pending)
			_ = os.Remove(thumbRejectedName(live))
			restarted := NewManager(dir, "", 1, time.Second)
			t.Cleanup(restarted.CancelAll)
			restarted.WaitDiskIndexReady()
			if got, err := os.ReadFile(live); err == nil && bytes.Equal(got, newRaw) {
				t.Fatal("fresh manager would serve a frame rejected by the original commit")
			}
		} else {
			// If the commit accepted before supersession, it must have reported
			// the live path and left the accepted frame in place.
			if path != live {
				t.Fatalf("accepted commit returned path=%q, want %q", path, live)
			}
			if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, newRaw) {
				t.Fatalf("accepted commit did not publish new frame: len=%d err=%v (old=%d)", len(got), err, len(oldRaw))
			}
		}
	})

	t.Run("superseded_before_publish_never_touches_live_without_dir_sync", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return false, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const key = "station"
		oldRaw := seedIndexedThumbnail(t, m, key)
		live := m.diskPath(key)
		newRaw := makeRound54JPEGBytes(t, 4, 4, color.RGBA{B: 255, A: 255})
		stage := filepath.Join(dir, ".tmp-win-superseded.jpg")
		if err := os.WriteFile(stage, newRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		m.mu.Lock()
		gen := m.gen
		m.mu.Unlock()

		publishCalled := false
		m.testDiskPublishOp = func(op, _, _ string) error {
			switch op {
			case "sync-before-checkpoint":
				m.mu.Lock()
				m.gen++
				m.mu.Unlock()
			case "publish":
				publishCalled = true
			}
			return nil
		}

		path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 4, 4)), stage, 4, 4, gen)
		m.testDiskPublishOp = nil

		if ok || path != "" {
			t.Fatalf("superseded commit = %q, %t; want rejection", path, ok)
		}
		if publishCalled {
			t.Fatal("publishDiskFile ran despite supersession before publish without a durable marker")
		}
		if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, oldRaw) {
			t.Fatalf("live frame after pre-publish supersession = %d bytes, %v; want oldRaw", len(got), err)
		}
	})
}

// TestReview7Finding2RollbackAfterFailedRecheckpointPreservesDurableMarker
// covers Finding #2: when sync-publish makes the replacement durable,
// sync-unmark fails after unlinking pending, recheckpoint fails, and
// rejectDiskPublish's sync-restore (or sync-remove) fails, a durable rejection
// marker must be persisted before returning so power loss dropping the unsynced
// restore/remove cannot let a fresh Manager serve the durable replacement.
func TestReview7Finding2RollbackAfterFailedRecheckpointPreservesDurableMarker(t *testing.T) {
	t.Run("overwrite_sync_restore_eio_writes_durable_rejected_marker", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return true, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const key = "station"
		priorRaw := seedIndexedThumbnail(t, m, key)
		live := m.diskPath(key)
		freshRaw := makeRound54JPEGBytes(t, 4, 4, color.RGBA{B: 255, A: 255})
		stage := filepath.Join(dir, ".tmp-capture.jpg")
		if err := os.WriteFile(stage, freshRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		var sawUnmark, sawRecheck, sawRestoreSync bool
		m.testDiskPublishOp = func(op, _, _ string) error {
			switch op {
			case "sync-unmark":
				sawUnmark = true
				return syscall.EIO
			case "recheckpoint":
				sawRecheck = true
				return syscall.EIO
			case "sync-restore":
				sawRestoreSync = true
				return syscall.EIO
			}
			return nil
		}

		img := image.NewRGBA(image.Rect(0, 0, 4, 4))
		path, ok := m.commitDiskThumbIfGen(key, img, stage, 4, 4, m.gen)
		m.testDiskPublishOp = nil

		if !sawUnmark || !sawRecheck || !sawRestoreSync {
			t.Fatalf("faults not all hit: unmark=%t recheck=%t restoreSync=%t", sawUnmark, sawRecheck, sawRestoreSync)
		}
		if !ok || path != "" {
			t.Fatalf("commit = %q, %t; want memory-only success", path, ok)
		}

		// A durable recovery marker (rejected or pending) must exist on disk.
		if !thumbMarkersMayExist(live) {
			t.Fatal("rollback after failed recheckpoint + failed sync-restore left no recovery marker on disk")
		}

		// Simulate power loss discarding the unsynced restore rename so the
		// durable replacement from sync-publish remains at live.
		if err := os.WriteFile(live, freshRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewManager(dir, "", 1, time.Second)
		t.Cleanup(restarted.CancelAll)
		restarted.WaitDiskIndexReady()

		gotRaw, err := os.ReadFile(live)
		if err != nil || !bytes.Equal(gotRaw, priorRaw) {
			t.Fatalf("restart served durable replacement instead of restoring prior frame: len=%d err=%v", len(gotRaw), err)
		}
		if gotImg, ok := restarted.GetThumbnail(key); !ok || gotImg.Bounds().Dx() != 2 {
			t.Fatalf("restart served wrong thumbnail: %v, %t", gotImg, ok)
		}
	})

	t.Run("new_frame_sync_remove_eio_writes_durable_rejected_marker", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return true, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const key = "station-new"
		live := m.diskPath(key)
		freshRaw := makeRound54JPEGBytes(t, 4, 4, color.RGBA{B: 255, A: 255})
		stage := filepath.Join(dir, ".tmp-capture-new.jpg")
		if err := os.WriteFile(stage, freshRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		var sawUnmark, sawRecheck, sawRemoveSync bool
		m.testDiskPublishOp = func(op, _, _ string) error {
			switch op {
			case "sync-unmark":
				sawUnmark = true
				return syscall.EIO
			case "recheckpoint":
				sawRecheck = true
				return syscall.EIO
			case "sync-remove":
				sawRemoveSync = true
				return syscall.EIO
			}
			return nil
		}

		img := image.NewRGBA(image.Rect(0, 0, 4, 4))
		path, ok := m.commitDiskThumbIfGen(key, img, stage, 4, 4, m.gen)
		m.testDiskPublishOp = nil

		if !sawUnmark || !sawRecheck || !sawRemoveSync {
			t.Fatalf("faults not all hit: unmark=%t recheck=%t removeSync=%t", sawUnmark, sawRecheck, sawRemoveSync)
		}
		if !ok || path != "" {
			t.Fatalf("commit = %q, %t; want memory-only success", path, ok)
		}
		if !thumbMarkersMayExist(live) {
			t.Fatal("rollback after failed recheckpoint + failed sync-remove left no recovery marker on disk")
		}

		// Simulate power loss discarding the unsynced remove so the durable
		// frame from sync-publish remains at live.
		if err := os.WriteFile(live, freshRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewManager(dir, "", 1, time.Second)
		t.Cleanup(restarted.CancelAll)
		restarted.WaitDiskIndexReady()

		if _, err := os.Lstat(live); !os.IsNotExist(err) {
			t.Fatalf("restart served durable unverified new frame after failed sync-remove: %v", err)
		}
		if gotImg, ok := restarted.GetThumbnail(key); ok || gotImg != nil {
			t.Fatalf("restart served unverified frame: %v, %t", gotImg, ok)
		}
	})
}

// TestReview7Finding3StartupSweepTracksBackupUnlinks covers Finding #3:
// when startup sweeps an aged obsolete backup and the post-unlink directory
// sync is not durable (or fails), the dirty backup unlink must be tracked in
// diskUnflushedBackupUnlinks so ClearCache and eviction cannot delete the live
// file without completing a durable backup-unlink barrier first.
func TestReview7Finding3StartupSweepTracksBackupUnlinks(t *testing.T) {
	origSyncDir := syncDirectoryFn
	t.Cleanup(func() { syncDirectoryFn = origSyncDir })

	dir := t.TempDir()
	const key = "station"
	live := filepath.Join(dir, thumbDiskName(key))
	backup := thumbBackupName(live)
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	for _, p := range []string{live, backup} {
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	aged := time.Now().Add(-2 * staleTempFileAge)
	if err := os.Chtimes(backup, aged, aged); err != nil {
		t.Fatal(err)
	}

	// Call #1 (pre-remove check in startup sweep) succeeds; subsequent syncs
	// fail with EIO so the backup unlink is not yet durable.
	var syncCalls atomic.Int32
	syncDirectoryFn = func(string) (bool, error) {
		if syncCalls.Add(1) == 1 {
			return true, nil
		}
		return false, syscall.EIO
	}

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		t.Fatalf("expected startup sweep to unlink aged backup, err=%v", err)
	}

	// ClearCache must NOT delete live while the backup unlink from startup
	// sweep has not passed a durable directory sync barrier.
	err := m.ClearCache()
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("ClearCache err = %v, want syscall.EIO for unflushed startup-sweep backup unlink", err)
	}
	if _, statErr := os.Lstat(live); statErr != nil {
		t.Fatalf("ClearCache deleted live without durable backup-unlink barrier: %v", statErr)
	}

	// Once directory sync recovers, ClearCache succeeds cleanly.
	syncDirectoryFn = func(string) (bool, error) { return true, nil }
	if err := m.ClearCache(); err != nil {
		t.Fatalf("ClearCache after sync recovery = %v, want nil", err)
	}
	if _, statErr := os.Lstat(live); !os.IsNotExist(statErr) {
		t.Fatalf("live survived ClearCache after sync recovery: %v", statErr)
	}
}

// TestReview7Finding4RejectedEvictionBarriers covers Finding #4:
// (a) rejected-first quota eviction must honor diskUnflushedBackupUnlinks
//
//	before deleting the live file, and
//
// (b) finishThumbRemoval must require (durable == true && err == nil) before
//
//	retiring pending/rejected markers protecting a removed live file.
func TestReview7Finding4RejectedEvictionBarriers(t *testing.T) {
	t.Run("rejected_eviction_honors_unflushed_backup_unlink", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return true, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const rejKey, keepKey = "rejected", "keep"
		rejLive := m.diskPath(rejKey)
		rejBackup := thumbBackupName(rejLive)
		rejMarker := thumbRejectedName(rejLive)
		keepLive := m.diskPath(keepKey)
		raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		for p, data := range map[string][]byte{rejLive: raw, rejBackup: raw, rejMarker: nil, keepLive: raw} {
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		m.mu.Lock()
		if m.diskRejected == nil {
			m.diskRejected = make(map[string]struct{})
		}
		m.diskRejected[filepath.Base(rejLive)] = struct{}{}
		m.mu.Unlock()

		// ClearCache unlinks rejBackup, then fails sync-clear-backups so
		// rejBackup is now absent on disk and recorded in diskUnflushedBackupUnlinks.
		m.testDiskPublishOp = func(op, _, _ string) error {
			if op == "sync-clear-backups" || op == "sync-evict-backup" {
				return syscall.EIO
			}
			return nil
		}
		if err := m.ClearCache(); !errors.Is(err, syscall.EIO) {
			t.Fatalf("ClearCache err = %v, want syscall.EIO", err)
		}
		if _, err := os.Lstat(rejBackup); !os.IsNotExist(err) {
			t.Fatalf("expected rejBackup unlinked, err=%v", err)
		}

		// Quota eviction runs retryRejectedDiskThumbsLocked; it must NOT delete
		// rejLive while sync-evict-backup fails.
		m.diskMu.Lock()
		m.installDiskIndexLocked(false)
		m.evictDiskCacheLocked(filepath.Base(keepLive), 1, maxDiskCacheBytes)
		m.diskMu.Unlock()
		m.testDiskPublishOp = nil

		if _, err := os.Lstat(rejLive); err != nil {
			t.Fatalf("rejected-first eviction deleted rejLive despite unflushed backup unlink: %v", err)
		}
		if _, err := os.Lstat(rejMarker); err != nil {
			t.Fatalf("rejected-first eviction removed rejMarker: %v", err)
		}
	})

	t.Run("finishThumbRemoval_refuses_retire_when_dir_sync_unsupported", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return false, nil }

		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const rejKey, keepKey = "rejected", "keep"
		rejLive := m.diskPath(rejKey)
		rejMarker := thumbRejectedName(rejLive)
		keepLive := m.diskPath(keepKey)
		raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		for p, data := range map[string][]byte{rejLive: raw, rejMarker: nil, keepLive: raw} {
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		m.mu.Lock()
		if m.diskRejected == nil {
			m.diskRejected = make(map[string]struct{})
		}
		m.diskRejected[filepath.Base(rejLive)] = struct{}{}
		m.mu.Unlock()

		m.diskMu.Lock()
		m.installDiskIndexLocked(false)
		m.evictDiskCacheLocked(filepath.Base(keepLive), 1, maxDiskCacheBytes)
		m.diskMu.Unlock()

		// Without a durable live-removal sync barrier, the rejected marker MUST
		// NOT be unlinked and diskRejected MUST stay set.
		if _, err := os.Lstat(rejMarker); err != nil {
			t.Fatalf("finishThumbRemoval retired rejected marker despite unsupported dir sync: %v", err)
		}
		m.mu.Lock()
		_, stillRejected := m.diskRejected[filepath.Base(rejLive)]
		m.mu.Unlock()
		if !stillRejected {
			t.Fatal("diskRejected cleared despite unsupported live-removal sync barrier")
		}
	})
}

// TestReview7Finding5RejectedEvictionRespectsKeepBaseAndQuotaBudget covers
// Finding #5: with a 4-byte ceiling, a 1-byte rejected destination, a 3-byte
// backup for that destination, and a 2-byte unevictable peer, committing the
// destination must NOT allow rejected-first eviction to delete the destination
// and over-credit its slot/bytes so the 3-byte backup restore leaves 5 live
// bytes above the 4-byte ceiling.
func TestReview7Finding5RejectedEvictionRespectsKeepBaseAndQuotaBudget(t *testing.T) {
	origSyncDir := syncDirectoryFn
	t.Cleanup(func() { syncDirectoryFn = origSyncDir })
	syncDirectoryFn = func(string) (bool, error) { return true, nil }

	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	m.mu.Lock()
	m.maxDiskFiles = 4
	m.maxDiskBytes = 4
	m.mu.Unlock()

	const peerKey, destKey = "peer", "dest"
	peerLive := m.diskPath(peerKey)
	peerBackup := thumbBackupName(peerLive)
	destLive := m.diskPath(destKey)
	destBackup := thumbBackupName(destLive)
	destRej := thumbRejectedName(destLive)

	// 2-byte unevictable peer (retained backup), 1-byte rejected dest, 3-byte
	// backup for dest. Total live = 3 bytes <= 4-byte ceiling.
	if err := os.WriteFile(peerLive, []byte("pp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(peerBackup, []byte("pp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destLive, []byte("d"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destBackup, []byte("bbb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destRej, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	m.diskMu.Lock()
	m.retainThumbBackup(peerBackup)
	m.installDiskIndexLocked(false)
	m.diskMu.Unlock()

	m.mu.Lock()
	if m.diskRejected == nil {
		m.diskRejected = make(map[string]struct{})
	}
	m.diskRejected[filepath.Base(destLive)] = struct{}{}
	m.mu.Unlock()

	// Attempt to commit dest with a 3-byte stage. Restoring dest's 3-byte
	// backup next to the 2-byte unevictable peer would require 5 bytes > 4!
	stage := filepath.Join(dir, ".tmp-dest-stage.jpg")
	if err := os.WriteFile(stage, []byte("xxx"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, ok := m.commitDiskThumbIfGen(destKey, image.NewRGBA(image.Rect(0, 0, 2, 2)), stage, 2, 2, m.gen)
	if !ok || path != "" {
		t.Fatalf("commit = %q, %t; want memory-only fallback", path, ok)
	}

	files, totalBytes := m.CacheStats()
	if totalBytes > 4 {
		t.Fatalf("live bytes exceeded 4-byte ceiling: CacheStats = (%d files, %d bytes)", files, totalBytes)
	}
}

// TestReview7Finding6ExclusiveCopyCollisionDoesNotOverwriteWinner covers
// Finding #6: when exclusive-copy recovery collides with another writer at
// O_EXCL (or a stale restore-owner pending marker does not match live's file
// identity), restart recovery must never overwrite the other writer's file.
func TestReview7Finding6ExclusiveCopyCollisionDoesNotOverwriteWinner(t *testing.T) {
	origSyncDir := syncDirectoryFn
	t.Cleanup(func() { syncDirectoryFn = origSyncDir })
	syncDirectoryFn = func(string) (bool, error) { return true, nil }

	t.Run("collision_at_excl_leaves_no_marker_and_preserves_winner", func(t *testing.T) {
		dir := t.TempDir()
		const key = "station"
		live := filepath.Join(dir, thumbDiskName(key))
		backup := thumbBackupName(live)
		pending := thumbPendingName(live)
		oldRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		winnerRaw := makeRound54JPEGBytes(t, 4, 4, color.RGBA{G: 255, A: 255})
		if err := os.WriteFile(backup, oldRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		// Force the real fileops.RestoreNoClobberWithCopyCheckpoint exclusive
		// copy path by simulating another writer creating live before O_EXCL,
		// AND make unmark fail so any prematurely written pending marker would
		// survive to the restart.
		m := NewManager("", "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.cacheDir = dir
		m.testDiskPublishOp = func(op, _, _ string) error {
			if op == "unmark" {
				return syscall.EIO
			}
			return nil
		}
		// Simulate another writer winning the race right before O_EXCL.
		m.testRestoreNoClobber = func(stage, dst string, _ func() error, checkpoint func(os.FileInfo) error) error {
			if err := os.WriteFile(dst, winnerRaw, 0o600); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			info, statErr := f.Stat()
			_ = f.Close()
			if statErr != nil {
				return statErr
			}
			return checkpoint(info)
		}

		m.diskMu.Lock()
		ok := m.recoverThumbTransactions()
		m.diskMu.Unlock()
		m.testDiskPublishOp = nil
		if !ok {
			t.Fatal("recoverThumbTransactions failed")
		}
		if _, err := os.Lstat(pending); !os.IsNotExist(err) {
			t.Fatalf("pending marker created despite O_EXCL collision: %v", err)
		}

		restarted := NewManager(dir, "", 1, time.Second)
		t.Cleanup(restarted.CancelAll)
		restarted.WaitDiskIndexReady()

		gotRaw, err := os.ReadFile(live)
		if err != nil || !bytes.Equal(gotRaw, winnerRaw) {
			t.Fatalf("restart overwrote external winner: len=%d err=%v", len(gotRaw), err)
		}
	})

	t.Run("stale_restore_owner_marker_with_different_identity_preserves_winner", func(t *testing.T) {
		dir := t.TempDir()
		const key = "station-mismatch"
		live := filepath.Join(dir, thumbDiskName(key))
		backup := thumbBackupName(live)
		pending := thumbPendingName(live)
		oldRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		winnerRaw := makeRound54JPEGBytes(t, 4, 4, color.RGBA{G: 255, A: 255})
		if err := os.WriteFile(backup, oldRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(live, winnerRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		// Write a restore-owner pending marker whose (dev, ino) cannot match live.
		liveInfo, err := os.Lstat(live)
		if err != nil {
			t.Fatal(err)
		}
		dev, ino, ok := thumbFileIdentity(liveInfo)
		if !ok {
			t.Skip("file identity not available on this platform")
		}
		staleMarker := []byte("restore-owner:" + strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino+1, 10) + "\n")
		if err := os.WriteFile(pending, staleMarker, 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewManager(dir, "", 1, time.Second)
		t.Cleanup(restarted.CancelAll)
		restarted.WaitDiskIndexReady()

		gotRaw, err := os.ReadFile(live)
		if err != nil || !bytes.Equal(gotRaw, winnerRaw) {
			t.Fatalf("restart overwrote external winner despite mismatched restore-owner identity: len=%d err=%v", len(gotRaw), err)
		}
		if _, err := os.Lstat(pending); !os.IsNotExist(err) {
			t.Fatalf("stale restore-owner marker was not retired: %v", err)
		}
		if gotImg, ok := restarted.GetThumbnail(key); !ok || gotImg.Bounds().Dx() != 4 {
			t.Fatalf("restart did not serve winner thumbnail: %v, %t", gotImg, ok)
		}
	})
}
