package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/player"
	"binggantv/internal/source"
	"binggantv/internal/subtitle"
)

func TestDesktopAutomaticReconnectKeepsSplitAudio(t *testing.T) {
	for _, event := range []string{"wake", "network"} {
		t.Run(event, func(t *testing.T) {
			a, system := newDesktopMediaPowerTestApp(t)
			openDesktopMediaPowerTestChannel(a, true)
			ch := model.Channel{model.KeyName: "Split", model.KeyURL: "https://example.test/split.m3u8"}
			s := a.splitState()
			t.Cleanup(a.closeSplitRuntime)
			tile := newFakeNativePlayerSurface("split")
			s.slots[0] = splitSlot{channel: &ch, nativeSurf: tile}
			a.player.loading = true
			a.muteMainPlayerForSplit()
			if !s.mutedMainPlayerBySplit || !a.player.muted || splitNativeFakeMuted(tile) {
				t.Fatal("split did not acquire audio before the interruption")
			}
			reqID := a.player.loadReqID
			switch event {
			case "wake":
				system.suspend()
				system.resume()
				system.resumeTimer()
			case "network":
				system.network(mygo.NetworkStatus{})
				a.enterTerminalPlaybackFailure("offline")
				system.network(mygo.NetworkStatus{Online: true})
			}
			if reqID == a.player.loadReqID || !a.player.playing || !a.player.muted || !s.mutedMainPlayerBySplit || s.globalMuted || splitNativeFakeMuted(tile) {
				t.Fatalf("after %s, main load %d -> %d, playing=%v muted=%v, split owns mute=%v muted=%v", event, reqID, a.player.loadReqID, a.player.playing, a.player.muted, s.mutedMainPlayerBySplit, s.globalMuted)
			}
			a.setPlayerPlaying(true)
			if a.player.muted || !s.globalMuted {
				t.Fatal("explicit Play did not take audio back")
			}
		})
	}
}

func TestSidecarSelectionRejectsLateResults(t *testing.T) {
	a := &app{}
	queued := make(chan func(), 1)
	a.dispatchFn = func(fn func()) { queued <- fn }
	drop := func(name string) func() {
		t.Helper()
		path := filepath.Join(t.TempDir(), name+".srt")
		if err := os.WriteFile(path, []byte("1\n00:00:01,000 --> 00:00:02,000\n"+name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		loadDroppedSubtitle(a, path, a.player.loadReqID)
		select {
		case apply := <-queued:
			return apply
		case <-time.After(3 * time.Second):
			t.Fatal("sidecar reader did not publish")
			return nil
		}
	}
	first, second := drop("first"), drop("second")
	second()
	first()
	if cues := a.player.subCues; len(cues) != 1 || cues[0].Text != "second" {
		t.Errorf("out-of-order reads selected %v, want second", cues)
	}
	pending := drop("pending")
	a.player.subtitleMode = 0
	a.stopPlayerSubtitles()
	pending()
	if a.player.subtitleMode != 0 || len(a.player.subCues) != 0 {
		t.Errorf("old import re-enabled subtitles: mode=%d cues=%v", a.player.subtitleMode, a.player.subCues)
	}
	pending = drop("before ASR")
	a.player.isLocalFile = true
	a.player.subtitleMode = 2
	a.startCurrentLiveSubtitleSession(0)
	pending()
	if len(a.player.subCues) != 0 {
		t.Errorf("late sidecar displaced paused speech recognition: %v", a.player.subCues)
	}
}

func TestBrowserCommittedPageClearsPreviousFindCount(t *testing.T) {
	a := &app{}
	st := a.browserState()
	t.Cleanup(a.closeBrowserRuntime)
	tab := st.activeTab()
	background := a.browserNewTab(st)
	a.browserActivateTab(st, tab.id)
	tab.url = "https://example.test/old"
	st.findOpen, st.findQuery = true, "example"
	st.findActive, st.findMatches, st.findSearched = 2, 4, true
	if !a.applyBrowserNavigation(st, background, nil, background.viewGen, background.stopGen, "https://example.test/background") || !st.findSearched {
		t.Fatal("background navigation disturbed the active tab's search")
	}
	if !a.applyBrowserNavigation(st, tab, nil, tab.viewGen, tab.stopGen, "https://example.test/new") {
		t.Fatal("current page did not commit")
	}
	if st.findActive != 0 || st.findMatches != 0 || st.findSearched || !st.findOpen || st.findQuery != "example" {
		t.Fatalf("after link navigation: active=%d matches=%d searched=%v open=%v query=%q", st.findActive, st.findMatches, st.findSearched, st.findOpen, st.findQuery)
	}
}

func TestSettingsEnableEmbeddedSubtitlesOnRelay(t *testing.T) {
	a := &app{settings: defaultUISettings(), settingsCategoryID: "video"}
	a.settings.language = "简体中文"
	a.settings.defaultAspect = "16:9"
	a.settings.subtitleSelection = "关闭"
	a.player.sessionActive = true
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Index: 3}}}
	view := ui.NewTester(a.settingsWindowView, 1000, 960)
	view.Frame()
	if err := view.Click("关闭"); err != nil {
		t.Fatal(err)
	}
	if err := view.Click("自动"); err != nil {
		t.Fatal(err)
	}
	if a.player.subtitleMode != 1 {
		t.Fatal("selecting Auto in Settings did not enable embedded subtitles")
	}
}

