package main

import (
	"log"
	"math"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/i18n"
	"kankan/internal/subtitle"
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

func toggleShortcutHint() string {
	if runtime.GOOS == "darwin" {
		return "⌥⌘S / ⌘\\"
	}
	return "Ctrl+Alt+S / Ctrl+\\"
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

// connectedDisplayWorkAreas returns the work area of every connected display.
// It is empty before App.Run and in headless tests, where the screen module is
// unavailable; callers then leave bounds untouched.
func connectedDisplayWorkAreas() (areas []mygo.Rectangle) {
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
	r.X = clampIntToRange(r.X, area.X, area.X+area.Width-r.Width)
	r.Y = clampIntToRange(r.Y, area.Y, area.Y+area.Height-r.Height)
	return r
}

// bestWorkAreaFor picks the work area that overlaps r the most. A window saved
// on a display that is no longer connected has no overlap, so the nearest
// display by center distance wins instead.
func bestWorkAreaFor(r mygo.Rectangle, areas []mygo.Rectangle) mygo.Rectangle {
	best := areas[0]
	bestOverlap := -1
	for _, area := range areas {
		ow := min(area.X+area.Width, r.X+r.Width) - max(area.X, r.X)
		oh := min(area.Y+area.Height, r.Y+r.Height) - max(area.Y, r.Y)
		overlap := max(ow, 0) * max(oh, 0)
		if overlap > bestOverlap {
			best, bestOverlap = area, overlap
		}
	}
	if bestOverlap > 0 {
		return best
	}
	rcx := r.X + r.Width/2
	rcy := r.Y + r.Height/2
	bestDist := -1
	for _, area := range areas {
		dx := area.X + area.Width/2 - rcx
		dy := area.Y + area.Height/2 - rcy
		dist := dx*dx + dy*dy
		if bestDist < 0 || dist < bestDist {
			best, bestDist = area, dist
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

// dispatchEntry is one queued UI callback together with the windows it may
// dirty. The worker drains a whole batch into one main-thread hop and one
// coalesced invalidation of the union of these scopes.
type dispatchEntry struct {
	fn    func()
	scope windowScope
}

// mergeDispatchScopes unions the scopes of one batch. An empty batch has no
// dirty scope; winScopeAll absorbs every other scope.
func mergeDispatchScopes(entries []dispatchEntry) windowScope {
	var scope windowScope
	for _, entry := range entries {
		scope |= entry.scope
	}
	return scope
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
		return i18n.T(lang, "kankan 播放器")
	}
	return title
}

// defaultConfigFormTitle localizes the generic config-form window title used
// when the caller opens the form without a specific title.
func defaultConfigFormTitle(lang string) string {
	return i18n.T(lang, "配置")
}

type windowManager struct {
	mu                    sync.Mutex
	mainWin               *mygo.Window
	playerWin             *mygo.Window
	playerInfoWin         *mygo.Window
	playerEPGWin          *mygo.Window
	playerCastWin         *mygo.Window
	quickWin              *mygo.Window
	settingsWin           *mygo.Window
	scanWin               *mygo.Window
	configFormWin         *mygo.Window
	browserWin            *mygo.Window
	splitWin              *mygo.Window
	mainWinGen            uint64
	quickWinGen           uint64
	playerMiniSavedBounds mygo.Rectangle
	playerMiniHasBounds   bool
	playerMiniPrevPinned  bool
	// pendingMiniAfterFullScreenExit defers the Mini-mode resize until macOS
	// finished its asynchronous fullscreen-exit animation; sizing the window
	// mid-animation lets the exit completion clobber the 480x270 bounds.
	pendingMiniAfterFullScreenExit bool
	// playerFullScreenFromMini records that fullscreen was entered straight
	// from Mini mode. The mini layout and pin state are cleared immediately so
	// fullscreen never renders mini chrome; the pre-mini bounds stay saved and
	// are restored when fullscreen exits.
	playerFullScreenFromMini bool
	app                      *app
	sidebarItem              *mygo.MenuItem

	dispatchMu     sync.Mutex
	dispatchQueue  []dispatchEntry
	dispatchWake   chan struct{}
	dispatchDone   chan struct{}
	dispatchClosed bool
	// dispatchRunner runs a batch on the UI thread; tests inject a synchronous
	// runner, production leaves it nil and uses mygo.RunOnMain.
	dispatchRunner func(func())

	// scopeInvalidateObserver observes invalidation scopes in tests.
	scopeInvalidateObserver func(windowScope)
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
	done := m.dispatchDone
	m.dispatchMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

// setDispatchRunner installs the main-thread runner used by the dispatch
// worker. Tests pass a synchronous function; production never calls this.
func (m *windowManager) setDispatchRunner(run func(func())) {
	m.dispatchMu.Lock()
	m.dispatchRunner = run
	m.dispatchMu.Unlock()
}

// setScopeInvalidateObserver records invalidation scopes for tests.
func (m *windowManager) setScopeInvalidateObserver(fn func(windowScope)) {
	m.mu.Lock()
	m.scopeInvalidateObserver = fn
	m.mu.Unlock()
}

// enqueueDispatch schedules fn on the UI thread with the conservative
// all-windows scope. Callers that know which windows they change should use
// enqueueDispatchScoped so unrelated windows keep their current frame.
func (m *windowManager) enqueueDispatch(fn func()) {
	m.enqueueDispatchScoped(winScopeAll, fn)
}

// enqueueDispatchScoped schedules fn and marks scope dirty. Calls are FIFO;
// the worker drains everything currently queued in one batch, runs the batch
// on the main thread, then invalidates the union of the batch's scopes once.
func (m *windowManager) enqueueDispatchScoped(scope windowScope, fn func()) {
	if fn == nil {
		return
	}
	if scope == winScopeNone {
		scope = winScopeAll
	}
	m.dispatchMu.Lock()
	if m.dispatchClosed {
		m.dispatchMu.Unlock()
		return
	}
	if m.dispatchWake == nil {
		m.dispatchWake = make(chan struct{}, 1)
		m.dispatchDone = make(chan struct{})
		wake := m.dispatchWake
		done := m.dispatchDone
		go func() {
			defer close(done)
			for range wake {
				for {
					batch, batchScope := m.takeDispatchBatch()
					if len(batch) == 0 {
						break
					}
					m.runDispatchBatch(batch, batchScope)
				}
			}
		}()
	}
	m.dispatchQueue = append(m.dispatchQueue, dispatchEntry{fn: fn, scope: scope})
	select {
	case m.dispatchWake <- struct{}{}:
	default:
	}
	m.dispatchMu.Unlock()
}

// takeDispatchBatch swaps out every queued callback. Draining under one lock
// keeps FIFO order and makes the batch atomic with respect to new enqueues.
func (m *windowManager) takeDispatchBatch() ([]dispatchEntry, windowScope) {
	m.dispatchMu.Lock()
	defer m.dispatchMu.Unlock()
	if m.dispatchClosed || len(m.dispatchQueue) == 0 {
		return nil, winScopeNone
	}
	batch := m.dispatchQueue
	m.dispatchQueue = nil
	return batch, mergeDispatchScopes(batch)
}

// runDispatchBatch executes one batch in a single main-thread hop and then
// invalidates the coalesced scope once. A panicking callback is logged and the
// rest of the batch still runs.
func (m *windowManager) runDispatchBatch(batch []dispatchEntry, scope windowScope) {
	if len(batch) == 0 {
		return
	}
	if scope == winScopeNone {
		scope = winScopeAll
	}
	m.runDispatchOnMain(func() {
		for _, entry := range batch {
			if entry.fn == nil {
				continue
			}
			if m.isDispatchClosed() {
				return
			}
			runDispatchCallback(entry.fn)
		}
		if m.isDispatchClosed() {
			return
		}
		m.invalidateScope(scope)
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
func runDispatchCallback(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("kankan: UI dispatch callback panicked: %v", r)
		}
	}()
	fn()
}

// bindAppHooks installs app-lifetime hooks so Settings, Quick Play, Player, and async workers
// stay safe and strictly FIFO-ordered on the UI thread even when the main window is closed and reopened.
func (m *windowManager) bindAppHooks() {
	registerWindowManager(m.app, m)
	m.app.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			m.enqueueDispatch(fn)
		},
		dispatchScoped: func(scope windowScope, fn func()) {
			m.enqueueDispatchScoped(scope, fn)
		},
		dispatchSync: func(fn func()) {
			if fn == nil || m.isDispatchClosed() {
				return
			}
			mygo.RunOnMain(func() {
				if m.isDispatchClosed() {
					return
				}
				fn()
				m.invalidateAllWindows()
			})
		},
		mainWin: func() *mygo.Window {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.mainWin
		},
		playerWin: func() *mygo.Window {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.playerWin
		},
		quickWin: func() *mygo.Window {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.quickWin
		},
		settingsWin: func() *mygo.Window {
			return m.settingsWindow()
		},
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
		closePlayerCompanions:  func() { m.closePlayerCompanionWindows() },
		togglePlayerFullScreen: func() { m.togglePlayerFullScreen() },
		togglePlayerMiniMode:   func() { m.togglePlayerMiniMode() },
		openQuick:              func() { m.openQuickPlayWindow() },
		closeQuick:             func() { m.closeQuickPlayWindow() },
		openSettings:           func() { m.openSettingsWindow() },
		openScan:               func() { m.openScanWindow() },
		closeScan:              func() { m.closeScanWindow() },
		openBrowser:            func() { m.openBrowserWindow() },
		closeBrowser:           func() { m.closeBrowserWindow() },
		openSplit:              func() { m.openSplitWindow() },
		closeSplit:             func() { m.closeSplitWindow() },
		openConfigForm:         func(title string) { m.openConfigFormWindow(title) },
		closeConfigForm:        func() { m.closeConfigFormWindow() },
		focusMain:              func() { m.openMainWindow() },
		invalidateAll: func() {
			m.invalidateAllWindows()
		},
		invalidateScope: func(scope windowScope) {
			m.invalidateScope(scope)
		},
		setPlayerTitle: func(title string) {
			m.setPlayerWindowTitle(title)
		},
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

// unregisterWindowManager drops an app's manager. Production never calls it (the
// app lives as long as the process); tests use it to leave no entry behind.
func unregisterWindowManager(a *app) {
	if a == nil {
		return
	}
	windowManagers.Delete(a)
}

// notifyLanguageChanged rebuilds the localized OS chrome (menu bar and native
// window titles) of a's window manager in the language just chosen.
func notifyLanguageChanged(a *app) {
	if a == nil {
		return
	}
	if v, ok := windowManagers.Load(a); ok {
		if m, _ := v.(*windowManager); m != nil {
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
		m.retitleOpenWindows()
		m.invalidateAllWindows()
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
	quickWin, scanWin, settingsWin := m.quickWin, m.scanWin, m.settingsWin
	browserWin, splitWin := m.browserWin, m.splitWin
	infoWin, epgWin, castWin := m.playerInfoWin, m.playerEPGWin, m.playerCastWin
	playerWin := m.playerWin
	m.mu.Unlock()

	for _, w := range []struct {
		win   *mygo.Window
		title string
	}{
		{quickWin, i18n.T(lang, "快速播放")},
		{scanWin, i18n.T(lang, "扫源工具")},
		{settingsWin, i18n.T(lang, "设置")},
		{browserWin, i18n.T(lang, "网页嗅探浏览器")},
		{splitWin, i18n.T(lang, "多画面分屏")},
		{infoWin, i18n.T(lang, "频道信息")},
		{epgWin, i18n.T(lang, "节目单")},
		{castWin, i18n.T(lang, "投电视")},
	} {
		if w.win != nil {
			applyWindowTitle(w.win, w.title)
		}
	}
	if playerWin == nil {
		return
	}
	if playerChannelWindowTitle(m.app.player.channel) != "" {
		return
	}
	applyWindowTitle(playerWin, playerWindowTitle(lang, ""))
}

// localizedWindowView wraps a window's view so its frame lays itself out in the
// reading direction of the current UI language before building any child.
func (a *app) localizedWindowView(view func(*ui.Context)) func(*ui.Context) {
	return func(c *ui.Context) {
		lobeApplyLangDirection(c, a.settings.language)
		view(c)
	}
}

func (m *windowManager) invalidateAllWindows() {
	m.invalidateScope(winScopeAll)
}

// windowsForScope returns the live windows a scope covers. Player scope
// includes the companion panels; settings scope includes the config form.
func (m *windowManager) windowsForScope(scope windowScope) []*mygo.Window {
	m.mu.Lock()
	defer m.mu.Unlock()
	var wins []*mygo.Window
	if scope&winScopeMain != 0 {
		wins = append(wins, m.mainWin)
	}
	if scope&winScopePlayer != 0 {
		wins = append(wins, m.playerWin, m.playerInfoWin, m.playerEPGWin, m.playerCastWin)
	}
	if scope&winScopeSettings != 0 {
		wins = append(wins, m.settingsWin, m.configFormWin)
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

// invalidateScope repaints only the windows named by scope, so a player-only
// dispatch does not redraw the settings, scan and quick-play windows.
func (m *windowManager) invalidateScope(scope windowScope) {
	if scope == winScopeNone {
		return
	}
	m.mu.Lock()
	observer := m.scopeInvalidateObserver
	m.mu.Unlock()
	if observer != nil {
		observer(scope)
	}
	for _, w := range m.windowsForScope(scope) {
		if w != nil && !w.IsDestroyed() {
			w.Invalidate()
		}
	}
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

func (m *windowManager) setupMenu() {
	lang := m.app.settings.language
	m.sidebarItem = &mygo.MenuItem{
		ID:          "toggle-sidebar",
		Label:       i18n.T(lang, "显示侧边栏"),
		Type:        mygo.MenuItemCheckbox,
		Checked:     !m.app.collapsed,
		Accelerator: "CmdOrCtrl+Alt+S",
		Click: func(item *mygo.MenuItem, _ *mygo.Window) {
			m.toggleSidebarFromMenu(item)
		},
	}

	settingsItem := &mygo.MenuItem{
		ID:          "open-settings",
		Label:       i18n.T(lang, "设置…"),
		Accelerator: "CmdOrCtrl+,",
		Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
			m.openSettingsWindow()
		},
	}

	openURLItem := &mygo.MenuItem{
		ID:          "open-quick-play",
		Label:       i18n.T(lang, "打开播放地址…"),
		Accelerator: "CmdOrCtrl+L",
		Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
			m.app.quickPlayError = ""
			m.openQuickPlayWindow()
		},
	}

	browserItem := &mygo.MenuItem{
		ID:          "open-browser",
		Label:       i18n.T(lang, "网页嗅探浏览器"),
		Accelerator: "CmdOrCtrl+B",
		Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
			m.openBrowserWindow()
		},
	}

	splitItem := &mygo.MenuItem{
		ID:          "open-split",
		Label:       i18n.T(lang, "多画面分屏"),
		Accelerator: "CmdOrCtrl+Shift+M",
		Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
			m.openSplitWindow()
		},
	}

	var topMenus []*mygo.MenuItem
	if runtime.GOOS == "darwin" {
		topMenus = append(topMenus, &mygo.MenuItem{
			Label: "kankan",
			Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleAbout},
				mygo.Separator(),
				settingsItem,
				mygo.Separator(),
				{Role: mygo.RoleServices},
				mygo.Separator(),
				{Role: mygo.RoleHide},
				{Role: mygo.RoleHideOthers},
				{Role: mygo.RoleUnhide},
				mygo.Separator(),
				{Role: mygo.RoleQuit},
			},
		})
	}

	fileSub := []*mygo.MenuItem{
		openURLItem,
		mygo.Separator(),
		browserItem,
		splitItem,
	}
	if runtime.GOOS != "darwin" {
		fileSub = append(fileSub, mygo.Separator(), settingsItem)
	}
	fileSub = append(fileSub, mygo.Separator(), &mygo.MenuItem{Role: mygo.RoleClose})

	topMenus = append(topMenus,
		&mygo.MenuItem{
			Label:   i18n.T(lang, "文件"),
			Submenu: fileSub,
		},
		&mygo.MenuItem{Role: mygo.RoleEditMenu},
		&mygo.MenuItem{
			Label: i18n.T(lang, "显示"),
			Submenu: []*mygo.MenuItem{
				m.sidebarItem,
				mygo.Separator(),
				{Role: mygo.RoleToggleFullScreen},
			},
		},
		&mygo.MenuItem{Role: mygo.RoleWindowMenu},
	)

	menu := mygo.NewMenu(topMenus)
	mygo.App.SetMenu(menu)
}

// toggleSidebarFromMenu applies the 显示侧边栏 menu choice: the sidebar hides when
// the item is unchecked. Only Main renders the sidebar, so only Main repaints
// (Perf #11) instead of every open window.
func (m *windowManager) toggleSidebarFromMenu(item *mygo.MenuItem) {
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
	m.invalidateScope(winScopeMain)
}

func (m *windowManager) syncSidebarMenu(collapsed bool) {
	if m.sidebarItem != nil {
		m.sidebarItem.SetChecked(!collapsed)
	}
}

func (m *windowManager) openQuickPlayWindow() *mygo.Window {
	title := i18n.T(m.app.settings.language, "快速播放")
	m.mu.Lock()
	if m.quickWin != nil {
		win := m.quickWin
		m.mu.Unlock()
		win.SetTitle(title)
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.quickWinGen++
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           title,
		Width:           640,
		Height:          700,
		MinWidth:        480,
		MinHeight:       520,
		StateKey:        "quick-play-window",
		BackgroundColor: "light-dark(#f8f8f8, #000000)",
		Content:         ui.View(m.app.localizedWindowView(m.app.quickPlayWindowView)),
	})

	m.mu.Lock()
	m.quickWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.mu.Lock()
		if m.quickWin == win {
			m.quickWin = nil
			m.quickWinGen++
		}
		m.mu.Unlock()
		if m.app != nil {
			m.app.nextQuickProbeSeq()
			m.app.setQuickLinkProbe(modalLinkProbe{})
		}
	})
	return win
}

func (m *windowManager) closeQuickPlayWindow() {
	m.mu.Lock()
	win := m.quickWin
	m.mu.Unlock()
	if win != nil {
		win.Close()
	}
}

func (m *windowManager) openScanWindow() *mygo.Window {
	title := i18n.T(m.app.settings.language, "扫源工具")
	m.mu.Lock()
	if m.scanWin != nil {
		win := m.scanWin
		m.mu.Unlock()
		win.SetTitle(title)
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           title,
		Width:           900,
		Height:          600,
		MinWidth:        680,
		MinHeight:       440,
		StateKey:        "scan-window",
		BackgroundColor: "light-dark(#f8f8f8, #000000)",
		Content:         ui.View(m.app.localizedWindowView(m.app.scanWindowView)),
	})

	m.mu.Lock()
	m.scanWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.mu.Lock()
		closedScan := m.scanWin == win
		if closedScan {
			m.scanWin = nil
		}
		m.mu.Unlock()
		if closedScan {
			m.app.scanWinGen++
			m.app.stopScanTool()
			m.app.scanModalOpen = false
		}
	})
	return win
}

