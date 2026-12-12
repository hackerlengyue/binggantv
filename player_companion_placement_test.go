package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

func rectOverlaps(a, b mygo.Rectangle) bool {
	return a.X < b.X+b.Width && b.X < a.X+a.Width &&
		a.Y < b.Y+b.Height && b.Y < a.Y+a.Height
}

func rectInside(inner, outer mygo.Rectangle) bool {
	return inner.X >= outer.X && inner.Y >= outer.Y &&
		inner.X+inner.Width <= outer.X+outer.Width &&
		inner.Y+inner.Height <= outer.Y+outer.Height
}

func TestPlayerCompanionPlacement(t *testing.T) {
	area := mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1080}
	topTaskbar := mygo.Rectangle{X: 0, Y: 30, Width: 1920, Height: 1050}
	bottomTaskbar := mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1040}
	leftMonitor := mygo.Rectangle{X: -3840, Y: 0, Width: 1920, Height: 1080}
	rightMonitor := mygo.Rectangle{X: 1920, Y: 0, Width: 1920, Height: 1080}

	cases := []struct {
		name       string
		player     mygo.Rectangle
		areas      []mygo.Rectangle
		wantDocked bool
		wantWidth  int
		wantX      int
		wantY      int
		wantHeight int
		checkArea  mygo.Rectangle
	}{
		{
			name:       "right preferred fit",
			player:     mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800},
			areas:      []mygo.Rectangle{area},
			wantDocked: true,
			wantWidth:  playerCompanionPreferredWidth,
			wantX:      1308,
			wantY:      100,
			wantHeight: 800,
			checkArea:  area,
		},
		{
			name:       "left preferred fallback",
			player:     mygo.Rectangle{X: 700, Y: 100, Width: 1150, Height: 800},
			areas:      []mygo.Rectangle{area},
			wantDocked: true,
			wantWidth:  playerCompanionPreferredWidth,
			wantX:      292,
			wantY:      100,
			wantHeight: 800,
			checkArea:  area,
		},
		{
			name:       "right compact fit",
			player:     mygo.Rectangle{X: 100, Y: 100, Width: 1420, Height: 800},
			areas:      []mygo.Rectangle{area},
			wantDocked: true,
			wantWidth:  392,
			wantX:      1528,
			wantY:      100,
			wantHeight: 800,
			checkArea:  area,
		},
		{
			name:       "left compact fit",
			player:     mygo.Rectangle{X: 370, Y: 100, Width: 1300, Height: 800},
			areas:      []mygo.Rectangle{area},
			wantDocked: true,
			wantWidth:  362,
			wantX:      0,
			wantY:      100,
			wantHeight: 800,
			checkArea:  area,
		},
		{
			name:       "top taskbar offsets work area",
			player:     mygo.Rectangle{X: 100, Y: 50, Width: 1200, Height: 800},
			areas:      []mygo.Rectangle{topTaskbar},
			wantDocked: true,
			wantWidth:  playerCompanionPreferredWidth,
			wantX:      1308,
			wantY:      50,
			wantHeight: 800,
			checkArea:  topTaskbar,
		},
		{
			name:       "bottom taskbar clamps companion bottom",
			player:     mygo.Rectangle{X: 100, Y: 200, Width: 1200, Height: 900},
			areas:      []mygo.Rectangle{bottomTaskbar},
			wantDocked: true,
			wantWidth:  playerCompanionPreferredWidth,
			wantX:      1308,
			wantY:      140,
			wantHeight: 900,
			checkArea:  bottomTaskbar,
		},
		{
			name:       "negative monitor origin",
			player:     mygo.Rectangle{X: -3700, Y: 100, Width: 1200, Height: 800},
			areas:      []mygo.Rectangle{leftMonitor},
			wantDocked: true,
			wantWidth:  playerCompanionPreferredWidth,
			wantX:      -2492,
			wantY:      100,
			wantHeight: 800,
			checkArea:  leftMonitor,
		},
		{
			name:       "player straddles two monitors",
			player:     mygo.Rectangle{X: 1500, Y: 100, Width: 1000, Height: 700},
			areas:      []mygo.Rectangle{area, rightMonitor},
			wantDocked: true,
			wantWidth:  playerCompanionPreferredWidth,
			wantX:      2508,
			wantY:      100,
			wantHeight: 700,
			checkArea:  rightMonitor,
		},
		{
			name:       "short player grows to minimum height",
			player:     mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 300},
			areas:      []mygo.Rectangle{area},
			wantDocked: true,
			wantWidth:  playerCompanionPreferredWidth,
			wantX:      1308,
			wantY:      100,
			wantHeight: playerCompanionMinHeight,
			checkArea:  area,
		},
		{
			name:       "player taller than work area",
			player:     mygo.Rectangle{X: 100, Y: -100, Width: 1200, Height: 1400},
			areas:      []mygo.Rectangle{area},
			wantDocked: true,
			wantWidth:  playerCompanionPreferredWidth,
			wantX:      1308,
			wantY:      0,
			wantHeight: 1080,
			checkArea:  area,
		},
		{
			name:       "maximized player leaves no side room",
			player:     mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1080},
			areas:      []mygo.Rectangle{area},
			wantDocked: false,
		},
		{
			name:       "narrow screen leaves no side room",
			player:     mygo.Rectangle{X: 10, Y: 10, Width: 780, Height: 560},
			areas:      []mygo.Rectangle{{X: 0, Y: 0, Width: 800, Height: 600}},
			wantDocked: false,
		},
		{
			name:       "no work areas",
			player:     mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800},
			areas:      nil,
			wantDocked: false,
		},
		{
			name:       "invalid player bounds",
			player:     mygo.Rectangle{X: 100, Y: 100},
			areas:      []mygo.Rectangle{area},
			wantDocked: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, docked := computePlayerCompanionBounds(tc.player, tc.areas)
			if docked != tc.wantDocked {
				t.Fatalf("docked = %v, want %v (bounds %+v)", docked, tc.wantDocked, got)
			}
			if !docked {
				if got != (mygo.Rectangle{}) {
					t.Fatalf("undocked result should be zero, got %+v", got)
				}
				return
			}
			if got.X != tc.wantX || got.Y != tc.wantY || got.Width != tc.wantWidth || got.Height != tc.wantHeight {
				t.Fatalf("bounds = %+v, want x=%d y=%d w=%d h=%d", got, tc.wantX, tc.wantY, tc.wantWidth, tc.wantHeight)
			}
			if !rectInside(got, tc.checkArea) {
				t.Fatalf("companion %+v is not strictly inside work area %+v", got, tc.checkArea)
			}
			if rectOverlaps(got, tc.player) {
				t.Fatalf("companion %+v overlaps player %+v", got, tc.player)
			}
			gap := got.X - (tc.player.X + tc.player.Width)
			if got.X < tc.player.X {
				gap = tc.player.X - (got.X + got.Width)
			}
			if gap != playerCompanionEdgeGap {
				t.Fatalf("gap = %d, want %d", gap, playerCompanionEdgeGap)
			}
			wantHeight := tc.player.Height
			if wantHeight > tc.checkArea.Height {
				wantHeight = tc.checkArea.Height
			}
			if wantHeight < playerCompanionMinHeight {
				wantHeight = min(playerCompanionMinHeight, tc.checkArea.Height)
			}
			if got.Height != wantHeight {
				t.Fatalf("height = %d, want %d", got.Height, wantHeight)
			}
			if got.Y < tc.checkArea.Y || got.Y+got.Height > tc.checkArea.Y+tc.checkArea.Height {
				t.Fatalf("companion y range [%d,%d] escapes work area", got.Y, got.Y+got.Height)
			}
		})
	}
}

