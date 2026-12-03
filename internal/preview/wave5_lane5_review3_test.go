package preview

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Compile-time check that Manager satisfies main.go's shutdown wait interface.
var _ interface{ Wait(context.Context) error } = (*Manager)(nil)

// TestReview3LookupGatesOnStartupRecoveryAndBumpsVersion covers Finding #1:
// disk reads must wait for startup recovery instead of returning an interrupted
// publication, recovery must bump per-key versions so in-flight decodes cannot
// cache a stale/rejected bitmap, and an unreadable cache directory must fail
// closed (memory-only) for both reads and writes.
func TestReview3LookupGatesOnStartupRecoveryAndBumpsVersion(t *testing.T) {
	t.Run("reader_waits_for_recovery", func(t *testing.T) {
		dir := t.TempDir()
		const key = "station"
		name := thumbDiskName(key)
		goodRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		interruptedRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})
		if err := os.WriteFile(filepath.Join(dir, name), interruptedRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, thumbBackupPrefix+name), goodRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, thumbPendingPrefix+name), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		m := newManagerWithHooks(dir, "", 1, time.Second, func() {
			close(entered)
			<-release
		}, nil)
		t.Cleanup(m.CancelAll)

		<-entered
		type lookupRes struct {
			img image.Image
			ok  bool
		}
		gotCh := make(chan lookupRes, 1)
		go func() {
			img, ok := m.GetThumbnail(key)
			gotCh <- lookupRes{img: img, ok: ok}
		}()

		// GetThumbnail must stay gated while startup recovery is still pending.
		select {
		case res := <-gotCh:
			t.Fatalf("GetThumbnail raced ahead of startup recovery: %v, %v", res.img, res.ok)
		case <-time.After(40 * time.Millisecond):
		}

		close(release)
		res := <-gotCh
		if !res.ok || res.img == nil || res.img.Bounds().Dx() != 2 {
			t.Fatalf("GetThumbnail after recovery = %v, %v; want restored 2x2 frame", res.img, res.ok)
		}
		m.WaitDiskIndexReady()
	})

	t.Run("recovery_bumps_version_for_in_flight_decode", func(t *testing.T) {
		dir := t.TempDir()
		const key = "station"
		name := thumbDiskName(key)
		goodRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		rejectedRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})
		if err := os.WriteFile(filepath.Join(dir, name), rejectedRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		m.mu.Lock()
		snap := m.diskSnapshotLocked(name)
		m.mu.Unlock()

		// Simulate a pending transaction being recovered after a reader took snap.
		if err := os.WriteFile(filepath.Join(dir, thumbBackupPrefix+name), goodRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, thumbPendingPrefix+name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		m.diskMu.Lock()
		m.recoverThumbTransactions()
		m.diskMu.Unlock()

		staleImg := image.NewRGBA(image.Rect(0, 0, 3, 3))
		if img, ok := m.finishDiskThumbLoad(key, staleImg, m.diskPath(key), time.Now(), snap); ok || img != nil {
			t.Fatalf("stale pre-recovery decode was cached: %v, %v", img, ok)
		}
		if _, ok := m.GetMemoryThumbnail(key); ok {
			t.Fatal("stale bitmap reached memory cache after recovery version bump")
		}
	})

	t.Run("unreadable_cache_dir_fails_closed", func(t *testing.T) {
		dir := t.TempDir()
		const key = "station"
		name := thumbDiskName(key)
		raw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, thumbPendingPrefix+name), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		m := newManagerWithHooks(dir, "", 1, time.Second, nil, func(string) ([]os.DirEntry, error) {
			return nil, os.ErrPermission
		})
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		if img, ok := m.GetThumbnail(key); ok || img != nil {
			t.Fatalf("GetThumbnail succeeded despite failed startup recovery: %v, %v", img, ok)
		}
		if m.IsThumbnailStale(key, time.Millisecond) {
			t.Fatal("IsThumbnailStale touched disk despite failed startup recovery")
		}
		if files, total := m.CacheStats(); files != 0 || total != 0 {
			t.Fatalf("CacheStats = (%d, %d) despite failed startup recovery", files, total)
		}

		// Writes must also stay memory-only while disk recovery failed closed.
		temp := filepath.Join(t.TempDir(), ".tmp-memonly.jpg")
		if err := os.WriteFile(temp, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		gen := m.gen
		m.mu.Unlock()
		memImg := image.NewRGBA(image.Rect(0, 0, 4, 4))
		path, ok := m.commitDiskThumbIfGen("other", memImg, temp, 4, 4, gen)
		if !ok || path != "" {
			t.Fatalf("commit with failed recovery = %q, %v; want memory-only", path, ok)
		}
		if _, err := os.Stat(m.diskPath("other")); !os.IsNotExist(err) {
			t.Fatalf("commit wrote to disk while recovery was failed closed: %v", err)
		}
		if got, ok := m.GetMemoryThumbnail("other"); !ok || got != memImg {
			t.Fatalf("memory-only frame missing from cache: %v, %v", got, ok)
		}
	})
}