func (m *windowManager) closeScanWindow() {
	m.mu.Lock()
	win := m.scanWin
	m.mu.Unlock()
	if win != nil {
		win.Close()
	}
}

// openBrowserWindow opens (or refocuses) the built-in sniffer browser window.
// The browser runtime attaches right after creation so its tabs can build their
// web views for the first frame.
func (m *windowManager) openBrowserWindow() *mygo.Window {
	title := i18n.T(m.app.settings.language, "网页嗅探浏览器")
	m.mu.Lock()
	if m.browserWin != nil {
		win := m.browserWin
		m.mu.Unlock()
		win.SetTitle(title)
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           title,
		Width:           1120,
		Height:          740,
		MinWidth:        780,
		MinHeight:       520,
		StateKey:        "browser-window",
		BackgroundColor: "light-dark(#f8f8f8, #000000)",
		Content:         ui.View(m.app.localizedWindowView(m.app.browserWindowView)),
	})
	m.app.attachBrowserWindow(win)

	m.mu.Lock()
	m.browserWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.mu.Lock()
		closedBrowser := m.browserWin == win
		if closedBrowser {
			m.browserWin = nil
		}
		m.mu.Unlock()
		if closedBrowser {
			m.app.closeBrowserRuntime()
		}
	})
	return win
}

