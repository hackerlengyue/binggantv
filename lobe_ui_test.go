package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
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
	if !pt.HasText("信息") || !pt.HasText("分辨率") {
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

// lobeUIImageEqual reports whether two rendered frames show the same pixels.
func lobeUIImageEqual(a, b *image.RGBA) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Rect == b.Rect && bytes.Equal(a.Pix, b.Pix)
}

// lobeUILum is the perceived brightness of c, 0 (black) to 255 (white).
func lobeUILum(c color.RGBA) float64 {
	return 0.2126*float64(c.R) + 0.7152*float64(c.G) + 0.0722*float64(c.B)
}

// TestLobeModalKeyedClosedKeepsKeyFromSiblings guards the key leak of a closed modal: MyGo's Modal
// builds no element while closed, so a key given beforehand would be claimed by the next sibling.
func TestLobeModalKeyedClosedKeepsKeyFromSiblings(t *testing.T) {
	// The probe below is only meaningful if a leaked key really collides with a keyed sibling:
	// give one unconditionally and check that the duplicate-key panic the tester raises fires.
	var leaked any
	func() {
		defer func() { leaked = recover() }()
		tt := ui.NewTester(func(c *ui.Context) {
			_ = applyAPTVTheme(c, false, "浅色")
			_ = c.Key("lobe-modal-probe")
			ui.Text(c, "sibling that takes the pending key")
			ui.Text(c.Key("lobe-modal-probe"), "sibling with the modal's key")
		}, 360, 160)
		tt.Frame()
	}()
	if leaked == nil {
		t.Fatal("the key-leak probe does not detect a pending key claimed by the next sibling")
	}

	closed := false
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		tt := ui.NewTester(func(c *ui.Context) {
			_ = applyAPTVTheme(c, false, "浅色")
			lobeModalKeyed(c, "lobe-modal-probe", &closed, func() {
				ui.Text(c, "隐藏的弹窗")
			})
			ui.Text(c, "sibling after the closed modal")
			ui.Text(c.Key("lobe-modal-probe"), "sibling with the modal's key")
		}, 360, 160)
		tt.Frame()
	}()
	if panicked != nil {
		t.Fatalf("closed lobeModalKeyed leaked its key onto the next sibling: %v", panicked)
	}

	// Open, it still keys and shows its body.
	open := true
	ttOpen := ui.NewTester(func(c *ui.Context) {
		_ = applyAPTVTheme(c, false, "浅色")
		lobeModalKeyed(c, "lobe-modal-open", &open, func() {
			ui.Text(c, "弹窗内容")
		})
	}, 360, 200)
	ttOpen.Frame()
	if !ttOpen.HasText("弹窗内容") {
		t.Fatalf("open lobeModalKeyed did not show its body, texts=%q", ttOpen.Texts())
	}
}

