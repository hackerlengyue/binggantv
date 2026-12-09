package main

import (
	"context"
	"encoding/json"
	"image"
	"image/png"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/preview"
	"binggantv/internal/store"
)

func TestDesktopOSApplyNativeAppearanceMapping(t *testing.T) {
	a := newTestAppWithStore(t)

	prevHook := nativeSetThemeSource
	t.Cleanup(func() { nativeSetThemeSource = prevHook })

	var got []mygo.ThemeSource
	nativeSetThemeSource = func(src mygo.ThemeSource) {
		got = append(got, src)
	}

	cases := []struct {
		appearance string
		want       mygo.ThemeSource
	}{
		{"浅色", mygo.ThemeLight},
		{"深色", mygo.ThemeDark},
		{"跟随系统", mygo.ThemeSystem},
		{"", mygo.ThemeSystem},
		{"unknown", mygo.ThemeSystem},
	}

	for _, tc := range cases {
		a.settings.appearance = tc.appearance
		a.applyNativeAppearance()
	}

	if len(got) != len(cases) {
		t.Fatalf("nativeSetThemeSource called %d times, want %d", len(got), len(cases))
	}
	for i, tc := range cases {
		if got[i] != tc.want {
			t.Errorf("appearance %q -> %q, want %q", tc.appearance, got[i], tc.want)
		}
	}

	// Nil app and headless app without hook must be safe no-ops.
	var nilApp *app
	nilApp.applyNativeAppearance()

	nativeSetThemeSource = nil
	a.settings.appearance = "深色"
	a.applyNativeAppearance()
}

func TestDesktopOSWindowProgressClampingAndRouting(t *testing.T) {
	a := newTestAppWithStore(t)
	wm := &windowManager{app: a}

	mainWin := &mygo.Window{}
	scanWin := &mygo.Window{}
	playerWin := &mygo.Window{}
	playerInfoWin := &mygo.Window{}
	wm.mu.Lock()
	wm.mainWin = mainWin
	wm.scanWin = scanWin
	wm.playerWin = playerWin
	wm.playerInfoWin = playerInfoWin
	wm.mu.Unlock()

	prevPlatform := appWideProgressPlatform
	appWideProgressPlatform = func() bool { return false }
	t.Cleanup(func() { appWideProgressPlatform = prevPlatform })

	prevTheme, prevDock, prevJump, prevProg := nativeSetThemeSource, nativeSetDockMenu, nativeSetJumpListTasks, windowProgressApplier
	t.Cleanup(func() {
		nativeSetThemeSource = prevTheme
		nativeSetDockMenu = prevDock
		nativeSetJumpListTasks = prevJump
		windowProgressApplier = prevProg
	})
	nativeSetThemeSource = func(mygo.ThemeSource) {}
	nativeSetDockMenu = func(*mygo.Menu) {}
	nativeSetJumpListTasks = func([]mygo.JumpListTask) {}

	type progressCall struct {
		win *mygo.Window
		pb  mygo.ProgressBar
	}
	var calls []progressCall
	windowProgressApplier = func(w *mygo.Window, pb mygo.ProgressBar) {
		calls = append(calls, progressCall{win: w, pb: pb})
	}

	// Before initDesktopOSIntegration, app.setWindowProgress is a no-op.
	a.setWindowProgress(winScopeScan, 0.5, mygo.ProgressNormal)
	if len(calls) != 0 {
		t.Fatalf("expected no progress calls before init, got %d", len(calls))
	}

	cleanup1 := wm.initDesktopOSIntegration()
	t.Cleanup(cleanup1)

	// Clamping checks.
	clampCases := []struct {
		in   float64
		want float64
	}{
		{-0.5, 0},
		{0, 0},
		{0.42, 0.42},
		{1.0, 1.0},
		{1.8, 1.0},
		{math.NaN(), 0},
		{math.Inf(-1), 0},
		{math.Inf(1), 1},
	}
	for _, tc := range clampCases {
		calls = nil
		a.setWindowProgress(winScopeScan, tc.in, mygo.ProgressNormal)
		if len(calls) != 1 || calls[0].win != scanWin {
			t.Fatalf("input %v: expected 1 call to scanWin, got %+v", tc.in, calls)
		}
		if calls[0].pb.State != mygo.ProgressNormal || calls[0].pb.Value != tc.want {
			t.Errorf("input %v: got %+v, want State=%q Value=%v", tc.in, calls[0].pb, mygo.ProgressNormal, tc.want)
		}
	}

	// Multi-window scope routing (winScopePlayer includes companion windows).
	calls = nil
	a.setWindowProgress(winScopePlayer, 0.75, mygo.ProgressPaused)
	if len(calls) != 2 {
		t.Fatalf("winScopePlayer calls = %d, want 2 (playerWin + playerInfoWin)", len(calls))
	}
	if calls[0].win != playerWin || calls[1].win != playerInfoWin {
		t.Fatalf("winScopePlayer targets = [%p, %p], want [%p, %p]", calls[0].win, calls[1].win, playerWin, playerInfoWin)
	}
	if calls[0].pb.State != mygo.ProgressPaused || calls[0].pb.Value != 0.75 {
		t.Fatalf("unexpected progress bar payload: %+v", calls[0].pb)
	}

	// Indeterminate and clear states.
	calls = nil
	a.setWindowProgress(winScopeMain, 0, mygo.ProgressIndeterminate)
	if len(calls) != 1 || calls[0].win != mainWin || calls[0].pb.State != mygo.ProgressIndeterminate || calls[0].pb.Value != 0 {
		t.Fatalf("indeterminate call mismatch: %+v", calls)
	}
	calls = nil
	a.setWindowProgress(winScopeMain, 0, mygo.ProgressNone)
	if len(calls) != 1 || calls[0].pb != (mygo.ProgressBar{}) {
		t.Fatalf("clear progress mismatch: %+v", calls)
	}

	// winScopeNone does nothing.
	calls = nil
	a.setWindowProgress(winScopeNone, 0.5, mygo.ProgressNormal)
	if len(calls) != 0 {
		t.Fatalf("winScopeNone should emit 0 calls, got %d", len(calls))
	}

	// Re-initializing registers a new token; running the old cleanup must not unregister the new handler.
	cleanup2 := wm.initDesktopOSIntegration()
	t.Cleanup(cleanup2)
	cleanup1()
	cleanup1() // idempotent

	calls = nil
	a.setWindowProgress(winScopeMain, 0.25, mygo.ProgressError)
	if len(calls) != 1 || calls[0].pb.State != mygo.ProgressError || calls[0].pb.Value != 0.25 {
		t.Fatalf("old cleanup should not remove newer registration, got %+v", calls)
	}

	// Running active cleanup unregisters cleanly and is idempotent.
	cleanup2()
	cleanup2()
	calls = nil
	a.setWindowProgress(winScopeMain, 0.9, mygo.ProgressNormal)
	if len(calls) != 0 {
		t.Fatalf("expected 0 calls after cleanup, got %d", len(calls))
	}
}

