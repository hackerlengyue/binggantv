package main

// Round 63 end-to-end regression coverage for the Wave 2 native playback
// architecture: player_window.go loads eligible live streams on the platform's
// in-process engine through the newNativePlayerSurface hook, keeps that engine
// warm across channel switches, and routes every live control (audio delay,
// tracks, filters, aspect, rate, volume) to it without an FFmpeg restart.
//
// Everything here is headless and deterministic: the surface is the in-memory
// fakeNativePlayerSurface, dispatch runs synchronously, and no test performs
// network I/O (probes and EPG lookups are gated on hasDispatcher, which stays
// false; a native-proxy session only opens a loopback listener).

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/player"
)

// round63Surface wraps the shared fake to count the two events the fake does
// not track itself: Open calls (to prove a control never restarts playback)
// and OnUpdate subscription closes (to prove a channel switch really released
// the previous telemetry subscription).
type round63Surface struct {
	*fakeNativePlayerSurface
	opens        int32
	unsubscribes int32
}

func newRound63Surface(kind string) *round63Surface {
	return &round63Surface{fakeNativePlayerSurface: newFakeNativePlayerSurface(kind)}
}

// Open counts the request and forwards it to the recording fake.
func (s *round63Surface) Open(req player.BackendOpenRequest) error {
	atomic.AddInt32(&s.opens, 1)
	return s.fakeNativePlayerSurface.Open(req)
}

// OnUpdate wraps the fake's closer so the test can observe the exact moment
// detachNativePlayback unsubscribes the old stream.
func (s *round63Surface) OnUpdate(fn func(player.BackendSnapshot)) io.Closer {
	inner := s.fakeNativePlayerSurface.OnUpdate(fn)
	return &round63Closer{inner: inner, count: &s.unsubscribes}
}

func (s *round63Surface) openCount() int { return int(atomic.LoadInt32(&s.opens)) }

func (s *round63Surface) unsubscribeCount() int {
	return int(atomic.LoadInt32(&s.unsubscribes))
}

// round63Closer counts exactly one close per subscription, even if a caller
// closes it again.
type round63Closer struct {
	inner io.Closer
	count *int32
	once  sync.Once
}

func (c *round63Closer) Close() error {
	var err error
	c.once.Do(func() {
		if c.inner != nil {
			err = c.inner.Close()
		}
		atomic.AddInt32(c.count, 1)
	})
	return err
}

// round63NoAirPlaySurface models the non-Apple engines (libmpv reports
// SupportsAirPlay false) while keeping every recording behavior of the fake.
type round63NoAirPlaySurface struct{ *round63Surface }

func (round63NoAirPlaySurface) SupportsAirPlay() bool { return false }

// round63NewApp builds the live, store-backed app these tests drive: the
// headless video-open guard is lifted and auto probes mark the UI as live, as
// a real window manager does. hasDispatcher stays false, so the asynchronous
// probe and EPG paths never start and no network is touched.
func round63NewApp(t *testing.T) *app {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.disableVideoOpen = false
	a.enableAutoProbes = true
	return a
}

// round63Channel builds a uniquely keyed live channel.
func round63Channel(name, rawURL string) model.Channel {
	ch := model.Channel{model.KeyName: name, model.KeyURL: rawURL}
	ch.EnsureKey()
	return ch
}

// round63InstallSurfaceConstructor replaces the platform engine constructor
// with one returning surf and reports how many times it was asked.
func round63InstallSurfaceConstructor(t *testing.T, surf nativePlayerSurface) *int32 {
	t.Helper()
	var constructed int32
	prev := newNativePlayerSurface
	newNativePlayerSurface = func() (nativePlayerSurface, error) {
		atomic.AddInt32(&constructed, 1)
		return surf, nil
	}
	t.Cleanup(func() { newNativePlayerSurface = prev })
	return &constructed
}

// round63InstallErrorConstructor replaces the constructor with one that
// reports err and no surface, as a platform without a usable engine does.
func round63InstallErrorConstructor(t *testing.T, err error) *int32 {
	t.Helper()
	var constructed int32
	prev := newNativePlayerSurface
	newNativePlayerSurface = func() (nativePlayerSurface, error) {
		atomic.AddInt32(&constructed, 1)
		return nil, err
	}
	t.Cleanup(func() { newNativePlayerSurface = prev })
	return &constructed
}

// round63StartNative drives the native-open planner directly, bypassing the
// loader's engine plan. The real loader hands "自动 2" / "增强播放器" to FFmpeg
// first, so this is the only way to observe the engine token those settings
// map to in PlanNativeOpenRequest without a real FFmpeg process.
func round63StartNative(a *app, opts player.StreamOptions, playTarget string) bool {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	return a.startNativePlayerPlayback(ctx, cancel, a.player.loadReqID, opts,
		playTarget, "", "", nil, "", false, true, false)
}

// The fake records behind mu; these accessors keep the assertions race-free.

func round63OpenRequest(f *fakeNativePlayerSurface) player.BackendOpenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openReq
}

func round63SurfaceStoppedClosed(f *fakeNativePlayerSurface) (stopped, closed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped, f.closed
}

func round63ListenerIDs(f *fakeNativePlayerSurface) []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]uint64, 0, len(f.listeners))
	for id := range f.listeners {
		ids = append(ids, id)
	}
	return ids
}

func round63ListenerFuncs(f *fakeNativePlayerSurface) []func(player.BackendSnapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fns := make([]func(player.BackendSnapshot), 0, len(f.listeners))
	for _, fn := range f.listeners {
		fns = append(fns, fn)
	}
	return fns
}

func round63SetPiPSupported(f *fakeNativePlayerSurface, supported bool) {
	f.mu.Lock()
	f.snapshot.PiPSupported = supported
	f.mu.Unlock()
}

func round63SetOpenErr(f *fakeNativePlayerSurface, err error) {
	f.mu.Lock()
	f.openErr = err
	f.mu.Unlock()
}

func round63PiPToggles(f *fakeNativePlayerSurface) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pipToggles
}

func round63AirPlayCalls(f *fakeNativePlayerSurface) (calls int, win *mygo.Window, rect ui.Rect) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.airplayCall, f.airplayWin, f.airplayRect
}

func round63Renders(f *fakeNativePlayerSurface) []fakeRenderCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRenderCall(nil), f.renders...)
}

// round63Setters is a consistent snapshot of every live control value the
// fake surface received.
type round63Setters struct {
	volume       float64
	muted        bool
	rate         float64
	aspectMode   int
	audioDelayMs int
	audioTrack   int
	subtitleTrk  int
	quality      bool
	frameInterp  bool
}

func round63SettersOf(f *fakeNativePlayerSurface) round63Setters {
	f.mu.Lock()
	defer f.mu.Unlock()
	return round63Setters{
		volume:       f.volume,
		muted:        f.muted,
		rate:         f.rate,
		aspectMode:   f.aspectMode,
		audioDelayMs: f.audioDelayMs,
		audioTrack:   f.audioTrack,
		subtitleTrk:  f.subtitleTrack,
		quality:      f.quality,
		frameInterp:  f.frameInterp,
	}
}

