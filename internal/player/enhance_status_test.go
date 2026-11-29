package player

import (
	"math"
	"strings"
	"testing"
)

// activeEnhanceInput returns the canonical "enhancement is running natively"
// input: KSPlayer, hardware decode, measured 1080p25.
func activeEnhanceInput() EnhanceCapabilityInput {
	return EnhanceCapabilityInput{
		Enabled:        true,
		BackendKind:    "appleplayer",
		ActiveEngine:   EngineKSPlayer,
		HardwareDecode: true,
		Width:          1920,
		Height:         1080,
		FPS:            25,
	}
}

func TestEnhanceStatusStringAndLabel(t *testing.T) {
	tests := []struct {
		status EnhanceStatus
		token  string
		label  string
	}{
		{EnhanceStatusOff, "off", "已关闭"},
		{EnhanceStatusDetecting, "detecting", "检测中"},
		{EnhanceStatusActive, "active", "已生效"},
		{EnhanceStatusFallback, "fallback", "已回退"},
		{EnhanceStatusUnsupported, "unsupported", "不支持"},
		{EnhanceStatusNeedsNewerOS, "needsNewerOS", "需要更高系统版本"},
		{EnhanceStatus(99), "unknown", "未知"},
	}
	seenToken := make(map[string]bool, len(tests))
	seenLabel := make(map[string]bool, len(tests))
	for _, tc := range tests {
		if got := tc.status.String(); got != tc.token {
			t.Fatalf("EnhanceStatus(%d).String() = %q, want %q", tc.status, got, tc.token)
		}
		if got := tc.status.Label(); got != tc.label {
			t.Fatalf("EnhanceStatus(%d).Label() = %q, want %q", tc.status, got, tc.label)
		}
		if seenToken[tc.token] {
			t.Fatalf("duplicate diagnostic token %q", tc.token)
		}
		seenToken[tc.token] = true
		if seenLabel[tc.label] {
			t.Fatalf("duplicate display label %q", tc.label)
		}
		seenLabel[tc.label] = true
	}
}

func TestEnhanceFilterStringAndLabel(t *testing.T) {
	tests := []struct {
		filter EnhanceFilter
		token  string
		label  string
	}{
		{EnhanceFilterQuality, "quality", "画质增强"},
		{EnhanceFilterFrameInterp, "frameInterp", "帧率增强"},
		{EnhanceFilter(99), "unknown", "画面增强"},
	}
	for _, tc := range tests {
		if got := tc.filter.String(); got != tc.token {
			t.Fatalf("EnhanceFilter(%d).String() = %q, want %q", tc.filter, got, tc.token)
		}
		if got := tc.filter.Label(); got != tc.label {
			t.Fatalf("EnhanceFilter(%d).Label() = %q, want %q", tc.filter, got, tc.label)
		}
	}
}

func TestEnhanceDisabledIsOff(t *testing.T) {
	inputs := []EnhanceCapabilityInput{
		{},
		{
			BackendKind:    "appleplayer",
			ActiveEngine:   EngineKSPlayer,
			HardwareDecode: true,
			Width:          3840,
			Height:         2160,
			FPS:            60,
		},
		{
			BackendKind:      "appleplayer",
			ActiveEngine:     EngineAVPlayer,
			FallbackOccurred: true,
			OSSupport:        EnhanceOSTooOld,
		},
		{BackendKind: "relay", Width: 1920, Height: 1080, FPS: 25},
	}
	for i, in := range inputs {
		if got := EvaluateQualityEnhanceStatus(in); got != EnhanceStatusOff {
			t.Fatalf("case %d: quality status = %v, want Off", i, got)
		}
		if got := EvaluateFrameInterpStatus(in); got != EnhanceStatusOff {
			t.Fatalf("case %d: frame-interp status = %v, want Off", i, got)
		}
	}
}

