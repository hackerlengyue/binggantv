package main

import (
	"context"
	"errors"
	"io"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
	"binggantv/modules/appleplayer"
)

// fakeRenderCall records one Render invocation of the fake surface, keeping the
// aspect binding without reading it: Render runs in a view body, where reading
// a signal would be an untracked read.
type fakeRenderCall struct {
	key    string
	aspect func() int
}

// aspectIdx samples the recorded binding as a paint would.
func (c fakeRenderCall) aspectIdx() int {
	if c.aspect == nil {
		return 0
	}
	return c.aspect()
}

// fakeNativePlayerSurface is an in-memory nativePlayerSurface for unit tests:
// it records every call, and lets tests set errors and snapshots, without a
// native engine, a window, or a display.
type fakeNativePlayerSurface struct {
	kind string

	mu      sync.Mutex
	openReq player.BackendOpenRequest
	openErr error
	opened  bool

	playing bool
	paused  bool
	stopped bool

	seekPos        float64
	volume         float64
	muted          bool
	rate           float64
	aspectMode     int
	audioDelayMs   int
	audioTrack     int
	subtitleTrack  int
	quality        bool
	frameInterp    bool
	videoTransform player.VideoTransform
	videoColor     player.VideoColor
	loopFile       bool
	abLoopA        float64
	abLoopB        float64

	snapshot  player.BackendSnapshot
	listeners map[uint64]func(player.BackendSnapshot)
	nextSubID uint64

	pipErr     error
	pipToggles int

	airplayWin  *mygo.Window
	airplayRect ui.Rect
	airplayCall int

	renders []fakeRenderCall

	closed   bool
	closeErr error
}

var _ nativePlayerSurface = (*fakeNativePlayerSurface)(nil)

func newFakeNativePlayerSurface(kind string) *fakeNativePlayerSurface {
	return &fakeNativePlayerSurface{
		kind:      kind,
		listeners: make(map[uint64]func(player.BackendSnapshot)),
	}
}

func (f *fakeNativePlayerSurface) BackendKind() string { return f.kind }

func (f *fakeNativePlayerSurface) Render(key string, aspect func() int) {
	f.mu.Lock()
	f.renders = append(f.renders, fakeRenderCall{key: key, aspect: aspect})
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) CanPiP() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot.PiPSupported
}

func (f *fakeNativePlayerSurface) TogglePiP() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pipToggles++
	return f.pipErr
}

func (f *fakeNativePlayerSurface) SupportsAirPlay() bool { return true }

func (f *fakeNativePlayerSurface) ShowAirPlay(win *mygo.Window, rect ui.Rect) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.airplayCall++
	f.airplayWin = win
	f.airplayRect = rect
	return win != nil
}

func (f *fakeNativePlayerSurface) Open(req player.BackendOpenRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openReq = req
	f.opened = true
	return f.openErr
}

