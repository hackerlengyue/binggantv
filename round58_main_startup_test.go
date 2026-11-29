package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"kankan/internal/model"
	"kankan/internal/store"
)

// TestRound58MainStartupSettingsDefaults locks the APTV Ch. 13.1 factory
// defaults for startup auto-play, split layout, and fullscreen subtitle display.
func TestRound58MainStartupSettingsDefaults(t *testing.T) {
	def := defaultUISettings()

	if def.playOnLaunch {
		t.Fatal("playOnLaunch must default to false")
	}
	if def.launchPlaySource != "recently" {
		t.Fatalf("launchPlaySource default = %q, want recently", def.launchPlaySource)
	}
	if def.splitLayoutMode != "mainSub" {
		t.Fatalf("splitLayoutMode default = %q, want mainSub", def.splitLayoutMode)
	}
	if def.subDisplayMode != "平滑模式" {
		t.Fatalf("subDisplayMode default = %q, want 平滑模式", def.subDisplayMode)
	}
	if def.subMainFontSizeFullscreen != 40 {
		t.Fatalf("subMainFontSizeFullscreen default = %v, want 40", def.subMainFontSizeFullscreen)
	}
	if def.subOrigFontSizeFullscreen != 30 {
		t.Fatalf("subOrigFontSizeFullscreen default = %v, want 30", def.subOrigFontSizeFullscreen)
	}
	if def.subFloatCenterX != 0.5 || def.subFloatCenterY != 0.85 {
		t.Fatalf("floating subtitle center default = (%v, %v), want (0.5, 0.85)", def.subFloatCenterX, def.subFloatCenterY)
	}
	if def.subFloatFullCenterX != 0.5 || def.subFloatFullCenterY != 0.88 {
		t.Fatalf("fullscreen floating subtitle center default = (%v, %v), want (0.5, 0.88)", def.subFloatFullCenterX, def.subFloatFullCenterY)
	}
	if !def.enableSubPunctuation {
		t.Fatal("enableSubPunctuation must default to true")
	}

	// APTV Ch. 13.1 L2450/L2524/L2533: dangerous switches start off, and the
	// subtitle background defaults to fully opaque.
	if def.enhancedSystemPlayer {
		t.Fatal("enhancedSystemPlayer must default to false (dangerous switch off)")
	}
	if def.subLLMEnableCtx {
		t.Fatal("subLLMEnableCtx must default to false")
	}
	if def.subBgOpacity != 1.0 {
		t.Fatalf("subBgOpacity default = %v, want 1.0", def.subBgOpacity)
	}
	if def.playTimeout != 5 {
		t.Fatalf("playTimeout default = %v, want 5", def.playTimeout)
	}
	if def.previewConcurrency != 2 {
		t.Fatalf("previewConcurrency default = %v, want 2", def.previewConcurrency)
	}

	// APTV Ch. 13.1 L2529-2543 & Ch. 8.5.2 dual-track subtitle style.
	if !def.subMainBold {
		t.Fatal("subMainBold must default to true")
	}
	if def.subBgMode != "color" {
		t.Fatalf("subBgMode default = %q, want color", def.subBgMode)
	}
	if def.subBgColor != "" || def.subOutlineColor != "" || def.subOrigTextColor != "" ||
		def.subOrigBgColor != "" || def.subOrigOutlineColor != "" {
		t.Fatalf("subtitle colour overrides must default to empty, got %+v", def)
	}
	if def.subOrigBold {
		t.Fatal("subOrigBold must default to false")
	}
	if def.subOrigBgOpacity != 1.0 {
		t.Fatalf("subOrigBgOpacity default = %v, want 1.0", def.subOrigBgOpacity)
	}
	if def.subOrigOutlineWidth != 0.5 {
		t.Fatalf("subOrigOutlineWidth default = %v, want 0.5", def.subOrigOutlineWidth)
	}

	// APTV Ch. 13.1 L2442-2445 & Ch. 1.5 desktop playback & enhancement.
	if def.playbackVolume != 1.0 {
		t.Fatalf("playbackVolume default = %v, want 1.0", def.playbackVolume)
	}
	if def.videoQualityEnhancement || def.videoFrameInterpolation || def.forceAVSync {
		t.Fatalf("desktop enhancement switches must default off, got %+v", def)
	}

	// APTV Ch. 13.1 proxy, translation & UX flags.
	if def.selectProxyID != "" {
		t.Fatalf("selectProxyID default = %q, want empty", def.selectProxyID)
	}
	if def.customProxyAddr != "" {
		t.Fatalf("customProxyAddr default = %q, want empty (no hardcoded 127.0.0.1:7890)", def.customProxyAddr)
	}
	if def.subDeepLCustom || def.subMTranCustom {
		t.Fatal("subDeepLCustom/subMTranCustom must default to false")
	}
	if !def.showBlankConfigTip {
		t.Fatal("showBlankConfigTip must default to true")
	}
	if def.addConfigAdvancedExpanded {
		t.Fatal("addConfigAdvancedExpanded must default to false")
	}
	if def.themeColor != "" {
		t.Fatalf("themeColor default = %q, want empty", def.themeColor)
	}

	// app-level modal / confirmation state starts clean.
	a := newApp()
	defer a.shutdown()
	if a.updateLogModalOpen || a.faqModalOpen || a.dangerConfirmKind != "" {
		t.Fatalf("unexpected modal state defaults: updateLog=%v faq=%v danger=%q",
			a.updateLogModalOpen, a.faqModalOpen, a.dangerConfirmKind)
	}
	if a.startupAutoPlayed {
		t.Fatal("startupAutoPlayed must start false")
	}
}

