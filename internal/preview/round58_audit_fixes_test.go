package preview

import (
	"context"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Round 58 audit fixes: bounded pending scheduler, dynamic concurrency
// transitions, lock-free memory pressure reads, bounded FFmpeg stderr capture,
// and the in-memory disk-cache mirror. Every POSIX fixture is a local shell
// script — no external network access.

// af58WaitForFile blocks until path exists.
func af58WaitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", filepath.Base(path))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// af58WaitUntil polls cond until it reports true or the deadline expires.
func af58WaitUntil(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// af58InFlight reports the manager's in-flight key count and active slot count.
func af58InFlight(mgr *Manager) (keys, active int) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	return len(mgr.inFlight), mgr.activeCount
}

// TestRound58ConfigureZeroCancelsActiveAndDropsQueued verifies that disabling
// previews while a capture runs kills the running FFmpeg, silently drops the
// queued capture (which must never launch FFmpeg), and that re-enabling works.
func TestRound58ConfigureZeroCancelsActiveAndDropsQueued(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixtures")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	started1 := filepath.Join(dir, "started-1")
	ran2 := filepath.Join(dir, "ran-2")
	ran3 := filepath.Join(dir, "ran-3")
	ran5 := filepath.Join(dir, "ran-5")
	release := filepath.Join(dir, "release")
	sample := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 20, G: 90, B: 160, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}

	// url1 blocks with the only slot held; url2/url3/url5 just mark and copy.
	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *url1*)\n" +
		"    printf x > " + posixShellQuote(started1) + "\n" +
		"    while [ ! -f " + posixShellQuote(release) + " ]; do sleep 0.02; done\n" +
		"    ;;\n" +
		"  *url2*) printf x > " + posixShellQuote(ran2) + " ;;\n" +
		"  *url3*) printf x > " + posixShellQuote(ran3) + " ;;\n" +
		"  *url5*) printf x > " + posixShellQuote(ran5) + " ;;\n" +
		"esac\n" +
		"for last; do :; done\n" +
		"cp " + posixShellQuote(sample) + " \"$last\"\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	// A long timeout makes the assertions meaningful: only an explicit cancel
	// (not the per-job timeout) can end capture #1 promptly.
	mgr := NewManager(cacheDir, fakeFF, 1, 30*time.Second)
	defer mgr.CancelAll()

	var callbacks atomic.Int32
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "k1", StreamURL: "http://example.test/url1.ts", Force: true,
	}, func(ThumbnailResult) { callbacks.Add(1) })
	af58WaitForFile(t, started1)

	// Capture #2 queues behind the single slot: it has no goroutine, only a
	// pending-queue entry.
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "k2", StreamURL: "http://example.test/url2.ts", Force: true,
	}, func(ThumbnailResult) { callbacks.Add(1) })

	mgr.mu.Lock()
	if got := len(mgr.pending); got != 1 {
		mgr.mu.Unlock()
		t.Fatalf("pending queue length = %d, want 1 queued capture", got)
	}
	if got := mgr.activeCount; got != 1 {
		mgr.mu.Unlock()
		t.Fatalf("activeCount = %d, want 1", got)
	}
	mgr.mu.Unlock()

	mgr.Configure(0, 30*time.Second)

	// The queued key is dropped synchronously by Configure.
	mgr.mu.Lock()
	pendingLen := len(mgr.pending)
	_, k2Queued := mgr.inFlight["k2"]
	mgr.mu.Unlock()
	if pendingLen != 0 {
		t.Fatalf("pending queue not cleared on Configure(0): %d entries", pendingLen)
	}
	if k2Queued {
		t.Fatal("queued key k2 still marked in-flight after Configure(0)")
	}

	// Capture #1 must be cancelled promptly (well before its 30s timeout).
	af58WaitUntil(t, 3*time.Second, "active capture #1 to be cancelled", func() bool {
		keys, active := af58InFlight(mgr)
		return keys == 0 && active == 0
	})
	if callbacks.Load() != 0 {
		t.Fatalf("callbacks fired for cancelled captures: %d", callbacks.Load())
	}
	if _, err := os.Stat(ran2); err == nil {
		t.Fatal("queued capture #2 spawned FFmpeg after Configure(0)")
	}

	// New requests while disabled must never be enqueued.
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "k3", StreamURL: "http://example.test/url3.ts", Force: true,
	}, func(ThumbnailResult) { callbacks.Add(1) })
	mgr.mu.Lock()
	pendingLen = len(mgr.pending)
	inflightLen := len(mgr.inFlight)
	mgr.mu.Unlock()
	if pendingLen != 0 || inflightLen != 0 {
		t.Fatalf("request while previews disabled was enqueued: pending=%d inFlight=%d", pendingLen, inflightLen)
	}

	// Re-enabling installs a fresh run context: a new capture must succeed.
	mgr.Configure(1, 30*time.Second)
	done := make(chan ThumbnailResult, 1)
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "k5", StreamURL: "http://example.test/url5.ts", Force: true,
	}, func(res ThumbnailResult) { done <- res })
	select {
	case res := <-done:
		if res.Err != nil || res.Image == nil {
			t.Fatalf("capture after re-enable failed: %+v", res)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("capture after re-enable never completed")
	}
	af58WaitForFile(t, ran5)
	assertRound56NoTempFiles(t, cacheDir)
}

