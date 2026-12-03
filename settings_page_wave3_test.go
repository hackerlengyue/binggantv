package main

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/subtitle"
)

func TestSettingsRejectsInvalidEPGURLBeforePersisting(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settingsCategoryID = "epg"
	a.settings.epgDefaultURL = "https://example.test/guide"
	if err := a.persistUIState(); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(a.settingsWindowView, 940, 760)
	focusWave3Input(t, tt, "默认 EPG 地址")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("http://")
	tt.Frame()
	if !tt.HasText("请输入有效的 http:// 或 https:// 地址") {
		t.Fatalf("invalid draft did not show validation: %v", tt.Texts())
	}
	raw, ok, err := st.GetSetting(kvKeyUIState)
	var dto persistedSettingsDTO
	if err != nil || !ok || json.Unmarshal([]byte(raw), &dto) != nil || dto.EPGDefaultURL != "https://example.test/guide" {
		t.Fatalf("invalid guide persisted or replaced previous value: %q, %v", dto.EPGDefaultURL, err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("https://example.test/new-guide")
	if got := a.settings.epgDefaultURL; got != "https://example.test/new-guide" {
		t.Fatalf("valid correction did not commit: %q", got)
	}
}

func TestSettingsSidebarBadgesMeetContrast(t *testing.T) {
	for _, item := range aptvSettingsNav {
		rgb, err := strconv.ParseUint(item.badgeHex[1:], 16, 24)
		if err != nil {
			t.Fatal(err)
		}
		linear := func(v uint64) float64 {
			c := float64(v&255) / 255
			if c <= 0.04045 {
				return c / 12.92
			}
			return math.Pow((c+0.055)/1.055, 2.4)
		}
		luminance := 0.2126*linear(rgb>>16) + 0.7152*linear(rgb>>8) + 0.0722*linear(rgb)
		if ratio := 1.05 / (luminance + 0.05); ratio < 4.5 {
			t.Errorf("%s badge %s contrast=%.3f, want >=4.5:1", item.id, item.badgeHex, ratio)
		}
	}
}

func TestSettingsTranslationToggleSyncsVisibleSubtitleCues(t *testing.T) {
	a := newApp()
	a.settingsCategoryID = "ai"
	a.player.sessionActive = true
	a.player.subtitleMode = 1
	a.player.subCues = []subtitle.Cue{{Text: "Embedded captions"}}
	a.player.subFromEmbedded = true
	a.player.lastCueAttempt = a.player.subCues[0]
	tt := ui.NewTester(a.settingsWindowView, 960, 900)
	if err := tt.Click("启用字幕翻译"); err != nil {
		t.Fatal(err)
	}
	if !a.settings.enableSubTranslation || a.player.lastCueAttempt.Text != "" {
		t.Fatal("active embedded caption retained stale translation memo")
	}
}

func TestSettingsNormalPlayerStartsWithConfiguredPin(t *testing.T) {
	for _, pinned := range []bool{true, false} {
		if got := playerWindowOptions("Player", pinned, nil).AlwaysOnTop; got != pinned {
			t.Fatalf("AlwaysOnTop=%v, want %v", got, pinned)
		}
	}
}

func TestSettingsPreviewNumericLimitMatchesUnlimitedMode(t *testing.T) {
	if preview.MaxConcurrency != 32 {
		t.Fatalf("preview concurrency limit = %d, want 32", preview.MaxConcurrency)
	}
	s := defaultUISettings()
	for input := 17; input <= 33; input++ {
		want := float64(min(input, preview.MaxConcurrency))
		s.previewConcurrency = float64(input)
		if got := s.toDTO(0, false).PreviewConcurrency; got != want {
			t.Errorf("saving %d: got %v, want %v", input, got, want)
		}
		dto := persistedSettingsDTO{PreviewConcurrency: float64(input)}
		if got := dto.toSettings().previewConcurrency; got != want {
			t.Errorf("loading %d: got %v, want %v", input, got, want)
		}
	}
	s.previewConcurrency = -1
	dto := s.toDTO(0, false)
	if dto.PreviewConcurrency != -1 || dto.toSettings().previewConcurrency != -1 {
		t.Fatalf("unlimited sentinel was lost: saved %v, loaded %v", dto.PreviewConcurrency, dto.toSettings().previewConcurrency)
	}
}

func TestSettingsPreviewControlUsesSharedLimit(t *testing.T) {
	a := newApp()
	a.settings.previewConcurrency = 17
	view := ui.NewTester(a.renderAPTVSettingsAdvanced, 960, 1000)
	if got := a.settings.previewConcurrency; got != 17 {
		t.Errorf("advanced settings clamped 17 to %v", got)
	}
	if !view.HasText("0–32 · " + a.locText("-1 表示不限")) {
		t.Error("advanced settings did not show the preview concurrency range")
	}
	a.settings.previewConcurrency = 33
	view.Frame()
	if got := a.settings.previewConcurrency; got != 32 {
		t.Errorf("advanced settings clamped 33 to %v, want 32", got)
	}
}

func TestSettingsTranslationSwitchesNativeSubtitleRenderer(t *testing.T) {
	pinEmbeddedSubtitleExtraction(t, true, nil)
	a := newApp()
	a.settingsCategoryID = "ai"
	a.player.sessionActive = true
	a.player.subtitleMode = 1
	a.player.channel = model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
	surface := &fakeNativePlayerSurface{subtitleTrack: 11}
	a.player.nativeActive, a.player.nativeSurf = true, surface
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: []player.BackendTrack{{ID: 11}}}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{}}}
	tt := ui.NewTester(a.settingsWindowView, 960, 900)
	for _, track := range []int{subtitleTrackOffID, 11} {
		if err := tt.Click("启用字幕翻译"); err != nil {
			t.Fatal(err)
		}
		if got := surface.subtitleTrack; got != track {
			t.Fatalf("native subtitle track=%d, want %d", got, track)
		}
	}
}
