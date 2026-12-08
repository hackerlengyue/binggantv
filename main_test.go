package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/ncruces/go-sqlite3"

	"binggantv/internal/browser"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/preview"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

func TestMain(m *testing.M) {
	// Pin root UI interaction tests to Simplified Chinese so default "跟随系统"
	// resolution stays deterministic on English/non-Chinese CI runners (including
	// Windows runners where GetUserPreferredUILanguages precedes LC_ALL/LANG).
	// Individual multi-language UI tests explicitly set a.settings.language, and locale
	// auto-detection is tested directly in internal/i18n.
	_ = os.Setenv("LC_ALL", "zh_CN.UTF-8")
	_ = os.Setenv("LANG", "zh_CN.UTF-8")
	i18n.SetRuntimeSystemLocale("zh-CN")
	os.Exit(m.Run())
}

func openMemoryStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestInitialWindowSizeMatrix(t *testing.T) {
	cases := []struct {
		name     string
		workArea mygo.Rectangle
	}{
		{"14in Windows 1080p @150%", mygo.Rectangle{Width: 1280, Height: 672}},
		{"13in MacBook Air", mygo.Rectangle{Width: 1440, Height: 810}},
		{"14in MacBook Pro", mygo.Rectangle{Width: 1512, Height: 890}},
		{"16in MacBook Pro", mygo.Rectangle{Width: 1728, Height: 1020}},
		{"27in 5K / 4K Monitor", mygo.Rectangle{Width: 2560, Height: 1350}},
		{"Windows 1080p @125%", mygo.Rectangle{Width: 1536, Height: 816}},
		{"1366x768 Laptop", mygo.Rectangle{Width: 1366, Height: 720}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, h := initialWindowSize(tc.workArea)
			if w < minWindowWidth || w > tc.workArea.Width {
				t.Fatalf("width %d out of range [%d, %d]", w, minWindowWidth, tc.workArea.Width)
			}
			if h < minWindowHeight || h > tc.workArea.Height {
				t.Fatalf("height %d out of range [%d, %d]", h, minWindowHeight, tc.workArea.Height)
			}
			if w > maxInitWidth || h > maxInitHeight {
				t.Fatalf("size %dx%d exceeds comfortable cap %dx%d", w, h, maxInitWidth, maxInitHeight)
			}
			ratio := float64(w) / float64(h)
			if ratio < 1.40 || ratio > 1.80 {
				t.Fatalf("aspect ratio %.2f (%dx%d) out of comfortable desktop range", ratio, w, h)
			}
			side := initialSidebarWidth(w)
			sidePct := float64(side) / float64(w)
			if side < minInitSidebarW || side > maxInitSidebarW {
				t.Fatalf("sidebar width %.0f outside [%.0f, %.0f]", side, minInitSidebarW, maxInitSidebarW)
			}
			if sidePct < 0.14 || sidePct > 0.19 {
				t.Fatalf("sidebar ratio %.2f%% (%.0f/%d) outside golden slender range", sidePct*100, side, w)
			}
		})
	}
}

func TestInitialWindowSizeFallbackAndTinyScreen(t *testing.T) {
	w, h := initialWindowSize(mygo.Rectangle{})
	if w != fallbackWindowWidth || h != fallbackWindowHeight {
		t.Fatalf("zero workArea: got %dx%d, want %dx%d", w, h, fallbackWindowWidth, fallbackWindowHeight)
	}

	tiny := mygo.Rectangle{Width: 600, Height: 400}
	tw, th := initialWindowSize(tiny)
	if tw > tiny.Width || th > tiny.Height || tw <= 0 || th <= 0 {
		t.Fatalf("tiny workArea %+v produced overflowing size %dx%d", tiny, tw, th)
	}
}

func TestResolvedTitleBarHeightMatchesPlatformBar(t *testing.T) {
	if got := resolvedTitleBarHeight(ui.TitleBar{Height: 54}); got != 54 {
		t.Fatalf("expected bar.Height 54 to win for exact traffic-light alignment, got %v", got)
	}
	if got := resolvedTitleBarHeight(ui.TitleBar{}); got != float32(platformTitleBarHeight()) {
		t.Fatalf("expected fallback height %d, got %v", platformTitleBarHeight(), got)
	}
}

func TestDesktopLayoutNavigationAndNativeSidebar(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	settingsOpened := false
	a.setWindowHooks(windowHooks{
		openSettings: func() { settingsOpened = true },
	})
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	if !tt.HasText("默认配置") || !tt.HasText("示例项目 1") {
		t.Fatalf("expected home grid layout initially, texts: %q", tt.Texts())
	}

	if err := tt.Click("示例配置 A"); err != nil {
		t.Fatalf("click sample config A: %v", err)
	}
	if a.activeConfigID != "cfg-1" || !tt.HasText("共120个频道") {
		t.Fatalf("expected active config cfg-1, id=%q texts=%q", a.activeConfigID, tt.Texts())
	}

	if err := tt.Click("收藏"); err != nil {
		t.Fatalf("click favorites tab: %v", err)
	}
	if a.activeTab != "favorites" || !tt.HasText("共 16 个频道") {
		t.Fatalf("expected favorites active, tab=%q texts=%q", a.activeTab, tt.Texts())
	}

	if err := tt.Click("搜索"); err != nil {
		t.Fatalf("click search tab: %v", err)
	}
	if a.activeTab != "search" || !tt.HasText("聚合搜索") || !tt.HasText("请输入您想要搜索的频道名称") {
		t.Fatalf("expected search page active, tab=%q texts=%q", a.activeTab, tt.Texts())
	}

	// Clicking Settings footer toolbar button opens Settings window without changing main activeTab.
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("click settings button: %v", err)
	}
	if !settingsOpened || a.activeTab != "search" {
		t.Fatalf("expected independent settings window opened and tab preserved, opened=%v tab=%q", settingsOpened, a.activeTab)
	}
}

func TestSidebarKeyboardNavigationWithoutSettingsTrap(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	settingsOpens := 0
	a.setWindowHooks(windowHooks{
		openSettings: func() { settingsOpens++ },
	})
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	// Focus sidebar by clicking 频道, then step down through every item including configs.
	if err := tt.Click("频道"); err != nil {
		t.Fatalf("click 频道: %v", err)
	}
	wantSteps := []struct {
		tab   string
		cfgID string
	}{
		{"favorites", "cfg-3"},
		{"configs", "cfg-3"},
		{"search", "cfg-3"},
		{"home", "cfg-1"},
		{"home", "cfg-2"},
		{"home", "cfg-3"},
	}
	for i, want := range wantSteps {
		tt.Key(0, ui.KeyDown)
		tt.Frame()
		if a.activeTab != want.tab || a.activeConfigID != want.cfgID {
			t.Fatalf("Down step %d: got tab=%q cfg=%q sel=%q, want tab=%q cfg=%q",
				i, a.activeTab, a.activeConfigID, a.sidebarSel, want.tab, want.cfgID)
		}
	}
	if settingsOpens != 0 {
		t.Fatalf("arrow navigation in sidebar must never open Settings, opened %d times", settingsOpens)
	}
}

func TestSidebarTypographyUnifiedNavigation(t *testing.T) {
	if sidebarNavFontSize != 13 || sidebarNavWeightIdle != 500 || sidebarNavWeightSelected != 600 {
		t.Fatalf("shared sidebar metrics = (%v, %d, %d), want (13, 500, 600)",
			sidebarNavFontSize, sidebarNavWeightIdle, sidebarNavWeightSelected)
	}
	if got := sidebarNavWeight(false); got != sidebarNavWeightIdle {
		t.Fatalf("idle sidebar weight = %d, want %d", got, sidebarNavWeightIdle)
	}
	if got := sidebarNavWeight(true); got != sidebarNavWeightSelected {
		t.Fatalf("selected sidebar weight = %d, want %d", got, sidebarNavWeightSelected)
	}

	// MyGo exposes no text-style introspection, so render reference text in the
	// same theme, font and process and compare its laid-out line height and ink
	// box with the sidebar labels. Weight never changes that box: the 500/600
	// selection rule is covered by sidebarNavWeight above.
	tk := kankanLobeTheme.Tokens(false)
	labelInk := func(tt *ui.Tester, r ui.Rect) (w, h float32) {
		img := tt.Image()
		minX, minY, maxX, maxY := 1e9, 1e9, -1e9, -1e9
		bg := img.RGBAAt(int(r.X+r.W)-2, int(r.Y)+1)
		bgL := 0.2126*float64(bg.R) + 0.7152*float64(bg.G) + 0.0722*float64(bg.B)
		for y := int(r.Y); y < int(r.Y+r.H); y++ {
			for x := int(r.X); x < int(r.X+r.W); x++ {
				c := img.RGBAAt(x, y)
				l := 0.2126*float64(c.R) + 0.7152*float64(c.G) + 0.0722*float64(c.B)
				if math.Abs(l-bgL) > 60 {
					minX, minY = math.Min(minX, float64(x)), math.Min(minY, float64(y))
					maxX, maxY = math.Max(maxX, float64(x)), math.Max(maxY, float64(y))
				}
			}
		}
		return float32(maxX - minX + 1), float32(maxY - minY + 1)
	}
	type refMetrics struct{ lineH, inkW, inkH float32 }
	// Use English labels so minimal headless Linux runners without CJK fonts
	// still rasterize real glyphs and measure genuine ink boxes.
	refApp := newApp()
	refApp.settings.language = "English"
	refApp.settings.appearance = "浅色"
	ref := func(text string, size float32, bg, fg s.Color) refMetrics {
		t.Helper()
		v := newUITester(t, refApp.mountWindowUI(windowMain, func(w *windowSignals) {
			applyAPTVTheme(w, false)
			ui.Current().Root().Style(s.Background(bg))
			ui.Text(text).Style(s.FontSize(size), s.FontWeight(s.Weight(sidebarNavWeightIdle)), s.TextColor(fg), s.SingleLine(true))
		}), 240, 80)
		v.Frame()
		r, ok := v.Find(text)
		if !ok {
			t.Fatalf("reference %q text missing, texts=%q", text, v.Texts())
		}
		w, h := labelInk(v, r)
		if w <= 0 || h <= 0 {
			t.Fatalf("reference %q painted no ink pixels (%vx%v)", text, w, h)
		}
		return refMetrics{r.H, w, h}
	}
	// Allow a pixel for platform hinting and fractional label offsets; a 14px
	// label differs from 13px by at least two ink pixels across.
	sameInk := func(gotW, gotH, wantW, wantH float32) bool {
		return math.Abs(float64(gotW-wantW)) <= 1 && math.Abs(float64(gotH-wantH)) <= 1
	}

	small := ref("Reference 13px", sidebarNavFontSize, tk.BgLayout, tk.Text)
	large := ref("Reference 16px", 16, tk.BgLayout, tk.Text)
	if small.lineH >= large.lineH {
		t.Fatalf("13px label height %v is not below the 16px height %v", small.lineH, large.lineH)
	}

	a := newApp()
	a.settings.language = "English"
	a.settings.appearance = "浅色"
	a.configs[0].Title = "Sample Config A"
	a.activeTab = "favorites" // Channels idle: its ink must match the plain-text reference
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	// Every main sidebar row, including a My Configs row, shares the 13px line.
	for _, label := range []string{"Channels", "Favorites", "Configs", "Search", "Sample Config A"} {
		r, ok := tt.Find(label)
		if !ok {
			t.Fatalf("main sidebar label %q missing, texts=%q", label, tt.Texts())
		}
		if r.H != small.lineH {
			t.Fatalf("main sidebar %q label height %v != shared 13px height %v", label, r.H, small.lineH)
		}
	}
	channel, ok := tt.Find("Channels")
	if !ok {
		t.Fatalf("main sidebar Channels missing, texts=%q", tt.Texts())
	}
	channelRef := ref("Channels", sidebarNavFontSize, tk.BgLayout, tk.Text)
	if w, h := labelInk(tt, channel); !sameInk(w, h, channelRef.inkW, channelRef.inkH) {
		t.Fatalf("main sidebar Channels ink %vx%v != shared 13px ink %vx%v",
			w, h, channelRef.inkW, channelRef.inkH)
	}

	// The inline Settings launcher names its ButtonBase, so Find returns the whole
	// button: crop past the 16px icon and compare the label ink box instead.
	launcherRef := ref("Settings", sidebarNavFontSize, tk.BgLayout, tk.Text)
	launcherLarge := ref("Settings", 16, tk.BgLayout, tk.Text)
	if launcherRef.inkW >= launcherLarge.inkW || launcherRef.inkH >= launcherLarge.inkH {
		t.Fatalf("reference ink did not grow from 13px %vx%v to 16px %vx%v",
			launcherRef.inkW, launcherRef.inkH, launcherLarge.inkW, launcherLarge.inkH)
	}
	launcher, ok := tt.Find("Settings")
	if !ok {
		t.Fatalf("inline Settings launcher missing, texts=%q", tt.Texts())
	}
	if w, h := labelInk(tt, ui.Rect{X: launcher.X + 30, Y: launcher.Y, W: launcher.W - 30, H: launcher.H}); !sameInk(w, h, launcherRef.inkW, launcherRef.inkH) {
		t.Fatalf("inline Settings label ink %vx%v != shared 13px ink %vx%v",
			w, h, launcherRef.inkW, launcherRef.inkH)
	}

	// Settings rail rows name their ButtonBase too, so Find returns the row:
	// crop past the 24px icon badge to the title ink.
	a.settingsCategoryID = "general" // Channels is an idle rail row here
	st := newUITester(t, a.settingsWindowView, 820, 660)
	st.Frame()
	rail, ok := st.Find("Channels")
	if !ok {
		t.Fatalf("settings rail Channels row missing, texts=%q", st.Texts())
	}
	railRef := ref("Channels", sidebarNavFontSize, tk.BgContainer, tk.Text)
	if w, h := labelInk(st, ui.Rect{X: rail.X + 40, Y: rail.Y, W: rail.W - 40, H: rail.H}); !sameInk(w, h, railRef.inkW, railRef.inkH) {
		t.Fatalf("settings rail Channels label ink %vx%v != shared 13px ink %vx%v",
			w, h, railRef.inkW, railRef.inkH)
	}
}

func TestSidebarTypographySettingsLauncherKeepsSelection(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	opens := 0
	a.setWindowHooks(windowHooks{openSettings: func() { opens++ }})
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	if err := tt.Click("收藏"); err != nil {
		t.Fatalf("click 收藏: %v", err)
	}
	if a.sidebarSel != "favorites" {
		t.Fatalf("expected favorites selected, sidebarSel=%q", a.sidebarSel)
	}
	for click := 1; click <= 2; click++ {
		if err := tt.Click("设置"); err != nil {
			t.Fatalf("click 设置 (%d): %v", click, err)
		}
		if opens != click {
			t.Fatalf("click %d of 设置 opened Settings %d times", click, opens)
		}
		if a.sidebarSel != "favorites" {
			t.Fatalf("click %d of 设置 mutated sidebar selection to %q", click, a.sidebarSel)
		}
	}
}

func TestShortcutSearchFilterAndExtraFrames(t *testing.T) {
	a := newApp()
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	tt.Key(ui.Cmd, ui.KeyBackslash)
	tt.Frame()
	if !a.collapsed {
		t.Fatal("expected Cmd+\\ shortcut to collapse sidebar")
	}
	tt.Key(ui.Cmd, ui.KeyBackslash)
	tt.Frame()
	if a.collapsed {
		t.Fatal("expected second Cmd+\\ shortcut to expand sidebar")
	}

	tt.SetWindowActive(false)
	tt.Frame()
	tt.SetWindowActive(true)
	tt.Frame()

	// Filter via bounded searchable toolbar category popover.
	if err := tt.Click("频道分类筛选"); err != nil {
		t.Fatalf("open category popover: %v", err)
	}
	if err := tt.Click("分类：分类一"); err != nil {
		t.Fatalf("select category 分类一 from popover: %v (texts=%q)", err, tt.Texts())
	}
	texts := tt.Texts()
	if a.selectedFilter != "分类一" || !slices.Contains(texts, "示例项目 1") || slices.Contains(texts, "示例项目 2") {
		t.Fatalf("expected filter 分类一 to keep item 1 and hide item 2, filter=%q texts=%q", a.selectedFilter, texts)
	}

	// Reset filter to all and verify inline search typing.
	if err := tt.Click("频道分类筛选"); err != nil {
		t.Fatalf("reopen category popover: %v", err)
	}
	if err := tt.Click("分类：全部频道"); err != nil {
		t.Fatalf("reset category to 全部频道: %v (texts=%q)", err, tt.Texts())
	}
	if err := tt.Click("搜索频道"); err != nil {
		t.Fatalf("focus search field: %v", err)
	}
	tt.Type("12")
	tt.Frame()
	if !tt.HasText("示例项目 12") || tt.HasText("示例项目 3") {
		t.Fatalf("expected search '12' to match only item 12, texts=%q", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	if a.searchQuery != "" || !tt.Focused("搜索频道") {
		t.Fatalf("first Escape should clear the search and keep focus, query=%q", a.searchQuery)
	}
	tt.Key(0, ui.KeyEscape)
	if active, _ := tt.TextInputActive(); active {
		t.Fatal("second Escape should move focus out of the search field")
	}
}

func TestShortcutCategoryPopoverSearch(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.previewPaused = true
	a.busyMessage = "刷新中"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	if err := tt.Click("频道分类筛选"); err != nil {
		t.Fatalf("open category popover: %v", err)
	}
	if !tt.Focused("搜索分类") {
		t.Fatal("category search should take focus on open")
	}
	for _, key := range []ui.Key{ui.KeyF, ui.KeyR, ui.KeyN} {
		tt.Key(ui.Cmd, key)
	}
	if !tt.Focused("搜索分类") || !a.previewPaused || a.addModalOpen {
		t.Fatal("page shortcuts ran behind the category popover")
	}
	tt.Type("无匹配")
	tt.Key(0, ui.KeyEnter)
	if !tt.Focused("搜索分类") || a.selectedFilter != "" {
		t.Fatal("submitting an unmatched search should leave the popover open")
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("分类")
	tt.Key(0, ui.KeyEnter)
	if a.selectedFilter != "分类一" || tt.HasText("搜索分类") {
		t.Fatalf("Enter should select the first match and close the popover, filter=%q", a.selectedFilter)
	}
	tt.Key(ui.Cmd, ui.KeyF)
	if !tt.Focused("搜索频道") {
		t.Fatal("Cmd+F should focus the toolbar search after closing the popover")
	}
}

func TestShortcutClearsConfigEditSelectionOnTabSwitch(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.activeTab = "configs"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	selectConfig := func() {
		a.configsEditMode = true
		a.configsEditSelected["cfg-3"] = true
		a.publishUI(changeCatalog)
		tt.Frame()
	}
	selectConfig()
	tt.Key(ui.Cmd, ui.Key1)
	if a.activeTab != "home" || a.configsEditMode || len(a.configsEditSelected) != 0 {
		t.Fatal("switching tabs by shortcut should clear the config edit selection")
	}
	tt.Key(ui.Cmd, ui.Key3)
	selectConfig()
	if err := tt.Click("收藏"); err != nil {
		t.Fatalf("switch to favorites through the sidebar: %v", err)
	}
	if a.activeTab != "favorites" || a.configsEditMode || len(a.configsEditSelected) != 0 {
		t.Fatal("switching tabs through the sidebar should clear the config edit selection")
	}
}

func TestRoundMainToolbarMenuWithoutChannels(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.activeConfigID = ""
	tt := newUITester(t, a.view, minWindowWidth, minWindowHeight)

	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("open toolbar menu without a config: %v", err)
	}
	if got := tt.Menu(); !slices.Equal(got, []string{"快速播放", "嗅探浏览器", "多屏分屏"}) {
		t.Fatalf("unexpected menu without a config: %q", got)
	}
	tt.CloseMenu()
	a.activeConfigID = "cfg-3"
	a.activeConfig().Channels = nil
	a.publishUI(changeNavigation | changeCatalog)
	tt.Frame()
	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("open toolbar menu for empty config: %v", err)
	}
	items := tt.Menu()
	refreshIndex := slices.Index(items, "刷新全部预览图")
	if refreshIndex < 0 || refreshIndex+1 >= len(items) || items[refreshIndex+1] != "刷新无预览频道" {
		t.Fatalf("refresh-all should precede missing-only refresh: %q", items)
	}
	if !slices.Contains(tt.Menu(), "批量选择频道") {
		t.Fatal("expected the batch command to be visible for an empty config")
	}
	if err := tt.ChooseMenuItem("批量选择频道"); err == nil || a.batchSelectMode {
		t.Fatal("batch command should be disabled for an empty config")
	}
}

func newPreviewRefreshTestApp(t *testing.T, channels ...model.Channel) (*app, *model.Config) {
	t.Helper()
	cfg := &model.Config{ID: "preview-refresh", Channels: channels}
	a := &app{activeTab: "home", activeConfigID: cfg.ID, configs: []*model.Config{cfg}, previewPaused: true}
	a.settings.language = "简体中文"
	a.settings.showPreview = true
	a.previewMgr = preview.NewManager("", "", 1, time.Second)
	t.Cleanup(func() {
		a.previewMgr.CancelAll()
		waitPreviewRefreshTest(t, a)
		pagesExtraByApp.Delete(a)
	})
	return a, cfg
}

func waitPreviewRefreshTest(t *testing.T, a *app) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.previewMgr.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func seedPreviewRefreshTest(t *testing.T, a *app, key string) image.Image {
	t.Helper()
	cacheDir := t.TempDir()
	sum := sha256.Sum256([]byte(key))
	file, err := os.Create(filepath.Join(cacheDir, fmt.Sprintf("%x.jpg", sum[:12])))
	if err != nil {
		t.Fatal(err)
	}
	err = jpeg.Encode(file, image.NewRGBA(image.Rect(0, 0, 8, 4)), nil)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("write cached cover: %v / %v", err, closeErr)
	}
	a.previewMgr = preview.NewManager(cacheDir, "", 1, time.Second)
	waitPreviewRefreshTest(t, a)
	img, ok := a.previewMgr.GetThumbnail(key)
	if !ok {
		t.Fatal("failed to seed cached cover")
	}
	return img
}

