package main

import (
	"math"
	"testing"
	"time"

	"binggantv/internal/player"
)

// telemetryCloseEnough compares throughput values with a tolerance far below
// any rate the HUD would distinguish.
func telemetryCloseEnough(got, want float64) bool {
	return math.Abs(got-want) <= 1
}

// TestPlayerTelemetryConstants pins the timing contract the HUD relies on.
func TestPlayerTelemetryConstants(t *testing.T) {
	if nativeSpeedSampleInterval != time.Second {
		t.Fatalf("nativeSpeedSampleInterval = %v, want 1s", nativeSpeedSampleInterval)
	}
	if nativeSpeedWindow != 10*time.Second {
		t.Fatalf("nativeSpeedWindow = %v, want 10s", nativeSpeedWindow)
	}
	if nativeSpeedStaleAfter != 12*time.Second {
		t.Fatalf("nativeSpeedStaleAfter = %v, want 12s", nativeSpeedStaleAfter)
	}
	if nativeLiveStallTimeout != 12*time.Second {
		t.Fatalf("nativeLiveStallTimeout = %v, want 12s", nativeLiveStallTimeout)
	}
}

// TestPlayerTelemetryBadges covers the compact HUD tag formatting.
func TestPlayerTelemetryBadges(t *testing.T) {
	engineCases := []struct {
		engine string
		hw     bool
		want   string
	}{
		{"ksplayer", true, "KSPlayer · 硬解"},
		{"KSPlayer", false, "KSPlayer · 软解"},
		{"  ksplayer  ", true, "KSPlayer · 硬解"},
		{"avplayer", true, "AVPlayer · 硬解"},
		{"AVPlayer", false, "AVPlayer · 软解"},
		{"mpv", true, "libmpv · 硬解"},
		{"libmpv", false, "libmpv · 软解"},
		{"vlc", true, "vlc · 硬解"},
		{"", true, ""},
		{"   ", false, ""},
	}
	for _, tc := range engineCases {
		if got := formatNativeEngineBadge(tc.engine, tc.hw); got != tc.want {
			t.Errorf("formatNativeEngineBadge(%q, %v) = %q, want %q", tc.engine, tc.hw, got, tc.want)
		}
	}

	frameCases := []struct {
		dropped int
		want    string
	}{
		{-5, ""},
		{0, ""},
		{1, "丢帧 1"},
		{42, "丢帧 42"},
		{1234, "丢帧 1234"},
	}
	for _, tc := range frameCases {
		if got := formatDroppedFramesBadge(tc.dropped); got != tc.want {
			t.Errorf("formatDroppedFramesBadge(%d) = %q, want %q", tc.dropped, got, tc.want)
		}
	}
}

// TestPlayerTelemetryBadgesDoNotAllocate guards the per-frame badge path for
// the states the HUD renders continuously.
func TestPlayerTelemetryBadgesDoNotAllocate(t *testing.T) {
	badge := func() { _ = formatNativeEngineBadge("ksplayer", true) }
	if allocs := testing.AllocsPerRun(100, badge); allocs != 0 {
		t.Fatalf("known-engine badge allocated %.3f times per call, want 0", allocs)
	}
	emptyFrames := func() { _ = formatDroppedFramesBadge(0) }
	if allocs := testing.AllocsPerRun(100, emptyFrames); allocs != 0 {
		t.Fatalf("hidden dropped-frame badge allocated %.3f times per call, want 0", allocs)
	}
}

// TestNativeSpeedTrackerUpdatesOncePerSecond verifies the HUD readout only
// moves on one-second ticks so it cannot jitter at 60 FPS.
func TestNativeSpeedTrackerUpdatesOncePerSecond(t *testing.T) {
	base := time.Now()
	var tr nativeSpeedTracker

	if got := tr.Sample(base, 1, 0); got != 0 {
		t.Fatalf("baseline sample = %v, want 0", got)
	}
	// Bytes move mid-second, but no tick has elapsed: the displayed value must
	// stay at the cached baseline.
	if got := tr.Sample(base.Add(500*time.Millisecond), 1, 512*1024); got != 0 {
		t.Fatalf("mid-second sample = %v, want cached 0", got)
	}
	if got := tr.Sample(base.Add(time.Second), 1, 512*1024); !telemetryCloseEnough(got, 512*1024) {
		t.Fatalf("first tick = %v, want 524288 B/s", got)
	}
	if got := tr.Sample(base.Add(1200*time.Millisecond), 1, 900*1024); got != 512*1024 {
		t.Fatalf("mid-second readout = %v, want cached 524288", got)
	}
	if got := tr.Sample(base.Add(2*time.Second), 1, 1024*1024); !telemetryCloseEnough(got, 512*1024) {
		t.Fatalf("second tick = %v, want 524288 B/s", got)
	}
}