// TestRound63NativeDirectPlaybackNoFFmpeg covers the core Wave 2 rule: an
// eligible live FLV/TS/HLS stream opens directly on the in-process native
// surface with no relay session, no ui/video player, and no FFmpeg; the
// engine token follows the user's player preference.
func TestRound63NativeDirectPlaybackNoFFmpeg(t *testing.T) {
	t.Run("live-streams-open-direct-on-native-surface", func(t *testing.T) {
		a := round63NewApp(t)
		surf := newRound63Surface("test-native")
		constructed := round63InstallSurfaceConstructor(t, surf)
		if !a.isLiveUI() {
			t.Fatal("test setup: isLiveUI() is false")
		}

		cases := []struct{ name, rawURL string }{
			{"hls", "http://example.test/live/round63/hls/index.m3u8"},
			{"flv", "http://example.test/live/round63/flv/stream.flv"},
			{"ts", "http://example.test/live/round63/ts/stream.ts"},
		}
		for _, tc := range cases {
			ch := round63Channel("Direct "+tc.name, tc.rawURL)
			a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

			req := round63OpenRequest(surf.fakeNativePlayerSurface)
			if req.URL != tc.rawURL {
				t.Fatalf("%s: native Open URL = %q, want the channel URL %q", tc.name, req.URL, tc.rawURL)
			}
			if req.Engine != player.EngineAuto1 {
				t.Fatalf("%s: native Open engine = %q, want %q", tc.name, req.Engine, player.EngineAuto1)
			}
			if a.player.relaySess != nil {
				t.Fatalf("%s: direct native playback created a relay session (%q)", tc.name, a.player.relaySess.RelayMode)
			}
			if a.player.fusionAudioRelaySess != nil {
				t.Fatalf("%s: direct native playback created a fusion audio relay", tc.name)
			}
			if a.player.video != nil {
				t.Fatalf("%s: direct native playback left a ui/video player attached", tc.name)
			}
			if !a.hasNativePlayer() || a.player.nativeSurf != surf {
				t.Fatalf("%s: native surface is not the live picture path", tc.name)
			}
			if got := a.playerExtra().lastRelayMode; got != "native" {
				t.Fatalf("%s: lastRelayMode = %q, want \"native\"", tc.name, got)
			}
			if a.player.loadErr != "" {
				t.Fatalf("%s: loadErr = %q, want empty", tc.name, a.player.loadErr)
			}
		}
		if got := atomic.LoadInt32(constructed); got != 1 {
			t.Fatalf("native surface constructed %d times, want 1 warm surface reused across streams", got)
		}
		if got := surf.openCount(); got != len(cases) {
			t.Fatalf("native Open calls = %d, want %d", got, len(cases))
		}
	})

	t.Run("engine-preference-maps-onto-open-request", func(t *testing.T) {
		a := round63NewApp(t)
		surf := newRound63Surface("test-native")
		constructed := round63InstallSurfaceConstructor(t, surf)

		cases := []struct{ setting, want string }{
			{"自动 1", player.EngineAuto1},
			{"自动 2", player.EngineAuto2},
			{"增强播放器", player.EngineKSPlayer},
			{"系统播放器", player.EngineAVPlayer},
		}
		const streamURL = "http://example.test/live/round63/engine-preference.m3u8"
		for _, tc := range cases {
			a.settings.defaultPlayer = tc.setting
			if got := player.EnginePreferenceFromSetting(tc.setting); got != tc.want {
				t.Fatalf("EnginePreferenceFromSetting(%q) = %q, want %q", tc.setting, got, tc.want)
			}
			opts := player.StreamOptions{URL: streamURL}
			if !round63StartNative(a, opts, streamURL) {
				t.Fatalf("%q: startNativePlayerPlayback declined an eligible live stream", tc.setting)
			}
			req := round63OpenRequest(surf.fakeNativePlayerSurface)
			if req.Engine != tc.want {
				t.Fatalf("%q: Open engine = %q, want %q", tc.setting, req.Engine, tc.want)
			}
			if req.URL != streamURL {
				t.Fatalf("%q: Open URL = %q, want %q", tc.setting, req.URL, streamURL)
			}
			if a.player.relaySess != nil {
				t.Fatalf("%q: native open created a relay session (%q)", tc.setting, a.player.relaySess.RelayMode)
			}
			if a.player.video != nil {
				t.Fatalf("%q: native open left a ui/video player attached", tc.setting)
			}
		}
		if got := atomic.LoadInt32(constructed); got != 1 {
			t.Fatalf("native surface constructed %d times, want 1 warm surface", got)
		}
		if got := surf.openCount(); got != len(cases) {
			t.Fatalf("native Open calls = %d, want %d", got, len(cases))
		}
	})
}

// TestRound63NativeProxyRelayForCustomProxyAndCredentials covers the one
// exception to direct native opens: a custom proxy, a system-proxy bypass, or
// origin-scoped credentials must flow through the zero-FFmpeg loopback proxy.
// The native engine then opens the session's LocalURL, never the origin.
func TestRound63NativeProxyRelayForCustomProxyAndCredentials(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(model.Channel)
	}{
		{
			name: "custom-http-proxy",
			mutate: func(ch model.Channel) {
				ch[model.KeyHTTPProxy] = "http://127.0.0.1:18080"
			},
		},
		{
			name: "authorization-header",
			mutate: func(ch model.Channel) {
				ch[model.KeyHTTPHeader] = "Authorization: Bearer round63-secret"
			},
		},
		{
			name: "cookie-header",
			mutate: func(ch model.Channel) {
				ch[model.KeyHTTPHeader] = "Cookie: sid=round63"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := round63NewApp(t)
			surf := newRound63Surface("test-native")
			constructed := round63InstallSurfaceConstructor(t, surf)

			ch := round63Channel("Proxied "+tc.name, "http://example.test/live/round63/proxied/index.m3u8")
			tc.mutate(ch)
			a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

			sess := a.player.relaySess
			if sess == nil {
				t.Fatal("a proxy/credentialed native load did not start a native-proxy session")
			}
			if sess.RelayMode != "native-proxy" {
				t.Fatalf("relay mode = %q, want \"native-proxy\" (zero FFmpeg)", sess.RelayMode)
			}
			if sess.LocalURL == "" {
				t.Fatal("native-proxy session has no LocalURL")
			}
			req := round63OpenRequest(surf.fakeNativePlayerSurface)
			if req.URL != sess.LocalURL {
				t.Fatalf("native Open URL = %q, want the session LocalURL %q", req.URL, sess.LocalURL)
			}
			if req.URL == ch.URL() {
				t.Fatal("native Open reached the origin directly instead of the loopback proxy")
			}
			// The proxy owns UA/Referer/headers now; replaying them would put the
			// credentials on the engine's direct request as well.
			if req.UserAgent != "" || req.Referer != "" || len(req.Headers) != 0 {
				t.Fatalf("native Open replayed origin identity through the proxy: ua=%q ref=%q headers=%v",
					req.UserAgent, req.Referer, req.Headers)
			}
			if !a.hasNativePlayer() {
				t.Fatal("native surface is not the live picture path")
			}
			if a.player.video != nil {
				t.Fatal("native-proxy playback left a ui/video player attached")
			}
			if a.player.fusionAudioRelaySess != nil {
				t.Fatal("native-proxy playback started a fusion audio relay")
			}
			if got := atomic.LoadInt32(constructed); got != 1 {
				t.Fatalf("native surface constructed %d times, want 1", got)
			}
			if got := surf.openCount(); got != 1 {
				t.Fatalf("native Open calls = %d, want 1", got)
			}
		})
	}
}

