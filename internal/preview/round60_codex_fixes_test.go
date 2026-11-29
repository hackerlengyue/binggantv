package preview

import (
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRound60DiskIndexSurvivesConcurrentCancel couples the startup scan with a
// concurrent CancelAll: the scan must read the manager run context under mu
// (CancelAll replaces it), and the index may only be reported ready after a
// complete, current-generation snapshot was installed — never with the scanned
// keys skipped.
func TestRound60DiskIndexSurvivesConcurrentCancel(t *testing.T) {
	cacheDir := t.TempDir()
	keys := []string{"startup-a", "startup-b", "startup-c"}
	payload := makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	for _, key := range keys {
		if err := os.WriteFile(filepath.Join(cacheDir, thumbDiskName(key)), payload, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < 40; i++ {
		mgr := NewManager(cacheDir, "", 1, 2*time.Second)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			mgr.CancelAll()
		}()
		mgr.WaitDiskIndexReady()
		wg.Wait()
		if !mgr.diskKeysReady.Load() {
			// A scan that observed cancellation may stay unpublished on purpose;
			// the invariant under test only applies to a ready index.
			continue
		}
		mgr.mu.Lock()
		for _, key := range keys {
			if _, ok := mgr.diskKeys[thumbDiskName(key)]; !ok {
				mgr.mu.Unlock()
				t.Fatalf("iteration %d: index marked ready without on-disk key %q", i, key)
			}
		}
		mgr.mu.Unlock()
	}
}

// TestRound60DiskIndexReScansAfterGenerationBump lands a generation bump
// between the directory scan and its publication: the snapshot must be taken
// again instead of marking the index ready with the scanned names skipped.
func TestRound60DiskIndexReScansAfterGenerationBump(t *testing.T) {
	cacheDir := t.TempDir()
	const key = "kept"
	payload := makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: 200, G: 0, B: 0, A: 255})
	if err := os.WriteFile(filepath.Join(cacheDir, thumbDiskName(key)), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	// Recreate the un-published state and bump the generation in the scan →
	// publish window.
	mgr.mu.Lock()
	mgr.diskKeysReady.Store(false)
	clear(mgr.diskKeys)
	var once sync.Once
	mgr.testDiskIndexScanned = func() {
		once.Do(func() { mgr.CancelAll() })
	}
	mgr.mu.Unlock()

	mgr.diskMu.Lock()
	installed := mgr.installDiskIndexLocked(true)
	mgr.diskMu.Unlock()
	if !installed {
		t.Fatal("disk index snapshot was not installed after a mid-scan generation bump")
	}
	if !mgr.diskKeysReady.Load() {
		t.Fatal("disk index not marked ready after installing a complete snapshot")
	}
	mgr.mu.Lock()
	_, present := mgr.diskKeys[thumbDiskName(key)]
	mgr.mu.Unlock()
	if !present {
		t.Fatal("mid-scan generation bump dropped an on-disk thumbnail from the index")
	}
	if img, ok := mgr.GetThumbnail(key); !ok || img == nil {
		t.Fatal("thumbnail known to the index could not be loaded")
	}
}

// TestRound60DiskIndexCancelledManagerStaysUnpublished proves a cancelled
// manager never publishes the index: callers fall back to the filesystem
// instead of treating the mirror as a complete snapshot.
func TestRound60DiskIndexCancelledManagerStaysUnpublished(t *testing.T) {
	cacheDir := t.TempDir()
	payload := makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: 0, G: 90, B: 200, A: 255})
	if err := os.WriteFile(filepath.Join(cacheDir, thumbDiskName("cancelled")), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	mgr.mu.Lock()
	mgr.runCancel()
	mgr.diskKeysReady.Store(false)
	mgr.mu.Unlock()

	mgr.diskMu.Lock()
	installed := mgr.installDiskIndexLocked(true)
	mgr.diskMu.Unlock()
	if installed {
		t.Fatal("cancelled manager installed a disk index snapshot")
	}
	if mgr.diskKeysReady.Load() {
		t.Fatal("cancelled manager marked the disk index ready")
	}
}

