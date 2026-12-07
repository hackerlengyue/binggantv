package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
)

// TestMainContentHeaderDragPattern pins the structural contract behind the Windows
// title-bar fix: MyGo only treats a node as a window drag region when nothing else
// interactive is set on it, and TabStop itself sets flagFocusable, so a TabStop on
// the DragWindow row turns window drags and double clicks into ordinary presses.
// The production header keeps the focus handle on a wrapper and leaves the row
// inside a pure DragWindow handle.
func TestMainContentHeaderDragPattern(t *testing.T) {
	type probe struct {
		pressed    bool
		tookDouble bool
		clicks     int
	}
	build := func(wrapped bool, p *probe, readPressed, readDouble *bool) func(*ui.Context) {
		return func(c *ui.Context) {
			var row ui.Element
			buildRow := func(r ui.Element) {
				row = r
				row.Children(func() {
					ui.Text(c, "标题")
					if ui.Button(c, "操作").Clicked() {
						p.clicks++
					}
				})
			}
			if wrapped {
				ui.Column(c).Fill().Children(func() {
					ui.Box(c).FillWidth().Height(52).Shrink(0).TabStop(false).FocusRing(false).Children(func() {
						buildRow(ui.Row(c).Fill().AlignItems(ui.Center).Padding(0, 12, 0, 16).Gap(8).DragWindow())
					})
					ui.Box(c).Fill().Children(func() { ui.Text(c, "正文") })
				})
			} else {
				buildRow(ui.Row(c).FillWidth().Height(52).Shrink(0).AlignItems(ui.Center).
					Padding(0, 12, 0, 16).Gap(8).TabStop(false).FocusRing(false).DragWindow())
				ui.Box(c).Fill().Children(func() { ui.Text(c, "正文") })
			}
			// Asked only after the input: Pressed() marks the queried element
			// clickable, which would itself disable the drag region.
			if *readPressed {
				p.pressed = row.Pressed()
			}
			if *readDouble {
				// MyGo reports the double click here only when the row swallowed
				// it as an ordinary press; a drag handle leaves it to the window.
				if row.WindowDoubleClicked() {
					p.tookDouble = true
				}
			}
		}
	}
	pressAndRead := func(tt *ui.Tester, p *probe, readPressed *bool, x, y float32) {
		tt.Press(x, y)
		*readPressed = true
		tt.Frame()
		*readPressed = false
		tt.Release(x, y)
		tt.Frame()
	}
	doubleClickAndRead := func(tt *ui.Tester, p *probe, readDouble *bool, x, y float32) {
		// Past the double-click interval, so the earlier press at the same point
		// does not make the first click here the second of a double click.
		tt.Advance(2 * time.Second)
		tt.ClickAt(x, y)
		// The second click's settle frame is the first pass that can see the
		// double click before the frame that built the row forgets it.
		*readDouble = true
		tt.ClickAt(x, y)
		*readDouble = false
		tt.Frame()
	}

	// The wrapper keeps the drag region on blank header space and on the title text,
	// and a double click there reaches the window instead of stopping at the row.
	var wrapped probe
	var readWrapped, readWrappedDouble bool
	wt := ui.NewTester(build(true, &wrapped, &readWrapped, &readWrappedDouble), 400, 120)
	wt.Frame()
	pressAndRead(wt, &wrapped, &readWrapped, 300, 26)
	if wrapped.pressed {
		t.Fatal("wrapper: a press on blank header space pressed the row instead of dragging the window")
	}
	title, ok := wt.Find("标题")
	if !ok {
		t.Fatal("wrapper: title text missing")
	}
	pressAndRead(wt, &wrapped, &readWrapped, title.X+title.W/2, title.Y+title.H/2)
	if wrapped.pressed {
		t.Fatal("wrapper: a press on the title text pressed the row instead of dragging the window")
	}
	doubleClickAndRead(wt, &wrapped, &readWrappedDouble, 300, 26)
	if wrapped.tookDouble {
		t.Fatal("wrapper: a double click on blank header space was swallowed instead of reaching the window")
	}
	wt.Advance(2 * time.Second)
	if err := wt.Click("操作"); err != nil {
		t.Fatalf("wrapper: toolbar button click: %v", err)
	}
	wt.Frame()
	if wrapped.clicks != 1 {
		t.Fatalf("wrapper: toolbar button clicks = %d, want 1", wrapped.clicks)
	}

	// The old shape, TabStop(false) on the DragWindow row itself, is an ordinary
	// pressable control whose double click never reaches the window: this is the
	// regression the wrapper exists to prevent.
	var legacy probe
	var readLegacy, readLegacyDouble bool
	lt := ui.NewTester(build(false, &legacy, &readLegacy, &readLegacyDouble), 400, 120)
	lt.Frame()
	pressAndRead(lt, &legacy, &readLegacy, 300, 26)
	if !legacy.pressed {
		t.Fatal("legacy row: expected the TabStop DragWindow row to take the press like a control")
	}
	doubleClickAndRead(lt, &legacy, &readLegacyDouble, 300, 26)
	if !legacy.tookDouble {
		t.Fatal("legacy row: expected the double click to be swallowed as an ordinary press")
	}
}