// TestRound58MainStartupSettingsPersistenceRoundtrip verifies every new field
// survives toDTO → JSON → toSettings and lands on the live app via
// applyPersistedSettings, including the default-true punctuation flag.
func TestRound58MainStartupSettingsPersistenceRoundtrip(t *testing.T) {
	s := defaultUISettings()
	s.playOnLaunch = true
	s.launchPlaySource = "favorite"
	s.splitLayoutMode = "mainSub"
	s.subDisplayMode = "稳定模式"
	s.subMainFontSizeFullscreen = 64
	s.subOrigFontSizeFullscreen = 48
	s.subFloatCenterX = 0.3
	s.subFloatCenterY = 0.7
	s.subFloatFullCenterX = 0.6
	s.subFloatFullCenterY = 0.5
	s.enableSubPunctuation = false

	data, err := json.Marshal(s.toDTO(220, true))
	if err != nil {
		t.Fatalf("marshal settings DTO: %v", err)
	}
	var dto persistedSettingsDTO
	if err := json.Unmarshal(data, &dto); err != nil {
		t.Fatalf("unmarshal settings DTO: %v", err)
	}

	a := newApp()
	defer a.shutdown()
	a.applyPersistedSettings(dto)

	got := a.settings
	if !got.playOnLaunch {
		t.Fatal("playOnLaunch did not round-trip")
	}
	if got.launchPlaySource != "favorite" {
		t.Fatalf("launchPlaySource = %q, want favorite", got.launchPlaySource)
	}
	if got.splitLayoutMode != "mainSub" {
		t.Fatalf("splitLayoutMode = %q, want mainSub", got.splitLayoutMode)
	}
	if got.subDisplayMode != "稳定模式" {
		t.Fatalf("subDisplayMode = %q, want 稳定模式", got.subDisplayMode)
	}
	if got.subMainFontSizeFullscreen != 64 || got.subOrigFontSizeFullscreen != 48 {
		t.Fatalf("fullscreen font sizes = (%v, %v), want (64, 48)",
			got.subMainFontSizeFullscreen, got.subOrigFontSizeFullscreen)
	}
	if got.subFloatCenterX != 0.3 || got.subFloatCenterY != 0.7 {
		t.Fatalf("floating centers = (%v, %v), want (0.3, 0.7)", got.subFloatCenterX, got.subFloatCenterY)
	}
	if got.subFloatFullCenterX != 0.6 || got.subFloatFullCenterY != 0.5 {
		t.Fatalf("fullscreen floating centers = (%v, %v), want (0.6, 0.5)",
			got.subFloatFullCenterX, got.subFloatFullCenterY)
	}
	if got.enableSubPunctuation {
		t.Fatal("enableSubPunctuation=false did not round-trip")
	}
	if a.sidebarWidth != clampSidebarWidth(220) || !a.collapsed {
		t.Fatalf("sidebar not applied: width=%v collapsed=%v", a.sidebarWidth, a.collapsed)
	}

	// toPersistedSettings snapshots the live values for the next store write.
	snap := a.toPersistedSettings()
	if !snap.PlayOnLaunch || snap.LaunchPlaySource != "favorite" || snap.SplitLayoutMode != "mainSub" ||
		snap.SubMainFontSizeFullscreen != 64 || snap.SubFloatFullCenterY != 0.5 {
		t.Fatalf("toPersistedSettings snapshot mismatch: %+v", snap)
	}
	if snap.EnableSubPunctuation == nil || *snap.EnableSubPunctuation {
		t.Fatalf("toPersistedSettings punctuation pointer = %v, want false", snap.EnableSubPunctuation)
	}
	if snap.SidebarWidth != clampSidebarWidth(220) || !snap.SidebarCollapsed {
		t.Fatalf("toPersistedSettings sidebar = (%v, %v), want (%v, true)",
			snap.SidebarWidth, snap.SidebarCollapsed, clampSidebarWidth(220))
	}
}

// TestRound58MainStartupSettingsOmittedDefaults verifies a legacy settings blob
// without the new keys keeps APTV factory defaults instead of zero values.
func TestRound58MainStartupSettingsOmittedDefaults(t *testing.T) {
	var dto persistedSettingsDTO
	if err := json.Unmarshal([]byte(`{"appearance":"深色"}`), &dto); err != nil {
		t.Fatalf("unmarshal legacy DTO: %v", err)
	}
	got := dto.toSettings()

	if got.playOnLaunch {
		t.Fatal("omitted playOnLaunch must stay false")
	}
	if got.launchPlaySource != "recently" {
		t.Fatalf("omitted launchPlaySource = %q, want recently", got.launchPlaySource)
	}
	if got.splitLayoutMode != "mainSub" {
		t.Fatalf("omitted splitLayoutMode = %q, want mainSub", got.splitLayoutMode)
	}
	if got.subDisplayMode != "平滑模式" {
		t.Fatalf("omitted subDisplayMode = %q, want 平滑模式", got.subDisplayMode)
	}
	if got.subMainFontSizeFullscreen != 40 || got.subOrigFontSizeFullscreen != 30 {
		t.Fatalf("omitted fullscreen font sizes = (%v, %v), want (40, 30)",
			got.subMainFontSizeFullscreen, got.subOrigFontSizeFullscreen)
	}
	if got.subFloatCenterX != 0.5 || got.subFloatCenterY != 0.85 ||
		got.subFloatFullCenterX != 0.5 || got.subFloatFullCenterY != 0.88 {
		t.Fatalf("omitted floating centers = (%v, %v, %v, %v), want (0.5, 0.85, 0.5, 0.88)",
			got.subFloatCenterX, got.subFloatCenterY, got.subFloatFullCenterX, got.subFloatFullCenterY)
	}
	if !got.enableSubPunctuation {
		t.Fatal("omitted enableSubPunctuation must stay true")
	}
	if got.appearance != "深色" {
		t.Fatalf("appearance = %q, want 深色", got.appearance)
	}
}