// TestNativeSpeedTrackerResetsOnRequestAndCounterReset verifies stale history
// never survives a channel switch or a backend counter restart.
func TestNativeSpeedTrackerResetsOnRequestAndCounterReset(t *testing.T) {
	base := time.Now()
	var tr nativeSpeedTracker

	tr.Sample(base, 1, 1<<20)
	if got := tr.Sample(base.Add(time.Second), 1, 2<<20); !telemetryCloseEnough(got, 1<<20) {
		t.Fatalf("steady rate = %v, want 1048576", got)
	}

	// A new request id means a channel switch: nothing from the old stream may
	// leak into the new readout.
	if got := tr.Sample(base.Add(1500*time.Millisecond), 2, 100); got != 0 {
		t.Fatalf("post-switch sample = %v, want 0 while re-baselining", got)
	}
	if got := tr.Sample(base.Add(2500*time.Millisecond), 2, 100+(1<<20)); !telemetryCloseEnough(got, 1<<20) {
		t.Fatalf("post-switch tick = %v, want 1048576", got)
	}

	// A counter that moves backwards is a backend restart even when reqID is
	// unchanged.
	if got := tr.Sample(base.Add(2700*time.Millisecond), 2, 10); got != 0 {
		t.Fatalf("counter-reset sample = %v, want 0", got)
	}
	if got := tr.Sample(base.Add(3700*time.Millisecond), 2, 10+(1<<20)); !telemetryCloseEnough(got, 1<<20) {
		t.Fatalf("post-counter-reset tick = %v, want 1048576", got)
	}
}

// TestNativeSpeedTrackerDecaysWhenCounterStalls verifies a live stream that
// stops feeding bytes beyond nativeSpeedStaleAfter (12s) decays to zero and
// recovers immediately when bytes resume, while normal 6s HLS segment bursts
// never falsely drop to zero ("--").
func TestNativeSpeedTrackerDecaysWhenCounterStalls(t *testing.T) {
	base := time.Now()
	var tr nativeSpeedTracker

	tr.Sample(base, 1, 0)
	if got := tr.Sample(base.Add(time.Second), 1, 2<<20); !telemetryCloseEnough(got, 2<<20) {
		t.Fatalf("tick = %v, want 2097152", got)
	}
	// Simulate a 6s HLS segment plateau: the 10s sliding window must keep a
	// calm positive rate instead of dropping to "--".
	for sec := 2; sec <= 6; sec++ {
		if got := tr.Sample(base.Add(time.Duration(sec)*time.Second), 1, 2<<20); got <= 0 {
			t.Fatalf("%ds HLS plateau = %v, want positive sliding-window rate", sec, got)
		}
	}
	// Beyond 12 s without progress the readout must decay to exact 0.
	if got := tr.Sample(base.Add(14*time.Second), 1, 2<<20); got != 0 {
		t.Fatalf("14 s flat = %v, want 0", got)
	}
	if got := tr.Sample(base.Add(15*time.Second), 1, 2<<20); got != 0 {
		t.Fatalf("15 s flat = %v, want 0", got)
	}
	// Bytes resume after a genuine stall: the gap's bytes are NOT reported as
	// one second of throughput. The recovery tick re-baselines and returns 0;
	// the next tick measures the real steady rate.
	if got := tr.Sample(base.Add(16*time.Second), 1, 3<<20); got != 0 {
		t.Fatalf("resume sample = %v, want 0 on the re-baseline tick", got)
	}
	if got := tr.Sample(base.Add(17*time.Second), 1, 4<<20); !telemetryCloseEnough(got, 1<<20) {
		t.Fatalf("post-resume tick = %v, want 1048576", got)
	}
}

// TestNativeSpeedTrackerPauseResumeDoesNotSpike verifies a long pause followed
// by a single catch-up burst cannot fabricate a multi-MB/s readout for the
// following ten seconds (AUDIT-3 P2-6).
func TestNativeSpeedTrackerPauseResumeDoesNotSpike(t *testing.T) {
	base := time.Now()
	var tr nativeSpeedTracker

	// Steady 2 MB/s before the pause.
	tr.Sample(base, 1, 0)
	for sec := 1; sec <= 5; sec++ {
		if got := tr.Sample(base.Add(time.Duration(sec)*time.Second), 1, int64(sec)*2<<20); !telemetryCloseEnough(got, 2<<20) {
			t.Fatalf("pre-pause tick %ds = %v, want 2097152", sec, got)
		}
	}

	// Pause: the HUD polls a flat counter until the readout decays.
	pausedBytes := int64(5 * 2 << 20)
	if got := tr.Sample(base.Add(18*time.Second), 1, pausedBytes); got != 0 {
		t.Fatalf("paused readout = %v, want 0 after the stale timeout", got)
	}
	// Resume with one 5 MB burst: reported as 0 on the recovery tick, not 5 MB/s.
	if got := tr.Sample(base.Add(19*time.Second), 1, pausedBytes+5<<20); got != 0 {
		t.Fatalf("resume burst = %v, want 0 (would fabricate a %v spike)", got, float64(5<<20))
	}
	// Real steady throughput is measured from the new baseline.
	if got := tr.Sample(base.Add(20*time.Second), 1, pausedBytes+7<<20); !telemetryCloseEnough(got, 2<<20) {
		t.Fatalf("steady post-resume tick = %v, want 2097152", got)
	}
}

// TestNativeSpeedTrackerBurstyHLSSegmentsStayPositive simulates KSPlayer
// downloading a 1.8 MB 6-second HLS segment in 250ms and then sleeping for
// 5.75s while draining its buffer across multiple consecutive segments.
func TestNativeSpeedTrackerBurstyHLSSegmentsStayPositive(t *testing.T) {
	base := time.Now()
	var tr nativeSpeedTracker
	const segBytes = int64(1800 * 1024)
	var total int64

	tr.Sample(base, 42, 0)
	for tick := 1; tick <= 30; tick++ {
		if tick == 1 || (tick-1)%6 == 0 {
			total += segBytes
		}
		got := tr.Sample(base.Add(time.Duration(tick)*time.Second), 42, total)
		if got <= 0 {
			t.Fatalf("tick %ds during 6s-segment HLS playback dropped to %v, want positive steady speed", tick, got)
		}
	}
}

