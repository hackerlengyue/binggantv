package main

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/subtitle"
)

func TestRound56SettingsAudit1_CorruptSubTextColorDoesNotPanic(t *testing.T) {
	// Valid hex formats pass through (trimmed).
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"#fff", "#fff"},
		{" #ABCD ", "#ABCD"},
		{"#FDE047", "#FDE047"},
		{"#112233aa", "#112233aa"},
	} {
		if got := sanitizeSettingsHexColor(tc.in, "#FFFFFF"); got != tc.want {
			t.Errorf("sanitizeSettingsHexColor(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Corrupt / non-hex colors fall back cleanly in sanitizeSettingsHexColor, toDTO, toSettings, KV load, and UI render.
	badInputs := []string{"white", "#GGGGGG", "", "   ", "FFFFFF", "#12", "#12345", "#1234567", "#123456789", "rgb(255,0,0)"}
	for _, bad := range badInputs {
		if got := sanitizeSettingsHexColor(bad, "#FFFFFF"); got != "#FFFFFF" {
			t.Errorf("sanitizeSettingsHexColor(%q) = %q, want #FFFFFF", bad, got)
		}

		s := defaultUISettings()
		s.subTextColor = bad
		dto := s.toDTO(200, false)
		if dto.SubTextColor != "#FFFFFF" {
			t.Errorf("toDTO(%q).SubTextColor = %q, want #FFFFFF", bad, dto.SubTextColor)
		}

		rawDTO := persistedSettingsDTO{SubTextColor: bad}
		if got := rawDTO.toSettings().subTextColor; got != "#FFFFFF" {
			t.Errorf("toSettings(%q).subTextColor = %q, want #FFFFFF", bad, got)
		}
	}

	// Corrupt KV JSON on startup loads safely and renders Settings -> 字幕样式 preview without panicking.
	st := openMemoryStore(t)
	if err := st.SetSetting(kvKeyUIState, `{"subTextColor":"white"}`); err != nil {
		t.Fatalf("SetSetting(ui_state): %v", err)
	}
	a := newAppWithStore(st)
	defer a.shutdown()
	a.settings.language = "zh-Hans"
	if a.settings.subTextColor != "#FFFFFF" {
		t.Fatalf("loaded corrupt KV subTextColor = %q, want #FFFFFF", a.settings.subTextColor)
	}

	// Even an in-memory corrupt subTextColor must NOT panic when rendering the substyle sheet.
	for _, bad := range []string{"white", "#GGGGGG", ""} {
		a.settings.subTextColor = bad
		a.settingsCategoryID = "ai"
		a.settingsSubSheet = "substyle"
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("settingsWindowView panicked on corrupt in-memory subTextColor %q: %v", bad, r)
				}
			}()
			v := ui.NewTester(a.settingsWindowView, 840, 720)
			v.Frame()
			if !v.HasText("字幕样式") {
				t.Fatalf("substyle sheet did not render for %q; texts=%q", bad, v.Texts())
			}
		}()
		if a.settings.subTextColor != "#FFFFFF" {
			t.Fatalf("after rendering substyle sheet with %q, subTextColor = %q, want #FFFFFF", bad, a.settings.subTextColor)
		}
	}
}