func (m *windowManager) closeBrowserWindow() {
	m.mu.Lock()
	win := m.browserWin
	m.mu.Unlock()
	if win != nil {
		win.Close()
	}
}

// openSplitWindow opens (or refocuses) the independent multi-view window. The
// first slot is seeded from the main player before the first frame, without
// touching main-player playback.
func (m *windowManager) openSplitWindow() *mygo.Window {
	title := i18n.T(m.app.settings.language, "多画面分屏")
	m.mu.Lock()
	if m.splitWin != nil {
		win := m.splitWin
		m.mu.Unlock()
		win.SetTitle(title)
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	m.app.seedSplitSlotFromCurrentPlayer()
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           title,
		Width:           1160,
		Height:          700,
		MinWidth:        760,
		MinHeight:       460,
		StateKey:        "split-window",
		BackgroundColor: "#000000",
		Content:         ui.View(m.app.localizedWindowView(m.app.splitWindowView)),
	})

	m.mu.Lock()
	m.splitWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.mu.Lock()
		closedSplit := m.splitWin == win
		if closedSplit {
			m.splitWin = nil
		}
		m.mu.Unlock()
		if closedSplit {
			m.app.closeSplitRuntime()
		}
	})
	return win
}

func (m *windowManager) closeSplitWindow() {
	m.mu.Lock()
	win := m.splitWin
	m.mu.Unlock()
	if win != nil {
		win.Close()
	}
}

