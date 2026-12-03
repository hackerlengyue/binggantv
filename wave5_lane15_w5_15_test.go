package main

// Wave-5 Lane W5-15: Pre-Review Audit AB regressions plus the W5-2 lookback
// near-end wiring, the W5-14B shutdown tracker, and the remaining P2/P3 fixes.
// Every test drives the production entry point (the native frame-clock
// watchdog, the relay render loop, or the cast/seek helpers) so a regression in
// the wiring fails here, not merely in the helper's unit test.

import (
	"context"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

// wave5Lane15ShortVideoDecoder is a one-frame finite video whose only frame
// lasts 8 s, so a relay player stays short of EOF (Ended() == false) while the
// near-end gate (dur-pos <= 15 s) is already open at position 0.
type wave5Lane15ShortVideoDecoder struct{ sent bool }

func (d *wave5Lane15ShortVideoDecoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	return ui.VideoFrame{Image: img, Duration: 8 * time.Second}, nil
}

func (d *wave5Lane15ShortVideoDecoder) Rewind() error {
	d.sent = false
	return nil
}

func (d *wave5Lane15ShortVideoDecoder) Duration() time.Duration { return 8 * time.Second }

// wave5Lane15CatchupApp opens one catch-up-friendly channel (a /PLTV/ path so
// AdvanceToNextProgram can build the next archive URL) with no native surface.
func wave5Lane15CatchupApp(t *testing.T) (*app, model.Channel) {
	t.Helper()
	a, _ := newDesktopMediaPowerTestApp(t)
	ch := model.Channel{
		model.KeyName:       "Catchup",
		model.KeyURL:        "https://example.test/PLTV/1/index.m3u8",
		model.KeyGroupTitle: "每周回看测试",
	}
	ch.EnsureKey()
	a.openPlayerChannel("source", ch, []model.Channel{ch}, nil, 0, true, nil)
	a.settings.language = "简体中文"
	return a, ch
}

// wave5Lane15CatchupSession builds a live-following catch-up session whose
// queued following programme has already started (Advance) or is absent (Live).
func wave5Lane15CatchupSession(now time.Time, queued bool) *player.LookBackSession {
	sess := &player.LookBackSession{
		ChannelKey:          "catchup",
		ProgramTitle:        "Current",
		ProgramStart:        now.Add(-time.Hour),
		ProgramEnd:          now.Add(5 * time.Second),
		CatchupURL:          "https://example.test/PLTV/1/index.m3u8",
		FollowsLiveTimeline: true,
	}
	if queued {
		sess.FollowingPrograms = []player.LookBackProgram{{
			Title: "Next",
			Start: now.Add(-time.Minute),
			End:   now.Add(time.Hour),
		}}
	}
	return sess
}

func TestWave5Lane15CatchupNearEndAction(t *testing.T) {
	now := time.Now()

	a, _ := wave5Lane15CatchupApp(t)
	surf := newFakeNativePlayerSurface("w5-15-action")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 60, PositionSec: 50}

	a.player.lookback = wave5Lane15CatchupSession(now, false)
	if action := a.catchupNearEndAction(nil, 50*time.Second); action != player.LookBackNearEndLive {
		t.Fatalf("near-end live action = %v, want LookBackNearEndLive", action)
	}

	a.player.lookback = wave5Lane15CatchupSession(now, true)
	if action := a.catchupNearEndAction(nil, 50*time.Second); action != player.LookBackNearEndAdvance {
		t.Fatalf("near-end advance action = %v, want LookBackNearEndAdvance", action)
	}

	// Far from the media edge the wall-clock programme end must not fire.
	if action := a.catchupNearEndAction(nil, 10*time.Second); action != player.LookBackNearEndNone {
		t.Fatalf("far-from-end action = %v, want LookBackNearEndNone", action)
	}

	// A paused viewer parked at the edge never hands over or advances.
	a.player.playing = false
	if action := a.catchupNearEndAction(nil, 50*time.Second); action != player.LookBackNearEndNone {
		t.Fatalf("paused viewer action = %v, want LookBackNearEndNone", action)
	}
	a.player.playing = true

	// Unknown duration keeps the existing gate: no early transition.
	a.player.nativeSnap.DurationSec = 0
	if action := a.catchupNearEndAction(nil, 50*time.Second); action != player.LookBackNearEndNone {
		t.Fatalf("unknown-duration action = %v, want LookBackNearEndNone", action)
	}
}