func TestRound56SettingsAudit1_SubBgOpacityZeroPersistsAndLegacyDefaults(t *testing.T) {
	// 1. Explicit 0 survives toDTO -> JSON marshal -> JSON unmarshal into default DTO -> toSettings.
	s := defaultUISettings()
	s.subBgOpacity = 0
	dto := s.toDTO(200, false)
	if dto.SubBgOpacity == nil || *dto.SubBgOpacity != 0 {
		t.Fatalf("toDTO SubBgOpacity = %v, want &0", dto.SubBgOpacity)
	}
	raw, err := json.Marshal(dto)
	if err != nil {
		t.Fatalf("json.Marshal(dto): %v", err)
	}
	if !strings.Contains(string(raw), `"subBgOpacity":0`) {
		t.Fatalf("marshaled JSON omitted explicit subBgOpacity=0: %s", string(raw))
	}

	// Unmarshal into a pre-populated default DTO (exact loadPersistedStateFromStore path).
	loadedDTO := defaultUISettings().toDTO(200, false)
	if err := json.Unmarshal(raw, &loadedDTO); err != nil {
		t.Fatalf("json.Unmarshal into default DTO: %v", err)
	}
	if got := loadedDTO.toSettings().subBgOpacity; got != 0 {
		t.Fatalf("round-tripped subBgOpacity = %v, want 0", got)
	}

	// 2. Full store round-trip across app restart preserves subBgOpacity == 0.
	st := openMemoryStore(t)
	a1 := newAppWithStore(st)
	a1.settings.subBgOpacity = 0
	if err := a1.persistUIState(); err != nil {
		t.Fatalf("persistUIState: %v", err)
	}
	a1.shutdown()

	a2 := newAppWithStore(st)
	defer a2.shutdown()
	if a2.settings.subBgOpacity != 0 {
		t.Fatalf("restarted app subBgOpacity = %v, want 0", a2.settings.subBgOpacity)
	}

	// 3. Legacy JSON omitting subBgOpacity defaults to 1.0 (APTV Ch. 13.1).
	var zeroDTO persistedSettingsDTO
	if err := json.Unmarshal([]byte(`{"appearance":"深色"}`), &zeroDTO); err != nil {
		t.Fatalf("unmarshal legacy JSON: %v", err)
	}
	if zeroDTO.SubBgOpacity != nil {
		t.Fatalf("expected nil SubBgOpacity for legacy JSON, got %v", *zeroDTO.SubBgOpacity)
	}
	if got := zeroDTO.toSettings().subBgOpacity; got != 1 {
		t.Fatalf("legacy zeroDTO.toSettings().subBgOpacity = %v, want 1", got)
	}

	stLegacy := openMemoryStore(t)
	if err := stLegacy.SetSetting(kvKeyUIState, `{"appearance":"深色","subTextColor":"#FDE047"}`); err != nil {
		t.Fatalf("SetSetting legacy: %v", err)
	}
	aLegacy := newAppWithStore(stLegacy)
	defer aLegacy.shutdown()
	if aLegacy.settings.subBgOpacity != 1 {
		t.Fatalf("legacy startup subBgOpacity = %v, want 1", aLegacy.settings.subBgOpacity)
	}

	// 4. NaN / Inf / out-of-range pointer values sanitize safely.
	nanVal := math.NaN()
	infVal := math.Inf(1)
	negVal := -0.5
	overVal := 1.8
	if got := (persistedSettingsDTO{SubBgOpacity: &nanVal}).toSettings().subBgOpacity; got != 1 {
		t.Fatalf("NaN subBgOpacity = %v, want 1", got)
	}
	if got := (persistedSettingsDTO{SubBgOpacity: &infVal}).toSettings().subBgOpacity; got != 1 {
		t.Fatalf("+Inf subBgOpacity = %v, want 1", got)
	}
	if got := (persistedSettingsDTO{SubBgOpacity: &negVal}).toSettings().subBgOpacity; got != 0 {
		t.Fatalf("negative subBgOpacity = %v, want 0", got)
	}
	if got := (persistedSettingsDTO{SubBgOpacity: &overVal}).toSettings().subBgOpacity; got != 1 {
		t.Fatalf(">1 subBgOpacity = %v, want 1", got)
	}
}

func TestRound56SettingsAudit1_AllFalseTabVisibilityRestoresChannelTab(t *testing.T) {
	st := openMemoryStore(t)
	if err := st.SetSetting(kvKeyUIState, `{"showChannelTab":false,"showFavoriteTab":false,"showConfigTab":false,"showSearchTab":false,"defaultTab":"配置"}`); err != nil {
		t.Fatalf("SetSetting all-false tabs: %v", err)
	}
	a := newAppWithStore(st)
	defer a.shutdown()

	if !a.settings.showChannelTab {
		t.Fatal("all-false tab visibility did not restore showChannelTab = true")
	}
	if a.settings.defaultTab != "频道" {
		t.Fatalf("all-false tab visibility defaultTab = %q, want \"频道\"", a.settings.defaultTab)
	}
	if a.activeTab != "home" {
		t.Fatalf("startup activeTab = %q, want \"home\"", a.activeTab)
	}

	// When only 搜索 is visible and defaultTab points to hidden 频道, defaultTab falls back to 搜索.
	st2 := openMemoryStore(t)
	if err := st2.SetSetting(kvKeyUIState, `{"showChannelTab":false,"showFavoriteTab":false,"showConfigTab":false,"showSearchTab":true,"defaultTab":"频道"}`); err != nil {
		t.Fatalf("SetSetting search-only tab: %v", err)
	}
	a2 := newAppWithStore(st2)
	defer a2.shutdown()

	if a2.settings.showChannelTab || !a2.settings.showSearchTab {
		t.Fatalf("expected only search tab visible, got ch=%v search=%v", a2.settings.showChannelTab, a2.settings.showSearchTab)
	}
	if a2.settings.defaultTab != "搜索" {
		t.Fatalf("hidden defaultTab = %q, want \"搜索\"", a2.settings.defaultTab)
	}
	if a2.activeTab != "search" {
		t.Fatalf("startup activeTab = %q, want \"search\"", a2.activeTab)
	}
}

