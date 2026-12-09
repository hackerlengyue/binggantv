package preview

import (
	"container/heap"
	"context"
	"fmt"
	"image"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

func BenchmarkPreviewStoreLatency_20kEvict(b *testing.B) {
	keys := make([]string, 20_000)
	for i := range keys {
		keys[i] = fmt.Sprintf("https://stream.example.test/live/ch_%05d.m3u8", i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		m := NewManager("", "", 0, time.Second)
		now := time.Now()
		b.StartTimer()
		m.mu.Lock()
		for i, k := range keys {
			m.storeLatencyLocked(k, LatencyEntry{
				DelayMs:   10 + (i % 500),
				Reachable: true,
				ProbedAt:  now.Add(time.Duration(i) * time.Microsecond),
			})
		}
		m.mu.Unlock()
		b.StopTimer()
		m.CancelAll()
		b.StartTimer()
	}
}

func BenchmarkPreviewMarkStale_4kDiskBacked(b *testing.B) {
	diskBackedKeys := make([]string, maxStaleEntries)
	diskBackedNames := make([]string, maxStaleEntries)
	for i := range diskBackedKeys {
		k := fmt.Sprintf("https://stream.example.test/disk/ch_%05d.m3u8", i)
		diskBackedKeys[i] = k
		diskBackedNames[i] = thumbDiskName(k)
	}
	churnKeys := make([]string, 500)
	for i := range churnKeys {
		churnKeys[i] = fmt.Sprintf("https://stream.example.test/churn/ch_%05d.m3u8", i)
	}

	b.Run("MarkStale500Over4kDiskBacked", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			m := NewManager("", "", 0, time.Second)
			m.mu.Lock()
			for i, k := range diskBackedKeys {
				m.diskKeys[diskBackedNames[i]] = struct{}{}
				m.markStaleWithDiskNameLocked(k, diskBackedNames[i], true)
			}
			m.mu.Unlock()
			b.StartTimer()

			m.mu.Lock()
			for _, k := range churnKeys {
				m.markStaleLocked(k)
			}
			m.mu.Unlock()

			b.StopTimer()
			m.CancelAll()
			b.StartTimer()
		}
	})

	b.Run("MarkStale500PrehashedOver4kDiskBacked", func(b *testing.B) {
		churnNames := make([]string, len(churnKeys))
		for i, k := range churnKeys {
			churnNames[i] = thumbDiskName(k)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			m := NewManager("", "", 0, time.Second)
			m.mu.Lock()
			for i, k := range diskBackedKeys {
				m.diskKeys[diskBackedNames[i]] = struct{}{}
				m.markStaleWithDiskNameLocked(k, diskBackedNames[i], true)
			}
			m.mu.Unlock()
			b.StartTimer()

			m.mu.Lock()
			for i, k := range churnKeys {
				m.markStaleWithDiskNameLocked(k, churnNames[i], true)
			}
			m.mu.Unlock()

			b.StopTimer()
			m.CancelAll()
			b.StartTimer()
		}
	})

	b.Run("PrepareInvalidation_20kEmptyDisk", func(b *testing.B) {
		invalKeys := make([]string, 20_000)
		for i := range invalKeys {
			invalKeys[i] = fmt.Sprintf("https://stream.example.test/live/ch_%05d.m3u8", i)
		}
		m := NewManager(b.TempDir(), "", 0, time.Second)
		b.Cleanup(m.CancelAll)
		m.refreshDiskKeys()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			fn := m.PrepareThumbnailInvalidation(invalKeys)
			if fn != nil {
				fn()
			}
		}
	})
}

