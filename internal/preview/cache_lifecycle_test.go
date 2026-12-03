package preview

import (
	"context"
	"image"
	"image/color"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// TestSharedThumbCacheMutationStampMatchesReleasedLock pins the stamp a
// mutation records to the state other managers observe after the lock is
// released. On Windows the directory entry lags a write made through an open
// handle, so recording os.Stat around the touch would poison this manager's own
// seen stamp and make every later commit look like an external change.
func TestSharedThumbCacheMutationStampMatchesReleasedLock(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockThumbCache(dir)
	if err != nil {
		t.Fatalf("lockThumbCache: %v", err)
	}
	gen, stamp := noteSharedThumbCacheMutation(dir)
	unlock()

	if got := thumbCacheChangeStamp(dir); !got.equal(stamp) {
		t.Fatalf("recorded stamp %+v, directory reports %+v after release", stamp, got)
	}
	gotGen, gotStamp, known := sharedThumbCacheState(dir)
	if !known || gotGen != gen || !gotStamp.equal(stamp) {
		t.Fatalf("shared state = (%d, %+v, known=%t), want (%d, %+v, known=true)", gotGen, gotStamp, known, gen, stamp)
	}
}

// TestThumbCacheLockStampAdvancesWithoutWrap pins the fixed-width mutation
// token: every mutation overwrites a monotonic generation (plus a random
// nonce) at offset 0, so the observable stamp always moves even when the file
// size and modification-time quantum are unchanged, and the file never grows
// past the token width. An appended-byte counter repeated its stamp once the
// file wrapped at its bound.
func TestThumbCacheLockStampAdvancesWithoutWrap(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockThumbCache(dir)
	if err != nil {
		t.Fatalf("lockThumbCache: %v", err)
	}
	defer unlock()

	_, prev := noteSharedThumbCacheMutation(dir)
	if prev.size != thumbCacheLockTokenSize {
		t.Fatalf("first mutation did not publish the fixed-width token: %+v", prev)
	}
	seen := map[thumbCacheLockToken]struct{}{prev.token: {}}
	// More mutations than the old appended-byte bound (1024) so a wrapped
	// counter would repeat a stamp it already published.
	for i := 0; i < 2048; i++ {
		_, cur := noteSharedThumbCacheMutation(dir)
		if cur.size != thumbCacheLockTokenSize {
			t.Fatalf("mutation %d did not publish the fixed-width token: %+v", i, cur)
		}
		if cur.equal(prev) {
			t.Fatalf("stamp repeated after mutation %d: %+v", i, cur)
		}
		if _, dup := seen[cur.token]; dup {
			t.Fatalf("mutation %d republished token %x", i, cur.token)
		}
		seen[cur.token] = struct{}{}
		prev = cur
	}
	info, err := os.Stat(filepath.Join(dir, thumbCacheLockName))
	if err != nil {
		t.Fatalf("stat lock file: %v", err)
	}
	if info.Size() != thumbCacheLockTokenSize {
		t.Fatalf("lock file grew to %d bytes, want %d", info.Size(), thumbCacheLockTokenSize)
	}
	if got := thumbCacheChangeStamp(dir); !got.equal(prev) {
		t.Fatalf("stamp read by path %+v does not match the last mutation %+v", got, prev)
	}
}

// TestStartupEvictionPublishesSharedMutation covers quota enforcement during a
// merge (startup) disk-index install: deleting live thumbnails another manager
// may have indexed must advance the shared generation instead of only
// recording this manager's own view.
func TestStartupEvictionPublishesSharedMutation(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	now := time.Now()
	for i, key := range []string{"older-a", "older-b"} {
		path := filepath.Join(dir, thumbDiskName(key))
		if err := os.WriteFile(path, []byte("thumb"), 0o600); err != nil {
			t.Fatal(err)
		}
		aged := now.Add(-time.Duration(2-i) * time.Hour)
		if err := os.Chtimes(path, aged, aged); err != nil {
			t.Fatal(err)
		}
	}
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()
	// A fresh directory has no recorded shared generation yet; the eviction
	// below must publish the first mutation.
	beforeGen, _, _ := sharedThumbCacheState(dir)

	mgr.mu.Lock()
	mgr.maxDiskFiles = 1
	mgr.maxDiskBytes = maxDiskCacheBytes
	mgr.mu.Unlock()
	unlock, err := lockThumbCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	mgr.diskMu.Lock()
	installed := mgr.installDiskIndexLocked(true)
	mgr.diskMu.Unlock()
	unlock()
	if !installed {
		t.Fatal("merge disk-index install failed")
	}

	afterGen, afterStamp, known := sharedThumbCacheState(dir)
	if !known || afterGen != beforeGen+1 {
		t.Fatalf("shared generation %d -> %d (known=%t), want exactly one mutation", beforeGen, afterGen, known)
	}
	if _, err := os.Stat(filepath.Join(dir, thumbDiskName("older-a"))); err == nil {
		t.Fatal("quota eviction did not remove the oldest live thumbnail")
	}
	if _, err := os.Stat(filepath.Join(dir, thumbDiskName("older-b"))); err != nil {
		t.Fatalf("quota eviction removed the newest thumbnail too: %v", err)
	}
	mgr.mu.Lock()
	seenGen, seenStamp, seenKnown := mgr.diskSeenGen, mgr.diskSeenStamp, mgr.diskSeenKnown
	mgr.mu.Unlock()
	if !seenKnown || seenGen != afterGen || !seenStamp.equal(afterStamp) {
		t.Fatalf("manager recorded (%d, %+v, known=%t), shared state is (%d, %+v)", seenGen, seenStamp, seenKnown, afterGen, afterStamp)
	}
	if got := thumbCacheChangeStamp(dir); !seenStamp.equal(got) {
		t.Fatalf("manager's seen stamp %+v does not match the directory's %+v", seenStamp, got)
	}
}

// TestStartupEvictionCancelStillPublishesMutation is the P2-2 regression: a
// cancellation that restarts the index scan must not swallow the eviction the
// abandoned attempt already performed. Without publishing the deletions while
// the shared lock is still held, the retry scans a directory that already fits
// the quota and never reports the removals, so managers that indexed the
// evicted files keep serving them.
func TestStartupEvictionCancelStillPublishesMutation(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	now := time.Now()
	for i, key := range []string{"cancel-old", "cancel-new"} {
		path := filepath.Join(dir, thumbDiskName(key))
		if err := os.WriteFile(path, []byte("thumb"), 0o600); err != nil {
			t.Fatal(err)
		}
		aged := now.Add(-time.Duration(2-i) * time.Hour)
		if err := os.Chtimes(path, aged, aged); err != nil {
			t.Fatal(err)
		}
	}
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()
	beforeGen, _, _ := sharedThumbCacheState(dir)

	mgr.mu.Lock()
	mgr.maxDiskFiles = 1
	mgr.maxDiskBytes = maxDiskCacheBytes
	mgr.mu.Unlock()
	var cancelOnce sync.Once
	cancelled := false
	mgr.testDiskPublishOp = func(op, _, _ string) error {
		if op == "sync-evict-live" {
			cancelOnce.Do(func() {
				cancelled = true
				// Cancel while the install holds diskMu: the attempt must
				// restart, and the retry finds the quota already satisfied.
				mgr.CancelAll()
			})
		}
		return nil
	}
	mgr.diskMu.Lock()
	unlockCache, err := lockThumbCache(dir)
	if err != nil {
		mgr.diskMu.Unlock()
		t.Fatal(err)
	}
	installed := mgr.installDiskIndexLocked(true)
	unlockCache()
	mgr.diskMu.Unlock()
	if !installed {
		t.Fatal("merge disk-index install failed")
	}
	if !cancelled {
		t.Fatal("quota eviction never reached the injected cancellation point")
	}

	afterGen, afterStamp, known := sharedThumbCacheState(dir)
	if !known || afterGen != beforeGen+1 {
		t.Fatalf("shared generation %d -> %d (known=%t), want the cancelled attempt's eviction published", beforeGen, afterGen, known)
	}
	if _, err := os.Stat(filepath.Join(dir, thumbDiskName("cancel-old"))); err == nil {
		t.Fatal("quota eviction did not remove the oldest live thumbnail")
	}
	if _, err := os.Stat(filepath.Join(dir, thumbDiskName("cancel-new"))); err != nil {
		t.Fatalf("quota eviction removed the newest thumbnail too: %v", err)
	}
	mgr.mu.Lock()
	seenGen, seenStamp, seenKnown := mgr.diskSeenGen, mgr.diskSeenStamp, mgr.diskSeenKnown
	mgr.mu.Unlock()
	if !seenKnown || seenGen != afterGen || !seenStamp.equal(afterStamp) {
		t.Fatalf("manager recorded (%d, %+v, known=%t), shared state is (%d, %+v)", seenGen, seenStamp, seenKnown, afterGen, afterStamp)
	}
}

// TestQuotaPreparationPublishesEviction is the P3-1 regression: quota
// preparation may evict before the commit decides to proceed. If the commit
// then aborts (a superseded capture, a failed write), the deletions must
// already be visible to other managers instead of leaving them to trust an
// index that still lists the removed frames.
func TestQuotaPreparationPublishesEviction(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	for _, key := range []string{"quota-a", "quota-b"} {
		if err := os.WriteFile(filepath.Join(dir, thumbDiskName(key)), []byte("thumb"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()
	beforeGen, _, _ := sharedThumbCacheState(dir)

	mgr.diskMu.Lock()
	unlockCache, err := lockThumbCache(dir)
	if err != nil {
		mgr.diskMu.Unlock()
		t.Fatal(err)
	}
	admitted := mgr.prepareDiskQuotaForCommitLocked(thumbDiskName("quota-new"), 8, 1, maxDiskCacheBytes)
	unlockCache()
	mgr.diskMu.Unlock()
	if !admitted {
		t.Fatal("quota preparation refused an entry that fits after eviction")
	}

	afterGen, afterStamp, known := sharedThumbCacheState(dir)
	if !known || afterGen != beforeGen+1 {
		t.Fatalf("shared generation %d -> %d (known=%t), want the preparation's eviction published", beforeGen, afterGen, known)
	}
	for _, key := range []string{"quota-a", "quota-b"} {
		if _, err := os.Stat(filepath.Join(dir, thumbDiskName(key))); !os.IsNotExist(err) {
			t.Fatalf("quota preparation left %s in place (err=%v)", key, err)
		}
	}
	mgr.mu.Lock()
	seenGen, seenStamp, seenKnown := mgr.diskSeenGen, mgr.diskSeenStamp, mgr.diskSeenKnown
	mgr.mu.Unlock()
	if !seenKnown || seenGen != afterGen || !seenStamp.equal(afterStamp) {
		t.Fatalf("manager recorded (%d, %+v, known=%t), shared state is (%d, %+v)", seenGen, seenStamp, seenKnown, afterGen, afterStamp)
	}
}

// TestClearCacheWithoutSharedLockDoesNotPublishMutation pins the ClearCache
// guard: a clear that never acquired the shared lock removed nothing, so it
// must not bump the shared generation or touch a lock descriptor it does not
// own.
func TestClearCacheWithoutSharedLockDoesNotPublishMutation(t *testing.T) {
	dir := t.TempDir()
	// A directory squatting on the lock name makes both the shared lock and
	// the startup lock acquisition fail deterministically.
	if err := os.Mkdir(filepath.Join(dir, thumbCacheLockName), 0o700); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()
	before, _, knownBefore := sharedThumbCacheState(dir)
	if err := mgr.ClearCache(); err == nil {
		t.Fatal("ClearCache succeeded without the shared lock")
	}
	after, _, knownAfter := sharedThumbCacheState(dir)
	if knownAfter != knownBefore || after != before {
		t.Fatalf("failed clear published a shared mutation: (%d, known=%t) -> (%d, known=%t)", before, knownBefore, after, knownAfter)
	}
}

// TestStartupSweepPublishesSharedMutation covers the other startup directory
// change: reclaiming an aged crash leftover must publish a shared mutation so a
// manager that already indexed the directory reconciles instead of trusting a
// stale index.
func TestStartupSweepPublishesSharedMutation(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, ".tmp-crashed.jpg")
	if err := os.WriteFile(stale, []byte("staging"), 0o600); err != nil {
		t.Fatal(err)
	}
	aged := time.Now().Add(-2 * staleTempFileAge)
	if err := os.Chtimes(stale, aged, aged); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("aged staging file survived the startup sweep: %v", err)
	}
	// The sweep precedes the index install, so the mutation may be published
	// just after the index reports ready.
	deadline := time.Now().Add(5 * time.Second)
	for {
		gen, _, known := sharedThumbCacheState(dir)
		if known && gen > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("startup sweep did not publish a shared mutation (gen=%d known=%t)", gen, known)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestTombstonedThumbnailStaysAbsentFromDiskMirror pins the index exclusion: a
// tombstoned live file stays in quota accounting (it occupies disk) but must
// never be republished as a servable cached thumbnail by a directory scan.
func TestTombstonedThumbnailStaysAbsentFromDiskMirror(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()

	const key = "rejected"
	path := filepath.Join(dir, thumbDiskName(key))
	if err := os.WriteFile(path, makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255}), 0o600); err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(path)
	mgr.mu.Lock()
	mgr.diskRejected = map[string]struct{}{name: {}}
	mgr.mu.Unlock()

	mgr.diskMu.Lock()
	installed := mgr.installDiskIndexLocked(false)
	mgr.diskMu.Unlock()
	if !installed {
		t.Fatal("disk-index install failed")
	}
	mgr.mu.Lock()
	_, indexed := mgr.diskKeys[name]
	entry := mgr.diskEntries[name]
	mgr.mu.Unlock()
	if indexed {
		t.Fatal("tombstoned name returned to the disk mirror")
	}
	if entry == nil {
		t.Fatal("tombstoned file left quota accounting")
	}
}

// TestRequestThumbnailHealsStuckTransactionMarker covers the self-healing
// path: a live file guarded by a transaction marker a previous process could
// not resolve must report a verified miss so the request falls back to a
// capture (whose commit retires the marker), instead of being dropped silently.
func TestRequestThumbnailHealsStuckTransactionMarker(t *testing.T) {
	dir := t.TempDir()
	const key = "stuck-txn"
	const stream = "http://example.test/live"
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()

	live := mgr.diskPath(key)
	if err := os.WriteFile(live, makeRound54JPEGBytes(t, 2, 2, color.RGBA{G: 255, A: 255}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(thumbPendingName(live), []byte("checkpoint\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr.refreshDiskKeys()

	// Hold the only worker slot so the fallback capture stays queued and
	// observable instead of spawning FFmpeg.
	mgr.mu.Lock()
	mgr.activeCount = 1
	mgr.mu.Unlock()
	mgr.RequestThumbnail(t.Context(), ThumbnailRequest{Key: key, StreamURL: stream}, nil)

	deadline := time.Now().Add(5 * time.Second)
	for {
		mgr.mu.Lock()
		queued := len(mgr.pending)
		var target string
		if queued > 0 {
			target = mgr.pending[0].req.StreamURL
		}
		mgr.mu.Unlock()
		if queued == 1 && target == stream {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("transaction-guarded request never reached a capture (queued=%d, target=%q)", queued, target)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRequestThumbnailHealsUnreadableCacheFile covers a cache file this
// process cannot read: the warmup must report a verified miss so the request
// queues a capture that can replace it, instead of dropping the request forever
// on a read error.
func TestRequestThumbnailHealsUnreadableCacheFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows chmod does not deny reading the file")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read a 0o000 file")
	}
	dir := t.TempDir()
	const key = "unreadable"
	const stream = "http://example.test/unreadable"
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()

	live := mgr.diskPath(key)
	if err := os.WriteFile(live, makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 128, A: 255}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(live, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(live, 0o600) })
	mgr.refreshDiskKeys()

	mgr.mu.Lock()
	mgr.activeCount = 1
	mgr.mu.Unlock()
	mgr.RequestThumbnail(t.Context(), ThumbnailRequest{Key: key, StreamURL: stream}, nil)

	deadline := time.Now().Add(5 * time.Second)
	for {
		mgr.mu.Lock()
		queued := len(mgr.pending)
		var target string
		if queued > 0 {
			target = mgr.pending[0].req.StreamURL
		}
		mgr.mu.Unlock()
		if queued == 1 && target == stream {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("unreadable cache file never reached a capture (queued=%d, target=%q)", queued, target)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestIsThumbnailStaleIgnoresUnservableFiles pins the two states that make a
// live file unreadable even though it exists: an unresolved transaction marker,
// and a tombstone bound to the same file when another manager changed the
// shared cache state. Both must report "not cached" rather than stale.
func TestIsThumbnailStaleIgnoresUnservableFiles(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	writeStaleLive := func(t *testing.T, mgr *Manager, key string) string {
		t.Helper()
		live := mgr.diskPath(key)
		if err := os.WriteFile(live, makeRound54JPEGBytes(t, 2, 2, color.RGBA{B: 255, A: 255}), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(live, old, old); err != nil {
			t.Fatal(err)
		}
		mgr.refreshDiskKeys()
		return live
	}

	t.Run("transaction marker", func(t *testing.T) {
		mgr := NewManager(t.TempDir(), "", 1, time.Second)
		t.Cleanup(mgr.CancelAll)
		mgr.WaitDiskIndexReady()
		const key = "guarded"
		live := writeStaleLive(t, mgr, key)
		if err := os.WriteFile(thumbPendingName(live), []byte("checkpoint\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if mgr.IsThumbnailStale(key, time.Minute) {
			t.Fatal("a transaction-guarded frame was reported as a cached stale thumbnail")
		}
	})

	t.Run("tombstone after shared change", func(t *testing.T) {
		dir := t.TempDir()
		mgr := NewManager(dir, "", 1, time.Second)
		t.Cleanup(mgr.CancelAll)
		mgr.WaitDiskIndexReady()
		const key = "rejected"
		live := writeStaleLive(t, mgr, key)

		mgr.diskMu.Lock()
		mgr.tombstoneDiskThumb(live)
		mgr.diskMu.Unlock()
		// Another manager commits an unrelated key, so this manager's index is
		// stale and the tombstone must still be honoured.
		unlock, err := lockThumbCache(dir)
		if err != nil {
			t.Fatal(err)
		}
		noteSharedThumbCacheMutation(dir)
		unlock()
		if mgr.IsThumbnailStale(key, time.Minute) {
			t.Fatal("a tombstoned frame was reported as a cached stale thumbnail")
		}
	})
}

// TestRestoreNoClobberCollisionRetiresRestoreMarker covers the exclusive-copy
// backup restore: when O_EXCL collides with a valid thumbnail another writer
// published, the restore's own intent marker must be retired, the destination
// must not be tombstoned, and the marker removal must be reported as a disk
// mutation so managers holding a negative lookup reconcile. An unrelated
// rejection marker for the same name must survive: retiring it would make a
// frame another transaction rejected servable again.
func TestRestoreNoClobberCollisionRetiresRestoreMarker(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()

	live := filepath.Join(dir, thumbDiskName("live"))
	backup := thumbBackupName(live)
	if err := os.WriteFile(backup, makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255}), 0o600); err != nil {
		t.Fatal(err)
	}
	rejected := thumbRejectedName(live)
	if err := os.WriteFile(rejected, []byte("rejected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	winner := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	mgr.testRestoreNoClobber = func(stage, dst string, prepare func() error, checkpoint func(os.FileInfo) error) error {
		if err := prepare(); err != nil {
			return err
		}
		// Another writer publishes its own valid frame at the live name between
		// our intent marker and O_EXCL.
		if err := os.WriteFile(dst, winner, 0o600); err != nil {
			return err
		}
		return &os.PathError{Op: "restore", Path: dst, Err: os.ErrExist}
	}
	beforeGen, _, _ := sharedThumbCacheState(dir)
	mgr.diskMu.Lock()
	unlockCache, err := lockThumbCache(dir)
	if err != nil {
		mgr.diskMu.Unlock()
		t.Fatal(err)
	}
	mutated, stuck := mgr.restoreThumbBackupNoClobber(live, backup)
	if mutated {
		// recoverThumbTransactions publishes a reported mutation exactly here.
		mgr.noteSharedDiskMutationLocked()
	}
	unlockCache()
	mgr.diskMu.Unlock()
	if !mutated || stuck {
		t.Fatalf("collision reported mutated=%t stuck=%t, want the marker retirement published", mutated, stuck)
	}
	if _, err := os.Lstat(thumbPendingName(live)); !os.IsNotExist(err) {
		t.Fatalf("stale restore intent marker survived the collision: %v", err)
	}
	if _, err := os.Lstat(rejected); err != nil {
		t.Fatalf("an unrelated rejection marker was retired with the restore marker: %v", err)
	}
	if got, err := os.ReadFile(live); err != nil || string(got) != string(winner) {
		t.Fatalf("another writer's frame was disturbed (err=%v)", err)
	}
	// Recovery publishes the marker retirement through the shared generation:
	// a manager that cached a negative lookup must reconcile.
	afterGen, _, known := sharedThumbCacheState(dir)
	if !known || afterGen != beforeGen+1 {
		t.Fatalf("shared generation %d -> %d (known=%t), want the marker retirement published", beforeGen, afterGen, known)
	}
}

func TestConcurrentThumbnailPromotionReturnsCachedImage(t *testing.T) {
	mgr := NewManager(t.TempDir(), "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()
	const key = "shared"
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	if err := os.WriteFile(mgr.diskPath(key), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	mgr.refreshDiskKeys()

	var winner image.Image
	mgr.testBeforeDiskCommit = func() {
		mgr.testBeforeDiskCommit = nil
		mgr.mu.Lock()
		gen := mgr.gen
		mgr.mu.Unlock()
		winner, _ = mgr.loadDiskThumbIfGen(key, gen)
	}
	img, ok := mgr.GetThumbnail(key)
	if winner == nil || !ok || img != winner {
		t.Fatalf("second promotion returned %v, %v, first image %p", img, ok, winner)
	}
}

func TestSupersededWarmupPreservesReplacementDiskEntry(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()
	const key = "replaced"
	path := mgr.diskPath(key)
	original := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	mgr.refreshDiskKeys()
	replacement := image.NewRGBA(image.Rect(0, 0, 3, 3))
	temp := filepath.Join(dir, ".tmp-replacement.jpg")
	raw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})
	if err := os.WriteFile(temp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	mgr.testBeforeDiskCommit = func() {
		mgr.storeMemThumb(key, replacement, temp)
		mgr.mu.Lock()
		mgr.clearMemThumbsLocked()
		mgr.mu.Unlock()
	}
	mgr.mu.Lock()
	gen := mgr.gen
	mgr.mu.Unlock()
	mgr.runDiskWarmup(key, gen)
	mgr.testBeforeDiskCommit = nil

	img, ok := mgr.GetThumbnail(key)
	if !ok || img.Bounds() != replacement.Bounds() {
		t.Fatalf("replacement disk entry after old warmup = %v, %v", img, ok)
	}
}

func TestDiskWarmupAfterCancelDuringInFlightStartsFreshPromotion(t *testing.T) {
	for _, cancel := range []struct {
		name string
		run  func(*Manager)
	}{
		{"CancelAll", (*Manager).CancelAll},
		{"HandleMemoryPressure", func(m *Manager) { m.HandleMemoryPressure() }},
	} {
		for _, request := range []string{"RequestDiskWarmup", "RequestThumbnail"} {
			t.Run(cancel.name+"/"+request, func(t *testing.T) {
				mgr := NewManager(t.TempDir(), "", 1, time.Second)
				t.Cleanup(mgr.CancelAll)
				mgr.WaitDiskIndexReady()
				const key = "recover"
				raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
				if err := os.WriteFile(mgr.diskPath(key), raw, 0o600); err != nil {
					t.Fatal(err)
				}
				mgr.refreshDiskKeys()

				// Block both the stale worker and its replacement inside load.
				// The stale worker must finish while the replacement is still
				// registered and running, because only then does its cleanup
				// exercise the pointer-identity check: a delete by key alone
				// would evict the live replacement and strand its waiters.
				started := make(chan int, 2)
				releases := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
				var releaseOnce [2]sync.Once
				release := func(call int) {
					releaseOnce[call].Do(func() { close(releases[call]) })
				}
				defer release(0)
				defer release(1)
				var callMu sync.Mutex
				calls := 0
				mgr.testWarmupBeforeLoad = func() {
					callMu.Lock()
					calls++
					call := calls - 1
					callMu.Unlock()
					if call >= len(releases) {
						return
					}
					started <- call
					<-releases[call]
				}
				waitStart := func(call int) {
					t.Helper()
					select {
					case got := <-started:
						if got != call {
							t.Fatalf("worker %d started while waiting for worker %d", got, call)
						}
					case <-time.After(5 * time.Second):
						t.Fatalf("worker %d never started", call)
					}
				}

				stale := make(chan bool, 1)
				if !mgr.startDiskWarmup(key, func(_ image.Image, ok bool) { stale <- ok }, false) {
					t.Fatal("initial promotion was not scheduled")
				}
				waitStart(0)
				cancel.run(mgr)

				promoted := make(chan struct{}, 1)
				switch request {
				case "RequestDiskWarmup":
					if !mgr.RequestDiskWarmup(key, func() { promoted <- struct{}{} }) {
						t.Fatalf("RequestDiskWarmup after %s was dropped", cancel.name)
					}
				case "RequestThumbnail":
					mgr.RequestThumbnail(t.Context(), ThumbnailRequest{Key: key, StreamURL: "http://example.test/live"}, func(res ThumbnailResult) {
						if res.Err == nil && res.Image != nil {
							promoted <- struct{}{}
						}
					})
				}
				waitStart(1)

				// The replacement is now blocked inside load and owns
				// m.warmups[key]. Keep it there while the stale worker runs.
				mgr.mu.Lock()
				replacement := mgr.warmups[key]
				registered := replacement != nil && replacement.started && replacement.gen == mgr.gen
				mgr.mu.Unlock()
				if !registered {
					t.Fatal("replacement promotion was not registered while it ran")
				}

				release(0)
				select {
				case ok := <-stale:
					if ok {
						t.Error("stale promotion delivered a successful result after the generation bump")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("stale promotion never reported its supersession")
				}

				// The stale worker's cleanup ran before its callback fired. It
				// must leave the replacement registered.
				mgr.mu.Lock()
				current := mgr.warmups[key]
				mgr.mu.Unlock()
				if current != replacement {
					t.Fatalf("stale promotion removed the replacement worker: m.warmups[%q] = %p, want %p", key, current, replacement)
				}
				if _, ok := mgr.GetMemoryThumbnail(key); ok {
					t.Fatal("replacement published into the memory cache before it was released")
				}

				release(1)
				select {
				case <-promoted:
				case <-time.After(5 * time.Second):
					t.Fatalf("replacement promotion did not deliver after %s", cancel.name)
				}
				if _, ok := mgr.GetMemoryThumbnail(key); !ok {
					t.Error("replacement promotion did not publish into the memory cache")
				}
			})
		}
	}
}

func TestLogoCacheCountsSixteenBitPixels(t *testing.T) {
	r := NewLogoResolver(t.TempDir())
	img := image.NewNRGBA64(image.Rect(0, 0, 8, 8))
	r.storeDecoded("logo", img)
	if r.decodedBytes != int64(len(img.Pix)) {
		t.Fatalf("cache accounted for %d bytes of %d", r.decodedBytes, len(img.Pix))
	}
	// The cache inspects bounds only. This models a decoded 128 MiB logo
	// without allocating its pixels in the test.
	large := &image.NRGBA64{Rect: image.Rect(0, 0, 4096, 4096)}
	r.storeDecoded("oversized", large)
	if len(r.decoded) != 1 || r.decoded["logo"] != img || r.decodedBytes != int64(len(img.Pix)) {
		t.Fatal("oversized logo displaced the existing cache entry")
	}
	r.removeDecodedLocked("logo")
	if r.decodedBytes != 0 || r.lru.Len() != 0 || len(r.lruIndex) != 0 {
		t.Fatal("removing the logo did not clear its bytes and LRU entry")
	}
}

type latencyTransportFunc func(*http.Request) (*http.Response, error)

func (f latencyTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRefreshLatencyBypassesFreshCacheAndCoalescesInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr := NewManager("", "", 1, time.Second)
		defer mgr.CancelAll()
		const key = "key"
		const stream = "http://127.0.0.1/live"
		mgr.mu.Lock()
		mgr.storeLatencyLocked(key, LatencyEntry{ProbedAt: time.Now()})
		mgr.mu.Unlock()

		release := make(chan struct{})
		var requests int
		client := &http.Client{Transport: latencyTransportFunc(func(*http.Request) (*http.Response, error) {
			requests++
			<-release
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("media"))}, nil
		})}
		defer func() {
			if release != nil {
				close(release)
				synctest.Wait()
			}
		}()
		var cached, measured []LatencyEntry
		mgr.RequestLatency(t.Context(), client, key, stream, "", nil, func(entry LatencyEntry) { cached = append(cached, entry) })
		if len(cached) != 1 || cached[0].Reachable {
			t.Fatalf("automatic probe did not use the seeded result: %+v", cached)
		}
		onDone := func(entry LatencyEntry) { measured = append(measured, entry) }
		mgr.RefreshLatency(t.Context(), client, key, stream, "", nil, onDone)
		mgr.RefreshLatency(t.Context(), client, key, stream, "", nil, onDone)
		synctest.Wait()
		if requests != 1 || len(measured) != 0 {
			t.Errorf("refresh started %d requests and reported %d results while blocked", requests, len(measured))
		}
		close(release)
		synctest.Wait()
		release = nil
		entry, ok := mgr.GetLatency(key)
		if !ok || !entry.Reachable || len(measured) != 1 || measured[0] != entry {
			t.Errorf("refreshed cache = %+v, %v; measured %v", entry, ok, measured)
		}
	})
}

func TestInvalidatedLatencyCannotReplaceFreshProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr := NewManager("", "", 1, time.Second)
		defer mgr.CancelAll()
		old, fresh := make(chan struct{}), make(chan struct{})
		client := &http.Client{Transport: latencyTransportFunc(func(req *http.Request) (*http.Response, error) {
			status := http.StatusOK
			if req.URL.Path == "/old" {
				<-old
				status = http.StatusNotFound
			} else {
				<-fresh
			}
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("media"))}, nil
		})}
		var delivered []LatencyEntry
		done := func(e LatencyEntry) { delivered = append(delivered, e) }
		mgr.RequestLatency(t.Context(), client, "key", "http://127.0.0.1/old", "", nil, done)
		synctest.Wait()
		mgr.InvalidateLatencies([]string{"key"})
		mgr.RequestLatency(t.Context(), client, "key", "http://127.0.0.1/fresh", "", nil, done)
		synctest.Wait()
		close(old)
		synctest.Wait()
		_, busy := mgr.IsPendingOrCooling("key")
		if len(delivered) != 0 || !busy {
			t.Errorf("old probe delivered %v, replacement busy = %v", delivered, busy)
		}
		close(fresh)
		synctest.Wait()
		entry, ok := mgr.GetLatency("key")
		if !ok || !entry.Reachable || len(delivered) != 1 || delivered[0] != entry {
			t.Fatalf("fresh probe cache = %+v, %v; delivered %v", entry, ok, delivered)
		}
	})
}

func TestInvalidatedThumbnailJobCannotSuppressReplacement(t *testing.T) {
	m := NewManager("", "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	// Hold the only worker slot. Advance the first job to the point directly
	// after scheduling but before its goroutine has acquired the manager lock.
	m.activeCount = 1
	oldResult := make(chan ThumbnailResult, 1)
	freshResult := make(chan ThumbnailResult, 1)
	req := ThumbnailRequest{Key: "channel", StreamURL: "unused-old:", Force: true}
	m.RequestThumbnail(t.Context(), req, func(r ThumbnailResult) { oldResult <- r })
	old := m.pending[0]
	m.pending = nil
	m.InvalidateThumbnails([]string{req.Key})
	req.StreamURL = "unused-new:"
	m.RequestThumbnail(t.Context(), req, func(r ThumbnailResult) { freshResult <- r })
	m.runThumbJob(old)
	select {
	case r := <-oldResult:
		t.Errorf("invalidated capture delivered %v", r.Err)
	default:
	}
	select {
	case r := <-freshResult:
		if r.Err == nil || !strings.Contains(r.Err.Error(), "unused-new") {
			t.Errorf("expected fresh input error, got %v", r.Err)
		}
	case <-time.After(time.Second):
		t.Error("replacement capture was dropped")
	}
}

func TestQueuedThumbnailOwnsRequestHeaders(t *testing.T) {
	m := NewManager("", "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.activeCount = 1
	headers := map[string]string{"X-Channel": "original"}
	m.RequestThumbnail(t.Context(), ThumbnailRequest{Key: "channel", StreamURL: "http://example.test/stream", Headers: headers}, nil)
	headers["X-Channel"] = "next"
	if got := m.pending[0].req.Headers["X-Channel"]; got != "original" {
		t.Fatalf("queued capture inherited caller's later header %q", got)
	}
}

func TestInvalidationWhileWarmupDeliversSkipsOldCapture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(t.TempDir(), "", 1, time.Second)
		defer m.CancelAll()
		m.WaitDiskIndexReady()
		const key = "channel"
		if err := os.WriteFile(m.diskPath(key), []byte("unreadable image"), 0600); err != nil {
			t.Fatal(err)
		}
		m.refreshDiskKeys()
		m.testWarmupBeforeDeliver = func() { m.InvalidateThumbnails([]string{key}) }
		// Keep fallback captures queued so their input can be observed without FFmpeg.
		m.activeCount = 1
		m.RequestThumbnail(t.Context(), ThumbnailRequest{Key: key, StreamURL: "http://example.test/old"}, nil)
		synctest.Wait()
		m.RequestThumbnail(t.Context(), ThumbnailRequest{Key: key, StreamURL: "http://example.test/new", Force: true}, nil)
		if len(m.pending) != 1 {
			t.Fatalf("queued %d captures, want one", len(m.pending))
		}
		if got := m.pending[0].req.StreamURL; got != "http://example.test/new" {
			t.Fatalf("queued %q after invalidation", got)
		}
	})
}

func TestRefreshLatencyWaitsForCapacityAndHonorsCancellation(t *testing.T) {
	for _, action := range []string{"release capacity", "cancel parent", "cancel manager"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := NewManager("", "", 1, time.Second)
				defer m.CancelAll()
				m.latencySem = make(chan struct{}, 1)
				m.latencySem <- struct{}{}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				const stream = "http://127.0.0.1/stream"
				var probes int
				client := &http.Client{Transport: latencyTransportFunc(func(*http.Request) (*http.Response, error) {
					probes++
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("media"))}, nil
				})}
				var results []LatencyEntry
				done := func(entry LatencyEntry) { results = append(results, entry) }
				m.RequestLatency(ctx, client, "automatic", stream, "", nil, done)
				m.RefreshLatency(ctx, client, "manual", stream, "", nil, done)
				synctest.Wait()
				_, pending := m.IsPendingOrCooling("manual")
				_, autoPending := m.IsPendingOrCooling("automatic")
				if !pending || autoPending || probes != 0 || len(results) != 0 {
					t.Fatalf("saturated probes: manual pending=%t, automatic pending=%t, probes=%d, results=%d",
						pending, autoPending, probes, len(results))
				}
				// Waiting in the queue must not consume the HTTP probe timeout.
				time.Sleep(5 * time.Second)
				switch action {
				case "cancel parent":
					cancel()
				case "cancel manager":
					m.CancelAll()
				}
				synctest.Wait()
				<-m.latencySem
				synctest.Wait()

				if action == "release capacity" {
					if probes != 1 || len(results) != 1 || !results[0].Reachable {
						t.Fatalf("manual request was lost: probes=%d, results=%+v", probes, results)
					}
				} else if _, pending := m.IsPendingOrCooling("manual"); pending || probes != 0 || len(results) != 0 {
					t.Fatalf("cancelled request survived: pending=%t, probes=%d, results=%+v", pending, probes, results)
				}
			})
		})
	}
}

