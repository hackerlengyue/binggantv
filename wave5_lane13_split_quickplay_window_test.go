package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/source"
)

// wave5Lane13Closer records that a subscription was closed.
type wave5Lane13Closer struct {
	closed atomic.Bool
}

func (c *wave5Lane13Closer) Close() error {
	c.closed.Store(true)
	return nil
}

// wave5Lane13CloseSignalSurface signals from Close so a teardown test can wait
// for the engine's own completion instead of racing a post-callback channel.
type wave5Lane13CloseSignalSurface struct {
	*fakeNativePlayerSurface
	closedCh chan struct{}
	once     sync.Once
}

func (s *wave5Lane13CloseSignalSurface) Close() error {
	s.once.Do(func() { close(s.closedCh) })
	return s.fakeNativePlayerSurface.Close()
}

// wave5Lane13BlockingStopSurface stalls inside Stop until the test releases it,
// standing in for a libmpv engine whose decoder teardown blocks.
type wave5Lane13BlockingStopSurface struct {
	*fakeNativePlayerSurface
	stopEntered chan struct{}
	stopRelease chan struct{}
	enterOnce   sync.Once
}

func (s *wave5Lane13BlockingStopSurface) Stop() {
	s.enterOnce.Do(func() { close(s.stopEntered) })
	<-s.stopRelease
	s.fakeNativePlayerSurface.Stop()
}

// wave5Lane13RoundTripperFunc adapts a function to http.RoundTripper.
type wave5Lane13RoundTripperFunc func(*http.Request) (*http.Response, error)

func (f wave5Lane13RoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// wave5Lane13SplitVODChannel is a finite channel whose native snapshot can end.
func wave5Lane13SplitVODChannel(name string, n int) model.Channel {
	ch := splitNativeTestChannel(name, n)
	ch[model.KeyMediaMode] = "vod"
	return ch
}

// TestWave5Lane13SplitFiniteEOFReleasesAudioFocus pins the native transition:
// when the audio-owning finite tile reaches EOF, focus moves to a live sibling
// instead of leaving it muted. Refocusing the finished tile afterwards is a
// manual choice and a late "ended" snapshot must not steal it back.
func TestWave5Lane13SplitFiniteEOFReleasesAudioFocus(t *testing.T) {
	a := splitNativeTestApp(t)
	var fakes []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes = append(fakes, f)
		return f, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, wave5Lane13SplitVODChannel("完结点播", 131))
	a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("直播二台", 132))
	if len(fakes) != 2 {
		t.Fatalf("native surfaces created = %d, want 2", len(fakes))
	}
	fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
	fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 8})
	a.focusSplitSlot(0)

	s := a.splitState()
	if s.activeSlot != 0 || !splitSlotActivelyPlaying(&s.slots[0]) {
		t.Fatalf("setup: active slot = %d, slot 0 playing = %t", s.activeSlot, splitSlotActivelyPlaying(&s.slots[0]))
	}
	if !splitNativeFakeMuted(fakes[1]) {
		t.Fatal("a non-focused live tile must start muted")
	}

	fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
	s = a.splitState()
	if s.activeSlot != 1 {
		t.Fatalf("audio focus after finite EOF = %d, want live sibling 1", s.activeSlot)
	}
	if splitNativeFakeMuted(fakes[1]) {
		t.Fatal("live sibling stayed muted behind the finished tile")
	}
	if !splitNativeFakeMuted(fakes[0]) {
		t.Fatal("finished tile did not release audio")
	}

	// A manual refocus of the finished tile must survive later ended snapshots.
	a.focusSplitSlot(0)
	if s = a.splitState(); s.activeSlot != 0 {
		t.Fatalf("manual focus = %d, want 0", s.activeSlot)
	}
	fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
	if s = a.splitState(); s.activeSlot != 0 {
		t.Fatal("a repeated ended snapshot stole the user's manual audio focus")
	}
}

// TestWave5Lane13SplitReconcileAudioOwnerAfterEnd covers the shared reconciler
// directly: a live native sibling takes focus, while global mute and a
// non-owner slot are left alone.
func TestWave5Lane13SplitReconcileAudioOwnerAfterEnd(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	finished := wave5Lane13SplitVODChannel("已结束", 141)
	live := splitNativeTestChannel("仍在播放", 142)
	s.slots[0].channel = &finished
	s.slots[1].channel = &live
	s.slots[1].nativeSurf = newFakeNativePlayerSurface("test-native")
	s.slots[1].nativeSnap = player.BackendSnapshot{State: "playing"}
	s.activeSlot = 0

	a.reconcileSplitAudioOwnerAfterEnd(0)
	if s.activeSlot != 1 {
		t.Fatalf("focus after ended owner = %d, want 1", s.activeSlot)
	}

	// A stale callback for a slot that no longer owns the focus changes nothing.
	s.activeSlot = 1
	a.reconcileSplitAudioOwnerAfterEnd(0)
	if s.activeSlot != 1 {
		t.Fatalf("non-owner ended event moved focus to %d", s.activeSlot)
	}

	// A globally muted window keeps its focus selection.
	s.globalMuted, s.activeSlot = true, 0
	a.reconcileSplitAudioOwnerAfterEnd(0)
	if s.activeSlot != 0 {
		t.Fatalf("global mute moved focus to %d", s.activeSlot)
	}
}

// TestWave5Lane13SplitNativeProxySessionPlatforms pins native proxy session
// support across desktop platforms: Windows/Linux libmpv and macOS appleplayer
// can consume RelayServer's local native-proxy endpoint.
func TestWave5Lane13SplitNativeProxySessionPlatforms(t *testing.T) {
	for _, tc := range []struct {
		goos string
		want bool
	}{
		{goos: "linux", want: true},
		{goos: "windows", want: true},
		{goos: "darwin", want: true},
		{goos: "freebsd", want: false},
	} {
		if got := splitNativeProxySessionSupported(tc.goos); got != tc.want {
			t.Errorf("splitNativeProxySessionSupported(%q) = %t, want %t", tc.goos, got, tc.want)
		}
	}

	a := splitNativeTestApp(t)
	a.relaySrv = &player.RelayServer{}
	ch := splitNativeTestChannel("代理原生", 151)
	opts := player.StreamOptions{URL: ch.URL()}
	want := splitNativeProxySessionSupported(runtime.GOOS)
	if got := a.splitSlotNativeEligible(&splitSlot{}, ch, opts, true); got != want {
		t.Fatalf("needsProxy eligibility on %s = %t, want %t", runtime.GOOS, got, want)
	}
	// Without the relay runtime no platform has a local endpoint to open.
	a.relaySrv = nil
	if a.splitSlotNativeEligible(&splitSlot{}, ch, opts, true) {
		t.Fatal("needsProxy stayed eligible without a relay runtime")
	}
}

// TestWave5Lane13SplitDarwinHTTPSRoutesThroughNativeProxy verifies that macOS
// Split-Screen tiles targeting KSPlayer-eligible engines route https:// streams
// through StartNativeProxySession so Go's netx enforces strict TLS verification
// on HLS child playlists and segments, while forced AVPlayer stays direct.
func TestWave5Lane13SplitDarwinHTTPSRoutesThroughNativeProxy(t *testing.T) {
	prevEnv := splitNativeHasSystemProxyEnv
	prevSys := splitNativeEffectiveSystemProxy
	splitNativeHasSystemProxyEnv = func() bool { return false }
	splitNativeEffectiveSystemProxy = func(string) (string, error) { return "", nil }
	t.Cleanup(func() {
		splitNativeHasSystemProxyEnv = prevEnv
		splitNativeEffectiveSystemProxy = prevSys
	})

	a := splitNativeTestApp(t)
	httpsURL := "https://cdn.example.test/live/master.m3u8"
	httpURL := "http://cdn.example.test/live/master.m3u8"
	optsHTTPS := player.StreamOptions{URL: httpsURL}
	optsHTTP := player.StreamOptions{URL: httpURL}

	for _, tc := range []struct {
		name   string
		engine string
		rawURL string
		opts   player.StreamOptions
		want   bool
	}{
		{name: "auto1 https", engine: player.EngineAuto1, rawURL: httpsURL, opts: optsHTTPS, want: true},
		{name: "auto2 https", engine: player.EngineAuto2, rawURL: httpsURL, opts: optsHTTPS, want: true},
		{name: "ksplayer https", engine: player.EngineKSPlayer, rawURL: httpsURL, opts: optsHTTPS, want: true},
		{name: "avplayer https", engine: player.EngineAVPlayer, rawURL: httpsURL, opts: optsHTTPS, want: false},
		{name: "ksplayer http no proxy", engine: player.EngineKSPlayer, rawURL: httpURL, opts: optsHTTP, want: false},
	} {
		if got := a.splitSlotNeedsNativeProxy("darwin", backendKindAppleplayer, tc.engine, tc.rawURL, tc.opts); got != tc.want {
			t.Errorf("%s: splitSlotNeedsNativeProxy = %t, want %t", tc.name, got, tc.want)
		}
	}

	if runtime.GOOS != "darwin" {
		return
	}

	// End-to-end macOS appleplayer KSPlayer-eligible tile: HTTPS must open via native-proxy.
	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
	a.settings.defaultPlayer = "自动 1"
	a.settings.homePodMode = false

	ch := splitNativeTestChannel("macOS HTTPS 分屏", 152)
	ch[model.KeyURL] = httpsURL
	ch[model.KeyHTTPUserAgent] = "SplitAgent/1.0"
	ch[model.KeyHTTPReferrer] = "https://portal.example.test/"
	ch[model.KeyHTTPHeader] = "Accept-Language: zh-CN"

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, ch)
	s := a.splitState()
	slot := &s.slots[0]
	if slot.relaySess == nil || slot.relaySess.RelayMode != "native-proxy" {
		t.Fatalf("darwin KSPlayer HTTPS slot relaySess = %+v, want native-proxy session", slot.relaySess)
	}
	req := splitNativeFakeOpen(fake)
	if req.URL != slot.relaySess.LocalURL || req.URL == httpsURL {
		t.Fatalf("darwin KSPlayer HTTPS open URL = %q, want local proxy %q", req.URL, slot.relaySess.LocalURL)
	}
	if req.UserAgent != "" || req.Referer != "" || len(req.Headers) != 0 {
		t.Fatalf("proxy open must strip raw headers from native engine, got %+v", req)
	}

	// Forced AVPlayer without audio delay does not invoke KSPlayer and opens directly.
	a.stopSplitSlotResources(0)
	fakeAV := newFakeNativePlayerSurface(backendKindAppleplayer)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fakeAV, nil })
	a.settings.defaultPlayer = "系统播放器"
	a.settings.homePodMode = false
	a.assignSplitSlotChannel(0, cfg.ID, ch)
	if s.slots[0].relaySess != nil {
		t.Fatalf("forced AVPlayer without proxy policy opened relaySess %+v, want direct", s.slots[0].relaySess)
	}
	if got := splitNativeFakeOpen(fakeAV).URL; got != httpsURL {
		t.Fatalf("forced AVPlayer open URL = %q, want %q", got, httpsURL)
	}

	// HomePod mode promotes AVPlayer to KSPlayer, so HTTPS must route through native-proxy.
	a.stopSplitSlotResources(0)
	fakeHomePod := newFakeNativePlayerSurface(backendKindAppleplayer)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fakeHomePod, nil })
	a.settings.defaultPlayer = "系统播放器"
	a.settings.homePodMode = true
	a.assignSplitSlotChannel(0, cfg.ID, ch)
	if s.slots[0].relaySess == nil || s.slots[0].relaySess.RelayMode != "native-proxy" {
		t.Fatalf("HomePod-promoted KSPlayer HTTPS relaySess = %+v, want native-proxy", s.slots[0].relaySess)
	}
	if got := splitNativeFakeOpen(fakeHomePod).URL; got != s.slots[0].relaySess.LocalURL {
		t.Fatalf("HomePod-promoted KSPlayer open URL = %q, want %q", got, s.slots[0].relaySess.LocalURL)
	}

	// Missing relaySrv must fail closed and close the newly created surface instead of opening raw HTTPS.
	a.stopSplitSlotResources(0)
	fakeNoRelay := newFakeNativePlayerSurface(backendKindAppleplayer)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fakeNoRelay, nil })
	prevRelay := a.relaySrv
	a.relaySrv = nil
	t.Cleanup(func() { a.relaySrv = prevRelay })
	a.settings.defaultPlayer = "自动 1"
	if a.tryStartSplitNativeSlot(s, 0, cfg, ch, httpsURL, optsHTTPS) {
		t.Fatal("darwin KSPlayer HTTPS opened directly without relaySrv")
	}
	if closed, _ := splitNativeFakeClosed(fakeNoRelay); !closed {
		t.Fatal("newly created surface leaked when relaySrv was nil for darwin HTTPS proxy")
	}
}

