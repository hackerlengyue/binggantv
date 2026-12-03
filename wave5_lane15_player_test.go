package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

func TestWave5Lane15KSPlayerHLSAndWindowsRelayOwnership(t *testing.T) {
	// Audit B #1 & #2: macOS KSPlayer routes HTTPS streams (including HLS) and
	// proxy-policy HTTP streams through Go's zero-FFmpeg loopback proxy.
	if !nativeProxyPolicyNeedsRelay("darwin", backendKindAppleplayer, player.EngineAuto1, "https://cdn.example/live/ch1.m3u8", "", false, nil, false, false) {
		t.Fatal("macOS KSPlayer auto1 HTTPS HLS must route through native proxy relay")
	}
	if !nativeProxyPolicyNeedsRelay("darwin", backendKindAppleplayer, player.EngineKSPlayer, "https://cdn.example/live/stream", "", false, nil, false, false) {
		t.Fatal("macOS KSPlayer extensionless HTTPS stream must route through native proxy relay")
	}
	if !nativeProxyPolicyNeedsRelay("darwin", backendKindAppleplayer, player.EngineAuto2, "http://cdn.example/live/ch1.m3u8", "", false, nil, false, true) {
		t.Fatal("macOS KSPlayer with system/env proxy policy must route through native proxy relay")
	}
	if nativeProxyPolicyNeedsRelay("darwin", backendKindAppleplayer, player.EngineAVPlayer, "https://cdn.example/live/ch1.m3u8", "", false, nil, false, false) {
		t.Fatal("forced AVPlayer without custom proxy or credentials should not be forced through loopback proxy")
	}
	if nativeProxyPolicyNeedsRelay("darwin", backendKindAppleplayer, player.EngineKSPlayer, "http://cdn.example/live/ch1.m3u8", "", false, nil, false, false) {
		t.Fatal("plain HTTP without proxy policy or credentials does not need loopback proxy on macOS")
	}

	// Audit M #11: Windows checks session ownership instead of /proxy/ or /hls/ URL shape.
	if !nativeProxyPolicyNeedsRelay("windows", backendKindLibmpv, player.EngineMPV, "http://127.0.0.1:8080/hls/live.m3u8", "", false, nil, false, false) {
		t.Fatal("Windows must route unowned loopback /hls/ URL through native proxy relay")
	}
	if !nativeProxyPolicyNeedsRelay("windows", backendKindLibmpv, player.EngineMPV, "http://127.0.0.1:8080/proxy/1/stream", "", false, nil, false, false) {
		t.Fatal("Windows must route unowned loopback /proxy/ URL through native proxy relay")
	}
	if nativeProxyPolicyNeedsRelay("windows", backendKindLibmpv, player.EngineMPV, "http://127.0.0.1:54321/proxy/owned/stream", "", false, nil, true, false) {
		t.Fatal("Windows should not double-proxy a URL already owned by an active relay session")
	}

	a := &app{}
	a.player.relaySess = &player.Session{LocalURL: "http://127.0.0.1:54321/proxy/owned/index.m3u8"}
	if !a.isLocalRelayTarget("http://127.0.0.1:54321/proxy/owned/index.m3u8") {
		t.Fatal("owned relay session URL was not recognized")
	}
	if a.isLocalRelayTarget("http://127.0.0.1:8080/hls/other.m3u8") || a.isLocalRelayTarget("http://127.0.0.1:8080/proxy/other/stream") {
		t.Fatal("third-party loopback /hls/ or /proxy/ URL was mistaken for an owned relay target")
	}
}