func assertPreviewRefreshNotice(t *testing.T, a *app, want string) {
	t.Helper()
	if n := len(a.pendingToasts); n != 1 || a.pendingToasts[0].Title != want {
		t.Fatalf("notices = %+v, want %q", a.pendingToasts, want)
	}
}

func TestRefreshAllHomePreviews(t *testing.T) {
	cached := model.Channel{model.KeyName: "News 1", model.KeyGroupTitle: "Live", model.KeyURL: "https://example.test/1"}
	unmatched := model.Channel{model.KeyName: "Sports", model.KeyGroupTitle: "Live", model.KeyURL: "https://example.test/2"}
	banned := model.Channel{model.KeyName: "News 2", model.KeyGroupTitle: "Hidden", model.KeyURL: "https://example.test/3"}
	otherCategory := model.Channel{model.KeyName: "News 3", model.KeyGroupTitle: "Radio", model.KeyURL: "https://example.test/4"}
	noRoute := model.Channel{model.KeyName: "News 4", model.KeyGroupTitle: "Live"}
	a, cfg := newPreviewRefreshTestApp(t, cached, unmatched, banned, otherCategory, noRoute)
	cfg.BanCategoryList = []string{"Hidden"}
	a.selectedFilter = "Live"
	a.searchQuery = "  NEWS  "
	revBefore := maskRevisions(a.ensureRevisionSignal().Peek(), changeCatalogCards)

	key := a.channelProbeCacheKey(cfg, cached)
	img := seedPreviewRefreshTest(t, a, key)
	if a.previewMgr.IsMemoryThumbnailStale(key, time.Hour) {
		t.Fatal("fixture cover is already stale")
	}
	a.refreshAllPreviewsForActive()

	armed := a.pagesExtra().manualPreviewKeys
	redraws := 0
	if maskRevisions(a.ensureRevisionSignal().Peek(), changeCatalogCards) != revBefore {
		redraws = 1
	}
	if _, ok := armed[key]; !ok || len(armed) != 1 || a.previewPaused || redraws != 1 {
		t.Fatalf("armed = %v, paused = %v, redraws = %d", armed, a.previewPaused, redraws)
	}
	if got, ok := a.previewMgr.GetMemoryThumbnail(key); !ok || got != img || !a.previewMgr.IsMemoryThumbnailStale(key, time.Hour) {
		t.Fatal("refresh should preserve the cached image and mark it stale")
	}
	if busy, _ := a.previewMgr.IsPendingOrCooling(key); busy {
		t.Fatal("refresh-all scheduled a capture before any card rendered")
	}
	assertPreviewRefreshNotice(t, a, "已开始刷新全部 1 个频道预览图...")

	// Without category/search constraints, the action still excludes banned and URL-less items.
	a.selectedFilter, a.searchQuery, a.pendingToasts = "", "", nil
	a.refreshAllPreviewsForActive()
	armed = a.pagesExtra().manualPreviewKeys
	if len(armed) != 3 {
		t.Fatalf("unfiltered refresh armed %d covers, want 3", len(armed))
	}
	for _, ch := range []model.Channel{cached, unmatched, otherCategory} {
		if _, ok := armed[a.channelProbeCacheKey(cfg, ch)]; !ok {
			t.Errorf("missing manual refresh for %s", ch.Name())
		}
	}
	assertPreviewRefreshNotice(t, a, "已开始刷新全部 3 个频道预览图...")
}

func TestRefreshAllHomePreviewsLargePlaylist(t *testing.T) {
	const count = 10001
	channels := make([]model.Channel, count)
	for i := range channels {
		channels[i] = model.Channel{model.KeyURL: fmt.Sprintf("preview-fixture://channel/%d", i)}
	}
	a, cfg := newPreviewRefreshTestApp(t, channels...)
	a.refreshAllPreviewsForActive()
	if got := len(a.pagesExtra().manualPreviewKeys); got != count {
		t.Fatalf("armed %d channels, want %d", got, count)
	}
	for _, ch := range channels {
		if busy, _ := a.previewMgr.IsPendingOrCooling(a.channelProbeCacheKey(cfg, ch)); busy {
			t.Fatal("off-screen capture was scheduled")
		}
	}
	assertPreviewRefreshNotice(t, a, "已开始刷新全部 10001 个频道预览图...")
}

func TestRefreshAllHomePreviewsRespectsQuickFilters(t *testing.T) {
	hd := model.Channel{model.KeyName: "HD", model.KeyURL: "https://example.test/hd", "dpi": "1080p"}
	sd := model.Channel{model.KeyName: "SD", model.KeyURL: "https://example.test/sd", "dpi": "480p"}
	a, cfg := newPreviewRefreshTestApp(t, hd, sd)
	a.pagesExtra().homeFilterMask = homeFilterHD
	hdKey, sdKey := a.channelProbeCacheKey(cfg, hd), a.channelProbeCacheKey(cfg, sd)
	seedPreviewRefreshTest(t, a, hdKey)
	seedPreviewRefreshTest(t, a, sdKey)

	a.refreshAllPreviewsForActive()

	if !a.hasManualPreviewKey(cfg, hdKey) || a.hasManualPreviewKey(cfg, sdKey) {
		t.Fatalf("HD filter armed unexpected covers: %v", a.pagesExtra().manualPreviewKeys)
	}
	if a.previewMgr.IsMemoryThumbnailStale(sdKey, time.Hour) {
		t.Fatal("refresh invalidated a cover outside the Home filter")
	}
}

func TestRefreshAllHomePreviewsInvalidatesVisibleLatencies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	for _, tt := range []struct {
		name       string
		show, hide bool
	}{
		{name: "shown", show: true},
		{name: "hidden globally"},
		{name: "hidden by config", show: true, hide: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ch := model.Channel{model.KeyURL: server.URL}
			a, cfg := newPreviewRefreshTestApp(t, ch)
			a.settings.showDelay = tt.show
			cfg.HideDelay = tt.hide
			key := a.channelProbeCacheKey(cfg, ch)
			a.previewMgr.RequestLatency(t.Context(), server.Client(), key, ch.URL(), "", nil, nil)
			waitPreviewRefreshTest(t, a)
			if _, ok := a.previewMgr.GetLatency(key); !ok {
				t.Fatal("failed to seed latency cache")
			}
			a.refreshAllPreviewsForActive()
			if _, ok := a.previewMgr.GetLatency(key); ok != (!tt.show || tt.hide) {
				t.Errorf("latency cached after refresh = %v", ok)
			}
		})
	}
}

func TestRefreshAllHomePreviewGuards(t *testing.T) {
	tests := []struct {
		name, notice           string
		show, disabled, simple bool
	}{
		{name: "global setting first", disabled: true, simple: true, notice: "已在设置中关闭预览图"},
		{name: "config setting second", show: true, disabled: true, simple: true, notice: "当前配置已关闭预览图"},
		{name: "simple view third", show: true, simple: true, notice: "当前为简洁视图，未展示预览图"},
		{name: "empty list", show: true, notice: "暂无可用线路"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, cfg := newPreviewRefreshTestApp(t)
			a.settings.showPreview = tt.show
			cfg.NoPreview = tt.disabled
			if tt.simple {
				a.settings.listStyle = "简洁"
			}
			a.refreshAllPreviewsForActive()
			assertPreviewRefreshNotice(t, a, tt.notice)
			if wantPaused := !tt.show || tt.disabled || tt.simple; a.previewPaused != wantPaused {
				t.Errorf("paused = %v, want %v", a.previewPaused, wantPaused)
			}
			if len(a.pagesExtra().manualPreviewKeys) != 0 {
				t.Fatal("unexpected armed keys")
			}
		})
	}
}

func TestRefreshAllHomePreviewsRejectsObsoleteDispatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	for name, change := range map[string]func(*app, *model.Config){
		"tab departure": func(a *app, _ *model.Config) { a.activeTab = "configs" },
		"VOD": func(a *app, cfg *model.Config) {
			cfg.Type = model.ConfigTypeXtream
			a.vodSeries().activeTab = homeModeVOD
		},
		"Series": func(a *app, cfg *model.Config) {
			cfg.Type = model.ConfigTypeStalker
			a.vodSeries().activeTab = homeModeSeries
		},
		"config":          func(a *app, _ *model.Config) { a.activeConfigID = "" },
		"revision":        func(a *app, cfg *model.Config) { a.bumpConfigRev(cfg.ID) },
		"store epoch":     func(a *app, _ *model.Config) { a.storeEpoch.Add(1) },
		"restore pending": func(a *app, _ *model.Config) { a.storeRestorePending.Store(true) },
		"new request":     func(a *app, cfg *model.Config) { a.beginManualPreviewRefresh(cfg) },
		"filter":          func(a *app, _ *model.Config) { a.selectedFilter = "other" },
		"search":          func(a *app, _ *model.Config) { a.searchQuery = "other" },
		"network":         func(a *app, _ *model.Config) { a.settings.customUserAgent = "new UA" },
		"pause":           func(a *app, _ *model.Config) { a.previewPaused = true },
		"global":          func(a *app, _ *model.Config) { a.settings.showPreview = false },
		"config disabled": func(_ *app, cfg *model.Config) { cfg.NoPreview = true },
	} {
		t.Run(name, func(t *testing.T) {
			ch := model.Channel{model.KeyURL: server.URL}
			a, cfg := newPreviewRefreshTestApp(t, ch)
			a.settings.showDelay = true
			key := a.channelProbeCacheKey(cfg, ch)
			img := seedPreviewRefreshTest(t, a, key)
			a.previewMgr.RequestLatency(t.Context(), server.Client(), key, ch.URL(), "", nil, nil)
			waitPreviewRefreshTest(t, a)
			if _, ok := a.previewMgr.GetLatency(key); !ok {
				t.Fatal("failed to seed cached latency")
			}
			queued := make(chan func(), 1)
			a.dispatchFn = func(fn func()) { queued <- fn }
			a.refreshAllPreviewsForActive()
			select {
			case publish := <-queued:
				change(a, cfg)
				publish()
			case <-time.After(5 * time.Second):
				t.Fatal("refresh did not dispatch")
			}
			if len(a.pagesExtra().manualPreviewKeys) != 0 || len(a.pendingToasts) != 0 {
				t.Fatal("obsolete refresh published after its inputs changed")
			}
			if got, ok := a.previewMgr.GetMemoryThumbnail(key); !ok || got != img ||
				a.previewMgr.IsMemoryThumbnailStale(key, time.Hour) {
				t.Fatal("obsolete refresh changed the cached cover")
			}
			if _, ok := a.previewMgr.GetLatency(key); !ok {
				t.Fatal("obsolete refresh invalidated the cached latency")
			}
		})
	}
}

func TestManualPreviewRefreshRetriesDroppedCapture(t *testing.T) {
	for _, evict := range []bool{false, true} {
		name := "rejected"
		if evict {
			name = "evicted"
		}
		t.Run(name, func(t *testing.T) {
			ch := model.Channel{model.KeyURL: "preview-fixture://cached"}
			a, cfg := newPreviewRefreshTestApp(t, ch)
			key := a.channelProbeCacheKey(cfg, ch)
			old := seedPreviewRefreshTest(t, a, key)
			a.refreshAllPreviewsForActive()

			mgr := a.previewMgr
			request := func() { a.requestChannelPreviewAndLatencyKeyed(cfg, ch, key, false, false) }
			release := make(chan struct{})
			releaseWorker := sync.OnceFunc(func() { close(release) })
			defer releaseWorker()
			if evict {
				// A worker holds its slot until its callback returns. Keep the one
				// slot occupied while filling the queue with newer visible keys.
				started := make(chan struct{})
				mgr.RequestThumbnail(t.Context(), preview.ThumbnailRequest{
					Key: "blocked", StreamURL: ch.URL(), Force: true,
				}, func(preview.ThumbnailResult) {
					close(started)
					<-release
				})
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("capture did not occupy the worker")
				}
				request()
				if busy, _ := mgr.IsPendingOrCooling(key); !busy {
					t.Fatal("target capture did not enter the queue")
				}
				for i := 0; i < 1024; i++ {
					busy, _ := mgr.IsPendingOrCooling(key)
					if !busy {
						break
					}
					mgr.RequestThumbnail(t.Context(), preview.ThumbnailRequest{
						Key: fmt.Sprintf("newer-%d", i), StreamURL: ch.URL(), Force: true,
					}, nil)
				}
				if busy, _ := mgr.IsPendingOrCooling(key); busy {
					t.Fatal("newer captures did not evict the target from the queue")
				}
			} else {
				mgr.Configure(0, time.Second)
				request()
				if busy, _ := mgr.IsPendingOrCooling(key); busy {
					t.Fatal("disabled queue accepted the capture")
				}
				mgr.Configure(1, time.Second)
			}
			if img, ok := mgr.GetMemoryThumbnail(key); !ok || img != old {
				t.Fatal("the old cover should remain available after the capture was dropped")
			}
			if !a.hasManualPreviewKey(cfg, key) {
				t.Fatal("dropping the capture consumed the manual refresh")
			}

			// Count only the target's UI completion. The unsupported transport
			// returns deterministically without running FFmpeg or using a network.
			completions := make(chan func(), 1)
			a.dispatchUIFn = func(_ uiChange, fn func()) { completions <- fn }
			a.dispatchUIQuietFn = func(fn func() uiChange) { completions <- func() { _ = fn() } }
			request()
			if evict {
				if busy, _ := mgr.IsPendingOrCooling(key); !busy {
					t.Fatal("the next render did not queue the manual capture again")
				}
				releaseWorker()
			}
			waitPreviewRefreshTest(t, a)
			select {
			case complete := <-completions:
				complete()
			default:
				t.Fatal("the next render did not retry the capture")
			}
			if a.hasManualPreviewKey(cfg, key) {
				t.Fatal("a completed capture did not retire the manual refresh")
			}
		})
	}
}

func TestManualPreviewRefreshScope(t *testing.T) {
	ch := model.Channel{model.KeyName: "News", model.KeyURL: "preview-fixture://news"}
	other := model.Channel{model.KeyName: "Sports", model.KeyURL: "preview-fixture://sports"}
	t.Run("new refresh replaces keys", func(t *testing.T) {
		a, cfg := newPreviewRefreshTestApp(t, ch, other)
		a.refreshAllPreviewsForActive()
		a.searchQuery = "sports"
		a.refreshAllPreviewsForActive()
		if len(a.pagesExtra().manualPreviewKeys) != 1 || !a.hasManualPreviewKey(cfg, a.channelProbeCacheKey(cfg, other)) {
			t.Fatal("the new refresh did not replace the previous set of keys")
		}
	})
	t.Run("identical key in another scope", func(t *testing.T) {
		a, cfg := newPreviewRefreshTestApp(t, ch)
		a.refreshAllPreviewsForActive()
		key := a.channelProbeCacheKey(cfg, ch)
		if !a.hasManualPreviewKey(cfg, key) || a.hasManualPreviewKey(nil, key) {
			t.Fatal("the armed key should only apply to the refreshed config")
		}
		a.bumpConfigRev(cfg.ID)
		if a.hasManualPreviewKey(cfg, key) {
			t.Fatal("the next config revision inherited an older manual refresh")
		}
	})
	for name, reset := range map[string]func(*app){
		"stop":                (*app).stopFetchingPreviews,
		"bitmap clear":        (*app).clearThumbBitmaps,
		"memory pressure":     (*app).handleMemoryPressure,
		"desktop memory trim": (*app).trimDesktopMemoryCaches,
		"switch away and back": func(a *app) {
			id := a.activeConfigID
			a.adoptActiveConfig("next")
			a.adoptActiveConfig(id)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := newPreviewRefreshTestApp(t, ch)
			a.configs = append(a.configs, &model.Config{ID: "next"})
			a.refreshAllPreviewsForActive()
			if len(a.pagesExtra().manualPreviewKeys) != 1 {
				t.Fatal("refresh did not arm the fixture key")
			}
			reset(a)
			if a.pagesExtra().manualPreviewKeys != nil {
				t.Fatal("lifecycle reset retained manual refresh keys")
			}
		})
	}
}

func TestManualPreviewRefreshIgnoresOlderCompletion(t *testing.T) {
	ch := model.Channel{model.KeyURL: "preview-fixture://cached"}
	a, cfg := newPreviewRefreshTestApp(t, ch)
	key := a.channelProbeCacheKey(cfg, ch)
	a.refreshAllPreviewsForActive()

	completions := make(chan func(), 1)
	a.dispatchUIFn = func(_ uiChange, fn func()) { completions <- fn }
	a.dispatchUIQuietFn = func(fn func() uiChange) { completions <- func() { _ = fn() } }
	a.requestChannelPreviewAndLatencyKeyed(cfg, ch, key, false, false)
	waitPreviewRefreshTest(t, a)

	a.dispatchUIFn = nil
	a.dispatchUIQuietFn = nil
	a.refreshAllPreviewsForActive()
	select {
	case complete := <-completions:
		complete()
	default:
		t.Fatal("the first capture did not dispatch a completion")
	}
	if !a.hasManualPreviewKey(cfg, key) {
		t.Fatal("the first capture retired the same key from a newer refresh")
	}
}

func TestRefreshFavoritesPreviews(t *testing.T) {
	a, cfg := newPreviewRefreshTestApp(t)
	a.activeTab = "favorites"
	// Unknown transport makes the manager record the capture deterministically
	// without launching FFmpeg or contacting a network endpoint.
	ch := model.Channel{model.KeyName: "News", model.KeyURL: "preview-fixture://cached"}
	owner := &model.Config{Headers: map[string]string{"User-Agent": "Favorite source UA"}}
	favorite := source.SnapshotChannelWithSource(ch, owner)
	favorite[model.KeyEntryID] = favorite.RecomputeKey()
	a.favorites = []model.Favorite{{Key: favorite.Key(), Channel: favorite}}
	a.favSearchQuery = "news"
	cfg.NoPreview = true // The active Home config is not the Favorites playback context.
	key := a.channelProbeCacheKeyCached(nil, favorite, itemSelectionID(favorite, true))
	img := seedPreviewRefreshTest(t, a, key)

	a.refreshAllPreviewsForFavorites()
	assertPreviewRefreshNotice(t, a, "已开始刷新全部 1 个频道预览图...")
	if _, armed := a.pagesExtra().manualPreviewKeys[key]; !armed {
		t.Fatal("Favorites refresh did not arm the exact keyed card")
	}
	if got, ok := a.previewMgr.GetMemoryThumbnail(key); !ok || got != img || !a.previewMgr.IsMemoryThumbnailStale(key, time.Hour) {
		t.Fatal("Favorites refresh should keep the old cover until the capture replaces it")
	}
	// The refresh started before a UI dispatcher was installed: let its
	// captures finish so none publishes into the retained window below.
	waitPreviewRefreshTest(t, a)
	a.enableAutoProbes = true
	completions := make(chan func(), 1)
	a.dispatchUIFn = func(_ uiChange, fn func()) { completions <- fn }
	a.dispatchUIQuietFn = func(fn func() uiChange) { completions <- func() { _ = fn() } }
	newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountFavoritesPage(w)
	}), fallbackWindowWidth, fallbackWindowHeight).Frame()
	waitPreviewRefreshTest(t, a)
	a.enableAutoProbes = false
	a.dispatchUIFn = nil
	a.dispatchUIQuietFn = nil
	select {
	case complete := <-completions:
		complete()
	default:
		t.Fatal("card failed to dispatch the manual capture result")
	}
	if _, armed := a.pagesExtra().manualPreviewKeys[key]; armed {
		t.Fatal("card failed to consume its manual refresh")
	}
	if busy, _ := a.previewMgr.IsPendingOrCooling(key); !busy {
		t.Fatal("card failed to attempt a recapture despite the cached cover")
	}

	// Missing-only refresh skips the cached favorite and every filtered-out row.
	a.pendingToasts = nil
	for i := range 34 {
		ch := model.Channel{model.KeyName: fmt.Sprintf("News %d", i), model.KeyURL: fmt.Sprintf("preview-fixture://missing/%d", i)}
		a.favorites = append(a.favorites, model.Favorite{Key: ch.Key(), Channel: ch})
	}
	hidden := model.Channel{model.KeyName: "Sports", model.KeyURL: "preview-fixture://hidden"}
	a.favorites = append(a.favorites, model.Favorite{Key: hidden.Key(), Channel: hidden})
	a.favoritesRev++
	// Clear the deliberate failure cooldown above so the cached favorite must be skipped by
	// the missing-only check itself.
	a.previewMgr.InvalidateThumbnails([]string{key})
	// Queue the scan and every capture completion so none publishes straight
	// from a preview worker after the tester records its reactive cleanliness.
	captures := make(chan func(), 64)
	a.dispatchMu.Lock()
	a.dispatchUIFn = func(_ uiChange, fn func()) { captures <- fn }
	a.dispatchUIQuietFn = func(fn func() uiChange) { captures <- func() { _ = fn() } }
	a.dispatchMu.Unlock()
	a.refreshMissingPreviewsForFavorites()
drainCaptures:
	for {
		select {
		case fn := <-captures:
			fn()
			continue
		default:
		}
		waitPreviewRefreshTest(t, a)
		select {
		case fn := <-captures:
			fn()
		default:
			break drainCaptures
		}
	}
	a.dispatchMu.Lock()
	a.dispatchUIFn = nil
	a.dispatchUIQuietFn = nil
	a.dispatchMu.Unlock()
	assertPreviewRefreshNotice(t, a, "已开始刷新 32 个无预览频道...")
	for i, fav := range a.favorites {
		busy, _ := a.previewMgr.IsPendingOrCooling(a.channelProbeCacheKey(nil, fav.Channel))
		if want := i >= 1 && i <= 32; busy != want {
			t.Errorf("capture attempted for %s = %v, want %v", fav.Channel.Name(), busy, want)
		}
	}
}