type fakePlayerNavSurface struct {
	parent    *mygo.Window
	bounds    mygo.Rectangle
	visible   bool
	destroyed bool
	title     string
	// hidden records WindowOptions.Hidden: MyGo would otherwise show a content
	// window on its own after creation, before the caller can show it inactive.
	hidden bool
	// hiddenWithParent mirrors MyGo's child_window.go: the window was ordered
	// out with its parent, and MyGo orders it back above the parent once the
	// parent shows.
	hiddenWithParent bool
}

type fakePlayerNavHost struct {
	surfaces map[*mygo.Window]*fakePlayerNavSurface
	creates  int
	closes   int
	// hides counts every native Hide call, including the no-op MyGo makes on
	// an already ordered-out window.
	hides int
	// playerVisible feeds Visible for any window that is not a companion
	// surface, which is how the fake reports the player window's visibility.
	playerVisible bool
	// showFocus records the focus argument of every companion Show call.
	showFocus []bool
}

func (h *fakePlayerNavHost) surface(w *mygo.Window) *fakePlayerNavSurface {
	if w == nil {
		return nil
	}
	return h.surfaces[w]
}

// orderChildren mirrors MyGo's orderChildren pass on Darwin
// (internal/darwin/child_window.go): when the parent is on screen, every live
// child that hid with it is ordered back above it, at its stale bounds. The app
// must survive this pass running at any time after a park.
func (h *fakePlayerNavHost) orderChildren(parent *mygo.Window) {
	if parent == nil || !h.playerVisible {
		return
	}
	for _, s := range h.surfaces {
		if s.parent == parent && s.hiddenWithParent && !s.destroyed {
			s.visible = true
			s.hiddenWithParent = false
		}
	}
}