func TestLogoClearDecodedCacheKeepsIndexAndInvalidatesInflight(t *testing.T) {
	r := NewLogoResolver(t.TempDir())
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	const assetPath = "/logos/cctv1.png"
	r.mu.Lock()
	r.normal["cctv1"] = logoEntry{path: assetPath, dirIdx: 0}
	r.indexed.Store(true)
	r.mu.Unlock()
	r.storeDecoded(assetPath, img)

	r.mu.Lock()
	beforeGen := r.gen
	r.mu.Unlock()

	// The clear must take only r.mu: holding scanMu (as Reload would) must not
	// make it wait for a directory scan to finish.
	r.scanMu.Lock()
	done := make(chan struct{})
	go func() {
		r.ClearDecodedCache()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		r.scanMu.Unlock()
		t.Fatal("ClearDecodedCache waited on scanMu")
	}
	r.scanMu.Unlock()

	r.mu.Lock()
	if len(r.decoded) != 0 || r.decodedBytes != 0 {
		t.Errorf("decoded cache not cleared: %d entries, %d bytes", len(r.decoded), r.decodedBytes)
	}
	if r.lru != nil && r.lru.Len() != 0 {
		t.Errorf("LRU still holds %d entries", r.lru.Len())
	}
	if len(r.lruIndex) != 0 {
		t.Errorf("LRU index still holds %d entries", len(r.lruIndex))
	}
	if r.gen != beforeGen+1 {
		t.Errorf("generation = %d, want %d", r.gen, beforeGen+1)
	}
	if _, ok := r.normal["cctv1"]; !ok {
		t.Error("filename index was dropped by the decoded-cache clear")
	}
	r.mu.Unlock()

	// A decode that captured the pre-clear generation must not repopulate the
	// cache; one that captures the new generation may.
	r.storeDecodedIfGen(assetPath, img, beforeGen)
	r.mu.Lock()
	repopulated := len(r.decoded)
	r.mu.Unlock()
	if repopulated != 0 {
		t.Fatal("stale in-flight decode repopulated the cleared cache")
	}
	r.storeDecodedIfGen(assetPath, img, beforeGen+1)
	r.mu.Lock()
	republished := len(r.decoded)
	r.mu.Unlock()
	if republished != 1 {
		t.Fatalf("current-generation decode was not published: %d entries", republished)
	}

	if got := r.ResolvePath("CCTV1", false); got != assetPath {
		t.Fatalf("ResolvePath after clear = %q, want %q", got, assetPath)
	}
}