func TestDesktopOSFileDropRouting(t *testing.T) {
	dir := t.TempDir()
	playlistPath := filepath.Join(dir, "channels.m3u8")
	txtPlaylistPath := filepath.Join(dir, "backup.txt")
	videoPath := filepath.Join(dir, "movie.mkv")
	video2Path := filepath.Join(dir, "clip.MP4")
	subPath := filepath.Join(dir, "caption.srt")
	unknownPath := filepath.Join(dir, "readme.pdf")
	for _, p := range []string{playlistPath, txtPlaylistPath, videoPath, video2Path, subPath, unknownPath} {
		if err := os.WriteFile(p, []byte("test"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	prevRecent := nativeAddRecentDocument
	prevPlaylist := droppedPlaylistImporter
	prevVideo := droppedLocalVideoOpener
	prevSub := droppedSubtitleLoader
	prevMain := droppedMainWindowOpener
	t.Cleanup(func() {
		nativeAddRecentDocument = prevRecent
		droppedPlaylistImporter = prevPlaylist
		droppedLocalVideoOpener = prevVideo
		droppedSubtitleLoader = prevSub
		droppedMainWindowOpener = prevMain
	})

	type playlistCall struct {
		path   string
		winGen uint64
	}
	type videoCall struct {
		ch       model.Channel
		playlist []model.Channel
		idx      int
	}
	type subCall struct {
		path  string
		reqID uint64
	}

	var (
		recentDocs    []string
		playlistCalls []playlistCall
		videoCalls    []videoCall
		subCalls      []subCall
		mainOpened    int
	)
	reset := func() {
		recentDocs = nil
		playlistCalls = nil
		videoCalls = nil
		subCalls = nil
		mainOpened = 0
	}

	nativeAddRecentDocument = func(p string) { recentDocs = append(recentDocs, p) }
	droppedPlaylistImporter = func(_ *app, path string, winGen uint64) {
		playlistCalls = append(playlistCalls, playlistCall{path: path, winGen: winGen})
	}
	droppedLocalVideoOpener = func(a *app, ch model.Channel, playlist []model.Channel, idx int) {
		a.player.loadReqID++
		a.player.channel = ch
		videoCalls = append(videoCalls, videoCall{ch: ch, playlist: playlist, idx: idx})
	}
	droppedSubtitleLoader = func(_ *app, path string, reqID uint64) {
		subCalls = append(subCalls, subCall{path: path, reqID: reqID})
	}
	droppedMainWindowOpener = func(m *windowManager) {
		mainOpened++
		m.mu.Lock()
		m.mainWinGen++
		m.mu.Unlock()
	}

	a := newTestAppWithStore(t)
	wm := &windowManager{app: a}
	wm.bindAppHooks()
	t.Cleanup(func() {
		unregisterWindowManager(a)
		wm.closeDispatch()
	})
	wm.mu.Lock()
	wm.mainWinGen = 7
	wm.mu.Unlock()

	dispatches := make(chan func(), 4)
	wm.setDispatchRunner(func(fn func()) { dispatches <- fn })
	drainDispatch := func(label string) {
		t.Helper()
		select {
		case fn := <-dispatches:
			fn()
		case <-time.After(3 * time.Second):
			t.Fatalf("missing %s completion", label)
		}
	}
	publishRecents := func() {
		t.Helper()
		drainDispatch("recent-document")
	}

	// 1. Main window: videos are recorded immediately; playlist recents wait for import.
	reset()
	wm.handleMainWindowFileDrop(&mygo.FileDropEvent{
		Paths: []string{playlistPath, videoPath, unknownPath},
	}, 7)
	drainDispatch("main drop routing")
	if len(playlistCalls) != 1 || playlistCalls[0].path != playlistPath || playlistCalls[0].winGen != 7 {
		t.Fatalf("main drop playlistCalls = %+v, want [{%s 7}]", playlistCalls, playlistPath)
	}
	if len(videoCalls) != 1 || videoCalls[0].ch.Name() != "movie.mkv" || videoCalls[0].idx != 0 || len(videoCalls[0].playlist) != 1 {
		t.Fatalf("main drop videoCalls = %+v", videoCalls)
	}
	publishRecents()
	if !reflect.DeepEqual(recentDocs, []string{videoPath}) {
		t.Fatalf("main drop recentDocs = %v, want [%s]", recentDocs, videoPath)
	}

	// 2. Player window: video + subtitle dropped together opens video first then attaches subtitle to new loadReqID.
	reset()
	beforeReq := a.player.loadReqID
	wm.handlePlayerWindowFileDrop(&mygo.FileDropEvent{
		Paths: []string{subPath, videoPath, video2Path},
	})
	drainDispatch("player drop routing")
	if len(videoCalls) != 1 || len(videoCalls[0].playlist) != 2 || videoCalls[0].ch.Name() != "movie.mkv" {
		t.Fatalf("player drop videoCalls = %+v", videoCalls)
	}
	if len(subCalls) != 1 || subCalls[0].path != subPath || subCalls[0].reqID != beforeReq+1 {
		t.Fatalf("player drop subCalls = %+v, want path=%s reqID=%d", subCalls, subPath, beforeReq+1)
	}
	publishRecents()
	if !reflect.DeepEqual(recentDocs, []string{videoPath, video2Path}) {
		t.Fatalf("player drop recentDocs = %v", recentDocs)
	}

	// 3. Player window: playlist drop opens Main window and imports with its new generation.
	reset()
	wm.handlePlayerWindowFileDrop(&mygo.FileDropEvent{
		Paths: []string{txtPlaylistPath},
	})
	drainDispatch("player playlist drop routing")
	if mainOpened != 1 {
		t.Fatalf("player playlist drop mainOpened = %d, want 1", mainOpened)
	}
	if len(playlistCalls) != 1 || playlistCalls[0].path != txtPlaylistPath || playlistCalls[0].winGen != 8 {
		t.Fatalf("player playlist drop calls = %+v, want gen=8", playlistCalls)
	}
	if len(recentDocs) != 0 {
		t.Fatalf("pending player playlist appeared in recent documents: %v", recentDocs)
	}

	// 4. QuickPlay window: video plays + recent; playlist opens Main window and imports; subtitle ignored.
	reset()
	wm.handleQuickPlayWindowFileDrop(&mygo.FileDropEvent{
		Paths: []string{playlistPath, subPath, video2Path},
	})
	drainDispatch("quickplay drop routing")
	if len(videoCalls) != 1 || videoCalls[0].ch.Name() != "clip.MP4" {
		t.Fatalf("quickplay drop videoCalls = %+v", videoCalls)
	}
	if mainOpened != 1 {
		t.Fatalf("quickplay playlist drop mainOpened = %d, want 1", mainOpened)
	}
	if len(playlistCalls) != 1 || playlistCalls[0].path != playlistPath || playlistCalls[0].winGen != 9 {
		t.Fatalf("quickplay drop playlistCalls = %+v, want [{%s 9}]", playlistCalls, playlistPath)
	}
	if len(subCalls) != 0 {
		t.Fatalf("quickplay drop should ignore subtitle files, got subs=%v", subCalls)
	}
	publishRecents()
	if !reflect.DeepEqual(recentDocs, []string{video2Path}) {
		t.Fatalf("quickplay drop recentDocs = %v", recentDocs)
	}

	// 5. Unsupported-only file drops emit a localized error notice across all three windows.
	for _, tc := range []struct {
		name  string
		scope windowScope
		drop  func(paths []string)
		paths []string
	}{
		{
			name:  "main-unsupported",
			scope: winScopeMain,
			drop:  func(paths []string) { wm.handleMainWindowFileDrop(&mygo.FileDropEvent{Paths: paths}, 9) },
			paths: []string{unknownPath},
		},
		{
			name:  "main-subtitle-only",
			scope: winScopeMain,
			drop:  func(paths []string) { wm.handleMainWindowFileDrop(&mygo.FileDropEvent{Paths: paths}, 9) },
			paths: []string{subPath},
		},
		{
			name:  "player-unsupported",
			scope: winScopePlayer,
			drop:  func(paths []string) { wm.handlePlayerWindowFileDrop(&mygo.FileDropEvent{Paths: paths}) },
			paths: []string{unknownPath},
		},
		{
			name:  "quickplay-unsupported",
			scope: winScopeQuick,
			drop:  func(paths []string) { wm.handleQuickPlayWindowFileDrop(&mygo.FileDropEvent{Paths: paths}) },
			paths: []string{unknownPath},
		},
		{
			name:  "quickplay-subtitle-only",
			scope: winScopeQuick,
			drop:  func(paths []string) { wm.handleQuickPlayWindowFileDrop(&mygo.FileDropEvent{Paths: paths}) },
			paths: []string{subPath},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reset()
			a.scopedNotices = nil
			tc.drop(tc.paths)
			drainDispatch(tc.name + " routing")
			drainDispatch(tc.name + " notice")
			if len(videoCalls) != 0 || len(playlistCalls) != 0 || len(subCalls) != 0 || mainOpened != 0 {
				t.Fatalf("%s: unexpected actions videos=%v playlists=%v subs=%v mainOpened=%d", tc.name, videoCalls, playlistCalls, subCalls, mainOpened)
			}
			if len(a.scopedNotices) != 1 {
				t.Fatalf("%s: scopedNotices = %+v, want 1 warning notice", tc.name, a.scopedNotices)
			}
			got := a.scopedNotices[0]
			wantMsg := unsupportedDropNotice(a.settings.language, tc.scope)
			if got.scope != tc.scope || got.toast.Type != "error" || got.toast.Title != wantMsg {
				t.Fatalf("%s: notice = %+v, want scope=%v type=error title=%q", tc.name, got, tc.scope, wantMsg)
			}
		})
	}
}

func TestDesktopOSDockMenuAndJumpListLocalization(t *testing.T) {
	a := newTestAppWithStore(t)
	wm := &windowManager{app: a}
	wm.bindAppHooks()
	t.Cleanup(func() {
		unregisterWindowManager(a)
		wm.closeDispatch()
	})

	prevDock, prevJump, prevAbout := nativeSetDockMenu, nativeSetJumpListTasks, nativeShowAboutPanel
	t.Cleanup(func() {
		nativeSetDockMenu = prevDock
		nativeSetJumpListTasks = prevJump
		nativeShowAboutPanel = prevAbout
	})

	var (
		gotDock  *mygo.Menu
		gotTasks []mygo.JumpListTask
		gotAbout *mygo.AboutPanelOptions
	)
	nativeSetDockMenu = func(m *mygo.Menu) { gotDock = m }
	nativeSetJumpListTasks = func(tasks []mygo.JumpListTask) { gotTasks = tasks }
	nativeShowAboutPanel = func(opts mygo.AboutPanelOptions) {
		cp := opts
		gotAbout = &cp
	}

	// Simplified Chinese.
	a.settings.language = "简体中文"
	wm.setupDockMenu()
	wm.setupJumpList()

	if gotDock == nil {
		t.Fatal("setupDockMenu did not pass a menu")
	}
	items := gotDock.Items()
	if len(items) != 6 {
		t.Fatalf("dock menu item count = %d, want 6", len(items))
	}
	wantZhLabels := []string{"主窗口", "快速播放", "网页嗅探浏览器", "多画面分屏", "", "设置…"}
	for i, want := range wantZhLabels {
		if i == 4 {
			if items[i].Type != mygo.MenuItemSeparator {
				t.Errorf("dock item[%d].Type = %q, want separator", i, items[i].Type)
			}
			continue
		}
		if items[i].Label != want {
			t.Errorf("zh dock item[%d].Label = %q, want %q", i, items[i].Label, want)
		}
	}

	if len(gotTasks) != 4 {
		t.Fatalf("jump list task count = %d, want 4", len(gotTasks))
	}
	wantZhTasks := []string{"快速播放", "网页嗅探浏览器", "多画面分屏", "设置"}
	for i, want := range wantZhTasks {
		if gotTasks[i].Title != want || gotTasks[i].Description != want || len(gotTasks[i].Args) == 0 {
			t.Errorf("zh jump list task[%d] = %+v, want title %q with args", i, gotTasks[i], want)
		}
	}

	// Switching language to English and calling setupMenu refreshes Dock menu & JumpList too.
	gotDock = nil
	gotTasks = nil
	a.settings.language = "English"
	wm.setupMenu()

	if gotDock == nil {
		t.Fatal("setupMenu did not refresh Dock menu when live")
	}
	enItems := gotDock.Items()
	if enItems[1].Label != "Quick Play" || enItems[2].Label != "Web Stream Sniffer" ||
		enItems[3].Label != "Multi-view Split Screen" || enItems[5].Label != "Settings…" {
		t.Errorf("English dock labels = [%q, %q, %q, %q]",
			enItems[1].Label, enItems[2].Label, enItems[3].Label, enItems[5].Label)
	}
	if len(gotTasks) != 4 || gotTasks[0].Title != "Quick Play" ||
		gotTasks[1].Title != "Web Stream Sniffer" || gotTasks[2].Title != "Multi-view Split Screen" ||
		gotTasks[3].Title != "Settings" || gotTasks[3].Description != "Settings" ||
		!reflect.DeepEqual(gotTasks[3].Args, []string{"--settings"}) {
		t.Errorf("English jump list tasks = %+v", gotTasks)
	}

	// About panel options follow the active language (English -> Cookie TV, Chinese -> 饼干TV).
	wm.showAboutPanel()
	if gotAbout == nil || gotAbout.ApplicationName != "Cookie TV" || gotAbout.ApplicationVersion != desktopAppVersion || gotAbout.Copyright == "" {
		t.Fatalf("unexpected English about panel options: %+v", gotAbout)
	}
	a.settings.language = "简体中文"
	wm.showAboutPanel()
	if gotAbout == nil || gotAbout.ApplicationName != "饼干TV" || gotAbout.ApplicationVersion != desktopAppVersion || gotAbout.Copyright == "" {
		t.Fatalf("unexpected Chinese about panel options: %+v", gotAbout)
	}
}

func TestDesktopOSInitCleanupAndEventHandlers(t *testing.T) {
	a := newTestAppWithStore(t)
	wm := &windowManager{app: a}
	wm.setDispatchRunner(func(fn func()) { fn() })

	prevTheme, prevDock, prevJump, prevMenu := nativeSetThemeSource, nativeSetDockMenu, nativeSetJumpListTasks, rebuildOSMenuBar
	t.Cleanup(func() {
		nativeSetThemeSource = prevTheme
		nativeSetDockMenu = prevDock
		nativeSetJumpListTasks = prevJump
		rebuildOSMenuBar = prevMenu
	})

	var (
		themeCount int
		dockCount  int
		jumpCount  int
		menuCount  int
	)
	nativeSetThemeSource = func(mygo.ThemeSource) { themeCount++ }
	nativeSetDockMenu = func(*mygo.Menu) { dockCount++ }
	nativeSetJumpListTasks = func([]mygo.JumpListTask) { jumpCount++ }
	rebuildOSMenuBar = func(*windowManager) { menuCount++ }
	revSig := a.ensureRevisionSignal()

	cleanup := wm.initDesktopOSIntegration()
	if mygo.App.Version() != desktopAppVersion {
		t.Fatalf("App.Version() = %q, want %q", mygo.App.Version(), desktopAppVersion)
	}
	if themeCount != 1 || dockCount != 1 || jumpCount != 1 {
		t.Fatalf("init counts: theme=%d dock=%d jump=%d, want 1 each", themeCount, dockCount, jumpCount)
	}

	// Theme update publishes appearance revision to all mounted windows.
	beforeAppearanceRev := revSig.Peek()[0]
	wm.handleNativeThemeUpdated()
	if afterAppearanceRev := revSig.Peek()[0]; afterAppearanceRev != beforeAppearanceRev+1 {
		t.Fatalf("theme updated appearance rev = %d, want %d", afterAppearanceRev, beforeAppearanceRev+1)
	}

	// Locale change refreshes chrome only when language is 跟随系统.
	prevRuntimeLocale := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prevRuntimeLocale) })
	a.settings.language = "English"
	menuCount = 0
	wm.handleNativeLocaleChanged("ja-JP")
	if menuCount != 0 {
		t.Fatalf("explicit language should ignore OS locale change, got %d rebuilds", menuCount)
	}
	a.settings.language = i18n.FollowSystem
	wm.handleNativeLocaleChanged("ja-JP")
	if menuCount != 1 {
		t.Fatalf("follow-system language should refresh chrome on OS locale change, got %d rebuilds", menuCount)
	}
	if got := i18n.ResolveLanguage(i18n.FollowSystem); got != i18n.LangJa {
		t.Fatalf("ResolveLanguage(FollowSystem) after ja-JP locale event = %q, want %q", got, i18n.LangJa)
	}

	// Memory warning trims thumbnail & logo caches safely and invalidates Main | Player.
	bm := ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 2, 2)))
	a.thumbBitmaps["k1"] = bm
	a.logoBitmaps["l1"] = bm
	a.remoteLogoMu.Lock()
	a.remoteLogoBitmaps = map[string]*ui.Bitmap{"r1": bm}
	a.remoteLogoLastUsed = map[string]uint64{"r1": 1}
	a.remoteLogoInFlight = map[string]bool{"r2": true}
	a.remoteLogoAccessSeq = 1
	prevRemoteEpoch := a.remoteLogoEpoch
	a.remoteLogoMu.Unlock()
	prevThumbGen := a.thumbBitmapGen

	beforeMemRevs := revSig.Peek()
	wm.handleNativeMemoryWarning()
	if len(a.thumbBitmaps) != 0 || a.thumbBitmapGen <= prevThumbGen {
		t.Fatalf("memory warning did not clear thumbBitmaps: len=%d gen=%d->%d", len(a.thumbBitmaps), prevThumbGen, a.thumbBitmapGen)
	}
	if len(a.logoBitmaps) != 0 {
		t.Fatalf("memory warning did not clear logoBitmaps: len=%d", len(a.logoBitmaps))
	}
	a.remoteLogoMu.Lock()
	remLen := len(a.remoteLogoBitmaps)
	remInFlight := len(a.remoteLogoInFlight)
	remEpoch := a.remoteLogoEpoch
	a.remoteLogoMu.Unlock()
	if remLen != 0 || remInFlight != 0 || remEpoch <= prevRemoteEpoch {
		t.Fatalf("memory warning did not clear remote logo cache: len=%d inFlight=%d epoch=%d->%d",
			remLen, remInFlight, prevRemoteEpoch, remEpoch)
	}
	afterMemRevs := revSig.Peek()
	if afterMemRevs[0] <= beforeMemRevs[0] || afterMemRevs[2] <= beforeMemRevs[2] || afterMemRevs[3] <= beforeMemRevs[3] {
		t.Fatalf("memory warning did not publish appearance/catalog/cards revisions: before=%v after=%v", beforeMemRevs, afterMemRevs)
	}

	// Cleanup is idempotent, and nil manager returns a safe no-op cleanup.
	cleanup()
	cleanup()
	var nilWM *windowManager
	nilCleanup := nilWM.initDesktopOSIntegration()
	nilCleanup()
	nilCleanup()
}