func installFakePlayerNavNative(t *testing.T, playerBounds *mygo.Rectangle, fullscreen, minimized, maximized *bool) *fakePlayerNavHost {
	t.Helper()
	host := &fakePlayerNavHost{surfaces: map[*mygo.Window]*fakePlayerNavSurface{}, playerVisible: true}
	prev := playerNavNative
	t.Cleanup(func() { playerNavNative = prev })
	playerNavNative = playerNavNativeOps{
		Create: func(opts mygo.WindowOptions) *mygo.Window {
			win := &mygo.Window{}
			bounds := mygo.Rectangle{Width: opts.Width, Height: opts.Height}
			if opts.Position != nil {
				bounds.X, bounds.Y = opts.Position.X, opts.Position.Y
			}
			host.creates++
			host.surfaces[win] = &fakePlayerNavSurface{parent: opts.Parent, bounds: bounds, title: opts.Title, hidden: opts.Hidden}
			return win
		},
		Destroyed: func(w *mygo.Window) bool {
			if w == nil {
				return true
			}
			s := host.surface(w)
			return s == nil || s.destroyed
		},
		Bounds: func(w *mygo.Window) mygo.Rectangle {
			if s := host.surface(w); s != nil {
				return s.bounds
			}
			return mygo.Rectangle{}
		},
		SetBounds: func(w *mygo.Window, b mygo.Rectangle) {
			if s := host.surface(w); s != nil {
				s.bounds = b
			}
		},
		SetTitle: func(w *mygo.Window, title string) {
			if s := host.surface(w); s != nil {
				s.title = title
			}
		},
		Show: func(w *mygo.Window, focus bool) {
			if s := host.surface(w); s != nil {
				s.visible = true
				s.hiddenWithParent = false
				host.showFocus = append(host.showFocus, focus)
			}
		},
		Hide: func(w *mygo.Window) {
			if s := host.surface(w); s != nil {
				host.hides++
				// MyGo's Window.Hide returns before the native hide when the
				// window is already ordered out, leaving hiddenWithParent set
				// for the next parent show to re-order it.
				if s.visible {
					s.visible = false
					s.hiddenWithParent = false
				}
			}
		},
		Close: func(w *mygo.Window) {
			if s := host.surface(w); s != nil {
				// MyGo drops a closed window from its child windows
				// (windowWillClose: → cleanup → delete from byNSWindow), so no
				// later orderChildren pass can resurrect it.
				s.destroyed = true
				s.visible = false
				s.hiddenWithParent = false
				host.closes++
			}
		},
		Visible: func(w *mygo.Window) bool {
			if s := host.surface(w); s != nil {
				return s.visible
			}
			// The only other window the ops probe is the player.
			return w != nil && host.playerVisible
		},
		PlayerDestroyed: func(w *mygo.Window) bool { return w == nil || w.IsDestroyed() },
		PlayerBounds:    func(*mygo.Window) mygo.Rectangle { return *playerBounds },
		PlayerFullScreen: func(*mygo.Window) bool {
			return *fullscreen
		},
		PlayerMinimized: func(*mygo.Window) bool { return *minimized },
		PlayerMaximized: func(*mygo.Window) bool { return *maximized },
	}
	return host
}

// setupPlayerCompanionHarness wires one app, window manager, fake native host
// and player window on a 1920x1080 work area, with the unified companion hooks
// installed the way the live window manager installs them.
func setupPlayerCompanionHarness(t *testing.T, playerBounds *mygo.Rectangle, fullscreen, minimized, maximized *bool) (*app, *windowManager, *fakePlayerNavHost, *mygo.Window) {
	t.Helper()
	prevAreas := displayWorkAreasOverride
	displayWorkAreasOverride = func() []mygo.Rectangle {
		return []mygo.Rectangle{{X: 0, Y: 0, Width: 1920, Height: 1080}}
	}
	t.Cleanup(func() { displayWorkAreasOverride = prevAreas })

	host := installFakePlayerNavNative(t, playerBounds, fullscreen, minimized, maximized)
	a := &app{}
	a.settings.language = "简体中文"
	m := &windowManager{app: a}
	player := &mygo.Window{}
	m.playerWin = player
	a.openPlayerNavFn = m.openPlayerNavWindow
	a.redockPlayerNavFn = m.redockPlayerNavWindow
	a.isPlayerNavVisibleFn = m.playerNavWindowState
	return a, m, host, player
}

