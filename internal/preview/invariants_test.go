package preview

import (
	"container/heap"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func TestInvariantDiskHeapLRUOrdering(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x41567890, 0x01020304))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	var h diskEvictionHeap
	const n = 200
	for i := 0; i < n; i++ {
		// Deliberately generate ties in modTime to verify basename tie-breaking.
		ts := base.Add(time.Duration(rng.IntN(40)) * time.Second)
		entry := &diskThumbEntry{
			name:    fmt.Sprintf("thumb-%03d.jpg", i),
			modTime: ts,
			size:    int64(rng.IntN(4096) + 1),
		}
		heap.Push(&h, entry)
	}
	// Mutate a subset of timestamps via heap.Fix and verify indices stay consistent.
	for i := 0; i < 40; i++ {
		idx := rng.IntN(len(h))
		h[idx].modTime = base.Add(time.Duration(rng.IntN(60)) * time.Second)
		heap.Fix(&h, idx)
	}
	for i, e := range h {
		if e.index != i {
			t.Fatalf("heap index mismatch at %d: entry.index=%d", i, e.index)
		}
	}

	var prev *diskThumbEntry
	popped := 0
	for h.Len() > 0 {
		cur := heap.Pop(&h).(*diskThumbEntry)
		popped++
		if prev != nil {
			if cur.modTime.Before(prev.modTime) ||
				(cur.modTime.Equal(prev.modTime) && cur.name < prev.name) {
				t.Fatalf("diskEvictionHeap out of LRU order: (%v, %q) after (%v, %q)",
					cur.modTime, cur.name, prev.modTime, prev.name)
			}
		}
		prev = cur
	}
	if popped != n {
		t.Fatalf("popped %d entries, want %d", popped, n)
	}
}

func TestInvariantRedactDiagnosticURLZeroSecretLeakage(t *testing.T) {
	secrets := []string{
		"s3cr3tPass!",
		"tok_live_99887766",
		"private-path-segment",
		"secretFragment",
		"aliceAdmin",
	}
	cases := []string{
		"https://aliceAdmin:s3cr3tPass!@media.example.com:8443/private-path-segment/live.m3u8?token=tok_live_99887766#secretFragment",
		"http://aliceAdmin:s3cr3tPass!@192.0.2.5/private-path-segment?auth=tok_live_99887766",
		"rtsp://aliceAdmin:s3cr3tPass!@cam.example.com:554/private-path-segment/stream1",
		"https%3A%2F%2FaliceAdmin%3As3cr3tPass!%40media.example.com%2Fprivate-path-segment%3Ftoken%3Dtok_live_99887766",
		"not-a-valid-url-with-s3cr3tPass!",
		"http://[::1:bad/s3cr3tPass!",
	}
	for _, raw := range cases {
		got := redactDiagnosticURL(raw)
		for _, secret := range secrets {
			if strings.Contains(got, secret) {
				t.Fatalf("redactDiagnosticURL(%q) leaked secret %q in %q", raw, secret, got)
			}
		}
	}
}

func TestInvariantMaxConcurrencyAndBoundedLatencyQueue(t *testing.T) {
	// Concurrency is always clamped to [0, MaxConcurrency] (0 = disabled, <0 = MaxConcurrency).
	for _, req := range []int{-10, -1, 0, 1, 4, MaxConcurrency, MaxConcurrency + 1, 10000} {
		m := NewManager(t.TempDir(), "", req, time.Second)
		t.Cleanup(m.CancelAll)
		if m.concurrency < 0 || m.concurrency > MaxConcurrency {
			t.Fatalf("NewManager(concurrency=%d): m.concurrency=%d outside [0, %d]", req, m.concurrency, MaxConcurrency)
		}
		if req < 0 && m.concurrency != MaxConcurrency {
			t.Fatalf("NewManager(concurrency=%d): m.concurrency=%d, want %d", req, m.concurrency, MaxConcurrency)
		}
		if cap(m.latencySem) != maxLatencyConcurrency {
			t.Fatalf("NewManager(concurrency=%d): cap(latencySem)=%d, want %d", req, cap(m.latencySem), maxLatencyConcurrency)
		}
	}

	// Latency cache never exceeds maxLatencyEntries.
	m := NewManager(t.TempDir(), "", 2, time.Second)
	t.Cleanup(m.CancelAll)
	now := time.Now()
	m.mu.Lock()
	for i := 0; i < maxLatencyEntries+128; i++ {
		m.storeLatencyLocked(fmt.Sprintf("stream-%d", i), LatencyEntry{
			DelayMs:   i,
			Reachable: true,
			ProbedAt:  now.Add(time.Duration(i) * time.Millisecond),
		})
		if len(m.latencies) > maxLatencyEntries {
			m.mu.Unlock()
			t.Fatalf("latencies exceeded cap at i=%d: %d > %d", i, len(m.latencies), maxLatencyEntries)
		}
	}
	m.mu.Unlock()
}