// TestLobeSettingsNavRowActiveSelectionFill guards the Settings sidebar's active row: a native
// Lobe selection fill, not the brand color, legible in both appearances.
func TestLobeSettingsNavRowActiveSelectionFill(t *testing.T) {
	for _, dark := range []bool{false, true} {
		name := "light"
		if dark {
			name = "dark"
		}
		t.Run(name, func(t *testing.T) {
			tk := kankanLobeTheme.Tokens(dark)
			tt := ui.NewTester(func(c *ui.Context) {
				_ = applyAPTVTheme(c, dark, "")
				ui.Column(c).Width(240).Children(func() {
					lobeSettingsNavRow(c, "nav-active", lucide.Settings(), ui.Hex("#3B82F6"), "Appearance", "Theme and language", true, false)
					lobeSettingsNavRow(c, "nav-idle", lucide.Play(), ui.Hex("#22C55E"), "Playback", "Video and audio", false, false)
				})
			}, 240, 130)
			tt.Frame()
			if !tt.HasText("Theme and language") || !tt.HasText("Video and audio") {
				t.Fatalf("%s nav rows missing their subtitles, texts=%q", name, tt.Texts())
			}
			activeRect, ok := tt.Find("Theme and language")
			if !ok {
				t.Fatalf("%s active nav row not found", name)
			}
			idleRect, ok := tt.Find("Video and audio")
			if !ok {
				t.Fatalf("%s idle nav row not found", name)
			}
			img := tt.Image()
			if img == nil {
				t.Fatalf("%s frame rendered no image", name)
			}
			// Sample the row's right padding: no text or badge paints there.
			x := 236
			active := img.RGBAAt(x, int(activeRect.Y+activeRect.H/2))
			idle := img.RGBAAt(x, int(idleRect.Y+idleRect.H/2))
			activeLum, idleLum := lobeUILum(active), lobeUILum(idle)
			// FillSecondary is a 6% (light) / 10% (dark) tint over the layout background.
			if dark {
				if activeLum <= idleLum+6 || activeLum >= idleLum+45 {
					t.Fatalf("dark active fill %v (%0.1f) is not the FillSecondary tint of %v (%0.1f)", active, activeLum, idle, idleLum)
				}
			} else {
				if activeLum >= idleLum-6 || activeLum <= idleLum-35 {
					t.Fatalf("light active fill %v (%0.1f) is not the FillSecondary tint of %v (%0.1f)", active, activeLum, idle, idleLum)
				}
			}
			if primary := lobeUILum(color.RGBA{R: tk.Primary.R, G: tk.Primary.G, B: tk.Primary.B, A: 255}); math.Abs(activeLum-primary) < 40 {
				t.Fatalf("%s active row still uses the brand Primary fill: pixel %v, primary %v", name, active, tk.Primary)
			}
			// The title stays high-contrast against that fill: dark on the light tint, light on the
			// dark one. Find may name the row or just its title, so start past the icon badge when
			// the box is the whole row.
			titleRect, ok := tt.Find("Appearance")
			if !ok {
				t.Fatalf("%s active nav row title not found", name)
			}
			startX := int(titleRect.X)
			if titleRect.W > 100 {
				startX += 44
			}
			minLum, maxLum := 255.0, 0.0
			for y := int(titleRect.Y); y < int(titleRect.Y+titleRect.H); y++ {
				for xx := startX; xx < int(titleRect.X+titleRect.W); xx++ {
					l := lobeUILum(img.RGBAAt(xx, y))
					minLum, maxLum = math.Min(minLum, l), math.Max(maxLum, l)
				}
			}
			if dark {
				if maxLum < activeLum+120 {
					t.Fatalf("%s active nav title is not light on its fill: title max %0.1f, fill %0.1f", name, maxLum, activeLum)
				}
			} else if minLum > activeLum-120 {
				t.Fatalf("%s active nav title is not dark on its fill: title min %0.1f, fill %0.1f", name, minLum, activeLum)
			}
		})
	}
}

// TestLobeDisabledFieldsIgnoreHoverAndTyping guards the disabled field wrappers: a disabled field
// shows no hover border and no I-beam, while an enabled one still does both.
func TestLobeDisabledFieldsIgnoreHoverAndTyping(t *testing.T) {
	settle := func(tt *ui.Tester) {
		tt.Frame()
		tt.Advance(400 * time.Millisecond)
		tt.Frame()
	}

	// 1. Disabled outlined input.
	disabledVal := "固定值"
	tt := ui.NewTester(func(c *ui.Context) {
		_ = applyAPTVTheme(c, false, "浅色")
		ui.Column(c).Padding(16).Width(220).Children(func() {
			col := ui.Column(c).FillWidth().Children(func() {
				lobeInput(c, &disabledVal, "名称", true, false)
			})
			col.Label("disabled-field")
		})
	}, 260, 120)
	settle(tt)
	base := tt.Image()
	r, ok := tt.Find("disabled-field")
	if !ok {
		t.Fatalf("disabled field not found, texts=%q", tt.Texts())
	}
	x, y := r.X+r.W/2, r.Y+r.H/2
	tt.Move(x, y)
	settle(tt)
	if !lobeUIImageEqual(base, tt.Image()) {
		t.Fatal("disabled lobeInput repainted on hover: its wrapper is not disabled")
	}
	if cur := tt.Cursor(); cur != ui.CursorDefault {
		t.Fatalf("disabled lobeInput shows cursor %v, want the default arrow", cur)
	}
	tt.ClickAt(x, y)
	tt.Type("zzz")
	tt.Frame()
	if disabledVal != "固定值" {
		t.Fatalf("disabled lobeInput took typed text: %q", disabledVal)
	}

	// 2. The same field enabled: the checks above would be vacuous if hover never painted.
	enabledVal := ""
	te := ui.NewTester(func(c *ui.Context) {
		_ = applyAPTVTheme(c, false, "浅色")
		ui.Column(c).Padding(16).Width(220).Children(func() {
			col := ui.Column(c).FillWidth().Children(func() {
				lobeInput(c, &enabledVal, "名称", false, false)
			})
			col.Label("enabled-field")
		})
	}, 260, 120)
	settle(te)
	baseEnabled := te.Image()
	re, ok := te.Find("enabled-field")
	if !ok {
		t.Fatalf("enabled field not found, texts=%q", te.Texts())
	}
	te.Move(re.X+re.W/2, re.Y+re.H/2)
	settle(te)
	if lobeUIImageEqual(baseEnabled, te.Image()) {
		t.Fatal("enabled lobeInput showed no hover feedback; the disabled hover check proves nothing")
	}
	if cur := te.Cursor(); cur != ui.CursorText {
		t.Fatalf("enabled lobeInput shows cursor %v, want the I-beam", cur)
	}

	// 3. Disabled narrow number input.
	num := 42.0
	tn := ui.NewTester(func(c *ui.Context) {
		_ = applyAPTVTheme(c, false, "浅色")
		ui.Column(c).Padding(16).Width(200).Children(func() {
			col := ui.Column(c).Width(140).Children(func() {
				lobeNumberInputSized(c, &num, 0, 100, 5, 116, true)
			})
			col.Label("num-field")
		})
	}, 240, 110)
	settle(tn)
	baseNum := tn.Image()
	rn, ok := tn.Find("num-field")
	if !ok {
		t.Fatalf("number field not found, texts=%q", tn.Texts())
	}
	if rn.W > 140 {
		t.Fatalf("lobeNumberInputSized width %v exceeds its 140 wrapper", rn.W)
	}
	nx, ny := rn.X+rn.W/2, rn.Y+rn.H/2
	tn.Move(nx, ny)
	settle(tn)
	if !lobeUIImageEqual(baseNum, tn.Image()) {
		t.Fatal("disabled lobeNumberInputSized repainted on hover: its wrapper is not disabled")
	}
	if cur := tn.Cursor(); cur != ui.CursorDefault {
		t.Fatalf("disabled lobeNumberInputSized shows cursor %v, want the default arrow", cur)
	}
	tn.ClickAt(nx, ny)
	tn.Type("99")
	tn.Frame()
	if num != 42 {
		t.Fatalf("disabled lobeNumberInputSized took typed text: %v", num)
	}
}

