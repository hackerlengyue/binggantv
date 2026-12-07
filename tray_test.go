package main

import (
	"bytes"
	"errors"
	"fmt"
	"image/png"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

type mockTrayAdapter struct {
	opts            mygo.TrayOptions
	tooltips        []string
	menus           []*mygo.Menu
	onClick         func()
	clickRegistered bool
	destroyed       bool
	destroyCount    int
}

func (m *mockTrayAdapter) SetToolTip(tip string) {
	m.tooltips = append(m.tooltips, tip)
}

func (m *mockTrayAdapter) SetMenu(menu *mygo.Menu) {
	m.menus = append(m.menus, menu)
}

func (m *mockTrayAdapter) OnClick(fn func()) func() {
	m.clickRegistered = true
	m.onClick = fn
	return func() {
		m.onClick = nil
	}
}

func (m *mockTrayAdapter) Destroy() {
	m.destroyed = true
	m.destroyCount++
}

func (m *mockTrayAdapter) currentMenu() *mygo.Menu {
	if len(m.menus) > 0 {
		return m.menus[len(m.menus)-1]
	}
	return m.opts.Menu
}

func findTrayMenuItem(menu *mygo.Menu, id string) *mygo.MenuItem {
	if menu == nil {
		return nil
	}
	for _, it := range menu.Items() {
		if it != nil && it.ID == id {
			return it
		}
	}
	return nil
}

type mockTrayMainSurface struct {
	hideCount int
}

func (s *mockTrayMainSurface) Hide() {
	s.hideCount++
}

func TestTrayTemplateIconPNG(t *testing.T) {
	raw := trayTemplateIconPNG()
	if len(raw) == 0 {
		t.Fatal("trayTemplateIconPNG returned empty bytes")
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("png.Decode failed: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != 32 || b.Dy() != 32 {
		t.Fatalf("tray icon size = %dx%d, want 32x32", b.Dx(), b.Dy())
	}
	nonZeroAlpha := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, a := img.At(x, y).RGBA()
			if a > 0 {
				nonZeroAlpha++
				if r != 0 || g != 0 || bl != 0 {
					t.Fatalf("template icon pixel (%d,%d) has non-black RGB (%d,%d,%d)", x, y, r, g, bl)
				}
			}
		}
	}
	if nonZeroAlpha < 40 {
		t.Fatalf("template icon has too few opaque pixels: %d", nonZeroAlpha)
	}
}

func TestTrayDefaultShowByOS(t *testing.T) {
	if defaultShowTrayIconForOS("darwin") {
		t.Fatal("expected showTrayIcon default false on darwin")
	}
	if !defaultShowTrayIconForOS("windows") {
		t.Fatal("expected showTrayIcon default true on windows")
	}
	if !defaultShowTrayIconForOS("linux") {
		t.Fatal("expected showTrayIcon default true on linux")
	}
}

func TestTrayLifecycleCreateDestroyToggle(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settings.showTrayIcon = false

	var created []*mockTrayAdapter
	wm := &windowManager{
		app: a,
		trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
			ad := &mockTrayAdapter{opts: opts}
			created = append(created, ad)
			return ad, nil
		},
		trayOSFn:        func() string { return "windows" },
		trayMainStateFn: func() (bool, bool) { return true, false },
	}
	registerWindowManager(a, wm)
	t.Cleanup(func() { unregisterWindowManager(a) })

	// Disabled initially -> no tray created.
	wm.syncTray()
	if len(created) != 0 || wm.isTrayLive() {
		t.Fatalf("expected no tray when showTrayIcon=false, got %d", len(created))
	}

	// Enable tray -> created with expected ID, template icon, tooltip, and menu.
	a.settings.showTrayIcon = true
	a.syncTrayFromSettings()
	if len(created) != 1 || !wm.isTrayLive() {
		t.Fatalf("expected 1 live tray after enabling, got %d (live=%v)", len(created), wm.isTrayLive())
	}
	tr := created[0]
	if tr.opts.ID != trayMainID {
		t.Fatalf("tray ID = %q, want %q", tr.opts.ID, trayMainID)
	}
	if !tr.opts.IconIsTemplate || len(tr.opts.Icon) == 0 {
		t.Fatalf("expected non-empty template icon, got template=%v len=%d", tr.opts.IconIsTemplate, len(tr.opts.Icon))
	}
	if tr.opts.ToolTip != "饼干TV" {
		t.Fatalf("tooltip = %q, want 饼干TV", tr.opts.ToolTip)
	}

	// Calling syncTray again while live does not recreate.
	wm.syncTray()
	if len(created) != 1 {
		t.Fatalf("unexpected duplicate tray creation: %d", len(created))
	}

	// Toggle off -> destroyed cleanly.
	a.settings.showTrayIcon = false
	a.syncTrayFromSettings()
	if !tr.destroyed || wm.isTrayLive() {
		t.Fatalf("expected tray destroyed when disabled (destroyed=%v live=%v)", tr.destroyed, wm.isTrayLive())
	}

	// Toggle back on, then app.shutdown() destroys it cleanly.
	a.settings.showTrayIcon = true
	a.syncTrayFromSettings()
	if len(created) != 2 || !wm.isTrayLive() {
		t.Fatalf("expected tray recreated on re-enable, got %d", len(created))
	}
	a.shutdown()
	if !created[1].destroyed || wm.isTrayLive() {
		t.Fatalf("expected app.shutdown() to destroy tray")
	}
}

