package player

import "strings"

// DynamicRangeKind is the display classification of a video stream's dynamic
// range. The string values match the labels APTV shows in its player HUD and
// Channel Info drawer.
type DynamicRangeKind string

const (
	DynamicRangeSDR         DynamicRangeKind = "SDR"
	DynamicRangeHDR10       DynamicRangeKind = "HDR10"
	DynamicRangeHLG         DynamicRangeKind = "HLG"
	DynamicRangeDolbyVision DynamicRangeKind = "Dolby Vision"
	DynamicRangeHDR         DynamicRangeKind = "HDR"
)

// ClassifyDynamicRange maps the color metadata reported by FFmpeg/FFprobe,
// AVFoundation (CoreMedia) or libmpv to a display bucket.
//
// Inputs are case-insensitive and may be empty. colorTransfer accepts FFmpeg
// values ("smpte2084", "arib-std-b67", "bt2020-10", ...), CoreMedia constants
// ("SMPTE_ST_2084_PQ", "ITU_R_2100_HLG") and libmpv gamma names ("pq", "hlg").
// profile is the codec profile ("Main 10", "Dolby Vision, ... dvhe.08.06"), and
// bitDepth is the decoded bit depth (8, 10, 12).
//
// Priority: Dolby Vision, then the transfer function (HLG or PQ/HDR10), then
// profile markers, then generic HDR markers. A 10/12-bit BT.2020 stream with
// no transfer function is reported as generic HDR rather than SDR; bit depth
// alone (for example HEVC "Main 10") never promotes an SDR stream to HDR.
func ClassifyDynamicRange(colorTransfer, colorPrimaries, profile string, bitDepth int, hasDolbyVision bool) DynamicRangeKind {
	if hasDolbyVision ||
		containsDolbyVision(colorTransfer) ||
		containsDolbyVision(colorPrimaries) ||
		containsDolbyVision(profile) {
		return DynamicRangeDolbyVision
	}

	transfer := strings.TrimSpace(colorTransfer)
	sdrProfile := strings.TrimSpace(profile)

	switch {
	case containsHLG(transfer):
		return DynamicRangeHLG
	case containsPQ(transfer), containsHDR10(transfer):
		return DynamicRangeHDR10
	case containsHLG(sdrProfile):
		return DynamicRangeHLG
	case containsHDR10(sdrProfile), containsPQ(sdrProfile):
		return DynamicRangeHDR10
	case containsGenericHDR(transfer), containsGenericHDR(sdrProfile), containsGenericHDR(colorPrimaries):
		return DynamicRangeHDR
	case bitDepth > 8 && containsBT2020(colorPrimaries) && isUnspecifiedTransfer(transfer):
		// BT.2020 primaries at 10/12-bit are the container for HDR10/HLG, but
		// the transfer function is missing (common for short probes).
		return DynamicRangeHDR
	default:
		return DynamicRangeSDR
	}
}

// FormatDynamicRangeBadge returns the display label for a classified dynamic
// range. Unknown and empty kinds return an empty label so callers can hide the
// badge instead of showing a misleading value.
func FormatDynamicRangeBadge(kind DynamicRangeKind) string {
	switch kind {
	case DynamicRangeSDR, DynamicRangeHDR, DynamicRangeHDR10, DynamicRangeHLG, DynamicRangeDolbyVision:
		return string(kind)
	default:
		return ""
	}
}

