package preview

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRound61ScanDiskThumbNamesReportsFailures pins the contract the disk
// index relies on: a genuinely missing cache directory is an empty cache,
// while any other read failure is reported instead of being flattened into an
// authoritative empty snapshot.
func TestRound61ScanDiskThumbNamesReportsFailures(t *testing.T) {
	dir := t.TempDir()

	names, err := scanDiskThumbNames(filepath.Join(dir, "missing"))
	if err != nil {
		t.Fatalf("missing directory: err = %v, want nil", err)
	}
	if len(names) != 0 {
		t.Fatalf("missing directory: got %d names, want 0", len(names))
	}

	file := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	names, err = scanDiskThumbNames(file)
	if err == nil {
		t.Fatal("non-directory path: err = nil, want a read failure")
	}
	if names != nil {
		t.Fatalf("non-directory path: names = %v, want nil", names)
	}
}

// TestRound61StartupScanFailureWithholdsIndex proves a cache directory that
// cannot be read at startup never publishes a ready index: lookups must fail
// open to the filesystem instead of trusting an empty snapshot.
func TestRound61StartupScanFailureWithholdsIndex(t *testing.T) {
	cacheFile := filepath.Join(t.TempDir(), "cache-file")
	if err := os.WriteFile(cacheFile, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheFile, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	if mgr.diskKeysReady.Load() {
		t.Fatal("failed startup scan published a ready disk index")
	}
	mgr.mu.Lock()
	absent := mgr.diskKeyKnownAbsentLocked("any-key")
	mgr.mu.Unlock()
	if absent {
		t.Fatal("unpublished disk index still reported a key absent")
	}
}

// TestRound61ScanFailureWithdrawsReadyIndex starts from a published index,
// injects a directory read failure during reconciliation, and verifies the
// index is withdrawn rather than replaced by an empty snapshot: a thumbnail
// that is still on disk must not be reported absent, and a later successful
// scan must publish a complete index again.
func TestRound61ScanFailureWithdrawsReadyIndex(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const key = "survives-scan-failure"
	payload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 11, G: 22, B: 33, A: 255})
	if err := os.WriteFile(filepath.Join(cacheDir, thumbDiskName(key)), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()
	if !mgr.diskKeysReady.Load() {
		t.Fatal("startup scan did not publish the index")
	}

	mgr.mu.Lock()
	mgr.testScanDiskNames = func(string) (map[string]struct{}, error) {
		return nil, errors.New("injected directory read failure")
	}
	mgr.mu.Unlock()

	mgr.diskMu.Lock()
	installed := mgr.installDiskIndexLocked(false)
	mgr.diskMu.Unlock()
	if installed {
		t.Fatal("installed an index from a failed scan")
	}
	if mgr.diskKeysReady.Load() {
		t.Fatal("failed scan left the index authoritative")
	}

	mgr.mu.Lock()
	absent := mgr.diskKeyKnownAbsentLocked(key)
	mgr.mu.Unlock()
	if absent {
		t.Fatal("failed scan marked a present thumbnail absent")
	}
	if img, ok := mgr.GetThumbnail(key); !ok || img == nil {
		t.Fatal("thumbnail on disk could not be loaded after the index was withdrawn")
	}

	// A later successful reconciliation must publish a complete snapshot again.
	mgr.mu.Lock()
	mgr.testScanDiskNames = nil
	mgr.mu.Unlock()
	mgr.refreshDiskKeys()
	if !mgr.diskKeysReady.Load() {
		t.Fatal("successful reconciliation left the index unpublished")
	}
	mgr.mu.Lock()
	_, indexed := mgr.diskKeys[thumbDiskName(key)]
	mgr.mu.Unlock()
	if !indexed {
		t.Fatal("successful reconciliation dropped the on-disk thumbnail")
	}
}