func TestWave5Lane15XtreamDirectSourceCrossOriginStripsCredentials(t *testing.T) {
	a := &app{}
	xtreamCfg := &model.Config{
		ID:        "xtream-1",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example:8443",
		Headers: map[string]string{
			"Authorization": "Bearer portal-secret",
			"Cookie":        "session=secret-cookie",
			"Accept":        "*/*",
			"Referer":       "https://portal.example:8443/player",
		},
	}
	a.setConfigs([]*model.Config{xtreamCfg})

	sameOriginCh := model.Channel{
		model.KeyName:         "SameOrigin",
		model.KeyURL:          "https://portal.example:8443/live/u/p/101.m3u8",
		model.KeyXtreamServer: "https://portal.example:8443",
	}
	_, refSame, hdrsSame := a.resolveChannelHeaders(xtreamCfg, sameOriginCh)
	refSame, hdrsSame = a.scopePlaybackHeadersForTarget(xtreamCfg, sameOriginCh, sameOriginCh.URL(), refSame, hdrsSame)
	if hdrsSame["Authorization"] != "Bearer portal-secret" || hdrsSame["Cookie"] != "session=secret-cookie" || refSame == "" {
		t.Fatalf("same-origin Xtream headers lost credentials: ref=%q hdrs=%v", refSame, hdrsSame)
	}

	// Cross-origin direct_source on a third-party CDN must strip Authorization, Cookie, and portal Referer.
	directCh := model.Channel{
		model.KeyName:         "ThirdPartyDirect",
		model.KeyURL:          "https://cdn.thirdparty.example/live/channel.m3u8",
		model.KeyXtreamServer: "https://portal.example:8443",
	}
	_, refDirect, hdrsDirect := a.resolveChannelHeaders(xtreamCfg, directCh)
	refDirect, hdrsDirect = a.scopePlaybackHeadersForTarget(xtreamCfg, directCh, directCh.URL(), refDirect, hdrsDirect)
	if hdrsDirect["Authorization"] != "" || hdrsDirect["Cookie"] != "" || refDirect != "" {
		t.Fatalf("cross-origin direct_source leaked portal credentials: ref=%q hdrs=%v", refDirect, hdrsDirect)
	}
	if hdrsDirect["Accept"] != "*/*" {
		t.Fatalf("cross-origin safe header Accept was stripped: %v", hdrsDirect)
	}

	// Scheme downgrade on the same host is also cross-origin and must strip credentials.
	downgradeRef, downgradeHdrs := a.scopePlaybackHeadersForTarget(xtreamCfg, directCh, "http://portal.example:8443/live/u/p/101.m3u8", "https://portal.example:8443/player", map[string]string{
		"Authorization": "Bearer portal-secret",
		"Cookie":        "session=secret-cookie",
	})
	if downgradeRef != "" || len(downgradeHdrs) != 0 {
		t.Fatalf("scheme downgrade leaked credentials: ref=%q hdrs=%v", downgradeRef, downgradeHdrs)
	}
}

func TestWave5Lane15StoreRestorePendingBlocksProgressAndVisitWrites(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.recordPlaybackProgress = true
	a.player.channel = model.Channel{
		model.KeyName:    "Movie",
		model.KeyURL:     "https://example.test/movie.mp4",
		model.KeyEntryID: "vod-1",
	}
	a.player.knownDuration = 10 * time.Minute
	surf := newFakeNativePlayerSurface("test-native")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 120, DurationSec: 600}

	id, kind := a.currentPlaybackProgressID()
	if id == "" {
		t.Fatal("expected non-empty progress ID")
	}

	// While a store restore is pending, checkpoints and visit history must NOT write to SQLite.
	a.storeRestorePending.Store(true)
	a.captureActivePlaybackProgress(false)
	a.persistPlaybackProgress(model.PlaybackProgress{ID: id, Kind: kind, PositionSec: 200, DurationSec: 600, UpdatedAt: time.Now()})
	a.recordPlayerChannelVisit("", a.player.channel)

	if saved, ok := readPlaybackProgress(a.store, id, nil); ok {
		t.Fatalf("progress was persisted while storeRestorePending=true: %+v", saved)
	}
	if len(a.recentPlayed) != 0 {
		t.Fatalf("recent visit was recorded while storeRestorePending=true: %+v", a.recentPlayed)
	}

	// Once restore clears, persistence works again.
	a.storeRestorePending.Store(false)
	a.captureActivePlaybackProgress(false)
	if saved, ok := readPlaybackProgress(a.store, id, nil); !ok || saved.PositionSec != 120 {
		t.Fatalf("progress after restore cleared = (%+v, ok=%v), want 120s", saved, ok)
	}
}