// TestPlayerCompanionParksWhenPlayerLeavesNoRoom covers the move/resize case:
// when the player grows until neither side has docking room, the companion
// must disappear instead of floating over the player, and a later resize that
// restores the room must bring it back docked and unfocused.
func TestPlayerCompanionParksWhenPlayerLeavesNoRoom(t *testing.T) {
	playerBounds := mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	fullscreen, minimized, maximized := false, false, false
	a, m, host, _ := setupPlayerCompanionHarness(t, &playerBounds, &fullscreen, &minimized, &maximized)

	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo}) {
		t.Fatal("info tab should open natively")
	}
	slot := m.playerNavWin
	if slot == nil || !host.surface(slot).visible {
		t.Fatal("companion should start visible and docked")
	}

	// Move/resize the player so the right gap is 162 DIP and the left gap is
	// 292 DIP: below the 360 DIP compact minimum on both sides.
	playerBounds = mygo.Rectangle{X: 300, Y: 100, Width: 1450, Height: 800}
	m.syncPlayerNavWindowBounds()
	if host.surface(slot).visible {
		t.Fatalf("companion stayed visible at %+v over player %+v", host.surface(slot).bounds, playerBounds)
	}
	if !a.playerNavParkedForSpace {
		t.Fatal("companion should be marked parked for space")
	}
	// Parking closes the native window: MyGo would otherwise order a child that
	// hid with the player back above it at stale bounds.
	if m.playerNavWin != nil {
		t.Fatal("parked companion should not keep a native child window")
	}
	if !host.surface(slot).destroyed || host.closes != 1 {
		t.Fatalf("park should close the native window: destroyed=%v closes=%d", host.surface(slot).destroyed, host.closes)
	}

	// Room returns: the companion reopens docked beside the player, shown
	// without focus, on the same tab.
	playerBounds = mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	host.showFocus = nil
	m.syncPlayerNavWindowBounds()
	if a.playerNavParkedForSpace {
		t.Fatal("parked state should clear when the companion redocks")
	}
	redocked := m.playerNavWin
	if redocked == nil || redocked == slot {
		t.Fatalf("redock should recreate the native window: got %p, old %p", redocked, slot)
	}
	surface := host.surface(redocked)
	if surface == nil || !surface.visible {
		t.Fatal("companion should return once docking room exists again")
	}
	if !surface.hidden {
		t.Fatal("redocked companion must be recreated hidden before its inactive show")
	}
	wantBounds := mygo.Rectangle{X: 1308, Y: 100, Width: 400, Height: 800}
	if got := surface.bounds; got != wantBounds {
		t.Fatalf("redocked bounds = %+v, want %+v", got, wantBounds)
	}
	if len(host.showFocus) != 1 || host.showFocus[0] {
		t.Fatalf("automatic reshow focus args = %v, want [false]", host.showFocus)
	}
}

// TestPlayerCompanionStaysParkedOnRestoreWithoutRoom covers minimize followed
// by a restore straight back into a maximized player: the restore handler must
// not resurface the companion at stale bounds.
func TestPlayerCompanionStaysParkedOnRestoreWithoutRoom(t *testing.T) {
	playerBounds := mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	fullscreen, minimized, maximized := false, false, false
	a, m, host, player := setupPlayerCompanionHarness(t, &playerBounds, &fullscreen, &minimized, &maximized)

	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo}) {
		t.Fatal("info tab should open natively")
	}
	slot := m.playerNavWin

	// Maximize: the geometry sync parks the companion and closes its window.
	maximized = true
	playerBounds = mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1080}
	m.syncPlayerNavWindowBounds()
	if host.surface(slot).visible || !a.playerNavParkedForSpace {
		t.Fatalf("maximize should park the companion: visible=%v parked=%v", host.surface(slot).visible, a.playerNavParkedForSpace)
	}
	if m.playerNavWin != nil {
		t.Fatal("parked companion should not keep a native child window")
	}

	// Minimize, then restore to the still-maximized player.
	minimized = true
	m.handlePlayerNavPlayerHidden(player)
	minimized = false
	host.showFocus = nil
	m.handlePlayerNavPlayerShown(player)
	if m.playerNavWin != nil {
		t.Fatal("restore to a maximized player must not recreate the companion")
	}
	if !a.playerNavParkedForSpace {
		t.Fatal("companion should stay parked after the roomless restore")
	}
	if len(host.showFocus) != 0 {
		t.Fatalf("restore attempted a show: focus args %v", host.showFocus)
	}

	// Unmaximize: room exists again, so the companion reopens docked without
	// focus.
	maximized = false
	playerBounds = mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	m.syncPlayerNavWindowBounds()
	if a.playerNavParkedForSpace {
		t.Fatal("unmaximize should clear the parked state")
	}
	redocked := m.playerNavWin
	if redocked == nil || redocked == slot {
		t.Fatalf("unmaximize should recreate the native window: got %p, old %p", redocked, slot)
	}
	surface := host.surface(redocked)
	if surface == nil || !surface.visible {
		t.Fatal("unmaximize should redock the companion")
	}
	if len(host.showFocus) != 1 || host.showFocus[0] {
		t.Fatalf("automatic reshow focus args = %v, want [false]", host.showFocus)
	}
}

