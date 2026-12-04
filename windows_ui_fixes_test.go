package main

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"

	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func TestWindowsUIMenuAccelerators(t *testing.T) {
	a := newTestAppWithStore(t)
	m := &windowManager{app: a, playerWin: &mygo.Window{}, browserWin: &mygo.Window{}}
	t.Cleanup(a.closeBrowserRuntime)
	menu := mygo.NewMenu(m.buildApplicationMenuItems("English", "windows"))
	byKey := make(map[string][]*mygo.MenuItem)
	var walk func([]*mygo.MenuItem)
	walk = func(items []*mygo.MenuItem) {
		for _, item := range items {
			if item.Role == mygo.RoleToggleFullScreen || item.Role == mygo.RoleClose {
				t.Fatalf("unexpected native accelerator role %s", item.Role)
			}
			if item.Role == mygo.RoleWindowMenu && (len(item.Submenu) != 1 || item.Submenu[0].Role != mygo.RoleMinimize) {
				t.Fatalf("unexpected Window submenu: %+v", item.Submenu)
			}
			byKey[item.Accelerator] = append(byKey[item.Accelerator], item)
			walk(item.Submenu)
		}
	}
	walk(menu.Items())
	closeItems := byKey["CmdOrCtrl+W"]
	if len(closeItems) != 1 || closeItems[0].ID != "close-window" {
		t.Fatalf("close accelerator bindings = %v", closeItems)
	}
	st := a.browserState()
	first := a.browserEnsureTab(st)
	a.browserNewTab(st)
	oldClose := windowCloseApplier
	defer func() { windowCloseApplier = oldClose }()
	var closed *mygo.Window
	windowCloseApplier = func(win *mygo.Window) { closed = win }
	closeItems[0].Click(closeItems[0], m.browserWin)
	if closed != nil || len(st.tabs) != 1 || st.activeTab() != first {
		t.Fatal("Close did not leave the browser open on the previous tab")
	}
	closeItems[0].Click(closeItems[0], m.browserWin)
	if closed != m.browserWin {
		t.Fatal("Close did not close the browser on its last tab")
	}

	f11 := byKey["F11"]
	if len(f11) != 1 || f11[0].Role != "" || f11[0].Click == nil {
		t.Fatalf("F11 bindings = %v", f11)
	}
	toggles := 0
	a.setWindowHooks(windowHooks{
		togglePlayerFullScreen: func() { toggles++ },
	})
	a.player.sessionActive = true
	f11[0].Click(f11[0], m.playerWin)
	win := &playerViewWindow{menuHandlesF11: func() bool { return m.menuOwnsPlayerF11("windows") }}
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, win) }, 960, 540)
	view.Key(0, ui.KeyF11)
	if toggles != 1 {
		t.Fatalf("menu and player handled F11 %d times", toggles)
	}
	view.Key(0, ui.KeyF)
	if toggles != 2 {
		t.Fatalf("F did not independently toggle fullscreen: %d", toggles)
	}
}

func wave20LaneBBrowser(t *testing.T) (*app, *browserWindowState, *browserTab) {
	t.Helper()
	a := &app{settings: defaultUISettings()}
	a.settings.language = "en"
	st := a.browserState()
	tab := a.browserEnsureTab(st)
	tab.url = "https://example.test/watch"
	tab.addressInput = tab.url
	t.Cleanup(a.closeBrowserRuntime)
	return a, st, tab
}

