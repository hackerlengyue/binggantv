package main

import (
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func TestWave28LaneBBrowserEscapeRepeat(t *testing.T) {
	for _, tc := range []struct {
		name      string
		focusKey  ui.Key
		bookmarks bool
	}{
		{name: "unfocused Find with Sniffer"},
		{name: "focused Find with Bookmarks", focusKey: ui.KeyF, bookmarks: true},
		{name: "address draft with Sniffer", focusKey: ui.KeyL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, st, tab := wave20LaneBBrowser(t)
			tab.loading = true
			st.showBookmarks = tc.bookmarks
			st.setShowSniffer(!tc.bookmarks)
			st.findOpen = tc.focusKey == 0
			view := ui.NewTester(a.browserWindowView, 1080, 720)

			const draft = "unsubmitted address"
			focusField := func() {
				view.Key(ui.Cmd, tc.focusKey)
				if tc.focusKey == ui.KeyL {
					view.Type(draft)
				}
			}
			checkInput := func(step string, active bool) {
				t.Helper()
				if tc.focusKey == ui.KeyL {
					want := tab.url
					if active {
						want = draft
					}
					if focused := view.Focused("Address bar"); focused != active || tab.addressInput != want {
						t.Fatalf("%s: address value = %q, focused = %t, want %q and %t", step, tab.addressInput, focused, want, active)
					}
					return
				}
				_, mounted := view.Find("Find in page")
				focused := view.Focused("Find in page")
				if wantFocus := active && tc.focusKey == ui.KeyF; st.findOpen != active || mounted != active || focused != wantFocus {
					t.Fatalf("%s: Find open = %t, mounted = %t, focused = %t, want %t, %t, %t",
						step, st.findOpen, mounted, focused, active, active, wantFocus)
				}
			}
			checkDrawerAndLoad := func(step string, drawerOpen, loading bool) {
				t.Helper()
				wantBookmarks := drawerOpen && tc.bookmarks
				wantSniffer := drawerOpen && !tc.bookmarks
				wantStopped := !loading
				if st.showBookmarks != wantBookmarks || st.showSniffer != wantSniffer || tab.loading != loading || tab.stopped != wantStopped {
					t.Fatalf("%s: Bookmarks = %t, Sniffer = %t, loading = %t, stopped = %t, want %t, %t, %t, %t",
						step, st.showBookmarks, st.showSniffer, tab.loading, tab.stopped, wantBookmarks, wantSniffer, loading, wantStopped)
				}
			}

			if tc.focusKey != 0 {
				focusField()
			}
			checkInput("before Escape", true)
			view.KeyDown(ui.KeyEscape)
			checkInput("first Escape", false)
			checkDrawerAndLoad("first Escape", true, true)
			view.KeyRepeat(0, ui.KeyEscape)
			view.KeyRepeat(0, ui.KeyEscape)
			checkDrawerAndLoad("repeats after dismissing input", true, true)

			if tc.focusKey != 0 {
				// A field can gain focus while Escape is still held.
				focusField()
				checkInput("refocused while Escape is held", true)
				view.KeyRepeat(0, ui.KeyEscape)
				checkInput("repeat with refocused field", true)
				view.KeyUp(ui.KeyEscape)
				view.KeyDown(ui.KeyEscape)
				checkInput("fresh Escape with refocused field", false)
				checkDrawerAndLoad("fresh Escape with refocused field", true, true)
			}
			view.KeyUp(ui.KeyEscape)

			view.KeyDown(ui.KeyEscape)
			checkDrawerAndLoad("fresh Escape with drawer open", false, true)
			view.KeyRepeat(0, ui.KeyEscape)
			checkDrawerAndLoad("repeat after closing drawer", false, true)
			view.KeyUp(ui.KeyEscape)

			view.Key(0, ui.KeyEscape)
			checkDrawerAndLoad("fresh Escape with just a load active", false, false)
		})
	}
}

func TestWave28LaneBSettingsEscapeRepeat(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sheet   string
		confirm bool
		label   string
	}{
		{name: "proxy sheet", sheet: "proxy", label: "Add Proxy"},
		{name: "reset confirmation", confirm: true, label: "Restore Defaults"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{
				settings:           defaultUISettings(),
				settingsCategoryID: "language",
				settingsSubSheet:   tc.sheet,
				resetConfirmOpen:   tc.confirm,
			}
			a.settings.language = "en"
			win := new(mygo.Window)
			a.setWindowHooks(windowHooks{settingsWin: func() *mygo.Window { return win }})
			var closed []*mygo.Window
			originalCloser := settingsWindowCloser
			t.Cleanup(func() { settingsWindowCloser = originalCloser })
			settingsWindowCloser = func(w *mygo.Window) { closed = append(closed, w) }
			view := ui.NewTester(a.settingsWindowView, 940, 760)

			if _, visible := view.AccessByRole(ui.RoleButton, tc.label); !visible {
				t.Fatalf("expected %q to be visible before Escape", tc.label)
			}
			view.KeyDown(ui.KeyEscape)
			_, visible := view.AccessByRole(ui.RoleButton, tc.label)
			if a.settingsSubSheet != "" || a.resetConfirmOpen || visible || len(closed) != 0 {
				t.Fatalf("first Escape left sheet = %q, confirmation = %t, visible = %t, window closes = %d",
					a.settingsSubSheet, a.resetConfirmOpen, visible, len(closed))
			}
			view.KeyRepeat(0, ui.KeyEscape)
			view.KeyRepeat(0, ui.KeyEscape)
			view.KeyUp(ui.KeyEscape)
			if len(closed) != 0 {
				t.Fatalf("repeated Escape requested %d Settings window closes, want 0", len(closed))
			}
			view.Key(0, ui.KeyEscape)
			if len(closed) != 1 || closed[0] != win {
				t.Fatalf("fresh Escape closed windows %v, want only the Settings window %p", closed, win)
			}
		})
	}
}