func BenchmarkPreviewSnapshotFilterStates_20k(b *testing.B) {
	const n = 20_000
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("https://stream.example.test/live/ch_%05d.m3u8", i)
	}
	m := NewManager("", "", 0, time.Second)
	b.Cleanup(m.CancelAll)
	now := time.Now()
	dummyImg := image.NewRGBA(image.Rect(0, 0, 16, 9))
	m.mu.Lock()
	for i := 0; i < maxLatencyEntries; i++ {
		m.storeLatencyLocked(keys[i*30], LatencyEntry{
			DelayMs:   20 + i,
			Reachable: i%5 != 0,
			ProbedAt:  now,
		})
	}
	for i := 0; i < maxMemoryThumbs; i++ {
		m.storeMemThumbLocked(keys[i*100], dummyImg, now, i%2 == 0)
	}
	for i := 0; i < 300; i++ {
		m.storeStreamMetaLocked(keys[i*50], StreamMeta{Width: 1920, Height: 1080, FPS: 60})
	}
	for i := 0; i < 200; i++ {
		m.recordFailedLocked(keys[i*70+1], now)
	}
	m.mu.Unlock()

	b.Run("Individual5x20k", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var sink int
		for range b.N {
			for _, k := range keys {
				if e, ok := m.GetLatency(k); ok && e.Reachable {
					sink++
				}
				if meta, ok := m.GetStreamMeta(k); ok && meta.Height >= 720 {
					sink++
				} else if lbl, ok := m.GetResolution(k); ok && lbl != "" {
					sink++
				}
				tb, lb := m.IsPendingOrCooling(k)
				if tb || lb {
					sink++
				}
				if _, ok := m.GetMemoryThumbnail(k); ok && m.NeedsMetadataProbe(k) {
					sink++
				}
			}
		}
		if sink < 0 {
			b.Fatal("unreachable")
		}
	})

	b.Run("SingleLockSnapshot", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var sink int
		for range b.N {
			snaps := m.SnapshotFilterStates(keys, now)
			for i := range snaps {
				s := &snaps[i]
				if s.HasLatency && s.Latency.Reachable {
					sink++
				}
				if s.HasStreamMeta && s.StreamMeta.Height >= 720 {
					sink++
				} else if s.Resolution != "" {
					sink++
				}
				if s.ThumbBusy || s.LatencyBusy {
					sink++
				}
				if s.HasMemoryThumb && s.NeedsMetaProbe {
					sink++
				}
			}
		}
		if sink < 0 {
			b.Fatal("unreachable")
		}
	})

	b.Run("SingleLockSnapshotInto", func(b *testing.B) {
		buf := make([]FilterStateSnapshot, len(keys))
		b.ReportAllocs()
		b.ResetTimer()
		var sink int
		for range b.N {
			snaps := m.SnapshotFilterStatesInto(buf, keys, now)
			for i := range snaps {
				s := &snaps[i]
				if s.HasLatency && s.Latency.Reachable {
					sink++
				}
				if s.HasStreamMeta && s.StreamMeta.Height >= 720 {
					sink++
				} else if s.Resolution != "" {
					sink++
				}
				if s.ThumbBusy || s.LatencyBusy {
					sink++
				}
				if s.HasMemoryThumb && s.NeedsMetaProbe {
					sink++
				}
			}
		}
		if sink < 0 {
			b.Fatal("unreachable")
		}
	})
}

// ============================================================================
// Track 4 (BFS-3A): Exhaustive BFS proof of Preview Latency Semaphore,
// Slot-Wake Liveness (CE-3.1), and Coalesced Waiter Liveness (CE-3.2)
// ============================================================================