// TestNativeSpeedTrackerEdgeInputs covers zero timestamps and negative counters
// so a misbehaving backend cannot poison the tracker.
func TestNativeSpeedTrackerEdgeInputs(t *testing.T) {
	var tr nativeSpeedTracker
	if got := tr.Sample(time.Time{}, 3, -5); got != 0 {
		t.Fatalf("negative counter sample = %v, want 0", got)
	}
	// The zero-value timestamp path uses time.Now, which lands a few
	// microseconds after this capture; the tick therefore spans slightly more
	// than one second and the rate is a hair below 256 KiB/s. Allow 1% so the
	// assertion measures the path, not the scheduler.
	now := time.Now()
	if got := tr.Sample(now.Add(time.Second), 3, 256*1024); math.Abs(got-256*1024) > 2621 {
		t.Fatalf("tick after zero-time baseline = %v, want ~262144", got)
	}
}

// TestNativeSpeedTrackerHotPathAllocatesNothing guards the per-frame HUD path:
// steady-state sampling must not allocate.
func TestNativeSpeedTrackerHotPathAllocatesNothing(t *testing.T) {
	var tr nativeSpeedTracker
	base := time.Now()
	var bytes int64
	// Pre-warm the sampler's sample slice so capacity growth is not part of the
	// measured hot path.
	for i := 0; i < 32; i++ {
		base = base.Add(time.Second)
		bytes += 64 << 10
		tr.Sample(base, 9, bytes)
	}
	step := func() {
		base = base.Add(time.Second)
		bytes += 64 << 10
		_ = tr.Sample(base, 9, bytes)
	}
	if allocs := testing.AllocsPerRun(64, step); allocs != 0 {
		t.Fatalf("steady-state Sample allocated %.3f times per call, want 0", allocs)
	}
}

// TestNativeBitrateTrackerSeedHoldAndReset covers the probe seed, the
// rawBps <= 0 hold and the request-id reset.
func TestNativeBitrateTrackerSeedHoldAndReset(t *testing.T) {
	base := time.Now()
	var tr nativeBitrateTracker

	// No seed, no samples: nothing to show.
	if got := tr.Sample(1, 0, base); got != 0 {
		t.Fatalf("empty sample = %d, want 0", got)
	}
	// The probe estimate primes the display and survives missing samples.
	tr.Seed(1, 4_000_000)
	if got := tr.Sample(1, 0, base.Add(time.Second)); got != 4_000_000 {
		t.Fatalf("seeded hold = %d, want 4000000", got)
	}
	// A second seed never overwrites an existing display.
	tr.Seed(1, 9_000_000)
	if got := tr.Sample(1, 0, base.Add(2*time.Second)); got != 4_000_000 {
		t.Fatalf("second seed = %d, want the original 4000000", got)
	}
	// A new request id starts from zero; a positive sample shows immediately.
	if got := tr.Sample(2, 0, base.Add(3*time.Second)); got != 0 {
		t.Fatalf("post-switch empty = %d, want 0", got)
	}
	if got := tr.Sample(2, 1_500_000, base.Add(3*time.Second)); got != 1_500_000 {
		t.Fatalf("first sample after switch = %d, want 1500000", got)
	}
	tr.Reset()
	if got := tr.Sample(2, 0, base.Add(4*time.Second)); got != 0 {
		t.Fatalf("post-reset = %d, want 0", got)
	}
}

// TestNativeBitrateTrackerCadenceAndEMA verifies the display only moves on
// one-second ticks and moves a quarter of the way to the raw estimate.
func TestNativeBitrateTrackerCadenceAndEMA(t *testing.T) {
	base := time.Now()
	var tr nativeBitrateTracker

	if got := tr.Sample(1, 1_000_000, base); got != 1_000_000 {
		t.Fatalf("first sample = %d, want 1000000", got)
	}
	// Mid-second updates are absorbed but not displayed.
	if got := tr.Sample(1, 2_000_000, base.Add(500*time.Millisecond)); got != 1_000_000 {
		t.Fatalf("mid-second = %d, want cached 1000000", got)
	}
	// First tick: 1M + 0.25*(2M-1M) = 1.25M.
	if got := tr.Sample(1, 2_000_000, base.Add(time.Second)); got != 1_250_000 {
		t.Fatalf("first tick = %d, want 1250000", got)
	}
	// Second tick: 1.25M + 0.25*(2M-1.25M) = 1.4375M, rounded to 1.4375M.
	if got := tr.Sample(1, 2_000_000, base.Add(2*time.Second)); got != 1_437_500 {
		t.Fatalf("second tick = %d, want 1437500", got)
	}
}