func TestDesktopOSRecordRecentDocumentValidation(t *testing.T) {
	prevRecent := nativeAddRecentDocument
	t.Cleanup(func() { nativeAddRecentDocument = prevRecent })

	var recorded []string
	nativeAddRecentDocument = func(p string) {
		recorded = append(recorded, p)
	}

	dir := t.TempDir()
	file := filepath.Join(dir, "sample.m3u")
	if err := os.WriteFile(file, []byte("#EXTM3U\n"), 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	recordRecentDocument("")
	recordRecentDocument("   ")
	recordRecentDocument(filepath.Join(dir, "missing.m3u"))
	recordRecentDocument(dir) // directories are rejected
	recordRecentDocument(file)

	if len(recorded) != 1 || recorded[0] != file {
		t.Fatalf("recorded = %v, want [%s]", recorded, file)
	}
}

func TestWave3DesktopProgressSurvivesAnotherTaskEnding(t *testing.T) {
	mainWin, scanWin := &mygo.Window{}, &mygo.Window{}
	wm := &windowManager{mainWin: mainWin, scanWin: scanWin}
	oldApplier, oldPlatform := windowProgressApplier, appWideProgressPlatform
	t.Cleanup(func() { windowProgressApplier, appWideProgressPlatform = oldApplier, oldPlatform })
	appWideProgressPlatform = func() bool { return true }
	var last mygo.ProgressBar
	windowProgressApplier = func(_ *mygo.Window, bar mygo.ProgressBar) { last = bar }
	wm.setWindowProgress(winScopeScan, 0.25, mygo.ProgressNormal)
	wm.setWindowProgress(winScopeMain, 0, mygo.ProgressIndeterminate)
	wm.setWindowProgress(winScopeMain, 0, mygo.ProgressNone)
	if last != (mygo.ProgressBar{State: mygo.ProgressNormal, Value: 0.25}) {
		t.Fatalf("clearing refresh discarded scan progress: %+v", last)
	}
	wm.setWindowProgress(winScopeScan, 0, mygo.ProgressNone)
	if last.State != mygo.ProgressNone {
		t.Fatalf("final task ending left progress on: %+v", last)
	}
}

func TestWave3ExternalDropDoesNotAttachSubtitleToOldPlayer(t *testing.T) {
	a := newApp()
	a.settings.defaultPlayer = "IINA"
	a.player.loadReqID = 7
	wm := &windowManager{app: a}
	oldVideo, oldSub := droppedLocalVideoOpener, droppedSubtitleLoader
	t.Cleanup(func() { droppedLocalVideoOpener, droppedSubtitleLoader = oldVideo, oldSub })
	opened := 0
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, _ []model.Channel, _ int) { opened++ }
	droppedSubtitleLoader = func(_ *app, _ string, req uint64) { t.Errorf("attached subtitle to old request %d", req) }
	wm.handlePlayerWindowFileDrop(&mygo.FileDropEvent{Paths: []string{"B.mp4", "B.srt"}})
	if opened != 1 {
		t.Fatalf("external video handoffs = %d, want 1", opened)
	}
}