// TestPlayerCompanionQueuedSyncDoesNotUndoHide covers a geometry sync that was
// queued before the player hid and drained afterwards: the drained callback
// must never show the companion while the player is hidden.
func TestPlayerCompanionQueuedSyncDoesNotUndoHide(t *testing.T) {
	playerBounds := mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	fullscreen, minimized, maximized := false, false, false
	a, m, host, player := setupPlayerCompanionHarness(t, &playerBounds, &fullscreen, &minimized, &maximized)

	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo}) {
		t.Fatal("info tab should open natively")
	}
	slot := m.playerNavWin

	// Hold the dispatch batch between "queued" and "drained" so the hide lands
	// in that window deterministically.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	drained := make(chan struct{})
	m.setDispatchRunner(func(fn func()) {
		started <- struct{}{}
		<-release
		fn()
		close(drained)
	})
	m.schedulePlayerNavSync()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("queued companion sync never started")
	}

	// Hide the player before the queued sync drains.
	host.playerVisible = false
	hidesBeforeHide := host.hides
	m.handlePlayerNavPlayerHidden(player)
	if host.surface(slot).visible {
		t.Fatal("companion should hide immediately with the player")
	}
	if host.hides <= hidesBeforeHide {
		t.Fatal("hiding with the player should reach the companion's native hide")
	}

	close(release)
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("queued companion sync never drained")
	}
	if host.surface(slot).visible {
		t.Fatal("drained geometry sync re-showed the companion while the player was hidden")
	}
	if !a.playerNavPlayerHidden {
		t.Fatal("player-hidden state should stay tracked")
	}
}

// TestPlayerCompanionParkedSurvivesNativeChildReorder covers the macOS
// ordering pass that follows a player Show. MyGo orders a window's child
// windows above it on a later main-queue pass (internal/darwin/child_window.go
// orderChildrenLater), including a child that hid with the parent, and that
// pass can run after every WhenReady callback: dispatchCallback drains the
// Darwin queue and then the Go loop, whose drain runs callbacks posted during
// it (internal/darwin/app.go). Parking must therefore leave no live child
// window that the ordering pass could resurface at stale bounds.
func TestPlayerCompanionParkedSurvivesNativeChildReorder(t *testing.T) {
	playerBounds := mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	fullscreen, minimized, maximized := false, false, false
	a, m, host, player := setupPlayerCompanionHarness(t, &playerBounds, &fullscreen, &minimized, &maximized)

	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo}) {
		t.Fatal("info tab should open natively")
	}
	// Use a non-default tab so the park/reopen cycle must preserve it.
	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabEPG}) {
		t.Fatal("guide tab should reuse the native companion")
	}
	slot := m.playerNavWin
	surface := host.surface(slot)
	if !surface.visible {
		t.Fatal("companion should start visible and docked")
	}

	// Hold every main-thread dispatch so the resize sync stays queued, as it
	// does when the player is hidden before the run loop drains it.
	dispatches := make(chan func(), 8)
	m.setDispatchRunner(func(fn func()) { dispatches <- fn })

	// Resize the player to fill the work area, then hide it before the queued
	// sync runs. The native hide orders the companion out with the player
	// (MyGo hideChildrenNow) and remembers it as hidden with the parent, and
	// the app-level Hide is then a no-op because the native window already
	// left the screen.
	playerBounds = mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1080}
	m.schedulePlayerNavSync()
	var queuedSync func()
	select {
	case queuedSync = <-dispatches:
	case <-time.After(5 * time.Second):
		t.Fatal("queued companion sync never reached the UI thread")
	}
	host.playerVisible = false
	surface.visible = false
	surface.hiddenWithParent = true
	m.handlePlayerNavPlayerHidden(player)
	queuedSync()
	if surface.visible {
		t.Fatal("the queued sync re-showed the companion while the player was hidden")
	}

	// Show the player: the OnShow handler parks the companion before MyGo's
	// ordering pass. Hiding alone would leave MyGo's hiddenWithParent memory
	// in place, and that pass would then order the companion back above the
	// player at its stale bounds, so parking must close the native window.
	host.playerVisible = true
	showsBeforeShow := len(host.showFocus)
	m.handlePlayerNavPlayerShown(player)
	if !a.playerNavParkedForSpace {
		t.Fatal("companion should park when the player fills the work area")
	}
	if m.playerNavWin != nil {
		t.Fatal("parked companion must not leave a native child window for MyGo to re-order")
	}
	if !surface.destroyed || surface.visible {
		t.Fatalf("park should close the companion: destroyed=%v visible=%v", surface.destroyed, surface.visible)
	}
	if len(host.showFocus) != showsBeforeShow {
		t.Fatalf("parked companion was shown: focus args %v", host.showFocus)
	}
	if !a.playerNavOpen || a.playerNavTab != playerNavTabEPG {
		t.Fatalf("parked companion should stay open on its tab: open=%v tab=%d", a.playerNavOpen, a.playerNavTab)
	}
	if visible, tab := m.playerNavWindowState(); !visible || tab != playerNavTabEPG {
		t.Fatalf("parked companion state = (%v, %d), want (true, %d)", visible, tab, playerNavTabEPG)
	}

	// The real failing ordering: the ordering pass drains after the park (and
	// may run again on every later order-in of the player). A closed window is
	// not a child, so no pass can resurrect it at its stale bounds.
	for i := 0; i < 3; i++ {
		host.orderChildren(player)
	}
	if surface.visible {
		t.Fatalf("parked companion resurfaced at stale bounds %+v over the player", surface.bounds)
	}

	// Room returns: the companion reopens docked beside the player, unfocused
	// and on the same tab.
	playerBounds = mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	host.showFocus = nil
	m.syncPlayerNavWindowBounds()
	if a.playerNavParkedForSpace {
		t.Fatal("parked state should clear once the companion redocks")
	}
	redocked := m.playerNavWin
	if redocked == nil || redocked == slot {
		t.Fatalf("redock should recreate the native window: got %p, old %p", redocked, slot)
	}
	reopened := host.surface(redocked)
	if reopened == nil || !reopened.visible {
		t.Fatal("companion should return once docking room exists again")
	}
	wantBounds := mygo.Rectangle{X: 1308, Y: 100, Width: 400, Height: 800}
	if got := reopened.bounds; got != wantBounds {
		t.Fatalf("redocked bounds = %+v, want %+v", got, wantBounds)
	}
	if wantTitle := playerNavWindowTitle("简体中文", playerNavTabEPG); reopened.title != wantTitle {
		t.Fatalf("redocked title = %q, want %q", reopened.title, wantTitle)
	}
	if len(host.showFocus) != 1 || host.showFocus[0] {
		t.Fatalf("automatic reshow focus args = %v, want [false]", host.showFocus)
	}
	// A later ordering pass keeps the redocked companion in place.
	host.orderChildren(player)
	if !reopened.visible {
		t.Fatal("ordering after redock hid the companion")
	}
}