// TestRound63NativeChannelSwitchStopsNotClosesAndWindowCloseCloses pins the
// P0-1 lifecycle: a channel switch stops and unsubscribes the engine but keeps
// it warm, while only a full player-window close closes and drops it.
func TestRound63NativeChannelSwitchStopsNotClosesAndWindowCloseCloses(t *testing.T) {
	a := round63NewApp(t)
	surf := newRound63Surface("test-native")
	constructed := round63InstallSurfaceConstructor(t, surf)

	chA := round63Channel("Switch A", "http://example.test/live/round63/switch-a.m3u8")
	chB := round63Channel("Switch B", "http://example.test/live/round63/switch-b.m3u8")
	a.openChannelInPlayerFromConfig("", chA, []model.Channel{chA, chB}, 0)

	reqA := a.player.loadReqID
	idsA := round63ListenerIDs(surf.fakeNativePlayerSurface)
	if len(idsA) != 1 {
		t.Fatalf("after opening A: native subscriptions = %d, want 1", len(idsA))
	}
	if stopped, closed := round63SurfaceStoppedClosed(surf.fakeNativePlayerSurface); stopped || closed {
		t.Fatalf("after opening A: surface stopped=%v closed=%v, want a fresh warm engine", stopped, closed)
	}
	if got := surf.unsubscribeCount(); got != 0 {
		t.Fatalf("after opening A: unsubscribes = %d, want 0", got)
	}

	a.switchPlayerChannel(1, false)

	if got := a.player.loadReqID; got == reqA {
		t.Fatalf("channel switch did not advance loadReqID (%d)", reqA)
	}
	if got := atomic.LoadInt32(constructed); got != 1 {
		t.Fatalf("channel switch rebuilt the native surface %d times, want the warm engine reused", got)
	}
	stopped, closed := round63SurfaceStoppedClosed(surf.fakeNativePlayerSurface)
	if !stopped {
		t.Fatal("channel switch did not Stop the previous stream on the native surface")
	}
	if closed {
		t.Fatal("channel switch closed the native surface; it must stay warm for the next channel")
	}
	idsB := round63ListenerIDs(surf.fakeNativePlayerSurface)
	if len(idsB) != 1 {
		t.Fatalf("after switching to B: native subscriptions = %d, want 1 (A's unsub closed, B's opened)", len(idsB))
	}
	if idsA[0] == idsB[0] {
		t.Fatalf("after switching to B: subscription id %d survived, want A's callback unsubscribed", idsA[0])
	}
	if got := surf.unsubscribeCount(); got != 1 {
		t.Fatalf("after switching: unsubscribes = %d, want exactly A's subscription closed", got)
	}
	if req := round63OpenRequest(surf.fakeNativePlayerSurface); req.URL != chB.URL() {
		t.Fatalf("after switching: last Open URL = %q, want B's %q", req.URL, chB.URL())
	}
	if a.player.relaySess != nil {
		t.Fatalf("after switching: relay session exists (%q)", a.player.relaySess.RelayMode)
	}

	// A full player-window close is the only teardown allowed to close it.
	wm := &windowManager{app: a}
	win := &mygo.Window{}
	wm.playerWin = win
	wm.handlePlayerWindowClosed(win)

	_, closed = round63SurfaceStoppedClosed(surf.fakeNativePlayerSurface)
	if !closed {
		t.Fatal("closing the player window did not Close the native surface")
	}
	if a.player.nativeSurf != nil {
		t.Fatalf("closing the player window left nativeSurf = %#v, want nil", a.player.nativeSurf)
	}
	if a.player.nativeUnsub != nil {
		t.Fatal("closing the player window left the native subscription open")
	}
	if a.player.nativeActive {
		t.Fatal("closing the player window left the native engine marked active")
	}
	if got := round63ListenerIDs(surf.fakeNativePlayerSurface); len(got) != 0 {
		t.Fatalf("closing the player window left %d native subscriptions, want 0", len(got))
	}
	if got := surf.unsubscribeCount(); got != 2 {
		t.Fatalf("unsubscribes = %d, want 2 (A on switch, B on close)", got)
	}
}