func TestFavoritesPreviewRefreshMenu(t *testing.T) {
	a, _ := newPreviewRefreshTestApp(t)
	a.activeTab = "favorites"
	tester := newMainShellTester(t, a, fallbackWindowWidth, 100, func(w *windowSignals, shell *mainShell) {
		a.renderFavoritesToolbar(w, shell, func(key string) string { return i18n.T(a.settings.language, key) })
	})
	if err := tester.Click("更多操作"); err != nil {
		t.Fatal(err)
	}
	want := []string{"刷新全部预览图", "刷新无预览频道", "恢复获取预览图"}
	if got := tester.Menu(); !slices.Equal(got, want) {
		t.Fatalf("Favorites preview menu = %q, want %q", got, want)
	}
	if err := tester.ChooseMenuItem("恢复获取预览图"); err != nil || a.previewPaused {
		t.Fatalf("resume failed: %v", err)
	}
	if err := tester.Click("更多操作"); err != nil {
		t.Fatal(err)
	}
	if err := tester.ChooseMenuItem("停止获取预览图"); err != nil || !a.previewPaused {
		t.Fatalf("pause failed: %v", err)
	}
	if err := tester.Click("更多操作"); err != nil {
		t.Fatal(err)
	}
	a.pendingToasts = nil
	if err := tester.ChooseMenuItem("刷新全部预览图"); err != nil || a.previewPaused {
		t.Fatalf("refresh all failed: %v", err)
	}
	assertPreviewRefreshNotice(t, a, "暂无可用线路")
}

func TestPreviewRefreshBatchActions(t *testing.T) {
	for _, tab := range []string{"home", "favorites"} {
		t.Run(tab, func(t *testing.T) {
			selected := model.Channel{model.KeyName: "News 1", model.KeyURL: "https://example.test/1"}
			unselected := model.Channel{model.KeyName: "News 2", model.KeyURL: "https://example.test/2"}
			hidden := model.Channel{model.KeyName: "Sports", model.KeyURL: "https://example.test/3"}
			a, cfg := newPreviewRefreshTestApp(t, selected, unselected, hidden)
			a.activeTab, a.batchSelectMode = tab, true
			a.searchQuery, a.favSearchQuery = "News", "News"

			var view func()
			favorites := tab == "favorites"
			if favorites {
				for _, ch := range cfg.Channels {
					a.favorites = append(a.favorites, model.Favorite{Key: ch.Key(), Channel: ch})
				}
				cfg = nil
				view = a.mountWindowUI(windowMain, func(w *windowSignals) {
					applyAPTVTheme(w, false)
					a.mountFavoritesPage(w)
				})
			} else {
				view = a.mountWindowUI(windowMain, func(w *windowSignals) {
					applyAPTVTheme(w, false)
					a.mountChannelsPage(w)
				})
			}
			tester := newUITester(t, view, fallbackWindowWidth, fallbackWindowHeight)
			_ = tester.Click("刷新预览图")
			if !a.previewPaused || len(a.pendingToasts) != 0 {
				t.Fatal("batch refresh was enabled without a listed selection")
			}

			a.setBatchSelected(itemSelectionID(selected, favorites), true)
			a.setBatchSelected(itemSelectionID(hidden, favorites), true)
			tester.Frame()
			if err := tester.Click("刷新预览图"); err != nil {
				t.Fatal(err)
			}
			armed := a.pagesExtra().manualPreviewKeys
			if _, ok := armed[a.channelProbeCacheKey(cfg, selected)]; !ok || len(armed) != 1 || a.previewPaused {
				t.Fatalf("armed = %v, paused = %v", armed, a.previewPaused)
			}
			assertPreviewRefreshNotice(t, a, "已开始刷新 1 个选中频道预览图...")
		})
	}
}

func TestRoundMainToolbarRefreshTooltip(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	refresh, ok := tt.Find("刷新")
	if !ok {
		t.Fatal("missing refresh button")
	}
	tt.MoveTo(ui.Point{X: refresh.X + refresh.W/2, Y: refresh.Y + refresh.H/2})
	tt.Advance(time.Second)
	refreshLabels := 0
	for _, label := range tt.Texts() {
		if label == "刷新" {
			refreshLabels++
		}
	}
	if refreshLabels != 1 || !slices.Contains(tt.Texts(), "刷新当前配置") || !slices.Contains(tt.Texts(), "R") {
		t.Fatalf("expected one refresh tooltip with its shortcut, texts=%q", tt.Texts())
	}
}

func TestRoundMainToastCanBeClosed(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.SetLocale("en")
	a.setInfoNotice("Main window notice")
	tt.Frame()
	tt.Advance(500 * time.Millisecond)
	if !tt.HasText("Main window notice") {
		t.Fatal("main window did not render the notice")
	}
	if err := tt.Click("Close"); err != nil {
		t.Fatalf("close main window notice: %v", err)
	}
	tt.Advance(500 * time.Millisecond)
	if tt.HasText("Main window notice") {
		t.Fatal("main window notice remained visible after clicking Close")
	}
}

func TestCrossPlatformTitleBarAndMinimumWidthBounds(t *testing.T) {
	aMac := newApp()
	aMac.settings.language = "简体中文"
	ttMac := newUITester(t, aMac.view, 1080, 680)
	ttMac.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	ttMac.Frame()

	toggleRect, ok := ttMac.Find("收起侧边栏")
	if !ok {
		t.Fatal("expected sidebar toggle button on macOS")
	}
	if toggleRect.X < 84 {
		t.Fatalf("expected macOS toggle right of traffic lights (Left=78), got X=%.1f", toggleRect.X)
	}
	centerY := toggleRect.Y + toggleRect.H/2
	if centerY < 25 || centerY > 27 {
		t.Fatalf("expected macOS toggle centered near y=26 in 52 DIP bar, got centerY=%.1f rect=%+v", centerY, toggleRect)
	}
	// Changing the title bar height after mount must move the sidebar toggle
	// reactively on every OS, not stay stuck on platformTitleBarHeight().
	ttMac.SetTitleBar(ui.TitleBar{Height: 64, Left: 78, Bottom: 33})
	ttMac.Frame()
	toggleTall, ok := ttMac.Find("收起侧边栏")
	if !ok {
		t.Fatal("expected sidebar toggle button after title bar height change")
	}
	if tallCenterY := toggleTall.Y + toggleTall.H/2; tallCenterY < 31 || tallCenterY > 33 {
		t.Fatalf("expected toggle centered near y=32 in 64 DIP bar, got centerY=%.1f rect=%+v", tallCenterY, toggleTall)
	}

	// Minimum supported main window width (720 DIP) with widest sidebar (260 DIP) + long title + active busy refresh.
	aMin := newApp()
	aMin.settings.language = "简体中文"
	aMin.sidebarWidth = maxSidebarWidth
	aMin.configs[2].Title = "这是一个非常非常长的直播源订阅配置名称用来验证最小窗口宽度不挤出按钮"
	aMin.busyMessage = "正在刷新「这是一个非常非常长的直播源订阅配置名称用来验证最小窗口宽度不挤出按钮」..."
	ttMin := newUITester(t, aMin.view, minWindowWidth, minWindowHeight)
	ttMin.SetTitleBar(ui.TitleBar{Height: 48, Right: 138, Bottom: 48})
	ttMin.Frame()

	searchRect, ok := ttMin.Find("搜索频道")
	if !ok {
		t.Fatal("expected search field visible at 720-DIP min width with 260-DIP sidebar during refresh")
	}
	qpRect, ok := ttMin.Find("快速播放")
	if !ok {
		t.Fatal("expected quick play button visible at 720-DIP min width with 260-DIP sidebar during refresh")
	}
	maxRight := float32(minWindowWidth - 138)
	if searchRect.X+searchRect.W > maxRight {
		t.Fatalf("search field overlaps Windows caption buttons: %.1f > %.1f", searchRect.X+searchRect.W, maxRight)
	}
	if qpRect.X+qpRect.W > maxRight {
		t.Fatalf("quick play button overlaps Windows caption buttons: %.1f > %.1f", qpRect.X+qpRect.W, maxRight)
	}
	if slices.Contains(ttMin.Texts(), "F") {
		t.Fatal("the narrow search should omit its shortcut cap")
	}
	ttMin.Key(ui.Cmd, ui.KeyF)
	if !ttMin.Focused("搜索频道") {
		t.Fatal("Cmd+F should still focus the narrow search")
	}
	if err := ttMin.Click("频道分类筛选"); err != nil {
		t.Fatalf("open category popover beside a busy narrow toolbar: %v", err)
	}
	if !ttMin.Focused("搜索分类") {
		t.Fatal("the narrow category trigger should open the popover at a usable position")
	}

	// Minimum supported player window width (640 DIP) on Windows with drawer open (bar.Right = 138).
	aMin.openChannelInPlayer(aMin.configs[2].Channels[0], aMin.configs[2].Channels, 0)
	aMin.player.drawerOpen = true
	ptWin := newUITester(t, func() { aMin.playerView(nil) }, 640, 400)
	// First verify a same-height Right inset update (matching Linux/Windows
	// where Height stays equal to platformTitleBarHeight() while Right arrives).
	ptWin.SetTitleBar(ui.TitleBar{Height: float32(platformTitleBarHeight()), Right: 138, Bottom: float32(platformTitleBarHeight())})
	ptWin.Frame()
	if sameHClose, ok := ptWin.Find("收起"); !ok {
		t.Fatal("expected drawer close button after same-height Right inset update")
	} else if sameHClose.X+sameHClose.W > 640-138 {
		t.Fatalf("player drawer close button overlaps caption area after same-height Right inset update: %.1f > %d", sameHClose.X+sameHClose.W, 640-138)
	}
	ptWin.SetTitleBar(ui.TitleBar{Height: 48, Right: 138, Bottom: 48})
	ptWin.Frame()

	closeRect, ok := ptWin.Find("收起")
	if !ok {
		t.Fatal("expected drawer close button in player window")
	}
	if closeRect.X+closeRect.W > 640-138 {
		t.Fatalf("player drawer close button overlaps Windows caption area: %.1f > %d", closeRect.X+closeRect.W, 640-138)
	}
	// Drawer tabs sit on a dedicated full-width row below the titlebar, so clicking 节目单 and 线路 succeeds cleanly.
	if err := ptWin.Click("节目单"); err != nil {
		t.Fatalf("click 节目单 tab at 640-DIP Windows player: %v", err)
	}
	if aMin.player.drawerTab != 1 || !ptWin.HasText("暂未获取到该频道的节目单") {
		t.Fatalf("expected empty EPG drawer on tab 1, tab=%d texts=%q", aMin.player.drawerTab, ptWin.Texts())
	}
	if err := ptWin.Click("线路"); err != nil {
		t.Fatalf("click 线路 tab at 640-DIP Windows player: %v", err)
	}
	if aMin.player.drawerTab != 2 {
		t.Fatalf("expected routes drawer tab 2, got %d", aMin.player.drawerTab)
	}
	pauseRect, ok := ptWin.Find("暂停")
	if !ok {
		t.Fatal("expected Play/Pause button directly reachable at player minimum width 640")
	}
	if pauseRect.X+pauseRect.W > 640-280 {
		t.Fatalf("player Play/Pause button overflows main viewport: %.1f > %d", pauseRect.X+pauseRect.W, 640-280)
	}
}

func TestAPTVExactEmptyStatesQuickPlaySettingsAndPlayer(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	// 1. Home empty state.
	if !tt.HasText("频道列表") || !tt.HasText("共 0 个频道") || !tt.HasText("请先添加并应用一个配置") || !tt.HasText("如何开始?") {
		t.Fatalf("home empty state mismatch, texts=%q", tt.Texts())
	}

	// 2. Favorites empty state.
	if err := tt.Click("收藏"); err != nil {
		t.Fatalf("click 收藏: %v", err)
	}
	if !tt.HasText("右键频道可收藏") {
		t.Fatalf("favorites empty state mismatch, texts=%q", tt.Texts())
	}

	// 3. Configs empty state.
	if err := tt.Click("配置"); err != nil {
		t.Fatalf("click 配置: %v", err)
	}
	if !tt.HasText("配置中心") || !tt.HasText("共 0 项配置") || !tt.HasText("请点击右上角添加按钮添加配置") || !tt.HasText("查看配置同步教程") {
		t.Fatalf("configs empty state mismatch, texts=%q", tt.Texts())
	}
	titleBounds, ok1 := tt.Find("请点击右上角添加按钮添加配置")
	linkBounds, ok2 := tt.Find("查看配置同步教程")
	if !ok1 || !ok2 {
		t.Fatalf("missing configs empty state bounds: title=%t link=%t", ok1, ok2)
	}
	if addBounds, ok := tt.Find("添加配置"); ok && addBounds.Y >= titleBounds.Y {
		t.Fatalf("configs empty state should not render redundant 添加配置 button beside tutorial link: add=%+v title=%+v", addBounds, titleBounds)
	}
	titleCenter := titleBounds.X + titleBounds.W/2
	linkCenter := linkBounds.X + linkBounds.W/2
	if math.Abs(float64(titleCenter-linkCenter)) > 2 {
		t.Fatalf("查看配置同步教程 not centered under title: titleCenter=%.1f linkCenter=%.1f", titleCenter, linkCenter)
	}

	// 4. Global search empty state.
	if err := tt.Click("搜索"); err != nil {
		t.Fatalf("click 搜索: %v", err)
	}
	if !tt.HasText("聚合搜索") || !tt.HasText("在您添加的所有配置中搜索频道") || !tt.HasText("请输入您想要搜索的频道名称") || !tt.HasText("不区分大小写") {
		t.Fatalf("search empty state mismatch, texts=%q", tt.Texts())
	}

	// 5. Independent Quick Play window.
	qt := newUITester(t, a.quickPlayWindowView, 560, 640)
	if !qt.HasText("快速播放") || !qt.HasText("播放地址 *") || !qt.HasText("HTTP 代理") || !qt.HasText("SOCKS5 代理") || !qt.HasText("暂无播放历史") {
		t.Fatalf("quick play network tab mismatch, texts=%q", qt.Texts())
	}
	if err := qt.Click("本地播放"); err != nil {
		t.Fatalf("switch to 本地播放: %v", err)
	}
	if !qt.HasText("所选视频只记录在此设备，不会同步到其他设备。") || !qt.HasText("选择视频文件...") || !qt.HasText("暂无已添加视频") {
		t.Fatalf("quick play local tab mismatch, texts=%q", qt.Texts())
	}

	// 6. Independent Settings window.
	stView := newUITester(t, a.settingsWindowView, 780, 620)
	if !stView.HasText("外观") || !stView.HasText("界面样式") || !stView.HasText("标签栏") {
		t.Fatalf("settings general view mismatch, texts=%q", stView.Texts())
	}
	if err := stView.Click("视频"); err != nil {
		t.Fatalf("click 视频 in settings: %v", err)
	}
	if !stView.HasText("播放器设置") || !stView.HasText("首选播放器") || !stView.HasText("画面增强") || !stView.HasText("GPU 硬解: 可用") {
		t.Fatalf("settings video view mismatch, texts=%q", stView.Texts())
	}
	if err := stView.Click("高级"); err != nil {
		t.Fatalf("click 高级 in settings: %v", err)
	}
	if !stView.HasText("硬件解码") || !stView.HasText("并发数量") || !stView.HasText("当前网络类型") || !stView.HasText("命名代理服务器") {
		t.Fatalf("settings advanced view mismatch, texts=%q", stView.Texts())
	}
	if err := stView.Click("AI 字幕"); err != nil {
		t.Fatalf("click AI 字幕 in settings: %v", err)
	}
	if !stView.HasText("语音识别模型") || !stView.HasText("启用字幕翻译") {
		t.Fatalf("settings AI view mismatch, texts=%q", stView.Texts())
	}

	// 7. Merge & Player window verification (checking all setup errors).
	c1, err := source.ImportLocalBytes("源 A", []byte("央视,#genre#\nCCTV-1,http://a.example/1.m3u8\n"))
	if err != nil {
		t.Fatalf("import c1: %v", err)
	}
	c2, err := source.ImportLocalBytes("源 B", []byte("央视,#genre#\nCCTV-1,http://b.example/1.m3u8\nCCTV-2,http://b.example/2.m3u8\n"))
	if err != nil {
		t.Fatalf("import c2: %v", err)
	}
	if err := a.saveAndActivateConfig(c1, true); err != nil {
		t.Fatalf("save c1: %v", err)
	}
	if err := a.saveAndActivateConfig(c2, false); err != nil {
		t.Fatalf("save c2: %v", err)
	}
	merged, err := source.NewMergeConfig("聚合测试", []string{c1.ID, c2.ID}, a.configs)
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}
	if err := a.saveAndActivateConfig(merged, true); err != nil {
		t.Fatalf("save merged: %v", err)
	}
	a.openChannelInPlayer(merged.Channels[0], merged.Channels, 0)
	pt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	if !pt.HasText("CCTV-1") || !pt.HasText("1/2 线路") || !pt.HasText("播放设置") || !pt.HasText("字幕: 自动") {
		t.Fatalf("player view mismatch, texts=%q", pt.Texts())
	}
}

func TestRefreshAfterDeleteOrEditDiscarded(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := &model.Config{
		ID:        "cfg-r1",
		Title:     "远程源",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.com/live.m3u",
		Channels:  []model.Channel{{model.KeyName: "旧频道", model.KeyURL: "http://example.com/old.m3u8"}},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	// Case 1: Config deleted while refresh in flight -> stale refresh must NOT reinsert it.
	startRev := a.configRevs[cfg.ID]
	if err := a.deleteConfig(cfg.ID); err != nil {
		t.Fatalf("deleteConfig: %v", err)
	}
	refreshed := cloneConfig(cfg)
	refreshed.Channels = []model.Channel{{model.KeyName: "新频道", model.KeyURL: "http://example.com/new.m3u8"}}
	applied, err := a.applyRefreshResult(cfg.ID, startRev, nil, refreshed, nil)
	if err != nil || applied {
		t.Fatalf("expected deleted config refresh discarded, applied=%v err=%v", applied, err)
	}
	if a.findConfigByID(cfg.ID) != nil {
		t.Fatal("deleted config was resurrected by stale refresh")
	}

	// Case 2: Config edited/archived while refresh in flight -> stale refresh must be discarded.
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("re-save cfg: %v", err)
	}
	startRev = a.configRevs[cfg.ID]
	if err := a.toggleArchiveConfig(a.findConfigByID(cfg.ID)); err != nil {
		t.Fatalf("archive cfg: %v", err)
	}
	applied, err = a.applyRefreshResult(cfg.ID, startRev, nil, refreshed, nil)
	if err != nil || applied {
		t.Fatalf("expected archived config refresh discarded, applied=%v err=%v", applied, err)
	}
	live := a.findConfigByID(cfg.ID)
	if live == nil || !live.Archive {
		t.Fatalf("expected config to stay archived, got %+v", live)
	}

	// Case 3: Normal refresh updates channels while preserving user-owned Title & Selected.
	if err := a.toggleArchiveConfig(live); err != nil {
		t.Fatalf("unarchive cfg: %v", err)
	}
	if err := a.selectConfig(cfg.ID); err != nil {
		t.Fatalf("select cfg: %v", err)
	}
	startRev = a.configRevs[cfg.ID]
	refreshed.Title = "陈旧标题"
	refreshed.Selected = false
	refreshed.UpdatedAt = time.Now()
	applied, err = a.applyRefreshResult(cfg.ID, startRev, nil, refreshed, nil)
	if err != nil || !applied {
		t.Fatalf("expected normal refresh applied, applied=%v err=%v", applied, err)
	}
	live = a.findConfigByID(cfg.ID)
	if live.Title != "远程源" || !live.Selected || len(live.Channels) != 1 || live.Channels[0].Name() != "新频道" {
		t.Fatalf("refresh overwrote user-owned fields or missed channels: %+v", live)
	}

	// Case 4: Merge refresh discarded if an upstream source changes while merge is in flight.
	src1 := &model.Config{ID: "u1", Title: "上游1", Type: model.ConfigTypeLocal, Channels: []model.Channel{{model.KeyName: "A", model.KeyURL: "http://a.example/1.m3u8"}}}
	if err := a.saveAndActivateConfig(src1, false); err != nil {
		t.Fatalf("save src1: %v", err)
	}
	mCfg, err := source.NewMergeConfig("聚合1", []string{"u1", "deleted-upstream"}, a.configs)
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}
	// Preserve a previously deleted ID in MergeSourceIDs to verify it does NOT cause indefinite skips.
	mCfg.MergeSourceIDs = []string{"u1", "deleted-upstream"}
	if err := a.saveAndActivateConfig(mCfg, false); err != nil {
		t.Fatalf("save mCfg: %v", err)
	}
	liveMerge := a.findConfigByID(mCfg.ID)
	mRev := a.configRevs[liveMerge.ID]
	depSnap := a.captureMergeDepState(liveMerge)

	// Unchanged deps (even with pre-deleted upstream) must apply cleanly.
	mRefreshed := cloneConfig(liveMerge)
	applied, err = a.applyRefreshResult(liveMerge.ID, mRev, depSnap, mRefreshed, nil)
	if err != nil || !applied {
		t.Fatalf("merge with pre-deleted dep should still apply when live deps unchanged, applied=%v err=%v", applied, err)
	}

	// Editing upstream u1 mid-flight must cause merge commit to be discarded.
	mRev = a.configRevs[liveMerge.ID]
	depSnap = a.captureMergeDepState(liveMerge)
	a.bumpConfigRev("u1")
	applied, err = a.applyRefreshResult(liveMerge.ID, mRev, depSnap, mRefreshed, nil)
	if err != nil || applied {
		t.Fatalf("merge commit must be discarded when upstream rev changed, applied=%v err=%v", applied, err)
	}
}