// TestNativeBitrateTrackerSnapsAfterSustainedMismatch verifies a >3x jump must
// persist for two seconds before the display snaps, and that a broken streak
// restarts the confirmation window instead of snapping.
func TestNativeBitrateTrackerSnapsAfterSustainedMismatch(t *testing.T) {
	base := time.Now()
	var tr nativeBitrateTracker

	tr.Sample(1, 1_000_000, base)
	// 4x jump: held while the mismatch is confirmed.
	if got := tr.Sample(1, 4_000_000, base.Add(time.Second)); got != 1_000_000 {
		t.Fatalf("first mismatch tick = %d, want held 1000000", got)
	}
	// 1.9s of mismatch is not enough.
	if got := tr.Sample(1, 4_000_000, base.Add(2900*time.Millisecond)); got != 1_000_000 {
		t.Fatalf("1.9s mismatch = %d, want held 1000000", got)
	}
	// Two full seconds after the streak started: snap straight to the new rate.
	if got := tr.Sample(1, 4_000_000, base.Add(3*time.Second)); got != 4_000_000 {
		t.Fatalf("2s mismatch = %d, want snap 4000000", got)
	}
	// The snapped baseline then smooths normally again.
	if got := tr.Sample(1, 4_400_000, base.Add(4*time.Second)); got != 4_100_000 {
		t.Fatalf("post-snap EMA = %d, want 4100000", got)
	}

	// A mismatch interrupted before two seconds never snaps.
	var interrupted nativeBitrateTracker
	interrupted.Sample(1, 1_000_000, base)
	interrupted.Sample(1, 5_000_000, base.Add(time.Second))           // streak starts
	interrupted.Sample(1, 1_200_000, base.Add(1500*time.Millisecond)) // back in range, streak cleared
	if got := interrupted.Sample(1, 5_000_000, base.Add(2*time.Second)); got != 1_000_000 {
		t.Fatalf("restarted streak = %d, want held 1000000 not an early snap", got)
	}
	// Two seconds after the new streak starts (base+2s) it snaps.
	if got := interrupted.Sample(1, 5_000_000, base.Add(4*time.Second)); got != 5_000_000 {
		t.Fatalf("new streak snap = %d, want 5000000", got)
	}

	// Downward mismatch snaps the same way (raw < display/3).
	var down nativeBitrateTracker
	down.Sample(1, 6_000_000, base)
	down.Sample(1, 1_000_000, base.Add(time.Second))
	if got := down.Sample(1, 1_000_000, base.Add(2*time.Second)); got != 6_000_000 {
		t.Fatalf("1s downward mismatch = %d, want still 6000000", got)
	}
	if got := down.Sample(1, 1_000_000, base.Add(3*time.Second)); got != 1_000_000 {
		t.Fatalf("2s downward mismatch = %d, want snap 1000000", got)
	}
}

// TestNativeBitrateTrackerSeedStartsCadence verifies a seeded estimate is not
// blended by the very first live sample; the one-second cadence clock starts
// with that sample.
func TestNativeBitrateTrackerSeedStartsCadence(t *testing.T) {
	base := time.Now()
	var tr nativeBitrateTracker
	tr.Seed(1, 2_000_000)
	if got := tr.Sample(1, 2_800_000, base); got != 2_000_000 {
		t.Fatalf("first sample after seed = %d, want the seed 2000000", got)
	}
	if got := tr.Sample(1, 2_800_000, base.Add(time.Second)); got != 2_200_000 {
		t.Fatalf("seed cadence tick = %d, want 2200000", got)
	}
}