// TestLobeToolbarSearchWithShortcutFocuses guards the toolbar search's shortcut tag and binding.
func TestLobeToolbarSearchWithShortcutFocuses(t *testing.T) {
	query := ""
	tt := ui.NewTester(func(c *ui.Context) {
		_ = applyAPTVTheme(c, false, "浅色")
		ui.Row(c).Padding(8).Children(func() {
			lobeToolbarSearchWithShortcut(c, &query, "搜索频道", "全局搜索", "mod+f", 200, 80)
		})
	}, 320, 56)
	tt.Frame()
	if !tt.HasText("F") {
		t.Fatalf("shortcut tag missing from the empty search, texts=%q", tt.Texts())
	}
	tt.Key(ui.Cmd, ui.KeyF)
	tt.Frame()
	if !tt.Focused("全局搜索") {
		t.Fatalf("mod+f did not focus the search, texts=%q", tt.Texts())
	}
	tt.Type("示例")
	tt.Frame()
	if query != "示例" {
		t.Fatalf("typed text did not reach the search field: %q", query)
	}
}

// TestLobeSettingsRowsAccessibilityAndOverflow guards the switch's accessible name and the link
// row's trailing value cap.
func TestLobeSettingsRowsAccessibilityAndOverflow(t *testing.T) {
	on := false
	longValue := strings.Repeat("超长提供方模型名称", 6)
	tt := ui.NewTester(func(c *ui.Context) {
		_ = applyAPTVTheme(c, false, "浅色")
		ui.Column(c).Width(360).Children(func() {
			lobeSettingsGroup(c, "分组标题", func() {
				lobeSettingsSwitchRow(c, "switch-probe", "启用增强", "开启后强制软件解码", &on, false)
				lobeSettingsLinkRow(c, "link-probe", "提供方", "模型与提供方", longValue, true)
			})
		})
	}, 380, 200)
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleSwitch, "启用增强"); !ok {
		t.Fatalf("settings switch has no accessible name; access=%v", tt.AccessAll())
	}
	if !tt.HasText("提供方") {
		t.Fatalf("link row title missing, texts=%q", tt.Texts())
	}
	r, ok := tt.Find(longValue)
	if !ok {
		t.Fatalf("link row value missing, texts=%q", tt.Texts())
	}
	if r.W > 161 {
		t.Fatalf("link row trailing value width %v exceeds its 160 cap and crushes the title", r.W)
	}
}