func TestWave5Lane15FailoverZeroProgressStopsCleanly(t *testing.T) {
	channel := model.Channel{model.KeyName: "MultiRoute", model.KeyURL: "https://example.test/route-0.m3u8"}
	channel.SetSubChannels([]model.Channel{
		{model.KeyName: "MultiRoute", model.KeyURL: "https://example.test/route-1.m3u8"},
	})
	failed := player.BackendSnapshot{State: "failed", Error: "HTTP error 404", HTTPStatus: 404}
	zeroProgressPlaying := player.BackendSnapshot{State: "playing", Width: 1920, Height: 1080, PositionSec: 0}

	t.Run("native zero-progress cycle terminates", func(t *testing.T) {
		a := splitNativeTestApp(t)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return newFakeNativePlayerSurface("test-native"), nil })
		a.openPlayerChannelBuiltin("", channel, nil, nil, 0, true, nil, false, playerStartPoint{})

		// Route 0 reports dimensions at pos 0, then fails -> moves to Route 1.
		a.applyNativeSnapshot(a.player.nativeSurf, a.player.loadReqID, zeroProgressPlaying)
		a.applyNativeSnapshot(a.player.nativeSurf, a.player.loadReqID, failed)
		if a.player.activeRoute != 1 || a.playerExtra().routeFailoverHops != 1 || a.playerExtra().routeZeroProgressHops != 1 {
			t.Fatalf("expected failover to route 1 with 1 hop: route=%d hops=%d zero=%d",
				a.player.activeRoute, a.playerExtra().routeFailoverHops, a.playerExtra().routeZeroProgressHops)
		}

		// Route 1 also reports dimensions at pos 0 (no actual playback progress) and fails.
		a.applyNativeSnapshot(a.player.nativeSurf, a.player.loadReqID, zeroProgressPlaying)
		a.applyNativeSnapshot(a.player.nativeSurf, a.player.loadReqID, failed)
		if a.player.playing || a.player.loadErr == "" {
			t.Fatalf("zero-progress route cycle did not stop cleanly: playing=%v err=%q route=%d",
				a.player.playing, a.player.loadErr, a.player.activeRoute)
		}
	})

	t.Run("relay zero-progress cycle terminates", func(t *testing.T) {
		a, _ := newDesktopMediaPowerTestApp(t)
		a.openPlayerChannelBuiltin("", channel, nil, nil, 0, true, nil, false, playerStartPoint{})
		for step := range 4 {
			if !a.player.playing && a.player.loadErr != "" {
				return
			}
			vp, err := ui.NewVideoPlayer(&round58SplitDecoder{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(vp.Close)
			a.attachVideoPlayer(vp, nil, &player.Session{}, nil, a.activePlayerURL(), "", nil, "", false, false, a.player.loadReqID)
			ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
			a.player.loadErr = failed.Error
			a.handlePlaybackFailure(a.player.loadReqID)
			if step == 3 && a.player.playing {
				t.Fatalf("relay failover cycled %d times without stopping", step+1)
			}
		}
		if a.player.playing || a.player.loadErr == "" {
			t.Fatalf("expected terminal error after zero-progress relay cycle, got playing=%v err=%q", a.player.playing, a.player.loadErr)
		}
	})
}

func TestWave5Lane15SetupFailuresTriggerAutoNextChannel(t *testing.T) {
	t.Run("sync setup failure advances to next channel", func(t *testing.T) {
		a := splitNativeTestApp(t)
		a.settings.autoPlayNext = true
		surf := newFakeNativePlayerSurface("test-native")
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return surf, nil })
		playlist := []model.Channel{
			{model.KeyName: "BadProxy", model.KeyURL: "https://example.test/bad", model.KeyHTTPProxy: "://invalid-proxy"},
			{model.KeyName: "Working", model.KeyURL: "https://example.test/good.m3u8"},
		}
		a.openPlayerChannelBuiltin("", playlist[0], playlist, nil, 0, true, nil, false, playerStartPoint{})
		if a.player.playlistIdx != 1 || a.player.channel.Name() != "Working" || !a.player.nativeActive || a.player.loadErr != "" {
			t.Fatalf("setup failure bypassed auto next channel: idx=%d name=%q native=%v err=%q",
				a.player.playlistIdx, a.player.channel.Name(), a.player.nativeActive, a.player.loadErr)
		}
	})

	t.Run("async local setup failure advances to next channel", func(t *testing.T) {
		a := splitNativeTestApp(t)
		a.settings.autoPlayNext = true
		surf := newFakeNativePlayerSurface("test-native")
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return surf, nil })
		playlist := []model.Channel{
			{model.KeyName: "MissingFile", model.KeyURL: "https://example.test/a"},
			{model.KeyName: "GoodNext", model.KeyURL: "https://example.test/b"},
		}
		a.openPlayerChannelBuiltin("", playlist[0], playlist, nil, 0, true, nil, false, playerStartPoint{})
		a.failPlayerRouteSetup("本地文件不存在")
		if a.player.playlistIdx != 1 || a.player.channel.Name() != "GoodNext" || !a.player.playing {
			t.Fatalf("failPlayerRouteSetup bypassed auto next channel: idx=%d name=%q playing=%v err=%q",
				a.player.playlistIdx, a.player.channel.Name(), a.player.playing, a.player.loadErr)
		}
	})

	t.Run("all broken setup channels terminate after one pass", func(t *testing.T) {
		a := splitNativeTestApp(t)
		a.settings.autoPlayNext = true
		playlist := []model.Channel{
			{model.KeyName: "Bad1", model.KeyURL: "https://example.test/1", model.KeyHTTPProxy: "://bad1"},
			{model.KeyName: "Bad2", model.KeyURL: "https://example.test/2", model.KeyHTTPProxy: "://bad2"},
		}
		a.openPlayerChannelBuiltin("", playlist[0], playlist, nil, 0, true, nil, false, playerStartPoint{})
		if a.player.playing || a.player.loadErr == "" {
			t.Fatalf("all-broken playlist did not terminate cleanly: playing=%v err=%q", a.player.playing, a.player.loadErr)
		}
	})
}