// TestMergeBackendMetrics verifies probed fields survive buffering snapshots and
// fresh telemetry wins once the backend reports it.
func TestMergeBackendMetrics(t *testing.T) {
	t.Run("nil inputs", func(t *testing.T) {
		if got := mergeBackendMetrics(nil, player.BackendSnapshot{}); got != nil {
			t.Fatalf("mergeBackendMetrics(nil, empty) = %+v, want nil", got)
		}
		if got := mergeBackendMetrics(nil, player.BackendSnapshot{BitrateBps: 1234}); got == nil || got.VideoBitrate != 1234 {
			t.Fatalf("mergeBackendMetrics(nil, bitrate) = %+v, want fresh metrics", got)
		}
	})

	t.Run("empty snapshot keeps existing untouched", func(t *testing.T) {
		existing := &player.StreamMetrics{Width: 1920, Height: 1080, VideoCodec: "h264"}
		got := mergeBackendMetrics(existing, player.BackendSnapshot{State: "buffering"})
		if got != existing {
			t.Fatalf("empty snapshot = %+v, want the existing pointer back", got)
		}
	})

	t.Run("buffering snapshot preserves probed fields", func(t *testing.T) {
		existing := &player.StreamMetrics{
			BytesRead:       8 << 20,
			BytesPerSec:     512 * 1024,
			Width:           1920,
			Height:          1080,
			FPS:             25,
			VideoBitrate:    4_000_000,
			VideoCodec:      "h264",
			DynamicRange:    "HDR10",
			AudioCodec:      "aac",
			AudioLayout:     "5.1",
			AudioChannels:   6,
			AudioSampleRate: 48_000,
			RelayMode:       "ksplayer",
			HardwareDecode:  true,
			AudioTracks:     []player.TrackItem{{Index: 0, Language: "zh", Codec: "aac"}},
			SubtitleTracks:  []player.TrackItem{{Index: 0, Language: "zh", Codec: "subrip"}},
		}
		snap := player.BackendSnapshot{
			State:        "buffering",
			ActiveEngine: "mpv",
			BitrateBps:   5_000_000,
			BytesRead:    9 << 20,
		}
		merged := mergeBackendMetrics(existing, snap)
		if merged == nil {
			t.Fatal("mergeBackendMetrics returned nil for a snapshot with telemetry")
		}
		if merged.Width != 1920 || merged.Height != 1080 {
			t.Fatalf("resolution = %dx%d, want the probed 1920x1080", merged.Width, merged.Height)
		}
		if merged.FPS != 25 {
			t.Fatalf("FPS = %v, want the probed 25", merged.FPS)
		}
		if merged.VideoCodec != "h264" || merged.AudioCodec != "aac" {
			t.Fatalf("codecs = %q/%q, want the probed h264/aac", merged.VideoCodec, merged.AudioCodec)
		}
		if merged.DynamicRange != "HDR10" {
			t.Fatalf("DynamicRange = %q, want the probed HDR10 (a buffer must not blank the HDR badge)", merged.DynamicRange)
		}
		if merged.AudioLayout != "5.1" || merged.AudioChannels != 6 || merged.AudioSampleRate != 48_000 {
			t.Fatalf("audio description = %q/%d/%d, want the probed 5.1/6/48000",
				merged.AudioLayout, merged.AudioChannels, merged.AudioSampleRate)
		}
		if len(merged.AudioTracks) != 1 || merged.AudioTracks[0].Codec != "aac" {
			t.Fatalf("AudioTracks = %+v, want the previously probed track", merged.AudioTracks)
		}
		if len(merged.SubtitleTracks) != 1 || merged.SubtitleTracks[0].Codec != "subrip" {
			t.Fatalf("SubtitleTracks = %+v, want the previously probed track", merged.SubtitleTracks)
		}
		if merged.BytesPerSec != 512*1024 {
			t.Fatalf("BytesPerSec = %v, want the cached 524288", merged.BytesPerSec)
		}
		if !merged.HardwareDecode {
			t.Fatal("HardwareDecode dropped during buffering, badge would flicker to 软解")
		}
		// Fresh live counters and engine win.
		if merged.BytesRead != 9<<20 {
			t.Fatalf("BytesRead = %d, want the fresh 9437184", merged.BytesRead)
		}
		if merged.VideoBitrate != 5_000_000 {
			t.Fatalf("VideoBitrate = %d, want the fresh 5000000", merged.VideoBitrate)
		}
		if merged.RelayMode != "mpv" {
			t.Fatalf("RelayMode = %q, want the fresh mpv", merged.RelayMode)
		}
		// The previous metrics value must not be mutated by the merge.
		if existing.VideoBitrate != 4_000_000 || existing.Width != 1920 || existing.BytesRead != 8<<20 {
			t.Fatalf("existing metrics mutated: %+v", existing)
		}
	})

	t.Run("fresh snapshot wins once playback is described", func(t *testing.T) {
		existing := &player.StreamMetrics{
			Width:          1280,
			Height:         720,
			FPS:            30,
			VideoCodec:     "h264",
			AudioCodec:     "aac",
			AudioLayout:    "stereo",
			AudioChannels:  2,
			VideoBitrate:   2_000_000,
			DynamicRange:   "HDR10",
			HardwareDecode: true,
			AudioTracks:    []player.TrackItem{{Index: 0, Codec: "aac"}},
			SubtitleTracks: []player.TrackItem{{Index: 0, Codec: "subrip"}},
		}
		snap := player.BackendSnapshot{
			State:           "playing",
			ActiveEngine:    "avplayer",
			Width:           3840,
			Height:          2160,
			FPS:             60,
			BitrateBps:      20_000_000,
			BytesRead:       50 << 20,
			VideoCodec:      "hevc",
			DynamicRange:    "HLG",
			AudioCodec:      "ac3",
			AudioLayout:     "5.1",
			AudioChannels:   6,
			AudioSampleRate: 48_000,
			HardwareDecode:  false,
			AudioTracks:     []player.BackendTrack{{ID: 1, Codec: "ac3"}},
			SubtitleTracks:  []player.BackendTrack{{ID: 2, Codec: "subrip"}},
		}
		merged := mergeBackendMetrics(existing, snap)
		if merged.Width != 3840 || merged.Height != 2160 || merged.FPS != 60 {
			t.Fatalf("video description = %dx%d@%v, want the fresh 3840x2160@60", merged.Width, merged.Height, merged.FPS)
		}
		if merged.VideoCodec != "hevc" || merged.AudioCodec != "ac3" {
			t.Fatalf("codecs = %q/%q, want the fresh hevc/ac3", merged.VideoCodec, merged.AudioCodec)
		}
		if merged.DynamicRange != "HLG" {
			t.Fatalf("DynamicRange = %q, want the fresh HLG", merged.DynamicRange)
		}
		if merged.AudioLayout != "5.1" || merged.AudioChannels != 6 || merged.AudioSampleRate != 48_000 {
			t.Fatalf("audio description = %q/%d/%d, want the fresh 5.1/6/48000",
				merged.AudioLayout, merged.AudioChannels, merged.AudioSampleRate)
		}
		if merged.VideoBitrate != 20_000_000 || merged.BytesRead != 50<<20 {
			t.Fatalf("counters = %d/%d, want the fresh 20000000/52428800", merged.VideoBitrate, merged.BytesRead)
		}
		if merged.HardwareDecode {
			t.Fatal("HardwareDecode = true, want the fresh snapshot's software decode to win")
		}
		if merged.RelayMode != "avplayer" {
			t.Fatalf("RelayMode = %q, want avplayer", merged.RelayMode)
		}
		if len(merged.AudioTracks) != 1 || merged.AudioTracks[0].Index != 1 || merged.AudioTracks[0].Codec != "ac3" {
			t.Fatalf("AudioTracks = %+v, want the fresh backend track", merged.AudioTracks)
		}
		if len(merged.SubtitleTracks) != 1 || merged.SubtitleTracks[0].Index != 2 {
			t.Fatalf("SubtitleTracks = %+v, want the fresh backend track", merged.SubtitleTracks)
		}
	})
}