func TestBadgeInFlightDuringClearDoesNotRepopulateDecodedCache(t *testing.T) {
	r := NewLogoResolver(t.TempDir())
	r.Index()
	synctest.Test(t, func(t *testing.T) {
		beforeStore, resume := make(chan struct{}), make(chan struct{})
		r.testBeforeStoreDecoded = func() {
			close(beforeStore)
			<-resume
		}
		const name = "Badge station"
		result := make(chan image.Image, 1)
		go func() {
			img, _ := r.ResolveOrGenerateBadge(name, false)
			result <- img
		}()
		synctest.Wait()
		select {
		case <-beforeStore:
		default:
			close(resume)
			t.Fatal("badge generation did not reach cache publication")
		}
		r.ClearDecodedCache()
		close(resume)
		if img := <-result; img == nil {
			t.Fatal("in-flight caller did not receive its badge")
		}
		if len(r.decoded) != 0 || r.decodedBytes != 0 {
			t.Fatalf("in-flight badge repopulated the cache: %d entries, %d bytes", len(r.decoded), r.decodedBytes)
		}

		r.testBeforeStoreDecoded = nil
		img, ok := r.ResolveOrGenerateBadge(name, false)
		if cached := r.decoded[badgeCacheKey(NormalizeLogoKey(name), false)]; !ok || img == nil || cached != img {
			t.Fatal("current-generation badge was not cached")
		}
	})
}