// TestReview3RollbackPreservesBackupUntilMarkerRetired covers Finding #2:
// rollback (in-process superseded rollback, startup pending recovery, and
// startup rejected recovery) must keep the backup intact until marker removal
// succeeds so a crash or failed marker removal never causes the next startup to
// delete the restored good thumbnail.
func TestReview3RollbackPreservesBackupUntilMarkerRetired(t *testing.T) {
	t.Run("in_process_superseded_rollback_unmark_failure", func(t *testing.T) {
		setTestDirectorySyncSupport(t, true)
		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const key = "station"
		oldRaw := seedIndexedThumbnail(t, m, key)
		dest := m.diskPath(key)
		backup := thumbBackupName(dest)
		pending := thumbPendingName(dest)

		m.mu.Lock()
		gen := m.gen
		m.mu.Unlock()

		temp := filepath.Join(dir, ".tmp-new.jpg")
		if err := os.WriteFile(temp, makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255}), 0o600); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		done := make(chan struct{})
		m.testAfterThumbPublish = func() {
			once.Do(func() {
				go func() {
					m.mu.Lock()
					m.gen++
					m.mu.Unlock()
					close(done)
				}()
			})
			<-done
		}
		m.testDiskPublishOp = func(op, src, dst string) error {
			if op == "unmark" {
				return errors.New("injected unmark failure")
			}
			return nil
		}

		path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 3, 3)), temp, 3, 3, gen)
		m.testAfterThumbPublish = nil
		m.testDiskPublishOp = nil
		if ok || path != "" {
			t.Fatalf("superseded commit = %q, %v; want rejection", path, ok)
		}

		// Live has the restored good frame AND backup survived alongside the
		// unretired pending marker.
		if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, oldRaw) {
			t.Fatalf("live after rollback = %d bytes, %v; want oldRaw", len(got), err)
		}
		if _, err := os.Stat(pending); err != nil {
			t.Fatalf("expected pending marker to remain after failed unmark: %v", err)
		}
		if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, oldRaw) {
			t.Fatalf("backup was consumed before marker removal succeeded: %d bytes, %v", len(got), err)
		}

		// A fresh manager after a crash/restart must keep the restored good frame.
		m2 := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m2.CancelAll)
		m2.WaitDiskIndexReady()
		if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, oldRaw) {
			t.Fatalf("next startup destroyed restored good thumbnail: %d bytes, %v", len(got), err)
		}
		if _, err := os.Stat(pending); !os.IsNotExist(err) {
			t.Fatalf("pending marker survived clean restart: %v", err)
		}
		assertReview4RestoredBackup(t, backup, oldRaw)
	})

	for _, markerKind := range []string{"pending", "rejected"} {
		t.Run("startup_"+markerKind+"_unmark_failure", func(t *testing.T) {
			dir := t.TempDir()
			const key = "station"
			name := thumbDiskName(key)
			oldRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
			badRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})
			live := filepath.Join(dir, name)
			backup := filepath.Join(dir, thumbBackupPrefix+name)
			if err := os.WriteFile(live, badRaw, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(backup, oldRaw, 0o600); err != nil {
				t.Fatal(err)
			}
			var markerPath, failOp string
			if markerKind == "pending" {
				markerPath = filepath.Join(dir, thumbPendingPrefix+name)
				failOp = "unmark"
			} else {
				markerPath = filepath.Join(dir, thumbRejectedPrefix+name)
				failOp = "unmark-rejected"
			}
			if err := os.WriteFile(markerPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			m := NewManager("", "", 1, time.Second)
			t.Cleanup(m.CancelAll)
			m.cacheDir = dir
			m.testDiskPublishOp = func(op, src, dst string) error {
				if op == failOp {
					return errors.New("injected marker remove failure")
				}
				return nil
			}
			m.diskMu.Lock()
			m.recoverThumbTransactions()
			m.diskMu.Unlock()
			m.testDiskPublishOp = nil

			if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, oldRaw) {
				t.Fatalf("live after recovery = %d bytes, %v; want restored good frame", len(got), err)
			}
			if _, err := os.Stat(markerPath); err != nil {
				t.Fatalf("marker unexpectedly removed: %v", err)
			}
			if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, oldRaw) {
				t.Fatalf("backup was consumed before %s marker removal: %d bytes, %v", markerKind, len(got), err)
			}

			// Next startup with healthy FS must restore & keep oldRaw.
			m2 := NewManager(dir, "", 1, time.Second)
			t.Cleanup(m2.CancelAll)
			m2.WaitDiskIndexReady()
			if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, oldRaw) {
				t.Fatalf("next startup deleted restored good thumbnail: %d bytes, %v", len(got), err)
			}
			if img, ok := m2.GetThumbnail(key); !ok || img.Bounds().Dx() != 2 {
				t.Fatalf("next startup GetThumbnail = %v, %v; want 2x2 good frame", img, ok)
			}
		})
	}
}

