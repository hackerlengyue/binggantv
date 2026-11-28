package main

import (
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestLobeMyGoThemeTokensAndResponsiveViews(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settings.showRecently = true
	a.recordRecentlyPlayed("cfg-3", a.configs[2].Channels[0])
	a.recordRecentlyPlayed("cfg-3", a.configs[2].Channels[1])

	shotDir := os.Getenv("KANKAN_SCREENSHOT_DIR")
	saveShot := func(name string, tt *ui.Tester) {
		if shotDir == "" {
			return
		}
		img := tt.Image()
		if img == nil {
			return
		}
		if err := os.MkdirAll(shotDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", shotDir, err)
		}
		f, err := os.Create(filepath.Join(shotDir, name+".png"))
		if err != nil {
			t.Fatalf("create shot %s: %v", name, err)
		}
		defer f.Close()
		if err := png.Encode(f, img); err != nil {
			t.Fatalf("encode shot %s: %v", name, err)
		}
	}

	// 1. Main window: Light & Dark themes, Channels Grid / List / Configs, plus 720x480 minimum size.
	for _, appearance := range []string{"浅色", "深色"} {
		a.settings.appearance = appearance
		a.activeTab = "home"
		a.settings.listStyle = "宫格"
		tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
		tt.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
		tt.Frame()
		if !tt.HasText("默认配置") || !tt.HasText("示例项目 1") {
			t.Fatalf("main grid (%s) missing expected items", appearance)
		}
		tag := "light"
		if appearance == "深色" {
			tag = "dark"
		}
		saveShot("main-grid-"+tag, tt)

		if appearance == "浅色" {
			a.settings.listStyle = "单列表"
			tt.Frame()
			saveShot("main-list-light", tt)
			a.settings.listStyle = "宫格"
		}

		a.activeTab = "configs"
		tt.Frame()
		if !tt.HasText("配置中心") || !tt.HasText("示例配置 A") {
			t.Fatalf("main configs (%s) missing expected items", appearance)
		}
		saveShot("main-configs-"+tag, tt)

		if appearance == "浅色" {
			a.activeTab = "search"
			a.globalSearchQuery = "示例"
			tt.Frame()
			saveShot("main-search-light", tt)
			a.globalSearchQuery = ""
		}

		// Settings window (General, Video, AI, and Subtitle Style sheet).
		a.settingsCategoryID = "general"
		st := ui.NewTester(a.settingsWindowView, 820, 660)
		st.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
		st.Frame()
		if !st.HasText("外观") || !st.HasText("标签栏") {
			t.Fatalf("settings general (%s) missing expected sections", appearance)
		}
		saveShot("settings-general-"+tag, st)

		a.settingsCategoryID = "video"
		st.Frame()
		saveShot("settings-video-"+tag, st)

		if appearance == "浅色" {
			a.settingsCategoryID = "ai"
			st.Frame()
			saveShot("settings-ai-light", st)
			if err := st.Click("字幕样式"); err == nil {
				saveShot("settings-ai-style-light", st)
				_ = st.Click("完成")
			}
		}

		// Quick Play window at normal and minimum size.
		qt := ui.NewTester(a.quickPlayWindowView, 640, 700)
		qt.Frame()
		if !qt.HasText("快速播放") || !qt.HasText("立即播放") {
			t.Fatalf("quickplay (%s) missing expected controls", appearance)
		}
		saveShot("quickplay-"+tag, qt)

		qtMin := ui.NewTester(a.quickPlayWindowView, 480, 520)
		qtMin.Frame()
		if r, ok := qtMin.Find("立即播放"); !ok || r.X+r.W > 480 || r.Y+r.H > 520 {
			t.Fatalf("quickplay min 480x520 (%s) play button clipped: ok=%v rect=%+v", appearance, ok, r)
		}
	}

	// 2. Add Config modal & Independent Scanner window in Light theme.
	a.settings.appearance = "浅色"
	a.activeTab = "configs"
	a.openAddConfigModal(0)
	ttAdd := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	ttAdd.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	ttAdd.Frame()
	if r, ok := ttAdd.Find("保存"); !ok || r.Y+r.H > fallbackWindowHeight {
		t.Fatalf("add config modal save button unreachable: ok=%v rect=%+v", ok, r)
	}
	saveShot("modal-add-config-light", ttAdd)
	a.closeAddConfigModal()

	sc := ui.NewTester(a.scanWindowView, 900, 600)
	sc.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	sc.Frame()
	saveShot("scan-window-light", sc)

	// 3. Dark cinema Player window (overlay, drawer, 640x400 minimum size, and DLNA modal).
	a.openChannelInPlayerFromConfig("cfg-3", a.configs[2].Channels[0], a.configs[2].Channels, 0)
	a.player.drawerOpen = false
	ptClean := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	ptClean.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	ptClean.Frame()
	saveShot("player-overlay-dark", ptClean)

	ptMin := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 640, 400)
	ptMin.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	ptMin.Frame()
	saveShot("player-min-640x400-dark", ptMin)

	a.player.drawerOpen = true
	a.player.drawerTab = 0
	pt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	pt.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	pt.Frame()
	if !pt.HasText("频道详情") || !pt.HasText("分辨率") {
		t.Fatalf("player info drawer missing fields, texts=%q", pt.Texts())
	}
	saveShot("player-drawer-dark", pt)

	a.player.dlnaModalOpen = true
	pt.Frame()
	saveShot("player-dlna-dark", pt)
	a.player.dlnaModalOpen = false

	// 4. Empty-state main window (no configs) in Light theme (real APTV keeps 我的配置 section visible).
	aEmpty := newAppWithStore(openMemoryStore(t))
	aEmpty.settings.language = "简体中文"
	aEmpty.settings.appearance = "浅色"
	ttEmpty := ui.NewTester(aEmpty.view, fallbackWindowWidth, fallbackWindowHeight)
	ttEmpty.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	ttEmpty.Frame()
	if !ttEmpty.HasText("我的配置") {
		t.Fatal("empty sidebar should retain 我的配置 section header matching real APTV")
	}
	saveShot("main-empty-light", ttEmpty)

	// 5. Verify Lobe theme config registers exact Light & Dark token pairs.
	lightTk := kankanLobeTheme.Tokens(false)
	darkTk := kankanLobeTheme.Tokens(true)
	if lightTk.Dark || !darkTk.Dark {
		t.Fatalf("expected light.Dark=false and dark.Dark=true, got %v / %v", lightTk.Dark, darkTk.Dark)
	}
	if lightTk.BgLayout != theme.Light().BgLayout || darkTk.BgLayout != theme.Dark().BgLayout {
		t.Fatalf("Lobe theme BgLayout token mismatch")
	}
}
