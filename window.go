package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
)

const (
	fallbackWindowWidth  = 1080
	fallbackWindowHeight = 680

	minWindowWidth  = 720
	minWindowHeight = 480
	maxInitWidth    = 1280
	maxInitHeight   = 820
	minInitWidth    = 880
	minInitHeight   = 560

	sidebarTargetRatio = 0.1618
	minInitSidebarW    = float32(160)
	maxInitSidebarW    = float32(200)
	minSidebarWidth    = float32(148)
	maxSidebarWidth    = float32(260)

	macTitleBarHeight = 52
	winTitleBarHeight = 48

	// Player window geometry. Both the open-time options and the Mini-mode
	// exit path use these so leaving Mini mode returns to exactly the size the
	// window opened with instead of drifting a few pixels larger.
	playerWindowWidth     = 960
	playerWindowHeight    = 540
	playerWindowMinWidth  = 640
	playerWindowMinHeight = 360

	// Compact Mini-mode bounds. The window follows the stream aspect inside
	// these limits so 4:3 and portrait channels are not letterboxed into a
	// fixed 16:9 frame; the default is the historical 480x270 window.
	playerMiniDefaultWidth  = 480
	playerMiniDefaultHeight = 270
	playerMiniMinWidth      = 440
	playerMiniMinHeight     = 250
	playerMiniMaxWidth      = 640
	playerMiniMaxHeight     = 360

	// Config-form window bounds. MinWidth is wide enough for the longest field
	// row labels plus their inputs; at 520 the URL row clipped on Windows.
	configFormWidth     = 680
	configFormHeight    = 560
	configFormMinWidth  = 580
	configFormMinHeight = 460
)

// playerMiniUnmaximizeFallbackDelay bounds how long a deferred Mini transition
// waits for the platform's OnUnmaximize. A platform that drops the callback (or
// ignores Unmaximize) would otherwise leave pendingMiniAfterUnmaximize set and
// wedge the player in a maximized window that ignores every Mini toggle.
var playerMiniUnmaximizeFallbackDelay = 500 * time.Millisecond

func platformTitleBarHeight() int {
	if runtime.GOOS == "darwin" {
		return macTitleBarHeight
	}
	return winTitleBarHeight
}

func platformTrafficLightPosition() *mygo.Point {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return &mygo.Point{X: 16, Y: 19}
}

func resolvedTitleBarHeight(bar ui.TitleBar) float32 {
	if bar.Height > 0 {
		return bar.Height
	}
	return float32(platformTitleBarHeight())
}

func (a *app) toggleShortcutHint() string {
	b := a.shortcutReg().BindingFor("main.toggle_sidebar")
	hint := b.DisplayString()
	altSidebar := ShortcutBinding{Mods: ui.Cmd | ui.Alt, Key: ui.KeyS}
	if hint != "" && b != altSidebar && a.isShortcutBindingFreeInScope(ScopeMain, altSidebar) {
		hint += " / " + altSidebar.DisplayString()
	}
	return hint
}

func evenInt(v float64) int {
	n := int(math.Round(v))
	if n%2 != 0 {
		n--
	}
	return n
}

func initialWindowSize(workArea mygo.Rectangle) (int, int) {
	if workArea.Width <= 0 || workArea.Height <= 0 {
		return fallbackWindowWidth, fallbackWindowHeight
	}

	w := evenInt(float64(workArea.Width) * 0.74)
	h := evenInt(float64(workArea.Height) * 0.80)

	w = max(minInitWidth, min(maxInitWidth, w))
	h = max(minInitHeight, min(maxInitHeight, h))

	ratio := float64(w) / float64(h)
	if ratio < 1.45 {
		h = evenInt(float64(w) / 1.55)
	} else if ratio > 1.75 {
		w = evenInt(float64(h) * 1.62)
	}

	maxFitW := min(workArea.Width, max(minWindowWidth, evenInt(float64(workArea.Width)*0.88)))
	maxFitH := min(workArea.Height, max(minWindowHeight, evenInt(float64(workArea.Height)*0.86)))
	minFitW := min(minWindowWidth, workArea.Width)
	minFitH := min(minWindowHeight, workArea.Height)

	w = max(minFitW, min(maxFitW, w))
	h = max(minFitH, min(maxFitH, h))
	return w, h
}

func initialSidebarWidth(winWidth int) float32 {
	w := float32(evenInt(float64(winWidth) * sidebarTargetRatio))
	if w < minInitSidebarW {
		return minInitSidebarW
	}
	if w > maxInitSidebarW {
		return maxInitSidebarW
	}
	return w
}

// clampIntToRange clamps v into [lo, hi]; an inverted range collapses to lo.
func clampIntToRange(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	return max(lo, min(hi, v))
}

// playerMiniSizeForVideoAspect picks the compact window size for the stream
// aspect so 4:3 and portrait channels keep a usable picture instead of heavy
// letterboxing inside a fixed 16:9 frame. Unknown or implausible dimensions
// keep the historical 480x270 Mini window.
func playerMiniSizeForVideoAspect(videoW, videoH int) (int, int) {
	if videoW <= 0 || videoH <= 0 {
		return playerMiniDefaultWidth, playerMiniDefaultHeight
	}
	ratio := float64(videoW) / float64(videoH)
	if ratio < 0.5 || ratio > 3.0 {
		return playerMiniDefaultWidth, playerMiniDefaultHeight
	}
	// Start from the default width, then fit both edges into the compact
	// limits, recomputing the other edge after each clamp.
	h := clampIntToRange(int(math.Round(float64(playerMiniDefaultWidth)/ratio)), playerMiniMinHeight, playerMiniMaxHeight)
	w := clampIntToRange(int(math.Round(float64(h)*ratio)), playerMiniMinWidth, playerMiniMaxWidth)
	h = clampIntToRange(int(math.Round(float64(w)/ratio)), playerMiniMinHeight, playerMiniMaxHeight)
	return w, h
}

// displayWorkAreasOverride lets tests inject synthetic multi-monitor work areas
// without a live screen module; nil uses mygo.Screen.Displays().
var displayWorkAreasOverride func() []mygo.Rectangle

// connectedDisplayWorkAreas returns the work area of every connected display.
// It is empty before App.Run and in headless tests, where the screen module is
// unavailable; callers then leave bounds untouched.
func connectedDisplayWorkAreas() (areas []mygo.Rectangle) {
	if displayWorkAreasOverride != nil {
		return displayWorkAreasOverride()
	}
	if !mygo.App.IsReady() {
		return nil
	}
	defer func() {
		if recover() != nil {
			areas = nil
		}
	}()
	for _, d := range mygo.Screen.Displays() {
		if d.WorkArea.Width > 0 && d.WorkArea.Height > 0 {
			areas = append(areas, d.WorkArea)
		}
	}
	return areas
}

// clampRectToWorkAreas keeps r fully inside the connected displays: it shrinks
// r only when it exceeds the chosen work area and moves it just enough to be
// visible. Without work areas r is returned unchanged.
func clampRectToWorkAreas(r mygo.Rectangle, areas []mygo.Rectangle) mygo.Rectangle {
	if len(areas) == 0 || r.Width <= 0 || r.Height <= 0 {
		return r
	}
	area := bestWorkAreaFor(r, areas)
	if area.Width <= 0 || area.Height <= 0 {
		return r
	}
	r.Width = min(r.Width, area.Width)
	r.Height = min(r.Height, area.Height)
	r.X = clampIntToRange(r.X, area.X, area.X+(area.Width-r.Width))
	r.Y = clampIntToRange(r.Y, area.Y, area.Y+(area.Height-r.Height))
	return r
}

// bestWorkAreaFor picks the valid work area that overlaps r the most. A window
// saved on a display that is no longer connected has no overlap, so the nearest
// valid display by center distance wins instead. Junk zero/negative-size areas
// are skipped, and overlap/distance math uses float64 to avoid signed int
// overflow on extreme coordinates.
func bestWorkAreaFor(r mygo.Rectangle, areas []mygo.Rectangle) mygo.Rectangle {
	var best mygo.Rectangle
	bestOverlap := 0.0
	rx1, ry1 := float64(r.X), float64(r.Y)
	rx2, ry2 := rx1+float64(r.Width), ry1+float64(r.Height)
	for _, area := range areas {
		if area.Width <= 0 || area.Height <= 0 {
			continue
		}
		ax1, ay1 := float64(area.X), float64(area.Y)
		ax2, ay2 := ax1+float64(area.Width), ay1+float64(area.Height)
		ow := min(ax2, rx2) - max(ax1, rx1)
		oh := min(ay2, ry2) - max(ay1, ry1)
		if ow > 0 && oh > 0 {
			if overlap := ow * oh; overlap > bestOverlap {
				best, bestOverlap = area, overlap
			}
		}
	}
	if bestOverlap > 0 {
		return best
	}
	rcx := rx1 + float64(r.Width)/2
	rcy := ry1 + float64(r.Height)/2
	bestDist := math.Inf(1)
	found := false
	for _, area := range areas {
		if area.Width <= 0 || area.Height <= 0 {
			continue
		}
		dx := float64(area.X) + float64(area.Width)/2 - rcx
		dy := float64(area.Y) + float64(area.Height)/2 - rcy
		if dist := math.Hypot(dx, dy); !found || dist < bestDist {
			best, bestDist, found = area, dist, true
		}
	}
	return best
}

// clampBoundsToWorkArea fits b inside a connected display's work area. It is a
// no-op when no display is available (headless tests, before App.Run), so
// window geometry helpers stay safe to call at any time.
func (a *app) clampBoundsToWorkArea(b mygo.Rectangle) mygo.Rectangle {
	return clampRectToWorkAreas(b, connectedDisplayWorkAreas())
}

// fitWindowSizeToWorkArea shrinks an initial window's width/height (and its
// min size constraints) so a newly centered window fits inside workArea with a
// small margin rather than pushing its titlebar above Y=0 on scaled laptop
// displays (e.g. Windows 11 at 150-200% DPI). An empty workArea leaves the
// requested dimensions unchanged.
func fitWindowSizeToWorkArea(width, height, minW, minH int, workArea mygo.Rectangle) (w, h, mw, mh int) {
	w, h, mw, mh = width, height, minW, minH
	if workArea.Width <= 0 || workArea.Height <= 0 {
		return w, h, mw, mh
	}
	marginW := min(24, workArea.Width/16)
	marginH := min(24, workArea.Height/12)
	maxW := max(1, workArea.Width-marginW)
	maxH := max(1, workArea.Height-marginH)
	if w > maxW {
		w = maxW
	}
	if h > maxH {
		h = maxH
	}
	if mw > maxW {
		mw = maxW
	}
	if mh > maxH {
		mh = maxH
	}
	if w > 0 && mw > w {
		mw = w
	}
	if h > 0 && mh > h {
		mh = h
	}
	return w, h, mw, mh
}

// targetDisplayWorkArea returns the work area of the display currently hosting
// mainWin (or the primary display when mainWin is absent). Empty in headless
// tests or before App.Run.
func (m *windowManager) targetDisplayWorkArea() mygo.Rectangle {
	areas := connectedDisplayWorkAreas()
	if len(areas) == 0 {
		return mygo.Rectangle{}
	}
	var mainWin *mygo.Window
	if m != nil {
		m.mu.Lock()
		mainWin = m.mainWin
		m.mu.Unlock()
	}
	if mainWin != nil && !mainWin.IsDestroyed() {
		if b := mainWin.Bounds(); b.Width > 0 && b.Height > 0 {
			return bestWorkAreaFor(b, areas)
		}
	}
	if mygo.App.IsReady() {
		if primary := mygo.Screen.PrimaryDisplay().WorkArea; primary.Width > 0 && primary.Height > 0 {
			return primary
		}
	}
	return areas[0]
}

// windowScope names the native windows a queued UI dispatch dirties. Bursts of
// player-only ticks, scan-progress updates or settings edits then repaint just
// the windows they can actually change instead of every open window.
type windowScope uint8

const (
	winScopeMain windowScope = 1 << iota
	winScopePlayer
	winScopeSettings
	winScopeQuick
	winScopeScan
	winScopeBrowser
	winScopeSplit
)

const (
	winScopeNone windowScope = 0
	winScopeAll              = winScopeMain | winScopePlayer | winScopeSettings |
		winScopeQuick | winScopeScan | winScopeBrowser | winScopeSplit
)

// dispatchEntry is one queued UI callback together with the uiChange bits its
// model commit publishes. The worker drains a whole batch into one main-thread
// hop and one coalesced publication of the union of these bits.
type dispatchEntry struct {
	fn      func()
	changes uiChange
	quietFn func() uiChange
}

// playerMiniAction is what togglePlayerMiniMode does for the current state.
type playerMiniAction uint8

const (
	// playerMiniEnterNow enters Mini mode immediately (window is not fullscreen).
	playerMiniEnterNow playerMiniAction = iota
	// playerMiniDeferUntilFullScreenExit exits fullscreen first; the mini
	// transition runs from OnLeaveFullScreen once macOS finished its animation.
	playerMiniDeferUntilFullScreenExit
	// playerMiniCancelPending drops a deferred mini transition when the user
	// toggles again before fullscreen has exited.
	playerMiniCancelPending
	// playerMiniExit restores the pre-mini bounds and pin state.
	playerMiniExit
)

// playerMiniToggleAction decides the transition for togglePlayerMiniMode.
// Mini mode itself wins over a pending deferred transition, which in turn
// wins over fullscreen, so a second toggle always cancels the first one.
func playerMiniToggleAction(miniMode, pendingAfterFullScreenExit, fullScreen bool) playerMiniAction {
	switch {
	case miniMode:
		return playerMiniExit
	case pendingAfterFullScreenExit:
		return playerMiniCancelPending
	case fullScreen:
		return playerMiniDeferUntilFullScreenExit
	default:
		return playerMiniEnterNow
	}
}

// playerWindowTitle resolves the player window title, falling back to the
// localized app-player name when callers pass a blank channel title.
func playerWindowTitle(lang, title string) string {
	if strings.TrimSpace(title) == "" {
		return i18n.T(lang, "饼干TV 播放器")
	}
	for _, locale := range i18n.SupportedLanguages() {
		suffix := " — " + i18n.TForLang(locale.Code, desktopAppName)
		if name, ok := strings.CutSuffix(title, suffix); ok {
			return name + " — " + i18n.T(lang, desktopAppName)
		}
	}
	return title
}

// defaultConfigFormTitle localizes the generic config-form window title used
// when the caller opens the form without a specific title.
func defaultConfigFormTitle(lang string) string {
	return i18n.T(lang, "配置")
}

// configFormTitleKeyForApp returns the canonical i18n key for the active
// add/edit config form mode so retitleOpenWindows can re-translate the window
// title whenever the UI language changes.
func configFormTitleKeyForApp(a *app, explicitTitle string) string {
	if a != nil {
		if a.editCfgModalOpen {
			return "修改配置"
		}
		if a.addModalOpen {
			keys := []string{
				"添加订阅配置",
				"粘贴导入本地配置",
				"添加空白配置",
				"添加聚合配置",
				"添加 Xtream Codes",
				"添加 Stalker Portal",
			}
			if a.addTabIndex >= 0 && a.addTabIndex < len(keys) {
				return keys[a.addTabIndex]
			}
			return keys[0]
		}
	}
	if strings.TrimSpace(explicitTitle) == "" {
		return "配置"
	}
	return ""
}

type windowManager struct {
	dropCancel          map[windowScope]context.CancelFunc
	progressByScope     map[windowScope]scopedWindowProgress
	progressOrder       uint64
	progressPendingSync bool
	mu                  sync.Mutex
	mainWin             *mygo.Window
	playerWin           *mygo.Window
	// Legacy per-tab companion slots stay for builds/tests that still wire
	// them; the live UI uses the single playerNavWin below.
	playerInfoWin         *mygo.Window
	playerEPGWin          *mygo.Window
	playerCastWin         *mygo.Window
	playerNavWin          *mygo.Window
	playerNavExpected     mygo.Rectangle
	playerNavExpectedSet  bool
	playerNavSyncPending  bool
	playerNavSyncing      bool
	quickWin              *mygo.Window
	settingsWin           *mygo.Window
	scanWin               *mygo.Window
	configFormWin         *mygo.Window
	configFormTitleKey    string
	browserWin            *mygo.Window
	splitWin              *mygo.Window
	mainWinGen            uint64
	quickWinGen           uint64
	playerMiniSavedBounds mygo.Rectangle
	playerMiniHasBounds   bool
	playerMiniPrevPinned  bool
	// A maximized player is restored to its normal bounds while in Mini mode.
	playerMiniWasMaximized bool
	// pendingMiniAfterFullScreenExit defers the Mini-mode resize until macOS
	// finished its asynchronous fullscreen-exit animation; sizing the window
	// mid-animation lets the exit completion clobber the 480x270 bounds.
	pendingMiniAfterFullScreenExit bool
	// GTK reports unmaximize asynchronously. Wait until the window has
	// returned to its normal state before reading or changing its bounds.
	pendingMiniAfterUnmaximize bool
	// playerMiniUnmaximizeTimer finishes a deferred Mini transition when the
	// platform never delivers OnUnmaximize (or leaves IsMaximized reporting true
	// after Unmaximize), which would otherwise wedge Mini mode forever.
	playerMiniUnmaximizeTimer    *time.Timer
	playerMiniUnmaximizeTimerGen uint64
	// playerStateOverride replaces the player's stored normal bounds when a
	// close/minimize path cannot rely on the window-state capture (CH2 #4).
	playerStateOverride            mygo.WindowState
	playerStateOverrideSet         bool
	playerStateOverridePostRestore bool
	playerStateOverrideClamped     mygo.Rectangle
	playerStateOverrideHasClamped  bool
	// playerLastNormalState caches the last normal-mode WindowState seen from
	// MyGo (including Windows mixed-DPI PixelX/Y/Width/Height), so closing from
	// Mini mode preserves native pixel bounds instead of discarding them.
	playerLastNormalState    mygo.WindowState
	playerLastNormalStateSet bool
	// playerFullScreenFromMini records that fullscreen was entered straight
	// from Mini mode. The mini layout and pin state are cleared immediately so
	// fullscreen never renders mini chrome; the pre-mini bounds stay saved and
	// are restored when fullscreen exits.
	playerFullScreenFromMini bool
	// playerMaximizedFromMini records that the player maximized straight out of
	// Mini mode. Win32's restored rect and MyGo's cached normal state still hold
	// the compact Mini bounds until the window unmaximizes and restores
	// playerMaximizedFromMiniBounds.
	playerMaximizedFromMini       bool
	playerMaximizedFromMiniBounds mygo.Rectangle
	playerRestoringFromMiniMax    bool
	app                           *app
	sidebarItem                   *mygo.MenuItem
	browserSidebarItem            *mygo.MenuItem
	playerSidebarItem             *mygo.MenuItem
	splitSidebarItem              *mygo.MenuItem
	darwinBrowserMenu             bool
	darwinPlayerMenu              bool

	dispatchMu     sync.Mutex
	dispatchQueue  []dispatchEntry
	dispatchWake   chan struct{}
	dispatchClosed bool
	// dispatchRunner runs a batch on the UI thread; tests inject a synchronous
	// runner, production leaves it nil and uses mygo.RunOnMain.
	dispatchRunner func(func())

	// lastForegroundFocus starts the cooldown that throttles the app-foreground
	// pass a window focus can trigger (see handleWindowFocus).
	lastForegroundFocus time.Time

	playerMiniWindowOverride playerMiniWindow   // headless tests
	playerFocusOverride      func(*mygo.Window) // headless tests

	// System tray state & injectable headless test hooks (tray.go).
	quitting           atomic.Bool
	trayMu             sync.Mutex
	tray               trayAdapter
	trayInitErr        error
	trayClickOff       func()
	trayMenuSnap       trayMenuSnapshot
	traySnapSet        bool
	trayMainHidden     atomic.Bool
	trayFactory        trayFactory
	trayOSFn           func() string
	trayReadyFn        func() bool
	trayQuitFn         func()
	trayMainStateFn    func() (visible, minimized bool)
	trayHideMainFn     func()
	trayRestoreMainFn  func()
	trayShowPlayerFn   func()
	trayOpenSettingsFn func()
}