// TestWave5Lane13SplitDarwinSystemAndEnvProxyPolicy verifies that macOS
// Split-Screen KSPlayer honors system/env proxy policy and custom proxy/bypass
// settings via StartNativeProxySession instead of bypassing proxies or rejecting
// native proxy sessions on darwin.
func TestWave5Lane13SplitDarwinSystemAndEnvProxyPolicy(t *testing.T) {
	prevEnv := splitNativeHasSystemProxyEnv
	prevSys := splitNativeEffectiveSystemProxy
	t.Cleanup(func() {
		splitNativeHasSystemProxyEnv = prevEnv
		splitNativeEffectiveSystemProxy = prevSys
	})

	a := splitNativeTestApp(t)
	httpURL := "http://cdn.example.test/live/stream.m3u8"
	rtspURL := "rtsp://cdn.example.test/live/stream"
	optsHTTP := player.StreamOptions{URL: httpURL}

	// 1) Proxy env via real source.HasSystemProxyEnv.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:7890")
	splitNativeHasSystemProxyEnv = source.HasSystemProxyEnv
	splitNativeEffectiveSystemProxy = func(string) (string, error) { return "", nil }
	if !a.splitSlotNeedsNativeProxy("darwin", backendKindAppleplayer, player.EngineAuto1, httpURL, optsHTTP) {
		t.Fatal("darwin KSPlayer-eligible HTTP stream ignored HTTP_PROXY env")
	}
	if a.splitSlotNeedsNativeProxy("darwin", backendKindAppleplayer, player.EngineAVPlayer, httpURL, optsHTTP) {
		t.Fatal("darwin forced AVPlayer should not force native proxy for plain HTTP env proxy")
	}
	if a.splitSlotNeedsNativeProxy("darwin", backendKindAppleplayer, player.EngineKSPlayer, rtspURL, player.StreamOptions{URL: rtspURL}) {
		t.Fatal("non-HTTP RTSP stream must not require HTTP native proxy")
	}

	// 2) System proxy returned by EffectiveSystemProxyForURLWithError.
	splitNativeHasSystemProxyEnv = func() bool { return false }
	splitNativeEffectiveSystemProxy = func(string) (string, error) { return "http://127.0.0.1:8080", nil }
	if !a.splitSlotNeedsNativeProxy("darwin", backendKindAppleplayer, player.EngineKSPlayer, httpURL, optsHTTP) {
		t.Fatal("darwin KSPlayer HTTP stream ignored macOS system proxy")
	}

	// 3) System proxy resolver error fails closed to native proxy.
	splitNativeEffectiveSystemProxy = func(string) (string, error) { return "", errors.New("pac lookup failed") }
	if !a.splitSlotNeedsNativeProxy("darwin", backendKindAppleplayer, player.EngineAuto2, httpURL, optsHTTP) {
		t.Fatal("darwin KSPlayer HTTP stream did not fail closed on system proxy lookup error")
	}

	// 4) No env proxy and direct system route stays direct for plain HTTP.
	splitNativeEffectiveSystemProxy = func(string) (string, error) { return "", nil }
	if a.splitSlotNeedsNativeProxy("darwin", backendKindAppleplayer, player.EngineKSPlayer, httpURL, optsHTTP) {
		t.Fatal("darwin KSPlayer plain HTTP without proxy policy unexpectedly required native proxy")
	}

	if runtime.GOOS != "darwin" {
		return
	}

	// Live macOS tile test: system proxy routes plain HTTP through StartNativeProxySession.
	splitNativeEffectiveSystemProxy = func(string) (string, error) { return "http://127.0.0.1:8080", nil }
	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
	a.settings.defaultPlayer = "自动 1"
	cfg := a.activeConfig()
	ch := splitNativeTestChannel("macOS 系统代理分屏", 153)
	ch[model.KeyURL] = httpURL

	a.assignSplitSlotChannel(0, cfg.ID, ch)
	s := a.splitState()
	if s.slots[0].relaySess == nil || s.slots[0].relaySess.RelayMode != "native-proxy" {
		t.Fatalf("darwin system-proxied HTTP slot relaySess = %+v, want native-proxy", s.slots[0].relaySess)
	}
	if got := splitNativeFakeOpen(fake).URL; got != s.slots[0].relaySess.LocalURL {
		t.Fatalf("darwin system-proxied open URL = %q, want %q", got, s.slots[0].relaySess.LocalURL)
	}

	// Custom SOCKS5 proxy on darwin must also run on native-proxy instead of falling back.
	a.stopSplitSlotResources(0)
	splitNativeEffectiveSystemProxy = func(string) (string, error) { return "", nil }
	fakeSOCKS := newFakeNativePlayerSurface(backendKindAppleplayer)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fakeSOCKS, nil })
	proxied := ch.Clone()
	proxied[model.KeySOCKS5Proxy] = "127.0.0.1:1080"
	a.assignSplitSlotChannel(0, cfg.ID, proxied)
	if s.slots[0].relaySess == nil || s.slots[0].relaySess.RelayMode != "native-proxy" {
		t.Fatalf("darwin custom-proxy slot relaySess = %+v, want native-proxy", s.slots[0].relaySess)
	}
	if got := splitNativeFakeOpen(fakeSOCKS).URL; got != s.slots[0].relaySess.LocalURL {
		t.Fatalf("darwin custom-proxy open URL = %q, want %q", got, s.slots[0].relaySess.LocalURL)
	}
}

// TestWave5Lane13SplitWindowsLoopbackProxyOwnership verifies that Windows
// Split-Screen only exempts app-owned local relay URLs (a.ownsLocalRelayURL),
// never external/untrusted loopback /proxy/ or /hls/ URLs.
func TestWave5Lane13SplitWindowsLoopbackProxyOwnership(t *testing.T) {
	a := splitNativeTestApp(t)
	a.relaySrv = &player.RelayServer{}
	ch := splitNativeTestChannel("Windows 回环校验", 154)

	unownedURLs := []string{
		"http://127.0.0.1:19999/proxy/untrusted",
		"http://127.0.0.1:19999/hls/untrusted/index.m3u8",
		"http://localhost:19999/proxy/untrusted",
		"http://[::1]:19999/hls/untrusted/index.m3u8",
	}
	for _, rawURL := range unownedURLs {
		if a.ownsLocalRelayURL(rawURL) {
			t.Fatalf("ownsLocalRelayURL(%q) = true without an active app session", rawURL)
		}
		plainOpts := player.StreamOptions{URL: rawURL}
		if !a.splitSlotNeedsNativeProxy("windows", backendKindLibmpv, player.EngineMPV, rawURL, plainOpts) {
			t.Errorf("windows non-owned loopback %q bypassed native proxy policy", rawURL)
		}
		customProxyOpts := player.StreamOptions{URL: rawURL, ProxyURL: "socks5://127.0.0.1:1080"}
		if !a.splitSlotNeedsNativeProxy("windows", backendKindLibmpv, player.EngineMPV, rawURL, customProxyOpts) {
			t.Errorf("windows non-owned loopback %q with custom ProxyURL bypassed native proxy policy", rawURL)
		}
		if a.splitSlotNativeEligibleForOS("windows", &splitSlot{}, ch, customProxyOpts, false) {
			t.Errorf("windows non-owned loopback %q with custom ProxyURL was exempted from direct-eligibility gate", rawURL)
		}
		disableSysOpts := player.StreamOptions{URL: rawURL, DisableSystemProxy: true}
		if !a.splitSlotNeedsNativeProxy("windows", backendKindLibmpv, player.EngineMPV, rawURL, disableSysOpts) {
			t.Errorf("windows non-owned loopback %q with DisableSystemProxy bypassed native proxy policy", rawURL)
		}
		if a.splitSlotNativeEligibleForOS("windows", &splitSlot{}, ch, disableSysOpts, false) {
			t.Errorf("windows non-owned loopback %q with DisableSystemProxy was exempted from direct-eligibility gate", rawURL)
		}
		if !a.splitSlotNativeEligibleForOS("windows", &splitSlot{}, ch, customProxyOpts, true) {
			t.Errorf("windows non-owned loopback %q should stay eligible when routed via native proxy", rawURL)
		}
	}

	// An app-owned relay LocalURL is recognized and exempted from double proxying.
	ownedURL := "http://127.0.0.1:19999/proxy/app-owned-session"
	a.player.relaySess = &player.Session{LocalURL: ownedURL}
	t.Cleanup(func() { a.player.relaySess = nil })
	if !a.ownsLocalRelayURL(ownedURL) {
		t.Fatalf("ownsLocalRelayURL(%q) = false for active player relay session", ownedURL)
	}
	ownedOpts := player.StreamOptions{URL: ownedURL, ProxyURL: "socks5://127.0.0.1:1080", DisableSystemProxy: true}
	if !a.splitSlotNativeEligibleForOS("windows", &splitSlot{}, ch, ownedOpts, false) {
		t.Fatal("windows app-owned relay session URL was rejected by direct-eligibility gate")
	}
	ownedPlainOpts := player.StreamOptions{URL: ownedURL}
	if a.splitSlotNeedsNativeProxy("windows", backendKindLibmpv, player.EngineMPV, ownedURL, ownedPlainOpts) {
		t.Fatal("windows app-owned relay session URL was unnecessarily double-proxied")
	}
}

