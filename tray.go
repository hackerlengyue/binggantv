package main

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/egoist/mygo"

	"binggantv/internal/i18n"
)

const trayMainID = "binggantv-main"

// trayAdapter abstracts mygo.Tray so lifecycle, menu rebuilds, close-to-tray,
// and click restoration can be verified in headless unit tests with zero
// native tray calls.
type trayAdapter interface {
	SetToolTip(tip string)
	SetMenu(menu *mygo.Menu)
	OnClick(fn func()) func()
	Destroy()
}

type trayFactory func(opts mygo.TrayOptions) (trayAdapter, error)

type mygoTrayAdapter struct {
	tray atomic.Pointer[mygo.Tray]
}

func (a *mygoTrayAdapter) SetToolTip(tip string) {
	if a == nil {
		return
	}
	if t := a.tray.Load(); t != nil {
		t.SetToolTip(tip)
	}
}

func (a *mygoTrayAdapter) SetMenu(menu *mygo.Menu) {
	if a == nil {
		return
	}
	if t := a.tray.Load(); t != nil {
		t.SetMenu(menu)
	}
}

func (a *mygoTrayAdapter) OnClick(fn func()) func() {
	if a == nil {
		return func() {}
	}
	if t := a.tray.Load(); t != nil {
		return t.OnClick(fn)
	}
	return func() {}
}

func (a *mygoTrayAdapter) Destroy() {
	if a == nil {
		return
	}
	if t := a.tray.Swap(nil); t != nil {
		t.Destroy()
	}
}

func newNativeTrayAdapter(opts mygo.TrayOptions) (trayAdapter, error) {
	t, err := mygo.NewTray(opts)
	if err != nil {
		return nil, err
	}
	a := &mygoTrayAdapter{}
	a.tray.Store(t)
	return a, nil
}

// trayMainWindowSurface abstracts the Hide method on the main window so
// close-to-tray behavior can be tested headlessly without a native window.
type trayMainWindowSurface interface {
	Hide()
}

type trayMenuSnapshot struct {
	lang         string
	mainVisible  bool
	playerActive bool
	playing      bool
	muted        bool
	hasPlaylist  bool
}

var (
	trayIconOnce  sync.Once
	trayIconBytes []byte

	pendingTrayMu  sync.Mutex
	pendingTrayMgr = map[*windowManager]bool{}
)

// defaultShowTrayIcon returns the platform-appropriate default for showing the
// system tray icon: off by default on macOS (menu bar clutter), on by default
// on Windows and Linux.
func defaultShowTrayIcon() bool {
	return defaultShowTrayIconForOS(runtime.GOOS)
}

func defaultShowTrayIconForOS(goos string) bool {
	return goos != "darwin"
}

// trayTemplateIconPNG returns a cached 32x32 monochrome template PNG (16x16 pt
// @2x) suitable for macOS menu bar tinting as well as Windows/Linux dark and
// light notification areas.
func trayTemplateIconPNG() []byte {
	trayIconOnce.Do(func() {
		trayIconBytes = buildTrayTemplateIconPNG()
	})
	return trayIconBytes
}