func TestWave5Lane15NativeCatchupNearEndAdvancesOrGoesLive(t *testing.T) {
	t.Run("advance to a queued started programme", func(t *testing.T) {
		a, _ := wave5Lane15CatchupApp(t)
		surf := newFakeNativePlayerSurface("w5-15-native-advance")
		a.player.nativeSurf, a.player.nativeActive = surf, true
		a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 60, PositionSec: 50}
		a.player.lookback = wave5Lane15CatchupSession(time.Now(), true)
		before := a.player.loadReqID

		ui.NewTester(func(c *ui.Context) {
			a.updateNativePlaybackWatchdogs(c, a.playerExtra(), 50*time.Second)
			if got := a.player.lookback; got == nil || got.ProgramTitle != "Next" {
				t.Fatalf("native near-end Advance did not roll into the queued programme: %+v", got)
			}
			if a.player.loadReqID == before {
				t.Fatal("native near-end Advance did not restart playback")
			}
		}, 800, 600)
	})

	t.Run("live handover without a queued programme", func(t *testing.T) {
		a, _ := wave5Lane15CatchupApp(t)
		surf := newFakeNativePlayerSurface("w5-15-native-live")
		a.player.nativeSurf, a.player.nativeActive = surf, true
		a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 60, PositionSec: 50}
		a.player.lookback = wave5Lane15CatchupSession(time.Now(), false)
		before := a.player.loadReqID

		ui.NewTester(func(c *ui.Context) {
			a.updateNativePlaybackWatchdogs(c, a.playerExtra(), 50*time.Second)
			if a.player.lookback != nil {
				t.Fatalf("native near-end Live handover kept the catch-up session: %+v", a.player.lookback)
			}
			if !a.player.playing || a.player.loadReqID == before {
				t.Fatalf("native near-end Live handover did not reload live playback: playing=%v reqID=%d (before %d)",
					a.player.playing, a.player.loadReqID, before)
			}
		}, 800, 600)
	})
}

func TestWave5Lane15RelayCatchupNearEndAdvancesOrGoesLive(t *testing.T) {
	setup := func(t *testing.T, queued bool) (*app, *ui.VideoPlayer, uint64) {
		t.Helper()
		a, _ := wave5Lane15CatchupApp(t)
		vp, err := ui.NewVideoPlayer(&wave5Lane15ShortVideoDecoder{})
		if err != nil {
			t.Fatalf("NewVideoPlayer: %v", err)
		}
		t.Cleanup(vp.Close)
		reqID := a.player.loadReqID
		a.attachVideoPlayer(vp, nil, &player.Session{}, nil, a.activePlayerURL(), "", nil, "", false, false, reqID)
		a.player.lookback = wave5Lane15CatchupSession(time.Now(), queued)
		return a, vp, reqID
	}

	t.Run("advance to a queued started programme", func(t *testing.T) {
		a, vp, before := setup(t, true)
		ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
			if vp.Ended() {
				t.Fatal("relay fixture reached EOF; the Advance branch needs a playing video")
			}
			if got := a.player.lookback; got == nil || got.ProgramTitle != "Next" {
				t.Fatalf("relay near-end Advance did not roll into the queued programme: %+v", got)
			}
			if a.player.loadReqID == before {
				t.Fatal("relay near-end Advance did not restart playback")
			}
		}, 960, 560)
	})

	t.Run("live handover without a queued programme", func(t *testing.T) {
		a, vp, before := setup(t, false)
		ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
			if vp.Ended() {
				t.Fatal("relay fixture reached EOF; the Live branch needs a playing video")
			}
			if a.player.lookback != nil {
				t.Fatalf("relay near-end Live handover kept the catch-up session: %+v", a.player.lookback)
			}
			if a.player.loadReqID == before {
				t.Fatal("relay near-end Live handover did not reload live playback")
			}
		}, 960, 560)
	})
}

