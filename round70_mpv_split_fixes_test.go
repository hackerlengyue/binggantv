package main

// Round 70 fixes for the Linux/Windows libmpv surface and the split-screen live
// watchdog (BUG-147, BUG-148).
//
// BUG-147's comparison is pinned through nativeAspectMatchesTile so the test
// runs on every platform this package builds for, including macOS where the
// libmpv surface itself is not compiled. BUG-148 drives splitSlot.
// livePlaybackStalled directly: it is plain state, no window or backend needed.

import (
	"math"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
)

// TestNativeAspectMatchesTileUsesTileBounds is the regression for BUG-147. The
// libmpv surface used to compare the decoded frame against the whole window
// (c.Size()) instead of the tile it paints. In a 16:9 split-screen window the
// mainSub tiles are ~4:3, so every tile looked like a macroblock-padded frame,
// Cover cropped 20-25% of the picture, and auto framing became a zoom.
func TestNativeAspectMatchesTileUsesTileBounds(t *testing.T) {
	tests := []struct {
		name             string
		tileW, tileH     float32
		frameW, frameH   int
		want             bool
		windowW, windowH float32 // the full window the buggy comparison used
		// distinguishesWindow marks the cases where the old c.Size()
		// comparison disagreed with the tile-bounds one, so a regression
		// cannot silently make Cover crop the picture again.
		distinguishesWindow bool
	}{
		{
			name: "16:9 frame in a 4:3 split tile is not padded",
			// 1280x720 window split into two mainSub tiles: the main tile is
			// about 2/3 wide, the two sub tiles about 1/3 wide each.
			tileW: 426, tileH: 320, frameW: 1920, frameH: 1080,
			windowW: 1280, windowH: 720,
			want:                false,
			distinguishesWindow: true,
		},
		{
			name:  "1080-line macroblock frame in a 16:9 tile is padded",
			tileW: 1280, tileH: 720, frameW: 1920, frameH: 1088,
			windowW: 1280, windowH: 720,
			want: true,
		},
		{
			name:  "540-line macroblock frame in a 16:9 tile is padded",
			tileW: 960, tileH: 540, frameW: 960, frameH: 544,
			windowW: 960, windowH: 540,
			want: true,
		},
		{
			name:  "full-window tile still matches exactly",
			tileW: 1920, tileH: 1080, frameW: 1920, frameH: 1080,
			windowW: 1920, windowH: 1080,
			want: true,
		},
		{
			name:  "letterbox tile never matches a 16:9 frame",
			tileW: 1280, tileH: 960, frameW: 1920, frameH: 1080,
			windowW: 1280, windowH: 960,
			want: false,
		},
		{
			name:  "4:3 source in a 4:3 tile matches",
			tileW: 640, tileH: 480, frameW: 1440, frameH: 1080,
			windowW: 640, windowH: 480,
			want: true,
		},
		{
			name:  "portrait source in a landscape tile never matches",
			tileW: 1280, tileH: 720, frameW: 720, frameH: 1280,
			windowW: 1280, windowH: 720,
			want: false,
		},
		{
			name: "three-tile grid: portrait tile inside a 16:9 window",
			// Same window as the split case above, but a 3-across grid makes
			// the tile portrait while the frame is 16:9: the window-size
			// comparison said "matches" and Cover cropped the sides.
			tileW: 426, tileH: 720, frameW: 1920, frameH: 1080,
			windowW: 1280, windowH: 720,
			want:                false,
			distinguishesWindow: true,
		},
		{
			name:  "portrait source in a portrait tile matches",
			tileW: 607, tileH: 1080, frameW: 1080, frameH: 1920,
			windowW: 1920, windowH: 1080,
			want: true,
		},
		{
			name:  "no decoded frame yet keeps contain",
			tileW: 1280, tileH: 720, frameW: 0, frameH: 0,
			windowW: 1280, windowH: 720,
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := nativeAspectMatchesTile(tc.tileW, tc.tileH, tc.frameW, tc.frameH)
			if got != tc.want {
				t.Fatalf("nativeAspectMatchesTile(tile %vx%v, frame %dx%d) = %v, want %v",
					tc.tileW, tc.tileH, tc.frameW, tc.frameH, got, tc.want)
			}
			// Guard the regression itself: the marked cases are the ones where
			// the old window-size comparison disagreed with the tile-bounds
			// one, so a revert cannot silently make Cover crop again.
			windowMatch := player.NativeFrameAspectMatchesCanvas(
				float64(tc.windowW), float64(tc.windowH), float64(tc.frameW), float64(tc.frameH))
			if tc.distinguishesWindow {
				// The old c.Size() comparison called this frame "padded", which
				// is exactly what switched the tile to Cover and cropped it.
				if !windowMatch {
					t.Fatalf("case no longer distinguishes tile bounds from window bounds")
				}
				if got {
					t.Fatalf("tile bounds must not match the frame in a split tile")
				}
				if fit := nativeAspectFit(0); fit == ui.Cover {
					t.Fatalf("auto framing must stay Contain when the tile does not match; nativeAspectFit(0) = %v", fit)
				}
			}
		})
	}
}