func (m *windowManager) openConfigFormWindow(title string) *mygo.Window {
	if strings.TrimSpace(title) == "" {
		title = defaultConfigFormTitle(m.app.settings.language)
	}
	m.mu.Lock()
	if m.configFormWin != nil {
		win := m.configFormWin
		m.mu.Unlock()
		win.SetTitle(title)
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           title,
		Width:           configFormWidth,
		Height:          configFormHeight,
		MinWidth:        configFormMinWidth,
		MinHeight:       configFormMinHeight,
		StateKey:        "config-form-window",
		BackgroundColor: "light-dark(#f8f8f8, #000000)",
		Content:         ui.View(m.app.localizedWindowView(m.app.configFormWindowView)),
	})

	m.mu.Lock()
	m.configFormWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.mu.Lock()
		closedForm := m.configFormWin == win
		if closedForm {
			m.configFormWin = nil
		}
		m.mu.Unlock()
		if closedForm {
			m.app.addModalOpen = false
			m.app.addModalBusy = false
			m.app.addModalGen++
			m.app.editCfgModalOpen = false
		}
	})
	return win
}

func (m *windowManager) closeConfigFormWindow() {
	m.mu.Lock()
	win := m.configFormWin
	m.mu.Unlock()
	if win != nil {
		win.Close()
	}
}

