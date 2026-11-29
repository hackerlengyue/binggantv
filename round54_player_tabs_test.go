package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
)

func TestRound54ShowChannelTabFallback(t *testing.T) {
	a := &app{
		settings: uiSettings{
			showChannelTab:  false,
			showFavoriteTab: true,
			defaultTab:      "频道",
		},
		activeTab: "home",
	}
	if got := a.firstVisibleTab(); got != "favorites" {
		t.Fatalf("firstVisibleTab() with showChannelTab=false = %q, want %q", got, "favorites")
	}
	if got := a.resolveStartupTab(); got != "favorites" {
		t.Fatalf("resolveStartupTab() with showChannelTab=false = %q, want %q", got, "favorites")
	}
	a.settings.showChannelTab = true
	if got := a.firstVisibleTab(); got != "home" {
		t.Fatalf("firstVisibleTab() with showChannelTab=true = %q, want %q", got, "home")
	}
}

func TestRound54FilePathAndURLWindowsRoundTrip(t *testing.T) {
	cases := []struct {
		name     string
		inPath   string
		wantURL  string
		wantWin  string
		wantDisp string
	}{
		{
			name:     "windows_drive_with_spaces",
			inPath:   `C:\Media Files\clip 01 .mp4`,
			wantURL:  "file:///C:/Media%20Files/clip%2001%20.mp4",
			wantWin:  `C:\Media Files\clip 01 .mp4`,
			wantDisp: "clip 01 .mp4",
		},
		{
			name:     "windows_extended_drive",
			inPath:   `\\?\D:\Videos\demo.mkv`,
			wantURL:  "file:///D:/Videos/demo.mkv",
			wantWin:  `D:\Videos\demo.mkv`,
			wantDisp: "demo.mkv",
		},
		{
			name:     "windows_extended_unc",
			inPath:   `\\?\UNC\nas01\share\movie.ts`,
			wantURL:  "file://nas01/share/movie.ts",
			wantWin:  `\\nas01\share\movie.ts`,
			wantDisp: "movie.ts",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotURL := filePathToURL(tc.inPath)
			if gotURL != tc.wantURL {
				t.Fatalf("filePathToURL(%q) = %q, want %q", tc.inPath, gotURL, tc.wantURL)
			}
			gotWin, ok := fileURLToLocalPathForOS(gotURL, "windows")
			if !ok || gotWin != tc.wantWin {
				t.Fatalf("fileURLToLocalPathForOS(%q, windows) = (%q, %t), want (%q, true)", gotURL, gotWin, ok, tc.wantWin)
			}
			if gotDisp := localVideoDisplayName(tc.inPath); gotDisp != tc.wantDisp {
				t.Fatalf("localVideoDisplayName(%q) = %q, want %q", tc.inPath, gotDisp, tc.wantDisp)
			}
		})
	}

	// Two-slash Windows file://C:/... URLs must not be treated as UNC hosts.
	gotTwoSlash, ok := fileURLToLocalPathForOS("file://C:/Videos/test%20clip.mp4", "windows")
	if !ok || gotTwoSlash != `C:\Videos\test clip.mp4` {
		t.Fatalf("fileURLToLocalPathForOS(two-slash) = (%q, %t), want (%q, true)", gotTwoSlash, ok, `C:\Videos\test clip.mp4`)
	}
	gotTwoSlashUnix, ok := fileURLToLocalPathForOS("file://C:/Videos/test%20clip.mp4", "darwin")
	if !ok || gotTwoSlashUnix != "C:/Videos/test clip.mp4" {
		t.Fatalf("fileURLToLocalPathForOS(two-slash, darwin) = (%q, %t), want (%q, true)", gotTwoSlashUnix, ok, "C:/Videos/test clip.mp4")
	}

	// Trailing space on POSIX path must survive filePathToURL -> fileURLToLocalPathForOS.
	posixPath := filepath.Join("/tmp", "trail space .mp4")
	posixURL := filePathToURL(posixPath)
	gotPosix, ok := fileURLToLocalPathForOS(posixURL, "darwin")
	if !ok || gotPosix != posixPath {
		t.Fatalf("POSIX round-trip = (%q, %t), want (%q, true)", gotPosix, ok, posixPath)
	}
}

