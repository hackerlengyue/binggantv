package main

import (
	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
)

// playerNavTab names one tab of the single player-owned companion window.
// The numeric order matches the in-player drawer's tabs for Info, EPG, Routes
// and Channels, so a native request that has to fall back to the drawer maps
// with a plain int conversion.
type playerNavTab int

const (
	playerNavTabInfo playerNavTab = iota
	playerNavTabEPG
	playerNavTabRoutes
	playerNavTabChannels
	playerNavTabCast
)

// playerNavRequest is one typed navigation request for the companion window.
// ShowLiveDay asks the EPG tab to jump to the live day; Toggle closes the
// companion when the requested tab is already showing.
type playerNavRequest struct {
	Tab         playerNavTab
	ShowLiveDay bool
	Toggle      bool
}

// Companion placement constants in DIPs.
const (
	playerCompanionPreferredWidth  = 400
	playerCompanionCompactWidth    = 360
	playerCompanionEdgeGap         = 8
	playerCompanionMinHeight       = 420
	playerCompanionDetachTolerance = 12
)

// computePlayerCompanionBounds docks a companion beside the player inside the
// work area that hosts most of it. It prefers the right side at the preferred
// width, then the left side, then a compact (>= 360 DIP) window on either
// side. docked is false when neither side has room, which lets the caller fall
// back to the in-player drawer, and the returned bounds never overlap the
// player while docked.
func computePlayerCompanionBounds(playerBounds mygo.Rectangle, workAreas []mygo.Rectangle) (bounds mygo.Rectangle, docked bool) {
	if playerBounds.Width <= 0 || playerBounds.Height <= 0 {
		return mygo.Rectangle{}, false
	}
	area := bestWorkAreaFor(playerBounds, workAreas)
	if area.Width <= 0 || area.Height <= 0 {
		return mygo.Rectangle{}, false
	}

	height := playerBounds.Height
	if height > area.Height {
		height = area.Height
	}
	// The companion never gets shorter than 420 DIP as long as the work area
	// itself is tall enough.
	if height < playerCompanionMinHeight {
		height = min(playerCompanionMinHeight, area.Height)
	}
	if height > area.Height {
		height = area.Height
	}

	// Match the player's top edge where the work area allows, then keep the
	// whole rect strictly inside the work area.
	y := playerBounds.Y
	if y < area.Y {
		y = area.Y
	}
	if maxY := area.Y + area.Height - height; y > maxY {
		y = maxY
	}
	if y < area.Y {
		y = area.Y
	}

	areaRight := area.X + area.Width
	playerRight := playerBounds.X + playerBounds.Width
	rightX := playerRight + playerCompanionEdgeGap
	leftSpace := playerBounds.X - playerCompanionEdgeGap - area.X
	rightSpace := areaRight - rightX

	tryFit := func(x, width int) (mygo.Rectangle, bool) {
		if width < playerCompanionCompactWidth {
			return mygo.Rectangle{}, false
		}
		if x < area.X || x+width > areaRight {
			return mygo.Rectangle{}, false
		}
		return mygo.Rectangle{X: x, Y: y, Width: width, Height: height}, true
	}

	// Right at the preferred width.
	if b, ok := tryFit(rightX, playerCompanionPreferredWidth); ok {
		return b, true
	}
	// Left at the preferred width.
	if b, ok := tryFit(playerBounds.X-playerCompanionEdgeGap-playerCompanionPreferredWidth, playerCompanionPreferredWidth); ok {
		return b, true
	}
	// Right, compact: as wide as fits, never below the compact minimum.
	if rightSpace >= playerCompanionCompactWidth {
		width := min(playerCompanionPreferredWidth, rightSpace)
		if b, ok := tryFit(rightX, width); ok {
			return b, true
		}
	}
	// Left, compact: the gap sits between the companion's right edge and the
	// player's left edge.
	if leftSpace >= playerCompanionCompactWidth {
		width := min(playerCompanionPreferredWidth, leftSpace)
		if b, ok := tryFit(playerBounds.X-playerCompanionEdgeGap-width, width); ok {
			return b, true
		}
	}
	return mygo.Rectangle{}, false
}