// TestPlayerCompanionFallbackLeavingCastStopsDiscovery covers switching from a
// fullscreen Cast request to Guide: the in-player fallback must leave Cast
// entirely, closing the picker modal and stopping discovery.
func TestPlayerCompanionFallbackLeavingCastStopsDiscovery(t *testing.T) {
	playerBounds := mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	fullscreen, minimized, maximized := false, false, false
	a, m, _, _ := setupPlayerCompanionHarness(t, &playerBounds, &fullscreen, &minimized, &maximized)

	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabCast}) {
		t.Fatal("cast tab should open natively")
	}
	// Enter fullscreen: the Cast tab transfers into the in-player drawer.
	fullscreen = true
	m.transferPlayerNavToDrawer()
	if !a.player.dlnaModalOpen {
		t.Fatal("fullscreen cast transfer should open the picker modal")
	}
	a.player.dlnaScanning = true

	// Request Guide while fullscreen: the native host declines and the
	// fallback opens the drawer, but must also leave Cast entirely.
	a.openPlayerNavCompat(playerNavRequest{Tab: playerNavTabEPG})
	if a.player.dlnaModalOpen {
		t.Fatal("leaving cast through the fullscreen fallback left the modal open")
	}
	if a.player.dlnaScanning {
		t.Fatal("leaving cast through the fullscreen fallback left discovery running")
	}
	if !a.player.drawerOpen || a.player.drawerTab != int(playerNavTabEPG) {
		t.Fatalf("fallback drawer = (open=%v, tab=%d), want (true, %d)", a.player.drawerOpen, a.player.drawerTab, playerNavTabEPG)
	}
	if m.playerNavWin != nil || a.playerNavOpen {
		t.Fatal("fullscreen fallback should not leave a native companion")
	}
}

// TestPlayerCompanionNativeLeavingCastStopsDiscovery covers the native companion
// route: switching to a non-Cast tab while the drawer fallback's cast picker
// still lingers must also stop discovery and close the modal.
func TestPlayerCompanionNativeLeavingCastStopsDiscovery(t *testing.T) {
	playerBounds := mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	fullscreen, minimized, maximized := false, false, false
	a, m, _, _ := setupPlayerCompanionHarness(t, &playerBounds, &fullscreen, &minimized, &maximized)

	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo}) {
		t.Fatal("info tab should open natively")
	}
	// The drawer fallback's cast picker is still open, discovery running.
	a.player.dlnaModalOpen = true
	a.player.dlnaScanning = true
	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabEPG}) {
		t.Fatal("switching tabs should keep the native companion")
	}
	if a.player.dlnaModalOpen || a.player.dlnaScanning {
		t.Fatalf("native tab switch left cast active: scanning=%v modal=%v", a.player.dlnaScanning, a.player.dlnaModalOpen)
	}
}

