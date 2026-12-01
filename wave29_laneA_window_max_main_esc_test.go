package main

import (
	"slices"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

type wave29MiniWindow struct {
	wave26MiniWindow
	minWidth, minHeight int
	onMaximize          func()
}

func (w *wave29MiniWindow) SetMinimumSize(width, height int) {
	w.wave26MiniWindow.SetMinimumSize(width, height)
	w.minWidth, w.minHeight = width, height
}

func (w *wave29MiniWindow) Maximize() {
	w.wave26MiniWindow.Maximize()
	if w.onMaximize != nil {
		w.onMaximize()
	}
}

func TestWave29LaneAPlayerMaximizeLeavesMini(t *testing.T) {
	for _, tc := range []struct {
		name       string
		prevPinned bool
		pinCall    string
	}{
		{name: "previously unpinned", pinCall: "unpin"},
		{name: "previously pinned", prevPinned: true, pinCall: "pin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maximized := mygo.Rectangle{Width: 1920, Height: 1080}
			saved := mygo.Rectangle{X: 70, Y: 90, Width: 960, Height: 600}
			native := &wave29MiniWindow{
				wave26MiniWindow: wave26MiniWindow{bounds: maximized, maximized: true},
				minWidth:         playerMiniMinWidth,
				minHeight:        playerMiniMinHeight,
			}
			win := &mygo.Window{}
			a := &app{}
			a.player.miniMode, a.player.pinned = true, true
			var invalidated []windowScope
			m := &windowManager{
				app:                            a,
				playerWin:                      win,
				playerMiniWindowOverride:       native,
				playerMiniSavedBounds:          saved,
				playerMiniHasBounds:            true,
				playerMiniWasMaximized:         true,
				playerMiniPrevPinned:           tc.prevPinned,
				pendingMiniAfterFullScreenExit: true,
				pendingMiniAfterUnmaximize:     true,
				playerFullScreenFromMini:       true,
				scopeInvalidateObserver:        func(scope windowScope) { invalidated = append(invalidated, scope) },
			}

			m.handlePlayerMaximize(&mygo.Window{})
			native.expectCalls(t)
			if !a.player.miniMode || !a.player.pinned || !m.playerMiniHasBounds || !m.playerMiniWasMaximized ||
				m.playerMiniSavedBounds != saved || !m.pendingMiniAfterFullScreenExit || !m.pendingMiniAfterUnmaximize ||
				!m.playerFullScreenFromMini || len(invalidated) != 0 {
				t.Fatal("stale maximize callback changed the current player's Mini state")
			}

			m.handlePlayerMaximize(win)
			native.expectCalls(t, "minimum size", tc.pinCall)
			if a.player.miniMode || a.player.pinned != tc.prevPinned {
				t.Fatalf("after maximize: Mini = %t, pinned = %t, want Mini = false and pinned = %t", a.player.miniMode, a.player.pinned, tc.prevPinned)
			}
			if m.playerMiniHasBounds || m.playerMiniWasMaximized || m.pendingMiniAfterFullScreenExit ||
				m.pendingMiniAfterUnmaximize || m.playerFullScreenFromMini {
				t.Fatal("maximize retained saved Mini bounds or a deferred Mini transition")
			}
			if native.minWidth != playerWindowMinWidth || native.minHeight != playerWindowMinHeight {
				t.Fatalf("minimum size = %dx%d, want %dx%d", native.minWidth, native.minHeight, playerWindowMinWidth, playerWindowMinHeight)
			}
			if !native.maximized || native.bounds != maximized {
				t.Fatalf("maximize changed the native frame: maximized = %t, bounds = %+v", native.maximized, native.bounds)
			}
			if !slices.Equal(invalidated, []windowScope{winScopePlayer | winScopeMain}) {
				t.Fatalf("invalidated scopes = %v, want one player and main invalidation", invalidated)
			}
		})
	}
}