// TestRound58PendingQueueBoundedAndSubprocessConcurrency floods the manager
// with 200 unique requests and verifies the pending queue stays bounded, the
// in-flight set is bounded by queue+slots, and no more than `concurrency`
// FFmpeg processes ever run at once.
func TestRound58PendingQueueBoundedAndSubprocessConcurrency(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixtures")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	runDir := filepath.Join(dir, "runs")
	release := filepath.Join(dir, "release")
	sample := filepath.Join(dir, "sample.jpg")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 32, 18, color.RGBA{R: 40, G: 140, B: 70, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"marker=\"" + runDir + "/run-$$\"\n" +
		"printf x > \"$marker\"\n" +
		"trap 'rm -f \"$marker\"' EXIT\n" +
		"while [ ! -f " + posixShellQuote(release) + " ]; do sleep 0.02; done\n" +
		"for last; do :; done\n" +
		"cp " + posixShellQuote(sample) + " \"$last\"\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	const concurrency = 3
	mgr := NewManager(cacheDir, fakeFF, concurrency, 30*time.Second)
	defer mgr.CancelAll()

	var maxMarkers atomic.Int32
	var maxActive atomic.Int32
	stopSampling := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Add(1)
	go func() {
		defer sampler.Done()
		for {
			select {
			case <-stopSampling:
				return
			default:
			}
			if n := int32(af58CountRunMarkers(runDir)); n > maxMarkers.Load() {
				maxMarkers.Store(n)
			}
			mgr.mu.Lock()
			active := int32(mgr.activeCount)
			mgr.mu.Unlock()
			if active > maxActive.Load() {
				maxActive.Store(active)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	for i := 0; i < 200; i++ {
		mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
			Key:       fmt.Sprintf("flood-%d", i),
			StreamURL: fmt.Sprintf("http://example.test/flood-%d.ts", i),
			Force:     true,
		}, nil)
	}

	af58WaitUntil(t, 8*time.Second, "the concurrency slots to fill with blocked FFmpeg processes", func() bool {
		return af58CountRunMarkers(runDir) >= concurrency
	})

	mgr.mu.Lock()
	pendingLen := len(mgr.pending)
	activeCount := mgr.activeCount
	inflightLen := len(mgr.inFlight)
	activeRuns := len(mgr.activeRun)
	mgr.mu.Unlock()

	if pendingLen > maxPendingThumbJobs {
		t.Fatalf("pending queue grew to %d, cap is %d", pendingLen, maxPendingThumbJobs)
	}
	if pendingLen == 0 {
		t.Fatal("expected queued captures to remain after flooding 200 unique keys")
	}
	if activeCount != concurrency {
		t.Fatalf("activeCount = %d, want %d", activeCount, concurrency)
	}
	if activeRuns > concurrency {
		t.Fatalf("activeRun = %d, exceeds concurrency %d", activeRuns, concurrency)
	}
	if maxInflight := maxPendingThumbJobs + concurrency; inflightLen > maxInflight {
		t.Fatalf("inFlight = %d, want <= %d (queue cap + slots)", inflightLen, maxInflight)
	}

	// Give the sampler a moment at saturation, then release everything.
	time.Sleep(20 * time.Millisecond)
	if got := maxMarkers.Load(); got > concurrency {
		t.Fatalf("observed %d concurrent FFmpeg processes, limit is %d", got, concurrency)
	}

	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	af58WaitUntil(t, 20*time.Second, "flooded captures to drain", func() bool {
		keys, active := af58InFlight(mgr)
		return keys == 0 && active == 0
	})
	close(stopSampling)
	sampler.Wait()

	if got := maxMarkers.Load(); got > concurrency {
		t.Fatalf("observed %d concurrent FFmpeg processes, limit is %d", got, concurrency)
	}
	if got := maxActive.Load(); got > concurrency {
		t.Fatalf("observed activeCount %d, limit is %d", got, concurrency)
	}
	if got := af58CountRunMarkers(runDir); got != 0 {
		t.Fatalf("%d FFmpeg run markers left after drain", got)
	}
	assertRound56NoTempFiles(t, cacheDir)
}

// af58CountRunMarkers counts live fake-FFmpeg marker files.
func af58CountRunMarkers(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "run-") {
			n++
		}
	}
	return n
}

