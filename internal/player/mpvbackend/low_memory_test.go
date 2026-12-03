package mpvbackend

import (
	"testing"

	"binggantv/internal/player"
)

// TestRenderTargetForDisplay covers the dense split-grid budget and the tile aspect
// Fill needs to composite subtitles inside the cropped video.
func TestRenderTargetForDisplay(t *testing.T) {
	tests := []struct {
		name                       string
		videoW, videoH, aspectMode int
		displayW, displayH         int
		wantW, wantH               int
	}{
		{
			name:   "contain 1080p into a 3x3 tile renders at twice the DIP size",
			videoW: 1920, videoH: 1080, aspectMode: 0, displayW: 380, displayH: 214,
			wantW: 760, wantH: 428,
		},
		{
			name:   "16:9 override follows the same tile budget",
			videoW: 1920, videoH: 1080, aspectMode: 1, displayW: 380, displayH: 214,
			wantW: 760, wantH: 428,
		},
		{
			name:   "4:3 override keeps its forced aspect while downscaling",
			videoW: 1920, videoH: 1080, aspectMode: 3, displayW: 380, displayH: 214,
			wantW: 571, wantH: 428,
		},
		{
			name:   "fill matches a portrait tile at twice the DIP size",
			videoW: 1920, videoH: 1080, aspectMode: 2, displayW: 250, displayH: 400,
			wantW: 500, wantH: 800,
		},
		{
			name:   "fill floor preserves the tile aspect",
			videoW: 1920, videoH: 1080, aspectMode: 2, displayW: 100, displayH: 75,
			wantW: 320, wantH: 240,
		},
		{
			name:   "fill cap preserves the tile aspect",
			videoW: 640, videoH: 360, aspectMode: 2, displayW: 2000, displayH: 2000,
			wantW: 1080, wantH: 1080,
		},
		{
			name:   "fill without a tile size falls back to source aspect",
			videoW: 640, videoH: 360, aspectMode: 2,
			wantW: 640, wantH: 360,
		},
		{
			name:   "tiny tile floors at 320x180",
			videoW: 1920, videoH: 1080, aspectMode: 0, displayW: 100, displayH: 56,
			wantW: 320, wantH: 180,
		},
		{
			name:   "a source smaller than the tile budget is never upscaled",
			videoW: 640, videoH: 360, aspectMode: 0, displayW: 1000, displayH: 1000,
			wantW: 640, wantH: 360,
		},
		{
			name:   "4K source stays capped at the renderer maximum",
			videoW: 3840, videoH: 2160, aspectMode: 0, displayW: 4000, displayH: 3000,
			wantW: 1920, wantH: 1080,
		},
		{
			name:   "no display size keeps the source-aspect fallback",
			videoW: 1920, videoH: 1080, aspectMode: 0,
			wantW: 1920, wantH: 1080,
		},
		{
			name:   "no video size renders nothing",
			videoW: 0, videoH: 0, aspectMode: 0, displayW: 380, displayH: 214,
			wantW: 0, wantH: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotW, gotH := renderTargetForDisplay(tc.videoW, tc.videoH, tc.aspectMode, tc.displayW, tc.displayH)
			if gotW != tc.wantW || gotH != tc.wantH {
				t.Fatalf("renderTargetForDisplay(%d,%d,%d,%d,%d) = (%d,%d), want (%d,%d)",
					tc.videoW, tc.videoH, tc.aspectMode, tc.displayW, tc.displayH, gotW, gotH, tc.wantW, tc.wantH)
			}
		})
	}
}

// TestMediaOptionsLowMemoryProfile verifies the dense-grid budget is written on every open and
// reset on a normal open, so a warm surface does not keep a stale reduced cache.
func TestMediaOptionsLowMemoryProfile(t *testing.T) {
	low := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL:              "http://example.test/live.ts",
		LowMemoryProfile: true,
		QualityEnhance:   true,
		FrameInterp:      true,
	}))
	if got := low["demuxer-max-bytes"]; got != "16MiB" {
		t.Fatalf("low-memory demuxer-max-bytes = %q, want 16MiB", got)
	}
	if got := low["demuxer-max-back-bytes"]; got != "4MiB" {
		t.Fatalf("low-memory demuxer-max-back-bytes = %q, want 4MiB", got)
	}
	if got := low["vd-lavc-threads"]; got != "2" {
		t.Fatalf("low-memory vd-lavc-threads = %q, want 2", got)
	}
	if got := low["vf"]; got != "" {
		t.Fatalf("low-memory vf = %q, want no enhancement filter", got)
	}
	if got := low["interpolation"]; got != "no" {
		t.Fatalf("low-memory interpolation = %q, want no", got)
	}

	normal := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL:            "http://example.test/live.ts",
		QualityEnhance: true,
		FrameInterp:    true,
	}))
	if got := normal["demuxer-max-bytes"]; got != "64MiB" {
		t.Fatalf("normal demuxer-max-bytes = %q, want 64MiB", got)
	}
	if got := normal["demuxer-max-back-bytes"]; got != "16MiB" {
		t.Fatalf("normal demuxer-max-back-bytes = %q, want 16MiB", got)
	}
	if got := normal["vd-lavc-threads"]; got != "0" {
		t.Fatalf("normal vd-lavc-threads = %q, want 0 (auto)", got)
	}
	if got := normal["vf"]; got != qualityEnhanceFilter {
		t.Fatalf("normal vf = %q, want the enhancement filter", got)
	}
	if got := normal["interpolation"]; got != "yes" {
		t.Fatalf("normal interpolation = %q, want yes", got)
	}
}

// TestPlanNativeOpenRequestLowMemoryProfile verifies the shared planner forces enhancement
// filters off and carries the flag to the engine even if an app passed them enabled.
func TestPlanNativeOpenRequestLowMemoryProfile(t *testing.T) {
	req := player.PlanNativeOpenRequest(player.NativeOpenConfig{
		LowMemoryProfile: true,
		QualityEnhance:   true,
		FrameInterp:      true,
		MiniBufferSec:    5,
	})
	if !req.LowMemoryProfile {
		t.Fatal("LowMemoryProfile was not carried into the backend request")
	}
	if req.QualityEnhance || req.FrameInterp {
		t.Fatalf("low-memory plan kept enhancement: quality=%t interp=%t", req.QualityEnhance, req.FrameInterp)
	}
}