func TestWindowsUIBrowserKeyboardFocus(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mods  ui.Modifiers
		key   ui.Key
		field string
	}{
		{"menu Ctrl+L", ui.Cmd, ui.KeyL, "Address bar"},
		{"Ctrl+F", ui.Cmd, ui.KeyF, "Find in page"},
		{"Alt+D", ui.Alt, ui.KeyD, "Address bar"},
		{"F6", 0, ui.KeyF6, "Address bar"},
		{"Ctrl+L", ui.Cmd, ui.KeyL, "Address bar"},
		{"Ctrl+T", ui.Cmd, ui.KeyT, "Address bar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, st, tab := wave20LaneBBrowser(t)
			host := &mygo.Window{}
			st.hostWin = host
			tab.stopped = true // render the page without creating a native web view
			prev := browserSurfaceFocus
			defer func() { browserSurfaceFocus = prev }()
			calls := 0
			browserSurfaceFocus = func(win *mygo.Window) {
				if win != host {
					t.Fatal("keyboard focus request targeted a different window")
				}
				calls++
			}
			view := ui.NewTester(a.browserWindowView, 1080, 720)
			if tc.name == "menu Ctrl+L" {
				m := &windowManager{app: a, browserWin: host}
				items := m.buildBrowserWindowMenuItems("English", "windows")
				addrItem := findAppMenuItemByID(items, "focus-browser-address")
				if addrItem == nil || addrItem.Accelerator != "CmdOrCtrl+L" || addrItem.Click == nil {
					t.Fatalf("browser menu missing CmdOrCtrl+L address bar item: %+v", addrItem)
				}
				addrItem.Click(addrItem, host)
				view.Frame()
			} else {
				view.Key(tc.mods, tc.key)
			}
			if calls != 1 || !view.Focused(tc.field) {
				t.Errorf("native focus requests = %d, %s focused = %t", calls, tc.field, view.Focused(tc.field))
			}
		})
	}
}

func TestWindowsUIWebViewInitTimer(t *testing.T) {
	for _, target := range []string{"https://example.test/slow", "file:///blocked"} {
		t.Run(target, func(t *testing.T) {
			wv := &mygo.WebView{}
			tab := &browserTab{webView: wv, viewGen: 3, loading: true, initTimer: time.NewTimer(time.Hour)}
			timer := tab.initTimer
			defer timer.Stop()
			st := &browserWindowState{tabs: []*browserTab{tab}}
			event := &mygo.NavigateEvent{URL: target}
			st.browserWillNavigate(tab, wv, 2, event)
			if tab.initTimer != timer {
				t.Fatal("stale navigation cancelled the current controller's timeout")
			}
			allowed := st.browserWillNavigate(tab, wv, 3, event)
			if allowed != shouldAllowBrowserNavigation(target) || tab.initTimer != nil || timer.Stop() || !tab.loading {
				t.Fatal("navigation start failed to cancel the init timer independently of page load and policy")
			}
		})
	}
	prev := browserPageIsLoading
	defer func() { browserPageIsLoading = prev }()
	wv := &mygo.WebView{}
	browserPageIsLoading = func(view *mygo.WebView) bool { return view == wv }
	tab := &browserTab{webView: wv, viewGen: 1, initTimer: time.NewTimer(time.Hour)}
	defer tab.initTimer.Stop()
	st := &browserWindowState{tabs: []*browserTab{tab}}
	new(app).expireBrowserWebViewInit(st, tab, wv, 1)
	if tab.webView != wv || tab.attachErr != "" || tab.initTimer != nil {
		t.Fatal("deadline discarded an initialized controller during a slow LoadURL")
	}
}

func TestWindowsUICustomLogoReplace(t *testing.T) {
	root := t.TempDir()
	oldDir := userConfigDir
	defer func() { userConfigDir = oldDir }()
	userConfigDir = func() (string, error) { return root, nil }
	img := filepath.Join(root, "input.png")
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(img, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	for _, fail := range []bool{false, true} {
		staged, dest, cleanup, err := prepareCustomLogo(img, "Example")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		if filepath.Dir(staged) != filepath.Dir(dest) || staged == dest || filepath.Ext(staged) == ".png" {
			t.Fatalf("staged %s for destination %s", staged, dest)
		}
		if fail {
			dest += ".dir"
			if err := os.Mkdir(dest, 0700); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(dest, []byte("old"), 0400); err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(staged)
		if err != nil {
			t.Fatal(err)
		}
		err = new(app).publishCustomLogo(staged, dest)
		if (err != nil) != fail {
			t.Fatalf("replace failure=%t: %v", fail, err)
		}
		if _, err = os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staged logo remained: %v", err)
		}
		if !fail {
			got, err := os.ReadFile(dest)
			if err != nil || !bytes.Equal(want, got) {
				t.Fatalf("published contents differ: %v", err)
			}
		}
	}
}
