package main

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

func TestSplitDASHVODRelayOptions(t *testing.T) {
	a := newTestAppWithStore(t)
	ch := model.Channel{
		model.KeyURL:         "https://example.test/watch",
		model.KeyFusionVideo: "https://cdn.example.test/video.m4s",
		model.KeyFusionAudio: "https://cdn.example.test/audio.m4s",
		model.KeyAudioDelay:  "400",
		model.KeyVideoDelay:  "50",
		model.KeyMediaMode:   "vod",
	}
	opts, err := a.splitSlotStreamOptions(nil, ch, ch.URL())
	if err != nil {
		t.Fatal(err)
	}
	if opts.URL != ch[model.KeyFusionVideo] || opts.FusionAudioURL != ch[model.KeyFusionAudio] ||
		opts.FusionAudioOffsetMs != 350 || !opts.IsFinite {
		t.Fatalf("unexpected split relay options: %+v", opts)
	}
}

func TestSplitFusionLocalAudioUsesConfigOrigin(t *testing.T) {
	a := newTestAppWithStore(t)
	ch := model.Channel{
		model.KeyFusionVideo: "https://cdn.example.test/video.m4s",
		model.KeyFusionAudio: "file:///tmp/local-audio.m4a",
	}
	for _, tc := range []struct {
		name string
		kind model.ConfigType
	}{
		{"remote", model.ConfigTypeRemote},
		{"local", model.ConfigTypeLocal},
		{"blank", model.ConfigTypeBlank},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &model.Config{ID: tc.name, Type: tc.kind, Channels: []model.Channel{ch}}
			cfg.NormalizeDefaults()
			if err := a.store.SaveConfig(cfg); err != nil {
				t.Fatalf("SaveConfig(%s): %v", tc.name, err)
			}
			opts, err := a.splitSlotStreamOptions(cfg, ch, ch.URL())
			if tc.kind == model.ConfigTypeRemote {
				if !errors.Is(err, errSplitLocalOrigin) {
					t.Fatalf("remote playlist with local audio returned %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if opts.URL != ch[model.KeyFusionVideo] || opts.FusionAudioURL != ch[model.KeyFusionAudio] ||
				!opts.AllowLocalFile || !opts.IsFinite {
				t.Fatalf("local audio did not carry relay permissions and finite metadata: %+v", opts)
			}
		})
	}
}

func TestSplitNativeHandoffSanitizesPosition(t *testing.T) {
	ch := splitNativeTestChannel("VOD", 1)
	ch[model.KeyMediaMode] = "vod"
	slot := &splitSlot{
		channel:     &ch,
		nativeSurf:  newFakeNativePlayerSurface("test-native"),
		nativeSnap:  player.BackendSnapshot{State: "paused", DurationSec: 100},
		activeRoute: 0,
	}
	for _, tc := range []struct {
		name    string
		seconds float64
		want    time.Duration
	}{
		{"nan", math.NaN(), 0},
		{"negative", -8, 0},
		{"infinite", math.Inf(1), 0},
		{"valid", 24.5, 24500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slot.nativeSnap.PositionSec = tc.seconds
			got := splitSlotPlayerStartPoint(slot)
			if got.position != tc.want || got.duration != 100*time.Second || !got.finite {
				t.Fatalf("handoff start point = %+v, want position %v and duration 100s", got, tc.want)
			}
		})
	}
}

func TestSplitNativeWakeResumesVODAndReconnectsLive(t *testing.T) {
	for _, mode := range []string{"vod", "live"} {
		t.Run(mode, func(t *testing.T) {
			a := splitNativeTestApp(t)
			fake := newFakeNativePlayerSurface("test-native")
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
			ch := splitNativeTestChannel(mode, 1)
			ch[model.KeyMediaMode] = mode
			a.assignSplitSlotChannel(0, "", ch)
			s, _ := a.lookupSplitState()
			slot := &s.slots[0]
			oldID := slot.startID
			a.applySplitNativeSnapshot(oldID, s.windowGen, fake, player.BackendSnapshot{State: "playing", PositionSec: 38.5})

			if !a.pauseSplitSlotsForSuspend() || !slot.powerPaused {
				t.Fatal("suspend did not pause tile")
			}
			// Network loss can reset the sleep-time snapshot before wake.
			a.applySplitNativeSnapshot(oldID, s.windowGen, fake, player.BackendSnapshot{State: "failed"})
			a.resumeSplitSlotsAfterSuspend()
			if slot.startID == oldID || slot.powerPaused {
				t.Fatalf("wake did not start a new attempt: %+v", slot)
			}
			a.applySplitNativeSnapshot(slot.startID, s.windowGen, fake, player.BackendSnapshot{State: "loading"})
			if fake.seekPos != 0 {
				t.Fatal("seek sent before the decoder was ready")
			}
			want := time.Duration(0)
			if mode == "vod" {
				want = 38*time.Second + 500*time.Millisecond
			}
			if slot.wakePosition != want {
				t.Fatalf("wake position = %v, want %v", slot.wakePosition, want)
			}
			a.applySplitNativeSnapshot(slot.startID, s.windowGen, fake, player.BackendSnapshot{State: "ready"})
			if fake.seekPos != want.Seconds() || slot.wakePosition != 0 {
				t.Fatalf("sent seek=%v, pending=%v, want seek %v and no pending seek", fake.seekPos, slot.wakePosition, want)
			}
		})
	}
}

func TestSplitRelayWakeResumesVODWithoutDecoderDuration(t *testing.T) {
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	ch := splitNativeTestChannel("DASH VOD", 1)
	ch[model.KeyMediaMode] = "vod"
	s := a.splitState()
	slot := &s.slots[0]
	slot.channel = &ch
	slot.startID = nextSplitStartID()
	old, err := ui.NewVideoPlayer(&zeroDurationVODDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(old.Close)
	old.Seek(38 * time.Second)
	slot.vp = old
	slot.relaySess = &player.Session{}
	if !a.pauseSplitSlotsForSuspend() {
		t.Fatal("suspend did not pause the relay tile")
	}

	var seeked time.Duration
	a.testOpenVideoURL = func(string) (*ui.VideoPlayer, error) {
		return ui.NewVideoPlayer(&recordingSplitWakeDecoder{seeked: &seeked})
	}
	previous := splitSlotPlaybackFn
	t.Cleanup(func() { splitSlotPlaybackFn = previous })
	splitSlotPlaybackFn = func(a *app, idx int, _ model.Channel) {
		a.finishSplitStartup(s.slots[idx].startID, s.windowGen, &player.Session{}, nil)
	}
	a.resumeSplitSlotsAfterSuspend()
	view := newUITester(t, a.splitWindowView, 480, 320)
	view.Frame()
	view.Advance(splitLivePollInterval)
	if slot.vp == old || seeked != 38*time.Second || slot.wakePosition != 0 {
		t.Fatalf("wake seek = %v, pending = %v", seeked, slot.wakePosition)
	}
}

type recordingSplitWakeDecoder struct {
	zeroDurationVODDecoder
	seeked *time.Duration
}

func (d *recordingSplitWakeDecoder) Seek(pos time.Duration) (time.Duration, error) {
	*d.seeked = pos
	return d.zeroDurationVODDecoder.Seek(pos)
}

// splitNativeTestApp builds an app whose split window is allowed to use the
// in-process native engine: the headless video-open guard is lifted and auto
// probes mark the UI as live, as a real window manager does.
func splitNativeTestApp(t *testing.T) *app {
	t.Helper()
	a := newApp()
	t.Cleanup(a.shutdown)
	t.Cleanup(a.closeSplitRuntime)
	a.settings.language = "简体中文"
	a.settings.splitLayoutMode = "grid"
	a.disableVideoOpen = false
	a.enableAutoProbes = true
	return a
}

// splitNativeTestChannel builds a uniquely named live channel for slot tests.
func splitNativeTestChannel(name string, n int) model.Channel {
	ch := model.Channel{
		model.KeyName:       name,
		model.KeyURL:        fmt.Sprintf("http://example.test/split-native/%d.m3u8", n),
		model.KeyGroupTitle: "原生分屏测试",
	}
	ch.EnsureKey()
	return ch
}

// installSplitNativeConstructor replaces the platform engine constructor for
// one test and restores it afterwards.
func installSplitNativeConstructor(t *testing.T, fn func() (nativePlayerSurface, error)) {
	t.Helper()
	prev := newNativePlayerSurface
	newNativePlayerSurface = fn
	t.Cleanup(func() { newNativePlayerSurface = prev })
}

// The fake surface records its state behind mu; these accessors keep the
// native split tests race-free when they read what the UI thread wrote.

func splitNativeFakeOpen(f *fakeNativePlayerSurface) player.BackendOpenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openReq
}