// TestReview3NewCaptureNeverBacksUpTombstonedFrameOverLastGoodBackup covers
// Finding #3: a new capture for a tombstoned key must resolve the existing
// transaction first and never back up a tombstoned frame over the last good
// backup.
func TestReview3NewCaptureNeverBacksUpTombstonedFrameOverLastGoodBackup(t *testing.T) {
	t.Run("stuck_tombstone_preserves_last_good_backup", func(t *testing.T) {
		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const key = "station"
		name := thumbDiskName(key)
		dest := m.diskPath(key)
		backup := thumbBackupName(dest)
		rejected := thumbRejectedName(dest)
		goodRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		badRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})

		if err := os.WriteFile(dest, badRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(backup, goodRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rejected, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		m.diskMu.Lock()
		m.tombstoneDiskThumb(dest)
		m.diskMu.Unlock()

		// Inject failures preventing the existing tombstoned transaction from
		// being resolved.
		m.testDiskPublishOp = func(op, src, dst string) error {
			switch op {
			case "restore", "quarantine", "remove":
				return errors.New("injected stuck tombstone")
			}
			return nil
		}

		m.mu.Lock()
		gen := m.gen
		m.mu.Unlock()
		temp := filepath.Join(dir, ".tmp-next.jpg")
		if err := os.WriteFile(temp, makeRound54JPEGBytes(t, 4, 4, color.RGBA{G: 255, A: 255}), 0o600); err != nil {
			t.Fatal(err)
		}
		img := image.NewRGBA(image.Rect(0, 0, 4, 4))
		path, ok := m.commitDiskThumbIfGen(key, img, temp, 4, 4, gen)
		m.testDiskPublishOp = nil
		if !ok || path != "" {
			t.Fatalf("commit against stuck tombstone = %q, %v; want memory-only", path, ok)
		}

		// Last good backup and rejected marker MUST be untouched.
		if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, goodRaw) {
			t.Fatalf("last good backup was overwritten by tombstoned frame: %d bytes, %v", len(got), err)
		}
		if _, err := os.Stat(rejected); err != nil {
			t.Fatalf("rejected marker was cleared while tombstoned frame remained: %v", err)
		}
		m.mu.Lock()
		_, stillRejected := m.diskRejected[name]
		m.mu.Unlock()
		if !stillRejected {
			t.Fatal("in-memory tombstone was cleared while rejected frame remained")
		}

		// Next manager must restore the 2x2 good frame and never serve the 3x3 rejected frame.
		m2 := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m2.CancelAll)
		m2.WaitDiskIndexReady()
		gotImg, ok := m2.GetThumbnail(key)
		if !ok || gotImg.Bounds().Dx() != 2 {
			t.Fatalf("next manager served = %v, %v; want 2x2 last good frame", gotImg, ok)
		}
	})

	t.Run("resolved_tombstone_then_failed_publish_restores_good_frame", func(t *testing.T) {
		dir := t.TempDir()
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		const key = "station"
		dest := m.diskPath(key)
		backup := thumbBackupName(dest)
		rejected := thumbRejectedName(dest)
		goodRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		badRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})

		if err := os.WriteFile(dest, badRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(backup, goodRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rejected, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		m.diskMu.Lock()
		m.tombstoneDiskThumb(dest)
		m.diskMu.Unlock()

		// Allow resolving the old tombstone, but fail the new publication.
		m.testDiskPublishOp = func(op, src, dst string) error {
			if op == "publish" {
				return errors.New("injected publish failure")
			}
			return nil
		}
		m.mu.Lock()
		gen := m.gen
		m.mu.Unlock()
		temp := filepath.Join(dir, ".tmp-next.jpg")
		if err := os.WriteFile(temp, makeRound54JPEGBytes(t, 4, 4, color.RGBA{G: 255, A: 255}), 0o600); err != nil {
			t.Fatal(err)
		}
		path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 4, 4)), temp, 4, 4, gen)
		m.testDiskPublishOp = nil
		if !ok || path != "" {
			t.Fatalf("failed publish = %q, %v; want memory-only", path, ok)
		}

		// Live file on disk must be the 2x2 good frame, NOT the 3x3 rejected frame.
		if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, goodRaw) {
			t.Fatalf("live file after failed publish = %d bytes, %v; want goodRaw", len(got), err)
		}
		m2 := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m2.CancelAll)
		m2.WaitDiskIndexReady()
		gotImg, ok := m2.GetThumbnail(key)
		if !ok || gotImg.Bounds().Dx() != 2 {
			t.Fatalf("next manager served = %v, %v; want 2x2 last good frame", gotImg, ok)
		}
	})
}