func TestRound56SettingsAudit1_NamedProxyHostValidation(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()
	a.settings.language = "zh-Hans"

	badHosts := []string{
		"http://127.0.0.1",
		"https://proxy.example.com",
		"127.0.0.1:7890",
		"proxy.example.com:8080",
		"user@host",
		"user:pass@127.0.0.1",
		"127.0.0.1/x",
		"127.0.0.1\\x",
		"127.0.0.1?a=1",
		"127.0.0.1#frag",
		"[127.0.0.1]",
		"[proxy.example.com]",
		"[::1",
		"::1]",
		"[]",
		"[[::1]]",
		"127.0.0.1 bad",
		"127.0.0.1\tbad",
		"127.0.0.1\x00bad",
		"127.0.0.1\x7fbad",
	}
	for _, h := range badHosts {
		a.proxyEditID = ""
		a.proxyFormName = "Bad"
		a.proxyFormType = "HTTP"
		a.proxyFormHost = h
		a.proxyFormPort = "7890"
		a.proxyFormErr = ""
		a.saveUserProxyForm()
		if a.proxyFormErr == "" {
			t.Errorf("saveUserProxyForm accepted invalid host %q", h)
		}
		if len(a.userProxies) != 0 {
			t.Fatalf("invalid host %q was persisted into userProxies: %+v", h, a.userProxies)
		}

		// testUserProxyAsync must also reject corrupt hosts cleanly without dialing.
		badProxy := model.UserProxy{ID: "bad-id", Type: "HTTP", Host: h, Port: "7890"}
		a.testUserProxyAsync(badProxy)
		if got := a.proxyTestResults["bad-id"]; !strings.HasPrefix(got, "失败:") {
			t.Errorf("testUserProxyAsync(%q) result = %q, want prefix \"失败:\"", h, got)
		}
	}

	validCases := []struct {
		rawHost  string
		wantHost string
		pType    string
	}{
		{"127.0.0.1", "127.0.0.1", "HTTP"},
		{" proxy.example.com ", "proxy.example.com", "SOCKS5"},
		{"[::1]", "::1", "HTTP"},
		{"::1", "::1", "SOCKS5"},
		{"fe80::1%en0", "fe80::1%en0", "SOCKS5"},
		{"[fe80::1%en0]", "fe80::1%en0", "HTTP"},
	}
	for i, tc := range validCases {
		a.proxyEditID = ""
		a.proxyFormName = fmt.Sprintf("Valid-%d", i)
		a.proxyFormType = tc.pType
		a.proxyFormHost = tc.rawHost
		a.proxyFormPort = "7890"
		a.proxyFormErr = ""
		a.saveUserProxyForm()
		if a.proxyFormErr != "" {
			t.Errorf("saveUserProxyForm rejected valid host %q: %s", tc.rawHost, a.proxyFormErr)
			continue
		}
		got := a.userProxies[len(a.userProxies)-1]
		if got.Host != tc.wantHost {
			t.Errorf("saved host for %q = %q, want %q", tc.rawHost, got.Host, tc.wantHost)
		}
	}
	if len(a.userProxies) != len(validCases) {
		t.Fatalf("saved proxy count = %d, want %d", len(a.userProxies), len(validCases))
	}
}