// TestRound63NativeStaleSnapshotIgnoredAfterSwitch covers the reqID + surface
// identity guard: a snapshot queued from channel A's subscription must not
// touch channel B's snapshot, metrics, error state, or fallback flag.
func TestRound63NativeStaleSnapshotIgnoredAfterSwitch(t *testing.T) {
	a := round63NewApp(t)
	surf := newRound63Surface("test-native")
	round63InstallSurfaceConstructor(t, surf)

	chA := round63Channel("Stale A", "http://example.test/live/round63/stale-a.m3u8")
	chB := round63Channel("Stale B", "http://example.test/live/round63/stale-b.m3u8")
	a.openChannelInPlayerFromConfig("", chA, []model.Channel{chA, chB}, 0)
	reqA := a.player.loadReqID
	oldCallbacks := round63ListenerFuncs(surf.fakeNativePlayerSurface)
	if len(oldCallbacks) != 1 {
		t.Fatalf("channel A subscriptions = %d, want 1", len(oldCallbacks))
	}

	a.switchPlayerChannel(1, false)
	reqB := a.player.loadReqID
	if reqB == reqA {
		t.Fatalf("channel switch did not advance loadReqID (%d)", reqA)
	}

	bSnap := player.BackendSnapshot{
		State:          "playing",
		ActiveEngine:   "ksplayer",
		HardwareDecode: true,
		Width:          1280,
		Height:         720,
		FPS:            30,
		BitrateBps:     3_500_000,
		BytesRead:      2 << 20,
	}
	a.applyNativeSnapshot(surf, reqB, bSnap)
	if a.player.nativeSnap.State != "playing" || a.player.nativeSnap.Width != 1280 {
		t.Fatalf("channel B snapshot not applied: %+v", a.player.nativeSnap)
	}
	metricsB := a.player.metrics
	if metricsB == nil || metricsB.Width != 1280 || metricsB.VideoBitrate != 3_500_000 {
		t.Fatalf("channel B metrics = %+v, want the applied snapshot", metricsB)
	}
	if a.player.loadErr != "" {
		t.Fatalf("channel B loadErr = %q, want empty", a.player.loadErr)
	}

	stale := player.BackendSnapshot{
		State:        "failed",
		ActiveEngine: "avplayer",
		Error:        "channel A decoder died",
		Width:        640,
		Height:       360,
		FPS:          5,
		BitrateBps:   120_000,
		BytesRead:    4096,
	}
	// A snapshot emitted just before the switch can still reach the old
	// closure through a queued UI dispatch.
	for _, fn := range oldCallbacks {
		fn(stale)
	}
	// And the guard must hold even if applyNativeSnapshot is reached directly
	// with A's request id.
	a.applyNativeSnapshot(surf, reqA, stale)

	if got := a.player.loadReqID; got != reqB {
		t.Fatalf("stale snapshot changed loadReqID: %d -> %d", reqB, got)
	}
	if a.player.nativeSnap.State != "playing" || a.player.nativeSnap.Width != 1280 ||
		a.player.nativeSnap.Height != 720 || a.player.nativeSnap.FPS != 30 {
		t.Fatalf("stale channel A snapshot clobbered channel B's nativeSnap: %+v", a.player.nativeSnap)
	}
	if a.player.metrics != metricsB {
		t.Fatalf("stale snapshot replaced channel B's metrics pointer %p with %p", metricsB, a.player.metrics)
	}
	if a.player.metrics.Width != 1280 || a.player.metrics.VideoBitrate != 3_500_000 {
		t.Fatalf("stale snapshot rewrote channel B's metrics: %+v", a.player.metrics)
	}
	if a.player.loadErr != "" {
		t.Fatalf("stale failure snapshot set loadErr = %q on channel B", a.player.loadErr)
	}
	if a.player.nativeFallbackToRelay {
		t.Fatal("stale failure snapshot pinned channel B to the relay")
	}
	if !a.player.nativeActive {
		t.Fatal("stale snapshot detached the live native engine")
	}
}

// TestRound63NativeLiveControlsZeroRestart proves every mid-playback control
// reaches the warm engine in place: one Open for the whole session, no reload,
// no relay session, and every setter observed by the fake.
func TestRound63NativeLiveControlsZeroRestart(t *testing.T) {
	a := round63NewApp(t)
	surf := newRound63Surface("test-native")
	constructed := round63InstallSurfaceConstructor(t, surf)

	ch := round63Channel("Live Controls", "http://example.test/live/round63/controls.m3u8")
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	reqID := a.player.loadReqID

	// Two audio and two embedded subtitle tracks with the backend's real
	// stream ids, as the engine reports them into the HUD metrics.
	a.player.metrics = &player.StreamMetrics{
		Width: 1920, Height: 1080, FPS: 25, VideoBitrate: 4_000_000,
		AudioTracks: []player.TrackItem{
			{Index: 11, Title: "普通话"},
			{Index: 12, Title: "英语"},
		},
		SubtitleTracks: []player.TrackItem{
			{Index: 21, Title: "中文"},
			{Index: 22, Title: "English"},
		},
	}

	// Audio delay + HomePod mode: the fixed -200 ms compensation is applied
	// live, then a plain reset returns the engine to zero.
	a.player.audioOffsetM = 250
	a.settings.homePodMode = true
	applied, effective := applyLiveAudioDelay(a.activeNativeSurface(), a.player.audioOffsetM, a.settings.homePodMode)
	if !applied || effective != 50 {
		t.Fatalf("applyLiveAudioDelay(HomePod) = (%v, %d), want (true, 50)", applied, effective)
	}
	if got := round63SettersOf(surf.fakeNativePlayerSurface).audioDelayMs; got != 50 {
		t.Fatalf("surface audio delay = %d ms, want 50", got)
	}
	a.player.audioOffsetM = 0
	a.settings.homePodMode = false
	if applied, effective = applyLiveAudioDelay(a.activeNativeSurface(), 0, false); !applied || effective != 0 {
		t.Fatalf("applyLiveAudioDelay(reset) = (%v, %d), want (true, 0)", applied, effective)
	}

	// Audio track: menu index 1 maps to backend stream id 12.
	a.player.audioTrackIdx = 1
	a.player.audioTrackExplicit = true
	if !applyLiveAudioTrack(a.activeNativeSurface(), a.nativeAudioTrackID(1)) {
		t.Fatal("applyLiveAudioTrack reported no native surface")
	}
	if got := round63SettersOf(surf.fakeNativePlayerSurface).audioTrack; got != 12 {
		t.Fatalf("surface audio track = %d, want 12", got)
	}

	// Embedded subtitle track: menu index 0 maps to backend stream id 21.
	a.player.subtitleMode = 1
	a.player.subTrackIdx = 0
	if !applyLiveSubtitleTrack(a.activeNativeSurface(), a.nativeSubtitleTrackID(0)) {
		t.Fatal("applyLiveSubtitleTrack reported no native surface")
	}
	if got := round63SettersOf(surf.fakeNativePlayerSurface).subtitleTrk; got != 21 {
		t.Fatalf("surface subtitle track = %d, want 21", got)
	}

	// Quality enhance and frame interpolation toggle in place, both ways.
	if !applyLiveVideoEffects(a.activeNativeSurface(), true, true) {
		t.Fatal("applyLiveVideoEffects reported no native surface")
	}
	if got := round63SettersOf(surf.fakeNativePlayerSurface); !got.quality || !got.frameInterp {
		t.Fatalf("surface filters after enable = quality:%v frameInterp:%v, want both true", got.quality, got.frameInterp)
	}
	if !applyLiveVideoEffects(a.activeNativeSurface(), false, false) {
		t.Fatal("applyLiveVideoEffects reported no native surface on disable")
	}
	if got := round63SettersOf(surf.fakeNativePlayerSurface); got.quality || got.frameInterp {
		t.Fatalf("surface filters after disable = quality:%v frameInterp:%v, want both false", got.quality, got.frameInterp)
	}

	// Aspect mode and rate, exactly as the gear menu applies them.
	a.player.aspectIdx = 3 // 4:3
	a.activeNativeSurface().SetAspectMode(a.player.aspectIdx)
	a.player.rateIdx = 4 // rateValues[4] = 1.5
	a.activeNativeSurface().SetRate(rateValues[a.player.rateIdx])

	// Volume and mute travel through the app's audio path.
	a.player.volume = 0.42
	a.applyPlayerAudio(true, false)
	a.player.muted = true
	a.applyPlayerAudio(false, true)

	got := round63SettersOf(surf.fakeNativePlayerSurface)
	if got.aspectMode != 3 {
		t.Fatalf("surface aspect mode = %d, want 3", got.aspectMode)
	}
	if got.rate != rateValues[4] || got.rate != 1.5 {
		t.Fatalf("surface rate = %v, want %v", got.rate, rateValues[4])
	}
	if got.volume != 0.42 {
		t.Fatalf("surface volume = %v, want 0.42", got.volume)
	}
	if !got.muted {
		t.Fatal("surface mute was not applied")
	}
	if got.audioDelayMs != 0 {
		t.Fatalf("surface audio delay after reset = %d ms, want 0", got.audioDelayMs)
	}

	// ZERO restarts: the same Open, request id, warm surface, and no relay.
	if got := surf.openCount(); got != 1 {
		t.Fatalf("native Open calls = %d, want 1 (a live control restarted playback)", got)
	}
	if got := atomic.LoadInt32(constructed); got != 1 {
		t.Fatalf("native surface constructed %d times, want 1", got)
	}
	if a.player.loadReqID != reqID {
		t.Fatalf("loadReqID changed %d -> %d; a live control triggered a reload", reqID, a.player.loadReqID)
	}
	if a.player.relaySess != nil {
		t.Fatalf("a live control started a relay session (%q)", a.player.relaySess.RelayMode)
	}
	if a.player.video != nil {
		t.Fatal("a live control attached a ui/video player")
	}
	if a.player.loadErr != "" {
		t.Fatalf("live controls produced loadErr = %q", a.player.loadErr)
	}
}