// TestReview3CommitWithFailedMarkerRetirementReturnsNoDiskPath covers Finding #4:
// if retiring the pending or rejected marker fails, commitDiskThumbIfGen must
// NOT return a disk path (memory-only image is still returned), must preserve
// any backup, and must not serve the unretired disk file.
func TestReview3CommitWithFailedMarkerRetirementReturnsNoDiskPath(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	for _, withPrior := range []bool{true, false} {
		name := "no_prior"
		if withPrior {
			name = "with_prior"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			m := NewManager(dir, "", 1, time.Second)
			t.Cleanup(m.CancelAll)
			m.WaitDiskIndexReady()

			const key = "station"
			var oldRaw []byte
			if withPrior {
				oldRaw = seedIndexedThumbnail(t, m, key)
			}
			dest := m.diskPath(key)
			m.mu.Lock()
			gen := m.gen
			m.mu.Unlock()

			temp := filepath.Join(dir, ".tmp-new.jpg")
			if err := os.WriteFile(temp, makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255}), 0o600); err != nil {
				t.Fatal(err)
			}
			m.testDiskPublishOp = func(op, src, dst string) error {
				if op == "unmark" {
					return errors.New("injected unmark failure")
				}
				return nil
			}
			img := image.NewRGBA(image.Rect(0, 0, 3, 3))
			path, ok := m.commitDiskThumbIfGen(key, img, temp, 3, 3, gen)
			m.testDiskPublishOp = nil

			if !ok {
				t.Fatal("commit failed outright; want memory-only success")
			}
			if path != "" {
				t.Fatalf("commit returned disk path %q despite failed marker retirement", path)
			}
			if got, ok := m.GetMemoryThumbnail(key); !ok || got != img {
				t.Fatalf("decoded image missing from memory cache: %v, %v", got, ok)
			}
			// Clear memory cache: unretired disk file must not be served by this manager.
			m.mu.Lock()
			m.clearMemThumbsLocked()
			m.mu.Unlock()
			if got, ok := m.GetThumbnail(key); ok || got != nil {
				t.Fatalf("unretired disk file was served after memory eviction: %v, %v", got, ok)
			}

			// Restart: if there was a prior good frame, startup restores it;
			// otherwise startup deletes the unretired frame cleanly.
			m2 := NewManager(dir, "", 1, time.Second)
			t.Cleanup(m2.CancelAll)
			m2.WaitDiskIndexReady()
			if withPrior {
				if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, oldRaw) {
					t.Fatalf("startup did not restore prior good frame: %d bytes, %v", len(got), err)
				}
			} else {
				if _, err := os.Stat(dest); !os.IsNotExist(err) {
					t.Fatalf("unretired sole frame survived startup recovery: %v", err)
				}
			}
		})
	}
}

