package main

import (
	"math"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/i18n"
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

type windowManager struct {
	mu            sync.Mutex
	mainWin       *mygo.Window
	playerWin     *mygo.Window
	playerInfoWin *mygo.Window
	playerEPGWin  *mygo.Window
	playerCastWin *mygo.Window
	quickWin      *mygo.Window
	settingsWin   *mygo.Window
	scanWin       *mygo.Window
	configFormWin *mygo.Window
	mainWinGen            uint64
	quickWinGen           uint64
	playerMiniSavedBounds mygo.Rectangle
	playerMiniHasBounds   bool
	playerMiniPrevPinned  bool
	app                   *app
	sidebarItem   *mygo.MenuItem

	dispatchMu     sync.Mutex
	dispatchList   []func()
	dispatchWake   chan struct{}
	dispatchDone   chan struct{}
	dispatchClosed bool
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
	clear(m.dispatchList)
	m.dispatchList = nil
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

func (m *windowManager) enqueueDispatch(fn func()) {
	if fn == nil {
		return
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
					m.dispatchMu.Lock()
					if m.dispatchClosed || len(m.dispatchList) == 0 {
						m.dispatchMu.Unlock()
						break
					}
					next := m.dispatchList[0]
					m.dispatchList[0] = nil
					m.dispatchList = m.dispatchList[1:]
					m.dispatchMu.Unlock()

					mygo.RunOnMain(func() {
						if m.isDispatchClosed() {
							return
						}
						next()
						m.invalidateAllWindows()
					})
				}
			}
		}()
	}
	m.dispatchList = append(m.dispatchList, fn)
	select {
	case m.dispatchWake <- struct{}{}:
	default:
	}
	m.dispatchMu.Unlock()
}

// bindAppHooks installs app-lifetime hooks so Settings, Quick Play, Player, and async workers
// stay safe and strictly FIFO-ordered on the UI thread even when the main window is closed and reopened.
func (m *windowManager) bindAppHooks() {
	m.app.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			m.enqueueDispatch(fn)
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
		quickWin: func() *mygo.Window {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.quickWin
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
		openPlayer:            func() { m.openPlayerWindow() },
		openPlayerInfo:        func() { m.openPlayerInfoWindow() },
		openPlayerEPG:         func() { m.openPlayerEPGWindow() },
		openPlayerCast:         func() { m.openPlayerCastWindow() },
		closePlayerCompanions:  func() { m.closePlayerCompanionWindows() },
		togglePlayerFullScreen: func() { m.togglePlayerFullScreen() },
		togglePlayerMiniMode:   func() { m.togglePlayerMiniMode() },
		openQuick:              func() { m.openQuickPlayWindow() },
		closeQuick:            func() { m.closeQuickPlayWindow() },
		openSettings:          func() { m.openSettingsWindow() },
		openScan:              func() { m.openScanWindow() },
		closeScan:             func() { m.closeScanWindow() },
		openConfigForm:        func(title string) { m.openConfigFormWindow(title) },
		closeConfigForm:       func() { m.closeConfigFormWindow() },
		focusMain:             func() { m.openMainWindow() },
		invalidateAll: func() {
			m.invalidateAllWindows()
		},
	})
}

func (m *windowManager) invalidateAllWindows() {
	m.mu.Lock()
	wins := []*mygo.Window{
		m.mainWin, m.quickWin, m.settingsWin, m.scanWin, m.configFormWin,
		m.playerWin, m.playerInfoWin, m.playerEPGWin, m.playerCastWin,
	}
	m.mu.Unlock()
	for _, w := range wins {
		if w != nil && !w.IsDestroyed() {
			w.Invalidate()
		}
	}
}

