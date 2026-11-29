package preview

import (
	"runtime/metrics"
	"sync"
	"time"
)

const (
	defaultMemoryPressureThreshold uint64 = 512 << 20 // 512 MiB
	defaultMemoryPressureCooldown         = 30 * time.Second
	// heapObjectsMetric is the lock-free runtime metric equivalent to
	// MemStats.HeapAlloc: bytes of allocated heap objects.
	heapObjectsMetric = "/memory/classes/heap/objects:bytes"
)

// MemoryPressureGuard detects low-memory conditions for preview generation
// (APTV Ch. 1.1) and rate-limits the recovery action through a cooldown, so a
// long GC pause or a transient allocation spike cannot repeatedly cancel
// in-flight captures. The zero value is usable; ThresholdBytes and Cooldown
// fall back to their defaults when unset. Configure fields before calling
// Check concurrently.
type MemoryPressureGuard struct {
	// ThresholdBytes is the live heap-object byte level (HeapAlloc equivalent)
	// at or above which pressure is reported.
	ThresholdBytes uint64
	// Cooldown suppresses repeated reports for this long after one fires.
	Cooldown time.Duration
	// readAllocFn reads the current allocation level; defaults to defaultReadAlloc.
	readAllocFn func() uint64
	// onPressure runs once per triggered report, outside the guard's lock.
	onPressure func(allocBytes uint64)

	mu        sync.Mutex
	lastFired time.Time
}

// NewMemoryPressureGuard creates a guard using thresholdBytes (default 512 MiB
// when zero) and the default 30s cooldown.
func NewMemoryPressureGuard(thresholdBytes uint64, onPressure func(uint64)) *MemoryPressureGuard {
	if thresholdBytes == 0 {
		thresholdBytes = defaultMemoryPressureThreshold
	}
	return &MemoryPressureGuard{
		ThresholdBytes: thresholdBytes,
		Cooldown:       defaultMemoryPressureCooldown,
		readAllocFn:    defaultReadAlloc,
		onPressure:     onPressure,
	}
}

// defaultReadAlloc reports the live heap object bytes via runtime/metrics.
// Unlike runtime.ReadMemStats, metrics.Read is lock-free and allocation-free
// in steady state and does not force a Stop-The-World GC pause, so checking
// memory pressure on the UI path cannot stall rendering.
func defaultReadAlloc() uint64 {
	samples := []metrics.Sample{{Name: heapObjectsMetric}}
	metrics.Read(samples)
	if samples[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return samples[0].Value.Uint64()
}

// Check reports whether memory pressure is active. When the allocation level
// reaches ThresholdBytes and the cooldown has elapsed, it invokes onPressure
// (if set) and returns true. Safe for concurrent callers: at most one of them
// within a cooldown window observes true.
func (g *MemoryPressureGuard) Check() bool {
	if g == nil {
		return false
	}
	threshold := g.ThresholdBytes
	if threshold == 0 {
		threshold = defaultMemoryPressureThreshold
	}
	cooldown := g.Cooldown
	if cooldown <= 0 {
		cooldown = defaultMemoryPressureCooldown
	}
	read := g.readAllocFn
	if read == nil {
		read = defaultReadAlloc
	}
	alloc := read()
	if alloc < threshold {
		return false
	}

	g.mu.Lock()
	now := time.Now()
	if !g.lastFired.IsZero() && now.Sub(g.lastFired) < cooldown {
		g.mu.Unlock()
		return false
	}
	g.lastFired = now
	cb := g.onPressure
	g.mu.Unlock()

	if cb != nil {
		cb(alloc)
	}
	return true
}