func TestQuickPlayRoutingEditClearsCompletedPlaylist(t *testing.T) {
	a := &app{quickPlayURL: "https://example.test/stream", quickPlayUA: "Previous agent"}
	a.settings.language = "English"
	a.setQuickLinkProbe(modalLinkProbe{kind: source.SniffOutcomePlaylist, url: a.quickPlayURL})
	view := ui.NewTester(a.quickPlayWindowView, 850, 900)
	view.Frame()
	if err := view.Click("User-Agent"); err != nil {
		t.Fatalf("%v; controls=%v", err, view.Texts())
	}
	view.Type(" edited")
	if a.quickPlayUA == "Previous agent" || a.quickLinkProbeView().kind == source.SniffOutcomePlaylist {
		t.Fatalf("User-Agent=%q, previous playlist verdict=%v", a.quickPlayUA, a.quickLinkProbeView().kind)
	}
}

func round70TestApp(t *testing.T, surf player.BackendSnapshot) (*app, *fakeNativePlayerSurface, uint64) {
	t.Helper()
	a := &app{settings: uiSettings{language: "简体中文"}}
	fake := newFakeNativePlayerSurface("round70-fake")
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = surf
	a.player.loadReqID = 7
	a.player.sessionActive = true
	t.Cleanup(a.clearPlayerExtra)
	return a, fake, a.player.loadReqID
}

func TestNativeAudioMenuUsesUILanguage(t *testing.T) {
	a, _, _ := round70TestApp(t, player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{Language: "eng", Name: "eng", Codec: "aac"}, {}, {Language: "fra", Name: "Director commentary"},
	}})
	a.settings.language = "English"
	for i, want := range []string{"English · AAC", "Audio 2", "Director commentary · French"} {
		if got := a.playerAudioTrackLabel(nil, i, "Audio"); got != want {
			t.Errorf("track %d = %q, want %q", i, got, want)
		}
	}
}