func buildTrayTemplateIconPNG() []byte {
	const size = 32
	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	setAlpha := func(x, y int, a uint8) {
		if x < 0 || x >= size || y < 0 || y >= size || a == 0 {
			return
		}
		cur := img.NRGBAAt(x, y)
		if a > cur.A {
			img.SetNRGBA(x, y, color.NRGBA{R: 0, G: 0, B: 0, A: a})
		}
	}

	// Draw two subtle top antennas converging toward the top bezel.
	drawLine := func(x0, y0, x1, y1, halfWidth float64) {
		dx, dy := x1-x0, y1-y0
		segLenSq := dx*dx + dy*dy
		if segLenSq == 0 {
			return
		}
		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				px, py := float64(x)+0.5, float64(y)+0.5
				t := ((px-x0)*dx + (py-y0)*dy) / segLenSq
				if t < 0 {
					t = 0
				} else if t > 1 {
					t = 1
				}
				cx, cy := x0+t*dx, y0+t*dy
				dist := math.Hypot(px-cx, py-cy)
				if dist < halfWidth+0.75 {
					cov := math.Max(0, math.Min(1, halfWidth+0.75-dist))
					setAlpha(x, y, uint8(math.Round(cov*255)))
				}
			}
		}
	}
	drawLine(10.5, 4.0, 15.0, 9.0, 1.1)
	drawLine(21.5, 4.0, 17.0, 9.0, 1.1)

	// Rounded TV frame: outer box [3..29] x [9..28], stroke width 2.4px, radius 4.5px.
	roundedRectSDF := func(px, py, x0, y0, x1, y1, r float64) float64 {
		cx, cy := (x0+x1)/2, (y0+y1)/2
		hx, hy := (x1-x0)/2-r, (y1-y0)/2-r
		qx := math.Abs(px-cx) - hx
		qy := math.Abs(py-cy) - hy
		return math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - r
	}

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			dOuter := roundedRectSDF(px, py, 3.0, 9.0, 29.0, 28.0, 4.5)
			dInner := roundedRectSDF(px, py, 5.5, 11.5, 26.5, 25.5, 2.5)
			dRing := math.Max(dOuter, -dInner)
			if dRing < 0.75 {
				cov := math.Max(0, math.Min(1, 0.75-dRing))
				setAlpha(x, y, uint8(math.Round(cov*255)))
			}
		}
	}

	// Solid play triangle centered inside the TV screen.
	ax, ay := 13.0, 14.5
	bx, by := 13.0, 22.5
	cx, cy := 20.5, 18.5
	edge := func(px, py, x0, y0, x1, y1 float64) float64 {
		return (px-x0)*(y1-y0) - (py-y0)*(x1-x0)
	}
	for y := 13; y <= 24; y++ {
		for x := 12; x <= 22; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			e1 := edge(px, py, ax, ay, bx, by)
			e2 := edge(px, py, bx, by, cx, cy)
			e3 := edge(px, py, cx, cy, ax, ay)
			if (e1 >= 0 && e2 >= 0 && e3 >= 0) || (e1 <= 0 && e2 <= 0 && e3 <= 0) {
				setAlpha(x, y, 255)
			}
		}
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func (m *windowManager) trayOS() string {
	if m != nil && m.trayOSFn != nil {
		return m.trayOSFn()
	}
	return runtime.GOOS
}

func (m *windowManager) isTrayReady() bool {
	if m != nil && m.trayReadyFn != nil {
		return m.trayReadyFn()
	}
	if m != nil && m.trayFactory != nil {
		return true
	}
	return mygo.App.IsReady()
}

func (m *windowManager) createTrayAdapter(opts mygo.TrayOptions) (trayAdapter, error) {
	if m != nil && m.trayFactory != nil {
		return m.trayFactory(opts)
	}
	return newNativeTrayAdapter(opts)
}

func (m *windowManager) isTrayLive() bool {
	if m == nil {
		return false
	}
	m.trayMu.Lock()
	live := m.tray != nil
	m.trayMu.Unlock()
	return live
}

func (m *windowManager) isMainWindowVisibleForTray() bool {
	if m == nil || m.trayMainHidden.Load() {
		return false
	}
	var visible, minimized bool
	if m.trayMainStateFn != nil {
		visible, minimized = m.trayMainStateFn()
	} else {
		m.mu.Lock()
		win := m.mainWin
		m.mu.Unlock()
		if win == nil || win.IsDestroyed() {
			return false
		}
		if !mygo.App.IsReady() {
			return true
		}
		visible, minimized = win.IsVisible(), win.IsMinimized()
	}
	return visible && !minimized
}

func (m *windowManager) currentTraySnapshot() trayMenuSnapshot {
	if m == nil || m.app == nil {
		return trayMenuSnapshot{}
	}
	a := m.app
	playerActive := a.player.sessionActive && a.player.channel != nil
	playing := playerActive && a.player.playing && a.player.loadErr == "" && !a.activePlayerEnded()
	return trayMenuSnapshot{
		lang:         a.settings.language,
		mainVisible:  m.isMainWindowVisibleForTray(),
		playerActive: playerActive,
		playing:      playing,
		muted:        playerActive && a.player.muted,
		hasPlaylist:  playerActive && len(a.player.playlist) > 1,
	}
}