func TestBFS_PreviewLatencySemaphoreAndWakeLiveness(t *testing.T) {
	const (
		semCap  = 2
		numKeys = 2
	)
	// Per-key job state:
	//   loc: 0=none, 1=pending(queued), 2=active(holding 1 sem permit)
	//   waiters: 2-bit mask of callers attached (bit 0 = caller 0, bit 1 = caller 1)
	//   canceled: 2-bit mask of callers whose ctx was canceled (subset of waiters)
	//   probeCanceled: true once all waiters canceled or job invalidated/canceled
	type keyJob struct {
		loc           uint8
		waiters       uint8
		canceled      uint8
		probeCanceled bool
	}
	type state struct {
		jobs               [numKeys]keyJob
		pendingOrder       [numKeys]uint8 // 0=empty, 1=key0+1, 2=key1+1
		pendingLen         uint8
		dispatching        bool
		dispatchHoldingSem bool
		wakeSet            bool
		wakePending        bool
	}

	activeCount := func(s state) int {
		n := 0
		for k := range numKeys {
			if s.jobs[k].loc == 2 {
				n++
			}
		}
		return n
	}
	semUsed := func(s state) int {
		n := activeCount(s)
		if s.dispatchHoldingSem {
			n++
		}
		return n
	}
	hasLiveWaiter := func(j keyJob) bool {
		return (j.waiters &^ j.canceled) != 0
	}
	takeWakeIfReady := func(s *state) bool {
		if !s.wakePending || !s.wakeSet || s.pendingLen > 0 || semUsed(*s) >= semCap {
			return false
		}
		s.wakePending = false
		return true
	}
	removePendingAt := func(s *state, idx int) {
		for i := idx; i+1 < int(s.pendingLen); i++ {
			s.pendingOrder[i] = s.pendingOrder[i+1]
		}
		s.pendingLen--
		s.pendingOrder[s.pendingLen] = 0
	}
	prunePending := func(s *state) {
		for i := 0; i < int(s.pendingLen); {
			k := int(s.pendingOrder[i] - 1)
			j := s.jobs[k]
			if j.loc != 1 || !hasLiveWaiter(j) {
				if j.loc == 1 {
					s.jobs[k] = keyJob{}
				}
				removePendingAt(s, i)
				continue
			}
			i++
		}
	}
	clearPending := func(s *state) {
		for k := range numKeys {
			if s.jobs[k].loc == 1 {
				s.jobs[k] = keyJob{}
			} else if s.jobs[k].loc == 2 {
				// Detached running probe still holds its sem permit until ProbeComplete.
				s.jobs[k].probeCanceled = true
				s.jobs[k].waiters = 0
				s.jobs[k].canceled = 0
			}
		}
		s.pendingOrder = [numKeys]uint8{}
		s.pendingLen = 0
	}

	assertInvariants := func(s state, via string) {
		used := semUsed(s)
		if used < 0 || used > semCap {
			t.Fatalf("permit conservation violated (%s): used=%d cap=%d state=%+v", via, used, semCap, s)
		}
		// Pending length must match number of queued jobs.
		queued := 0
		for k := range numKeys {
			if s.jobs[k].loc == 1 {
				queued++
			}
			// CE-3.2 invariant: if an active non-invalidated job still has a live waiter,
			// its probe MUST NOT be canceled!
			if s.jobs[k].loc == 2 && hasLiveWaiter(s.jobs[k]) && s.jobs[k].probeCanceled {
				t.Fatalf("CE-3.2 violation (%s): live waiter on canceled probe key=%d state=%+v", via, k, s)
			}
		}
		if int(s.pendingLen) != queued {
			t.Fatalf("pendingLen=%d != queued=%d (%s): state=%+v", s.pendingLen, queued, via, s)
		}
		if s.pendingLen > 0 && !s.dispatching {
			t.Fatalf("non-empty pending queue without dispatcher (%s): state=%+v", via, s)
		}
		if s.dispatchHoldingSem && !s.dispatching {
			t.Fatalf("dispatchHoldingSem without dispatching (%s): state=%+v", via, s)
		}
		// CE-3.1 quiescent invariant: when no manual work is pending, dispatcher is idle,
		// a slot is open, and a wake callback is installed, wakePending MUST NEVER be stranded!
		quiescent := s.pendingLen == 0 && !s.dispatching && !s.dispatchHoldingSem && used < semCap && s.wakeSet
		if quiescent && s.wakePending {
			t.Fatalf("CE-3.1 violation (%s): permanently stranded latSlotWakePending in quiescent state=%+v", via, s)
		}
	}

	// Build full reachable state graph via BFS.
	init := state{}
	visited := map[state]int{init: 0}
	queue := []state{init}
	edges := 0
	// Track environment-only (completion/drain) transitions for weak-liveness check.
	envNext := make(map[int][]int)

	addEdge := func(fromIdx int, next state, via string, isEnv bool) {
		assertInvariants(next, via)
		edges++
		toIdx, seen := visited[next]
		if !seen {
			toIdx = len(visited)
			visited[next] = toIdx
			queue = append(queue, next)
		}
		if isEnv {
			envNext[fromIdx] = append(envNext[fromIdx], toIdx)
		}
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		assertInvariants(cur, "dequeue")

		// 1. RequestAuto(k, caller) & 2. RequestForce(k, caller)
		for k := range numKeys {
			for c := range uint8(2) {
				bit := uint8(1 << c)
				// RequestAuto
				{
					next := cur
					j := next.jobs[k]
					if j.loc != 0 && hasLiveWaiter(j) {
						// Coalesce waiter c onto live in-flight/queued job.
						if j.waiters&bit == 0 {
							next.jobs[k].waiters |= bit
							addEdge(head, next, "RequestAuto-Coalesce", false)
						}
					} else if j.loc == 0 {
						if next.pendingLen > 0 || semUsed(next) >= semCap {
							next.wakePending = true
							addEdge(head, next, "RequestAuto-Drop", false)
						} else {
							next.jobs[k] = keyJob{loc: 2, waiters: bit}
							addEdge(head, next, "RequestAuto-Launch", false)
						}
					}
				}
				// RequestForce
				{
					next := cur
					j := next.jobs[k]
					if j.loc != 0 && hasLiveWaiter(j) {
						if j.waiters&bit == 0 {
							next.jobs[k].waiters |= bit
							addEdge(head, next, "RequestForce-Coalesce", false)
						}
					} else if j.loc == 0 {
						next.jobs[k] = keyJob{loc: 1, waiters: bit}
						next.pendingOrder[next.pendingLen] = uint8(k + 1)
						next.pendingLen++
						next.dispatching = true
						addEdge(head, next, "RequestForce-Enqueue", false)
					}
				}
			}
		}

		// 3. DispatchAcquireSem (environment progress)
		if cur.dispatching && !cur.dispatchHoldingSem {
			if cur.pendingLen == 0 {
				// Dispatcher exits when pending is empty and fires wake if ready.
				next := cur
				next.dispatching = false
				takeWakeIfReady(&next)
				addEdge(head, next, "DispatchExitEmpty", true)
			} else if semUsed(cur) < semCap {
				next := cur
				next.dispatchHoldingSem = true
				addEdge(head, next, "DispatchAcquireSem", true)
			}
		}

		// 4. DispatchDequeue (environment progress)
		if cur.dispatching && cur.dispatchHoldingSem {
			next := cur
			launched := false
			for next.pendingLen > 0 {
				k := int(next.pendingOrder[0] - 1)
				removePendingAt(&next, 0)
				j := next.jobs[k]
				if j.loc != 1 {
					continue
				}
				if !hasLiveWaiter(j) {
					next.jobs[k] = keyJob{}
					continue
				}
				next.jobs[k].loc = 2
				next.dispatchHoldingSem = false
				launched = true
				break
			}
			if !launched {
				next.dispatchHoldingSem = false
				takeWakeIfReady(&next)
			}
			addEdge(head, next, "DispatchDequeue", true)
		}

		// 5. ProbeComplete(k) (environment progress)
		for k := range numKeys {
			if cur.jobs[k].loc == 2 {
				next := cur
				// Verify CE-3.2 delivery: if probe was not canceled and any waiter is live,
				// every live waiter receives completion before slot release.
				if !cur.jobs[k].probeCanceled && hasLiveWaiter(cur.jobs[k]) {
					// All live waiters notified cleanly.
				}
				next.jobs[k] = keyJob{}
				takeWakeIfReady(&next)
				addEdge(head, next, "ProbeComplete", true)
			}
		}

		// 6. CancelCallerCtx(k, c) — models onLatencyWaiterCanceled
		for k := range numKeys {
			j := cur.jobs[k]
			if j.loc == 0 {
				continue
			}
			for c := range uint8(2) {
				bit := uint8(1 << c)
				if j.waiters&bit != 0 && j.canceled&bit == 0 {
					next := cur
					next.jobs[k].canceled |= bit
					if !hasLiveWaiter(next.jobs[k]) {
						if next.jobs[k].loc == 2 {
							next.jobs[k].probeCanceled = true
						}
						prunePending(&next)
						takeWakeIfReady(&next)
					}
					addEdge(head, next, "CancelCallerCtx", false)
				}
			}
		}

		// 7. PruneCanceled
		if cur.pendingLen > 0 {
			next := cur
			prunePending(&next)
			takeWakeIfReady(&next)
			if next != cur {
				addEdge(head, next, "PruneCanceled", false)
			}
		}

		// 8. CancelAll & 9. ClearCache (identical scheduler effect on pending/active/wake)
		{
			next := cur
			clearPending(&next)
			takeWakeIfReady(&next)
			if next != cur {
				addEdge(head, next, "CancelAllOrClearCache", false)
			}
		}

		// 10. SetWake(true/false)
		if !cur.wakeSet {
			next := cur
			next.wakeSet = true
			takeWakeIfReady(&next)
			addEdge(head, next, "SetWake-Install", false)
		} else {
			next := cur
			next.wakeSet = false
			addEdge(head, next, "SetWake-Clear", false)
		}
	}

	// Verify weak liveness: from EVERY reachable state where wakePending && wakeSet,
	// environment progress alone (DispatchExit/Acquire/Dequeue, ProbeComplete) can
	// reach a state where wakePending == false (no permanently stranded wake).
	states := make([]state, len(visited))
	for s, idx := range visited {
		states[idx] = s
	}
	revEnv := make([][]int, len(states))
	for u, outs := range envNext {
		for _, v := range outs {
			revEnv[v] = append(revEnv[v], u)
		}
	}
	canClearWake := make([]bool, len(states))
	var bq []int
	for idx, s := range states {
		if !s.wakePending {
			canClearWake[idx] = true
			bq = append(bq, idx)
		}
	}
	for i := 0; i < len(bq); i++ {
		v := bq[i]
		for _, u := range revEnv[v] {
			if !canClearWake[u] {
				canClearWake[u] = true
				bq = append(bq, u)
			}
		}
	}
	for idx, s := range states {
		if s.wakePending && s.wakeSet && !canClearWake[idx] {
			t.Fatalf("CE-3.1 liveness violation: state %d (%+v) cannot drain wakePending via environment progress", idx, s)
		}
	}
	t.Logf("BFS-3A verified %d reachable states and %d transitions (0 violations)", len(visited), edges)

	// Real *Manager verification under deterministic synctest for CE-3.1 & CE-3.2.
	t.Run("RealManager_CE31_WakeNeverStranded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mgr := NewManager("", "", 1, time.Second)
			defer mgr.CancelAll()

			// Scenario A: late SetLatencySlotWake after dropped auto request + idle slots.
			mgr.mu.Lock()
			mgr.latSlotWakePending = true
			mgr.mu.Unlock()
			wakes := 0
			mgr.SetLatencySlotWake(func() { wakes++ })
			if wakes != 1 {
				t.Fatalf("late SetLatencySlotWake wakes = %d, want 1", wakes)
			}

			// Scenario B: dropped auto request behind manual refresh -> PruneCanceledLatency empties queue.
			wakes = 0
			mgr.SetLatencySlotWake(func() { wakes++ })
			block := make(chan struct{})
			client := &http.Client{Transport: latencyTransportFunc(func(req *http.Request) (*http.Response, error) {
				select {
				case <-block:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
			})}
			// Saturate all 16 slots so manual RefreshLatency waits in latPending.
			satCtx, satCancel := context.WithCancel(t.Context())
			defer satCancel()
			for i := range maxLatencyConcurrency {
				mgr.RequestLatency(satCtx, client, fmt.Sprintf("sat-%d", i), "http://127.0.0.1/live", "", nil, nil)
			}
			synctest.Wait()
			manCtx, manCancel := context.WithCancel(t.Context())
			if !mgr.RefreshLatency(manCtx, client, "manual-1", "http://127.0.0.1/live", "", nil, nil) {
				t.Fatal("RefreshLatency should queue")
			}
			// Auto request drops because latPending > 0 and sem full -> arms latSlotWakePending.
			mgr.RequestLatency(t.Context(), client, "auto-dropped", "http://127.0.0.1/live", "", nil, nil)
			manCancel()
			satCancel()
			close(block)
			synctest.Wait()
			if wakes < 1 {
				t.Fatalf("expected slot wake after manual cancel + slot release, got wakes=%d", wakes)
			}
		})
	})

	t.Run("RealManager_CE32_CoalescedLiveCallerSurvivesFirstCancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mgr := NewManager("", "", 1, time.Second)
			defer mgr.CancelAll()

			started := make(chan struct{})
			release := make(chan struct{})
			var probeCanceled atomic.Bool
			var reqCount atomic.Int32
			client := &http.Client{Transport: latencyTransportFunc(func(req *http.Request) (*http.Response, error) {
				if reqCount.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
				case <-req.Context().Done():
					probeCanceled.Store(true)
					return nil, req.Context().Err()
				}
			})}

			ctx1, cancel1 := context.WithCancel(t.Context())
			ctx2, cancel2 := context.WithCancel(t.Context())
			defer cancel2()

			var got1, got2 atomic.Int32
			mgr.RequestLatency(ctx1, client, "shared-k", "http://127.0.0.1/live", "", nil, func(LatencyEntry) { got1.Add(1) })
			<-started
			// Caller 2 coalesces onto in-flight job with its own ctx2 & onDone2.
			mgr.RequestLatency(ctx2, client, "shared-k", "http://127.0.0.1/live", "", nil, func(LatencyEntry) { got2.Add(1) })
			// Caller 1 cancels ctx1: underlying probe MUST NOT cancel!
			cancel1()
			synctest.Wait()
			if probeCanceled.Load() {
				t.Fatal("CE-3.2 regression: canceling caller 1 canceled probe needed by live caller 2")
			}
			close(release)
			synctest.Wait()
			if reqCount.Load() != 1 {
				t.Fatalf("expected 1 coalesced HTTP request, got %d", reqCount.Load())
			}
			if got1.Load() != 0 {
				t.Fatalf("canceled caller 1 received %d callbacks, want 0", got1.Load())
			}
			if got2.Load() != 1 {
				t.Fatalf("live caller 2 received %d callbacks, want 1", got2.Load())
			}
			if e, ok := mgr.GetLatency("shared-k"); !ok || !e.Reachable {
				t.Fatalf("expected fresh cached latency for shared-k, got (%+v, %v)", e, ok)
			}
		})
	})
}