func TestEnhanceQualityEnhanceStatusMatrix(t *testing.T) {
	base := activeEnhanceInput()
	tests := []struct {
		name string
		in   EnhanceCapabilityInput
		want EnhanceStatus
	}{
		{
			name: "native engine with hardware decode and dimensions is active",
			in:   base,
			want: EnhanceStatusActive,
		},
		{
			name: "quality enhancement ignores the frame rate",
			in: func() EnhanceCapabilityInput {
				in := base
				in.FPS = 0
				return in
			}(),
			want: EnhanceStatusActive,
		},
		{
			name: "quality enhancement ignores a NaN frame rate",
			in: func() EnhanceCapabilityInput {
				in := base
				in.FPS = math.NaN()
				return in
			}(),
			want: EnhanceStatusActive,
		},
		{
			name: "missing dimensions stay detecting",
			in: func() EnhanceCapabilityInput {
				in := base
				in.Width, in.Height = 0, 0
				return in
			}(),
			want: EnhanceStatusDetecting,
		},
		{
			name: "negative dimensions stay detecting",
			in: func() EnhanceCapabilityInput {
				in := base
				in.Width = -1
				return in
			}(),
			want: EnhanceStatusDetecting,
		},
		{
			name: "height only is not enough",
			in: func() EnhanceCapabilityInput {
				in := base
				in.Width = 0
				return in
			}(),
			want: EnhanceStatusDetecting,
		},
		{
			name: "software decode is a degraded fallback",
			in: func() EnhanceCapabilityInput {
				in := base
				in.HardwareDecode = false
				return in
			}(),
			want: EnhanceStatusFallback,
		},
		{
			name: "system AVPlayer cannot apply custom filters",
			in: func() EnhanceCapabilityInput {
				in := base
				in.ActiveEngine = EngineAVPlayer
				return in
			}(),
			want: EnhanceStatusUnsupported,
		},
		{
			name: "AVPlayer fallback reads as fallback, not unsupported",
			in: func() EnhanceCapabilityInput {
				in := base
				in.ActiveEngine = EngineAVPlayer
				in.FallbackOccurred = true
				return in
			}(),
			want: EnhanceStatusFallback,
		},
		{
			name: "engine fallback wins over unknown stream facts",
			in: func() EnhanceCapabilityInput {
				in := base
				in.Width, in.Height = 0, 0
				in.FallbackOccurred = true
				return in
			}(),
			want: EnhanceStatusFallback,
		},
		{
			name: "engine not reported yet is detecting",
			in: func() EnhanceCapabilityInput {
				in := base
				in.ActiveEngine = ""
				return in
			}(),
			want: EnhanceStatusDetecting,
		},
		{
			name: "unknown engine token is detecting",
			in: func() EnhanceCapabilityInput {
				in := base
				in.ActiveEngine = "vlc"
				return in
			}(),
			want: EnhanceStatusDetecting,
		},
		{
			name: "libmpv engine is active with hardware decode",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "libmpv",
				ActiveEngine:   EngineMPV,
				HardwareDecode: true,
				Width:          1920,
				Height:         1080,
				FPS:            50,
			},
			want: EnhanceStatusActive,
		},
		{
			name: "libmpv engine without hardware decode falls back",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "libmpv",
				ActiveEngine:   EngineMPV,
				HardwareDecode: false,
				Width:          1920,
				Height:         1080,
			},
			want: EnhanceStatusFallback,
		},
		{
			name: "libmpv surface ignores the Apple OS gate",
			in: func() EnhanceCapabilityInput {
				in := EnhanceCapabilityInput{
					Enabled:        true,
					BackendKind:    "libmpv",
					ActiveEngine:   EngineMPV,
					HardwareDecode: true,
					Width:          1280,
					Height:         720,
					FPS:            25,
					OSSupport:      EnhanceOSTooOld,
				}
				return in
			}(),
			want: EnhanceStatusActive,
		},
		{
			name: "relay is active as soon as dimensions are known",
			in: EnhanceCapabilityInput{
				Enabled:     true,
				BackendKind: "relay",
				Width:       1920,
				Height:      1080,
				FPS:         25,
			},
			want: EnhanceStatusActive,
		},
		{
			name: "relay ignores hardware decode",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "relay",
				HardwareDecode: false,
				Width:          1920,
				Height:         1080,
			},
			want: EnhanceStatusActive,
		},
		{
			name: "relay ignores a native engine token",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "relay",
				ActiveEngine:   EngineAVPlayer,
				HardwareDecode: false,
				Width:          1920,
				Height:         1080,
			},
			want: EnhanceStatusActive,
		},
		{
			name: "relay ignores the Apple OS gate",
			in: EnhanceCapabilityInput{
				Enabled:     true,
				BackendKind: "relay",
				Width:       1920,
				Height:      1080,
				OSSupport:   EnhanceOSTooOld,
			},
			want: EnhanceStatusActive,
		},
		{
			name: "relay without measured dimensions is detecting",
			in: EnhanceCapabilityInput{
				Enabled:     true,
				BackendKind: "relay",
			},
			want: EnhanceStatusDetecting,
		},
		{
			name: "relay fallback flag is honored",
			in: EnhanceCapabilityInput{
				Enabled:          true,
				BackendKind:      "relay",
				FallbackOccurred: true,
			},
			want: EnhanceStatusFallback,
		},
		{
			name: "older OS needs a newer version",
			in: func() EnhanceCapabilityInput {
				in := base
				in.OSSupport = EnhanceOSTooOld
				return in
			}(),
			want: EnhanceStatusNeedsNewerOS,
		},
		{
			name: "older OS outranks the AVPlayer fallback",
			in: func() EnhanceCapabilityInput {
				in := base
				in.ActiveEngine = EngineAVPlayer
				in.FallbackOccurred = true
				in.OSSupport = EnhanceOSTooOld
				return in
			}(),
			want: EnhanceStatusNeedsNewerOS,
		},
		{
			name: "older OS with an Apple surface outranks missing engine",
			in: func() EnhanceCapabilityInput {
				in := base
				in.ActiveEngine = ""
				in.OSSupport = EnhanceOSTooOld
				return in
			}(),
			want: EnhanceStatusNeedsNewerOS,
		},
		{
			name: "OS ready keeps the engine verdict",
			in: func() EnhanceCapabilityInput {
				in := base
				in.OSSupport = EnhanceOSReady
				return in
			}(),
			want: EnhanceStatusActive,
		},
		{
			name: "unknown backend with a known engine is judged by the engine",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "",
				ActiveEngine:   EngineMPV,
				HardwareDecode: true,
				Width:          1920,
				Height:         1080,
			},
			want: EnhanceStatusActive,
		},
		{
			name: "unknown backend and unknown engine is detecting",
			in: EnhanceCapabilityInput{
				Enabled: true,
			},
			want: EnhanceStatusDetecting,
		},
		{
			name: "future backend kinds still follow engine rules",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "custom-surface",
				ActiveEngine:   EngineKSPlayer,
				HardwareDecode: true,
				Width:          1920,
				Height:         1080,
			},
			want: EnhanceStatusActive,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EvaluateQualityEnhanceStatus(tc.in); got != tc.want {
				t.Fatalf("EvaluateQualityEnhanceStatus(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestEnhanceFrameInterpStatusMatrix(t *testing.T) {
	base := activeEnhanceInput()
	tests := []struct {
		name string
		in   EnhanceCapabilityInput
		want EnhanceStatus
	}{
		{
			name: "KSPlayer does not interpolate frames",
			in:   base,
			want: EnhanceStatusUnsupported,
		},
		{
			name: "missing FPS does not make an unsupported engine active",
			in: func() EnhanceCapabilityInput {
				in := base
				in.FPS = 0
				return in
			}(),
			want: EnhanceStatusUnsupported,
		},
		{
			name: "negative FPS stays unsupported",
			in: func() EnhanceCapabilityInput {
				in := base
				in.FPS = -25
				return in
			}(),
			want: EnhanceStatusUnsupported,
		},
		{
			name: "NaN FPS stays unsupported",
			in: func() EnhanceCapabilityInput {
				in := base
				in.FPS = math.NaN()
				return in
			}(),
			want: EnhanceStatusUnsupported,
		},
		{
			name: "positive infinity FPS stays unsupported",
			in: func() EnhanceCapabilityInput {
				in := base
				in.FPS = math.Inf(1)
				return in
			}(),
			want: EnhanceStatusUnsupported,
		},
		{
			name: "missing dimensions stay unsupported",
			in: func() EnhanceCapabilityInput {
				in := base
				in.Width, in.Height = 0, 0
				return in
			}(),
			want: EnhanceStatusUnsupported,
		},
		{
			name: "software decode does not change the unsupported verdict",
			in: func() EnhanceCapabilityInput {
				in := base
				in.HardwareDecode = false
				return in
			}(),
			want: EnhanceStatusUnsupported,
		},
		{
			name: "system AVPlayer cannot interpolate frames",
			in: func() EnhanceCapabilityInput {
				in := base
				in.ActiveEngine = EngineAVPlayer
				return in
			}(),
			want: EnhanceStatusUnsupported,
		},
		{
			name: "AVPlayer fallback reads as fallback, not unsupported",
			in: func() EnhanceCapabilityInput {
				in := base
				in.ActiveEngine = EngineAVPlayer
				in.FallbackOccurred = true
				return in
			}(),
			want: EnhanceStatusFallback,
		},
		{
			name: "engine fallback wins over missing FPS",
			in: func() EnhanceCapabilityInput {
				in := base
				in.FPS = 0
				in.FallbackOccurred = true
				return in
			}(),
			want: EnhanceStatusFallback,
		},
		{
			name: "engine not reported yet is detecting",
			in: func() EnhanceCapabilityInput {
				in := base
				in.ActiveEngine = ""
				return in
			}(),
			want: EnhanceStatusDetecting,
		},
		{
			name: "libmpv does not interpolate frames",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "libmpv",
				ActiveEngine:   EngineMPV,
				HardwareDecode: true,
				Width:          1920,
				Height:         1080,
				FPS:            25,
			},
			want: EnhanceStatusUnsupported,
		},
		{
			name: "libmpv surface ignores the Apple OS gate",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "libmpv",
				ActiveEngine:   EngineMPV,
				HardwareDecode: true,
				Width:          1920,
				Height:         1080,
				FPS:            25,
				OSSupport:      EnhanceOSTooOld,
			},
			want: EnhanceStatusUnsupported,
		},
		{
			name: "relay is active when dimensions and FPS are known",
			in: EnhanceCapabilityInput{
				Enabled:     true,
				BackendKind: "relay",
				Width:       1920,
				Height:      1080,
				FPS:         25,
			},
			want: EnhanceStatusActive,
		},
		{
			name: "relay without FPS is detecting",
			in: EnhanceCapabilityInput{
				Enabled:     true,
				BackendKind: "relay",
				Width:       1920,
				Height:      1080,
			},
			want: EnhanceStatusDetecting,
		},
		{
			name: "relay with NaN FPS is detecting",
			in: EnhanceCapabilityInput{
				Enabled:     true,
				BackendKind: "relay",
				Width:       1920,
				Height:      1080,
				FPS:         math.NaN(),
			},
			want: EnhanceStatusDetecting,
		},
		{
			name: "relay ignores hardware decode and the OS gate",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "relay",
				HardwareDecode: false,
				Width:          1920,
				Height:         1080,
				FPS:            25,
				OSSupport:      EnhanceOSTooOld,
			},
			want: EnhanceStatusActive,
		},
		{
			name: "older OS needs a newer version",
			in: func() EnhanceCapabilityInput {
				in := base
				in.OSSupport = EnhanceOSTooOld
				return in
			}(),
			want: EnhanceStatusNeedsNewerOS,
		},
		{
			name: "OS ready keeps the engine verdict",
			in: func() EnhanceCapabilityInput {
				in := base
				in.OSSupport = EnhanceOSReady
				return in
			}(),
			want: EnhanceStatusUnsupported,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EvaluateFrameInterpStatus(tc.in); got != tc.want {
				t.Fatalf("EvaluateFrameInterpStatus(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestEnhanceTokenNormalization(t *testing.T) {
	tests := []struct {
		name   string
		in     EnhanceCapabilityInput
		filter EnhanceFilter
		want   EnhanceStatus
	}{
		{
			name: "backend is trimmed and case-folded",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "  ApplePlayer ",
				ActiveEngine:   " KSPlayer ",
				HardwareDecode: true,
				Width:          1920,
				Height:         1080,
				FPS:            25,
			},
			filter: EnhanceFilterQuality,
			want:   EnhanceStatusActive,
		},
		{
			name: "unknown backend token with no engine stays detecting",
			in: EnhanceCapabilityInput{
				Enabled:     true,
				BackendKind: "REL AY",
				Width:       1920,
				Height:      1080,
			},
			filter: EnhanceFilterQuality,
			want:   EnhanceStatusDetecting,
		},
		{
			name: "relay token is case-folded",
			in: EnhanceCapabilityInput{
				Enabled:     true,
				BackendKind: "  Relay ",
				Width:       1920,
				Height:      1080,
				FPS:         25,
			},
			filter: EnhanceFilterFrameInterp,
			want:   EnhanceStatusActive,
		},
		{
			name: "AVPlayer token is trimmed and case-folded",
			in: EnhanceCapabilityInput{
				Enabled:        true,
				BackendKind:    "appleplayer",
				ActiveEngine:   " AVPlayer ",
				HardwareDecode: true,
				Width:          1920,
				Height:         1080,
			},
			filter: EnhanceFilterQuality,
			want:   EnhanceStatusUnsupported,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EvaluateEnhanceCapability(tc.filter, tc.in); got != tc.want {
				t.Fatalf("EvaluateEnhanceCapability(%v, %+v) = %v, want %v", tc.filter, tc.in, got, tc.want)
			}
		})
	}
}