func (m *windowManager) buildTrayMenu(snap trayMenuSnapshot) *mygo.Menu {
	tr := i18n.Translator(snap.lang)

	mainLabel := tr("显示主窗口")
	if snap.mainVisible {
		mainLabel = tr("隐藏主窗口")
	}
	items := []*mygo.MenuItem{
		{
			ID:    "tray-toggle-main",
			Label: mainLabel,
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				m.toggleMainWindowFromTray()
			},
		},
	}
	if snap.playerActive {
		items = append(items, &mygo.MenuItem{
			ID:    "tray-show-player",
			Label: tr("显示播放器"),
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				m.showPlayerFromTray()
			},
		})
	}

	items = append(items, mygo.Separator())

	if snap.playerActive {
		playLabel := tr("播放")
		if snap.playing {
			playLabel = tr("暂停")
		}
		items = append(items,
			&mygo.MenuItem{
				ID:    "tray-play-pause",
				Label: playLabel,
				Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
					m.togglePlayPauseFromTray()
				},
			},
			&mygo.MenuItem{
				ID:       "tray-prev-channel",
				Label:    tr("上一频道"),
				Disabled: !snap.hasPlaylist,
				Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
					m.switchChannelFromTray(-1)
				},
			},
			&mygo.MenuItem{
				ID:       "tray-next-channel",
				Label:    tr("下一频道"),
				Disabled: !snap.hasPlaylist,
				Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
					m.switchChannelFromTray(1)
				},
			},
			&mygo.MenuItem{
				ID:      "tray-mute",
				Label:   tr("静音"),
				Type:    mygo.MenuItemCheckbox,
				Checked: snap.muted,
				Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
					m.toggleMuteFromTray()
				},
			},
			mygo.Separator(),
		)
	}

	items = append(items,
		&mygo.MenuItem{
			ID:    "tray-settings",
			Label: tr("设置…"),
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				m.openSettingsFromTray()
			},
		},
		mygo.Separator(),
		&mygo.MenuItem{
			ID:    "tray-quit",
			Label: tr("退出 饼干TV"),
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				m.quitFromTray()
			},
		},
	)

	return mygo.NewMenu(items)
}

// syncTray creates, updates, or destroys the OS tray icon to match
// a.settings.showTrayIcon. Safe to call before App.IsReady() (defers via
// App.WhenReady when running live).
func (m *windowManager) syncTray() {
	if m == nil || m.app == nil {
		return
	}
	if m.quitting.Load() || m.app.isShuttingDown() {
		m.destroyTray()
		return
	}
	if !m.app.settings.showTrayIcon {
		m.destroyTray()
		if m.trayMainHidden.Load() {
			m.restoreMainWindowFromTray()
		}
		return
	}
	if !m.isTrayReady() {
		if !m.app.isLiveUI() {
			return
		}
		pendingTrayMu.Lock()
		if pendingTrayMgr[m] {
			pendingTrayMu.Unlock()
			return
		}
		pendingTrayMgr[m] = true
		pendingTrayMu.Unlock()

		mygo.App.WhenReady(func() {
			pendingTrayMu.Lock()
			delete(pendingTrayMgr, m)
			pendingTrayMu.Unlock()
			m.syncTray()
		})
		return
	}

	snap := m.currentTraySnapshot()
	m.trayMu.Lock()
	existing := m.tray
	m.trayMu.Unlock()
	if existing != nil {
		m.refreshTrayMenu(false)
		return
	}

	menu := m.buildTrayMenu(snap)
	opts := mygo.TrayOptions{
		ID:             trayMainID,
		Icon:           trayTemplateIconPNG(),
		IconIsTemplate: true,
		ToolTip:        i18n.T(snap.lang, desktopAppName),
		Menu:           menu,
	}
	adapter, err := m.createTrayAdapter(opts)
	m.trayMu.Lock()
	m.trayInitErr = err
	m.trayMu.Unlock()
	if err != nil {
		log.Printf("kankan: create system tray: %v", err)
		return
	}

	var offClick func()
	if m.trayOS() != "darwin" {
		// Left-click on Windows/Linux restores & focuses the main window; macOS
		// keeps its native status bar menu attached directly on click.
		offClick = adapter.OnClick(func() {
			m.restoreMainWindowFromTray()
		})
	}

	m.trayMu.Lock()
	if m.quitting.Load() || m.app.isShuttingDown() || !m.app.settings.showTrayIcon {
		m.trayMu.Unlock()
		if offClick != nil {
			offClick()
		}
		adapter.Destroy()
		if !m.quitting.Load() && !m.app.isShuttingDown() && !m.app.settings.showTrayIcon && m.trayMainHidden.Load() {
			m.restoreMainWindowFromTray()
		}
		return
	}
	oldTray := m.tray
	oldOff := m.trayClickOff
	m.tray = adapter
	m.trayClickOff = offClick
	m.trayMenuSnap = snap
	m.traySnapSet = true
	m.trayMu.Unlock()

	if oldOff != nil {
		oldOff()
	}
	if oldTray != nil {
		oldTray.Destroy()
	}
}