func TestTrayMenuRebuildOnLanguageAndPlaybackState(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settings.showTrayIcon = true

	var adapter *mockTrayAdapter
	quitCalled := 0
	settingsOpened := 0
	wm := &windowManager{
		app: a,
		trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
			adapter = &mockTrayAdapter{opts: opts}
			return adapter, nil
		},
		trayOSFn:           func() string { return "darwin" },
		trayMainStateFn:    func() (bool, bool) { return true, false },
		trayQuitFn:         func() { quitCalled++ },
		trayOpenSettingsFn: func() { settingsOpened++ },
	}
	registerWindowManager(a, wm)
	t.Cleanup(func() { unregisterWindowManager(a) })

	wm.syncTray()
	if adapter == nil {
		t.Fatal("expected tray adapter to be created")
	}

	// No player session: main toggle, settings, quit only; no player controls.
	menu := adapter.currentMenu()
	if item := findTrayMenuItem(menu, "tray-toggle-main"); item == nil || item.Label != "隐藏主窗口" {
		t.Fatalf("tray-toggle-main = %+v, want 隐藏主窗口", item)
	}
	if findTrayMenuItem(menu, "tray-show-player") != nil {
		t.Fatal("tray-show-player should not appear when player session is inactive")
	}
	if findTrayMenuItem(menu, "tray-play-pause") != nil {
		t.Fatal("tray-play-pause should not appear when player session is inactive")
	}
	if item := findTrayMenuItem(menu, "tray-settings"); item == nil || item.Label != "设置…" {
		t.Fatalf("tray-settings = %+v, want 设置…", item)
	} else {
		item.Click(item, nil)
		if settingsOpened != 1 {
			t.Fatalf("settingsOpened = %d, want 1", settingsOpened)
		}
	}

	// Activate player session (playing, 2-channel playlist, unmuted).
	ch1 := model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "https://example.com/1.m3u8"}
	ch2 := model.Channel{model.KeyName: "CCTV-2", model.KeyURL: "https://example.com/2.m3u8"}
	a.player.sessionActive = true
	a.player.channel = ch1
	a.player.playlist = []model.Channel{ch1, ch2}
	a.player.playing = true
	a.player.muted = false
	a.notifyTrayStateChanged()

	menu = adapter.currentMenu()
	if item := findTrayMenuItem(menu, "tray-show-player"); item == nil || item.Label != "显示播放器" {
		t.Fatalf("tray-show-player = %+v, want 显示播放器", item)
	}
	if item := findTrayMenuItem(menu, "tray-play-pause"); item == nil || item.Label != "暂停" {
		t.Fatalf("tray-play-pause = %+v, want 暂停", item)
	}
	if item := findTrayMenuItem(menu, "tray-prev-channel"); item == nil || item.Disabled {
		t.Fatalf("tray-prev-channel should be enabled for multi-channel playlist: %+v", item)
	}
	if item := findTrayMenuItem(menu, "tray-next-channel"); item == nil || item.Disabled {
		t.Fatalf("tray-next-channel should be enabled for multi-channel playlist: %+v", item)
	}
	if item := findTrayMenuItem(menu, "tray-mute"); item == nil || item.Checked {
		t.Fatalf("tray-mute should be unchecked initially: %+v", item)
	}

	// Pause, mute, single channel -> menu rebuilds accordingly.
	a.player.playing = false
	a.player.muted = true
	a.player.playlist = []model.Channel{ch1}
	a.notifyTrayStateChanged()

	menu = adapter.currentMenu()
	if item := findTrayMenuItem(menu, "tray-play-pause"); item == nil || item.Label != "播放" {
		t.Fatalf("tray-play-pause = %+v, want 播放", item)
	}
	if item := findTrayMenuItem(menu, "tray-mute"); item == nil || !item.Checked {
		t.Fatalf("tray-mute should be checked when muted: %+v", item)
	}
	if item := findTrayMenuItem(menu, "tray-prev-channel"); item == nil || !item.Disabled {
		t.Fatalf("tray-prev-channel should be disabled for 1-channel playlist: %+v", item)
	}

	// Language switch -> tooltip and menu rebuild in English.
	a.settings.language = "English"
	wm.refreshTrayMenu(true)
	if len(adapter.tooltips) == 0 || adapter.tooltips[len(adapter.tooltips)-1] != "Cookie TV" {
		t.Fatalf("expected English tooltip Cookie TV, got %v", adapter.tooltips)
	}
	menu = adapter.currentMenu()
	if item := findTrayMenuItem(menu, "tray-toggle-main"); item == nil || item.Label != "Hide Main Window" {
		t.Fatalf("tray-toggle-main in English = %+v", item)
	}
	if item := findTrayMenuItem(menu, "tray-show-player"); item == nil || item.Label != "Show Player" {
		t.Fatalf("tray-show-player in English = %+v", item)
	}
	if item := findTrayMenuItem(menu, "tray-quit"); item == nil || item.Label != "Quit Cookie TV" {
		t.Fatalf("tray-quit in English = %+v", item)
	} else {
		item.Click(item, nil)
	}
	if !wm.quitting.Load() {
		t.Fatal("expected quitting flag set after clicking tray-quit")
	}
	if !adapter.destroyed || wm.isTrayLive() {
		t.Fatal("expected tray destroyed after clicking tray-quit")
	}
	if quitCalled != 1 {
		t.Fatalf("quitCalled = %d, want 1", quitCalled)
	}
}