func (m *windowManager) openSettingsWindow() *mygo.Window {
	title := i18n.T(m.app.settings.language, "设置")
	m.mu.Lock()
	if m.settingsWin != nil {
		win := m.settingsWin
		m.mu.Unlock()
		win.SetTitle(title)
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:                title,
		Width:                820,
		Height:               660,
		MinWidth:             700,
		MinHeight:            520,
		StateKey:             "settings-window",
		TitleBarStyle:        mygo.TitleBarHiddenInset,
		TitleBarHeight:       platformTitleBarHeight(),
		TrafficLightPosition: platformTrafficLightPosition(),
		Vibrancy:             mygo.VibrancySidebar,
		BackgroundColor:      "light-dark(#f8f8f8, #000000)",
		Content:              ui.View(m.app.localizedWindowView(m.app.settingsWindowView)),
	})

	m.mu.Lock()
	m.settingsWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.mu.Lock()
		closedSettings := m.settingsWin == win
		if closedSettings {
			m.settingsWin = nil
		}
		m.mu.Unlock()
		if closedSettings {
			m.clearSettingsWindowTransientState()
		}
	})
	return win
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
	a.resetConfirmOpen = false
	// Replace-mode restore captures no path up front — the file dialog opens only
	// from the confirm action — so disarming the flag fully cancels it.
	a.backupReplaceConfirmOpen = false
	a.asrDeleteConfirmOpen = false
	a.asrDeleteConfirmSpec = subtitle.ASRModelSpec{}
	a.asrDeleteConfirmName = ""
	a.dangerConfirmKind = ""
	a.updateLogModalOpen = false
	a.faqModalOpen = false
	a.clearProxySheetState()
	a.settingsSubSheet = ""
}