// TestMainContentHeaderDragFocusAndToolbarClicks drives the real main view: blank
// header space and the title text focus the header handle (clicks and Focus reach
// it), Tab skips the wrapper, and the toolbar keeps its own clicks and search.
func TestMainContentHeaderDragFocusAndToolbarClicks(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.previewPaused = true

	var headerFocused bool
	view := func(c *ui.Context) {
		a.view(c)
		headerFocused = a.contentHeaderHandle.Focused(c)
	}
	tt := ui.NewTester(view, fallbackWindowWidth, fallbackWindowHeight)
	tt.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	tt.Frame()

	title := a.activeConfig().DisplayTitle()
	// Find the header through its subtitle: the config title also shows in the
	// sidebar, but this count only exists in the content header.
	subtitle := fmt.Sprintf(i18n.T(a.settings.language, "共%d个频道"), a.activeConfig().ChannelCount)
	sub, ok := tt.Find(subtitle)
	if !ok {
		t.Fatalf("main header subtitle %q missing", subtitle)
	}

	// The focusable group around the header subtitle is the wrapper carrying the
	// focus handle; its left edge holds blank padding before the title column.
	var headerBounds ui.Rect
	subCX, subCY := sub.X+sub.W/2, sub.Y+sub.H/2
	for _, info := range tt.AccessAll() {
		b := info.Bounds
		if info.Focusable && b.X <= subCX && subCX <= b.X+b.W && b.Y <= subCY && subCY <= b.Y+b.H {
			headerBounds = b
			break
		}
	}
	if headerBounds.W == 0 || headerBounds.H == 0 {
		t.Fatalf("no focusable header wrapper contains the subtitle %q", subtitle)
	}
	blankX, blankY := headerBounds.X+4, headerBounds.Y+headerBounds.H/2
	titleX, titleY := sub.X+4, sub.Y-8 // the title line sits directly above the subtitle
	tt.ClickAt(blankX, blankY)
	tt.Frame()
	if !headerFocused {
		t.Fatalf("clicking blank header space at (%v, %v) should focus the content header handle", blankX, blankY)
	}

	// A double click there goes to the window drag handle, not to a control, and
	// leaves no toolbar action behind (the quick play window never opens).
	quickOpens := 0
	a.setWindowHooks(windowHooks{openQuick: func() { quickOpens++ }})
	tt.ClickAt(blankX, blankY)
	tt.Frame()
	tt.ClickAt(blankX, blankY)
	tt.Frame()
	if !headerFocused {
		t.Fatal("double clicking blank header space should keep the header focused")
	}
	if quickOpens != 0 || tt.Menu() != nil {
		t.Fatalf("double clicking blank header space ran a toolbar action: quickOpens=%d menu=%q", quickOpens, tt.Menu())
	}

	// Double-clicking the title text itself is still the drag handle's.
	tt.Advance(2 * time.Second)
	tt.ClickAt(titleX, titleY)
	tt.Frame()
	tt.ClickAt(titleX, titleY)
	tt.Frame()
	if !headerFocused {
		t.Fatal("double clicking the header title should keep the header focused")
	}

	// Tab from the header moves on to the first toolbar control; Shift+Tab from
	// that control skips the wrapper (TabStop(false)) instead of returning to it.
	tt.Advance(2 * time.Second)
	tt.ClickAt(blankX, blankY)
	tt.Frame()
	if !headerFocused {
		t.Fatal("blank header click should focus the header handle before Tab")
	}
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if headerFocused || !tt.Focused("快速播放") {
		t.Fatalf("Tab from the header should reach the first toolbar button, headerFocused=%v", headerFocused)
	}
	tt.Key(ui.Shift, ui.KeyTab)
	tt.Frame()
	if headerFocused {
		t.Fatal("Shift+Tab should skip the content header wrapper, not stop at it")
	}

	// The toolbar search keeps its clicks and its two-step Escape.
	tt.Advance(2 * time.Second)
	if err := tt.Click("搜索频道"); err != nil {
		t.Fatalf("focus toolbar search: %v", err)
	}
	tt.Type("12")
	tt.Frame()
	if a.searchQuery != "12" || !tt.Focused("搜索频道") {
		t.Fatalf("toolbar search lost its click or typing: query=%q", a.searchQuery)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.searchQuery != "" || !tt.Focused("搜索频道") {
		t.Fatalf("first Escape should clear the search and keep focus: query=%q", a.searchQuery)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !headerFocused || !tt.Focused(title) {
		t.Fatal("second Escape on an empty search should move focus to the content header")
	}

	// Toolbar buttons keep their clicks.
	tt.Advance(2 * time.Second)
	if err := tt.Click("快速播放"); err != nil {
		t.Fatalf("click toolbar quick play: %v", err)
	}
	tt.Frame()
	if quickOpens != 1 {
		t.Fatalf("toolbar quick play opened %d times, want 1", quickOpens)
	}
	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("open toolbar menu: %v", err)
	}
	if len(tt.Menu()) == 0 {
		t.Fatal("toolbar menu should open from its button")
	}
	tt.CloseMenu()

	// Production drag hit-target check on the real a.view(c) content header:
	// MyGo's pointerDown accepts a DragWindow target ONLY when no other
	// interactive flag (such as flagFocusable from TabStop) is set on it,
	// returning before setting rt.pressed. When a press lands on a broken
	// focusable DragWindow row (HEAD's main.go), rt.pressed captures the pointer
	// and subsequent Move onto the toolbar search box cannot update hover/cursor
	// to ui.CursorText. With the fixed wrapper+pure-DragWindow row, pressing on
	// blank header space or the header title starts a window drag without
	// capturing rt.pressed, so moving onto the search box updates Cursor to
	// ui.CursorText.
	searchBox, ok := tt.Find("搜索频道")
	if !ok {
		t.Fatal("toolbar search box missing")
	}
	quickBtn, ok := tt.Find("快速播放")
	if !ok {
		t.Fatal("toolbar quick play button missing")
	}
	searchX, searchY := searchBox.X+searchBox.W/2, searchBox.Y+searchBox.H/2
	// Negative control: pressing on an ordinary clickable toolbar button captures
	// the pointer (rt.pressed != nil), so moving onto the search box while pressed
	// must NOT switch the cursor to ui.CursorText.
	tt.Move(quickBtn.X+quickBtn.W/2, quickBtn.Y+quickBtn.H/2)
	tt.Press(quickBtn.X+quickBtn.W/2, quickBtn.Y+quickBtn.H/2)
	tt.Move(searchX, searchY)
	if got := tt.Cursor(); got == ui.CursorText {
		t.Fatalf("negative control: pressing a clickable button failed to capture pointer (cursor=%v)", got)
	}
	tt.Release(searchX, searchY)
	tt.Frame()

	for _, pt := range []struct {
		name string
		x, y float32
	}{
		{name: "blank header space", x: blankX, y: blankY},
		{name: "header title text", x: titleX, y: titleY},
	} {
		tt.Advance(2 * time.Second)
		tt.Move(pt.x, pt.y)
		if got := tt.Cursor(); got == ui.CursorText {
			t.Fatalf("%s: cursor before press was already CursorText", pt.name)
		}
		tt.Press(pt.x, pt.y)
		tt.Move(searchX, searchY)
		if got := tt.Cursor(); got != ui.CursorText {
			t.Fatalf("%s: pressing real content-header captured pointer instead of entering MyGo DragWindow path (cursor=%v, want %v)", pt.name, got, ui.CursorText)
		}
		tt.Release(searchX, searchY)
		tt.Frame()
	}
}

// TestMainContentHeaderDragFocusHandles covers the three focus-handle call sites
// that move focus to the content header: empty-search Escape, entering favorites
// batch mode, and entering configs edit mode.
func TestMainContentHeaderDragFocusHandles(t *testing.T) {
	t.Run("favorites batch mode", func(t *testing.T) {
		a := newApp()
		defer a.shutdown()
		a.settings.language = "简体中文"
		a.activeTab = "favorites"
		var headerFocused bool
		tt := ui.NewTester(func(c *ui.Context) {
			a.view(c)
			headerFocused = a.contentHeaderHandle.Focused(c)
		}, fallbackWindowWidth, fallbackWindowHeight)
		tt.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
		tt.Frame()
		if err := tt.Click("批量选择频道"); err != nil {
			t.Fatalf("enter favorites batch mode: %v", err)
		}
		tt.Frame()
		if !a.batchSelectMode || !headerFocused {
			t.Fatalf("batch mode should focus the header: batch=%v headerFocused=%v", a.batchSelectMode, headerFocused)
		}
		tt.Key(0, ui.KeyTab)
		tt.Frame()
		if headerFocused {
			t.Fatal("Tab should skip the header wrapper in favorites batch mode")
		}
	})

	t.Run("configs edit mode", func(t *testing.T) {
		a := newApp()
		defer a.shutdown()
		a.settings.language = "简体中文"
		a.activeTab = "configs"
		var headerFocused bool
		tt := ui.NewTester(func(c *ui.Context) {
			a.view(c)
			headerFocused = a.contentHeaderHandle.Focused(c)
		}, fallbackWindowWidth, fallbackWindowHeight)
		tt.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
		tt.Frame()
		if err := tt.Click("编辑"); err != nil {
			t.Fatalf("enter configs edit mode: %v", err)
		}
		tt.Frame()
		if !a.configsEditMode || !headerFocused {
			t.Fatalf("edit mode should focus the header: edit=%v headerFocused=%v", a.configsEditMode, headerFocused)
		}
		tt.Key(0, ui.KeyTab)
		tt.Frame()
		if headerFocused {
			t.Fatal("Tab should skip the header wrapper in configs edit mode")
		}
	})
}

// TestWindowsTraditionalChineseThemeFontSelection covers the font decision on
// Windows, including follow-system locales, and the unchanged behavior elsewhere.
func TestWindowsTraditionalChineseThemeFontSelection(t *testing.T) {
	if got := kankanLobeTheme.Theme(false).Font; got != "" {
		t.Fatalf("default light theme font = %q, want the system font", got)
	}
	if got := kankanLobeTheme.Theme(true).Font; got != "" {
		t.Fatalf("default dark theme font = %q, want the system font", got)
	}
	for _, dark := range []bool{false, true} {
		if got := kankanLobeThemeWinZhHant.Theme(dark).Font; got != kankanWindowsTraditionalChineseFont {
			t.Fatalf("Windows Traditional Chinese dark=%v font = %q, want %q", dark, got, kankanWindowsTraditionalChineseFont)
		}
		if kankanLobeThemeWinZhHant.Theme(dark) == kankanLobeTheme.Theme(dark) {
			t.Fatalf("Windows Traditional Chinese dark=%v reuses the default *ui.Theme", dark)
		}
	}

	fontCases := []struct {
		name    string
		goos    string
		setting string
		locale  string
		want    bool
	}{
		{"windows explicit zh-Hant", "windows", "繁體中文", "en", true},
		{"windows explicit zh-HK", "windows", "繁體中文（香港）", "", true},
		{"windows explicit cantonese", "windows", "粵語", "", true},
		{"windows explicit simplified", "windows", "简体中文", "zh-Hant", false},
		{"windows explicit English", "windows", "English", "zh-Hant", false},
		{"windows explicit Japanese", "windows", "日本語", "zh-Hant", false},
		{"windows explicit Arabic", "windows", "العربية", "zh-Hant", false},
		{"windows follow zh-Hant", "windows", "跟随系统", "zh-Hant", true},
		{"windows follow zh-HK", "windows", "跟随系统", "zh-HK", true},
		{"windows empty setting zh-Hant", "windows", "", "zh-Hant", true},
		{"windows follow empty locale", "windows", "跟随系统", "", false},
		{"windows follow simplified", "windows", "跟随系统", "zh-Hans", false},
		{"windows follow English", "windows", "跟随系统", "en", false},
		{"windows follow Japanese", "windows", "跟随系统", "ja", false},
		{"windows follow Arabic", "windows", "跟随系统", "ar", false},
		{"darwin zh-Hant", "darwin", "繁體中文", "zh-Hant", false},
		{"linux zh-HK", "linux", "繁體中文（香港）", "zh-HK", false},
	}
	for _, tc := range fontCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldUseWindowsTraditionalChineseFont(tc.goos, tc.setting, tc.locale); got != tc.want {
				t.Fatalf("shouldUseWindowsTraditionalChineseFont(%q, %q, %q) = %v, want %v",
					tc.goos, tc.setting, tc.locale, got, tc.want)
			}
		})
	}

	selectCases := []struct {
		name        string
		goos        string
		currentDark bool
		forceDark   bool
		appearance  string
		setting     string
		locale      string
		want        *theme.Config
		wantDark    bool
	}{
		{"windows zh-Hant light", "windows", false, false, "", "繁體中文", "", kankanLobeThemeWinZhHant, false},
		{"windows zh-Hant dark appearance", "windows", false, false, "深色", "繁體中文", "", kankanLobeThemeWinZhHant, true},
		{"windows zh-Hant force dark wins", "windows", false, true, "浅色", "繁體中文", "", kankanLobeThemeWinZhHant, true},
		{"windows zh-Hant explicit light", "windows", true, false, "浅色", "繁體中文", "", kankanLobeThemeWinZhHant, false},
		{"windows zh-Hant current dark", "windows", true, false, "", "繁體中文", "", kankanLobeThemeWinZhHant, true},
		{"windows simplified keeps default", "windows", false, false, "", "简体中文", "zh-Hant", kankanLobeTheme, false},
		{"windows switched to English", "windows", false, false, "", "English", "", kankanLobeTheme, false},
		{"windows switched back to simplified", "windows", false, false, "", "简体中文", "", kankanLobeTheme, false},
		{"darwin zh-Hant keeps default", "darwin", false, false, "", "繁體中文", "zh-Hant", kankanLobeTheme, false},
		{"linux follow zh-Hant keeps default", "linux", false, false, "", "跟随系统", "zh-Hant", kankanLobeTheme, false},
	}
	for _, tc := range selectCases {
		t.Run(tc.name, func(t *testing.T) {
			got := selectKankanLobeTheme(tc.goos, tc.currentDark, tc.forceDark, tc.appearance, tc.setting, tc.locale)
			if want := tc.want.Theme(tc.wantDark); got != want {
				t.Fatalf("selectKankanLobeTheme(%q, %q) picked the wrong *ui.Theme", tc.goos, tc.setting)
			}
			if got.Dark != tc.wantDark {
				t.Fatalf("selectKankanLobeTheme(%q, %q) dark = %v, want %v", tc.goos, tc.setting, got.Dark, tc.wantDark)
			}
		})
	}
}

// TestWindowsTraditionalChineseThemeTokens keeps theme.TokensOf working by
// *ui.Theme pointer identity for both long-lived Configs and both appearances.
func TestWindowsTraditionalChineseThemeTokens(t *testing.T) {
	probe := func(th *ui.Theme) *theme.Tokens {
		var got *theme.Tokens
		tt := ui.NewTester(func(c *ui.Context) {
			c.SetTheme(th)
			got = theme.TokensOf(c)
		}, 200, 100)
		tt.Frame()
		return got
	}
	for name, cfg := range map[string]*theme.Config{
		"default":             kankanLobeTheme,
		"windows traditional": kankanLobeThemeWinZhHant,
	} {
		for _, dark := range []bool{false, true} {
			got := probe(cfg.Theme(dark))
			if got == nil {
				t.Fatalf("%s dark=%v: theme.TokensOf returned nil", name, dark)
			}
			want := cfg.Tokens(dark)
			if *got != *want {
				t.Fatalf("%s dark=%v: theme.TokensOf did not resolve the Config's tokens", name, dark)
			}
			if got.Dark != dark {
				t.Fatalf("%s dark=%v: token Dark = %v", name, dark, got.Dark)
			}
		}
	}
}
