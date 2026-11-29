package netx

import (
	"fmt"
	"math"
	"sync"
	"time"
)

const (
	// DefaultSpeedWindow is the sliding window used by NewSpeedSampler when no
	// positive window is supplied.
	DefaultSpeedWindow = 5 * time.Second
	// DefaultSpeedMaxSamples bounds how many byte-rate samples a sampler keeps,
	// so a long-lived playback session cannot grow the sample slice without bound.
	DefaultSpeedMaxSamples = 16
)

// speedSample is one observation of the form "bytes moved during seconds".
type speedSample struct {
	at      time.Time
	bytes   int64
	seconds float64
}

// SpeedSampler computes a sliding-window, duration-weighted throughput estimate
// for the Channel Info drawer (APTV Ch. 6.5).
//
// Two ingestion styles are supported:
//
//   - RecordTotal takes a cumulative byte counter (the natural fit for an
//     io.Reader wrapper or relay session) and derives deltas itself.
//   - RecordDelta ingests an already-measured delta and its interval.
//
// The estimate is the total bytes of non-expired samples divided by their total
// elapsed seconds, so one slow 3-second poll cannot overweight one fast
// 100-millisecond poll. A zero value is ready to use. All methods are safe for
// concurrent use.
type SpeedSampler struct {
	mu sync.Mutex

	window     time.Duration
	maxSamples int
	samples    []speedSample

	// Cumulative-counter baseline used by RecordTotal.
	lastTotal   int64
	lastAt      time.Time
	hasBaseline bool
}

// NewSpeedSampler returns a sampler retaining samples for window. Non-positive
// values fall back to DefaultSpeedWindow and DefaultSpeedMaxSamples.
func NewSpeedSampler(window time.Duration, maxSamples int) *SpeedSampler {
	s := &SpeedSampler{window: window, maxSamples: maxSamples}
	s.defaultsLocked()
	return s
}

// defaultsLocked fills in configuration for zero-value samplers.
func (s *SpeedSampler) defaultsLocked() {
	if s.window <= 0 {
		s.window = DefaultSpeedWindow
	}
	if s.maxSamples <= 0 {
		s.maxSamples = DefaultSpeedMaxSamples
	}
}