// TestWave5Lane13SplitNativeRateStartsAtNormalSpeed pins the fix for live tiles
// inheriting the single player's VOD rate: every split tile opens at 1x.
func TestWave5Lane13SplitNativeRateStartsAtNormalSpeed(t *testing.T) {
	a := splitNativeTestApp(t)
	a.player.rateIdx = 4 // rateValues[4] = 1.5
	if got := a.splitNativeRate(); got != 1 {
		t.Fatalf("splitNativeRate = %v, want normal 1x", got)
	}

	fake := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("速度归一", 161))
	if got := splitNativeFakeOpen(fake).Rate; got != 1 {
		t.Fatalf("native open rate = %v, want 1", got)
	}
}

// TestWave5Lane13SplitApplySettingsClearsEngineFallbacks verifies that a
// decoder/engine settings change lets an active tile try the newly selected
// engine instead of staying pinned to its native-to-relay or second-engine
// fallback. Unrelated settings must not clear that one-shot state.
func TestWave5Lane13SplitApplySettingsClearsEngineFallbacks(t *testing.T) {
	a := splitNativeTestApp(t)
	fake := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("引擎重载", 171))

	s := a.splitState()
	slot := &s.slots[0]
	slot.nativeFallbackToRelay = true
	slot.triedAltEngine = true

	prev := a.settings
	cur := prev
	cur.hardwareDecode = !prev.hardwareDecode
	a.splitApplySettings(prev, cur)
	slot = &a.splitState().slots[0]
	if slot.nativeFallbackToRelay || slot.triedAltEngine {
		t.Fatalf("decoder change kept fallback flags: relay=%t alt=%t",
			slot.nativeFallbackToRelay, slot.triedAltEngine)
	}

	// A volume-only change reloads nothing and keeps the fallback state.
	slot.nativeFallbackToRelay = true
	slot.triedAltEngine = true
	prev = a.settings
	cur = prev
	cur.playbackVolume += 0.1
	a.splitApplySettings(prev, cur)
	if !slot.nativeFallbackToRelay || !slot.triedAltEngine {
		t.Fatal("an unrelated settings change cleared the engine fallbacks")
	}
}

// TestWave5Lane13SplitEscapeExitsFullScreenFirst checks the shortcut order:
// Escape leaves split fullscreen before it closes the multi-view window.
func TestWave5Lane13SplitEscapeExitsFullScreenFirst(t *testing.T) {
	a := splitNativeTestApp(t)
	closed := 0
	a.closeSplitFn = func() { closed++ }

	prev := splitWindowFullScreenExit
	t.Cleanup(func() { splitWindowFullScreenExit = prev })
	exits := 0
	exit := true
	splitWindowFullScreenExit = func(*app) bool {
		exits++
		return exit
	}

	view := ui.NewTester(a.splitWindowView, 960, 600)
	view.Key(0, ui.KeyEscape)
	if exits != 1 || closed != 0 {
		t.Fatalf("fullscreen Escape: exits=%d closed=%d, want 1/0", exits, closed)
	}

	exit = false
	view.Key(0, ui.KeyEscape)
	if exits != 2 || closed != 1 {
		t.Fatalf("windowed Escape: exits=%d closed=%d, want 2/1", exits, closed)
	}
}

// TestWave5Lane13SplitTeardownWaitsDuringShutdown pins the bounded shutdown
// drain: closeSplitRuntime executed by shutdown must not return while a native
// teardown goroutine is still inside Stop/Close.
func TestWave5Lane13SplitTeardownWaitsDuringShutdown(t *testing.T) {
	a := &app{}
	a.settings.language = "简体中文"
	a.dispatchFn = func(func()) {}
	a.shuttingDown = true
	s := a.splitState()
	base := newFakeNativePlayerSurface("test-native")
	fake := &wave5Lane13CloseSignalSurface{fakeNativePlayerSurface: base, closedCh: make(chan struct{})}
	unsub := &wave5Lane13Closer{}
	s.slots[0].nativeSurf = fake
	s.slots[0].nativeUnsub = unsub

	started := make(chan struct{})
	release := make(chan struct{})
	var released atomic.Bool
	releaseNow := func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	}
	t.Cleanup(releaseNow)
	prev := splitTeardownSurfacesAsync
	t.Cleanup(func() { splitTeardownSurfacesAsync = prev })
	splitTeardownSurfacesAsync = func(fn func()) {
		close(started)
		go func() {
			<-release
			fn()
		}()
	}

	closeReturned := make(chan struct{})
	go func() {
		a.closeSplitRuntime()
		close(closeReturned)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("native teardown never started")
	}
	select {
	case <-closeReturned:
		t.Fatal("closeSplitRuntime returned before the shutdown teardown drained")
	case <-time.After(30 * time.Millisecond):
	}

	releaseNow()
	select {
	case <-closeReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("closeSplitRuntime did not return after the teardown drained")
	}
	// The engine's own Close is the completion signal: it runs inside the
	// teardown before the shutdown wait can observe a drained tracker, so this
	// assertion cannot race a post-callback channel close.
	select {
	case <-fake.closedCh:
	default:
		t.Fatal("native teardown did not finish before shutdown returned")
	}
	if !unsub.closed.Load() {
		t.Fatal("native subscription was not closed")
	}
	if closed, stopped := splitNativeFakeClosed(base); !closed || !stopped {
		t.Fatalf("engine teardown = closed:%t stopped:%t, want both", closed, stopped)
	}
}

// TestWave5Lane13SplitTeardownDoesNotBlockWindowClose pins the interactive
// counterpart: a user closing the window returns immediately while the engine
// teardown continues on its tracked goroutine.
func TestWave5Lane13SplitTeardownDoesNotBlockWindowClose(t *testing.T) {
	a := &app{}
	a.settings.language = "简体中文"
	a.dispatchFn = func(func()) {}
	s := a.splitState()
	fake := newFakeNativePlayerSurface("test-native")
	s.slots[0].nativeSurf = fake

	started := make(chan struct{})
	release := make(chan struct{})
	teardownDone := make(chan struct{})
	var released atomic.Bool
	releaseNow := func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	}
	t.Cleanup(releaseNow)
	prev := splitTeardownSurfacesAsync
	t.Cleanup(func() { splitTeardownSurfacesAsync = prev })
	splitTeardownSurfacesAsync = func(fn func()) {
		close(started)
		go func() {
			<-release
			fn()
			close(teardownDone)
		}()
	}

	closeReturned := make(chan struct{})
	go func() {
		a.closeSplitRuntime()
		close(closeReturned)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("native teardown never started")
	}
	select {
	case <-closeReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("closing the split window blocked on native teardown")
	}

	releaseNow()
	select {
	case <-teardownDone:
	case <-time.After(2 * time.Second):
		t.Fatal("native teardown did not finish")
	}
	if closed, stopped := splitNativeFakeClosed(fake); !closed || !stopped {
		t.Fatalf("engine teardown = closed:%t stopped:%t, want both", closed, stopped)
	}
}

// TestWave5Lane13WaitSplitNativeTeardownHonoursDeadline checks the bounded
// helper used by shutdown: it drains a finished teardown and gives up on a
// wedged one.
func TestWave5Lane13WaitSplitNativeTeardownHonoursDeadline(t *testing.T) {
	splitNativeTeardownWait.Add(1)
	splitNativeTeardownWait.Done()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !waitSplitNativeTeardown(ctx) {
		t.Fatal("an already drained teardown was not observed")
	}

	splitNativeTeardownWait.Add(1)
	defer splitNativeTeardownWait.Done()
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if waitSplitNativeTeardown(ctx) {
		t.Fatal("a wedged teardown exceeded the bounded wait")
	}
}

// TestWave5Lane13QuickPlayURLNeedsSniff pins which addresses must be classified
// before playback. HLS-capable .m3u paths and dynamic script endpoints are
// ambiguous; an .m3u8 path is a plain HLS stream and needs no probe.
func TestWave5Lane13QuickPlayURLNeedsSniff(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{raw: "https://example.test/live.m3u", want: true},
		{raw: "https://example.test/live.M3U?token=abc", want: true},
		{raw: "https://example.test/list.txt", want: true},
		{raw: "https://example.test/", want: true},
		{raw: "https://example.test/live", want: true},
		{raw: "http://example.test/get.php?username=u&password=p", want: true},
		{raw: "http://example.test/get.asp?username=u&password=p", want: true},
		{raw: "http://example.test/play.aspx?id=1", want: true},
		{raw: "https://example.test/live.m3u8", want: false},
		{raw: "https://example.test/live.m3u8?token=abc", want: false},
		{raw: "https://example.test/movie.mp4", want: false},
		{raw: "rtsp://example.test/stream.m3u", want: false},
		{raw: "udp://239.0.0.1:1234", want: false},
		{raw: "not a url", want: false},
	} {
		if got := quickPlayURLNeedsSniff(tc.raw); got != tc.want {
			t.Errorf("quickPlayURLNeedsSniff(%q) = %t, want %t", tc.raw, got, tc.want)
		}
	}
}

// TestWave5Lane13QuickPlayAmbiguousAddressesProbeBeforePlayback checks the
// submit routing: .m3u, .txt and Xtream-style endpoints enter the sniffer that
// distinguishes an HLS playlist from a subscription list, instead of being
// rejected as a subscription or handed blindly to the player.
func TestWave5Lane13QuickPlayAmbiguousAddressesProbeBeforePlayback(t *testing.T) {
	prev := quickPlaySniffAsync
	t.Cleanup(func() { quickPlaySniffAsync = prev })

	for _, raw := range []string{
		"https://example.test/live.m3u",
		"https://example.test/list.txt",
		"http://example.test/get.php?username=u&password=p&type=m3u_plus",
		"http://example.test/get.asp?username=u&password=p",
	} {
		t.Run(raw, func(t *testing.T) {
			a := &app{}
			a.settings.language = "简体中文"
			t.Cleanup(func() { appLinkProbesByApp.Delete(a) })
			var probed []string
			quickPlaySniffAsync = func(_ *app, u string) { probed = append(probed, u) }
			a.quickPlayURL = raw
			a.submitQuickPlayNetwork()
			if a.quickPlayError != "" {
				t.Fatalf("submit error = %q", a.quickPlayError)
			}
			if len(probed) != 1 || probed[0] != raw {
				t.Fatalf("probed = %v, want exactly %q", probed, raw)
			}
		})
	}
}