// TestReview3QuotaEvictionRetiresObsoleteBackupBeforeLive covers Finding #5:
// quota eviction must retire any obsolete backup before evicting its live file
// so startup never resurrects an evicted thumbnail from an orphaned backup, and
// must skip evicting the live file when its obsolete backup cannot be removed.
func TestReview3QuotaEvictionRetiresObsoleteBackupBeforeLive(t *testing.T) {
	t.Run("removes_obsolete_backup_before_live", func(t *testing.T) {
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

		m.diskMu.Lock()
		m.evictDiskCacheLocked(filepath.Base(keepLive), 1, maxDiskCacheBytes)
		m.diskMu.Unlock()

		if _, err := os.Stat(oldLive); !os.IsNotExist(err) {
			t.Fatalf("evicted live file survived: %v", err)
		}
		if _, err := os.Stat(oldBackup); !os.IsNotExist(err) {
			t.Fatalf("obsolete backup survived live eviction: %v", err)
		}

		// Restart must NOT resurrect the evicted thumbnail.
		m2 := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m2.CancelAll)
		m2.WaitDiskIndexReady()
		if img, ok := m2.GetThumbnail(oldKey); ok || img != nil {
			t.Fatalf("evicted thumbnail resurrected from obsolete backup on restart: %v, %v", img, ok)
		}
		if img, ok := m2.GetThumbnail(keepKey); !ok || img.Bounds().Dx() != 3 {
			t.Fatalf("kept thumbnail missing after restart: %v, %v", img, ok)
		}
	})

	t.Run("keeps_backup_and_live_when_dir_sync_unsupported", func(t *testing.T) {
		origSyncDir := syncDirectoryFn
		t.Cleanup(func() { syncDirectoryFn = origSyncDir })
		syncDirectoryFn = func(string) (bool, error) { return false, nil }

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

		m.diskMu.Lock()
		m.evictDiskCacheLocked(filepath.Base(keepLive), 1, maxDiskCacheBytes)
		m.diskMu.Unlock()

		if got, err := os.ReadFile(oldLive); err != nil || !bytes.Equal(got, oldRaw) {
			t.Fatalf("live file was deleted without a durable dir sync barrier: len=%d err=%v", len(got), err)
		}
		if got, err := os.ReadFile(oldBackup); err != nil || !bytes.Equal(got, oldRaw) {
			t.Fatalf("backup file was deleted without a durable dir sync barrier: len=%d err=%v", len(got), err)
		}
		m.diskMu.RLock()
		_, stillIndexed := m.diskEntries[filepath.Base(oldLive)]
		_, backupRetained := m.diskRetainedBackups[filepath.Base(oldBackup)]
		m.diskMu.RUnlock()
		if !stillIndexed {
			t.Fatal("skipped live file was dropped from diskEntries")
		}
		if !backupRetained {
			t.Fatal("backup was not recorded in diskRetainedBackups when dir sync is unsupported")
		}
	})

	t.Run("skips_live_when_obsolete_backup_unremovable", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Now()
		k1, k2, keepKey := "oldest-with-stuck-backup", "second-oldest", "keep"
		p1 := filepath.Join(dir, thumbDiskName(k1))
		p2 := filepath.Join(dir, thumbDiskName(k2))
		pKeep := filepath.Join(dir, thumbDiskName(keepKey))
		b1 := thumbBackupName(p1)
		raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})

		for _, p := range []string{p1, b1, p2, pKeep} {
			if err := os.WriteFile(p, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.Chtimes(p1, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
		_ = os.Chtimes(p2, now.Add(-time.Hour), now.Add(-time.Hour))

		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		m.testDiskPublishOp = func(op, src, dst string) error {
			if op == "evict-backup" && src == b1 {
				return errors.New("injected backup removal failure")
			}
			return nil
		}
		m.diskMu.Lock()
		m.evictDiskCacheLocked(filepath.Base(pKeep), 2, maxDiskCacheBytes)
		m.diskMu.Unlock()
		m.testDiskPublishOp = nil

		if _, err := os.Stat(p1); err != nil {
			t.Fatalf("live file was evicted even though its obsolete backup could not be removed: %v", err)
		}
		if _, err := os.Stat(p2); !os.IsNotExist(err) {
			t.Fatalf("second eligible file was not evicted instead: %v", err)
		}
	})
}