// holdWarmupWorkers parks every warmup worker at the top of its goroutine and
// returns a release function, so later requests for other keys are forced to
// wait in the bounded queue instead of starting immediately.
func holdWarmupWorkers(t *testing.T, mgr *Manager, payload []byte) func() {
	t.Helper()
	released := make(chan struct{})
	var releaseOnce sync.Once
	var started atomic.Int64
	mgr.testWarmupBeforeLoad = func() {
		started.Add(1)
		<-released
	}
	for i := 0; i < maxWarmupWorkers; i++ {
		key := fmt.Sprintf("blocker-%d", i)
		plantDiskThumbForTest(t, mgr, key, payload)
		if !mgr.RequestDiskWarmup(key, nil) {
			t.Fatalf("blocker warmup %q was not scheduled", key)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for started.Load() < int64(maxWarmupWorkers) {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d warmup workers started", started.Load(), maxWarmupWorkers)
		}
		time.Sleep(time.Millisecond)
	}
	return func() { releaseOnce.Do(func() { close(released) }) }
}

// TestRound61QueuedWarmupCannotInheritNewGeneration queues a promotion, clears
// the memory cache (generation bump) while it waits, then asks again for the
// same key. The old completion waiter must be told the promotion was
// superseded and must never receive an image loaded under the new generation;
// the fresh request must still deliver the thumbnail.
func TestRound61QueuedWarmupCannotInheritNewGeneration(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	payload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 60, G: 120, B: 180, A: 255})
	release := holdWarmupWorkers(t, mgr, payload)
	defer release()

	const target = "queued-target"
	plantDiskThumbForTest(t, mgr, target, makeRound54JPEGBytes(t, 12, 12, color.RGBA{R: 10, G: 200, B: 10, A: 255}))

	if !mgr.RequestDiskWarmup(target, nil) {
		t.Fatal("target warmup was not scheduled")
	}
	mgr.mu.Lock()
	w := mgr.warmups[target]
	queued := w != nil && !w.started
	mgr.mu.Unlock()
	if !queued {
		t.Fatal("target warmup was not queued behind the busy workers")
	}

	var oldDoneCalls, oldDoneWithImage atomic.Int64
	if !mgr.startDiskWarmup(target, func(img image.Image, ok bool) {
		oldDoneCalls.Add(1)
		if ok && img != nil {
			oldDoneWithImage.Add(1)
		}
	}, false) {
		t.Fatal("completion waiter was not attached to the queued warmup")
	}

	// The clear bumps the generation while the promotion is still queued.
	mgr.HandleMemoryPressure()
	if got := oldDoneCalls.Load(); got != 1 {
		t.Fatalf("superseded completion waiter fired %d times, want 1", got)
	}
	if oldDoneWithImage.Load() != 0 {
		t.Fatal("superseded completion waiter received an image")
	}
	mgr.mu.Lock()
	_, lingering := mgr.warmups[target]
	mgr.mu.Unlock()
	if lingering {
		t.Fatal("superseded queued warmup lingered after the clear")
	}

	newResult := make(chan bool, 1)
	if !mgr.startDiskWarmup(target, func(img image.Image, ok bool) {
		newResult <- ok && img != nil
	}, false) {
		t.Fatal("post-clear warmup request was not scheduled")
	}
	release()
	select {
	case ok := <-newResult:
		if !ok {
			t.Fatal("post-clear warmup did not deliver the disk image")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the post-clear warmup")
	}
	if oldDoneCalls.Load() != 1 || oldDoneWithImage.Load() != 0 {
		t.Fatalf("old completion waiter observed a newer generation: calls=%d images=%d",
			oldDoneCalls.Load(), oldDoneWithImage.Load())
	}
	if _, ok := mgr.GetMemoryThumbnail(target); !ok {
		t.Fatal("post-clear warmup did not promote the thumbnail into memory")
	}
}

// TestRound61CancelAllDrainsQueuedWarmup verifies CancelAll drops promotions
// queued under the superseded generation and reports the supersession to their
// completion waiters instead of leaving stale jobs in the queue.
func TestRound61CancelAllDrainsQueuedWarmup(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	payload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 90, G: 140, B: 20, A: 255})
	release := holdWarmupWorkers(t, mgr, payload)
	defer release()

	const target = "cancel-queued"
	plantDiskThumbForTest(t, mgr, target, payload)

	var calls, withImage atomic.Int64
	if !mgr.startDiskWarmup(target, func(img image.Image, ok bool) {
		calls.Add(1)
		if ok && img != nil {
			withImage.Add(1)
		}
	}, false) {
		t.Fatal("warmup request was not scheduled")
	}
	mgr.mu.Lock()
	w := mgr.warmups[target]
	queued := w != nil && !w.started
	mgr.mu.Unlock()
	if !queued {
		t.Fatal("warmup was not queued behind the busy workers")
	}

	mgr.CancelAll()
	if got := calls.Load(); got != 1 {
		t.Fatalf("drained completion waiter fired %d times, want 1", got)
	}
	if withImage.Load() != 0 {
		t.Fatal("drained completion waiter received an image")
	}
	mgr.mu.Lock()
	_, lingering := mgr.warmups[target]
	mgr.mu.Unlock()
	if lingering {
		t.Fatal("queued warmup lingered after CancelAll")
	}
	release()
}