func (m *windowManager) isDispatchClosed() bool {
	m.dispatchMu.Lock()
	closed := m.dispatchClosed
	m.dispatchMu.Unlock()
	return closed
}

// closeDispatch stops accepting new UI dispatches, drops queued callbacks, and
// closes the dispatch worker wake channel so background tasks cannot race with
// app shutdown or post-App.Run teardown.
func (m *windowManager) closeDispatch() {
	m.dispatchMu.Lock()
	if m.dispatchClosed {
		m.dispatchMu.Unlock()
		return
	}
	m.dispatchClosed = true
	m.dispatchQueue = nil
	if m.dispatchWake != nil {
		close(m.dispatchWake)
	}
	// The worker may be waiting in RunOnMain, including when quit runs on
	// that same thread. It exits after the main loop drains its last batch.
	m.dispatchMu.Unlock()
	m.mu.Lock()
	m.pendingMiniAfterUnmaximize = false
	m.stopPlayerMiniUnmaximizeTimerLocked()
	m.mu.Unlock()
}

// setDispatchRunner installs the main-thread runner used by the dispatch
// worker. Tests pass a synchronous function; production never calls this.
func (m *windowManager) setDispatchRunner(run func(func())) {
	m.dispatchMu.Lock()
	m.dispatchRunner = run
	m.dispatchMu.Unlock()
}

// enqueueDispatch schedules model-only work on the UI thread. It publishes no
// change bits; view-facing callbacks use enqueueDispatchUI.
func (m *windowManager) enqueueDispatch(fn func()) {
	m.enqueueDispatchUI(0, fn)
}

// enqueueDispatchUI schedules fn and the uiChange bits its commit publishes.
// Calls are FIFO; the worker drains everything currently queued in one batch,
// runs the batch on the main thread, then publishes the union of the batch's
// bits once.
func (m *windowManager) enqueueDispatchUI(changes uiChange, fn func()) {
	if fn == nil && changes == 0 {
		return
	}
	if fn == nil {
		fn = func() {}
	}
	m.enqueueDispatchEntry(dispatchEntry{fn: fn, changes: changes})
}

// enqueueDispatchUIQuiet schedules fn on the UI thread in the same FIFO queue,
// publishing only the uiChange bits fn returns. Returning zero runs fn without
// publishing anything.
func (m *windowManager) enqueueDispatchUIQuiet(fn func() uiChange) {
	if fn == nil {
		return
	}
	m.enqueueDispatchEntry(dispatchEntry{quietFn: fn})
}

func (m *windowManager) enqueueDispatchEntry(entry dispatchEntry) {
	m.dispatchMu.Lock()
	if m.dispatchClosed {
		m.dispatchMu.Unlock()
		return
	}
	if m.dispatchWake == nil {
		m.dispatchWake = make(chan struct{}, 1)
		wake := m.dispatchWake
		go func() {
			for range wake {
				for {
					batch := m.takeDispatchBatch()
					if len(batch) == 0 {
						break
					}
					m.runDispatchBatch(batch)
				}
			}
		}()
	}
	m.dispatchQueue = append(m.dispatchQueue, entry)
	select {
	case m.dispatchWake <- struct{}{}:
	default:
	}
	m.dispatchMu.Unlock()
}

// takeDispatchBatch swaps out every queued callback. Draining under one lock
// keeps FIFO order and makes the batch atomic with respect to new enqueues.
func (m *windowManager) takeDispatchBatch() []dispatchEntry {
	m.dispatchMu.Lock()
	defer m.dispatchMu.Unlock()
	if m.dispatchClosed || len(m.dispatchQueue) == 0 {
		return nil
	}
	batch := m.dispatchQueue
	m.dispatchQueue = nil
	return batch
}

// runDispatchBatch executes one batch in a single main-thread hop and then
// publishes the union of the uiChange bits once. Quiet entries contribute the
// bits they return. A panicking callback is logged and the rest of the batch
// still runs.
func (m *windowManager) runDispatchBatch(batch []dispatchEntry) {
	if len(batch) == 0 {
		return
	}
	m.runDispatchOnMain(func() {
		var dirty uiChange
		for _, entry := range batch {
			if m.isDispatchClosed() {
				return
			}
			if entry.quietFn != nil {
				dirty |= runQuietDispatchCallback(entry.quietFn)
			} else if entry.fn != nil {
				runDispatchCallback(entry.fn)
				dirty |= entry.changes
			}
		}
		if m.isDispatchClosed() || dirty == 0 || m.app == nil {
			return
		}
		runDispatchCallback(func() { m.app.publishUI(dirty) })
	})
}

// runDispatchOnMain runs fn through the injected test runner, or through
// mygo.RunOnMain in the real app.
func (m *windowManager) runDispatchOnMain(fn func()) {
	m.dispatchMu.Lock()
	run := m.dispatchRunner
	m.dispatchMu.Unlock()
	if run != nil {
		run(fn)
		return
	}
	mygo.RunOnMain(fn)
}

// runDispatchCallback isolates one callback panic so a single bad UI update
// cannot stall every later dispatch in the batch.
func runDispatchCallback(fn func()) (ran bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("kankan: UI dispatch callback panicked: %v", r)
		}
	}()
	fn()
	return true
}

// runQuietDispatchCallback isolates one quiet callback panic and returns the
// uiChange bits it published (zero on panic).
func runQuietDispatchCallback(fn func() uiChange) (changes uiChange) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("kankan: UI quiet dispatch callback panicked: %v", r)
			changes = 0
		}
	}()
	return fn()
}

// bindAppHooks installs app-lifetime hooks so Settings, Quick Play, Player, and async workers
// stay safe and strictly FIFO-ordered on the UI thread even when the main window is closed and reopened.
func (m *windowManager) lockedWindow(slot **mygo.Window) *mygo.Window {
	m.mu.Lock()
	defer m.mu.Unlock()
	return *slot
}

func (m *windowManager) bindAppHooks() {
	registerWindowManager(m.app, m)
	m.app.setWindowHooks(windowHooks{
		dispatch:        m.enqueueDispatch,
		dispatchUI:      m.enqueueDispatchUI,
		dispatchUIQuiet: m.enqueueDispatchUIQuiet,
		dispatchSync: func(fn func()) (ran bool) {
			if fn == nil || m.isDispatchClosed() {
				return false
			}
			m.runDispatchOnMain(func() {
				if !m.isDispatchClosed() {
					ran = runDispatchCallback(fn)
				}
			})
			return ran
		},
		mainWin:     func() *mygo.Window { return m.lockedWindow(&m.mainWin) },
		playerWin:   func() *mygo.Window { return m.lockedWindow(&m.playerWin) },
		quickWin:    func() *mygo.Window { return m.lockedWindow(&m.quickWin) },
		settingsWin: m.settingsWindow,
		mainWinGen: func() uint64 {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.mainWinGen
		},
		quickWinGen: func() uint64 {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.quickWinGen
		},
		openPlayer:             func() { m.openPlayerWindow() },
		openPlayerInfo:         func() { m.openPlayerInfoWindow() },
		openPlayerEPG:          func() { m.openPlayerEPGWindow() },
		openPlayerCast:         func() { m.openPlayerCastWindow() },
		openPlayerNav:          m.openPlayerNavWindow,
		redockPlayerNav:        m.redockPlayerNavWindow,
		isPlayerNavVisible:     m.playerNavWindowState,
		closePlayerCompanions:  m.closePlayerCompanionWindows,
		togglePlayerFullScreen: m.togglePlayerFullScreen,
		togglePlayerMiniMode:   m.togglePlayerMiniMode,
		openQuick:              func() { m.openQuickPlayWindow() },
		closeQuick:             m.closeQuickPlayWindow,
		openSettings:           func() { m.openSettingsWindow() },
		openScan:               func() { m.openScanWindow() },
		closeScan:              m.closeScanWindow,
		openBrowser:            func() { m.openBrowserWindow() },
		closeBrowser:           m.closeBrowserWindow,
		openSplit:              func() { m.openSplitWindow() },
		closeSplit:             m.closeSplitWindow,
		openConfigForm:         func(title string) { m.openConfigFormWindow(title) },
		closeConfigForm:        m.closeConfigFormWindow,
		focusMain:              func() { m.openMainWindow() },
		setPlayerTitle:         m.setPlayerWindowTitle,
	})
}

// windowManagers indexes each live window manager by its app, so Settings can
// refresh the OS menu bar and every open window title after a language change
// without main.go having to wire another callback.
var windowManagers sync.Map // *app -> *windowManager

func registerWindowManager(a *app, m *windowManager) {
	if a == nil || m == nil {
		return
	}
	windowManagers.Store(a, m)
}

// unregisterWindowManager drops an app's manager. Called by shutdown() and tests
// so no *app reference lingers in windowManagers after teardown.
func unregisterWindowManager(a *app) {
	if a == nil {
		return
	}
	windowManagers.Delete(a)
}

// notifyLanguageChanged synchronizes MyGo's native locale override and rebuilds
// the localized OS chrome (menu bar and native window titles) of a's window
// manager in the language just chosen.
func notifyLanguageChanged(a *app) {
	if a == nil {
		return
	}
	a.applyNativeLocale(false)
	if v, ok := windowManagers.Load(a); ok {
		if m, _ := v.(*windowManager); m != nil {
			// Choosing 跟随系统 must re-read the OS locale: the setting alone
			// resolves to the locale seeded at startup (or the one the last
			// OnLocaleChanged set), which goes stale when the OS language
			// changed while an explicit language was selected (BUG-105).
			m.seedRuntimeSystemLocale()
			m.refreshLocalizedChrome()
		}
	}
}

// rebuildOSMenuBar rebuilds the native menu bar. Tests set it to observe a
// language refresh without touching the platform backend; nil means setupMenu.
// It stays a nil-default hook so the var initializer creates no dependency cycle
// through setupMenu → Settings window view → language refresh.
var rebuildOSMenuBar func(m *windowManager)

// rebuildMenuBar rebuilds the OS menu bar through the test hook or, in
// production, m.setupMenu.
func rebuildMenuBar(m *windowManager) {
	if rebuildOSMenuBar != nil {
		rebuildOSMenuBar(m)
		return
	}
	m.setupMenu()
}

// windowTitleApplier applies a window title. Tests set it to record retitles
// without native windows; nil means SetTitle on a live window.
var windowTitleApplier func(w *mygo.Window, title string)

// windowButtonsThemeApplier applies a per-window caption button theme. Tests
// set it to observe theme chrome updates without native windows.
var windowButtonsThemeApplier func(w *mygo.Window, theme mygo.ThemeSource)

// windowButtonsAppearanceApplier sets the native window appearance that colors
// a window's title bar, its traffic lights and the fullscreen title bar macOS
// slides down on hover. MyGo's SetWindowButtonsTheme is a no-op on macOS, where
// only the window's appearance reaches those system-drawn pieces. It reports
// false when the window has no native handle yet.
var windowButtonsAppearanceApplier func(w *mygo.Window, theme mygo.ThemeSource) bool

// windowCloseApplier closes a window from menu commands. Tests set it to
// observe Close Window routing without a native backend.
var windowCloseApplier func(w *mygo.Window)

// windowMenuApplier and appMenuApplier apply per-window and application-wide
// menu bars. Tests set them to verify Windows/Linux per-window SetMenu
// isolation without creating native OS windows; nil calls SetMenu directly.
var (
	windowMenuApplier func(w *mygo.Window, menu *mygo.Menu)
	appMenuApplier    func(menu *mygo.Menu)
)

// focusedWindowProvider returns the currently focused window. Tests may
// override it; nil uses mygo.FocusedWindow when the native app is ready.
var focusedWindowProvider func() *mygo.Window

// quickPlayWindowOpener opens the Quick Play window from menu actions. Tests
// set it to observe Quick Play routing without creating native windows.
var quickPlayWindowOpener func(m *windowManager)

// applyWindowTitle applies a title to a live window through the test hook or,
// in production, Window.SetTitle.
func applyWindowTitle(w *mygo.Window, title string) {
	if w == nil || w.IsDestroyed() {
		return
	}
	if windowTitleApplier != nil {
		windowTitleApplier(w, title)
		return
	}
	w.SetTitle(title)
}

func applyWindowButtonsTheme(w *mygo.Window, theme mygo.ThemeSource) {
	if w == nil || w.IsDestroyed() {
		return
	}
	if windowButtonsThemeApplier != nil {
		windowButtonsThemeApplier(w, theme)
		return
	}
	if windowButtonsAppearanceApplier != nil && windowButtonsAppearanceApplier(w, theme) {
		return
	}
	w.SetWindowButtonsTheme(theme)
}

func applyWindowClose(w *mygo.Window) {
	if w == nil || w.IsDestroyed() {
		return
	}
	if windowCloseApplier != nil {
		windowCloseApplier(w)
		return
	}
	w.Close()
}

func applyWindowMenu(w *mygo.Window, menu *mygo.Menu) {
	if w == nil || w.IsDestroyed() {
		return
	}
	if windowMenuApplier != nil {
		windowMenuApplier(w, menu)
		return
	}
	w.SetMenu(menu)
}

func applyApplicationMenu(menu *mygo.Menu) {
	if appMenuApplier != nil {
		appMenuApplier(menu)
		return
	}
	mygo.App.SetMenu(menu)
}

// applyThemeChrome keeps all 5 always-dark windows' native caption buttons on
// ThemeDark (light glyphs on dark backgrounds) even when the app or OS switches
// to Light mode.
func (m *windowManager) applyThemeChrome() {
	if m == nil {
		return
	}
	m.mu.Lock()
	darkWins := []*mygo.Window{
		m.playerWin,
		m.playerNavWin,
		m.playerInfoWin,
		m.playerEPGWin,
		m.playerCastWin,
		m.splitWin,
	}
	m.mu.Unlock()
	for _, w := range darkWins {
		applyWindowButtonsTheme(w, mygo.ThemeDark)
	}
}

func (a *app) currentSplitWindow() *mygo.Window {
	if a == nil {
		return nil
	}
	v, ok := windowManagers.Load(a)
	if !ok {
		return nil
	}
	m, _ := v.(*windowManager)
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.splitWin
}

// refreshLocalizedChrome rebuilds the OS menu bar and retitles every open window
// in the current language. The menu bar belongs to the OS, so the rebuild runs on
// the main thread; a repaint follows so the windows show their new labels.
func (m *windowManager) refreshLocalizedChrome() {
	if m == nil || m.app == nil {
		return
	}
	m.runDispatchOnMain(func() {
		if m.app == nil {
			return
		}
		rebuildMenuBar(m)
		m.refreshTrayMenu(true)
		m.retitleOpenWindows()
		// The views follow the language through their appearance projection.
		m.app.publishUI(changeAppearance | changeShortcuts)
	})
}

// retitleOpenWindows updates the native title of every open window to the current
// language. The player keeps its channel title while a named channel overrides it.
func (m *windowManager) retitleOpenWindows() {
	if m == nil || m.app == nil {
		return
	}
	lang := m.app.settings.language
	m.mu.Lock()
	mainWin := m.mainWin
	quickWin, scanWin, settingsWin := m.quickWin, m.scanWin, m.settingsWin
	configFormWin, configFormTitleKey := m.configFormWin, m.configFormTitleKey
	browserWin, splitWin := m.browserWin, m.splitWin
	infoWin, epgWin, castWin := m.playerInfoWin, m.playerEPGWin, m.playerCastWin
	navWin := m.playerNavWin
	playerWin := m.playerWin
	m.mu.Unlock()
	navTab := m.app.playerNavTab

	if mainWin != nil {
		applyWindowTitle(mainWin, i18n.T(lang, "饼干TV"))
	}

	if configFormWin != nil {
		if liveKey := configFormTitleKeyForApp(m.app, ""); m.app.editCfgModalOpen || m.app.addModalOpen {
			configFormTitleKey = liveKey
		} else if configFormTitleKey == "" {
			configFormTitleKey = "配置"
		}
		applyWindowTitle(configFormWin, i18n.T(lang, configFormTitleKey))
	}

	for _, w := range []struct {
		win   *mygo.Window
		title string
	}{
		{quickWin, i18n.T(lang, "快速播放")},
		{scanWin, i18n.T(lang, "扫源工具")},
		{settingsWin, i18n.T(lang, "设置")},
		{browserWin, i18n.T(lang, "网页嗅探浏览器")},
		{splitWin, i18n.T(lang, "多画面分屏")},
		{navWin, playerNavWindowTitle(lang, navTab)},
		{infoWin, i18n.T(lang, "频道信息")},
		{epgWin, i18n.T(lang, "节目单")},
		{castWin, i18n.T(lang, "投电视")},
	} {
		if w.win != nil {
			applyWindowTitle(w.win, w.title)
		}
	}
	if playerWin != nil {
		applyWindowTitle(playerWin, playerWindowTitle(lang, playerChannelWindowTitle(m.app.player.channel)))
	}
}

// windowsForScope returns the live windows a scope covers. Player scope
// includes the companion panels; the config form belongs to Main, matching
// windowKindScope(windowConfigForm) == winScopeMain, so a Settings-scope
// progress report never paints onto it.
func (m *windowManager) windowsForScope(scope windowScope) []*mygo.Window {
	m.mu.Lock()
	defer m.mu.Unlock()
	var wins []*mygo.Window
	if scope&winScopeMain != 0 {
		wins = append(wins, m.mainWin, m.configFormWin)
	}
	if scope&winScopePlayer != 0 {
		wins = append(wins, m.playerWin, m.playerNavWin, m.playerInfoWin, m.playerEPGWin, m.playerCastWin)
	}
	if scope&winScopeSettings != 0 {
		wins = append(wins, m.settingsWin)
	}
	if scope&winScopeQuick != 0 {
		wins = append(wins, m.quickWin)
	}
	if scope&winScopeScan != 0 {
		wins = append(wins, m.scanWin)
	}
	if scope&winScopeBrowser != 0 {
		wins = append(wins, m.browserWin)
	}
	if scope&winScopeSplit != 0 {
		wins = append(wins, m.splitWin)
	}
	return wins
}

// trackWindowVisibility wires the native visibility listeners of one window
// generation. The gate registered before the view mounts drops the window's
// projection subscriptions while it is hidden or minimized; the projection
// watches catch up from the current revision when it shows again.
func (m *windowManager) trackWindowVisibility(w *mygo.Window, kind windowKind, gate *ui.Signal[bool]) {
	if w == nil || gate == nil {
		return
	}
	w.OnRestore(func() { gate.Set(w.IsMinimized()) })
	w.OnShow(func() {
		gate.Set(w.IsMinimized())
		// A native call during registration can show the window before
		// its other listeners are attached.
		m.syncWindowProgressTo(w)
	})
	w.OnHide(func() { gate.Set(true) })
	w.OnMinimize(func() { gate.Set(true) })
	w.OnFocus(func() {
		gate.Set(w.IsMinimized())
		m.handleWindowFocus(w, time.Now())
	})
	w.OnClosed(func() {
		if m.app != nil {
			m.app.clearWindowNativeHidden(kind, gate)
		}
	})
}

// foregroundFocusCooldown throttles the app-foreground pass a window focus can
// trigger. Alt+Tab or a taskbar click onto the app must re-validate the guide
// and kick due auto-refreshes, but moving between two kankan windows (the main
// window and the player, the settings window and a config form) must not probe
// the guide on every hop (BUG-101).
const foregroundFocusCooldown = 5 * time.Second

// handleWindowFocus runs on the main thread when w gains keyboard focus. On
// Windows and Linux, focus also runs the app-foreground coordinator with a
// cooldown.
func (m *windowManager) handleWindowFocus(w *mygo.Window, now time.Time) {
	if m == nil || w == nil {
		return
	}
	if runtime.GOOS == "darwin" {
		m.syncMenuForWindowFocus()
		return
	}
	if m.app == nil {
		return
	}
	if !m.claimForegroundFocus(now) {
		return
	}
	m.app.handleAppForeground(now)
}