func TestWave3LaunchMultipleVideosAsPlaylist(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"B.mp4", "A.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := newApp()
	oldVideo := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = oldVideo })
	opens := 0
	droppedLocalVideoOpener = func(_ *app, ch model.Channel, playlist []model.Channel, index int) {
		opens++
		if index != 0 || ch.Name() != "B.mp4" || len(playlist) != 2 || playlist[1].Name() != "A.mp4" {
			t.Errorf("launch playlist: ch=%v list=%v index=%d", ch, playlist, index)
		}
	}
	if got := a.handleDesktopLaunchArgs([]string{"B.mp4", "A.mp4"}, dir, nil); len(got) != 2 || opens != 1 {
		t.Fatalf("recognized=%v handoffs=%d", got, opens)
	}
}

func TestWave3SuccessfulLocalPlaylistRecentAndReuse(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	jobs := make(chan func(), 16)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	dir := t.TempDir()
	valid, invalid := filepath.Join(dir, "Accepted.m3u"), filepath.Join(dir, "Rejected.m3u")
	if err := os.WriteFile(valid, []byte("#EXTM3U\n#EXTINF:-1,Local\nhttps://example.test/live.m3u8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invalid, []byte("not a channel list"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRecent := nativeAddRecentDocument
	t.Cleanup(func() { nativeAddRecentDocument = oldRecent })
	var recent []string
	nativeAddRecentDocument = func(path string) { recent = append(recent, path) }
	openMain := func() *mygo.Window { return nil }

	a.openDesktopFile(invalid, openMain)
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return len(a.localPlaylistImports) == 0 })
	if len(recent) != 0 || len(a.configs) != 0 {
		t.Fatalf("rejected playlist published: recent=%v configs=%v", recent, a.configs)
	}
	a.openDesktopFile(valid, openMain)
	a.openDesktopFile(valid, openMain) // The first parse has not published, so reuse its pending import.
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return len(recent) == 1 })
	if len(a.configs) != 1 || filepath.Base(recent[0]) != "Accepted.m3u" {
		t.Fatalf("successful playlist import: recent=%v configs=%v", recent, a.configs)
	}
	id := a.configs[0].ID
	a.reloadFromStore()
	a.openDesktopFile(valid, openMain)
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return len(recent) == 2 })
	if len(a.configs) != 1 || a.activeConfigID != id {
		t.Fatalf("reopen did not apply same config: configs=%v selected=%q", a.configs, a.activeConfigID)
	}
}