// TestRound60RefreshDiskKeysKeepsConcurrentCommit pauses a directory
// reconciliation after its scan and commits a thumbnail from another goroutine.
// The scan and the mirror replacement hold diskMu, so the commit is ordered
// either before the scan or after the publication — never in the window where
// replacing the mirror would drop a key that is on disk.
func TestRound60RefreshDiskKeysKeepsConcurrentCommit(t *testing.T) {
	cacheDir := t.TempDir()
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	scanned := make(chan struct{})
	release := make(chan struct{})
	var scannedOnce sync.Once
	mgr.mu.Lock()
	mgr.testDiskIndexScanned = func() {
		scannedOnce.Do(func() { close(scanned) })
		<-release
	}
	mgr.mu.Unlock()

	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		mgr.InvalidateThumbnails([]string{"churned"})
	}()

	<-scanned

	payload := makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: 40, G: 90, B: 140, A: 255})
	f, err := os.CreateTemp(cacheDir, ".tmp-*.jpg")
	if err != nil {
		t.Fatal(err)
	}
	tmpPath := f.Name()
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	img := makeRound54SolidImage(8, 8, color.RGBA{R: 40, G: 90, B: 140, A: 255})
	mgr.mu.Lock()
	gen := mgr.gen
	mgr.mu.Unlock()

	commitDone := make(chan struct{})
	go func() {
		defer close(commitDone)
		mgr.commitDiskThumbMetaIfGen("committed-during-refresh", img, tmpPath, StreamMeta{}, gen)
	}()

	// With the fix the commit is blocked on diskMu; without it the commit
	// completes while the reconciliation is paused. Give it time either way.
	select {
	case <-commitDone:
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-refreshDone
	<-commitDone

	mgr.mu.Lock()
	_, present := mgr.diskKeys[thumbDiskName("committed-during-refresh")]
	mgr.mu.Unlock()
	if !present {
		t.Fatal("directory reconciliation dropped a thumbnail committed during its scan")
	}
	if mgr.IsThumbnailStale("committed-during-refresh", time.Hour) {
		t.Fatal("committed thumbnail reported stale right after refresh")
	}
}

// TestRound60DiskWarmupBoundedConcurrency verifies promotions run on a bounded
// worker pool with a bounded queue instead of one goroutine per cached card.
func TestRound60DiskWarmupBoundedConcurrency(t *testing.T) {
	cacheDir := t.TempDir()
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	payload := makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: 60, G: 120, B: 180, A: 255})
	const n = 48
	var active, peak atomic.Int64
	mgr.testWarmupBeforeLoad = func() {
		cur := active.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		active.Add(-1)
	}

	var done sync.WaitGroup
	done.Add(n)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("warm-%d", i)
		if err := os.WriteFile(mgr.diskPath(key), payload, 0o644); err != nil {
			t.Fatal(err)
		}
		registerDiskThumbForTest(t, mgr, key)
		if !mgr.RequestDiskWarmup(key, done.Done) {
			t.Fatalf("warmup %q was not scheduled", key)
		}
	}

	mgr.mu.Lock()
	queued := len(mgr.warmupQueue)
	entries := len(mgr.warmups)
	mgr.mu.Unlock()
	if queued > maxQueuedWarmups {
		t.Fatalf("warmup queue holds %d keys, want <= %d", queued, maxQueuedWarmups)
	}
	if entries > maxQueuedWarmups+maxWarmupWorkers {
		t.Fatalf("warmup set holds %d entries, want <= %d", entries, maxQueuedWarmups+maxWarmupWorkers)
	}

	waitCh := make(chan struct{})
	go func() {
		done.Wait()
		close(waitCh)
	}()
	select {
	case <-waitCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for disk warmups")
	}
	if got := peak.Load(); got > maxWarmupWorkers {
		t.Fatalf("peak concurrent warmups = %d, want <= %d", got, maxWarmupWorkers)
	}
	if peak.Load() == 0 {
		t.Fatal("warmups never ran")
	}
}

// TestRound60DiskWarmupCoalescesRedrawCallbacks asks for the same pending
// promotion hundreds of times (one per simulated render frame) and verifies
// only the newest redraw wakeup is retained and fired.
func TestRound60DiskWarmupCoalescesRedrawCallbacks(t *testing.T) {
	cacheDir := t.TempDir()
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	const key = "coalesced"
	payload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 10, G: 200, B: 90, A: 255})
	plantDiskThumbForTest(t, mgr, key, payload)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	mgr.testWarmupBeforeLoad = func() {
		startOnce.Do(func() { close(started) })
		<-release
	}

	var calls atomic.Int64
	var last atomic.Int64
	last.Store(-1)
	if !mgr.RequestDiskWarmup(key, func() {
		calls.Add(1)
		last.Store(0)
	}) {
		t.Fatal("first warmup request was not scheduled")
	}
	<-started
	const repeats = 500
	for i := 1; i <= repeats; i++ {
		idx := int64(i)
		if !mgr.RequestDiskWarmup(key, func() {
			calls.Add(1)
			last.Store(idx)
		}) {
			t.Fatalf("repeat %d: pending warmup was not reported", i)
		}
	}
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the coalesced wakeup")
		}
		time.Sleep(time.Millisecond)
	}
	// Allow any stray callbacks the old accumulation would have produced to fire.
	time.Sleep(20 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("redraw callbacks fired %d times, want exactly 1", got)
	}
	if got := last.Load(); got != repeats {
		t.Fatalf("fired callback was #%d, want the newest (#%d)", got, repeats)
	}
	if _, ok := mgr.GetMemoryThumbnail(key); !ok {
		t.Fatal("warmup did not promote the thumbnail into memory")
	}
}

