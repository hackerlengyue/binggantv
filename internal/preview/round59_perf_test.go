package preview

import (
	"context"
	"image/color"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// registerDiskThumbForTest records key's thumbnail basename in the manager's
// disk index, mirroring what a completed commit does. Tests that plant managed
// thumbnail files directly into the cache directory use it so the render-path
// fast index can see them.
func registerDiskThumbForTest(t *testing.T, mgr *Manager, key string) {
	t.Helper()
	mgr.mu.Lock()
	mgr.addDiskKeyLocked(thumbDiskName(key))
	mgr.mu.Unlock()
}

// plantDiskThumbForTest writes a managed thumbnail JPEG straight into the
// manager's cache directory (outside the capture pipeline) and registers it in
// the disk index.
func plantDiskThumbForTest(t *testing.T, mgr *Manager, key string, payload []byte) string {
	t.Helper()
	p := mgr.diskPath(key)
	if err := os.WriteFile(p, payload, 0o644); err != nil {
		t.Fatalf("plant disk thumb %q: %v", key, err)
	}
	registerDiskThumbForTest(t, mgr, key)
	return p
}

// TestRound59ThumbnailIndexFastMiss verifies the render path answers from the
// in-memory disk index instead of issuing os.Stat/os.Open for keys it knows are
// absent, while thumbnails the startup scan saw still load normally.
func TestRound59ThumbnailIndexFastMiss(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	earlyJPEG := makeRound54JPEGBytes(t, 12, 12, color.RGBA{R: 200, G: 40, B: 40, A: 255})
	lateJPEG := makeRound54JPEGBytes(t, 12, 12, color.RGBA{R: 40, G: 40, B: 200, A: 255})

	// A thumbnail already on disk before construction must be indexed by the
	// background startup scan.
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, thumbDiskName("early")), earlyJPEG, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()
	if !mgr.diskKeysReady.Load() {
		t.Fatal("disk index not published after WaitDiskIndexReady")
	}

	// Plant a valid thumbnail the snapshot cannot know about: the fast path
	// must answer "missing" from memory without consulting the file.
	if err := os.WriteFile(mgr.diskPath("late"), lateJPEG, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeBoundedThumb(lateJPEG); err != nil {
		t.Fatalf("planted late thumbnail is not decodable: %v", err)
	}
	if img, ok := mgr.GetThumbnail("late"); ok || img != nil {
		t.Fatalf("GetThumbnail(late) = (%v, %v), want index fast miss", img, ok)
	}
	if mgr.IsThumbnailStale("late", time.Hour) {
		t.Fatal("IsThumbnailStale consulted disk for a key the index proves absent")
	}

	// The startup-indexed thumbnail still loads through the disk read path.
	img, ok := mgr.GetThumbnail("early")
	if !ok || img == nil {
		t.Fatal("GetThumbnail(early) failed for a startup-indexed disk thumbnail")
	}
	if got := img.Bounds().Dx(); got != 12 {
		t.Fatalf("GetThumbnail(early) width = %d, want 12", got)
	}

	// IsThumbnailStale still applies ModTime staleness for indexed disk files.
	oldKey := "indexed-old"
	oldPath := plantDiskThumbForTest(t, mgr, oldKey, earlyJPEG)
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldPath, twoHoursAgo, twoHoursAgo); err != nil {
		t.Fatal(err)
	}
	if !mgr.IsThumbnailStale(oldKey, time.Hour) {
		t.Fatal("indexed 2h-old disk thumbnail should be stale for 1h maxAge")
	}
	if mgr.IsThumbnailStale(oldKey, 3*time.Hour) {
		t.Fatal("indexed 2h-old disk thumbnail should be fresh for 3h maxAge")
	}
}

