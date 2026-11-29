package netx

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The Channel Info drawer shows one network-speed reading per second (APTV
// Ch. 6.5). These tests pin the SpeedSampler properties that readout depends
// on for both ingestion styles: cumulative counters from the native players
// (RecordTotal) and measured intervals from the relay path (RecordDelta).

const (
	speedKiB = 1024
	speedMiB = 1024 * speedKiB
)

// speedEvent is one cumulative counter observation on a simulated timeline.
type speedEvent struct {
	offset time.Duration
	total  int64
}

// speedTimeline replays cumulative counter observations into a fresh sampler
// so a test can read the displayed rate at any simulated instant. Timestamps
// are anchored to the real clock because BytesPerSecond expires samples
// against time.Now.
type speedTimeline struct {
	events []speedEvent
}

func (tl *speedTimeline) observe(offset time.Duration, total int64) {
	tl.events = append(tl.events, speedEvent{offset: offset, total: total})
}

// read reports the rate displayed at readAt.
func (tl *speedTimeline) read(window time.Duration, maxSamples int, readAt time.Duration) float64 {
	s := NewSpeedSampler(window, maxSamples)
	origin := time.Now().Add(-10*time.Millisecond - readAt)
	for _, e := range tl.events {
		if e.offset <= readAt {
			s.RecordTotal(e.total, origin.Add(e.offset))
		}
	}
	return s.BytesPerSecond()
}

// assertSpeed fails unless got is a finite rate within a tight relative
// tolerance of want.
func assertSpeed(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.IsNaN(got) || math.IsInf(got, 0) {
		t.Fatalf("%s = %v, want the finite rate %v", label, got, want)
	}
	if math.Abs(got-want) > 1e-6*want+1e-9 {
		t.Fatalf("%s = %v B/s, want %v B/s", label, got, want)
	}
}

// TestSpeedSamplerFirstReadingIsBaselineNotSpike covers a native player that
// joins a stream mid-flight: the first cumulative counter reading only
// establishes the baseline, so the drawer must not flash a huge spike.
func TestSpeedSamplerFirstReadingIsBaselineNotSpike(t *testing.T) {
	s := NewSpeedSampler(time.Minute, 16)
	at := time.Now()
	s.RecordTotal(1<<40, at)
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("first reading = %v B/s, want 0 before any interval is measured", got)
	}
	if len(s.samples) != 0 {
		t.Fatalf("first reading stored %d samples, want the baseline only", len(s.samples))
	}

	// The first measured interval starts at the baseline and may only count the
	// bytes observed after it.
	s.RecordTotal((1<<40)+speedMiB/4, at.Add(250*time.Millisecond))
	assertSpeed(t, "first measured interval", s.BytesPerSecond(), speedMiB)
}

// TestSpeedSamplerSubSecondDuplicatesDoNotSpike covers a player stats callback
// that fires twice inside one poll interval (40 ms and 50 ms apart here). The
// duplicate reading must contribute nothing, and the tiny dt must not be turned
// into a multi-megabyte-per-second spike.
func TestSpeedSamplerSubSecondDuplicatesDoNotSpike(t *testing.T) {
	s := NewSpeedSampler(time.Minute, 16)
	base := time.Now()
	s.RecordTotal(0, base)
	s.RecordTotal(1000, base.Add(40*time.Millisecond))
	s.RecordTotal(1000, base.Add(45*time.Millisecond)) // duplicate counter reading
	s.RecordTotal(2000, base.Add(50*time.Millisecond))

	// 2000 bytes over 50 ms, not 2000 bytes "in 5 ms".
	assertSpeed(t, "sub-second readout", s.BytesPerSecond(), 40000)
	for i, sample := range s.samples {
		if math.IsNaN(sample.seconds) || sample.seconds <= 0 {
			t.Fatalf("sample %d covers %v s, want a positive interval", i, sample.seconds)
		}
	}
}

