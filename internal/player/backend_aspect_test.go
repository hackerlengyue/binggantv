package player

import "testing"

func TestNativeFrameAspectMatchesCanvas(t *testing.T) {
	tests := []struct {
		name                         string
		canvasW, canvasH, frameW, fH float64
		want                         bool
	}{
		{"exact 16:9 canvas and frame", 1920, 1080, 1920, 1080, true},
		{"1920x1088 macroblock padding", 1920, 1080, 1920, 1088, true},
		{"960x544 macroblock padding", 1600, 900, 960, 544, true},
		{"1080p frame on a 4K canvas", 3840, 2160, 1920, 1080, true},
		{"720x576 anamorphic SD is 4:3, not 16:9", 1920, 1080, 720, 576, false},
		{"1024x576 anamorphic display size matches", 1920, 1080, 1024, 576, true},
		{"4:3 frame on a 16:9 canvas", 1920, 1080, 640, 480, false},
		{"a 2.25% difference is inside the tolerance", 2000, 1000, 1955, 1000, true},
		{"a 3% difference is outside the tolerance", 2000, 1000, 1940, 1000, false},
		{"zero canvas", 0, 1080, 1920, 1080, false},
		{"zero frame", 1920, 1080, 0, 1080, false},
		{"negative frame", 1920, 1080, -1920, 1080, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NativeFrameAspectMatchesCanvas(tc.canvasW, tc.canvasH, tc.frameW, tc.fH); got != tc.want {
				t.Fatalf("NativeFrameAspectMatchesCanvas(%v,%v,%v,%v) = %t, want %t",
					tc.canvasW, tc.canvasH, tc.frameW, tc.fH, got, tc.want)
			}
		})
	}
}

func TestBackendSnapshotToStreamMetricsCarriesDynamicRange(t *testing.T) {
	snap := BackendSnapshot{
		Width:        3840,
		Height:       2160,
		VideoCodec:   "hevc",
		DynamicRange: string(DynamicRangeHDR10),
	}
	got := snap.ToStreamMetrics()
	if got == nil {
		t.Fatal("ToStreamMetrics() = nil, want metrics")
	}
	if got.DynamicRange != string(DynamicRangeHDR10) {
		t.Fatalf("DynamicRange = %q, want %q", got.DynamicRange, DynamicRangeHDR10)
	}
}