func TestWave5Lane15RejectedSeekClearsPinnedSeekbar(t *testing.T) {
	// 1. Seeking a non-seekable live stream must not pin pendingSeek.
	a := newTestAppWithStore(t)
	surf := newFakeNativePlayerSurface("test-native")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 12}
	a.seekPlayerTo(30*time.Second, 0)
	if a.player.pendingSeek != nil {
		t.Fatalf("non-seekable live stream pinned pendingSeek: %+v", a.player.pendingSeek)
	}

	// 2. Seeking a failed native surface clears pendingSeek immediately.
	a.player.knownDuration = 100 * time.Second
	a.player.nativeSnap = player.BackendSnapshot{State: "failed", PositionSec: 20, DurationSec: 100}
	a.seekPlayerTo(50*time.Second, 100*time.Second)
	if a.player.pendingSeek != nil {
		t.Fatalf("failed backend pinned pendingSeek: %+v", a.player.pendingSeek)
	}

	// 3. Backward seek ignored by backend clears after playerSeekRejectTimeout.
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 60, DurationSec: 100}
	a.seekPlayerTo(10*time.Second, 100*time.Second)
	if a.player.pendingSeek == nil {
		t.Fatal("expected pendingSeek to be queued for finite stream")
	}
	applied := a.player.pendingSeek.appliedAt
	// Before timeout, seek target holds while backend catches up.
	if got := a.currentPlayerPositionAt(applied.Add(time.Second)); got != 10*time.Second || a.player.pendingSeek == nil {
		t.Fatalf("backward seek released too early: pos=%v pending=%+v", got, a.player.pendingSeek)
	}
	// After reject timeout with backend still stuck at 60s, pendingSeek clears and seekPos snaps back.
	if got := a.currentPlayerPositionAt(applied.Add(playerSeekRejectTimeout)); got != 60*time.Second || a.player.pendingSeek != nil {
		t.Fatalf("rejected backward seek stayed pinned: pos=%v pending=%+v", got, a.player.pendingSeek)
	}
	if a.player.seekPos < 0.59 || a.player.seekPos > 0.61 {
		t.Fatalf("seekPos did not snap back to real playhead: %v", a.player.seekPos)
	}
}

func TestWave5Lane15EPGDayRolloverAndCompanionMidnightRefresh(t *testing.T) {
	yesterday := time.Date(2026, 6, 14, 23, 55, 0, 0, time.Local)
	afterMidnight := time.Date(2026, 6, 15, 0, 1, 0, 0, time.Local)
	prevNow := playerEPGNow
	t.Cleanup(func() { playerEPGNow = prevNow })

	a := &app{epgMgr: epg.NewManager("", time.Hour)}
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	a.settings.enableEPG = true
	a.settings.refreshInterval = 60
	a.player.sessionActive = true
	a.player.playing = true
	a.player.channel = model.Channel{model.KeyName: "News", model.KeyURL: "https://example.test/live"}

	// Simulate yesterday's selected day with empty epgLiveDay (e.g. stale state).
	playerEPGNow = func() time.Time { return afterMidnight }
	a.player.epgSelectedDay = yesterday.Format(time.DateOnly)
	a.playerExtra().epgLiveDay = ""
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, afterMidnight, &epg.LookupResult{})
	if got, want := a.player.epgSelectedDay, afterMidnight.Format(time.DateOnly); got != want {
		t.Fatalf("stale yesterday selection after reload = %q, want %q", got, want)
	}

	// clearLivePlayerEPG clears stale epgSelectedDay and epgSelectedDate.
	a.player.epgSelectedDay = yesterday.Format(time.DateOnly)
	a.playerExtra().epgSelectedDate = yesterday
	a.clearLivePlayerEPG()
	if a.player.epgSelectedDay != "" || !a.playerExtra().epgSelectedDate.IsZero() {
		t.Fatalf("clearLivePlayerEPG retained stale day=%q date=%v", a.player.epgSelectedDay, a.playerExtra().epgSelectedDate)
	}

	// Focused EPG companion window refreshes across local midnight even when main playerView is unfocused.
	a.playerExtra().lastLiveEPGRequest = yesterday
	reqBefore := a.player.epgReqID
	view := ui.NewTester(a.playerEPGWindowView, 420, 640)
	view.Frame()
	if a.player.epgReqID != reqBefore+1 {
		t.Fatalf("focused EPG companion window did not refresh across midnight: reqID=%d, want %d", a.player.epgReqID, reqBefore+1)
	}
}