func splitNativeFakeMuted(f *fakeNativePlayerSurface) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.muted
}

func splitNativeFakeVolume(f *fakeNativePlayerSurface) float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.volume
}

func splitNativeFakeClosed(f *fakeNativePlayerSurface) (closed, stopped bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed, f.stopped
}

func splitNativeFakeListeners(f *fakeNativePlayerSurface) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.listeners)
}

// TestSplitNativeTileOpensInProcessSurface covers the happy path: an eligible
// live tile opens on the platform engine with the channel's HTTP identity and
// the window's transport/decode switches, renders through the surface, and
// uses a zero-FFmpeg proxy on Windows. The request comes from the shared APTV
// Ch. 7.1 policy, so HomePod audio advance and the buffer clamp land on the
// tile exactly as they do in the single player. Speed is the one deliberate
// difference: a split tile always starts at 1x instead of inheriting the
// single player's VOD rate choice.
func TestSplitNativeTileOpensInProcessSurface(t *testing.T) {
	a := splitNativeTestApp(t)
	fake := newFakeNativePlayerSurface("test-native")
	surface := &splitNativeRenderLog{fakeNativePlayerSurface: fake}
	constructed := 0
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		constructed++
		return surface, nil
	})

	a.settings.defaultPlayer = "自动 2"
	a.settings.hardwareDecode = true
	a.settings.secondOpen = true
	a.settings.autoDeinterlace = true
	a.settings.deinterlaceDoubleRate = true
	a.settings.rtspOverTCP = true
	a.settings.defaultAspect = "16:9"
	a.settings.homePodMode = true
	a.settings.preferredDPI = "流畅优先"
	a.settings.playTimeout = 3
	a.settings.forceAVSync = true
	a.settings.miniBufferTime = 42 // beyond the policy's 30s ceiling
	a.player.volume = 0.35
	a.player.rateIdx = 4 // rateValues[4] = 1.5
	a.player.audioOffsetM = 260
	a.player.qualityEnhance = true

	ch := splitNativeTestChannel("原生分屏一台", 1)
	ch[model.KeyHTTPUserAgent] = "KankanNative/9.9"
	ch[model.KeyHTTPReferrer] = "http://portal.test/"
	// A safe header can go directly to the engine on platforms that open
	// remote HTTP themselves. On Windows the local relay owns it.
	ch[model.KeyHTTPHeader] = "Accept-Language: zh-CN"

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, ch)

	s := a.splitState()
	slot := &s.slots[0]
	if constructed != 1 {
		t.Fatalf("native constructor called %d times, want 1", constructed)
	}
	if slot.nativeSurf != surface {
		t.Fatalf("slot native surface = %#v, want the recorder", slot.nativeSurf)
	}
	if slot.nativeUnsub == nil {
		t.Fatal("native surface subscription was not kept")
	}
	if slot.vp != nil || (slot.relaySess != nil) != (runtime.GOOS == "windows" || runtime.GOOS == "linux") {
		t.Fatal("a native tile must not open the relay + ui/video pipeline")
	}
	if slot.loading || slot.errMsg != "" {
		t.Fatalf("native tile state = loading:%t err:%q, want a live tile", slot.loading, slot.errMsg)
	}

	req := splitNativeFakeOpen(fake)
	// 自动 2 starts on full AVPlayer, which has no audio-delay control; the
	// shared engine policy selects KSPlayer for the tile's HomePod delay.
	if req.Engine != player.EngineKSPlayer {
		t.Fatalf("Open engine = %q, want %q", req.Engine, player.EngineKSPlayer)
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "linux" {
		if req.URL != slot.relaySess.LocalURL || req.UserAgent != "" || req.Referer != "" || len(req.Headers) != 0 {
			t.Fatalf("expected a credential-free native relay open, got %+v", req)
		}
	} else {
		if req.URL != ch.URL() {
			t.Fatalf("Open URL = %q, want %q", req.URL, ch.URL())
		}
		if req.UserAgent != "KankanNative/9.9" {
			t.Fatalf("Open User-Agent = %q, want the channel UA", req.UserAgent)
		}
		if req.Referer != "http://portal.test/" {
			t.Fatalf("Open Referer = %q, want the channel referer", req.Referer)
		}
		if req.Headers["Accept-Language"] != "zh-CN" {
			t.Fatalf("Open headers = %#v, want Accept-Language: zh-CN", req.Headers)
		}
	}
	if !req.HardwareDecode || !req.SecondOpen || !req.AutoDeinterlace ||
		!req.DeinterlaceDoubleRate || !req.RTSPOverTCP {
		t.Fatalf("transport/decode switches not forwarded: %+v", req)
	}
	if !req.AutoPlay {
		t.Fatal("a native split tile must auto-play on open")
	}
	if req.Muted {
		t.Fatal("the audio-focus tile must open unmuted")
	}
	if req.AspectMode != 1 {
		t.Fatalf("Open AspectMode = %d, want 1 for 16:9", req.AspectMode)
	}
	if req.Volume != 0.35 {
		t.Fatalf("Open volume = %v, want the main player's 0.35", req.Volume)
	}
	if req.Rate != 1 {
		t.Fatalf("Open rate = %v, want normal 1x regardless of the main player's %v", req.Rate, rateValues[a.player.rateIdx])
	}
	if req.AudioDelayMs != -player.HomePodAudioDelayCompensationMs {
		t.Fatalf("Open audio delay = %d, want only the HomePod advance", req.AudioDelayMs)
	}
	if req.MiniBufferSec != 30 {
		t.Fatalf("Open mini buffer = %v, want the policy's 30s clamp", req.MiniBufferSec)
	}
	if req.PreferredDPI != "low" || req.TimeoutSec != 3 || !req.ForceAVSync {
		t.Fatalf("quality, timeout, or A/V sync settings were not forwarded: %+v", req)
	}
	if !req.QualityEnhance || req.FrameInterp {
		t.Fatalf("video filters not forwarded: %+v", req)
	}
	if got := splitNativeFakeVolume(fake); got != 0.35 {
		t.Fatalf("audio focus volume = %v, want 0.35", got)
	}
	if splitNativeFakeMuted(fake) {
		t.Fatal("the audio-focus tile must be unmuted after audio focus is applied")
	}

	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()
	renders := surface.rendered()
	if len(renders) != 1 || !strings.HasPrefix(renders[0], "sp-native-") {
		t.Fatalf("tile did not render once under its load identity: %#v", renders)
	}
}