func (f *fakeNativePlayerSurface) Play() {
	f.mu.Lock()
	f.playing = true
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) Pause() {
	f.mu.Lock()
	f.paused = true
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) Stop() {
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) Seek(posSec float64) {
	f.mu.Lock()
	f.seekPos = posSec
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetVolume(v float64) {
	f.mu.Lock()
	f.volume = v
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetMuted(m bool) {
	f.mu.Lock()
	f.muted = m
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetRate(r float64) {
	f.mu.Lock()
	f.rate = r
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetAspectMode(mode int) {
	f.mu.Lock()
	f.aspectMode = mode
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetAudioDelayMs(ms int) {
	f.mu.Lock()
	f.audioDelayMs = ms
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SelectAudioTrack(trackID int) {
	f.mu.Lock()
	f.audioTrack = trackID
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SelectSubtitleTrack(trackID int) {
	f.mu.Lock()
	f.subtitleTrack = trackID
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetQualityEnhance(enabled bool) {
	f.mu.Lock()
	f.quality = enabled
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetFrameInterp(enabled bool) {
	f.mu.Lock()
	f.frameInterp = enabled
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetVideoTransform(t player.VideoTransform) {
	f.mu.Lock()
	f.videoTransform = player.NormalizeVideoTransform(t)
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetVideoColor(c player.VideoColor) {
	f.mu.Lock()
	f.videoColor = player.ClampVideoColor(c)
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetLoopFile(enabled bool) {
	f.mu.Lock()
	f.loopFile = enabled
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) SetABLoop(aSec, bSec float64) {
	f.mu.Lock()
	f.abLoopA, f.abLoopB = aSec, bSec
	f.mu.Unlock()
}

func (f *fakeNativePlayerSurface) Snapshot() player.BackendSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot
}

// emit publishes snap to the listeners, as the native engines push telemetry.
func (f *fakeNativePlayerSurface) emit(snap player.BackendSnapshot) {
	f.mu.Lock()
	f.snapshot = snap
	fns := make([]func(player.BackendSnapshot), 0, len(f.listeners))
	for _, fn := range f.listeners {
		fns = append(fns, fn)
	}
	f.mu.Unlock()
	for _, fn := range fns {
		fn(snap)
	}
}

func (f *fakeNativePlayerSurface) OnUpdate(fn func(player.BackendSnapshot)) io.Closer {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextSubID++
	id := f.nextSubID
	if fn != nil {
		f.listeners[id] = fn
	}
	return fakeSurfaceCloser{unsubscribe: func() {
		f.mu.Lock()
		delete(f.listeners, id)
		f.mu.Unlock()
	}}
}

func (f *fakeNativePlayerSurface) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return f.closeErr
}

// fakeSurfaceCloser is the io.Closer OnUpdate returns: it unsubscribes only.
type fakeSurfaceCloser struct{ unsubscribe func() }

func (c fakeSurfaceCloser) Close() error {
	if c.unsubscribe != nil {
		c.unsubscribe()
	}
	return nil
}

func TestPlayerBackendAppleOpenRequestConversion(t *testing.T) {
	req := player.BackendOpenRequest{
		URL:                   "http://example.test/live/index.m3u8",
		Engine:                player.EngineAuto2,
		UserAgent:             "Kankan/1.0",
		Referer:               "http://example.test/",
		Headers:               map[string]string{"X-Token": "abc", "Cookie": "a=b"},
		HardwareDecode:        true,
		SecondOpen:            true,
		MiniBufferSec:         2.5,
		AutoDeinterlace:       true,
		DeinterlaceDoubleRate: true,
		RTSPOverTCP:           true,
		AudioDelayMs:          -120,
		QualityEnhance:        true,
		FrameInterp:           true,
		AspectMode:            2,
		AutoPlay:              true,
		Volume:                0.65,
		Muted:                 true,
		Rate:                  1.25,
		VideoTransform:        player.VideoTransform{RotateDeg: 90, FlipH: true, Zoom: 1.5},
		VideoColor:            player.VideoColor{Brightness: 10, Contrast: -20, Saturation: 30},
		LoopFile:              true,
		ABLoopA:               12.5,
		ABLoopB:               45,
		LiveStream:            true,
		LowMemoryProfile:      true,
	}
	want := appleplayer.OpenRequest{
		URL:                   "http://example.test/live/index.m3u8",
		Engine:                player.EngineAuto2,
		UserAgent:             "Kankan/1.0",
		Referer:               "http://example.test/",
		Headers:               map[string]string{"X-Token": "abc", "Cookie": "a=b"},
		HardwareDecode:        true,
		SecondOpen:            true,
		MiniBufferSec:         2.5,
		AutoDeinterlace:       true,
		DeinterlaceDoubleRate: true,
		RTSPOverTCP:           true,
		AudioDelayMs:          -120,
		QualityEnhance:        true,
		FrameInterp:           true,
		AspectMode:            2,
		AutoPlay:              true,
		Volume:                0.65,
		Muted:                 true,
		Rate:                  1.25,
		VideoRotateDeg:        90,
		VideoFlipH:            true,
		VideoZoom:             1.5,
		VideoBrightness:       10,
		VideoContrast:         -20,
		VideoSaturation:       30,
		LoopFile:              true,
		ABLoopA:               12.5,
		ABLoopB:               45,
		LiveStream:            true,
		LowMemoryProfile:      true,
	}
	got := appleOpenRequestFromBackend(req)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("appleOpenRequestFromBackend() = %#v, want %#v", got, want)
	}

	// The headers map is copied: mutating one request must not touch the other.
	req.Headers["X-Token"] = "mutated"
	if got.Headers["X-Token"] != "abc" {
		t.Fatalf("converted headers aliased the source map: %q", got.Headers["X-Token"])
	}
}

func TestPlayerBackendAppleOpenRequestConversionWithoutHeaders(t *testing.T) {
	got := appleOpenRequestFromBackend(player.BackendOpenRequest{URL: "http://example.test/a.ts"})
	if got.Headers != nil {
		t.Fatalf("appleOpenRequestFromBackend() headers = %#v, want nil", got.Headers)
	}
	if got.URL != "http://example.test/a.ts" {
		t.Fatalf("URL = %q, want the source URL", got.URL)
	}
}

func TestAppleOpenRequestLiveAndLowMemoryPropagation(t *testing.T) {
	tests := []struct {
		name             string
		liveStream       bool
		lowMemoryProfile bool
	}{
		{name: "vod default", liveStream: false, lowMemoryProfile: false},
		{name: "live hls", liveStream: true, lowMemoryProfile: false},
		{name: "vod low memory", liveStream: false, lowMemoryProfile: true},
		{name: "live split screen", liveStream: true, lowMemoryProfile: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := appleOpenRequestFromBackend(player.BackendOpenRequest{
				URL:              "http://example.test/live.m3u8",
				LiveStream:       tc.liveStream,
				LowMemoryProfile: tc.lowMemoryProfile,
			})
			if got.LiveStream != tc.liveStream {
				t.Fatalf("LiveStream = %v, want %v", got.LiveStream, tc.liveStream)
			}
			if got.LowMemoryProfile != tc.lowMemoryProfile {
				t.Fatalf("LowMemoryProfile = %v, want %v", got.LowMemoryProfile, tc.lowMemoryProfile)
			}
		})
	}
}

func TestPlayerBackendAppleSnapshotConversion(t *testing.T) {
	src := appleplayer.PlayerSnapshot{
		State:                "playing",
		ActiveEngine:         player.EngineAVPlayer,
		Error:                "",
		PositionSec:          12.5,
		DurationSec:          3600,
		BufferingProgress:    87.5,
		Width:                1920,
		Height:               1080,
		FPS:                  59.94,
		BitrateBps:           8_000_000,
		BytesRead:            1 << 30,
		DroppedFrames:        3,
		VideoCodec:           "h264",
		AudioCodec:           "aac",
		AudioChannels:        2,
		AudioSampleRate:      48000,
		AudioLayout:          "stereo",
		HardwareDecode:       true,
		PiPActive:            true,
		PiPSupported:         true,
		DynamicRange:         "HDR10",
		HTTPStatus:           404,
		VolumeBoostSupported: true,
		AudioTracks: []appleplayer.TrackInfo{{
			ID: 1, Name: "国语", Language: "zh", Codec: "aac",
			Channels: 2, SampleRate: 48000, ChannelLayout: "stereo", Selected: true,
		}},
		SubtitleTracks: []appleplayer.TrackInfo{{
			ID: 3, Name: "中文", Language: "zh", Codec: "subrip", Selected: false,
		}},
	}
	want := player.BackendSnapshot{
		State:                "playing",
		ActiveEngine:         player.EngineAVPlayer,
		PositionSec:          12.5,
		DurationSec:          3600,
		BufferingProgress:    87.5,
		Width:                1920,
		Height:               1080,
		FPS:                  59.94,
		BitrateBps:           8_000_000,
		BytesRead:            1 << 30,
		DroppedFrames:        3,
		VideoCodec:           "h264",
		AudioCodec:           "aac",
		AudioChannels:        2,
		AudioSampleRate:      48000,
		AudioLayout:          "stereo",
		HardwareDecode:       true,
		PiPActive:            true,
		PiPSupported:         true,
		DynamicRange:         "HDR10",
		HTTPStatus:           404,
		VolumeBoostSupported: true,
		AudioTracks: []player.BackendTrack{{
			ID: 1, Name: "国语", Language: "zh", Codec: "aac",
			Channels: 2, SampleRate: 48000, ChannelLayout: "stereo", Selected: true,
		}},
		SubtitleTracks: []player.BackendTrack{{
			ID: 3, Name: "中文", Language: "zh", Codec: "subrip", Selected: false,
		}},
	}
	if got := backendSnapshotFromApple(src); !reflect.DeepEqual(got, want) {
		t.Fatalf("backendSnapshotFromApple() = %#v, want %#v", got, want)
	}
}

func TestPlayerBackendAppleSnapshotConversionEmptyTracks(t *testing.T) {
	got := backendSnapshotFromApple(appleplayer.PlayerSnapshot{})
	if got.AudioTracks != nil || got.SubtitleTracks != nil {
		t.Fatalf("empty snapshot tracks = %#v / %#v, want nil", got.AudioTracks, got.SubtitleTracks)
	}
}

func TestPlayerBackendNativeAspectFit(t *testing.T) {
	cases := []struct {
		aspectIdx int
		want      ui.Fit
	}{
		{0, ui.Contain},
		{1, ui.Contain},
		{2, ui.Cover},
		{3, ui.Contain},
		{9, ui.Contain},
	}
	for _, tc := range cases {
		if got := nativeAspectFit(tc.aspectIdx); got != tc.want {
			t.Fatalf("nativeAspectFit(%d) = %v, want %v", tc.aspectIdx, got, tc.want)
		}
	}
}

func TestPlayerBackendNativeAspectBox(t *testing.T) {
	cases := []struct {
		name   string
		availW float32
		availH float32
		idx    int
		wantW  float32
		wantH  float32
	}{
		{"16:9 exact", 1920, 1080, 1, 1920, 1080},
		{"16:9 limited by height", 1000, 1000, 1, 1000, 562.5},
		{"16:9 limited by width", 2000, 500, 1, 888.8889, 500},
		{"4:3 limited by height", 1000, 1000, 3, 1000, 750},
		{"4:3 limited by width", 2000, 500, 3, 666.6667, 500},
		{"empty", 0, 100, 1, 0, 0},
	}
	const eps = 0.001
	for _, tc := range cases {
		gotW, gotH := nativeAspectBox(tc.availW, tc.availH, tc.idx)
		if abs32(gotW-tc.wantW) > eps || abs32(gotH-tc.wantH) > eps {
			t.Fatalf("%s: nativeAspectBox(%v, %v, %d) = %v×%v, want %v×%v",
				tc.name, tc.availW, tc.availH, tc.idx, gotW, gotH, tc.wantW, tc.wantH)
		}
	}
}

func TestPlayerBackendOpenSurfaceFromRequest(t *testing.T) {
	if err := openNativeSurfaceFromRequest(nil, player.BackendOpenRequest{URL: "x"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("openNativeSurfaceFromRequest(nil) = %v, want errors.ErrUnsupported", err)
	}

	boom := errors.New("boom")
	failing := newFakeNativePlayerSurface("fake")
	failing.openErr = boom
	if err := openNativeSurfaceFromRequest(failing, player.BackendOpenRequest{URL: "x"}); !errors.Is(err, boom) {
		t.Fatalf("openNativeSurfaceFromRequest() = %v, want the surface's error", err)
	}

	fake := newFakeNativePlayerSurface("fake")
	req := player.BackendOpenRequest{URL: "http://example.test/live", AspectMode: 1, Volume: 0.5}
	if err := openNativeSurfaceFromRequest(fake, req); err != nil {
		t.Fatalf("openNativeSurfaceFromRequest() = %v, want nil", err)
	}
	if !fake.opened || !reflect.DeepEqual(fake.openReq, req) {
		t.Fatalf("Open not forwarded: opened=%v req=%#v", fake.opened, fake.openReq)
	}
}

// TestPlayerBackendPiPNotImpliedByState pins the CanPiP contract the macOS
// surface follows: a surface that is ready or playing but cannot enter
// Picture-in-Picture reports false, and triggerPlayerPiP opens the floating
// mini window instead of asking the engine for an error. The fake implements
// the same contract as appleNativeSurface, so the rule is exercised on every
// platform this package's tests build for.
func TestPlayerBackendPiPNotImpliedByState(t *testing.T) {
	for _, state := range []string{"ready", "playing", "paused"} {
		surf := newFakeNativePlayerSurface("fake")
		surf.snapshot = player.BackendSnapshot{State: state, PiPSupported: false}

		if surf.CanPiP() {
			t.Fatalf("CanPiP() = true in state %q without PiPSupported, want false", state)
		}

		fallbacks := 0
		outcome, err := triggerPlayerPiP(surf, func() { fallbacks++ })
		if err != nil {
			t.Fatalf("state %q: triggerPlayerPiP() err = %v, want nil", state, err)
		}
		if outcome != pipOutcomeFallbackMiniMode {
			t.Fatalf("state %q: triggerPlayerPiP() = %v, want %v", state, outcome, pipOutcomeFallbackMiniMode)
		}
		if surf.pipToggles != 0 {
			t.Fatalf("state %q: TogglePiP calls = %d, want 0", state, surf.pipToggles)
		}
		if fallbacks != 1 {
			t.Fatalf("state %q: mini-mode fallback called %d times, want 1", state, fallbacks)
		}
	}
}

func TestPlayerBackendFakeSurfaceContract(t *testing.T) {
	var s nativePlayerSurface = newFakeNativePlayerSurface("fake")
	fake := s.(*fakeNativePlayerSurface)

	if s.BackendKind() != "fake" {
		t.Fatalf("BackendKind() = %q, want %q", s.BackendKind(), "fake")
	}

	s.Play()
	s.Pause()
	s.Stop()
	s.Seek(42.5)
	s.SetVolume(0.4)
	s.SetMuted(true)
	s.SetRate(1.5)
	s.SetAspectMode(3)
	s.SetAudioDelayMs(-80)
	s.SelectAudioTrack(2)
	s.SelectSubtitleTrack(4)
	s.SetQualityEnhance(true)
	s.SetFrameInterp(true)

	if !fake.playing || !fake.paused || !fake.stopped {
		t.Fatalf("transport calls not recorded: %#v", fake)
	}
	if fake.seekPos != 42.5 || fake.volume != 0.4 || !fake.muted || fake.rate != 1.5 {
		t.Fatalf("state calls not forwarded: %#v", fake)
	}
	if fake.aspectMode != 3 || fake.audioDelayMs != -80 || fake.audioTrack != 2 || fake.subtitleTrack != 4 {
		t.Fatalf("track/aspect calls not forwarded: %#v", fake)
	}
	if !fake.quality || !fake.frameInterp {
		t.Fatalf("enhance calls not forwarded: %#v", fake)
	}

	// Telemetry: Snapshot reads the latest pushed snapshot.
	fake.emit(player.BackendSnapshot{State: "playing", PositionSec: 7})
	if snap := s.Snapshot(); snap.State != "playing" || snap.PositionSec != 7 {
		t.Fatalf("Snapshot() = %#v, want the emitted snapshot", snap)
	}

	// OnUpdate subscribes, and its closer unsubscribes.
	calls := 0
	var last player.BackendSnapshot
	closer := s.OnUpdate(func(snap player.BackendSnapshot) {
		calls++
		last = snap
	})
	if closer == nil {
		t.Fatal("OnUpdate() returned a nil closer")
	}
	fake.emit(player.BackendSnapshot{State: "buffering", BufferingProgress: 55})
	if calls != 1 || last.State != "buffering" || last.BufferingProgress != 55 {
		t.Fatalf("listener did not receive the snapshot: calls=%d last=%#v", calls, last)
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("closer.Close() = %v, want nil", err)
	}
	fake.emit(player.BackendSnapshot{State: "playing"})
	if calls != 1 {
		t.Fatalf("listener called %d times after Close, want 1", calls)
	}

	// Render records the key and aspect it is asked for; a nil aspect binding
	// falls back to the default framing.
	s.Render("pw-native-video", func() int { return 2 })
	s.Render("pw-native-video", nil)
	if len(fake.renders) != 2 || fake.renders[0].key != "pw-native-video" || fake.renders[0].aspectIdx() != 2 ||
		fake.renders[1].aspectIdx() != 0 {
		t.Fatalf("Render not recorded: %#v", fake.renders)
	}

	// PiP and AirPlay affordances.
	fake.snapshot.PiPSupported = true
	if !s.CanPiP() {
		t.Fatal("CanPiP() = false, want true")
	}
	if err := s.TogglePiP(); err != nil || fake.pipToggles != 1 {
		t.Fatalf("TogglePiP() = %v, toggles=%d", err, fake.pipToggles)
	}
	fake.pipErr = errors.ErrUnsupported
	if err := s.TogglePiP(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("TogglePiP() = %v, want errors.ErrUnsupported", err)
	}
	if !s.SupportsAirPlay() {
		t.Fatal("SupportsAirPlay() = false, want true")
	}
	win := &mygo.Window{}
	rect := ui.Rect{X: 10, Y: 20, W: 30, H: 40}
	if !s.ShowAirPlay(win, rect) {
		t.Fatal("ShowAirPlay(win) = false, want true")
	}
	if fake.airplayCall != 1 || fake.airplayWin != win || fake.airplayRect != rect {
		t.Fatalf("ShowAirPlay not forwarded: %#v", fake)
	}
	if s.ShowAirPlay(nil, rect) {
		t.Fatal("ShowAirPlay(nil) = true, want false")
	}

	// Close reaches the surface.
	if err := s.Close(); err != nil || !fake.closed {
		t.Fatalf("Close() = %v, closed=%v", err, fake.closed)
	}
}

func TestPlayerBackendConstructorHook(t *testing.T) {
	if newNativePlayerSurface == nil {
		t.Fatal("newNativePlayerSurface hook is nil")
	}
	prev := newNativePlayerSurface
	t.Cleanup(func() { newNativePlayerSurface = prev })

	fake := newFakeNativePlayerSurface("hooked")
	newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }

	s, err := newNativePlayerSurface()
	if err != nil {
		t.Fatalf("newNativePlayerSurface() = %v, want nil", err)
	}
	if s != fake {
		t.Fatalf("newNativePlayerSurface() = %#v, want the fake", s)
	}
	if s.BackendKind() != "hooked" {
		t.Fatalf("BackendKind() = %q, want %q", s.BackendKind(), "hooked")
	}

	// An unsupported platform reports the sentinel and no surface.
	newNativePlayerSurface = func() (nativePlayerSurface, error) { return nil, errors.ErrUnsupported }
	s, err = newNativePlayerSurface()
	if s != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("unsupported hook = (%#v, %v), want (nil, errors.ErrUnsupported)", s, err)
	}
}

func TestNativePlayerDarwinProxyLookupChecksCurrentLoad(t *testing.T) {
	for _, action := range []string{"current", "superseded", "canceled"} {
		t.Run(action, func(t *testing.T) {
			a := &app{}
			a.player.loadReqID = 1
			queued := make(chan func(), 1)
			a.dispatchFn = func(fn func()) { queued <- fn }
			resolving := make(chan string, 1)
			release := make(chan struct{})
			completed, needsProxy := false, false
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			const target = "http://example.test/live"
			a.deferNativePlayerProxyLookup(ctx, 1, target, func(raw string) (string, error) {
				resolving <- raw
				<-release
				return "", errors.New("PAC lookup failed")
			}, func(useProxy bool) {
				completed, needsProxy = true, useProxy
			})
			select {
			case raw := <-resolving:
				if raw != target {
					t.Errorf("lookup got target %q, want %q", raw, target)
				}
			case <-time.After(3 * time.Second):
				t.Error("proxy lookup did not start")
			}
			close(release)
			select {
			case finish := <-queued:
				if completed {
					t.Fatal("native open ran off the UI dispatcher")
				}
				switch action {
				case "superseded":
					a.player.loadReqID++
				case "canceled":
					cancel()
				}
				finish()
			case <-time.After(3 * time.Second):
				t.Fatal("proxy lookup did not publish a continuation")
			}
			if want := action == "current"; completed != want || needsProxy != want {
				t.Fatalf("completed=%v needsProxy=%v, want both %v", completed, needsProxy, want)
			}
		})
	}
}

func TestNativePlayerDarwinProxyLookupClearsLoadingOnWakeReconnect(t *testing.T) {
	a, _ := newDesktopMediaPowerTestApp(t)
	a.player.loadReqID = 1
	a.player.loading = true
	queued := make(chan func(), 1)
	a.dispatchFn = func(fn func()) { queued <- fn }
	resolving := make(chan string, 1)
	release := make(chan struct{})
	completed := false
	ctx, cancel := context.WithCancel(context.Background())
	a.player.loadCancel = cancel
	defer cancel()

	const target = "http://example.test/live"
	a.deferNativePlayerProxyLookup(ctx, 1, target, func(raw string) (string, error) {
		resolving <- raw
		<-release
		return "", nil
	}, func(bool) {
		completed = true
	})
	select {
	case raw := <-resolving:
		if raw != target {
			t.Fatalf("lookup got target %q, want %q", raw, target)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("proxy lookup did not start")
	}
	// Park this load under a pending wake-reconnect while the PAC lookup is in flight.
	a.desktopMediaPower().resume = &desktopPlaybackResume{loadReqID: 1}
	close(release)
	select {
	case finish := <-queued:
		finish()
	case <-time.After(3 * time.Second):
		t.Fatal("proxy lookup did not publish a continuation")
	}
	if completed {
		t.Fatal("wake-parked proxy lookup should not invoke finish")
	}
	if a.player.loading {
		t.Fatal("wake-parked proxy lookup left a.player.loading = true")
	}
	if a.player.loadCancel != nil {
		t.Fatal("wake-parked proxy lookup left a.player.loadCancel non-nil")
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("wake-parked proxy lookup did not cancel load context: err=%v", ctx.Err())
	}
}