func TestWave5Lane15DLNASeekSliderUsesActiveCastDuration(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.dispatchFn = func(fn func()) { fn() }

	// Cast a 2-hour VOD (session ID 7).
	a.player.dlnaCastReqID = 7
	a.player.dlnaStatus = dlna.CastStatus{
		State:      dlna.CastCasting,
		DeviceID:   "tv-1",
		DeviceName: "Living Room TV",
	}
	ex := a.playerExtra()
	ex.dlnaCastSession = 7
	ex.dlnaCastFinite = true
	ex.dlnaCastDuration = 2 * time.Hour
	ex.dlnaCastSourceURL = "https://example.test/movie.mp4"

	// Switch local player to a live stream (duration 0): DLNA seek window must still report 2h!
	a.player.channel = model.Channel{model.KeyName: "Live TV", model.KeyURL: "https://example.test/live.m3u8"}
	a.player.knownDuration = 0
	seekable, dur := a.activeDLNACastSeekWindow(false, 0)
	if !seekable || dur != 2*time.Hour {
		t.Fatalf("DLNA seek window after switching local player to live = (%v, %v), want (true, 2h)", seekable, dur)
	}

	// Switch local player to a 10-minute VOD: DLNA seek window must still use 2h, not 10m!
	seekable, dur = a.activeDLNACastSeekWindow(true, 10*time.Minute)
	if !seekable || dur != 2*time.Hour {
		t.Fatalf("DLNA seek window after switching local player to 10m VOD = (%v, %v), want (true, 2h)", seekable, dur)
	}

	// Casting a live stream must hide DLNA seek even if local player plays a 10m VOD.
	ex.dlnaCastFinite = false
	ex.dlnaCastDuration = 0
	seekable, dur = a.activeDLNACastSeekWindow(true, 10*time.Minute)
	if seekable || dur != 0 {
		t.Fatalf("live DLNA cast exposed local VOD duration: (%v, %v)", seekable, dur)
	}
}

func TestWave5Lane15TimedOutDLNAStopReleasesSleepLock(t *testing.T) {
	blockCh := make(chan struct{})
	defer close(blockCh)

	callNum := 0
	var callMu sync.Mutex
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		callMu.Lock()
		callNum++
		n := callNum
		callMu.Unlock()
		if n <= 2 {
			// SetAVTransportURI + Play succeed quickly.
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}
		// Stop hangs until context expires.
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}

	ctrl := dlna.NewController(dlna.NewClient(client))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(ctrl.Close)

	dev := dlna.Device{ID: "tv-hang", FriendlyName: "Hanging TV", AVTransportURL: "http://192.0.2.50/avt"}
	relay := func(context.Context, string, map[string]string) (string, func(), error) {
		return "http://192.0.2.20/stream", func() {}, nil
	}
	if err := ctrl.Cast(t.Context(), dev, "Movie", "https://example.test/movie.mp4", nil, true, relay); err != nil {
		t.Fatalf("Cast failed: %v", err)
	}

	jobs := make(chan func(), 4)
	a := &app{
		dlnaCtrl:   ctrl,
		dispatchFn: func(fn func()) { jobs <- fn },
	}
	a.player.dlnaStatus = ctrl.Status()
	a.player.dlnaStatus.Enhanced = true

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	a.appCtx = ctx

	released := false
	a.castSleepRelease = func() { released = true }
	a.castSleepCastReqID = 1

	a.stopDLNACastAsync()
	select {
	case fn := <-jobs:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed-out stopDLNACastAsync did not dispatch completion")
	}

	if !released || a.castSleepRelease != nil {
		t.Fatalf("timed-out DLNA cast stop leaked sleep lock: released=%v hasHandle=%v", released, a.castSleepRelease != nil)
	}
}

func TestWave5Lane15SpacebarAndLibmpvReplayAtEOF(t *testing.T) {
	// 1. Spacebar / togglePlayerPlayPause on ended VOD replays from 0 instead of pausing.
	t.Run("spacebar replays ended native VOD", func(t *testing.T) {
		a := newTestAppWithStore(t)
		a.player.sessionActive = true
		a.player.playing = true
		a.player.channel = model.Channel{model.KeyName: "Clip", model.KeyURL: "https://example.test/clip.mp4"}
		a.player.knownDuration = 60 * time.Second
		surf := newFakeNativePlayerSurface(backendKindLibmpv)
		surf.seekPos = 60
		a.player.nativeSurf, a.player.nativeActive = surf, true
		a.player.nativeSnap = player.BackendSnapshot{State: "ended", PositionSec: 60, DurationSec: 60}

		view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
		view.Key(0, ui.KeySpace)

		if !a.player.playing {
			t.Fatal("Space on ended stream paused instead of replaying")
		}
		if surf.seekPos != 0 || !surf.playing {
			t.Fatalf("libmpv replay at EOF did not seek to 0 and play: seekPos=%v playing=%v", surf.seekPos, surf.playing)
		}
	})

	// 2. libmpv unloaded EOF fallback: if libmpv stays "ended" past grace, reload cleanly from 0.
	t.Run("libmpv stuck at ended triggers clean reload", func(t *testing.T) {
		a := splitNativeTestApp(t)
		reopened := newFakeNativePlayerSurface(backendKindLibmpv)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return reopened, nil })
		ch := model.Channel{model.KeyName: "AudioOnly", model.KeyURL: "https://example.test/clip.mp3"}
		a.openPlayerChannelBuiltin("", ch, nil, nil, 0, true, nil, false, playerStartPoint{finite: true})

		endedSnap := player.BackendSnapshot{State: "ended", PositionSec: 30, DurationSec: 30}
		a.player.nativeSnap = endedSnap
		initialReqID := a.player.loadReqID

		a.performPlayerTransportAction(playerTransportReplay)
		if a.playerExtra().libmpvReplayPendingReqID != initialReqID {
			t.Fatal("libmpv replay did not arm unloaded-EOF watchdog")
		}
		a.playerExtra().libmpvReplayAt = time.Now().Add(-time.Second)
		ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)

		if a.player.loadReqID == initialReqID || !a.player.playing {
			t.Fatalf("libmpv stuck at EOF did not reload cleanly: reqID=%d (initial=%d) playing=%v",
				a.player.loadReqID, initialReqID, a.player.playing)
		}
	})
}

