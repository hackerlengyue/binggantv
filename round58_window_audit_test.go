package main

// Round 58 window audit regressions:
//   - Agy #3 P0-4: enqueueDispatch batch-drains queued callbacks into one
//     main-thread hop and coalesces window invalidation into one targeted scope.
//   - Agy #2 P1-9: Mini mode requested while the player is fullscreen must wait
//     for the asynchronous fullscreen exit before resizing the window.
//   - Agy #1 P0-4: the config-form window minimum width fits the URL row.
//   - AUDIT-1 P1-5: closing or quitting from Mini mode restores the pre-mini
//     bounds before MyGo captures the player window's StateKey.
//   - AUDIT-1 P1-6 / P1-2: fullscreen entered from Mini mode clears the mini
//     chrome and pin state, and fullscreen state follows the enter/leave
//     callbacks instead of a stale synchronous IsFullScreen() read.
//   - AUDIT-1 P2-10: Mini mode sizes itself to the stream aspect inside fixed
//     limits, and restores the open-time minimum size and fallbacks, clamped to
//     a connected display's work area.
//   - AUDIT-7 P2-5: the persisted playback volume seeds the player state.
//   - AUDIT-9 P2-7: app shutdown tears the split runtime down before the relay
//     servers close.

import (
	"math"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/subtitle"
)

func TestRound58WindowDispatchBatchDrainsFIFOInOneMainHop(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	wm := &windowManager{app: a}

	var hopMu sync.Mutex
	mainHops := 0
	wm.setDispatchRunner(func(fn func()) {
		hopMu.Lock()
		mainHops++
		hopMu.Unlock()
		fn()
	})
	scopes := make(chan windowScope, 8)
	wm.setScopeInvalidateObserver(func(scope windowScope) {
		scopes <- scope
	})

	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{}, 8)
	var orderMu sync.Mutex
	var order []int

	// First callback holds the worker inside runDispatchBatch, so every later
	// enqueue lands in the same pending batch.
	wm.enqueueDispatchScoped(winScopePlayer, func() {
		close(started)
		<-release
		orderMu.Lock()
		order = append(order, 0)
		orderMu.Unlock()
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch worker did not start")
	}

	for i := 1; i <= 5; i++ {
		i := i
		scope := winScopeScan
		if i == 5 {
			scope = winScopeSettings
		}
		wm.enqueueDispatchScoped(scope, func() {
			orderMu.Lock()
			order = append(order, i)
			orderMu.Unlock()
			finished <- struct{}{}
		})
	}
	close(release)

	for done := 0; done < 5; done++ {
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of 5 batched callbacks ran", done)
		}
	}

	var gotScopes []windowScope
	for len(gotScopes) < 2 {
		select {
		case scope := <-scopes:
			gotScopes = append(gotScopes, scope)
		case <-time.After(5 * time.Second):
			t.Fatalf("expected 2 coalesced invalidations, got %v", gotScopes)
		}
	}
	if gotScopes[0] != winScopePlayer {
		t.Fatalf("first batch invalidation scope = %#x, want player only (%#x)", gotScopes[0], winScopePlayer)
	}
	if want := winScopeScan | winScopeSettings; gotScopes[1] != want {
		t.Fatalf("second batch invalidation scope = %#x, want scan|settings (%#x)", gotScopes[1], want)
	}

	hopMu.Lock()
	hops := mainHops
	hopMu.Unlock()
	if hops != 2 {
		t.Fatalf("6 callbacks queued as 2 batches used %d main-thread hops, want 2", hops)
	}

	orderMu.Lock()
	gotOrder := append([]int(nil), order...)
	orderMu.Unlock()
	wantOrder := []int{0, 1, 2, 3, 4, 5}
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("executed %d callbacks, want %d (order %v)", len(gotOrder), len(wantOrder), gotOrder)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("dispatch order = %v, want strict FIFO %v", gotOrder, wantOrder)
		}
	}

	wm.closeDispatch()
}

func TestRound58WindowDispatchCloseDrainsCleanly(t *testing.T) {
	a := newTestAppWithStore(t)
	wm := &windowManager{app: a}
	wm.setDispatchRunner(func(fn func()) { fn() })

	ran := make(chan int, 32)
	for i := 0; i < 8; i++ {
		i := i
		wm.enqueueDispatch(func() { ran <- i })
	}

	closed := make(chan struct{})
	go func() {
		wm.closeDispatch()
		wm.closeDispatch() // idempotent
		wm.enqueueDispatch(func() { ran <- -1 })
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("closeDispatch hung")
	}
	if !wm.isDispatchClosed() {
		t.Fatal("windowManager still accepts dispatches after closeDispatch")
	}

	last := -1
drain:
	for {
		select {
		case v := <-ran:
			if v < 0 {
				t.Fatal("a dispatch enqueued after closeDispatch still ran")
			}
			if v <= last {
				t.Fatalf("dispatch order not FIFO: %d ran after %d", v, last)
			}
			last = v
		default:
			break drain
		}
	}
}

func TestRound58WindowDispatchDefaultScopeAndPanicIsolation(t *testing.T) {
	a := newTestAppWithStore(t)
	wm := &windowManager{app: a}
	wm.setDispatchRunner(func(fn func()) { fn() })
	scopes := make(chan windowScope, 8)
	wm.setScopeInvalidateObserver(func(scope windowScope) {
		scopes <- scope
	})

	ran := make(chan struct{})
	// A panicking callback must not stop the batch, the invalidation, or later
	// callbacks. The unscoped enqueue keeps the conservative all-window scope.
	wm.enqueueDispatch(func() { panic("round58 dispatch panic") })
	wm.enqueueDispatchScoped(winScopeScan, func() { close(ran) })

	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("a panicking dispatch callback stopped the rest of its batch")
	}

	var union windowScope
	deadline := time.After(5 * time.Second)
	for union != winScopeAll {
		select {
		case scope := <-scopes:
			union |= scope
		case <-deadline:
			t.Fatalf("observed invalidation scopes %#x never covered all windows", union)
		}
	}
	wm.closeDispatch()
}