// claimForegroundFocus reports whether a focus event at now may run the
// app-foreground pass, and starts the cooldown when it may.
//
// It is a pure cooldown rather than an edge (from no focus to focus) because
// the old window's blur arrives before the new window's focus on Windows and
// Linux: an edge would re-arm on every hop between two of the app's own
// windows, which is exactly the repeated guide probe the cooldown prevents.
func (m *windowManager) claimForegroundFocus(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.lastForegroundFocus.IsZero() && now.Sub(m.lastForegroundFocus) < foregroundFocusCooldown {
		return false
	}
	m.lastForegroundFocus = now
	return true
}

// settingsWindow returns the live settings window, if one is open.
func (m *windowManager) settingsWindow() *mygo.Window {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settingsWin
}

// setPlayerWindowTitle retitles the native player window, falling back to the
// localized app-player name when title is blank.
func (m *windowManager) setPlayerWindowTitle(title string) {
	title = playerWindowTitle(m.app.settings.language, title)
	m.mu.Lock()
	win := m.playerWin
	m.mu.Unlock()
	if win != nil && !win.IsDestroyed() {
		win.SetTitle(title)
	}
}

func (m *windowManager) resolveMenuTargetWindow(win *mygo.Window) *mygo.Window {
	if win != nil {
		return win
	}
	if focusedWindowProvider != nil {
		return focusedWindowProvider()
	}
	if mygo.App.IsReady() {
		return mygo.FocusedWindow()
	}
	return nil
}

func (m *windowManager) isWindowTarget(slot **mygo.Window, win *mygo.Window) (*mygo.Window, bool) {
	if m == nil {
		return nil, false
	}
	w := m.lockedWindow(slot)
	if w == nil || w.IsDestroyed() {
		return nil, false
	}
	if target := m.resolveMenuTargetWindow(win); target != nil {
		return w, target == w
	}
	if mygo.App.IsReady() && w.IsFocused() {
		return w, true
	}
	return nil, false
}

func (m *windowManager) isBrowserWindowTarget(win *mygo.Window) (*mygo.Window, bool) {
	return m.isWindowTarget(&m.browserWin, win)
}

var browserAddressBarShortcut = ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyL}

func isBrowserAddressBarAccelerator(accel, goos string) bool {
	if strings.EqualFold(accel, browserAddressBarShortcut.MenuAccelerator()) {
		return true
	}
	return goos != "darwin" && strings.EqualFold(accel, "Ctrl+L")
}

func (m *windowManager) isBrowserWindowFocused() bool {
	_, ok := m.isBrowserWindowTarget(nil)
	return ok
}

func (m *windowManager) isPlayerWindowTarget(win *mygo.Window) (*mygo.Window, bool) {
	return m.isWindowTarget(&m.playerWin, win)
}

func (m *windowManager) isPlayerWindowFocused() bool {
	_, ok := m.isPlayerWindowTarget(nil)
	return ok
}

// focusBrowserAddressBar focuses and selects the built-in browser address bar
// when the browser window is active (including when focus sits inside WebView2
// or WKWebView and Cmd/Ctrl+L arrives via the native menu accelerator).
func (m *windowManager) focusBrowserAddressBar(win *mygo.Window) bool {
	if m == nil || m.app == nil {
		return false
	}
	bw, isBrowser := m.isBrowserWindowTarget(win)
	if !isBrowser {
		return false
	}
	st := m.app.browserState()
	if tab := st.activeTab(); tab != nil {
		st.addressFocus = tab.id
	}
	st.addressHandle.SelectAll()
	if mygo.App.IsReady() && bw != nil && !bw.IsDestroyed() {
		bw.Focus()
	}
	browserSurfaceFocus(bw)
	m.app.publishUI(changeBrowserPage)
	return true
}

// handleQuickPlayMenuClick always opens Quick Play, even when the built-in
// browser window is active. The browser's CmdOrCtrl+L address-bar shortcut is
// bound to its own menu item so direct menu clicks and remapped Quick Play
// chords never get diverted to the address bar.
func (m *windowManager) handleQuickPlayMenuClick(_ *mygo.Window) {
	if m == nil || m.app == nil {
		return
	}
	m.app.quickPlayError = ""
	if quickPlayWindowOpener != nil {
		quickPlayWindowOpener(m)
		return
	}
	m.openQuickPlayWindow()
}

// handleCloseWindowMenuClick routes CmdOrCtrl+W: when the browser window is
// focused (even with focus inside WebView2) and has multiple open tabs, close
// only the active tab; otherwise close the focused window.
func (m *windowManager) handleCloseWindowMenuClick(win *mygo.Window) {
	if m == nil {
		return
	}
	target := m.resolveMenuTargetWindow(win)
	if m.app != nil {
		if bw, isBrowser := m.isBrowserWindowTarget(target); isBrowser {
			if m.app.closeActiveBrowserTab(m.app.browserState()) {
				m.app.publishUI(changeBrowserTabs | changeBrowserPage)
				return
			}
			if target == nil {
				target = bw
			}
		}
	}
	applyWindowClose(target)
}

func (m *windowManager) toggleFocusedWindowFullScreen(win *mygo.Window) {
	win = m.resolveMenuTargetWindow(win)
	if win == nil || win.IsDestroyed() {
		return
	}
	m.mu.Lock()
	player := m.playerWin
	m.mu.Unlock()
	if win == player {
		m.app.togglePlayerFullScreen()
		return
	}
	win.ToggleFullScreen()
}

func (a *app) playerFullscreenF11Available() bool {
	reg := a.shortcutReg()
	_, taken := reg.FindConflict(ScopePlayer, ShortcutBinding{Key: ui.KeyF11}, "player.toggle_fullscreen")
	return !taken && !reg.BindingFor("player.toggle_fullscreen").IsEmpty()
}

func (m *windowManager) menuOwnsPlayerF11(goos string) bool {
	a := m.app
	if goos == "darwin" || a == nil || a.shortcutRecordingID != "" || !a.playerFullscreenF11Available() {
		return false
	}
	return a.isShortcutBindingFreeInScope(ScopeMain, ShortcutBinding{Key: ui.KeyF11})
}

func (m *windowManager) buildApplicationMenuItems(lang, goos string) []*mygo.MenuItem {
	browserMenu := goos == "darwin" && m.isBrowserWindowFocused()
	playerMenu := goos == "darwin" && !browserMenu && m.isPlayerWindowFocused()
	return m.buildApplicationMenuItemsForContext(lang, goos, browserMenu, playerMenu, false)
}

func (m *windowManager) buildBrowserWindowMenuItems(lang, goos string) []*mygo.MenuItem {
	return m.buildApplicationMenuItemsForContext(lang, goos, true, false, false)
}

func (m *windowManager) buildPlayerWindowMenuItems(lang, goos string) []*mygo.MenuItem {
	return m.buildApplicationMenuItemsForContext(lang, goos, false, true, false)
}

func (m *windowManager) buildSplitWindowMenuItems(lang, goos string) []*mygo.MenuItem {
	return m.buildApplicationMenuItemsForContext(lang, goos, false, false, true)
}

type menuActionSpec struct {
	id, label, actionID, fixedAccel string
	click                           func(*mygo.MenuItem, *mygo.Window)
}

func (m *windowManager) buildApplicationMenuItemsForContext(lang, goos string, browserMenu, playerMenu, splitMenu bool) []*mygo.MenuItem {
	m.mu.Lock()
	hasMainWin := m.mainWin != nil
	m.mu.Unlock()

	recording := m.app != nil && m.app.shortcutRecordingID != ""
	var playerClaimed map[string]struct{}
	if !recording && m.app != nil && (goos != "darwin" || playerMenu) {
		playerClaimed = m.app.playerClaimedMenuAccelerators(goos)
	}
	menuAccelFor := func(actionID string) string {
		if recording || m.app == nil || (splitMenu && actionID == "main.toggle_sidebar") {
			return ""
		}
		b := m.app.shortcutReg().BindingFor(actionID)
		if !b.IsMenuAcceleratorEligible() {
			return ""
		}
		accel := b.MenuAccelerator()
		canon := canonicalMenuAccelerator(accel, goos)
		if splitMenu && canon == "f11" {
			return ""
		}
		if _, taken := playerClaimed[canon]; canon != "" && taken {
			return ""
		}
		if browserMenu && isBrowserAddressBarAccelerator(accel, goos) {
			return ""
		}
		return accel
	}
	makeAction := func(sp menuActionSpec) *mygo.MenuItem {
		accel := sp.fixedAccel
		if sp.actionID != "" {
			accel = menuAccelFor(sp.actionID)
		}
		return &mygo.MenuItem{ID: sp.id, Label: i18n.T(lang, sp.label), Accelerator: accel, Click: sp.click}
	}
	items := make(map[string]*mygo.MenuItem, 6)
	for _, sp := range []menuActionSpec{
		{"about-binggantv", "关于 饼干TV", "", "", func(*mygo.MenuItem, *mygo.Window) { m.showAboutPanel() }},
		{"open-settings", "设置…", "main.open_settings", "", func(*mygo.MenuItem, *mygo.Window) { m.openSettingsWindow() }},
		{"open-quick-play", "打开播放地址…", "main.open_quick_play", "", func(_ *mygo.MenuItem, win *mygo.Window) { m.handleQuickPlayMenuClick(win) }},
		{"open-browser", "网页嗅探浏览器", "main.open_browser", "", func(*mygo.MenuItem, *mygo.Window) { m.openBrowserFromMenu() }},
		{"open-split", "多画面分屏", "main.open_split", "", func(*mygo.MenuItem, *mygo.Window) { m.openSplitFromMenu() }},
		{"close-window", "关闭窗口", "", "CmdOrCtrl+W", func(_ *mygo.MenuItem, win *mygo.Window) { m.handleCloseWindowMenuClick(win) }},
	} {
		items[sp.id] = makeAction(sp)
	}

	sidebarItem := &mygo.MenuItem{
		ID:          "toggle-sidebar",
		Label:       i18n.T(lang, "显示侧边栏"),
		Type:        mygo.MenuItemCheckbox,
		Checked:     !m.app.collapsed,
		Disabled:    !hasMainWin,
		Accelerator: menuAccelFor("main.toggle_sidebar"),
		Click:       func(item *mygo.MenuItem, _ *mygo.Window) { m.toggleSidebarFromMenu(item) },
	}
	sidebarItem.SetEnabled(hasMainWin)
	switch {
	case browserMenu && goos != "darwin":
		m.browserSidebarItem = sidebarItem
	case playerMenu && goos != "darwin":
		m.playerSidebarItem = sidebarItem
	case splitMenu && goos != "darwin":
		m.splitSidebarItem = sidebarItem
	default:
		m.sidebarItem = sidebarItem
	}

	var focusAddressItem *mygo.MenuItem
	if browserMenu {
		addrAccel := browserAddressBarShortcut.MenuAccelerator()
		if recording {
			addrAccel = ""
		}
		focusAddressItem = makeAction(menuActionSpec{
			id: "focus-browser-address", label: "地址栏", fixedAccel: addrAccel,
			click: func(_ *mygo.MenuItem, win *mygo.Window) { m.focusBrowserAddressBar(win) },
		})
	}
	compactMenu := func(entries ...*mygo.MenuItem) []*mygo.MenuItem {
		out := make([]*mygo.MenuItem, 0, len(entries))
		for _, it := range entries {
			if it != nil {
				out = append(out, it)
			}
		}
		return out
	}
	when := func(cond bool, it *mygo.MenuItem) *mygo.MenuItem {
		if cond {
			return it
		}
		return nil
	}

	isDarwin := goos == "darwin"
	fileSub := compactMenu(
		items["open-quick-play"], focusAddressItem,
		mygo.Separator(), items["open-browser"], items["open-split"],
		when(!isDarwin, mygo.Separator()), when(!isDarwin, items["open-settings"]),
		mygo.Separator(), items["close-window"],
		when(!isDarwin, mygo.Separator()), when(!isDarwin, &mygo.MenuItem{Role: mygo.RoleQuit}),
	)
	editMenu := &mygo.MenuItem{Role: mygo.RoleEditMenu}
	windowMenu := &mygo.MenuItem{Role: mygo.RoleWindowMenu}
	fullScreen := &mygo.MenuItem{Role: mygo.RoleToggleFullScreen}
	if !isDarwin {
		redoAccel := "Shift+CmdOrCtrl+Z"
		if goos == "windows" {
			redoAccel = "Ctrl+Y"
		}
		editMenu.Submenu = []*mygo.MenuItem{
			{Role: mygo.RoleUndo}, {Role: mygo.RoleRedo, Accelerator: redoAccel}, mygo.Separator(),
			{Role: mygo.RoleCut}, {Role: mygo.RoleCopy}, {Role: mygo.RolePaste}, {Role: mygo.RoleDelete}, mygo.Separator(),
			{Role: mygo.RoleSelectAll},
		}
		// An explicit submenu retains MyGo's localized Window label and prevents
		// its default Close role from taking the File menu's accelerator.
		windowMenu.Submenu = []*mygo.MenuItem{{Role: mygo.RoleMinimize}}
		f11Accel := ""
		if m.menuOwnsPlayerF11(goos) {
			f11Accel = "F11"
		}
		fullScreen = &mygo.MenuItem{
			Label:       strings.TrimSuffix(i18n.T(lang, "全屏 (F)"), " (F)"),
			Accelerator: f11Accel,
			Click:       func(_ *mygo.MenuItem, win *mygo.Window) { m.toggleFocusedWindowFullScreen(win) },
		}
	}
	return compactMenu(
		when(isDarwin, &mygo.MenuItem{
			Label: i18n.T(lang, "饼干TV"),
			Submenu: []*mygo.MenuItem{
				items["about-binggantv"], mygo.Separator(), items["open-settings"], mygo.Separator(),
				{Role: mygo.RoleServices}, mygo.Separator(),
				{Role: mygo.RoleHide}, {Role: mygo.RoleHideOthers}, {Role: mygo.RoleUnhide}, mygo.Separator(),
				{Role: mygo.RoleQuit},
			},
		}),
		&mygo.MenuItem{Label: i18n.T(lang, "文件"), Submenu: fileSub},
		editMenu,
		&mygo.MenuItem{Label: i18n.T(lang, "显示"), Submenu: []*mygo.MenuItem{sidebarItem, mygo.Separator(), fullScreen}},
		windowMenu,
		when(!isDarwin, &mygo.MenuItem{ID: "help-menu", Label: i18n.T(lang, "帮助"), Submenu: []*mygo.MenuItem{items["about-binggantv"]}}),
	)
}

// canonicalMenuAccelerator normalizes an Electron/MyGo accelerator string for
// goos so collisions such as "CmdOrCtrl+Y" vs "Ctrl+Y" on Windows or
// "CmdOrCtrl+Shift+Z" vs "Shift+CmdOrCtrl+Z" are detected reliably.
func canonicalMenuAccelerator(accel, goos string) string {
	raw := strings.TrimSpace(accel)
	if raw == "" {
		return ""
	}
	var parts []string
	switch {
	case raw == "+":
		parts = []string{"+"}
	case strings.HasSuffix(raw, "++"):
		parts = append(strings.Split(raw[:len(raw)-2], "+"), "+")
	default:
		parts = strings.Split(raw, "+")
	}
	var hasCmd, hasCtrl, hasAlt, hasShift bool
	for i, part := range parts {
		tok := strings.ToLower(strings.TrimSpace(part))
		if tok == "" {
			return ""
		}
		if i < len(parts)-1 {
			switch tok {
			case "cmd", "command", "super", "meta", "win":
				hasCmd = true
			case "ctrl", "control":
				hasCtrl = true
			case "cmdorctrl", "commandorcontrol":
				if goos == "darwin" {
					hasCmd = true
				} else {
					hasCtrl = true
				}
			case "alt", "option", "altgr":
				hasAlt = true
			case "shift":
				hasShift = true
			default:
				return ""
			}
			continue
		}
		switch tok {
		case "plus":
			tok = "+"
		case "return":
			tok = "enter"
		case "esc":
			tok = "escape"
		case "del":
			tok = "delete"
		case "ins":
			tok = "insert"
		case "spacebar":
			tok = "space"
		}
		var out []string
		if hasCmd {
			out = append(out, "cmd")
		}
		if hasCtrl {
			out = append(out, "ctrl")
		}
		if hasAlt {
			out = append(out, "alt")
		}
		if hasShift {
			out = append(out, "shift")
		}
		out = append(out, tok)
		return strings.Join(out, "+")
	}
	return ""
}

// stripConflictingRoleAccelerators clears default accelerators on standard
// MyGo role items (such as Edit -> Redo's Ctrl+Y on Windows or Window ->
// Minimize's CmdOrCtrl+M) whenever an app-owned menu item or an active Player
// shortcut explicitly claims that same accelerator. On Windows, MyGo's menu
// builder populates its accelerator dispatch map in traversal order, so a later
// Edit/Window role item would otherwise overwrite a File menu shortcut like
// Quick Play; on macOS, AppKit's global mainMenu performKeyEquivalent would
// intercept the chord before the focused Player window sees it.
func walkMenuItems(list []*mygo.MenuItem, skipHidden bool, fn func(*mygo.MenuItem)) {
	for _, item := range list {
		if item == nil || (skipHidden && item.Hidden) {
			continue
		}
		fn(item)
		walkMenuItems(item.Submenu, skipHidden, fn)
	}
}

func stripConflictingRoleAccelerators(items []*mygo.MenuItem, goos string, extraClaimed ...map[string]struct{}) {
	claimed := make(map[string]struct{})
	for _, extra := range extraClaimed {
		for key := range extra {
			if key != "" {
				claimed[key] = struct{}{}
			}
		}
	}
	walkMenuItems(items, true, func(item *mygo.MenuItem) {
		if item.Role == "" && item.Accelerator != "" {
			if key := canonicalMenuAccelerator(item.Accelerator, goos); key != "" {
				claimed[key] = struct{}{}
			}
		}
	})
	if len(claimed) == 0 {
		return
	}
	walkMenuItems(items, false, func(item *mygo.MenuItem) {
		if item.Role != "" && item.Accelerator != "" {
			if key := canonicalMenuAccelerator(item.Accelerator, goos); key != "" {
				if _, conflict := claimed[key]; conflict {
					item.SetAccelerator("")
				}
			}
		}
	})
}

func buildMenuForOS(items []*mygo.MenuItem, goos string, extraClaimed ...map[string]struct{}) *mygo.Menu {
	menu := mygo.NewMenu(items)
	if goos == "darwin" && runtime.GOOS == "windows" {
		// mygo.NewMenu populates RoleRedo ("Ctrl+Y") and RoleQuit ("") from
		// runtime.GOOS on Windows. Normalize to macOS defaults when building a
		// darwin menu on a Windows host (e.g. cross-OS unit tests).
		walkMenuItems(menu.Items(), false, func(item *mygo.MenuItem) {
			switch item.Role {
			case mygo.RoleRedo:
				if item.Accelerator == "Ctrl+Y" {
					item.SetAccelerator("Shift+CmdOrCtrl+Z")
				}
			case mygo.RoleQuit:
				if item.Accelerator == "" {
					item.SetAccelerator("Cmd+Q")
				}
			}
		})
	}
	stripConflictingRoleAccelerators(menu.Items(), goos, extraClaimed...)
	return menu
}

func (m *windowManager) roleYieldAccelerators(goos string, playerMenu bool) map[string]struct{} {
	if m == nil || m.app == nil || m.app.shortcutRecordingID != "" {
		return nil
	}
	if goos != "darwin" || playerMenu {
		return m.app.playerClaimedMenuAccelerators(goos)
	}
	return nil
}

func (m *windowManager) buildApplicationMenu(lang, goos string) *mygo.Menu {
	browserMenu := goos == "darwin" && m.isBrowserWindowFocused()
	playerMenu := goos == "darwin" && !browserMenu && m.isPlayerWindowFocused()
	items := m.buildApplicationMenuItemsForContext(lang, goos, browserMenu, playerMenu, false)
	return buildMenuForOS(items, goos, m.roleYieldAccelerators(goos, playerMenu))
}

