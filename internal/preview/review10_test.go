package preview

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// review10ManagedFiles lists the managed thumbnail files in dir.
func review10ManagedFiles(t *testing.T, dir string) []string {
	t.Helper()
	return review9BManagedFiles(t, dir)
}

// review10Commit commits a distinct frame for key through the normal disk
// commit path, failing the test when the frame is not published.
func review10Commit(t *testing.T, m *Manager, key string, shade color.RGBA) string {
	t.Helper()
	raw := makeRound54JPEGBytes(t, 2, 2, shade)
	stage := filepath.Join(m.cacheDir, ".tmp-review10-"+thumbDiskName(key)[:8]+".jpg")
	review9BWrite(t, stage, raw)
	path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 2, 2)), stage, 2, 2, m.gen)
	if !ok || path == "" {
		t.Fatalf("commit for %q was not published: path=%q ok=%t", key, path, ok)
	}
	return path
}

// Finding 1: a tombstone must keep blocking its rejected file even when a
// stale index (another manager committed an unrelated key) lets the read reach
// the disk. Both read paths are covered.
func TestReview10StaleIndexDoesNotBypassTombstone(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	const key = "station"

	setup := func(t *testing.T) (*Manager, *Manager) {
		t.Helper()
		dir := t.TempDir()
		a := NewManager(dir, "", 1, time.Second)
		t.Cleanup(a.CancelAll)
		a.WaitDiskIndexReady()
		rejectedRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		review9BWrite(t, a.diskPath(key), rejectedRaw)
		a.refreshDiskKeys()
		a.diskMu.Lock()
		a.tombstoneDiskThumb(a.diskPath(key))
		a.diskMu.Unlock()
		if thumbPathExists(thumbRejectedName(a.diskPath(key))) || thumbPathExists(thumbPendingName(a.diskPath(key))) {
			t.Fatal("test requires a tombstone without a persistent marker")
		}
		if _, tombstoned := a.diskRejected[thumbDiskName(key)]; !tombstoned {
			t.Fatal("setup did not tombstone the rejected frame")
		}
		b := NewManager(dir, "", 1, time.Second)
		t.Cleanup(b.CancelAll)
		b.WaitDiskIndexReady()
		// Another manager commits an unrelated key, so a's negative lookup and
		// disk index are stale while the tombstoned file is unchanged.
		review10Commit(t, b, "unrelated", color.RGBA{G: 255, A: 255})
		if !a.sharedDiskStateChanged() {
			t.Fatal("test setup did not make a's index stale")
		}
		return a, b
	}

	t.Run("GetThumbnail", func(t *testing.T) {
		a, _ := setup(t)
		if img, ok := a.GetThumbnail(key); ok || img != nil {
			t.Fatal("GetThumbnail served a tombstoned frame through a stale index")
		}
		if img, ok := a.GetMemoryThumbnail(key); ok || img != nil {
			t.Fatal("tombstoned frame was promoted into memory")
		}
	})

	t.Run("loadDiskThumbForWarmup", func(t *testing.T) {
		a, _ := setup(t)
		a.mu.Lock()
		gen := a.gen
		a.mu.Unlock()
		img, ok, _ := a.loadDiskThumbForWarmup(key, gen)
		if img != nil {
			t.Fatal("disk warmup served a tombstoned frame through a stale index")
		}
		if !ok {
			t.Fatal("tombstoned frame should be a verified miss so a capture can replace it")
		}
		if img, ok := a.GetMemoryThumbnail(key); ok || img != nil {
			t.Fatal("tombstoned frame was promoted into memory by the warmup")
		}
	})
}

// Finding 3: a backup restored by one manager's startup recovery is a shared
// cache mutation. Another manager that already indexed the directory must see
// it, and its quota admission must account for the recovered file.
func TestReview10BackupRecoveryPublishesSharedMutation(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	const key, fresh = "recovered", "fresh"
	live := filepath.Join(dir, thumbDiskName(key))

	a := NewManager(dir, "", 1, time.Second)
	t.Cleanup(a.CancelAll)
	a.WaitDiskIndexReady()
	a.mu.Lock()
	a.maxDiskFiles = 1
	a.mu.Unlock()

	// The backup appears after a's index was published; only b's startup
	// recovery restores it, and that mutation must invalidate a's index.
	review9BWrite(t, thumbBackupName(live), makeRound54JPEGBytes(t, 3, 3, color.RGBA{R: 255, A: 255}))

	b := NewManager(dir, "", 1, time.Second)
	t.Cleanup(b.CancelAll)
	b.WaitDiskIndexReady()
	if _, err := os.Lstat(live); err != nil {
		t.Fatalf("startup recovery did not restore the backup: %v", err)
	}

	if img, ok := a.GetThumbnail(key); !ok || img == nil {
		t.Fatal("a's stale index hid the frame another manager recovered")
	}

	review10Commit(t, a, fresh, color.RGBA{G: 255, A: 255})
	files := review10ManagedFiles(t, dir)
	if len(files) != 1 || files[0] != thumbDiskName(fresh) {
		t.Fatalf("quota 1 left %d files after the recovery mutation: %v", len(files), files)
	}
}