func TestTrayCloseToTrayInterceptAndRealQuit(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settings.showTrayIcon = true
	a.settings.minimizeToTray = true

	var adapter *mockTrayAdapter
	mainVisible := true
	wm := &windowManager{
		app: a,
		trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
			adapter = &mockTrayAdapter{opts: opts}
			return adapter, nil
		},
		trayOSFn: func() string { return "windows" },
	}
	wm.trayMainStateFn = func() (bool, bool) { return mainVisible, false }
	wm.syncTray()

	// 1. Enabled + tray live + not quitting -> PreventDefault + Hide.
	surf := &mockTrayMainSurface{}
	ev := &mygo.CloseEvent{}
	if !wm.handleMainWindowCloseEvent(surf, ev) {
		t.Fatal("expected close-to-tray to intercept close")
	}
	if !ev.DefaultPrevented() {
		t.Fatal("expected CloseEvent.PreventDefault() to be called")
	}
	if surf.hideCount != 1 {
		t.Fatalf("hideCount = %d, want 1", surf.hideCount)
	}
	if item := findTrayMenuItem(adapter.currentMenu(), "tray-toggle-main"); item == nil || item.Label != "显示主窗口" {
		t.Fatalf("expected tray menu label to flip to 显示主窗口 after hide, got %+v", item)
	}

	// 2. When quitting=true -> real close allowed.
	wm.quitting.Store(true)
	evQuit := &mygo.CloseEvent{}
	if wm.handleMainWindowCloseEvent(surf, evQuit) {
		t.Fatal("expected close NOT intercepted when quitting=true")
	}
	if evQuit.DefaultPrevented() || surf.hideCount != 1 {
		t.Fatalf("expected no PreventDefault or Hide during quit (prevented=%v hides=%d)", evQuit.DefaultPrevented(), surf.hideCount)
	}
	wm.quitting.Store(false)

	// 3. When minimizeToTray=false -> real close allowed.
	a.settings.minimizeToTray = false
	evOff := &mygo.CloseEvent{}
	if wm.handleMainWindowCloseEvent(surf, evOff) || evOff.DefaultPrevented() {
		t.Fatal("expected close NOT intercepted when minimizeToTray=false")
	}

	// 4. When tray is unavailable / destroyed -> real close allowed even if both flags true.
	a.settings.minimizeToTray = true
	wm.destroyTray()
	evNoTray := &mygo.CloseEvent{}
	if wm.handleMainWindowCloseEvent(surf, evNoTray) || evNoTray.DefaultPrevented() {
		t.Fatal("expected close NOT intercepted when tray is not live")
	}
}