func (m *windowManager) buildBrowserWindowMenu(lang, goos string) *mygo.Menu {
	return buildMenuForOS(m.buildBrowserWindowMenuItems(lang, goos), goos)
}

func (m *windowManager) applyBrowserWindowMenu(win *mygo.Window, lang, goos string) {
	if m == nil || win == nil || win.IsDestroyed() || goos == "darwin" {
		return
	}
	applyWindowMenu(win, m.buildBrowserWindowMenu(lang, goos))
}

func (m *windowManager) buildPlayerWindowMenu(lang, goos string) *mygo.Menu {
	return buildMenuForOS(m.buildPlayerWindowMenuItems(lang, goos), goos, m.roleYieldAccelerators(goos, true))
}

func (m *windowManager) applyPlayerWindowMenu(win *mygo.Window, lang, goos string) {
	if m == nil || win == nil || win.IsDestroyed() || goos == "darwin" {
		return
	}
	applyWindowMenu(win, m.buildPlayerWindowMenu(lang, goos))
}

func (m *windowManager) buildSplitWindowMenu(lang, goos string) *mygo.Menu {
	var splitYield map[string]struct{}
	if m != nil && m.app != nil && m.app.shortcutRecordingID == "" && goos != "darwin" {
		splitYield = map[string]struct{}{"f11": {}}
	}
	return buildMenuForOS(m.buildSplitWindowMenuItems(lang, goos), goos, m.roleYieldAccelerators(goos, false), splitYield)
}

func (m *windowManager) applySplitWindowMenu(win *mygo.Window, lang, goos string) {
	if m == nil || win == nil || win.IsDestroyed() || goos == "darwin" {
		return
	}
	applyWindowMenu(win, m.buildSplitWindowMenu(lang, goos))
}

func (m *windowManager) syncMenuForWindowFocusForOS(goos string) bool {
	if m == nil || m.app == nil || goos != "darwin" {
		return false
	}
	if rebuildOSMenuBar == nil && !mygo.App.IsReady() {
		return false
	}
	browserFocused := m.isBrowserWindowFocused()
	playerFocused := !browserFocused && m.isPlayerWindowFocused()
	m.mu.Lock()
	changed := m.darwinBrowserMenu != browserFocused || m.darwinPlayerMenu != playerFocused
	if changed && rebuildOSMenuBar != nil {
		m.darwinBrowserMenu = browserFocused
		m.darwinPlayerMenu = playerFocused
	}
	m.mu.Unlock()
	if !changed {
		return false
	}
	rebuildMenuBar(m)
	return true
}

func (m *windowManager) syncMenuForWindowFocus() {
	m.syncMenuForWindowFocusForOS(runtime.GOOS)
}

func (m *windowManager) syncMenuForBrowserFocus() {
	m.syncMenuForWindowFocus()
}

func (m *windowManager) setupMenu() {
	m.setupMenuForOS(runtime.GOOS)
}

func (m *windowManager) setupMenuForOS(goos string) {
	lang := m.app.settings.language
	browserMenu := goos == "darwin" && m.isBrowserWindowFocused()
	playerMenu := goos == "darwin" && !browserMenu && m.isPlayerWindowFocused()
	topMenus := m.buildApplicationMenuItemsForContext(lang, goos, browserMenu, playerMenu, false)
	m.mu.Lock()
	if goos == "darwin" {
		m.darwinBrowserMenu = browserMenu
		m.darwinPlayerMenu = playerMenu
	}
	bw := m.browserWin
	pw := m.playerWin
	sw := m.splitWin
	m.mu.Unlock()

	menu := buildMenuForOS(topMenus, goos, m.roleYieldAccelerators(goos, playerMenu))
	applyApplicationMenu(menu)
	if goos != "darwin" {
		if bw != nil && !bw.IsDestroyed() {
			m.applyBrowserWindowMenu(bw, lang, goos)
		}
		if pw != nil && !pw.IsDestroyed() {
			m.applyPlayerWindowMenu(pw, lang, goos)
		}
		if sw != nil && !sw.IsDestroyed() {
			m.applySplitWindowMenu(sw, lang, goos)
		}
	}
	if m.app != nil && (m.app.isLiveUI() || mygo.App.IsReady()) {
		m.setupDockMenu()
		m.setupJumpList()
	}
}

// toggleSidebarFromMenu applies the 显示侧边栏 menu choice: the sidebar hides when
// the item is unchecked. Repaints Main and Settings so any open Settings window
// reflects the live sidebar state without redrawing player/scan/quick windows.
func (m *windowManager) toggleSidebarFromMenu(item *mygo.MenuItem) {
	if m == nil || m.app == nil {
		return
	}
	// A modal owns the window it covers: the global sidebar accelerator must not
	// toggle behind a Settings confirmation/sub-sheet/update-log/FAQ dialog or a
	// main-window page modal. Restore the check state so the menu still mirrors
	// the sidebar.
	if m.modalBlocksSidebarMenu() {
		if item != nil {
			item.SetChecked(!m.app.collapsed)
		}
		return
	}
	m.mu.Lock()
	win := m.mainWin
	m.mu.Unlock()
	if win == nil || win.IsDestroyed() {
		if item != nil {
			item.SetChecked(!m.app.collapsed)
		}
		return
	}
	checked := item != nil && item.Checked
	m.app.setCollapsed(!checked)
}

// modalBlocksSidebarMenu reports whether the focused window currently shows a
// modal that must swallow the sidebar accelerator. Settings dialogs are checked
// on the Settings window only; the main window's page modals block the toggle
// the same way they block the other layout menu actions.
func (m *windowManager) modalBlocksSidebarMenu() bool {
	if m == nil || m.app == nil {
		return false
	}
	focused := m.resolveMenuTargetWindow(nil)
	m.mu.Lock()
	settingsWin := m.settingsWin
	m.mu.Unlock()
	if focused != nil && settingsWin != nil && focused == settingsWin {
		return m.app.settingsConfirmationOpen() || m.app.settingsSubSheet != "" || m.app.updateLogModalOpen || m.app.faqModalOpen || m.app.backupScopeOpen
	}
	return m.app.pageModalOpen()
}

func (m *windowManager) forEachSidebarItem(fn func(*mygo.MenuItem)) {
	for _, item := range []*mygo.MenuItem{m.sidebarItem, m.browserSidebarItem, m.playerSidebarItem, m.splitSidebarItem} {
		if item != nil {
			fn(item)
		}
	}
}

func (m *windowManager) syncSidebarMenu(collapsed bool) {
	m.forEachSidebarItem(func(item *mygo.MenuItem) { item.SetChecked(!collapsed) })
}

func (m *windowManager) openWindowFromMenu(open func() *mygo.Window) {
	if m == nil || m.app == nil {
		return
	}
	if m.app.pageModalOpen() {
		m.app.focusMainWindow()
		return
	}
	open()
}

func (m *windowManager) openBrowserFromMenu() { m.openWindowFromMenu(m.openBrowserWindow) }

func (m *windowManager) openSplitFromMenu() { m.openWindowFromMenu(m.openSplitWindow) }

type secondaryWindowSurface interface {
	SetTitle(string)
	Restore()
	Show()
	Focus()
	Invalidate()
}

// Use the same presentation path when a form, tool or Settings window is reused.
var secondarySurfaceFor = func(w *mygo.Window) secondaryWindowSurface { return w }

func (m *windowManager) presentSecondaryWindow(win *mygo.Window, title string) {
	surface := secondarySurfaceFor(win)
	surface.SetTitle(title)
	surface.Restore()
	surface.Show()
	surface.Focus()
}

type managedWindowSpec struct {
	slot                **mygo.Window
	kind                windowKind
	title               string
	width, height       int
	minWidth, minHeight int
	stateKey            string
	vibrancy            mygo.Vibrancy
	backgroundColor     string
	standardTitleBar    bool
	autoHideMenuBar     bool
	darkButtons         bool
	view                func()
	viewWithClose       func(closeFn func())
	onExistingLocked    func(*mygo.Window)
	onExisting          func(*mygo.Window)
	beforeCreateLocked  func()
	beforeCreate        func()
	afterStoreLocked    func(*mygo.Window)
	setup               func(*mygo.Window)
	onClosedLocked      func()
	onClosed            func()
	onClosedAlways      func()
	afterListeners      func(*mygo.Window)
}

func bindWindowHiddenHooks(win *mygo.Window, notify func(bool)) {
	win.OnMinimize(func() { notify(true) })
	win.OnHide(func() { notify(true) })
	win.OnRestore(func() { notify(false) })
	win.OnShow(func() { notify(false) })
}

func (m *windowManager) closeManagedWindow(slot **mygo.Window) {
	if win := m.lockedWindow(slot); win != nil {
		win.Close()
	}
}

func (m *windowManager) openManagedWindow(spec managedWindowSpec) *mygo.Window {
	m.mu.Lock()
	if *spec.slot != nil {
		win := *spec.slot
		if spec.onExistingLocked != nil {
			spec.onExistingLocked(win)
		}
		m.mu.Unlock()
		m.presentSecondaryWindow(win, spec.title)
		if spec.onExisting != nil {
			spec.onExisting(win)
		}
		return win
	}
	if spec.beforeCreateLocked != nil {
		spec.beforeCreateLocked()
	}
	m.mu.Unlock()

	if spec.beforeCreate != nil {
		spec.beforeCreate()
	}

	var win *mygo.Window
	content := ui.View(spec.view)
	if spec.viewWithClose != nil {
		content = ui.View(func() {
			spec.viewWithClose(func() {
				if win != nil {
					win.Close()
				}
			})
		})
	}
	minW, minH := spec.minWidth, spec.minHeight
	if minW == 0 && minH == 0 {
		if sz, ok := windowStateMinSizes[spec.stateKey]; ok {
			minW, minH = sz.width, sz.height
		}
	}
	w, h, minW, minH := fitWindowSizeToWorkArea(spec.width, spec.height, minW, minH, m.targetDisplayWorkArea())
	bg := spec.backgroundColor
	if bg == "" {
		bg = "light-dark(#f8f8f8, #000000)"
	}
	opts := mygo.WindowOptions{
		Title:           spec.title,
		Width:           w,
		Height:          h,
		MinWidth:        minW,
		MinHeight:       minH,
		StateKey:        spec.stateKey,
		AutoHideMenuBar: spec.autoHideMenuBar,
		Vibrancy:        spec.vibrancy,
		BackgroundColor: bg,
		Content:         content,
	}
	if !spec.standardTitleBar {
		opts.TitleBarStyle = mygo.TitleBarHiddenInset
		opts.TitleBarHeight = platformTitleBarHeight()
		opts.TrafficLightPosition = platformTrafficLightPosition()
	}

	gate := m.app.registerWindowNativeHidden(spec.kind, false)
	win = mygo.NewWindow(opts)

	// Store the window and register every listener before any native call:
	// MyGo's settleShow shows a NewWindow window on the first method reaching
	// the platform, and OnShow/first frame would otherwise run while *spec.slot is nil.
	m.mu.Lock()
	*spec.slot = win
	if spec.afterStoreLocked != nil {
		spec.afterStoreLocked(win)
	}
	m.mu.Unlock()
	m.trackWindowVisibility(win, spec.kind, gate)
	if spec.setup != nil {
		spec.setup(win)
	}
	win.OnClosed(func() {
		m.mu.Lock()
		closed := *spec.slot == win
		if closed {
			*spec.slot = nil
			if spec.onClosedLocked != nil {
				spec.onClosedLocked()
			}
		}
		m.mu.Unlock()
		if closed && spec.onClosed != nil {
			spec.onClosed()
		}
		if spec.onClosedAlways != nil {
			spec.onClosedAlways()
		}
	})
	clampRestoredBounds := func() {
		if win.IsDestroyed() || win.IsMaximized() || win.IsFullScreen() {
			return
		}
		if b := win.Bounds(); b.Width > 0 && b.Height > 0 {
			if clamped := m.app.clampBoundsToWorkArea(b); clamped != b {
				win.SetBounds(clamped)
			}
		}
	}
	win.OnUnmaximize(clampRestoredBounds)
	win.OnLeaveFullScreen(clampRestoredBounds)
	if spec.afterListeners != nil {
		spec.afterListeners(win)
	}
	if spec.darkButtons {
		applyWindowButtonsTheme(win, mygo.ThemeDark)
	}
	clampRestoredBounds()
	return win
}

func (m *windowManager) openQuickPlayWindow() *mygo.Window {
	return m.openManagedWindow(managedWindowSpec{
		slot:               &m.quickWin,
		kind:               windowQuick,
		title:              i18n.T(m.app.settings.language, "快速播放"),
		width:              640,
		height:             700,
		stateKey:           "quick-play-window",
		view:               m.app.quickPlayWindowView,
		beforeCreateLocked: func() { m.quickWinGen++ },
		setup: func(win *mygo.Window) {
			win.OnFileDrop(func(e *mygo.FileDropEvent) { m.handleQuickPlayWindowFileDrop(e) })
		},
		onClosedLocked: func() {
			m.cancelDrop(winScopeQuick)
			m.quickWinGen++
		},
		onClosedAlways: func() {
			if m.app != nil {
				m.app.nextQuickProbeSeq()
				m.app.setQuickLinkProbe(modalLinkProbe{})
			}
		},
	})
}

func (m *windowManager) closeQuickPlayWindow() { m.closeManagedWindow(&m.quickWin) }

func (m *windowManager) openScanWindow() *mygo.Window {
	return m.openManagedWindow(managedWindowSpec{
		slot:             &m.scanWin,
		kind:             windowScan,
		title:            i18n.T(m.app.settings.language, "扫源工具"),
		width:            900,
		height:           600,
		stateKey:         "scan-window",
		standardTitleBar: true,
		autoHideMenuBar:  true,
		view:             m.app.scanWindowView,
		onClosed: func() {
			m.app.stopScanTool()
			m.app.scanModalOpen = false
		},
	})
}

func (m *windowManager) closeScanWindow() { m.closeManagedWindow(&m.scanWin) }

// openBrowserWindow opens (or refocuses) the built-in sniffer browser window.
// The browser runtime attaches right after creation so its tabs can build their
// web views for the first frame.
func (m *windowManager) openBrowserWindow() *mygo.Window {
	return m.openManagedWindow(managedWindowSpec{
		slot:       &m.browserWin,
		kind:       windowBrowser,
		title:      i18n.T(m.app.settings.language, "网页嗅探浏览器"),
		width:      1120,
		height:     740,
		stateKey:   "browser-window",
		view:       m.app.browserWindowView,
		onExisting: func(*mygo.Window) { m.app.wakeBrowserSniffer() },
		setup: func(win *mygo.Window) {
			m.app.attachBrowserWindow(win)
			if runtime.GOOS == "darwin" {
				win.OnFocus(func() { m.syncMenuForBrowserFocus() })
				win.OnBlur(func() { m.syncMenuForBrowserFocus() })
			} else {
				m.applyBrowserWindowMenu(win, m.app.settings.language, runtime.GOOS)
			}
			bindWindowHiddenHooks(win, func(bool) { m.app.wakeBrowserSniffer() })
		},
		onClosedLocked: func() { m.browserSidebarItem = nil },
		onClosed: func() {
			m.app.closeBrowserRuntime()
			m.syncMenuForBrowserFocus()
		},
	})
}

func (m *windowManager) closeBrowserWindow() { m.closeManagedWindow(&m.browserWin) }

// openSplitWindow opens (or refocuses) the independent multi-view window. The
// first slot is seeded from the main player before the first frame, without
// touching main-player playback.
func (m *windowManager) openSplitWindow() *mygo.Window {
	return m.openManagedWindow(managedWindowSpec{
		slot:            &m.splitWin,
		kind:            windowSplit,
		title:           i18n.T(m.app.settings.language, "多画面分屏"),
		width:           1160,
		height:          700,
		stateKey:        "split-window",
		backgroundColor: "#0B0C0E",
		darkButtons:     true,
		view:            m.app.splitWindowView,
		beforeCreate:    m.app.seedSplitSlotFromCurrentPlayer,
		setup:           func(win *mygo.Window) { bindWindowHiddenHooks(win, m.app.notifyDesktopSplitWindowHidden) },
		onClosedLocked:  func() { m.splitSidebarItem = nil },
		onClosed: func() {
			m.app.notifyDesktopSplitWindowHidden(false)
			m.app.closeSplitRuntime()
		},
		afterListeners: func(win *mygo.Window) {
			m.app.notifyDesktopSplitWindowHidden(false)
			if runtime.GOOS != "darwin" {
				m.applySplitWindowMenu(win, m.app.settings.language, runtime.GOOS)
			}
		},
	})
}

func (m *windowManager) closeSplitWindow() { m.closeManagedWindow(&m.splitWin) }

// exitSplitWindowFullScreen leaves the split window's native fullscreen and
// reports whether it did. Escape uses it so a fullscreen multi-view exits one
// layer at a time, matching the single player, instead of closing outright.
func (m *windowManager) exitSplitWindowFullScreen() bool {
	win := m.lockedWindow(&m.splitWin)
	if win == nil || win.IsDestroyed() || !win.IsFullScreen() {
		return false
	}
	win.SetFullScreen(false)
	return true
}

func (m *windowManager) toggleSplitWindowFullScreen() bool {
	win := m.lockedWindow(&m.splitWin)
	if win == nil || win.IsDestroyed() {
		return false
	}
	win.ToggleFullScreen()
	return true
}

func (m *windowManager) openConfigFormWindow(title string) *mygo.Window {
	titleKey := configFormTitleKeyForApp(m.app, title)
	if strings.TrimSpace(title) == "" {
		title = defaultConfigFormTitle(m.app.settings.language)
	}
	return m.openManagedWindow(managedWindowSpec{
		slot:             &m.configFormWin,
		kind:             windowConfigForm,
		title:            title,
		width:            configFormWidth,
		height:           configFormHeight,
		minWidth:         configFormMinWidth,
		minHeight:        configFormMinHeight,
		stateKey:         "config-form-window",
		view:             m.app.configFormWindowView,
		onExistingLocked: func(*mygo.Window) { m.configFormTitleKey = titleKey },
		afterStoreLocked: func(*mygo.Window) { m.configFormTitleKey = titleKey },
		onClosedLocked:   func() { m.configFormTitleKey = "" },
		onClosed:         m.clearConfigFormWindowTransientState,
	})
}

// clearConfigFormWindowTransientState clears add/edit form flags, link probes, and any
// armed duplicate-config confirmation so closing the form window never leaks stale alerts.
func (m *windowManager) clearConfigFormWindowTransientState() {
	if m == nil || m.app == nil {
		return
	}
	a := m.app
	a.addModalOpen = false
	a.addModalBusy = false
	a.addModalGen++
	a.editCfgModalOpen = false
	a.resetConfigFormTransientState()
	a.publishUI(changeModal)
}

func (m *windowManager) closeConfigFormWindow() { m.closeManagedWindow(&m.configFormWin) }

func (m *windowManager) openSettingsWindow() *mygo.Window {
	return m.openManagedWindow(managedWindowSpec{
		slot:     &m.settingsWin,
		kind:     windowSettings,
		title:    i18n.T(m.app.settings.language, "设置"),
		width:    820,
		height:   660,
		stateKey: "settings-window",
		vibrancy: mygo.VibrancySidebar,
		view:     m.app.settingsWindowView,
		setup: func(win *mygo.Window) {
			win.OnBlur(func() {
				// Cancel an in-progress key capture on focus loss, but preserve any
				// unacknowledged conflict/error banner so briefly switching windows
				// does not wipe it.
				if m.app.shortcutRecordingID != "" {
					m.app.shortcutRecordingID = ""
					m.app.notifyShortcutsMenuBarChanged()
					m.app.publishUI(changeShortcuts)
				}
			})
		},
		onClosed: m.clearSettingsWindowTransientState,
	})
}