// playerNavWindowTitleKey returns the localized title key for a companion tab.
func playerNavWindowTitleKey(tab playerNavTab) string {
	switch tab {
	case playerNavTabEPG:
		return "节目单"
	case playerNavTabRoutes:
		return "备选线路"
	case playerNavTabChannels:
		return "频道列表"
	case playerNavTabCast:
		return "投电视"
	default:
		return "频道信息"
	}
}

// playerNavWindowTitle resolves the native companion window title.
func playerNavWindowTitle(lang string, tab playerNavTab) string {
	return i18n.T(lang, playerNavWindowTitleKey(tab))
}

// playerNavNativeOps is the native seam behind the single companion window
// slot. Tests replace playerNavNative to drive the lifecycle without a
// platform window; nil functions must never reach it.
type playerNavNativeOps struct {
	Create    func(mygo.WindowOptions) *mygo.Window
	Destroyed func(*mygo.Window) bool
	Bounds    func(*mygo.Window) mygo.Rectangle
	SetBounds func(*mygo.Window, mygo.Rectangle)
	SetTitle  func(*mygo.Window, string)
	// Show restores and shows the window, taking focus only when asked.
	Show    func(*mygo.Window, bool)
	Hide    func(*mygo.Window)
	Close   func(*mygo.Window)
	Visible func(*mygo.Window) bool

	PlayerDestroyed  func(*mygo.Window) bool
	PlayerBounds     func(*mygo.Window) mygo.Rectangle
	PlayerFullScreen func(*mygo.Window) bool
	PlayerMinimized  func(*mygo.Window) bool
	PlayerMaximized  func(*mygo.Window) bool
}

// playerNavWindowRestore/Show/ShowInactive/Focus are seams over the four
// native window calls the companion show path makes, so tests can prove an
// automatic reshow never takes keyboard focus without a platform window.
var (
	playerNavWindowRestore      = func(w *mygo.Window) { w.Restore() }
	playerNavWindowShow         = func(w *mygo.Window) { w.Show() }
	playerNavWindowShowInactive = func(w *mygo.Window) { w.ShowInactive() }
	playerNavWindowFocus        = func(w *mygo.Window) { w.Focus() }
)

// showPlayerNavWindow restores and shows the companion. An automatic reshow
// (focus == false, from a restore/unmaximize/resize) must not steal keyboard
// focus from the player, so it uses ShowInactive instead of Show+Focus.
func showPlayerNavWindow(w *mygo.Window, focus bool) {
	if w == nil {
		return
	}
	playerNavWindowRestore(w)
	if focus {
		playerNavWindowShow(w)
		playerNavWindowFocus(w)
		return
	}
	playerNavWindowShowInactive(w)
}

// playerNavNative is the active native seam. It mirrors the package's other
// test seams (displayWorkAreasOverride, playerWindowBoundsApplier).
var playerNavNative = playerNavNativeOps{
	Create: func(opts mygo.WindowOptions) *mygo.Window { return mygo.NewWindow(opts) },
	Destroyed: func(w *mygo.Window) bool {
		return w == nil || w.IsDestroyed()
	},
	Bounds: func(w *mygo.Window) mygo.Rectangle {
		if w == nil {
			return mygo.Rectangle{}
		}
		return w.Bounds()
	},
	SetBounds: func(w *mygo.Window, b mygo.Rectangle) {
		if w != nil {
			w.SetBounds(b)
		}
	},
	SetTitle: func(w *mygo.Window, title string) {
		if w != nil {
			w.SetTitle(title)
		}
	},
	Show: showPlayerNavWindow,
	Hide: func(w *mygo.Window) {
		if w != nil {
			w.Hide()
		}
	},
	Close: func(w *mygo.Window) {
		if w != nil {
			w.Close()
		}
	},
	Visible: func(w *mygo.Window) bool {
		return w != nil && w.IsVisible()
	},
	PlayerDestroyed: func(w *mygo.Window) bool {
		return w == nil || w.IsDestroyed()
	},
	PlayerBounds: func(w *mygo.Window) mygo.Rectangle {
		if w == nil {
			return mygo.Rectangle{}
		}
		return w.Bounds()
	},
	PlayerFullScreen: func(w *mygo.Window) bool {
		return w != nil && w.IsFullScreen()
	},
	PlayerMinimized: func(w *mygo.Window) bool {
		return w != nil && w.IsMinimized()
	},
	PlayerMaximized: func(w *mygo.Window) bool {
		return w != nil && w.IsMaximized()
	},
}