func TestRound56SettingsAudit1_LiveSyncGaps(t *testing.T) {
	// (a) Increasing recentlyMax reloads previously hidden persisted recents from SQLite.
	t.Run("recentlyMaxIncreaseReloadsStore", func(t *testing.T) {
		st := openMemoryStore(t)
		for i := range 5 {
			ch := model.Channel{
				model.KeyName: fmt.Sprintf("Recent-%d", i),
				model.KeyURL:  fmt.Sprintf("http://127.0.0.1/recent-%d.m3u8", i),
			}
			ch.EnsureKey()
			if err := st.RecordRecentlyPlayed("cfg-1", ch, 10); err != nil {
				t.Fatalf("RecordRecentlyPlayed(%d): %v", i, err)
			}
		}

		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.language = "zh-Hans"
		a.settings.showRecently = true
		a.settings.recentlyMax = 2
		a.reloadFromStore()
		if len(a.recentPlayed) != 2 {
			t.Fatalf("initial recentPlayed len = %d, want 2", len(a.recentPlayed))
		}

		a.settingsCategoryID = "general"
		a.settingsSubSheet = "tabbar"
		v := ui.NewTester(a.settingsWindowView, 840, 720)
		v.Frame()

		incLabel := "Increase"
		if _, ok := v.Find(incLabel); !ok {
			incLabel = "增加"
		}
		for range 3 {
			if err := v.Click(incLabel); err != nil {
				t.Fatalf("Click(%q) to increase recentlyMax: %v (texts=%q)", incLabel, err, v.Texts())
			}
		}
		v.Frame()

		if a.settings.recentlyMax != 5 {
			t.Fatalf("recentlyMax = %v, want 5", a.settings.recentlyMax)
		}
		if len(a.recentPlayed) != 5 {
			t.Fatalf("after increasing recentlyMax to 5, len(a.recentPlayed) = %d, want 5", len(a.recentPlayed))
		}
	})

	// (b) Changing customHTTPHeaders resets a.uaSession so RANDOM(...) headers regenerate.
	t.Run("customHTTPHeadersResetsUASession", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.language = "zh-Hans"

		const expr = "KankanTest/RANDOM(16)"
		first := a.uaSession.Resolve(expr)
		if again := a.uaSession.Resolve(expr); again != first {
			t.Fatalf("expected cached UA %q, got %q", first, again)
		}

		a.settingsCategoryID = "advanced"
		v := ui.NewTester(a.settingsWindowView, 840, 1200)
		v.Frame()

		if err := v.Click("自定义全局 Header"); err != nil {
			t.Fatalf("focus customHTTPHeaders textarea: %v", err)
		}
		v.Type("X-Test=1")
		v.Frame()

		if !strings.Contains(a.settings.customHTTPHeaders, "X-Test=1") {
			t.Fatalf("customHTTPHeaders did not update via UI: %q", a.settings.customHTTPHeaders)
		}
		after := a.uaSession.Resolve(expr)
		if after == first {
			t.Fatalf("expected uaSession.Reset() after customHTTPHeaders change, still got %q", after)
		}
	})

	// (c) Changing defaultAspect and subtitleSelection live-updates open player preferences and invalidates windows.
	t.Run("defaultAspectAndSubtitleSelectionLiveSync", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.language = "zh-Hans"
		a.settings.defaultAspect = "自动"
		a.settings.subtitleSelection = "自动"
		a.player.aspectIdx = 0
		a.player.subtitleMode = 2 // Active AI live subtitle mode must survive an aspect change!
		invalidations := 0
		a.invalidateAllFn = func() { invalidations++ }

		a.settingsCategoryID = "video"
		v := ui.NewTester(a.settingsWindowView, 840, 1280)
		v.Frame()

		// Change defaultAspect -> 16:9.
		if err := v.Click("自动"); err != nil {
			t.Fatalf("open defaultAspect dropdown: %v", err)
		}
		if err := v.Click("16:9"); err != nil {
			t.Fatalf("select 16:9: %v", err)
		}
		if a.settings.defaultAspect != "16:9" || a.player.aspectIdx != 1 {
			t.Fatalf("defaultAspect=%q aspectIdx=%d, want 16:9 / 1", a.settings.defaultAspect, a.player.aspectIdx)
		}
		if a.player.subtitleMode != 2 {
			t.Fatalf("changing defaultAspect clobbered active subtitleMode: got %d, want 2", a.player.subtitleMode)
		}
		if invalidations == 0 {
			t.Fatal("expected invalidateOtherWindows() on defaultAspect change")
		}

		// Now change subtitleSelection -> 关闭: must set subtitleMode = 0 and stop active subtitles.
		cancelled := false
		a.player.subASRCancel = func() { cancelled = true }
		a.player.subSession = &subtitle.LiveASRSession{}
		if err := v.Click("自动"); err != nil {
			t.Fatalf("open subtitleSelection dropdown: %v", err)
		}
		if err := v.Click("关闭"); err != nil {
			t.Fatalf("select 关闭: %v", err)
		}
		if a.settings.subtitleSelection != "关闭" || a.player.subtitleMode != 0 {
			t.Fatalf("subtitleSelection=%q subtitleMode=%d, want 关闭 / 0", a.settings.subtitleSelection, a.player.subtitleMode)
		}
		if !cancelled || a.player.subSession != nil {
			t.Fatalf("expected active subtitle session stopped on 关闭: cancelled=%v subSession=%v", cancelled, a.player.subSession)
		}

		// Change subtitleSelection back -> 自动: must restore subtitleMode = 1.
		if err := v.Click("关闭"); err != nil {
			t.Fatalf("reopen subtitleSelection dropdown: %v", err)
		}
		if err := v.Click("自动"); err != nil {
			t.Fatalf("re-select 自动: %v", err)
		}
		if a.player.subtitleMode != 1 {
			t.Fatalf("subtitleMode after re-enabling 自动 = %d, want 1", a.player.subtitleMode)
		}
	})

	// (d) Changing asrModelName refreshes/restarts an active live ASR session.
	t.Run("asrModelNameChangeRestartsActiveLiveASR", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.language = "zh-Hans"
		a.settings.asrModelName = "中文流式"

		ch := model.Channel{
			model.KeyName: "Live News",
			model.KeyURL:  "http://127.0.0.1:18080/live.m3u8",
		}
		ch.EnsureKey()
		a.player.sessionActive = true
		a.player.playing = true
		a.player.channel = ch
		a.player.subtitleMode = 2
		oldSess := &subtitle.LiveASRSession{}
		a.player.subSession = oldSess
		oldCancelled := false
		a.player.subASRCancel = func() { oldCancelled = true }
		prevSubGen := a.player.subGen

		a.settingsCategoryID = "ai"
		a.settingsSubSheet = "asr"
		v := ui.NewTester(a.settingsWindowView, 840, 720)
		v.Frame()

		// Click "选用" for another model (english -> 英语流式).
		if err := v.Click("选用"); err != nil {
			t.Fatalf("click 选用 for another ASR model: %v (texts=%q)", err, v.Texts())
		}
		if a.settings.asrModelName == "中文流式" {
			t.Fatal("expected asrModelName to change after clicking 选用")
		}
		if !oldCancelled {
			t.Fatal("expected previous live ASR session to be cancelled on asrModelName change")
		}
		if a.player.subGen <= prevSubGen {
			t.Fatalf("expected subGen to advance on ASR restart: got %d, prev %d", a.player.subGen, prevSubGen)
		}
		if a.player.subSession == oldSess {
			t.Fatal("expected old subSession to be replaced/cleared on asrModelName change")
		}
	})

	// (e) Toggling homePodMode during active single-stream playback restarts playback to apply -200ms offset.
	t.Run("homePodModeToggleRestartsSingleStreamPlayback", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.language = "zh-Hans"
		a.disableVideoOpen = true

		ch := model.Channel{
			model.KeyName: "Single Stream",
			model.KeyURL:  "http://127.0.0.1:18080/single.m3u8",
		}
		ch.EnsureKey()
		a.player.sessionActive = true
		a.player.channel = ch
		a.player.fusionEngine = nil
		a.settings.homePodMode = false
		prevLoadReqID := a.player.loadReqID

		a.settingsCategoryID = "lab"
		v := ui.NewTester(a.settingsWindowView, 840, 1280)
		v.Frame()

		if err := v.Click("切换 HomePod 模式"); err != nil {
			t.Fatalf("toggle HomePod mode: %v", err)
		}
		// Round 58: a guarded toggle only requests the change while a stream is live;
		// nothing is applied until the user confirms in the dialog.
		v.Frame()
		if a.settings.homePodMode {
			t.Fatal("homePodMode must stay off until the confirmation is accepted")
		}
		if a.player.loadReqID != prevLoadReqID {
			t.Fatalf("unconfirmed homePodMode must not restart playback: loadReqID=%d prev=%d", a.player.loadReqID, prevLoadReqID)
		}
		if !v.HasText("开启 HomePod 模式？") || !v.HasText("确认开启") {
			t.Fatalf("expected the HomePod confirmation dialog, texts=%q", v.Texts())
		}
		if err := v.Click("确认开启"); err != nil {
			t.Fatalf("confirm HomePod mode: %v", err)
		}
		if !a.settings.homePodMode {
			t.Fatal("expected homePodMode to become true")
		}
		if a.player.loadReqID <= prevLoadReqID {
			t.Fatalf("expected single-stream playback restart on homePodMode toggle: loadReqID=%d prev=%d", a.player.loadReqID, prevLoadReqID)
		}
	})
}