func TestWave5Lane15NativeToRelayAudioTrackSwitchValidation(t *testing.T) {
	a := newTestAppWithStore(t)
	surf := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{
		State: "playing",
		AudioTracks: []player.BackendTrack{
			{ID: 10, Selected: true},
			{ID: 20},
		},
	}

	// Select track 1 on native surface.
	a.selectPlayerAudioTrack(1)
	if !a.playerExtra().audioTrackFromNative {
		t.Fatal("native audio selection did not mark audioTrackFromNative")
	}
	idx, explicit, restored := a.relayAudioTargetOrdinal()
	if idx != 1 || explicit || !restored {
		t.Fatalf("relayAudioTargetOrdinal after native track 1 = (%d, %v, %v), want (1, false, true)", idx, explicit, restored)
	}

	// Switching to a 1-track relay input must validate and fall back to default audio (0) instead of muting.
	opts1 := &player.StreamOptions{URL: "https://example.test/live.m3u8", AudioTrackIndex: idx, ExplicitAudioTrack: explicit}
	fellBack := validateRelayVideoAudioLeg(t.Context(), opts1, idx, "", nil, func(context.Context, string) (*player.StreamMetrics, error) {
		return &player.StreamMetrics{AudioTracks: []player.TrackItem{{Index: 0}}}, nil
	})
	if !fellBack || opts1.AudioTrackIndex != 0 {
		t.Fatalf("1-track relay fallback = (fellBack=%v, idx=%d), want (true, 0)", fellBack, opts1.AudioTrackIndex)
	}

	// Switching to a 2-track relay input preserves track 1.
	opts2 := &player.StreamOptions{URL: "https://example.test/live.m3u8", AudioTrackIndex: idx, ExplicitAudioTrack: explicit}
	fellBack = validateRelayVideoAudioLeg(t.Context(), opts2, idx, "", nil, func(context.Context, string) (*player.StreamMetrics, error) {
		return &player.StreamMetrics{AudioTracks: []player.TrackItem{{Index: 0}, {Index: 1}}}, nil
	})
	if fellBack || opts2.AudioTrackIndex != 1 {
		t.Fatalf("2-track relay preserve = (fellBack=%v, idx=%d), want (false, 1)", fellBack, opts2.AudioTrackIndex)
	}

	// Selecting track 0 on a 1-track native surface keeps relay defaults without forcing explicit relay override.
	a.selectPlayerAudioTrack(0)
	idx0, explicit0, restored0 := a.relayAudioTargetOrdinal()
	if idx0 != 0 || explicit0 || restored0 {
		t.Fatalf("relayAudioTargetOrdinal after native track 0 = (%d, %v, %v), want (0, false, false)", idx0, explicit0, restored0)
	}
}

func TestWave5Lane15SubtitleBatcherPreservesEqualStartOrder(t *testing.T) {
	firstBatchEntered := make(chan struct{})
	releaseFirstBatch := make(chan struct{})

	var published [][]subtitle.Cue
	var mu sync.Mutex
	batcher := newEmbeddedCueBatcher(func(batch []subtitle.Cue) {
		mu.Lock()
		n := len(published)
		mu.Unlock()
		if n == 0 {
			close(firstBatchEntered)
			<-releaseFirstBatch
		}
		mu.Lock()
		published = append(published, batch)
		mu.Unlock()
	})
	defer batcher.stop()

	// Add cue A at Start=5s and start a flush that blocks in publish.
	batcher.add(subtitle.Cue{Start: 5 * time.Second, End: 8 * time.Second, Text: "first-A"})
	flushDone := make(chan struct{})
	go func() {
		batcher.flush()
		close(flushDone)
	}()
	<-firstBatchEntered

	// While batch 1 is still in publish, add 32 cues starting with equal-start cue B at Start=5s.
	addDone := make(chan struct{})
	go func() {
		batcher.add(subtitle.Cue{Start: 5 * time.Second, End: 8 * time.Second, Text: "second-B"})
		for i := 1; i < embeddedCueBatchSize; i++ {
			batcher.add(subtitle.Cue{Start: time.Duration(10+i) * time.Second, End: time.Duration(11+i) * time.Second, Text: "later"})
		}
		close(addDone)
	}()

	// Give the concurrent add() goroutine time to reach flush().
	time.Sleep(25 * time.Millisecond)
	close(releaseFirstBatch)
	<-flushDone
	<-addDone
	batcher.flush()

	var merged []subtitle.Cue
	for _, b := range published {
		merged = mergeSortedCues(merged, b)
	}
	var bridge nativeSubtitleBridge
	_, cue, _, _, found := bridge.ActiveCue(merged, 1, 6*time.Second, 0)
	if !found || cue.Text != "first-A" {
		t.Fatalf("equal-start cue precedence reversed across batches: found=%v got=%q want=%q", found, cue.Text, "first-A")
	}
}