// TestReview3MarkerCreationAndRecoveryRejectNonRegularFiles covers Finding #6:
// marker creation must never follow or truncate a symlink, and startup recovery
// must ignore non-regular marker entries and never take destructive action on
// non-regular live paths.
func TestReview3MarkerCreationAndRecoveryRejectNonRegularFiles(t *testing.T) {
	t.Run("write_marker_never_follows_or_truncates_symlink", func(t *testing.T) {
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "sentinel.txt")
		const sentinel = "do-not-truncate"
		if err := os.WriteFile(outside, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		const key = "station"
		dest := filepath.Join(dir, thumbDiskName(key))
		pending := thumbPendingName(dest)
		if err := os.Symlink(outside, pending); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		m.diskMu.Lock()
		_, err := m.writeTxnMarker("checkpoint", pending)
		m.diskMu.Unlock()
		if err == nil {
			t.Fatal("writeTxnMarker succeeded over a symlink")
		}
		if got, readErr := os.ReadFile(outside); readErr != nil || string(got) != sentinel {
			t.Fatalf("symlink target modified or truncated: %q, %v", got, readErr)
		}

		// A commit against the same key must also stay memory-only and leave
		// the symlink target untouched.
		temp := filepath.Join(dir, ".tmp-frame.jpg")
		if err := os.WriteFile(temp, makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255}), 0o600); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		gen := m.gen
		m.mu.Unlock()
		path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 2, 2)), temp, 2, 2, gen)
		if !ok || path != "" {
			t.Fatalf("commit with symlink marker = %q, %v; want memory-only", path, ok)
		}
		if got, readErr := os.ReadFile(outside); readErr != nil || string(got) != sentinel {
			t.Fatalf("symlink target modified during commit: %q, %v", got, readErr)
		}
	})

	t.Run("recovery_ignores_non_regular_markers", func(t *testing.T) {
		dir := t.TempDir()
		raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})

		// Case A: directory at pending marker name.
		kDir := "dir-marker"
		liveDir := filepath.Join(dir, thumbDiskName(kDir))
		if err := os.WriteFile(liveDir, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(thumbPendingName(liveDir), 0o700); err != nil {
			t.Fatal(err)
		}

		// Case B: symlink at rejected marker name.
		kSym := "sym-marker"
		liveSym := filepath.Join(dir, thumbDiskName(kSym))
		if err := os.WriteFile(liveSym, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside-marker")
		if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		symlinkCreated := os.Symlink(outside, thumbRejectedName(liveSym)) == nil

		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		if got, err := os.ReadFile(liveDir); err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("good thumbnail discarded because of directory marker: %d bytes, %v", len(got), err)
		}
		if img, ok := m.GetThumbnail(kDir); !ok || img.Bounds().Dx() != 2 {
			t.Fatalf("good thumbnail with directory marker not served: %v, %v", img, ok)
		}
		if symlinkCreated {
			if got, err := os.ReadFile(liveSym); err != nil || !bytes.Equal(got, raw) {
				t.Fatalf("good thumbnail discarded because of symlink marker: %d bytes, %v", len(got), err)
			}
			if img, ok := m.GetThumbnail(kSym); !ok || img.Bounds().Dx() != 2 {
				t.Fatalf("good thumbnail with symlink marker not served: %v, %v", img, ok)
			}
		}
	})

	t.Run("recovery_refuses_destructive_action_on_symlink_live", func(t *testing.T) {
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "victim.jpg")
		if err := os.WriteFile(outside, []byte("victim-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		live := filepath.Join(dir, thumbDiskName("symlink-live"))
		if err := os.Symlink(outside, live); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := os.WriteFile(thumbRejectedName(live), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()

		if info, err := os.Lstat(live); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink live path was disturbed by recovery: %v, %v", info, err)
		}
		if got, err := os.ReadFile(outside); err != nil || string(got) != "victim-bytes" {
			t.Fatalf("symlink target modified by recovery: %q, %v", got, err)
		}
	})
}