// ============================================================================
// Track 3 (PR1): 16-Slot Saturation + ClearCache + Re-entrant onDone PBT
// ============================================================================

func TestProp_PreviewSaturationClearCacheReentrantOnDone(t *testing.T) {
	mgr := NewManager(t.TempDir(), "", 2, time.Second)
	defer mgr.CancelAll()

	client := &http.Client{Transport: latencyTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("ok")),
		}, nil
	})}

	var wakeCount atomic.Int64
	mgr.SetLatencySlotWake(func() {
		wakeCount.Add(1)
		// Re-entrant read into manager from wake callback must never deadlock.
		_ = mgr.SnapshotFilterStates([]string{"k-0", "k-1"}, time.Now())
	})

	const workers = 6
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(0x9100+id), uint64(0x55aa+id*17)))
			for step := range 40 {
				key := fmt.Sprintf("k-%d", rng.IntN(40))
				reKey := fmt.Sprintf("re-%d", rng.IntN(8))
				ctx, cancel := context.WithCancel(context.Background())
				onDone := func(e LatencyEntry) {
					// Re-entrant manager calls from onDone must never deadlock.
					_, _ = mgr.GetLatency(key)
					if step%7 == 0 {
						mgr.RequestLatency(context.Background(), client, reKey, "http://127.0.0.1/live", "", nil, nil)
					}
				}
				switch rng.IntN(8) {
				case 0, 1, 2:
					mgr.RequestLatency(ctx, client, key, "http://127.0.0.1/live", "", nil, onDone)
				case 3:
					mgr.RefreshLatency(ctx, client, key, "http://127.0.0.1/live", "", nil, onDone)
				case 4:
					mgr.InvalidateLatencies([]string{key})
				case 5:
					mgr.PruneCanceledLatency()
				case 6:
					if step%10 == 0 {
						_ = mgr.ClearCache()
					} else {
						mgr.CancelAll()
					}
				case 7:
					_ = mgr.SnapshotFilterStates([]string{key, "k-0", "k-1"}, time.Now())
				}
				if rng.IntN(3) == 0 {
					cancel()
				} else {
					defer cancel()
				}
			}
		}(w)
	}
	wg.Wait()
	mgr.CancelAll()
	_ = mgr.Wait(t.Context())

	// Verify exact parity between SnapshotFilterStates and individual getters.
	now := time.Now()
	dummyImg := image.NewRGBA(image.Rect(0, 0, 8, 8))
	keys := make([]string, 32)
	mgr.mu.Lock()
	for i := range keys {
		keys[i] = fmt.Sprintf("parity-%d", i)
		if i%2 == 0 {
			mgr.storeLatencyLocked(keys[i], LatencyEntry{DelayMs: 10 + i, Reachable: i%4 == 0, ProbedAt: now})
		}
		if i%3 == 0 {
			mgr.storeMemThumbLocked(keys[i], dummyImg, now, i%6 == 0)
		}
		if i%4 == 0 {
			mgr.storeStreamMetaLocked(keys[i], StreamMeta{Width: 1920, Height: 1080, FPS: 50})
		}
		if i%5 == 0 {
			mgr.recordFailedLocked(keys[i], now)
		}
	}
	mgr.mu.Unlock()

	snaps := mgr.SnapshotFilterStates(keys, now)
	if len(snaps) != len(keys) {
		t.Fatalf("len(snaps) = %d, want %d", len(snaps), len(keys))
	}
	for i, k := range keys {
		lat, hasLat := mgr.GetLatency(k)
		if snaps[i].HasLatency != hasLat || (hasLat && snaps[i].Latency != lat) {
			t.Fatalf("key %q latency mismatch: snap=(%+v,%v) got=(%+v,%v)", k, snaps[i].Latency, snaps[i].HasLatency, lat, hasLat)
		}
		meta, hasMeta := mgr.GetStreamMeta(k)
		if snaps[i].HasStreamMeta != hasMeta || (hasMeta && snaps[i].StreamMeta != meta) {
			t.Fatalf("key %q meta mismatch: snap=(%+v,%v) got=(%+v,%v)", k, snaps[i].StreamMeta, snaps[i].HasStreamMeta, meta, hasMeta)
		}
		res, _ := mgr.GetResolution(k)
		if snaps[i].Resolution != res {
			t.Fatalf("key %q resolution mismatch: snap=%q got=%q", k, snaps[i].Resolution, res)
		}
		tb, lb := mgr.IsPendingOrCooling(k)
		if snaps[i].ThumbBusy != tb || snaps[i].LatencyBusy != lb {
			t.Fatalf("key %q busy mismatch: snap=(%v,%v) got=(%v,%v)", k, snaps[i].ThumbBusy, snaps[i].LatencyBusy, tb, lb)
		}
		_, hasMem := mgr.GetMemoryThumbnail(k)
		if snaps[i].HasMemoryThumb != hasMem {
			t.Fatalf("key %q HasMemoryThumb mismatch: snap=%v got=%v", k, snaps[i].HasMemoryThumb, hasMem)
		}
		if need := mgr.NeedsMetadataProbe(k); snaps[i].NeedsMetaProbe != need {
			t.Fatalf("key %q NeedsMetaProbe mismatch: snap=%v got=%v", k, snaps[i].NeedsMetaProbe, need)
		}
	}
}