// TestSplitNativeAudioFocusMuteAndVolume covers audio focus across several
// native tiles: exactly the focus slot is audible, global mute silences every
// tile, and the state follows a swap because the surface travels with its slot.
func TestSplitNativeAudioFocusMuteAndVolume(t *testing.T) {
	a := splitNativeTestApp(t)
	a.player.volume = 0.6
	var fakes []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes = append(fakes, f)
		return f, nil
	})

	cfg := a.activeConfig()
	for i := 0; i < 3; i++ {
		a.assignSplitSlotChannel(i, cfg.ID, splitNativeTestChannel(fmt.Sprintf("原生分屏%d", i+1), i+1))
	}
	if len(fakes) != 3 {
		t.Fatalf("native surfaces created = %d, want 3", len(fakes))
	}
	s := a.splitState()
	if s.activeSlot != 2 {
		t.Fatalf("activeSlot after assigning three tiles = %d, want 2", s.activeSlot)
	}
	for i := 0; i < 3; i++ {
		wantMuted := i != 2
		if got := splitNativeFakeMuted(fakes[i]); got != wantMuted {
			t.Fatalf("tile %d muted = %v, want %v", i+1, got, wantMuted)
		}
		if got := splitNativeFakeVolume(fakes[i]); got != 0.6 {
			t.Fatalf("tile %d volume = %v, want 0.6", i+1, got)
		}
	}

	// Focusing another tile silences the previous one.
	a.focusSplitSlot(0)
	if s.activeSlot != 0 {
		t.Fatalf("activeSlot after focus = %d, want 0", s.activeSlot)
	}
	if splitNativeFakeMuted(fakes[0]) {
		t.Fatal("the focused tile must be unmuted")
	}
	for i := 1; i < 3; i++ {
		if !splitNativeFakeMuted(fakes[i]) {
			t.Fatalf("tile %d must be muted while tile 1 has audio focus", i+1)
		}
	}

	// Global mute silences every tile; unmuting restores only the focus tile.
	a.toggleSplitGlobalMute()
	for i := 0; i < 3; i++ {
		if !splitNativeFakeMuted(fakes[i]) {
			t.Fatalf("tile %d must be muted under global mute", i+1)
		}
	}
	a.toggleSplitGlobalMute()
	if splitNativeFakeMuted(fakes[0]) {
		t.Fatal("the focus tile must be audible again after global unmute")
	}
	for i := 1; i < 3; i++ {
		if !splitNativeFakeMuted(fakes[i]) {
			t.Fatalf("tile %d must stay muted after global unmute", i+1)
		}
	}

	// Swapping with the primary view moves the surface and its audio focus.
	a.swapSplitSlotWithMain(1)
	if s.slots[0].nativeSurf != fakes[1] || s.slots[1].nativeSurf != fakes[0] {
		t.Fatal("swap must move each native surface with its slot")
	}
	if s.activeSlot != 0 {
		t.Fatalf("activeSlot after swap = %d, want 0", s.activeSlot)
	}
	if splitNativeFakeMuted(fakes[1]) {
		t.Fatal("the swapped-in primary tile must be audible")
	}
	if !splitNativeFakeMuted(fakes[0]) || !splitNativeFakeMuted(fakes[2]) {
		t.Fatal("the other tiles must stay muted after the swap")
	}
}

// TestSplitNativeTeardownStopsClosesAndUnsubscribes covers every teardown
// path: closing one tile and closing the whole window both unsubscribe,
// stop and close the surface.
func TestSplitNativeTeardownStopsClosesAndUnsubscribes(t *testing.T) {
	a := splitNativeTestApp(t)
	var fakes []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes = append(fakes, f)
		return f, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("原生分屏一台", 11))
	a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("原生分屏二台", 12))
	if len(fakes) != 2 {
		t.Fatalf("native surfaces created = %d, want 2", len(fakes))
	}
	for i, f := range fakes {
		if got := splitNativeFakeListeners(f); got != 1 {
			t.Fatalf("tile %d listeners = %d, want 1", i+1, got)
		}
	}

	// Telemetry pushed by the engine lands on the owning slot.
	fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 12, Width: 1920, Height: 1080})
	s := a.splitState()
	if snap := s.slots[0].nativeSnap; snap.State != "playing" || snap.PositionSec != 12 || snap.Width != 1920 {
		t.Fatalf("native snapshot not applied: %#v", snap)
	}

	// Closing one tile releases only that surface.
	a.closeSplitSlot(0)
	s = a.splitState()
	closed, stopped := splitNativeFakeClosed(fakes[0])
	if !closed || !stopped {
		t.Fatalf("closed tile surface = closed:%t stopped:%t, want both", closed, stopped)
	}
	if got := splitNativeFakeListeners(fakes[0]); got != 0 {
		t.Fatalf("closed tile listeners = %d, want 0", got)
	}
	if s.slots[0].nativeSurf != nil || s.slots[0].nativeUnsub != nil {
		t.Fatal("closed tile still holds its native surface or subscription")
	}
	if !reflect.DeepEqual(s.slots[0].nativeSnap, player.BackendSnapshot{}) {
		t.Fatalf("closed tile kept stale telemetry: %#v", s.slots[0].nativeSnap)
	}
	if closed, _ := splitNativeFakeClosed(fakes[1]); closed {
		t.Fatal("closing one tile must leave the other surface open")
	}

	// A late snapshot from the closed surface is ignored rather than panicking.
	fakes[0].emit(player.BackendSnapshot{State: "failed", Error: "late"})

	// Closing the window releases the remaining surface and drops the runtime.
	a.closeSplitRuntime()
	closed, stopped = splitNativeFakeClosed(fakes[1])
	if !closed || !stopped {
		t.Fatalf("window teardown surface = closed:%t stopped:%t, want both", closed, stopped)
	}
	if got := splitNativeFakeListeners(fakes[1]); got != 0 {
		t.Fatalf("window teardown listeners = %d, want 0", got)
	}
	if a.splitWindowOpen() {
		t.Fatal("closeSplitRuntime must drop the split runtime")
	}
}

// TestSplitNativeFallsBackWhenSurfaceUnavailable covers the graceful fallback:
// both a constructor error (errors.ErrUnsupported on platforms without an
// engine) and an Open error leave the tile to the existing relay pipeline, with
// the failed surface closed and no native state attached.
func TestSplitNativeFallsBackWhenSurfaceUnavailable(t *testing.T) {
	t.Run("constructor unsupported", func(t *testing.T) {
		a := splitNativeTestApp(t)
		calls := 0
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
			calls++
			return nil, errors.ErrUnsupported
		})
		// The missing dispatcher stops the fallback before starting FFmpeg.
		cfg := a.activeConfig()
		a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("不支持频道", 21))

		s := a.splitState()
		slot := &s.slots[0]
		if calls != 1 {
			t.Fatalf("native constructor calls = %d, want 1", calls)
		}
		if slot.nativeSurf != nil || slot.nativeUnsub != nil {
			t.Fatal("an unsupported surface must not attach to the slot")
		}
		if slot.loading {
			t.Fatal("the failed native attempt must fall through to the relay error path")
		}
		if want := i18n.T(a.settings.language, "播放运行时未就绪"); slot.errMsg != want {
			t.Fatalf("fallback error = %q, want %q", slot.errMsg, want)
		}
	})

	t.Run("open error", func(t *testing.T) {
		a := splitNativeTestApp(t)
		fake := newFakeNativePlayerSurface("test-native")
		fake.openErr = errors.New("open boom")
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
			return fake, nil
		})
		cfg := a.activeConfig()
		a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("打开失败频道", 22))

		s := a.splitState()
		slot := &s.slots[0]
		if slot.nativeSurf != nil || slot.nativeUnsub != nil {
			t.Fatal("a surface whose Open failed must not attach to the slot")
		}
		if closed, _ := splitNativeFakeClosed(fake); !closed {
			t.Fatal("a surface whose Open failed must be closed, not leaked")
		}
		if want := i18n.T(a.settings.language, "播放运行时未就绪"); slot.errMsg != want {
			t.Fatalf("fallback error = %q, want %q", slot.errMsg, want)
		}
	})
}

