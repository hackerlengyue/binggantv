package preview

import (
	"context"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Each iteration commits a new key to a full disk cache, including reconciliation.
func BenchmarkFullCacheCommit(b *testing.B) {
	dir := b.TempDir()
	for i := range maxDiskCacheFiles {
		if err := os.WriteFile(filepath.Join(dir, thumbDiskName(strconv.Itoa(i))), []byte{1}, 0600); err != nil {
			b.Fatal(err)
		}
	}
	m := NewManager(dir, "", 0, time.Second)
	m.WaitDiskIndexReady()
	for i := 0; b.Loop(); i++ {
		p := m.diskPath(strconv.Itoa(maxDiskCacheFiles + i))
		if err := os.WriteFile(p, []byte{1}, 0600); err != nil {
			b.Fatal(err)
		}
		m.noteDiskCommitLocked(p, true, maxDiskCacheFiles, maxDiskCacheBytes)
	}
}

// Report render-thread submission separately from end-to-end disk promotion.
// The synchronous case reproduces the startup cache probe used before indexing.
func BenchmarkUnknownIndexThumbnail(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, thumbDiskName("card"))
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	if err := jpeg.Encode(f, image.NewRGBA(image.Rect(0, 0, 320, 180)), nil); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	for _, async := range []bool{false, true} {
		name := "synchronous"
		if async {
			name = "queued"
		}
		b.Run(name, func(b *testing.B) {
			m := NewManager(dir, "", 1, time.Second)
			m.WaitDiskIndexReady()
			m.diskKeysReady.Store(false)
			done := make(chan struct{}, 1)
			var duration time.Duration
			req := ThumbnailRequest{Key: "card", StreamURL: "https://example.test/stream"}
			cb := func(result ThumbnailResult) { done <- struct{}{} }
			for b.Loop() {
				m.mu.Lock()
				m.clearMemThumbsLocked()
				m.mu.Unlock()
				start := time.Now()
				if async {
					m.RequestThumbnail(b.Context(), req, cb)
				} else {
					if _, ok := m.GetThumbnail(req.Key); !ok {
						b.Fatal("missing thumbnail")
					}
					done <- struct{}{}
				}
				duration += time.Since(start)
				<-done
			}
			b.ReportMetric(float64(duration.Nanoseconds())/float64(b.N), "ns/submit")
		})
	}
}

func TestRequestThumbnailUnknownIndexAndFullQueue(t *testing.T) {
	m := NewManager(t.TempDir(), "", 1, time.Second)
	m.WaitDiskIndexReady()
	m.diskKeysReady.Store(false)
	// Simulate the startup scan owning diskMu and all capture slots occupied.
	m.diskMu.Lock()
	m.mu.Lock()
	m.activeCount = m.concurrency
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range maxQueuedWarmups + maxWarmupWorkers + 1 {
			m.RequestThumbnail(t.Context(), ThumbnailRequest{Key: strconv.Itoa(i), StreamURL: "https://example.test"}, nil)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		m.diskMu.Unlock()
		<-done
		m.CancelAll()
		t.Fatal("request waited for the startup index")
	}
	m.mu.Lock()
	captures := len(m.pending)
	m.mu.Unlock()
	// Cancel before workers can observe a verified miss.
	m.CancelAll()
	m.diskMu.Unlock()
	if captures != 0 {
		t.Fatalf("overflow submitted %d unverified captures", captures)
	}
	// Drain every background worker before the test's temporary directory is
	// removed; otherwise a late warmup worker races temp-dir cleanup and fails
	// the test with an unrelated "directory not empty" style error.
	drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Wait(drainCtx); err != nil {
		t.Fatalf("background workers did not drain: %v", err)
	}
}

func TestStartupQuotaAndMetadataReplacement(t *testing.T) {
	dir := t.TempDir()
	for i := range maxDiskCacheFiles + 1 {
		if err := os.WriteFile(filepath.Join(dir, thumbDiskName(strconv.Itoa(i))), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := NewManager(dir, "", 1, time.Second)
	m.WaitDiskIndexReady()
	if len(m.diskEntries) != maxDiskCacheFiles || len(m.diskOrder) != maxDiskCacheFiles {
		t.Fatal("startup index exceeds quota")
	}
	for i := range maxResolutionEntries {
		m.storeStreamMetaLocked(strconv.Itoa(i), StreamMeta{Width: 640, Height: 480, FPS: 25})
	}
	m.storeStreamMetaLocked("0", StreamMeta{Width: 1920, Height: 1080})
	if len(m.resolutions) != maxResolutionEntries || m.streamMeta["0"].FPS != 25 || m.resolutions["1"] != "480P" {
		t.Fatal("metadata update evicted existing entries")
	}
}