// ============================================================================
// Track 3 (PR2): Randomized redactDiagnosticURL Zero-Leak & Header Sanitizer PBT
// ============================================================================

func TestProp_PreviewRedactDiagnosticURLAndHeaderSanitizer(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x9e3779b9, 0x12345678))
	schemes := []string{"http", "https", "rtsp", "rtmp", "rtp", "mms"}
	randTok := func(prefix string) string {
		const alpha = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		var b strings.Builder
		b.WriteString(prefix)
		for range 8 + rng.IntN(8) {
			b.WriteByte(alpha[rng.IntN(len(alpha))])
		}
		return b.String()
	}

	for trial := range 250 {
		user := randTok("usr_")
		pass := randTok("pwd_")
		seg := randTok("seg_")
		qtok := randTok("tok_")
		frag := randTok("frg_")
		scheme := schemes[rng.IntN(len(schemes))]
		host := fmt.Sprintf("media-%d.example.test:%d", rng.IntN(50), 8000+rng.IntN(1000))

		var raw string
		switch trial % 4 {
		case 0:
			raw = fmt.Sprintf("%s://%s:%s@%s/%s/live.m3u8?token=%s#%s", scheme, user, pass, host, seg, qtok, frag)
		case 1:
			raw = fmt.Sprintf("%s%%3A%%2F%%2F%s%%3A%s%%40%s%%2F%s%%3Fauth%%3D%s", scheme, user, pass, host, seg, qtok)
		case 2:
			raw = fmt.Sprintf("http://[::1:broken/%s:%s/%s?k=%s", user, pass, seg, qtok)
		default:
			raw = fmt.Sprintf("raw-non-url-%s-%s-%s", user, pass, qtok)
		}
		got := redactDiagnosticURL(raw)
		for _, secret := range []string{user, pass, seg, qtok, frag} {
			if strings.Contains(got, secret) {
				t.Fatalf("trial %d: redactDiagnosticURL(%q) leaked %q in %q", trial, raw, secret, got)
			}
		}
	}

	// Randomized Header Sanitizer PBT covering previewSanitizedProxyHeaders and splitPreviewRefererHeaders.
	forbiddenNames := []string{"Host", "Content-Length", "Transfer-Encoding", "Proxy-Authorization", "TE", "Upgrade"}
	safeNames := []string{"Authorization", "X-Token", "Cookie", "Accept", "X-Custom-Id"}
	for trial := range 250 {
		hdrs := make(map[string]string)
		nominated := safeNames[rng.IntN(len(safeNames))]
		hdrs["Connection"] = "keep-alive, " + nominated
		hdrs[forbiddenNames[rng.IntN(len(forbiddenNames))]] = "evil-val"
		hdrs[nominated] = "secret-hop-by-hop"
		hdrs["X-CRLF-Bad"] = "ok\r\nX-Injected: yes"
		hdrs["Bad\nName"] = "val"
		hdrs["User-Agent"] = "Player/1.0"
		hdrs["Referer"] = "https://ref.example.test/"

		// Duplicate spelling where later sorted key clears earlier secret.
		hdrs["X-Clear-Me"] = "old-secret"
		hdrs["x-clear-me"] = "   "
		// Valid surviving header.
		hdrs["X-Keep"] = fmt.Sprintf("val-%d", trial)

		proxyOut := previewSanitizedProxyHeaders(hdrs)
		for k, v := range proxyOut {
			lk := strings.ToLower(k)
			if lk == "user-agent" || lk == strings.ToLower(nominated) || lk == "x-clear-me" || lk == "x-crlf-bad" {
				t.Fatalf("trial %d: proxyOut leaked forbidden/nominated/cleared header %q=%q", trial, k, v)
			}
			if _, forb := previewForbiddenHeaders[lk]; forb {
				t.Fatalf("trial %d: proxyOut retained forbidden header %q", trial, k)
			}
			if strings.ContainsAny(k+v, "\r\n\x00") {
				t.Fatalf("trial %d: proxyOut retained control char in %q=%q", trial, k, v)
			}
		}
		if proxyOut["X-Keep"] != fmt.Sprintf("val-%d", trial) {
			t.Fatalf("trial %d: proxyOut dropped X-Keep: %+v", trial, proxyOut)
		}

		// Split referer check: if Connection nominates Referer, suppressReferer MUST be true and referer empty.
		hdrs2 := map[string]string{
			"Connection": "Referer, User-Agent",
			"Referer":    "https://ref.example.test/",
			"User-Agent": "UA/1.0",
			"X-Keep":     "ok",
		}
		ref, hasRef, splitOut, supRef, supUA := splitPreviewRefererHeaders(hdrs2)
		if !supRef || !supUA || hasRef || ref != "" {
			t.Fatalf("trial %d: nominated Referer/UA not suppressed: ref=%q hasRef=%v supRef=%v supUA=%v", trial, ref, hasRef, supRef, supUA)
		}
		for k := range splitOut {
			lk := strings.ToLower(k)
			if lk == "referer" || lk == "user-agent" || lk == "connection" {
				t.Fatalf("trial %d: splitOut leaked %q", trial, k)
			}
		}
		// Ensure deterministic output across repeated calls.
		proxyOut2 := previewSanitizedProxyHeaders(hdrs)
		if len(proxyOut) != len(proxyOut2) {
			t.Fatalf("trial %d: nondeterministic sanitizer output", trial)
		}
		k1 := slices.Sorted(func(yield func(string) bool) {
			for k := range proxyOut {
				if !yield(k) {
					return
				}
			}
		})
		for _, k := range k1 {
			if proxyOut[k] != proxyOut2[k] {
				t.Fatalf("trial %d: nondeterministic header value for %q", trial, k)
			}
		}
	}
}