// TestSplitNativeAsyncFailureFallsBackToRelayOnce covers the asynchronous
// decode failure: a "failed" snapshot releases the native surface and restarts
// the tile exactly once on the relay + ui/video pipeline. Late failure reports
// are no-ops, and loading another channel gives the new stream its own native
// attempt, so a broken engine can never loop playback between engines.
func TestSplitNativeAsyncFailureFallsBackToRelayOnce(t *testing.T) {
	a := splitNativeTestApp(t)
	var fakes []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes = append(fakes, f)
		return f, nil
	})
	// The missing dispatcher stops the relay fallback before touching the network.
	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("异步失败频道", 71))
	if len(fakes) != 1 {
		t.Fatalf("native surfaces created = %d, want 1", len(fakes))
	}
	fake := fakes[0]

	s := a.splitState()
	slot := &s.slots[0]
	if slot.nativeSurf != fake {
		t.Fatal("test setup: the tile did not open natively")
	}
	nativeStartID, winGen := slot.startID, s.windowGen

	fake.emit(player.BackendSnapshot{State: "failed", Error: "decoder rejected the stream"})

	if !slot.nativeFallbackToRelay {
		t.Fatal("a failed native snapshot must mark the tile as relay-backed")
	}
	if slot.nativeSurf != nil || slot.nativeUnsub != nil {
		t.Fatal("the failed native surface must be released")
	}
	if closed, stopped := splitNativeFakeClosed(fake); !closed || !stopped {
		t.Fatalf("failed surface = closed:%t stopped:%t, want both", closed, stopped)
	}
	if got := splitNativeFakeListeners(fake); got != 0 {
		t.Fatalf("failed surface listeners = %d, want 0", got)
	}
	if len(fakes) != 1 {
		t.Fatalf("native surfaces created = %d, want 1: the fallback must not reopen the engine", len(fakes))
	}
	if want := i18n.T(a.settings.language, "播放运行时未就绪"); slot.errMsg != want {
		t.Fatalf("fallback result = %q, want the relay path's %q", slot.errMsg, want)
	}
	if slot.loading {
		t.Fatal("the failed tile must not keep loading")
	}

	// A late duplicate — queued before the release or replayed by the engine —
	// must not restart anything or overwrite the tile's state.
	a.applySplitNativeSnapshot(nativeStartID, winGen, fake, player.BackendSnapshot{State: "failed", Error: "late duplicate"})
	fake.emit(player.BackendSnapshot{State: "failed", Error: "late duplicate"})
	if len(fakes) != 1 {
		t.Fatalf("late failure created %d surfaces, want 1", len(fakes))
	}
	if slot.errMsg != i18n.T(a.settings.language, "播放运行时未就绪") {
		t.Fatalf("late failure overwrote the tile state: %q", slot.errMsg)
	}
	if slot.nativeSurf != nil {
		t.Fatal("late failure reopened a native surface")
	}

	// Assigning another channel is a new load: the fallback state resets and the
	// new stream gets its own native attempt. The failed surface was closed by
	// the fallback, so a fresh one is built; a healthy tile instead reuses its
	// warm surface (see TestSplitNativeWarmSurfaceReuseOnChannelChange).
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("异步失败频道二", 72))
	if len(fakes) != 2 {
		t.Fatalf("native surfaces after a channel change = %d, want 2", len(fakes))
	}
	slot = &a.splitState().slots[0]
	if slot.nativeFallbackToRelay {
		t.Fatal("loading a new channel must clear the native fallback state")
	}
	if slot.nativeSurf != fakes[1] {
		t.Fatal("the new channel must open natively again")
	}
	if slot.errMsg != "" || slot.loading {
		t.Fatalf("new channel state = loading:%t err:%q, want a live tile", slot.loading, slot.errMsg)
	}
}

// TestSplitNativeEngineFollowsSurfaceKind pins the APTV Ch. 7.1 engine token
// through the split tile: a libmpv surface always plans the mpv engine no
// matter which macOS player preference is set, exactly as the single player.
func TestSplitNativeEngineFollowsSurfaceKind(t *testing.T) {
	a := splitNativeTestApp(t)
	a.settings.defaultPlayer = "自动 1"
	fake := newFakeNativePlayerSurface(backendKindLibmpv)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return fake, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("libmpv 分屏频道", 61))

	if got := splitNativeFakeOpen(fake).Engine; got != player.EngineMPV {
		t.Fatalf("libmpv split Open engine = %q, want %q", got, player.EngineMPV)
	}
}

// TestSplitNativeHeadlessSkipsNativeEngine covers the headless-test guard:
// disableVideoOpen keeps the native engine untouched even when one is available.
func TestSplitNativeHeadlessSkipsNativeEngine(t *testing.T) {
	a := splitNativeTestApp(t)
	a.disableVideoOpen = true
	a.relaySrv = nil
	calls := 0
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		calls++
		return newFakeNativePlayerSurface("unexpected"), nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("无头频道", 31))

	if calls != 0 {
		t.Fatalf("native constructor calls = %d, want 0 while disableVideoOpen is set", calls)
	}
	s := a.splitState()
	if s.slots[0].nativeSurf != nil {
		t.Fatal("headless playback must not attach a native surface")
	}
	if want := i18n.T(a.settings.language, "播放运行时未就绪"); s.slots[0].errMsg != want {
		t.Fatalf("headless fallback error = %q, want %q", s.slots[0].errMsg, want)
	}
}

// TestSplitNativeCoalescesSnapshotsOnUIThread covers the OnUpdate bridge: a
// burst of native telemetry produces one UI dispatch carrying the newest
// snapshot, and the slot is found by its startup token, not a captured index.
func TestSplitNativeCoalescesSnapshotsOnUIThread(t *testing.T) {
	a := splitNativeTestApp(t)
	fake := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return fake, nil
	})
	var queued []func()
	a.dispatchMu.Lock()
	a.dispatchFn = func(fn func()) { queued = append(queued, fn) }
	a.dispatchMu.Unlock()
	t.Cleanup(func() {
		a.dispatchMu.Lock()
		a.dispatchFn = nil
		a.dispatchMu.Unlock()
	})

	cfg := a.activeConfig()
	ch := splitNativeTestChannel("并发分屏频道", 41)
	// Use an inherently-live non-HTTP scheme so Linux/Windows native opens do not
	// defer into an async HTTP pre-open probe before SetOnUpdate is registered;
	// this test specifically verifies OnUpdate snapshot coalescing.
	ch[model.KeyURL] = "rtmp://example.test/split-native/41"
	a.assignSplitSlotChannel(0, cfg.ID, ch)
	if len(queued) != 0 {
		t.Fatalf("assign queued %d UI updates, want 0", len(queued))
	}

	fake.emit(player.BackendSnapshot{State: "buffering", BufferingProgress: 10})
	fake.emit(player.BackendSnapshot{State: "playing", PositionSec: 4})
	fake.emit(player.BackendSnapshot{State: "playing", PositionSec: 9, Width: 1280, Height: 720})

	if len(queued) != 1 {
		t.Fatalf("a snapshot burst queued %d UI dispatches, want 1", len(queued))
	}
	if snap := a.splitState().slots[0].nativeSnap; snap.State != "" {
		t.Fatalf("snapshot applied off the UI thread: %#v", snap)
	}

	queued[0]()
	snap := a.splitState().slots[0].nativeSnap
	if snap.State != "playing" || snap.PositionSec != 9 || snap.Width != 1280 || snap.Height != 720 {
		t.Fatalf("coalesced snapshot = %#v, want the newest one", snap)
	}

	// A later update dispatches again now that the queue is empty.
	fake.emit(player.BackendSnapshot{State: "paused"})
	if len(queued) != 2 {
		t.Fatalf("UI dispatches after the drain = %d, want 2", len(queued))
	}
	queued[1]()
	if snap := a.splitState().slots[0].nativeSnap; snap.State != "paused" {
		t.Fatalf("late snapshot = %#v, want paused", snap)
	}
}

