package main

import (
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
)

func wave30LaneAHoldShortcut(view *ui.Tester, mods ui.Modifiers, key ui.Key, check func(repeats int)) {
	// Tester.Key sends the fresh keydown with modifiers. Tester.KeyDown has no modifier argument.
	view.Key(mods, key)
	check(0)
	for repeats := 1; repeats <= 3; repeats++ {
		view.KeyRepeat(mods, key)
		check(repeats)
	}
	view.KeyUp(key)
}

func TestWave30LaneABrowserTabShortcutRepeat(t *testing.T) {
	t.Run("close active tab", func(t *testing.T) {
		a, st, first := wave20LaneBBrowser(t)
		second := a.browserNewTab(st)
		third := a.browserNewTab(st)
		var windowCloses int
		a.setWindowHooks(windowHooks{closeBrowser: func() { windowCloses++ }})
		view := ui.NewTester(a.browserWindowView, 1080, 720)
		if len(st.tabs) != 3 || st.activeTab() != third {
			t.Fatal("expected three tabs with the last tab active")
		}

		want := []*browserTab{first, second}
		wave30LaneAHoldShortcut(view, ui.Cmd, ui.KeyW, func(repeats int) {
			if !slices.Equal(st.tabs, want) || st.activeTab() != second || windowCloses != 0 {
				t.Errorf("Cmd+W after %d repeats: tabs = %d, active = %p, window closes = %d, want 2 original tabs, active %p, and 0 closes",
					repeats, len(st.tabs), st.activeTab(), windowCloses, second)
			}
		})
	})

	t.Run("open tab", func(t *testing.T) {
		a, st, first := wave20LaneBBrowser(t)
		view := ui.NewTester(a.browserWindowView, 1080, 720)
		var opened *browserTab
		wave30LaneAHoldShortcut(view, ui.Cmd, ui.KeyT, func(repeats int) {
			if repeats == 0 {
				opened = st.activeTab()
			}
			if len(st.tabs) != 2 || opened == first || st.tabs[0] != first || st.tabs[1] != opened || st.activeTab() != opened {
				t.Fatalf("Cmd+T after %d repeats: expected the original tab and one new active tab, got %d tabs", repeats, len(st.tabs))
			}
		})
	})
}

func TestWave30LaneABrowserBookmarkShortcutRepeat(t *testing.T) {
	a := newTestAppWithStore(t)
	st := a.browserState()
	t.Cleanup(a.closeBrowserRuntime)
	tab := a.browserEnsureTab(st)
	tab.url = "https://example.test/watch"
	tab.addressInput = tab.url
	view := ui.NewTester(a.browserWindowView, 1080, 720)
	check := func(want int, repeats int) {
		t.Helper()
		bookmarks, err := a.store.ListBrowserBookmarks()
		if err != nil {
			t.Fatal(err)
		}
		if len(bookmarks) != want || (want == 1 && bookmarks[0].URL != tab.url) || a.browserIsBookmarked(st, tab.url) != (want == 1) {
			t.Fatalf("Cmd+D after %d repeats: bookmarks = %+v, want %d matching %s in SQLite and the Browser", repeats, bookmarks, want, tab.url)
		}
	}
	check(0, 0)
	wave30LaneAHoldShortcut(view, ui.Cmd, ui.KeyD, func(repeats int) { check(1, repeats) })
	wave30LaneAHoldShortcut(view, ui.Cmd, ui.KeyD, func(repeats int) { check(0, repeats) })
}

func TestWave30LaneABrowserSnifferShortcutRepeat(t *testing.T) {
	a, st, _ := wave20LaneBBrowser(t)
	view := ui.NewTester(a.browserWindowView, 1080, 720)
	for _, want := range []bool{true, false} {
		wave30LaneAHoldShortcut(view, ui.Cmd|ui.Shift, ui.KeyS, func(repeats int) {
			if st.showSniffer != want || st.snifferDrawerOpen.Load() != want {
				t.Fatalf("Cmd+Shift+S after %d repeats: sniffer open = %t, worker flag = %t, want both %t", repeats, st.showSniffer, st.snifferDrawerOpen.Load(), want)
			}
		})
	}
}