// TestPlayerCompanionAutomaticShowDoesNotStealFocus covers the native show
// adapter: automatic reshow uses ShowInactive, explicit opens still Show+Focus.
func TestPlayerCompanionAutomaticShowDoesNotStealFocus(t *testing.T) {
	prevRestore, prevShow := playerNavWindowRestore, playerNavWindowShow
	prevInactive, prevFocus := playerNavWindowShowInactive, playerNavWindowFocus
	t.Cleanup(func() {
		playerNavWindowRestore, playerNavWindowShow = prevRestore, prevShow
		playerNavWindowShowInactive, playerNavWindowFocus = prevInactive, prevFocus
	})

	win := &mygo.Window{}
	var calls []string
	playerNavWindowRestore = func(w *mygo.Window) {
		if w != win {
			t.Errorf("restore called with %p, want %p", w, win)
		}
		calls = append(calls, "restore")
	}
	playerNavWindowShow = func(w *mygo.Window) { calls = append(calls, "show") }
	playerNavWindowShowInactive = func(w *mygo.Window) { calls = append(calls, "show-inactive") }
	playerNavWindowFocus = func(w *mygo.Window) { calls = append(calls, "focus") }

	showPlayerNavWindow(win, false)
	if got := strings.Join(calls, ","); got != "restore,show-inactive" {
		t.Fatalf("automatic show calls = %q, want restore,show-inactive", got)
	}
	calls = nil
	showPlayerNavWindow(win, true)
	if got := strings.Join(calls, ","); got != "restore,show,focus" {
		t.Fatalf("explicit show calls = %q, want restore,show,focus", got)
	}
}