// clearSettingsWindowTransientState drops every destructive confirmation, modal
// flag and captured target the Settings window owns, so closing the window while
// one is armed can neither leave it to fire later nor make it reappear on the
// next open. Proxy drafts go too: a passphrase typed for one proxy must not
// resurface in the next sheet (Agy #2 P2-4).
func (m *windowManager) clearSettingsWindowTransientState() {
	if m == nil || m.app == nil {
		return
	}
	a := m.app
	a.flushUIStatePersist(false)
	// WebDAV connection fields are device-local: commit the draft with the other pending
	// edits, then cancel any probe or sync still scoped to this Settings session so a late
	// pull can neither merge into the store nor report into a window that is gone.
	a.flushWebDAVLocalPersist()
	a.cancelSettingsOperations()
	a.cancelSettingsUpdateCheck()
	a.clearSettingsConfirmationAndAboutState()
	a.clearShortcutSettingsUIState()
	sheet := a.settingsSubSheet
	if sheet != "" {
		a.closeSettingsSubSheetState(sheet)
	}
	if sheet != "proxy" {
		a.clearProxySheetState()
	}
	// Retire a translator test even when its sheet is no longer selected.
	if sheet != "translator" {
		a.subTestGen++
		a.subTestBusy = false
		a.subTestResult = ""
		a.subTestErr = ""
	}
	if !a.asrDownloading {
		a.asrDownloadMsg = ""
	}
}

func (m *windowManager) openPlayerInfoWindow() *mygo.Window {
	return m.openManagedWindow(managedWindowSpec{
		slot:            &m.playerInfoWin,
		kind:            windowPlayerInfo,
		title:           i18n.T(m.app.settings.language, "频道信息"),
		width:           380,
		height:          580,
		stateKey:        "player-info-window",
		backgroundColor: "#000000",
		darkButtons:     true,
		viewWithClose:   m.app.playerInfoWindowView,
	})
}

func (m *windowManager) openPlayerEPGWindow() *mygo.Window {
	return m.openManagedWindow(managedWindowSpec{
		slot:            &m.playerEPGWin,
		kind:            windowPlayerEPG,
		title:           i18n.T(m.app.settings.language, "节目单"),
		width:           380,
		height:          640,
		stateKey:        "player-epg-window",
		backgroundColor: "#000000",
		darkButtons:     true,
		viewWithClose:   m.app.playerEPGWindowView,
	})
}

func (m *windowManager) openPlayerCastWindow() *mygo.Window {
	return m.openManagedWindow(managedWindowSpec{
		slot:            &m.playerCastWin,
		kind:            windowPlayerCast,
		title:           i18n.T(m.app.settings.language, "投电视"),
		width:           420,
		height:          540,
		stateKey:        "player-cast-window",
		backgroundColor: "#000000",
		darkButtons:     true,
		viewWithClose:   m.app.playerCastWindowView,
		onClosed: func() {
			m.app.cancelDLNADiscovery()
			m.app.player.dlnaModalOpen = false
			m.app.publishUI(changePlayerChrome)
		},
	})
}

// openPlayerNavWindow is the single native companion host. It docks one
// player-owned window beside the player and reuses it across every tab;
// fullscreen or a lack of room returns false so the caller falls back to the
// in-player drawer with the requested tab.
func (m *windowManager) openPlayerNavWindow(req playerNavRequest) bool {
	if m == nil || m.app == nil {
		return false
	}
	a := m.app
	a.ensureRevisionSlots()
	ops := playerNavNative

	m.mu.Lock()
	player := m.playerWin
	nav := m.playerNavWin
	m.mu.Unlock()
	if player == nil || ops.PlayerDestroyed(player) {
		return false
	}

	// Fullscreen leaves no room beside the player. Close the native companion
	// cleanly and let the caller show the request in the in-player drawer.
	if ops.PlayerFullScreen(player) {
		a.playerNavTab = req.Tab
		m.closePlayerNavWindow()
		return false
	}

	if nav != nil && ops.Destroyed(nav) {
		nav = nil
	}
	// A companion parked for space has no native window (it is closed so MyGo
	// cannot re-order it above the player), but it is still logically open:
	// toggling its tab must close it rather than reopen it.
	if req.Toggle && a.playerNavOpen && a.playerNavTab == req.Tab && (nav != nil || a.playerNavParkedForSpace) {
		m.closePlayerNavWindow()
		return true
	}

	detached := a.playerNavDetached && nav != nil
	bounds, docked := computePlayerCompanionBounds(ops.PlayerBounds(player), connectedDisplayWorkAreas())
	if !detached && !docked {
		a.playerNavTab = req.Tab
		a.playerNavShowLiveDay = req.ShowLiveDay
		m.closePlayerNavWindow()
		return false
	}

	prevTab, wasOpen := a.playerNavTab, a.playerNavOpen
	a.playerNavTab = req.Tab
	a.playerNavShowLiveDay = req.ShowLiveDay
	a.playerNavOpen = true

	if nav == nil {
		if !docked {
			a.playerNavOpen = false
			return false
		}
		m.preparePlayerNavTab(prevTab, wasOpen, req)
		win := m.createPlayerNavWindow(req, bounds)
		if win == nil {
			a.playerNavOpen = false
			a.playerNavDetached = false
			return false
		}
		a.playerNavParkedForSpace = false
		ops.Show(win, true)
		a.publishUI(changePlayerChrome)
		return true
	}

	// Reuse the one live window: switch its tab, re-dock it unless the user
	// dragged it away, then show and focus it.
	m.preparePlayerNavTab(prevTab, wasOpen, req)
	if !detached {
		m.applyPlayerNavDockedBounds(nav, bounds)
	}
	ops.SetTitle(nav, playerNavWindowTitle(a.settings.language, req.Tab))
	a.playerNavParkedForSpace = false
	ops.Show(nav, true)
	a.publishUI(changePlayerChrome)
	return true
}

// preparePlayerNavTab stops discovery when the cast tab is left and starts it
// when the cast tab becomes active.
func (m *windowManager) preparePlayerNavTab(prev playerNavTab, wasOpen bool, req playerNavRequest) {
	if m == nil || m.app == nil {
		return
	}
	a := m.app
	// Leaving Cast means the previous native tab was Cast, or the drawer
	// fallback still has the cast picker open. Any non-Cast tab must stop
	// discovery and close the modal, or it would linger behind the companion.
	if req.Tab != playerNavTabCast && ((wasOpen && prev == playerNavTabCast) || a.player.dlnaModalOpen || a.player.dlnaScanning) {
		a.cancelDLNADiscovery()
		a.player.dlnaModalOpen = false
	}
	if req.Tab == playerNavTabCast && (!wasOpen || prev != playerNavTabCast) {
		a.refreshDLNACastStatus()
		a.startDLNADiscoveryAsync()
	}
}

// createPlayerNavWindow creates the single player-owned companion window. It
// deliberately omits StateKey so MyGo never restores stale saved bounds over
// the freshly computed docked geometry, and creates the window hidden so
// creating it never takes keyboard focus: the callers show it explicitly,
// with focus for a user-initiated open and inactive for an automatic redock.
func (m *windowManager) createPlayerNavWindow(req playerNavRequest, bounds mygo.Rectangle) *mygo.Window {
	a := m.app
	if a == nil {
		return nil
	}
	ops := playerNavNative
	m.mu.Lock()
	player := m.playerWin
	m.mu.Unlock()

	gate := a.registerWindowNativeHidden(windowPlayerNav, false)
	pos := mygo.Point{X: bounds.X, Y: bounds.Y}
	opts := mygo.WindowOptions{
		Title:                playerNavWindowTitle(a.settings.language, req.Tab),
		Parent:               player,
		Position:             &pos,
		Width:                bounds.Width,
		Height:               bounds.Height,
		MinWidth:             playerCompanionCompactWidth,
		MinHeight:            playerCompanionMinHeight,
		AutoHideMenuBar:      true,
		TitleBarStyle:        mygo.TitleBarHiddenInset,
		TitleBarHeight:       platformTitleBarHeight(),
		TrafficLightPosition: platformTrafficLightPosition(),
		BackgroundColor:      "#000000",
		// A content window shows itself on the main queue after creation, and
		// the title-bar appearance setup below drains that queue first. The
		// companion would then become the AppKit key window before its caller
		// could show it inactive, stealing keyboard focus from the player, so
		// create it hidden and let each caller show it explicitly:
		// openPlayerNavWindow focuses for a user-initiated open, and
		// reopenPlayerNavWindow shows inactive for an automatic redock.
		Hidden: true,
		Content: ui.View(func() {
			a.playerNavWindowView(func() { m.closePlayerNavWindow() })
		}),
	}
	win := ops.Create(opts)
	if win == nil || ops.Destroyed(win) {
		a.clearWindowNativeHidden(windowPlayerNav, gate)
		return nil
	}

	m.mu.Lock()
	m.playerNavWin = win
	m.playerNavExpected = bounds
	m.playerNavExpectedSet = true
	m.mu.Unlock()

	m.trackWindowVisibility(win, windowPlayerNav, gate)
	win.OnMove(func() { m.handlePlayerNavWindowMoved(win) })
	win.OnResize(func() { m.handlePlayerNavWindowMoved(win) })
	win.OnClosed(func() { m.handlePlayerNavWindowClosed(win) })
	// The dark-caption appearance needs the running AppKit loop; a headless
	// test (or a fake host) has no native window to tint.
	if mygo.App.IsReady() {
		applyWindowButtonsTheme(win, mygo.ThemeDark)
	}
	return win
}

// applyPlayerNavDockedBounds repositions the companion only when its bounds
// actually differ, and records the expected rect first so the resulting native
// move event is not mistaken for a user drag. SetBounds must run outside m.mu:
// Windows delivers native window calls synchronously and may re-enter.
func (m *windowManager) applyPlayerNavDockedBounds(win *mygo.Window, bounds mygo.Rectangle) {
	if m == nil || win == nil {
		return
	}
	ops := playerNavNative
	if ops.Destroyed(win) {
		return
	}
	m.mu.Lock()
	m.playerNavExpected = bounds
	m.playerNavExpectedSet = true
	m.playerNavSyncing = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.playerNavSyncing = false
		m.mu.Unlock()
	}()
	if ops.Bounds(win) == bounds {
		return
	}
	ops.SetBounds(win, bounds)
}

// handlePlayerNavWindowMoved marks the companion detached when the user drags
// it away from its expected docked rect. Programmatic syncs and sub-tolerance
// jitter (native decoration rounding) are ignored.
func (m *windowManager) handlePlayerNavWindowMoved(win *mygo.Window) {
	if m == nil || m.app == nil || win == nil {
		return
	}
	a := m.app
	m.mu.Lock()
	current := m.playerNavWin == win
	syncing := m.playerNavSyncing
	expected, hasExpected := m.playerNavExpected, m.playerNavExpectedSet
	m.mu.Unlock()
	if !current || syncing || !hasExpected || !a.playerNavOpen || a.playerNavDetached {
		return
	}
	if !playerNavRectsNear(playerNavNative.Bounds(win), expected, playerCompanionDetachTolerance) {
		a.playerNavDetached = true
		a.publishUI(changePlayerChrome)
	}
}

// handlePlayerNavWindowClosed cleans up a close that came from the native
// close button rather than closePlayerNavWindow.
func (m *windowManager) handlePlayerNavWindowClosed(win *mygo.Window) {
	if m == nil || win == nil {
		return
	}
	m.mu.Lock()
	current := m.playerNavWin == win
	if current {
		m.playerNavWin = nil
		m.playerNavExpectedSet = false
		m.playerNavSyncing = false
	}
	m.mu.Unlock()
	if current {
		m.finishPlayerNavWindowClosed()
	}
}

// closePlayerNavWindow closes and forgets the companion window exactly once.
func (m *windowManager) closePlayerNavWindow() {
	if m == nil {
		return
	}
	m.mu.Lock()
	win := m.playerNavWin
	m.playerNavWin = nil
	m.playerNavExpectedSet = false
	m.playerNavSyncing = false
	m.mu.Unlock()
	if win != nil {
		playerNavNative.Close(win)
	}
	if win != nil || (m.app != nil && m.app.playerNavOpen) {
		m.finishPlayerNavWindowClosed()
	}
}

// finishPlayerNavWindowClosed resets the shared companion state and publishes
// the chrome change exactly once per close.
func (m *windowManager) finishPlayerNavWindowClosed() {
	if m == nil || m.app == nil {
		return
	}
	a := m.app
	a.cancelDLNADiscovery()
	a.playerNavOpen = false
	a.playerNavDetached = false
	a.playerNavParkedForSpace = false
	a.publishUI(changePlayerChrome)
}

// schedulePlayerNavSync coalesces a burst of player geometry events into one
// docked-bounds sync on the UI thread.
func (m *windowManager) schedulePlayerNavSync() {
	if m == nil || m.app == nil {
		return
	}
	m.mu.Lock()
	if m.playerNavSyncPending {
		m.mu.Unlock()
		return
	}
	m.playerNavSyncPending = true
	m.mu.Unlock()
	m.enqueueDispatch(func() {
		m.mu.Lock()
		m.playerNavSyncPending = false
		m.mu.Unlock()
		m.syncPlayerNavWindowBounds()
	})
}

// syncPlayerNavWindowBounds re-docks the companion beside the player's current
// geometry. A detached companion keeps the user's position.
func (m *windowManager) syncPlayerNavWindowBounds() {
	if m == nil || m.app == nil {
		return
	}
	a := m.app
	ops := playerNavNative
	m.mu.Lock()
	player, nav := m.playerWin, m.playerNavWin
	detached := a.playerNavDetached
	hidden := a.playerNavPlayerHidden
	parked := a.playerNavParkedForSpace
	m.mu.Unlock()
	if player == nil || !a.playerNavOpen || detached {
		return
	}
	// A parked companion has no native window; every other open companion has
	// one, so a missing slot without a park means nothing to re-dock.
	if nav == nil && !parked {
		return
	}
	if ops.PlayerDestroyed(player) || (nav != nil && ops.Destroyed(nav)) {
		return
	}
	// The sync may drain long after it was queued: never show the companion
	// while the player has been hidden or minimized since. MyGo keeps a
	// minimized window visible, so the tracked hidden flag and the player's
	// visibility both count.
	if hidden || ops.PlayerMinimized(player) || !ops.Visible(player) {
		if ops.Visible(nav) {
			ops.Hide(nav)
		}
		return
	}
	if ops.PlayerFullScreen(player) {
		return
	}
	bounds, docked := computePlayerCompanionBounds(ops.PlayerBounds(player), connectedDisplayWorkAreas())
	if !docked {
		// No room beside the player (e.g. it was resized or maximized to cover
		// the work area). Park the companion so it never overlaps the player;
		// a later move or resize that makes room docks it again. Close, never
		// just Hide: MyGo remembers a child window that hid with its parent
		// (internal/darwin/child_window.go hiddenWithParent) and orders it back
		// above the parent on a later main-queue pass (orderChildrenLater) —
		// after any deferred Hide, because that pass is posted to the Darwin
		// queue that dispatchCallback drains before the Go loop that WhenReady
		// uses (internal/darwin/app.go). A closed window is no longer a child,
		// so no ordering pass can resurrect it at stale bounds; the sync
		// reopens it docked once the player makes room again.
		a.playerNavParkedForSpace = true
		m.closeParkedPlayerNavWindow()
		return
	}
	a.playerNavParkedForSpace = false
	if nav == nil {
		m.reopenPlayerNavWindow(bounds)
		return
	}
	m.applyPlayerNavDockedBounds(nav, bounds)
	if !ops.Visible(nav) {
		ops.Show(nav, false)
	}
}

// closeParkedPlayerNavWindow closes the parked companion's native window while
// keeping the companion logically open, parked and on its active tab. MyGo's
// orderChildren (internal/darwin/child_window.go) orders every child that hid
// with the player back above it whenever the player is ordered in, and its
// Hide is a no-op on an already ordered-out window, so a hidden parked child
// can resurface at stale bounds. Closing it removes it from MyGo's children,
// which makes the park deterministic on every backend and every queue order.
func (m *windowManager) closeParkedPlayerNavWindow() {
	if m == nil {
		return
	}
	m.mu.Lock()
	win := m.playerNavWin
	m.playerNavWin = nil
	m.playerNavExpectedSet = false
	m.playerNavSyncing = false
	m.mu.Unlock()
	if win != nil {
		// The slot is already cleared, so the window's OnClosed handler sees a
		// stale window and leaves the open/parked state alone. That is the
		// point: the companion must come back when room returns.
		playerNavNative.Close(win)
	}
}

// reopenPlayerNavWindow recreates the companion after a space park at the
// freshly computed docked bounds, without taking keyboard focus.
func (m *windowManager) reopenPlayerNavWindow(bounds mygo.Rectangle) {
	if m == nil || m.app == nil {
		return
	}
	a := m.app
	win := m.createPlayerNavWindow(playerNavRequest{Tab: a.playerNavTab, ShowLiveDay: a.playerNavShowLiveDay}, bounds)
	if win == nil {
		// Keep the park so a later sync retries the reopen.
		a.playerNavParkedForSpace = true
		return
	}
	playerNavNative.Show(win, false)
}

// handlePlayerNavPlayerHidden hides the companion with a minimized/hidden
// player while remembering that it wants to be open.
func (m *windowManager) handlePlayerNavPlayerHidden(win *mygo.Window) {
	if m == nil || m.app == nil || win == nil {
		return
	}
	m.mu.Lock()
	player, nav := m.playerWin, m.playerNavWin
	m.mu.Unlock()
	if player != win {
		return
	}
	// The flag mirrors the player's own state, so it stays accurate even when
	// no companion window exists to hide.
	m.app.playerNavPlayerHidden = true
	if nav != nil && !playerNavNative.Destroyed(nav) {
		playerNavNative.Hide(nav)
	}
}

// handlePlayerNavPlayerShown restores the companion after the player returns
// from minimize/hide, re-docking it when the user never detached it. Restoring
// straight back into a frame with no room beside the player (for example a
// maximized restore) keeps the companion parked until a resize makes room.
func (m *windowManager) handlePlayerNavPlayerShown(win *mygo.Window) {
	if m == nil || m.app == nil || win == nil {
		return
	}
	a := m.app
	m.mu.Lock()
	player, nav := m.playerWin, m.playerNavWin
	m.mu.Unlock()
	if player != win {
		return
	}
	a.playerNavPlayerHidden = false
	if !a.playerNavOpen || (nav != nil && playerNavNative.Destroyed(nav)) {
		return
	}
	ops := playerNavNative
	if ops.PlayerMinimized(win) || ops.PlayerFullScreen(win) {
		return
	}
	if a.playerNavDetached {
		// A detached companion keeps the user's position; it only needs to
		// come back, never to re-dock.
		if nav != nil && !ops.Visible(nav) {
			ops.Show(nav, false)
		}
		return
	}
	// syncPlayerNavWindowBounds shows it docked when there is room, reopens a
	// park-closed window, and parks it otherwise, so a restore without side
	// room never resurfaces it.
	m.syncPlayerNavWindowBounds()
}

// transferPlayerNavToDrawer moves an open companion's tab into the in-player
// drawer when the player enters fullscreen, then closes the native window.
func (m *windowManager) transferPlayerNavToDrawer() {
	if m == nil || m.app == nil {
		return
	}
	a := m.app
	// A parked companion (no native window) is still open and still moves its
	// tab into the drawer; fullscreen leaves no room beside the player either.
	if !a.playerNavOpen {
		return
	}
	tab := a.playerNavTab
	m.closePlayerNavWindow()
	if a.player.miniMode {
		return
	}
	switch tab {
	case playerNavTabCast:
		a.refreshDLNACastStatus()
		a.startDLNADiscoveryAsync()
		a.player.dlnaModalOpen = true
	case playerNavTabInfo, playerNavTabEPG, playerNavTabRoutes, playerNavTabChannels:
		a.player.drawerTab = int(tab)
		a.player.drawerOpen = true
	}
	a.publishUI(changePlayerChrome)
}