// TestRound63NativeFailureFallsBackToRelayOnce covers both failure shapes:
// a constructor that reports ErrUnsupported (or an Open that fails) pins this
// load to the relay exactly once, and a fatal engine snapshot sets the flag,
// tears the live path down, and cannot re-trigger itself.
func TestRound63NativeFailureFallsBackToRelayOnce(t *testing.T) {
	t.Run("constructor-unsupported-falls-back-once", func(t *testing.T) {
		a := round63NewApp(t)
		constructed := round63InstallErrorConstructor(t, errors.ErrUnsupported)

		opts := player.StreamOptions{URL: "http://example.test/live/round63/unsupported.m3u8"}
		if round63StartNative(a, opts, opts.URL) {
			t.Fatal("startNativePlayerPlayback succeeded without a native engine")
		}
		if !a.player.nativeFallbackToRelay {
			t.Fatal("ErrUnsupported did not pin the load to the relay")
		}
		if a.player.nativeSurf != nil {
			t.Fatalf("failed constructor left nativeSurf = %#v", a.player.nativeSurf)
		}
		if got := atomic.LoadInt32(constructed); got != 1 {
			t.Fatalf("constructor called %d times, want 1", got)
		}

		// The pinned flag short-circuits before another constructor call, so a
		// fallback cannot loop on a broken engine.
		second := player.StreamOptions{URL: "http://example.test/live/round63/unsupported-2.m3u8"}
		if round63StartNative(a, second, second.URL) {
			t.Fatal("second startNativePlayerPlayback succeeded after fallback")
		}
		if got := atomic.LoadInt32(constructed); got != 1 {
			t.Fatalf("constructor called %d times after the fallback, want no retry", got)
		}
		if !a.player.nativeFallbackToRelay {
			t.Fatal("fallback flag was cleared without an explicit reset")
		}
	})

	t.Run("open-error-releases-surface-and-falls-back", func(t *testing.T) {
		a := round63NewApp(t)
		surf := newRound63Surface("test-native")
		round63SetOpenErr(surf.fakeNativePlayerSurface, errors.ErrUnsupported)
		constructed := round63InstallSurfaceConstructor(t, surf)

		opts := player.StreamOptions{URL: "http://example.test/live/round63/open-error.m3u8"}
		if round63StartNative(a, opts, opts.URL) {
			t.Fatal("startNativePlayerPlayback accepted a stream the surface could not Open")
		}
		if !a.player.nativeFallbackToRelay {
			t.Fatal("a failed native Open did not pin the load to the relay")
		}
		if a.player.nativeSurf != nil {
			t.Fatal("a failed native Open left the unusable surface attached")
		}
		if a.player.nativeActive {
			t.Fatal("a failed native Open left the engine marked active")
		}
		if a.player.relaySess != nil {
			t.Fatal("a failed native Open left a relay session behind")
		}
		if _, closed := round63SurfaceStoppedClosed(surf.fakeNativePlayerSurface); !closed {
			t.Fatal("a failed native Open did not Close the unusable surface")
		}
		if got := atomic.LoadInt32(constructed); got != 1 {
			t.Fatalf("constructor called %d times, want 1", got)
		}
	})

	t.Run("failed-snapshot-falls-back-without-looping", func(t *testing.T) {
		a := round63NewApp(t)
		// "系统播放器" keeps handlePlaybackFailure's FFmpeg escalation stages out
		// of this test: the failure lands in the terminal state synchronously,
		// with no relay goroutine and no network.
		a.settings.defaultPlayer = "系统播放器"
		surf := newRound63Surface("test-native")
		constructed := round63InstallSurfaceConstructor(t, surf)

		ch := round63Channel("Snapshot Failure", "http://example.test/live/round63/failed.m3u8")
		a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
		req := a.player.loadReqID
		if !a.hasNativePlayer() {
			t.Fatal("test setup: the native engine is not active")
		}

		surf.emit(player.BackendSnapshot{
			State:        "failed",
			ActiveEngine: "avplayer",
			Error:        "解码失败",
		})

		if !a.player.nativeFallbackToRelay {
			t.Fatal("a failed native snapshot did not pin the load to the relay")
		}
		if a.player.loadErr != "解码失败" {
			t.Fatalf("loadErr = %q, want the engine error", a.player.loadErr)
		}
		if a.player.nativeActive {
			t.Fatal("a failed native snapshot left the engine marked active")
		}
		if a.player.nativeSurf != surf {
			t.Fatal("a failed snapshot closed the surface; it must stay warm for an explicit retry")
		}
		if _, closed := round63SurfaceStoppedClosed(surf.fakeNativePlayerSurface); closed {
			t.Fatal("a failed snapshot closed the warm surface")
		}
		if got := round63ListenerIDs(surf.fakeNativePlayerSurface); len(got) != 0 {
			t.Fatalf("a failed snapshot left %d native subscriptions", len(got))
		}
		if got := a.player.loadReqID; got != req+1 {
			t.Fatalf("terminal failure advanced loadReqID to %d, want %d", got, req+1)
		}

		// No re-trigger: the subscription is gone, and a late direct call with
		// the old request id is rejected by the guard.
		surf.emit(player.BackendSnapshot{State: "failed", Error: "解码失败"})
		a.applyNativeSnapshot(surf, req, player.BackendSnapshot{State: "failed", Error: "解码失败"})
		if got := a.player.loadReqID; got != req+1 {
			t.Fatalf("replayed failure advanced loadReqID again: %d", got)
		}
		if a.player.loadErr != "解码失败" {
			t.Fatalf("replayed failure rewrote loadErr = %q", a.player.loadErr)
		}
		if !a.player.nativeFallbackToRelay {
			t.Fatal("replayed failure cleared the fallback flag")
		}

		// A further native attempt is refused before constructing, so the
		// failure path cannot loop.
		opts := player.StreamOptions{URL: ch.URL()}
		if round63StartNative(a, opts, opts.URL) {
			t.Fatal("native playback restarted after a fatal snapshot")
		}
		if got := atomic.LoadInt32(constructed); got != 1 {
			t.Fatalf("constructor called %d times after failure, want no retry", got)
		}
	})
}