// TestRound61ClearCacheFailureWithdrawsDiskIndex pins the fix for a failed
// clear leaving an authoritative empty disk index: when a managed thumbnail
// cannot be removed, the emptied mirror must lose its authority so the
// surviving file is still readable through the filesystem fallback.
func TestRound61ClearCacheFailureWithdrawsDiskIndex(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permission bits do not block deletion on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permission bits")
	}
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const key = "clear-removal-fails"
	payload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 200, G: 40, B: 90, A: 255})
	if err := os.WriteFile(filepath.Join(cacheDir, thumbDiskName(key)), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()
	if !mgr.diskKeysReady.Load() {
		t.Fatal("startup scan did not publish the index")
	}

	// Remove write permission from the directory: listing still works, but
	// unlinking the thumbnail fails, exactly like a locked-down cache folder.
	if err := os.Chmod(cacheDir, 0o500); err != nil {
		t.Fatal(err)
	}
	// LIFO cleanup restores deletion rights before TempDir removes the tree.
	t.Cleanup(func() { _ = os.Chmod(cacheDir, 0o755) })

	if err := mgr.ClearCache(); err == nil {
		t.Fatal("ClearCache reported success although the thumbnail could not be removed")
	}
	if mgr.diskKeysReady.Load() {
		t.Fatal("failed clear left an authoritative empty disk index")
	}
	mgr.mu.Lock()
	absent := mgr.diskKeyKnownAbsentLocked(key)
	mgr.mu.Unlock()
	if absent {
		t.Fatal("failed clear made a surviving thumbnail look provably absent")
	}
	if img, ok := mgr.GetThumbnail(key); !ok || img == nil {
		t.Fatal("surviving thumbnail could not be read after the failed clear")
	}
}

// TestRound61PreClearWarmupCannotRepopulateMemory parks a promotion before it
// reads the disk, clears the memory cache (generation bump), then lets the
// promotion run. The generation check inside the load must refuse to publish the
// image, so the cleared memory cache stays empty even though the promotion was
// requested before the clear.
func TestRound61PreClearWarmupCannotRepopulateMemory(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	const key = "pre-clear-load"
	payload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 5, G: 100, B: 200, A: 255})
	plantDiskThumbForTest(t, mgr, key, payload)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	mgr.mu.Lock()
	mgr.testWarmupBeforeLoad = func() {
		enteredOnce.Do(func() { close(entered) })
		<-release
	}
	mgr.mu.Unlock()

	delivered := make(chan bool, 1)
	if !mgr.startDiskWarmup(key, func(img image.Image, ok bool) {
		delivered <- ok && img != nil
	}, false) {
		t.Fatal("warmup request was not scheduled")
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("warmup never reached its disk load")
	}

	// The clear must not wait for the parked promotion (no barrier exists any
	// more), so it completes while the load is paused.
	clearDone := make(chan struct{})
	go func() {
		mgr.HandleMemoryPressure()
		close(clearDone)
	}()
	select {
	case <-clearDone:
	case <-time.After(5 * time.Second):
		t.Fatal("HandleMemoryPressure deadlocked against an in-flight warmup")
	}

	close(release)
	select {
	case ok := <-delivered:
		if ok {
			t.Fatal("pre-clear warmup loaded an image under the new generation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("warmup did not finish after the clear")
	}
	if _, ok := mgr.GetMemoryThumbnail(key); ok {
		t.Fatal("pre-clear warmup repopulated the cleared memory cache")
	}
}

// TestRound61WarmupCallbacksMayClearSynchronously proves no manager lock is held
// across an external warmup callback. A callback that synchronously clears the
// cache would deadlock against a delivery barrier; with generation-atomic
// publication it must simply complete, and a memory-clearing call must leave the
// pre-clear image out of the cleared cache.
func TestRound61WarmupCallbacksMayClearSynchronously(t *testing.T) {
	for _, tc := range []struct {
		name      string
		clear     func(*Manager)
		clearsMem bool
	}{
		{name: "HandleMemoryPressure", clear: func(m *Manager) { m.HandleMemoryPressure() }, clearsMem: true},
		{name: "CancelAll", clear: func(m *Manager) { m.CancelAll() }},
		{name: "ClearCache", clear: func(m *Manager) { _ = m.ClearCache() }, clearsMem: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cacheDir := filepath.Join(t.TempDir(), "thumbs")
			mgr := NewManager(cacheDir, "", 1, 2*time.Second)
			defer mgr.CancelAll()
			mgr.WaitDiskIndexReady()

			const key = "callback-clears"
			plantDiskThumbForTest(t, mgr, key,
				makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 30, G: 60, B: 90, A: 255}))

			callbackDone := make(chan struct{})
			if !mgr.startDiskWarmup(key, func(image.Image, bool) {
				tc.clear(mgr)
				close(callbackDone)
			}, false) {
				t.Fatal("warmup request was not scheduled")
			}
			select {
			case <-callbackDone:
			case <-time.After(10 * time.Second):
				t.Fatalf("warmup callback deadlocked calling %s", tc.name)
			}
			if tc.clearsMem {
				if _, ok := mgr.GetMemoryThumbnail(key); ok {
					t.Fatal("pre-clear warmup image survived in the cleared memory cache")
				}
			}
			// The manager must remain usable after a callback-driven clear.
			mgr.mu.Lock()
			remaining := len(mgr.warmups)
			mgr.mu.Unlock()
			if remaining != 0 {
				t.Fatalf("%d warmups lingered after the callback cleared the cache", remaining)
			}
		})
	}
}