// redockPlayerNavWindow clears a manual detach and snaps the companion back
// beside the player.
func (m *windowManager) redockPlayerNavWindow() {
	if m == nil || m.app == nil {
		return
	}
	a := m.app
	a.playerNavDetached = false
	ops := playerNavNative
	m.mu.Lock()
	player, nav := m.playerWin, m.playerNavWin
	m.mu.Unlock()
	if player != nil && nav != nil && !ops.PlayerDestroyed(player) && !ops.Destroyed(nav) && !ops.PlayerFullScreen(player) {
		if bounds, docked := computePlayerCompanionBounds(ops.PlayerBounds(player), connectedDisplayWorkAreas()); docked {
			a.playerNavOpen = true
			a.playerNavParkedForSpace = false
			m.applyPlayerNavDockedBounds(nav, bounds)
			ops.SetTitle(nav, playerNavWindowTitle(a.settings.language, a.playerNavTab))
			ops.Show(nav, true)
		}
	}
	a.publishUI(changePlayerChrome)
}

// playerNavWindowState reports whether the unified companion is open and which
// tab it shows. A companion parked for space has no native window (it is closed
// so MyGo cannot re-order it above the player) but it is still open: it returns
// docked, on the same tab, as soon as the player makes room again.
func (m *windowManager) playerNavWindowState() (bool, playerNavTab) {
	if m == nil || m.app == nil {
		return false, playerNavTabInfo
	}
	m.mu.Lock()
	win := m.playerNavWin
	m.mu.Unlock()
	alive := win != nil && !playerNavNative.Destroyed(win)
	return m.app.playerNavOpen && (alive || m.app.playerNavParkedForSpace), m.app.playerNavTab
}

func (m *windowManager) closePlayerCompanionWindows() {
	m.closePlayerNavWindow()
	m.mu.Lock()
	wins := []*mygo.Window{m.playerInfoWin, m.playerEPGWin, m.playerCastWin}
	m.mu.Unlock()
	for _, w := range wins {
		if w != nil && !playerNavNative.Destroyed(w) {
			playerNavNative.Close(w)
		}
	}
}

func playerWindowOptions(title string, pinned bool, content mygo.Content) mygo.WindowOptions {
	w, h, minW, minH := playerWindowWidth, playerWindowHeight, playerWindowMinWidth, playerWindowMinHeight
	if areas := connectedDisplayWorkAreas(); len(areas) > 0 {
		area := areas[0]
		if mygo.App.IsReady() {
			if primary := mygo.Screen.PrimaryDisplay().WorkArea; primary.Width > 0 && primary.Height > 0 {
				area = primary
			}
		}
		w, h, minW, minH = fitWindowSizeToWorkArea(w, h, minW, minH, area)
	}
	return mygo.WindowOptions{
		Title:             title,
		AlwaysOnTop:       pinned,
		Width:             w,
		Height:            h,
		MinWidth:          minW,
		MinHeight:         minH,
		StateKey:          playerWindowStateKey,
		HideWindowButtons: runtime.GOOS == "windows" || runtime.GOOS == "linux",
		AutoHideMenuBar:   true,
		TitleBarStyle:     mygo.TitleBarHidden,
		TitleBarHeight:    platformTitleBarHeight(),
		BackgroundColor:   "#000000",
		Content:           content,
	}
}

func (m *windowManager) openPlayerWindow() *mygo.Window {
	m.mu.Lock()
	if m.playerWin != nil {
		win := m.playerWin
		focusOverride := m.playerFocusOverride
		m.mu.Unlock()
		if focusOverride != nil {
			focusOverride(win)
		} else {
			win.SetAlwaysOnTop(m.app.player.pinned)
			win.Restore()
			win.Show()
			win.Focus()
		}
		m.syncMenuForWindowFocus()
		return win
	}
	// A reopened player starts from MyGo's stored state; the close-time Mini
	// geometry override has served its purpose and must not outlive this window.
	m.clearPlayerWindowStateOverrideLocked()
	m.playerMaximizedFromMini = false
	m.playerMaximizedFromMiniBounds = mygo.Rectangle{}
	m.playerRestoringFromMiniMax = false
	m.mu.Unlock()

	m.app.player.pinned = m.app.settings.floatPlayer
	viewWindow := &playerViewWindow{
		menuHandlesF11: func() bool { return m.menuOwnsPlayerF11(runtime.GOOS) },
		setPinned: func(pinned bool) {
			m.mu.Lock()
			pw := m.playerWin
			m.mu.Unlock()
			if pw != nil && !pw.IsDestroyed() {
				pw.SetAlwaysOnTop(pinned)
			}
		},
	}
	gate := m.app.registerWindowNativeHidden(windowPlayer, false)
	win := mygo.NewWindow(playerWindowOptions(
		i18n.T(m.app.settings.language, "饼干TV 播放器"),
		m.app.player.pinned,
		ui.View(func() {
			m.app.playerView(viewWindow)
		}),
	))
	// On macOS and Linux, fullscreen exit is asynchronous. MyGo keeps the
	// previous windowed bounds if it captures StateKey while still fullscreen.
	// Defer a cancellable close or quit so the leave callback can restore the
	// normal bounds first. All closure state below is accessed on the UI thread.
	var closeDeadline *time.Timer
	var quitAfterExit, closing, sessionEnding bool
	finishClose := func() {
		if closeDeadline == nil {
			return
		}
		closeDeadline.Stop()
		closeDeadline = nil
		closing = true
		if quitAfterExit {
			quitAfterExit = false
			mygo.App.Quit()
		} else if !win.IsDestroyed() {
			win.Close()
		}
	}
	deferClose := func(quit bool, prevent func()) bool {
		if runtime.GOOS == "windows" || closing || sessionEnding || win.IsDestroyed() {
			return false
		}
		m.mu.Lock()
		fromMini := m.playerWin == win && m.playerFullScreenFromMini
		exitRequested := m.pendingMiniAfterFullScreenExit
		m.mu.Unlock()
		if !fromMini || !win.IsFullScreen() {
			return false
		}
		prevent()
		quitAfterExit = quitAfterExit || quit
		if closeDeadline == nil {
			// Keep close available if the window manager never signals exit.
			closeDeadline = time.AfterFunc(3*time.Second, func() {
				mygo.App.WhenReady(finishClose)
			})
			if !exitRequested {
				win.SetFullScreen(false)
			}
		}
		return true
	}
	win.OnEnterFullScreen(func() {
		if closeDeadline == nil {
			closing = false
		}
		m.handlePlayerEnterFullScreen(win)
	})
	win.OnLeaveFullScreen(func() {
		if closeDeadline != nil {
			m.mu.Lock()
			if m.playerWin == win {
				m.pendingMiniAfterFullScreenExit = false
				m.playerMiniWasMaximized = false
			}
			m.mu.Unlock()
		}
		m.handlePlayerLeaveFullScreen(win)
		if closeDeadline != nil {
			mygo.App.WhenReady(finishClose)
		}
	})
	win.OnMaximize(func() { m.handlePlayerMaximize(win) })
	win.OnUnmaximize(func() {
		m.mu.Lock()
		shouldHandle := m.playerWin == win && (m.pendingMiniAfterUnmaximize || m.playerMaximizedFromMini || (m.playerStateOverrideSet && m.playerStateOverridePostRestore))
		m.mu.Unlock()
		if shouldHandle {
			// Let the native event that restored the window settle first.
			mygo.App.WhenReady(func() { m.handlePlayerUnmaximize(win) })
		}
		m.schedulePlayerNavSync()
	})
	win.OnResize(func() {
		m.handlePlayerNormalGeometryChanged(win)
		m.schedulePlayerNavSync()
	})
	win.OnMove(func() {
		m.handlePlayerNormalGeometryChanged(win)
		m.schedulePlayerNavSync()
	})
	// MyGo captures the StateKey bounds from OnClose onwards, so leaving Mini
	// mode must happen here (before closeState) rather than in OnClosed: a quit
	// straight from the mini window must not remember 480x270 as the normal
	// player-window size.
	win.OnClose(func(e *mygo.CloseEvent) {
		if !deferClose(false, e.PreventDefault) {
			m.handlePlayerWindowClosing(win)
		}
	})
	offBeforeQuit := mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		sessionEnding = e.SessionEnding
		deferClose(true, e.PreventDefault)
	})
	win.OnFileDrop(func(e *mygo.FileDropEvent) {
		m.handlePlayerWindowFileDrop(e)
	})

	// Assign the field and register every listener before the first native
	// call. MyGo shows a NewWindow window on the first method that reaches the
	// platform (settleShow), so calling SetWindowButtonsTheme
	// any earlier would drop the initial OnShow and paint the first frame while
	// m.playerWin was still nil.
	m.mu.Lock()
	m.playerWin = win
	m.mu.Unlock()
	m.trackWindowVisibility(win, windowPlayer, gate)
	if runtime.GOOS == "darwin" {
		win.OnBlur(func() { m.syncMenuForWindowFocus() })
	}
	bindWindowHiddenHooks(win, m.app.notifyDesktopPlayerWindowHidden)
	// The companion follows the player's visibility: hidden with a minimized
	// player, restored with it, and never left floating over the desktop.
	win.OnMinimize(func() { m.handlePlayerNavPlayerHidden(win) })
	win.OnHide(func() { m.handlePlayerNavPlayerHidden(win) })
	win.OnRestore(func() { m.handlePlayerNavPlayerShown(win) })
	win.OnShow(func() { m.handlePlayerNavPlayerShown(win) })

	win.OnClosed(func() {
		offBeforeQuit()
		if closeDeadline != nil {
			closeDeadline.Stop()
			closeDeadline = nil
		}
		m.app.notifyDesktopPlayerWindowHidden(false)
		m.handlePlayerWindowClosed(win)
	})

	m.app.notifyDesktopPlayerWindowHidden(false)
	applyWindowButtonsTheme(win, mygo.ThemeDark)
	if runtime.GOOS == "darwin" {
		m.syncMenuForWindowFocus()
	} else {
		m.applyPlayerWindowMenu(win, m.app.settings.language, runtime.GOOS)
	}
	// Windows restores a StateKey fullscreen window synchronously during
	// creation, before that initial state can be observed through
	// OnEnterFullScreen; syncing it here keeps m.app.player.fullScreen from
	// staying false behind a natively fullscreen player window.
	if win.IsFullScreen() {
		m.handlePlayerEnterFullScreen(win)
	}
	return win
}

// handlePlayerMaximize exits Mini mode and keeps the native maximized bounds
// while preserving the pre-mini normal geometry for window-state persistence
// and any later unmaximize.
func (m *windowManager) handlePlayerMaximize(win *mygo.Window) {
	m.mu.Lock()
	if win != nil && m.playerWin != win {
		m.mu.Unlock()
		return
	}
	m.pendingMiniAfterFullScreenExit = false
	m.pendingMiniAfterUnmaximize = false
	m.stopPlayerMiniUnmaximizeTimerLocked()
	m.playerFullScreenFromMini = false
	wasMini := m.app.player.miniMode
	prevPinned := m.playerMiniPrevPinned
	var preMiniBounds mygo.Rectangle
	hasPreMini := false
	if wasMini {
		if m.playerMiniHasBounds && playerWindowBoundsUsable(m.playerMiniSavedBounds) {
			preMiniBounds, hasPreMini = m.playerMiniSavedBounds, true
		} else if m.playerLastNormalStateSet {
			r := mygo.Rectangle{
				X:      m.playerLastNormalState.X,
				Y:      m.playerLastNormalState.Y,
				Width:  m.playerLastNormalState.Width,
				Height: m.playerLastNormalState.Height,
			}
			if playerWindowBoundsUsable(r) {
				preMiniBounds, hasPreMini = r, true
			}
		}
		m.playerMiniHasBounds = false
		m.playerMiniWasMaximized = false
		m.playerMaximizedFromMini = true
		if hasPreMini {
			m.playerMaximizedFromMiniBounds = preMiniBounds
		} else {
			m.playerMaximizedFromMiniBounds = mygo.Rectangle{}
		}
	} else if m.playerStateOverrideSet {
		m.playerStateOverride.Maximized = true
	}
	m.mu.Unlock()
	if !wasMini {
		return
	}

	m.app.player.miniMode = false
	m.app.player.pinned = prevPinned
	if w := m.miniModeWindow(win); w != nil {
		w.SetMinimumSize(playerWindowMinWidth, playerWindowMinHeight)
		w.SetAlwaysOnTop(prevPinned)
	}
	if hasPreMini {
		m.recordPlayerWindowStateOverride(preMiniBounds, true)
	}
	m.schedulePlayerNavSync()
	m.app.publishUI(changePlayerChrome | changePlayerTransport)
}

// handlePlayerEnterFullScreen runs when the player window enters fullscreen.
// Entering fullscreen straight from Mini mode clears the compact layout and
// restores the pre-mini pin state immediately, so fullscreen never renders
// mini chrome; the pre-mini bounds stay saved for the return from fullscreen.
func (m *windowManager) handlePlayerEnterFullScreen(win *mygo.Window) {
	m.mu.Lock()
	// A late callback from a replaced player window must not disturb the
	// current window's fullscreen or Mini-mode state.
	stale := win != nil && m.playerWin != win
	wasMini := false
	prevPinned := false
	if !stale {
		// Entering fullscreen cancels a deferred mini transition.
		m.pendingMiniAfterFullScreenExit = false
		m.pendingMiniAfterUnmaximize = false
		m.stopPlayerMiniUnmaximizeTimerLocked()
		wasMini = m.app.player.miniMode
		if wasMini {
			prevPinned = m.playerMiniPrevPinned
			m.playerFullScreenFromMini = true
		}
	}
	m.mu.Unlock()
	if stale {
		return
	}
	m.app.player.fullScreen = true
	if wasMini {
		m.app.player.miniMode = false
		m.app.player.pinned = prevPinned
		// The native window still carries the always-on-top flag Mini mode set;
		// mirror the restored app pin state so a Pin toggle inside fullscreen
		// starts from the truth. Outside m.mu: Windows delivers native window
		// calls synchronously and those may re-enter this manager.
		if w := m.miniModeWindow(win); w != nil {
			w.SetAlwaysOnTop(prevPinned)
		}
	}
	// A fullscreen player leaves no room beside it: transfer the companion's
	// active tab into the in-player drawer and close the native window cleanly.
	m.transferPlayerNavToDrawer()
	m.app.publishUI(changePlayerChrome | changePlayerTransport)
}

// handlePlayerWindowClosing restores the normal (pre-mini) bounds while the
// window is still closable but before MyGo captures its StateKey, so closing
// or quitting from Mini mode — or from a fullscreen entered out of Mini mode —
// does not overwrite the remembered window size with 480x270 compact bounds.
func (m *windowManager) handlePlayerWindowClosing(win *mygo.Window) {
	m.mu.Lock()
	current := m.playerWin == win
	mini := m.app.player.miniMode
	// Closing straight from a fullscreen that started in Mini mode: the system
	// is about to capture the compact frame as the StateKey, so restore the
	// saved normal bounds while the window is still alive.
	restoreFromMini := current && !mini && m.playerFullScreenFromMini
	// Closing straight from a maximize that started in Mini mode: Win32's
	// restored rect and MyGo's cached normal bounds still hold the compact Mini
	// size, so persist the saved pre-mini normal bounds with Maximized: true.
	fromMiniMax := current && !mini && m.playerMaximizedFromMini
	var savedBounds mygo.Rectangle
	var overrideBounds mygo.Rectangle
	overrideOK := false
	wasMaximized := false
	if current {
		wasMaximized = m.playerMiniWasMaximized
		if (mini || restoreFromMini) && m.playerMiniHasBounds {
			overrideBounds, overrideOK = m.playerMiniSavedBounds, true
		} else if fromMiniMax && playerWindowBoundsUsable(m.playerMaximizedFromMiniBounds) {
			overrideBounds, overrideOK = m.playerMaximizedFromMiniBounds, true
			wasMaximized = true
		}
		m.playerMiniWasMaximized = false
		m.pendingMiniAfterUnmaximize = false
		m.stopPlayerMiniUnmaximizeTimerLocked()
	}
	if fromMiniMax {
		m.playerMaximizedFromMini = false
		m.playerMaximizedFromMiniBounds = mygo.Rectangle{}
	}
	if restoreFromMini {
		if m.playerMiniHasBounds {
			savedBounds = m.playerMiniSavedBounds
		}
		m.playerFullScreenFromMini = false
		m.playerMiniHasBounds = false
		m.pendingMiniAfterFullScreenExit = false
	}
	m.mu.Unlock()
	if !current {
		return
	}
	if overrideOK {
		// MyGo captured the compact Mini frame as this window's normal bounds and
		// may consider its in-memory state clean, so a close/quit while minimized
		// would persist 480x270 without ever asking the store to save. Record the
		// real pre-mini bounds for every later save and rewrite the file now.
		m.recordPlayerWindowStateOverride(overrideBounds, wasMaximized)
		m.persistPlayerWindowStateNow()
	}
	// A minimized window reports a compact/iconic frame that MyGo would persist
	// as the StateKey. Restore it while it is still alive so the close-time
	// geometry capture sees the real windowed bounds; this runs before the Mini
	// exit below, whose SetBounds a minimized window would otherwise ignore.
	restoreMinimizedPlayerWindowForClose(win)
	if mini {
		m.exitPlayerMiniMode(win)
		return
	}
	if restoreFromMini {
		// MyGo keeps the last windowed bounds when capturing a fullscreen
		// window. Windows exits fullscreen synchronously, so the restored
		// frame is available for the close-time capture.
		if runtime.GOOS == "windows" && mygo.App.IsReady() && win != nil && !win.IsDestroyed() && win.IsFullScreen() {
			win.SetFullScreen(false)
		}
		m.restorePlayerBoundsAfterFullScreen(win, savedBounds, m.app.player.pinned, false)
	}
}

// detachPlayerNativeSurface removes the player's in-process engine from the
// player state without stopping it. ClosePlayerSession's teardown calls the
// engine's blocking Stop, so the window-close path detaches first and releases
// the engine only after the session bookkeeping is finished. The UI-owned
// playback bookkeeping is reset here too; detachNativePlayback skips the
// blocking Stop once the surface reference is gone.
func (a *app) detachPlayerNativeSurface() nativePlayerSurface {
	if a.player.nativeUnsub != nil {
		_ = a.player.nativeUnsub.Close()
		a.player.nativeUnsub = nil
	}
	surf := a.player.nativeSurf
	a.player.nativeSurf = nil
	a.detachNativePlayback()
	return surf
}

// releasePlayerNativeSurface releases one detached player-window engine.
//
// The macOS appleplayer engine is main-thread-only and MyGo drops a RunOnMain
// posted after its event loop stops, so on the UI thread — where the close
// callback, and a quit's window teardown, always run — it is stopped and closed
// synchronously right here, before the loop can exit. libmpv teardown can block
// on its decoder for tens of milliseconds, so it runs on the tracked worker and
// never stalls the UI; shutdown waits for those workers separately.
func (a *app) releasePlayerNativeSurface(surf nativePlayerSurface) {
	if surf == nil {
		return
	}
	// Surfaces embedded through MyGo's ui.NativeView (appleplayer on macOS) and
	// the appleplayer engine itself are main-thread-only: stop and close them
	// synchronously here, before the loop can drop a posted RunOnMain. The gate
	// matches the kind check too, because a platform-native view may report a
	// test or fallback kind while still owning a native view.
	if isPlatformNativeViewSurface(surf) || strings.EqualFold(strings.TrimSpace(surf.BackendKind()), backendKindAppleplayer) {
		surf.Stop()
		_ = surf.Close()
		return
	}
	playerNativeSurfaceCloseWait.Add(1)
	playerNativeSurfaceCloseAsync(func() {
		defer playerNativeSurfaceCloseWait.Done()
		surf.Stop()
		_ = surf.Close()
	})
}