// TestSplitLiveStalledIgnoresNonFinitePositions is the regression for BUG-148 in
// the split window. A backend that reports NaN or an infinity as its position
// used to become the progress anchor, after which every comparison was false and
// the tile reported a stall on every poll once the timeout elapsed — reconnect
// loop until the tile gave up.
func TestSplitLiveStalledIgnoresNonFinitePositions(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	nonFinite := []struct {
		name  string
		value float64
	}{
		{name: "NaN", value: math.NaN()},
		{name: "+Inf", value: math.Inf(1)},
		{name: "-Inf", value: math.Inf(-1)},
		{name: "negative", value: -3},
	}
	for _, tc := range nonFinite {
		t.Run(tc.name, func(t *testing.T) {
			var slot splitSlot

			// The bad sample must not be latched as the anchor: the window
			// starts at 0 like any other fresh playback.
			if slot.livePlaybackStalled(t0, "playing", tc.value) {
				t.Fatalf("first %s sample reported a stall", tc.name)
			}
			if got := slot.liveProgress.positionSec; got != 0 {
				t.Fatalf("anchor after %s sample = %v, want 0", tc.name, got)
			}

			// Real progress a second later must be seen as progress, and the
			// watchdog must not fire just because the anchor was unusable.
			if slot.livePlaybackStalled(t0.Add(time.Second), "playing", 1.5) {
				t.Fatalf("forward progress after a %s sample reported a stall", tc.name)
			}
			if got := slot.liveProgress.positionSec; got != 1.5 {
				t.Fatalf("anchor after progress = %v, want 1.5", got)
			}

			// A later unusable sample falls back to the live anchor instead of
			// poisoning it, so the tile is not declared stalled before the
			// timeout it actually deserves.
			if slot.livePlaybackStalled(t0.Add(2*time.Second), "playing", tc.value) {
				t.Fatalf("a single later %s sample tripped the watchdog", tc.name)
			}
			if got := slot.liveProgress.positionSec; got != 1.5 {
				t.Fatalf("anchor after a later %s sample = %v, want the previous anchor 1.5", tc.name, got)
			}

			// The stream is genuinely frozen from here: the stall must still be
			// reported once the timeout passes, so sanitizing did not disable
			// the watchdog. Last real progress was at t0+1s.
			if slot.livePlaybackStalled(t0.Add(time.Second+11*time.Second), "playing", tc.value) {
				t.Fatalf("watchdog fired before nativeLiveStallTimeout with a %s sample", tc.name)
			}
			if !slot.livePlaybackStalled(t0.Add(time.Second+13*time.Second), "playing", tc.value) {
				t.Fatalf("frozen playback after a %s sample must still report a stall", tc.name)
			}
		})
	}
}

// TestSplitLiveStalledStillTracksNormalPlayback keeps the sanitizing fix honest:
// ordinary positions must behave exactly as before — advancing positions reset
// the window, a frozen one reports a stall, and a backward jump re-anchors
// without reporting one.
func TestSplitLiveStalledStillTracksNormalPlayback(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var slot splitSlot

	if slot.livePlaybackStalled(t0, "playing", 10.0) {
		t.Fatal("first sample must not report a stall")
	}
	if slot.livePlaybackStalled(t0.Add(5*time.Second), "playing", 14.0) {
		t.Fatal("forward progress must not report a stall")
	}
	if slot.livePlaybackStalled(t0.Add(11*time.Second), "playing", 14.0) {
		t.Fatal("stall must wait for nativeLiveStallTimeout since the last progress")
	}
	if !slot.livePlaybackStalled(t0.Add(5*time.Second+nativeLiveStallTimeout+time.Second), "playing", 14.0) {
		t.Fatal("a frozen position past the timeout must report a stall")
	}

	// A backward jump is a seek or a timestamp wrap: it re-anchors and starts a
	// fresh window instead of reporting a stall straight away.
	slot.liveProgress = splitLiveProgress{}
	slot.livePlaybackStalled(t0, "playing", 100.0)
	if slot.livePlaybackStalled(t0.Add(10*time.Second), "playing", 2.0) {
		t.Fatal("a backward jump must re-anchor, not report a stall")
	}
	if got := slot.liveProgress.positionSec; got != 2.0 {
		t.Fatalf("anchor after a backward jump = %v, want 2", got)
	}

	// A non-playing state clears the window entirely, as before.
	if slot.livePlaybackStalled(t0.Add(20*time.Second), "paused", 2.0) {
		t.Fatal("a paused tile never reports a playback stall")
	}
	if !slot.liveProgress.lastProgressAt.IsZero() {
		t.Fatal("a non-playing state must reset the progress window")
	}
}