func TestWave5Lane15CatchupDLNACastScopesCredentials(t *testing.T) {
	a := &app{}
	cfg := &model.Config{
		ID:        "xtream-catchup",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example:8443",
	}
	a.setConfigs([]*model.Config{cfg})
	ch := model.Channel{
		model.KeyName:         "Catchup",
		model.KeyURL:          "https://portal.example:8443/live/u/p/101.m3u8",
		model.KeyXtreamServer: "https://portal.example:8443",
	}
	ref := "https://portal.example:8443/player"
	hdrs := map[string]string{
		"Authorization": "Bearer portal-secret",
		"Cookie":        "sid=1",
		"Referer":       ref,
		"Accept":        "*/*",
	}

	// A catch-up archive on another origin must not receive portal credentials.
	catchupURL := "https://archive.thirdparty.example/replay/101.m3u8"
	a.player.lookback = &player.LookBackSession{
		CatchupURL:          catchupURL,
		ProgramStart:        time.Now().Add(-time.Hour),
		FollowsLiveTimeline: true,
	}
	gotURL, castRef, castHdrs, stalker := a.dlnaCastHeaderScoping(cfg, ch, catchupURL, ref, hdrs, false)
	if gotURL != catchupURL || stalker.cmd != "" || stalker.needResolve {
		t.Fatalf("catch-up cast target was misresolved: url=%q stalker=%+v", gotURL, stalker)
	}
	if castRef != "" || castHdrs["Authorization"] != "" || castHdrs["Cookie"] != "" {
		t.Fatalf("cross-origin catch-up cast leaked portal credentials: ref=%q hdrs=%v", castRef, castHdrs)
	}
	if castHdrs["Accept"] != "*/*" {
		t.Fatalf("cross-origin catch-up cast stripped the safe Accept header: %v", castHdrs)
	}
	if hdrs["Authorization"] != "Bearer portal-secret" {
		t.Fatal("cast scoping mutated the caller's header map")
	}

	// A same-origin catch-up archive keeps the portal's own credentials.
	sameOrigin := "https://portal.example:8443/replay/101.m3u8"
	a.player.lookback.CatchupURL = sameOrigin
	gotURL, castRef, castHdrs, _ = a.dlnaCastHeaderScoping(cfg, ch, sameOrigin, ref, hdrs, false)
	if gotURL != sameOrigin {
		t.Fatalf("same-origin catch-up cast target = %q, want %q", gotURL, sameOrigin)
	}
	if castRef != ref || castHdrs["Authorization"] != "Bearer portal-secret" || castHdrs["Cookie"] != "sid=1" {
		t.Fatalf("same-origin catch-up cast lost its credentials: ref=%q hdrs=%v", castRef, castHdrs)
	}

	// Local files are not portal traffic: their headers pass through unscoped.
	a.player.lookback = nil
	_, localRef, localHdrs, _ := a.dlnaCastHeaderScoping(cfg, ch, catchupURL, ref, hdrs, true)
	if localRef != ref || localHdrs["Authorization"] != "Bearer portal-secret" {
		t.Fatalf("local cast headers were scoped as a network cast: ref=%q hdrs=%v", localRef, localHdrs)
	}
}