// refreshTrayMenu rebuilds the tray menu and tooltip when the menu snapshot
// changed (or unconditionally when force is true).
func (m *windowManager) refreshTrayMenu(force bool) {
	if m == nil || m.app == nil || m.quitting.Load() || m.app.isShuttingDown() {
		return
	}
	if !m.isTrayLive() {
		return
	}
	// Compute snapshot before acquiring trayMu so we never nest m.mu or native
	// win.IsVisible() calls inside trayMu.
	snap := m.currentTraySnapshot()

	m.trayMu.Lock()
	adapter := m.tray
	if adapter == nil {
		m.trayMu.Unlock()
		return
	}
	if !force && m.traySnapSet && m.trayMenuSnap == snap {
		m.trayMu.Unlock()
		return
	}
	m.trayMenuSnap = snap
	m.traySnapSet = true
	m.trayMu.Unlock()

	adapter.SetToolTip(i18n.T(snap.lang, desktopAppName))
	adapter.SetMenu(m.buildTrayMenu(snap))
}

// destroyTray removes the active tray icon and clears its click subscription.
func (m *windowManager) destroyTray() {
	if m == nil {
		return
	}
	pendingTrayMu.Lock()
	delete(pendingTrayMgr, m)
	pendingTrayMu.Unlock()

	m.trayMu.Lock()
	adapter := m.tray
	offClick := m.trayClickOff
	m.tray = nil
	m.trayClickOff = nil
	m.traySnapSet = false
	m.trayMu.Unlock()

	if offClick != nil {
		offClick()
	}
	if adapter != nil {
		adapter.Destroy()
	}
}

// shouldMinimizeMainToTray reports whether closing the main window should hide
// it to the system tray instead of closing it.
func (m *windowManager) shouldMinimizeMainToTray() bool {
	if m == nil || m.app == nil {
		return false
	}
	if m.quitting.Load() || m.app.isShuttingDown() {
		return false
	}
	return m.app.settings.showTrayIcon && m.app.settings.minimizeToTray && m.isTrayLive()
}

// shouldKeepRunningInTray reports whether the app should stay alive on
// Windows/Linux when all windows are closed/hidden because the tray is active.
func (m *windowManager) shouldKeepRunningInTray() bool {
	if m == nil || m.app == nil {
		return false
	}
	if m.quitting.Load() || m.app.isShuttingDown() {
		return false
	}
	return m.app.settings.showTrayIcon && m.app.settings.minimizeToTray && m.isTrayLive()
}

// handleMainWindowCloseEvent applies close-to-tray semantics when enabled and
// returns true if the close was intercepted and converted into a Hide().
func (m *windowManager) handleMainWindowCloseEvent(win trayMainWindowSurface, e *mygo.CloseEvent) bool {
	if !m.shouldMinimizeMainToTray() {
		return false
	}
	if e != nil {
		e.PreventDefault()
	}
	m.prepareMainWindowHide()
	if win != nil {
		win.Hide()
	}
	m.refreshTrayMenu(false)
	return true
}

func (m *windowManager) prepareMainWindowHide() {
	if m.app.previewMgr != nil {
		m.app.previewMgr.CancelAll()
	}
	m.app.flushUIStatePersist(false)
	m.trayMainHidden.Store(true)
}

func (m *windowManager) trayActionAllowed() bool {
	return m != nil && m.app != nil && !m.quitting.Load() && !m.app.isShuttingDown() && !m.isDispatchClosed()
}

func (m *windowManager) toggleMainWindowFromTray() {
	if !m.trayActionAllowed() {
		return
	}
	if m.isMainWindowVisibleForTray() {
		m.prepareMainWindowHide()
		if m.trayHideMainFn != nil {
			m.trayHideMainFn()
		} else {
			m.mu.Lock()
			win := m.mainWin
			m.mu.Unlock()
			if win != nil && !win.IsDestroyed() {
				win.Hide()
			}
		}
		m.refreshTrayMenu(false)
		return
	}
	m.restoreMainWindowFromTray()
}

