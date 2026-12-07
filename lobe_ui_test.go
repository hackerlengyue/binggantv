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

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
)

// lobeTestWindowSignals builds the appearance group a facade test mounts with.
func lobeTestWindowSignals(appearance, language string) *windowSignals {
	return &windowSignals{
		appearance: appearanceSignals{
			language:            ui.NewSignal(language),
			appearance:          ui.NewSignal(appearance),
			shortcutEpoch:       ui.NewSignal[uint64](0),
			shortcutRecordingID: ui.NewSignal(""),
		},
	}
}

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
		tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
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
			a.publishUI(changeSettings)
			tt.Frame()
			saveShot("main-list-light", tt)
			a.settings.listStyle = "宫格"
			a.publishUI(changeSettings)
		}

		a.activeTab = "configs"
		a.publishUI(changeNavigation)
		tt.Frame()
		if !tt.HasText("配置中心") || !tt.HasText("示例配置 A") {
			t.Fatalf("main configs (%s) missing expected items", appearance)
		}
		saveShot("main-configs-"+tag, tt)

		if appearance == "浅色" {
			a.activeTab = "search"
			a.globalSearchQuery = "示例"
			a.publishUI(changeNavigation | changeCatalog)
			tt.Frame()
			saveShot("main-search-light", tt)
			a.globalSearchQuery = ""
			a.publishUI(changeCatalog)
		}

		// Settings window (General, Video, AI, and Subtitle Style sheet).
		a.settingsCategoryID = "general"
		st := newUITester(t, a.settingsWindowView, 820, 660)
		st.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
		st.Frame()
		if !st.HasText("外观") || !st.HasText("标签栏") {
			t.Fatalf("settings general (%s) missing expected sections", appearance)
		}
		saveShot("settings-general-"+tag, st)

		a.settingsCategoryID = "video"
		a.publishUI(changeSettings)
		st.Frame()
		saveShot("settings-video-"+tag, st)

		if appearance == "浅色" {
			a.settingsCategoryID = "ai"
			a.publishUI(changeSettings)
			st.Frame()
			saveShot("settings-ai-light", st)
			if err := st.Click("字幕样式"); err == nil {
				saveShot("settings-ai-style-light", st)
				_ = st.Click("完成")
			}
		}

		// Quick Play window at normal and minimum size.
		qt := newUITester(t, a.quickPlayWindowView, 640, 700)
		qt.Frame()
		if !qt.HasText("快速播放") || !qt.HasText("立即播放") {
			t.Fatalf("quickplay (%s) missing expected controls", appearance)
		}
		saveShot("quickplay-"+tag, qt)

		qtMin := newUITester(t, a.quickPlayWindowView, 480, 520)
		qtMin.Frame()
		if r, ok := qtMin.Find("立即播放"); !ok || r.X+r.W > 480 || r.Y+r.H > 520 {
			t.Fatalf("quickplay min 480x520 (%s) play button clipped: ok=%v rect=%+v", appearance, ok, r)
		}
	}

	// 2. Add Config modal & Independent Scanner window in Light theme.
	a.settings.appearance = "浅色"
	a.activeTab = "configs"
	a.openAddConfigModal(0)
	ttAdd := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	ttAdd.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	ttAdd.Frame()
	if r, ok := ttAdd.Find("保存"); !ok || r.Y+r.H > fallbackWindowHeight {
		t.Fatalf("add config modal save button unreachable: ok=%v rect=%+v", ok, r)
	}
	saveShot("modal-add-config-light", ttAdd)
	a.closeAddConfigModal()

	sc := newUITester(t, a.scanWindowView, 900, 600)
	sc.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	sc.Frame()
	saveShot("scan-window-light", sc)

	// 3. Dark cinema Player window (overlay, drawer, 640x400 minimum size, and DLNA modal).
	a.openChannelInPlayerFromConfig("cfg-3", a.configs[2].Channels[0], a.configs[2].Channels, 0)
	a.player.drawerOpen = false
	ptClean := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	ptClean.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	ptClean.Frame()
	saveShot("player-overlay-dark", ptClean)

	ptMin := newUITester(t, func() { a.playerView(nil) }, 640, 400)
	ptMin.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	ptMin.Frame()
	saveShot("player-min-640x400-dark", ptMin)

	a.player.drawerOpen = true
	a.player.drawerTab = 0
	pt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	pt.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	pt.Frame()
	if !pt.HasText("信息") || !pt.HasText("分辨率") {
		t.Fatalf("player info drawer missing fields, texts=%q", pt.Texts())
	}
	saveShot("player-drawer-dark", pt)

	a.player.dlnaModalOpen = true
	a.publishUI(changePlayerChrome)
	pt.Frame()
	saveShot("player-dlna-dark", pt)
	a.player.dlnaModalOpen = false
	a.publishUI(changePlayerChrome)

	// 4. Empty-state main window (no configs) in Light theme (real APTV keeps 我的配置 section visible).
	aEmpty := newAppWithStore(openMemoryStore(t))
	aEmpty.settings.language = "简体中文"
	aEmpty.settings.appearance = "浅色"
	ttEmpty := newUITester(t, aEmpty.view, fallbackWindowWidth, fallbackWindowHeight)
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