func TestWave29LaneAPlayerReMaximizeCancelsPendingMini(t *testing.T) {
	normal := mygo.Rectangle{X: 70, Y: 90, Width: 960, Height: 600}
	native := &wave26MiniWindow{maximized: true, deferUnmaximize: true, normal: normal}
	win := &mygo.Window{}
	a := &app{}
	m := &windowManager{app: a, playerWin: win, playerMiniWindowOverride: native}

	m.applyPlayerMiniMode(win)
	native.expectCalls(t, "unmaximize")
	if !m.pendingMiniAfterUnmaximize || a.player.miniMode {
		t.Fatal("Mini did not wait for unmaximize")
	}

	// The native window is maximized again when the queued callback runs.
	m.handlePlayerUnmaximize(win)
	native.expectCalls(t)
	if m.pendingMiniAfterUnmaximize || a.player.miniMode {
		t.Fatal("queued unmaximize did not cancel the pending Mini transition")
	}
	native.finishUnmaximize()
	m.handlePlayerUnmaximize(win)
	native.expectCalls(t)
	if a.player.miniMode {
		t.Fatal("later unmaximize resumed the canceled Mini transition")
	}

	m.applyPlayerMiniMode(win)
	native.expectCalls(t, "bounds", "minimum size", "set bounds", "pin", "invalidate")
	if !a.player.miniMode {
		t.Fatal("a fresh Mini toggle did not work after cancellation")
	}
}

func TestWave29LaneAPlayerRestoresMaximizedStateWithCallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fullscreen bool
	}{
		{name: "exit Mini"},
		{name: "leave fullscreen from Mini", fullscreen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			normal := mygo.Rectangle{X: 70, Y: 90, Width: 960, Height: 600}
			native := &wave29MiniWindow{wave26MiniWindow: wave26MiniWindow{normal: normal, maximized: true}}
			win := &mygo.Window{}
			a := &app{}
			m := &windowManager{app: a, playerWin: win, playerMiniWindowOverride: native}
			native.onMaximize = func() {
				if a.player.miniMode {
					t.Fatal("restore called Maximize before clearing Mini mode")
				}
				m.handlePlayerMaximize(win)
			}
			m.applyPlayerMiniMode(win)
			native.expectCalls(t, "unmaximize", "bounds", "minimum size", "set bounds", "pin", "invalidate")
			if tc.fullscreen {
				native.fullScreen = true
				m.handlePlayerEnterFullScreen(win)
				native.expectCalls(t, "unpin")
				native.fullScreen = false
				m.handlePlayerLeaveFullScreen(win)
			} else {
				m.exitPlayerMiniMode(win)
			}
			native.expectCalls(t, "minimum size", "set bounds", "unpin", "maximize", "invalidate")
			if !native.maximized || native.bounds != normal || a.player.miniMode || a.player.pinned || a.player.fullScreen {
				t.Fatal("restore did not finish in the maximized full-player state")
			}
		})
	}
}

func TestWave29LaneAToolbarSearchEscapeRepeat(t *testing.T) {
	a := &app{activeTab: "search"}
	a.settings.language = "English"
	a.settings.showSearchTab = true
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	var searchFocused, headerFocused bool
	view := ui.NewTester(func(c *ui.Context) {
		a.view(c)
		searchFocused = a.toolbarSearchHandle.Focused(c)
		headerFocused = a.contentHeaderHandle.Focused(c)
	}, 1100, 700)
	label := a.locText("聚合搜索输入")
	check := func(step, wantQuery string, wantSearchFocus bool) {
		t.Helper()
		view.Frame()
		field, ok := view.AccessByRole(ui.RoleTextField, label)
		if !ok {
			t.Fatalf("%s: toolbar search is missing", step)
		}
		if a.globalSearchQuery != wantQuery || field.Value != wantQuery || field.Focused != wantSearchFocus ||
			searchFocused != wantSearchFocus || headerFocused == wantSearchFocus {
			t.Fatalf("%s: query = %q, field value = %q, field focused = %t, search handle focused = %t, header handle focused = %t; want query %q, search focus %t and header focus %t",
				step, a.globalSearchQuery, field.Value, field.Focused, searchFocused, headerFocused, wantQuery, wantSearchFocus, !wantSearchFocus)
		}
	}
	if err := view.Click(label); err != nil {
		t.Fatal(err)
	}
	view.Type("news")
	check("after typing", "news", true)

	view.KeyDown(ui.KeyEscape)
	check("first Escape", "", true)
	view.KeyRepeat(0, ui.KeyEscape)
	check("holding Escape", "", true)
	view.KeyUp(ui.KeyEscape)

	view.Key(0, ui.KeyEscape)
	check("fresh Escape", "", false)
}