// TestNativeLiveStallDetectorStallsAfterTimeout verifies the strict >12s
// threshold and the once-per-episode edge.
func TestNativeLiveStallDetectorStallsAfterTimeout(t *testing.T) {
	base := time.Now()
	var d nativeLiveStallDetector

	if d.Observe(base, 1, "playing", 10, 1000) {
		t.Fatal("baseline sample must not report a stall")
	}
	// Exactly at the timeout the detector must still hold its fire.
	if d.Observe(base.Add(nativeLiveStallTimeout), 1, "playing", 10, 1000) {
		t.Fatal("stall reported at exactly the timeout, want strictly greater")
	}
	if !d.Observe(base.Add(nativeLiveStallTimeout+time.Millisecond), 1, "playing", 10, 1000) {
		t.Fatal("stall not reported just past the timeout")
	}
	if !d.Stalled() {
		t.Fatal("Stalled() = false after a reported stall")
	}
	// The edge fires once; later frames keep the episode flagged but do not
	// re-report it.
	if d.Observe(base.Add(nativeLiveStallTimeout+2*time.Second), 1, "playing", 10, 1000) {
		t.Fatal("stall edge reported twice in one episode")
	}
	if !d.Stalled() {
		t.Fatal("Stalled() = false while the episode is still active")
	}
}

// TestNativeLiveStallDetectorRecoversAndRearms verifies recovery clears the
// episode and a later silent stretch must wait a full timeout again.
func TestNativeLiveStallDetectorRecoversAndRearms(t *testing.T) {
	base := time.Now()
	var d nativeLiveStallDetector

	d.Observe(base, 1, "playing", 0, 0)
	trigger := base.Add(nativeLiveStallTimeout + time.Second)
	if !d.Observe(trigger, 1, "playing", 0, 0) {
		t.Fatal("stall not reported after a flat stretch")
	}
	recoveredAt := trigger.Add(time.Second)
	if d.Observe(recoveredAt, 1, "playing", 0, 4096) {
		t.Fatal("resumed bytes reported as a stall")
	}
	if d.Stalled() {
		t.Fatal("Stalled() = true after byte progress resumed")
	}
	if d.Observe(recoveredAt.Add(nativeLiveStallTimeout), 1, "playing", 0, 4096) {
		t.Fatal("stall reported at exactly the timeout after recovery")
	}
	if !d.Observe(recoveredAt.Add(nativeLiveStallTimeout+time.Second), 1, "playing", 0, 4096) {
		t.Fatal("stall not reported after a fresh full timeout")
	}
}

// TestNativeLiveStallDetectorTracksPositionOrBytesProgress verifies either kind
// of forward progress keeps a live stream alive, and sub-epsilon jitter does not.
func TestNativeLiveStallDetectorTracksPositionOrBytesProgress(t *testing.T) {
	t.Run("position progress alone", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector
		for i := 0; i <= 30; i++ {
			if d.Observe(base.Add(time.Duration(i)*time.Second), 1, "playing", float64(i)*0.5, 1000) {
				t.Fatalf("position progress at %ds reported as a stall", i)
			}
		}
	})

	t.Run("byte progress alone", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector
		for i := 0; i <= 30; i++ {
			if d.Observe(base.Add(time.Duration(i)*time.Second), 1, "playing", 10, int64(1000+i*500)) {
				t.Fatalf("byte progress at %ds reported as a stall", i)
			}
		}
	})

	t.Run("sub-epsilon position jitter does not count", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector
		positions := [...]float64{10.00, 10.02, 10.04}
		for i := 0; i <= 12; i++ {
			pos := positions[i%len(positions)]
			if d.Observe(base.Add(time.Duration(i)*time.Second), 1, "playing", pos, 1000) {
				t.Fatalf("jitter at %ds reported as a stall too early", i)
			}
		}
		if !d.Observe(base.Add(13*time.Second), 1, "playing", positions[1], 1000) {
			t.Fatal("sub-epsilon jitter masked a true stall")
		}
	})
}