// NormalizeCodecDisplay turns the verbose codec strings emitted by player
// engines and FFprobe into the compact labels used by the HUD. It accepts
// qualifiers ("h264 (Baseline)", "HEVC / Main 10", "E-AC-3 (Dolby Digital
// Plus)") and ISO-BMFF sample entries ("avc1.640028", "hvc1.2.4.L120.90",
// "mp4a.40.2", "av01.0.08M.08") and never allocates for recognized codecs.
func NormalizeCodecDisplay(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	// Multi-word spellings lose their meaning when only the first token is
	// inspected, so match them before tokenizing.
	switch {
	case hasPrefixFoldASCII(trimmed, "mpeg-4 avc"), hasPrefixFoldASCII(trimmed, "mpeg4 avc"):
		return "H.264"
	case hasPrefixFoldASCII(trimmed, "dolby digital plus"), hasPrefixFoldASCII(trimmed, "dolby digital+"):
		return "DD+"
	case hasPrefixFoldASCII(trimmed, "dolby digital"):
		return "DD"
	case hasPrefixFoldASCII(trimmed, "dolby truehd"):
		return "TrueHD"
	case hasPrefixFoldASCII(trimmed, "dts:x"), hasPrefixFoldASCII(trimmed, "dts-x"), hasPrefixFoldASCII(trimmed, "dtsx"):
		return "DTS:X"
	case hasPrefixFoldASCII(trimmed, "dts-hd"), hasPrefixFoldASCII(trimmed, "dtshd"):
		return "DTS-HD"
	case hasPrefixFoldASCII(trimmed, "dts"):
		return "DTS"
	}

	const tokenLimit = 48
	var buf [tokenLimit]byte
	token := buf[:0]
loop:
	for i := 0; i < len(trimmed); i++ {
		switch trimmed[i] {
		case ' ', '\t', '(', '/', ',', ';', ':', '[', ']':
			break loop
		}
		if len(token) == len(buf) {
			break
		}
		token = append(token, foldASCII(trimmed[i]))
	}

	switch {
	case codecTokenIs(token, "h264"), codecTokenIs(token, "h.264"), codecTokenIs(token, "avc"),
		codecTokenIs(token, "x264"), codecTokenFourCC(token, "avc1"), codecTokenFourCC(token, "avc3"),
		codecTokenFourCC(token, "dvav"), codecTokenFourCC(token, "dva1"):
		return "H.264"
	case codecTokenIs(token, "hevc"), codecTokenIs(token, "h265"), codecTokenIs(token, "h.265"),
		codecTokenIs(token, "x265"), codecTokenFourCC(token, "hvc1"), codecTokenFourCC(token, "hev1"),
		codecTokenFourCC(token, "hev2"), codecTokenFourCC(token, "dvhe"), codecTokenFourCC(token, "dvh1"):
		return "HEVC"
	case codecTokenIs(token, "h266"), codecTokenIs(token, "h.266"), codecTokenIs(token, "vvc"):
		return "H.266"
	case codecTokenIs(token, "av1"), codecTokenFourCC(token, "av01"):
		return "AV1"
	case codecTokenIs(token, "vp9"), codecTokenFourCC(token, "vp09"):
		return "VP9"
	case codecTokenIs(token, "vp8"), codecTokenFourCC(token, "vp08"):
		return "VP8"
	case codecTokenIs(token, "mpeg2video"), codecTokenIs(token, "mpeg2"), codecTokenIs(token, "mpeg-2"):
		return "MPEG-2"
	case codecTokenIs(token, "mpeg4"), codecTokenIs(token, "mpeg-4"):
		return "MPEG-4"
	case codecTokenIs(token, "vc1"), codecTokenIs(token, "vc-1"):
		return "VC-1"
	case codecTokenIs(token, "mjpeg"):
		return "MJPEG"
	case codecTokenIs(token, "prores"):
		return "ProRes"
	case codecTokenIs(token, "dnxhd"):
		return "DNxHD"
	case codecTokenIs(token, "theora"):
		return "Theora"
	case codecTokenIs(token, "wmv1"), codecTokenIs(token, "wmv2"), codecTokenIs(token, "wmv3"):
		return "WMV"
	case codecTokenIs(token, "aac"), codecTokenFourCC(token, "mp4a"):
		return "AAC"
	case codecTokenIs(token, "eac3"), codecTokenIs(token, "ec-3"), codecTokenIs(token, "ec3"),
		codecTokenIs(token, "e-ac-3"), codecTokenIs(token, "eac-3"):
		return "DD+"
	case codecTokenIs(token, "ac3"), codecTokenIs(token, "ac-3"):
		return "DD"
	case codecTokenIs(token, "ac4"), codecTokenIs(token, "ac-4"):
		return "AC-4"
	case codecTokenIs(token, "opus"):
		return "Opus"
	case codecTokenIs(token, "vorbis"):
		return "Vorbis"
	case codecTokenIs(token, "flac"):
		return "FLAC"
	case codecTokenIs(token, "alac"):
		return "ALAC"
	case codecTokenHasPrefix(token, "mp3"):
		return "MP3"
	case codecTokenIs(token, "mp2"):
		return "MP2"
	case codecTokenIs(token, "mp1"):
		return "MP1"
	case codecTokenIs(token, "truehd"), codecTokenIs(token, "mlp"):
		return "TrueHD"
	case codecTokenIs(token, "dtsx"):
		return "DTS:X"
	case codecTokenIs(token, "dts-hd"), codecTokenIs(token, "dtshd"), codecTokenIs(token, "dtsh"):
		return "DTS-HD"
	case codecTokenHasPrefix(token, "dts"):
		return "DTS"
	case codecTokenHasPrefix(token, "pcm"), codecTokenIs(token, "s16le"), codecTokenIs(token, "s24le"),
		codecTokenIs(token, "s32le"), codecTokenIs(token, "f32le"), codecTokenIs(token, "f64le"):
		return "PCM"
	case codecTokenHasPrefix(token, "adpcm"):
		return "ADPCM"
	case codecTokenIs(token, "subrip"), codecTokenIs(token, "srt"):
		return "SRT"
	case codecTokenIs(token, "ass"), codecTokenIs(token, "ssa"):
		return "ASS"
	case codecTokenIs(token, "webvtt"), codecTokenIs(token, "vtt"):
		return "WebVTT"
	case codecTokenIs(token, "mov_text"), codecTokenIs(token, "tx3g"):
		return "MOV Text"
	case codecTokenIs(token, "hdmv_pgs_subtitle"), codecTokenIs(token, "pgs"):
		return "PGS"
	case codecTokenIs(token, "dvd_subtitle"), codecTokenIs(token, "dvdsub"):
		return "DVD Sub"
	default:
		return trimmed
	}
}