// TestRound60DiskWarmupRespectsMemoryPressure queues a promotion, applies
// memory pressure (generation bump) before it reads the disk, and verifies it
// neither repopulates the memory cache nor fires either callback kind for the
// superseded generation.
func TestRound60DiskWarmupRespectsMemoryPressure(t *testing.T) {
	cacheDir := t.TempDir()
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	const key = "pressure"
	payload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 220, G: 160, B: 40, A: 255})
	plantDiskThumbForTest(t, mgr, key, payload)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	mgr.testWarmupBeforeLoad = func() {
		startOnce.Do(func() { close(started) })
		<-release
	}

	var redrawCalls atomic.Int64
	if !mgr.RequestDiskWarmup(key, func() { redrawCalls.Add(1) }) {
		t.Fatal("warmup request was not scheduled")
	}
	resultCh := make(chan bool, 2)
	if !mgr.startDiskWarmup(key, func(_ image.Image, ok bool) { resultCh <- ok }, false) {
		t.Fatal("completion waiter was not registered on the pending warmup")
	}
	<-started
	mgr.HandleMemoryPressure()
	close(release)

	select {
	case ok := <-resultCh:
		if ok {
			t.Fatal("warmup queued before memory pressure adopted the new generation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the warmup worker")
	}
	if redrawCalls.Load() != 0 {
		t.Fatal("warmup fired its redraw wakeup for a superseded generation")
	}
	if img, ok := mgr.GetMemoryThumbnail(key); ok || img != nil {
		t.Fatal("warmup queued before memory pressure repopulated the memory cache")
	}
	if _, err := os.Stat(mgr.diskPath(key)); err != nil {
		t.Fatalf("memory pressure must leave the disk cache untouched: %v", err)
	}
	mgr.mu.Lock()
	_, indexed := mgr.diskKeys[thumbDiskName(key)]
	mgr.mu.Unlock()
	if !indexed {
		t.Fatal("superseded warmup dropped a valid disk key from the index")
	}
}

// TestRound60LogoReloadRejectsStaleDecode replaces a custom logo and reloads
// the resolver while the old file is still being decoded: the decode must not
// publish the stale image into the cleared cache under the same path.
func TestRound60LogoReloadRejectsStaleDecode(t *testing.T) {
	dir := t.TempDir()
	const name = "Alpha"
	path := writeLogoPNG(t, dir, name+".png", 2, 2)
	res := NewLogoResolver(dir)
	res.Index()

	var once sync.Once
	res.testBeforeStoreDecoded = func() {
		once.Do(func() {
			// The decode already opened the old bytes; replace the logo and
			// reload exactly as an import would.
			writeLogoPNG(t, dir, name+".png", 6, 6)
			res.Reload()
		})
	}

	img, ok := res.ResolveImage(name, false)
	if !ok || img == nil {
		t.Fatal("ResolveImage failed")
	}
	if got := img.Bounds().Dx(); got != 2 {
		t.Fatalf("first decode width = %d, want the pre-reload asset (2)", got)
	}
	if cached, p, hit := res.GetCachedImage(name, false); hit || cached != nil {
		t.Fatalf("stale decode was published into the cache: hit=%v path=%q", hit, p)
	} else if p != path {
		t.Fatalf("GetCachedImage path = %q, want %q", p, path)
	}

	img2, ok := res.ResolveImage(name, false)
	if !ok || img2 == nil {
		t.Fatal("ResolveImage after Reload failed")
	}
	if got := img2.Bounds().Dx(); got != 6 {
		t.Fatalf("post-reload decode width = %d, want the replacement asset (6)", got)
	}
	if _, _, hit := res.GetCachedImage(name, false); !hit {
		t.Fatal("fresh decode was not cached")
	}
}