func TestRound56SettingsAudit1_EnumSanitizationAndLegacyCompat(t *testing.T) {
	def := defaultUISettings()

	// 1. Corrupt enum strings all fall back cleanly to defaults.
	corrupt := persistedSettingsDTO{
		Appearance:         "neon-rainbow",
		DefaultTab:         "admin-panel",
		ShowChannelTab:     func() *bool { b := true; return &b }(),
		Language:           "klingon",
		DefaultPlayer:      "vlc-hacked",
		PreferredDPI:       "8k-ultra",
		DefaultAspect:      "21:9-bad",
		SubtitleSelection:  "always-broken",
		ListStyle:          "masonry-bad",
		CustomProxyType:    "ftp",
		ASRModelName:       "whisper-corrupt",
		SubTargetLang:      "Esperanto",
		SubTranslationMode: "triple-mode",
		SubProvider:        "UnknownProvider",
	}
	got := corrupt.toSettings()
	if got.appearance != def.appearance {
		t.Errorf("appearance = %q, want %q", got.appearance, def.appearance)
	}
	if got.defaultTab != def.defaultTab {
		t.Errorf("defaultTab = %q, want %q", got.defaultTab, def.defaultTab)
	}
	if got.language != def.language {
		t.Errorf("language = %q, want %q", got.language, def.language)
	}
	if got.defaultPlayer != def.defaultPlayer {
		t.Errorf("defaultPlayer = %q, want %q", got.defaultPlayer, def.defaultPlayer)
	}
	if got.preferredDPI != def.preferredDPI {
		t.Errorf("preferredDPI = %q, want %q", got.preferredDPI, def.preferredDPI)
	}
	if got.defaultAspect != def.defaultAspect {
		t.Errorf("defaultAspect = %q, want %q", got.defaultAspect, def.defaultAspect)
	}
	if got.subtitleSelection != def.subtitleSelection {
		t.Errorf("subtitleSelection = %q, want %q", got.subtitleSelection, def.subtitleSelection)
	}
	if got.listStyle != def.listStyle {
		t.Errorf("listStyle = %q, want %q", got.listStyle, def.listStyle)
	}
	if got.customProxyType != def.customProxyType {
		t.Errorf("customProxyType = %q, want %q", got.customProxyType, def.customProxyType)
	}
	if got.asrModelName != def.asrModelName {
		t.Errorf("asrModelName = %q, want %q", got.asrModelName, def.asrModelName)
	}
	if got.subTargetLang != def.subTargetLang {
		t.Errorf("subTargetLang = %q, want %q", got.subTargetLang, def.subTargetLang)
	}
	if got.subTranslationMode != def.subTranslationMode {
		t.Errorf("subTranslationMode = %q, want %q", got.subTranslationMode, def.subTranslationMode)
	}
	if got.subProvider != def.subProvider {
		t.Errorf("subProvider = %q, want %q", got.subProvider, def.subProvider)
	}

	// 2. Valid & legacy values are preserved / normalized cleanly.
	showCh := true
	legacy := persistedSettingsDTO{
		Appearance:         "深色",
		DefaultTab:         "配置",
		ShowChannelTab:     &showCh,
		ShowConfigTab:      true,
		Language:           "zh-Hans",
		DefaultPlayer:      "IINA",
		PreferredDPI:       "高清优先",
		DefaultAspect:      "4:3",
		SubtitleSelection:  "关闭",
		ListStyle:          "列表",
		CustomProxyType:    "http",
		ASRModelName:       "",
		SubTargetLang:      "繁體中文",
		SubTranslationMode: "仅译文",
		SubProvider:        "Apple 系统翻译",
	}
	gotLegacy := legacy.toSettings()
	if gotLegacy.appearance != "深色" || gotLegacy.defaultTab != "配置" || gotLegacy.language != "zh-Hans" ||
		gotLegacy.defaultPlayer != "IINA" || gotLegacy.preferredDPI != "高清优先" || gotLegacy.defaultAspect != "4:3" ||
		gotLegacy.subtitleSelection != "关闭" || gotLegacy.listStyle != "列表" || gotLegacy.customProxyType != "HTTP" ||
		gotLegacy.asrModelName != "" || gotLegacy.subTargetLang != "繁體中文" || gotLegacy.subTranslationMode != "仅译文" ||
		gotLegacy.subProvider != "免费翻译（Edge 通道）" {
		t.Fatalf("legacy/valid enum values not preserved properly: %+v", gotLegacy)
	}

	// 3. All 11 subtitleTargetLanguageOptions + valid ASR models survive toSettings().
	for _, lang := range subtitleTargetLanguageOptions {
		d := persistedSettingsDTO{SubTargetLang: lang}
		if res := d.toSettings().subTargetLang; res != lang {
			t.Errorf("subTargetLang %q sanitized to %q", lang, res)
		}
	}
	for _, asr := range []string{"未选择", "中文流式", "英语流式", "粤语", "日语", "韩语", "西班牙语", "德语", "法语"} {
		d := persistedSettingsDTO{ASRModelName: asr}
		if res := d.toSettings().asrModelName; res != asr {
			t.Errorf("asrModelName %q sanitized to %q", asr, res)
		}
	}
}