func playerNavRectsNear(a, b mygo.Rectangle, tolerance int) bool {
	return absInt(a.X-b.X) <= tolerance &&
		absInt(a.Y-b.Y) <= tolerance &&
		absInt(a.Width-b.Width) <= tolerance &&
		absInt(a.Height-b.Height) <= tolerance
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// openPlayerNav is the callable form of the unified native companion hook.
func (a *app) openPlayerNav(req playerNavRequest) bool { return a.requestPlayerNav(req) }

// redockPlayerNav is the callable form of the redock hook.
func (a *app) redockPlayerNav() { a.redockPlayerNavWindow() }

// requestPlayerNav sends a typed navigation request to the native companion
// host. It returns true when the native host handled the request and false
// when the caller should fall back to the in-player drawer.
func (a *app) requestPlayerNav(req playerNavRequest) bool {
	if a == nil {
		return false
	}
	a.dispatchMu.RLock()
	nav := a.openPlayerNavFn
	legacyInfo := a.openPlayerInfoFn
	legacyEPG := a.openPlayerEPGFn
	legacyCast := a.openPlayerCastFn
	a.dispatchMu.RUnlock()
	if nav != nil {
		return nav(req)
	}
	// Legacy per-window hooks: keep older hosts working until every build
	// wires the unified slot. Routes and Channels have no legacy window.
	switch req.Tab {
	case playerNavTabInfo:
		if legacyInfo != nil {
			legacyInfo()
			return true
		}
	case playerNavTabEPG:
		if legacyEPG != nil {
			legacyEPG()
			return true
		}
	case playerNavTabCast:
		if legacyCast != nil {
			legacyCast()
			return true
		}
	}
	return false
}

// openPlayerNavCompat preserves the old per-window entry points: when a native
// host exists but declines (fullscreen, no space), the request falls back to
// the in-player drawer. Without any native host the call stays a no-op, as it
// always was, because those callers pick the drawer themselves.
func (a *app) openPlayerNavCompat(req playerNavRequest) {
	if a.requestPlayerNav(req) {
		return
	}
	if a.hasPlayerCompanionWindows() {
		a.openPlayerNavFallback(req)
	}
}

// openPlayerNavFallback opens the in-player surface for req: info, guide,
// routes and channels share the drawer tabs; cast uses the DLNA picker modal.
func (a *app) openPlayerNavFallback(req playerNavRequest) {
	if a == nil {
		return
	}
	a.playerNavTab = req.Tab
	a.playerNavShowLiveDay = req.ShowLiveDay
	switch req.Tab {
	case playerNavTabCast:
		// A toggle request for the already-open picker closes it, mirroring
		// the native companion's toggle: a host that declines every request
		// (fullscreen, no docking room) must still let the same trigger
		// close the fallback it opened.
		if req.Toggle && a.player.dlnaModalOpen {
			a.cancelDLNADiscovery()
			a.player.dlnaModalOpen = false
			break
		}
		a.refreshDLNACastStatus()
		a.startDLNADiscoveryAsync()
		a.player.dlnaModalOpen = true
	case playerNavTabInfo, playerNavTabEPG, playerNavTabRoutes, playerNavTabChannels:
		// Any non-Cast tab leaves the cast picker behind. The fullscreen
		// fallback can arrive here with the native companion already closed,
		// so stop discovery and close the modal explicitly instead of relying
		// on the native host's Cast-tab transition.
		a.cancelDLNADiscovery()
		a.player.dlnaModalOpen = false
		if a.player.miniMode {
			return
		}
		tab := int(req.Tab)
		if req.Toggle && a.player.drawerOpen && a.player.drawerTab == tab {
			a.player.drawerOpen = false
		} else {
			a.player.drawerTab = tab
			a.player.drawerOpen = true
		}
	}
	a.publishUI(changePlayerChrome)
}

// playerNavVisible reports whether the companion is open and which tab it
// shows. An open companion temporarily hidden with its player (minimize/hide)
// still counts as open.
func (a *app) playerNavVisible() (bool, playerNavTab) {
	if a == nil {
		return false, playerNavTabInfo
	}
	a.dispatchMu.RLock()
	fn := a.isPlayerNavVisibleFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		visible, tab := fn()
		return visible, tab
	}
	return false, a.playerNavTab
}