// TestWave5Lane13QuickPlayBannerRequiresPlaylistProbe pins that an .m3u path is
// not classified as a subscription by itself; only the probe's playlist verdict
// raises the import banner, so a playable HLS .m3u is offered as a stream.
func TestWave5Lane13QuickPlayBannerRequiresPlaylistProbe(t *testing.T) {
	a := &app{}
	a.settings.language = "简体中文"
	t.Cleanup(func() { appLinkProbesByApp.Delete(a) })
	a.quickPlayURL = "https://example.test/hls/live.m3u"

	if got := a.quickPlayPlaylistBannerURL(); got != "" {
		t.Fatalf("an unprobed .m3u URL raised the subscription banner: %q", got)
	}
	a.setQuickLinkProbe(modalLinkProbe{kind: source.SniffOutcomeSingleStream, url: a.quickPlayURL})
	if got := a.quickPlayPlaylistBannerURL(); got != "" {
		t.Fatalf("an HLS playlist verdict raised the subscription banner: %q", got)
	}
	a.setQuickLinkProbe(modalLinkProbe{kind: source.SniffOutcomePlaylist, url: a.quickPlayURL})
	if got := a.quickPlayPlaylistBannerURL(); got != a.quickPlayURL {
		t.Fatalf("banner URL = %q, want %q", got, a.quickPlayURL)
	}
}

// TestWave5Lane13PlayerWindowBoundsUsable rejects iconic, zero and out-of-range
// frames that must never become saved window geometry.
func TestWave5Lane13PlayerWindowBoundsUsable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bounds mygo.Rectangle
		want   bool
	}{
		{name: "normal", bounds: mygo.Rectangle{X: 80, Y: 90, Width: 960, Height: 540}, want: true},
		{name: "zero", bounds: mygo.Rectangle{}, want: false},
		{name: "negative width", bounds: mygo.Rectangle{Width: -10, Height: 540}, want: false},
		{name: "windows iconic", bounds: mygo.Rectangle{X: -32000, Y: -32000, Width: 160, Height: 28}, want: false},
		{name: "offscreen x", bounds: mygo.Rectangle{X: -31000, Y: 10, Width: 960, Height: 540}, want: false},
		{name: "huge", bounds: mygo.Rectangle{X: 0, Y: 0, Width: 40000, Height: 540}, want: false},
	} {
		if got := playerWindowBoundsUsable(tc.bounds); got != tc.want {
			t.Errorf("%s: playerWindowBoundsUsable(%+v) = %t, want %t", tc.name, tc.bounds, got, tc.want)
		}
	}
}

// TestWave5Lane13MinimizedMiniCloseRestoresBeforeCapture covers the Windows
// close path: a minimized Mini player is restored before the StateKey capture,
// then exits Mini to the saved normal bounds instead of persisting 480x270.
func TestWave5Lane13MinimizedMiniCloseRestoresBeforeCapture(t *testing.T) {
	saved := mygo.Rectangle{X: 60, Y: 80, Width: 960, Height: 540}
	native := &wave26MiniWindow{bounds: mygo.Rectangle{Width: 480, Height: 270}}
	win := &mygo.Window{}
	a := &app{}
	a.player.miniMode = true
	m := &windowManager{
		app:                      a,
		playerWin:                win,
		playerMiniWindowOverride: native,
		playerMiniSavedBounds:    saved,
		playerMiniHasBounds:      true,
		playerMiniPrevPinned:     true,
	}

	prev := restoreMinimizedPlayerWindowForClose
	t.Cleanup(func() { restoreMinimizedPlayerWindowForClose = prev })
	restored := false
	restoreMinimizedPlayerWindowForClose = func(w *mygo.Window) bool {
		if w != win {
			t.Errorf("restored window = %p, want the closing player window", w)
		}
		restored = true
		return true
	}

	m.handlePlayerWindowClosing(win)
	if !restored {
		t.Fatal("a minimized player window was not restored before geometry capture")
	}
	if a.player.miniMode || !a.player.pinned {
		t.Fatalf("after close: Mini = %t, pinned = %t", a.player.miniMode, a.player.pinned)
	}
	native.expectCalls(t, "minimum size", "set bounds", "pin", "invalidate")
	if native.bounds != saved {
		t.Fatalf("restored bounds = %+v, want the saved normal bounds %+v", native.bounds, saved)
	}
	if m.playerMiniHasBounds {
		t.Fatal("close retained an already-consumed Mini bounds snapshot")
	}
}

// TestWave5Lane13FinishMiniRejectsMinimizedFrame ensures a minimized/iconic
// frame is never stored as the pre-Mini geometry; the default Mini size is used
// instead, so a later restore cannot shrink the normal player window.
func TestWave5Lane13FinishMiniRejectsMinimizedFrame(t *testing.T) {
	native := &wave26MiniWindow{bounds: mygo.Rectangle{X: -32000, Y: -32000, Width: 160, Height: 28}}
	a := &app{}
	m := &windowManager{app: a}

	prev := playerMiniWindowIsMinimized
	t.Cleanup(func() { playerMiniWindowIsMinimized = prev })
	playerMiniWindowIsMinimized = func(playerMiniWindow) bool { return true }

	m.finishPlayerMiniMode(native, false)
	if m.playerMiniHasBounds {
		t.Fatalf("minimized frame saved as pre-Mini bounds: %+v", m.playerMiniSavedBounds)
	}
	native.expectCalls(t, "bounds", "minimum size", "set size", "pin", "invalidate")
	if native.bounds.Width != playerMiniDefaultWidth || native.bounds.Height != playerMiniDefaultHeight {
		t.Fatalf("Mini bounds = %dx%d, want the %dx%d default",
			native.bounds.Width, native.bounds.Height, playerMiniDefaultWidth, playerMiniDefaultHeight)
	}
	if !a.player.miniMode {
		t.Fatal("Mini mode did not activate")
	}
}

// TestWave5Lane13PlayerWindowCloseDetachesSurfaceOffUIThread pins the player
// close path: the UI-owned reference is cleared immediately, the blocking
// Stop/Close runs later on the tracked goroutine, and a player reopened right
// away gets a fresh engine untouched by the pending teardown.
func TestWave5Lane13PlayerWindowCloseDetachesSurfaceOffUIThread(t *testing.T) {
	a := &app{}
	old := newFakeNativePlayerSurface("test-native")
	unsub := &wave5Lane13Closer{}
	a.player.nativeSurf = old
	a.player.nativeUnsub = unsub

	prev := playerNativeSurfaceCloseAsync
	t.Cleanup(func() { playerNativeSurfaceCloseAsync = prev })
	var pending func()
	playerNativeSurfaceCloseAsync = func(fn func()) { pending = fn }
	runPending := func() {
		if pending != nil {
			fn := pending
			pending = nil
			fn()
		}
	}
	t.Cleanup(runPending)

	a.closePlayerNativeSurfaceOffUIThread()
	if a.player.nativeSurf != nil || a.player.nativeUnsub != nil {
		t.Fatal("UI-owned surface references were not cleared on the UI thread")
	}
	if !unsub.closed.Load() {
		t.Fatal("native subscription was not closed before the blocking release")
	}
	if closed, stopped := splitNativeFakeClosed(old); closed || stopped {
		t.Fatal("blocking native Stop/Close ran on the UI thread")
	}
	if pending == nil {
		t.Fatal("native release was not handed to the background hook")
	}

	// A new player window opened before the old teardown finishes owns a new
	// surface and must never be closed by the pending release.
	fresh := newFakeNativePlayerSurface("test-native")
	a.player.nativeSurf = fresh
	runPending()
	if closed, stopped := splitNativeFakeClosed(old); !closed || !stopped {
		t.Fatalf("detached engine release = closed:%t stopped:%t, want both", closed, stopped)
	}
	if closed, stopped := splitNativeFakeClosed(fresh); closed || stopped {
		t.Fatal("pending teardown closed the newly opened player surface")
	}
	if a.player.nativeSurf != fresh {
		t.Fatal("pending teardown touched the reopened player's surface reference")
	}
	a.player.nativeSurf = nil
}

// TestWave5Lane13PlayerWindowCloseWithoutSurface checks the nil path: closing a
// player that never created an engine still clears the subscription and does
// not schedule a release.
func TestWave5Lane13PlayerWindowCloseWithoutSurface(t *testing.T) {
	a := &app{}
	unsub := &wave5Lane13Closer{}
	a.player.nativeUnsub = unsub

	prev := playerNativeSurfaceCloseAsync
	t.Cleanup(func() { playerNativeSurfaceCloseAsync = prev })
	scheduled := false
	playerNativeSurfaceCloseAsync = func(func()) { scheduled = true }

	a.closePlayerNativeSurfaceOffUIThread()
	if a.player.nativeUnsub != nil || !unsub.closed.Load() {
		t.Fatal("native subscription was not closed")
	}
	if scheduled {
		t.Fatal("a nil surface scheduled a background release")
	}
}

// TestWave5Lane13QuickPlayBannerClearsWhenURLEdited ensures editing the Quick
// Play input invalidates any previously probed playlist banner until the new
// URL itself is probed.
func TestWave5Lane13QuickPlayBannerClearsWhenURLEdited(t *testing.T) {
	a := &app{}
	a.settings.language = "简体中文"
	t.Cleanup(func() { appLinkProbesByApp.Delete(a) })

	probed := "https://example.test/iptv/list.m3u"
	a.quickPlayURL = "  " + probed + "  "
	a.setQuickLinkProbe(modalLinkProbe{kind: source.SniffOutcomePlaylist, url: probed})
	if got := a.quickPlayPlaylistBannerURL(); got != probed {
		t.Fatalf("trimmed exact match banner = %q, want %q", got, probed)
	}

	a.quickPlayURL = "https://example.test/iptv/other.m3u8"
	if got := a.quickPlayPlaylistBannerURL(); got != "" {
		t.Fatalf("edited URL kept stale playlist banner: %q", got)
	}

	a.quickPlayURL = "   "
	if got := a.quickPlayPlaylistBannerURL(); got != "" {
		t.Fatalf("cleared URL kept stale playlist banner: %q", got)
	}
}

