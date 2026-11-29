package player

import "testing"

func TestParseStreamMetricsDynamicRange(t *testing.T) {
	tests := []struct {
		name          string
		raw           string
		wantRange     string
		wantBitDepth  int
		wantTransfer  string
		wantPrimaries string
	}{
		{
			name:          "SDR 8-bit H.264",
			raw:           `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"profile":"High","pix_fmt":"yuv420p","color_transfer":"bt709","color_primaries":"bt709"}]}`,
			wantRange:     string(DynamicRangeSDR),
			wantBitDepth:  8,
			wantTransfer:  "bt709",
			wantPrimaries: "bt709",
		},
		{
			name:          "HDR10 HEVC 10-bit",
			raw:           `{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","width":3840,"height":2160,"profile":"Main 10","pix_fmt":"yuv420p10le","color_transfer":"smpte2084","color_primaries":"bt2020"}]}`,
			wantRange:     string(DynamicRangeHDR10),
			wantBitDepth:  10,
			wantTransfer:  "smpte2084",
			wantPrimaries: "bt2020",
		},
		{
			name:          "HLG from the pixel format fallback",
			raw:           `{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","width":1920,"height":1080,"pix_fmt":"yuv420p10le","color_transfer":"arib-std-b67","color_primaries":"bt2020"}]}`,
			wantRange:     string(DynamicRangeHLG),
			wantBitDepth:  10,
			wantTransfer:  "arib-std-b67",
			wantPrimaries: "bt2020",
		},
		{
			name:          "Dolby Vision profile marker",
			raw:           `{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","width":3840,"height":2160,"profile":"Dolby Vision, dvhe.08.06","pix_fmt":"yuv420p10le","color_transfer":"smpte2084","color_primaries":"bt2020"}]}`,
			wantRange:     string(DynamicRangeDolbyVision),
			wantBitDepth:  10,
			wantTransfer:  "smpte2084",
			wantPrimaries: "bt2020",
		},
		{
			name:          "bits_per_raw_sample wins over the pixel format",
			raw:           `{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","width":1920,"height":1080,"pix_fmt":"yuv420p","bits_per_raw_sample":"10","color_transfer":"smpte2084","color_primaries":"bt2020"}]}`,
			wantRange:     string(DynamicRangeHDR10),
			wantBitDepth:  10,
			wantTransfer:  "smpte2084",
			wantPrimaries: "bt2020",
		},
		{
			name:         "missing color metadata still reports SDR",
			raw:          `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1280,"height":720,"pix_fmt":"yuv420p"}]}`,
			wantRange:    string(DynamicRangeSDR),
			wantBitDepth: 8,
		},
		{
			name:          "p010 is 10-bit",
			raw:           `{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","width":1920,"height":1080,"pix_fmt":"p010le","color_transfer":"smpte2084","color_primaries":"bt2020"}]}`,
			wantRange:     string(DynamicRangeHDR10),
			wantBitDepth:  10,
			wantTransfer:  "smpte2084",
			wantPrimaries: "bt2020",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := parseStreamMetrics([]byte(tc.raw))
			if m.DynamicRange != tc.wantRange {
				t.Fatalf("DynamicRange = %q, want %q", m.DynamicRange, tc.wantRange)
			}
			if m.ImageBitDepth != tc.wantBitDepth {
				t.Fatalf("ImageBitDepth = %d, want %d", m.ImageBitDepth, tc.wantBitDepth)
			}
			if m.ColorTransfer != tc.wantTransfer {
				t.Fatalf("ColorTransfer = %q, want %q", m.ColorTransfer, tc.wantTransfer)
			}
			if m.ColorPrimaries != tc.wantPrimaries {
				t.Fatalf("ColorPrimaries = %q, want %q", m.ColorPrimaries, tc.wantPrimaries)
			}
		})
	}
}

func TestPixelFormatBitDepth(t *testing.T) {
	tests := []struct {
		pixFmt string
		want   int
	}{
		{"", 0},
		{"yuv420p", 8},
		{"nv12", 8}, // must not read as 12-bit
		{"nv21", 8},
		{"yuv420p10le", 10},
		{"yuv422p10le", 10},
		{"p010le", 10},
		{"p210le", 10},
		{"x2rgb10le", 10},
		{"yuv420p12le", 12},
		{"p012le", 12},
		{"yuv420p16le", 16},
		{"p016le", 16},
		{"gray10le", 10},
		{"yuv420p9le", 9},
		{"YUV420P10LE", 10},
	}
	for _, tc := range tests {
		if got := pixelFormatBitDepth(tc.pixFmt); got != tc.want {
			t.Errorf("pixelFormatBitDepth(%q) = %d, want %d", tc.pixFmt, got, tc.want)
		}
	}
}

func TestFFprobeImageBitDepth(t *testing.T) {
	tests := []struct {
		name   string
		pixFmt string
		bits   string
		want   int
	}{
		{"raw sample wins", "yuv420p", "10", 10},
		{"raw sample trimmed", "yuv420p10le", " 10 ", 10},
		{"raw sample zero falls back", "yuv420p10le", "0", 10},
		{"garbage raw sample falls back", "yuv420p12le", "ten", 12},
		{"out-of-range raw sample falls back", "p010le", "64", 10},
		{"both missing", "", "", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ffprobeImageBitDepth(tc.pixFmt, tc.bits); got != tc.want {
				t.Fatalf("ffprobeImageBitDepth(%q, %q) = %d, want %d", tc.pixFmt, tc.bits, got, tc.want)
			}
		})
	}
}