func TestEditChannelAfterRefreshOrderFlipAndDuplicateIDs(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	// Two entries with same name & URL in different groups.
	cfg := &model.Config{
		ID:    "dup-src",
		Title: "同源重名测试",
		Type:  model.ConfigTypeRemote,
		Channels: []model.Channel{
			{model.KeyName: "CCTV-1", model.KeyURL: "http://same.example/1.m3u8", model.KeyGroupTitle: "分组A"},
			{model.KeyName: "CCTV-1", model.KeyURL: "http://same.example/1.m3u8", model.KeyGroupTitle: "分组B"},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	live := a.findConfigByID("dup-src")
	idA := live.Channels[0].EntryID()
	idB := live.Channels[1].EntryID()
	if idA == idB {
		t.Fatalf("same name+URL in different groups must get distinct EntryIDs, both=%q", idA)
	}

	// Open edit modal on 分组A entry, then refresh with reversed order: edit must STILL land on 分组A, NOT 分组B!
	a.openEditChannelModal(live.ID, live.Channels[0], false)
	refreshed := cloneConfig(live)
	refreshed.Channels = []model.Channel{
		{model.KeyName: "CCTV-1", model.KeyURL: "http://same.example/1.m3u8", model.KeyGroupTitle: "分组B"},
		{model.KeyName: "CCTV-1", model.KeyURL: "http://same.example/1.m3u8", model.KeyGroupTitle: "分组A"},
	}
	if applied, err := a.applyRefreshResult(live.ID, a.configRevs[live.ID], nil, refreshed, nil); err != nil || !applied {
		t.Fatalf("applyRefreshResult: applied=%v err=%v", applied, err)
	}

	a.editChName = "CCTV-1 分组A已改"
	a.saveEditedChannel()
	if a.editChModalOpen {
		t.Fatalf("expected unambiguous target edit to succeed after order flip, err=%q", a.editChError)
	}
	after := a.findConfigByID("dup-src")
	if after.Channels[0].Group() != "分组B" || after.Channels[0].Name() != "CCTV-1" {
		t.Fatalf("分组B entry was corrupted by edit of 分组A: %+v", after.Channels[0])
	}
	if after.Channels[1].Group() != "分组A" || after.Channels[1].Name() != "CCTV-1 分组A已改" {
		t.Fatalf("分组A entry was not updated cleanly: %+v", after.Channels[1])
	}

	// Two-pass allocator never creates duplicate EntryIDs even when pre-existing suffixed IDs collide with new entries.
	baseSeed := (model.Channel{model.KeyName: "X", model.KeyURL: "http://x.example/1.m3u8", model.KeyGroupTitle: "G"}).EntryIdentitySeed()
	mixed := &model.Config{
		ID:   "mixed-ids",
		Type: model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "X", model.KeyURL: "http://x.example/1.m3u8", model.KeyGroupTitle: "G", model.KeyEntryID: baseSeed + "#1"},
			{model.KeyName: "X", model.KeyURL: "http://x.example/1.m3u8", model.KeyGroupTitle: "G"},
			{model.KeyName: "X", model.KeyURL: "http://x.example/1.m3u8", model.KeyGroupTitle: "G"},
		},
	}
	mixed.NormalizeDefaults()
	seen := map[string]bool{}
	for _, ch := range mixed.Channels {
		eid := ch.EntryID()
		if seen[eid] {
			t.Fatalf("duplicate EntryID allocated: %q in %+v", eid, mixed.Channels)
		}
		seen[eid] = true
	}
}

func TestFavoriteEditReaddNoDuplicateMyGoKeys(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	orig := model.Channel{
		model.KeyName:       "CCTV-1",
		model.KeyURL:        "http://fav.example/1.m3u8",
		model.KeyGroupTitle: "央视",
		model.KeyEntryID:    "src-entry-1",
	}
	if err := a.toggleFavorite(orig); err != nil {
		t.Fatalf("first favorite: %v", err)
	}
	// Rename favorite in Favorites.
	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChName = "CCTV-1 改名收藏"
	a.saveEditedChannel()
	if a.editChModalOpen {
		t.Fatalf("edit favorite failed: %q", a.editChError)
	}
	// Favorite the original channel again: now 2 favorites exist and must have distinct MyGo keys.
	if err := a.toggleFavorite(orig); err != nil {
		t.Fatalf("re-favorite original: %v", err)
	}
	if len(a.favorites) != 2 {
		t.Fatalf("expected 2 favorites, got %d", len(a.favorites))
	}

	a.activeTab = "favorites"
	for _, style := range []string{"宫格", "列表", "简洁"} {
		a.settings.listStyle = style
		tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
		if !tt.HasText("CCTV-1 改名收藏") || !tt.HasText("CCTV-1") {
			t.Fatalf("favorites %s view missing both items, texts=%q", style, tt.Texts())
		}
	}
}

func TestFormOwnedLocalFileImportDiscardedAfterModalClose(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	a.openAddConfigModal(1)
	oldGen := a.addModalGen
	a.closeAddConfigModal()

	cfg, err := source.ImportLocalBytes("延迟文件", []byte("央视,#genre#\nCCTV-1,http://late.example/1.m3u8\n"))
	if err != nil {
		t.Fatalf("ImportLocalBytes: %v", err)
	}
	a.applyLocalFileImportResult(true, oldGen, 0, cfg, nil)
	if len(a.configs) != 0 {
		t.Fatalf("form-owned import must be discarded after modal dismissed, got %d configs", len(a.configs))
	}

	// Standalone import commits normally when window gen matches.
	a.applyLocalFileImportResult(false, oldGen, 0, cfg, nil)
	if len(a.configs) != 1 {
		t.Fatalf("standalone import should commit, got %d configs", len(a.configs))
	}
}

func TestGlobalSearchEditTargetsExactSourceAndMissingEntryKeepsModalOpen(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cA, err := source.ImportLocalBytes("源 A", []byte("央视,#genre#\nCCTV-1,http://same.example/1.m3u8\n"))
	if err != nil {
		t.Fatalf("import cA: %v", err)
	}
	cB, err := source.ImportLocalBytes("源 B", []byte("央视,#genre#\nCCTV-1,http://same.example/1.m3u8\n"))
	if err != nil {
		t.Fatalf("import cB: %v", err)
	}
	if err := a.saveAndActivateConfig(cA, true); err != nil {
		t.Fatalf("save cA: %v", err)
	}
	if err := a.saveAndActivateConfig(cB, false); err != nil {
		t.Fatalf("save cB: %v", err)
	}

	liveB := a.findConfigByID(cB.ID)
	a.openEditChannelModal(liveB.ID, liveB.Channels[0], false)
	a.editChName = "CCTV-1 源B改名"
	a.editChURL = "http://b-only.example/1.m3u8"
	a.saveEditedChannel()

	if a.editChModalOpen {
		t.Fatalf("expected edit modal closed on success, err=%q", a.editChError)
	}
	gotA := a.findConfigByID(cA.ID)
	gotB := a.findConfigByID(cB.ID)
	if gotA.Channels[0].Name() != "CCTV-1" || gotA.Channels[0].URL() != "http://same.example/1.m3u8" {
		t.Fatalf("active config A should remain untouched, got %+v", gotA.Channels[0])
	}
	if gotB.Channels[0].Name() != "CCTV-1 源B改名" || gotB.Channels[0].URL() != "http://b-only.example/1.m3u8" {
		t.Fatalf("target config B should be updated, got %+v", gotB.Channels[0])
	}

	// Invalid URLs (including whitespace in host) must be rejected and keep modal open.
	a.openEditChannelModal(gotB.ID, gotB.Channels[0], false)
	a.editChURL = "http://not a host/"
	a.saveEditedChannel()
	if !a.editChModalOpen || a.editChError == "" {
		t.Fatal("expected malformed stream URL with spaces to keep modal open with error")
	}

	// Deleting the edited channel's source closes the modal; saving against a stale missing source
	// ID still keeps an open modal open with an error.
	a.openEditChannelModal(gotB.ID, gotB.Channels[0], false)
	if err := a.deleteConfig(gotB.ID); err != nil {
		t.Fatalf("delete B: %v", err)
	}
	if a.editChModalOpen {
		t.Fatal("expected deleting edited channel's source to close edit modal")
	}
	a.editChModalOpen = true
	a.editChCfgID = gotB.ID
	a.editChError = ""
	a.saveEditedChannel()
	if !a.editChModalOpen || a.editChError == "" {
		t.Fatal("expected missing source on save to keep modal open with error")
	}
}

func TestSettingsPersistenceStartupTabAndSafeReset(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kankan.db")
	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}

	a1 := newAppWithStore(st1)
	a1.settings.defaultTab = "配置"
	a1.settings.appearance = "深色"
	a1.settings.listStyle = "列表"
	a1.sidebarWidth = 222
	a1.collapsed = true
	if err := a1.persistUIState(); err != nil {
		t.Fatalf("persistUIState: %v", err)
	}
	a1.recordQuickPlayHistory(quickPlayRecord{
		Name: "测试流",
		URL:  "http://stream.example/live.m3u8",
		UA:   "CustomUA/1.0",
	})
	_ = st1.Close()

	// Reopen DB in a fresh app instance: settings, startup tab, sidebar, and Quick Play history must survive.
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db2: %v", err)
	}
	defer st2.Close()

	a2 := newAppWithStore(st2)
	a2.settings.language = "简体中文"
	if a2.activeTab != "configs" {
		t.Fatalf("expected startup tab 'configs' from defaultTab='配置', got %q", a2.activeTab)
	}
	if a2.settings.appearance != "深色" || a2.settings.listStyle != "列表" || a2.sidebarWidth != 222 || !a2.collapsed {
		t.Fatalf("persisted UI state mismatch: appearance=%q style=%q sideW=%.0f collapsed=%v",
			a2.settings.appearance, a2.settings.listStyle, a2.sidebarWidth, a2.collapsed)
	}
	if len(a2.quickPlayHistory) != 1 || a2.quickPlayHistory[0].UA != "CustomUA/1.0" {
		t.Fatalf("quick play history lost across restart: %+v", a2.quickPlayHistory)
	}

	// Hidden defaultTab must fall back to "home".
	a2.settings.showConfigTab = false
	if got := a2.resolveStartupTab(); got != "home" {
		t.Fatalf("expected hidden defaultTab to fall back to home, got %q", got)
	}

	// Settings reset requires confirmation: clicking 恢复所有设置 directly opens AlertDialog; Enter cancels safely.
	stTester := newUITester(t, a2.settingsWindowView, 820, 660)
	if err := stTester.Click("恢复所有设置"); err != nil {
		t.Fatalf("click 恢复所有设置: %v", err)
	}
	if !a2.resetConfirmOpen {
		t.Fatal("expected reset confirmation AlertDialog to open")
	}
	stTester.Key(0, ui.KeyEnter)
	stTester.Frame()
	if a2.resetConfirmOpen {
		t.Fatal("expected Enter on AlertDialog to dismiss dialog")
	}
	if a2.settings.appearance != "深色" || !a2.collapsed {
		t.Fatal("Enter on reset AlertDialog must cancel safely, not reset settings")
	}

	if err := stTester.Click("恢复所有设置"); err != nil {
		t.Fatalf("re-open reset confirm: %v", err)
	}
	if err := stTester.Click("恢复默认"); err != nil {
		t.Fatalf("confirm 恢复默认: %v", err)
	}
	if a2.settings.appearance != "跟随系统" || a2.collapsed {
		t.Fatalf("expected reset to restore defaults and uncollapse sidebar, appearance=%q collapsed=%v", a2.settings.appearance, a2.collapsed)
	}

	// Reopening after reset must show factory defaults AND preserved Quick Play history.
	a3 := newAppWithStore(st2)
	if a3.settings.appearance != "跟随系统" || a3.collapsed {
		t.Fatalf("reset state did not persist: appearance=%q collapsed=%v", a3.settings.appearance, a3.collapsed)
	}
	if len(a3.quickPlayHistory) != 1 {
		t.Fatalf("settings reset must NOT delete Quick Play history, got %d items", len(a3.quickPlayHistory))
	}
}