// TestSplitNativeEligibilityGates pins the conditions that keep a tile on the
// relay pipeline: headless playback, a non-live UI, a FusionSync pair, a slot
// that already fell back, and any channel whose HTTP identity the native
// engine cannot reproduce. Windows can carry that identity through a
// native proxy session.
func TestSplitNativeEligibilityGates(t *testing.T) {
	a := splitNativeTestApp(t)
	cfg := a.activeConfig()
	ch := splitNativeTestChannel("门控频道", 51)
	eligible := func(candidate model.Channel) bool {
		opts, err := a.splitSlotStreamOptions(cfg, candidate, candidate.URL())
		return err == nil && a.splitSlotNativeEligible(&splitSlot{}, candidate, opts, player.NeedsNativeProxyRelay(opts.URL, opts.ProxyURL, opts.DisableSystemProxy, opts.Headers))
	}
	if !eligible(ch) {
		t.Fatal("a plain live channel must be eligible for the native engine")
	}

	a.disableVideoOpen = true
	if eligible(ch) {
		t.Fatal("disableVideoOpen must keep the native engine out")
	}
	a.disableVideoOpen = false

	a.enableAutoProbes = false
	if eligible(ch) {
		t.Fatal("a window with no live UI must keep the relay pipeline")
	}
	a.enableAutoProbes = true

	fusion := ch.Clone()
	fusion[model.KeyFusionVideo] = "http://example.test/fusion/video.m3u8"
	fusion[model.KeyFusionAudio] = "http://example.test/fusion/audio.aac"
	if !isSplitFusionChannel(fusion) {
		t.Fatal("test fusion channel is not recognized as FusionSync")
	}
	if eligible(fusion) {
		t.Fatal("a FusionSync pair needs the relay's audio/video fusion")
	}

	proxied := ch.Clone()
	proxied[model.KeySOCKS5Proxy] = "127.0.0.1:1080"
	if eligible(proxied) != splitNativeProxySessionSupported(runtime.GOOS) {
		t.Fatal("a channel with a custom proxy needs a supported native proxy session or the relay")
	}

	invalidProxy := ch.Clone()
	invalidProxy[model.KeySOCKS5Proxy] = "not a valid proxy"
	if eligible(invalidProxy) {
		t.Fatal("an invalid proxy configuration must never open natively")
	}

	// A tile that already left the native engine after an asynchronous failure
	// stays on the relay: reopening it is how a broken stream would loop.
	if a.splitSlotNativeEligible(&splitSlot{nativeFallbackToRelay: true}, ch, player.StreamOptions{URL: ch.URL()}, false) {
		t.Fatal("a tile that already fell back must not reopen natively")
	}

	// The default app follows the system proxy; a channel that must bypass it
	// needs a supported native proxy session or the relay's HTTP client.
	a.settings.useSystemHTTPProxy = false
	if eligible(ch) != splitNativeProxySessionSupported(runtime.GOOS) {
		t.Fatal("a channel that must bypass the system proxy needs a supported native proxy session or the relay")
	}
	a.settings.useSystemHTTPProxy = true

	credentialed := ch.Clone()
	credentialed[model.KeyHTTPHeader] = "Authorization: Bearer secret"
	if eligible(credentialed) != splitNativeProxySessionSupported(runtime.GOOS) {
		t.Fatal("origin-scoped credential headers require a supported native proxy session or the relay")
	}

	safeHeader := ch.Clone()
	safeHeader[model.KeyHTTPHeader] = "Accept-Language: zh-CN"
	if !eligible(safeHeader) {
		t.Fatal("cross-origin-safe headers must not veto direct native playback")
	}

	// The rawURL is what the engine would open, so its scheme decides too: an
	// RTSP stream cannot ride the HTTP proxy, but it is still natively eligible
	// when nothing else vetoes it.
	rtsp := ch.Clone()
	rtsp[model.KeyURL] = "rtsp://example.test/live"
	if !eligible(rtsp) {
		t.Fatal("a plain RTSP stream must stay eligible for the native engine")
	}
}

// TestSplitNativeAudibleReadoutAndBuffering covers the native telemetry bridge's UI consumers:
// a focused native tile counts as the sound source in the toolbar and badge, the tile spinner
// follows the engine's loading/buffering states, and muting drops both.
func TestSplitNativeAudibleReadoutAndBuffering(t *testing.T) {
	a := splitNativeTestApp(t)
	fake := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return fake, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("原生发声频道", 87))

	s := a.splitState()
	slot := &s.slots[0]
	if !splitSlotAudible(s, 0) {
		t.Fatal("a focused native tile must count as audible")
	}
	states := map[string]bool{
		"": true, "loading": true, "buffering": true,
		"playing": false, "paused": false, "failed": false, "idle": false,
	}
	for state, want := range states {
		slot.nativeSnap.State = state
		if got := splitNativeBuffering(slot); got != want {
			t.Fatalf("splitNativeBuffering(%q) = %t, want %t", state, got, want)
		}
	}

	slot.nativeSnap.State = "playing"
	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()
	if !view.HasText("当前发声：画面 1") {
		t.Fatalf("native audio readout missing: %q", view.Texts())
	}
	if _, ok := view.Find("发声"); !ok {
		t.Fatalf("the audible native tile must carry its badge: %q", view.Texts())
	}

	a.toggleSplitGlobalMute()
	view.Frame()
	if !view.HasText("当前发声：无") {
		t.Fatalf("muted native readout = %q, want 当前发声：无", view.Texts())
	}
	if _, ok := view.Find("发声"); ok {
		t.Fatalf("a muted native window must not show the audio badge: %q", view.Texts())
	}
}

// splitNativeRenderLog records the keys a native surface renders under, so a
// test can prove the retained tile mounts the surface with its load identity.
type splitNativeRenderLog struct {
	*fakeNativePlayerSurface
	mu      sync.Mutex
	renders []string
}

func (l *splitNativeRenderLog) Render(key string, _ func() int) {
	l.mu.Lock()
	l.renders = append(l.renders, key)
	l.mu.Unlock()
}

func (l *splitNativeRenderLog) rendered() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.renders...)
}

// splitNativeCountingSurface counts Open calls while delegating to the fake, so
// the warm-reuse tests can prove a tile reloads its engine instead of building
// a second one.
type splitNativeCountingSurface struct {
	*fakeNativePlayerSurface
	opens atomic.Int32
}

func (s *splitNativeCountingSurface) Open(req player.BackendOpenRequest) error {
	s.opens.Add(1)
	return s.fakeNativePlayerSurface.Open(req)
}