// TestRound58MemoryPressureCancelsQueuedAndKeepsDiskCache verifies that a
// memory pressure event cancels running AND queued captures, leaves the on-disk
// cache intact and loadable, and keeps the manager usable afterwards.
func TestRound58MemoryPressureCancelsQueuedAndKeepsDiskCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixtures")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	started1 := filepath.Join(dir, "started-1")
	ran2 := filepath.Join(dir, "ran-2")
	ran3 := filepath.Join(dir, "ran-3")
	ran4 := filepath.Join(dir, "ran-4")
	release := filepath.Join(dir, "release")
	sample := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 15, G: 60, B: 190, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *url1*)\n" +
		"    printf x > " + posixShellQuote(started1) + "\n" +
		"    while [ ! -f " + posixShellQuote(release) + " ]; do sleep 0.02; done\n" +
		"    ;;\n" +
		"  *url2*) printf x > " + posixShellQuote(ran2) + " ;;\n" +
		"  *url3*) printf x > " + posixShellQuote(ran3) + " ;;\n" +
		"  *url4*) printf x > " + posixShellQuote(ran4) + " ;;\n" +
		"esac\n" +
		"for last; do :; done\n" +
		"cp " + posixShellQuote(sample) + " \"$last\"\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, fakeFF, 1, 30*time.Second)
	defer mgr.CancelAll()

	// A disk-cached thumbnail that memory pressure must preserve.
	diskKey := "pressure-disk-survivor"
	if err := os.WriteFile(mgr.diskPath(diskKey), makeRound54JPEGBytes(t, 24, 13, color.RGBA{R: 90, G: 160, B: 40, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	registerDiskThumbForTest(t, mgr, diskKey)

	var callbacks atomic.Int32
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "k1", StreamURL: "http://example.test/url1.ts", Force: true,
	}, func(ThumbnailResult) { callbacks.Add(1) })
	af58WaitForFile(t, started1)
	for i, key := range []string{"k2", "k3"} {
		mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
			Key:       key,
			StreamURL: fmt.Sprintf("http://example.test/url%d.ts", i+2),
			Force:     true,
		}, func(ThumbnailResult) { callbacks.Add(1) })
	}

	mgr.mu.Lock()
	queuedBefore := len(mgr.pending)
	mgr.mu.Unlock()
	if queuedBefore != 2 {
		t.Fatalf("pending queue = %d, want 2 queued captures", queuedBefore)
	}

	if got := mgr.HandleMemoryPressure(); got < 3 {
		t.Fatalf("HandleMemoryPressure() = %d, want >= 3 (1 running + 2 queued)", got)
	}

	mgr.mu.Lock()
	pendingLen := len(mgr.pending)
	mgr.mu.Unlock()
	if pendingLen != 0 {
		t.Fatalf("pending queue not cleared by HandleMemoryPressure: %d entries", pendingLen)
	}
	af58WaitUntil(t, 3*time.Second, "pressure-cancelled captures to stop", func() bool {
		keys, active := af58InFlight(mgr)
		return keys == 0 && active == 0
	})
	if callbacks.Load() != 0 {
		t.Fatalf("callbacks fired for pressure-cancelled captures: %d", callbacks.Load())
	}
	for _, marker := range []string{ran2, ran3} {
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("queued capture %s spawned FFmpeg after memory pressure", filepath.Base(marker))
		}
	}
	if _, err := os.Stat(mgr.diskPath(diskKey)); err != nil {
		t.Fatalf("memory pressure removed the disk cache: %v", err)
	}
	if img, ok := mgr.GetThumbnail(diskKey); !ok || img == nil {
		t.Fatal("disk-cached thumbnail no longer loads after memory pressure")
	}

	// The manager must still work: the recreated run context accepts new jobs.
	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan ThumbnailResult, 1)
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "k4", StreamURL: "http://example.test/url4.ts", Force: true,
	}, func(res ThumbnailResult) { done <- res })
	select {
	case res := <-done:
		if res.Err != nil || res.Image == nil {
			t.Fatalf("capture after memory pressure failed: %+v", res)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("capture after memory pressure never completed")
	}
	af58WaitForFile(t, ran4)
	assertRound56NoTempFiles(t, cacheDir)
}

