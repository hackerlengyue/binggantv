package main

import (
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func TestQuickPlayMenuAndRemappedChordInBrowser(t *testing.T) {
	for _, goos := range []string{"darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			a, st, tab := wave20LaneBBrowser(t)
			host := &mygo.Window{}
			mainWin := &mygo.Window{}
			st.hostWin = host
			tab.stopped = true

			origFocused := focusedWindowProvider
			focused := host
			focusedWindowProvider = func() *mygo.Window { return focused }
			t.Cleanup(func() { focusedWindowProvider = origFocused })

			origSurface := browserSurfaceFocus
			surfaceFocusCalls := 0
			browserSurfaceFocus = func(win *mygo.Window) {
				if win != host {
					t.Fatalf("browserSurfaceFocus targeted %v, want browser host", win)
				}
				surfaceFocusCalls++
			}
			t.Cleanup(func() { browserSurfaceFocus = origSurface })

			origOpener := quickPlayWindowOpener
			menuQuickPlayOpens := 0
			quickPlayWindowOpener = func(*windowManager) { menuQuickPlayOpens++ }
			t.Cleanup(func() { quickPlayWindowOpener = origOpener })

			hookQuickPlayOpens := 0
			a.setWindowHooks(windowHooks{
				openQuick: func() { hookQuickPlayOpens++ },
			})

			m := &windowManager{app: a, mainWin: mainWin, browserWin: host}
			view := newUITester(t, a.browserWindowView, 1080, 720)
			view.Frame()

			browserMenuItems := func() []*mygo.MenuItem {
				if goos == "darwin" {
					return m.buildApplicationMenuItems("English", goos)
				}
				return m.buildBrowserWindowMenuItems("English", goos)
			}

			// 1. Default binding (Cmd+L): clicking File -> Open Playback URL opens Quick Play,
			// NOT the browser address bar; CmdOrCtrl+L belongs to the address-bar item.
			items := browserMenuItems()
			openItem := findAppMenuItemByID(items, "open-quick-play")
			addrItem := findAppMenuItemByID(items, "focus-browser-address")
			if openItem == nil || openItem.Click == nil {
				t.Fatalf("missing open-quick-play menu item: %+v", openItem)
			}
			if openItem.Accelerator != "" {
				t.Fatalf("default open-quick-play accel in browser = %q, want empty so CmdOrCtrl+L stays on address bar", openItem.Accelerator)
			}
			if addrItem == nil || addrItem.Accelerator != "CmdOrCtrl+L" || addrItem.Click == nil {
				t.Fatalf("focus-browser-address item = %+v, want CmdOrCtrl+L", addrItem)
			}

			openItem.Click(openItem, host)
			view.Frame()
			if menuQuickPlayOpens != 1 {
				t.Fatalf("clicking File -> Open Playback URL opened Quick Play %d times, want 1", menuQuickPlayOpens)
			}
			if surfaceFocusCalls != 0 || view.Focused("Address bar") {
				t.Fatalf("clicking File -> Open Playback URL focused address bar (surfaceCalls=%d focused=%v)", surfaceFocusCalls, view.Focused("Address bar"))
			}

			// 2. Remapping Quick Play to a custom chord keeps that chord on open-quick-play
			// in the browser and routes both menu accelerator and browser Go UI keypress to Quick Play.
			custom := ShortcutBinding{Mods: ui.Cmd | ui.Shift, Key: ui.KeyL}
			if err := a.shortcutReg().SetBinding("main.open_quick_play", custom); err != nil {
				t.Fatalf("SetBinding custom quick play: %v", err)
			}
			items = browserMenuItems()
			openItem = findAppMenuItemByID(items, "open-quick-play")
			addrItem = findAppMenuItemByID(items, "focus-browser-address")
			if openItem == nil || openItem.Accelerator != "CmdOrCtrl+Shift+L" {
				t.Fatalf("remapped open-quick-play accel in browser = %q, want CmdOrCtrl+Shift+L", openItem.Accelerator)
			}
			if addrItem == nil || addrItem.Accelerator != "CmdOrCtrl+L" {
				t.Fatalf("focus-browser-address accel after remap = %+v, want CmdOrCtrl+L", addrItem)
			}

			// Trigger via native menu accelerator (WebView focus path).
			openItem.Click(openItem, host)
			view.Frame()
			if menuQuickPlayOpens != 2 {
				t.Fatalf("remapped Quick Play menu accel opened Quick Play %d times, want 2", menuQuickPlayOpens)
			}
			if surfaceFocusCalls != 0 || view.Focused("Address bar") {
				t.Fatalf("remapped Quick Play menu accel focused address bar (surfaceCalls=%d focused=%v)", surfaceFocusCalls, view.Focused("Address bar"))
			}

			// Trigger via Go UI keyboard shortcut in browser window.
			view.Key(custom.Mods, custom.Key)
			if hookQuickPlayOpens != 1 {
				t.Fatalf("remapped Quick Play chord in browser view opened Quick Play %d times, want 1", hookQuickPlayOpens)
			}
			if surfaceFocusCalls != 0 || view.Focused("Address bar") {
				t.Fatalf("remapped Quick Play chord in browser view focused address bar (surfaceCalls=%d focused=%v)", surfaceFocusCalls, view.Focused("Address bar"))
			}

			// 3. Default Cmd+L / Ctrl+L still focuses and selects the browser address bar
			// (both via menu item for WebView focus and via Go UI shortcut) without opening Quick Play.
			addrItem.Click(addrItem, host)
			view.Frame()
			if surfaceFocusCalls != 1 || !view.Focused("Address bar") {
				t.Fatalf("menu CmdOrCtrl+L did not focus address bar (surfaceCalls=%d focused=%v)", surfaceFocusCalls, view.Focused("Address bar"))
			}
			if menuQuickPlayOpens != 2 || hookQuickPlayOpens != 1 {
				t.Fatalf("menu CmdOrCtrl+L unexpectedly opened Quick Play (menu=%d hook=%d)", menuQuickPlayOpens, hookQuickPlayOpens)
			}

			// Clear focus and verify Go UI Cmd+L also focuses address bar without opening Quick Play.
			st.addressFocus = ""
			view.Key(0, ui.KeyEscape)
			view.Key(ui.Cmd, ui.KeyL)
			if surfaceFocusCalls != 2 || !view.Focused("Address bar") {
				t.Fatalf("Go UI Cmd+L did not focus address bar (surfaceCalls=%d focused=%v)", surfaceFocusCalls, view.Focused("Address bar"))
			}
			if menuQuickPlayOpens != 2 || hookQuickPlayOpens != 1 {
				t.Fatalf("Go UI Cmd+L unexpectedly opened Quick Play (menu=%d hook=%d)", menuQuickPlayOpens, hookQuickPlayOpens)
			}

			// 4. Outside the browser window, default Cmd+L returns to open-quick-play
			// and the browser-only address bar item is omitted.
			if err := a.shortcutReg().SetBinding("main.open_quick_play", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyL}); err != nil {
				t.Fatalf("reset quick play binding: %v", err)
			}
			focused = mainWin
			appItems := m.buildApplicationMenuItems("English", goos)
			if got := findAppMenuItemByID(appItems, "open-quick-play").Accelerator; got != "CmdOrCtrl+L" {
				t.Fatalf("non-browser open-quick-play accel = %q, want CmdOrCtrl+L", got)
			}
			if got := findAppMenuItemByID(appItems, "focus-browser-address"); got != nil {
				t.Fatalf("non-browser menu unexpectedly included focus-browser-address: %+v", got)
			}
		})
	}
}