// TestReview3ClearCacheReportsQuarantineRemovalError covers Finding #8:
// ClearCache must collect and return .tmp-bad- deletion errors while continuing
// to remove the rest of the cache directory.
func TestReview3ClearCacheReportsQuarantineRemovalError(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	goodLive := m.diskPath("good")
	if err := os.WriteFile(goodLive, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// Make a non-empty directory at a managed .tmp-bad- quarantine name so
	// fileops.Remove fails deterministically on every OS.
	quarantine := filepath.Join(dir, thumbQuarantinePrefix+thumbDiskName("stuck-quarantine"))
	if err := os.Mkdir(quarantine, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quarantine, "occupied"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := m.ClearCache()
	if err == nil {
		t.Fatal("ClearCache returned nil although a managed .tmp-bad- quarantine entry survived")
	}
	if _, statErr := os.Stat(goodLive); !os.IsNotExist(statErr) {
		t.Fatalf("ClearCache stopped clearing other entries after .tmp-bad- error: %v", statErr)
	}
}

// TestReview3RejectedFirstQuotaPassUsesFileopsRemoval covers Finding #9:
// rejected entries in the rejected-first quota pass must go through the
// fileops removal path (handling read-only/transient errors) before evicting
// valid thumbnails.
func TestReview3RejectedFirstQuotaPassUsesFileopsRemoval(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	validRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	validPath := m.diskPath("valid")
	rejectedPath := m.diskPath("rejected")
	if err := os.WriteFile(validPath, validRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rejectedPath, []byte("superseded"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rejectedPath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(rejectedPath, 0o600) })

	m.refreshDiskKeys()
	m.mu.Lock()
	m.maxDiskFiles = 1
	m.mu.Unlock()

	var sawRemoveRejected bool
	m.testDiskPublishOp = func(op, src, dst string) error {
		if op == "remove-rejected" && src == rejectedPath {
			sawRemoveRejected = true
		}
		return nil
	}
	m.diskMu.Lock()
	m.tombstoneDiskThumb(rejectedPath)
	m.diskMu.Unlock()
	m.testDiskPublishOp = nil

	if !sawRemoveRejected {
		t.Fatal("rejected-first quota pass did not invoke removeDiskFile(\"remove-rejected\", ...)")
	}
	if _, err := os.Stat(rejectedPath); !os.IsNotExist(err) {
		t.Fatalf("read-only rejected file survived rejected-first quota eviction: %v", err)
	}
	if got, err := os.ReadFile(validPath); err != nil || !bytes.Equal(got, validRaw) {
		t.Fatalf("valid thumbnail was evicted instead of rejected thumbnail: %d bytes, %v", len(got), err)
	}
}

// TestReview3RefreshEmptyDuplicateUserAgentPreservesEarlierValue covers Finding #10:
// a later empty or whitespace-only User-Agent spelling must be skipped on refresh
// just like previewUserAgent does on ordinary capture, while later empty
// spellings of other headers (such as Authorization) still clear the field.
func TestReview3RefreshEmptyDuplicateUserAgentPreservesEarlierValue(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		wantUA  string
	}{
		{
			name: "later_empty_user_agent_skipped",
			headers: map[string]string{
				"User-Agent": "ChannelUA/1.0",
				"user-agent": "",
			},
			wantUA: "ChannelUA/1.0",
		},
		{
			name: "later_ows_only_user_agent_skipped",
			headers: map[string]string{
				"User-Agent": "ChannelUA/1.0",
				"user-agent": " \t ",
			},
			wantUA: "ChannelUA/1.0",
		},
		{
			name: "later_non_empty_user_agent_wins",
			headers: map[string]string{
				"User-Agent": "FirstUA/1.0",
				"user-agent": "SecondUA/2.0",
			},
			wantUA: "SecondUA/2.0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ordinaryUA, ok := previewUserAgent(tc.headers, "FallbackUA/1.0")
			if !ok || ordinaryUA != tc.wantUA {
				t.Fatalf("ordinary previewUserAgent = %q, %v; want %q", ordinaryUA, ok, tc.wantUA)
			}
			for range 20 {
				_, out, _, suppressUA := splitPreviewRefererHeaders(tc.headers)
				if suppressUA {
					t.Fatal("unexpected suppressUserAgent")
				}
				refreshUA, ok := previewUserAgent(out, "FallbackUA/1.0")
				if !ok || refreshUA != tc.wantUA {
					t.Fatalf("refresh previewUserAgent = %q, %v; want %q (out=%v)", refreshUA, ok, tc.wantUA, out)
				}
			}

			// End-to-end through RequestRefresh.
			m := NewManager("", "", 1, time.Second)
			t.Cleanup(m.CancelAll)
			m.activeCount = 1
			m.RequestRefresh("ch", "http://example.test/live", "FallbackUA/1.0", tc.headers, nil, "", false, false, nil)
			m.mu.Lock()
			if len(m.pending) != 1 {
				m.mu.Unlock()
				t.Fatalf("queued %d jobs, want 1", len(m.pending))
			}
			req := m.pending[0].req
			m.mu.Unlock()
			gotUA, ok := previewUserAgent(req.Headers, req.UserAgent)
			if !ok || gotUA != tc.wantUA {
				t.Fatalf("RequestRefresh resolved UA = %q, %v; want %q (headers=%v)", gotUA, ok, tc.wantUA, req.Headers)
			}
		})
	}
}