// RecordTotal ingests a cumulative count of bytes read at time at.
//
// The first call only establishes a baseline. Subsequent calls append one
// sample when at is strictly after the previous observation. Observations with
// an equal or older timestamp (out-of-order delivery, clock steps) are dropped
// before any counter-reset probe, so a late counter reading can never be
// mistaken for a stream restart and wipe valid recent samples. A counter that
// moves backwards on a live timestamp (stream reconnect, channel switch, or a
// restarted process) resets the baseline and discards stale samples so the new
// channel is never blended with the previous one's throughput. An interval
// longer than the whole window (the player paused or the app was suspended) is
// a fresh baseline too: the old samples are outside the window and charging
// the missing seconds against the new stream would drag the readout down.
// Zero- or negative-length intervals are ignored; the pending byte delta is
// folded into the next valid interval instead. A zero at uses the current time.
func (s *SpeedSampler) RecordTotal(totalBytesRead int64, at time.Time) {
	if s == nil {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	if totalBytesRead < 0 {
		totalBytesRead = 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaultsLocked()

	if !s.hasBaseline {
		s.hasBaseline = true
		s.lastTotal = totalBytesRead
		s.lastAt = at
		return
	}

	elapsed := at.Sub(s.lastAt)
	if elapsed <= 0 {
		// Same timestamp, an out-of-order late observation, or a clock step
		// backwards. Discard it before probing the counter: a stale reading with
		// a smaller counter must not be mistaken for a reconnect and reset the
		// baseline/history. The old baseline is kept so the bytes observed during
		// this call are counted by the next valid sample.
		return
	}

	if totalBytesRead < s.lastTotal {
		// The byte counter went backwards on a live timestamp: treat it as a
		// fresh stream. Drop the old samples so the reported rate cannot mix two
		// channels.
		s.samples = s.samples[:0]
		s.lastTotal = totalBytesRead
		s.lastAt = at
		return
	}

	if elapsed > s.window {
		// The gap between observations covers the whole sliding window, so no
		// windowed rate can be derived from it: the player was paused, the app
		// was suspended, or reporting stopped. Every old sample is outside the
		// window at at, and folding the missing seconds into the next sample
		// would hold the readout near zero long after playback resumed. Start
		// over from this observation and report 0 until a fresh interval is
		// measured.
		s.samples = s.samples[:0]
		s.lastTotal = totalBytesRead
		s.lastAt = at
		return
	}

	delta := totalBytesRead - s.lastTotal
	s.lastTotal = totalBytesRead
	s.lastAt = at
	s.appendLocked(speedSample{at: at, bytes: delta, seconds: elapsed.Seconds()})
}

// RecordDelta ingests bytesDelta bytes transferred over elapsed, ending at at.
// Non-positive deltas or intervals are ignored. A zero at uses the current time.
func (s *SpeedSampler) RecordDelta(bytesDelta int64, elapsed time.Duration, at time.Time) {
	if s == nil || bytesDelta <= 0 || elapsed <= 0 {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaultsLocked()
	s.appendLocked(speedSample{at: at, bytes: bytesDelta, seconds: elapsed.Seconds()})
}

// appendLocked adds a sample and enforces the sample-count bound.
func (s *SpeedSampler) appendLocked(sample speedSample) {
	s.samples = append(s.samples, sample)
	if over := len(s.samples) - s.maxSamples; over > 0 {
		s.samples = append(s.samples[:0], s.samples[over:]...)
	}
}

// BytesPerSecond returns the duration-weighted average rate over the samples
// that are still inside the sliding window, or 0 when nothing is left.
func (s *SpeedSampler) BytesPerSecond() float64 {
	if s == nil {
		return 0
	}

	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaultsLocked()

	cutoff := now.Add(-s.window)
	kept := s.samples[:0]
	var bytes int64
	var seconds float64
	for _, sample := range s.samples {
		if sample.at.Before(cutoff) {
			continue
		}
		kept = append(kept, sample)
		bytes += sample.bytes
		seconds += sample.seconds
	}
	s.samples = kept

	if seconds <= 0 {
		return 0
	}
	return float64(bytes) / seconds
}

// Reset clears every sample and the cumulative-counter baseline.
func (s *SpeedSampler) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.samples = nil
	s.lastTotal = 0
	s.lastAt = time.Time{}
	s.hasBaseline = false
}

// FormatNetworkSpeed formats a bytes-per-second rate for the stream info drawer
// (APTV Ch. 6.5). Non-positive, NaN and infinite inputs render as "0 B/s".
func FormatNetworkSpeed(bytesPerSecond float64) string {
	if math.IsNaN(bytesPerSecond) || math.IsInf(bytesPerSecond, 0) || bytesPerSecond <= 0 {
		return "0 B/s"
	}
	switch {
	case bytesPerSecond < 1024:
		return fmt.Sprintf("%d B/s", int64(bytesPerSecond))
	case bytesPerSecond < 1024*1024:
		return fmt.Sprintf("%.1f KB/s", bytesPerSecond/1024)
	default:
		return fmt.Sprintf("%.2f MB/s", bytesPerSecond/(1024*1024))
	}
}

// FormatVideoBitrate formats a video bitrate in bits per second (APTV Ch. 6.5).
// Non-positive, NaN and infinite inputs render as "--".
func FormatVideoBitrate(bitsPerSecond float64) string {
	if math.IsNaN(bitsPerSecond) || math.IsInf(bitsPerSecond, 0) || bitsPerSecond <= 0 {
		return "--"
	}
	switch {
	case bitsPerSecond < 1000:
		return fmt.Sprintf("%.0f bps", bitsPerSecond)
	case bitsPerSecond < 1_000_000:
		return fmt.Sprintf("%.0f Kbps", bitsPerSecond/1000)
	default:
		return fmt.Sprintf("%.2f Mbps", bitsPerSecond/1_000_000)
	}
}
