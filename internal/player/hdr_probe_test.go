package player

import "testing"

func TestClassifyDynamicRange(t *testing.T) {
	tests := []struct {
		name      string
		transfer  string
		primaries string
		profile   string
		bitDepth  int
		hasDV     bool
		want      DynamicRangeKind
	}{
		// SDR: empty metadata, SDR transfers, and bit depth without HDR signaling.
		{name: "empty metadata", want: DynamicRangeSDR},
		{name: "bt709 8-bit", transfer: "bt709", primaries: "bt709", profile: "Main", bitDepth: 8, want: DynamicRangeSDR},
		{name: "bt709 10-bit profile not hdr", transfer: "bt709", primaries: "bt709", profile: "Main 10", bitDepth: 10, want: DynamicRangeSDR},
		{name: "main10 alone not hdr", profile: "Main 10", bitDepth: 10, want: DynamicRangeSDR},
		{name: "ten bit alone not hdr", bitDepth: 10, want: DynamicRangeSDR},
		{name: "negative bit depth", bitDepth: -1, want: DynamicRangeSDR},
		{name: "bt2020 10-bit transfer is sdr", transfer: "bt2020-10", primaries: "bt2020", profile: "Main 10", bitDepth: 10, want: DynamicRangeSDR},
		{name: "bt2020 12-bit transfer is sdr", transfer: "bt2020-12", primaries: "bt2020", profile: "Main 10", bitDepth: 10, want: DynamicRangeSDR},
		{name: "smpte428 dci is sdr", transfer: "smpte428", primaries: "bt709", bitDepth: 12, want: DynamicRangeSDR},
		{name: "smpte170m is sdr", transfer: "smpte170m", primaries: "smpte170m", bitDepth: 8, want: DynamicRangeSDR},
		{name: "srgb is sdr", transfer: "iec61966-2-1", primaries: "bt709", bitDepth: 8, want: DynamicRangeSDR},
		{name: "gamma22 is sdr", transfer: "gamma22", primaries: "bt470bg", bitDepth: 8, want: DynamicRangeSDR},
		{name: "linear bt2020 stays sdr when explicit", transfer: "linear", primaries: "bt2020", profile: "Main 10", bitDepth: 12, want: DynamicRangeSDR},
		{name: "explicit sdr transfer with bt2020 primaries", transfer: "bt709", primaries: "bt2020", profile: "Main 10", bitDepth: 10, want: DynamicRangeSDR},
		{name: "bt2020 primaries 8-bit", primaries: "bt2020", profile: "Main", bitDepth: 8, want: DynamicRangeSDR},
		{name: "unknown transfer without bt2020", transfer: "unknown", primaries: "bt709", bitDepth: 10, want: DynamicRangeSDR},

		// HDR10: PQ / SMPTE ST 2084 transfer, or explicit HDR10 markers.
		{name: "smpte2084", transfer: "smpte2084", primaries: "bt2020", profile: "Main 10", bitDepth: 10, want: DynamicRangeHDR10},
		{name: "pq gamma", transfer: "pq", primaries: "bt2020", profile: "Main 10", bitDepth: 10, want: DynamicRangeHDR10},
		{name: "smpte st 2084 coremedia", transfer: "SMPTE ST 2084 (PQ)", primaries: "ITU_R_2020", bitDepth: 10, want: DynamicRangeHDR10},
		{name: "bt2100 pq", transfer: "ITU-R BT.2100 PQ", primaries: "bt2020", bitDepth: 10, want: DynamicRangeHDR10},
		{name: "pq without primaries", transfer: "pq", bitDepth: 10, want: DynamicRangeHDR10},
		{name: "hdr10 profile", profile: "HDR10", bitDepth: 10, want: DynamicRangeHDR10},
		{name: "hdr10 plus profile", profile: "HDR10+", bitDepth: 10, want: DynamicRangeHDR10},
		{name: "hdr10 profile with sdr transfer", transfer: "bt709", profile: "HDR10", bitDepth: 10, want: DynamicRangeHDR10},
		{name: "smpte2094 dynamic metadata", profile: "SMPTE ST 2094-40", bitDepth: 10, want: DynamicRangeHDR10},
		{name: "transfer beats hlg profile", transfer: "smpte2084", profile: "ARIB STD-B67", bitDepth: 10, want: DynamicRangeHDR10},

		// HLG: ARIB STD-B67 in transfer or profile.
		{name: "arib std b67", transfer: "arib-std-b67", primaries: "bt2020", profile: "Main 10", bitDepth: 10, want: DynamicRangeHLG},
		{name: "hlg gamma", transfer: "hlg", primaries: "bt2020", profile: "Main 10", bitDepth: 10, want: DynamicRangeHLG},
		{name: "coremedia hlg", transfer: "ITU_R_2100_HLG", primaries: "ITU_R_2020", bitDepth: 10, want: DynamicRangeHLG},
		{name: "arib underscore", transfer: "ARIB_STD_B67", bitDepth: 10, want: DynamicRangeHLG},
		{name: "hlg profile", profile: "HLG", bitDepth: 10, want: DynamicRangeHLG},
		{name: "hlg 8-bit", transfer: "hlg", bitDepth: 8, want: DynamicRangeHLG},

		// Dolby Vision: explicit flag or DV profile / codec tag.
		{name: "dv flag", bitDepth: 10, hasDV: true, want: DynamicRangeDolbyVision},
		{name: "dv flag wins over pq", transfer: "smpte2084", primaries: "bt2020", bitDepth: 10, hasDV: true, want: DynamicRangeDolbyVision},
		{name: "dvhe profile", profile: "dvhe.08.06", bitDepth: 10, want: DynamicRangeDolbyVision},
		{name: "dvh1 profile", profile: "dvh1.05.06", bitDepth: 10, want: DynamicRangeDolbyVision},
		{name: "dolby vision profile", profile: "Dolby Vision, Version 1.0, dvhe.08.06, BL+RPU", bitDepth: 10, want: DynamicRangeDolbyVision},
		{name: "dv profile wins over hlg transfer", transfer: "hlg", profile: "Dolby Vision", bitDepth: 10, want: DynamicRangeDolbyVision},
		{name: "dvav profile", profile: "dvav.09.04", bitDepth: 10, want: DynamicRangeDolbyVision},

		// Generic HDR: markers without a specific transfer function.
		{name: "generic hdr transfer", transfer: "hdr", bitDepth: 10, want: DynamicRangeHDR},
		{name: "bt2100 profile", profile: "BT.2100", bitDepth: 10, want: DynamicRangeHDR},
		{name: "bt2020 10-bit without transfer", primaries: "bt2020", profile: "Main 10", bitDepth: 10, want: DynamicRangeHDR},
		{name: "bt2020 12-bit unknown transfer", transfer: "unknown", primaries: "BT.2020", profile: "Main 10", bitDepth: 12, want: DynamicRangeHDR},
		{name: "rec2020 without transfer", primaries: "rec2020", bitDepth: 10, want: DynamicRangeHDR},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyDynamicRange(tt.transfer, tt.primaries, tt.profile, tt.bitDepth, tt.hasDV)
			if got != tt.want {
				t.Fatalf("ClassifyDynamicRange(%q, %q, %q, %d, %v) = %q, want %q",
					tt.transfer, tt.primaries, tt.profile, tt.bitDepth, tt.hasDV, got, tt.want)
			}
		})
	}
}