func TestEnhanceEvaluatorsMatchCore(t *testing.T) {
	inputs := []EnhanceCapabilityInput{
		{},
		activeEnhanceInput(),
		{Enabled: true, BackendKind: "relay"},
		{Enabled: true, BackendKind: "libmpv", ActiveEngine: EngineMPV, HardwareDecode: true, Width: 640, Height: 360, FPS: 30},
		{Enabled: true, BackendKind: "relay", Width: 640, Height: 360, FPS: 30, FallbackOccurred: true},
		{Enabled: true, BackendKind: "appleplayer", OSSupport: EnhanceOSTooOld},
	}
	for i, in := range inputs {
		if got, want := EvaluateQualityEnhanceStatus(in), EvaluateEnhanceCapability(EnhanceFilterQuality, in); got != want {
			t.Fatalf("case %d: quality wrapper = %v, core = %v", i, got, want)
		}
		if got, want := EvaluateFrameInterpStatus(in), EvaluateEnhanceCapability(EnhanceFilterFrameInterp, in); got != want {
			t.Fatalf("case %d: frame-interp wrapper = %v, core = %v", i, got, want)
		}
	}
}

func TestEnhanceNeedsHeavyFilterConfirmation(t *testing.T) {
	tests := []struct {
		name    string
		quality bool
		frame   bool
		double  bool
		want    bool
	}{
		{"nothing enabled", false, false, false, false},
		{"quality enhancement alone is light", true, false, false, false},
		{"frame interpolation alone is heavy", false, true, false, true},
		{"double-rate deinterlace alone is heavy", false, false, true, true},
		{"frame interpolation with quality is heavy", true, true, false, true},
		{"double-rate with quality is heavy", true, false, true, true},
		{"frame interpolation and double-rate together", false, true, true, true},
		{"everything enabled", true, true, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NeedsHeavyFilterConfirmation(tc.quality, tc.frame, tc.double)
			if got != tc.want {
				t.Fatalf("NeedsHeavyFilterConfirmation(%t, %t, %t) = %t, want %t",
					tc.quality, tc.frame, tc.double, got, tc.want)
			}
		})
	}
}

