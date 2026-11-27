package main

import (
	"math"
	"runtime"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

const (
	// Fallback first-launch size when the display work area is unavailable.
	fallbackWindowWidth  = 1080
	fallbackWindowHeight = 680

	// Ergonomic desktop bounds across macOS and Windows displays (in DIPs).
	minWindowWidth  = 720
	minWindowHeight = 480
	maxInitWidth    = 1280
	maxInitHeight   = 820
	minInitWidth    = 880
	minInitHeight   = 560

	// Golden-ratio-derived slender sidebar proportion (~16.18%, i.e. 1/(10*0.618)),
	// keeping short Chinese menu labels compact while clearing macOS traffic lights + toggle.
	sidebarTargetRatio = 0.1618
	minInitSidebarW    = float32(160)
	maxInitSidebarW    = float32(200)
	minSidebarWidth    = float32(148)
	maxSidebarWidth    = float32(260)

	// Unified inset title bar heights: Apple macOS uses 52 DIP, WinUI 3 uses 48 DIP.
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
	// On macOS, MyGo computes TitleBar.Height = btnHeight + 2*Y and centers the
	// traffic lights vertically inside it. Y=19 aligns the traffic lights cleanly
	// in the 52 DIP inset title bar on the exact same centerline as our toolbar.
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

// initialWindowSize picks a comfortable first-launch window size in DIPs from
// the primary display's WorkArea (which excludes the macOS Menu Bar/Dock and
// the Windows Taskbar). Subsequent launches restore the user's own size via
// StateKey.
func initialWindowSize(workArea mygo.Rectangle) (int, int) {
	if workArea.Width <= 0 || workArea.Height <= 0 {
		return fallbackWindowWidth, fallbackWindowHeight
	}

	w := evenInt(float64(workArea.Width) * 0.74)
	h := evenInt(float64(workArea.Height) * 0.80)

	w = max(minInitWidth, min(maxInitWidth, w))
	h = max(minInitHeight, min(maxInitHeight, h))

	// Keep a balanced desktop proportion (~3:2 to ~16:10) on square or ultrawide screens.
	ratio := float64(w) / float64(h)
	if ratio < 1.45 {
		h = evenInt(float64(w) / 1.55)
	} else if ratio > 1.75 {
		w = evenInt(float64(h) * 1.62)
	}

	// Hard safety clamp so the window never crowds or overflows smaller screens
	// (for example a 14" Windows 1080p laptop at 150% DPI -> 1280x672 WorkArea).
	maxFitW := min(workArea.Width, max(minWindowWidth, evenInt(float64(workArea.Width)*0.88)))
	maxFitH := min(workArea.Height, max(minWindowHeight, evenInt(float64(workArea.Height)*0.86)))
	minFitW := min(minWindowWidth, workArea.Width)
	minFitH := min(minWindowHeight, workArea.Height)

	w = max(minFitW, min(maxFitW, w))
	h = max(minFitH, min(maxFitH, h))
	return w, h
}

// initialSidebarWidth computes a slender golden-ratio (~16.18%) sidebar width
// in DIPs for the initial window width, clamped to 160-200 DIP.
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
	mu          sync.Mutex
	mainWin     *mygo.Window
	app         *app
	sidebarItem *mygo.MenuItem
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
			if win == nil {
				// Revert the auto-toggled checkbox when no window is open.
				item.SetChecked(!m.app.collapsed)
				return
			}
			checked := item.Checked
			win.Update(func() {
				m.app.collapsed = !checked
			})
		},
	}

	menu := mygo.NewMenu([]*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{Role: mygo.RoleEditMenu},
		{
			Label: "视图",
			Submenu: []*mygo.MenuItem{
				m.sidebarItem,
				mygo.Separator(),
				{Role: mygo.RoleToggleDevTools},
				{Role: mygo.RoleToggleFullScreen},
			},
		},
		{Role: mygo.RoleWindowMenu},
	})
	mygo.App.SetMenu(menu)
}

func (m *windowManager) syncSidebarMenu(collapsed bool) {
	if m.sidebarItem != nil {
		m.sidebarItem.SetChecked(!collapsed)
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
	m.mu.Unlock()

	workArea := mygo.Screen.PrimaryDisplay().WorkArea
	w, h := initialWindowSize(workArea)
	defaultSide := initialSidebarWidth(w)
	if !m.app.sidebarSized {
		m.app.defaultSidebarWidth = defaultSide
		m.app.sidebarWidth = defaultSide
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
		BackgroundColor:      "light-dark(#ffffff, #1e1e1e)",
		Content:              ui.View(m.app.view),
	})

	m.mu.Lock()
	m.mainWin = win
	m.mu.Unlock()
	m.app.setDispatcher(func(fn func()) {
		m.mu.Lock()
		w := m.mainWin
		m.mu.Unlock()
		if w != nil {
			w.Update(fn)
		}
	}, func() *mygo.Window {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.mainWin
	})
	if m.sidebarItem != nil {
		m.sidebarItem.SetEnabled(true)
		m.sidebarItem.SetChecked(!m.app.collapsed)
	}

	win.OnClosed(func() {
		m.mu.Lock()
		closedMain := m.mainWin == win
		if closedMain {
			m.mainWin = nil
		}
		m.mu.Unlock()
		if closedMain {
			m.app.setDispatcher(nil, nil)
			m.app.stopLANUploadServer()
			if m.sidebarItem != nil {
				m.sidebarItem.SetEnabled(false)
			}
		}
	})
	return win
}