func TestFormatDynamicRangeBadge(t *testing.T) {
	tests := []struct {
		kind DynamicRangeKind
		want string
	}{
		{DynamicRangeSDR, "SDR"},
		{DynamicRangeHDR, "HDR"},
		{DynamicRangeHDR10, "HDR10"},
		{DynamicRangeHLG, "HLG"},
		{DynamicRangeDolbyVision, "Dolby Vision"},
		{"", ""},
		{DynamicRangeKind("unknown"), ""},
	}
	for _, tt := range tests {
		if got := FormatDynamicRangeBadge(tt.kind); got != tt.want {
			t.Fatalf("FormatDynamicRangeBadge(%q) = %q, want %q", tt.kind, got, tt.want)
		}
	}
}

func TestNormalizeCodecDisplay(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"   ", ""},

		// Video.
		{"h264 (Baseline)", "H.264"},
		{"H.264 / AVC", "H.264"},
		{"avc1.640028", "H.264"},
		{"AVC3", "H.264"},
		{"HEVC (Main 10)", "HEVC"},
		{"H.265", "HEVC"},
		{"hvc1.2.4.L120.90", "HEVC"},
		{"hev1.1.6.L93.B0", "HEVC"},
		{"dvhe.05.06", "HEVC"},
		{"av1", "AV1"},
		{"AV01.0.08M.08", "AV1"},
		{"vp9", "VP9"},
		{"vp09.00.10.08", "VP9"},
		{"vp8", "VP8"},
		{"mpeg2video", "MPEG-2"},
		{"MPEG-2 Video", "MPEG-2"},
		{"MPEG-4 AVC (Part 10)", "H.264"},
		{"MPEG-4 Part 2", "MPEG-4"},
		{"vc1", "VC-1"},
		{"prores", "ProRes"},

		// Audio.
		{"aac (LC)", "AAC"},
		{"mp4a.40.2", "AAC"},
		{"eac3", "DD+"},
		{"E-AC-3 (Dolby Digital Plus)", "DD+"},
		{"Dolby Digital Plus 5.1", "DD+"},
		{"ac3", "DD"},
		{"AC-3 (Dolby Digital)", "DD"},
		{"Dolby Digital 5.1", "DD"},
		{"Dolby TrueHD Atmos", "TrueHD"},
		{"opus", "Opus"},
		{"Opus (libopus)", "Opus"},
		{"flac", "FLAC"},
		{"alac", "ALAC"},
		{"vorbis", "Vorbis"},
		{"mp3float", "MP3"},
		{"mp2", "MP2"},
		{"pcm_s16le", "PCM"},
		{"truehd", "TrueHD"},
		{"DTS", "DTS"},
		{"DTS 5.1", "DTS"},
		{"DTS-HD MA", "DTS-HD"},
		{"dtsx", "DTS:X"},
		{"DTS:X", "DTS:X"},

		// Subtitle.
		{"subrip", "SRT"},
		{"webvtt", "WebVTT"},
		{"mov_text", "MOV Text"},

		// Unknown values pass through trimmed.
		{"x-custom (weird)", "x-custom (weird)"},
	}

	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			if got := NormalizeCodecDisplay(tt.raw); got != tt.want {
				t.Fatalf("NormalizeCodecDisplay(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestHDRProbeZeroAllocations(t *testing.T) {
	allocs := testing.AllocsPerRun(200, func() {
		_ = ClassifyDynamicRange("smpte2084", "bt2020", "Main 10", 10, false)
		_ = ClassifyDynamicRange("arib-std-b67", "bt2020", "Main 10", 10, false)
		_ = ClassifyDynamicRange("Dolby Vision, Version 1.0, dvhe.08.06", "bt2020", "Main 10", 10, false)
		_ = ClassifyDynamicRange("bt709", "bt709", "Main 10", 10, false)
		_ = FormatDynamicRangeBadge(DynamicRangeDolbyVision)
		_ = NormalizeCodecDisplay("HEVC (Main 10)")
		_ = NormalizeCodecDisplay("E-AC-3 (Dolby Digital Plus)")
		_ = NormalizeCodecDisplay("avc1.640028")
		_ = NormalizeCodecDisplay("x-custom (weird)")
	})
	if allocs != 0 {
		t.Fatalf("expected zero allocations, got %v per run", allocs)
	}
}