func TestInvalidateThumbnailsOversizedBatch(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)

	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	resident := []string{"resident-a", "resident-b"}
	diskKey := "disk-only"
	// Materialize a real disk-cache entry so refreshDiskKeys' scan publishes it
	// into the mirror the batch rebuild consults.
	if err := os.WriteFile(filepath.Join(dir, thumbDiskName(diskKey)), []byte("thumb"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	for _, key := range resident {
		m.storeMemThumbLocked(key, img, time.Now(), false)
	}
	m.failedAt["resident-b"] = time.Now()
	job := &thumbJob{key: "resident-b"}
	m.inFlight["resident-b"] = job
	canceled := false
	m.activeRun[job] = func() { canceled = true }
	invalidEpoch := m.thumbInvalidEpoch
	diskEpoch := m.thumbVerEpoch
	m.mu.Unlock()

	keys := make([]string, 20000)
	for i := range keys {
		keys[i] = "channel-" + strconv.Itoa(i)
	}
	keys[0] = resident[0]
	keys[1] = resident[1]
	keys[2] = diskKey
	m.InvalidateThumbnails(keys)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.thumbInvalidEpoch != invalidEpoch+1 {
		t.Errorf("invalid epoch = %d, want one advance from %d", m.thumbInvalidEpoch, invalidEpoch)
	}
	if m.thumbVerEpoch != diskEpoch+1 {
		t.Errorf("disk epoch = %d, want one advance from %d", m.thumbVerEpoch, diskEpoch)
	}
	if len(m.thumbInvalidVer) != 0 || len(m.thumbVer) != 0 {
		t.Errorf("oversized batch left %d invalid versions and %d disk versions", len(m.thumbInvalidVer), len(m.thumbVer))
	}
	for _, key := range append(resident, diskKey) {
		if _, marked := m.stale[key]; !marked {
			t.Errorf("resident/disk key %q lost its stale mark", key)
		}
	}
	if len(m.stale) > maxStaleEntries+len(resident)+1 {
		t.Errorf("stale map grew to %d entries for a %d-key batch", len(m.stale), len(keys))
	}
	if !canceled || m.inFlight["resident-b"] != nil {
		t.Error("oversized batch did not cancel the invalidated in-flight job")
	}
	if _, cooling := m.failedAt["resident-b"]; cooling {
		t.Error("oversized batch did not reset the failure cooldown")
	}
}