func TestWave5Lane15CastAudioTargetRevalidatesNativeOrdinal(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	surf := newFakeNativePlayerSurface("w5-15-cast-audio")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{
		State:       "playing",
		AudioTracks: []player.BackendTrack{{ID: 10, Selected: true}, {ID: 20}},
	}

	// A track picked on the native surface indexes that engine's list, not
	// FFmpeg's input: the cast must fall back to default audio (0), not forward
	// ordinal 1 as an explicit track that may not exist.
	a.selectPlayerAudioTrack(1)
	if !a.playerExtra().audioTrackFromNative {
		t.Fatal("native surface selection did not mark audioTrackFromNative")
	}
	if idx, explicit := a.dlnaCastAudioTarget(false); idx != 0 || explicit {
		t.Fatalf("native-surface cast audio target = (%d, %v), want the default (0, false)", idx, explicit)
	}

	// An explicit selection made on the relay keeps its FFmpeg ordinal.
	a.player.nativeSurf, a.player.nativeActive = nil, false
	a.playerExtra().audioTrackFromNative = false
	a.player.audioTrackExplicit = true
	a.player.audioTrackIdx = 2
	a.player.audioTrackDesiredIdx = 2
	a.player.audioTrackDesiredSet = true
	if idx, explicit := a.dlnaCastAudioTarget(false); idx != 2 || !explicit {
		t.Fatalf("relay explicit cast audio target = (%d, %v), want (2, true)", idx, explicit)
	}

	// A fusion cast always carries the video leg's ordinal without an explicit
	// override because the companion leg owns the audio.
	if idx, explicit := a.dlnaCastAudioTarget(true); idx != 2 || explicit {
		t.Fatalf("fusion cast audio target = (%d, %v), want (2, false)", idx, explicit)
	}
}

func TestWave5Lane15DLNAReceivedSeekSurvivesUnknownDuration(t *testing.T) {
	const rawURL = "http://192.168.1.20:8200/media/movie.mp4"

	newAppFor := func(t *testing.T, routeURL string) (*app, *fakeNativePlayerSurface) {
		t.Helper()
		a := &app{settings: uiSettings{language: "简体中文"}}
		t.Cleanup(a.clearPlayerExtra)
		ch := model.Channel{model.KeyName: "DLNA", model.KeyURL: routeURL}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playlist = []model.Channel{ch}
		a.player.playlistIdx = 0
		a.player.sessionActive = true
		a.player.isDLNAReceived = true
		a.dlnaLastReceivedURL = rawURL
		surf := newFakeNativePlayerSurface("w5-15-dlna-seek")
		a.player.nativeSurf, a.player.nativeActive = surf, true
		a.player.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 12}
		return a, surf
	}

	t.Run("raw renderer URL", func(t *testing.T) {
		a, surf := newAppFor(t, rawURL)
		a.seekPlayerTo(30*time.Second, 0)
		if got := round70FakeSeek(surf); got != 30 {
			t.Fatalf("DLNA seek before duration is known forwarded %v, want 30", got)
		}
	})

	t.Run("guarded loopback URL", func(t *testing.T) {
		const guardURL = "http://127.0.0.1:45678/p/token.m3u8"
		a, surf := newAppFor(t, guardURL)
		proxy := &dlnaGuardProxy{originURL: rawURL, localURL: guardURL}
		dlnaGuardProxies.Store(a, proxy)
		t.Cleanup(func() { dlnaGuardProxies.Delete(a) })
		if !a.isCurrentDLNAReceivedMedia() {
			t.Fatal("guarded DLNA route was not recognized as the received media")
		}
		a.seekPlayerTo(30*time.Second, 0)
		if got := round70FakeSeek(surf); got != 30 {
			t.Fatalf("guarded DLNA seek before duration is known forwarded %v, want 30", got)
		}
	})

	t.Run("ordinary live stream still rejects", func(t *testing.T) {
		a := &app{settings: uiSettings{language: "简体中文"}}
		t.Cleanup(a.clearPlayerExtra)
		ch := model.Channel{model.KeyName: "Live", model.KeyURL: "https://example.test/live.m3u8"}
		a.player.channel = ch
		a.player.playlist = []model.Channel{ch}
		surf := newFakeNativePlayerSurface("w5-15-live-seek")
		a.player.nativeSurf, a.player.nativeActive = surf, true
		a.player.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 12}
		a.seekPlayerTo(30*time.Second, 0)
		if got := round70FakeSeek(surf); got != 0 {
			t.Fatalf("ordinary non-seekable live stream forwarded a seek to %v", got)
		}
		if a.player.pendingSeek != nil {
			t.Fatalf("ordinary live rejection pinned pendingSeek: %+v", a.player.pendingSeek)
		}
	})
}