func (m *windowManager) openPlayerInfoWindow() *mygo.Window {
	title := i18n.T(m.app.settings.language, "频道信息")
	m.mu.Lock()
	if m.playerInfoWin != nil {
		win := m.playerInfoWin
		m.mu.Unlock()
		win.SetTitle(title)
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           title,
		Width:           380,
		Height:          580,
		MinWidth:        320,
		MinHeight:       400,
		StateKey:        "player-info-window",
		TitleBarStyle:   mygo.TitleBarHidden,
		BackgroundColor: "#000000",
		Content:         ui.View(m.app.localizedWindowView(m.app.playerInfoWindowView)),
	})

	m.mu.Lock()
	m.playerInfoWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.mu.Lock()
		if m.playerInfoWin == win {
			m.playerInfoWin = nil
		}
		m.mu.Unlock()
	})
	return win
}

func (m *windowManager) openPlayerEPGWindow() *mygo.Window {
	title := i18n.T(m.app.settings.language, "节目单")
	m.mu.Lock()
	if m.playerEPGWin != nil {
		win := m.playerEPGWin
		m.mu.Unlock()
		win.SetTitle(title)
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           title,
		Width:           380,
		Height:          640,
		MinWidth:        320,
		MinHeight:       420,
		StateKey:        "player-epg-window",
		TitleBarStyle:   mygo.TitleBarHidden,
		BackgroundColor: "#000000",
		Content:         ui.View(m.app.localizedWindowView(m.app.playerEPGWindowView)),
	})

	m.mu.Lock()
	m.playerEPGWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.mu.Lock()
		if m.playerEPGWin == win {
			m.playerEPGWin = nil
		}
		m.mu.Unlock()
	})
	return win
}

func (m *windowManager) openPlayerCastWindow() *mygo.Window {
	title := i18n.T(m.app.settings.language, "投电视")
	m.mu.Lock()
	if m.playerCastWin != nil {
		win := m.playerCastWin
		m.mu.Unlock()
		win.SetTitle(title)
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           title,
		Width:           420,
		Height:          540,
		MinWidth:        360,
		MinHeight:       400,
		StateKey:        "player-cast-window",
		TitleBarStyle:   mygo.TitleBarHidden,
		BackgroundColor: "#000000",
		Content:         ui.View(m.app.localizedWindowView(m.app.playerCastWindowView)),
	})

	m.mu.Lock()
	m.playerCastWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.mu.Lock()
		closedCast := m.playerCastWin == win
		if closedCast {
			m.playerCastWin = nil
		}
		m.mu.Unlock()
		if closedCast {
			m.app.cancelDLNADiscovery()
			m.app.player.dlnaModalOpen = false
		}
	})
	return win
}

func (m *windowManager) closePlayerCompanionWindows() {
	m.mu.Lock()
	wins := []*mygo.Window{m.playerInfoWin, m.playerEPGWin, m.playerCastWin}
	m.mu.Unlock()
	for _, w := range wins {
		if w != nil && !w.IsDestroyed() {
			w.Close()
		}
	}
}

func (m *windowManager) openPlayerWindow() *mygo.Window {
	m.mu.Lock()
	if m.playerWin != nil {
		win := m.playerWin
		m.mu.Unlock()
		win.SetAlwaysOnTop(m.app.player.pinned)
		win.Invalidate()
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           i18n.T(m.app.settings.language, "kankan 播放器"),
		Width:           playerWindowWidth,
		Height:          playerWindowHeight,
		MinWidth:        playerWindowMinWidth,
		MinHeight:       playerWindowMinHeight,
		StateKey:        "player-window",
		TitleBarStyle:   mygo.TitleBarHidden,
		BackgroundColor: "#000000",
		Content: ui.View(m.app.localizedWindowView(func(c *ui.Context) {
			m.app.playerView(c, func(pinned bool) {
				m.mu.Lock()
				pw := m.playerWin
				m.mu.Unlock()
				if pw != nil && !pw.IsDestroyed() {
					pw.SetAlwaysOnTop(pinned)
				}
			})
		})),
	})
	if m.app.player.pinned {
		win.SetAlwaysOnTop(true)
	}
	win.OnEnterFullScreen(func() {
		m.handlePlayerEnterFullScreen(win)
	})
	win.OnLeaveFullScreen(func() {
		m.handlePlayerLeaveFullScreen(win)
	})
	// MyGo captures the StateKey bounds from OnClose onwards, so leaving Mini
	// mode must happen here (before closeState) rather than in OnClosed: a quit
	// straight from the mini window must not remember 480x270 as the normal
	// player-window size.
	win.OnClose(func(e *mygo.CloseEvent) {
		m.handlePlayerWindowClosing(win)
	})

	m.mu.Lock()
	m.playerWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.handlePlayerWindowClosed(win)
	})
	return win
}