// TestLobeModalKeyedClosedKeepsKeyFromSiblings guards the key leak of a closed
// modal: a closed dialog builds no element, so its key can never be claimed by
// the next sibling built. It also pins the onDismiss contract: once per
// open -> closed transition, never for an initial closed mount.
func TestLobeModalKeyedClosedKeepsKeyFromSiblings(t *testing.T) {
	closed := ui.NewSignal(false)
	fired := 0
	ttClosed := newUITester(t, func() {
		lobeModalKeyed("lobe-modal-probe", closed, func() { fired++ }, func() {
			ui.Text("隐藏的弹窗")
		})
		ui.Text("sibling after the closed modal").Key("lobe-modal-probe")
	}, 360, 160)
	ttClosed.Frame()
	if ttClosed.HasText("隐藏的弹窗") {
		t.Fatalf("closed lobeModalKeyed showed its body, texts=%q", ttClosed.Texts())
	}
	if fired != 0 {
		t.Fatalf("closed lobeModalKeyed fired onDismiss %d times on mount", fired)
	}

	// Open, it still keys and shows its body.
	open := ui.NewSignal(true)
	dismissals := 0
	ttOpen := newUITester(t, func() {
		lobeModalKeyed("lobe-modal-open", open, func() { dismissals++ }, func() {
			ui.Text("弹窗内容")
		})
	}, 360, 200)
	ttOpen.Frame()
	if !ttOpen.HasText("弹窗内容") {
		t.Fatalf("open lobeModalKeyed did not show its body, texts=%q", ttOpen.Texts())
	}

	// One open -> closed transition reports exactly once, and a repeated false
	// set changes nothing.
	open.Set(false)
	ttOpen.Frame()
	open.Set(false)
	ttOpen.Frame()
	if dismissals != 1 {
		t.Fatalf("onDismiss fired %d times for one close, want 1", dismissals)
	}
	if ttOpen.HasText("弹窗内容") {
		t.Fatal("closed lobeModal kept its body")
	}

	// Reopening and dismissing again reports again.
	open.Set(true)
	ttOpen.Frame()
	if !ttOpen.HasText("弹窗内容") {
		t.Fatal("reopened lobeModal did not show its body")
	}
	open.Set(false)
	ttOpen.Frame()
	if dismissals != 2 {
		t.Fatalf("onDismiss fired %d times after two closes, want 2", dismissals)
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
			w := lobeTestWindowSignals("", "")
			tt := newUITester(t, func() {
				applyAPTVTheme(w, dark)
				ui.Column().Style(s.Width(240)).Children(func() {
					lobeSettingsNavRow("nav-active", lucide.Settings(), s.Hex("#3B82F6"), staticStr("Appearance"), staticStr("Theme and language"), staticBool(true), staticBool(false), nil)
					lobeSettingsNavRow("nav-idle", lucide.Play(), s.Hex("#22C55E"), staticStr("Playback"), staticStr("Video and audio"), staticBool(false), staticBool(false), nil)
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
	w := lobeTestWindowSignals("浅色", "简体中文")
	disabledVal := ui.NewSignal("固定值")
	tt := newUITester(t, func() {
		applyAPTVTheme(w, false)
		ui.Column().Style(s.Padding(16), s.Width(220)).Children(func() {
			col := ui.Column().Style(s.Width(s.Fill)).Children(func() {
				lobeInput(disabledVal, staticStr("名称"), staticBool(true), staticBool(false))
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
	tt.MoveTo(ui.Point{X: x, Y: y})
	settle(tt)
	if !lobeUIImageEqual(base, tt.Image()) {
		t.Fatal("disabled lobeInput repainted on hover: its wrapper is not disabled")
	}
	if cur := tt.Cursor(); cur != s.CursorDefault {
		t.Fatalf("disabled lobeInput shows cursor %v, want the default arrow", lobeCurbName(cur))
	}
	tt.ClickAt(ui.Point{X: x, Y: y})
	tt.Type("zzz")
	tt.Frame()
	if disabledVal.Get() != "固定值" {
		t.Fatalf("disabled lobeInput took typed text: %q", disabledVal.Get())
	}

	// 2. The same field enabled: the checks above would be vacuous if hover never painted.
	enabledVal := ui.NewSignal("")
	te := newUITester(t, func() {
		applyAPTVTheme(w, false)
		ui.Column().Style(s.Padding(16), s.Width(220)).Children(func() {
			col := ui.Column().Style(s.Width(s.Fill)).Children(func() {
				lobeInput(enabledVal, staticStr("名称"), staticBool(false), staticBool(false))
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
	te.MoveTo(ui.Point{X: re.X + re.W/2, Y: re.Y + re.H/2})
	settle(te)
	if lobeUIImageEqual(baseEnabled, te.Image()) {
		t.Fatal("enabled lobeInput showed no hover feedback; the disabled hover check proves nothing")
	}
	if cur := te.Cursor(); cur != s.CursorText {
		t.Fatalf("enabled lobeInput shows cursor %v, want the I-beam", lobeCurbName(cur))
	}

	// 3. Disabled narrow number input.
	num := ui.NewSignal(42.0)
	tn := newUITester(t, func() {
		applyAPTVTheme(w, false)
		ui.Column().Style(s.Padding(16), s.Width(200)).Children(func() {
			col := ui.Column().Style(s.Width(140)).Children(func() {
				lobeNumberInputSized(num, 0, 100, 5, 116, staticBool(true), nil)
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
	tn.MoveTo(ui.Point{X: nx, Y: ny})
	settle(tn)
	if !lobeUIImageEqual(baseNum, tn.Image()) {
		t.Fatal("disabled lobeNumberInputSized repainted on hover: its wrapper is not disabled")
	}
	if cur := tn.Cursor(); cur != s.CursorDefault {
		t.Fatalf("disabled lobeNumberInputSized shows cursor %v, want the default arrow", lobeCurbName(cur))
	}
	tn.ClickAt(ui.Point{X: nx, Y: ny})
	tn.Type("99")
	tn.Frame()
	if num.Get() != 42 {
		t.Fatalf("disabled lobeNumberInputSized took typed text: %v", num.Get())
	}
}

// lobeCurbName names a cursor shape for failure messages.
func lobeCurbName(c s.CursorShape) string {
	switch c {
	case s.CursorDefault:
		return "default"
	case s.CursorText:
		return "text"
	case s.CursorPointer:
		return "pointer"
	}
	return "other"
}

// TestLobeToolbarSearchWithShortcutFocuses guards the toolbar search's shortcut tag and binding.
func TestLobeToolbarSearchWithShortcutFocuses(t *testing.T) {
	w := lobeTestWindowSignals("浅色", "简体中文")
	query := ui.NewSignal("")
	tt := newUITester(t, func() {
		applyAPTVTheme(w, false)
		ui.Row().Style(s.Padding(8)).Children(func() {
			lobeToolbarSearchWithShortcut(query, staticStr("搜索频道"), staticStr("全局搜索"), staticStr("mod+f"), 200, 80)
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
	if query.Get() != "示例" {
		t.Fatalf("typed text did not reach the search field: %q", query.Get())
	}
}

// TestLobeSettingsRowsAccessibilityAndOverflow guards the switch's accessible name and the link
// row's trailing value cap.
func TestLobeSettingsRowsAccessibilityAndOverflow(t *testing.T) {
	w := lobeTestWindowSignals("浅色", "简体中文")
	on := ui.NewSignal(false)
	longValue := strings.Repeat("超长提供方模型名称", 6)
	tt := newUITester(t, func() {
		applyAPTVTheme(w, false)
		ui.Column().Style(s.Width(360)).Children(func() {
			lobeSettingsGroup(staticStr("分组标题"), func() {
				lobeSettingsSwitchRow("switch-probe", staticStr("启用增强"), staticStr("开启后强制软件解码"), on, false, nil)
				lobeSettingsLinkRow("link-probe", staticStr("提供方"), staticStr("模型与提供方"), staticStr(longValue), true, nil)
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

// TestApplyAPTVThemeFollowsResolvedLangRTL ensures live OS locale flips under
// FollowSystem update the root reading direction without changing the raw
// language setting string.
func TestApplyAPTVThemeFollowsResolvedLangRTL(t *testing.T) {
	w := lobeTestWindowSignals("浅色", i18n.FollowSystem)
	w.appearance.resolvedLang = ui.NewSignal(i18n.LangEn)
	tt := newUITester(t, func() {
		applyAPTVTheme(w, false)
		ui.Row().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
			ui.Text("FirstItem")
			ui.Text("SecondItem")
		})
	}, 300, 80)
	tt.Frame()
	r1, ok1 := tt.Find("FirstItem")
	r2, ok2 := tt.Find("SecondItem")
	if !ok1 || !ok2 {
		t.Fatalf("items missing, texts=%q", tt.Texts())
	}
	if r1.X >= r2.X {
		t.Fatalf("initial LTR order broken: FirstItem.X=%v >= SecondItem.X=%v", r1.X, r2.X)
	}
	w.appearance.resolvedLang.Set(i18n.LangAr)
	tt.Frame()
	r1, _ = tt.Find("FirstItem")
	r2, _ = tt.Find("SecondItem")
	if r1.X <= r2.X {
		t.Fatalf("after resolvedLang=ar RTL order broken: FirstItem.X=%v <= SecondItem.X=%v", r1.X, r2.X)
	}
}

// TestLobeModalKeyedAllowsWidePanels ensures modals wider than 560px are not
// clipped by lobeModalKeyed's panel MaxWidth.
func TestLobeModalKeyedAllowsWidePanels(t *testing.T) {
	w := lobeTestWindowSignals("浅色", "简体中文")
	open := ui.NewSignal(true)
	var inner ui.Element
	tt := newUITester(t, func() {
		applyAPTVTheme(w, false)
		lobeModalKeyed("modal-wide-probe", open, nil, func() {
			inner = ui.Column().Style(s.Width(640)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Justify(s.SpaceBetween)).Children(func() {
					ui.Text("宽左")
					ui.Text("宽右")
				})
			})
		})
	}, 900, 400)
	tt.Frame()
	if inner.Bounds().W < 640 {
		t.Fatalf("modal inner column width = %v, want >= 640 (not clipped at 560)", inner.Bounds().W)
	}
	left, okL := tt.Find("宽左")
	right, okR := tt.Find("宽右")
	if !okL || !okR {
		t.Fatalf("modal edge texts missing, texts=%q", tt.Texts())
	}
	if span := (right.X + right.W) - left.X; span < 600 {
		t.Fatalf("modal content span = %v, want >= 600", span)
	}
}