func TestEnhanceStatusNotice(t *testing.T) {
	tests := []struct {
		name   string
		filter EnhanceFilter
		status EnhanceStatus
		want   string // empty means no notice
	}{
		{"off says nothing", EnhanceFilterQuality, EnhanceStatusOff, ""},
		{"detecting says nothing", EnhanceFilterQuality, EnhanceStatusDetecting, ""},
		{"active says nothing", EnhanceFilterQuality, EnhanceStatusActive, ""},
		{"quality fallback explains software processing", EnhanceFilterQuality, EnhanceStatusFallback, "画质增强已回退为软件处理，CPU 占用可能升高"},
		{"frame-interp fallback explains software processing", EnhanceFilterFrameInterp, EnhanceStatusFallback, "帧率增强已回退为软件处理，CPU 占用可能升高"},
		{"quality unsupported suggests the enhanced player", EnhanceFilterQuality, EnhanceStatusUnsupported, "画质增强在当前播放器上不可用，请切换到增强播放器"},
		{"frame-interp unsupported suggests the enhanced player", EnhanceFilterFrameInterp, EnhanceStatusUnsupported, "帧率增强在当前播放器上不可用，请切换到增强播放器"},
		{"quality needs a newer OS", EnhanceFilterQuality, EnhanceStatusNeedsNewerOS, "画质增强需要更高版本的系统"},
		{"frame-interp needs a newer OS", EnhanceFilterFrameInterp, EnhanceStatusNeedsNewerOS, "帧率增强需要更高版本的系统"},
		{"unknown status says nothing", EnhanceFilterQuality, EnhanceStatus(99), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EnhanceStatusNotice(tc.filter, tc.status); got != tc.want {
				t.Fatalf("EnhanceStatusNotice(%v, %v) = %q, want %q", tc.filter, tc.status, got, tc.want)
			}
		})
	}
}