// TestNativeLiveStallDetectorBufferingRequiresPositionProgress verifies that
// HLS playlist-poll byte increments during "buffering" neither clear an active
// stall nor delay a pending one: while the backend reports buffering, only
// forward position movement counts as progress.
func TestNativeLiveStallDetectorBufferingRequiresPositionProgress(t *testing.T) {
	t.Run("buffering playlist bytes do not clear active stall or re-fire edge", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector

		d.Observe(base, 1, "playing", 42, 1000)
		d.Observe(base.Add(10*time.Second), 1, "buffering", 42, 1000)
		if !d.Observe(base.Add(12*time.Second+500*time.Millisecond), 1, "buffering", 42, 1000) {
			t.Fatal("stall not reported after a frozen playing+buffering stretch")
		}
		if !d.Stalled() {
			t.Fatal("Stalled() = false after the stall edge")
		}
		// A playlist poll bumps bytes while still buffering: the episode must
		// stay active and the edge must not report again.
		if d.Observe(base.Add(13*time.Second), 1, "buffering", 42, 1400) {
			t.Fatal("playlist byte progress during buffering re-fired the stall edge")
		}
		if !d.Stalled() {
			t.Fatal("playlist byte progress during buffering cleared the active stall")
		}
		if d.Observe(base.Add(23*time.Second), 1, "buffering", 42, 5000) {
			t.Fatal("repeated playlist byte progress re-fired the stall edge")
		}
		if !d.Stalled() {
			t.Fatal("repeated playlist byte progress cleared the active stall")
		}
	})

	t.Run("buffering playlist bytes do not delay pending stall", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector

		d.Observe(base, 1, "playing", 42, 1000)
		d.Observe(base.Add(10*time.Second), 1, "buffering", 42, 1000)
		// The poll at +11s must not restart the countdown that began at +0s.
		if d.Observe(base.Add(11*time.Second), 1, "buffering", 42, 1400) {
			t.Fatal("playlist byte progress during buffering reported a stall too early")
		}
		if d.Stalled() {
			t.Fatal("Stalled() = true before the timeout")
		}
		if !d.Observe(base.Add(12*time.Second+500*time.Millisecond), 1, "buffering", 42, 1800) {
			t.Fatal("playlist byte progress during buffering delayed the pending stall")
		}
		if !d.Stalled() {
			t.Fatal("Stalled() = false after the pending stall fired")
		}
	})

	t.Run("position progress during buffering clears the stall", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector

		d.Observe(base, 1, "buffering", 42, 1000)
		if !d.Observe(base.Add(nativeLiveStallTimeout+time.Second), 1, "buffering", 42, 1000) {
			t.Fatal("a buffer stuck without progress was not reported")
		}
		recoveredAt := base.Add(nativeLiveStallTimeout + 2*time.Second)
		if d.Observe(recoveredAt, 1, "buffering", 43, 1400) {
			t.Fatal("position progress during buffering reported a stall")
		}
		if d.Stalled() {
			t.Fatal("Stalled() = true after position progress during buffering")
		}
		// Recovery starts a fresh window: no edge at exactly the timeout.
		if d.Observe(recoveredAt.Add(nativeLiveStallTimeout), 1, "buffering", 43, 1400) {
			t.Fatal("stall reported at exactly the timeout after buffering recovery")
		}
		if !d.Observe(recoveredAt.Add(nativeLiveStallTimeout+time.Second), 1, "buffering", 43, 1400) {
			t.Fatal("stall not reported after a fresh full timeout post-recovery")
		}
	})

	t.Run("playing byte progress after buffering still clears", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector

		d.Observe(base, 1, "buffering", 42, 1000)
		if !d.Observe(base.Add(nativeLiveStallTimeout+time.Second), 1, "buffering", 42, 1000) {
			t.Fatal("a buffer stuck without progress was not reported")
		}
		if d.Observe(base.Add(nativeLiveStallTimeout+2*time.Second), 1, "playing", 42, 1500) {
			t.Fatal("byte progress in playing after buffering reported a stall")
		}
		if d.Stalled() {
			t.Fatal("Stalled() = true after byte progress resumed in playing")
		}
	})
}

// TestNativeLiveStallDetectorStateGating verifies only playing/buffering states
// can stall, and pausing re-arms the countdown.
func TestNativeLiveStallDetectorStateGating(t *testing.T) {
	t.Run("non-playing states never stall", func(t *testing.T) {
		for _, state := range []string{"idle", "loading", "ready", "paused", "ended", "failed", "PAUSED", ""} {
			var d nativeLiveStallDetector
			base := time.Now()
			for i := 0; i <= 20; i++ {
				if d.Observe(base.Add(time.Duration(i)*time.Second), 1, state, 5, 1000) {
					t.Fatalf("state %q reported a stall at %ds", state, i)
				}
			}
			if d.Stalled() {
				t.Fatalf("state %q left the detector stalled", state)
			}
		}
	})

	t.Run("buffering counts as live", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector
		d.Observe(base, 1, "buffering", 5, 1000)
		if !d.Observe(base.Add(nativeLiveStallTimeout+time.Second), 1, "buffering", 5, 1000) {
			t.Fatal("a buffer stuck without progress for the full timeout was not reported")
		}
	})

	t.Run("playing state is case-insensitive", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector
		d.Observe(base, 1, "PLAYING", 5, 1000)
		if !d.Observe(base.Add(nativeLiveStallTimeout+time.Second), 1, "PLAYING", 5, 1000) {
			t.Fatal("uppercase PLAYING was not treated as a live state")
		}
	})

	t.Run("pause re-arms the countdown", func(t *testing.T) {
		base := time.Now()
		var d nativeLiveStallDetector
		for i := 0; i <= 11; i++ {
			if d.Observe(base.Add(time.Duration(i)*time.Second), 1, "playing", 5, 1000) {
				t.Fatalf("flat playing at %ds reported a stall", i)
			}
		}
		if d.Observe(base.Add(12*time.Second), 1, "paused", 5, 1000) {
			t.Fatal("paused state reported a stall")
		}
		resumedAt := base.Add(12 * time.Second)
		if d.Observe(resumedAt.Add(11*time.Second), 1, "playing", 5, 1000) {
			t.Fatal("stall reported before a full timeout after pause")
		}
		if !d.Observe(resumedAt.Add(nativeLiveStallTimeout+time.Millisecond), 1, "playing", 5, 1000) {
			t.Fatal("stall not reported after a full timeout post-pause")
		}
	})
}