func TestTrayToggleRestoresMinimizedMainWindow(t *testing.T) {
	for _, goos := range []string{"windows", "linux"} {
		t.Run(goos, func(t *testing.T) {
			a := newApp()
			a.settings.language = "English"
			adapter := &mockTrayAdapter{}
			minimized := false
			hides, restores := 0, 0
			wm := &windowManager{
				app:             a,
				tray:            adapter,
				trayOSFn:        func() string { return goos },
				trayMainStateFn: func() (bool, bool) { return true, minimized },
				trayHideMainFn:  func() { hides++ },
				trayRestoreMainFn: func() {
					restores++
					minimized = false
				},
			}
			checkLabel := func(want string) *mygo.MenuItem {
				t.Helper()
				item := findTrayMenuItem(adapter.currentMenu(), "tray-toggle-main")
				if item == nil || item.Label != want {
					t.Fatalf("tray menu item = %+v, want %q", item, want)
				}
				return item
			}
			wm.refreshTrayMenu(false)
			checkLabel("Hide Main Window")
			minimized = true
			wm.refreshTrayMenu(false)
			checkLabel("Show Main Window").Click(nil, nil)
			if restores != 1 || hides != 0 {
				t.Fatalf("tray actions: restores=%d, hides=%d", restores, hides)
			}
			checkLabel("Hide Main Window")
		})
	}
}

func TestTrayClickRestoreWindowsLinuxVsDarwin(t *testing.T) {
	for _, goos := range []string{"windows", "linux"} {
		t.Run(goos, func(t *testing.T) {
			a := newApp()
			a.settings.showTrayIcon = true
			var adapter *mockTrayAdapter
			restored := 0
			wm := &windowManager{
				app: a,
				trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
					adapter = &mockTrayAdapter{opts: opts}
					return adapter, nil
				},
				trayOSFn:          func() string { return goos },
				trayRestoreMainFn: func() { restored++ },
			}
			wm.trayMainHidden.Store(true)
			wm.syncTray()
			if !adapter.clickRegistered || adapter.onClick == nil {
				t.Fatalf("expected OnClick handler registered on %s", goos)
			}
			adapter.onClick()
			if restored != 1 {
				t.Fatalf("restored = %d, want 1", restored)
			}
			if wm.trayMainHidden.Load() {
				t.Fatal("expected trayMainHidden cleared after click restore")
			}
		})
	}

	t.Run("darwin", func(t *testing.T) {
		a := newApp()
		a.settings.showTrayIcon = true
		var adapter *mockTrayAdapter
		wm := &windowManager{
			app: a,
			trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
				adapter = &mockTrayAdapter{opts: opts}
				return adapter, nil
			},
			trayOSFn: func() string { return "darwin" },
		}
		wm.syncTray()
		if adapter.clickRegistered {
			t.Fatal("macOS tray must keep native menu attached without OnClick override")
		}
	})
}