func TestRound56SettingsAudit1_StartupHistoryCaps(t *testing.T) {
	st := openMemoryStore(t)

	qp := make([]quickPlayRecord, maxQuickPlayHistory+15)
	for i := range qp {
		qp[i] = quickPlayRecord{
			ID:   fmt.Sprintf("qp-%d", i),
			Name: fmt.Sprintf("QP %d", i),
			URL:  fmt.Sprintf("http://127.0.0.1/qp/%d.m3u8", i),
		}
	}
	qpRaw, err := json.Marshal(qp)
	if err != nil {
		t.Fatalf("marshal quickPlayHistory: %v", err)
	}
	if err := st.SetSetting(kvKeyQuickPlayHist, string(qpRaw)); err != nil {
		t.Fatalf("SetSetting quickPlayHistory: %v", err)
	}

	lv := make([]localVideoRecord, maxLocalVideoHistory+25)
	for i := range lv {
		lv[i] = localVideoRecord{
			Name: fmt.Sprintf("Video %d.mp4", i),
			Path: fmt.Sprintf("/tmp/video-%d.mp4", i),
		}
	}
	lvRaw, err := json.Marshal(lv)
	if err != nil {
		t.Fatalf("marshal localVideoHistory: %v", err)
	}
	if err := st.SetSetting(kvKeyLocalVideoHist, string(lvRaw)); err != nil {
		t.Fatalf("SetSetting localVideoHistory: %v", err)
	}

	a := newAppWithStore(st)
	defer a.shutdown()

	if len(a.quickPlayHistory) != maxQuickPlayHistory {
		t.Fatalf("loaded quickPlayHistory len = %d, want %d", len(a.quickPlayHistory), maxQuickPlayHistory)
	}
	if a.quickPlayHistory[0].ID != "qp-0" || a.quickPlayHistory[maxQuickPlayHistory-1].ID != fmt.Sprintf("qp-%d", maxQuickPlayHistory-1) {
		t.Fatalf("quickPlayHistory truncated wrong end: first=%q last=%q",
			a.quickPlayHistory[0].ID, a.quickPlayHistory[len(a.quickPlayHistory)-1].ID)
	}

	if len(a.localVideoHistory) != maxLocalVideoHistory {
		t.Fatalf("loaded localVideoHistory len = %d, want %d", len(a.localVideoHistory), maxLocalVideoHistory)
	}
	if a.localVideoHistory[0].Name != "Video 0.mp4" || a.localVideoHistory[maxLocalVideoHistory-1].Name != fmt.Sprintf("Video %d.mp4", maxLocalVideoHistory-1) {
		t.Fatalf("localVideoHistory truncated wrong end: first=%q last=%q",
			a.localVideoHistory[0].Name, a.localVideoHistory[len(a.localVideoHistory)-1].Name)
	}
}