// setPlayerNavViewBuilder replaces the unified companion body. Task T4 installs
// the five-tab UI here; nil restores the tab-dispatched default.
func (a *app) setPlayerNavViewBuilder(fn func(*windowSignals, func())) {
	a.playerNavViewBuilder = fn
}

// playerNavWindowView renders the unified companion window. The active tab is
// mirrored into a signal so a tab switch remounts only the body, keeping one
// native window across every tab.
func (a *app) playerNavWindowView(closeWindow func()) {
	a.mountWindowUI(windowPlayerNav, func(w *windowSignals) {
		// The companion is a native window of its own, so it owns its theme,
		// reading direction and root background like every other window view.
		// The tab bodies reuse mountPlayerCompanionWindow, whose matching
		// applyAPTVTheme call re-applies the same dark theme idempotently.
		applyAPTVTheme(w, true)
		ui.Current().Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Background(tk.BgLayout)
		}))
		if a.playerNavViewBuilder != nil {
			a.playerNavViewBuilder(w, closeWindow)
			return
		}
		tabSig := ui.NewSignal(a.playerNavTab)
		a.watchWindowUI(w, changePlayerChrome, func() {
			setSigIfChanged(tabSig, a.playerNavTab)
		})
		ui.DynamicOn(func() playerNavTab { return tabSig.Get() }, func(tab playerNavTab) {
			a.mountPlayerNavTab(w, tab, closeWindow)
		})
	})()
}

// mountPlayerNavTab builds the body for one companion tab on the shared
// windowSignals of the single window. It reuses the same retained builders as
// playerInfoWindowView, playerEPGWindowView and playerCastWindowView, which
// wrap these mount* functions in their own window context; sharing the
// unified window's signals keeps one mount instead of nesting two.
func (a *app) mountPlayerNavTab(w *windowSignals, tab playerNavTab, closeWindow func()) {
	switch tab {
	case playerNavTabEPG:
		a.mountPlayerEPG(w, closeWindow)
	case playerNavTabCast:
		a.mountPlayerCast(w, closeWindow)
	case playerNavTabRoutes:
		a.mountPlayerCompanionWindow(w, playerNavWindowTitleKey(tab), "pw-nav-routes-scroll", closeWindow, func() {
			a.renderPlayerRoutesDrawer(a.currentPlayerRoutes())
		})
	case playerNavTabChannels:
		a.mountPlayerCompanionWindow(w, playerNavWindowTitleKey(tab), "pw-nav-channels-scroll", closeWindow, func() {
			a.renderPlayerChannelListDrawer(w)
		})
	default:
		a.mountPlayerInfo(w, closeWindow)
	}
}