// TestRound63NativePiPAndAirPlayRouting covers the window affordances: native
// PiP when the surface reports it can, the mini-window fallback otherwise, the
// measured AirPlay anchor, and the cast menu that offers AirPlay only on
// surfaces that support it.
func TestRound63NativePiPAndAirPlayRouting(t *testing.T) {
	a := round63NewApp(t)
	surf := newRound63Surface("test-native")
	round63InstallSurfaceConstructor(t, surf)
	round63SetPiPSupported(surf.fakeNativePlayerSurface, true)

	ch := round63Channel("PiP AirPlay", "http://example.test/live/round63/pip-airplay.m3u8")
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	win := &mygo.Window{}
	a.dispatchMu.Lock()
	a.playerWinFn = func() *mygo.Window { return win }
	a.dispatchMu.Unlock()
	t.Cleanup(func() {
		a.dispatchMu.Lock()
		a.playerWinFn = nil
		a.dispatchMu.Unlock()
	})

	const winW, winH = 1280, 800
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, winW, winH)
	view.Frame()

	anchor := a.player.nativeAirPlayRect
	if anchor == (ui.Rect{}) {
		t.Fatal("rendering the player did not measure the cast button anchor")
	}
	if anchor.W != airPlayAnchorMinW || anchor.H != airPlayAnchorMinH {
		t.Fatalf("AirPlay anchor size = %v×%v, want the pw-cast button's %d×%d",
			anchor.W, anchor.H, airPlayAnchorMinW, airPlayAnchorMinH)
	}
	if anchor.X < 0 || anchor.Y < 0 || anchor.X+anchor.W > winW || anchor.Y+anchor.H > winH {
		t.Fatalf("AirPlay anchor %#v is outside the %d×%d window", anchor, winW, winH)
	}

	// PiP-capable surface: the P shortcut / menu item toggles native PiP.
	a.togglePlayerPiP()
	if got := round63PiPToggles(surf.fakeNativePlayerSurface); got != 1 {
		t.Fatalf("TogglePiP calls = %d, want 1", got)
	}
	if a.player.miniMode {
		t.Fatal("native PiP also entered the mini-window fallback")
	}

	// The surface stops reporting PiP readiness: the same action falls back to
	// the floating mini window without calling TogglePiP again.
	round63SetPiPSupported(surf.fakeNativePlayerSurface, false)
	a.togglePlayerPiP()
	if got := round63PiPToggles(surf.fakeNativePlayerSurface); got != 1 {
		t.Fatalf("TogglePiP calls = %d after readiness was lost, want 1", got)
	}
	if !a.player.miniMode {
		t.Fatal("a PiP-incapable surface did not fall back to mini mode")
	}
	a.player.miniMode = false

	// Restore PiP support and re-render: losing it removes the PiP toolbar
	// button and shifts the cast button, so the anchor must be re-measured from
	// the layout the cast menu actually opens over.
	round63SetPiPSupported(surf.fakeNativePlayerSurface, true)
	view.Frame()
	anchor = a.player.nativeAirPlayRect
	if anchor.W != airPlayAnchorMinW || anchor.H != airPlayAnchorMinH {
		t.Fatalf("AirPlay anchor after re-render = %v×%v, want %d×%d",
			anchor.W, anchor.H, airPlayAnchorMinW, airPlayAnchorMinH)
	}

	// AirPlay-supporting surface: the cast menu offers both routes, and choosing
	// AirPlay hands the measured anchor and the live player window to the
	// surface's picker.
	if err := view.Click("投电视"); err != nil {
		t.Fatalf("clicking the cast button: %v", err)
	}
	menu := view.Menu()
	if !slices.Contains(menu, "AirPlay 投屏") {
		t.Fatalf("cast menu on an AirPlay surface = %q, want an AirPlay 投屏 item", menu)
	}
	if !slices.Contains(menu, "DLNA 投电视") {
		t.Fatalf("cast menu on an AirPlay surface = %q, want the DLNA fallback item", menu)
	}
	if err := view.ChooseMenuItem("AirPlay 投屏"); err != nil {
		t.Fatalf("choosing AirPlay 投屏: %v", err)
	}
	calls, gotWin, gotRect := round63AirPlayCalls(surf.fakeNativePlayerSurface)
	if calls != 1 {
		t.Fatalf("ShowAirPlay calls = %d, want 1", calls)
	}
	if gotWin != win {
		t.Fatalf("ShowAirPlay window = %p, want the live player window %p", gotWin, win)
	}
	// The picker is anchored to the rect the player measured for the cast
	// button, not to an arbitrary corner.
	if liveAnchor := a.player.nativeAirPlayRect; gotRect != liveAnchor {
		t.Fatalf("ShowAirPlay anchor = %#v, want the live measured cast anchor %#v", gotRect, liveAnchor)
	}
	if gotRect.W != airPlayAnchorMinW || gotRect.H != airPlayAnchorMinH {
		t.Fatalf("ShowAirPlay anchor size = %v×%v, want %d×%d",
			gotRect.W, gotRect.H, airPlayAnchorMinW, airPlayAnchorMinH)
	}
	a.player.dlnaModalOpen = false

	// AirPlay-incapable surface (libmpv): the cast menu does not offer AirPlay,
	// the click goes straight to DLNA, and the picker is never shown.
	a.player.nativeSurf = round63NoAirPlaySurface{surf}
	view2 := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, winW, winH)
	view2.Frame()
	if err := view2.Click("投电视"); err != nil {
		t.Fatalf("clicking the cast button on a non-AirPlay surface: %v", err)
	}
	if menu := view2.Menu(); menu != nil {
		t.Fatalf("non-AirPlay cast menu = %q, want no menu", menu)
	}
	if calls, _, _ := round63AirPlayCalls(surf.fakeNativePlayerSurface); calls != 1 {
		t.Fatalf("ShowAirPlay calls = %d on a non-AirPlay surface, want unchanged 1", calls)
	}
	if !a.player.dlnaModalOpen {
		t.Fatal("a non-AirPlay cast click did not open the DLNA route")
	}
	a.player.dlnaModalOpen = false
}