func TestEnhanceFallbackNoticeFollowsStatus(t *testing.T) {
	tests := []struct {
		name   string
		filter EnhanceFilter
		in     EnhanceCapabilityInput
		want   string
	}{
		{
			name:   "active quality enhancement has no notice",
			filter: EnhanceFilterQuality,
			in:     activeEnhanceInput(),
			want:   "",
		},
		{
			name:   "detecting frame interpolation has no notice",
			filter: EnhanceFilterFrameInterp,
			in: func() EnhanceCapabilityInput {
				in := activeEnhanceInput()
				in.ActiveEngine = "" // the pipeline has not chosen an engine yet
				in.FPS = 0
				return in
			}(),
			want: "",
		},
		{
			name:   "disabled filter has no notice",
			filter: EnhanceFilterFrameInterp,
			in: func() EnhanceCapabilityInput {
				in := activeEnhanceInput()
				in.Enabled = false
				return in
			}(),
			want: "",
		},
		{
			name:   "software-decode quality enhancement reports fallback",
			filter: EnhanceFilterQuality,
			in: func() EnhanceCapabilityInput {
				in := activeEnhanceInput()
				in.HardwareDecode = false
				return in
			}(),
			want: "画质增强已回退为软件处理，CPU 占用可能升高",
		},
		{
			name:   "AVPlayer frame interpolation reports unsupported",
			filter: EnhanceFilterFrameInterp,
			in: func() EnhanceCapabilityInput {
				in := activeEnhanceInput()
				in.ActiveEngine = EngineAVPlayer
				return in
			}(),
			want: "帧率增强在当前播放器上不可用，请切换到增强播放器",
		},
		{
			name:   "older OS reports the version requirement",
			filter: EnhanceFilterQuality,
			in: func() EnhanceCapabilityInput {
				in := activeEnhanceInput()
				in.OSSupport = EnhanceOSTooOld
				return in
			}(),
			want: "画质增强需要更高版本的系统",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EnhanceFallbackNotice(tc.filter, tc.in); got != tc.want {
				t.Fatalf("EnhanceFallbackNotice(%v, %+v) = %q, want %q", tc.filter, tc.in, got, tc.want)
			}
		})
	}
}

func TestEnhanceNoticesOnlyNameTheRequestedFilter(t *testing.T) {
	in := activeEnhanceInput()
	in.HardwareDecode = false
	quality := EnhanceFallbackNotice(EnhanceFilterQuality, in)
	frame := EnhanceFallbackNotice(EnhanceFilterFrameInterp, in)
	if !strings.Contains(quality, "画质增强") || strings.Contains(quality, "帧率增强") {
		t.Fatalf("quality notice names the wrong filter: %q", quality)
	}
	if !strings.Contains(frame, "帧率增强") || strings.Contains(frame, "画质增强") {
		t.Fatalf("frame-interp notice names the wrong filter: %q", frame)
	}
}

func TestEnhanceEvaluatorsDoNotMutateInput(t *testing.T) {
	in := activeEnhanceInput()
	before := in
	_ = EvaluateQualityEnhanceStatus(in)
	_ = EvaluateFrameInterpStatus(in)
	_ = EnhanceFallbackNotice(EnhanceFilterQuality, in)
	if in != before {
		t.Fatalf("evaluation mutated its input: %+v -> %+v", before, in)
	}
}