func TestWave5Lane15LiveASRWorkerJoinedByShutdown(t *testing.T) {
	a := newApp()
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	a.shutdownTaskTimeout = 2 * time.Second

	started := make(chan struct{})
	release := make(chan struct{})
	var finished, reported atomic.Bool
	a.trackLiveASRWorker(func() error {
		close(started)
		<-release
		finished.Store(true)
		return context.Canceled
	}, func(error) { reported.Store(true) })
	<-started

	// The capture outlives the old fixed shutdown grace period: shutdown must
	// join it, not return while whisper/FFmpeg cleanup is still running.
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(release)
	}()
	begin := time.Now()
	a.shutdown()
	if !finished.Load() {
		t.Fatal("shutdown returned before the live-ASR worker finished")
	}
	if elapsed := time.Since(begin); elapsed < 150*time.Millisecond {
		t.Fatalf("shutdown did not wait for the live-ASR worker: %v", elapsed)
	}
	if reported.Load() {
		t.Fatal("a canceled live-ASR worker reported an error")
	}
}

func TestWave5Lane15FusionOffsetCacheInvalidatedOnChannelIdentityChange(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	const key = "entry:cfg:renamed"

	// Prime the cache with a fallback before the rename migration writes the row.
	if got := a.savedFusionAudioOffsetMs(key, "", 0); got != 0 {
		t.Fatalf("initial calibration read = %d, want fallback 0", got)
	}
	if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: key, AudioDelayMs: 410}); err != nil {
		t.Fatal(err)
	}
	if got := a.savedFusionAudioOffsetMs(key, "", 0); got != 0 {
		t.Fatalf("live cache did not hold the pre-migration fallback: got %d", got)
	}
	a.invalidateFusionOffsetCache()
	if got := a.savedFusionAudioOffsetMs(key, "", 0); got != 410 {
		t.Fatalf("read after invalidateFusionOffsetCache = %d, want migrated 410", got)
	}

	// Switching channels is a channel identity change: the activated channel
	// must observe an out-of-band calibration migration, not its cached fallback.
	b := newTestAppWithStore(t)
	b.dispatchFn = func(fn func()) { fn() }
	chA := model.Channel{model.KeyName: "A", model.KeyURL: "https://example.test/a.m3u8"}
	chB := model.Channel{model.KeyName: "B", model.KeyURL: "https://example.test/b.m3u8"}
	b.player.playlist = []model.Channel{chA, chB}
	b.player.playlistIdx = 0
	b.player.channel = chA.Clone()
	b.player.sessionActive = true
	if got := b.savedFusionAudioOffsetMs(chB.Key(), "", 0); got != 0 {
		t.Fatalf("target channel pre-prime = %d, want 0", got)
	}
	if err := b.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: chB.Key(), AudioDelayMs: 275}); err != nil {
		t.Fatal(err)
	}
	b.switchPlayerChannel(1, false)
	if got := b.player.audioOffsetM; got != 275 {
		t.Fatalf("channel switch kept the stale cached offset: audioOffsetM=%d, want 275", got)
	}
}