// TestReview3ManagerWaitDrainsWorkersAndHonorsContext covers the Wait(ctx)
// shutdown requirement: Wait blocks until startup recovery and background
// workers finish, and returns ctx.Err() promptly when ctx expires first.
func TestReview3ManagerWaitDrainsWorkersAndHonorsContext(t *testing.T) {
	dir := t.TempDir()
	const key = "station"
	if err := os.WriteFile(filepath.Join(dir, thumbDiskName(key)), makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255}), 0o600); err != nil {
		t.Fatal(err)
	}

	recoveryEntered := make(chan struct{})
	recoveryRelease := make(chan struct{})
	m := newManagerWithHooks(dir, "", 1, time.Second, func() {
		close(recoveryEntered)
		<-recoveryRelease
	}, nil)
	t.Cleanup(m.CancelAll)

	<-recoveryEntered
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelShort()
	if err := m.Wait(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait while startup recovery blocked = %v, want DeadlineExceeded", err)
	}
	close(recoveryRelease)
	if err := m.Wait(context.Background()); err != nil {
		t.Fatalf("Wait after startup recovery released = %v", err)
	}

	// Now block a disk warmup worker and verify Wait awaits it too.
	warmupEntered := make(chan struct{})
	warmupRelease := make(chan struct{})
	m.testWarmupBeforeLoad = func() {
		close(warmupEntered)
		<-warmupRelease
	}
	if !m.RequestDiskWarmup(key, nil) {
		t.Fatal("RequestDiskWarmup did not schedule worker")
	}
	<-warmupEntered

	shortCtx2, cancelShort2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelShort2()
	if err := m.Wait(shortCtx2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait while warmup worker blocked = %v, want DeadlineExceeded", err)
	}

	close(warmupRelease)
	if err := m.Wait(context.Background()); err != nil {
		t.Fatalf("Wait after warmup worker released = %v", err)
	}
}