// TestWave5Lane13CloseSplitRuntimeShutdownWaitsWhenAlreadyClosed ensures app
// shutdown waits for in-flight split native teardowns even when the split
// window was already closed before shutdown began (no entry in splitStates).
func TestWave5Lane13CloseSplitRuntimeShutdownWaitsWhenAlreadyClosed(t *testing.T) {
	a := &app{}
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})
	a.markShuttingDown()

	splitNativeTeardownWait.Add(1)
	release := make(chan struct{})
	go func() {
		<-release
		splitNativeTeardownWait.Done()
	}()

	done := make(chan struct{})
	go func() {
		a.closeSplitRuntime()
		close(done)
	}()

	select {
	case <-done:
		close(release)
		t.Fatal("closeSplitRuntime returned before in-flight split teardown finished during shutdown")
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("closeSplitRuntime did not unblock after in-flight split teardown finished")
	}
}

// TestWave5Lane13PlayerWindowCloseStopsAppleplayerSynchronously pins the macOS
// quit path: the appleplayer engine is main-thread-only and MyGo drops a
// RunOnMain posted after its event loop stops, so the close handler must stop
// and close it inline before the loop can exit. The async hook is left
// unexecuted on purpose; handing the engine to it is the regression.
func TestWave5Lane13PlayerWindowCloseStopsAppleplayerSynchronously(t *testing.T) {
	a := &app{}
	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	unsub := &wave5Lane13Closer{}
	a.player.nativeSurf = fake
	a.player.nativeUnsub = unsub

	prev := playerNativeSurfaceCloseAsync
	t.Cleanup(func() { playerNativeSurfaceCloseAsync = prev })
	asyncCalls := 0
	playerNativeSurfaceCloseAsync = func(func()) { asyncCalls++ }

	win := &mygo.Window{}
	m := &windowManager{app: a, playerWin: win}
	m.handlePlayerWindowClosed(win)

	if asyncCalls != 0 {
		t.Fatalf("appleplayer release used the droppable async hook %d times", asyncCalls)
	}
	if closed, stopped := splitNativeFakeClosed(fake); !closed || !stopped {
		t.Fatalf("appleplayer teardown = closed:%t stopped:%t, want both before the handler returned", closed, stopped)
	}
	if !unsub.closed.Load() {
		t.Fatal("native subscription was not closed")
	}
	if a.player.nativeSurf != nil {
		t.Fatal("player retained the closed native surface")
	}
}

// TestWave5Lane13PlayerWindowCloseDetachesBlockingSurfaceBeforeSession pins the
// player-window close ordering: progress is captured while the engine is still
// attached, the surface is detached before closePlayerSession's blocking Stop,
// and the engine is released afterwards. The fake Stop stalls until the test
// releases it, so a handler that stops the engine inline cannot return.
func TestWave5Lane13PlayerWindowCloseDetachesBlockingSurfaceBeforeSession(t *testing.T) {
	st := openMemoryStore(t)
	a := &app{store: st}
	a.settings.language = "简体中文"
	a.settings.recordPlaybackProgress = true
	base := newFakeNativePlayerSurface("test-native")
	fake := &wave5Lane13BlockingStopSurface{
		fakeNativePlayerSurface: base,
		stopEntered:             make(chan struct{}),
		stopRelease:             make(chan struct{}),
	}
	unsub := &wave5Lane13Closer{}
	a.player.nativeSurf = fake
	a.player.nativeUnsub = unsub
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 120, DurationSec: 600}
	a.player.isLocalFile = true
	a.player.localPath = "/tmp/wave5-lane13-close.mp4"

	prev := playerNativeSurfaceCloseAsync
	t.Cleanup(func() { playerNativeSurfaceCloseAsync = prev })
	var pendingMu sync.Mutex
	var pending func()
	playerNativeSurfaceCloseAsync = func(fn func()) {
		pendingMu.Lock()
		pending = fn
		pendingMu.Unlock()
	}
	var releaseOnce sync.Once
	releaseStop := func() { releaseOnce.Do(func() { close(fake.stopRelease) }) }
	runPending := func() {
		pendingMu.Lock()
		fn := pending
		pending = nil
		pendingMu.Unlock()
		if fn != nil {
			fn()
		}
	}

	win := &mygo.Window{}
	m := &windowManager{app: a, playerWin: win}
	handlerDone := make(chan struct{})
	go func() {
		m.handlePlayerWindowClosed(win)
		close(handlerDone)
	}()
	// Cleanups run LIFO: unblock the stalled engine, then release it, then make
	// sure the handler goroutine is gone before the store closes.
	t.Cleanup(func() {
		select {
		case <-handlerDone:
		case <-time.After(2 * time.Second):
		}
	})
	t.Cleanup(runPending)
	t.Cleanup(releaseStop)

	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		// Unblock and drain the handler before failing so its goroutine cannot
		// race the app teardown that follows the test.
		releaseStop()
		runPending()
		<-handlerDone
		t.Fatal("player window close blocked in the native Stop of closePlayerSession")
	}
	select {
	case <-fake.stopEntered:
		t.Fatal("native Stop ran on the UI thread before the surface was detached")
	default:
	}
	if a.player.nativeSurf != nil || !unsub.closed.Load() {
		t.Fatal("close handler did not detach the native surface first")
	}

	progress, ok, err := st.GetPlaybackProgress("local:/tmp/wave5-lane13-close.mp4")
	if err != nil || !ok {
		t.Fatalf("progress after close: found=%t err=%v", ok, err)
	}
	if progress.PositionSec < 119 || progress.PositionSec > 121 {
		t.Fatalf("saved position = %.1fs, want ≈120s captured while attached", progress.PositionSec)
	}

	releaseStop()
	releaseDone := make(chan struct{})
	go func() {
		runPending()
		close(releaseDone)
	}()
	select {
	case <-releaseDone:
	case <-time.After(2 * time.Second):
		t.Fatal("detached native surface was never released")
	}
	if closed, stopped := splitNativeFakeClosed(base); !closed || !stopped {
		t.Fatalf("detached engine release = closed:%t stopped:%t, want both", closed, stopped)
	}
}

// TestWave5Lane13SplitDarwinProxyLookupDefersOffUIThread pins the macOS split
// route: an ambiguous HTTP route on appleplayer resolves its system proxy
// policy on a worker after the tile surface exists, so the window never waits
// on a PAC script. The resolver is stalled until the test releases it, and the
// assignment must return first; the continuation then opens the raw URL when no
// proxy applies.
func TestWave5Lane13SplitDarwinProxyLookupDefersOffUIThread(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS system proxy policy is darwin-only")
	}
	a := splitNativeTestApp(t)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})

	prevEnv := splitNativeHasSystemProxyEnv
	prevSys := splitNativeEffectiveSystemProxy
	splitNativeHasSystemProxyEnv = func() bool { return false }
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	splitNativeEffectiveSystemProxy = func(string) (string, error) {
		enterOnce.Do(func() { close(entered) })
		<-release
		return "", nil
	}
	t.Cleanup(func() {
		splitNativeHasSystemProxyEnv = prevEnv
		splitNativeEffectiveSystemProxy = prevSys
	})
	releaseResolver := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseResolver)

	prevAsync := splitDarwinProxyLookupAsync
	var pending func()
	splitDarwinProxyLookupAsync = func(fn func()) { pending = fn }
	t.Cleanup(func() { splitDarwinProxyLookupAsync = prevAsync })

	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })

	cfg := a.activeConfig()
	assignDone := make(chan struct{})
	go func() {
		a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("macOS PAC 分屏", 171))
		close(assignDone)
	}()
	select {
	case <-assignDone:
	case <-time.After(2 * time.Second):
		// Let the blocking assignment finish before failing so its goroutine
		// cannot race the app teardown that follows the test.
		releaseResolver()
		<-assignDone
		t.Fatal("assignSplitSlotChannel blocked on the macOS system proxy resolver")
	}
	if pending == nil {
		t.Fatal("ambiguous macOS proxy route was not deferred to a worker")
	}
	if got := splitNativeFakeOpen(fake); got.URL != "" {
		t.Fatalf("surface opened before the proxy verdict: %q", got.URL)
	}
	s := a.splitState()
	if s.slots[0].nativeSurf != fake || s.slots[0].relaySess != nil {
		t.Fatalf("slot after deferred assignment = surface:%p relay:%+v, want the unopened surface and no relay", s.slots[0].nativeSurf, s.slots[0].relaySess)
	}

	releaseResolver()
	lookupDone := make(chan struct{})
	go func() {
		pending()
		close(lookupDone)
	}()
	select {
	case <-lookupDone:
	case <-time.After(2 * time.Second):
		t.Fatal("deferred proxy lookup never completed")
	}
	rawURL := "http://example.test/split-native/171.m3u8"
	if got := splitNativeFakeOpen(fake); got.URL != rawURL {
		t.Fatalf("open URL after deferred lookup = %q, want direct %q", got.URL, rawURL)
	}
	s = a.splitState()
	if s.slots[0].nativeSurf != fake || s.slots[0].relaySess != nil {
		t.Fatalf("slot after lookup = surface:%p relay:%+v, want the opened surface and no relay", s.slots[0].nativeSurf, s.slots[0].relaySess)
	}
	if s.slots[0].cancel != nil {
		t.Fatal("deferred lookup left its cancellation handle on the slot")
	}
}