// TestRound58MainStartupSettingsSanitizationBounds verifies enum fallbacks and
// numeric clamping for every new setting, including NaN resilience.
func TestRound58MainStartupSettingsSanitizationBounds(t *testing.T) {
	dto := persistedSettingsDTO{
		LaunchPlaySource:          "bogus",
		SplitLayoutMode:           "sideBySide",
		SubDisplayMode:            "超顺滑",
		SubMainFontSizeFullscreen: 5,
		SubOrigFontSizeFullscreen: 999,
		SubFloatCenterX:           0.01,
		SubFloatCenterY:           0.99,
		SubFloatFullCenterX:       -1,
		SubFloatFullCenterY:       2,
	}
	got := dto.toSettings()
	if got.launchPlaySource != "recently" {
		t.Fatalf("invalid launchPlaySource = %q, want fallback recently", got.launchPlaySource)
	}
	if got.splitLayoutMode != "mainSub" {
		t.Fatalf("invalid splitLayoutMode = %q, want fallback mainSub", got.splitLayoutMode)
	}
	if got.subDisplayMode != "平滑模式" {
		t.Fatalf("invalid subDisplayMode = %q, want fallback 平滑模式", got.subDisplayMode)
	}
	if got.subMainFontSizeFullscreen != 10 {
		t.Fatalf("subMainFontSizeFullscreen=5 clamped to %v, want 10", got.subMainFontSizeFullscreen)
	}
	if got.subOrigFontSizeFullscreen != 150 {
		t.Fatalf("subOrigFontSizeFullscreen=999 clamped to %v, want 150", got.subOrigFontSizeFullscreen)
	}
	if got.subFloatCenterX != 0.1 {
		t.Fatalf("subFloatCenterX=0.01 clamped to %v, want 0.1", got.subFloatCenterX)
	}
	if got.subFloatCenterY != 0.95 {
		t.Fatalf("subFloatCenterY=0.99 clamped to %v, want 0.95", got.subFloatCenterY)
	}
	if got.subFloatFullCenterX != 0.1 {
		t.Fatalf("subFloatFullCenterX=-1 clamped to %v, want 0.1", got.subFloatFullCenterX)
	}
	if got.subFloatFullCenterY != 0.95 {
		t.Fatalf("subFloatFullCenterY=2 clamped to %v, want 0.95", got.subFloatFullCenterY)
	}

	nan := persistedSettingsDTO{
		SubMainFontSizeFullscreen: math.NaN(),
		SubFloatCenterX:           math.NaN(),
		SubFloatFullCenterY:       math.Inf(1),
	}
	gotNaN := nan.toSettings()
	if gotNaN.subMainFontSizeFullscreen != 40 || gotNaN.subFloatCenterX != 0.5 || gotNaN.subFloatFullCenterY != 0.88 {
		t.Fatalf("NaN/Inf settings must fall back to defaults, got (%v, %v, %v)",
			gotNaN.subMainFontSizeFullscreen, gotNaN.subFloatCenterX, gotNaN.subFloatFullCenterY)
	}

	// Valid values above the minimum are preserved exactly.
	exact := persistedSettingsDTO{
		LaunchPlaySource:          " config ",
		SplitLayoutMode:           "mainSub",
		SubDisplayMode:            "实时模式",
		SubMainFontSizeFullscreen: 12,
		SubFloatCenterX:           0.9,
	}
	gotExact := exact.toSettings()
	if gotExact.launchPlaySource != "config" || gotExact.splitLayoutMode != "mainSub" ||
		gotExact.subDisplayMode != "实时模式" || gotExact.subMainFontSizeFullscreen != 12 || gotExact.subFloatCenterX != 0.9 {
		t.Fatalf("valid settings were not preserved: %+v", gotExact)
	}
}

// TestRound58MainLanguageSanitization verifies every APTV language name and
// BCP-47 code survives sanitization, while unknown values fall back safely.
func TestRound58MainLanguageSanitization(t *testing.T) {
	langs := []string{
		"跟随系统",
		"简体中文", "繁體中文", "繁體中文（香港）",
		"English", "日本語", "Deutsch", "Español", "Português", "Русский", "العربية", "ไทย", "Türkçe", "Tiếng Việt",
		"zh-Hans", "zh-Hant", "zh-HK", "en", "ja", "de", "es", "pt", "ru", "ar", "th", "tr", "vi",
		"zh-CN", "zh-TW",
	}
	for _, lang := range langs {
		got := persistedSettingsDTO{Language: lang}.toSettings().language
		if got != lang {
			t.Errorf("language %q sanitized to %q, want preserved", lang, got)
		}
	}

	if got := (persistedSettingsDTO{Language: "  日本語  "}).toSettings().language; got != "日本語" {
		t.Errorf("trimmed language = %q, want 日本語", got)
	}
	for _, bad := range []string{"", "Klingon", "zh"} {
		got := persistedSettingsDTO{Language: bad}.toSettings().language
		if got != "跟随系统" {
			t.Errorf("language %q sanitized to %q, want fallback 跟随系统", bad, got)
		}
	}
	if strings.TrimSpace(defaultUISettings().language) != "跟随系统" {
		t.Fatalf("default language = %q, want 跟随系统", defaultUISettings().language)
	}
}

// newRound58StartupApp builds a headless app whose player accepts launches
// without opening a native window or touching the network.
func newRound58StartupApp(t *testing.T) *app {
	t.Helper()
	a := newApp()
	t.Cleanup(a.shutdown)
	a.settings.language = "简体中文"
	a.settings.defaultPlayer = "自动 1"
	a.disableVideoOpen = true
	return a
}