func TestRound58WindowBindAppHooksBindsScopedHooks(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	wm := &windowManager{app: a}
	wm.bindAppHooks()

	if a.settingsWinFn == nil {
		t.Fatal("settingsWin hook not bound")
	}
	if a.setPlayerTitleFn == nil {
		t.Fatal("setPlayerTitle hook not bound")
	}
	if a.dispatchScopedFn == nil {
		t.Fatal("dispatchScoped hook not bound")
	}
	if a.invalidateScopeFn == nil {
		t.Fatal("invalidateScope hook not bound")
	}

	wm.setDispatchRunner(func(fn func()) { fn() })
	scopes := make(chan windowScope, 4)
	wm.setScopeInvalidateObserver(func(scope windowScope) {
		scopes <- scope
	})

	ran := make(chan struct{})
	a.dispatchTo(winScopeScan, func() { close(ran) })
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("app.dispatchTo did not run the scoped callback")
	}
	select {
	case scope := <-scopes:
		if scope != winScopeScan {
			t.Fatalf("app.dispatchTo invalidation scope = %#x, want scan (%#x)", scope, winScopeScan)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("app.dispatchTo did not invalidate its scope")
	}

	a.invalidateWindowScope(winScopeQuick)
	select {
	case scope := <-scopes:
		if scope != winScopeQuick {
			t.Fatalf("app.invalidateWindowScope scope = %#x, want quick (%#x)", scope, winScopeQuick)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("app.invalidateWindowScope did not reach the window manager")
	}

	// With no settings window open the getter falls back to the (also closed)
	// main window instead of panicking.
	if got := a.settingsWindow(); got != nil {
		t.Fatal("settingsWindow returned a window headless with no windows open")
	}
	a.setPlayerWindowTitle("") // nil player window: safe no-op
	wm.closeDispatch()
}

func TestRound58WindowScopeMergeCoalescesTargets(t *testing.T) {
	if got := mergeDispatchScopes(nil); got != winScopeNone {
		t.Fatalf("mergeDispatchScopes(nil) = %#x, want none", got)
	}
	entries := []dispatchEntry{
		{scope: winScopeMain},
		{scope: winScopePlayer},
		{scope: winScopeMain},
	}
	if got, want := mergeDispatchScopes(entries), winScopeMain|winScopePlayer; got != want {
		t.Fatalf("mergeDispatchScopes = %#x, want %#x", got, want)
	}
	if got := mergeDispatchScopes(entries); got&winScopeScan != 0 {
		t.Fatalf("merged scope %#x unexpectedly includes scan", got)
	}
	all := mergeDispatchScopes([]dispatchEntry{{scope: winScopeAll}, {scope: winScopeScan}})
	if all != winScopeAll {
		t.Fatalf("merge with winScopeAll = %#x, want all (%#x)", all, winScopeAll)
	}
	if winScopeAll != winScopeMain|winScopePlayer|winScopeSettings|winScopeQuick|winScopeScan|winScopeBrowser|winScopeSplit {
		t.Fatalf("winScopeAll = %#x does not cover every window scope", winScopeAll)
	}
}

func TestRound58WindowScopeWindowsForScope(t *testing.T) {
	wm := &windowManager{
		mainWin:       &mygo.Window{},
		playerWin:     &mygo.Window{},
		playerInfoWin: &mygo.Window{},
		playerEPGWin:  &mygo.Window{},
		playerCastWin: &mygo.Window{},
		quickWin:      &mygo.Window{},
		settingsWin:   &mygo.Window{},
		scanWin:       &mygo.Window{},
		configFormWin: &mygo.Window{},
		browserWin:    &mygo.Window{},
		splitWin:      &mygo.Window{},
	}

	same := func(got []*mygo.Window, want ...*mygo.Window) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	if got := wm.windowsForScope(winScopeNone); len(got) != 0 {
		t.Fatalf("none scope returned %d windows", len(got))
	}
	if got := wm.windowsForScope(winScopeScan); !same(got, wm.scanWin) {
		t.Fatalf("scan scope returned %d windows, want only the scan window", len(got))
	}
	if got := wm.windowsForScope(winScopePlayer); !same(got, wm.playerWin, wm.playerInfoWin, wm.playerEPGWin, wm.playerCastWin) {
		t.Fatalf("player scope did not include exactly the player and its companions")
	}
	if got := wm.windowsForScope(winScopeSettings); !same(got, wm.settingsWin, wm.configFormWin) {
		t.Fatalf("settings scope did not include exactly the settings and config-form windows")
	}
	if got := wm.windowsForScope(winScopeBrowser | winScopeSplit); !same(got, wm.browserWin, wm.splitWin) {
		t.Fatalf("browser|split scope did not include exactly those two windows")
	}
	if got := wm.windowsForScope(winScopeAll); len(got) != 11 {
		t.Fatalf("all scope returned %d windows, want 11", len(got))
	}
}

func TestRound58WindowMiniModeActionMatrix(t *testing.T) {
	cases := []struct {
		name    string
		mini    bool
		pending bool
		full    bool
		want    playerMiniAction
	}{
		{"normal window enters mini", false, false, false, playerMiniEnterNow},
		{"fullscreen defers until exit", false, false, true, playerMiniDeferUntilFullScreenExit},
		{"second toggle cancels pending", false, true, false, playerMiniCancelPending},
		{"second toggle cancels pending fullscreen", false, true, true, playerMiniCancelPending},
		{"mini wins over pending", true, false, true, playerMiniExit},
		{"exit mini", true, false, false, playerMiniExit},
	}
	for _, tc := range cases {
		if got := playerMiniToggleAction(tc.mini, tc.pending, tc.full); got != tc.want {
			t.Fatalf("%s: playerMiniToggleAction(%t,%t,%t) = %d, want %d",
				tc.name, tc.mini, tc.pending, tc.full, got, tc.want)
		}
	}
}

func TestRound58WindowMiniModePendingFullScreenStateMachine(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.player.pinned = false
	wm := &windowManager{app: a}

	scopes := make(chan windowScope, 8)
	wm.setScopeInvalidateObserver(func(scope windowScope) { scopes <- scope })

	// macOS fullscreen exit is asynchronous: the deferred transition applies
	// only when OnLeaveFullScreen arrives.
	wm.mu.Lock()
	wm.pendingMiniAfterFullScreenExit = true
	wm.mu.Unlock()
	if a.player.miniMode {
		t.Fatal("mini mode applied before fullscreen finished exiting")
	}

	wm.handlePlayerLeaveFullScreen(nil)
	if !a.player.miniMode {
		t.Fatal("mini mode not applied by the fullscreen-exit callback")
	}
	if !a.player.pinned {
		t.Fatal("mini mode must pin the player window")
	}
	if a.player.fullScreen {
		t.Fatal("fullScreen still true after the leave-fullscreen callback")
	}
	wm.mu.Lock()
	pending := wm.pendingMiniAfterFullScreenExit
	prevPinned := wm.playerMiniPrevPinned
	wm.mu.Unlock()
	if pending {
		t.Fatal("pending mini transition not cleared by the exit callback")
	}
	if prevPinned {
		t.Fatal("saved pre-mini pin state should be the unpinned state")
	}

	// A duplicate leave-fullscreen callback must not re-apply mini mode.
	a.player.pinned = false
	wm.handlePlayerLeaveFullScreen(nil)
	if !a.player.miniMode || a.player.pinned {
		t.Fatalf("duplicate exit callback disturbed mini state: mini=%t pinned=%t", a.player.miniMode, a.player.pinned)
	}

	// Closing the player window clears a still-pending transition and restores
	// the pre-mini pin state.
	wm.mu.Lock()
	fakeWin := &mygo.Window{} // identity only; no native methods are called
	wm.playerWin = fakeWin
	wm.pendingMiniAfterFullScreenExit = true
	wm.mu.Unlock()
	a.player.pinned = false

	wm.handlePlayerWindowClosed(fakeWin)
	wm.mu.Lock()
	pending = wm.pendingMiniAfterFullScreenExit
	playerWin := wm.playerWin
	wm.mu.Unlock()
	if pending {
		t.Fatal("closing the player window left the pending mini transition set")
	}
	if playerWin != nil {
		t.Fatal("closing the player window did not clear playerWin")
	}
	if a.player.miniMode {
		t.Fatal("closing the player window left mini mode on")
	}
	if a.player.pinned {
		t.Fatal("closing the player window did not restore the pre-mini pin state")
	}

	// Toggling fullscreen also abandons a deferred mini transition.
	wm.mu.Lock()
	wm.pendingMiniAfterFullScreenExit = true
	wm.mu.Unlock()
	wasFullScreen := a.player.fullScreen
	wm.togglePlayerFullScreen() // no player window: flips the state flag only
	if a.player.fullScreen == wasFullScreen {
		t.Fatal("togglePlayerFullScreen with no window did not flip fullScreen")
	}
	wm.mu.Lock()
	pending = wm.pendingMiniAfterFullScreenExit
	wm.mu.Unlock()
	if pending {
		t.Fatal("togglePlayerFullScreen left the pending mini transition set")
	}

	// A second toggle while the transition is pending cancels it instead of
	// resizing mid-animation.
	wm.mu.Lock()
	wm.pendingMiniAfterFullScreenExit = true
	wm.mu.Unlock()
	a.player.miniMode = false
	a.player.pinned = false
	wm.togglePlayerMiniMode()
	if a.player.miniMode {
		t.Fatal("cancelling a pending mini transition still entered mini mode")
	}
	wm.mu.Lock()
	pending = wm.pendingMiniAfterFullScreenExit
	wm.mu.Unlock()
	if pending {
		t.Fatal("second toggle did not clear the pending mini transition")
	}

	// Entering and leaving mini mode without a native window still updates the
	// app state and the saved pin flag.
	wm.togglePlayerMiniMode()
	if !a.player.miniMode || !a.player.pinned {
		t.Fatalf("mini mode did not enable: mini=%t pinned=%t", a.player.miniMode, a.player.pinned)
	}
	wm.togglePlayerMiniMode()
	if a.player.miniMode {
		t.Fatal("second toggle did not leave mini mode")
	}
	if a.player.pinned {
		t.Fatal("leaving mini mode did not restore the unpinned state")
	}

	// The plain leave-fullscreen path still repaints player and main windows.
	for len(scopes) > 0 {
		<-scopes
	}
	wm.handlePlayerLeaveFullScreen(nil)
	select {
	case scope := <-scopes:
		if want := winScopePlayer | winScopeMain; scope != want {
			t.Fatalf("leave-fullscreen invalidation scope = %#x, want player|main (%#x)", scope, want)
		}
	case <-time.After(time.Second):
		t.Fatal("leave-fullscreen without a pending mini transition did not invalidate")
	}
}

func TestRound58WindowConfigFormMinWidthAndLocalizedTitles(t *testing.T) {
	if configFormMinWidth != 580 {
		t.Fatalf("configFormMinWidth = %d, want 580 (URL row clipped at 520)", configFormMinWidth)
	}
	if configFormMinWidth <= 520 {
		t.Fatalf("configFormMinWidth regressed to %d", configFormMinWidth)
	}

	if got := defaultConfigFormTitle("简体中文"); got != "配置" {
		t.Fatalf("defaultConfigFormTitle(zh-Hans) = %q, want 配置", got)
	}
	zhConfig := defaultConfigFormTitle("简体中文")
	if got := defaultConfigFormTitle("English"); got == "" || got == zhConfig {
		t.Fatalf("defaultConfigFormTitle(English) = %q, want a translated non-empty title", got)
	}

	if got := playerWindowTitle("简体中文", ""); got != "kankan 播放器" {
		t.Fatalf("playerWindowTitle(zh-Hans, blank) = %q", got)
	}
	if got := playerWindowTitle("English", "  "); got == "" || got == "kankan 播放器" {
		t.Fatalf("playerWindowTitle(English, blank) = %q, want a translated fallback", got)
	}
	if got := playerWindowTitle("English", "CCTV-1"); got != "CCTV-1" {
		t.Fatalf("playerWindowTitle(non-blank) = %q, want the caller title", got)
	}

	// Every hardcoded label window.go now routes through i18n.T must resolve.
	for _, key := range []string{
		"显示侧边栏", "设置…", "打开播放地址…", "文件", "显示",
		"快速播放", "扫源工具", "配置", "设置", "kankan 播放器",
		"网页嗅探浏览器", "多画面分屏",
	} {
		if got := i18n.T("English", key); got == "" {
			t.Fatalf("window label %q resolved to an empty string", key)
		}
	}
}

// Round 58 sign-off audit P2 (window.go:981): closing the Settings window must
// disarm every destructive confirmation it owns, along with the target each one
// captured. Otherwise the stale confirmation reappears on the next open, and a
// replace-restore / ASR-model delete could still act on a target the user
// believed they had dismissed by closing the window.
func TestRound58WindowCloseSettingsClearsPendingConfirmations(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	wm := &windowManager{app: a}

	a.resetConfirmOpen = true
	a.backupReplaceConfirmOpen = true
	a.asrDeleteConfirmOpen = true
	a.asrDeleteConfirmSpec = subtitle.ASRModelSpec{
		ID: "paraformer", Name: "Paraformer", Runtime: "offline",
		Installed: true, LocalPath: "/tmp/round58-model",
	}
	a.asrDeleteConfirmName = "Paraformer"
	a.dangerConfirmKind = "deinterlace"
	a.updateLogModalOpen = true
	a.faqModalOpen = true
	a.proxyEditID = "proxy-r58"
	a.proxyEditCanonical = true
	a.proxyFormName = "round58-proxy"
	a.proxyFormPass = "secret"
	a.settingsSubSheet = "asr"

	wm.clearSettingsWindowTransientState()

	if a.resetConfirmOpen {
		t.Fatal("reset confirmation survived closing the Settings window")
	}
	if a.backupReplaceConfirmOpen {
		t.Fatal("replace-restore confirmation survived closing the Settings window")
	}
	if a.asrDeleteConfirmOpen {
		t.Fatal("ASR model delete confirmation survived closing the Settings window")
	}
	if a.asrDeleteConfirmSpec.ID != "" || a.asrDeleteConfirmSpec.Name != "" || len(a.asrDeleteConfirmSpec.Files) != 0 {
		t.Fatalf("ASR delete target not cleared: %+v", a.asrDeleteConfirmSpec)
	}
	if a.asrDeleteConfirmName != "" {
		t.Fatalf("ASR delete target name not cleared: %q", a.asrDeleteConfirmName)
	}
	if a.dangerConfirmKind != "" {
		t.Fatalf("dangerous-filter confirmation survived: %q", a.dangerConfirmKind)
	}
	if a.updateLogModalOpen {
		t.Fatal("update-log modal survived closing the Settings window")
	}
	if a.faqModalOpen {
		t.Fatal("FAQ modal survived closing the Settings window")
	}
	if a.settingsSubSheet != "" {
		t.Fatalf("Settings sub-sheet survived closing the window: %q", a.settingsSubSheet)
	}
	if a.proxyEditID != "" || a.proxyEditCanonical || a.proxyFormName != "" || a.proxyFormPass != "" {
		t.Fatalf("proxy sheet draft survived closing the Settings window: id=%q canonical=%t name=%q pass=%q",
			a.proxyEditID, a.proxyEditCanonical, a.proxyFormName, a.proxyFormPass)
	}

	// The helper is safe before a window manager exists.
	var nilWM *windowManager
	nilWM.clearSettingsWindowTransientState()
	(&windowManager{}).clearSettingsWindowTransientState()
}

// Round 58 sign-off audit P2 (window.go:1416): closing the Main window must
// disarm every destructive confirmation on its pages — including the Channels /
// Favorites batch delete and the category manager's inline confirmation — and
// drop the IDs / names they captured, not only the modal open flags.
func TestRound58WindowCloseMainClearsPendingConfirmations(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	wm := &windowManager{app: a}

	a.deleteConfirmOpen = true
	a.deleteConfirmCfgID = "cfg-round58-del"
	a.deleteConfirmCfgTitle = "Round58 配置"
	a.configsBatchDeleteOpen = true
	a.configsBatchDeleteIDs = []string{"cfg-a", "cfg-b"}
	a.guideModalOpen = true
	a.editChModalOpen = true
	a.detailChModalOpen = true
	a.channelMenuOpenKey = "cfg-round58-del/entry-1"
	a.scanModalOpen = true
	a.catModalOpen = true
	a.batchMoveModalOpen = true
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = true
	extra.batchDeleteFav = true
	extra.batchDeleteCfgID = "cfg-fav-r58"
	extra.batchDeleteIDs = []string{"fav-1", "fav-2"}
	extra.batchDeleteCount = 2
	extra.catDeleteConfirmName = "央视"

	wm.clearMainWindowTransientState(false, false)

	if a.deleteConfirmOpen {
		t.Fatal("config delete confirmation survived closing the Main window")
	}
	if a.deleteConfirmCfgID != "" || a.deleteConfirmCfgTitle != "" {
		t.Fatalf("config delete target survived: id=%q title=%q", a.deleteConfirmCfgID, a.deleteConfirmCfgTitle)
	}
	if a.configsBatchDeleteOpen || a.configsBatchDeleteIDs != nil {
		t.Fatalf("configs batch delete survived: open=%t ids=%v", a.configsBatchDeleteOpen, a.configsBatchDeleteIDs)
	}
	if a.guideModalOpen || a.editChModalOpen || a.detailChModalOpen || a.scanModalOpen ||
		a.catModalOpen || a.batchMoveModalOpen {
		t.Fatalf("a Main modal survived closing the window: guide=%t editCh=%t detailCh=%t scan=%t cat=%t batchMove=%t",
			a.guideModalOpen, a.editChModalOpen, a.detailChModalOpen, a.scanModalOpen, a.catModalOpen, a.batchMoveModalOpen)
	}
	if a.channelMenuOpenKey != "" {
		t.Fatalf("channel menu survived closing the window: %q", a.channelMenuOpenKey)
	}
	if extra.batchDeleteConfirmOpen || extra.batchDeleteFav {
		t.Fatalf("Channels / Favorites batch delete survived: open=%t fav=%t",
			extra.batchDeleteConfirmOpen, extra.batchDeleteFav)
	}
	if extra.batchDeleteCfgID != "" || extra.batchDeleteIDs != nil || extra.batchDeleteCount != 0 {
		t.Fatalf("batch delete target survived: cfg=%q ids=%v count=%d",
			extra.batchDeleteCfgID, extra.batchDeleteIDs, extra.batchDeleteCount)
	}
	if extra.catDeleteConfirmName != "" {
		t.Fatalf("category inline delete confirmation survived: %q", extra.catDeleteConfirmName)
	}

	// The helper is safe before a window manager exists.
	var nilWM *windowManager
	nilWM.clearMainWindowTransientState(false, false)
	(&windowManager{}).clearMainWindowTransientState(false, false)
}

// Closing Main must not tear down state owned by a Scan or Config-Form window
// that outlives it, while still disarming Main's own destructive confirmations.
func TestRound58WindowCloseMainPreservesSiblingWindowState(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	wm := &windowManager{app: a}

	a.addModalOpen = true
	a.editCfgModalOpen = true
	a.scanModalOpen = true
	scanGen := a.scanWinGen
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = true
	extra.batchDeleteIDs = []string{"keep-check"}

	wm.clearMainWindowTransientState(true, true)

	if !a.addModalOpen || !a.editCfgModalOpen {
		t.Fatalf("config-form modal state cleared although its window is still open: add=%t edit=%t",
			a.addModalOpen, a.editCfgModalOpen)
	}
	if !a.scanModalOpen || a.scanWinGen != scanGen {
		t.Fatalf("scan state cleared although its window is still open: open=%t gen=%d want %d",
			a.scanModalOpen, a.scanWinGen, scanGen)
	}
	if extra.batchDeleteConfirmOpen || extra.batchDeleteIDs != nil {
		t.Fatalf("Main batch delete confirmation survived: open=%t ids=%v",
			extra.batchDeleteConfirmOpen, extra.batchDeleteIDs)
	}
}

// TestRound58WindowArabicLanguageDirection covers the Arabic RTL direction: the
// helper resolves Arabic to RightToLeft and every other language to LeftToRight,
// and a view built through lobeApplyLangDirection really lays its first child at
// the right when Arabic is selected.
func TestRound58WindowArabicLanguageDirection(t *testing.T) {
	for _, tc := range []struct {
		lang string
		want ui.Direction
	}{
		{"العربية", ui.RightToLeft},
		{"ar", ui.RightToLeft},
		{"English", ui.LeftToRight},
		{"简体中文", ui.LeftToRight},
		{"跟随系统", ui.LeftToRight},
	} {
		if got := lobeLangDirection(tc.lang); got != tc.want {
			t.Fatalf("lobeLangDirection(%q) = %v, want %v", tc.lang, got, tc.want)
		}
		if got := lobeApplyLangDirection(nil, tc.lang); got != tc.want {
			t.Fatalf("lobeApplyLangDirection(nil, %q) = %v, want %v", tc.lang, got, tc.want)
		}
	}

	rowX := func(lang string) (float32, float32) {
		view := func(c *ui.Context) {
			lobeApplyLangDirection(c, lang)
			ui.Row(c).FillWidth().Children(func() {
				ui.Text(c, "first").Width(60).Height(20)
				ui.Text(c, "second").Width(60).Height(20)
			})
		}
		v := ui.NewTester(view, 300, 80)
		v.Frame()
		first, ok := v.Find("first")
		second, ok2 := v.Find("second")
		if !ok || !ok2 {
			t.Fatalf("%s: probe row missing children; texts=%q", lang, v.Texts())
		}
		return first.X, second.X
	}

	if first, second := rowX("العربية"); first <= second {
		t.Fatalf("Arabic view is not right-to-left: first child x=%.1f, second x=%.1f", first, second)
	}
	if first, second := rowX("English"); first >= second {
		t.Fatalf("English view is not left-to-right: first child x=%.1f, second x=%.1f", first, second)
	}
	if first, second := rowX("简体中文"); first >= second {
		t.Fatalf("Chinese view is not left-to-right: first child x=%.1f, second x=%.1f", first, second)
	}
}

// TestRound58WindowLanguageChangeRefreshesChrome covers the live language switch:
// notifyLanguageChanged rebuilds the OS menu bar, retitles every open window in the
// new language, and leaves the player title alone while a channel overrides it.
func TestRound58WindowLanguageChangeRefreshesChrome(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.disableVideoOpen = true
	wm := &windowManager{app: a}
	wm.setDispatchRunner(func(fn func()) { fn() })
	registerWindowManager(a, wm)
	t.Cleanup(func() { unregisterWindowManager(a) })

	prevMenu, prevTitle := rebuildOSMenuBar, windowTitleApplier
	t.Cleanup(func() { rebuildOSMenuBar, windowTitleApplier = prevMenu, prevTitle })
	menuRebuilds := 0
	titles := map[*mygo.Window]string{}
	rebuildOSMenuBar = func(*windowManager) { menuRebuilds++ }
	windowTitleApplier = func(w *mygo.Window, title string) { titles[w] = title }

	quickWin, settingsWin, playerWin := &mygo.Window{}, &mygo.Window{}, &mygo.Window{}
	wm.mu.Lock()
	wm.quickWin, wm.settingsWin, wm.playerWin = quickWin, settingsWin, playerWin
	wm.mu.Unlock()

	a.player.channel = model.Channel{model.KeyName: "CCTV-1"}
	a.settingsCategoryID = "language"
	v := ui.NewTester(a.settingsWindowView, 900, 1300)
	v.Frame()
	if err := v.Click("English"); err != nil {
		t.Fatalf("select English: %v (texts=%q)", err, v.Texts())
	}
	v.Frame()
	v.Frame()

	if a.settings.language != "English" {
		t.Fatalf("settings.language = %q, want English", a.settings.language)
	}
	if menuRebuilds == 0 {
		t.Fatal("a language change did not rebuild the OS menu bar")
	}
	if got := titles[quickWin]; got != "Quick Play" {
		t.Fatalf("Quick Play window title = %q, want %q", got, "Quick Play")
	}
	if got := titles[settingsWin]; got != "Settings" {
		t.Fatalf("Settings window title = %q, want %q", got, "Settings")
	}
	if got, ok := titles[playerWin]; ok {
		t.Fatalf("player title %q was overwritten while a channel title was active", got)
	}

	// Without a channel override the next refresh restores the localized title.
	a.player.channel = nil
	notifyLanguageChanged(a)
	if got := titles[playerWin]; got != "kankan Player" {
		t.Fatalf("player title = %q, want the localized fallback %q", got, "kankan Player")
	}
}

// TestRound58WindowSidebarMenuToggleScopesMainOnly covers Perf #11: toggling the
// sidebar from the OS menu repaints only Main, since no other window shows the
// sidebar; with no Main window the menu item re-checks instead of hiding anything.
func TestRound58WindowSidebarMenuToggleScopesMainOnly(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.collapsed = false
	wm := &windowManager{app: a}
	scopes := make(chan windowScope, 4)
	wm.setScopeInvalidateObserver(func(scope windowScope) { scopes <- scope })

	wm.mu.Lock()
	wm.mainWin = &mygo.Window{}
	wm.mu.Unlock()

	item := &mygo.MenuItem{Type: mygo.MenuItemCheckbox, Checked: false}
	wm.toggleSidebarFromMenu(item)
	if !a.collapsed {
		t.Fatal("unchecking 显示侧边栏 did not collapse the sidebar")
	}
	select {
	case scope := <-scopes:
		if scope != winScopeMain {
			t.Fatalf("sidebar toggle invalidation scope = %#x, want main only (%#x)", scope, winScopeMain)
		}
	case <-time.After(time.Second):
		t.Fatal("sidebar toggle did not invalidate any window")
	}

	// No Main window: the item goes back to the stored state and nothing changes.
	wm.mu.Lock()
	wm.mainWin = nil
	wm.mu.Unlock()
	a.collapsed = false
	item.Checked = false
	wm.toggleSidebarFromMenu(item)
	if a.collapsed {
		t.Fatal("sidebar collapsed although no Main window was open")
	}
	if !item.Checked {
		t.Fatal("menu item was not restored to the stored expanded state")
	}
}

// Round 58 AUDIT-1 P2-10: Mini mode follows the stream aspect inside fixed
// compact limits instead of always opening a 480x270 16:9 window.
func TestRound58WindowMiniSizeForVideoAspect(t *testing.T) {
	cases := []struct {
		name  string
		w, h  int
		wantW int
		wantH int
	}{
		{"16:9 keeps the default compact window", 1920, 1080, 480, 270},
		{"4:3 widens the compact window", 1024, 768, 480, 360},
		{"portrait clamps to the compact limits", 1080, 1920, 440, 360},
		{"cinema wide clamps to the compact limits", 1920, 800, 600, 250},
		{"unknown dimensions keep the default", 0, 0, 480, 270},
		{"implausible aspect keeps the default", 4096, 1, 480, 270},
	}
	for _, tc := range cases {
		gotW, gotH := playerMiniSizeForVideoAspect(tc.w, tc.h)
		if gotW != tc.wantW || gotH != tc.wantH {
			t.Fatalf("%s: playerMiniSizeForVideoAspect(%d,%d) = %dx%d, want %dx%d",
				tc.name, tc.w, tc.h, gotW, gotH, tc.wantW, tc.wantH)
		}
	}
	// Every valid stream dimension stays inside the compact limits.
	for _, dim := range [][2]int{{640, 480}, {1280, 720}, {1920, 1080}, {3840, 2160}, {720, 576}, {1080, 1920}, {2560, 1080}} {
		gotW, gotH := playerMiniSizeForVideoAspect(dim[0], dim[1])
		if gotW < playerMiniMinWidth || gotW > playerMiniMaxWidth ||
			gotH < playerMiniMinHeight || gotH > playerMiniMaxHeight {
			t.Fatalf("mini size for %dx%d = %dx%d outside [%d..%d]x[%d..%d]",
				dim[0], dim[1], gotW, gotH,
				playerMiniMinWidth, playerMiniMaxWidth, playerMiniMinHeight, playerMiniMaxHeight)
		}
	}

	// The open-time geometry and exit fallbacks must stay in sync with what
	// openPlayerWindow uses (960x540 window, 640x360 minimum).
	if playerWindowWidth != 960 || playerWindowHeight != 540 {
		t.Fatalf("player window defaults = %dx%d, want 960x540", playerWindowWidth, playerWindowHeight)
	}
	if playerWindowMinWidth != 640 || playerWindowMinHeight != 360 {
		t.Fatalf("player window minimum = %dx%d, want 640x360", playerWindowMinWidth, playerWindowMinHeight)
	}
	if playerMiniDefaultWidth != 480 || playerMiniDefaultHeight != 270 {
		t.Fatalf("mini window default = %dx%d, want 480x270", playerMiniDefaultWidth, playerMiniDefaultHeight)
	}
}

// Round 58 AUDIT-1 P2-10: saved bounds are clamped to a connected display's
// work area, and a window saved on an unplugged display is pulled back to the
// nearest remaining one.
func TestRound58WindowClampRectToWorkAreas(t *testing.T) {
	primary := mygo.Rectangle{X: 0, Y: 0, Width: 1440, Height: 860}
	secondary := mygo.Rectangle{X: 1440, Y: 0, Width: 1920, Height: 1080}
	areas := []mygo.Rectangle{primary, secondary}

	cases := []struct {
		name string
		in   mygo.Rectangle
		want mygo.Rectangle
	}{
		{"already inside is unchanged", mygo.Rectangle{X: 100, Y: 100, Width: 960, Height: 540}, mygo.Rectangle{X: 100, Y: 100, Width: 960, Height: 540}},
		{"second display is unchanged", mygo.Rectangle{X: 1500, Y: 120, Width: 800, Height: 450}, mygo.Rectangle{X: 1500, Y: 120, Width: 800, Height: 450}},
		{"partly off the right edge moves left", mygo.Rectangle{X: 800, Y: 100, Width: 960, Height: 540}, mygo.Rectangle{X: 480, Y: 100, Width: 960, Height: 540}},
		{"mostly on the second display clamps there", mygo.Rectangle{X: 1200, Y: 100, Width: 960, Height: 540}, mygo.Rectangle{X: 1440, Y: 100, Width: 960, Height: 540}},
		{"partly off the top edge moves down", mygo.Rectangle{X: 100, Y: -100, Width: 960, Height: 540}, mygo.Rectangle{X: 100, Y: 0, Width: 960, Height: 540}},
		{"larger than the work area shrinks and pins to its origin", mygo.Rectangle{X: 100, Y: 100, Width: 2000, Height: 1500}, mygo.Rectangle{X: 0, Y: 0, Width: 1440, Height: 860}},
		{"saved on a disconnected display moves to the nearest one", mygo.Rectangle{X: 5000, Y: 200, Width: 300, Height: 200}, mygo.Rectangle{X: 3060, Y: 200, Width: 300, Height: 200}},
		{"negative off-screen bounds return to the first display", mygo.Rectangle{X: -1000, Y: -500, Width: 300, Height: 200}, mygo.Rectangle{X: 0, Y: 0, Width: 300, Height: 200}},
	}
	for _, tc := range cases {
		if got := clampRectToWorkAreas(tc.in, areas); got != tc.want {
			t.Fatalf("%s: clampRectToWorkAreas(%+v) = %+v, want %+v", tc.name, tc.in, got, tc.want)
		}
	}

	// Without any connected display the bounds pass through untouched.
	off := mygo.Rectangle{X: 5000, Y: 200, Width: 300, Height: 200}
	if got := clampRectToWorkAreas(off, nil); got != off {
		t.Fatalf("clampRectToWorkAreas with no displays = %+v, want %+v", got, off)
	}
	// A zero-sized rect has nothing to clamp.
	for _, r := range []mygo.Rectangle{{}, {X: 10, Y: 10}} {
		if got := clampRectToWorkAreas(r, areas); got != r {
			t.Fatalf("clampRectToWorkAreas(%+v) = %+v, want it unchanged", r, got)
		}
	}

	// The app helper is safe headless, where no display work area is available.
	a := &app{}
	if got := a.clampBoundsToWorkArea(off); got != off {
		t.Fatalf("app.clampBoundsToWorkArea headless = %+v, want %+v", got, off)
	}
	var nilApp *app
	if got := nilApp.clampBoundsToWorkArea(off); got != off {
		t.Fatalf("nil app.clampBoundsToWorkArea = %+v, want %+v", got, off)
	}
}

// Round 58 AUDIT-1 P1-5: closing (or quitting from) the player window while
// Mini mode is active restores the pre-mini pin state before MyGo captures the
// StateKey, so the compact bounds cannot overwrite the normal window size.
func TestRound58WindowMiniClosingRestoresBeforeStateCapture(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	wm := &windowManager{app: a}

	// No native window: identity and app state only, so no window methods run.
	a.player.miniMode = true
	a.player.pinned = true
	a.player.drawerOpen = true
	wm.mu.Lock()
	wm.playerMiniPrevPinned = false
	wm.playerMiniHasBounds = true
	wm.playerMiniSavedBounds = mygo.Rectangle{X: 40, Y: 60, Width: 960, Height: 540}
	wm.mu.Unlock()

	wm.handlePlayerWindowClosing(nil)
	if a.player.miniMode {
		t.Fatal("OnClose hook left Mini mode active, so MyGo would persist the mini bounds")
	}
	if a.player.pinned {
		t.Fatal("OnClose hook did not restore the pre-mini unpinned state")
	}
	wm.mu.Lock()
	hasBounds := wm.playerMiniHasBounds
	wm.mu.Unlock()
	if hasBounds {
		t.Fatal("OnClose hook left the saved pre-mini bounds armed")
	}

	// An OnClose from a replaced player window must not touch current state.
	a.player.miniMode = true
	a.player.pinned = true
	current := &mygo.Window{}
	wm2 := &windowManager{app: a}
	wm2.mu.Lock()
	wm2.playerWin = current
	wm2.mu.Unlock()
	wm2.handlePlayerWindowClosing(&mygo.Window{})
	if !a.player.miniMode || !a.player.pinned {
		t.Fatal("a stale player window's OnClose disturbed the current Mini state")
	}
}

// Round 58 AUDIT-1 P1-6: entering fullscreen straight from Mini mode clears
// the compact chrome and temporarily restores the pre-mini pin state, then
// gives the pre-mini bounds back when fullscreen exits. Asking for Mini again
// while that fullscreen exits must keep the original pre-mini bounds.
func TestRound58WindowFullScreenFromMiniClearsMiniChrome(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	wm := &windowManager{app: a}
	scopes := make(chan windowScope, 8)
	wm.setScopeInvalidateObserver(func(scope windowScope) { scopes <- scope })

	fakeWin := &mygo.Window{}
	preMini := mygo.Rectangle{X: 80, Y: 90, Width: 960, Height: 540}
	wm.mu.Lock()
	wm.playerWin = fakeWin
	wm.playerMiniSavedBounds = preMini
	wm.playerMiniHasBounds = true
	wm.playerMiniPrevPinned = false
	wm.pendingMiniAfterFullScreenExit = true
	wm.mu.Unlock()
	a.player.miniMode = true
	a.player.pinned = true

	wm.handlePlayerEnterFullScreen(fakeWin)
	if !a.player.fullScreen {
		t.Fatal("OnEnterFullScreen did not mark the player fullscreen")
	}
	if a.player.miniMode {
		t.Fatal("fullscreen entered from Mini mode kept the mini layout")
	}
	if a.player.pinned {
		t.Fatal("fullscreen entered from Mini mode kept the mini pin state")
	}
	wm.mu.Lock()
	restoreArmed := wm.playerFullScreenFromMini
	keptBounds := wm.playerMiniSavedBounds
	hasBounds := wm.playerMiniHasBounds
	pending := wm.pendingMiniAfterFullScreenExit
	wm.mu.Unlock()
	if !restoreArmed {
		t.Fatal("pre-mini bounds were not armed for the fullscreen exit")
	}
	if !hasBounds || keptBounds != preMini {
		t.Fatalf("pre-mini bounds lost on fullscreen enter: armed=%t bounds=%+v", hasBounds, keptBounds)
	}
	if pending {
		t.Fatal("entering fullscreen did not cancel the deferred mini transition")
	}
	select {
	case scope := <-scopes:
		if want := winScopePlayer | winScopeMain; scope != want {
			t.Fatalf("fullscreen-enter invalidation scope = %#x, want player|main (%#x)", scope, want)
		}
	case <-time.After(time.Second):
		t.Fatal("fullscreen entered from Mini mode did not repaint the player chrome")
	}

	// Leaving fullscreen consumes the armed bounds and clears the flag.
	wm.handlePlayerLeaveFullScreen(nil)
	if a.player.fullScreen {
		t.Fatal("OnLeaveFullScreen did not clear the fullscreen state")
	}
	wm.mu.Lock()
	restoreArmed = wm.playerFullScreenFromMini
	hasBounds = wm.playerMiniHasBounds
	wm.mu.Unlock()
	if restoreArmed || hasBounds {
		t.Fatalf("fullscreen exit left restore state armed: flag=%t bounds=%t", restoreArmed, hasBounds)
	}

	// Fullscreen from Mini, then Mini requested while the exit animation runs:
	// the compact frame the system restores is not a new pre-mini reference.
	wm.mu.Lock()
	wm.playerWin = fakeWin
	wm.playerMiniSavedBounds = preMini
	wm.playerMiniHasBounds = true
	wm.playerMiniPrevPinned = false
	wm.mu.Unlock()
	a.player.miniMode = true
	a.player.pinned = true
	wm.handlePlayerEnterFullScreen(fakeWin)
	wm.mu.Lock()
	wm.pendingMiniAfterFullScreenExit = true
	wm.mu.Unlock()
	wm.handlePlayerLeaveFullScreen(nil)
	if !a.player.miniMode {
		t.Fatal("deferred Mini request was not applied after fullscreen exited")
	}
	if !a.player.pinned {
		t.Fatal("re-entering Mini mode did not pin the player")
	}
	wm.mu.Lock()
	keptBounds = wm.playerMiniSavedBounds
	hasBounds = wm.playerMiniHasBounds
	restoreArmed = wm.playerFullScreenFromMini
	wm.mu.Unlock()
	if !hasBounds || keptBounds != preMini {
		t.Fatalf("leaving fullscreen overwrote the true pre-mini bounds: armed=%t bounds=%+v", hasBounds, keptBounds)
	}
	if restoreArmed {
		t.Fatal("re-entering Mini mode left the fullscreen-exit restore armed")
	}

	// Fullscreen entered normally leaves the minimised state alone on exit.
	a.player.miniMode = false
	a.player.pinned = false
	wm.handlePlayerEnterFullScreen(fakeWin)
	wm.handlePlayerLeaveFullScreen(nil)
	wm.mu.Lock()
	restoreArmed = wm.playerFullScreenFromMini
	wm.mu.Unlock()
	if restoreArmed {
		t.Fatal("normal fullscreen exit armed a mini bounds restore")
	}
}

// Round 58 AUDIT-1 P1-2: togglePlayerFullScreen must not trust the synchronous
// IsFullScreen() read after ToggleFullScreen (macOS finishes the transition
// later); fullscreen state is owned by the enter/leave callbacks.
func TestRound58WindowFullScreenStateFollowsCallbacks(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	wm := &windowManager{app: a}
	wm.setScopeInvalidateObserver(func(windowScope) {})

	fakeWin := &mygo.Window{}
	wm.mu.Lock()
	wm.playerWin = fakeWin
	wm.mu.Unlock()

	// The callbacks set and clear the flag; a synchronous platform read would
	// have reported the pre-toggle state and clobbered it.
	wm.handlePlayerEnterFullScreen(fakeWin)
	if !a.player.fullScreen {
		t.Fatal("enter-fullscreen callback did not set the fullscreen state")
	}
	wm.handlePlayerLeaveFullScreen(nil)
	if a.player.fullScreen {
		t.Fatal("leave-fullscreen callback did not clear the fullscreen state")
	}

	// Without a window the state still flips so menus keep working.
	wm.mu.Lock()
	wm.playerWin = nil
	wm.mu.Unlock()
	wm.togglePlayerFullScreen()
	if !a.player.fullScreen {
		t.Fatal("togglePlayerFullScreen without a window did not flip the state")
	}
}

// Round 58 AUDIT-7 P2-5: the persisted playback volume seeds the player state
// instead of playback always starting at full volume.
func TestRound58MainPlaybackVolumeSeedsPlayerState(t *testing.T) {
	cases := []struct {
		in   float64
		want float64
	}{
		{0.35, 0.35},
		{0, 0},
		{1, 1},
		{-2, 0},
		{9, 1},
		{math.NaN(), defaultPlaybackVolume},
		{math.Inf(1), defaultPlaybackVolume},
	}
	for _, tc := range cases {
		st := defaultPlayerState(uiSettings{playbackVolume: tc.in})
		if st.volume != tc.want {
			t.Fatalf("defaultPlayerState(playbackVolume=%v).volume = %v, want %v", tc.in, st.volume, tc.want)
		}
		p := playerUIState{}
		p.applyPreferences(uiSettings{playbackVolume: tc.in})
		if p.volume != tc.want {
			t.Fatalf("applyPreferences(playbackVolume=%v) volume = %v, want %v", tc.in, p.volume, tc.want)
		}
	}
	if def := defaultUISettings(); defaultPlayerState(def).volume != defaultPlaybackVolume {
		t.Fatalf("default settings volume = %v, want %v", defaultPlayerState(def).volume, defaultPlaybackVolume)
	}

	// A live session keeps the volume the user set: applyPreferences also runs
	// on channel switches, which must not reset it to the stored preference.
	active := playerUIState{sessionActive: true, volume: 0.75}
	active.applyPreferences(uiSettings{playbackVolume: 0.2})
	if active.volume != 0.75 {
		t.Fatalf("applyPreferences reset an active session volume to %v, want 0.75", active.volume)
	}
}

// Round 58 AUDIT-9 P2-7: app shutdown tears down split-window slots (their own
// engines and relay sessions) before the shared relay servers close.
func TestRound58MainShutdownClosesSplitRuntime(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	if _, ok := a.lookupSplitState(); ok {
		t.Fatal("test app unexpectedly started with a split runtime")
	}
	a.splitState()
	if _, ok := a.lookupSplitState(); !ok {
		t.Fatal("split runtime was not created")
	}
	a.shutdown()
	if _, ok := a.lookupSplitState(); ok {
		t.Fatal("app.shutdown left the split-window runtime alive past relay teardown")
	}
}