// TestWave5Lane13SplitDarwinProxyLookupCancelledOnClose ensures a pending
// proxy lookup that loses its window never consults the resolver or opens the
// surface it held, and that the unopened surface is still released.
func TestWave5Lane13SplitDarwinProxyLookupCancelledOnClose(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS system proxy policy is darwin-only")
	}
	a := splitNativeTestApp(t)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})

	prevEnv := splitNativeHasSystemProxyEnv
	prevSys := splitNativeEffectiveSystemProxy
	splitNativeHasSystemProxyEnv = func() bool { return false }
	var resolverCalls atomic.Int64
	splitNativeEffectiveSystemProxy = func(string) (string, error) {
		resolverCalls.Add(1)
		return "", nil
	}
	t.Cleanup(func() {
		splitNativeHasSystemProxyEnv = prevEnv
		splitNativeEffectiveSystemProxy = prevSys
	})

	prevAsync := splitDarwinProxyLookupAsync
	var pending func()
	splitDarwinProxyLookupAsync = func(fn func()) { pending = fn }
	t.Cleanup(func() { splitDarwinProxyLookupAsync = prevAsync })

	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("macOS 关闭分屏", 172))
	if pending == nil {
		t.Fatal("ambiguous macOS proxy route was not deferred to a worker")
	}

	a.closeSplitRuntime()
	pending()
	if got := resolverCalls.Load(); got != 0 {
		t.Fatalf("canceled lookup consulted the system proxy resolver %d times", got)
	}
	if got := splitNativeFakeOpen(fake); got.URL != "" {
		t.Fatalf("canceled lookup opened the surface at %q", got.URL)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if closed, _ := splitNativeFakeClosed(fake); closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("canceled lookup leaked its unopened native surface")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestWave5Lane13SplitNativeProxyPlanSkipsLookupWhenRelayRequired pins the
// UI-thread planning split: a route whose relay requirement is already certain
// never asks for the macOS system proxy policy, so a PAC script is not
// evaluated; only the ambiguous direct-eligible HTTP route defers it.
func TestWave5Lane13SplitNativeProxyPlanSkipsLookupWhenRelayRequired(t *testing.T) {
	a := &app{}
	prevEnv := splitNativeHasSystemProxyEnv
	prevSys := splitNativeEffectiveSystemProxy
	var policyCalls atomic.Int64
	splitNativeHasSystemProxyEnv = func() bool {
		policyCalls.Add(1)
		return true
	}
	splitNativeEffectiveSystemProxy = func(string) (string, error) {
		policyCalls.Add(1)
		return "", nil
	}
	t.Cleanup(func() {
		splitNativeHasSystemProxyEnv = prevEnv
		splitNativeEffectiveSystemProxy = prevSys
	})

	httpsURL := "https://cdn.example.test/live/master.m3u8"
	httpURL := "http://cdn.example.test/live/master.m3u8"
	for _, tc := range []struct {
		name        string
		backendKind string
		engine      string
		rawURL      string
		opts        player.StreamOptions
		wantNeeds   bool
		wantLookup  bool
	}{
		{name: "https appleplayer", backendKind: backendKindAppleplayer, engine: player.EngineAuto1, rawURL: httpsURL, opts: player.StreamOptions{URL: httpsURL}, wantNeeds: true},
		{name: "explicit proxy", backendKind: backendKindAppleplayer, engine: player.EngineAuto1, rawURL: httpURL, opts: player.StreamOptions{URL: httpURL, ProxyURL: "http://127.0.0.1:7890"}, wantNeeds: true},
		{name: "disabled system proxy", backendKind: backendKindAppleplayer, engine: player.EngineAuto1, rawURL: httpURL, opts: player.StreamOptions{URL: httpURL, DisableSystemProxy: true}, wantNeeds: true},
		{name: "credential header", backendKind: backendKindAppleplayer, engine: player.EngineAuto1, rawURL: httpURL, opts: player.StreamOptions{URL: httpURL, Headers: map[string]string{"Authorization": "Bearer token"}}, wantNeeds: true},
		{name: "plain http appleplayer", backendKind: backendKindAppleplayer, engine: player.EngineAuto1, rawURL: httpURL, opts: player.StreamOptions{URL: httpURL}, wantLookup: true},
		{name: "avplayer http", backendKind: backendKindAppleplayer, engine: player.EngineAVPlayer, rawURL: httpURL, opts: player.StreamOptions{URL: httpURL}},
		{name: "libmpv http", backendKind: backendKindLibmpv, engine: player.EngineMPV, rawURL: httpURL, opts: player.StreamOptions{URL: httpURL}},
	} {
		policyCalls.Store(0)
		needsProxy, lookupNeeded := a.splitSlotNativeProxyPlan("darwin", tc.backendKind, tc.engine, tc.rawURL, tc.opts)
		if needsProxy != tc.wantNeeds || lookupNeeded != tc.wantLookup {
			t.Errorf("%s: plan = (needs:%t lookup:%t), want (needs:%t lookup:%t)", tc.name, needsProxy, lookupNeeded, tc.wantNeeds, tc.wantLookup)
		}
		if got := policyCalls.Load(); got != 0 {
			t.Errorf("%s: UI-thread plan evaluated the system proxy policy %d times", tc.name, got)
		}
	}
}

// TestWave5Lane13SplitMutedEOFHandoffAppliesOnUnmute pins the deferred audio
// handoff: a finite tile that ends while the window is muted must not move the
// selection behind silence, and restoring sound must move focus to the live
// sibling so unmuting is not silent.
func TestWave5Lane13SplitMutedEOFHandoffAppliesOnUnmute(t *testing.T) {
	a := splitNativeTestApp(t)
	var fakes []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes = append(fakes, f)
		return f, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, wave5Lane13SplitVODChannel("静音完结点播", 161))
	a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("静音直播", 162))
	if len(fakes) != 2 {
		t.Fatalf("native surfaces created = %d, want 2", len(fakes))
	}
	fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
	fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 8})
	a.focusSplitSlot(0)
	a.toggleSplitGlobalMute()
	if s := a.splitState(); !s.globalMuted || s.activeSlot != 0 {
		t.Fatalf("setup: globalMuted = %t, activeSlot = %d", s.globalMuted, s.activeSlot)
	}

	fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
	s := a.splitState()
	if s.activeSlot != 0 {
		t.Fatalf("muted EOF moved focus to %d before the user restored sound", s.activeSlot)
	}
	if !s.deferredAudioHandoff || s.deferredAudioHandoffIdx != 0 {
		t.Fatalf("muted EOF handoff = (pending:%t idx:%d), want slot 0 deferred", s.deferredAudioHandoff, s.deferredAudioHandoffIdx)
	}

	a.toggleSplitGlobalMute()
	s = a.splitState()
	if s.globalMuted {
		t.Fatal("unmute did not clear the window-wide mute")
	}
	if s.deferredAudioHandoff {
		t.Fatal("unmute did not consume the deferred EOF handoff")
	}
	if s.activeSlot != 1 {
		t.Fatalf("audio focus after unmute = %d, want the live sibling 1", s.activeSlot)
	}
	if splitNativeFakeMuted(fakes[1]) {
		t.Fatal("unmuting left the live sibling silent after the focused tile ended")
	}
	if !splitNativeFakeMuted(fakes[0]) {
		t.Fatal("finished tile stayed audible after the handoff")
	}
}

// TestWave5Lane13SplitExplicitFocusClearsDeferredEOFHandoff pins that a user's
// explicit tile choice while muted supersedes the pending EOF handoff, so a
// later unmute cannot move audio away from the chosen tile.
func TestWave5Lane13SplitExplicitFocusClearsDeferredEOFHandoff(t *testing.T) {
	a := splitNativeTestApp(t)
	var fakes []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes = append(fakes, f)
		return f, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, wave5Lane13SplitVODChannel("静音手动点播", 163))
	a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("静音手动直播", 164))
	fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
	fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 8})
	a.focusSplitSlot(0)
	a.toggleSplitGlobalMute()
	fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
	if s := a.splitState(); !s.deferredAudioHandoff {
		t.Fatal("muted EOF did not record a deferred handoff")
	}

	a.focusSplitSlot(1)
	s := a.splitState()
	if s.deferredAudioHandoff {
		t.Fatal("explicit focus kept the deferred EOF handoff")
	}
	if s.globalMuted || s.activeSlot != 1 {
		t.Fatalf("after explicit focus: globalMuted = %t, activeSlot = %d, want false/1", s.globalMuted, s.activeSlot)
	}
	if splitNativeFakeMuted(fakes[1]) {
		t.Fatal("explicitly focused tile stayed muted")
	}

	// A later mute/unmute cycle must not resurrect the stale handoff.
	a.toggleSplitGlobalMute()
	a.toggleSplitGlobalMute()
	if s = a.splitState(); s.activeSlot != 1 {
		t.Fatalf("later unmute moved focus to %d, want the user's choice 1", s.activeSlot)
	}
}

// TestWave5Lane13SplitDeferredProxyVerdictHonoursNewerAudioChoice pins the
// ordering between a delayed macOS proxy verdict and the user's audio choice.
// While a tile's route verdict is still on a worker, muting the window or
// selecting another tile supersedes the startup's audio claim; when the verdict
// lands, the tile opens with the latest mute/focus state instead of clearing
// the mute and stealing the focus.
func TestWave5Lane13SplitDeferredProxyVerdictHonoursNewerAudioChoice(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS system proxy policy is darwin-only")
	}
	for _, tc := range []struct {
		name          string
		choose        func(a *app)
		wantMuted     bool
		wantAudibleAt int
	}{
		{
			name:      "global mute",
			choose:    func(a *app) { a.toggleSplitGlobalMute() },
			wantMuted: true,
		},
		{
			name:          "select another tile",
			choose:        func(a *app) { a.focusSplitSlot(0) },
			wantAudibleAt: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := splitNativeTestApp(t)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})

			prevEnv := splitNativeHasSystemProxyEnv
			prevSys := splitNativeEffectiveSystemProxy
			splitNativeHasSystemProxyEnv = func() bool { return false }
			splitNativeEffectiveSystemProxy = func(string) (string, error) { return "", nil }
			t.Cleanup(func() {
				splitNativeHasSystemProxyEnv = prevEnv
				splitNativeEffectiveSystemProxy = prevSys
			})

			prevAsync := splitDarwinProxyLookupAsync
			var pending func()
			splitDarwinProxyLookupAsync = func(fn func()) { pending = fn }
			t.Cleanup(func() { splitDarwinProxyLookupAsync = prevAsync })

			// Tile 0 already owns the audio focus when tile 1's verdict queues.
			s := a.splitState()
			live := splitNativeTestChannel("延迟裁决直播一", 181)
			s.slots[0].channel = &live
			liveSurf := newFakeNativePlayerSurface(backendKindAppleplayer)
			s.slots[0].nativeSurf = liveSurf
			s.slots[0].nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 12}
			s.activeSlot = 0

			var fakes []*fakeNativePlayerSurface
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
				f := newFakeNativePlayerSurface(backendKindAppleplayer)
				fakes = append(fakes, f)
				return f, nil
			})
			cfg := a.activeConfig()
			a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("延迟裁决直播二", 182))
			if pending == nil {
				t.Fatal("ambiguous macOS proxy route was not deferred to a worker")
			}
			if len(fakes) != 1 {
				t.Fatalf("native surfaces created = %d, want 1", len(fakes))
			}
			deferred := fakes[0]
			if got := splitNativeFakeOpen(deferred); got.URL != "" {
				t.Fatalf("surface opened before the proxy verdict: %q", got.URL)
			}

			tc.choose(a)
			pending()

			s = a.splitState()
			if s.globalMuted != tc.wantMuted {
				t.Fatalf("after the delayed verdict: globalMuted = %t, want %t", s.globalMuted, tc.wantMuted)
			}
			if s.activeSlot != tc.wantAudibleAt {
				t.Fatalf("after the delayed verdict: activeSlot = %d, want %d", s.activeSlot, tc.wantAudibleAt)
			}
			if s.slots[1].claimAudioOnStart {
				t.Fatal("delayed startup kept its audio claim after a newer choice")
			}
			if got := splitNativeFakeOpen(deferred); got.URL != "http://example.test/split-native/182.m3u8" {
				t.Fatalf("open URL after the deferred verdict = %q", got.URL)
			}
			if !splitNativeFakeMuted(deferred) {
				t.Fatal("the delayed tile opened audible and overrode the user's newer choice")
			}
			if got := splitNativeFakeMuted(liveSurf); got != tc.wantMuted {
				t.Fatalf("tile 0 muted = %t, want %t after the user's choice", got, tc.wantMuted)
			}
		})
	}
}