// TestRound58MainMaybePlayOnLaunchRecently verifies the "recently" source plays
// the newest recent entry at most once.
func TestRound58MainMaybePlayOnLaunchRecently(t *testing.T) {
	a := newRound58StartupApp(t)
	a.settings.playOnLaunch = true
	a.settings.launchPlaySource = "recently"
	ch := model.Channel{model.KeyName: "最近频道", model.KeyURL: "http://example.test/recent.m3u8"}
	a.recentPlayed = []model.RecentlyPlay{{ConfigID: "cfg-1", Channel: ch}}

	if !a.maybePlayOnLaunch() {
		t.Fatal("expected startup auto-play from recent history")
	}
	if !a.startupAutoPlayed {
		t.Fatal("startupAutoPlayed must be marked after launch")
	}
	if a.player.channel == nil || a.player.channel.Name() != "最近频道" {
		t.Fatalf("player channel = %v, want 最近频道", a.player.channel)
	}
	if a.player.configID != "cfg-1" {
		t.Fatalf("player configID = %q, want cfg-1", a.player.configID)
	}
	if a.maybePlayOnLaunch() {
		t.Fatal("startup auto-play must run at most once")
	}
}

// TestRound58MainMaybePlayOnLaunchFavoriteAndConfig verifies the "favorite" and
// "config" sources both pick a playable channel.
func TestRound58MainMaybePlayOnLaunchFavoriteAndConfig(t *testing.T) {
	t.Run("favorite", func(t *testing.T) {
		a := newRound58StartupApp(t)
		a.settings.playOnLaunch = true
		a.settings.launchPlaySource = "favorite"
		favCh := model.Channel{model.KeyName: "收藏频道", model.KeyURL: "http://example.test/fav.m3u8"}
		a.favorites = []model.Favorite{{Key: "fav-1", Channel: favCh}}

		if !a.maybePlayOnLaunch() {
			t.Fatal("expected startup auto-play from favorites")
		}
		if a.player.channel == nil || a.player.channel.Name() != "收藏频道" {
			t.Fatalf("player channel = %v, want 收藏频道", a.player.channel)
		}
	})

	t.Run("config", func(t *testing.T) {
		a := newRound58StartupApp(t)
		a.settings.playOnLaunch = true
		a.settings.launchPlaySource = "config"
		cfg := a.activeConfig()
		if cfg == nil || len(cfg.Channels) == 0 {
			t.Fatal("demo app must expose an active config with channels")
		}
		want := cfg.Channels[0]
		for _, c := range cfg.Channels {
			if strings.TrimSpace(c.URL()) != "" {
				want = c
				break
			}
		}

		if !a.maybePlayOnLaunch() {
			t.Fatal("expected startup auto-play from the active config")
		}
		if a.player.channel == nil || a.player.channel.Name() != want.Name() {
			t.Fatalf("player channel = %v, want %q", a.player.channel, want.Name())
		}
		if a.player.configID != cfg.ID {
			t.Fatalf("player configID = %q, want %q", a.player.configID, cfg.ID)
		}
	})

	t.Run("config_skips_banned_group", func(t *testing.T) {
		a := newRound58StartupApp(t)
		a.settings.playOnLaunch = true
		a.settings.launchPlaySource = "config"
		cfg := a.activeConfig()
		if cfg == nil || len(cfg.Channels) < 2 {
			t.Fatal("demo app must expose at least two channels")
		}
		cfg.BanCategoryList = []string{cfg.Channels[0].Group()}
		want := cfg.Channels[1]

		if !a.maybePlayOnLaunch() {
			t.Fatal("expected startup auto-play to skip the banned group")
		}
		if a.player.channel == nil || a.player.channel.Name() != want.Name() {
			t.Fatalf("player channel = %v, want first visible channel %q", a.player.channel, want.Name())
		}
	})

	t.Run("config_prefers_last_played", func(t *testing.T) {
		a := newRound58StartupApp(t)
		a.settings.playOnLaunch = true
		a.settings.launchPlaySource = "config"
		cfg := a.activeConfig()
		if cfg == nil {
			t.Fatal("demo app must expose an active config")
		}
		last := model.Channel{model.KeyName: "上次播放", model.KeyURL: "http://example.test/last.m3u8"}
		a.recentPlayed = []model.RecentlyPlay{
			{ConfigID: "cfg-other", Channel: model.Channel{model.KeyName: "其他配置", model.KeyURL: "http://example.test/other.m3u8"}},
			{ConfigID: cfg.ID, Channel: last},
		}

		if !a.maybePlayOnLaunch() {
			t.Fatal("expected startup auto-play of the config's last-played channel")
		}
		if a.player.channel == nil || a.player.channel.Name() != "上次播放" {
			t.Fatalf("player channel = %v, want 上次播放", a.player.channel)
		}
	})
}

// TestRound58MainMaybePlayOnLaunchEmptyAndDisabled verifies empty sources are
// graceful no-ops and disabled auto-play never marks the once-only latch.
func TestRound58MainMaybePlayOnLaunchEmptyAndDisabled(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		a := newRound58StartupApp(t)
		a.settings.playOnLaunch = false
		a.recentPlayed = []model.RecentlyPlay{{ConfigID: "cfg-1", Channel: model.Channel{model.KeyName: "X", model.KeyURL: "http://example.test/x.m3u8"}}}
		if a.maybePlayOnLaunch() {
			t.Fatal("disabled playOnLaunch must not launch")
		}
		if a.startupAutoPlayed {
			t.Fatal("disabled playOnLaunch must not consume the once-only latch")
		}
	})

	for _, source := range []string{"recently", "favorite"} {
		t.Run("empty_"+source, func(t *testing.T) {
			a := newRound58StartupApp(t)
			a.settings.playOnLaunch = true
			a.settings.launchPlaySource = source
			a.recentPlayed = nil
			a.favorites = nil
			if a.maybePlayOnLaunch() {
				t.Fatalf("empty %s source must not launch", source)
			}
			if !a.startupAutoPlayed {
				t.Fatal("empty source must still consume the once-only latch")
			}
			if a.player.channel != nil {
				t.Fatalf("empty source must not set a player channel, got %v", a.player.channel)
			}
		})
	}

	t.Run("empty_config", func(t *testing.T) {
		a := newRound58StartupApp(t)
		a.settings.playOnLaunch = true
		a.settings.launchPlaySource = "config"
		a.configs = nil
		a.activeConfigID = ""
		if a.maybePlayOnLaunch() {
			t.Fatal("missing active config must not launch")
		}
		if a.player.channel != nil {
			t.Fatalf("missing active config must not set a player channel, got %v", a.player.channel)
		}
	})
}