// TestRound63NativeHUDTelemetryAndPolishRender renders the player window with
// a mocked native snapshot and checks the APTV HUD polish: the stable 网速
// readout, engine/hardware badge, dropped frames, buffering capsule, and the
// EPG title inside the center live pill.
func TestRound63NativeHUDTelemetryAndPolishRender(t *testing.T) {
	a := round63NewApp(t)
	a.settings.showChannelInfo = true
	surf := newRound63Surface("test-native")
	round63InstallSurfaceConstructor(t, surf)

	ch := round63Channel("CCTV-1 综合", "http://example.test/live/round63/hud.m3u8")
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	reqID := a.player.loadReqID

	snap := player.BackendSnapshot{
		State:             "playing",
		ActiveEngine:      "ksplayer",
		HardwareDecode:    true,
		Width:             1920,
		Height:            1080,
		FPS:               25,
		BitrateBps:        4_200_000,
		BytesRead:         2 << 20,
		DroppedFrames:     7,
		BufferingProgress: 42,
		VideoCodec:        "hevc",
		AudioCodec:        "aac",
		AudioChannels:     2,
		AudioLayout:       "stereo",
		AudioSampleRate:   48000,
	}
	a.applyNativeSnapshot(surf, reqID, snap)

	now := time.Now()
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{
			{Title: "新闻联播", Start: now.Add(-10 * time.Minute), Stop: now.Add(50 * time.Minute)},
			{Title: "焦点访谈", Start: now.Add(50 * time.Minute), Stop: now.Add(80 * time.Minute)},
		},
	}

	// Feed the native speed tracker a second, larger counter reading one second
	// later so the HUD has a real, steady throughput value to display.
	a.player.nativeSnap.BytesRead = 5 << 20
	speed := a.currentPlayerDisplaySpeedBps(now.Add(2 * time.Second))
	if speed <= 0 {
		t.Fatalf("native speed tracker returned %v B/s, want a positive rate", speed)
	}
	speedText := player.FormatNetworkSpeed(speed)

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	view.Frame()

	checks := []string{
		"码率",
		"网速",
		speedText,
		"丢帧 7",
		"正在缓冲",
		"42%",
		"1920 × 1080",
		"25 FPS",
		"4.20M",
		"新闻联播",
		"LIVE",
	}
	for _, want := range checks {
		if !view.HasText(want) {
			t.Fatalf("player HUD is missing %q; texts:\n%s", want, strings.Join(view.Texts(), "\n"))
		}
	}

	// The picture itself renders through the native surface, not ui/video.
	rendered := false
	for _, call := range round63Renders(surf.fakeNativePlayerSurface) {
		if call.key == "pw-native-surface" && call.aspectIdx == 0 {
			rendered = true
			break
		}
	}
	if !rendered {
		t.Fatalf("player did not render through the native surface: %#v", round63Renders(surf.fakeNativePlayerSurface))
	}

	// The 网速 readout is sampled on a one-second cadence: a second frame
	// inside the same second must show the same value, not jitter.
	view.Frame()
	if !view.HasText(speedText) {
		t.Fatalf("steady 网速 sample %q disappeared on the next frame; texts:\n%s",
			speedText, strings.Join(view.Texts(), "\n"))
	}
}

// TestRound63Permanent404FastFailsWithoutEngineRetry reproduces the AUDIT-8
// defect: a dead channel (HTTP 404) must reach the terminal error without
// spending the engine fallback ladder or opening a relay session, even when
// the human-readable error text itself never mentions the status.
func TestRound63Permanent404FastFailsWithoutEngineRetry(t *testing.T) {
	a := round63NewApp(t)
	surf := newRound63Surface("test-native")
	constructed := round63InstallSurfaceConstructor(t, surf)

	ch := round63Channel("404 频道", "http://example.test/live/round63/gone.m3u8")
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	if !a.hasNativePlayer() {
		t.Fatal("test setup: the native engine is not active")
	}
	req := a.player.loadReqID
	opensBefore := surf.openCount()

	// "自动 2" would normally restart playback through the system engine on any
	// native failure; only the snapshot's 404 status marks it permanent.
	a.settings.defaultPlayer = "自动 2"
	surf.emit(player.BackendSnapshot{
		State:        "failed",
		ActiveEngine: "ksplayer",
		HTTPStatus:   http.StatusNotFound,
		Error:        "解码失败",
	})

	if got := atomic.LoadInt32(constructed); got != 1 {
		t.Fatalf("engine constructor called %d times for a 404, want 1 (no retry)", got)
	}
	if got := surf.openCount(); got != opensBefore {
		t.Fatalf("surface reopened %d times for a 404, want 0", got-opensBefore)
	}
	if a.player.triedSystemFallback || a.player.triedEnhancedFallback || a.player.triedCompatTranscode {
		t.Fatalf("404 spent the fallback ladder: system=%v enhanced=%v compat=%v",
			a.player.triedSystemFallback, a.player.triedEnhancedFallback, a.player.triedCompatTranscode)
	}
	if a.player.relaySess != nil {
		t.Fatal("404 opened a relay session")
	}
	if a.player.loadErr != "解码失败" {
		t.Fatalf("loadErr = %q, want the engine error preserved", a.player.loadErr)
	}
	if a.player.loading || a.player.playing {
		t.Fatalf("terminal 404 left loading=%v playing=%v", a.player.loading, a.player.playing)
	}
	if got := a.player.loadReqID; got != req+1 {
		t.Fatalf("terminal 404 ended at request id %d, want %d", got, req+1)
	}
}