// TestSpeedSamplerSteadyStreamDisplayIsCalm covers a continuous FLV/TS stream
// whose cumulative counter advances every 250 ms: each one-second readout is
// the same number, and polling the same samples 60 times inside one second
// does not make the value wiggle.
func TestSpeedSamplerSteadyStreamDisplayIsCalm(t *testing.T) {
	const poll = 250 * time.Millisecond

	var tl speedTimeline
	tl.observe(0, 0)
	for i := 1; i <= 80; i++ { // 20 s of stream at 1 MiB/s
		tl.observe(time.Duration(i)*poll, int64(i)*(speedMiB/4))
	}
	for sec := 5; sec <= 20; sec++ {
		at := time.Duration(sec) * time.Second
		assertSpeed(t, "1 Hz readout at "+at.String(), tl.read(5*time.Second, 32, at), speedMiB)
	}

	// A UI polling at 60 FPS must see one stable value between observations.
	live := NewSpeedSampler(5*time.Second, 32)
	base := time.Now().Add(-2 * time.Second)
	for i := 0; i <= 8; i++ {
		live.RecordTotal(int64(i)*(speedMiB/4), base.Add(time.Duration(i)*poll))
	}
	first := live.BytesPerSecond()
	assertSpeed(t, "live readout", first, speedMiB)
	for i := 0; i < 60; i++ {
		if got := live.BytesPerSecond(); got != first {
			t.Fatalf("60 FPS poll %d = %v B/s, want the stable %v B/s", i, got, first)
		}
	}
}

// TestSpeedSamplerHLSBurstsDoNotLeakIntoReadout covers the bursty case: a 2 MiB
// segment lands inside a single 250 ms poll, an 8 MiB/s instantaneous sample.
// The one-second readout must stay near the 1 MiB/s average, never at the
// burst rate.
func TestSpeedSamplerHLSBurstsDoNotLeakIntoReadout(t *testing.T) {
	const (
		poll    = 250 * time.Millisecond
		segment = 2 * speedMiB
	)

	var tl speedTimeline
	var total int64
	tl.observe(0, 0)
	for i := 1; i <= 40; i++ { // 10 s, one segment every 2 s
		if i%8 == 0 {
			total += segment
		}
		tl.observe(time.Duration(i)*poll, total)
	}

	for sec := 5; sec <= 10; sec++ {
		at := time.Duration(sec) * time.Second
		got := tl.read(5*time.Second, 32, at)
		if got < 0.75*speedMiB || got > 1.25*speedMiB {
			t.Fatalf("bursty readout at %v = %v B/s, want within [0.75, 1.25] MiB/s", at, got)
		}
	}
}

// TestSpeedSamplerRecordDeltaSegmentBurstsAreSmooth covers a relay that books
// one measurement per finished HLS segment: each 2 MiB sample covers its own
// 2 s interval, so the readout stays at the average instead of the burst rate.
func TestSpeedSamplerRecordDeltaSegmentBurstsAreSmooth(t *testing.T) {
	s := NewSpeedSampler(time.Minute, 16)
	base := time.Now().Add(-10 * time.Second)
	for i := 0; i < 5; i++ {
		s.RecordDelta(2*speedMiB, 2*time.Second, base.Add(time.Duration(i)*2*time.Second))
	}
	assertSpeed(t, "segment burst readout", s.BytesPerSecond(), speedMiB)
}

// TestSpeedSamplerTotalAndDeltaAgree keeps the two ingestion styles in sync:
// the same traffic measured through cumulative totals and through explicit
// deltas must produce the same readout.
func TestSpeedSamplerTotalAndDeltaAgree(t *testing.T) {
	base := time.Now().Add(-4 * time.Second)
	total := NewSpeedSampler(time.Minute, 16)
	delta := NewSpeedSampler(time.Minute, 16)
	var cumulative int64
	total.RecordTotal(0, base)
	for i := 1; i <= 4; i++ {
		at := base.Add(time.Duration(i) * time.Second)
		cumulative += speedMiB
		total.RecordTotal(cumulative, at)
		delta.RecordDelta(speedMiB, time.Second, at)
	}
	assertSpeed(t, "RecordTotal", total.BytesPerSecond(), speedMiB)
	assertSpeed(t, "RecordDelta", delta.BytesPerSecond(), speedMiB)
}

// TestSpeedSamplerCounterResetIsNotBlended covers a channel switch: the new
// stream's counter restarts near zero, and the previous channel's throughput
// must not leak into the new readout.
func TestSpeedSamplerCounterResetIsNotBlended(t *testing.T) {
	s := NewSpeedSampler(5*time.Second, 32)
	base := time.Now().Add(-4 * time.Second)
	s.RecordTotal(0, base)
	s.RecordTotal(4*speedMiB, base.Add(2*time.Second)) // old channel: 2 MiB/s
	assertSpeed(t, "old channel", s.BytesPerSecond(), 2*speedMiB)

	// Channel switch: the counter restarts at zero while old samples are still
	// inside the window.
	s.RecordTotal(0, base.Add(3*time.Second))
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("readout right after the switch = %v B/s, want 0", got)
	}
	if len(s.samples) != 0 {
		t.Fatalf("switch left %d stale samples, want 0", len(s.samples))
	}

	s.RecordTotal(speedMiB, base.Add(4*time.Second)) // new channel: 1 MiB/s
	assertSpeed(t, "new channel", s.BytesPerSecond(), speedMiB)
}