func (m *windowManager) setupMenu() {
	m.sidebarItem = &mygo.MenuItem{
		ID:          "toggle-sidebar",
		Label:       "显示侧边栏",
		Type:        mygo.MenuItemCheckbox,
		Checked:     !m.app.collapsed,
		Accelerator: "CmdOrCtrl+Alt+S",
		Click: func(item *mygo.MenuItem, _ *mygo.Window) {
			m.mu.Lock()
			win := m.mainWin
			m.mu.Unlock()
			if win == nil || win.IsDestroyed() {
				item.SetChecked(!m.app.collapsed)
				return
			}
			checked := item.Checked
			m.app.setCollapsed(!checked)
			m.invalidateAllWindows()
		},
	}

	settingsItem := &mygo.MenuItem{
		ID:          "open-settings",
		Label:       "设置…",
		Accelerator: "CmdOrCtrl+,",
		Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
			m.openSettingsWindow()
		},
	}

	openURLItem := &mygo.MenuItem{
		ID:          "open-quick-play",
		Label:       "打开播放地址…",
		Accelerator: "CmdOrCtrl+L",
		Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
			m.app.quickPlayError = ""
			m.openQuickPlayWindow()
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
	}
	if runtime.GOOS != "darwin" {
		fileSub = append(fileSub, mygo.Separator(), settingsItem)
	}
	fileSub = append(fileSub, mygo.Separator(), &mygo.MenuItem{Role: mygo.RoleClose})

	topMenus = append(topMenus,
		&mygo.MenuItem{
			Label:   "文件",
			Submenu: fileSub,
		},
		&mygo.MenuItem{Role: mygo.RoleEditMenu},
		&mygo.MenuItem{
			Label: "显示",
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

func (m *windowManager) syncSidebarMenu(collapsed bool) {
	if m.sidebarItem != nil {
		m.sidebarItem.SetChecked(!collapsed)
	}
}

func (m *windowManager) openQuickPlayWindow() *mygo.Window {
	m.mu.Lock()
	if m.quickWin != nil {
		win := m.quickWin
		m.mu.Unlock()
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.quickWinGen++
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           "快速播放",
		Width:           640,
		Height:          700,
		MinWidth:        480,
		MinHeight:       520,
		StateKey:        "quick-play-window",
		BackgroundColor: "light-dark(#f8f8f8, #000000)",
		Content:         ui.View(m.app.quickPlayWindowView),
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
	m.mu.Lock()
	if m.scanWin != nil {
		win := m.scanWin
		m.mu.Unlock()
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           "扫源工具",
		Width:           900,
		Height:          600,
		MinWidth:        680,
		MinHeight:       440,
		StateKey:        "scan-window",
		BackgroundColor: "light-dark(#f8f8f8, #000000)",
		Content:         ui.View(m.app.scanWindowView),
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

func (m *windowManager) openConfigFormWindow(title string) *mygo.Window {
	if strings.TrimSpace(title) == "" {
		title = "配置"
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
		Width:           680,
		Height:          560,
		MinWidth:        520,
		MinHeight:       460,
		StateKey:        "config-form-window",
		BackgroundColor: "light-dark(#f8f8f8, #000000)",
		Content:         ui.View(m.app.configFormWindowView),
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
	m.mu.Lock()
	if m.settingsWin != nil {
		win := m.settingsWin
		m.mu.Unlock()
		win.Restore()
		win.Show()
		win.Focus()
		return win
	}
	m.mu.Unlock()

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:                "设置",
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
		Content:              ui.View(m.app.settingsWindowView),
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
			m.app.resetConfirmOpen = false
			m.app.clearProxySheetState()
			m.app.settingsSubSheet = ""
		}
	})
	return win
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
		BackgroundColor: "light-dark(#f2f2f7, #141416)",
		Content:         ui.View(m.app.playerInfoWindowView),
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
		BackgroundColor: "light-dark(#f2f2f7, #141416)",
		Content:         ui.View(m.app.playerEPGWindowView),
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
		BackgroundColor: "light-dark(#f2f2f7, #141416)",
		Content:         ui.View(m.app.playerCastWindowView),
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
		Title:                "kankan 播放器",
		Width:                960,
		Height:               560,
		MinWidth:             640,
		MinHeight:            400,
		StateKey:             "player-window",
		TitleBarStyle:        mygo.TitleBarHiddenInset,
		TitleBarHeight:       platformTitleBarHeight(),
		TrafficLightPosition: platformTrafficLightPosition(),
		BackgroundColor:      "#000000",
		Content: ui.View(func(c *ui.Context) {
			m.app.playerView(c, func(pinned bool) {
				m.mu.Lock()
				pw := m.playerWin
				m.mu.Unlock()
				if pw != nil && !pw.IsDestroyed() {
					pw.SetAlwaysOnTop(pinned)
				}
			})
		}),
	})
	if m.app.player.pinned {
		win.SetAlwaysOnTop(true)
	}
	win.OnEnterFullScreen(func() {
		m.app.player.fullScreen = true
		m.invalidateAllWindows()
	})
	win.OnLeaveFullScreen(func() {
		m.app.player.fullScreen = false
		m.invalidateAllWindows()
	})

	m.mu.Lock()
	m.playerWin = win
	m.mu.Unlock()

	win.OnClosed(func() {
		m.handlePlayerWindowClosed(win)
	})
	return win
}

func (m *windowManager) handlePlayerWindowClosed(win *mygo.Window) {
	m.mu.Lock()
	closedPlayer := m.playerWin == win
	prevPinned := m.playerMiniPrevPinned
	if closedPlayer {
		m.playerWin = nil
		m.playerMiniHasBounds = false
		m.playerMiniPrevPinned = false
	}
	m.mu.Unlock()
	if closedPlayer {
		wasMini := m.app.player.miniMode
		m.closePlayerCompanionWindows()
		m.app.closePlayerSession()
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
	m.mu.Unlock()
	if win == nil || win.IsDestroyed() {
		m.app.player.fullScreen = !m.app.player.fullScreen
		return
	}
	if m.app.player.miniMode {
		m.togglePlayerMiniMode()
	}
	win.ToggleFullScreen()
	m.app.player.fullScreen = win.IsFullScreen()
	win.Invalidate()
}

func (m *windowManager) togglePlayerMiniMode() {
	m.mu.Lock()
	win := m.playerWin
	m.mu.Unlock()
	if !m.app.player.miniMode {
		var savedBounds mygo.Rectangle
		hasBounds := false
		if win != nil && !win.IsDestroyed() {
			if win.IsFullScreen() {
				// Exit fullscreen outside m.mu because Windows delivers LeftFullScreen
				// synchronously and its handler calls invalidateAllWindows() -> m.mu.Lock().
				win.SetFullScreen(false)
				m.app.player.fullScreen = false
			}
			savedBounds = win.Bounds()
			hasBounds = savedBounds.Width > 0 && savedBounds.Height > 0
		}
		m.mu.Lock()
		m.playerMiniPrevPinned = m.app.player.pinned
		if hasBounds {
			m.playerMiniSavedBounds = savedBounds
			m.playerMiniHasBounds = true
		} else {
			m.playerMiniHasBounds = false
		}
		m.mu.Unlock()
		if win != nil && !win.IsDestroyed() {
			win.SetMinimumSize(440, 250)
			win.SetSize(480, 270)
			win.SetAlwaysOnTop(true)
			win.Invalidate()
		}
		m.app.player.miniMode = true
		m.app.player.pinned = true
		m.app.player.drawerOpen = false
		return
	}
	m.mu.Lock()
	saved := m.playerMiniSavedBounds
	hasSaved := m.playerMiniHasBounds
	prevPinned := m.playerMiniPrevPinned
	m.playerMiniHasBounds = false
	m.mu.Unlock()
	m.app.player.miniMode = false
	m.app.player.pinned = prevPinned
	if win != nil && !win.IsDestroyed() {
		win.SetMinimumSize(640, 400)
		if hasSaved {
			win.SetBounds(saved)
		} else {
			win.SetSize(960, 560)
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
		Content:              ui.View(m.app.view),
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
			m.app.stopLANUploadServer()
			if !hasCfgFormWin {
				m.app.closeAddConfigModal()
				m.app.editCfgModalOpen = false
			}
			m.app.closeAddChannelModal()
			m.app.deleteConfirmOpen = false
			m.app.editChModalOpen = false
			m.app.detailChModalOpen = false
			m.app.configsBatchDeleteOpen = false
			m.app.configsBatchDeleteIDs = nil
			m.app.guideModalOpen = false
			m.app.channelMenuOpenKey = ""
			if !hasScanWin {
				m.app.scanWinGen++
				m.app.stopScanTool()
				m.app.scanModalOpen = false
			}
			m.app.catModalOpen = false
			m.app.batchMoveModalOpen = false
			if m.sidebarItem != nil {
				m.sidebarItem.SetEnabled(false)
			}
		}
	})
	return win
}