func TestMenuBarHasNoCollidingAcceleratorsOnRemap(t *testing.T) {
	// Walk every visible item across ALL menus in traversal order, mirroring
	// Windows' dispatch map (mygo/internal/windows/menu.go:175) where a later
	// duplicate overwrites an earlier item.
	collectMenuDispatch := func(t *testing.T, menu *mygo.Menu, goos string) (map[string]*mygo.MenuItem, []*mygo.MenuItem) {
		t.Helper()
		dispatch := make(map[string]*mygo.MenuItem)
		var all []*mygo.MenuItem
		var walk func([]*mygo.MenuItem)
		walk = func(items []*mygo.MenuItem) {
			for _, item := range items {
				if item == nil || item.Hidden {
					continue
				}
				all = append(all, item)
				if item.Accelerator != "" {
					key := canonicalMenuAccelerator(item.Accelerator, goos)
					if key == "" {
						t.Fatalf("unparseable accelerator %q on item id=%q role=%q label=%q", item.Accelerator, item.ID, item.Role, item.Label)
					}
					if prev, dup := dispatch[key]; dup {
						t.Fatalf("duplicate menu accelerator %q (%s): %q (id=%q role=%q) collides with %q (id=%q role=%q)",
							key, goos, prev.Label, prev.ID, prev.Role, item.Label, item.ID, item.Role)
					}
					dispatch[key] = item
				}
				walk(item.Submenu)
			}
		}
		walk(menu.Items())
		return dispatch, all
	}

	findByRole := func(items []*mygo.MenuItem, role mygo.MenuRole) *mygo.MenuItem {
		for _, item := range items {
			if item.Role == role {
				return item
			}
		}
		return nil
	}

	t.Run("Windows Quick Play Ctrl+Y does not lose to Edit Redo", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			binding ShortcutBinding
		}{
			{"Cmd+Y", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyY}},
			{"Ctrl+Y", ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyY}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, st, tab := wave20LaneBBrowser(t)
				host := &mygo.Window{}
				mainWin := &mygo.Window{}
				st.hostWin = host
				tab.stopped = true

				origOpener := quickPlayWindowOpener
				quickPlayOpens := 0
				quickPlayWindowOpener = func(*windowManager) { quickPlayOpens++ }
				t.Cleanup(func() { quickPlayWindowOpener = origOpener })

				m := &windowManager{app: a, mainWin: mainWin, browserWin: host}

				// Before remap, Edit -> Redo owns Ctrl+Y on Windows with no collisions.
				defaultDispatch, defaultAll := collectMenuDispatch(t, m.buildApplicationMenu("English", "windows"), "windows")
				if got := defaultDispatch["ctrl+y"]; got == nil || got.Role != mygo.RoleRedo {
					t.Fatalf("default windows ctrl+y dispatch = %+v, want RoleRedo", got)
				}
				if redo := findByRole(defaultAll, mygo.RoleRedo); redo == nil || redo.Accelerator != "Ctrl+Y" {
					t.Fatalf("default windows RoleRedo = %+v, want Ctrl+Y", redo)
				}

				// Remap Quick Play to Ctrl+Y.
				if err := a.shortcutReg().SetBinding("main.open_quick_play", tc.binding); err != nil {
					t.Fatalf("SetBinding(%s): %v", tc.name, err)
				}

				for _, menuCase := range []struct {
					name string
					menu *mygo.Menu
				}{
					{"app menu", m.buildApplicationMenu("English", "windows")},
					{"browser window menu", m.buildBrowserWindowMenu("English", "windows")},
				} {
					dispatch, all := collectMenuDispatch(t, menuCase.menu, "windows")
					entry := dispatch["ctrl+y"]
					if entry == nil || entry.ID != "open-quick-play" {
						t.Fatalf("%s ctrl+y dispatch = %+v, want open-quick-play", menuCase.name, entry)
					}
					redo := findByRole(all, mygo.RoleRedo)
					if redo == nil {
						t.Fatalf("%s missing Edit -> Redo item", menuCase.name)
					}
					if redo.Accelerator != "" {
						t.Fatalf("%s RoleRedo kept colliding accelerator %q", menuCase.name, redo.Accelerator)
					}
					before := quickPlayOpens
					entry.Click(entry, host)
					if quickPlayOpens != before+1 {
						t.Fatalf("%s dispatching ctrl+y did not open Quick Play (opens=%d)", menuCase.name, quickPlayOpens)
					}
				}
			})
		}
	})

	t.Run("other native role accelerators yield to remapped app shortcuts across OSes", func(t *testing.T) {
		for _, tc := range []struct {
			goos      string
			binding   ShortcutBinding
			wantKey   string
			yieldRole mygo.MenuRole
		}{
			{"windows", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyM}, "ctrl+m", mygo.RoleMinimize},
			{"linux", ShortcutBinding{Mods: ui.Cmd | ui.Shift, Key: ui.KeyZ}, "ctrl+shift+z", mygo.RoleRedo},
			{"darwin", ShortcutBinding{Mods: ui.Cmd | ui.Shift, Key: ui.KeyZ}, "cmd+shift+z", mygo.RoleRedo},
			{"darwin", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyM}, "cmd+m", mygo.RoleMinimize},
		} {
			t.Run(tc.goos+"_"+tc.wantKey, func(t *testing.T) {
				a, st, tab := wave20LaneBBrowser(t)
				host := &mygo.Window{}
				mainWin := &mygo.Window{}
				st.hostWin = host
				tab.stopped = true
				m := &windowManager{app: a, mainWin: mainWin, browserWin: host}

				if err := a.shortcutReg().SetBinding("main.open_quick_play", tc.binding); err != nil {
					t.Fatalf("SetBinding: %v", err)
				}
				dispatch, all := collectMenuDispatch(t, m.buildApplicationMenu("English", tc.goos), tc.goos)
				if got := dispatch[tc.wantKey]; got == nil || got.ID != "open-quick-play" {
					t.Fatalf("%s %s dispatch = %+v, want open-quick-play", tc.goos, tc.wantKey, got)
				}
				if yielded := findByRole(all, tc.yieldRole); yielded != nil && yielded.Accelerator != "" {
					t.Fatalf("%s role %s kept colliding accelerator %q", tc.goos, tc.yieldRole, yielded.Accelerator)
				}
			})
		}
	})
}