// TestSplitNativeWarmSurfaceReuseOnChannelChange covers P1-1: changing the
// channel inside one tile stops the engine in place and reopens the same warm
// surface, instead of closing it and paying for a fresh decode pipeline. Only
// closing the tile or the window closes the engine.
func TestSplitNativeWarmSurfaceReuseOnChannelChange(t *testing.T) {
	a := splitNativeTestApp(t)
	surf := &splitNativeCountingSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface("test-native")}
	constructed := 0
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		constructed++
		return surf, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("暖复用一台", 81))

	s := a.splitState()
	slot := &s.slots[0]
	if slot.nativeSurf != surf {
		t.Fatal("the first channel did not open on the native surface")
	}
	if got := surf.opens.Load(); got != 1 {
		t.Fatalf("Open calls = %d, want 1", got)
	}

	second := splitNativeTestChannel("暖复用二台", 82)
	a.assignSplitSlotChannel(0, cfg.ID, second)

	if constructed != 1 {
		t.Fatalf("native constructor calls = %d, want 1: a channel change must reuse the warm surface", constructed)
	}
	if got := surf.opens.Load(); got != 2 {
		t.Fatalf("Open calls after the channel change = %d, want 2 on the same surface", got)
	}
	if closed, stopped := splitNativeFakeClosed(surf.fakeNativePlayerSurface); closed || !stopped {
		t.Fatalf("warm detach = closed:%t stopped:%t, want stopped but not closed", closed, stopped)
	}
	wantURL := second.URL()
	if runtime.GOOS == "windows" || runtime.GOOS == "linux" {
		if slot.relaySess == nil {
			t.Fatal("missing native proxy on channel change")
		}
		wantURL = slot.relaySess.LocalURL
	}
	if req := splitNativeFakeOpen(surf.fakeNativePlayerSurface); req.URL != wantURL {
		t.Fatalf("reopened URL = %q, want %q", req.URL, wantURL)
	}
	if got := splitNativeFakeListeners(surf.fakeNativePlayerSurface); got != 1 {
		t.Fatalf("listeners after the warm reopen = %d, want 1", got)
	}
	if slot.nativeSurf != surf || slot.nativeUnsub == nil {
		t.Fatal("the warm reopen must keep the surface and its fresh subscription")
	}
	if slot.loading || slot.errMsg != "" {
		t.Fatalf("reopened tile state = loading:%t err:%q, want a live tile", slot.loading, slot.errMsg)
	}
	if want := splitAspectIndex(a.settings.defaultAspect); slot.aspectIdx != want {
		t.Fatalf("reopened aspect index = %d, want %d", slot.aspectIdx, want)
	}

	// A same-tile manual restart reuses the same engine too.
	a.retrySplitSlotPlayback(0)
	if constructed != 1 || surf.opens.Load() != 3 {
		t.Fatalf("retry rebuilt the engine: constructed=%d opens=%d, want 1/3",
			constructed, surf.opens.Load())
	}

	// Closing the tile still closes the reused engine for good.
	a.closeSplitSlot(0)
	if closed, stopped := splitNativeFakeClosed(surf.fakeNativePlayerSurface); !closed || !stopped {
		t.Fatalf("closed tile surface = closed:%t stopped:%t, want both", closed, stopped)
	}
}

// TestSplitNativeHandoffToSinglePlayerSilencesTiles covers the split → single
// handoff: the handed-off tile's playback stops while its channel metadata
// stays (so the tile shows its idle Play card), and every remaining tile is
// muted so only the single player is heard.
func TestSplitNativeHandoffToSinglePlayerSilencesTiles(t *testing.T) {
	a := splitNativeTestApp(t)
	var fakes []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes = append(fakes, f)
		return f, nil
	})

	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("交接分屏一台", 83))
	a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("交接分屏二台", 84))
	if len(fakes) != 2 {
		t.Fatalf("native surfaces created = %d, want 2", len(fakes))
	}

	mainVP, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	a.player.video = mainVP
	a.player.videoReqID = a.player.loadReqID
	a.player.playing = true
	a.player.muted = false

	a.openSplitSlotInPlayer(1)

	s := a.splitState()
	slot := &s.slots[1]
	if slot.nativeSurf != nil || slot.vp != nil || slot.relaySess != nil {
		t.Fatal("the handed-off tile must stop its own playback")
	}
	if slot.channel == nil || slot.title != "交接分屏二台" {
		t.Fatalf("the handed-off tile lost its channel metadata: %#v", slot.channel)
	}
	if slot.loading || slot.errMsg != "" {
		t.Fatalf("handed-off tile state = loading:%t err:%q, want the idle Play card", slot.loading, slot.errMsg)
	}
	if closed, stopped := splitNativeFakeClosed(fakes[1]); !closed || !stopped {
		t.Fatalf("handed-off surface = closed:%t stopped:%t, want both", closed, stopped)
	}
	if !s.globalMuted {
		t.Fatal("handing a tile to the single player must mute the remaining tiles")
	}
	if !splitNativeFakeMuted(fakes[0]) {
		t.Fatal("the remaining live tile must be muted while the single player plays")
	}
	if a.player.muted {
		t.Fatal("the single player must stay audible after the handoff")
	}

	// The handed-off tile renders its idle Play card again, never a dead surface.
	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()
	if !view.HasText("交接分屏二台") {
		t.Fatalf("handed-off tile lost its title: %q", view.Texts())
	}
	if _, ok := view.Find("播放"); !ok {
		t.Fatalf("handed-off tile must show its idle Play card: %q", view.Texts())
	}
}

// TestSplitNativeHandoffInto_splitMutesMainPlayer covers the single → split
// direction: handing a channel into the split window mutes the single player
// when it is audible, so the two players never echo each other.
func TestSplitNativeHandoffIntoSplitMutesMainPlayer(t *testing.T) {
	a := splitNativeTestApp(t)
	fake := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return fake, nil
	})

	mainVP, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	a.player.video = mainVP
	a.player.videoReqID = a.player.loadReqID
	a.player.playing = true
	a.player.muted = false

	cfg := a.activeConfig()
	a.openChannelInSplit(splitNativeTestChannel("交接进分屏", 85), cfg.ID)

	s := a.splitState()
	if !a.player.muted {
		t.Fatal("handing a channel into split must mute the single player")
	}
	if !mainVP.Muted() {
		t.Fatal("the attached single-player video must actually be muted")
	}
	if s.globalMuted {
		t.Fatal("the split window must not be globally muted by the handoff")
	}
	if slot := &s.slots[0]; slot.nativeSurf != fake || slot.channel == nil {
		t.Fatal("the handed channel must play on the native engine")
	}
	if splitNativeFakeMuted(fake) {
		t.Fatal("the handed channel's tile must be audible")
	}
}