// TestRound58MainBrowserSplitHooks verifies the shared window hooks used by the
// upcoming browser_window.go / split_window.go are nil-safe and wired through
// setWindowHooks.
func TestRound58MainBrowserSplitHooks(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	// No hooks bound: both openers are safe no-ops.
	a.openBrowserWindow()
	a.openSplitWindow()
	if a.hasBrowserWindow() || a.hasSplitWindow() {
		t.Fatal("unbound hooks must report unavailable")
	}

	var calls []string
	a.setWindowHooks(windowHooks{
		openBrowser:  func() { calls = append(calls, "open-browser") },
		closeBrowser: func() { calls = append(calls, "close-browser") },
		openSplit:    func() { calls = append(calls, "open-split") },
		closeSplit:   func() { calls = append(calls, "close-split") },
	})
	if !a.hasBrowserWindow() || !a.hasSplitWindow() {
		t.Fatal("setWindowHooks must expose browser and split hooks")
	}
	a.openBrowserWindow()
	a.openSplitWindow()

	a.dispatchMu.RLock()
	closeBrowser, closeSplit := a.closeBrowserFn, a.closeSplitFn
	a.dispatchMu.RUnlock()
	if closeBrowser != nil {
		closeBrowser()
	}
	if closeSplit != nil {
		closeSplit()
	}

	want := []string{"open-browser", "open-split", "close-browser", "close-split"}
	if len(calls) != len(want) {
		t.Fatalf("hook calls = %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("hook calls = %v, want %v", calls, want)
		}
	}
}

// TestRound58MainStartupDualTrackAndDesktopSettingsRoundtrip verifies every new
// APTV Ch. 13.1 desktop setting survives toDTO → JSON → toSettings and lands on
// the live app through applyPersistedSettings.
func TestRound58MainStartupDualTrackAndDesktopSettingsRoundtrip(t *testing.T) {
	s := defaultUISettings()
	s.subMainBold = false
	s.subBgMode = "blur"
	s.subBgColor = "#112233"
	s.subOutlineColor = "#445566"
	s.subOrigTextColor = "#778899"
	s.subOrigBold = true
	s.subOrigBgColor = "#AABBCC"
	s.subOrigBgOpacity = 0.25
	s.subOrigOutlineWidth = 2.5
	s.subOrigOutlineColor = "#DDEEFF"
	s.playbackVolume = 0.35
	s.videoQualityEnhancement = true
	s.videoFrameInterpolation = true
	s.forceAVSync = true
	s.selectProxyID = "px-1"
	s.subDeepLCustom = true
	s.subMTranCustom = true
	s.showBlankConfigTip = false
	s.addConfigAdvancedExpanded = true
	s.themeColor = "#FF5500"

	data, err := json.Marshal(s.toDTO(220, false))
	if err != nil {
		t.Fatalf("marshal settings DTO: %v", err)
	}
	var dto persistedSettingsDTO
	if err := json.Unmarshal(data, &dto); err != nil {
		t.Fatalf("unmarshal settings DTO: %v", err)
	}
	a := newApp()
	defer a.shutdown()
	a.applyPersistedSettings(dto)
	got := a.settings

	if got.subMainBold {
		t.Fatal("subMainBold=false did not round-trip")
	}
	if got.subBgMode != "blur" {
		t.Fatalf("subBgMode = %q, want blur", got.subBgMode)
	}
	if got.subBgColor != "#112233" || got.subOutlineColor != "#445566" ||
		got.subOrigTextColor != "#778899" || got.subOrigBgColor != "#AABBCC" || got.subOrigOutlineColor != "#DDEEFF" {
		t.Fatalf("subtitle colours did not round-trip: %+v", got)
	}
	if !got.subOrigBold {
		t.Fatal("subOrigBold=true did not round-trip")
	}
	if got.subOrigBgOpacity != 0.25 {
		t.Fatalf("subOrigBgOpacity = %v, want 0.25", got.subOrigBgOpacity)
	}
	if got.subOrigOutlineWidth != 2.5 {
		t.Fatalf("subOrigOutlineWidth = %v, want 2.5", got.subOrigOutlineWidth)
	}
	if got.playbackVolume != 0.35 {
		t.Fatalf("playbackVolume = %v, want 0.35", got.playbackVolume)
	}
	if !got.videoQualityEnhancement || !got.videoFrameInterpolation || !got.forceAVSync {
		t.Fatalf("desktop enhancement flags did not round-trip: %+v", got)
	}
	if got.selectProxyID != "px-1" {
		t.Fatalf("selectProxyID = %q, want px-1", got.selectProxyID)
	}
	if !got.subDeepLCustom || !got.subMTranCustom {
		t.Fatal("provider override flags did not round-trip")
	}
	if got.showBlankConfigTip {
		t.Fatal("showBlankConfigTip=false did not round-trip")
	}
	if !got.addConfigAdvancedExpanded {
		t.Fatal("addConfigAdvancedExpanded=true did not round-trip")
	}
	if got.themeColor != "#FF5500" {
		t.Fatalf("themeColor = %q, want #FF5500", got.themeColor)
	}

	// The live snapshot carries the same values into the next store write.
	snap := a.toPersistedSettings()
	if snap.SubMainBold == nil || *snap.SubMainBold ||
		snap.PlaybackVolume == nil || *snap.PlaybackVolume != 0.35 ||
		snap.SubOrigBgOpacity == nil || *snap.SubOrigBgOpacity != 0.25 ||
		snap.SubOrigOutlineWidth == nil || *snap.SubOrigOutlineWidth != 2.5 ||
		snap.ShowBlankConfigTip == nil || *snap.ShowBlankConfigTip {
		t.Fatalf("toPersistedSettings snapshot mismatch: %+v", snap)
	}
}