func containsDolbyVision(s string) bool {
	return containsFoldASCII(s, "dolby") ||
		containsFoldASCII(s, "dovi") ||
		containsFoldASCII(s, "dvhe") ||
		containsFoldASCII(s, "dvh1") ||
		containsFoldASCII(s, "dvav") ||
		containsFoldASCII(s, "dva1") ||
		containsFoldASCII(s, "dv profile") ||
		containsFoldASCII(s, "dv_profile")
}

func containsHLG(s string) bool {
	return containsFoldASCII(s, "hlg") ||
		containsFoldASCII(s, "arib") ||
		containsFoldASCII(s, "std-b67") ||
		containsFoldASCII(s, "std_b67")
}

func containsPQ(s string) bool {
	return containsFoldASCII(s, "2084") ||
		containsFoldASCII(s, "pq") ||
		containsFoldASCII(s, "perceptual quantizer")
}

func containsHDR10(s string) bool {
	return containsFoldASCII(s, "hdr10") ||
		containsFoldASCII(s, "hdr 10") ||
		containsFoldASCII(s, "hdr10plus") ||
		containsFoldASCII(s, "2094")
}

func containsGenericHDR(s string) bool {
	return containsFoldASCII(s, "hdr") ||
		containsFoldASCII(s, "bt2100") ||
		containsFoldASCII(s, "bt.2100") ||
		containsFoldASCII(s, "rec2100") ||
		containsFoldASCII(s, "rec.2100")
}

func containsBT2020(s string) bool {
	return containsFoldASCII(s, "bt2020") ||
		containsFoldASCII(s, "bt.2020") ||
		containsFoldASCII(s, "rec2020") ||
		containsFoldASCII(s, "rec.2020") ||
		containsFoldASCII(s, "bt2100") ||
		containsFoldASCII(s, "bt.2100")
}

func isUnspecifiedTransfer(transfer string) bool {
	return equalFoldASCII(transfer, "") ||
		equalFoldASCII(transfer, "unknown") ||
		equalFoldASCII(transfer, "unspecified") ||
		equalFoldASCII(transfer, "none") ||
		equalFoldASCII(transfer, "auto") ||
		equalFoldASCII(transfer, "reserved") ||
		equalFoldASCII(transfer, "default")
}

// foldASCII lowercases one ASCII byte and leaves every other byte untouched.
func foldASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// containsFoldASCII reports whether s contains sub, ignoring ASCII case. sub
// must contain only lowercase ASCII characters; the scan never allocates.
func containsFoldASCII(s, sub string) bool {
	n := len(sub)
	if n == 0 || len(s) < n {
		return false
	}
	for i := 0; i+n <= len(s); i++ {
		match := true
		for j := 0; j < n; j++ {
			if foldASCII(s[i+j]) != sub[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// hasPrefixFoldASCII reports whether s begins with prefix, ignoring ASCII case.
func hasPrefixFoldASCII(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if foldASCII(s[i]) != prefix[i] {
			return false
		}
	}
	return true
}

func equalFoldASCII(a, b string) bool {
	return len(a) == len(b) && hasPrefixFoldASCII(a, b)
}

// codecTokenIs compares a folded codec token with a lowercase constant.
func codecTokenIs(token []byte, want string) bool {
	if len(token) != len(want) {
		return false
	}
	for i := 0; i < len(want); i++ {
		if token[i] != want[i] {
			return false
		}
	}
	return true
}

// codecTokenHasPrefix reports whether a folded token starts with prefix.
func codecTokenHasPrefix(token []byte, prefix string) bool {
	if len(token) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if token[i] != prefix[i] {
			return false
		}
	}
	return true
}

// codecTokenFourCC matches an ISO-BMFF sample entry such as "avc1" or
// "avc1.640028" (the ".profile" suffix is ignored).
func codecTokenFourCC(token []byte, fourCC string) bool {
	if len(token) < len(fourCC) {
		return false
	}
	for i := 0; i < len(fourCC); i++ {
		if token[i] != fourCC[i] {
			return false
		}
	}
	return len(token) == len(fourCC) || token[len(fourCC)] == '.'
}