func TestLANUploadSyncCommitAndDismissRejection(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.openLANUploadModal()
	defer a.stopLANUploadServer()

	if a.lanURL == "" {
		t.Fatalf("expected LAN server URL, err=%q", a.lanError)
	}

	postUpload := func(uploadURL, filename, content string) int {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		_, _ = io.WriteString(fw, content)
		_ = mw.Close()
		resp, err := http.Post(uploadURL, mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatalf("POST %s: %v", uploadURL, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// Unauthenticated POST /upload (no session token) must fail with 403 and NOT stage or save anything.
	noTokenURL := strings.Split(a.lanServer.UploadURL(), "?")[0]
	if code := postUpload(noTokenURL, "unauth.txt", "央视,#genre#\nCCTV-9,http://lan.example/9.m3u8\n"); code != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 without session token, got %d", code)
	}
	if a.lanPendingPrepared != nil || len(a.configs) != 0 {
		t.Fatalf("unauthenticated upload must not stage or commit: pending=%+v configs=%d", a.lanPendingPrepared, len(a.configs))
	}

	// Authenticated upload while modal is open stages the playlist for desktop confirmation (does NOT auto-persist).
	code := postUpload(a.lanServer.UploadURL(), "lan-test.txt", "央视,#genre#\nCCTV-1,http://lan.example/1.m3u8\n")
	if code != http.StatusOK {
		t.Fatalf("expected HTTP 200 on valid authenticated LAN upload, got %d", code)
	}
	if a.lanPendingPrepared == nil || len(a.configs) != 0 {
		t.Fatalf("expected upload staged awaiting desktop confirmation before commit, pending=%+v configs=%d", a.lanPendingPrepared, len(a.configs))
	}
	// Explicit desktop confirmation commits & activates in SQLite.
	a.confirmPendingLANUpload()
	if len(a.configs) != 1 || a.configs[0].ChannelCount != 1 {
		t.Fatalf("expected LAN upload saved after desktop confirmation, configs=%+v", a.configs)
	}

	// Dismissed modal before upload: even authenticated upload must return non-200 error and NOT stage/add config.
	a.lanModalOpen = false
	code = postUpload(a.lanServer.UploadURL(), "after-close.txt", "央视,#genre#\nCCTV-2,http://lan.example/2.m3u8\n")
	if code == http.StatusOK {
		t.Fatal("expected non-200 HTTP status when LAN upload modal is closed")
	}
	if len(a.configs) != 1 || a.lanPendingPrepared != nil {
		t.Fatalf("closed LAN modal must not stage or commit upload, got %d configs pending=%+v", len(a.configs), a.lanPendingPrepared)
	}
}

func TestQuickPlayHistoryDedupeFillEnterAndFileURL(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	playerOpened := 0
	a.setWindowHooks(windowHooks{
		openPlayer: func() { playerOpened++ },
	})

	qt := newUITester(t, a.quickPlayWindowView, 560, 640)
	a.quickPlayURL = "http://live.example/1.ts"
	a.quickPlayName = "测试频道"
	a.quickPlayUA = "UA-One/1.0"
	a.quickPlayReferer = "https://ref.one/"
	a.quickPlayHTTPProxy = "127.0.0.1:8080"
	a.quickPlaySOCKS5Proxy = "127.0.0.1:1080"
	qt.Frame()

	// Click the Field label "播放地址 *" (which focuses the URL TextInput via MyGo Field wiring) and press Enter.
	if err := qt.Click("播放地址 *"); err != nil {
		t.Fatalf("focus quick play URL field via label: %v", err)
	}
	qt.Frame()
	qt.Key(0, ui.KeyEnter)
	qt.Frame()
	if playerOpened != 1 || len(a.quickPlayHistory) != 1 {
		t.Fatalf("expected Enter in URL field to start playback & record history, opened=%d hist=%d", playerOpened, len(a.quickPlayHistory))
	}

	// Submitting identical record twice deduplicates cleanly.
	a.submitQuickPlayNetwork()
	if len(a.quickPlayHistory) != 1 {
		t.Fatalf("expected deduplicated history length 1, got %d", len(a.quickPlayHistory))
	}

	// APTV Ch. 3.5: same URL & options under a different display name deduplicates via
	// URL-normalized Fingerprint and updates the existing entry's display name.
	a.quickPlayName = "测试频道 备用名称"
	a.submitQuickPlayNetwork()
	if len(a.quickPlayHistory) != 1 || a.quickPlayHistory[0].Name != "测试频道 备用名称" {
		t.Fatalf("expected URL-normalized fingerprint dedupe updating name, got len=%d first=%+v", len(a.quickPlayHistory), a.quickPlayHistory)
	}

	// Add a second record with EMPTY headers/proxies, then verify 填入 clears stale headers/proxies.
	a.quickPlayURL = "http://live.example/2.ts"
	a.quickPlayName = "纯净流"
	a.quickPlayUA = ""
	a.quickPlayReferer = ""
	a.quickPlayHTTPProxy = ""
	a.quickPlaySOCKS5Proxy = ""
	a.submitQuickPlayNetwork()
	if len(a.quickPlayHistory) != 2 {
		t.Fatalf("expected 2 history items, got %d", len(a.quickPlayHistory))
	}

	// Pollute form with stale proxy, then click 填入 on first row ("纯净流").
	a.quickPlayUA = "StaleUA"
	a.quickPlayHTTPProxy = "10.0.0.1:9999"
	qt.Frame()
	if err := qt.Click("填入"); err != nil {
		t.Fatalf("click 填入: %v", err)
	}
	if a.quickPlayURL != "http://live.example/2.ts" || a.quickPlayUA != "" || a.quickPlayHTTPProxy != "" {
		t.Fatalf("填入 left stale fields behind: url=%q ua=%q proxy=%q", a.quickPlayURL, a.quickPlayUA, a.quickPlayHTTPProxy)
	}

	// Cross-platform filePathToURL & display name checks (including trailing space preservation).
	if got := filePathToURL("/Users/alice/Movies/clip #1?v=2.mp4"); got != "file:///Users/alice/Movies/clip%20%231%3Fv=2.mp4" {
		t.Fatalf("POSIX filePathToURL mismatch: %q", got)
	}
	if got := filePathToURL("/tmp/clip.mp4 "); got != "file:///tmp/clip.mp4%20" {
		t.Fatalf("trailing space in file path must be preserved, got %q", got)
	}
	if got := filePathToURL(`C:\Users\Alice\Videos\clip #1?.mp4`); got != "file:///C:/Users/Alice/Videos/clip%20%231%3F.mp4" {
		t.Fatalf("Windows drive filePathToURL mismatch: %q", got)
	}
	if got := filePathToURL(`\\nas\media\demo clip.mkv`); got != "file://nas/media/demo%20clip.mkv" {
		t.Fatalf("Windows UNC filePathToURL mismatch: %q", got)
	}
	if got := localVideoDisplayName(`C:\Users\Alice\Videos\demo.mp4`); got != "demo.mp4" {
		t.Fatalf("Windows localVideoDisplayName mismatch: %q", got)
	}
}

func TestArchiveFallbackEligibilityAndEditConfig(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cRemote := &model.Config{ID: "r1", Title: "订阅源", Type: model.ConfigTypeRemote, RemoteURL: "https://example.com/a.m3u"}
	cLocal := &model.Config{ID: "l1", Title: "本地源", Type: model.ConfigTypeLocal}
	if err := a.saveAndActivateConfig(cRemote, true); err != nil {
		t.Fatalf("save cRemote: %v", err)
	}
	if err := a.saveAndActivateConfig(cLocal, false); err != nil {
		t.Fatalf("save cLocal: %v", err)
	}

	if !isConfigRefreshable(a.findConfigByID("r1")) || isConfigRefreshable(a.findConfigByID("l1")) {
		t.Fatal("refresh eligibility mismatch")
	}
	if isConfigWritable(a.findConfigByID("r1")) || !isConfigWritable(a.findConfigByID("l1")) {
		t.Fatal("writable eligibility mismatch")
	}

	// Archiving active remote config switches and persists selection to local config.
	if err := a.toggleArchiveConfig(a.findConfigByID("r1")); err != nil {
		t.Fatalf("archive r1: %v", err)
	}
	if a.activeConfigID != "l1" {
		t.Fatalf("expected fallback selection to l1, got %q", a.activeConfigID)
	}

	// Archiving the last config leaves activeConfig() == nil, even after reload.
	if err := a.toggleArchiveConfig(a.findConfigByID("l1")); err != nil {
		t.Fatalf("archive l1: %v", err)
	}
	aReloaded := newAppWithStore(st)
	if aReloaded.activeConfig() != nil {
		t.Fatalf("startup with only archived configs must return nil activeConfig, got %+v", aReloaded.activeConfig())
	}

	// Edit Config modal rejects invalid remote URL, then updates valid fields cleanly.
	a.openEditConfigModal(a.findConfigByID("r1"))
	a.editCfgTitle = "新订阅标题"
	a.editCfgURL = "not a URL"
	a.saveEditedConfig()
	if !a.editCfgModalOpen || a.editCfgError == "" {
		t.Fatal("expected Edit Config to reject invalid remote URL")
	}
	a.editCfgURL = "https://example.com/b.m3u"
	a.editCfgHeaders = "User-Agent=Custom/2.0"
	a.editCfgRefreshMins = 120
	a.saveEditedConfig()
	if a.editCfgModalOpen {
		t.Fatalf("expected edit config modal closed, err=%q", a.editCfgError)
	}
	updated := a.findConfigByID("r1")
	if updated.Title != "新订阅标题" || updated.RemoteURL != "https://example.com/b.m3u" || updated.Headers["User-Agent"] != "Custom/2.0" || updated.RefreshInterval != 120 {
		t.Fatalf("edited config fields not saved: %+v", updated)
	}
}

func TestGridSingleClickPlayKeyboardMenuAndStableSelection(t *testing.T) {
	a := newApp()
	playerOpened := 0
	a.setWindowHooks(windowHooks{
		openPlayer: func() { playerOpened++ },
	})
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	// Single click on first grid card plays immediately.
	if err := tt.Click("播放 示例项目 1"); err != nil {
		t.Fatalf("single click grid play button: %v", err)
	}
	if playerOpened != 1 || a.player.channel.Name() != "示例项目 1" {
		t.Fatalf("expected single click to play 示例项目 1, opened=%d ch=%q", playerOpened, a.player.channel.Name())
	}

	// Right-clicking a grid card opens the streamlined APTV context menu and triggers 编辑.
	if err := tt.RightClick("播放 示例项目 1"); err != nil {
		t.Fatalf("right click first grid card: %v", err)
	}
	menu := tt.Menu()
	if !slices.Contains(menu, "编辑") || !slices.Contains(menu, "拷贝频道链接") {
		t.Fatalf("expected context menu on grid card to expose 编辑 & 拷贝频道链接, menu=%q", menu)
	}
	if err := tt.ChooseMenuItem("编辑"); err != nil {
		t.Fatalf("choose 编辑 from grid context menu: %v", err)
	}
	tt.Frame()
	if !a.editChModalOpen || a.editChName != "示例项目 1" {
		t.Fatalf("expected context menu selection to open Edit Channel for 示例项目 1, open=%v name=%q", a.editChModalOpen, a.editChName)
	}
	a.editChModalOpen = false
	tt.Frame()

	// Select item 3 by EntryID, then filter to query "1" which hides item 3: selection must clear, NOT jump to item 11!
	a.homeSelectedID = a.configs[2].Channels[2].EntryID()
	a.searchQuery = "1"
	a.publishUI(changeCatalog)
	tt.Frame()
	if a.homeSelectedID != "" {
		t.Fatalf("expected selection cleared when item 3 filtered out, got %q", a.homeSelectedID)
	}

	// Zero-result filter path must ALSO clear selection so clearing the query doesn't resurrect an old selection.
	a.searchQuery = ""
	a.publishUI(changeCatalog)
	tt.Frame()
	a.homeSelectedID = a.configs[2].Channels[0].EntryID()
	a.searchQuery = "zzzz-no-match"
	a.publishUI(changeCatalog)
	tt.Frame()
	if a.homeSelectedID != "" {
		t.Fatalf("expected zero-result filter to clear selection, got %q", a.homeSelectedID)
	}
}

func TestDeleteAlertDialogDefaultsToCancel(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	c := &model.Config{ID: "del-1", Title: "待删源", Type: model.ConfigTypeBlank}
	if err := a.saveAndActivateConfig(c, true); err != nil {
		t.Fatalf("save c: %v", err)
	}

	a.requestDeleteConfig(a.findConfigByID("del-1"))
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	// Pressing Enter immediately when AlertDialog opens must cancel safely (NOT delete!).
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.deleteConfirmOpen {
		t.Fatal("expected Enter to dismiss delete AlertDialog")
	}
	if a.findConfigByID("del-1") == nil {
		t.Fatal("Enter on delete AlertDialog accidentally deleted the configuration")
	}

	// Explicit click on 确认删除 removes it.
	a.requestDeleteConfig(a.findConfigByID("del-1"))
	tt.Frame()
	if err := tt.Click("确认删除"); err != nil {
		t.Fatalf("click 确认删除: %v", err)
	}
	if a.findConfigByID("del-1") != nil {
		t.Fatal("expected config deleted after explicit confirmation")
	}
}

func TestPlayerPreferencesAndKeyboardOnlySwitchReversal(t *testing.T) {
	a := newApp()
	a.settings.defaultAspect = "16:9"
	a.settings.subtitleSelection = "关闭"
	a.settings.videoEnhanceEnabled = true
	a.settings.videoEnhanceKeep = false
	a.settings.switchReversal = true

	chList := a.configs[2].Channels[:3]
	a.openChannelInPlayer(chList[1], chList, 1)
	if a.player.aspectIdx != 1 {
		t.Fatalf("expected defaultAspect 16:9 (idx 1), got %d", a.player.aspectIdx)
	}
	if a.player.subtitleMode != 0 {
		t.Fatalf("expected subtitleSelection 关闭 (mode 0), got %d", a.player.subtitleMode)
	}

	// Toolbar Prev/Next (fromKeyboard=false) must NOT be reversed by switchReversal.
	a.switchPlayerChannel(1, false)
	if a.player.playlistIdx != 2 {
		t.Fatalf("toolbar Next must advance 1->2 even with switchReversal=true, got %d", a.player.playlistIdx)
	}
	// Keyboard Down (fromKeyboard=true) MUST be reversed when switchReversal=true.
	a.switchPlayerChannel(1, true)
	if a.player.playlistIdx != 1 {
		t.Fatalf("keyboard Down with switchReversal=true must step 2->1, got %d", a.player.playlistIdx)
	}

	// Disabling videoEnhanceEnabled in Settings immediately clears active enhancement toggles.
	a.player.qualityEnhance = true
	a.player.frameInterp = true
	a.settingsCategoryID = "video"
	stTester := newUITester(t, a.settingsWindowView, 780, 620)
	if err := stTester.Click("启用画面增强"); err != nil {
		t.Fatalf("toggle 启用画面增强: %v", err)
	}
	stTester.Frame()
	if a.settings.videoEnhanceEnabled || a.player.qualityEnhance || a.player.frameInterp {
		t.Fatalf("disabling videoEnhanceEnabled must clear player enhancement flags, enabled=%v q=%v f=%v",
			a.settings.videoEnhanceEnabled, a.player.qualityEnhance, a.player.frameInterp)
	}
}

func TestRenderKeyViewsSmoke(t *testing.T) {
	outDir := t.TempDir()
	checkRender := func(name string, view func(), w, h int) {
		t.Helper()
		img := ui.Render(view, w, h, 1)
		if img == nil || img.Bounds().Dx() != w || img.Bounds().Dy() != h {
			t.Fatalf("render %s: unexpected bounds %v", name, img)
		}
		p := filepath.Join(outDir, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if err := png.Encode(f, img); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", name, err)
		}
		_ = f.Close()
		info, err := os.Stat(p)
		if err != nil || info.Size() == 0 {
			t.Fatalf("empty PNG %s: err=%v", name, err)
		}
	}

	emptyStore := openMemoryStore(t)
	emptyApp := newAppWithStore(emptyStore)
	checkRender("home_empty.png", emptyApp.view, 984, 704)

	demoApp := newApp()
	checkRender("home_grid.png", demoApp.view, 984, 704)
	demoApp.activeTab = "configs"
	checkRender("configs.png", demoApp.view, 984, 704)
	demoApp.activeTab = "favorites"
	checkRender("favorites.png", demoApp.view, 984, 704)
	demoApp.activeTab = "search"
	demoApp.globalSearchQuery = "示例"
	checkRender("search.png", demoApp.view, 984, 704)
	demoApp.openAddConfigModal(0)
	checkRender("add_modal.png", demoApp.view, 984, 704)
	demoApp.closeAddConfigModal()

	checkRender("quickplay.png", demoApp.quickPlayWindowView, 560, 640)
	checkRender("settings.png", demoApp.settingsWindowView, 780, 620)

	demoApp.openChannelInPlayer(demoApp.configs[2].Channels[0], demoApp.configs[2].Channels, 0)
	demoApp.player.drawerOpen = true
	checkRender("player.png", func() { demoApp.playerView(nil) }, 960, 560)

	// Guard against accidentally adding an em-dash or unescaped error in rendered text.
	if strings.Contains(demoApp.player.statusHint, "\u2014") {
		t.Fatal("unexpected em-dash in player status hint")
	}
}

func TestMultiRefreshStaleEditRejectedAndLinearAllocation(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := &model.Config{
		ID:       "multi-ref",
		Title:    "多次刷新",
		Type:     model.ConfigTypeRemote,
		Channels: []model.Channel{{model.KeyName: "CCTV-1", model.KeyURL: "http://dup.example/1.m3u8", model.KeyGroupTitle: "央视"}},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	live := a.findConfigByID("multi-ref")
	a.openEditChannelModal(live.ID, live.Channels[0], false)

	// Refresh #1: playlist becomes 2 entries with same fingerprint.
	ref1 := cloneConfig(live)
	ref1.Channels = []model.Channel{
		{model.KeyName: "CCTV-1", model.KeyURL: "http://dup.example/1.m3u8", model.KeyGroupTitle: "央视"},
		{model.KeyName: "CCTV-1", model.KeyURL: "http://dup.example/1.m3u8", model.KeyGroupTitle: "央视"},
	}
	if applied, err := a.applyRefreshResult(live.ID, a.configRevs[live.ID], nil, ref1, nil); err != nil || !applied {
		t.Fatalf("refresh #1: applied=%v err=%v", applied, err)
	}
	// Refresh #2: playlist collapses to 1 surviving entry — must NOT reuse original EntryID from 2 generations ago!
	ref2 := cloneConfig(live)
	ref2.Channels = []model.Channel{
		{model.KeyName: "CCTV-1", model.KeyURL: "http://dup.example/1.m3u8", model.KeyGroupTitle: "央视"},
	}
	if applied, err := a.applyRefreshResult(live.ID, a.configRevs[live.ID], nil, ref2, nil); err != nil || !applied {
		t.Fatalf("refresh #2: applied=%v err=%v", applied, err)
	}

	a.editChName = "不应被篡改"
	a.saveEditedChannel()
	if !a.editChModalOpen || a.editChError == "" {
		t.Fatal("stale edit modal must reject save after channel went ambiguous across two refreshes")
	}
	if a.findConfigByID("multi-ref").Channels[0].Name() != "CCTV-1" {
		t.Fatal("surviving duplicate was erroneously modified by stale edit")
	}

	// Linear-time allocation check: 4,000 identical channels must normalize well under 200ms.
	many := make([]model.Channel, 4000)
	for i := range many {
		many[i] = model.Channel{model.KeyName: "Same", model.KeyURL: "http://same.example/1.m3u8", model.KeyGroupTitle: "G"}
	}
	start := time.Now()
	bigCfg := &model.Config{ID: "big-dup", Type: model.ConfigTypeLocal, Channels: many}
	bigCfg.NormalizeDefaults()
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("NormalizeDefaults took %v for 4000 identical entries (expected linear O(N) < 200ms)", elapsed)
	}
}

func TestEditFavoriteIntoExistingIdentityAndAutoRefreshHeaders(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	chA := model.Channel{model.KeyName: "Chan A", model.KeyURL: "http://a.example/1.m3u8", model.KeyTvgLogo: "logo-a.png"}
	chB := model.Channel{model.KeyName: "Chan B", model.KeyURL: "http://b.example/2.m3u8", model.KeyTvgLogo: "logo-b.png"}
	if err := a.toggleFavorite(chA); err != nil {
		t.Fatalf("fav A: %v", err)
	}
	if err := a.toggleFavorite(chB); err != nil {
		t.Fatalf("fav B: %v", err)
	}

	// Edit B to match A's name+URL with new logo C: in-memory favorite must immediately reflect logo C!
	var favB model.Channel
	for _, f := range a.favorites {
		if f.Channel.Name() == "Chan B" {
			favB = f.Channel
			break
		}
	}
	a.openEditChannelModal("", favB, true)
	a.editChName = "Chan A"
	a.editChURL = "http://a.example/1.m3u8"
	a.editChLogo = "logo-c.png"
	a.saveEditedChannel()
	if a.editChModalOpen || len(a.favorites) != 1 || a.favorites[0].Channel[model.KeyTvgLogo] != "logo-c.png" {
		t.Fatalf("expected edited favorite logo-c.png in memory, open=%v favs=%+v", a.editChModalOpen, a.favorites)
	}

	// Global customHTTPHeaders + customUserAgent + AutoRefresh due scheduler check.
	var gotUA, gotGlobalHdr, gotOverrideHdr string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotGlobalHdr = r.Header.Get("X-Global")
		gotOverrideHdr = r.Header.Get("X-Override")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,AutoCh\nhttp://auto.example/1.m3u8\n")
	}))
	defer srv.Close()

	a.httpClient = srv.Client()
	a.settings.customUserAgent = "GlobalUA/9.0"
	a.settings.customHTTPHeaders = "X-Global=from-settings;X-Override=global-val"
	done := make(chan struct{}, 1)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			fn()
			if a.busyMessage == "" {
				select {
				case done <- struct{}{}:
				default:
				}
			}
		},
	})

	dueCfg := &model.Config{
		ID:              "auto-1",
		Title:           "自动刷新源",
		Type:            model.ConfigTypeRemote,
		RemoteURL:       srv.URL,
		Headers:         map[string]string{"X-Override": "cfg-val"},
		AutoRefresh:     true,
		RefreshInterval: 30,
	}
	if err := a.saveAndActivateConfig(dueCfg, true); err != nil {
		t.Fatalf("save dueCfg: %v", err)
	}
	a.findConfigByID("auto-1").UpdatedAt = time.Now().Add(-31 * time.Minute)

	triggered := a.triggerDueAutoRefreshes(time.Now())
	if triggered != 1 {
		t.Fatalf("expected 1 due auto-refresh config triggered, got %d", triggered)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for auto-refresh completion")
	}
	if gotUA != "GlobalUA/9.0" || gotGlobalHdr != "from-settings" || gotOverrideHdr != "cfg-val" {
		t.Fatalf("effective request headers mismatch: ua=%q global=%q override=%q", gotUA, gotGlobalHdr, gotOverrideHdr)
	}
	if len(a.findConfigByID("auto-1").Channels) != 1 || a.findConfigByID("auto-1").Channels[0].Name() != "AutoCh" {
		t.Fatalf("auto-refreshed channels not applied: %+v", a.findConfigByID("auto-1").Channels)
	}
}

func TestRealGroupNamedAllChannelsAndSmartAddValidation(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := &model.Config{
		ID:    "all-group-cfg",
		Title: "分组重名测试",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "频道甲", model.KeyURL: "http://a.example/1.m3u8", model.KeyGroupTitle: "全部频道"},
			{model.KeyName: "频道乙", model.KeyURL: "http://b.example/2.m3u8", model.KeyGroupTitle: "影视"},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	if !tt.HasText("频道甲") || !tt.HasText("频道乙") {
		t.Fatalf("all-channels tab should show both channels, texts=%q", tt.Texts())
	}
	if err := tt.Click("频道分类筛选"); err != nil {
		t.Fatalf("open category filter popover: %v", err)
	}
	if err := tt.Click("全部频道（分组）"); err != nil {
		t.Fatalf("select real group 全部频道（分组）: %v (texts=%q)", err, tt.Texts())
	}
	if a.selectedFilter != "全部频道" || !tt.HasText("频道甲") || tt.HasText("频道乙") {
		t.Fatalf("real group 全部频道 must show only 频道甲, filter=%q texts=%q", a.selectedFilter, tt.Texts())
	}

	// Smart Add must NOT offer "存为空白配置" for invalid port 99999.
	a.openAddConfigModal(0)
	a.formURL = "http://example.com:99999/live.ts"
	tt.Frame()
	if tt.HasText("存为空白配置") {
		t.Fatal("Smart Add must not offer saving malformed port 99999 URL as blank config")
	}
}

// Hold a separate SQLite write transaction while the UI callback runs. The
// callback can hand a commit to a worker, but an inline commit cannot succeed
// until the callback returns and releases the lock.
func runUIWithStoreWriteLocked(t *testing.T, dbPath string, fn func()) {
	t.Helper()
	conn, err := sqlite3.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	fn()
	if err := conn.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}

func TestBatchChannelAddPreservesLiveSelectionAndRunsOffUIThread(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "batch-sel.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a := newAppWithStore(st)

	cfgA := &model.Config{ID: "cfg-a", Title: "Config A", Type: model.ConfigTypeBlank}
	if err := a.saveAndActivateConfig(cfgA, true); err != nil {
		t.Fatalf("save cfgA: %v", err)
	}

	dispatchCh := make(chan func(), 8)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			dispatchCh <- fn
		},
	})

	// Use a large batch while the user changes the active configuration.
	var sb strings.Builder
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&sb, "Ch-%d,http://live.example/%d.m3u8\n", i, i)
	}
	a.openAddChannelModal(cfgA.ID)
	a.channelModalTab = 1
	a.chFormBatchText = sb.String()
	a.submitBatchChannelsAsync()

	// While Worker 1 is parsing, asynchronously activate Config B.
	cfgB := &model.Config{ID: "cfg-b", Title: "Config B", Type: model.ConfigTypeBlank}
	if err := a.saveAndActivateConfig(cfgB, true); err != nil {
		t.Fatalf("save cfgB: %v", err)
	}

	// Both UI callbacks must finish while another connection owns the write lock.
	for step := 0; step < 2; step++ {
		select {
		case fn := <-dispatchCh:
			runUIWithStoreWriteLocked(t, dbPath, fn)
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for batch dispatch step %d", step+1)
		}
	}
	if a.channelModalBusy || a.channelModalOpen {
		t.Fatalf("expected batch modal closed after completion, busy=%v open=%v err=%q", a.channelModalBusy, a.channelModalOpen, a.channelFormError)
	}
	if a.activeConfigID != "cfg-b" || a.findConfigByID("cfg-a").Selected || !a.findConfigByID("cfg-b").Selected {
		t.Fatalf("live selection corrupted in memory: active=%q A.Selected=%v B.Selected=%v",
			a.activeConfigID, a.findConfigByID("cfg-a").Selected, a.findConfigByID("cfg-b").Selected)
	}
	if len(a.findConfigByID("cfg-a").Channels) != 20000 {
		t.Fatalf("expected 20000 channels on cfg-a, got %d", len(a.findConfigByID("cfg-a").Channels))
	}

	// Reopen DB and verify ONLY cfg-b is selected and cfg-a persisted all 20,000 channels.
	_ = st.Close()
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st2.Close()
	a2 := newAppWithStore(st2)
	if a2.activeConfigID != "cfg-b" {
		t.Fatalf("reopened app active config = %q, want cfg-b", a2.activeConfigID)
	}
	selectedCount := 0
	for _, c := range a2.configs {
		if c.Selected {
			selectedCount++
		}
	}
	if selectedCount != 1 {
		t.Fatalf("expected exactly 1 selected config in SQLite, got %d", selectedCount)
	}
	// Inactive configs load as lightweight summaries at startup and hydrate channels on demand.
	a2.ensureConfigChannelsLoaded("cfg-a")
	if len(a2.findConfigByID("cfg-a").Channels) != 20000 {
		t.Fatalf("expected 20000 persisted channels on cfg-a, got %d", len(a2.findConfigByID("cfg-a").Channels))
	}
}

func TestFavoriteCollisionOrderingMatchesReload(t *testing.T) {
	st := openMemoryStore(t)
	oldest := model.Favorite{
		Channel:   model.Channel{model.KeyName: "OldFav", model.KeyURL: "http://old.example/1.m3u8"},
		CreatedAt: time.Unix(100, 0),
	}
	oldest.Key = oldest.Channel.RecomputeKey()
	middle := model.Favorite{
		Channel:   model.Channel{model.KeyName: "MidFav", model.KeyURL: "http://mid.example/2.m3u8"},
		CreatedAt: time.Unix(200, 0),
	}
	middle.Key = middle.Channel.RecomputeKey()
	newest := model.Favorite{
		Channel:   model.Channel{model.KeyName: "NewFav", model.KeyURL: "http://new.example/3.m3u8"},
		CreatedAt: time.Unix(300, 0),
	}
	newest.Key = newest.Channel.RecomputeKey()
	for _, f := range []model.Favorite{oldest, middle, newest} {
		if err := st.UpdateFavorite("", f); err != nil {
			t.Fatalf("seed fav: %v", err)
		}
	}

	a := newAppWithStore(st)
	if len(a.favorites) != 3 || a.favorites[0].Key != newest.Key {
		t.Fatalf("unexpected initial favorite order: %+v", a.favorites)
	}
	// Edit newest favorite into oldest favorite's identity.
	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChName = "OldFav"
	a.editChURL = "http://old.example/1.m3u8"
	a.editChLogo = "https://logo.example/merged.png"
	a.saveEditedChannel()
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("favorite edit failed: err=%q", a.editChError)
	}
	beforeOrder := make([]string, len(a.favorites))
	for i, f := range a.favorites {
		beforeOrder[i] = f.Key
	}

	aReload := newAppWithStore(st)
	afterOrder := make([]string, len(aReload.favorites))
	for i, f := range aReload.favorites {
		afterOrder[i] = f.Key
	}
	if !slices.Equal(beforeOrder, afterOrder) {
		t.Fatalf("favorite ordering changed after reload: before=%v after=%v", beforeOrder, afterOrder)
	}
	if aReload.favorites[0].Channel[model.KeyTvgLogo] != "https://logo.example/merged.png" {
		t.Fatalf("updated logo missing after reload: %+v", aReload.favorites[0])
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSchedulerCancellationCancelsInFlightRefreshRequest(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	reqStarted := make(chan struct{})
	reqCanceled := make(chan struct{})
	a.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			close(reqStarted)
			<-r.Context().Done()
			close(reqCanceled)
			return nil, r.Context().Err()
		}),
	}

	done := make(chan struct{}, 1)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			fn()
			select {
			case done <- struct{}{}:
			default:
			}
		},
	})

	dueCfg := &model.Config{
		ID:              "cancel-1",
		Title:           "可取消自动刷新",
		Type:            model.ConfigTypeRemote,
		RemoteURL:       "http://slow.invalid/list.m3u",
		AutoRefresh:     true,
		RefreshInterval: 30,
	}
	if err := a.saveAndActivateConfig(dueCfg, true); err != nil {
		t.Fatalf("save dueCfg: %v", err)
	}
	a.findConfigByID("cancel-1").UpdatedAt = time.Now().Add(-2 * time.Hour)

	schedCtx, cancel := context.WithCancel(context.Background())
	a.appCtx = schedCtx
	if n := a.triggerDueAutoRefreshesWithContext(schedCtx, time.Now()); n != 1 {
		t.Fatalf("expected 1 due refresh triggered, got %d", n)
	}
	select {
	case <-reqStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight refresh HTTP request to start")
	}

	cancel()
	select {
	case <-reqCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelling scheduler context did not cancel active refresh HTTP request")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for refresh worker dispatch after cancel")
	}
	if a.busyMessage != "" {
		t.Fatalf("expected busyMessage cleared on cancel, got %q", a.busyMessage)
	}
	if a.findConfigByID("cancel-1").Invalid {
		t.Fatal("cancelling scheduler must NOT mark config Invalid")
	}
}

