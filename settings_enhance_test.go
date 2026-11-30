package main

import (
	"testing"

	"github.com/lobehub/lobe-mygo/pkg/display"

	"binggantv/internal/player"
)

// TestSettingsEnhanceStatusTag pins the 设备支持 tag wording: only the four
// existing i18n keys are used, and a status that cannot run on the current
// pipeline points at the FFmpeg relay instead of claiming 可用.
func TestSettingsEnhanceStatusTag(t *testing.T) {
	id := func(s string) string { return s }
	cases := []struct {
		name   string
		filter player.EnhanceFilter
		status player.EnhanceStatus
		want   string
		color  display.TagColor
	}{
		{"quality active", player.EnhanceFilterQuality, player.EnhanceStatusActive, "画质增强: 可用", display.TagSuccess},
		{"quality off", player.EnhanceFilterQuality, player.EnhanceStatusOff, "画质增强: 可用", display.TagSuccess},
		{"quality detecting", player.EnhanceFilterQuality, player.EnhanceStatusDetecting, "画质增强: 可用", display.TagSuccess},
		{"quality fallback warns", player.EnhanceFilterQuality, player.EnhanceStatusFallback, "画质增强: 可用", display.TagWarning},
		{"quality unsupported", player.EnhanceFilterQuality, player.EnhanceStatusUnsupported, "画质增强: 需 FFmpeg", display.TagWarning},
		{"quality needs newer OS", player.EnhanceFilterQuality, player.EnhanceStatusNeedsNewerOS, "画质增强: 需 FFmpeg", display.TagWarning},
		{"frame active", player.EnhanceFilterFrameInterp, player.EnhanceStatusActive, "帧率增强: 可用", display.TagSuccess},
		{"frame unsupported", player.EnhanceFilterFrameInterp, player.EnhanceStatusUnsupported, "帧率增强: 需 FFmpeg", display.TagWarning},
		{"frame fallback warns", player.EnhanceFilterFrameInterp, player.EnhanceStatusFallback, "帧率增强: 可用", display.TagWarning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			label, color := settingsEnhanceStatusTag(tc.filter, tc.status, id)
			if label != tc.want || color != tc.color {
				t.Fatalf("settingsEnhanceStatusTag(%v, %v) = (%q, %v), want (%q, %v)",
					tc.filter, tc.status, label, color, tc.want, tc.color)
			}
		})
	}

	// The caller's translator owns the final text.
	label, _ := settingsEnhanceStatusTag(player.EnhanceFilterQuality, player.EnhanceStatusUnsupported, func(string) string {
		return "Translated"
	})
	if label != "Translated" {
		t.Fatalf("translated tag = %q, want %q", label, "Translated")
	}
}

// TestSettingsEnhanceCapabilityInputPrefersSavedEngine verifies the support
// tags describe the engine the saved preference starts when no session exists.
func TestSettingsEnhanceCapabilityInputPrefersSavedEngine(t *testing.T) {
	cases := []struct {
		goos       string
		mode       string
		wantKind   string
		wantEngine string
		wantHW     bool
	}{
		{"darwin", "自动 1", backendKindAppleplayer, player.EngineKSPlayer, true},
		{"darwin", "增强播放器", backendKindAppleplayer, player.EngineKSPlayer, true},
		{"darwin", "自动 2", backendKindAppleplayer, player.EngineAVPlayer, false},
		{"darwin", "系统播放器", backendKindAppleplayer, player.EngineAVPlayer, false},
		// The external IINA player names no in-process engine: the tags stay
		// Detecting (可用) rather than guessing an engine that never runs it.
		{"darwin", "IINA", backendKindAppleplayer, "", false},
		{"linux", "自动 1", backendKindLibmpv, player.EngineMPV, true},
		{"windows", "系统播放器", backendKindLibmpv, player.EngineMPV, true},
		{"freebsd", "", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.goos+"/"+tc.mode, func(t *testing.T) {
			a := &app{}
			a.settings.defaultPlayer = tc.mode
			in := a.settingsEnhanceCapabilityInput(tc.goos)
			if !in.Enabled {
				t.Fatal("tags evaluate capability, so Enabled must be true")
			}
			if in.BackendKind != tc.wantKind || in.ActiveEngine != tc.wantEngine || in.HardwareDecode != tc.wantHW {
				t.Fatalf("input = {%q, %q, hw %v}, want {%q, %q, hw %v}",
					in.BackendKind, in.ActiveEngine, in.HardwareDecode,
					tc.wantKind, tc.wantEngine, tc.wantHW)
			}
		})
	}

	// With no stream facts the evaluator reports Detecting, which still reads
	// 可用; once the probe fills the dimensions the status becomes definitive.
	a := &app{}
	a.settings.defaultPlayer = "自动 1"
	if got := player.EvaluateQualityEnhanceStatus(a.settingsEnhanceCapabilityInput("darwin")); got != player.EnhanceStatusDetecting {
		t.Fatalf("quality without stream facts = %v, want Detecting", got)
	}
	a.player.metrics = &player.StreamMetrics{Width: 1920, Height: 1080, FPS: 30, HardwareDecode: true}
	if got := player.EvaluateQualityEnhanceStatus(a.settingsEnhanceCapabilityInput("darwin")); got != player.EnhanceStatusActive {
		t.Fatalf("quality with stream facts = %v, want Active", got)
	}
	if got := player.EvaluateFrameInterpStatus(a.settingsEnhanceCapabilityInput("darwin")); got != player.EnhanceStatusUnsupported {
		t.Fatalf("frame interp on KSPlayer = %v, want Unsupported", got)
	}
}

// TestSettingsEnhanceCapabilityInputFollowsLiveSession verifies a running
// session's engine wins over the saved preference.
func TestSettingsEnhanceCapabilityInputFollowsLiveSession(t *testing.T) {
	t.Run("native AVPlayer cannot run quality filters", func(t *testing.T) {
		a := &app{}
		a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
		a.player.nativeActive = true
		a.player.nativeSnap = player.BackendSnapshot{
			ActiveEngine: player.EngineAVPlayer,
			Width:        1920,
			Height:       1080,
			FPS:          30,
		}
		in := a.settingsEnhanceCapabilityInput("darwin")
		if in.BackendKind != backendKindAppleplayer || in.ActiveEngine != player.EngineAVPlayer {
			t.Fatalf("live native input = {%q, %q}, want appleplayer/avplayer", in.BackendKind, in.ActiveEngine)
		}
		if got := player.EvaluateQualityEnhanceStatus(in); got != player.EnhanceStatusUnsupported {
			t.Fatalf("quality on live AVPlayer = %v, want Unsupported", got)
		}
	})

	t.Run("relay path applies both filters server-side", func(t *testing.T) {
		a := &app{}
		a.player.relaySess = &player.Session{}
		a.player.metrics = &player.StreamMetrics{Width: 1280, Height: 720, FPS: 25}
		in := a.settingsEnhanceCapabilityInput("darwin")
		if in.BackendKind != settingsEnhanceBackendRelay {
			t.Fatalf("relay backend = %q, want %q", in.BackendKind, settingsEnhanceBackendRelay)
		}
		if got := player.EvaluateQualityEnhanceStatus(in); got != player.EnhanceStatusActive {
			t.Fatalf("quality on relay = %v, want Active", got)
		}
		if got := player.EvaluateFrameInterpStatus(in); got != player.EnhanceStatusActive {
			t.Fatalf("frame interp on relay = %v, want Active", got)
		}
	})
}