func TestRound54PlayerAspectAndRateDefaults(t *testing.T) {
	if !slices.Equal(aspectLabels, []string{"自适应", "16:9", "铺满", "4:3"}) {
		t.Fatalf("unexpected aspectLabels: %v", aspectLabels)
	}
	if len(rateLabels) != len(rateValues) || rateLabels[0] != "0.5x" || rateValues[0] != 0.5 {
		t.Fatalf("expected 0.5x at index 0, got labels=%v values=%v", rateLabels, rateValues)
	}
	if rateLabels[2] != "1.0x" || rateValues[2] != 1.0 {
		t.Fatalf("expected default 1.0x at index 2, got %q / %v", rateLabels[2], rateValues[2])
	}
}

func TestRound54SubtitleModeAndAutoRealtimeResetOnSwitch(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.settings.autoRealtimeSubtitle = true
	a.settings.enableSubTranslation = false

	ch1 := model.Channel{model.KeyName: "Ch1", model.KeyURL: "http://example.com/1.m3u8"}
	ch2 := model.Channel{model.KeyName: "Ch2", model.KeyURL: "http://example.com/2.m3u8"}
	a.openChannelInPlayerFromConfig("", ch1, []model.Channel{ch1, ch2}, 0)
	if a.player.subtitleMode != 2 {
		t.Fatalf("initial subtitleMode with autoRealtimeSubtitle=true = %d, want 2", a.player.subtitleMode)
	}
	// Switching channels must preserve autoRealtimeSubtitle policy (mode 2, not forced to 0 or 3).
	a.switchPlayerChannel(1, false)
	if a.player.subtitleMode != 2 {
		t.Fatalf("subtitleMode after channel switch = %d, want 2", a.player.subtitleMode)
	}

	// With enableSubTranslation=true, mode should be 3.
	a.settings.enableSubTranslation = true
	a.switchPlayerChannel(-1, false)
	if a.player.subtitleMode != 3 {
		t.Fatalf("subtitleMode with enableSubTranslation=true = %d, want 3", a.player.subtitleMode)
	}

	// 自动 2 (Enhanced→System) failure should flip triedSystemFallback once.
	a.settings.defaultPlayer = "自动 2"
	a.player.triedSystemFallback = false
	a.player.failoverHandled = false
	a.handlePlaybackFailure(a.player.loadReqID)
	if !a.player.triedSystemFallback {
		t.Fatalf("expected 自动 2 failure to trigger fallback to system engine")
	}
	if !strings.Contains(a.player.statusHint, "系统引擎") && a.player.statusHint != "播放就绪" {
		t.Fatalf("unexpected statusHint after 自动 2 fallback: %q", a.player.statusHint)
	}
}