func (m *windowManager) handlePlayerWindowClosed(win *mygo.Window) {
	m.mu.Lock()
	closedPlayer := m.playerWin == win
	prevPinned := m.playerMiniPrevPinned
	if closedPlayer {
		m.playerWin = nil
		m.playerSidebarItem = nil
		m.cancelDrop(winScopePlayer)
		m.playerMiniHasBounds = false
		m.playerMiniPrevPinned = false
		m.playerMiniWasMaximized = false
		m.pendingMiniAfterFullScreenExit = false
		m.pendingMiniAfterUnmaximize = false
		m.stopPlayerMiniUnmaximizeTimerLocked()
		m.playerFullScreenFromMini = false
		m.playerMaximizedFromMini = false
		m.playerMaximizedFromMiniBounds = mygo.Rectangle{}
		m.playerRestoringFromMiniMax = false
	}
	m.mu.Unlock()
	if closedPlayer {
		m.syncMenuForWindowFocus()
		wasMini := m.app.player.miniMode
		m.closePlayerCompanionWindows()
		// Capture the resume point while the engine is still attached, then
		// detach it so closePlayerSession's Stop cannot block the UI thread.
		m.app.saveActivePlaybackProgress()
		surf := m.app.detachPlayerNativeSurface()
		m.app.closePlayerSession()
		// A full player-window close is the only teardown allowed to close the
		// in-process native surface; channel switches keep it warm. The detached
		// reference cannot race a reopened player.
		m.app.releasePlayerNativeSurface(surf)
		m.app.player.dlnaModalOpen = false
		m.app.player.fullScreen = false
		m.app.player.miniMode = false
		if wasMini {
			m.app.player.pinned = prevPinned
		}
	}
}

func (m *windowManager) togglePlayerFullScreen() {
	m.mu.Lock()
	win := m.playerWin
	// Toggling fullscreen abandons any deferred Mini-mode transition.
	m.pendingMiniAfterFullScreenExit = false
	m.pendingMiniAfterUnmaximize = false
	m.stopPlayerMiniUnmaximizeTimerLocked()
	m.mu.Unlock()
	if win == nil || win.IsDestroyed() || !mygo.App.IsReady() {
		m.app.player.fullScreen = !m.app.player.fullScreen
		return
	}
	if m.app.player.miniMode {
		m.togglePlayerMiniMode()
	}
	// On macOS the transition is asynchronous, so IsFullScreen() right after
	// ToggleFullScreen still reports the pre-toggle state. OnEnterFullScreen /
	// OnLeaveFullScreen are the authoritative source for a.player.fullScreen.
	win.ToggleFullScreen()
}

// handlePlayerLeaveFullScreen applies the Mini-mode transition that was
// deferred because macOS exits fullscreen asynchronously, and restores the
// pre-mini bounds when fullscreen was entered straight from Mini mode. It runs
// on the UI thread; on Windows SetFullScreen(false) delivers it synchronously,
// so it must not be called with m.mu held.
func (m *windowManager) handlePlayerLeaveFullScreen(win *mygo.Window) {
	m.mu.Lock()
	// A late callback from a replaced player window must not consume the new
	// window's pending mini transition or clear its fullscreen state.
	stale := win != nil && m.playerWin != win
	applyMini := false
	restoreFromMini := false
	var restoreBounds mygo.Rectangle
	pinned := false
	wasMaximized := false
	if !stale {
		m.app.player.fullScreen = false
		applyMini = m.pendingMiniAfterFullScreenExit
		m.pendingMiniAfterFullScreenExit = false
		if !applyMini && m.playerFullScreenFromMini {
			restoreFromMini = true
			if m.playerMiniHasBounds {
				restoreBounds = m.playerMiniSavedBounds
			}
			// The current pin state, not the pre-mini one: Pin (T) may have been
			// toggled while the window was fullscreen, and that choice must survive
			// the return to the pre-mini geometry.
			pinned = m.app.player.pinned
			wasMaximized = m.playerMiniWasMaximized
			m.playerFullScreenFromMini = false
			m.playerMiniHasBounds = false
			m.playerMiniWasMaximized = false
		}
	}
	m.mu.Unlock()
	if stale {
		return
	}
	if restoreFromMini {
		m.restorePlayerBoundsAfterFullScreen(win, restoreBounds, pinned, wasMaximized)
	}
	if applyMini {
		m.applyPlayerMiniMode(win)
	}
	m.schedulePlayerNavSync()
	m.app.publishUI(changePlayerChrome | changePlayerTransport)
}

// playerWindowBoundsApplier applies the normal-size geometry and pin state to a
// player window. Tests set it to record the restore without native windows; nil
// means the real SetMinimumSize/SetBounds/SetAlwaysOnTop calls.
var playerWindowBoundsApplier func(w *mygo.Window, bounds mygo.Rectangle, pinned bool)

// playerWindowBoundsUsable reports whether b is a real windowed frame rather
// than a zero/out-of-range rect or the iconic placeholder Windows reports while
// a window is minimized (its origin sits near -32000). Persisting such a frame
// would shrink or displace the player on its next open.
func playerWindowBoundsUsable(b mygo.Rectangle) bool {
	if b.Width <= 1 || b.Height <= 1 || b.Width > 32767 || b.Height > 32767 {
		return false
	}
	return b.X > -30000 && b.Y > -30000
}

// restoreMinimizedPlayerWindowForClose restores a minimized player window
// before MyGo captures its StateKey on close. While minimized, MyGo's
// captureWindowState keeps the previously saved compact Mini bounds (480x270)
// on every platform (and Windows reports an iconic/compact restored frame), so
// closing a minimized Mini player would otherwise save 480x270 as the normal
// player window size. Restoring first ensures the exited normal bounds are
// captured before the window closes; tests replace this hook to simulate it.
// It reports whether it restored the window.
var restoreMinimizedPlayerWindowForClose = func(win *mygo.Window) bool {
	if win == nil || win.IsDestroyed() || !mygo.App.IsReady() || !win.IsMinimized() {
		return false
	}
	win.Restore()
	return true
}

// playerWindowStateKey is the MyGo StateKey of the player window.
const playerWindowStateKey = "player-window"

// playerWindowStateFileName mirrors MyGo's default window-state store file.
const playerWindowStateFileName = "window-state.json"

// playerWindowStateStore keeps MyGo's window states in the default
// window-state.json, with one correction: while a pre-mini normal geometry is
// recorded for the player window, every save writes those bounds instead of the
// compact Mini frame. MyGo captures the 480x270 frame shortly after Mini mode
// starts and treats it as the window's normal geometry, so a quit, OS logout or
// a close while minimized/fullscreen would otherwise persist 480x270 as the
// player's window size.
type playerWindowStateStore struct {
	manager *windowManager
}

func (s playerWindowStateStore) windowStatePath() (string, error) {
	dir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, playerWindowStateFileName), nil
}

func windowStateHasPixelBounds(ws mygo.WindowState) bool {
	return ws.PixelWidth > 0 && ws.PixelHeight > 0
}

func windowStateSameLogicalBounds(a, b mygo.WindowState) bool {
	return a.X == b.X && a.Y == b.Y && a.Width == b.Width && a.Height == b.Height
}

func windowStateMatchesRect(ws mygo.WindowState, r mygo.Rectangle) bool {
	return ws.X == r.X && ws.Y == r.Y && ws.Width == r.Width && ws.Height == r.Height
}

func windowStateIsUsableNormal(ws mygo.WindowState) bool {
	return playerWindowBoundsUsable(mygo.Rectangle{
		X: ws.X, Y: ws.Y, Width: ws.Width, Height: ws.Height,
	}) && ws.Width >= playerWindowMinWidth && ws.Height >= playerWindowMinHeight
}

// mergePlayerWindowStateOverride reconciles a pre-mini normal-bounds override
// with an existing/incoming MyGo WindowState so mixed-DPI Windows native pixel
// bounds are never discarded when closing from Mini mode.
func mergePlayerWindowStateOverride(
	existing mygo.WindowState,
	hasExisting bool,
	override mygo.WindowState,
	clamped mygo.Rectangle,
	hasClamped bool,
) mygo.WindowState {
	if hasExisting && windowStateIsUsableNormal(existing) && windowStateHasPixelBounds(existing) {
		if windowStateSameLogicalBounds(existing, override) || (hasClamped && windowStateMatchesRect(existing, clamped)) {
			merged := existing
			merged.Maximized = existing.Maximized || override.Maximized
			merged.FullScreen = false
			return merged
		}
	}
	merged := override
	if !windowStateHasPixelBounds(merged) && hasExisting && windowStateSameLogicalBounds(existing, override) && windowStateHasPixelBounds(existing) {
		merged.PixelX = existing.PixelX
		merged.PixelY = existing.PixelY
		merged.PixelWidth = existing.PixelWidth
		merged.PixelHeight = existing.PixelHeight
	}
	return merged
}

var windowStateMinSizes = map[string]struct{ width, height int }{
	"main-window":        {minWindowWidth, minWindowHeight},
	playerWindowStateKey: {playerWindowMinWidth, playerWindowMinHeight},
	"split-window":       {760, 460},
	"browser-window":     {780, 520},
	"settings-window":    {700, 520},
	"quick-play-window":  {480, 520},
	"scan-window":        {680, 440},
	"config-form-window": {configFormMinWidth, configFormMinHeight},
	"player-info-window": {320, 400},
	"player-epg-window":  {320, 420},
	"player-cast-window": {360, 400},
}

func (s playerWindowStateStore) LoadWindowStates() (map[string]mygo.WindowState, error) {
	path, err := s.windowStatePath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var states map[string]mygo.WindowState
	if err := json.Unmarshal(data, &states); err != nil {
		return nil, err // a damaged file is ignored and replaced by the next save
	}
	areas := connectedDisplayWorkAreas()
	for key, ws := range states {
		if !playerWindowBoundsUsable(mygo.Rectangle{X: ws.X, Y: ws.Y, Width: ws.Width, Height: ws.Height}) {
			delete(states, key)
			continue
		}
		minSize := windowStateMinSizes[key]
		changed := false
		if ws.Width < minSize.width || ws.Height < minSize.height {
			ws.Width = max(ws.Width, minSize.width)
			ws.Height = max(ws.Height, minSize.height)
			changed = true
		}
		if len(areas) > 0 {
			// Always clamp saved normal restore bounds (even when Maximized or
			// FullScreen is true) so leaving maximized/fullscreen after
			// disconnecting an external display never restores off-screen.
			raw := mygo.Rectangle{X: ws.X, Y: ws.Y, Width: ws.Width, Height: ws.Height}
			if clamped := clampRectToWorkAreas(raw, areas); clamped != raw {
				ws.X, ws.Y, ws.Width, ws.Height = clamped.X, clamped.Y, clamped.Width, clamped.Height
				changed = true
			}
		}
		if changed {
			ws.PixelX, ws.PixelY, ws.PixelWidth, ws.PixelHeight = 0, 0, 0, 0
			states[key] = ws
		}
	}
	if s.manager != nil {
		if ws, ok := states[playerWindowStateKey]; ok && windowStateIsUsableNormal(ws) {
			s.manager.mu.Lock()
			if !s.manager.playerStateOverrideSet {
				s.manager.playerLastNormalState = ws
				s.manager.playerLastNormalStateSet = true
			}
			s.manager.mu.Unlock()
		}
	}
	return states, nil
}

func (s playerWindowStateStore) SaveWindowStates(states map[string]mygo.WindowState) error {
	if len(states) > 0 && s.manager != nil {
		s.manager.mu.Lock()
		override, ok := s.manager.playerStateOverride, s.manager.playerStateOverrideSet
		postRestore := s.manager.playerStateOverridePostRestore
		clamped, hasClamped := s.manager.playerStateOverrideClamped, s.manager.playerStateOverrideHasClamped
		inMiniOrFromMini := s.manager.playerFullScreenFromMini || s.manager.playerMaximizedFromMini || (s.manager.app != nil && s.manager.app.player.miniMode)
		if ok && postRestore && !inMiniOrFromMini {
			if ws, hasWS := states[playerWindowStateKey]; hasWS && !ws.Maximized && !ws.FullScreen && windowStateIsUsableNormal(ws) {
				if windowStateSameLogicalBounds(ws, override) || (hasClamped && windowStateMatchesRect(ws, clamped)) {
					// MyGo has captured the restored normal bounds; drop the
					// temporary post-restore guard so future resizes save directly.
					s.manager.clearPlayerWindowStateOverrideLocked()
					s.manager.playerLastNormalState = ws
					s.manager.playerLastNormalStateSet = true
					ok = false
				}
			}
		}
		if !ok && inMiniOrFromMini {
			bounds := s.manager.playerMiniSavedBounds
			hasBounds := s.manager.playerMiniHasBounds && playerWindowBoundsUsable(bounds)
			maximized := s.manager.playerMiniWasMaximized
			if s.manager.playerMaximizedFromMini {
				maximized = true
				if playerWindowBoundsUsable(s.manager.playerMaximizedFromMiniBounds) {
					bounds = s.manager.playerMaximizedFromMiniBounds
					hasBounds = true
				}
			}
			if hasBounds {
				override = mygo.WindowState{
					X: bounds.X, Y: bounds.Y, Width: bounds.Width, Height: bounds.Height,
					Maximized: maximized,
				}
				if last := s.manager.playerLastNormalState; s.manager.playerLastNormalStateSet && windowStateMatchesRect(last, bounds) {
					override.PixelX, override.PixelY = last.PixelX, last.PixelY
					override.PixelWidth, override.PixelHeight = last.PixelWidth, last.PixelHeight
				}
				ok = true
			} else if s.manager.playerLastNormalStateSet {
				override, ok = s.manager.playerLastNormalState, true
				if s.manager.playerMaximizedFromMini {
					override.Maximized = true
				}
				override.FullScreen = false
			}
		}
		if !ok && !inMiniOrFromMini {
			if ws, hasWS := states[playerWindowStateKey]; hasWS && windowStateIsUsableNormal(ws) {
				s.manager.playerLastNormalState = ws
				s.manager.playerLastNormalStateSet = true
			}
		}
		s.manager.mu.Unlock()
		if ok {
			states = maps.Clone(states)
			incoming, hasIncoming := states[playerWindowStateKey]
			states[playerWindowStateKey] = mergePlayerWindowStateOverride(incoming, hasIncoming, override, clamped, hasClamped)
		}
	}
	path, err := s.windowStatePath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(states, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o644)
}

func (m *windowManager) clearPlayerWindowStateOverrideLocked() {
	m.playerStateOverride = mygo.WindowState{}
	m.playerStateOverrideSet = false
	m.playerStateOverridePostRestore = false
	m.playerStateOverrideClamped = mygo.Rectangle{}
	m.playerStateOverrideHasClamped = false
}

func (m *windowManager) clearPlayerWindowStateOverride() {
	m.mu.Lock()
	m.clearPlayerWindowStateOverrideLocked()
	m.mu.Unlock()
}

// recordPlayerWindowStateOverride stores the pre-mini normal bounds that every
// subsequent window-state save must use for the player window, preserving any
// matching pre-mini Windows mixed-DPI native pixel bounds.
func (m *windowManager) recordPlayerWindowStateOverride(bounds mygo.Rectangle, maximized bool) {
	if !playerWindowBoundsUsable(bounds) {
		return
	}
	ws := mygo.WindowState{
		X: bounds.X, Y: bounds.Y, Width: bounds.Width, Height: bounds.Height, Maximized: maximized,
	}
	var clamped mygo.Rectangle
	hasClamped := false
	if m.app != nil {
		clamped = m.app.clampBoundsToWorkArea(bounds)
		hasClamped = playerWindowBoundsUsable(clamped)
	}
	m.mu.Lock()
	if m.playerLastNormalStateSet && windowStateSameLogicalBounds(m.playerLastNormalState, ws) && windowStateHasPixelBounds(m.playerLastNormalState) {
		ws.PixelX = m.playerLastNormalState.PixelX
		ws.PixelY = m.playerLastNormalState.PixelY
		ws.PixelWidth = m.playerLastNormalState.PixelWidth
		ws.PixelHeight = m.playerLastNormalState.PixelHeight
	}
	m.playerStateOverride = ws
	m.playerStateOverrideSet = true
	m.playerStateOverridePostRestore = false
	m.playerStateOverrideClamped = clamped
	m.playerStateOverrideHasClamped = hasClamped
	m.mu.Unlock()
}

// persistPlayerWindowStateNow rewrites window-state.json with the recorded
// override. MyGo saves only when its in-memory states are dirty; a close from a
// minimized Mini window can leave them clean with the compact frame already on
// disk, in which case SaveWindowStates never runs and the override would only
// apply at some later unrelated save.
func (m *windowManager) persistPlayerWindowStateNow() {
	m.mu.Lock()
	override, ok := m.playerStateOverride, m.playerStateOverrideSet
	clamped, hasClamped := m.playerStateOverrideClamped, m.playerStateOverrideHasClamped
	m.mu.Unlock()
	if !ok {
		return
	}
	store := playerWindowStateStore{manager: m}
	states, err := store.LoadWindowStates()
	if err != nil || states == nil {
		states = make(map[string]mygo.WindowState)
	}
	existing, hasExisting := states[playerWindowStateKey]
	states[playerWindowStateKey] = mergePlayerWindowStateOverride(existing, hasExisting, override, clamped, hasClamped)
	path, err := store.windowStatePath()
	if err != nil {
		return
	}
	data, err := json.MarshalIndent(states, "", "  ")
	if err != nil {
		return
	}
	_ = writeFileAtomic(path, data, 0o644)
}

// playerNativeSurfaceCloseAsync runs one detached player-window engine's
// blocking Stop/Close off the UI thread. Tests replace it to run the work
// inline and observe the detach-before-close order.
var playerNativeSurfaceCloseAsync = func(fn func()) { go fn() }

// playerNativeSurfaceCloseWait tracks those releases so tests and shutdown can
// wait for them under a bounded context without leaking waiter goroutines.
var playerNativeSurfaceCloseWait nativeTeardownTracker

// playerMiniWindowIsMinimized reports whether a Mini-mode frame is minimized,
// in which case its bounds must not be saved as the pre-mini geometry. Tests
// replace it for fakes that do not implement IsMinimized.
var playerMiniWindowIsMinimized = func(w playerMiniWindow) bool {
	if m, ok := w.(interface{ IsMinimized() bool }); ok && m != nil {
		return m.IsMinimized()
	}
	return false
}

type playerMiniWindow interface {
	Bounds() mygo.Rectangle
	IsFullScreen() bool
	IsMaximized() bool
	Restore()
	Unmaximize()
	Maximize()
	SetMinimumSize(int, int)
	SetBounds(mygo.Rectangle)
	SetSize(int, int)
	SetAlwaysOnTop(bool)
	Invalidate()
}

func (m *windowManager) miniModeWindow(win *mygo.Window) playerMiniWindow {
	if win == nil || win.IsDestroyed() {
		return nil
	}
	if m.playerMiniWindowOverride != nil {
		return m.playerMiniWindowOverride
	}
	if !mygo.App.IsReady() {
		return nil
	}
	return win
}

// restorePlayerBoundsAfterFullScreen returns a window that entered fullscreen
// from Mini mode to its pre-mini geometry and pin state now that the
// fullscreen exit animation finished.
func (m *windowManager) restorePlayerBoundsAfterFullScreen(win *mygo.Window, bounds mygo.Rectangle, pinned, wasMaximized bool) {
	if win == nil || win.IsDestroyed() {
		return
	}
	w := m.miniModeWindow(win)
	if playerWindowBoundsApplier != nil {
		playerWindowBoundsApplier(win, bounds, pinned)
	} else if w != nil {
		w.SetMinimumSize(playerWindowMinWidth, playerWindowMinHeight)
		if playerWindowBoundsUsable(bounds) {
			w.SetBounds(m.app.clampBoundsToWorkArea(bounds))
		}
		w.SetAlwaysOnTop(pinned)
	}
	if w == nil {
		return
	}
	if wasMaximized {
		w.Maximize()
	}
}