// TestRound63NativeCatchupEOFAdvancesPerRequest reproduces the AUDIT-8 defect:
// the catch-up EOF guard was not re-armed when the next programme attached, so
// programme 2 sat at its own EOF forever. Each programme's attach must reset
// the per-request marker so its own EOF fires again.
func TestRound63NativeCatchupEOFAdvancesPerRequest(t *testing.T) {
	a := round63NewApp(t)
	surf := newRound63Surface("test-native")
	round63InstallSurfaceConstructor(t, surf)

	now := time.Now().Truncate(time.Minute)
	prog1 := epg.Programme{Title: "节目一", Start: now.Add(-3 * time.Hour), Stop: now.Add(-2 * time.Hour)}
	prog2 := epg.Programme{Title: "节目二", Start: now.Add(-2 * time.Hour), Stop: now.Add(-time.Hour)}
	prog3 := epg.Programme{Title: "节目三", Start: now.Add(-time.Hour), Stop: now.Add(-30 * time.Minute)}

	ch := model.Channel{
		model.KeyName:          "CCTV-1 回看",
		model.KeyURL:           "http://example.test/live/round63/catchup.m3u8",
		model.KeyCatchup:       "default",
		model.KeyCatchupSource: "http://example.test/catchup/round63.m3u8?start=${(b)yyyyMMddHHmmss}&end=${(e)yyyyMMddHHmmss}",
	}
	ch.EnsureKey()
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{prog1, prog2, prog3}}

	if !a.startCatchupPlaybackWithEffectiveStop(prog1, prog1.Stop) {
		t.Fatal("initial catch-up playback did not start")
	}
	if !a.hasNativePlayer() {
		t.Fatal("test setup: catch-up did not open on the native engine")
	}
	if lb := a.player.lookback; lb == nil || lb.ProgramTitle != prog1.Title {
		t.Fatalf("lookback = %+v, want programme 1", a.player.lookback)
	}
	req1 := a.player.loadReqID
	opens1 := surf.openCount()

	// Drive the native watchdog directly instead of the whole player chrome:
	// Tester.Frame settles repeated frames, and the fake keeps reporting the
	// last emitted snapshot, so a full-canvas render would replay the stale
	// EOF into the freshly attached programme. The watchdog is the exact
	// production path under test.
	watch := ui.NewTester(func(c *ui.Context) {
		a.updateNativePlaybackWatchdogs(c, a.playerExtra(), 0)
	}, 960, 560)

	// Programme 1 reaches EOF; the watchdog must roll into programme 2.
	surf.emit(player.BackendSnapshot{State: "ended", ActiveEngine: "ksplayer"})
	watch.Frame()

	if lb := a.player.lookback; lb == nil || lb.ProgramTitle != prog2.Title {
		ex := a.playerExtra()
		t.Fatalf("programme 1 EOF did not advance to programme 2: %+v; opens=%d status=%q err=%q handled=%v/%d req=%d/%d native=%v",
			a.player.lookback, surf.openCount(), a.player.statusHint, a.player.loadErr,
			ex.catchupEndedHandled, ex.catchupEndedReqID, req1, a.player.loadReqID, a.hasNativePlayer())
	}
	if !a.hasNativePlayer() {
		t.Fatal("programme 2 did not attach to the native engine")
	}
	if got := surf.openCount(); got <= opens1 {
		t.Fatalf("surface open count stayed at %d; programme 2 never opened", got)
	}
	req2 := a.player.loadReqID
	if req2 == req1 {
		t.Fatalf("programme 2 reused request id %d", req1)
	}
	if ex := a.playerExtra(); ex.catchupEndedHandled {
		t.Fatal("programme 2 attach did not re-arm the catch-up EOF guard")
	}

	// Programme 2 starts cleanly, then reaches its own EOF. Without the
	// per-request re-arm this second EOF is swallowed and playback hangs.
	surf.emit(player.BackendSnapshot{State: "playing", ActiveEngine: "ksplayer"})
	watch.Frame()
	if lb := a.player.lookback; lb == nil || lb.ProgramTitle != prog2.Title {
		t.Fatalf("a healthy programme 2 frame advanced playback: %+v", a.player.lookback)
	}
	surf.emit(player.BackendSnapshot{State: "ended", ActiveEngine: "ksplayer"})
	watch.Frame()
	if lb := a.player.lookback; lb == nil || lb.ProgramTitle != prog3.Title {
		t.Fatalf("programme 2 EOF did not advance to programme 3: %+v", a.player.lookback)
	}
	if got := a.player.loadReqID; got == req2 {
		t.Fatalf("programme 3 reused request id %d", req2)
	}
}

// TestRound63FormatPlayerErrorSummaryNoInternalLeak guards the minimalist APTV
// error view: it must never surface multi-line FFmpeg dumps, loopback proxy
// endpoints or stream URLs (which can embed credentials).
func TestRound63FormatPlayerErrorSummaryNoInternalLeak(t *testing.T) {
	tr := func(s string) string { return s }

	raw := strings.Join([]string{
		"[hls @ 0x7f9a2c001200] http://iptv.example.test/live/user:secretpass@127.0.0.1:52341/index.m3u8: Invalid data found when processing input",
		"[hls @ 0x7f9a2c001200] Failed to open segment 3 of playlist 0",
		"Conversion failed!",
	}, "\n")
	got := formatPlayerErrorSummary(raw, tr)
	if got == "" {
		t.Fatal("formatPlayerErrorSummary returned an empty summary")
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("summary kept multiple error lines: %q", got)
	}
	for _, leak := range []string{"127.0.0.1", "http://", "https://", "rtsp://", "user:secretpass", "0x7f9a"} {
		if strings.Contains(got, leak) {
			t.Fatalf("summary leaked %q: %q", leak, got)
		}
	}

	cases := []struct{ name, raw, want string }{
		{"empty", "", "抱歉，该频道无法播放"},
		{"only-loopback-url", "http://127.0.0.1:8888/only-a-url.m3u8", "连接失败"},
		{"permanent-404", "HTTP 404 Not Found", "直播源返回 404，频道可能已下线或链接已失效"},
	}
	for _, tc := range cases {
		if got := formatPlayerErrorSummary(tc.raw, tr); got != tc.want {
			t.Fatalf("%s: formatPlayerErrorSummary(%q) = %q, want %q", tc.name, tc.raw, got, tc.want)
		}
	}
}

// TestRound63PlayerBarHeightAndTransportState covers the fullscreen chrome
// inset and the state-aware transport pill: a failed channel offers reconnect,
// an ended programme replays, and a playing stream offers pause.
func TestRound63PlayerBarHeightAndTransportState(t *testing.T) {
	t.Run("bar-height-reserves-fullscreen-chrome", func(t *testing.T) {
		if got := playerBarHeight(ui.TitleBar{}, true); got != 44 {
			t.Fatalf("playerBarHeight(zero, fullscreen) = %v, want 44", got)
		}
		if got := playerBarHeight(ui.TitleBar{Height: 28}, true); got != 28 {
			t.Fatalf("playerBarHeight(explicit 28, fullscreen) = %v, want 28", got)
		}
		if got := playerBarHeight(ui.TitleBar{Height: 44}, false); got != 44 {
			t.Fatalf("playerBarHeight(explicit 44, windowed) = %v, want 44", got)
		}
	})

	t.Run("transport-reflects-error-playing-and-ended", func(t *testing.T) {
		a := round63NewApp(t)
		tr := func(s string) string { return s }

		a.player.loadErr = "连接失败"
		state := a.playerTransportState(tr)
		if state.label != "重新连接" || state.action != playerTransportRetry {
			t.Fatalf("error transport = %q/%v, want 重新连接/retry", state.label, state.action)
		}

		a.player.loadErr = ""
		surf := newRound63Surface("test-native")
		round63InstallSurfaceConstructor(t, surf)
		ch := round63Channel("transport", "http://example.test/live/round63/transport.m3u8")
		a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

		surf.emit(player.BackendSnapshot{State: "playing", ActiveEngine: "ksplayer"})
		state = a.playerTransportState(tr)
		if state.label != "暂停" || state.action != playerTransportPlayPause {
			t.Fatalf("playing transport = %q/%v, want 暂停/play-pause", state.label, state.action)
		}

		surf.emit(player.BackendSnapshot{State: "ended", ActiveEngine: "ksplayer"})
		state = a.playerTransportState(tr)
		if state.label != "立即播放" || state.action != playerTransportReplay {
			t.Fatalf("ended transport = %q/%v, want 立即播放/replay", state.label, state.action)
		}
	})
}
