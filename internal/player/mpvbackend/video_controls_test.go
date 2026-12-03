package mpvbackend

import (
	"math"
	"testing"

	"binggantv/internal/player"
)

func optionValue(t *testing.T, opts []option, name string) (string, bool) {
	t.Helper()
	for _, opt := range opts {
		if opt.Name == name {
			return opt.Value, true
		}
	}
	return "", false
}

func mustOption(t *testing.T, opts []option, name string) string {
	t.Helper()
	v, ok := optionValue(t, opts, name)
	if !ok {
		t.Fatalf("option %q missing from plan %v", name, opts)
	}
	return v
}

func TestBaseOptionsAllowTwoHundredPercentVolume(t *testing.T) {
	if got := mustOption(t, baseOptions(), "volume-max"); got != "200" {
		t.Fatalf("volume-max = %q, want 200", got)
	}
}

func TestVolumePercentSupportsBoost(t *testing.T) {
	tests := []struct {
		in   float64
		want float64
	}{
		{0, 0},
		{0.5, 50},
		{1, 100},
		{1.45, 145},
		{2, 200},
		{2.5, 200},
		{-1, 0},
		{math.NaN(), 100},
		{math.Inf(1), 100},
	}
	for _, tc := range tests {
		if got := volumePercent(tc.in); got != tc.want {
			t.Fatalf("volumePercent(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestMediaOptionsVideoTransformAndColor(t *testing.T) {
	req := player.BackendOpenRequest{
		URL: "http://example.test/live.ts",
		VideoTransform: player.VideoTransform{
			RotateDeg: 90,
			FlipH:     true,
			Zoom:      2,
		},
		VideoColor: player.VideoColor{Brightness: 25, Contrast: -40, Saturation: 60},
		LoopFile:   true,
		ABLoopA:    12,
		ABLoopB:    34.5,
	}
	opts := mediaOptions(req)
	if got := mustOption(t, opts, "video-rotate"); got != "90" {
		t.Fatalf("video-rotate = %q, want 90", got)
	}
	if got := mustOption(t, opts, "video-zoom"); got != "1.0000" {
		t.Fatalf("video-zoom = %q, want log2(2) = 1.0000", got)
	}
	if got := mustOption(t, opts, "brightness"); got != "25" {
		t.Fatalf("brightness = %q", got)
	}
	if got := mustOption(t, opts, "contrast"); got != "-40" {
		t.Fatalf("contrast = %q", got)
	}
	if got := mustOption(t, opts, "saturation"); got != "60" {
		t.Fatalf("saturation = %q", got)
	}
	if got := mustOption(t, opts, "loop-file"); got != "inf" {
		t.Fatalf("loop-file = %q, want inf", got)
	}
	if got := mustOption(t, opts, "ab-loop-a"); got != "12.000" {
		t.Fatalf("ab-loop-a = %q", got)
	}
	if got := mustOption(t, opts, "ab-loop-b"); got != "34.500" {
		t.Fatalf("ab-loop-b = %q", got)
	}
	if got := mustOption(t, opts, "vf"); got != "hflip" {
		t.Fatalf("vf = %q, want hflip", got)
	}
}

func TestMediaOptionsResetNeutralControls(t *testing.T) {
	opts := mediaOptions(player.BackendOpenRequest{URL: "http://example.test/live.ts"})
	for name, want := range map[string]string{
		"video-rotate": "0",
		"video-zoom":   "0.0000",
		"brightness":   "0",
		"contrast":     "0",
		"saturation":   "0",
		"loop-file":    "no",
		"ab-loop-a":    "no",
		"ab-loop-b":    "no",
	} {
		if got := mustOption(t, opts, name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestVideoFilterChainOrder(t *testing.T) {
	req := player.BackendOpenRequest{
		AutoDeinterlace:       true,
		DeinterlaceDoubleRate: true,
		QualityEnhance:        true,
		VideoTransform:        player.VideoTransform{FlipH: true, FlipV: true},
	}
	const want = "yadif=mode=send_field:deint=interlaced,unsharp=5:5:0.6:3:3:0.3,hflip,vflip"
	if got := videoFilterChain(req); got != want {
		t.Fatalf("videoFilterChain() = %q, want %q", got, want)
	}
	if got := videoFilterChain(player.BackendOpenRequest{}); got != "" {
		t.Fatalf("neutral videoFilterChain() = %q, want empty", got)
	}
}

func TestVideoZoomAndRotationValues(t *testing.T) {
	tests := []struct {
		zoom float64
		want string
	}{
		{0, "0.0000"},
		{0.1, "-1.0000"}, // clamped to 0.5
		{0.5, "-1.0000"},
		{1, "0.0000"},
		{1.5, "0.5850"},
		{3, "1.5850"},
		{9, "1.5850"}, // clamped to 3
	}
	for _, tc := range tests {
		if got := videoZoomValue(player.VideoTransform{Zoom: tc.zoom}); got != tc.want {
			t.Fatalf("videoZoomValue(%v) = %q, want %q", tc.zoom, got, tc.want)
		}
	}
	if got := videoRotateValue(player.VideoTransform{RotateDeg: -90}); got != "270" {
		t.Fatalf("videoRotateValue(-90) = %q, want 270", got)
	}
	if got := loopFileValue(false); got != "no" {
		t.Fatalf("loopFileValue(false) = %q", got)
	}
	if got := abLoopPropertyValue(-1); got != "no" {
		t.Fatalf("abLoopPropertyValue(-1) = %q, want no", got)
	}
	if got := abLoopPropertyValue(math.NaN()); got != "no" {
		t.Fatalf("abLoopPropertyValue(NaN) = %q, want no", got)
	}
}