func TestWave3DockToolsReturnFocusToBlockingMainModal(t *testing.T) {
	a := newApp()
	a.guideModalOpen = true
	refocuses := 0
	a.setWindowHooks(windowHooks{focusMain: func() { refocuses++ }})
	wm := &windowManager{app: a}
	menu := wm.buildDockMenu()
	for _, key := range []string{"dock-browser", "dock-split"} {
		item := menu.ItemByID(key)
		if item == nil || item.Click == nil {
			t.Fatalf("missing Dock action %s", key)
		}
		item.Click(item, nil)
	}
	if refocuses != 2 || wm.browserWin != nil || wm.splitWin != nil {
		t.Fatalf("Dock menu did not route both blocked actions to Main: refocuses=%d", refocuses)
	}
}

func TestWave3NativeOpenFileBatchKeepsPlaylist(t *testing.T) {
	a := newApp()
	oldVideo := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = oldVideo })
	var current []model.Channel
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, playlist []model.Channel, _ int) { current = playlist }
	var jobs []func()
	open := a.desktopOpenFileHandler(nil, func(fn func()) { jobs = append(jobs, fn) })
	open("B.mp4")
	open("A.mp4")
	if len(jobs) != 1 || len(current) != 0 || !a.launchIntentHandled.Load() {
		t.Fatal("native file events did not form one pending batch")
	}
	jobs[0]()
	if len(current) != 2 || current[0].Name() != "B.mp4" || current[1].Name() != "A.mp4" {
		t.Fatalf("native open-file playlist: %v", current)
	}
}

func TestMemoryPressureEvictsDecodedLogosWithoutRescanning(t *testing.T) {
	dir := t.TempDir()
	writeLogo := func(name string) {
		t.Helper()
		f, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		encodeErr := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 2, 2)))
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
	}
	a := newApp()
	a.logoResolver = preview.NewLogoResolver(dir)
	a.trimDesktopMemoryCaches()
	if a.logoResolver.IsIndexed() {
		t.Fatal("memory pressure indexed an unused resolver")
	}

	writeLogo("News")
	if _, ok := a.logoResolver.ResolveImage("News", false); !ok {
		t.Fatal("could not decode the logo fixture")
	}
	_, indexedPath, cached := a.logoResolver.GetCachedImage("News", false)
	if indexedPath == "" || !cached {
		t.Fatal("decoded fixture was not cached")
	}
	writeLogo("Sports")
	a.trimDesktopMemoryCaches()
	if _, path, cached := a.logoResolver.GetCachedImage("News", false); path != indexedPath || cached {
		t.Fatalf("after trim, path = %q, decoded cache hit = %v", path, cached)
	}
	if count, indexed := a.logoResolver.CachedCount(); !indexed || count != 1 {
		t.Fatalf("index after trim = (%d, %v), want original single entry", count, indexed)
	}
	if _, ok := a.logoResolver.ResolveImage("News", false); !ok {
		t.Fatal("could not resolve the original logo after eviction")
	}
}

func TestNonPlayOpenURLClaimsLaunchWithoutSupersedingMedia(t *testing.T) {
	a := &app{}
	a.playbackIntentGen.Store(3)
	c := newDesktopLaunchCoordinator(a, nil, nil)
	c.onOpenURL("binggantv://blank?title=Guide")
	if !a.launchIntentHandled.Load() || a.playbackIntentGen.Load() != 3 || len(c.pending) != 1 {
		t.Fatalf("launch handled=%v playback generation=%d queued=%d", a.launchIntentHandled.Load(), a.playbackIntentGen.Load(), len(c.pending))
	}
}

func TestDesktopAppVersionMatchesManifest(t *testing.T) {
	raw, err := os.ReadFile("mygo.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if desktopAppVersion != manifest.Version {
		t.Fatalf("desktop version %q differs from manifest %q", desktopAppVersion, manifest.Version)
	}
}