// handlePlayerEnterFullScreen runs when the player window enters fullscreen.
// Entering fullscreen straight from Mini mode clears the compact layout and
// restores the pre-mini pin state immediately, so fullscreen never renders
// mini chrome; the pre-mini bounds stay saved for the return from fullscreen.
func (m *windowManager) handlePlayerEnterFullScreen(win *mygo.Window) {
	m.mu.Lock()
	// A late callback from a replaced player window must not disturb the
	// current window's fullscreen or Mini-mode state.
	stale := win != nil && m.playerWin != nil && m.playerWin != win
	wasMini := false
	prevPinned := false
	if !stale {
		// Entering fullscreen cancels a deferred mini transition.
		m.pendingMiniAfterFullScreenExit = false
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
	}
	m.invalidateScope(winScopePlayer | winScopeMain)
}

// handlePlayerWindowClosing restores the normal (pre-mini) bounds while the
// window is still closable but before MyGo captures its StateKey, so closing
// or quitting from Mini mode does not overwrite the remembered window size.
func (m *windowManager) handlePlayerWindowClosing(win *mygo.Window) {
	m.mu.Lock()
	current := m.playerWin == win
	mini := m.app.player.miniMode
	m.mu.Unlock()
	if !current || !mini {
		return
	}
	m.exitPlayerMiniMode(win)
}