// TestRound58MainStartupDualTrackOmittedDefaults verifies a legacy settings blob
// without the new keys keeps the APTV Ch. 13.1 defaults instead of zero values.
func TestRound58MainStartupDualTrackOmittedDefaults(t *testing.T) {
	var dto persistedSettingsDTO
	if err := json.Unmarshal([]byte(`{"appearance":"深色"}`), &dto); err != nil {
		t.Fatalf("unmarshal legacy DTO: %v", err)
	}
	got := dto.toSettings()

	if !got.subMainBold {
		t.Fatal("omitted subMainBold must stay true")
	}
	if got.subBgMode != "color" {
		t.Fatalf("omitted subBgMode = %q, want color", got.subBgMode)
	}
	if got.subOrigBgOpacity != 1.0 {
		t.Fatalf("omitted subOrigBgOpacity = %v, want 1.0", got.subOrigBgOpacity)
	}
	if got.subOrigOutlineWidth != 0.5 {
		t.Fatalf("omitted subOrigOutlineWidth = %v, want 0.5", got.subOrigOutlineWidth)
	}
	if got.playbackVolume != 1.0 {
		t.Fatalf("omitted playbackVolume = %v, want 1.0", got.playbackVolume)
	}
	if !got.showBlankConfigTip {
		t.Fatal("omitted showBlankConfigTip must stay true")
	}
	if got.subBgColor != "" || got.subOutlineColor != "" || got.subOrigTextColor != "" ||
		got.subOrigBgColor != "" || got.subOrigOutlineColor != "" {
		t.Fatalf("omitted subtitle colours must stay empty: %+v", got)
	}
	if got.enhancedSystemPlayer {
		t.Fatal("omitted enhancedSystemPlayer must stay false")
	}
	if got.subLLMEnableCtx {
		t.Fatal("omitted subLLMEnableCtx must stay false")
	}
	if got.subBgOpacity != 1.0 {
		t.Fatalf("omitted subBgOpacity = %v, want 1.0", got.subBgOpacity)
	}
	if got.selectProxyID != "" || got.themeColor != "" {
		t.Fatalf("omitted selectProxyID/themeColor must stay empty: %+v", got)
	}
}

// TestRound58MainStartupDualTrackSanitizationBounds verifies the APTV clamps for
// the new desktop settings: playTimeout 1-99, previewConcurrency -1..99 allowed,
// playback/subtitle opacity 0-1, outline width 0-5, enum and hex fallbacks.
func TestRound58MainStartupDualTrackSanitizationBounds(t *testing.T) {
	low := persistedSettingsDTO{
		PlayTimeout:         0,
		PreviewConcurrency:  -5,
		PlaybackVolume:      ptrFloat(-2),
		SubOrigBgOpacity:    ptrFloat(-0.5),
		SubOrigOutlineWidth: ptrFloat(-1),
		SubBgMode:           "rainbow",
		SubBgColor:          "not-a-color",
		SubOutlineColor:     "#12",
		SubOrigTextColor:    "red",
	}
	got := low.toSettings()
	if got.playTimeout != 1 {
		t.Fatalf("playTimeout=0 clamped to %v, want 1", got.playTimeout)
	}
	if got.previewConcurrency != -1 {
		t.Fatalf("previewConcurrency=-5 clamped to %v, want -1", got.previewConcurrency)
	}
	if got.playbackVolume != 0 {
		t.Fatalf("playbackVolume=-2 clamped to %v, want 0", got.playbackVolume)
	}
	if got.subOrigBgOpacity != 0 {
		t.Fatalf("subOrigBgOpacity=-0.5 clamped to %v, want 0", got.subOrigBgOpacity)
	}
	if got.subOrigOutlineWidth != 0 {
		t.Fatalf("subOrigOutlineWidth=-1 clamped to %v, want 0", got.subOrigOutlineWidth)
	}
	if got.subBgMode != "color" {
		t.Fatalf("invalid subBgMode = %q, want fallback color", got.subBgMode)
	}
	if got.subBgColor != "" || got.subOutlineColor != "" || got.subOrigTextColor != "" {
		t.Fatalf("invalid colours must fall back to empty: %+v", got)
	}

	high := persistedSettingsDTO{
		PlayTimeout:         1234,
		PreviewConcurrency:  500,
		PlaybackVolume:      ptrFloat(9),
		SubOrigBgOpacity:    ptrFloat(3),
		SubOrigOutlineWidth: ptrFloat(42),
		SubBgMode:           "transparent",
	}
	gotHigh := high.toSettings()
	if gotHigh.playTimeout != 99 {
		t.Fatalf("playTimeout=1234 clamped to %v, want 99", gotHigh.playTimeout)
	}
	if gotHigh.previewConcurrency != 99 {
		t.Fatalf("previewConcurrency=500 clamped to %v, want 99", gotHigh.previewConcurrency)
	}
	if gotHigh.playbackVolume != 1 {
		t.Fatalf("playbackVolume=9 clamped to %v, want 1", gotHigh.playbackVolume)
	}
	if gotHigh.subOrigBgOpacity != 1 {
		t.Fatalf("subOrigBgOpacity=3 clamped to %v, want 1", gotHigh.subOrigBgOpacity)
	}
	if gotHigh.subOrigOutlineWidth != 5 {
		t.Fatalf("subOrigOutlineWidth=42 clamped to %v, want 5", gotHigh.subOrigOutlineWidth)
	}
	if gotHigh.subBgMode != "transparent" {
		t.Fatalf("subBgMode = %q, want transparent", gotHigh.subBgMode)
	}

	// -1 is the APTV "不限" preview concurrency and must survive untouched.
	if got := (persistedSettingsDTO{PreviewConcurrency: -1}).toSettings().previewConcurrency; got != -1 {
		t.Fatalf("previewConcurrency=-1 = %v, want -1 (unlimited)", got)
	}
	// toDTO clamps live values identically.
	live := defaultUISettings()
	live.playTimeout = 0
	live.previewConcurrency = -9
	live.playbackVolume = 2
	dto := live.toDTO(200, false)
	if dto.PlayTimeout != 1 || dto.PreviewConcurrency != -1 || dto.PlaybackVolume == nil || *dto.PlaybackVolume != 1 {
		t.Fatalf("toDTO clamps = timeout %v concurrency %v volume %v", dto.PlayTimeout, dto.PreviewConcurrency, dto.PlaybackVolume)
	}
}