// TestRound59MemoryThumbnailAndBusyState covers the syscall-free UI helpers.
func TestRound59MemoryThumbnailAndBusyState(t *testing.T) {
	mgr := NewManager(t.TempDir(), "", 1, 2*time.Second)
	defer mgr.CancelAll()

	if img, ok := mgr.GetMemoryThumbnail(""); ok || img != nil {
		t.Fatalf("GetMemoryThumbnail(\"\") = (%v, %v), want miss", img, ok)
	}
	if img, ok := mgr.GetMemoryThumbnail("missing"); ok || img != nil {
		t.Fatalf("GetMemoryThumbnail(missing) = (%v, %v), want miss", img, ok)
	}

	thumb := makeRound54SolidImage(8, 8, color.RGBA{R: 10, G: 200, B: 10, A: 255})
	mgr.storeMemThumb("mem", thumb, "")
	got, ok := mgr.GetMemoryThumbnail("mem")
	if !ok || got != thumb {
		t.Fatalf("GetMemoryThumbnail(mem) = (%v, %v), want the cached image", got, ok)
	}

	// A corrupt file on disk proves the memory accessor never reads it.
	if err := os.WriteFile(mgr.diskPath("mem"), []byte("corrupt-not-an-image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := mgr.GetMemoryThumbnail("mem"); !ok || got != thumb {
		t.Fatalf("GetMemoryThumbnail(mem) after planting corrupt file = (%v, %v)", got, ok)
	}

	if tb, lb := mgr.IsPendingOrCooling(""); tb || lb {
		t.Fatalf("IsPendingOrCooling(\"\") = (%v, %v), want (false, false)", tb, lb)
	}
	if tb, lb := mgr.IsPendingOrCooling("idle"); tb || lb {
		t.Fatalf("IsPendingOrCooling(idle) = (%v, %v), want (false, false)", tb, lb)
	}

	mgr.mu.Lock()
	mgr.recordFailedLocked("cooling", time.Now())
	mgr.mu.Unlock()
	if tb, _ := mgr.IsPendingOrCooling("cooling"); !tb {
		t.Fatal("fresh failure cooldown not reported as thumbBusy")
	}
	mgr.mu.Lock()
	mgr.failedAt["cooling"] = time.Now().Add(-2 * thumbnailFailCooldown)
	mgr.mu.Unlock()
	if tb, _ := mgr.IsPendingOrCooling("cooling"); tb {
		t.Fatal("expired failure cooldown still reported as thumbBusy")
	}

	mgr.mu.Lock()
	mgr.inFlight["busy"] = struct{}{}
	mgr.mu.Unlock()
	if tb, _ := mgr.IsPendingOrCooling("busy"); !tb {
		t.Fatal("in-flight capture not reported as thumbBusy")
	}
	mgr.mu.Lock()
	delete(mgr.inFlight, "busy")
	mgr.latInFlight["lat-busy"] = struct{}{}
	mgr.mu.Unlock()
	if _, lb := mgr.IsPendingOrCooling("lat-busy"); !lb {
		t.Fatal("running latency probe not reported as latBusy")
	}
	mgr.mu.Lock()
	delete(mgr.latInFlight, "lat-busy")
	mgr.storeLatencyLocked("lat-cached", LatencyEntry{DelayMs: 12, Reachable: true, ProbedAt: time.Now()})
	mgr.mu.Unlock()
	if _, lb := mgr.IsPendingOrCooling("lat-cached"); !lb {
		t.Fatal("fresh cached latency not reported as latBusy")
	}
}

// TestRound59RequestDiskWarmupPromotesAsync verifies the background disk→memory
// promotion: no FFmpeg, onDone only after the image is memory-resident, and no
// work scheduled for in-memory or known-absent keys.
func TestRound59RequestDiskWarmupPromotesAsync(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	payload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 90, G: 40, B: 160, A: 255})
	plantDiskThumbForTest(t, mgr, "warm", payload)
	mgr.WaitDiskIndexReady()

	if _, ok := mgr.GetMemoryThumbnail("warm"); ok {
		t.Fatal("thumbnail unexpectedly memory-resident before warmup")
	}

	done := make(chan struct{}, 1)
	if !mgr.RequestDiskWarmup("warm", func() { done <- struct{}{} }) {
		t.Fatal("RequestDiskWarmup did not schedule a promotion")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for disk warmup")
	}
	img, ok := mgr.GetMemoryThumbnail("warm")
	if !ok || img == nil {
		t.Fatal("warmed thumbnail missing from the memory cache")
	}

	if mgr.RequestDiskWarmup("warm", nil) {
		t.Fatal("RequestDiskWarmup scheduled work for an in-memory thumbnail")
	}
	if mgr.RequestDiskWarmup("never-cached", nil) {
		t.Fatal("RequestDiskWarmup scheduled a read for an index-proven-absent key")
	}
}

