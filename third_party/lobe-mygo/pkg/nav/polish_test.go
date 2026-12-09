package nav

import (
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestTabsDisabledCursorSingleDimTruncationAndTabPanelRole(t *testing.T) {
	t.Run("disabled cursor, single-dim, and RoleTabPanel", func(t *testing.T) {
		tk := theme.Light()
		sel := ui.NewSignal(0)
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Box().Style(s.Padding(16)).Children(func() {
				Tabs(sel, TabsProps{
					Items: []TabItem{
						{Label: "General"},
						{Label: "Locked", Disabled: true},
					},
				}, func(i int) {
					ui.Text("Panel body")
				})
			})
		}, 400, 200)

		if _, ok := tt.AccessByRole(ui.RoleTabPanel, ""); !ok {
			t.Error("Tabs body does not expose ui.RoleTabPanel")
		}
		locked, ok := tt.AccessByRole(ui.RoleTab, "Locked")
		if !ok {
			t.Fatal("no Locked tab")
		}
		tt.MoveTo(ui.Point{X: locked.Bounds.X + locked.Bounds.W/2, Y: locked.Bounds.Y + locked.Bounds.H/2})
		if got := tt.Cursor(); got != s.CursorNotAllowed {
			t.Errorf("disabled tab cursor = %v, want CursorNotAllowed", got)
		}
		// Disabled tab uses DimDisabled(false) + TextDisabled (0.25 alpha over BgLayout),
		// not double-dimmed to 0.125 alpha.
		want := testkit.Over(tk.BgLayout, tk.TextDisabled)
		got := testkit.Ink(tt, 400, locked.Bounds, tk.BgLayout)
		if !testkit.Near(got, want) {
			t.Errorf("disabled tab ink = %+v, want single-dimmed TextDisabled over BgLayout %+v", got, want)
		}
	})

	t.Run("truncation tooltip on constrained tab", func(t *testing.T) {
		sel := ui.NewSignal(0)
		long := "A very long tab label that truncates"
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Box().Style(s.Padding(16), s.Width(100)).Children(func() {
				Tabs(sel, TabsProps{
					Vertical: true,
					Items:    []TabItem{{Label: long}},
				}, nil)
			})
		}, 300, 140)
		tab, ok := tt.AccessByRole(ui.RoleTab, long)
		if !ok {
			t.Fatal("no tab")
		}
		tt.MoveTo(ui.Point{X: tab.Bounds.X + tab.Bounds.W/2, Y: tab.Bounds.Y + tab.Bounds.H/2})
		tt.Advance(time.Second)
		tt.Frame()
		if n := strings.Count(strings.Join(tt.Texts(), "\n"), long); n != 2 {
			t.Errorf("truncated tab text count = %d, want 2 (label + tip): %q", n, tt.Texts())
		}
	})
}

func TestBurgerExpandedRoleAndFullscreenModalTrapsFocusAndShortcuts(t *testing.T) {
	open := ui.NewSignal(false)
	bgShortcutFired := false
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Shortcut(0, ui.KeyK, func() { bgShortcutFired = true })
		ui.Column().Children(func() {
			ui.Row().Style(s.Height(64), s.Padding(0, 12), s.Align(s.Center), s.Justify(s.End)).Children(func() {
				Burger(open, BurgerProps{Items: burgerItems, Fullscreen: true})
			})
			ui.ButtonBase().Label("Background Action").Style(s.Width(120), s.Height(32))
		})
	}, 400, 500)
	settleBurger(tt)

	toggle, ok := tt.AccessByRole(ui.RoleButton, "Open menu")
	if !ok {
		t.Fatal("no Open menu toggle")
	}
	if toggle.Expanded {
		t.Error("toggle Expanded = true while closed")
	}

	// Open fullscreen burger via click on toggle.
	tt.ClickAt(ui.Point{X: toggle.Bounds.X + toggle.Bounds.W/2, Y: toggle.Bounds.Y + toggle.Bounds.H/2})
	settleBurger(tt)
	if !open.Peek() {
		t.Fatal("burger did not open")
	}
	if _, ok := tt.AccessByRole(ui.RoleDialog, ""); !ok {
		t.Error("fullscreen burger does not expose RoleDialog")
	}
	// Background shortcut must be blocked while modal dialog is open.
	tt.Key(0, ui.KeyK)
	if bgShortcutFired {
		t.Error("background shortcut fired while fullscreen Burger modal was open")
	}
	// Tab must stay inside the fullscreen modal dialog and never reach Background Action.
	for range 8 {
		tt.Key(0, ui.KeyTab)
		if tt.Focused("Background Action") {
			t.Fatal("Tab escaped fullscreen Burger modal to Background Action")
		}
	}
	// Escape closes the modal and restores focus to toggle.
	tt.Key(0, ui.KeyEscape)
	settleBurger(tt)
	if open.Peek() {
		t.Error("Escape did not close fullscreen Burger")
	}
	toggle, ok = tt.AccessByRole(ui.RoleButton, "Open menu")
	if !ok || toggle.Expanded {
		t.Errorf("after close: toggle ok=%v expanded=%v, want ok=true expanded=false", ok, toggle.Expanded)
	}

	// Non-fullscreen burger exposes RoleNavigation and Expanded=true when open.
	openNav := ui.NewSignal(true)
	ttNav := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Height(64), s.Padding(0, 12), s.Align(s.Center), s.Justify(s.End)).Children(func() {
			Burger(openNav, BurgerProps{Items: burgerItems})
		})
	}, 400, 500)
	settleBurger(ttNav)
	if toggleNav, ok := ttNav.AccessByRole(ui.RoleButton, "Close menu"); !ok || !toggleNav.Expanded {
		t.Errorf("non-fullscreen open toggle ok=%v expanded=%v, want ok=true expanded=true", ok, toggleNav.Expanded)
	}
	if _, ok := ttNav.AccessByRole(ui.RoleNavigation, ""); !ok {
		t.Error("non-fullscreen burger does not expose RoleNavigation")
	}
}

func TestNavLocaleSwitchUpdatesInPlaceWithoutRemount(t *testing.T) {
	mounts := 0
	open := ui.NewSignal(false)
	page := ui.NewSignal(5)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		mounts++
		ui.Column().Style(s.Gap(8), s.Padding(12)).Children(func() {
			Breadcrumb(BreadcrumbProps{Items: []BreadcrumbItem{{Title: "Home"}, {Title: "Docs"}}})
			Burger(open, BurgerProps{Items: burgerItems})
			Pagination(page, PaginationProps{Total: 200, PageSize: 10})
		})
	}, 600, 240)
	tt.Frame()

	tt.SetLocale("zh-Hans")
	tt.Frame()
	if mounts != 1 {
		t.Errorf("mounts = %d after SetLocale, want 1 (no full-view remount)", mounts)
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "打开菜单"); !ok {
		t.Error("Burger toggle did not update to 打开菜单")
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "上一页"); !ok {
		t.Error("Pagination previous button did not update to 上一页")
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "下一页"); !ok {
		t.Error("Pagination next button did not update to 下一页")
	}
}