func (m *windowManager) togglePlayerMiniMode() {
	m.mu.Lock()
	win := m.playerWin
	pending := m.pendingMiniAfterFullScreenExit
	unmaximizing := m.pendingMiniAfterUnmaximize
	m.mu.Unlock()
	if unmaximizing {
		return
	}

	fullScreen := win != nil && !win.IsDestroyed() && win.IsFullScreen()
	switch playerMiniToggleAction(m.app.player.miniMode, pending, fullScreen) {
	case playerMiniExit:
		m.exitPlayerMiniMode(win)
	case playerMiniCancelPending:
		m.mu.Lock()
		m.pendingMiniAfterFullScreenExit = false
		m.mu.Unlock()
	case playerMiniDeferUntilFullScreenExit:
		m.mu.Lock()
		m.pendingMiniAfterFullScreenExit = true
		m.mu.Unlock()
		// Exit fullscreen outside m.mu because Windows delivers
		// OnLeaveFullScreen synchronously and that handler takes m.mu. A
		// synchronous exit applies Mini mode before this returns; an
		// asynchronous one applies it when the animation finishes.
		win.SetFullScreen(false)
		m.app.player.fullScreen = false
	case playerMiniEnterNow:
		m.applyPlayerMiniMode(win)
	}
}

// applyPlayerMiniMode saves the pre-mini bounds and pin state, then shrinks the
// player to a compact always-on-top window sized for the stream aspect. Safe
// with a nil or native-less window, where only the app state changes.
func (m *windowManager) applyPlayerMiniMode(win *mygo.Window) {
	w := m.miniModeWindow(win)
	if w != nil && w.IsFullScreen() {
		return
	}
	wasMaximized := w != nil && w.IsMaximized()
	if wasMaximized {
		m.mu.Lock()
		m.pendingMiniAfterUnmaximize = true
		m.mu.Unlock()
		w.Unmaximize()
		if w.IsMaximized() {
			// The OnUnmaximize callback normally finishes the transition. Arm a
			// fallback so a platform that never delivers it cannot wedge Mini mode.
			m.armPlayerMiniUnmaximizeFallback(win)
			return
		}
	}
	m.finishPlayerMiniMode(w, wasMaximized)
}

// stopPlayerMiniUnmaximizeTimerLocked cancels and invalidates the fallback timer.
// The caller must hold m.mu.
func (m *windowManager) stopPlayerMiniUnmaximizeTimerLocked() {
	m.playerMiniUnmaximizeTimerGen++
	if m.playerMiniUnmaximizeTimer != nil {
		m.playerMiniUnmaximizeTimer.Stop()
		m.playerMiniUnmaximizeTimer = nil
	}
}

// armPlayerMiniUnmaximizeFallback schedules the timer that finishes a deferred
// Mini transition when the platform never reports the unmaximize.
func (m *windowManager) armPlayerMiniUnmaximizeFallback(win *mygo.Window) {
	if win == nil || m.isDispatchClosed() || (m.app != nil && m.app.isShuttingDown()) {
		return
	}
	m.mu.Lock()
	m.stopPlayerMiniUnmaximizeTimerLocked()
	if m.playerWin != win || !m.pendingMiniAfterUnmaximize {
		m.mu.Unlock()
		return
	}
	gen := m.playerMiniUnmaximizeTimerGen
	m.playerMiniUnmaximizeTimer = time.AfterFunc(playerMiniUnmaximizeFallbackDelay, func() {
		m.enqueueDispatchUI(changePlayerChrome, func() {
			m.handlePlayerMiniUnmaximizeTimeoutGen(win, gen)
		})
	})
	m.mu.Unlock()
}

func (m *windowManager) handlePlayerMiniUnmaximizeTimeoutGen(win *mygo.Window, gen uint64) {
	if m.isDispatchClosed() || (m.app != nil && m.app.isShuttingDown()) {
		return
	}
	m.mu.Lock()
	if m.playerMiniUnmaximizeTimerGen != gen || m.playerWin != win || !m.pendingMiniAfterUnmaximize {
		m.mu.Unlock()
		return
	}
	m.stopPlayerMiniUnmaximizeTimerLocked()
	m.pendingMiniAfterUnmaximize = false
	m.mu.Unlock()
	w := m.miniModeWindow(win)
	if w == nil || w.IsFullScreen() {
		return
	}
	if w.IsMaximized() {
		// Retry unmaximize first (on GTK, Restore only deiconifies and does not
		// unmaximize), then fall back to Restore for platforms where Restore
		// exits maximized state. Enter Mini mode only if unmaximize actually
		// succeeded; otherwise abort so we never enter Mini while maximized.
		w.Unmaximize()
		if w.IsMaximized() {
			w.Restore()
		}
		if w.IsMaximized() {
			return
		}
	}
	m.finishPlayerMiniMode(w, true)
}

func (m *windowManager) handlePlayerUnmaximize(win *mygo.Window) {
	m.mu.Lock()
	if m.playerWin != win {
		m.mu.Unlock()
		return
	}
	if m.pendingMiniAfterUnmaximize {
		// The deferred callback can run after the OS has already maximized again.
		m.pendingMiniAfterUnmaximize = false
		m.stopPlayerMiniUnmaximizeTimerLocked()
		m.mu.Unlock()
		if w := m.miniModeWindow(win); w != nil && !w.IsFullScreen() && !w.IsMaximized() {
			m.finishPlayerMiniMode(w, true)
		}
		return
	}
	fromMiniMax := m.playerMaximizedFromMini
	postRestore := !fromMiniMax && m.playerStateOverrideSet && m.playerStateOverridePostRestore
	m.mu.Unlock()
	if fromMiniMax {
		m.restorePlayerBoundsAfterMiniMaximize(win)
		return
	}
	if postRestore {
		if w := m.miniModeWindow(win); w != nil && (w.IsFullScreen() || w.IsMaximized()) {
			return
		}
		m.mu.Lock()
		if m.playerWin == win && m.playerStateOverrideSet && m.playerStateOverridePostRestore {
			m.playerStateOverride.Maximized = false
		}
		m.mu.Unlock()
	}
}

// restorePlayerBoundsAfterMiniMaximize restores the pre-mini normal bounds
// after the user unmaximizes a player window that had been maximized directly
// from Mini mode. On Windows, Win32's restored rect still holds the compact
// Mini bounds until SetBounds overwrites it.
func (m *windowManager) restorePlayerBoundsAfterMiniMaximize(win *mygo.Window) {
	w := m.miniModeWindow(win)
	if w != nil && (w.IsFullScreen() || w.IsMaximized()) {
		return
	}
	m.mu.Lock()
	if m.playerWin != win || !m.playerMaximizedFromMini {
		m.mu.Unlock()
		return
	}
	restoreBounds := m.playerMaximizedFromMiniBounds
	m.playerMaximizedFromMini = false
	m.playerMaximizedFromMiniBounds = mygo.Rectangle{}
	m.playerRestoringFromMiniMax = true
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.playerRestoringFromMiniMax = false
		m.mu.Unlock()
	}()

	if w != nil {
		w.SetMinimumSize(playerWindowMinWidth, playerWindowMinHeight)
		if playerWindowBoundsUsable(restoreBounds) {
			w.SetBounds(m.app.clampBoundsToWorkArea(restoreBounds))
		} else if b := w.Bounds(); playerWindowBoundsUsable(b) {
			b.Width, b.Height = playerWindowWidth, playerWindowHeight
			w.SetBounds(m.app.clampBoundsToWorkArea(b))
		} else {
			w.SetSize(playerWindowWidth, playerWindowHeight)
		}
	}

	if playerWindowBoundsUsable(restoreBounds) {
		// Keep a post-restore override with Maximized: false until MyGo
		// captures the restored normal bounds or the user moves/resizes the
		// window, so an unrelated save before MyGo's 300ms capture timer
		// cannot write the stale compact Mini rect back to disk.
		m.recordPlayerWindowStateOverride(restoreBounds, false)
		m.mu.Lock()
		if m.playerStateOverrideSet {
			m.playerStateOverridePostRestore = true
		}
		m.mu.Unlock()
	} else {
		m.clearPlayerWindowStateOverride()
	}
}

// handlePlayerNormalGeometryChanged clears the temporary post-restore window
// state override once the user moves or resizes the unmaximized normal player
// window to new bounds.
func (m *windowManager) handlePlayerNormalGeometryChanged(win *mygo.Window) {
	m.mu.Lock()
	if (win != nil && m.playerWin != win) ||
		!m.playerStateOverrideSet ||
		!m.playerStateOverridePostRestore ||
		m.playerRestoringFromMiniMax ||
		m.playerMaximizedFromMini ||
		m.playerFullScreenFromMini ||
		(m.app != nil && m.app.player.miniMode) {
		m.mu.Unlock()
		return
	}
	override := m.playerStateOverride
	clamped := m.playerStateOverrideClamped
	hasClamped := m.playerStateOverrideHasClamped
	m.mu.Unlock()

	w := m.miniModeWindow(win)
	if w == nil || w.IsFullScreen() || w.IsMaximized() || playerMiniWindowIsMinimized(w) {
		return
	}
	b := w.Bounds()
	if !playerWindowBoundsUsable(b) || b.Width < playerWindowMinWidth || b.Height < playerWindowMinHeight {
		return
	}
	if windowStateMatchesRect(override, b) || (hasClamped && b == clamped) {
		return
	}
	m.clearPlayerWindowStateOverride()
}

func (m *windowManager) finishPlayerMiniMode(w playerMiniWindow, wasMaximized bool) {
	var savedBounds mygo.Rectangle
	hasBounds := false
	if w != nil {
		savedBounds = w.Bounds()
		// A minimized frame (Windows iconic bounds), a maximized frame (the
		// deferred transition ran before the unmaximize took effect) or any
		// invalid rect is not a usable pre-mini geometry: falling back to the
		// default Mini size is safer than later restoring 480x270 as the normal
		// player window.
		hasBounds = !w.IsMaximized() && playerWindowBoundsUsable(savedBounds) && !playerMiniWindowIsMinimized(w)
	}
	miniW, miniH := playerMiniDefaultWidth, playerMiniDefaultHeight
	if metrics := m.app.player.metrics; metrics != nil {
		miniW, miniH = playerMiniSizeForVideoAspect(metrics.Width, metrics.Height)
	}
	m.mu.Lock()
	m.pendingMiniAfterFullScreenExit = false
	m.pendingMiniAfterUnmaximize = false
	m.stopPlayerMiniUnmaximizeTimerLocked()
	m.playerMiniPrevPinned = m.app.player.pinned
	// Fullscreen or Maximize entered from Mini mode keeps the true pre-mini
	// bounds. If the user asks for Mini again while leaving that state, the
	// frame the system restored is still the compact one and must not replace them.
	if m.playerMaximizedFromMini && playerWindowBoundsUsable(m.playerMaximizedFromMiniBounds) {
		m.playerMiniSavedBounds = m.playerMaximizedFromMiniBounds
		m.playerMiniHasBounds = true
	} else if !(m.playerFullScreenFromMini && m.playerMiniHasBounds) {
		m.playerMiniSavedBounds = savedBounds
		m.playerMiniHasBounds = hasBounds
	}
	if !m.playerFullScreenFromMini {
		m.playerMiniWasMaximized = wasMaximized
	}
	m.playerFullScreenFromMini = false
	m.playerMaximizedFromMini = false
	m.playerMaximizedFromMiniBounds = mygo.Rectangle{}
	m.clearPlayerWindowStateOverrideLocked()
	m.mu.Unlock()
	if w != nil {
		w.SetMinimumSize(playerMiniMinWidth, playerMiniMinHeight)
		if hasBounds {
			w.SetBounds(m.app.clampBoundsToWorkArea(mygo.Rectangle{
				X:      savedBounds.X,
				Y:      savedBounds.Y,
				Width:  miniW,
				Height: miniH,
			}))
		} else {
			w.SetSize(miniW, miniH)
		}
		w.SetAlwaysOnTop(true)
	}
	m.app.player.miniMode = true
	m.app.player.pinned = true
	m.app.player.drawerOpen = false
	m.app.publishUI(changePlayerChrome | changePlayerTransport)
}

// exitPlayerMiniMode restores the bounds and pin state saved when Mini mode
// started, clamped to a connected display's work area, and returns the window
// to its open-time minimum size.
func (m *windowManager) exitPlayerMiniMode(win *mygo.Window) {
	m.mu.Lock()
	saved := m.playerMiniSavedBounds
	hasSaved := m.playerMiniHasBounds
	prevPinned := m.playerMiniPrevPinned
	wasMaximized := m.playerMiniWasMaximized
	m.playerMiniHasBounds = false
	m.playerMiniWasMaximized = false
	m.pendingMiniAfterFullScreenExit = false
	m.pendingMiniAfterUnmaximize = false
	m.stopPlayerMiniUnmaximizeTimerLocked()
	m.playerFullScreenFromMini = false
	m.playerMaximizedFromMini = false
	m.playerMaximizedFromMiniBounds = mygo.Rectangle{}
	m.mu.Unlock()
	m.app.player.miniMode = false
	m.app.player.pinned = prevPinned
	if w := m.miniModeWindow(win); w != nil {
		w.SetMinimumSize(playerWindowMinWidth, playerWindowMinHeight)
		if hasSaved {
			w.SetBounds(m.app.clampBoundsToWorkArea(saved))
		} else if b := w.Bounds(); playerWindowBoundsUsable(b) {
			// No pre-mini bounds were captured: grow back to the open-time size
			// in place, clamped so the larger window stays on screen. A
			// minimized/iconic frame is ignored in favor of the default size.
			b.Width, b.Height = playerWindowWidth, playerWindowHeight
			w.SetBounds(m.app.clampBoundsToWorkArea(b))
		} else {
			w.SetSize(playerWindowWidth, playerWindowHeight)
		}
		w.SetAlwaysOnTop(prevPinned)
		if wasMaximized {
			w.Maximize()
		}
	}
	m.app.publishUI(changePlayerChrome | changePlayerTransport)
}

func (m *windowManager) openMainWindow() *mygo.Window {
	m.mu.Lock()
	if m.mainWin != nil {
		win := m.mainWin
		m.mu.Unlock()
		m.trayMainHidden.Store(false)
		win.Restore()
		win.Show()
		win.Focus()
		m.refreshTrayMenu(false)
		return win
	}
	m.mainWinGen++
	winGen := m.mainWinGen
	m.mu.Unlock()

	workArea := mygo.Screen.PrimaryDisplay().WorkArea
	w, h := initialWindowSize(workArea)
	defaultSide := initialSidebarWidth(w)
	if !m.app.sidebarSized {
		m.app.defaultSidebarWidth = defaultSide
		if !m.app.sidebarWidthLoaded || m.app.sidebarWidth <= 0 {
			m.app.sidebarWidth = defaultSide
		}
		m.app.sidebarWidth = clampSidebarWidth(m.app.sidebarWidth)
		m.app.sidebarSized = true
	}

	gate := m.app.registerWindowNativeHidden(windowMain, false)
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:                i18n.T(m.app.settings.language, "饼干TV"),
		Width:                w,
		Height:               h,
		MinWidth:             minWindowWidth,
		MinHeight:            minWindowHeight,
		StateKey:             "main-window",
		TitleBarStyle:        mygo.TitleBarHiddenInset,
		TitleBarHeight:       platformTitleBarHeight(),
		TrafficLightPosition: platformTrafficLightPosition(),
		Vibrancy:             mygo.VibrancySidebar,
		BackgroundColor:      "light-dark(#f8f8f8, #000000)",
		Content:              ui.View(m.app.view),
	})

	win.OnFileDrop(func(e *mygo.FileDropEvent) {
		m.handleMainWindowFileDrop(e, winGen)
	})

	m.mu.Lock()
	m.mainWin = win
	m.mu.Unlock()
	m.trayMainHidden.Store(false)
	m.trackWindowVisibility(win, windowMain, gate)
	win.OnShow(func() {
		m.trayMainHidden.Store(false)
		m.refreshTrayMenu(false)
	})
	win.OnHide(func() {
		m.trayMainHidden.Store(true)
		m.refreshTrayMenu(false)
	})
	win.OnMinimize(func() { m.refreshTrayMenu(false) })
	win.OnRestore(func() { m.refreshTrayMenu(false) })

	m.forEachSidebarItem(func(item *mygo.MenuItem) {
		item.SetEnabled(true)
		item.SetChecked(!m.app.collapsed)
	})

	win.OnClose(func(e *mygo.CloseEvent) {
		if m.handleMainWindowCloseEvent(win, e) {
			return
		}
		m.handleMainWindowClose()
	})

	win.OnClosed(func() {
		m.mu.Lock()
		closedMain := m.mainWin == win
		if closedMain {
			m.mainWin = nil
			m.cancelDrop(winScopeMain)
			m.mainWinGen++
		}
		m.mu.Unlock()
		if closedMain {
			m.trayMainHidden.Store(false)
			// Close main-window-owned modals and LAN upload server cleanly, while preserving
			// app-lifetime hooks so open Settings / Quick Play / Player / Scan / ConfigForm windows keep working.
			m.mu.Lock()
			hasScanWin := m.scanWin != nil
			hasCfgFormWin := m.configFormWin != nil
			m.mu.Unlock()
			m.clearMainWindowTransientState(hasScanWin, hasCfgFormWin)
			m.forEachSidebarItem(func(item *mygo.MenuItem) { item.SetEnabled(false) })
			m.refreshTrayMenu(false)
		}
	})
	m.refreshTrayMenu(false)
	return win
}

// handleMainWindowClose clears any active Main-window taskbar/Dock progress
// while the window is still alive so closing Main mid-refresh never leaves an
// app-wide Dock/launcher progress bar stuck.
func (m *windowManager) handleMainWindowClose() {
	if m == nil || m.app == nil {
		return
	}
	m.app.flushUIStatePersist(false)
	if m.app.busyMessage != "" {
		m.setWindowProgress(winScopeMain, 0, mygo.ProgressNone)
	}
}

// clearMainWindowTransientState closes every modal the Main window owns and drops
// its destructive confirmation flags together with the targets they captured, so
// a confirmation armed when the window closes can never act on that stale target
// later or reappear on the next open. hasScanWin / hasCfgFormWin preserve state
// owned by windows that outlive Main, including their still-running work.
func (m *windowManager) clearMainWindowTransientState(hasScanWin, hasCfgFormWin bool) {
	if m == nil || m.app == nil {
		return
	}
	a := m.app
	a.stopLANUploadServer()
	if !hasCfgFormWin {
		m.clearConfigFormWindowTransientState()
	}
	a.closeAddChannelModal()
	a.closeShareLinkModal()
	// The incoming play-link confirmation is Main-owned too; closing Main must
	// not leave its captured credentials armed for the next open. It is not
	// cancelled by closeShareLinkModal: closing just the share sheet leaves it.
	a.cancelDeepLinkPlay()
	// Configs-page delete confirmation, plus the target captured when it opened.
	a.deleteConfirmOpen = false
	a.deleteConfirmTarget = configDeleteTarget{}
	a.deleteConfirmCfgTitle = ""
	a.editChModalOpen = false
	a.bumpEditChannelModalGen()
	a.clearModalWrites(modalWriteEditChannel)
	a.clearFavoriteEditSnapshot()
	a.detailChModalOpen = false
	// Configs-page batch delete, plus the targets captured when it opened.
	a.configsBatchDeleteOpen = false
	a.configsBatchDeleteIDs = nil
	a.configsBatchDeleteTargets = nil
	a.guideModalOpen = false
	a.channelMenuOpenKey = ""
	if !hasScanWin {
		a.stopScanTool()
		a.scanModalOpen = false
	}
	a.catModalOpen = false
	a.catRenameOrig = ""
	a.catRenameNew = ""
	a.catModalError = ""
	a.bumpCategoryModalGen()
	a.clearFavoriteGroupModal()
	a.batchMoveModalOpen = false
	a.batchMoveGroup = ""
	// Channels / Favorites pending batch-delete confirmation, and the category
	// manager's two-step inline delete confirmation.
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = false
	extra.batchDeleteFav = false
	extra.batchDeleteCfgID = ""
	extra.batchDeleteIDs = nil
	extra.batchDeleteCount = 0
	extra.catDeleteConfirmName = ""
	// The VOD/Series picker is Main-owned: closing Main must close it so a stale
	// season list cannot pop back up when Main is reopened.
	a.resetSeriesModal()
}