func ptrFloat(v float64) *float64 { return &v }

// TestRound58MainStartupLazyConfigLoading covers Perf #1: cold start lists
// metadata summaries only, keeps ChannelCount accurate, and hydrates exactly the
// active config before other configs are opened or exported.
func TestRound58MainStartupLazyConfigLoading(t *testing.T) {
	st := openMemoryStore(t)

	cfgA := &model.Config{
		ID:    "cfg-lazy-a",
		Title: "配置甲",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "甲-1", model.KeyURL: "http://example.test/a1.m3u8"},
		},
	}
	cfgA.NormalizeDefaults()
	prepA, err := store.PrepareConfigSaveNormalized(cfgA)
	if err != nil {
		t.Fatalf("prepare cfgA: %v", err)
	}
	if err := st.SavePreparedConfig(prepA); err != nil {
		t.Fatalf("save cfgA: %v", err)
	}

	cfgB := &model.Config{
		ID:    "cfg-lazy-b",
		Title: "配置乙",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "乙-1", model.KeyURL: "http://example.test/b1.m3u8"},
			{model.KeyName: "乙-2", model.KeyURL: "http://example.test/b2.m3u8"},
		},
	}
	cfgB.NormalizeDefaults()
	prepB, err := store.PrepareConfigSaveNormalized(cfgB)
	if err != nil {
		t.Fatalf("prepare cfgB: %v", err)
	}
	if err := st.SavePreparedAndSelectConfig(prepB); err != nil {
		t.Fatalf("save/select cfgB: %v", err)
	}

	a := newAppWithStore(st)
	defer a.shutdown()

	if len(a.configs) != 2 {
		t.Fatalf("cold start listed %d configs, want 2", len(a.configs))
	}
	if a.activeConfigID != cfgB.ID {
		t.Fatalf("activeConfigID = %q, want %q", a.activeConfigID, cfgB.ID)
	}
	gotA := a.findConfigByID(cfgA.ID)
	gotB := a.findConfigByID(cfgB.ID)
	if gotA == nil || gotB == nil {
		t.Fatal("cold start lost a config summary")
	}
	// The active config is hydrated on boot; the other stays a summary with an
	// accurate metadata channel count.
	if len(gotB.Channels) != 2 || !a.channelsLoaded[cfgB.ID] {
		t.Fatalf("active config not hydrated: channels=%d loaded=%v", len(gotB.Channels), a.channelsLoaded[cfgB.ID])
	}
	if len(gotA.Channels) != 0 || a.channelsLoaded[cfgA.ID] {
		t.Fatalf("inactive config must stay lazy: channels=%d loaded=%v", len(gotA.Channels), a.channelsLoaded[cfgA.ID])
	}
	if gotA.ChannelCount != 1 {
		t.Fatalf("summary ChannelCount = %d, want 1 (metadata preserved)", gotA.ChannelCount)
	}

	// Selecting the lazy config hydrates it before the page renders.
	if err := a.selectConfig(cfgA.ID); err != nil {
		t.Fatalf("selectConfig(cfgA): %v", err)
	}
	if len(gotA.Channels) != 1 || !a.channelsLoaded[cfgA.ID] {
		t.Fatalf("selectConfig did not hydrate cfgA: channels=%d", len(gotA.Channels))
	}

	// ensureAllActiveConfigsLoaded loads everything for aggregate features.
	a.channelsLoaded = nil
	gotA.Channels = nil
	gotB.Channels = nil
	a.ensureAllActiveConfigsLoaded()
	if len(gotA.Channels) != 1 || len(gotB.Channels) != 2 {
		t.Fatalf("ensureAllActiveConfigsLoaded = (%d, %d), want (1, 2)", len(gotA.Channels), len(gotB.Channels))
	}

	// A metadata-only save never persists an empty channel list over SQLite.
	gotB.Channels = nil
	a.channelsLoaded = nil
	metaOnly := *gotB
	metaOnly.Title = "配置乙改名"
	if err := a.saveAndActivateConfig(&metaOnly, false); err != nil {
		t.Fatalf("saveAndActivateConfig metadata-only: %v", err)
	}
	if len(gotB.Channels) != 2 {
		t.Fatalf("metadata save dropped channels: %d", len(gotB.Channels))
	}
	if fresh, err := st.GetConfig(cfgB.ID); err != nil || len(fresh.Channels) != 2 || fresh.Title != "配置乙改名" {
		t.Fatalf("persisted config = %+v err=%v", fresh, err)
	}
}