// TestSpeedSamplerLongGapStartsFresh covers a player that stops reporting
// while paused and resumes later: an interval longer than the sliding window
// must not be charged against the new stream and drag the readout toward zero.
func TestSpeedSamplerLongGapStartsFresh(t *testing.T) {
	s := NewSpeedSampler(5*time.Second, 32)
	base := time.Now().Add(-4 * time.Second)
	s.RecordTotal(0, base)
	s.RecordTotal(2*speedMiB, base.Add(2*time.Second)) // 1 MiB/s, 2 s ago
	assertSpeed(t, "before pause", s.BytesPerSecond(), speedMiB)

	// Reporting resumes 7 s after the last observation (longer than the window)
	// with an unchanged counter. The stale rate must be dropped, not diluted
	// into a 7 s denominator that keeps showing a wrong value.
	resume := base.Add(9 * time.Second)
	s.RecordTotal(2*speedMiB, resume)
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("readout at resume = %v B/s, want 0 until a fresh interval is measured", got)
	}
	if len(s.samples) != 0 {
		t.Fatalf("resume kept %d stale samples, want 0", len(s.samples))
	}

	// The resumed stream is measured from the fresh baseline only.
	s.RecordTotal(2*speedMiB+speedMiB/4, resume.Add(250*time.Millisecond))
	assertSpeed(t, "after resume", s.BytesPerSecond(), speedMiB)
}

// TestSpeedSamplerStallDecaysSmoothlyToZero covers a frozen counter: the
// player keeps reporting the same BytesRead while the stream buffers, and the
// readout must fall monotonically to exactly zero instead of freezing at the
// last speed or going negative.
func TestSpeedSamplerStallDecaysSmoothlyToZero(t *testing.T) {
	const poll = 250 * time.Millisecond

	var tl speedTimeline
	var total int64
	tl.observe(0, 0)
	for i := 1; i <= 12; i++ { // 3 s of traffic at 1 MiB/s
		total += speedMiB / 4
		tl.observe(time.Duration(i)*poll, total)
	}
	for i := 13; i <= 36; i++ { // 6 s with the counter frozen
		tl.observe(time.Duration(i)*poll, total)
	}

	prev := math.Inf(1)
	for sec := 4; sec <= 10; sec++ {
		at := time.Duration(sec) * time.Second
		got := tl.read(5*time.Second, 32, at)
		if got < 0 || math.IsNaN(got) || math.IsInf(got, 0) {
			t.Fatalf("readout at %v during the stall = %v", at, got)
		}
		if got > prev+1e-9 {
			t.Fatalf("readout rose during the stall: %v at %v after %v", got, at, prev)
		}
		prev = got
	}
	if got := tl.read(5*time.Second, 32, 9*time.Second); got != 0 {
		t.Fatalf("readout 6 s into the stall = %v B/s, want exactly 0", got)
	}
}

// TestSpeedSamplerNilReceiverIsSafe pins that a zero or nil sampler never
// panics when a player window has not attached one yet.
func TestSpeedSamplerNilReceiverIsSafe(t *testing.T) {
	var s *SpeedSampler
	s.RecordTotal(1, time.Now())
	s.RecordDelta(1, time.Second, time.Now())
	s.Reset()
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("nil sampler = %v B/s, want 0", got)
	}
}

// TestSpeedSamplerConcurrentRecordReadReset drives the native-player and
// relay usage patterns together under the race detector: several counter
// writers, several display readers, and channel switches via Reset.
func TestSpeedSamplerConcurrentRecordReadReset(t *testing.T) {
	s := NewSpeedSampler(time.Second, 32)
	var total atomic.Int64
	var wg sync.WaitGroup

	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				s.RecordTotal(total.Add(512), time.Now())
			}
		}()
	}
	for r := 0; r < 3; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				got := s.BytesPerSecond()
				if math.IsNaN(got) || math.IsInf(got, 0) || got < 0 {
					t.Errorf("concurrent BytesPerSecond() = %v, want a finite non-negative rate", got)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			s.Reset()
		}
	}()
	wg.Wait()

	if got := s.BytesPerSecond(); math.IsNaN(got) || math.IsInf(got, 0) || got < 0 {
		t.Fatalf("final BytesPerSecond() = %v, want a finite non-negative rate", got)
	}
}