// TestRound58DefaultReadAllocUsesMetrics verifies the lock-free runtime/metrics
// reader returns a positive allocation figure and is safe under concurrency.
func TestRound58DefaultReadAllocUsesMetrics(t *testing.T) {
	// Force a non-trivial live heap.
	hold := make([][]byte, 64)
	for i := range hold {
		hold[i] = make([]byte, 32<<10)
	}
	defer func() { hold = nil }()

	if got := defaultReadAlloc(); got == 0 {
		t.Fatal("defaultReadAlloc() = 0, want live heap object bytes > 0")
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if got := defaultReadAlloc(); got == 0 {
					t.Errorf("defaultReadAlloc() = 0 under concurrency")
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestRound58BoundedStderrWriter verifies the FFmpeg stderr capture is capped
// at maxStderrBytes while preserving the resolution line and final error line.
func TestRound58BoundedStderrWriter(t *testing.T) {
	w := newBoundedStderrWriter()
	head := "Input #0, mpegts, from 'http://example.test/live.m3u8':\n" +
		"  Stream #0:0: Video: h264, yuv420p, 1920x1080, 25 fps\n"
	if n, err := w.Write([]byte(head)); err != nil || n != len(head) {
		t.Fatalf("prefix write = (%d, %v), want (%d, nil)", n, err, len(head))
	}
	// Far more than the cap, in mixed chunk sizes.
	filler := strings.Repeat("progress frame decoded into the bit bucket\n", 256) // ~12 KiB
	for written := 0; written < 2<<20; written += len(filler) {
		if _, err := w.Write([]byte(filler)); err != nil {
			t.Fatalf("filler write: %v", err)
		}
	}
	const tailLine = "Conversion failed! No stream found in input."
	if _, err := w.Write([]byte(tailLine + "\n")); err != nil {
		t.Fatalf("tail write: %v", err)
	}

	got := w.String()
	if len(got) > maxStderrBytes {
		t.Fatalf("bounded stderr length = %d, cap is %d", len(got), maxStderrBytes)
	}
	if !w.truncated() {
		t.Fatal("expected the stderr writer to report truncation")
	}
	if !strings.Contains(got, stderrTruncationMarker) {
		t.Fatal("truncated stderr is missing the truncation marker")
	}
	if !strings.Contains(got, "1920x1080") {
		t.Fatal("truncated stderr lost the resolution line")
	}
	if !strings.Contains(got, tailLine) {
		t.Fatal("truncated stderr lost the final error line")
	}
	if width, height := parseFFmpegVideoResolution(got); width != 1920 || height != 1080 {
		t.Fatalf("parseFFmpegVideoResolution(truncated) = %dx%d, want 1920x1080", width, height)
	}
	if msg := summarizeFFmpegError(got); msg != tailLine {
		t.Fatalf("summarizeFFmpegError(truncated) = %q, want %q", msg, tailLine)
	}

	// Small output is retained verbatim with no truncation marker.
	small := newBoundedStderrWriter()
	short := "Stream #0:0: Video: h264, yuv420p, 1280x720\n"
	if _, err := small.Write([]byte(short)); err != nil {
		t.Fatal(err)
	}
	if small.truncated() {
		t.Fatal("short stderr unexpectedly reported truncation")
	}
	if small.String() != short {
		t.Fatalf("short stderr = %q, want %q", small.String(), short)
	}

	// A single write larger than the whole cap keeps a bounded tail.
	huge := newBoundedStderrWriter()
	big := strings.Repeat("x", 1<<20)
	if n, err := huge.Write([]byte(big)); err != nil || n != len(big) {
		t.Fatalf("huge write = (%d, %v), want (%d, nil)", n, err, len(big))
	}
	if got := huge.String(); len(got) > maxStderrBytes {
		t.Fatalf("single huge write produced %d bytes, cap is %d", len(got), maxStderrBytes)
	}
}