func TestQuickPlayQueuedPlaylistDropSkippedAfterReplaceRestore(t *testing.T) {
	dir := t.TempDir()
	playlistPath := filepath.Join(dir, "queued.m3u")
	if err := os.WriteFile(playlistPath, []byte("#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://example.com/live.m3u8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := newApp()
	a.storeEpoch.Store(1)
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	oldImporter := droppedPlaylistImporter
	oldOpener := droppedMainWindowOpener
	t.Cleanup(func() {
		droppedPlaylistImporter = oldImporter
		droppedMainWindowOpener = oldOpener
	})
	imported := 0
	openedMain := 0
	droppedPlaylistImporter = func(_ *app, _ string, _ uint64) { imported++ }
	droppedMainWindowOpener = func(_ *windowManager) { openedMain++ }

	wm := &windowManager{app: a}
	wm.handleQuickPlayWindowFileDrop(&mygo.FileDropEvent{Paths: []string{playlistPath}})

	// Wait for the background metadata filter to enqueue the UI apply callback.
	var queued func()
	select {
	case queued = <-jobs:
	case <-time.After(3 * time.Second):
		t.Fatal("queued Quick Play drop callback was not dispatched")
	}

	// Complete a replace backup restore before the queued drop callback runs.
	a.storeEpoch.Add(1)

	queued()
	if imported != 0 || openedMain != 0 {
		t.Fatalf("queued drop after replace restore modified restored DB: imported=%d openedMain=%d", imported, openedMain)
	}
}

func TestQuickPlayQueuedPlaylistDropDoesNotCommitAfterReplaceRestoreDuringOpenMain(t *testing.T) {
	dir := t.TempDir()
	playlistPath := filepath.Join(dir, "stale-drop.m3u")
	if err := os.WriteFile(playlistPath, []byte("#EXTM3U\n#EXTINF:-1,StaleDroppedChannel\nhttp://example.com/stale.m3u8\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build a configs-only backup containing solely "restored-cfg".
	backupSrc := newTestAppWithStore(t)
	if err := backupSrc.saveAndActivateConfig(&model.Config{
		ID:    "restored-cfg",
		Title: "Restored Only Config",
		Type:  model.ConfigTypeBlank,
	}, true); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(dir, "replace-configs.json")
	if err := backupSrc.exportBackupToPath(backupPath); err != nil {
		t.Fatal(err)
	}

	a := newTestAppWithStore(t)
	if err := a.saveAndActivateConfig(&model.Config{
		ID:    "pre-restore-cfg",
		Title: "Pre Restore Config",
		Type:  model.ConfigTypeBlank,
	}, true); err != nil {
		t.Fatal(err)
	}
	jobs := make(chan func(), 32)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

	oldImporter := droppedPlaylistImporter
	oldOpener := droppedMainWindowOpener
	t.Cleanup(func() {
		droppedPlaylistImporter = oldImporter
		droppedMainWindowOpener = oldOpener
	})
	// Use the real SQLite playlist importer (not a stub) so importDroppedFileForEpochAsync runs end-to-end.
	droppedPlaylistImporter = nil
	openedMain := 0
	droppedMainWindowOpener = func(_ *windowManager) {
		openedMain++
		// Simulate a configs-only Replace restore committing and clearing storeRestorePending
		// while the Quick Play drop handler is opening the Main window.
		a.backupBusy = true
		a.importBackupFromPathAsync(a.store, backupPath, store.BackupRestoreReplace, a.settings.language, store.BackupSelection{Configs: true})
		deadline := time.After(5 * time.Second)
		for a.backupBusy || a.storeRestorePending.Load() {
			select {
			case fn := <-jobs:
				fn()
			case <-deadline:
				t.Fatal("timed out waiting for configs-only replace restore during openMainWindow")
			}
		}
	}

	epochBefore := a.storeEpoch.Load()
	wm := &windowManager{app: a}
	wm.handleQuickPlayWindowFileDrop(&mygo.FileDropEvent{Paths: []string{playlistPath}})

	// Wait for the off-thread file metadata filter to queue apply() at epochBefore.
	var applyDrop func()
	select {
	case applyDrop = <-jobs:
	case <-time.After(3 * time.Second):
		t.Fatal("queued Quick Play drop callback was not dispatched")
	}
	applyDrop()

	// Drain any remaining asynchronous callbacks to confirm no stale import writes afterward.
	drainTimer := time.NewTimer(80 * time.Millisecond)
	defer drainTimer.Stop()
drainLoop:
	for {
		select {
		case fn := <-jobs:
			fn()
		case <-drainTimer.C:
			break drainLoop
		}
	}

	if openedMain != 1 {
		t.Fatalf("openedMain = %d, want 1", openedMain)
	}
	if a.storeEpoch.Load() == epochBefore {
		t.Fatalf("expected replace restore to advance storeEpoch from %d", epochBefore)
	}
	cfgs, err := a.store.ListConfigs()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgs) != 1 || cfgs[0].ID != "restored-cfg" {
		t.Fatalf("stale Quick Play dropped playlist leaked into restored SQLite DB: configs=%+v", cfgs)
	}
	if len(a.configs) != 1 || a.configs[0].ID != "restored-cfg" {
		t.Fatalf("stale Quick Play dropped playlist leaked into in-memory configs: configs=%+v", a.configs)
	}
	if len(a.localPlaylistImports) != 0 {
		t.Fatalf("expected pending localPlaylistImports map to stay empty, got %+v", a.localPlaylistImports)
	}

	// Direct importDroppedFileForEpochAsync guard: even if called directly with the pre-restore
	// snap.storeEpoch after storeRestorePending cleared, AND if a second replace restore commits
	// while a fresh importDroppedFileForEpochAsync parse is in flight, SQLite stays clean.
	a.importDroppedFileForEpochAsync(playlistPath, 0, epochBefore)
	if len(a.localPlaylistImports) != 0 {
		t.Fatalf("stale-epoch importDroppedFileForEpochAsync should reject at entry, got %+v", a.localPlaylistImports)
	}

	curEpoch := a.storeEpoch.Load()
	a.importDroppedFileForEpochAsync(playlistPath, 0, curEpoch)
	var finishParse func()
	select {
	case finishParse = <-jobs:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight importDroppedFileForEpochAsync did not enqueue completion")
	}
	// Advance restore epoch before the parsed playlist attempts to commit to SQLite.
	a.storeEpoch.Add(1)
	finishParse()
	if len(a.localPlaylistImports) != 0 {
		t.Fatalf("expected localPlaylistImports cleaned up on epoch mismatch, got %+v", a.localPlaylistImports)
	}
	cfgs, err = a.store.ListConfigs()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgs) != 1 || cfgs[0].ID != "restored-cfg" {
		t.Fatalf("in-flight playlist import committed across restore epoch: configs=%+v", cfgs)
	}
}

func TestQuickPlayRejectedNetworkShareDropDoesNotCancelPendingVideo(t *testing.T) {
	a := newApp()
	a.playbackIntentGen.Store(7)
	launchCancelled := false
	a.launchFileCancel = func() { launchCancelled = true }
	oldVideo := droppedLocalVideoOpener
	oldImporter := droppedPlaylistImporter
	t.Cleanup(func() {
		droppedLocalVideoOpener = oldVideo
		droppedPlaylistImporter = oldImporter
	})
	var openedVideos []model.Channel
	droppedLocalVideoOpener = func(_ *app, ch model.Channel, _ []model.Channel, _ int) {
		openedVideos = append(openedVideos, ch)
	}
	imported := 0
	droppedPlaylistImporter = func(_ *app, _ string, _ uint64) { imported++ }

	// Pending video metadata snapshot captured before the rejected drop arrives.
	pendingSnap := dropPlaybackSnapshot{
		intentGen:  a.playbackIntentGen.Load(),
		loadReqID:  a.player.loadReqID,
		storeEpoch: a.storeEpoch.Load(),
	}

	wm := &windowManager{app: a}
	wm.handleQuickPlayWindowFileDrop(&mygo.FileDropEvent{Paths: []string{`\\server\share\list.m3u`}})

	if a.playbackIntentGen.Load() != pendingSnap.intentGen {
		t.Fatalf("rejected UNC drop advanced playbackIntentGen: got %d, want %d", a.playbackIntentGen.Load(), pendingSnap.intentGen)
	}
	if launchCancelled {
		t.Fatal("rejected UNC drop cancelled pending launchFileCancel")
	}
	if !a.isVideoDropFresh(pendingSnap) {
		t.Fatal("rejected UNC drop invalidated pending video playback snapshot")
	}
	if imported != 0 || len(openedVideos) != 0 {
		t.Fatalf("rejected UNC drop unexpectedly routed: imported=%d videos=%d", imported, len(openedVideos))
	}
}

// ============================================================================
// R8: Restored Property Tests for Windows Drive-Relative Paths, Drop-Import
// Restore Epochs, and UNC / Network-Share Drop Isolation
// ============================================================================

func TestPropWindowsDriveRelativePath(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xd417e7e1, 0x31415926))

	letters := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	relSegs := []string{"clip.mp4", "movie.mkv", "list.m3u", "sub", "dir_1", "a b", "..", "."}
	urlSchemes := []string{"http", "https", "file", "rtsp", "rtmp", "binggantv", "aptv"}

	for trial := range 320 {
		drvChar := letters[rng.IntN(len(letters))]
		upperDrv := strings.ToUpper(string(drvChar)) + ":"
		otherChar := letters[(strings.IndexByte(letters, drvChar)+1)%26]
		otherUpperDrv := strings.ToUpper(string(otherChar)) + ":"

		nSeg := rng.IntN(4)
		parts := make([]string, nSeg)
		for i := range nSeg {
			parts[i] = relSegs[rng.IntN(len(relSegs))]
		}
		sep := `\`
		if rng.IntN(2) == 0 {
			sep = "/"
		}
		rel := strings.Join(parts, sep)
		driveRel := string(drvChar) + ":" + rel

		// 1. isWindowsDriveRelativePath MUST accept X: and X:rel (e.g. C:foo.m3u).
		if !isWindowsDriveRelativePath(driveRel) {
			t.Fatalf("trial %d: isWindowsDriveRelativePath(%q) = false, want true", trial, driveRel)
		}

		// 2. Rejects X:\abs, X:/abs, \rooted (\bar.mp4), \\unc, //unc, \\?\UNC\..., POSIX /abs, URLs, invalid drive prefixes.
		rejects := []string{
			string(drvChar) + `:\` + rel,
			string(drvChar) + ":/" + rel,
			`\` + rel,
			`\bar.mp4`,
			`\\server\share\` + rel,
			"//server/share/" + rel,
			`\\?\UNC\server\share\` + rel,
			"/" + rel,
			rel,
			"",
			"1:" + rel,
			":" + rel,
			urlSchemes[rng.IntN(len(urlSchemes))] + "://example.test/" + rel,
			"file:///" + upperDrv + "/" + rel,
		}
		for _, rej := range rejects {
			if isWindowsDriveRelativePath(rej) {
				t.Fatalf("trial %d: isWindowsDriveRelativePath(%q) = true, want false", trial, rej)
			}
			if got, ok := resolveWindowsDriveRelativePath(rej, upperDrv+`\work`, nil); ok || got != "" {
				t.Fatalf("trial %d: resolveWindowsDriveRelativePath(%q) = (%q, %v), want (\"\", false)", trial, rej, got, ok)
			}
		}

		// Root-relative \bar.mp4 is not drive-relative and not Windows-absolute; UNC paths are rejected by drop filter.
		if isWindowsAbsPath(`\bar.mp4`) {
			t.Fatalf("trial %d: isWindowsAbsPath(`\\bar.mp4`) = true, want false", trial)
		}
		for _, unc := range []string{`\\srv\share\` + rel, "//srv/share/" + rel, `\\?\UNC\srv\share\` + rel} {
			if !isRejectedDropPath(unc) {
				t.Fatalf("trial %d: isRejectedDropPath(%q) = false, want true", trial, unc)
			}
		}

		// 3. Resolution invariants:
		//    (a) Same-drive workingDir wins over lookupDriveDir.
		sameWD := strings.ToLower(upperDrv) + `\Users\Media\Base`
		lookupCalled := false
		resSame, ok := resolveWindowsDriveRelativePath(driveRel, sameWD, func(d string) string {
			lookupCalled = true
			return d + `\ShouldNotUse`
		})
		if !ok {
			t.Fatalf("trial %d: resolve(%q, sameWD) returned ok=false", trial, driveRel)
		}
		if lookupCalled {
			t.Fatalf("trial %d: lookupDriveDir was called despite same-drive workingDir %q", trial, sameWD)
		}
		if !isWindowsAbsPath(resSame) {
			t.Fatalf("trial %d: resolved path %q is not Windows absolute", trial, resSame)
		}
		if !strings.EqualFold(windowsVolumeName(resSame), upperDrv) {
			t.Fatalf("trial %d: resolved volume %q != %q", trial, windowsVolumeName(resSame), upperDrv)
		}
		if isWindowsDriveRelativePath(resSame) {
			t.Fatalf("trial %d: resolved path %q is still drive-relative", trial, resSame)
		}
		if again, ok2 := resolveWindowsDriveRelativePath(resSame, sameWD, nil); ok2 || again != "" {
			t.Fatalf("trial %d: re-resolving %q returned (%q, %v), want (\"\", false)", trial, resSame, again, ok2)
		}

		//    (b) Different-drive workingDir delegates to lookupDriveDir(upperDrv).
		diffWD := otherUpperDrv + `\Other`
		gotLookupDrive := ""
		resLookup, ok := resolveWindowsDriveRelativePath(driveRel, diffWD, func(d string) string {
			gotLookupDrive = d
			return d + `\PerDriveDir`
		})
		if !ok || gotLookupDrive != upperDrv || !isWindowsAbsPath(resLookup) {
			t.Fatalf("trial %d: lookup resolution failed: ok=%v drive=%q res=%q", trial, ok, gotLookupDrive, resLookup)
		}
		if !strings.EqualFold(windowsVolumeName(resLookup), upperDrv) {
			t.Fatalf("trial %d: lookup resolved volume %q != %q", trial, windowsVolumeName(resLookup), upperDrv)
		}

		//    (c) Mismatched-drive or empty lookup falls back to DRIVE:\ root.
		resFallback, ok := resolveWindowsDriveRelativePath(driveRel, diffWD, func(d string) string {
			if trial%2 == 0 {
				return ""
			}
			return otherUpperDrv + `\WrongDrive`
		})
		if !ok || !isWindowsAbsPath(resFallback) || !strings.HasPrefix(strings.ToUpper(resFallback), upperDrv+`\`) {
			t.Fatalf("trial %d: fallback resolution failed: ok=%v res=%q", trial, ok, resFallback)
		}
	}
}

func TestProp_DropImportEpochsAndNetworkShareRejection(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xde0be90c, 0x9e3779b9))

	dir := t.TempDir()
	playlistFiles := []string{
		filepath.Join(dir, "live1.m3u"),
		filepath.Join(dir, "live2.m3u8"),
		filepath.Join(dir, "live3.txt"),
	}
	videoFiles := []string{
		filepath.Join(dir, "clip1.mp4"),
		filepath.Join(dir, "clip2.mkv"),
		filepath.Join(dir, "clip3.mov"),
	}
	for _, p := range append(append([]string(nil), playlistFiles...), videoFiles...) {
		if err := os.WriteFile(p, []byte("#EXTM3U\n"), 0o600); err != nil {
			t.Fatalf("seed file %s: %v", p, err)
		}
	}
	uncPaths := []string{
		`\\srv\share\list.m3u`,
		`\\fileserver\media\movie.mp4`,
		`//nas/iptv/channels.m3u8`,
		`//nas/videos/clip.mkv`,
		`\\?\UNC\srv\share\list.m3u`,
		`\\?\UNC\srv\share\clip.mp4`,
		"   ",
	}

	// 1. Property check on filterDroppedFiles: UNC / network share paths NEVER survive filtering,
	//    while valid local files in mixed drops are preserved intact.
	for trial := range 150 {
		var mixed []string
		wantValid := 0
		nUNC := 1 + rng.IntN(3)
		for range nUNC {
			mixed = append(mixed, uncPaths[rng.IntN(len(uncPaths))])
		}
		if rng.IntN(2) == 0 {
			mixed = append(mixed, videoFiles[rng.IntN(len(videoFiles))])
			wantValid++
		}
		if rng.IntN(2) == 0 {
			mixed = append(mixed, playlistFiles[rng.IntN(len(playlistFiles))])
			wantValid++
		}
		rng.Shuffle(len(mixed), func(i, j int) { mixed[i], mixed[j] = mixed[j], mixed[i] })

		got := filterDroppedFiles(context.Background(), mixed, os.Stat)
		if len(got) != wantValid {
			t.Fatalf("trial %d: filterDroppedFiles(%v) returned %d files (%+v), want %d", trial, mixed, len(got), got, wantValid)
		}
		for _, f := range got {
			if isRejectedDropPath(f.path) {
				t.Fatalf("trial %d: rejected UNC path %q slipped past filterDroppedFiles", trial, f.path)
			}
		}
	}

	// 2. Randomized stateful drop-queue + restore-epoch PBT across Main / Player / QuickPlay scopes.
	oldImporter := droppedPlaylistImporter
	oldVideo := droppedLocalVideoOpener
	oldMain := droppedMainWindowOpener
	t.Cleanup(func() {
		droppedPlaylistImporter = oldImporter
		droppedLocalVideoOpener = oldVideo
		droppedMainWindowOpener = oldMain
	})

	freshUNCChecks := 0
	for trial := range 80 {
		a := newApp()
		a.storeEpoch.Store(1)
		a.playbackIntentGen.Store(1)

		type queuedJob struct {
			scope windowScope
			epoch uint64
			kind  string // "playlist", "video", "unc"
			fn    func()
		}
		jobsCh := make(chan func(), 64)
		a.dispatchFn = func(fn func()) { jobsCh <- fn }
		a.dispatchUIFn = func(changes uiChange, fn func()) {
			if changes == changeNotices {
				fn()
				return
			}
			jobsCh <- fn
		}

		var importedPaths []string
		var openedVideos []string
		droppedPlaylistImporter = func(_ *app, p string, _ uint64) {
			importedPaths = append(importedPaths, p)
		}
		droppedLocalVideoOpener = func(_ *app, ch model.Channel, _ []model.Channel, _ int) {
			openedVideos = append(openedVideos, ch.URL())
		}
		droppedMainWindowOpener = func(*windowManager) {}

		wm := &windowManager{app: a}
		var pending []queuedJob
		scopes := []windowScope{winScopeMain, winScopePlayer, winScopeQuick}

		// Track an active pending valid video drop on Player scope to prove UNC drops on ANY
		// unrelated scope NEVER cancel it or bump playbackIntentGen / launchFileCancel.
		var trackedVideoSnap *dropPlaybackSnapshot
		trackedVideoAlive := false
		launchCancelled := false
		a.launchFileCancel = func() { launchCancelled = true }

		dispatchDrop := func(scope windowScope, paths []string) {
			switch scope {
			case winScopeMain:
				wm.handleMainWindowFileDrop(&mygo.FileDropEvent{Paths: paths}, 1)
			case winScopePlayer:
				wm.handlePlayerWindowFileDrop(&mygo.FileDropEvent{Paths: paths})
			case winScopeQuick:
				wm.handleQuickPlayWindowFileDrop(&mygo.FileDropEvent{Paths: paths})
			}
		}

		collectJobs := func(scope windowScope, epoch uint64, kind string) {
			select {
			case fn := <-jobsCh:
				pending = append(pending, queuedJob{scope: scope, epoch: epoch, kind: kind, fn: fn})
			case <-time.After(2 * time.Second):
				t.Fatalf("trial %d: timed out waiting for queued %s drop callback on scope %v", trial, kind, scope)
			}
		}

		for step := range 20 {
			switch rng.IntN(6) {
			case 0: // Enqueue pre-restore playlist drop on a random scope.
				sc := scopes[rng.IntN(len(scopes))]
				ep := a.storeEpoch.Load()
				p := playlistFiles[rng.IntN(len(playlistFiles))]
				dispatchDrop(sc, []string{p})
				collectJobs(sc, ep, "playlist")

			case 1: // Arm a pending valid video drop on Player scope and track its freshness snapshot.
				ep := a.storeEpoch.Load()
				v := videoFiles[rng.IntN(len(videoFiles))]
				dispatchDrop(winScopePlayer, []string{v})
				snap := dropPlaybackSnapshot{
					intentGen:  a.playbackIntentGen.Load(),
					loadReqID:  a.player.loadReqID,
					storeEpoch: ep,
				}
				trackedVideoSnap = &snap
				trackedVideoAlive = true
				launchCancelled = false
				a.launchFileCancel = func() { launchCancelled = true }
				collectJobs(winScopePlayer, ep, "video")

			case 2, 3: // Drop pure UNC / network-share paths on Main or QuickPlay (unrelated scope to pending Player video).
				sc := winScopeQuick
				if rng.IntN(2) == 0 {
					sc = winScopeMain
				}
				beforeIntent := a.playbackIntentGen.Load()
				beforeLaunchCancelled := launchCancelled
				wasFreshBefore := trackedVideoAlive && trackedVideoSnap != nil && a.isVideoDropFresh(*trackedVideoSnap)
				unc := uncPaths[rng.IntN(len(uncPaths)-1)] // non-empty UNC so withDroppedFiles runs
				dispatchDrop(sc, []string{unc})
				if a.playbackIntentGen.Load() != beforeIntent {
					t.Fatalf("trial %d step %d: UNC drop %q advanced playbackIntentGen (%d -> %d)",
						trial, step, unc, beforeIntent, a.playbackIntentGen.Load())
				}
				if launchCancelled != beforeLaunchCancelled {
					t.Fatalf("trial %d step %d: UNC drop %q cancelled unrelated launchFileCancel", trial, step, unc)
				}
				if wasFreshBefore {
					freshUNCChecks++
					if !a.isVideoDropFresh(*trackedVideoSnap) {
						t.Fatalf("trial %d step %d: UNC drop %q invalidated pending valid video drop snapshot", trial, step, unc)
					}
				}
				collectJobs(sc, a.storeEpoch.Load(), "unc")

			case 4: // Begin or complete a Replace backup restore (advancing storeEpoch!).
				if !a.storeRestorePending.Load() {
					a.storeRestorePending.Store(true)
				} else {
					a.storeEpoch.Add(1)
					a.storeRestorePending.Store(false)
				}

			case 5: // Deliver one pending drop callback in random order and assert invariants!
				if len(pending) == 0 {
					continue
				}
				idx := rng.IntN(len(pending))
				job := pending[idx]
				pending = append(pending[:idx], pending[idx+1:]...)

				importedBefore := len(importedPaths)
				curEpoch := a.storeEpoch.Load()
				restorePending := a.storeRestorePending.Load()

				job.fn()

				// Invariant: pre-restore or restore-pending playlist drops MUST NEVER commit!
				if job.kind == "playlist" && (restorePending || job.epoch != curEpoch) {
					if len(importedPaths) != importedBefore {
						t.Fatalf("trial %d step %d: stale playlist drop (jobEpoch=%d curEpoch=%d restorePending=%t) committed!",
							trial, step, job.epoch, curEpoch, restorePending)
					}
				}
				if job.kind == "video" && job.scope == winScopePlayer {
					trackedVideoAlive = false
				}
			}
		}

		// Finish any active restore and advance epoch; then flush ALL remaining pre-restore playlist
		// callbacks and prove ZERO of them commit after Replace restore!
		a.storeEpoch.Add(1)
		a.storeRestorePending.Store(false)
		importedBeforeFlush := len(importedPaths)
		for _, job := range pending {
			job.fn()
		}
		if len(importedPaths) != importedBeforeFlush {
			t.Fatalf("trial %d: %d pre-restore queued playlist drop(s) committed after Replace restore epoch bump!",
				trial, len(importedPaths)-importedBeforeFlush)
		}

		// A fresh post-restore playlist drop at the current epoch MUST still commit normally.
		freshEpoch := a.storeEpoch.Load()
		wm.handleMainWindowFileDrop(&mygo.FileDropEvent{Paths: []string{playlistFiles[0]}}, 1)
		select {
		case fn := <-jobsCh:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatalf("trial %d: post-restore playlist drop callback not dispatched", trial)
		}
		if len(importedPaths) != importedBeforeFlush+1 {
			t.Fatalf("trial %d: post-restore playlist drop at current epoch %d failed to commit (got %d imports, want %d)",
				trial, freshEpoch, len(importedPaths), importedBeforeFlush+1)
		}
	}
	if freshUNCChecks < 20 {
		t.Fatalf("expected >= 20 UNC drops tested while a valid video drop was fresh, got %d", freshUNCChecks)
	}

	// 3. Live SQLite store verification: pre-restore importDroppedFileForEpochAsync cannot write across Replace restore.
	a := newTestAppWithStore(t)
	jobs := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { jobs <- fn }
	m3uPath := filepath.Join(dir, "live_replace_check.m3u")
	if err := os.WriteFile(m3uPath, []byte("#EXTM3U\n#EXTINF:-1,Stale Ch\nhttps://example.test/stale.m3u8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	preEpoch := a.storeEpoch.Load()
	a.importDroppedFileForEpochAsync(m3uPath, 0, preEpoch)
	var commitFn func()
	select {
	case commitFn = <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async playlist parse")
	}
	a.storeEpoch.Add(1) // Simulate Replace restore committing before parse callback runs.
	commitFn()
	cfgs, err := a.store.ListConfigs()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgs) != 0 {
		t.Fatalf("pre-restore dropped playlist committed into SQLite after epoch bump: %+v", cfgs)
	}
}