func TestPlayerCompanionReusesWindowAcrossTabs(t *testing.T) {
	prevAreas := displayWorkAreasOverride
	displayWorkAreasOverride = func() []mygo.Rectangle {
		return []mygo.Rectangle{{X: 0, Y: 0, Width: 1920, Height: 1080}}
	}
	t.Cleanup(func() { displayWorkAreasOverride = prevAreas })

	playerBounds := mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}
	fullscreen, minimized, maximized := false, false, false
	host := installFakePlayerNavNative(t, &playerBounds, &fullscreen, &minimized, &maximized)

	a := &app{}
	a.settings.language = "简体中文"
	m := &windowManager{app: a}
	player := &mygo.Window{}
	m.playerWin = player
	a.openPlayerNavFn = m.openPlayerNavWindow
	a.redockPlayerNavFn = m.redockPlayerNavWindow
	a.isPlayerNavVisibleFn = m.playerNavWindowState

	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo}) {
		t.Fatal("info tab should open natively")
	}
	if host.creates != 1 {
		t.Fatalf("created %d windows, want 1", host.creates)
	}
	slot := m.playerNavWin
	if slot == nil {
		t.Fatal("companion slot is nil after open")
	}
	if !host.surface(slot).hidden {
		t.Fatal("companion must be created hidden so creation cannot focus it")
	}
	if !host.surface(slot).visible {
		t.Fatal("companion should be visible after open")
	}
	// A user-initiated open shows the created window with focus.
	if len(host.showFocus) != 1 || !host.showFocus[0] {
		t.Fatalf("explicit open focus args = %v, want [true]", host.showFocus)
	}
	if visible, tab := m.playerNavWindowState(); !visible || tab != playerNavTabInfo {
		t.Fatalf("state = (%v, %d), want (true, %d)", visible, tab, playerNavTabInfo)
	}
	wantBounds := mygo.Rectangle{X: 1308, Y: 100, Width: 400, Height: 800}
	if got := host.surface(slot).bounds; got != wantBounds {
		t.Fatalf("docked bounds = %+v, want %+v", got, wantBounds)
	}

	// Every tab reuses the same native window.
	for _, tab := range []playerNavTab{playerNavTabEPG, playerNavTabRoutes, playerNavTabChannels, playerNavTabCast} {
		if !m.openPlayerNavWindow(playerNavRequest{Tab: tab}) {
			t.Fatalf("tab %d should open natively", tab)
		}
		if host.creates != 1 {
			t.Fatalf("tab %d created another window (creates=%d)", tab, host.creates)
		}
		if m.playerNavWin != slot {
			t.Fatalf("tab %d replaced the live slot", tab)
		}
		if a.playerNavTab != tab {
			t.Fatalf("active tab = %d, want %d", a.playerNavTab, tab)
		}
		if visible, visibleTab := m.playerNavWindowState(); !visible || visibleTab != tab {
			t.Fatalf("state after tab %d = (%v, %d)", tab, visible, visibleTab)
		}
	}

	// Leaving Cast cancels its discovery and closes the cast modal.
	a.player.dlnaScanning = true
	a.player.dlnaModalOpen = true
	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo}) {
		t.Fatal("switching away from cast should keep the native companion")
	}
	if a.player.dlnaScanning || a.player.dlnaModalOpen {
		t.Fatalf("leaving cast did not stop discovery/modal: scanning=%v modal=%v", a.player.dlnaScanning, a.player.dlnaModalOpen)
	}

	// Toggle on the active tab closes; another tab just switches.
	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo, Toggle: true}) {
		t.Fatal("toggle close should be handled natively")
	}
	if m.playerNavWin != nil || a.playerNavOpen {
		t.Fatalf("toggle left the companion open: slot=%v open=%v", m.playerNavWin, a.playerNavOpen)
	}
	if host.closes != 1 {
		t.Fatalf("close count = %d, want 1", host.closes)
	}

	// Reopen, then verify fullscreen declines and falls back to the drawer.
	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabEPG}) {
		t.Fatal("reopen failed")
	}
	fullscreen = true
	if m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabEPG}) {
		t.Fatal("fullscreen must decline the native companion")
	}
	if m.playerNavWin != nil || a.playerNavOpen {
		t.Fatal("fullscreen decline must close the native companion")
	}
	a.openPlayerEPGWindow()
	if !a.player.drawerOpen || a.player.drawerTab != int(playerNavTabEPG) {
		t.Fatalf("fallback drawer = (open=%v, tab=%d), want (true, %d)", a.player.drawerOpen, a.player.drawerTab, playerNavTabEPG)
	}

	// No side room also declines and closes an already-open companion.
	fullscreen = false
	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo}) {
		t.Fatal("reopen before no-space check failed")
	}
	playerBounds = mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1080}
	if m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabEPG}) {
		t.Fatal("maximized player must decline the native companion")
	}
	if m.playerNavWin != nil || a.playerNavOpen {
		t.Fatal("no-space decline must close the native companion")
	}
	playerBounds = mygo.Rectangle{X: 100, Y: 100, Width: 1200, Height: 800}

	// Detach by dragging: a large move marks the companion detached, and
	// redocking clears it and snaps back to the expected docked rect.
	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabInfo}) {
		t.Fatal("reopen before detach failed")
	}
	slot = m.playerNavWin
	surface := host.surface(slot)
	surface.bounds.X += playerCompanionDetachTolerance + 40
	m.handlePlayerNavWindowMoved(slot)
	if !a.playerNavDetached {
		t.Fatal("dragging the companion should mark it detached")
	}
	// A subsequent player move must not snap a detached companion back.
	playerBounds = mygo.Rectangle{X: 300, Y: 150, Width: 1000, Height: 700}
	if !m.openPlayerNavWindow(playerNavRequest{Tab: playerNavTabEPG}) {
		t.Fatal("opening a tab in the detached companion should reuse it")
	}
	if got := host.surface(slot).bounds; got != surface.bounds {
		t.Fatalf("detached companion moved to %+v, want %+v", got, surface.bounds)
	}
	m.redockPlayerNavWindow()
	if a.playerNavDetached {
		t.Fatal("redock should clear the detached state")
	}
	wantBounds = mygo.Rectangle{X: 1308, Y: 150, Width: 400, Height: 700}
	if got := host.surface(slot).bounds; got != wantBounds {
		t.Fatalf("redocked bounds = %+v, want %+v", got, wantBounds)
	}

	// Minimizing the player hides the companion but remembers it is open.
	m.handlePlayerNavPlayerHidden(player)
	if host.surface(slot).visible {
		t.Fatal("companion should hide with the player")
	}
	if !a.playerNavOpen {
		t.Fatal("companion should remember it was open")
	}
	m.handlePlayerNavPlayerShown(player)
	if !host.surface(slot).visible {
		t.Fatal("companion should return with the player")
	}

	// A small jitter inside tolerance is not a detach.
	surface.bounds.X += playerCompanionDetachTolerance - 1
	m.handlePlayerNavWindowMoved(slot)
	if a.playerNavDetached {
		t.Fatal("sub-tolerance jitter must not detach the companion")
	}

	// Entering fullscreen transfers the active tab to the drawer and closes
	// the native window.
	m.transferPlayerNavToDrawer()
	if m.playerNavWin != nil || a.playerNavOpen {
		t.Fatal("fullscreen transfer must close the native companion")
	}
	if !a.player.drawerOpen || a.player.drawerTab != int(playerNavTabEPG) {
		t.Fatalf("transfer drawer = (open=%v, tab=%d), want (true, %d)", a.player.drawerOpen, a.player.drawerTab, playerNavTabEPG)
	}
}