// TestSplitNativeIdleTilePlayMutesMainPlayer covers the idle Play card path: a
// user-started tile also silences the single player, and a stale global mute
// left by an earlier handoff is cleared.
func TestSplitNativeIdleTilePlayMutesMainPlayer(t *testing.T) {
	a := splitNativeTestApp(t)
	fake := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return fake, nil
	})

	cfg := a.activeConfig()
	ch := splitNativeTestChannel("空闲分屏频道", 86)
	a.player.channel = ch.Clone()
	a.player.configID = cfg.ID
	a.seedSplitSlotFromCurrentPlayer()
	a.splitState().globalMuted = true

	mainVP, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	a.player.video = mainVP
	a.player.videoReqID = a.player.loadReqID
	a.player.playing = true
	a.player.muted = false

	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()
	if err := view.Click("播放"); err != nil {
		t.Fatalf("click idle Play: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()

	s := a.splitState()
	if slot := &s.slots[0]; slot.nativeSurf != fake {
		t.Fatal("the idle tile's Play action did not start its playback")
	}
	if !a.player.muted {
		t.Fatal("starting a split tile must mute the single player")
	}
	if !mainVP.Muted() {
		t.Fatal("the attached single-player video must actually be muted")
	}
	if s.globalMuted {
		t.Fatal("an explicit tile Play must clear a stale global mute")
	}
	if splitNativeFakeMuted(fake) {
		t.Fatal("the played tile must be audible")
	}
}

func TestSplitSlotDLNAReplayGuardAndHeaderScoping(t *testing.T) {
	// 1. Split Screen enforces DLNA replay guard centrally and owns the guard per slot.
	a := newApp()
	a.disableVideoOpen = true
	t.Cleanup(a.closeSplitRuntime)

	s := a.splitState()
	blockedCh := model.Channel{
		model.KeyName:          "Blocked Cast",
		model.KeyURL:           "http://169.254.169.254/secret.m3u8",
		keyDLNAReceivedHistory: "1",
	}
	a.setSplitSlotChannel(&s.slots[0], "", blockedCh, 0)
	if fail := a.prepareSplitSlotPlayback(s, 0); fail == "" {
		t.Fatal("split slot accepted blocked HTTP DLNA replay URL")
	}

	blockedRTSP := model.Channel{
		model.KeyName:          "Blocked RTSP Cast",
		model.KeyURL:           "rtsp://evil.example/live",
		keyDLNAReceivedHistory: "1",
	}
	a.setSplitSlotChannel(&s.slots[0], "", blockedRTSP, 0)
	if fail := a.prepareSplitSlotPlayback(s, 0); fail == "" {
		t.Fatal("split slot accepted hostname-based RTSP DLNA replay URL")
	}

	allowedCh := model.Channel{
		model.KeyName:          "Allowed Cast",
		model.KeyURL:           "http://93.184.216.34/live.m3u8",
		keyDLNAReceivedHistory: "1",
	}
	a.setSplitSlotChannel(&s.slots[0], "", allowedCh, 0)
	prevHook := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(*app, int, model.Channel) {}
	t.Cleanup(func() { splitSlotPlaybackFn = prevHook })
	if fail := a.prepareSplitSlotPlayback(s, 0); fail != "" {
		t.Fatalf("split slot rejected allowed DLNA replay URL: %q", fail)
	}
	guard := s.slots[0].dlnaReplayGuard
	if guard == nil || !guard.live() {
		t.Fatal("split slot did not retain a live dlnaReplayGuard")
	}
	detachSplitSlotPlayback(&s.slots[0])
	if guard.live() || s.slots[0].dlnaReplayGuard != nil {
		t.Fatal("detachSplitSlotPlayback did not stop and clear slot dlnaReplayGuard")
	}

	// 2. splitSlotStreamOptionsForRoute calls scopePlaybackHeadersForTarget against resolved playURL.
	xtCfg := &model.Config{
		ID:        "xt-split",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example.com:8080/player_api.php",
		Headers: map[string]string{
			"Authorization": "Bearer portal-tok",
			"Cookie":        "sid=portal",
			"Referer":       "https://portal.example.com:8080/",
		},
	}
	a.setConfigs([]*model.Config{xtCfg})
	crossCh := model.Channel{
		model.KeyName:         "Cross Xtream",
		model.KeyURL:          "https://cdn.thirdparty.example/live/1.m3u8",
		model.KeyXtreamServer: xtCfg.RemoteURL,
	}
	opts, err := a.splitSlotStreamOptions(xtCfg, crossCh, crossCh.URL())
	if err != nil {
		t.Fatalf("splitSlotStreamOptions(cross): %v", err)
	}
	if opts.Referer != "" || opts.Headers["Authorization"] != "" || opts.Headers["Cookie"] != "" {
		t.Fatalf("split slot leaked portal headers to cross-origin playURL: ref=%q hdrs=%v", opts.Referer, opts.Headers)
	}

	sameCh := model.Channel{
		model.KeyName:         "Same Xtream",
		model.KeyURL:          "https://portal.example.com:8080/live/u/p/1.m3u8",
		model.KeyXtreamServer: xtCfg.RemoteURL,
	}
	sameOpts, err := a.splitSlotStreamOptions(xtCfg, sameCh, sameCh.URL())
	if err != nil {
		t.Fatalf("splitSlotStreamOptions(same): %v", err)
	}
	if sameOpts.Headers["Authorization"] != "Bearer portal-tok" {
		t.Fatalf("split slot dropped same-origin portal Authorization: %v", sameOpts.Headers)
	}
}

func TestSplitSlotRetainsAndReleasesBrowserHandoffCookies(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	t.Cleanup(func() {
		a.closeSplitRuntime()
		a.closePlayerSession()
	})
	prevHook := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(*app, int, model.Channel) {}
	t.Cleanup(func() { splitSlotPlaybackFn = prevHook })

	ch := model.Channel{
		model.KeyName:       "Browser Stream",
		model.KeyURL:        "https://cdn.example.com/live.m3u8",
		model.KeyGroupTitle: "嗅探浏览器",
		model.KeyHTTPProxy:  "http://127.0.0.1:8888",
	}
	ch.RecomputeKey()
	jar := newBrowserPlaybackCookieJar([]mygo.Cookie{{Name: "session", Value: "tok", Domain: "cdn.example.com", Path: "/"}})
	a.setBrowserHandoffCookies(ch, jar)
	a.player.channel = ch.Clone()

	// 1. Auto-seed retains matching cookie jar.
	a.seedSplitSlotFromCurrentPlayer()
	s := a.splitState()
	if s.slots[0].browserCookies != jar {
		t.Fatal("seedSplitSlotFromCurrentPlayer did not retain matching browser cookie jar")
	}

	// 2. Stream options wrap HTTPClient with cookie transport, clear ProxyURL so relay keeps it,
	//    and native proxy planning forces proxy relay without Darwin PAC lookup.
	opts, err := a.splitSlotStreamOptionsForRoute(nil, ch, ch.URL(), &s.slots[0])
	if err != nil {
		t.Fatalf("splitSlotStreamOptionsForRoute: %v", err)
	}
	if !splitOptsHasBrowserHandoffCookies(opts) {
		t.Fatal("splitSlotStreamOptionsForRoute did not wrap HTTPClient with browserHandoffCookieTransport")
	}
	if strings.TrimSpace(opts.ProxyURL) != "" {
		t.Fatalf("splitSlotStreamOptionsForRoute kept ProxyURL=%q on cookie-wrapped client", opts.ProxyURL)
	}
	needsProxy, lookupNeeded := a.splitSlotNativeProxyPlan("darwin", backendKindAppleplayer, player.EngineKSPlayer, ch.URL(), opts)
	if !needsProxy || lookupNeeded {
		t.Fatalf("splitSlotNativeProxyPlan = (needsProxy=%v, lookupNeeded=%v), want (true, false)", needsProxy, lookupNeeded)
	}
	if !a.splitSlotNeedsNativeProxyWithPolicy("linux", backendKindLibmpv, player.EngineMPV, ch.URL(), opts, false) {
		t.Fatal("splitSlotNeedsNativeProxyWithPolicy returned false for cookie-wrapped client")
	}
	if a.splitSlotNativeEligibleForOS("darwin", &s.slots[0], ch, opts, false) {
		t.Fatal("splitSlotNativeEligibleForOS allowed direct native open without proxy for cookie-wrapped client")
	}

	// 3. Explicit handoff (openChannelInSplitAtRoute) retains jar on target slot.
	a.closeSplitRuntime()
	a.openChannelInSplitAtRoute(ch, "", 0)
	s2 := a.splitState()
	if s2.slots[0].browserCookies != jar {
		t.Fatal("openChannelInSplitAtRoute did not retain matching browser cookie jar")
	}

	// 4. Replacing slot releases cookie jar cleanly.
	other := model.Channel{model.KeyName: "Other", model.KeyURL: "https://other.example.com/2.m3u8"}
	a.assignSplitSlotChannel(0, "", other)
	if s2.slots[0].browserCookies != nil || s2.slots[0].browserCookieKey != "" {
		t.Fatal("assignSplitSlotChannel did not release previous slot's browser cookie jar")
	}

	// 5. Closing split runtime releases cookie jar cleanly.
	a.openChannelInSplitAtRoute(ch, "", 0)
	s3 := a.splitState()
	a.closeSplitRuntime()
	if s3.slots[0].browserCookies != nil || s3.slots[0].browserCookieKey != "" {
		t.Fatal("closeSplitRuntime did not release slot browser cookie jar")
	}
}

func TestSplitSlotLinuxNativeProxyPolicyAndEligibility(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = false
	a.enableAutoProbes = true
	a.dispatchFn = func(fn func()) { fn() }
	t.Cleanup(func() { a.closeSplitRuntime() })

	s := a.splitState()
	ch := model.Channel{model.KeyName: "LinuxLive", model.KeyURL: "http://stream.example.com/live.m3u8"}
	opts := player.StreamOptions{URL: ch.URL()}

	// Non-owned HTTP(S) on Linux libmpv requires native proxy relay with no Darwin PAC lookup.
	needsProxy, lookupNeeded := a.splitSlotNativeProxyPlan("linux", backendKindLibmpv, player.EngineMPV, ch.URL(), opts)
	if !needsProxy || lookupNeeded {
		t.Fatalf("linux HTTP splitSlotNativeProxyPlan = (needsProxy=%v, lookupNeeded=%v), want (true, false)", needsProxy, lookupNeeded)
	}
	if !a.splitSlotNeedsNativeProxyWithPolicy("linux", backendKindLibmpv, player.EngineMPV, "http://127.0.0.1:9999/hls/unowned.m3u8", opts, false) {
		t.Fatal("linux unowned loopback /hls/ URL must still require native proxy relay")
	}
	// Owned local relay URL on Linux skips double relay and remains native-eligible even with ProxyURL set.
	ownedURL := "http://127.0.0.1:18080/proxy/owned-token/index.m3u8"
	a.player.relaySess = &player.Session{LocalURL: ownedURL}
	ownedOpts := player.StreamOptions{URL: ownedURL, ProxyURL: "http://127.0.0.1:8080"}
	if a.splitSlotNeedsNativeProxyWithPolicy("linux", backendKindLibmpv, player.EngineMPV, ownedURL, ownedOpts, false) {
		t.Fatal("owned local relay URL on Linux should not require a second native proxy")
	}
	if !a.splitSlotNativeEligibleForOS("linux", &s.slots[0], ch, ownedOpts, false) {
		t.Fatal("splitSlotNativeEligibleForOS should accept owned local relay URL on Linux")
	}
}

func TestSplitRelayHealthPollParksPausedAndHeldTiles(t *testing.T) {
	a := newApp()
	t.Cleanup(func() { a.closeSplitRuntime() })
	s := a.splitState()
	ch := model.Channel{model.KeyName: "Live1", model.KeyURL: "http://example.com/live.m3u8"}

	origRunning := splitRelayProcessRunning
	t.Cleanup(func() { splitRelayProcessRunning = origRunning })

	running := false
	splitRelayProcessRunning = func(*player.Session) bool { return running }

	// 1. Paused live relay tile with settled process stops ticking.
	vpPaused, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	vpPaused.Pause()
	s.slots[0] = splitSlot{
		startID:   1,
		channel:   &ch,
		vp:        vpPaused,
		relaySess: &player.Session{RelayMode: "ffmpeg-hls"},
	}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	if a.reapSplitSlotRuntimeFailures(s, now, false) {
		t.Fatal("paused relay tile with exited relay process should stop health polling")
	}

	// 2. Reduce Motion-held muted tile with settled process also stops ticking.
	vpMuted, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	vpMuted.Play()
	vpMuted.SetMuted(true)
	s.slots[0].vp = vpMuted
	t.Cleanup(func() { vpPaused.Close() })
	if a.reapSplitSlotRuntimeFailures(s, now.Add(time.Second), true) {
		t.Fatal("Reduce Motion-held relay tile with settled process should stop health polling")
	}

	// 3. Racing relay exit: process still running before first check keeps polling for one more tick,
	//    then observes the published exit on the next tick without needing a decoder redraw.
	running = true
	if !a.reapSplitSlotRuntimeFailures(s, now.Add(2*time.Second), true) {
		t.Fatal("held tile with running relay process must keep polling until exit is settled")
	}
	running = false
	if a.reapSplitSlotRuntimeFailures(s, now.Add(3*time.Second), true) {
		t.Fatal("once relay process has exited cleanly, held tile must stop polling")
	}
}

func TestSplitAuto2SystemRetryAcceptsTrustedLocalRoute(t *testing.T) {
	a := splitNativeTestApp(t)
	a.settings.defaultPlayer = "自动 2"
	a.settings.useSystemHTTPProxy = true
	ch := model.Channel{model.KeyURL: "file:///tmp/local.mp4"}
	if runtime.GOOS == "windows" {
		ch[model.KeyURL] = "file:///C:/local.mp4"
	}
	slot := &a.splitState().slots[0]
	*slot = splitSlot{channel: &ch}
	if a.splitSlotEngineRetryable(slot, "ffmpeg-hls") {
		t.Fatal("untrusted local route must stay blocked")
	}
	slot.trustedLocalFile = true
	fake := newFakeNativePlayerSurface("split")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
	if !a.trySplitSlotEngineFallback(0, "ffmpeg-hls") || slot.nativeSurf != fake || !slot.triedAltEngine {
		t.Fatalf("trusted local route did not attach on the System retry: %q", slot.errMsg)
	}
}

func TestSplitVideoEnhancementsFollowRouteOptions(t *testing.T) {
	a := splitNativeTestApp(t)
	a.player.qualityEnhance = true
	a.player.frameInterp = true
	ch := splitNativeTestChannel("Enhanced", 52)
	opts, err := a.splitSlotStreamOptions(nil, ch, ch.URL())
	if err != nil {
		t.Fatal(err)
	}
	if !opts.QualityEnhance || !opts.FrameInterp || a.splitSlotNativeEligible(&splitSlot{}, ch, opts, false) {
		t.Fatalf("split options should request both filters and route interpolation through FFmpeg: %+v", opts)
	}
	opts.FrameInterp = false
	cfg := a.splitNativeOpenConfig(a.splitState(), 0, newFakeNativePlayerSurface("split"), ch.URL(), opts)
	if !cfg.QualityEnhance || cfg.FrameInterp {
		t.Fatalf("native request diverged from the tested route options: %+v", cfg)
	}
}

func TestSplitSlotStreamOptionsScopesHeadersToFinalPlayURL(t *testing.T) {
	a := newTestAppWithStore(t)
	cfg := &model.Config{
		ID:        "cfg-split-scope",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example.com:8443",
		Username:  "u",
		Password:  "p",
		Headers: map[string]string{
			"Authorization": "Bearer portal-secret",
			"Cookie":        "sid=portal-cookie",
			"X-API-Key":     "portal-key",
			"Referer":       "https://portal.example.com:8443/",
		},
	}
	cfg.NormalizeDefaults()

	fusion := model.Channel{
		model.KeyName:         "Fusion VOD",
		model.KeyURL:          "https://portal.example.com:8443/live/u/p/1.m3u8",
		model.KeyFusionVideo:  "https://cdn.thirdparty.example/video.mp4",
		model.KeyFusionAudio:  "https://cdn.thirdparty.example/audio.m4a",
		model.KeyMediaMode:    "vod",
		model.KeyXtreamServer: cfg.RemoteURL,
	}
	opts, err := a.splitSlotStreamOptionsForRoute(cfg, fusion, fusion.URL(), nil)
	if err != nil {
		t.Fatalf("splitSlotStreamOptionsForRoute: %v", err)
	}
	if opts.URL != fusion[model.KeyFusionVideo] {
		t.Fatalf("split tile URL = %q, want the cross-origin fusion video", opts.URL)
	}
	if opts.Referer != "" || opts.Headers["Authorization"] != "" || opts.Headers["Cookie"] != "" || opts.Headers["X-API-Key"] != "" {
		t.Fatalf("split tile leaked portal credentials to the final cross-origin playURL: ref=%q headers=%v", opts.Referer, opts.Headers)
	}

	// Control: a same-origin fusion target keeps the portal credentials.
	sameOrigin := fusion.Clone()
	sameOrigin[model.KeyFusionVideo] = "https://portal.example.com:8443/video.mp4"
	sameOrigin[model.KeyFusionAudio] = "https://portal.example.com:8443/audio.m4a"
	sameOpts, err := a.splitSlotStreamOptionsForRoute(cfg, sameOrigin, sameOrigin.URL(), nil)
	if err != nil {
		t.Fatalf("splitSlotStreamOptionsForRoute(same origin): %v", err)
	}
	if sameOpts.Referer == "" || sameOpts.Headers["Authorization"] != "Bearer portal-secret" {
		t.Fatalf("same-origin split tile lost portal headers: ref=%q headers=%v", sameOpts.Referer, sameOpts.Headers)
	}
}