// TestWave5Lane13SplitStaleAudioClaimKeepsNewestChoice covers the relay fallback
// half of the deferred-start rule: a startup claim recorded before an explicit
// mute must not clear that mute when the claim is finally consumed.
func TestWave5Lane13SplitStaleAudioClaimKeepsNewestChoice(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	first := splitNativeTestChannel("归属直播一", 183)
	second := splitNativeTestChannel("延迟启动直播二", 184)
	s.slots[0].channel = &first
	s.slots[1].channel = &second
	s.activeSlot = 0

	// The claim belongs to a startup begun before the user muted the window.
	s.slots[1].claimAudioOnStart = true
	a.toggleSplitGlobalMute()
	a.claimSplitSlotAudio(s, 1)

	if !s.globalMuted {
		t.Fatal("a stale startup claim cleared the user's global mute")
	}
	if s.activeSlot != 0 {
		t.Fatalf("a stale startup claim stole audio focus: activeSlot = %d, want 0", s.activeSlot)
	}
	if s.slots[1].claimAudioOnStart {
		t.Fatal("stale startup claim was not consumed")
	}
}

// TestWave5Lane13SplitOlderStartupCannotStealNewerChannelAudio pins the ordering
// between two channel assignments whose route verdicts are still queued. Each
// assignment begins its own audio claim; the channel selected later must own a
// strictly newer revision, so when the older verdict lands after the newer tile
// already took the focus, the older startup opens silent instead of stealing
// the sound back (review #3 P2).
func TestWave5Lane13SplitOlderStartupCannotStealNewerChannelAudio(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	first := splitNativeTestChannel("先分配直播一", 185)
	second := splitNativeTestChannel("后分配直播二", 186)
	s.slots[0].channel = &first
	s.slots[1].channel = &second
	s.activeSlot = 0

	// Two assignments queue their route verdicts; each begins its claim exactly
	// like assignSplitSlotChannelAtRoute does before the pipeline starts.
	beginSplitAudioClaim(s, 0)
	beginSplitAudioClaim(s, 1)

	// The later channel's verdict lands first and takes the audio focus.
	a.claimSplitSlotAudio(s, 1)
	if s.globalMuted {
		t.Fatal("the newer channel's verdict left the window muted")
	}
	if s.activeSlot != 1 {
		t.Fatalf("newer channel verdict: activeSlot = %d, want 1", s.activeSlot)
	}

	// The earlier channel's verdict lands afterwards. It must not steal the
	// focus from the channel the user selected later.
	a.claimSplitSlotAudio(s, 0)
	if s.activeSlot != 1 {
		t.Fatalf("older startup stole the audio focus: activeSlot = %d, want the newer channel 1", s.activeSlot)
	}
	if s.globalMuted {
		t.Fatal("older startup muted the window after the newer channel took the focus")
	}
	if s.slots[0].claimAudioOnStart {
		t.Fatal("older startup kept its audio claim after being superseded")
	}
}

// TestWave5Lane13SplitDelayedStartupCannotOverrideMainUnmute pins the ordering
// between an explicit main-player unmute and a split tile whose route verdict
// is still queued while the window is muted. The unmute must supersede the
// pending startup claim even though Split is already mute-flagged, so the
// delayed tile opens silent and never re-mutes the single player (review #3
// P2).
func TestWave5Lane13SplitDelayedStartupCannotOverrideMainUnmute(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	live := splitNativeTestChannel("静音分屏直播", 187)
	s.slots[0].channel = &live
	s.slots[0].nativeSurf = newFakeNativePlayerSurface("test-native")
	s.slots[0].nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 9}
	s.activeSlot = 0

	// The user mutes Split, then a new tile queues its route verdict.
	a.toggleSplitGlobalMute()
	if !s.globalMuted {
		t.Fatal("setup: the global mute did not apply")
	}
	pending := splitNativeTestChannel("延迟启动直播二", 188)
	s.slots[1].channel = &pending
	s.slots[1].loading = true
	beginSplitAudioClaim(s, 1)

	// Meanwhile the user explicitly unmutes the main player.
	a.player.muted = false
	a.player.playing = true
	a.player.loading = true
	a.notifyMainPlayerUnmuted()
	if a.player.muted {
		t.Fatal("setup: the explicit main-player unmute was undone")
	}
	if !s.globalMuted {
		t.Fatal("setup: the main-player unmute cleared Split's mute")
	}

	// The queued verdict lands: the delayed tile must honour both choices.
	s.slots[1].loading = false
	a.claimSplitSlotAudio(s, 1)
	if !s.globalMuted {
		t.Fatal("a delayed tile startup cleared Split's mute after an explicit main-player unmute")
	}
	if s.activeSlot != 0 {
		t.Fatalf("a delayed tile startup stole the audio focus: activeSlot = %d, want the existing tile 0", s.activeSlot)
	}
	if a.player.muted {
		t.Fatal("a delayed tile startup re-muted the explicitly unmuted main player")
	}
	if s.slots[1].claimAudioOnStart {
		t.Fatal("delayed tile startup kept its audio claim after the main player was unmuted")
	}
}

// TestWave5Lane13SplitAppleplayerTeardownRunsOnUIThread pins the macOS quit
// path for a split tile: appleplayer is main-thread-only and MyGo drops a
// RunOnMain posted after its event loop stops, so the split teardown must stop
// and close it synchronously instead of handing it to the droppable worker.
// libmpv keeps its blocking teardown on the tracked background worker.
func TestWave5Lane13SplitAppleplayerTeardownRunsOnUIThread(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		wantSync bool
	}{
		{name: "appleplayer", kind: backendKindAppleplayer, wantSync: true},
		{name: "libmpv", kind: backendKindLibmpv, wantSync: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{}
			a.settings.language = "简体中文"
			a.dispatchFn = func(func()) {}
			s := a.splitState()
			fake := newFakeNativePlayerSurface(tc.kind)
			s.slots[0].nativeSurf = fake

			prev := splitTeardownSurfacesAsync
			t.Cleanup(func() { splitTeardownSurfacesAsync = prev })
			var pending []func()
			splitTeardownSurfacesAsync = func(fn func()) { pending = append(pending, fn) }

			a.closeSplitRuntime()

			if tc.wantSync {
				if len(pending) != 0 {
					t.Fatalf("appleplayer teardown used the droppable async worker %d times", len(pending))
				}
				if closed, stopped := splitNativeFakeClosed(fake); !closed || !stopped {
					t.Fatalf("appleplayer teardown = closed:%t stopped:%t, want both before close returned", closed, stopped)
				}
				return
			}
			if len(pending) != 1 {
				t.Fatalf("libmpv teardown worker calls = %d, want 1", len(pending))
			}
			if closed, stopped := splitNativeFakeClosed(fake); closed || stopped {
				t.Fatal("libmpv's blocking teardown ran on the UI thread")
			}
			pending[0]()
			if closed, stopped := splitNativeFakeClosed(fake); !closed || !stopped {
				t.Fatalf("libmpv teardown = closed:%t stopped:%t, want both", closed, stopped)
			}
		})
	}
}

// TestWave5Lane13SplitReadoutUnmuteAppliesDeferredEOFHandoff pins the toolbar
// audio readout as a second unmute control: a finite tile that ended while the
// window was silent must hand its focus to the live sibling when the readout
// restores sound, exactly as the global mute toggle does.
func TestWave5Lane13SplitReadoutUnmuteAppliesDeferredEOFHandoff(t *testing.T) {
	a := splitNativeTestApp(t)
	var fakes []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes = append(fakes, f)
		return f, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, wave5Lane13SplitVODChannel("读数完结点播", 185))
	a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("读数直播", 186))
	if len(fakes) != 2 {
		t.Fatalf("native surfaces created = %d, want 2", len(fakes))
	}
	fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
	fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 8})
	a.focusSplitSlot(0)
	a.toggleSplitGlobalMute()
	fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
	if s := a.splitState(); !s.deferredAudioHandoff || s.deferredAudioHandoffIdx != 0 {
		t.Fatalf("setup: deferred handoff = (%t, %d), want slot 0 pending",
			s.deferredAudioHandoff, s.deferredAudioHandoffIdx)
	}

	a.handleSplitAudioReadoutClick()

	s := a.splitState()
	if s.globalMuted {
		t.Fatal("the audio readout did not restore sound")
	}
	if s.deferredAudioHandoff {
		t.Fatal("the audio readout dropped the deferred EOF handoff")
	}
	if s.activeSlot != 1 {
		t.Fatalf("audio focus after readout unmute = %d, want the live sibling 1", s.activeSlot)
	}
	if splitNativeFakeMuted(fakes[1]) {
		t.Fatal("the live sibling stayed silent after the readout restored sound")
	}
	if !splitNativeFakeMuted(fakes[0]) {
		t.Fatal("the finished tile stayed audible after the handoff")
	}
}