func (m *windowManager) handlePlayerWindowClosed(win *mygo.Window) {
	m.mu.Lock()
	closedPlayer := m.playerWin == win
	prevPinned := m.playerMiniPrevPinned
	if closedPlayer {
		m.playerWin = nil
		m.playerMiniHasBounds = false
		m.playerMiniPrevPinned = false
		m.pendingMiniAfterFullScreenExit = false
		m.playerFullScreenFromMini = false
	}
	m.mu.Unlock()
	if closedPlayer {
		wasMini := m.app.player.miniMode
		m.closePlayerCompanionWindows()
		m.app.closePlayerSession()
		// A full player-window close is the only teardown allowed to close the
		// in-process native surface; channel switches keep it warm.
		m.app.stopNativePlayerSurface()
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
	m.mu.Unlock()
	if win == nil || win.IsDestroyed() {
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
	win.Invalidate()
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
	stale := win != nil && m.playerWin != nil && m.playerWin != win
	applyMini := false
	restoreFromMini := false
	var restoreBounds mygo.Rectangle
	prevPinned := false
	if !stale {
		m.app.player.fullScreen = false
		applyMini = m.pendingMiniAfterFullScreenExit
		m.pendingMiniAfterFullScreenExit = false
		if !applyMini && m.playerFullScreenFromMini {
			restoreFromMini = true
			restoreBounds = m.playerMiniSavedBounds
			prevPinned = m.playerMiniPrevPinned
			m.playerFullScreenFromMini = false
			m.playerMiniHasBounds = false
		}
	}
	m.mu.Unlock()
	if stale {
		return
	}
	if restoreFromMini {
		m.restorePlayerBoundsAfterFullScreen(win, restoreBounds, prevPinned)
	}
	if applyMini {
		m.applyPlayerMiniMode(win)
		return
	}
	m.invalidateScope(winScopePlayer | winScopeMain)
}

// restorePlayerBoundsAfterFullScreen returns a window that entered fullscreen
// from Mini mode to its pre-mini geometry and pin state now that the
// fullscreen exit animation finished.
func (m *windowManager) restorePlayerBoundsAfterFullScreen(win *mygo.Window, bounds mygo.Rectangle, pinned bool) {
	if win == nil || win.IsDestroyed() {
		return
	}
	win.SetMinimumSize(playerWindowMinWidth, playerWindowMinHeight)
	if bounds.Width > 0 && bounds.Height > 0 {
		win.SetBounds(m.app.clampBoundsToWorkArea(bounds))
	}
	win.SetAlwaysOnTop(pinned)
	win.Invalidate()
}

func (m *windowManager) togglePlayerMiniMode() {
	m.mu.Lock()
	win := m.playerWin
	pending := m.pendingMiniAfterFullScreenExit
	m.mu.Unlock()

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
	var savedBounds mygo.Rectangle
	hasBounds := false
	if win != nil && !win.IsDestroyed() && !win.IsFullScreen() {
		savedBounds = win.Bounds()
		hasBounds = savedBounds.Width > 0 && savedBounds.Height > 0
	}
	miniW, miniH := playerMiniDefaultWidth, playerMiniDefaultHeight
	if metrics := m.app.player.metrics; metrics != nil {
		miniW, miniH = playerMiniSizeForVideoAspect(metrics.Width, metrics.Height)
	}
	m.mu.Lock()
	m.pendingMiniAfterFullScreenExit = false
	m.playerMiniPrevPinned = m.app.player.pinned
	// Fullscreen entered from Mini mode keeps the true pre-mini bounds. If the
	// user asks for Mini again while leaving that fullscreen, the frame the
	// system restored is still the compact one and must not replace them.
	if !(m.playerFullScreenFromMini && m.playerMiniHasBounds) {
		m.playerMiniSavedBounds = savedBounds
		m.playerMiniHasBounds = hasBounds
	}
	m.playerFullScreenFromMini = false
	m.mu.Unlock()
	if win != nil && !win.IsDestroyed() {
		win.SetMinimumSize(playerMiniMinWidth, playerMiniMinHeight)
		if hasBounds {
			win.SetBounds(m.app.clampBoundsToWorkArea(mygo.Rectangle{
				X:      savedBounds.X,
				Y:      savedBounds.Y,
				Width:  miniW,
				Height: miniH,
			}))
		} else {
			win.SetSize(miniW, miniH)
		}
		win.SetAlwaysOnTop(true)
		win.Invalidate()
	}
	m.app.player.miniMode = true
	m.app.player.pinned = true
	m.app.player.drawerOpen = false
}

// exitPlayerMiniMode restores the bounds and pin state saved when Mini mode
// started, clamped to a connected display's work area, and returns the window
// to its open-time minimum size.
func (m *windowManager) exitPlayerMiniMode(win *mygo.Window) {
	m.mu.Lock()
	saved := m.playerMiniSavedBounds
	hasSaved := m.playerMiniHasBounds
	prevPinned := m.playerMiniPrevPinned
	m.playerMiniHasBounds = false
	m.pendingMiniAfterFullScreenExit = false
	m.playerFullScreenFromMini = false
	m.mu.Unlock()
	m.app.player.miniMode = false
	m.app.player.pinned = prevPinned
	if win != nil && !win.IsDestroyed() {
		win.SetMinimumSize(playerWindowMinWidth, playerWindowMinHeight)
		if hasSaved {
			win.SetBounds(m.app.clampBoundsToWorkArea(saved))
		} else if b := win.Bounds(); b.Width > 0 && b.Height > 0 {
			// No pre-mini bounds were captured: grow back to the open-time size
			// in place, clamped so the larger window stays on screen.
			b.Width, b.Height = playerWindowWidth, playerWindowHeight
			win.SetBounds(m.app.clampBoundsToWorkArea(b))
		} else {
			win.SetSize(playerWindowWidth, playerWindowHeight)
		}
		win.SetAlwaysOnTop(prevPinned)
		win.Invalidate()
	}
}

func (m *windowManager) openMainWindow() *mygo.Window {
	m.mu.Lock()
	if m.mainWin != nil {
		win := m.mainWin
		m.mu.Unlock()
		win.Restore()
		win.Show()
		win.Focus()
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
		if m.app.sidebarWidth <= 0 {
			m.app.sidebarWidth = defaultSide
		}
		m.app.sidebarWidth = clampSidebarWidth(m.app.sidebarWidth)
		m.app.sidebarSized = true
	}

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:                "kankan",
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
		Content:              ui.View(m.app.localizedWindowView(m.app.view)),
	})

	win.OnFileDrop(func(e *mygo.FileDropEvent) {
		for _, p := range e.Paths {
			ext := strings.ToLower(filepath.Ext(p))
			if ext != ".m3u" && ext != ".m3u8" && ext != ".txt" {
				continue
			}
			m.app.importDroppedFileAsync(p, winGen)
		}
	})

	m.mu.Lock()
	m.mainWin = win
	m.mu.Unlock()

	if m.sidebarItem != nil {
		m.sidebarItem.SetEnabled(true)
		m.sidebarItem.SetChecked(!m.app.collapsed)
	}

	win.OnClosed(func() {
		m.mu.Lock()
		closedMain := m.mainWin == win
		if closedMain {
			m.mainWin = nil
			m.mainWinGen++
		}
		m.mu.Unlock()
		if closedMain {
			// Close main-window-owned modals and LAN upload server cleanly, while preserving
			// app-lifetime hooks so open Settings / Quick Play / Player / Scan / ConfigForm windows keep working.
			m.mu.Lock()
			hasScanWin := m.scanWin != nil
			hasCfgFormWin := m.configFormWin != nil
			m.mu.Unlock()
			m.clearMainWindowTransientState(hasScanWin, hasCfgFormWin)
			if m.sidebarItem != nil {
				m.sidebarItem.SetEnabled(false)
			}
		}
	})
	return win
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
		a.closeAddConfigModal()
		a.editCfgModalOpen = false
	}
	a.closeAddChannelModal()
	// Configs-page delete confirmation, plus the target captured when it opened.
	a.deleteConfirmOpen = false
	a.deleteConfirmCfgID = ""
	a.deleteConfirmCfgTitle = ""
	a.editChModalOpen = false
	a.detailChModalOpen = false
	// Configs-page batch delete, plus the IDs captured when it opened.
	a.configsBatchDeleteOpen = false
	a.configsBatchDeleteIDs = nil
	a.guideModalOpen = false
	a.channelMenuOpenKey = ""
	if !hasScanWin {
		a.scanWinGen++
		a.stopScanTool()
		a.scanModalOpen = false
	}
	a.catModalOpen = false
	a.batchMoveModalOpen = false
	// Channels / Favorites pending batch-delete confirmation, and the category
	// manager's two-step inline delete confirmation.
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = false
	extra.batchDeleteFav = false
	extra.batchDeleteCfgID = ""
	extra.batchDeleteIDs = nil
	extra.batchDeleteCount = 0
	extra.catDeleteConfirmName = ""
}