func TestProxySettingsRouteSourceFetchAndHonestCopyAndContrast(t *testing.T) {
	// 1. Custom proxy setting in app actually routes refreshConfigAsync through the proxy.
	var proxyHit bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit = true
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:-1,ProxyChannel\nhttp://live.example/p.m3u8\n"))
	}))
	defer proxySrv.Close()

	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = strings.TrimPrefix(proxySrv.URL, "http://")
	a.syncManagedHTTPClient()

	var dispMu sync.Mutex
	var dispQueue []func()
	done := make(chan struct{}, 1)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			// Queue the completion for the test goroutine: running it inline on
			// the refresh worker raced logo decodes and the UI tester's paint.
			dispMu.Lock()
			dispQueue = append(dispQueue, fn)
			dispMu.Unlock()
			select {
			case done <- struct{}{}:
			default:
			}
		},
	})
	drain := func() {
		for {
			dispMu.Lock()
			batch := dispQueue
			dispQueue = nil
			dispMu.Unlock()
			if len(batch) == 0 {
				return
			}
			for _, fn := range batch {
				fn()
			}
		}
	}
	cfg := &model.Config{
		ID:        "proxy-cfg",
		Title:     "代理测试源",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "http://upstream.invalid/live.m3u",
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	a.refreshConfigAsync(a.findConfigByID("proxy-cfg"))
	select {
	case <-done:
		drain()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for proxied refresh")
	}
	if !proxyHit || len(a.findConfigByID("proxy-cfg").Channels) != 1 {
		t.Fatalf("expected refreshConfigAsync to route through custom proxy, proxyHit=%v channels=%+v", proxyHit, a.findConfigByID("proxy-cfg").Channels)
	}

	// 2. Verify invalid badge contrast (#991B1B on #FFFFFF) meets WCAG AAA (>= 7.0:1).
	lin := func(c float64) float64 {
		c /= 255.0
		if c <= 0.03928 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	bgLum := 0.2126*lin(0x99) + 0.7152*lin(0x1B) + 0.0722*lin(0x1B)
	ratio := (1.0 + 0.05) / (bgLum + 0.05)
	if ratio < 7.0 {
		t.Fatalf("invalid badge contrast %.2f:1 does not meet WCAG AAA (>= 7.0:1)", ratio)
	}

	// 3. Verify Getting Started guide and EPG settings reflect live production capabilities.
	drain()
	a.guideModalOpen = true
	ttMain := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	if !ttMain.HasText("播放直播") || !ttMain.HasText("EPG 节目单") {
		t.Fatalf("guide modal should describe playback and EPG features, texts=%q", ttMain.Texts())
	}
	drain()
	a.settingsCategoryID = "epg"
	ttSet := newUITester(t, a.settingsWindowView, 860, 620)
	if !ttSet.HasText("节目单配置") || !ttSet.HasText("自动加载 EPG") {
		t.Fatalf("EPG settings mismatch, texts=%q", ttSet.Texts())
	}
}

func TestArchiveAndRenameDuringBatchCommitNeverLosesChannels(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "archive-batch.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	a := newAppWithStore(st)

	cfg := &model.Config{
		ID:    "cfg-arch",
		Title: "原名称",
		Type:  model.ConfigTypeBlank,
		Channels: []model.Channel{
			{model.KeyName: "Ch1", model.KeyURL: "http://a.example/1.m3u8"},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		_ = st.Close()
		t.Fatalf("save cfg: %v", err)
	}

	dispatchCh := make(chan func(), 8)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			dispatchCh <- fn
		},
	})

	// 1. Start batch add of a second channel.
	a.openAddChannelModal("cfg-arch")
	a.channelModalTab = 1
	a.chFormBatchText = "Ch2,http://a.example/2.m3u8\n"
	a.submitBatchChannelsAsync()

	// 2. Run Dispatch 1 (spawns Worker 2 SQLite CAS commit).
	select {
	case fn := <-dispatchCh:
		fn()
	case <-time.After(5 * time.Second):
		_ = st.Close()
		t.Fatal("timed out waiting for Dispatch 1")
	}

	// 3. Wait for Dispatch 2 to arrive (meaning SQLite CAS commit ALREADY completed), but HOLD Dispatch 2!
	var dispatch2 func()
	select {
	case dispatch2 = <-dispatchCh:
	case <-time.After(5 * time.Second):
		_ = st.Close()
		t.Fatal("timed out waiting for Dispatch 2")
	}

	// 4. Close the modal and archive the config BEFORE releasing Dispatch 2.
	a.closeAddChannelModal()
	if err := a.toggleArchiveConfig(a.findConfigByID("cfg-arch")); err != nil {
		_ = st.Close()
		t.Fatalf("archive cfg: %v", err)
	}

	// 5. Release Dispatch 2, then rename the archived config.
	dispatch2()
	a.openEditConfigModal(a.findConfigByID("cfg-arch"))
	a.editCfgTitle = "归档后重命名"
	a.saveEditedConfig()
	if a.editCfgModalOpen || a.editCfgError != "" {
		_ = st.Close()
		t.Fatalf("rename archived cfg failed: err=%q", a.editCfgError)
	}
	if got := a.findConfigByID("cfg-arch"); !got.Archive || got.Title != "归档后重命名" || len(got.Channels) != 2 {
		_ = st.Close()
		t.Fatalf("in-memory state diverged: archive=%v title=%q channels=%d", got.Archive, got.Title, len(got.Channels))
	}

	// 6. Reopen SQLite and verify BOTH channels, archive flag, and renamed title survived.
	_ = st.Close()
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st2.Close()
	reloaded, err := st2.GetConfig("cfg-arch")
	if err != nil {
		t.Fatalf("reload cfg-arch: %v", err)
	}
	if !reloaded.Archive || reloaded.Title != "归档后重命名" || len(reloaded.Channels) != 2 {
		t.Fatalf("persisted state lost channels or metadata: archive=%v title=%q channels=%d",
			reloaded.Archive, reloaded.Title, len(reloaded.Channels))
	}
}