// Finding 4: when the reconciliation scan fails, the commit must not publish
// to disk on a possibly stale quota index.
func TestReview10ReconciliationScanFailureFallsBackToMemory(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	const kept, fresh = "kept", "fresh"

	a := NewManager(dir, "", 1, time.Second)
	t.Cleanup(a.CancelAll)
	a.WaitDiskIndexReady()
	a.mu.Lock()
	a.maxDiskFiles = 1
	a.mu.Unlock()

	b := NewManager(dir, "", 1, time.Second)
	t.Cleanup(b.CancelAll)
	b.WaitDiskIndexReady()
	b.mu.Lock()
	b.maxDiskFiles = 1
	b.mu.Unlock()
	review10Commit(t, b, kept, color.RGBA{R: 255, A: 255})

	a.mu.Lock()
	a.testScanDiskNames = func(string) (map[string]struct{}, error) {
		return nil, syscall.EIO
	}
	a.mu.Unlock()

	stage := filepath.Join(dir, ".tmp-review10-reconcile.jpg")
	review9BWrite(t, stage, makeRound54JPEGBytes(t, 2, 2, color.RGBA{G: 255, A: 255}))
	path, ok := a.commitDiskThumbIfGen(fresh, image.NewRGBA(image.Rect(0, 0, 2, 2)), stage, 2, 2, a.gen)
	if !ok {
		t.Fatal("commit failed instead of falling back to memory")
	}
	if path != "" {
		t.Fatalf("commit published %q to disk after a failed reconciliation scan", path)
	}
	files := review10ManagedFiles(t, dir)
	if len(files) != 1 || files[0] != thumbDiskName(kept) {
		t.Fatalf("failed reconciliation left %d files under quota 1: %v", len(files), files)
	}
	if _, ok := a.GetMemoryThumbnail(fresh); !ok {
		t.Fatal("memory-only fallback did not retain the captured frame")
	}
}

// Finding 5: a disk warmup waiting for the shared cache lock must release that
// wait when CancelAll runs, so Wait can drain and shutdown never hangs.
func TestReview10DiskWarmupReleasesLockWaitOnCancelAll(t *testing.T) {
	dir := t.TempDir()
	const key = "station"
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	seedIndexedThumbnail(t, m, key)

	entered := make(chan struct{})
	m.mu.Lock()
	m.testWarmupBeforeLoad = func() { close(entered) }
	m.mu.Unlock()

	unlock, err := lockThumbCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	if !m.RequestDiskWarmup(key, nil) {
		t.Fatal("warmup was not scheduled")
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("warmup worker never started")
	}
	time.Sleep(100 * time.Millisecond) // let the worker block on the held lock

	m.CancelAll()
	drainCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.Wait(drainCtx); err != nil {
		t.Fatalf("CancelAll + Wait stayed blocked on the held shared lock: %v", err)
	}
	unlock()
	released = true
}

// Finding 6: a finished capture whose request context is cancelled must stop
// waiting for the shared lock and remove its staging file.
func TestReview10FinishedCaptureLeavesLockOnRequestCancel(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	const key = "station"
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	unlock, err := lockThumbCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	parentCtx, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	stage := filepath.Join(dir, ".tmp-review10-cancel.jpg")
	review9BWrite(t, stage, makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255}))

	m.mu.Lock()
	job := &thumbJob{
		key:       key,
		parentCtx: parentCtx,
		mgrCtx:    m.runCtx,
		timeout:   time.Second,
		gen:       m.gen,
	}
	m.mu.Unlock()

	done := make(chan struct {
		path string
		ok   bool
	}, 1)
	go func() {
		path, ok := m.commitDiskThumbMetaIfGen(key, image.NewRGBA(image.Rect(0, 0, 2, 2)), stage, StreamMeta{Width: 2, Height: 2}, job.gen, job)
		done <- struct {
			path string
			ok   bool
		}{path, ok}
	}()
	time.Sleep(150 * time.Millisecond) // let the publication block on the cache lock
	cancelParent()
	select {
	case r := <-done:
		if r.ok {
			t.Fatalf("cancelled request published %q", r.path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("publisher stayed blocked after its request context was cancelled")
	}
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		t.Fatalf("staging file survived request cancellation: %v", err)
	}
	unlock()
	released = true
}

// Finding 7: a lock context that is already cancelled must fail before the
// lock file is created or the lock is taken.
func TestReview10CanceledLockContextCreatesNoLockFile(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	unlock, err := lockThumbCacheContext(ctx, dir)
	if !errors.Is(err, context.Canceled) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("lockThumbCacheContext(canceled) = unlock=%v err=%v, want context.Canceled", unlock != nil, err)
	}
	if unlock != nil {
		t.Fatal("cancelled lock reported success")
	}
	if _, statErr := os.Lstat(filepath.Join(dir, thumbCacheLockName)); !os.IsNotExist(statErr) {
		t.Fatalf("cancelled lock created the lock file: %v", statErr)
	}
}

// Finding 9: a tombstone stamp must identify the exact file it captured, not
// just size and modification time, so a replacement with identical metadata is
// not mistaken for the rejected frame. On Windows the identity comes from
// GetFileInformationByHandle; on Unix from dev/inode.
func TestReview10TombstoneStampDetectsReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, thumbDiskName("station"))
	raw := []byte("rejected-frame-bytes")
	review9BWrite(t, path, raw)
	stampTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, stampTime, stampTime); err != nil {
		t.Fatal(err)
	}
	stamp, ok := thumbStampForPath(path)
	if !ok {
		t.Fatal("thumbStampForPath rejected a regular file")
	}
	if !stamp.hasID {
		t.Fatal("platform supplied no file identity for a regular file")
	}
	if !stamp.matchesPath(path) {
		t.Fatal("stamp does not match the file it was captured from")
	}

	// Replace the rejected file with a distinct file of the same size and
	// modification time. Only the file identity can tell them apart.
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	review9BWrite(t, path, bytes.Repeat([]byte{'x'}, len(raw)))
	if err := os.Chtimes(path, stampTime, stampTime); err != nil {
		t.Fatal(err)
	}
	if stamp.matchesPath(path) {
		t.Fatal("stamp matched a distinct replacement with identical size and modification time")
	}
}