func TestWave30LaneABrowserReloadShortcutRepeat(t *testing.T) {
	for _, tc := range []struct {
		name string
		mods ui.Modifiers
		key  ui.Key
	}{
		{name: "Cmd+R", mods: ui.Cmd, key: ui.KeyR},
		{name: "F5", key: ui.KeyF5},
		{name: "Cmd+Shift+R", mods: ui.Cmd | ui.Shift, key: ui.KeyR},
		{name: "Shift+F5", mods: ui.Shift, key: ui.KeyF5},
		{name: "Ctrl+F5", mods: ui.Ctrl, key: ui.KeyF5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, tab := wave20LaneBBrowser(t)
			view := ui.NewTester(a.browserWindowView, 1080, 720)
			wantGen := tab.navGen + 1
			wave30LaneAHoldShortcut(view, tc.mods, tc.key, func(repeats int) {
				if tab.navGen != wantGen {
					t.Fatalf("after %d repeats: navigation generation = %d, want %d after one reload", repeats, tab.navGen, wantGen)
				}
			})
		})
	}
}

func TestWave30LaneASettingsASRSheetEscapeRepeat(t *testing.T) {
	t.Setenv("KANKAN_ASR_MODEL_DIR", t.TempDir())
	a := &app{
		settings:             defaultUISettings(),
		settingsCategoryID:   "language",
		settingsSubSheet:     "asr",
		asrDeleteConfirmOpen: true,
		asrDeleteConfirmName: "Example ASR model",
		asrDownloadMsg:       "ASR model status",
	}
	view := ui.NewTester(a.settingsWindowView, 940, 760)
	if _, visible := view.AccessByRole(ui.RoleButton, a.locText("确认删除")); !visible {
		t.Fatal("expected the ASR delete confirmation above the ASR sheet")
	}
	checkSheetOpen := func(step string) {
		t.Helper()
		_, visible := view.AccessByRole(ui.RoleButton, a.locText("完成"))
		if a.asrDeleteConfirmOpen || a.settingsSubSheet != "asr" || a.asrDownloadMsg != "ASR model status" || !visible {
			t.Fatalf("%s: confirmation open = %t, sheet = %q, status = %q, Done visible = %t, want only the ASR sheet open with its status",
				step, a.asrDeleteConfirmOpen, a.settingsSubSheet, a.asrDownloadMsg, visible)
		}
	}

	view.KeyDown(ui.KeyEscape)
	checkSheetOpen("fresh Escape cancels the confirmation")
	for range 3 {
		view.KeyRepeat(0, ui.KeyEscape)
		view.Frame()
		checkSheetOpen("held Escape after confirmation")
	}
	view.KeyUp(ui.KeyEscape)

	view.KeyDown(ui.KeyEscape)
	view.KeyUp(ui.KeyEscape)
	if _, visible := view.AccessByRole(ui.RoleButton, a.locText("完成")); a.settingsSubSheet != "" || a.asrDownloadMsg != "" || visible {
		t.Fatalf("fresh Escape: sheet = %q, status = %q, Done visible = %t, want the ASR sheet and its state cleared",
			a.settingsSubSheet, a.asrDownloadMsg, visible)
	}
}

func TestWave30LaneAMainSidebarShortcutRepeat(t *testing.T) {
	for _, tc := range []struct {
		name string
		mods ui.Modifiers
		key  ui.Key
	}{
		{name: "Cmd+Backslash", mods: ui.Cmd, key: ui.KeyBackslash},
		{name: "Cmd+Alt+S", mods: ui.Cmd | ui.Alt, key: ui.KeyS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{settings: defaultUISettings()}
			t.Cleanup(func() { pagesExtraByApp.Delete(a) })
			view := ui.NewTester(a.view, 1100, 700)
			for _, want := range []bool{true, false} {
				wave30LaneAHoldShortcut(view, tc.mods, tc.key, func(repeats int) {
					if a.collapsed != want {
						t.Fatalf("after %d repeats: sidebar collapsed = %t, want %t", repeats, a.collapsed, want)
					}
				})
			}
		})
	}
}