// TestRound59RequestThumbnailPromotesDiskWithoutFFmpeg proves a request for a
// disk-cached channel is served by the background promotion and never spawns
// FFmpeg: the configured ffmpeg path does not exist and the stream URL is
// unreachable, so any capture attempt would surface an error instead of an
// image.
func TestRound59RequestThumbnailPromotesDiskWithoutFFmpeg(t *testing.T) {
	base := t.TempDir()
	cacheDir := filepath.Join(base, "thumbs")
	mgr := NewManager(cacheDir, filepath.Join(base, "no-such-ffmpeg"), 1, 2*time.Second)
	defer mgr.CancelAll()
	payload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 160, G: 90, B: 40, A: 255})
	plantDiskThumbForTest(t, mgr, "cached", payload)
	mgr.WaitDiskIndexReady()

	result := make(chan ThumbnailResult, 1)
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key:       "cached",
		StreamURL: "http://127.0.0.1:1/live.ts",
	}, func(res ThumbnailResult) { result <- res })

	select {
	case res := <-result:
		if res.Err != nil || res.Image == nil {
			t.Fatalf("request for a disk-cached thumbnail ran a capture: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the promoted disk thumbnail")
	}
	if img, ok := mgr.GetMemoryThumbnail("cached"); !ok || img == nil {
		t.Fatal("promoted thumbnail not found in the memory cache")
	}
}

// TestRound59DiskLookupFallsBackBeforeIndexReady verifies the startup window:
// with no published snapshot, lookups consult the filesystem and a successful
// load records the file so later fast-path lookups still hit.
func TestRound59DiskLookupFallsBackBeforeIndexReady(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)
	defer mgr.CancelAll()
	mgr.WaitDiskIndexReady()

	// Recreate the pre-index state.
	mgr.diskKeysReady.Store(false)
	mgr.mu.Lock()
	clear(mgr.diskKeys)
	mgr.mu.Unlock()

	payload := makeRound54JPEGBytes(t, 9, 9, color.RGBA{R: 20, G: 120, B: 220, A: 255})
	if err := os.WriteFile(mgr.diskPath("fallback"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	img, ok := mgr.GetThumbnail("fallback")
	if !ok || img == nil {
		t.Fatal("GetThumbnail must consult disk before the index is published")
	}
	mgr.mu.Lock()
	_, indexed := mgr.diskKeys[thumbDiskName("fallback")]
	mgr.mu.Unlock()
	if !indexed {
		t.Fatal("successful disk load was not recorded in the disk index")
	}

	// Staleness also falls back to the file's ModTime while not indexed.
	oldKey := "fallback-old"
	oldPath := mgr.diskPath(oldKey)
	if err := os.WriteFile(oldPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldPath, twoHoursAgo, twoHoursAgo); err != nil {
		t.Fatal(err)
	}
	if !mgr.IsThumbnailStale(oldKey, time.Hour) {
		t.Fatal("pre-index IsThumbnailStale did not consult the disk ModTime")
	}
}

// TestRound59LogoGetCachedImageFastPath verifies the logo lookup never indexes,
// decodes, or stats on the UI thread.
func TestRound59LogoGetCachedImageFastPath(t *testing.T) {
	dir := t.TempDir()
	pA := writeLogoPNG(t, dir, "Alpha.png", 4, 4)
	pB := writeLogoPNG(t, dir, "Beta.png", 5, 5)

	r := NewLogoResolver(dir)
	if r.IsIndexed() {
		t.Fatal("fresh resolver reports indexed before Index")
	}
	if img, p, hit := r.GetCachedImage("Alpha", false); img != nil || p != "" || hit {
		t.Fatalf("GetCachedImage before Index = (%v, %q, %v), want a non-blocking miss", img, p, hit)
	}
	if r.IsIndexed() {
		t.Fatal("GetCachedImage triggered an index scan")
	}

	r.Index()
	if !r.IsIndexed() {
		t.Fatal("IsIndexed false after Index")
	}
	img, p, hit := r.GetCachedImage("Alpha", false)
	if hit || img != nil || p != pA {
		t.Fatalf("undecoded GetCachedImage = (%v, %q, %v), want (nil, %q, false)", img, p, hit, pA)
	}

	decoded, ok := r.ResolveImage("Alpha", false)
	if !ok || decoded == nil {
		t.Fatal("ResolveImage(Alpha) failed")
	}
	if got, gotPath, gotHit := r.GetCachedImage(" Alpha HD ", false); !gotHit || got != decoded || gotPath != pA {
		t.Fatalf("decoded GetCachedImage = (%v, %q, %v), want the cached image at %q", got, gotPath, gotHit, pA)
	}

	// DecodeLogoAtPath must decode a path without populating the resolver cache.
	if decodedB, ok := DecodeLogoAtPath(pB); !ok || decodedB.Bounds().Dx() != 5 {
		t.Fatalf("DecodeLogoAtPath(Beta) failed: ok=%v", ok)
	}
	r.mu.RLock()
	_, bCached := r.decoded[pB]
	r.mu.RUnlock()
	if bCached {
		t.Fatal("DecodeLogoAtPath populated the resolver cache")
	}

	// Remove the assets: the memory hit must survive, and the unresolved path
	// must still come from the in-memory index without stat'ing the file.
	if err := os.Remove(pA); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pB); err != nil {
		t.Fatal(err)
	}
	if _, _, hit := r.GetCachedImage("Alpha", false); !hit {
		t.Fatal("memory logo hit required disk access")
	}
	if img, p, hit := r.GetCachedImage("Beta", false); hit || img != nil || p != pB {
		t.Fatalf("removed-asset GetCachedImage = (%v, %q, %v), want (nil, %q, false)", img, p, hit, pB)
	}
	if _, ok := DecodeLogoAtPath(pB); ok {
		t.Fatal("removed logo unexpectedly decodable")
	}
}

