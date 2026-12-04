package main

import (
	"encoding/json"
	"os"
	"runtime"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

func findMenuItemByRole(items []*mygo.MenuItem, role mygo.MenuRole) *mygo.MenuItem {
	for _, it := range items {
		if it == nil {
			continue
		}
		if it.Role == role {
			return it
		}
		if found := findMenuItemByRole(it.Submenu, role); found != nil {
			return found
		}
	}
	return nil
}

func TestDarwinNativeMenuYieldsToPlayerShortcutsWhenPlayerFocused(t *testing.T) {
	a := newApp()
	a.settings.language = "English"
	mainWin := &mygo.Window{}
	playerWin := &mygo.Window{}
	browserWin := &mygo.Window{}

	focused := playerWin
	origFocused := focusedWindowProvider
	focusedWindowProvider = func() *mygo.Window { return focused }
	t.Cleanup(func() { focusedWindowProvider = origFocused })

	rebuilds := 0
	origRebuild := rebuildOSMenuBar
	rebuildOSMenuBar = func(*windowManager) { rebuilds++ }
	t.Cleanup(func() { rebuildOSMenuBar = origRebuild })

	wm := &windowManager{
		app:        a,
		mainWin:    mainWin,
		playerWin:  playerWin,
		browserWin: browserWin,
	}

	// Bind Player shortcuts to chords colliding with macOS Main menu accelerators:
	// - Cmd+B (main.open_browser default)
	// - Cmd+L (main.open_quick_play default)
	// - Cmd+R (custom main.open_settings binding)
	// - Cmd+M (Window -> Minimize role)
	// - Cmd+H (App -> Hide role)
	// - Cmd+Shift+Z (Edit -> Redo role)
	if err := a.shortcutReg().ReplaceBinding("main.open_settings", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyR}); err != nil {
		t.Fatalf("ReplaceBinding main.open_settings Cmd+R: %v", err)
	}
	if err := a.shortcutReg().SetBinding("player.toggle_mute", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyB}); err != nil {
		t.Fatalf("SetBinding player.toggle_mute Cmd+B: %v", err)
	}
	if err := a.shortcutReg().SetBinding("player.toggle_fullscreen", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyL}); err != nil {
		t.Fatalf("SetBinding player.toggle_fullscreen Cmd+L: %v", err)
	}
	if err := a.shortcutReg().SetBinding("player.reconnect", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyR}); err != nil {
		t.Fatalf("SetBinding player.reconnect Cmd+R: %v", err)
	}
	if err := a.shortcutReg().SetBinding("player.toggle_pin", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyM}); err != nil {
		t.Fatalf("SetBinding player.toggle_pin Cmd+M: %v", err)
	}
	if err := a.shortcutReg().SetBinding("player.toggle_info", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyH}); err != nil {
		t.Fatalf("SetBinding player.toggle_info Cmd+H: %v", err)
	}
	if err := a.shortcutReg().SetBinding("player.toggle_epg", ShortcutBinding{Mods: ui.Cmd | ui.Shift, Key: ui.KeyZ}); err != nil {
		t.Fatalf("SetBinding player.toggle_epg Cmd+Shift+Z: %v", err)
	}

	// 1. Player window focused on darwin: every colliding Main/Role menu
	// accelerator must be stripped so AppKit cannot hijack the Player keystroke,
	// while non-conflicting Main accelerators and reserved Edit/Close/Quit items stay intact.
	focused = playerWin
	playerMenu := wm.buildApplicationMenu("English", "darwin")
	playerItems := playerMenu.Items()
	for _, id := range []string{"open-browser", "open-quick-play", "open-settings"} {
		if got := findAppMenuItemByID(playerItems, id).Accelerator; got != "" {
			t.Fatalf("darwin Player-focused menu kept colliding accelerator %q on %s", got, id)
		}
	}
	if got := findAppMenuItemByID(playerItems, "toggle-sidebar").Accelerator; got != `CmdOrCtrl+\` {
		t.Fatalf("darwin Player-focused menu dropped non-conflicting toggle-sidebar accel: %q", got)
	}
	if got := findAppMenuItemByID(playerItems, "open-split").Accelerator; got != "CmdOrCtrl+Shift+M" {
		t.Fatalf("darwin Player-focused menu dropped non-conflicting open-split accel: %q", got)
	}
	if got := findAppMenuItemByID(playerItems, "close-window").Accelerator; got != "CmdOrCtrl+W" {
		t.Fatalf("darwin Player-focused menu dropped close-window accel: %q", got)
	}
	for _, role := range []mygo.MenuRole{mygo.RoleMinimize, mygo.RoleHide, mygo.RoleRedo} {
		if item := findMenuItemByRole(playerItems, role); item != nil && item.Accelerator != "" {
			t.Fatalf("darwin Player-focused menu kept colliding role %s accel %q", role, item.Accelerator)
		}
	}
	for _, role := range []mygo.MenuRole{mygo.RoleUndo, mygo.RoleCut, mygo.RoleCopy, mygo.RolePaste, mygo.RoleSelectAll, mygo.RoleQuit} {
		if item := findMenuItemByRole(playerItems, role); item != nil && item.Accelerator == "" {
			t.Fatalf("darwin Player-focused menu unexpectedly stripped reserved role %s accel", role)
		}
	}

	// Verify the saved Player shortcuts actually execute inside playerView.
	ch := model.Channel{model.KeyName: "Test Channel", model.KeyURL: "https://example.com/live.m3u8"}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.muted = false
	a.player.pinned = false
	a.player.controlsHidden = false
	playerView := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 540)
	playerView.Frame()
	playerView.Key(ui.Cmd, ui.KeyB)
	if !a.player.muted {
		t.Fatal("Player Cmd+B shortcut did not toggle mute")
	}
	playerView.Key(ui.Cmd, ui.KeyL)
	if !a.player.fullScreen {
		t.Fatal("Player Cmd+L shortcut did not toggle fullscreen")
	}
	playerView.Key(ui.Cmd, ui.KeyM)
	if !a.player.pinned {
		t.Fatal("Player Cmd+M shortcut did not toggle pin")
	}

	// 2. Main window focused on darwin: Main menu items and standard roles keep
	// their native accelerators.
	focused = mainWin
	mainMenu := wm.buildApplicationMenu("English", "darwin")
	mainItems := mainMenu.Items()
	if got := findAppMenuItemByID(mainItems, "open-browser").Accelerator; got != "CmdOrCtrl+B" {
		t.Fatalf("darwin Main-focused open-browser accel = %q, want CmdOrCtrl+B", got)
	}
	if got := findAppMenuItemByID(mainItems, "open-quick-play").Accelerator; got != "CmdOrCtrl+L" {
		t.Fatalf("darwin Main-focused open-quick-play accel = %q, want CmdOrCtrl+L", got)
	}
	if got := findAppMenuItemByID(mainItems, "open-settings").Accelerator; got != "CmdOrCtrl+R" {
		t.Fatalf("darwin Main-focused open-settings accel = %q, want CmdOrCtrl+R", got)
	}
	if item := findMenuItemByRole(mainItems, mygo.RoleMinimize); item != nil && item.Accelerator != "CmdOrCtrl+M" {
		t.Fatalf("darwin Main-focused RoleMinimize accel = %q, want CmdOrCtrl+M", item.Accelerator)
	}
	if item := findMenuItemByRole(mainItems, mygo.RoleHide); item != nil && item.Accelerator != "Cmd+H" {
		t.Fatalf("darwin Main-focused RoleHide accel = %q, want Cmd+H", item.Accelerator)
	}

	// 3. Focus sync transitions rebuild the darwin menu only when context changes.
	focused = mainWin
	if wm.syncMenuForWindowFocusForOS("darwin") {
		t.Fatal("initial sync while Main focused unexpectedly rebuilt menu")
	}
	focused = playerWin
	if !wm.syncMenuForWindowFocusForOS("darwin") || rebuilds != 1 || !wm.darwinPlayerMenu {
		t.Fatalf("focusing Player did not rebuild darwin menu: rebuilds=%d playerMenu=%v", rebuilds, wm.darwinPlayerMenu)
	}
	if wm.syncMenuForWindowFocusForOS("darwin") || rebuilds != 1 {
		t.Fatalf("redundant sync while Player stayed focused rebuilt menu: rebuilds=%d", rebuilds)
	}
	focused = browserWin
	if !wm.syncMenuForWindowFocusForOS("darwin") || rebuilds != 2 || wm.darwinPlayerMenu || !wm.darwinBrowserMenu {
		t.Fatalf("switching Player -> Browser did not sync darwin menu: rebuilds=%d browser=%v player=%v", rebuilds, wm.darwinBrowserMenu, wm.darwinPlayerMenu)
	}
	focused = mainWin
	if !wm.syncMenuForWindowFocusForOS("darwin") || rebuilds != 3 || wm.darwinPlayerMenu || wm.darwinBrowserMenu {
		t.Fatalf("switching Browser -> Main did not sync darwin menu: rebuilds=%d browser=%v player=%v", rebuilds, wm.darwinBrowserMenu, wm.darwinPlayerMenu)
	}
}

func TestDarwinCtrlPlayerShortcutDoesNotStripCmdMainMenuAccelerator(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("ui.Ctrl and ui.Cmd are distinct modifier bits only on darwin")
	}
	a := newApp()
	a.settings.language = "English"
	playerWin := &mygo.Window{}
	origFocused := focusedWindowProvider
	focusedWindowProvider = func() *mygo.Window { return playerWin }
	t.Cleanup(func() { focusedWindowProvider = origFocused })

	wm := &windowManager{app: a, playerWin: playerWin}

	// Player binds Ctrl+B; Main keeps default Cmd+B on open-browser.
	if err := a.shortcutReg().SetBinding("player.toggle_mute", ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyB}); err != nil {
		t.Fatalf("SetBinding player.toggle_mute Ctrl+B: %v", err)
	}
	items := wm.buildApplicationMenuItems("English", "darwin")
	if got := findAppMenuItemByID(items, "open-browser").Accelerator; got != "CmdOrCtrl+B" {
		t.Fatalf("darwin Ctrl+B in Player falsely stripped Cmd+B on open-browser: got %q", got)
	}

	// If Main also binds Ctrl+B, open-browser yields while Player is focused.
	if err := a.shortcutReg().SetBinding("main.open_browser", ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyB}); err != nil {
		t.Fatalf("SetBinding main.open_browser Ctrl+B: %v", err)
	}
	items = wm.buildApplicationMenuItems("English", "darwin")
	if got := findAppMenuItemByID(items, "open-browser").Accelerator; got != "" {
		t.Fatalf("darwin Ctrl+B in Player did not strip matching Ctrl+B on open-browser: got %q", got)
	}
}

func readSavedWindowState(t *testing.T, store playerWindowStateStore) map[string]mygo.WindowState {
	t.Helper()
	path, err := store.windowStatePath()
	if err != nil {
		t.Fatalf("windowStatePath: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	var saved map[string]mygo.WindowState
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("Unmarshal window-state.json: %v", err)
	}
	return saved
}

func TestPlayerMaximizeFromMiniPreservesNormalBoundsAndRestoresOnUnmaximize(t *testing.T) {
	mygo.App.SetPath(mygo.PathUserData, t.TempDir())
	t.Cleanup(func() { mygo.App.SetPath(mygo.PathUserData, "") })

	normalRect := mygo.Rectangle{X: 120, Y: 80, Width: 1280, Height: 720}
	normalState := mygo.WindowState{
		X: 120, Y: 80, Width: 1280, Height: 720,
		PixelX: 180, PixelY: 120, PixelWidth: 1920, PixelHeight: 1080,
	}
	compactMini := mygo.WindowState{
		X: 120, Y: 80, Width: 480, Height: 270, Maximized: true,
		PixelX: 180, PixelY: 120, PixelWidth: 720, PixelHeight: 405,
	}

	a := newApp()
	win := &mygo.Window{}
	fake := &fakeMiniModeWindow{bounds: normalRect}
	wm := &windowManager{
		app:                      a,
		playerWin:                win,
		playerMiniWindowOverride: fake,
		playerLastNormalState:    normalState,
		playerLastNormalStateSet: true,
	}
	store := playerWindowStateStore{manager: wm}

	// 1. Enter Mini mode from normal 1280x720 window.
	wm.applyPlayerMiniMode(win)
	if !a.player.miniMode {
		t.Fatal("expected player to enter Mini mode")
	}
	if fake.bounds.Width != playerMiniDefaultWidth || fake.bounds.Height != playerMiniDefaultHeight {
		t.Fatalf("mini bounds = %+v, want %dx%d", fake.bounds, playerMiniDefaultWidth, playerMiniDefaultHeight)
	}

	// 2. Maximize directly from Mini mode (simulating Win+Up / maximize button on Windows).
	fake.maximized = true
	wm.handlePlayerMaximize(win)
	if a.player.miniMode {
		t.Fatal("handlePlayerMaximize did not exit Mini mode")
	}
	if !wm.playerMaximizedFromMini {
		t.Fatal("handlePlayerMaximize did not record playerMaximizedFromMini")
	}

	// SaveWindowStates while maximized must write the pre-mini 1280x720 normal
	// bounds (plus mixed-DPI pixels) with Maximized: true, NEVER 480x270.
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: compactMini}); err != nil {
		t.Fatalf("SaveWindowStates while maximized from Mini: %v", err)
	}
	wantMaximized := normalState
	wantMaximized.Maximized = true
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != wantMaximized {
		t.Fatalf("saved state while maximized from Mini = %+v, want %+v", got, wantMaximized)
	}

	// Even a compact Mini size at the max Mini limit (640x360) must not overwrite
	// pre-mini bounds or corrupt playerLastNormalState.
	maxMini := mygo.WindowState{X: 120, Y: 80, Width: 640, Height: 360, Maximized: true}
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: maxMini}); err != nil {
		t.Fatalf("SaveWindowStates with 640x360 while maximized from Mini: %v", err)
	}
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != wantMaximized {
		t.Fatalf("saved state with 640x360 incoming = %+v, want %+v", got, wantMaximized)
	}

	// 3. Unmaximize: Win32 restores the compact Mini rect first, then
	// handlePlayerUnmaximize must restore the pre-mini 1280x720 normal rect.
	fake.maximized = false
	fake.bounds = mygo.Rectangle{X: 120, Y: 80, Width: 480, Height: 270}
	wm.handlePlayerUnmaximize(win)
	if fake.bounds != normalRect {
		t.Fatalf("bounds after unmaximize = %+v, want %+v", fake.bounds, normalRect)
	}
	if wm.playerMaximizedFromMini {
		t.Fatal("playerMaximizedFromMini remained set after unmaximize restore")
	}

	// An unrelated SaveWindowStates arriving before MyGo's 300ms capture timer
	// (still carrying stale 480x270 Maximized: true) must persist normal 1280x720
	// with Maximized: false.
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: compactMini}); err != nil {
		t.Fatalf("SaveWindowStates right after unmaximize: %v", err)
	}
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != normalState {
		t.Fatalf("saved state right after unmaximize = %+v, want %+v", got, normalState)
	}

	// 4. User resizes/moves the restored normal window -> override clears and
	// the new normal geometry persists cleanly.
	resizedRect := mygo.Rectangle{X: 240, Y: 160, Width: 1440, Height: 810}
	resizedState := mygo.WindowState{
		X: 240, Y: 160, Width: 1440, Height: 810,
		PixelX: 360, PixelY: 240, PixelWidth: 2160, PixelHeight: 1215,
	}
	fake.bounds = resizedRect
	wm.handlePlayerNormalGeometryChanged(win)
	if wm.playerStateOverrideSet {
		t.Fatal("post-restore override was not cleared after normal user resize")
	}
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: resizedState}); err != nil {
		t.Fatalf("SaveWindowStates after normal resize: %v", err)
	}
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != resizedState {
		t.Fatalf("saved state after normal resize = %+v, want %+v", got, resizedState)
	}
}

func TestPlayerCloseWhileMaximizedFromMiniPersistsPreMiniNormalBounds(t *testing.T) {
	mygo.App.SetPath(mygo.PathUserData, t.TempDir())
	t.Cleanup(func() { mygo.App.SetPath(mygo.PathUserData, "") })

	normalRect := mygo.Rectangle{X: 100, Y: 90, Width: 1360, Height: 768}
	normalState := mygo.WindowState{
		X: 100, Y: 90, Width: 1360, Height: 768,
		PixelX: 150, PixelY: 135, PixelWidth: 2040, PixelHeight: 1152,
	}
	staleMiniDisk := mygo.WindowState{
		X: 100, Y: 90, Width: 480, Height: 270, Maximized: true,
		PixelX: 150, PixelY: 135, PixelWidth: 720, PixelHeight: 405,
	}

	a := newApp()
	win := &mygo.Window{}
	fake := &fakeMiniModeWindow{bounds: normalRect}
	wm := &windowManager{
		app:                      a,
		playerWin:                win,
		playerMiniWindowOverride: fake,
		playerLastNormalState:    normalState,
		playerLastNormalStateSet: true,
	}
	store := playerWindowStateStore{manager: wm}

	// Seed window-state.json with a stale compact Mini entry (simulating MyGo
	// having flushed 480x270 while in Mini mode and considering states clean).
	path, err := store.windowStatePath()
	if err != nil {
		t.Fatalf("windowStatePath: %v", err)
	}
	rawSeed, err := json.Marshal(map[string]mygo.WindowState{playerWindowStateKey: staleMiniDisk})
	if err != nil {
		t.Fatalf("Marshal seed: %v", err)
	}
	if err := os.WriteFile(path, rawSeed, 0o644); err != nil {
		t.Fatalf("WriteFile seed: %v", err)
	}

	// Enter Mini -> Maximize directly -> Close while maximized.
	wm.applyPlayerMiniMode(win)
	fake.maximized = true
	wm.handlePlayerMaximize(win)
	wm.handlePlayerWindowClosing(win)

	want := normalState
	want.Maximized = true
	// Closing rewrites window-state.json immediately even if MyGo skips SaveWindowStates.
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != want {
		t.Fatalf("disk state immediately after close while maximized from Mini = %+v, want %+v", got, want)
	}
	// A subsequent MyGo closeState SaveWindowStates carrying compact Mini bounds
	// also keeps the pre-mini normal bounds + Maximized: true.
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: staleMiniDisk}); err != nil {
		t.Fatalf("SaveWindowStates after close: %v", err)
	}
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != want {
		t.Fatalf("disk state after SaveWindowStates on close = %+v, want %+v", got, want)
	}
}

func TestPlayerMiniMaximizeReenterMiniPreservesPreMiniBounds(t *testing.T) {
	normalRect := mygo.Rectangle{X: 150, Y: 110, Width: 1200, Height: 680}
	a := newApp()
	win := &mygo.Window{}
	fake := &fakeMiniModeWindow{bounds: normalRect, unmaximizeClears: true}
	wm := &windowManager{
		app:                      a,
		playerWin:                win,
		playerMiniWindowOverride: fake,
	}

	// Normal (1200x680) -> Mini (480x270) -> Maximize -> Re-enter Mini -> Exit Mini.
	wm.applyPlayerMiniMode(win)
	fake.maximized = true
	wm.handlePlayerMaximize(win)

	// When re-entering Mini from maximized-from-Mini, Win32's Unmaximize snaps
	// bounds to the old compact 480x270 rect before finishPlayerMiniMode reads w.Bounds().
	fake.bounds = mygo.Rectangle{X: 150, Y: 110, Width: 480, Height: 270}
	wm.applyPlayerMiniMode(win)
	if !a.player.miniMode {
		t.Fatal("expected player to re-enter Mini mode")
	}
	if wm.playerMiniSavedBounds != normalRect || !wm.playerMiniHasBounds {
		t.Fatalf("re-entering Mini lost true pre-mini bounds: has=%v bounds=%+v want=%+v",
			wm.playerMiniHasBounds, wm.playerMiniSavedBounds, normalRect)
	}

	wm.exitPlayerMiniMode(win)
	if fake.bounds != normalRect {
		t.Fatalf("exiting Mini after Mini->Max->Mini restored %+v, want %+v", fake.bounds, normalRect)
	}
}

func TestPlayerMaximizeFromMiniFallbackToLastNormalStateAndAutoClearPostRestore(t *testing.T) {
	mygo.App.SetPath(mygo.PathUserData, t.TempDir())
	t.Cleanup(func() { mygo.App.SetPath(mygo.PathUserData, "") })

	normalState := mygo.WindowState{
		X: 80, Y: 60, Width: 1120, Height: 630,
		PixelX: 120, PixelY: 90, PixelWidth: 1680, PixelHeight: 945,
	}
	normalRect := mygo.Rectangle{X: 80, Y: 60, Width: 1120, Height: 630}
	compactMini := mygo.WindowState{X: 80, Y: 60, Width: 480, Height: 270, Maximized: true}

	a := newApp()
	a.player.miniMode = true
	win := &mygo.Window{}
	fake := &fakeMiniModeWindow{bounds: mygo.Rectangle{X: 80, Y: 60, Width: 480, Height: 270}, maximized: true}
	wm := &windowManager{
		app:                      a,
		playerWin:                win,
		playerMiniWindowOverride: fake,
		playerMiniHasBounds:      false,
		playerLastNormalState:    normalState,
		playerLastNormalStateSet: true,
	}
	store := playerWindowStateStore{manager: wm}

	// Maximize from Mini without playerMiniHasBounds falls back to playerLastNormalState.
	wm.handlePlayerMaximize(win)
	wantMax := normalState
	wantMax.Maximized = true
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: compactMini}); err != nil {
		t.Fatalf("SaveWindowStates fallback maximized: %v", err)
	}
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != wantMax {
		t.Fatalf("saved fallback maximized state = %+v, want %+v", got, wantMax)
	}

	// Unmaximize restores normalRect; once MyGo captures normalState and saves,
	// post-restore override clears automatically so subsequent normal saves work.
	fake.maximized = false
	fake.bounds = mygo.Rectangle{X: 80, Y: 60, Width: 480, Height: 270}
	wm.handlePlayerUnmaximize(win)
	if fake.bounds != normalRect {
		t.Fatalf("unmaximize fallback bounds = %+v, want %+v", fake.bounds, normalRect)
	}
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: normalState}); err != nil {
		t.Fatalf("SaveWindowStates caught-up normal: %v", err)
	}
	if wm.playerStateOverrideSet {
		t.Fatal("expected post-restore override cleared once MyGo saved restored normal bounds")
	}
	nextNormal := mygo.WindowState{X: 200, Y: 100, Width: 1200, Height: 700}
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: nextNormal}); err != nil {
		t.Fatalf("SaveWindowStates subsequent normal: %v", err)
	}
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != nextNormal {
		t.Fatalf("subsequent normal save = %+v, want %+v", got, nextNormal)
	}
}

func TestOpenPlayerWindowReusePreservesActiveMiniStateOverride(t *testing.T) {
	mygo.App.SetPath(mygo.PathUserData, t.TempDir())
	t.Cleanup(func() { mygo.App.SetPath(mygo.PathUserData, "") })

	normalRect := mygo.Rectangle{X: 140, Y: 90, Width: 1280, Height: 720}
	normalState := mygo.WindowState{
		X: 140, Y: 90, Width: 1280, Height: 720,
		PixelX: 210, PixelY: 135, PixelWidth: 1920, PixelHeight: 1080,
	}
	compactMini := mygo.WindowState{
		X: 140, Y: 90, Width: 480, Height: 270, Maximized: true,
		PixelX: 210, PixelY: 135, PixelWidth: 720, PixelHeight: 405,
	}

	a := newApp()
	win := &mygo.Window{}
	fake := &fakeMiniModeWindow{bounds: normalRect}
	focusCalls := 0
	wm := &windowManager{
		app:                      a,
		playerWin:                win,
		playerMiniWindowOverride: fake,
		playerFocusOverride: func(w *mygo.Window) {
			if w == win {
				focusCalls++
			}
		},
		playerLastNormalState:    normalState,
		playerLastNormalStateSet: true,
	}
	store := playerWindowStateStore{manager: wm}

	// 1. Enter Mini -> Maximize directly -> reuse/focus existing player window
	// via openPlayerWindow (e.g. clicking another channel in Main).
	wm.applyPlayerMiniMode(win)
	fake.maximized = true
	wm.handlePlayerMaximize(win)

	if gotWin := wm.openPlayerWindow(); gotWin != win || focusCalls != 1 {
		t.Fatalf("openPlayerWindow while maximized from Mini = %p (focusCalls=%d), want %p (1)", gotWin, focusCalls, win)
	}
	if !wm.playerStateOverrideSet || wm.playerStateOverridePostRestore {
		t.Fatalf("openPlayerWindow cleared/corrupted maximized-from-Mini override: set=%v postRestore=%v",
			wm.playerStateOverrideSet, wm.playerStateOverridePostRestore)
	}
	wantMaximized := normalState
	wantMaximized.Maximized = true
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: compactMini}); err != nil {
		t.Fatalf("SaveWindowStates after openPlayerWindow while maximized from Mini: %v", err)
	}
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != wantMaximized {
		t.Fatalf("saved state after openPlayerWindow while maximized from Mini = %+v, want %+v", got, wantMaximized)
	}

	// 2. Unmaximize -> post-restore override is active until MyGo captures normal
	// bounds -> calling openPlayerWindow must preserve the post-restore override.
	fake.maximized = false
	fake.bounds = mygo.Rectangle{X: 140, Y: 90, Width: 480, Height: 270}
	wm.handlePlayerUnmaximize(win)
	if !wm.playerStateOverrideSet || !wm.playerStateOverridePostRestore {
		t.Fatalf("expected post-restore override after unmaximize: set=%v postRestore=%v",
			wm.playerStateOverrideSet, wm.playerStateOverridePostRestore)
	}

	if gotWin := wm.openPlayerWindow(); gotWin != win || focusCalls != 2 {
		t.Fatalf("openPlayerWindow during post-restore = %p (focusCalls=%d), want %p (2)", gotWin, focusCalls, win)
	}
	if !wm.playerStateOverrideSet || !wm.playerStateOverridePostRestore {
		t.Fatalf("openPlayerWindow cleared post-restore override: set=%v postRestore=%v",
			wm.playerStateOverrideSet, wm.playerStateOverridePostRestore)
	}
	if err := store.SaveWindowStates(map[string]mygo.WindowState{playerWindowStateKey: compactMini}); err != nil {
		t.Fatalf("SaveWindowStates after openPlayerWindow during post-restore: %v", err)
	}
	if got := readSavedWindowState(t, store)[playerWindowStateKey]; got != normalState {
		t.Fatalf("saved state after openPlayerWindow during post-restore = %+v, want %+v", got, normalState)
	}
}