func TestWave5Lane15AppleOpenRequestAndEPGRemainingLabel(t *testing.T) {
	// Audit D #6: appleOpenRequestFromBackend copies PreferredDPI, TimeoutSec, ForceAVSync.
	req := player.BackendOpenRequest{
		URL:          "https://example.test/live.m3u8",
		PreferredDPI: "4K",
		TimeoutSec:   18,
		ForceAVSync:  true,
		Headers:      map[string]string{"X-Test": "1"},
	}
	got := appleOpenRequestFromBackend(req)
	if got.PreferredDPI != "4K" || got.TimeoutSec != 18 || !got.ForceAVSync {
		t.Fatalf("appleOpenRequestFromBackend dropped fields: %+v", got)
	}

	// Audit D #7: epgRemainingLabel reaches "剩不到 1 分钟" for < 30s while keeping 30s as "剩 1 分钟".
	if lbl := epgRemainingLabel(15*time.Second, nil); lbl != "剩不到 1 分钟" {
		t.Fatalf("epgRemainingLabel(15s) = %q, want 剩不到 1 分钟", lbl)
	}
	if lbl := epgRemainingLabel(29*time.Second, nil); lbl != "剩不到 1 分钟" {
		t.Fatalf("epgRemainingLabel(29s) = %q, want 剩不到 1 分钟", lbl)
	}
	if lbl := epgRemainingLabel(30*time.Second, nil); lbl != "剩 1 分钟" {
		t.Fatalf("epgRemainingLabel(30s) = %q, want 剩 1 分钟", lbl)
	}
	if lbl := epgRemainingLabel(0, nil); lbl != "已结束" {
		t.Fatalf("epgRemainingLabel(0) = %q, want 已结束", lbl)
	}
}

func TestWave5Lane15FusionAudioOffsetCacheAndTransportPlaying(t *testing.T) {
	// Audit H #2: savedFusionAudioOffsetMs caches in live UI mode and invalidates on storeEpoch bump.
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	key := "entry:cfg:fusion-cache"
	if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: key, AudioDelayMs: 320}); err != nil {
		t.Fatal(err)
	}
	if got := a.savedFusionAudioOffsetMs(key, "", 0); got != 320 {
		t.Fatalf("initial cached read = %d, want 320", got)
	}
	// Mutate SQLite directly behind the cache's back: live-UI cache should still return 320 without hitting SQLite.
	if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: key, AudioDelayMs: 777}); err != nil {
		t.Fatal(err)
	}
	if got := a.savedFusionAudioOffsetMs(key, "", 0); got != 320 {
		t.Fatalf("second live-UI read did not hit cache: got %d, want 320", got)
	}
	// Bumping storeEpoch (backup restore) invalidates the cache.
	a.storeEpoch.Add(1)
	if got := a.savedFusionAudioOffsetMs(key, "", 0); got != 777 {
		t.Fatalf("read after storeEpoch bump = %d, want 777", got)
	}

	// W5-2 coordination: setPlayerPlaying wires fusionEngine.SetTransportPlaying(false/true).
	vp, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(vp.Close)
	audioVP, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(audioVP.Close)
	a.player.loadReqID = 1
	a.attachVideoPlayer(vp, audioVP, nil, nil, "https://example.test/v", "", nil, "", false, false, 1)
	a.setPlayerPlaying(false)
	if a.player.playing {
		t.Fatal("expected player to be paused")
	}
	a.setPlayerPlaying(true)
	if !a.player.playing {
		t.Fatal("expected player to be playing")
	}
}