// TestNativeLiveStallDetectorChannelSwitchRearms verifies a new request id
// starts from a clean clock even when the stale position/byte values repeat.
func TestNativeLiveStallDetectorChannelSwitchRearms(t *testing.T) {
	base := time.Now()
	var d nativeLiveStallDetector

	d.Observe(base, 1, "playing", 5, 1000)
	d.Observe(base.Add(11*time.Second), 1, "playing", 5, 1000)
	if d.Stalled() {
		t.Fatal("detector stalled before the timeout")
	}

	// Channel switch at +12s with identical position/bytes.
	if d.Observe(base.Add(12*time.Second), 2, "playing", 5, 1000) {
		t.Fatal("channel switch reported as a stall")
	}
	rearmedAt := base.Add(12 * time.Second)
	if d.Observe(rearmedAt.Add(nativeLiveStallTimeout), 2, "playing", 5, 1000) {
		t.Fatal("stall reported at exactly the timeout after a channel switch")
	}
	if !d.Observe(rearmedAt.Add(nativeLiveStallTimeout+time.Second), 2, "playing", 5, 1000) {
		t.Fatal("stall not reported after the new channel stayed flat")
	}
}

// TestNativeLiveStallDetectorCounterResetRearms verifies a backend byte-counter
// restart starts a fresh progress window.
func TestNativeLiveStallDetectorCounterResetRearms(t *testing.T) {
	base := time.Now()
	var d nativeLiveStallDetector

	d.Observe(base, 1, "playing", 5, 10_000)
	d.Observe(base.Add(11*time.Second), 1, "playing", 5, 10_000)
	if d.Observe(base.Add(12*time.Second), 1, "playing", 5, 0) {
		t.Fatal("counter reset reported as a stall")
	}
	rearmedAt := base.Add(12 * time.Second)
	if d.Observe(rearmedAt.Add(nativeLiveStallTimeout), 1, "playing", 5, 0) {
		t.Fatal("stall reported at exactly the timeout after a counter reset")
	}
	if !d.Observe(rearmedAt.Add(nativeLiveStallTimeout+time.Second), 1, "playing", 5, 0) {
		t.Fatal("stall not reported after the post-reset window stayed flat")
	}
}

// TestNativeLiveStallDetectorReset verifies Reset clears an active episode and
// forces a fresh baseline.
func TestNativeLiveStallDetectorReset(t *testing.T) {
	base := time.Now()
	var d nativeLiveStallDetector

	d.Observe(base, 1, "playing", 5, 1000)
	if !d.Observe(base.Add(nativeLiveStallTimeout+time.Second), 1, "playing", 5, 1000) {
		t.Fatal("stall not reported")
	}
	d.Reset()
	if d.Stalled() {
		t.Fatal("Stalled() = true after Reset")
	}
	if d.Observe(base.Add(14*time.Second), 1, "playing", 5, 1000) {
		t.Fatal("post-reset baseline reported a stall")
	}
	if d.Observe(base.Add(14*time.Second+nativeLiveStallTimeout), 1, "playing", 5, 1000) {
		t.Fatal("stall reported at exactly the timeout after Reset")
	}
	if !d.Observe(base.Add(14*time.Second+nativeLiveStallTimeout+time.Second), 1, "playing", 5, 1000) {
		t.Fatal("stall not reported after a full post-reset timeout")
	}
}

// TestNativeLiveStallDetectorObserveSnapshot verifies the snapshot convenience
// wrapper feeds state, position, and bytes through unchanged.
func TestNativeLiveStallDetectorObserveSnapshot(t *testing.T) {
	base := time.Now()
	var d nativeLiveStallDetector
	snap := player.BackendSnapshot{State: "playing", PositionSec: 12.5, BytesRead: 4096}

	if d.ObserveSnapshot(base, 7, snap) {
		t.Fatal("baseline snapshot reported a stall")
	}
	if d.ObserveSnapshot(base.Add(nativeLiveStallTimeout), 7, snap) {
		t.Fatal("snapshot at exactly the timeout reported a stall")
	}
	if !d.ObserveSnapshot(base.Add(nativeLiveStallTimeout+time.Second), 7, snap) {
		t.Fatal("stalled snapshot was not reported")
	}
}

// TestNativeLiveStallDetectorHotPathAllocatesNothing guards the per-frame stall
// check against allocations.
func TestNativeLiveStallDetectorHotPathAllocatesNothing(t *testing.T) {
	var d nativeLiveStallDetector
	base := time.Now()
	pos := 0.0
	bytes := int64(0)
	i := 0
	step := func() {
		i++
		pos++
		bytes += 4096
		_ = d.Observe(base.Add(time.Duration(i)*time.Second), 1, "playing", pos, bytes)
	}
	if allocs := testing.AllocsPerRun(64, step); allocs != 0 {
		t.Fatalf("steady-state Observe allocated %.3f times per call, want 0", allocs)
	}
}

func TestNativeLiveStallDetectorProlongedBufferingWithPlaylistBytes(t *testing.T) {
	base := time.Now()
	var d nativeLiveStallDetector

	// Even if HLS playlist polling keeps incrementing bytesRead every second,
	// staying stuck in "buffering" past nativeLiveStallTimeout without position
	// advancing must report a stall.
	for i := 0; i <= 12; i++ {
		if d.Observe(base.Add(time.Duration(i)*time.Second), 1, "buffering", 42, int64(1000+i*400)) {
			t.Fatalf("prolonged buffering reported too early at %ds", i)
		}
	}
	if !d.Observe(base.Add(13*time.Second), 1, "buffering", 42, 6600) {
		t.Fatal("prolonged buffering masked by HLS playlist bytes did not report a stall")
	}
	// Returning to "playing" clears the buffering timer cleanly.
	if d.Observe(base.Add(14*time.Second), 1, "playing", 43, 20000) {
		t.Fatal("resumed playing should clear stall")
	}
	if d.Stalled() {
		t.Fatal("expected Stalled()=false after playback resumed")
	}
}