func TestRound54PlayerChannelDrawerFullscreenAndMiniMode(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	ch1 := model.Channel{model.KeyName: "CCTV-1", model.KeyGroupTitle: "央视", model.KeyURL: "http://example.com/1.m3u8"}
	ch2 := model.Channel{model.KeyName: "CCTV-5", model.KeyGroupTitle: "体育", model.KeyURL: "http://example.com/5.m3u8"}
	ch3 := model.Channel{model.KeyName: "CCTV-13", model.KeyGroupTitle: "新闻", model.KeyURL: "http://example.com/13.m3u8"}
	a.settings.language = "简体中文"
	a.settings.switchReversal = true
	a.openChannelInPlayerFromConfig("", ch1, []model.Channel{ch1, ch2, ch3}, 0)

	fsCalls := 0
	miniCalls := 0
	a.setWindowHooks(windowHooks{
		togglePlayerFullScreen: func() {
			fsCalls++
			a.player.fullScreen = !a.player.fullScreen
		},
		togglePlayerMiniMode: func() {
			miniCalls++
			a.player.miniMode = !a.player.miniMode
			if a.player.miniMode {
				a.player.drawerOpen = false
			}
		},
	})

	a.player.drawerOpen = true
	a.player.drawerTab = 3
	tester := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	tester.Frame()
	// Click the 2nd "播放" button (index 2: CCTV-13, since index 0 is playing and has no button).
	round54ClickNthButton(t, tester, "播放", 1)
	tester.Frame()
	if a.player.playlistIdx != 2 || a.player.channel.Name() != "CCTV-13" {
		t.Fatalf("clicking drawer channel 2 did not jump to CCTV-13: idx=%d name=%q", a.player.playlistIdx, a.player.channel.Name())
	}
	// Now click the 1st "播放" button (index 0: CCTV-1) even with switchReversal=true.
	round54ClickNthButton(t, tester, "播放", 0)
	tester.Frame()
	if a.player.playlistIdx != 0 || a.player.channel.Name() != "CCTV-1" {
		t.Fatalf("clicking drawer channel 0 from index 2 did not jump to CCTV-1: idx=%d name=%q", a.player.playlistIdx, a.player.channel.Name())
	}

	if err := tester.Click("播放设置"); err != nil {
		t.Fatalf("open 播放设置 menu for fullscreen: %v", err)
	}
	if err := tester.ChooseMenuItem("全屏 (F)"); err != nil {
		t.Fatalf("expected 全屏 (F) item in APTV gear menu: %v", err)
	}
	tester.Frame()
	if fsCalls != 1 || !a.player.fullScreen {
		t.Fatalf("fullscreen toggle did not invoke hook: calls=%d fullScreen=%t", fsCalls, a.player.fullScreen)
	}

	if err := tester.Click("播放设置"); err != nil {
		t.Fatalf("open 播放设置 menu for mini/PiP: %v", err)
	}
	if err := tester.ChooseMenuItem("迷你小窗 / 画中画"); err != nil {
		t.Fatalf("expected 迷你小窗 / 画中画 item in APTV gear menu: %v", err)
	}
	tester.Frame()
	if miniCalls != 1 || !a.player.miniMode || a.player.drawerOpen {
		t.Fatalf("mini/PiP toggle did not invoke hook cleanly: calls=%d mini=%t drawer=%t", miniCalls, a.player.miniMode, a.player.drawerOpen)
	}
}

func TestRound54EditFusionChannel(t *testing.T) {
	a := newTestAppWithStore(t)
	cfg := &model.Config{
		ID:    "cfg-fusion-edit",
		Title: "Fusion Config",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{
				model.KeyEntryID:     "e1",
				model.KeyName:        "F1",
				model.KeyURL:         "https://example.com/v1.m3u8",
				model.KeyGroupTitle:  "Sports",
				model.KeyIsFusion:    "1",
				model.KeyFusionVideo: "https://example.com/v1.m3u8",
				model.KeyFusionAudio: "https://example.com/a1.m3u8",
				model.KeyVideoDelay:  "0",
				model.KeyAudioDelay:  "120",
			},
		},
	}
	if err := a.store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	a.reloadFromStore()
	a.ensureConfigChannelsLoaded(cfg.ID)
	live := a.findConfigByID(cfg.ID)
	a.openEditChannelModal(cfg.ID, live.Channels[0], false)
	if !a.editChIsFusion || a.editChFusionAudio != "https://example.com/a1.m3u8" {
		t.Fatalf("expected fusion edit fields populated, got isFusion=%t audio=%q", a.editChIsFusion, a.editChFusionAudio)
	}
	a.editChFusionVideo = "https://example.com/v2.m3u8"
	a.editChFusionAudio = "https://example.com/a2.m3u8"
	a.editChVideoDelay = "50"
	a.editChAudioDelay = "-150"
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("saveEditedChannel failed: %s", a.editChError)
	}
	got := a.findConfigByID(cfg.ID).Channels[0]
	if got.URL() != "https://example.com/v2.m3u8" || got[model.KeyFusionVideo] != "https://example.com/v2.m3u8" || got[model.KeyFusionAudio] != "https://example.com/a2.m3u8" {
		t.Fatalf("unexpected edited fusion urls: %+v", got)
	}
	if got[model.KeyVideoDelay] != "50" || got[model.KeyAudioDelay] != "-150" {
		t.Fatalf("unexpected edited fusion delays: v=%q a=%q", got[model.KeyVideoDelay], got[model.KeyAudioDelay])
	}
}