func TestWave5Lane15RateResetDecoderFallbackClearAndMiniModeDrawers(t *testing.T) {
	// Audit U #4: rateIdx resets to 2 (1.0x) on open, switch, live open, exit catchup, and close.
	a := splitNativeTestApp(t)
	surf := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return surf, nil })
	playlist := []model.Channel{
		{model.KeyName: "Live 1", model.KeyURL: "https://example.test/live1.m3u8"},
		{model.KeyName: "Live 2", model.KeyURL: "https://example.test/live2.m3u8"},
	}
	a.player.rateIdx = 5 // 2.0x
	a.openPlayerChannelBuiltin("", playlist[0], playlist, nil, 0, true, nil, false, playerStartPoint{})
	if a.player.rateIdx != playerDefaultRateIdx {
		t.Fatalf("rateIdx after openPlayerChannelBuiltin = %d, want %d", a.player.rateIdx, playerDefaultRateIdx)
	}
	a.player.rateIdx = 4
	a.switchPlayerChannel(1, false)
	if a.player.rateIdx != playerDefaultRateIdx {
		t.Fatalf("rateIdx after channel switch = %d, want %d", a.player.rateIdx, playerDefaultRateIdx)
	}
	a.player.rateIdx = 4
	a.closePlayerSession()
	if a.player.rateIdx != playerDefaultRateIdx {
		t.Fatalf("rateIdx after closePlayerSession = %d, want %d", a.player.rateIdx, playerDefaultRateIdx)
	}

	// Audit U #5: changing decoder/engine settings clears nativeFallbackToRelay on restart.
	a.openPlayerChannelBuiltin("", playlist[0], playlist, nil, 0, true, nil, false, playerStartPoint{})
	a.player.nativeFallbackToRelay = true
	a.settings.hardwareDecode = !a.settings.hardwareDecode
	a.restartPlayerPlayback()
	if a.player.nativeFallbackToRelay {
		t.Fatal("changing hardwareDecode did not clear nativeFallbackToRelay on restart")
	}

	// Audit U #8: Mini Mode blocks in-window drawers from rendering and hides drawer items in Gear & context menus.
	a.player.sessionActive = true
	a.player.miniMode = true
	a.player.fullScreen = false
	a.player.drawerOpen = true
	a.player.drawerTab = 1
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 380, 214)
	view.Frame()
	if view.HasText("收起") {
		t.Fatalf("in-window drawer rendered in Mini Mode: %v", view.Texts())
	}
}

func TestWave5Lane15SubtitleStatusNoDoubleTranslateErrorRuneSafeAndWindowsLongPath(t *testing.T) {
	// Audit P #3: renderSubtitleStatusPill does not double-translate already-composed strings.
	a := newTestAppWithStore(t)
	a.settings.language = "English"
	composed := "Embedded subtitle loaded (12 cues)"
	view := ui.NewTester(func(c *ui.Context) {
		a.renderSubtitleStatusPill(c, composed)
	}, 600, 120)
	if !view.HasText(composed) {
		t.Fatalf("renderSubtitleStatusPill altered composed string: %v", view.Texts())
	}

	// Audit P #10: formatPlayerErrorSummary truncates CJK text rune-safely without invalid UTF-8.
	longCJK := strings.Repeat("中文错误详情", 30) // 180 runes, 540 bytes
	summary := formatPlayerErrorSummary(longCJK, func(s string) string { return s })
	if !utf8.ValidString(summary) {
		t.Fatalf("formatPlayerErrorSummary produced invalid UTF-8: %q", summary)
	}
	if got := len([]rune(summary)); got != 140 || !strings.HasSuffix(summary, "...") {
		t.Fatalf("formatPlayerErrorSummary rune len = %d (%q), want 140 with ellipsis", got, summary)
	}
	shortCJK := strings.Repeat("中", 60) // 60 runes, 180 bytes (>140 bytes, <=140 runes)
	if got := formatPlayerErrorSummary(shortCJK, func(s string) string { return s }); got != shortCJK {
		t.Fatalf("60-rune CJK error was prematurely byte-truncated: %q", got)
	}

	// Audit J #3: Windows long local paths >= 248 chars get \\?\ prefix without breaking URLs or short paths.
	longWinPath := `C:\Users\tester\` + strings.Repeat(`nested_directory_segment\`, 10) + `video.mp4`
	if len(longWinPath) < 248 {
		t.Fatalf("fixture path too short: %d", len(longWinPath))
	}
	if got := normalizeWindowsLongLocalPath(longWinPath, "windows"); got != `\\?\`+longWinPath {
		t.Fatalf("Windows long path = %q, want prefixed", got)
	}
	if got := normalizeWindowsLongLocalPath(strings.ReplaceAll(longWinPath, `\`, `/`), "windows"); got != `\\?\`+longWinPath {
		t.Fatalf("Windows slash long path = %q, want backslash prefixed", got)
	}
	if got := normalizeWindowsLongLocalPath(longWinPath, "darwin"); got != longWinPath {
		t.Fatalf("macOS should not add Windows prefix: %q", got)
	}
	shortWinPath := `C:\Users\tester\video.mp4`
	if got := normalizeWindowsLongLocalPath(shortWinPath, "windows"); got != shortWinPath {
		t.Fatalf("short Windows path was altered: %q", got)
	}
	longURL := "https://example.test/" + strings.Repeat("a/", 140) + "stream.m3u8"
	if got := normalizeWindowsLongLocalPath(longURL, "windows"); got != longURL {
		t.Fatalf("HTTPS URL was altered by Windows path normalization: %q", got)
	}
	traversalPath := `C:\Users\tester\` + strings.Repeat(`sub\`, 70) + `..\video.mp4`
	if got := normalizeWindowsLongLocalPath(traversalPath, "windows"); got != traversalPath {
		t.Fatalf("traversal path should not receive verbatim prefix: %q", got)
	}
}