func TestWave5Lane15SwitchDropsBrowserHandoffCookies(t *testing.T) {
	a := splitNativeTestApp(t)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return newFakeNativePlayerSurface("w5-15-cookies"), nil
	})
	chA := model.Channel{model.KeyName: "A", model.KeyURL: "https://example.test/a.m3u8"}
	chB := model.Channel{model.KeyName: "B", model.KeyURL: "https://example.test/b.m3u8"}
	a.openPlayerChannelBuiltin("", chA, []model.Channel{chA, chB}, nil, 0, true, nil, false, playerStartPoint{})

	jar := newBrowserPlaybackCookieJar(nil)
	a.setBrowserHandoffCookies(a.player.channel, jar)
	if a.browserHandoffCookieJarFor(a.player.channel) != jar {
		t.Fatal("the handoff jar was not registered for the playing channel")
	}

	a.switchPlayerChannel(1, false)
	if a.player.channel.Name() != "B" {
		t.Fatalf("switch landed on %q, want B", a.player.channel.Name())
	}
	if a.playerExtra().browserCookies != nil || a.browserHandoffCookieJarFor(a.player.channel) != nil {
		t.Fatal("switching channels kept the previous channel's browser handoff jar")
	}

	// A -> B -> A must not resurrect A's dropped jar.
	a.switchPlayerChannel(1, false)
	if a.player.channel.Name() != "A" {
		t.Fatalf("switch back landed on %q, want A", a.player.channel.Name())
	}
	if a.playerExtra().browserCookies != nil {
		t.Fatal("switching back resurrected a dropped browser handoff jar")
	}
}

func TestWave5Lane15NativeSeekDeferredDuringHLSChecking(t *testing.T) {
	gate := make(chan struct{})
	gatedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
	}))
	defer gatedSrv.Close()

	a := &app{settings: defaultUISettings()}
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	defer a.appCancel()

	done := make(chan struct{})
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) {
		fn()
		close(done)
	}})

	fake := newFakeNativePlayerSurface("w5-15-hls-checking")
	a.player.loadReqID = 1
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	// Paused ready snapshot: Appleplayer suppresses unchanged paused snapshots,
	// so the probe callback itself must apply the deferred seek.
	a.player.nativeSnap = player.BackendSnapshot{State: "paused", DurationSec: 120}

	a.startNativeHLSProbe(a.playerExtra(), fake, 1, nativeHLSProbe{
		client: gatedSrv.Client(),
		url:    gatedSrv.URL + "/vod.m3u8",
	})
	a.seekPlayer(45*time.Second, 120*time.Second, false)
	if a.player.pendingSeek == nil || !a.player.pendingSeek.needsApply || a.player.pendingSeek.target != 45*time.Second {
		t.Fatalf("seek during nativeHLSChecking was dropped: %+v", a.player.pendingSeek)
	}
	if fake.seekPos != 0 {
		t.Fatalf("seek during gated nativeHLSChecking forwarded prematurely: seekPos=%v", fake.seekPos)
	}

	// Releasing the VOD playlist response must apply the deferred seek directly
	// inside the probe callback without waiting for another native snapshot.
	close(gate)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for gated native HLS VOD probe callback")
	}
	if a.playerExtra().nativeHLS != nativeHLSUnknown {
		t.Fatalf("nativeHLS after VOD probe = %v, want nativeHLSUnknown", a.playerExtra().nativeHLS)
	}
	if fake.seekPos != 45 {
		t.Fatalf("seekPos after gated VOD probe callback = %v, want 45", fake.seekPos)
	}

	// Confirmed live HLS must still reject and clear the seek.
	a.playerExtra().nativeHLS = nativeHLSLive
	a.seekPlayer(60*time.Second, 120*time.Second, false)
	if a.player.pendingSeek != nil {
		t.Fatalf("seek during nativeHLSLive was not cleared: %+v", a.player.pendingSeek)
	}
	if fake.seekPos != 45 {
		t.Fatalf("seek during nativeHLSLive unexpectedly forwarded: seekPos=%v", fake.seekPos)
	}
}