// TestRound59LogoCacheLRUEvictsColdestNotAll verifies budget overflow evicts
// the least recently used decoded logo and keeps the ones on screen, instead of
// wiping the whole cache and forcing every visible logo to decode again.
func TestRound59LogoCacheLRUEvictsColdestNotAll(t *testing.T) {
	dir := t.TempDir()
	pA := writeLogoPNG(t, dir, "A.png", 3, 3)
	pB := writeLogoPNG(t, dir, "B.png", 3, 3)
	if p := writeLogoPNG(t, dir, "C.png", 3, 3); p == "" {
		t.Fatal("writeLogoPNG(C) returned empty path")
	}

	r := NewLogoResolver(dir)
	r.Index()
	for _, name := range []string{"A", "B", "C"} {
		if _, ok := r.ResolveImage(name, false); !ok {
			t.Fatalf("ResolveImage(%s) failed", name)
		}
	}

	// Touch A so B is the coldest entry in the LRU.
	if _, _, hit := r.GetCachedImage("A", false); !hit {
		t.Fatal("A not served from the decoded cache")
	}

	filler := makeRound54SolidImage(1, 1, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	r.mu.Lock()
	fill := maxDecodedLogos - len(r.decoded)
	r.mu.Unlock()
	for i := 0; i < fill; i++ {
		r.storeDecoded(fillerPath(i), filler)
	}
	r.mu.RLock()
	if entries := len(r.decoded); entries != maxDecodedLogos {
		r.mu.RUnlock()
		t.Fatalf("decoded cache holds %d entries before overflow, want %d", entries, maxDecodedLogos)
	}
	r.mu.RUnlock()

	// One more insert forces exactly one eviction: the coldest entry (B).
	r.storeDecoded("overflow-path", filler)

	r.mu.RLock()
	_, aCached := r.decoded[pA]
	_, bCached := r.decoded[pB]
	entries := len(r.decoded)
	lruLen := r.lru.Len()
	r.mu.RUnlock()
	if !aCached {
		t.Fatal("recently used logo A was evicted")
	}
	if bCached {
		t.Fatal("coldest logo B survived eviction")
	}
	if entries != maxDecodedLogos {
		t.Fatalf("decoded cache holds %d entries after eviction, want %d", entries, maxDecodedLogos)
	}
	if lruLen != entries {
		t.Fatalf("LRU holds %d elements for %d decoded entries", lruLen, entries)
	}
	if _, _, hit := r.GetCachedImage("A", false); !hit {
		t.Fatal("logo A no longer served from memory after LRU eviction")
	}

	// Reload resets both the decoded cache and its LRU bookkeeping.
	r.Reload()
	if !r.IsIndexed() {
		t.Fatal("Reload cleared the indexed flag")
	}
	r.mu.RLock()
	entriesAfterReload, lruAfterReload := len(r.decoded), r.lru.Len()
	r.mu.RUnlock()
	if entriesAfterReload != 0 || lruAfterReload != 0 {
		t.Fatalf("Reload left decoded=%d lru=%d entries, want 0/0", entriesAfterReload, lruAfterReload)
	}
	if img, p, hit := r.GetCachedImage("A", false); hit || img != nil || p == "" {
		t.Fatalf("post-Reload GetCachedImage = (%v, %q, %v), want (nil, path, false)", img, p, hit)
	}
}

func fillerPath(i int) string {
	// Small deterministic key; avoids importing fmt into the perf test file.
	const digits = "0123456789abcdef"
	if i < 0 {
		i = 0
	}
	base := []byte("filler-")
	for i > 0 {
		base = append(base, digits[i%len(digits)])
		i /= len(digits)
	}
	return string(base)
}