func TestTraySettingsPersistenceAndBackupRoundTrip(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "tray.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := newAppWithStore(st)
	a.settings.showTrayIcon = true
	a.settings.minimizeToTray = true
	if err := a.persistUIState(); err != nil {
		t.Fatalf("persistUIState: %v", err)
	}

	// Reload into a fresh app from SQLite.
	b := newAppWithStore(st)
	if !b.settings.showTrayIcon || !b.settings.minimizeToTray {
		t.Fatalf("reloaded tray settings = (%v, %v), want (true, true)", b.settings.showTrayIcon, b.settings.minimizeToTray)
	}

	// Export backup and import into a second database.
	backupRaw, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	st2, err := store.Open(filepath.Join(t.TempDir(), "tray_restore.db"))
	if err != nil {
		t.Fatalf("store.Open restore: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })

	if _, err := st2.ImportBackup(backupRaw, store.BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	c := newAppWithStore(st2)
	if !c.settings.showTrayIcon || !c.settings.minimizeToTray {
		t.Fatalf("restored tray settings = (%v, %v), want (true, true)", c.settings.showTrayIcon, c.settings.minimizeToTray)
	}

	// Unclamped persisted/backup payload with showTrayIcon=false & minimizeToTray=true
	// must clamp minimizeToTray to false on load.
	falseVal := false
	clamped := (persistedSettingsDTO{
		ShowTrayIcon:   &falseVal,
		MinimizeToTray: true,
	}).toSettings()
	if clamped.showTrayIcon || clamped.minimizeToTray {
		t.Fatalf("toSettings() with showTrayIcon=false got (%v, %v), want (false, false)", clamped.showTrayIcon, clamped.minimizeToTray)
	}
}

func TestTrayDisableRestoresHiddenMainWindow(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settings.showTrayIcon = true
	a.settings.minimizeToTray = true

	var adapter *mockTrayAdapter
	restored := 0
	wm := &windowManager{
		app: a,
		trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
			adapter = &mockTrayAdapter{opts: opts}
			return adapter, nil
		},
		trayOSFn:          func() string { return "windows" },
		trayMainStateFn:   func() (bool, bool) { return false, false },
		trayRestoreMainFn: func() { restored++ },
	}
	registerWindowManager(a, wm)
	t.Cleanup(func() { unregisterWindowManager(a) })

	wm.syncTray()
	if adapter == nil || !wm.isTrayLive() {
		t.Fatal("expected live tray")
	}

	// Hide main window to tray.
	surf := &mockTrayMainSurface{}
	if !wm.handleMainWindowCloseEvent(surf, &mygo.CloseEvent{}) {
		t.Fatal("expected close-to-tray hide")
	}
	if !wm.trayMainHidden.Load() {
		t.Fatal("expected trayMainHidden=true after hiding main window")
	}

	// Disabling showTrayIcon while hidden must destroy tray AND restore main window.
	a.settings.showTrayIcon = false
	a.syncTrayFromSettings()
	if !adapter.destroyed || wm.isTrayLive() {
		t.Fatal("expected tray destroyed after disabling showTrayIcon")
	}
	if restored != 1 {
		t.Fatalf("restored = %d, want 1", restored)
	}
	if wm.trayMainHidden.Load() {
		t.Fatal("expected trayMainHidden cleared after restoring main window")
	}

	// During quitting/shutdown, disabling tray must NOT restore hidden main window.
	a.settings.showTrayIcon = true
	a.syncTrayFromSettings()
	wm.trayMainHidden.Store(true)
	wm.quitting.Store(true)
	a.settings.showTrayIcon = false
	a.syncTrayFromSettings()
	if restored != 1 {
		t.Fatalf("unexpected restore during quitting: restored = %d, want 1", restored)
	}
}

func TestTrayCallbacksGuardedDuringShutdownAndLockFreeSnapshot(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settings.showTrayIcon = true

	ch1 := model.Channel{model.KeyName: "CH1", model.KeyURL: "https://example.com/1.m3u8"}
	ch2 := model.Channel{model.KeyName: "CH2", model.KeyURL: "https://example.com/2.m3u8"}
	a.player.sessionActive = true
	a.player.channel = ch1
	a.player.playlist = []model.Channel{ch1, ch2}
	a.player.playing = true
	a.player.muted = false

	var adapter *mockTrayAdapter
	hideCalls, restoreCalls, showPlayerCalls, settingsCalls, quitCalls := 0, 0, 0, 0, 0
	var wm *windowManager
	snapshotCheckedTrayMu := false
	wm = &windowManager{
		app: a,
		trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
			adapter = &mockTrayAdapter{opts: opts}
			return adapter, nil
		},
		trayOSFn: func() string { return "windows" },
		trayMainStateFn: func() (bool, bool) {
			// Acquiring trayMu via isTrayLive() inside snapshot proves refreshTrayMenu
			// computes currentTraySnapshot() before locking trayMu (no lock nesting).
			snapshotCheckedTrayMu = wm.isTrayLive()
			return true, false
		},
		trayHideMainFn:     func() { hideCalls++ },
		trayRestoreMainFn:  func() { restoreCalls++ },
		trayShowPlayerFn:   func() { showPlayerCalls++ },
		trayOpenSettingsFn: func() { settingsCalls++ },
		trayQuitFn:         func() { quitCalls++ },
	}
	wm.syncTray()
	if adapter == nil {
		t.Fatal("expected tray adapter")
	}

	// Lock-free snapshot proof: calling refreshTrayMenu(true) invokes trayMainStateFn
	// which acquires trayMu without deadlocking.
	snapshotCheckedTrayMu = false
	wm.refreshTrayMenu(true)
	if !snapshotCheckedTrayMu {
		t.Fatal("expected trayMainStateFn to observe live tray without holding trayMu")
	}

	// Nil/empty mygoTrayAdapter double-Destroy is safe.
	var nativeAd mygoTrayAdapter
	nativeAd.SetToolTip("x")
	nativeAd.SetMenu(nil)
	nativeAd.OnClick(func() {})()
	nativeAd.Destroy()
	nativeAd.Destroy()

	// Shutdown / quitting / dispatchClosed guards block every tray callback.
	checkBlocked := func(label string) {
		t.Helper()
		prevMuted := a.player.muted
		prevPlaying := a.player.playing
		wm.toggleMainWindowFromTray()
		wm.restoreMainWindowFromTray()
		wm.showPlayerFromTray()
		wm.togglePlayPauseFromTray()
		wm.switchChannelFromTray(1)
		wm.toggleMuteFromTray()
		wm.openSettingsFromTray()
		wm.quitFromTray()
		if hideCalls != 0 || restoreCalls != 0 || showPlayerCalls != 0 || settingsCalls != 0 || quitCalls != 0 {
			t.Fatalf("%s: tray callback ran unexpectedly (hide=%d restore=%d player=%d settings=%d quit=%d)",
				label, hideCalls, restoreCalls, showPlayerCalls, settingsCalls, quitCalls)
		}
		if a.player.muted != prevMuted || a.player.playing != prevPlaying {
			t.Fatalf("%s: player state mutated during blocked callback", label)
		}
	}

	wm.quitting.Store(true)
	checkBlocked("quitting")
	wm.quitting.Store(false)

	wm.closeDispatch()
	checkBlocked("dispatchClosed")

	wm2 := &windowManager{
		app:                a,
		trayHideMainFn:     func() { hideCalls++ },
		trayRestoreMainFn:  func() { restoreCalls++ },
		trayShowPlayerFn:   func() { showPlayerCalls++ },
		trayOpenSettingsFn: func() { settingsCalls++ },
		trayQuitFn:         func() { quitCalls++ },
	}
	a.shuttingDownFlag.Store(true)
	wm = wm2
	checkBlocked("shuttingDown")
}

func TestTrayQuitCancellationResyncsDestroyedTray(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.showTrayIcon = true
	a.settings.minimizeToTray = true
	wm := &windowManager{
		app: a,
		trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
			return &mockTrayAdapter{opts: opts}, nil
		},
		trayOSFn: func() string { return "linux" },
	}
	defer wm.destroyTray()
	wm.syncTray()
	wm.quitting.Store(true)
	wm.destroyTray()
	wm.handleQuitCanceled()
	if wm.quitting.Load() || !wm.shouldMinimizeMainToTray() || !wm.trayActionAllowed() {
		t.Fatal("canceled quit did not restore a working tray")
	}
}