func (m *windowManager) restoreMainWindowFromTray() {
	if !m.trayActionAllowed() {
		return
	}
	m.trayMainHidden.Store(false)
	if m.trayRestoreMainFn != nil {
		m.trayRestoreMainFn()
	} else {
		m.app.focusMainWindow()
	}
	m.refreshTrayMenu(false)
}

func (m *windowManager) showPlayerFromTray() {
	if !m.trayActionAllowed() {
		return
	}
	if !m.app.player.sessionActive || m.app.player.channel == nil {
		return
	}
	if m.trayShowPlayerFn != nil {
		m.trayShowPlayerFn()
		return
	}
	m.app.dispatchMu.RLock()
	fn := m.app.openPlayerFn
	m.app.dispatchMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (m *windowManager) togglePlayPauseFromTray() {
	if !m.trayActionAllowed() || !m.app.player.sessionActive {
		return
	}
	m.app.togglePlayerPlayPause()
	m.refreshTrayMenu(false)
	m.app.publishUI(changePlayerChrome | changePlayerTransport)
}

func (m *windowManager) switchChannelFromTray(delta int) {
	if !m.trayActionAllowed() || !m.app.player.sessionActive || len(m.app.player.playlist) < 2 {
		return
	}
	m.app.switchPlayerChannel(delta, false)
	m.refreshTrayMenu(false)
	m.app.publishUI(changePlayerChrome | changePlayerTransport | changePlayerGuide | changePlayerCaptions)
}

func (m *windowManager) toggleMuteFromTray() {
	if !m.trayActionAllowed() || !m.app.player.sessionActive {
		return
	}
	m.app.player.muted = !m.app.player.muted
	m.app.reportDLNAReceivedAudio(false, true)
	m.app.applyPlayerAudio(false, true)
	m.refreshTrayMenu(false)
	m.app.publishUI(changePlayerChrome | changePlayerTransport)
}

func (m *windowManager) openSettingsFromTray() {
	if !m.trayActionAllowed() {
		return
	}
	if m.trayOpenSettingsFn != nil {
		m.trayOpenSettingsFn()
		return
	}
	m.app.openSettingsWindow()
}

func (m *windowManager) quitFromTray() {
	if !m.trayActionAllowed() {
		return
	}
	if m.quitting.Swap(true) {
		return
	}
	if m.trayQuitFn != nil || !m.app.isLiveUI() {
		m.destroyTray()
		if m.trayQuitFn != nil {
			m.trayQuitFn()
		}
		return
	}
	mygo.App.Quit()
}

func (m *windowManager) handleQuitCanceled() {
	m.quitting.Store(false)
	m.syncTray()
}

// syncTrayFromSettings applies showTrayIcon changes from Settings/reset/restore.
func (a *app) syncTrayFromSettings() {
	if a == nil {
		return
	}
	if v, ok := windowManagers.Load(a); ok {
		if m, _ := v.(*windowManager); m != nil {
			m.syncTray()
		}
	}
}

func (a *app) isSettingsTrayLive() bool {
	v, _ := windowManagers.Load(a)
	m, _ := v.(*windowManager)
	return m.isTrayLive()
}

func (a *app) applyTrayToggleFromSettings() {
	v, _ := windowManagers.Load(a)
	m, _ := v.(*windowManager)
	if m == nil {
		return
	}
	m.syncTray()
	if !a.settings.showTrayIcon {
		return
	}
	m.trayMu.Lock()
	err := m.trayInitErr
	m.trayMu.Unlock()
	if err == nil {
		return
	}
	key := "无法创建系统托盘图标"
	if errors.Is(err, errors.ErrUnsupported) {
		key = "当前系统环境不支持托盘图标"
	}
	a.setNoticeFor(winScopeSettings, a.locText(key), true)
}

// notifyTrayStateChanged refreshes the tray menu if playback state or player
// session visibility changed.
func (a *app) notifyTrayStateChanged() {
	if a == nil {
		return
	}
	if v, ok := windowManagers.Load(a); ok {
		if m, _ := v.(*windowManager); m != nil {
			m.refreshTrayMenu(false)
		}
	}
}

// destroyAppTray tears down any active system tray icon owned by a's window
// manager during app.shutdown().
func (a *app) destroyAppTray() {
	if a == nil {
		return
	}
	if v, ok := windowManagers.Load(a); ok {
		if m, _ := v.(*windowManager); m != nil {
			m.quitting.Store(true)
			m.destroyTray()
		}
	}
}
