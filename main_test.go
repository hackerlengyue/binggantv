package main

import (
	"slices"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/source"
	"kankan/internal/store"
)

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

func TestDesktopLayoutNavigationAndSidebar(t *testing.T) {
	a := newApp()
	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)

	if !tt.HasText("频道列表") || !tt.HasText("示例项目 1") {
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
	if a.activeTab != "favorites" || !tt.HasText("收藏列表") {
		t.Fatalf("expected favorites list active, tab=%q texts=%q", a.activeTab, tt.Texts())
	}

	var synced []bool
	a.onCollapsedChange = func(collapsed bool) {
		synced = append(synced, collapsed)
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("click settings tab: %v", err)
	}
	if err := tt.Click("切换左侧菜单显示"); err != nil {
		t.Fatalf("toggle settings switch: %v", err)
	}
	if !a.collapsed || len(synced) != 1 || !synced[0] {
		t.Fatalf("expected collapsed=true and synced=[true], got collapsed=%v synced=%v", a.collapsed, synced)
	}
	if err := tt.Click("展开侧边栏"); err != nil {
		t.Fatalf("expand sidebar: %v", err)
	}
	if a.collapsed {
		t.Fatal("expected sidebar expanded again")
	}
}

func TestShortcutSearchFilterAndExtraFrames(t *testing.T) {
	a := newApp()
	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)

	// Toggle sidebar via Cmd+\ (Ctrl+\ on Windows/Linux) and exercise extra frames
	// while sidebar elements disappear and return.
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

	// Inactive/active window transition should rebuild cleanly.
	tt.SetWindowActive(false)
	tt.Frame()
	tt.SetWindowActive(true)
	tt.Frame()

	// Filter via dropdown.
	if err := tt.Click("筛选分类"); err != nil {
		t.Fatalf("open filter dropdown: %v", err)
	}
	if err := tt.Click("分类一"); err != nil {
		t.Fatalf("select filter option: %v", err)
	}
	texts := tt.Texts()
	if a.selectedFilter != "分类一" || !slices.Contains(texts, "示例项目 1") || slices.Contains(texts, "示例项目 2") {
		t.Fatalf("expected filter 分类一 to keep item 1 and hide item 2, filter=%q texts=%q", a.selectedFilter, texts)
	}

	// Reset filter to all and verify search typing.
	if err := tt.Click("筛选分类"); err != nil {
		t.Fatalf("reopen filter dropdown: %v", err)
	}
	if err := tt.Click("全部频道"); err != nil {
		t.Fatalf("reset filter: %v", err)
	}
	if err := tt.Click("搜索"); err != nil {
		t.Fatalf("focus search field: %v", err)
	}
	tt.Type("12")
	tt.Frame()
	if !tt.HasText("示例项目 12") || tt.HasText("示例项目 3") {
		t.Fatalf("expected search '12' to match only item 12, texts=%q", tt.Texts())
	}
}

func TestCrossPlatformTitleBarGeometry(t *testing.T) {
	// macOS: traffic lights occupy Left; sidebar toggle should share bar.Height/2 centerline
	// and never collide with traffic lights even at the slender sidebar width.
	aMac := newApp()
	ttMac := ui.NewTester(aMac.view, 1080, 680)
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

	// Windows: caption buttons occupy Right=138 DIP; toolbar controls must stay left of 1080-138.
	aWin := newApp()
	ttWin := ui.NewTester(aWin.view, 1080, 680)
	ttWin.SetTitleBar(ui.TitleBar{Height: 48, Right: 138, Bottom: 48})
	ttWin.Frame()

	searchRect, ok := ttWin.Find("搜索")
	if !ok {
		t.Fatal("expected search field on Windows")
	}
	if searchRect.X+searchRect.W > 1080-138 {
		t.Fatalf("Windows search field overlaps caption buttons: right edge %.1f > %d", searchRect.X+searchRect.W, 1080-138)
	}
}

func TestStoreBackedConfigsModalsAndMergeUI(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	a := newAppWithStore(st)
	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)

	// Fresh empty DB shows onboarding empty state.
	if !tt.HasText("还没有直播源配置") {
		t.Fatalf("expected empty-state onboarding, texts=%q", tt.Texts())
	}

	// Add two local configs into the store and verify merge modal flow.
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
	tt.Frame()

	if !tt.HasText("CCTV-1") {
		t.Fatalf("expected CCTV-1 from real store config, texts=%q", tt.Texts())
	}

	// Open configs page and test merge creation.
	if err := tt.Click("配置"); err != nil {
		t.Fatalf("switch to configs tab: %v", err)
	}
	if !tt.HasText("配置管理") || !tt.HasText("源 A") || !tt.HasText("源 B") {
		t.Fatalf("expected configs listed on configs page, texts=%q", tt.Texts())
	}

	merged, err := source.NewMergeConfig("聚合测试", []string{c1.ID, c2.ID}, a.configs)
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}
	if err := a.saveAndActivateConfig(merged, true); err != nil {
		t.Fatalf("save merged: %v", err)
	}
	if err := tt.Click("频道"); err != nil {
		t.Fatalf("switch back to home tab: %v", err)
	}
	if !tt.HasText("2 线路") || !tt.HasText("CCTV-2") {
		t.Fatalf("expected merged alternate route badge and CCTV-2, texts=%q", tt.Texts())
	}

	// Verify blank config + single channel persistence round-trip.
	blank := source.NewBlankConfig("手工源", nil)
	if err := source.AddSingleChannel(blank, model.Channel{
		model.KeyName:       "测试台",
		model.KeyURL:        "rtsp://192.168.1.5/live/1",
		model.KeyGroupTitle: "局域网",
	}); err != nil {
		t.Fatalf("AddSingleChannel: %v", err)
	}
	if err := a.saveAndActivateConfig(blank, true); err != nil {
		t.Fatalf("save blank: %v", err)
	}
	tt.Frame()
	if !tt.HasText("测试台") || !tt.HasText("局域网") {
		t.Fatalf("expected single channel rendered, texts=%q", tt.Texts())
	}

	// Open and close LAN upload modal cleanly.
	a.openLANUploadModal()
	tt.Frame()
	if a.lanServer == nil || a.lanURL == "" {
		t.Fatalf("expected LAN upload server started, url=%q err=%q", a.lanURL, a.lanError)
	}
	if err := tt.Click("停止并关闭"); err != nil {
		t.Fatalf("close LAN modal: %v", err)
	}
	if a.lanServer != nil || a.lanModalOpen {
		t.Fatal("expected LAN server stopped and modal closed")
	}
}