func TestTrayToggleReportsUnavailableAdapter(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "zh-Hans"
	a.settings.showTrayIcon = false
	unsupported := true
	wm := &windowManager{
		app:      a,
		trayOSFn: func() string { return "linux" },
		trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
			if unsupported {
				return nil, fmt.Errorf("AppIndicator unavailable: %w", errors.ErrUnsupported)
			}
			return &mockTrayAdapter{opts: opts}, nil
		},
	}
	registerWindowManager(a, wm)
	defer unregisterWindowManager(a)
	defer wm.destroyTray()

	tt := newUITester(t, a.settingsWindowView, 1100, 1300)
	settingsPageClick(t, tt, "显示系统托盘图标")
	// The Settings toast host drains the scoped notice into a visible toast in
	// the same click frame, so assert what the user sees (and that no global
	// toast was used).
	if !a.settings.showTrayIcon || a.isSettingsTrayLive() || !tt.HasText("当前系统环境不支持托盘图标") || len(a.pendingToasts) != 0 {
		t.Fatalf("unexpected tray state after failure: texts=%q show=%v live=%v pending=%v", tt.Texts(), a.settings.showTrayIcon, a.isSettingsTrayLive(), a.pendingToasts)
	}
	if rect, ok := tt.Find("关闭窗口时最小化到托盘"); ok {
		tt.ClickAt(ui.Point{X: rect.X + rect.W/2, Y: rect.Y + rect.H/2})
	}
	if a.settings.minimizeToTray {
		t.Fatal("close-to-tray toggled with no live adapter")
	}
	settingsPageClick(t, tt, "显示系统托盘图标")
	unsupported = false
	settingsPageClick(t, tt, "显示系统托盘图标")
	settingsPageClick(t, tt, "关闭窗口时最小化到托盘")
	if !a.isSettingsTrayLive() || !a.settings.minimizeToTray {
		t.Fatal("close-to-tray remained unavailable after the tray recovered")
	}
}