// TestWave5Lane13SplitMutedEOFHandoffSurvivesUnrelatedTileClose pins the other
// deferred-handoff control: closing a third, unrelated tile while the window is
// muted must not move audio focus away from the finished tile or drop the
// handoff that unmute still owes the user.
func TestWave5Lane13SplitMutedEOFHandoffSurvivesUnrelatedTileClose(t *testing.T) {
	a := splitNativeTestApp(t)
	var fakes []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes = append(fakes, f)
		return f, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, wave5Lane13SplitVODChannel("三格完结点播", 187))
	a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("三格直播一", 188))
	a.assignSplitSlotChannel(2, cfg.ID, splitNativeTestChannel("三格直播二", 189))
	if len(fakes) != 3 {
		t.Fatalf("native surfaces created = %d, want 3", len(fakes))
	}
	fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
	fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 8})
	fakes[2].emit(player.BackendSnapshot{State: "playing", PositionSec: 9})
	a.focusSplitSlot(0)
	a.toggleSplitGlobalMute()
	fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})

	a.closeSplitSlot(2)

	s := a.splitState()
	if !s.globalMuted {
		t.Fatal("closing an unrelated tile cleared the window mute")
	}
	if s.activeSlot != 0 {
		t.Fatalf("closing an unrelated tile moved audio focus to %d while muted, want the finished tile 0", s.activeSlot)
	}
	if !s.deferredAudioHandoff || s.deferredAudioHandoffIdx != 0 {
		t.Fatalf("closing an unrelated tile dropped the deferred handoff: (%t, %d)",
			s.deferredAudioHandoff, s.deferredAudioHandoffIdx)
	}

	a.toggleSplitGlobalMute()
	s = a.splitState()
	if s.activeSlot != 1 {
		t.Fatalf("audio focus after unmute = %d, want the live sibling 1", s.activeSlot)
	}
	if splitNativeFakeMuted(fakes[1]) {
		t.Fatal("the live sibling stayed silent after unmute")
	}
	if !splitNativeFakeMuted(fakes[0]) {
		t.Fatal("the finished tile stayed audible after the handoff")
	}
}

// TestWave5Lane13QuickPlayDASHManifestDetection pins the MPD payload check that
// rescues DASH served by script endpoints: XML declarations, comments, a
// DOCTYPE (including an internal subset), a BOM and a namespace-prefixed root
// are accepted; HTML, JSON, HLS, truncated documents and a lowercase root are
// not.
func TestWave5Lane13QuickPlayDASHManifestDetection(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{name: "plain", body: `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT10S"></MPD>`, want: true},
		{name: "bom", body: "\xef\xbb\xbf<MPD></MPD>", want: true},
		{name: "xml declaration", body: `<?xml version="1.0" encoding="UTF-8"?><MPD></MPD>`, want: true},
		{name: "comment", body: `<!-- generated --><MPD></MPD>`, want: true},
		{name: "doctype", body: `<!DOCTYPE MPD><MPD></MPD>`, want: true},
		{name: "doctype internal subset", body: `<!DOCTYPE MPD [<!ELEMENT MPD ANY>]><MPD/>`, want: true},
		{name: "namespace prefix", body: `<mpd:MPD xmlns:mpd="urn:mpeg:dash:schema:mpd:2011"></mpd:MPD>`, want: true},
		{name: "leading whitespace", body: "  \n\t<MPD></MPD>", want: true},
		{name: "html", body: `<!DOCTYPE html><html><body>no</body></html>`, want: false},
		{name: "json", body: `{"mpd":true}`, want: false},
		{name: "hls", body: "#EXTM3U\n#EXTINF:5,\nsegment.ts", want: false},
		{name: "empty", body: "", want: false},
		{name: "truncated declaration", body: `<?xml version="1.0"`, want: false},
		{name: "truncated root", body: `<MPD`, want: false},
		{name: "lowercase root", body: `<mpd/>`, want: false},
	} {
		if got := quickPlayLooksLikeDASHManifest([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: quickPlayLooksLikeDASHManifest(%q) = %t, want %t", tc.name, tc.body, got, tc.want)
		}
	}
}

// TestWave5Lane13QuickPlayDASHManifestRejectsTextBeforeRoot pins the prolog
// rule: only whitespace may precede the root element. encoding/xml reports both
// raw text and CDATA as CharData, so a server warning in either form must be
// rejected instead of being sent to DASH playback, while an XML declaration, a
// comment and whitespace stay accepted (review #3 P3).
func TestWave5Lane13QuickPlayDASHManifestRejectsTextBeforeRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{name: "plain text warning", body: "server warning\n<MPD/>", want: false},
		{name: "cdata warning", body: `<![CDATA[server warning]]><MPD/>`, want: false},
		{name: "xml declaration", body: `<?xml version="1.0" encoding="UTF-8"?><MPD/>`, want: true},
		{name: "comment", body: `<!-- server warning --><MPD/>`, want: true},
		{name: "whitespace", body: "\n\t  <MPD/>", want: true},
		{name: "prolog then whitespace and root", body: "<?xml version=\"1.0\"?>\n<!-- ok -->\n  <MPD/>", want: true},
	} {
		if got := quickPlayLooksLikeDASHManifest([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: quickPlayLooksLikeDASHManifest(%q) = %t, want %t", tc.name, tc.body, got, tc.want)
		}
	}
}

// TestWave5Lane13QuickPlayDASHRefineRescuesScriptEndpoint pins the refinement
// itself: a rejected 2xx probe becomes a single stream when the endpoint serves
// a DASH manifest, whether the MIME type names it or the bounded confirmation
// request finds an MPD root under a generic XML type. Terminal HTTP errors and
// non-manifest payloads keep their rejection.
func TestWave5Lane13QuickPlayDASHRefineRescuesScriptEndpoint(t *testing.T) {
	a := &app{}
	rejected := source.SniffOutcome{
		Kind:        source.SniffOutcomeRejected,
		Cacheable:   true,
		ContentType: "text/xml; charset=utf-8",
		StatusCode:  http.StatusOK,
		Detail:      "无法识别的响应内容",
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><MPD mediaPresentationDuration="PT30S"><Period></Period></MPD>`))
	}))
	t.Cleanup(srv.Close)

	out := a.refineQuickPlayDASHOutcome(context.Background(), srv.Client(), srv.URL+"/manifest.php?stream=1", nil, rejected)
	if out.Kind != source.SniffOutcomeSingleStream {
		t.Fatalf("DASH manifest under text/xml: kind = %q, detail = %q, want single stream", out.Kind, out.Detail)
	}
	if out.StatusCode != http.StatusOK || !out.Cacheable {
		t.Fatalf("refined outcome = %+v, want the original 2xx cacheable status", out)
	}

	// A MIME type that names the manifest settles it without another request.
	var requests atomic.Int64
	client := &http.Client{Transport: wave5Lane13RoundTripperFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("unexpected confirmation request")
	})}
	mimeRejected := rejected
	mimeRejected.ContentType = "application/dash+xml; charset=utf-8"
	out = a.refineQuickPlayDASHOutcome(context.Background(), client, "https://example.test/manifest.php", nil, mimeRejected)
	if out.Kind != source.SniffOutcomeSingleStream {
		t.Fatalf("DASH MIME rejection: kind = %q, want single stream", out.Kind)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("DASH MIME shortcut issued %d confirmation requests, want 0", got)
	}

	// A terminal HTTP error keeps its rejection even with a manifest MIME type.
	notFound := source.SniffOutcome{
		Kind:        source.SniffOutcomeRejected,
		ContentType: "application/dash+xml",
		StatusCode:  http.StatusNotFound,
		Detail:      "服务器返回异常状态码 HTTP 404",
	}
	if out = a.refineQuickPlayDASHOutcome(context.Background(), client, "https://example.test/missing.php", nil, notFound); out.Kind != source.SniffOutcomeRejected {
		t.Fatalf("404 rejection became %q, want rejected", out.Kind)
	}

	// A 2xx body that is not an MPD stays rejected.
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body>not a manifest</body></html>`))
	}))
	t.Cleanup(htmlSrv.Close)
	if out = a.refineQuickPlayDASHOutcome(context.Background(), htmlSrv.Client(), htmlSrv.URL+"/manifest.php", nil, rejected); out.Kind != source.SniffOutcomeRejected {
		t.Fatalf("HTML payload became %q, want rejected", out.Kind)
	}
}

// TestWave5Lane13QuickPlayDASHRefineValidatesXMLRoot pins the bounded
// confirmation request's root check end to end: a DOCTYPE with an internal
// subset still precedes a valid <MPD> and is accepted, while a truncated
// "<MPD" and a lowercase "<mpd/>" are rejected instead of being mistaken for a
// manifest.
func TestWave5Lane13QuickPlayDASHRefineValidatesXMLRoot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch r.URL.Query().Get("payload") {
		case "doctype-subset":
			_, _ = w.Write([]byte(`<!DOCTYPE MPD [<!ELEMENT MPD ANY>]><MPD/>`))
		case "truncated":
			_, _ = w.Write([]byte(`<MPD`))
		case "lowercase":
			_, _ = w.Write([]byte(`<mpd/>`))
		}
	}))
	t.Cleanup(srv.Close)

	a := &app{}
	rejected := source.SniffOutcome{
		Kind:        source.SniffOutcomeRejected,
		Cacheable:   true,
		ContentType: "text/xml; charset=utf-8",
		StatusCode:  http.StatusOK,
		Detail:      "无法识别的响应内容",
	}
	for _, tc := range []struct {
		payload string
		want    bool
	}{
		{payload: "doctype-subset", want: true},
		{payload: "truncated", want: false},
		{payload: "lowercase", want: false},
	} {
		out := a.refineQuickPlayDASHOutcome(context.Background(), srv.Client(), srv.URL+"/manifest.php?payload="+tc.payload, nil, rejected)
		if got := out.Kind == source.SniffOutcomeSingleStream; got != tc.want {
			t.Errorf("%s: refined kind = %q, want DASH accepted = %t", tc.payload, out.Kind, tc.want)
		}
	}
}

// TestWave5Lane13QuickPlayScriptEndpointDASHAccepted covers the Quick Play
// wiring end to end: a /manifest.php endpoint that serves a valid MPD as
// text/xml is no longer a terminal probe rejection, so the submission reaches
// playQuickRecord (observed through its own input validation) instead of
// reporting a failed link probe.
func TestWave5Lane13QuickPlayScriptEndpointDASHAccepted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT30S"><Period></Period></MPD>`))
	}))
	t.Cleanup(srv.Close)

	a := &app{}
	a.settings.language = "简体中文"
	t.Cleanup(func() { appLinkProbesByApp.Delete(a) })
	done := make(chan struct{}, 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) {
		fn()
		select {
		case done <- struct{}{}:
		default:
		}
	}})
	raw := srv.URL + "/manifest.php?stream=1"
	a.quickPlayURL = raw
	// An invalid header line passes the probe (it parses to no headers) but is
	// rejected by playQuickRecord's own validation, which marks that playback
	// was reached without opening a player window in the test.
	a.quickPlayHeaders = "not-a-valid-header-line"
	a.quickPlayUA = ""
	a.quickPlayReferer = ""
	a.quickPlayHTTPProxy = ""
	a.quickPlaySOCKS5Proxy = ""

	a.sniffQuickPlayURLAsync(raw)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("quick play probe never completed")
	}
	wantErr := i18n.T("简体中文", "自定义请求头 (每行 Key: Value)")
	if a.quickPlayError != wantErr {
		t.Fatalf("quickPlayError = %q, want the playQuickRecord validation %q (DASH manifest must reach playback)", a.quickPlayError, wantErr)
	}
}