// TestRound58MainStartupLazyMergeMembers verifies merge member hydration: a
// merge build must never run against summary-only upstream configs.
func TestRound58MainStartupLazyMergeMembers(t *testing.T) {
	st := openMemoryStore(t)

	member := &model.Config{
		ID:        "cfg-lazy-member",
		Title:     "上游成员",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "http://example.test/member.m3u8",
		Channels: []model.Channel{
			{model.KeyName: "成员-1", model.KeyURL: "http://example.test/m1.m3u8"},
		},
	}
	member.NormalizeDefaults()
	prepMember, err := store.PrepareConfigSaveNormalized(member)
	if err != nil {
		t.Fatalf("prepare member: %v", err)
	}
	if err := st.SavePreparedConfig(prepMember); err != nil {
		t.Fatalf("save member: %v", err)
	}

	mergeCfg := &model.Config{
		ID:             "cfg-lazy-merge",
		Title:          "聚合配置",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{member.ID},
		Channels: []model.Channel{
			{model.KeyName: "成员-1", model.KeyURL: "http://example.test/m1.m3u8"},
		},
	}
	mergeCfg.NormalizeDefaults()
	prepMerge, err := store.PrepareConfigSaveNormalized(mergeCfg)
	if err != nil {
		t.Fatalf("prepare merge: %v", err)
	}
	if err := st.SavePreparedAndSelectConfig(prepMerge); err != nil {
		t.Fatalf("save/select merge: %v", err)
	}

	a := newAppWithStore(st)
	defer a.shutdown()

	gotMember := a.findConfigByID(member.ID)
	if gotMember == nil {
		t.Fatal("member summary missing")
	}
	if len(gotMember.Channels) != 0 {
		t.Fatalf("member should start lazy, got %d channels", len(gotMember.Channels))
	}

	jobs := a.mergeMemberRefreshJobs(a.findConfigByID(mergeCfg.ID))
	if len(jobs) != 1 || jobs[0].id != member.ID {
		t.Fatalf("merge member refresh jobs = %+v, want one for %s", jobs, member.ID)
	}
	if len(gotMember.Channels) != 1 || !a.channelsLoaded[member.ID] {
		t.Fatalf("merge member not hydrated: channels=%d", len(gotMember.Channels))
	}
	if jobs[0].baseSnap == nil || len(jobs[0].baseSnap.Channels) != 1 {
		t.Fatalf("member refresh baseline missing channels: %+v", jobs[0].baseSnap)
	}
}

// TestRound58MainStartupChannelPreferenceMaps covers the APTV Ch. 13.1 per-channel
// ASR/audio-track maps persisted in kv_settings across restarts.
func TestRound58MainStartupChannelPreferenceMaps(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()

	if got := a.persistedChannelASRModel("ch-x"); got != "" {
		t.Fatalf("unset channel ASR model = %q, want empty", got)
	}
	a.setPersistedChannelASRModel("ch-x", "english")
	a.setPersistedChannelAudioTrack("ch-x", 2)

	restarted := newAppWithStore(st)
	defer restarted.shutdown()
	if got := restarted.persistedChannelASRModel("ch-x"); got != "english" {
		t.Fatalf("restarted channel ASR model = %q, want english", got)
	}
	if idx, ok := restarted.persistedChannelAudioTrack("ch-x"); !ok || idx != 2 {
		t.Fatalf("restarted audio track = (%d, %v), want (2, true)", idx, ok)
	}

	// Clearing restores the app-wide defaults and stays cleared after a restart.
	restarted.setPersistedChannelASRModel("ch-x", "")
	restarted.setPersistedChannelAudioTrack("ch-x", -1)
	if _, ok := restarted.persistedChannelAudioTrack("ch-x"); ok {
		t.Fatal("negative track index must clear the override")
	}
	again := newAppWithStore(st)
	defer again.shutdown()
	if got := again.persistedChannelASRModel("ch-x"); got != "" {
		t.Fatalf("cleared channel ASR model = %q after restart", got)
	}
	if _, ok := again.persistedChannelAudioTrack("ch-x"); ok {
		t.Fatal("cleared audio track survived a restart")
	}
}

// TestRound58MainStartupTranslatorSourceLang covers APTV Ch. 14.1 L2778: a local
// ASR model with a known language drives the translation source language.
func TestRound58MainStartupTranslatorSourceLang(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	for _, tc := range []struct {
		model string
		want  string
	}{
		{"", "auto"},
		{"未选择", "auto"},
		{"中文流式", "zh"},
		{"英语流式", "en"},
		{"粤语", "yue"},
		{"日语", "ja"},
	} {
		a.settings.asrModelName = tc.model
		if got := a.buildTranslatorConfig().SourceLang; got != tc.want {
			t.Errorf("SourceLang for %q = %q, want %q", tc.model, got, tc.want)
		}
	}
}

// TestRound58MainStartupIPv6DetectorWired verifies the per-app AAAA/IPv6 detector
// behind the channel badges answers literals without I/O and is shared per app.
func TestRound58MainStartupIPv6DetectorWired(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	det := a.ipv6Detector()
	if det == nil {
		t.Fatal("app's IPv6 detector must be created on first use")
	}
	if again := a.ipv6Detector(); again != det {
		t.Fatal("IPv6 detector must be shared per app")
	}
	if _, known := det.CachedHasIPv6("http://ipv6.example.test/live.m3u8"); known {
		t.Fatal("fresh detector must not report a cached answer for a domain")
	}
	if has, known := det.CachedHasIPv6("http://[2409:8087::1]/live/1.m3u8"); !known || !has {
		t.Fatalf("literal IPv6 cached answer = (%v, %v), want (true, true)", has, known)
	}

	a.settings.showIPv6Icon = true
	ch := model.Channel{model.KeyName: "IPv6 频道", model.KeyURL: "http://[2409:8087::1]/live/1.m3u8"}
	if !a.channelShowsIPv6Badge(ch) {
		t.Fatal("literal IPv6 channel must show the IPv6 badge")
	}
	a.settings.showIPv6Icon = false
	if a.channelShowsIPv6Badge(ch) {
		t.Fatal("IPv6 badge must honor the showIPv6Icon setting")
	}
}