func TestRound54BlankConfigAndConvertBlankPreserveAdvancedOptions(t *testing.T) {
	a := newTestAppWithStore(t)
	// 1. Direct blank config creation must persist proxy selection.
	a.openAddConfigModal(2)
	a.formTitle = "Direct Blank"
	a.formProxyChoice = "__direct__"
	tester := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 640)
	tester.Frame()
	if err := tester.Click("创建"); err != nil {
		t.Fatalf("click 创建 failed: %v", err)
	}
	tester.Frame()
	var blankCfg *model.Config
	for _, cfg := range a.configs {
		if cfg.Title == "Direct Blank" {
			blankCfg = cfg
			break
		}
	}
	if blankCfg == nil {
		t.Fatal("expected Direct Blank config to be created")
	}
	if !blankCfg.DirectProxy() {
		t.Fatalf("expected blank config to keep direct proxy choice, got proxyID=%q", blankCfg.ProxyID)
	}

	// 2. Remote form "存为空白配置" must preserve UA, Referer, headers, EPG, and proxy.
	a.openAddConfigModal(0)
	a.formURL = "https://example.com/single/live.m3u8"
	a.formTitle = "Single Blank"
	a.formUA = "CustomBlankUA/1.0"
	a.formReferer = "https://ref.example.com/"
	a.formHeaders = "X-Route: alpha"
	a.formEPGURL = "https://epg.example.com/guide.xml"
	a.formProxyChoice = "__direct__"
	tester.Frame()
	if err := tester.Click("存为空白配置"); err != nil {
		t.Fatalf("click 存为空白配置 failed: %v", err)
	}
	tester.Frame()
	var convCfg *model.Config
	for _, cfg := range a.configs {
		if cfg.Title == "Single Blank" {
			convCfg = cfg
			break
		}
	}
	if convCfg == nil {
		t.Fatal("expected Single Blank config to be created")
	}
	if convCfg.EPGURL != "https://epg.example.com/guide.xml" || !convCfg.DirectProxy() {
		t.Fatalf("expected converted blank config EPG & direct proxy preserved, got epg=%q proxyID=%q", convCfg.EPGURL, convCfg.ProxyID)
	}
	if convCfg.Headers["User-Agent"] != "CustomBlankUA/1.0" || convCfg.Headers["Referer"] != "https://ref.example.com/" || convCfg.Headers["X-Route"] != "alpha" {
		t.Fatalf("expected converted blank config headers preserved, got %+v", convCfg.Headers)
	}
}

func TestRound54EditNamedProxyPreservesOrder(t *testing.T) {
	a := newTestAppWithStore(t)
	for i, name := range []string{"ProxyA", "ProxyB", "ProxyC"} {
		a.proxyEditID = ""
		a.proxyFormName = name
		a.proxyFormType = "HTTP"
		a.proxyFormHost = "127.0.0.1"
		a.proxyFormPort = string(rune('1'+i)) + "080"
		a.saveUserProxyForm()
	}
	if len(a.userProxies) != 3 {
		t.Fatalf("expected 3 proxies, got %d", len(a.userProxies))
	}
	firstID := a.userProxies[0].ID
	a.proxyEditID = firstID
	a.proxyFormName = "ProxyA-Edited"
	a.proxyFormType = "HTTP"
	a.proxyFormHost = "127.0.0.1"
	a.proxyFormPort = "1081"
	a.saveUserProxyForm()
	if a.userProxies[0].ID != firstID || a.userProxies[0].Name != "ProxyA-Edited" {
		t.Fatalf("editing first proxy reordered list: got order [%s, %s, %s]",
			a.userProxies[0].Name, a.userProxies[1].Name, a.userProxies[2].Name)
	}
}