func TestStalkerAutoRefreshEligibilityAndEditModalSwitch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "handshake", "get_profile":
			_, _ = w.Write([]byte(`{"js":{"token":"tok-st"}}`))
		case "get_genres":
			_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"News"}]}`))
		case "get_all_channels":
			_, _ = w.Write([]byte(`{"js":{"data":[{"id":"1","name":"StalkerCh","cmd":"ffmpeg http://a.example/s.ts","tv_genre_id":"1"}]}}`))
		}
	}))
	defer srv.Close()

	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.httpClient = srv.Client()

	dispatchCh := make(chan func(), 8)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) { dispatchCh <- fn },
	})

	a.openAddConfigModal(5)
	a.formTitle = "我的 Stalker"
	a.formURL = srv.URL + "/server/load.php"
	a.formMAC = "00:1A:79:11:22:33"
	a.submitStalkerConfig()
	for step := 0; step < 2; step++ {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for Stalker import step %d", step+1)
		}
	}
	if len(a.configs) != 1 {
		t.Fatalf("expected 1 Stalker config, got %d (err=%q)", len(a.configs), a.formError)
	}
	cfg := a.configs[0]
	if !cfg.AutoRefresh {
		t.Fatal("newly imported Stalker config must have AutoRefresh enabled")
	}

	// Edit interval to 30 minutes and advance clock by 1 hour -> must be due!
	a.openEditConfigModal(cfg)
	a.editCfgRefreshMins = 30
	a.saveEditedConfig()
	if a.editCfgModalOpen || a.editCfgError != "" {
		t.Fatalf("saveEditedConfig failed: %q", a.editCfgError)
	}
	due := a.dueAutoRefreshConfigs(cfg.UpdatedAt.Add(1 * time.Hour))
	if !slices.Contains(due, cfg.ID) {
		t.Fatalf("expected Stalker config %q to be due after 1h (interval=30m), due=%v", cfg.ID, due)
	}

	// Turning AutoRefresh off in Edit Config disables auto-refresh eligibility cleanly.
	a.openEditConfigModal(cfg)
	a.editCfgAutoRefresh = false
	a.saveEditedConfig()
	dueOff := a.dueAutoRefreshConfigs(cfg.UpdatedAt.Add(1 * time.Hour))
	if slices.Contains(dueOff, cfg.ID) {
		t.Fatalf("expected Stalker config %q NOT to be due when AutoRefresh disabled", cfg.ID)
	}
}

func TestAutoRefreshAvailabilityTracksConfigLifecycle(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{ID: "scheduled", Type: model.ConfigTypeRemote, Title: "Scheduled", AutoRefresh: true}
	a.setConfigs([]*model.Config{cfg})
	if !a.hasAutoRefreshConfigs.Load() {
		t.Fatal("loaded scheduled source was not registered")
	}
	if err := a.toggleArchiveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if a.hasAutoRefreshConfigs.Load() {
		t.Fatal("archived source kept the scheduler awake")
	}
	if err := a.toggleArchiveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if !a.hasAutoRefreshConfigs.Load() {
		t.Fatal("unarchiving did not restore scheduling")
	}
	if err := a.deleteConfig(cfg.ID); err != nil {
		t.Fatal(err)
	}
	if a.hasAutoRefreshConfigs.Load() {
		t.Fatal("deleting the last scheduled source kept the scheduler awake")
	}
}

func TestCompactLayoutHonorsIPv6IndicatorPreference(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	cfg := &model.Config{
		ID:    "ipv6-compact",
		Title: "简洁布局测试",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "测试频道", model.KeyURL: "https://[2001:db8::1]/live", model.KeyGroupTitle: "测试"},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	a.settings.listStyle = "简洁"
	a.settings.showIPv6Icon = true
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	if !tt.HasText("IPv6") {
		t.Fatalf("compact layout must show IPv6 badge when showIPv6Icon=true, texts=%q", tt.Texts())
	}

	a.settings.showIPv6Icon = false
	a.publishUI(changeSettings)
	tt.Frame()
	if tt.HasText("IPv6") {
		t.Fatalf("compact layout must hide IPv6 badge when showIPv6Icon=false, texts=%q", tt.Texts())
	}
}

func TestLargeLocalPasteImportRunsSaveOffUIThread(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "large-paste.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()
	a := newAppWithStore(st)

	dispatchCh := make(chan func(), 8)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) { dispatchCh <- fn },
	})

	var sb strings.Builder
	for i := 0; i < 30000; i++ {
		fmt.Fprintf(&sb, "PasteCh-%d,http://live.example/%d.m3u8\n", i, i)
	}
	a.openAddConfigModal(1)
	a.formTitle = "大批量本地导入"
	a.formPasteText = sb.String()
	a.submitLocalPasteConfig()

	for step := 0; step < 2; step++ {
		select {
		case fn := <-dispatchCh:
			runUIWithStoreWriteLocked(t, dbPath, fn)
		case <-time.After(15 * time.Second):
			t.Fatalf("timed out waiting for local paste dispatch step %d", step+1)
		}
	}
	if a.addModalBusy || a.addModalOpen || a.formError != "" {
		t.Fatalf("local paste import did not close cleanly: busy=%v open=%v err=%q", a.addModalBusy, a.addModalOpen, a.formError)
	}
	if len(a.configs) != 1 || len(a.configs[0].Channels) != 30000 || a.configs[0].Selected {
		t.Fatalf("unexpected imported config (should await user selection): count=%d selected=%v", len(a.configs), a.configs[0].Selected)
	}
	persisted, err := st.GetConfig(a.configs[0].ID)
	if err != nil || len(persisted.Channels) != 30000 || persisted.Selected {
		t.Fatalf("persisted large local config mismatch: err=%v len=%d selected=%v", err, len(persisted.Channels), persisted.Selected)
	}
}

func TestRound6SingleAddEditAndMergeRefreshAtomicCAS(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "round6-cas.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()
	a := newAppWithStore(st)

	src := &model.Config{
		ID:    "src-cas",
		Title: "LocalSrc",
		Type:  model.ConfigTypeBlank,
		Channels: []model.Channel{
			{model.KeyName: "Original", model.KeyURL: "http://a.example/orig.m3u8"},
		},
	}
	if err := a.saveAndActivateConfig(src, true); err != nil {
		t.Fatalf("save src: %v", err)
	}

	// 1. P1-1 (Single-channel add vs concurrent committed batch CAS):
	// Commit a batch channel directly in SQLite (rev 1 -> 2) while in-memory src still has rev 1.
	persisted1, _ := st.GetConfig("src-cas")
	persisted1.Channels = append(persisted1.Channels, model.Channel{
		model.KeyName: "Batch1", model.KeyURL: "http://a.example/batch1.m3u8",
	})
	prepBatch1, _ := store.PrepareConfigSave(persisted1)
	if _, err := st.SavePreparedConfigCAS(prepBatch1, persisted1.Rev); err != nil {
		t.Fatalf("commit batch1: %v", err)
	}

	a.openAddChannelModal("src-cas")
	a.chFormName = "Single1"
	a.chFormURL = "http://a.example/single1.m3u8"
	a.submitSingleChannel()
	if a.channelFormError != "" || a.channelModalOpen {
		t.Fatalf("submitSingleChannel failed on CAS retry: err=%q", a.channelFormError)
	}
	gotAfterAdd, _ := st.GetConfig("src-cas")
	if len(gotAfterAdd.Channels) != 3 {
		t.Fatalf("single add lost committed batch channel: got %d channels: %+v", len(gotAfterAdd.Channels), gotAfterAdd.Channels)
	}

	// 2. P1-1 (Single-channel edit vs concurrent committed batch CAS):
	origCh := a.findConfigByID("src-cas").Channels[0]
	a.openEditChannelModal("src-cas", origCh, false)
	a.editChName = "EditedOrig"
	// Commit batch2 in SQLite while in-memory src still has rev 3.
	persisted2, _ := st.GetConfig("src-cas")
	persisted2.Channels = append(persisted2.Channels, model.Channel{
		model.KeyName: "Batch2", model.KeyURL: "http://a.example/batch2.m3u8",
	})
	prepBatch2, _ := store.PrepareConfigSave(persisted2)
	if _, err := st.SavePreparedConfigCAS(prepBatch2, persisted2.Rev); err != nil {
		t.Fatalf("commit batch2: %v", err)
	}
	a.saveEditedChannel()
	if a.editChError != "" || a.editChModalOpen {
		t.Fatalf("saveEditedChannel failed on CAS retry: err=%q", a.editChError)
	}
	gotAfterEdit, _ := st.GetConfig("src-cas")
	if len(gotAfterEdit.Channels) != 4 || gotAfterEdit.Channels[0].Name() != "EditedOrig" {
		t.Fatalf("single edit lost committed batch2 channel: got %d channels: %+v", len(gotAfterEdit.Channels), gotAfterEdit.Channels)
	}

	// 3. P2-6 & P2-7 (Merge refresh with invalid proxy + stale dep CAS rejection):
	mrg, err := source.NewMergeConfig("LocalMerge", []string{"src-cas"}, a.configs)
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}
	if err := a.saveAndActivateConfig(mrg, false); err != nil {
		t.Fatalf("save merge: %v", err)
	}

	// Configure an INVALID proxy (HTTP + socks5://) -> local-only merge refresh MUST NOT be blocked by proxy!
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "socks5://127.0.0.1:1080"

	done := make(chan struct{}, 2)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			fn()
			done <- struct{}{}
		},
	})

	// First: refresh with fresh deps -> MUST succeed even with invalid proxy!
	a.refreshConfigAsync(a.findConfigByID(mrg.ID))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for local merge refresh with invalid proxy")
	}
	if a.busyMessage != "" {
		t.Fatalf("busyMessage not cleared: %q", a.busyMessage)
	}
	if len(a.findConfigByID(mrg.ID).Channels) != 4 {
		t.Fatalf("expected local merge refresh to succeed despite invalid proxy, got %d channels", len(a.findConfigByID(mrg.ID).Channels))
	}

	// Second: commit Batch3 directly in SQLite on src-cas (leaving in-memory src-cas stale), then refresh merge -> MUST be rejected!
	persisted3, _ := st.GetConfig("src-cas")
	persisted3.Channels = append(persisted3.Channels, model.Channel{
		model.KeyName: "Batch3", model.KeyURL: "http://a.example/batch3.m3u8",
	})
	prepBatch3, _ := store.PrepareConfigSave(persisted3)
	if _, err := st.SavePreparedConfigCAS(prepBatch3, persisted3.Rev); err != nil {
		t.Fatalf("commit batch3: %v", err)
	}
	mrgRevBefore := a.findConfigByID(mrg.ID).Rev
	a.refreshConfigAsync(a.findConfigByID(mrg.ID))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stale merge refresh")
	}
	gotMrg, _ := st.GetConfig(mrg.ID)
	if gotMrg.Rev != mrgRevBefore {
		t.Fatalf("stale merge refresh committed despite dep rev advancing in SQLite (rev %d -> %d)", mrgRevBefore, gotMrg.Rev)
	}
}

func TestRound6DropAndMergeOffUIThreadScopedIPv6AndMultilineHeaders(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "round6-perf.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()
	a := newAppWithStore(st)

	// Write 30,000-channel playlist file for drop test.
	var sb strings.Builder
	for i := 0; i < 30000; i++ {
		fmt.Fprintf(&sb, "DropCh-%d,http://live.example/%d.m3u8\n", i, i)
	}
	dropFile := filepath.Join(dir, "drop30k.txt")
	if err := os.WriteFile(dropFile, []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("write drop file: %v", err)
	}

	dispatchCh := make(chan func(), 8)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) { dispatchCh <- fn },
	})

	// 1. P2-5: Drag-and-drop import runs off UI thread.
	a.importDroppedFileAsync(dropFile, 0)
	dropDeadline := time.After(15 * time.Second)
	for len(a.configs) != 1 || len(a.configs[0].Channels) != 30000 {
		select {
		case fn := <-dispatchCh:
			runUIWithStoreWriteLocked(t, dbPath, fn)
		case <-dropDeadline:
			t.Fatalf("timed out waiting for drop import: configs=%d", len(a.configs))
		}
	}

	// 2. P2-5: Merge creation runs off UI thread.
	a.openAddConfigModal(3)
	a.formTitle = "30k聚合"
	a.mergeSelectedIDs = []string{a.configs[0].ID}
	a.submitMergeConfigAsync()
	mergeDeadline := time.After(15 * time.Second)
	for len(a.configs) != 2 || a.addModalOpen {
		select {
		case fn := <-dispatchCh:
			runUIWithStoreWriteLocked(t, dbPath, fn)
		case <-mergeDeadline:
			t.Fatalf("timed out waiting for merge creation: configs=%d open=%v err=%q", len(a.configs), a.addModalOpen, a.formError)
		}
	}
	if len(a.configs) != 2 || len(a.configs[1].Channels) != 30000 || a.addModalOpen {
		t.Fatalf("merge creation failed: configs=%d open=%v err=%q", len(a.configs), a.addModalOpen, a.formError)
	}

	// 3. P2-8: Scoped IPv6 channel renders IPv6 badge in compact layout.
	scopedCfg := &model.Config{
		ID:    "scoped-ipv6",
		Title: "链路本地测试",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "本地源", model.KeyURL: "http://[fe80::1%25en0]/live", model.KeyGroupTitle: "测试"},
		},
	}
	if err := a.saveAndActivateConfig(scopedCfg, true); err != nil {
		t.Fatalf("save scopedCfg: %v", err)
	}
	a.settings.listStyle = "简洁"
	a.settings.showIPv6Icon = true
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	if !tt.HasText("IPv6") {
		t.Fatalf("scoped IPv6 stream missed IPv6 badge in compact layout, texts=%q", tt.Texts())
	}

	// 4. P2-1 UI: Settings custom header field is multiline TextArea preserving newline on paste/value.
	a.settingsCategoryID = "advanced"
	a.settings.customHTTPHeaders = "Cookie=session=one; clearance=two\nReferer=https://example.test/"
	ttSet := newUITester(t, a.settingsWindowView, 860, 620)
	_ = ttSet
	parsed := source.ParseCustomHeaders(a.settings.customHTTPHeaders)
	if parsed["Cookie"] != "session=one; clearance=two" || parsed["Referer"] != "https://example.test/" {
		t.Fatalf("Settings multiline custom header lost value: %+v", parsed)
	}
}

func TestRound7MergeCreationCASLogoPreservationMinSizeModalAndFastRefresh(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "round7.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()
	a := newAppWithStore(st)

	// 1. P2-1: Merge creation rejects stale snapshot when upstream changes after Worker 1 prepares.
	src := &model.Config{
		ID:    "src-m",
		Title: "上游源",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "Ch1", model.KeyURL: "http://a.example/1.m3u8", model.KeyTvgLogo: "https://img.example/old.png"},
		},
	}
	if err := a.saveAndActivateConfig(src, true); err != nil {
		t.Fatalf("save src: %v", err)
	}

	dispatchCh := make(chan func(), 8)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) { dispatchCh <- fn },
	})

	a.openAddConfigModal(3)
	a.formTitle = "原子聚合"
	a.mergeSelectedIDs = []string{"src-m"}
	a.submitMergeConfigAsync()

	// Wait for Dispatch 1 (prepared merge is ready), PAUSE before running it, and commit a batch to src-m!
	var d1 func()
	select {
	case d1 = <-dispatchCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for merge Dispatch 1")
	}
	persistedSrc, _ := st.GetConfig("src-m")
	persistedSrc.Channels = append(persistedSrc.Channels, model.Channel{
		model.KeyName: "BatchNew", model.KeyURL: "http://a.example/batch.m3u8",
	})
	prepSrc, _ := store.PrepareConfigSave(persistedSrc)
	if _, err := st.SavePreparedConfigCAS(prepSrc, persistedSrc.Rev); err != nil {
		t.Fatalf("commit upstream batch: %v", err)
	}

	// Resume Dispatch 1 (which spawns atomic SavePreparedAndSelectConfigWithDeps) and Dispatch 2!
	d1()
	select {
	case d2 := <-dispatchCh:
		d2()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for merge Dispatch 2")
	}
	if !a.addModalOpen || a.formError == "" {
		t.Fatalf("expected stale merge creation rejected with error, open=%v err=%q", a.addModalOpen, a.formError)
	}
	if len(a.configs) != 1 || a.activeConfigID != "src-m" {
		t.Fatalf("stale merge must not be saved or activated, configs=%d active=%q", len(a.configs), a.activeConfigID)
	}

	// 2. P2-2: Editing only channel name preserves freshly refreshed tvg-logo.
	liveSrc := a.findConfigByID("src-m")
	freshFromDB, _ := st.GetConfig("src-m")
	freshFromDB.NormalizeDefaults()
	*liveSrc = *freshFromDB
	a.openEditChannelModal("src-m", liveSrc.Channels[0], false)
	a.editChName = "Ch1-Renamed"
	// Simulate refresh updating tvg-logo while channel edit modal is open.
	refreshed := cloneConfig(liveSrc)
	refreshed.Channels[0][model.KeyTvgLogo] = "https://img.example/fresh.png"
	if applied, err := a.applyRefreshResult("src-m", a.configRevs["src-m"], nil, refreshed, nil); err != nil || !applied {
		t.Fatalf("applyRefreshResult logo update: applied=%v err=%v", applied, err)
	}
	a.saveEditedChannel()
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("name-only edit after logo refresh failed: err=%q", a.editChError)
	}
	reloadedSrc, _ := st.GetConfig("src-m")
	if reloadedSrc.Channels[0].Name() != "Ch1-Renamed" || reloadedSrc.Channels[0].TvgLogo() != "https://img.example/fresh.png" {
		t.Fatalf("name-only edit reverted freshly refreshed logo: name=%q logo=%q",
			reloadedSrc.Channels[0].Name(), reloadedSrc.Channels[0].TvgLogo())
	}

	// 3. P2-3 & P2-4: Subscription editor Save button is onscreen & clickable at 720x480 AND preserves Content-Type params.
	remoteCfg := &model.Config{
		ID:        "rem-min",
		Title:     "远程订阅",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.test/list.m3u",
		Headers: map[string]string{
			"Content-Type": `application/ld+json; profile="https://example.test/type"`,
			"Referer":      "https://example.test/",
		},
	}
	if err := a.saveAndActivateConfig(remoteCfg, false); err != nil {
		t.Fatalf("save remoteCfg: %v", err)
	}
	a.openEditConfigModal(a.findConfigByID("rem-min"))
	ttMin := newUITester(t, a.view, minWindowWidth, minWindowHeight)
	if err := ttMin.Click("保存修改"); err != nil {
		t.Fatalf("edit remote modal Save button must be onscreen and clickable at %dx%d: %v", minWindowWidth, minWindowHeight, err)
	}
	if a.editCfgModalOpen || a.editCfgError != "" {
		t.Fatalf("saving edit config modal at 720x480 failed: open=%v err=%q", a.editCfgModalOpen, a.editCfgError)
	}
	reloadedRemote, _ := st.GetConfig("rem-min")
	if len(reloadedRemote.Headers) != 2 || reloadedRemote.Headers["Content-Type"] != `application/ld+json; profile="https://example.test/type"` {
		t.Fatalf("edit form round-trip corrupted Content-Type params: %+v", reloadedRemote.Headers)
	}

	// 4. P2-7: Manual refresh of a large 50,000-channel merge runs reconcile/marshal/SQLite off the UI thread.
	bigChannels := make([]model.Channel, 50000)
	for i := range bigChannels {
		bigChannels[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("BigCh-%d", i),
			model.KeyURL:        fmt.Sprintf("http://live.example/%d.m3u8", i),
			model.KeyGroupTitle: "大列表",
		}
	}
	bigSrc := &model.Config{
		ID:       "big-local",
		Title:    "大本地源",
		Type:     model.ConfigTypeLocal,
		Channels: bigChannels,
	}
	if err := a.saveAndActivateConfig(bigSrc, false); err != nil {
		t.Fatalf("save bigSrc: %v", err)
	}
	bigMerge, err := source.NewMergeConfig("大聚合", []string{"big-local"}, a.configs)
	if err != nil {
		t.Fatalf("NewMergeConfig big: %v", err)
	}
	if err := a.saveAndActivateConfig(bigMerge, false); err != nil {
		t.Fatalf("save bigMerge: %v", err)
	}

	a.refreshConfigAsync(a.findConfigByID(bigMerge.ID))
	deadline := time.After(15 * time.Second)
	for a.busyMessage != "" {
		select {
		case fn := <-dispatchCh:
			runUIWithStoreWriteLocked(t, dbPath, fn)
		case <-deadline:
			t.Fatal("timed out waiting for large merge refresh")
		}
	}
	if len(a.findConfigByID(bigMerge.ID).Channels) != 50000 || a.busyMessage != "" {
		t.Fatalf("large merge refresh did not complete cleanly: len=%d busy=%q", len(a.findConfigByID(bigMerge.ID).Channels), a.busyMessage)
	}
}

func TestRound8HeadersXtreamTvgIDMergeDropAndZeroAllocRefresh(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	// 1. P2-1: Ordinary headers (e.g. Content-Type + Referer without semicolons) survive title-only subscription edit.
	sub := &model.Config{
		ID:        "sub-hdr",
		Title:     "原订阅名",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.test/list.m3u",
		Headers: source.ParseCustomHeaders(
			"Content-Type: application/json\nReferer: https://example.test/\nAccept: text/plain",
		),
	}
	if err := a.saveAndActivateConfig(sub, true); err != nil {
		t.Fatalf("save sub: %v", err)
	}
	a.openEditConfigModal(a.findConfigByID("sub-hdr"))
	a.editCfgTitle = "修改后订阅名"
	a.saveEditedConfig()
	if a.editCfgModalOpen || a.editCfgError != "" {
		t.Fatalf("saveEditedConfig failed: open=%v err=%q", a.editCfgModalOpen, a.editCfgError)
	}
	reloadedSub, err := st.GetConfig("sub-hdr")
	if err != nil {
		t.Fatalf("reload sub-hdr: %v", err)
	}
	if len(reloadedSub.Headers) != 3 ||
		reloadedSub.Headers["Content-Type"] != "application/json" ||
		reloadedSub.Headers["Referer"] != "https://example.test/" ||
		reloadedSub.Headers["Accept"] != "text/plain" {
		t.Fatalf("title-only subscription edit corrupted headers: %+v", reloadedSub.Headers)
	}

	// 2. P2-2: Xtream channel with stable stream_id allows name-only edit after epg_channel_id (tvg-id) refresh,
	// preserving refreshed tvg-id, while rejecting competing tvg-id edits.
	xt := &model.Config{
		ID:        "xt-1",
		Title:     "Xtream",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://xt.example:8080",
		Username:  "u",
		Password:  "p",
		Channels: []model.Channel{
			{
				model.KeyName:       "Live 1",
				model.KeyURL:        "http://xt.example:8080/live/u/p/42.m3u8",
				model.KeyGroupTitle: "News",
				model.KeyTvgID:      "epg.old",
				model.KeyStreamID:   "42",
			},
		},
	}
	if err := a.saveAndActivateConfig(xt, false); err != nil {
		t.Fatalf("save xt: %v", err)
	}
	liveXt := a.findConfigByID("xt-1")
	a.openEditChannelModal("xt-1", liveXt.Channels[0], false)
	a.editChName = "Live 1 Renamed"
	refXt := cloneConfig(liveXt)
	refXt.Channels[0][model.KeyTvgID] = "epg.new"
	if applied, err := a.applyRefreshResult("xt-1", a.configRevs["xt-1"], nil, refXt, nil); err != nil || !applied {
		t.Fatalf("applyRefreshResult xt epg update: applied=%v err=%v", applied, err)
	}
	a.saveEditedChannel()
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("name-only edit on stable Xtream stream_id failed after tvg-id refresh: err=%q", a.editChError)
	}
	gotXt, _ := st.GetConfig("xt-1")
	if gotXt.Channels[0].Name() != "Live 1 Renamed" || gotXt.Channels[0].TvgID() != "epg.new" {
		t.Fatalf("expected renamed channel preserving refreshed tvg-id, got name=%q tvg-id=%q", gotXt.Channels[0].Name(), gotXt.Channels[0].TvgID())
	}
	// Competing tvg-id edit must still be rejected.
	liveXt = a.findConfigByID("xt-1")
	a.openEditChannelModal("xt-1", liveXt.Channels[0], false)
	a.editChTvgID = "epg.user"
	refXt2 := cloneConfig(liveXt)
	refXt2.Channels[0][model.KeyTvgID] = "epg.server2"
	if applied, err := a.applyRefreshResult("xt-1", a.configRevs["xt-1"], nil, refXt2, nil); err != nil || !applied {
		t.Fatalf("applyRefreshResult xt2: applied=%v err=%v", applied, err)
	}
	a.saveEditedChannel()
	if !a.editChModalOpen || a.editChError == "" {
		t.Fatal("competing tvg-id edit must be rejected")
	}
	a.editChModalOpen = false

	// 3. P2-3: Archiving source B in SQLite before merge worker reads its rev must reject merge creation
	// instead of silently dropping B and activating a partial merge of A only.
	srcA := &model.Config{
		ID: "merge-a", Title: "源A", Type: model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "ChA", model.KeyURL: "http://a.example/1.m3u8"}},
	}
	srcB := &model.Config{
		ID: "merge-b", Title: "源B", Type: model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "ChB", model.KeyURL: "http://b.example/1.m3u8"}},
	}
	if err := a.saveAndActivateConfig(srcA, true); err != nil {
		t.Fatalf("save srcA: %v", err)
	}
	if err := a.saveAndActivateConfig(srcB, false); err != nil {
		t.Fatalf("save srcB: %v", err)
	}
	// Archive B directly in SQLite while memory still believes B is active!
	if _, _, err := st.SetConfigArchiveAndReconcileWithRev("merge-b", true); err != nil {
		t.Fatalf("archive merge-b in sqlite: %v", err)
	}
	beforeCount := len(a.configs)
	a.openAddConfigModal(4)
	a.formTitle = "不应部分聚合"
	a.mergeSelectedIDs = []string{"merge-a", "merge-b"}
	a.submitMergeConfigAsync()
	rejectDeadline := time.After(5 * time.Second)
	for a.formError == "" {
		select {
		case d1 := <-dispatchCh:
			d1()
		case <-rejectDeadline:
			t.Fatal("timed out waiting for merge creation rejection")
		}
	}
	if !a.addModalOpen || a.formError == "" {
		t.Fatalf("expected merge creation rejected when selected source B archived in SQLite, open=%v err=%q", a.addModalOpen, a.formError)
	}
	if len(a.configs) != beforeCount || a.activeConfigID != "merge-a" {
		t.Fatalf("partial merge must not be saved or activated: configs=%d (want %d) active=%q", len(a.configs), beforeCount, a.activeConfigID)
	}
	a.closeAddConfigModal()

	// 4. P2-6: (a) UI-thread refresh setup does not clone 50k channel slice; (b) paused auto-refresh callback
	// whose committed revision was already loaded by a failed channel edit performs zero redundant DB decode/normalize.
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	for i := 1; i < 50000; i++ {
		fmt.Fprintf(&sb, "#EXTINF:-1,Ch-%d\nhttp://live.example/%d.m3u8\n", i, i)
	}
	refreshedBody := sb.String()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, refreshedBody)
	}))
	defer srv.Close()

	bigChs := make([]model.Channel, 50000)
	for i := 0; i < 50000; i++ {
		bigChs[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("Ch-%d", i),
			model.KeyURL:        fmt.Sprintf("http://live.example/%d.m3u8", i),
			model.KeyGroupTitle: "大列表",
		}
	}
	bigRem := &model.Config{
		ID:          "big-rem",
		Title:       "50K远程源",
		Type:        model.ConfigTypeRemote,
		RemoteURL:   srv.URL + "/list.m3u",
		AutoRefresh: true,
		Channels:    bigChs,
	}
	if err := a.saveAndActivateConfig(bigRem, true); err != nil {
		t.Fatalf("save bigRem: %v", err)
	}
	liveBig := a.findConfigByID("big-rem")

	// Verify shallowCloneConfig shares the backing array read-only with capped cap (zero channel-slice alloc).
	sc := shallowCloneConfig(liveBig)
	if &sc.Channels[0] != &liveBig.Channels[0] || cap(sc.Channels) != len(liveBig.Channels) {
		t.Fatalf("shallowCloneConfig must share backing array with capped cap, len=%d cap=%d", len(sc.Channels), cap(sc.Channels))
	}

	// Open edit modal on Ch-0 (which the auto-refresh will remove).
	a.openEditChannelModal("big-rem", liveBig.Channels[0], false)
	a.editChName = "Ch-0-Edited"

	// Trigger auto-refresh and pause right after SQLite commit (before its UI callback runs).
	a.refreshConfigIDsWithContextAsync(context.Background(), []string{"big-rem"}, true)
	var refreshCallback func()
	select {
	case refreshCallback = <-dispatchCh:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for 50k auto-refresh worker commit")
	}

	// While callback is paused, save the open edit for removed Ch-0: CAS conflict reloads rev 2 into memory.
	// Revisions now come from one persistent monotonic sequence (a restored config must
	// allocate above every previously issued rev), so the committed revision is captured
	// from SQLite instead of assuming a per-config 1,2,3… count.
	revBeforeEdit := liveBig.Rev
	wantRev, err := st.GetConfigRev("big-rem")
	if err != nil {
		t.Fatalf("GetConfigRev big-rem: %v", err)
	}
	if wantRev <= revBeforeEdit {
		t.Fatalf("paused refresh committed no new revision: before=%d sqlite=%d", revBeforeEdit, wantRev)
	}
	a.saveEditedChannel()
	if !a.editChModalOpen || a.editChError == "" {
		t.Fatalf("expected edit of removed channel to fail cleanly, open=%v err=%q", a.editChModalOpen, a.editChError)
	}
	if liveBig.Rev != wantRev || len(liveBig.Channels) != 49999 {
		t.Fatalf("expected failed edit to have reloaded rev %d (49999 channels), got rev=%d len=%d", wantRev, liveBig.Rev, len(liveBig.Channels))
	}

	// Resume the paused refresh callback: memory already holds rev 2, so callback must do O(1) work with tiny allocs!
	var beforeMem, afterMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)
	refreshCallback()
	runtime.ReadMemStats(&afterMem)
	allocDelta := afterMem.TotalAlloc - beforeMem.TotalAlloc
	if allocDelta > 1<<20 {
		t.Fatalf("paused refresh callback redundantly decoded/normalized rev 2 on UI thread: allocated %d bytes (> 1 MiB)", allocDelta)
	}
	if a.busyMessage != "" || liveBig.Rev != wantRev || len(liveBig.Channels) != 49999 {
		t.Fatalf("unexpected state after resumed callback: busy=%q rev=%d wantRev=%d len=%d", a.busyMessage, liveBig.Rev, wantRev, len(liveBig.Channels))
	}
}

func TestWave3RestoreRejectsStaleDeleteAndImport(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	cfg := &model.Config{ID: "same-id", Title: "Restored", Type: model.ConfigTypeBlank}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	backup, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "backup.json")
	if err := os.WriteFile(path, backup, 0o600); err != nil {
		t.Fatal(err)
	}

	jobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	runJob := func(run bool) func() {
		t.Helper()
		select {
		case fn := <-jobs:
			if run {
				fn()
			}
			return fn
		case <-time.After(3 * time.Second):
			t.Fatal("missing queued import completion")
			return nil
		}
	}
	a.requestDeleteConfig(a.findConfigByID(cfg.ID))

	// The loader returns, but its commit callback is delayed until after restore.
	a.openAddConfigModal(1)
	a.formPasteText = "#EXTM3U\n#EXTINF:-1,Old import\nhttps://example.test/live.m3u8\n"
	a.submitLocalPasteConfig()
	runJob(true)
	publishOldCommit := runJob(false)
	if err := a.importBackupFromPath(path, store.BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	publishOldCommit()
	if err := a.confirmConfigDelete(a.deleteConfirmTarget); err == nil {
		t.Fatal("stale confirmation accepted for an ID reused by restore")
	}
	rows, err := st.ListConfigSummaries()
	if err != nil || len(rows) != 1 || rows[0].ID != cfg.ID || len(a.configs) != 1 {
		t.Fatalf("stale completion changed restored rows: stored=%v memory=%v err=%v", rows, a.configs, err)
	}
	if a.addModalBusy || !a.addModalOpen || a.formPasteText == "" {
		t.Fatal("restoring should leave the draft editable")
	}

	a.requestDeleteConfig(a.findConfigByID(cfg.ID))
	a.bumpConfigRev(cfg.ID)
	if err := a.confirmConfigDelete(a.deleteConfirmTarget); err == nil {
		t.Fatal("confirmation accepted a config changed since the dialog opened")
	}
}

func TestWave3RestoreRejectsImportBeforePendingWrite(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	backup, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := store.PrepareConfigSaveNormalized(&model.Config{ID: "old-import", Type: model.ConfigTypeBlank})
	if err != nil {
		t.Fatal(err)
	}
	started, release, jobs := make(chan struct{}), make(chan struct{}), make(chan func(), 1)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		a.waitStoreWrites(0)
	})
	a.testBeforeStoreWrite = func() { close(started); <-release }
	a.commitPreparedNewConfigAndDispatch(prepared, nil, func(fn func()) { jobs <- fn },
		func(*model.Config) { t.Error("stale write called success") },
		func(err error) { t.Errorf("stale write published error: %v", err) })
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("write did not reach its barrier")
	}
	if _, err := a.restoreBackup(st, backup, store.BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case fn := <-jobs:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("stale writer did not settle")
	}
	if rows, err := st.ListConfigSummaries(); err != nil || len(rows) != 0 {
		t.Fatalf("stale import reached the restored database: %v %v", rows, err)
	}
}

func TestWave3DeleteConfirmationKeyboard(t *testing.T) {
	for _, key := range []ui.Key{ui.KeySpace, ui.KeyEnter, ui.KeyEscape} {
		a := newApp()
		a.setConfigs([]*model.Config{{ID: "cfg", Title: "Delete target", Type: model.ConfigTypeBlank}})
		a.requestDeleteConfig(a.findConfigByID("cfg"))
		tt := newUITester(t, a.view, 1080, 720)
		tt.Frame()
		if !tt.Focused("取消") {
			t.Fatalf("modal should initially focus Cancel, got %v", tt.Texts())
		}
		tt.Key(0, ui.KeyTab)
		if !tt.Focused("确认删除") {
			t.Fatalf("Tab did not reach Confirm: %v", tt.Texts())
		}
		tt.Key(0, key)
		tt.Frame()
		if a.deleteConfirmOpen || (a.findConfigByID("cfg") != nil) != (key == ui.KeyEscape) {
			t.Fatalf("unexpected result for key %v", key)
		}
	}
}

func TestWave3BatchShortcutsAfterToolbarClick(t *testing.T) {
	for _, tab := range []string{"favorites", "configs"} {
		t.Run(tab, func(t *testing.T) {
			a := newApp()
			a.collapsed, a.activeTab = true, tab
			a.setConfigs([]*model.Config{{ID: "cfg", Title: "Config", Type: model.ConfigTypeBlank}})
			ch := model.Channel{model.KeyName: "Favorite", model.KeyURL: "https://example.test/live"}
			a.favorites = []model.Favorite{{Key: ch.Key(), Channel: ch}}
			search, button := "搜索收藏", "批量选择频道"
			if tab == "configs" {
				search, button = "搜索配置", "编辑"
			}
			tt := newUITester(t, a.view, 1080, 720)
			if err := tt.Click(search); err != nil {
				t.Fatal(err)
			}
			if err := tt.Click(button); err != nil {
				t.Fatal(err)
			}
			tt.Key(ui.Cmd, ui.KeyA)
			if len(a.configsEditSelected)+len(a.batchSelected) != 1 {
				t.Fatal("first Cmd+A did not select the visible row")
			}
			tt.Key(0, ui.KeyEscape)
			if a.configsEditMode || a.batchSelectMode || len(a.configsEditSelected)+len(a.batchSelected) != 0 {
				t.Fatal("first Escape did not leave batch mode")
			}
		})
	}
}

func TestWave3AutoplayUsesCurrentEntryAndVisiblePlaylist(t *testing.T) {
	channel := func(id, name, group string) model.Channel {
		return model.Channel{model.KeyEntryID: id, model.KeyName: name, model.KeyGroupTitle: group, model.KeyURL: "https://example.test/" + id}
	}
	a := newApp()
	first := channel("a", "First", "shown")
	second := channel("b", "Renamed", "shown")
	hidden := channel("c", "Hidden", "hidden")
	cfg := &model.Config{ID: "cfg", Type: model.ConfigTypeBlank, Channels: []model.Channel{first, hidden, second}, BanCategoryList: []string{"hidden"}, LastPlay: channel("z", "Deleted", "shown")}
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.recentPlayed = []model.RecentlyPlay{{ConfigID: cfg.ID, Channel: hidden}, {ConfigID: cfg.ID, Channel: channel("b", "Old name", "shown")}}
	a.settings.playOnLaunch, a.settings.launchPlaySource = true, "config"
	if !a.maybePlayOnLaunch() || a.player.channel.Name() != "Renamed" || len(a.player.playlist) != 2 || a.player.playlistIdx != 1 {
		t.Fatalf("autoplay selected %v with playlist %v", a.player.channel, a.player.playlist)
	}
}

func TestWave3DeepLinksPreserveDraftAndRejectUnknownAction(t *testing.T) {
	a := newApp()
	a.openAddConfigModal(1)
	a.formPasteText, a.formTitle = "unsaved playlist", "untitled draft"
	gen := a.addModalGen
	a.handleDeepLink("aptv://blank?title=New")
	if a.addModalGen != gen || a.addTabIndex != 1 || a.formPasteText != "unsaved playlist" || a.formTitle != "untitled draft" {
		t.Fatal("blank link replaced the current draft")
	}
	a.closeAddConfigModal()
	a.handleDeepLink("aptv://paly?url=https://example.test/live")
	if a.addModalOpen {
		t.Fatal("misspelled action opened the subscription form")
	}
}

func focusWave3Input(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	if err := tt.Click(label); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 24 && !tt.Focused(label); i++ {
		tt.Key(0, ui.KeyTab)
	}
	if !tt.Focused(label) {
		t.Fatalf("could not focus input %q", label)
	}
}

func TestResolveRecentChannelMergeMembershipAndRoutes(t *testing.T) {
	member := &model.Config{
		ID:    "m1",
		Title: "成员",
		Type:  model.ConfigTypeBlank,
		Channels: []model.Channel{{
			model.KeyEntryID: "e1",
			model.KeyName:    "Member Channel",
			model.KeyURL:     "http://member.example/live.ts",
		}},
	}
	mergedEntry := model.Channel{
		model.KeyEntryID:       "e1",
		model.KeyName:          "Merged Channel",
		model.KeyURL:           "http://merged.example/live.ts",
		model.KeyMergeSourceID: "m1",
	}
	mergedEntry.SetSubChannels([]model.Channel{{
		model.KeyEntryID: "e2",
		model.KeyName:    "Alternate",
		model.KeyURL:     "http://alt.example/live.ts",
	}})
	merge := &model.Config{
		ID:             "merge1",
		Title:          "聚合",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{"m1"},
		Channels:       []model.Channel{mergedEntry},
	}
	a := newApp()
	a.setConfigs([]*model.Config{member, merge})

	// A provenance ID that no longer names a merge member must not resolve: an
	// imported or stale KeyMergeSourceID could otherwise hand back an unrelated
	// source's route.
	stale := model.Channel{
		model.KeyEntryID:       "e1",
		model.KeyMergeSourceID: "removed-member",
		model.KeyName:          "Stale",
		model.KeyURL:           "http://stale.example/live.ts",
	}
	got := a.resolveRecentChannel(model.RecentlyPlay{ConfigID: "merge1", Channel: stale})
	if got.URL() != "http://stale.example/live.ts" {
		t.Fatalf("stale merge provenance resolved to %q", got.URL())
	}

	// A live member route hydrates from the member playlist and keeps both the
	// provenance and the merge-materialized alternate routes.
	snapshot := model.Channel{
		model.KeyEntryID:       "e1",
		model.KeyMergeSourceID: "m1",
		model.KeyName:          "Old",
		model.KeyURL:           "http://old.example/live.ts",
	}
	got = a.resolveRecentChannel(model.RecentlyPlay{ConfigID: "merge1", Channel: snapshot})
	if got.URL() != "http://member.example/live.ts" {
		t.Fatalf("member route resolved to %q, want the member playlist URL", got.URL())
	}
	if got[model.KeyMergeSourceID] != "m1" {
		t.Fatalf("merge provenance lost: %+v", got)
	}
	subs := got.SubChannels()
	if len(subs) != 1 || subs[0].URL() != "http://alt.example/live.ts" {
		t.Fatalf("alternate routes not preserved from the merged entry: %+v", subs)
	}
}

func TestResolveRecentMergedChannelEmptyAlternatesAuthoritative(t *testing.T) {
	member := &model.Config{
		ID:    "m1",
		Title: "成员",
		Type:  model.ConfigTypeBlank,
		Channels: []model.Channel{{
			model.KeyEntryID: "e1",
			model.KeyName:    "Member Channel",
			model.KeyURL:     "http://member.example/live.ts",
		}},
	}
	// Live merged entry has NO alternates (the last alternate was removed).
	liveMerged := model.Channel{
		model.KeyEntryID:       "e1",
		model.KeyName:          "Merged Channel",
		model.KeyURL:           "http://member.example/live.ts",
		model.KeyMergeSourceID: "m1",
	}
	merge := &model.Config{
		ID:             "merge1",
		Title:          "聚合",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{"m1"},
		Channels:       []model.Channel{liveMerged},
	}
	a := newApp()
	a.setConfigs([]*model.Config{member, merge})

	// Recent snapshot still carries the previously removed alternate.
	recentSnapshot := model.Channel{
		model.KeyEntryID:       "e1",
		model.KeyMergeSourceID: "m1",
		model.KeyName:          "Merged Channel",
		model.KeyURL:           "http://old.example/live.ts",
	}
	recentSnapshot.SetSubChannels([]model.Channel{{
		model.KeyEntryID: "removed-alt",
		model.KeyName:    "Removed Alternate",
		model.KeyURL:     "http://removed.example/live.ts",
	}})

	got := a.resolveRecentChannel(model.RecentlyPlay{ConfigID: "merge1", Channel: recentSnapshot})
	if got.URL() != "http://member.example/live.ts" {
		t.Fatalf("resolved URL = %q, want live member URL", got.URL())
	}
	if subs := got.SubChannels(); len(subs) != 0 {
		t.Fatalf("removed alternate resurrected from recent snapshot: %+v", subs)
	}
}

func TestUIStateRetryPreservesNewerCommit(t *testing.T) {
	t.Run("unrelated kv_settings write allows retry", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		a := newApp()
		a.store = st
		a.settings.language = "简体中文"
		if err := a.persistUIState(); err != nil {
			t.Fatalf("initial persistUIState: %v", err)
		}

		// Queue a debounced sidebar edit (within [minSidebarWidth, maxSidebarWidth]).
		a.sidebarWidth = 240
		a.scheduleUIStatePersist()
		a.uiPersistMu.Lock()
		a.stopSidebarPersistTimerLocked()
		a.uiPersistMu.Unlock()

		// Advance the shared revision via an unrelated key (ui_state_v1 unchanged).
		if err := st.SetSetting(kvKeyQuickPlayHist, "[]"); err != nil {
			t.Fatalf("SetSetting unrelated: %v", err)
		}

		if err := a.flushUIStatePersist(false); err != nil {
			t.Fatalf("flushUIStatePersist after unrelated write: %v", err)
		}
		got, ok := a.reloadPersistedSettingsDTO()
		if !ok {
			t.Fatal("missing ui_state_v1 after retry")
		}
		if got.SidebarWidth != 240 {
			t.Fatalf("SidebarWidth = %v, want 240 (debounced edit should survive unrelated write)", got.SidebarWidth)
		}
	})

	t.Run("newer ui_state_v1 commit is never overwritten by stale retry", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		a := newApp()
		a.store = st
		a.settings.language = "简体中文"
		if err := a.persistUIState(); err != nil {
			t.Fatalf("initial persistUIState: %v", err)
		}

		// Capture a stale debounced snapshot carrying the old language and a new sidebar width.
		a.sidebarWidth = 295
		a.scheduleUIStatePersist()
		a.uiPersistMu.Lock()
		a.stopSidebarPersistTimerLocked()
		vol := 0.42
		a.shutdownVolumeMerge = &vol
		a.uiPersistMu.Unlock()

		// Another window/handle commits a newer language change to ui_state_v1.
		newerDTO, ok := a.reloadPersistedSettingsDTO()
		if !ok {
			t.Fatal("reload base dto failed")
		}
		newerDTO.Language = "English"
		rawNewer, err := json.Marshal(newerDTO)
		if err != nil {
			t.Fatalf("marshal newer dto: %v", err)
		}
		if err := st.SetSetting(kvKeyUIState, string(rawNewer)); err != nil {
			t.Fatalf("commit newer language: %v", err)
		}

		// Live flush must NOT overwrite the newer language with the stale DTO.
		if err := a.flushUIStatePersist(false); err != nil {
			t.Fatalf("live flushUIStatePersist: %v", err)
		}
		afterLive, ok := a.reloadPersistedSettingsDTO()
		if !ok {
			t.Fatal("reload after live flush failed")
		}
		if afterLive.Language != "English" {
			t.Fatalf("stale retry overwrote newer language commit: got %q, want English", afterLive.Language)
		}

		// Closing flush with a pending shutdownVolumeMerge must merge ONLY volume and keep English.
		if err := a.flushUIStatePersist(true); err != nil {
			t.Fatalf("closing flushUIStatePersist: %v", err)
		}
		afterClose, ok := a.reloadPersistedSettingsDTO()
		if !ok {
			t.Fatal("reload after closing flush failed")
		}
		if afterClose.Language != "English" {
			t.Fatalf("closing flush overwrote newer language commit: got %q, want English", afterClose.Language)
		}
		if afterClose.PlaybackVolume == nil || math.Abs(*afterClose.PlaybackVolume-0.42) > 1e-6 {
			t.Fatalf("closing flush did not merge volume: got %v, want 0.42", afterClose.PlaybackVolume)
		}
	})
}

func TestStoreRestorePendingGuardsBrowserAndAsyncWrites(t *testing.T) {
	st := openMemoryStore(t)
	a := newApp()
	a.store = st
	a.dispatchFn = func(fn func()) { fn() }

	// 1. Bookmark write rejected at admission when storeRestorePending is true.
	bs := a.browserState()
	t.Cleanup(a.closeBrowserRuntime)
	a.storeRestorePending.Store(true)
	a.runBrowserBookmarkMutation(bs, "保存书签失败：", "书签已保存", func(db *store.Store) error {
		_, err := db.UpsertBrowserBookmark(model.BrowserBookmark{Title: "Should Not Save", URL: "https://example.com/"})
		return err
	})
	if bms, err := st.ListBrowserBookmarks(); err != nil || len(bms) != 0 {
		t.Fatalf("bookmark written while storeRestorePending=true: %v %v", bms, err)
	}
	bs.mu.Lock()
	writing := bs.bookmarkWriting
	bs.mu.Unlock()
	if writing {
		t.Fatal("bookmarkWriting remained stuck after storeRestorePending admission rejection")
	}

	// 2. Browser add-to-config rejected at admission (both existing writable config and new config),
	//    without leaving browserCreatingConfig wedged.
	stream := browser.SniffedStream{URL: "https://example.com/live.m3u8", PageTitle: "Live"}
	if err := a.browserAddStreamToConfig(stream); err == nil {
		t.Fatal("browserAddStreamToConfig succeeded while storeRestorePending=true")
	}
	if a.browserCreatingConfig {
		t.Fatal("browserCreatingConfig wedged after storeRestorePending rejection")
	}

	// 3. runStoreMutation skipped when storeRestorePending is true.
	ran := false
	a.runStoreMutation(func(*store.Store) func() {
		ran = true
		return nil
	})
	a.waitStoreWrites(time.Second)
	if ran {
		t.Fatal("runStoreMutation executed while storeRestorePending=true")
	}

	// 4. Async commitPreparedNewConfigAsync rechecks storeRestorePending under storeRestoreMu.RLock()
	//    and clears browserCreatingConfig on rejection without writing to SQLite.
	a2 := newApp()
	a2.setConfigs(nil)
	a2.store = st
	started, release, jobs := make(chan struct{}), make(chan struct{}), make(chan func(), 1)
	a2.dispatchFn = func(fn func()) { jobs <- fn }
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		a2.waitStoreWrites(time.Second)
	})
	a2.testBeforeStoreWrite = func() {
		close(started)
		<-release
	}
	if err := a2.browserAddStreamToConfig(stream); err != nil {
		t.Fatalf("browserAddStreamToConfig launch: %v", err)
	}
	if !a2.browserCreatingConfig {
		t.Fatal("expected browserCreatingConfig=true while async create is in flight")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("async new-config write did not reach barrier")
	}
	a2.storeRestorePending.Store(true)
	close(release)
	select {
	case fn := <-jobs:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("async new-config rejection did not dispatch completion")
	}
	if a2.browserCreatingConfig {
		t.Fatal("browserCreatingConfig was not cleared after storeRestorePending rejection under RLock")
	}
	if rows, err := st.ListConfigSummaries(); err != nil || len(rows) != 0 {
		t.Fatalf("new config persisted during storeRestorePending: %v %v", rows, err)
	}
}

func TestFavoritesPreviewRefreshRejectsObsoleteGroupAndTab(t *testing.T) {
	for name, change := range map[string]func(*app){
		"group": func(a *app) { a.favGroupFilter = "Other" },
		"tab":   func(a *app) { a.activeTab = "home" },
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := newPreviewRefreshTestApp(t)
			a.activeTab = "favorites"
			a.favGroupFilter = "News"
			ch := model.Channel{model.KeyName: "News", model.KeyURL: "preview-fixture://news", model.KeyGroupTitle: "News"}
			ch[model.KeyEntryID] = ch.RecomputeKey()
			a.favorites = []model.Favorite{{Key: ch.Key(), Channel: ch}}
			key := a.channelProbeCacheKeyCached(nil, ch, itemSelectionID(ch, true))
			img := seedPreviewRefreshTest(t, a, key)
			jobs := make(chan func(), 4)
			a.dispatchFn = func(fn func()) { jobs <- fn }
			a.refreshAllPreviewsForFavorites()
			completion := takeUICompletion(t, jobs)
			change(a)
			completion()
			if len(a.pagesExtra().manualPreviewKeys) != 0 || len(a.pendingToasts) != 0 {
				t.Fatal("obsolete Favorites refresh armed captures or published a toast")
			}
			if got, ok := a.previewMgr.GetMemoryThumbnail(key); !ok || got != img ||
				a.previewMgr.IsMemoryThumbnailStale(key, time.Hour) {
				t.Fatal("obsolete Favorites refresh changed the cached cover")
			}
		})
	}
}

func TestHDProbeConsumesManualPreviewRefresh(t *testing.T) {
	ch := model.Channel{model.KeyURL: "preview-fixture://manual-hd"}
	a, cfg := newPreviewRefreshTestApp(t, ch)
	key := a.channelProbeCacheKey(cfg, ch)
	a.armManualPreviewKeys(a.beginManualPreviewRefresh(cfg), []string{key})
	completions := make(chan func(), 2)
	a.dispatchUIFn = func(_ uiChange, fn func()) { completions <- fn }
	a.dispatchUIQuietFn = func(fn func() uiChange) { completions <- func() { _ = fn() } }

	a.requestChannelProbeKeyed(cfg, ch, key, false, false, false, false, homeFilterHD)
	takeUICompletion(t, completions)()
	if a.hasManualPreviewKey(cfg, key) {
		t.Fatal("the HD capture left a duplicate manual refresh pending")
	}
}

func TestRefreshManualPreviewIntentRetiredByPlaybackStart(t *testing.T) {
	ch := model.Channel{model.KeyName: "Live", model.KeyURL: "https://example.test/live"}
	a, cfg := newPreviewRefreshTestApp(t, ch)
	a.disableVideoOpen = true
	a.refreshAllPreviewsForActive()
	key := a.channelProbeCacheKey(cfg, ch)
	target := a.pagesExtra().manualPreviewTarget
	if !a.hasManualPreviewKey(cfg, key) {
		t.Fatal("refresh did not arm a capture")
	}
	a.openPlayerChannelBuiltin(cfg.ID, ch, cfg.Channels, nil, 0, true, nil, false, playerStartPoint{})
	if a.hasManualPreviewKey(cfg, key) || target.current(a) {
		t.Fatal("playback failed to retire the existing refresh and its queued callbacks")
	}
	a.refreshAllPreviewsForActive()
	if !a.hasManualPreviewKey(cfg, key) {
		t.Fatal("an explicit refresh during playback did not arm a new capture")
	}
}

func TestRefreshForceChannelProbesRejectsCanceledDispatch(t *testing.T) {
	ch := model.Channel{model.KeyName: "Live", model.KeyURL: "https://example.test/live"}
	a, cfg := newPreviewRefreshTestApp(t, ch)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.appCtx = ctx
	a.previewPaused = false
	key := a.channelProbeCacheKey(cfg, ch)
	seedPreviewRefreshTest(t, a, key)
	a.previewMgr.SetLatency(key, preview.LatencyEntry{Reachable: true, DelayMs: 20})
	jobs := make(chan func(), 1)
	a.dispatchFn = func(fn func()) { jobs <- fn }
	a.forceChannelProbes(cfg, true, true)
	publish := takeUICompletion(t, jobs)
	cancel()
	publish()
	if len(a.pagesExtra().manualPreviewKeys) != 0 || a.previewMgr.IsMemoryThumbnailStale(key, time.Hour) {
		t.Fatal("canceled scan changed preview state")
	}
	if _, ok := a.previewMgr.GetLatency(key); !ok {
		t.Fatal("canceled scan invalidated a latency result")
	}
}

func TestIsChannelFavoritedParityWithSnapshot(t *testing.T) {
	channels := []model.Channel{
		{model.KeyName: "Plain", model.KeyURL: "http://example.test/live/1.m3u8"},
		{model.KeyName: "WithSub", model.KeyURL: "http://example.test/live/2.m3u8", model.KeySubChannels: `[{"name":"B","url":"http://b.test/2.m3u8"}]`},
		{model.KeyName: "WithUA", model.KeyURL: "http://example.test/live/3.m3u8", model.KeyHTTPUserAgent: "ChUA/1"},
		{model.KeyName: "StaleKey", model.KeyURL: "http://example.test/live/4.m3u8", model.KeyChannelKey: "stale-custom-key"},
		{model.KeyName: "StalkerCh", model.KeyURL: "http://portal.test/play/5", model.KeyStalkerCmd: "ffmpeg http://portal.test/play/5"},
		{model.KeyName: "XtreamCh", model.KeyURL: "http://xtream.test/live/u/p/6.ts", model.KeyStreamID: "6"},
	}
	configs := []*model.Config{
		nil,
		{ID: "plain", Type: model.ConfigTypeLocal},
		{ID: "remote-hdr", Type: model.ConfigTypeRemote, Headers: map[string]string{"User-Agent": "SrcUA/2", "Referer": "http://ref.test/"}},
		{ID: "stalker", Type: model.ConfigTypeStalker, RemoteURL: "http://portal.test/c/", Password: "00:1A:79:11:22:33", Headers: map[string]string{"X-Test": "1"}},
		{ID: "xtream", Type: model.ConfigTypeXtream, RemoteURL: "http://xtream.test", Username: "u", Password: "p"},
		{ID: "merge", Type: model.ConfigTypeMerge},
	}
	for _, cfg := range configs {
		for _, ch := range channels {
			var wantKey string
			if cfg == nil {
				wantKey = ch.Key()
			} else {
				wantKey = source.SnapshotChannelWithSource(ch, cfg).RecomputeKey()
			}
			a := newApp()
			a.favoriteKeys = map[string]bool{wantKey: true}
			if !a.isChannelFavorited(cfg, ch) {
				t.Fatalf("expected favorited=true for cfg=%v ch=%q (wantKey=%q)", cfg, ch.Name(), wantKey)
			}
			a.favoriteKeys = map[string]bool{"other-key": true}
			clear(a.favoriteLookup)
			if a.isChannelFavorited(cfg, ch) {
				t.Fatalf("expected favorited=false for cfg=%v ch=%q", cfg, ch.Name())
			}
		}
	}
}

func BenchmarkIsChannelFavorited_Cold20k(b *testing.B) {
	const n = 20000
	channels := make([]model.Channel, n)
	for i := range n {
		channels[i] = model.Channel{
			model.KeyName:        fmt.Sprintf("Channel %05d", i),
			model.KeyURL:         fmt.Sprintf("http://example.test/live/%05d.m3u8", i),
			model.KeyGroupTitle:  fmt.Sprintf("Group %d", i%20),
			model.KeyEntryID:     fmt.Sprintf("e-%05d", i),
			model.KeySubChannels: `[{"name":"Backup","url":"http://backup.test/stream.m3u8"}]`,
		}
	}
	cfgPlain := &model.Config{
		ID:       "cfg-plain",
		Title:    "Plain M3U",
		Type:     model.ConfigTypeLocal,
		Channels: channels,
	}
	cfgHeaders := &model.Config{
		ID:       "cfg-hdr",
		Title:    "M3U With Headers",
		Type:     model.ConfigTypeLocal,
		Headers:  map[string]string{"User-Agent": "BenchUA/1.0", "X-Token": "abc"},
		Channels: channels,
	}
	b.Run("PlainM3U", func(b *testing.B) {
		a := newApp()
		a.favoriteKeys = map[string]bool{channels[0].Key(): true, channels[n-1].Key(): true}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			clear(a.favoriteLookup)
			hits := 0
			for i := range n {
				if a.isChannelFavorited(cfgPlain, channels[i]) {
					hits++
				}
			}
			if hits != 2 {
				b.Fatalf("hits = %d, want 2", hits)
			}
		}
	})
	b.Run("WithHeaders", func(b *testing.B) {
		a := newApp()
		a.favoriteKeys = map[string]bool{
			source.SnapshotChannelWithSource(channels[0], cfgHeaders).RecomputeKey(): true,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			clear(a.favoriteLookup)
			hits := 0
			for i := range n {
				if a.isChannelFavorited(cfgHeaders, channels[i]) {
					hits++
				}
			}
			if hits != 1 {
				b.Fatalf("hits = %d, want 1", hits)
			}
		}
	})
}

func BenchmarkProjectMainCatalog_20k(b *testing.B) {
	a := newApp()
	a.configs = make([]*model.Config, 20)
	for i := range a.configs {
		a.configs[i] = &model.Config{ID: fmt.Sprintf("cfg-%d", i), Title: fmt.Sprintf("Source %d", i)}
	}
	a.activeConfigID = a.configs[0].ID
	a.favorites = make([]model.Favorite, 20000)
	for i := range a.favorites {
		ch := model.Channel{
			model.KeyName: fmt.Sprintf("Fav %05d", i),
			model.KeyURL:  fmt.Sprintf("http://example.test/fav/%05d.m3u8", i),
		}
		a.favorites[i] = model.Favorite{Key: fmt.Sprintf("k-%05d", i), Channel: ch, Seq: i}
	}
	a.recentPlayed = make([]model.RecentlyPlay, 50)
	for i := range a.recentPlayed {
		a.recentPlayed[i] = model.RecentlyPlay{Key: fmt.Sprintf("r-%02d", i), ConfigID: a.activeConfigID}
	}
	w := &windowSignals{kind: windowMain, alive: true}
	a.seedMainSignals(w)
	a.ensureCatalogSignals(w)
	a.projectMainCatalog(w)
	a.syncCatalogSignals(w)

	b.Run("ProjectMainCatalog", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		i := 0
		for b.Loop() {
			i++
			a.searchQuery = fmt.Sprintf("q%d", i&7)
			a.projectMainCatalog(w)
		}
	})
	b.Run("SyncCatalogSignals", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		i := 0
		for b.Loop() {
			i++
			a.searchQuery = fmt.Sprintf("q%d", i&7)
			a.syncCatalogSignals(w)
		}
	})
}

func BenchmarkChannelProbeCacheKeyCached_ColdNetSig(b *testing.B) {
	a := newApp()
	cfg := &model.Config{ID: "cfg-probe", Title: "Probe", Type: model.ConfigTypeLocal}
	const n = 200
	channels := make([]model.Channel, n)
	for i := range n {
		channels[i] = model.Channel{
			model.KeyName:    fmt.Sprintf("Ch %03d", i),
			model.KeyURL:     fmt.Sprintf("http://example.test/live/%03d.m3u8", i),
			model.KeyEntryID: fmt.Sprintf("entry-%03d", i),
		}
	}
	cfg.Channels = channels
	// Warm probeKeys once, then simulate empty probeNetSig before card loop.
	for i := range n {
		_ = a.channelProbeCacheKeyCached(cfg, channels[i], channels[i][model.KeyEntryID])
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		a.pagesExtra().probeNetSig = ""
		for i := range n {
			_ = a.channelProbeCacheKeyCached(cfg, channels[i], channels[i][model.KeyEntryID])
		}
	}
}