func TestCaptionTranslationFollowsTimedCue(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[[["Correct","Right"]],null,"en"]`)
	}))
	t.Cleanup(server.Close)
	for _, reorder := range []bool{false, true} {
		name := "repeat"
		if reorder {
			name = "late embedded cue"
		}
		t.Run(name, func(t *testing.T) {
			a := &app{}
			a.player.subtitleMode = 3
			a.subTranslator = subtitle.NewTranslator(subtitle.TranslatorConfig{
				Provider: subtitle.ProviderGoogle, EndpointOverride: server.URL, DisableSystemProxy: true,
			})
			updates := make(chan func(), 2)
			a.dispatchFn = func(fn func()) { updates <- fn }
			readUpdate := func() func() {
				t.Helper()
				select {
				case fn := <-updates:
					return fn
				case <-time.After(2 * time.Second):
					t.Fatal("the active cue did not receive a translation")
					return nil
				}
			}
			early := subtitle.Cue{Start: 0, End: time.Second, Text: "Right"}
			late := subtitle.Cue{Start: time.Second, End: 2 * time.Second, Text: "Right"}
			pos := late.Start
			a.player.subCues = []subtitle.Cue{late}
			if !reorder {
				a.player.subCues = []subtitle.Cue{early, late}
			}
			view := ui.NewTester(func(c *ui.Context) {
				a.renderPlayerSubtitleOverlay(c, pos, false)
			}, 840, 560)
			apply := readUpdate()
			if reorder {
				a.applyEmbeddedCueBatch(a.player.loadReqID, a.player.subGen, []subtitle.Cue{early})
			}
			apply()
			if a.player.subCues[1].Translated != "Correct" || a.player.subCues[0].Translated != "" {
				t.Fatalf("translation assigned to the wrong occurrence: %v", a.player.subCues)
			}
			pos = early.Start
			view.Frame()
			readUpdate()()
			if a.player.subCues[0].Translated != "Correct" {
				t.Fatal("repeat stayed untranslated")
			}
		})
	}
}

func TestNetworkRefreshIgnoresSupersededDetection(t *testing.T) {
	a := &app{}
	updates := make(chan func(), 2)
	a.dispatchFn = func(fn func()) { updates <- fn }
	refresh := func() func() {
		t.Helper()
		a.refreshNetworkStatusAsync()
		select {
		case apply := <-updates:
			return apply
		case <-time.After(3 * time.Second):
			t.Fatal("network detector did not publish")
			return nil
		}
	}
	first := refresh()
	second := refresh()
	first()
	if a.netStatus != netx.StatusChecking {
		t.Errorf("older network result replaced the current check: %q", a.netStatus)
	}
	second()
	if a.netStatus == netx.StatusChecking || a.netStatus == "" {
		t.Errorf("current network check was discarded: %q", a.netStatus)
	}
}

func TestNativeAudioHandoverHonorsExplicitOrdinal(t *testing.T) {
	t.Run("rapid selections", func(t *testing.T) {
		initial := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{{ID: 11, Selected: true}, {ID: 12}}}
		a, surf, _ := round70TestApp(t, initial)
		a.selectPlayerAudioTrack(1)
		a.selectPlayerAudioTrack(0)
		if got := audioTracksTestSnapshot(surf).audioTrack; got != 11 {
			t.Errorf("last selection sent track %d, want 11", got)
		}
	})
	for _, tc := range []struct {
		name    string
		idx     int
		delayed bool
	}{{"first track", 0, false}, {"late list", 1, true}} {
		t.Run(tc.name, func(t *testing.T) {
			initial := player.BackendSnapshot{State: "playing", ActiveEngine: "ksplayer", AudioTracks: []player.BackendTrack{{ID: 11}, {ID: 12}}}
			a, surf, req := round70TestApp(t, initial)
			a.player.audioTrackExplicit = true
			a.player.audioTrackIdx = tc.idx
			next := player.BackendSnapshot{State: "ready", ActiveEngine: "avplayer", DurationSec: 3600}
			if tc.delayed {
				a.applyNativeSnapshot(surf, req, next)
			}
			next.AudioTracks = []player.BackendTrack{{ID: 41}, {ID: 53}}
			next.AudioTracks[1-tc.idx].Selected = true
			a.applyNativeSnapshot(surf, req, next)
			if got := audioTracksTestSnapshot(surf).audioTrack; got != next.AudioTracks[tc.idx].ID {
				t.Fatalf("engine received track %d, want replacement engine ID %d for explicit ordinal %d", got, next.AudioTracks[tc.idx].ID, tc.idx)
			}
		})
	}
}

func TestNativePiPTransportControlsFiniteCaptionCapture(t *testing.T) {
	playing := player.BackendSnapshot{State: "playing", PositionSec: 12, DurationSec: 120, PiPActive: true}
	a, surf, req := round70TestApp(t, playing)
	a.player.channel = model.Channel{model.KeyURL: "https://example.test/video.mp4"}
	a.player.playing = true
	a.player.subtitleMode = 2
	a.settings.asrModelName = "未选择"
	a.dispatchFn = func(fn func()) { fn() }
	old := subtitle.NewLiveASRSession(subtitle.LiveASRConfig{}, nil)
	a.player.subSession = old
	a.player.subSessionFinite = true
	cancelled := false
	a.player.subASRCancel = func() { cancelled = true }
	paused := playing
	paused.State = "paused"
	a.applyNativeSnapshot(surf, req, paused)
	if !cancelled || a.player.subSession != nil || a.player.playing {
		t.Errorf("PiP Pause left capture attached=%v cancelled=%v playing=%v", a.player.subSession != nil, cancelled, a.player.playing)
	}
	a.applyNativeSnapshot(surf, req, playing)
	if !a.player.playing || a.player.subSession == nil || a.player.subSession == old || !a.player.subSessionFinite {
		t.Errorf("PiP Play did not create a new finite caption session: playing=%v fresh=%v", a.player.playing, a.player.subSession != nil && a.player.subSession != old)
	}
}

type fakeMiniModeWindow struct {
	bounds           mygo.Rectangle
	fullScreen       bool
	maximized        bool
	unmaximizeClears bool
	restoreClears    bool
	unmaximizeCalls  int
	restoreCalls     int
	setBoundsCalls   int
	setSizeCalls     int
	alwaysOnTop      bool
}

func (f *fakeMiniModeWindow) Bounds() mygo.Rectangle     { return f.bounds }
func (f *fakeMiniModeWindow) IsFullScreen() bool         { return f.fullScreen }
func (f *fakeMiniModeWindow) IsMaximized() bool          { return f.maximized }
func (f *fakeMiniModeWindow) SetMinimumSize(int, int)    {}
func (f *fakeMiniModeWindow) SetBounds(r mygo.Rectangle) { f.bounds = r; f.setBoundsCalls++ }
func (f *fakeMiniModeWindow) SetSize(w, h int) {
	f.bounds.Width, f.bounds.Height = w, h
	f.setSizeCalls++
}
func (f *fakeMiniModeWindow) SetAlwaysOnTop(v bool) { f.alwaysOnTop = v }
func (f *fakeMiniModeWindow) Invalidate()           {}
func (f *fakeMiniModeWindow) Maximize()             { f.maximized = true }
func (f *fakeMiniModeWindow) Unmaximize() {
	f.unmaximizeCalls++
	if f.unmaximizeClears {
		f.maximized = false
	}
}
func (f *fakeMiniModeWindow) Restore() {
	f.restoreCalls++
	if f.restoreClears {
		f.maximized = false
	}
}

func TestMiniUnmaximizeFallbackAbortsWhenStillMaximized(t *testing.T) {
	t.Run("remains maximized on GTK-like Restore", func(t *testing.T) {
		a := newApp()
		win := &mygo.Window{}
		fake := &fakeMiniModeWindow{
			bounds:    mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1080},
			maximized: true,
		}
		wm := &windowManager{
			app:                        a,
			playerWin:                  win,
			playerMiniWindowOverride:   fake,
			pendingMiniAfterUnmaximize: true,
		}
		wm.handlePlayerMiniUnmaximizeTimeout(win)
		if a.player.miniMode {
			t.Fatal("entered Mini mode while window was still maximized")
		}
		if fake.alwaysOnTop || fake.setBoundsCalls != 0 || fake.setSizeCalls != 0 {
			t.Fatalf("mutated maximized window geometry/pin state: alwaysOnTop=%v setBounds=%d setSize=%d",
				fake.alwaysOnTop, fake.setBoundsCalls, fake.setSizeCalls)
		}
		if wm.pendingMiniAfterUnmaximize {
			t.Fatal("pendingMiniAfterUnmaximize remained wedged after fallback abort")
		}
	})

	t.Run("enters Mini once Restore clears maximized state", func(t *testing.T) {
		a := newApp()
		win := &mygo.Window{}
		fake := &fakeMiniModeWindow{
			bounds:        mygo.Rectangle{X: 100, Y: 100, Width: 1280, Height: 720},
			maximized:     true,
			restoreClears: true,
		}
		wm := &windowManager{
			app:                        a,
			playerWin:                  win,
			playerMiniWindowOverride:   fake,
			pendingMiniAfterUnmaximize: true,
		}
		wm.handlePlayerMiniUnmaximizeTimeout(win)
		if !a.player.miniMode || !fake.alwaysOnTop {
			t.Fatalf("did not complete Mini mode after unmaximize succeeded: mini=%v alwaysOnTop=%v",
				a.player.miniMode, fake.alwaysOnTop)
		}
	})
}

func TestClosingFromMiniPreservesNativePixelBounds(t *testing.T) {
	normalRect := mygo.Rectangle{X: 100, Y: 120, Width: 1280, Height: 720}
	preMiniState := mygo.WindowState{
		X: 100, Y: 120, Width: 1280, Height: 720,
		PixelX: 150, PixelY: 180, PixelWidth: 1920, PixelHeight: 1080,
	}

	// Case 1: Closing while minimized leaves MyGo reporting compact Mini bounds;
	// override preserves the pre-Mini native pixel bounds recorded before Mini.
	wm := &windowManager{
		app:                      newApp(),
		playerLastNormalState:    preMiniState,
		playerLastNormalStateSet: true,
	}
	wm.recordPlayerWindowStateOverride(normalRect, false)
	compactMini := mygo.WindowState{
		X: 100, Y: 120, Width: 480, Height: 270,
		PixelX: 150, PixelY: 180, PixelWidth: 720, PixelHeight: 405,
	}
	got := mergePlayerWindowStateOverride(compactMini, true, wm.playerStateOverride, wm.playerStateOverrideClamped, wm.playerStateOverrideHasClamped)
	if got.Width != 1280 || got.Height != 720 || got.PixelX != 150 || got.PixelY != 180 || got.PixelWidth != 1920 || got.PixelHeight != 1080 {
		t.Fatalf("compact close discarded pre-Mini pixel bounds: %+v", got)
	}

	// Case 2: Closing from Mini after exitPlayerMiniMode lets MyGo capture fresh
	// mixed-DPI native pixel bounds for the restored normal window; merge keeps them.
	wmFresh := &windowManager{app: newApp()}
	wmFresh.recordPlayerWindowStateOverride(normalRect, true)
	freshNormal := mygo.WindowState{
		X: 100, Y: 120, Width: 1280, Height: 720,
		PixelX: 200, PixelY: 240, PixelWidth: 2560, PixelHeight: 1440,
	}
	gotFresh := mergePlayerWindowStateOverride(freshNormal, true, wmFresh.playerStateOverride, wmFresh.playerStateOverrideClamped, wmFresh.playerStateOverrideHasClamped)
	if gotFresh.PixelX != 200 || gotFresh.PixelY != 240 || gotFresh.PixelWidth != 2560 || gotFresh.PixelHeight != 1440 || !gotFresh.Maximized {
		t.Fatalf("fresh normal capture lost pixel bounds or maximized flag: %+v", gotFresh)
	}
}

func TestMiniUnmaximizeTimerInvalidatedOnTransitionsAndShutdown(t *testing.T) {
	oldDelay := playerMiniUnmaximizeFallbackDelay
	playerMiniUnmaximizeFallbackDelay = 20 * time.Millisecond
	t.Cleanup(func() { playerMiniUnmaximizeFallbackDelay = oldDelay })

	newWM := func() (*windowManager, *mygo.Window, *fakeMiniModeWindow) {
		a := newApp()
		win := &mygo.Window{}
		fake := &fakeMiniModeWindow{
			bounds:        mygo.Rectangle{X: 100, Y: 100, Width: 1280, Height: 720},
			maximized:     true,
			restoreClears: true,
		}
		wm := &windowManager{
			app:                        a,
			playerWin:                  win,
			playerMiniWindowOverride:   fake,
			pendingMiniAfterUnmaximize: true,
		}
		wm.setDispatchRunner(func(fn func()) { fn() })
		t.Cleanup(wm.closeDispatch)
		return wm, win, fake
	}

	// 1. Every transition cancels and invalidates the armed fallback timer.
	transitions := []struct {
		name string
		run  func(wm *windowManager, win *mygo.Window)
	}{
		{"maximize", func(wm *windowManager, win *mygo.Window) { wm.handlePlayerMaximize(win) }},
		{"enterFullScreen", func(wm *windowManager, win *mygo.Window) { wm.handlePlayerEnterFullScreen(win) }},
		{"toggleFullScreen", func(wm *windowManager, _ *mygo.Window) { wm.togglePlayerFullScreen() }},
		{"windowClosed", func(wm *windowManager, win *mygo.Window) { wm.handlePlayerWindowClosed(win) }},
		{"shutdown", func(wm *windowManager, _ *mygo.Window) { wm.closeDispatch() }},
	}
	for _, tc := range transitions {
		t.Run(tc.name, func(t *testing.T) {
			wm, win, _ := newWM()
			wm.armPlayerMiniUnmaximizeFallback(win)
			wm.mu.Lock()
			genBefore := wm.playerMiniUnmaximizeTimerGen
			armed := wm.playerMiniUnmaximizeTimer != nil
			wm.mu.Unlock()
			if !armed {
				t.Fatal("timer was not armed")
			}
			tc.run(wm, win)
			wm.mu.Lock()
			genAfter := wm.playerMiniUnmaximizeTimerGen
			timerAfter := wm.playerMiniUnmaximizeTimer
			pendingAfter := wm.pendingMiniAfterUnmaximize
			wm.mu.Unlock()
			if timerAfter != nil || pendingAfter || genAfter == genBefore {
				t.Fatalf("%s did not invalidate timer: timer=%v pending=%v gen=%d->%d",
					tc.name, timerAfter != nil, pendingAfter, genBefore, genAfter)
			}
		})
	}

	// 2. Stale timer generation callback must not touch a newer pending transition.
	wm, win, _ := newWM()
	wm.armPlayerMiniUnmaximizeFallback(win)
	wm.mu.Lock()
	staleGen := wm.playerMiniUnmaximizeTimerGen
	wm.mu.Unlock()
	wm.armPlayerMiniUnmaximizeFallback(win) // re-arms with a newer generation
	wm.handlePlayerMiniUnmaximizeTimeoutGen(win, staleGen)
	wm.mu.Lock()
	stillPending := wm.pendingMiniAfterUnmaximize
	stillHasTimer := wm.playerMiniUnmaximizeTimer != nil
	wm.stopPlayerMiniUnmaximizeTimerLocked()
	wm.mu.Unlock()
	if !stillPending || !stillHasTimer || wm.app.player.miniMode {
		t.Fatalf("stale generation mutated newer timer state: pending=%v timer=%v mini=%v",
			stillPending, stillHasTimer, wm.app.player.miniMode)
	}

	// 3. Shutdown-aware dispatch queue drops timer callbacks after closeDispatch.
	wmShut, winShut, fakeShut := newWM()
	var ran atomic.Int32
	wmShut.setDispatchRunner(func(fn func()) {
		ran.Add(1)
		fn()
	})
	wmShut.armPlayerMiniUnmaximizeFallback(winShut)
	wmShut.closeDispatch()
	time.Sleep(40 * time.Millisecond)
	if ran.Load() != 0 || wmShut.app.player.miniMode || fakeShut.alwaysOnTop {
		t.Fatalf("timer fired past shutdown dispatch close: ran=%d mini=%v alwaysOnTop=%v",
			ran.Load(), wmShut.app.player.miniMode, fakeShut.alwaysOnTop)
	}
}

func TestQuickPlaySniffSurvivesPlayerReload(t *testing.T) {
	for _, newerIntent := range []bool{false, true} {
		name := "automatic reload"
		if newerIntent {
			name = "new playback intent"
		}
		t.Run(name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			probeStarted := make(chan struct{}, 1)
			releaseProbe := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case probeStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseProbe:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nsegment.ts\n")
			}))
			defer srv.Close()
			queued := make(chan func(), 16)
			a.dispatchFn = func(fn func()) { queued <- fn }
			a.quickPlayURL = srv.URL + "/watch"
			a.settings.useSystemHTTPProxy = false
			a.sniffQuickPlayURLAsync(a.quickPlayURL)
			select {
			case <-probeStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("Quick Play did not start the link probe")
			}
			a.player.loadReqID++ // An internal reconnect replaces the load only.
			if newerIntent {
				a.noteLaunchIntent()
			}
			close(releaseProbe)
			drainDispatchUntil(t, queued, 3*time.Second, func() bool {
				return !a.quickLinkProbeSnapshot().checking
			})
			played := a.player.channel != nil && a.player.channel.URL() == a.quickPlayURL
			if played == newerIntent || a.quickPlayError != "" {
				t.Fatalf("played=%v after newer intent=%v, error=%q", played, newerIntent, a.quickPlayError)
			}
		})
	}
}

func TestEnhancedEngineRetryReclaimsSplitAudio(t *testing.T) {
	a, _ := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, true)
	ch := model.Channel{model.KeyURL: "https://example.test/split.m3u8"}
	s := a.splitState()
	t.Cleanup(a.closeSplitRuntime)
	tile := newFakeNativePlayerSurface("split")
	s.slots[0] = splitSlot{channel: &ch, nativeSurf: tile}
	a.player.loading = true
	a.muteMainPlayerForSplit()
	if !a.player.muted || splitNativeFakeMuted(tile) {
		t.Fatal("split did not take audio before retry")
	}
	a.enterTerminalPlaybackFailure("offline")
	a.retryWithEnhancedEngine()
	if a.player.muted || !splitNativeFakeMuted(tile) {
		t.Fatal("enhanced retry did not reclaim main player audio")
	}
}

func TestQuickPlaySniffDoesNotCancelPendingLocalFileUntilPlayable(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		contentType  string
		body         string
		wantPlayable bool
	}{
		{
			name:        "playlist",
			status:      http.StatusOK,
			contentType: "audio/x-mpegurl",
			body:        "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttps://example.test/cctv1.m3u8\n",
		},
		{
			name:        "rejected",
			status:      http.StatusNotFound,
			contentType: "text/html",
			body:        "<html>not media</html>",
		},
		{
			name:         "single stream",
			status:       http.StatusOK,
			contentType:  "application/vnd.apple.mpegurl",
			body:         "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nsegment.ts\n",
			wantPlayable: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.disableVideoOpen = true
			a.settings.useSystemHTTPProxy = false

			localGen := a.nextLaunchIntent()
			localCtx, localCancel := context.WithCancel(context.Background())
			a.setLaunchFileCancel(localGen, localCancel)
			t.Cleanup(localCancel)

			probeStarted := make(chan struct{}, 1)
			releaseProbe := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case probeStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseProbe:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			queued := make(chan func(), 16)
			a.dispatchFn = func(fn func()) { queued <- fn }
			a.quickPlayURL = srv.URL + "/watch"
			a.sniffQuickPlayURLAsync(a.quickPlayURL)

			select {
			case <-probeStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("Quick Play did not start the link probe")
			}
			if localCtx.Err() != nil || a.playbackIntentGen.Load() != localGen {
				t.Fatalf("Quick Play cancelled pending local file before classification: err=%v gen=%d want=%d",
					localCtx.Err(), a.playbackIntentGen.Load(), localGen)
			}

			close(releaseProbe)
			drainDispatchUntil(t, queued, 3*time.Second, func() bool {
				return !a.quickLinkProbeSnapshot().checking
			})

			if tc.wantPlayable {
				if localCtx.Err() == nil || a.playbackIntentGen.Load() <= localGen {
					t.Fatalf("confirmed single stream did not claim playback intent: localErr=%v gen=%d prev=%d",
						localCtx.Err(), a.playbackIntentGen.Load(), localGen)
				}
				if a.player.channel == nil || a.player.channel.URL() != a.quickPlayURL {
					t.Fatalf("confirmed single stream did not start playback: channel=%+v", a.player.channel)
				}
			} else {
				if localCtx.Err() != nil || a.playbackIntentGen.Load() != localGen {
					t.Fatalf("non-playable Quick Play outcome cancelled pending local file: localErr=%v gen=%d want=%d",
						localCtx.Err(), a.playbackIntentGen.Load(), localGen)
				}
				if a.player.channel != nil {
					t.Fatalf("non-playable Quick Play outcome opened player: channel=%+v", a.player.channel)
				}
				if tc.name == "playlist" && a.quickLinkProbeSnapshot().kind != source.SniffOutcomePlaylist {
					t.Fatalf("expected playlist probe outcome, got %+v err=%q", a.quickLinkProbeSnapshot(), a.quickPlayError)
				}
				if tc.name == "rejected" && a.quickPlayError == "" {
					t.Fatalf("expected rejected probe error, got probe=%+v", a.quickLinkProbeSnapshot())
				}
			}
		})
	}
}

func TestQuickPlaySniffDoesNotReopenClosedPlayer(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.settings.useSystemHTTPProxy = false

	existing := model.Channel{model.KeyName: "Existing", model.KeyURL: "https://example.test/existing.m3u8"}
	existing.EnsureKey()
	a.openChannelInPlayerFromConfig("", existing, []model.Channel{existing}, 0)
	if !a.player.sessionActive {
		t.Fatal("expected active player session before close")
	}

	probeStarted := make(chan struct{}, 1)
	releaseProbe := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case probeStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseProbe:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nsegment.ts\n")
	}))
	defer srv.Close()

	queued := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { queued <- fn }
	a.quickPlayURL = srv.URL + "/watch"
	a.sniffQuickPlayURLAsync(a.quickPlayURL)

	select {
	case <-probeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("Quick Play did not start the link probe")
	}

	genBeforeClose := a.playbackIntentGen.Load()
	a.closePlayerSession()
	if a.playbackIntentGen.Load() <= genBeforeClose {
		t.Fatalf("closePlayerSession did not advance playbackIntentGen: before=%d after=%d",
			genBeforeClose, a.playbackIntentGen.Load())
	}

	close(releaseProbe)
	drainDispatchUntil(t, queued, 3*time.Second, func() bool {
		return !a.quickLinkProbeSnapshot().checking
	})
	if a.player.sessionActive || (a.player.channel != nil && a.player.channel.URL() == a.quickPlayURL) {
		t.Fatalf("pending Quick Play probe reopened closed player: sessionActive=%v channel=%+v",
			a.player.sessionActive, a.player.channel)
	}
}
