package preview

import (
	"context"
	"image"
	"image/color"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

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
