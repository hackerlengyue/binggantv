//go:build darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/native"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
	"binggantv/modules/appleplayer"
)

// fakeAppleEngine implements appleplayer.Player in memory: it records every
// call the surface forwards and returns whichever snapshot and errors the test
// set, with no Swift module, window, or display involved.
type fakeAppleEngine struct {
	mu sync.Mutex

	openCalls []appleplayer.OpenRequest
	openErr   error

	closeCalls int

	snapshot appleplayer.PlayerSnapshot

	pipCalls int
	pipErr   error

	airPlayCalls int
	airPlayWin   *mygo.Window
	airPlayRect  ui.Rect

	screenshotCalls []string
	screenshotFn    func(ctx context.Context, outputPath string) error
	screenshotErr   error

	updateCalls int
	listeners   map[uint64]func(appleplayer.PlayerSnapshot)
	nextSubID   uint64

	videoTransform  appleplayer.OpenRequest
	videoColorArgs  [3]int
	loopFileCalls   []bool
	abLoopCalls     [][2]float64
	aspectModes     []int
	nativeViewCalls int
}

var _ appleplayer.Player = (*fakeAppleEngine)(nil)

func (f *fakeAppleEngine) NativeView() uintptr {
	f.mu.Lock()
	f.nativeViewCalls++
	f.mu.Unlock()
	return 0
}

func (f *fakeAppleEngine) nativeViewCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nativeViewCalls
}

func (f *fakeAppleEngine) aspectModeCalls() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.aspectModes...)
}

func (f *fakeAppleEngine) Open(req appleplayer.OpenRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openCalls = append(f.openCalls, req)
	return f.openErr
}

func (f *fakeAppleEngine) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCalls++
	return nil
}

func (f *fakeAppleEngine) Play()                {}
func (f *fakeAppleEngine) Pause()               {}
func (f *fakeAppleEngine) SetChromeHidden(bool) {}
func (f *fakeAppleEngine) Stop()                {}

func (f *fakeAppleEngine) Seek(float64)        {}
func (f *fakeAppleEngine) SetVolume(float64)   {}
func (f *fakeAppleEngine) SetMuted(bool)       {}
func (f *fakeAppleEngine) SetRate(float64)     {}
func (f *fakeAppleEngine) SetAudioDelayMs(int) {}

func (f *fakeAppleEngine) SetAspectMode(mode int) {
	f.mu.Lock()
	f.aspectModes = append(f.aspectModes, mode)
	f.mu.Unlock()
}

func (f *fakeAppleEngine) SelectAudioTrack(int)    {}
func (f *fakeAppleEngine) SelectSubtitleTrack(int) {}
func (f *fakeAppleEngine) SetQualityEnhance(bool)  {}
func (f *fakeAppleEngine) SetFrameInterp(bool)     {}

func (f *fakeAppleEngine) SetVideoTransform(rotateDeg int, flipH bool, flipV bool, zoom float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.videoTransform.VideoRotateDeg = rotateDeg
	f.videoTransform.VideoFlipH = flipH
	f.videoTransform.VideoFlipV = flipV
	f.videoTransform.VideoZoom = zoom
}

func (f *fakeAppleEngine) SetVideoColor(brightness int, contrast int, saturation int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.videoColorArgs = [3]int{brightness, contrast, saturation}
}

func (f *fakeAppleEngine) SetLoopFile(enabled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loopFileCalls = append(f.loopFileCalls, enabled)
}

func (f *fakeAppleEngine) SetABLoop(aSec float64, bSec float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.abLoopCalls = append(f.abLoopCalls, [2]float64{aSec, bSec})
}

func (f *fakeAppleEngine) TogglePictureInPicture() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pipCalls++
	return f.pipErr
}

func (f *fakeAppleEngine) ShowAirPlayPicker(win *mygo.Window, rect ui.Rect) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.airPlayCalls++
	f.airPlayWin = win
	f.airPlayRect = rect
}

func (f *fakeAppleEngine) CaptureScreenshot(ctx context.Context, outputPath string) error {
	f.mu.Lock()
	f.screenshotCalls = append(f.screenshotCalls, outputPath)
	fn := f.screenshotFn
	err := f.screenshotErr
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, outputPath)
	}
	return err
}

func (f *fakeAppleEngine) Snapshot() appleplayer.PlayerSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot
}

func (f *fakeAppleEngine) OnUpdate(fn func(appleplayer.PlayerSnapshot)) io.Closer {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateCalls++
	if f.listeners == nil {
		f.listeners = make(map[uint64]func(appleplayer.PlayerSnapshot))
	}
	f.nextSubID++
	id := f.nextSubID
	if fn != nil {
		f.listeners[id] = fn
	}
	return fakeAppleCloser{unsubscribe: func() {
		f.mu.Lock()
		delete(f.listeners, id)
		f.mu.Unlock()
	}}
}

// emit pushes snap to the listeners the surface registered, as the native
// engine pushes telemetry.
func (f *fakeAppleEngine) emit(snap appleplayer.PlayerSnapshot) {
	f.mu.Lock()
	f.snapshot = snap
	fns := make([]func(appleplayer.PlayerSnapshot), 0, len(f.listeners))
	for _, fn := range f.listeners {
		fns = append(fns, fn)
	}
	f.mu.Unlock()
	for _, fn := range fns {
		fn(snap)
	}
}

// fakeAppleCloser is the io.Closer the fake engine hands out: it unsubscribes
// only.
type fakeAppleCloser struct{ unsubscribe func() }

func (c fakeAppleCloser) Close() error {
	if c.unsubscribe != nil {
		c.unsubscribe()
	}
	return nil
}

// TestPlayerBackendDarwinCanPiPHonesty pins fix P2-1: CanPiP reports
// PiPSupported, never the playback state, so a ready or playing player that
// cannot enter Picture-in-Picture still falls back to the mini window.
func TestPlayerBackendDarwinCanPiPHonesty(t *testing.T) {
	cases := []struct {
		name      string
		state     string
		supported bool
		want      bool
	}{
		{name: "ready without support", state: "ready", supported: false, want: false},
		{name: "playing without support", state: "playing", supported: false, want: false},
		{name: "paused without support", state: "paused", supported: false, want: false},
		{name: "loading with support", state: "loading", supported: true, want: true},
		{name: "failed with support", state: "failed", supported: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := &fakeAppleEngine{snapshot: appleplayer.PlayerSnapshot{State: tc.state, PiPSupported: tc.supported}}
			s := &appleNativeSurface{engine: eng}
			if got := s.CanPiP(); got != tc.want {
				t.Fatalf("CanPiP() = %v, want %v (state=%q, PiPSupported=%v)",
					got, tc.want, tc.state, tc.supported)
			}
		})
	}
}

// TestPlayerBackendDarwinPiPUnsupportedFallsBack checks the P2-1 outcome that
// matters to the user: a playing stream without PiP opens the mini window
// instead of calling the engine for an error.
func TestPlayerBackendDarwinPiPUnsupportedFallsBack(t *testing.T) {
	eng := &fakeAppleEngine{snapshot: appleplayer.PlayerSnapshot{State: "playing", PiPSupported: false}}
	s := &appleNativeSurface{engine: eng}

	fallbacks := 0
	outcome, err := triggerPlayerPiP(s, func() { fallbacks++ })
	if err != nil {
		t.Fatalf("triggerPlayerPiP() err = %v, want nil", err)
	}
	if outcome != pipOutcomeFallbackMiniMode {
		t.Fatalf("triggerPlayerPiP() = %v, want %v", outcome, pipOutcomeFallbackMiniMode)
	}
	if eng.pipCalls != 0 {
		t.Fatalf("TogglePictureInPicture calls = %d, want 0 while PiPSupported is false", eng.pipCalls)
	}
	if fallbacks != 1 {
		t.Fatalf("mini-mode fallback called %d times, want 1", fallbacks)
	}
}

// TestPlayerBackendDarwinShowAirPlayGuards pins fix P1-1: neither a nil nor a
// destroyed window, nor a closed surface, reaches the picker (the Swift side
// aborts the process when the window handle is gone).
func TestPlayerBackendDarwinShowAirPlayGuards(t *testing.T) {
	eng := &fakeAppleEngine{}
	s := &appleNativeSurface{engine: eng}
	rect := ui.Rect{X: 10, Y: 20, W: 30, H: 28}

	if s.ShowAirPlay(nil, rect) {
		t.Fatal("ShowAirPlay(nil, rect) = true, want false")
	}
	if eng.airPlayCalls != 0 {
		t.Fatalf("picker reached %d times for a nil window, want 0", eng.airPlayCalls)
	}

	win := &mygo.Window{}
	if !s.ShowAirPlay(win, rect) {
		t.Fatal("ShowAirPlay(live window) = false, want true")
	}
	if eng.airPlayCalls != 1 || eng.airPlayWin != win || eng.airPlayRect != rect {
		t.Fatalf("picker call = (calls=%d win=%p rect=%+v), want (1, %p, %+v)",
			eng.airPlayCalls, eng.airPlayWin, eng.airPlayRect, win, rect)
	}

	// A closed surface stops reaching the picker even with a live window.
	if err := s.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
	if s.ShowAirPlay(win, rect) {
		t.Fatal("ShowAirPlay() on a closed surface = true, want false")
	}
	if eng.airPlayCalls != 1 {
		t.Fatalf("picker reached %d times after Close, want 1", eng.airPlayCalls)
	}
}

// TestPlayerBackendDarwinNilSurface checks that every guarded method answers
// safely on a nil surface instead of panicking.
func TestPlayerBackendDarwinNilSurface(t *testing.T) {
	var s *appleNativeSurface
	win := &mygo.Window{}

	if s.BackendKind() != backendKindAppleplayer {
		t.Fatalf("BackendKind() = %q", s.BackendKind())
	}
	if s.CanPiP() || s.SupportsAirPlay() || s.ShowAirPlay(win, ui.Rect{}) {
		t.Fatal("nil surface claimed a PiP/AirPlay affordance")
	}
	if err := s.TogglePiP(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("TogglePiP() = %v, want errors.ErrUnsupported", err)
	}
	if err := s.Open(player.BackendOpenRequest{URL: "http://example.test/a"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Open() = %v, want errors.ErrUnsupported", err)
	}
	if got := s.Snapshot(); !reflect.DeepEqual(got, player.BackendSnapshot{}) {
		t.Fatalf("Snapshot() = %#v, want the zero snapshot", got)
	}
	if closer := s.OnUpdate(func(player.BackendSnapshot) {}); closer != nil {
		t.Fatalf("OnUpdate() = %#v, want nil", closer)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
	// Render must not touch the window services of a nil surface.
	s.Render("apple-native-video", func() int { return 1 })
	s.Render("apple-native-video", nil)
}

// TestPlayerBackendDarwinRenderFollowsAspectWithoutRecreatingView proves the
// retained native view is made once and an aspect setting change is forwarded
// through the Watch, not by rebuilding the NSView element.
func TestPlayerBackendDarwinRenderFollowsAspectWithoutRecreatingView(t *testing.T) {
	eng := &fakeAppleEngine{}
	s := &appleNativeSurface{engine: eng}
	aspect := ui.NewSignal(0)
	tt := newUITester(t, func() {
		s.Render("apple-native-video", func() int { return aspect.Get() })
	}, 640, 360)
	tt.Frame()

	if got := eng.nativeViewCallCount(); got != 1 {
		t.Fatalf("NativeView calls after mount = %d, want 1", got)
	}
	if got := eng.aspectModeCalls(); len(got) != 0 {
		t.Fatalf("initial aspect forwarded %v, want none for the unchanged setting", got)
	}

	aspect.Set(1)
	tt.Frame()
	if got := eng.aspectModeCalls(); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("aspect calls after change = %v, want [1]", got)
	}
	if got := eng.nativeViewCallCount(); got != 1 {
		t.Fatalf("aspect change recreated the native view: NativeView calls = %d", got)
	}

	tt.Frame()
	if got := eng.aspectModeCalls(); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("unchanged aspect forwarded again: calls = %v", got)
	}

	// A closed surface stops forwarding the binding.
	if err := s.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
	aspect.Set(3)
	tt.Frame()
	if got := eng.aspectModeCalls(); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("closed surface forwarded aspect: calls = %v", got)
	}
}

// TestPlayerBackendDarwinClosedSurfaceLifecycle pins fixes P0-1 and P2-5: after
// Close, Open reports the fallback sentinel without reaching the engine,
// OnUpdate registers no native callback, and Close is idempotent.
// TestPlayerBackendDarwinSessionControlsForward pins the Tier-2 bridge: the
// surface normalizes transform/color before Swift sees them, forwards loop and
// A-B loop verbatim, and maps VolumeBoostSupported into the backend snapshot.
func TestPlayerBackendDarwinSessionControlsForward(t *testing.T) {
	eng := &fakeAppleEngine{snapshot: appleplayer.PlayerSnapshot{VolumeBoostSupported: true}}
	s := &appleNativeSurface{engine: eng}
	s.SetVideoTransform(player.VideoTransform{RotateDeg: -90, FlipH: true, Zoom: 9})
	s.SetVideoColor(player.VideoColor{Brightness: 300, Contrast: -300, Saturation: 5})
	s.SetLoopFile(true)
	s.SetABLoop(12, 34)
	s.SetABLoop(12, 10) // B <= A clears

	if eng.videoTransform.VideoRotateDeg != 270 || !eng.videoTransform.VideoFlipH || eng.videoTransform.VideoZoom != 3 {
		t.Fatalf("forwarded transform = %+v, want 270/flipH/3", eng.videoTransform)
	}
	if eng.videoColorArgs != [3]int{100, -100, 5} {
		t.Fatalf("forwarded color = %v", eng.videoColorArgs)
	}
	if len(eng.loopFileCalls) != 1 || !eng.loopFileCalls[0] {
		t.Fatalf("loop calls = %v", eng.loopFileCalls)
	}
	if len(eng.abLoopCalls) != 2 || eng.abLoopCalls[0] != [2]float64{12, 34} || eng.abLoopCalls[1] != [2]float64{12, 10} {
		t.Fatalf("A-B calls = %v", eng.abLoopCalls)
	}
	if !s.Snapshot().VolumeBoostSupported {
		t.Fatal("VolumeBoostSupported was not mapped from the Swift snapshot")
	}
}

func TestPlayerBackendDarwinClosedSurfaceLifecycle(t *testing.T) {
	eng := &fakeAppleEngine{}
	s := &appleNativeSurface{engine: eng}

	if !s.SupportsAirPlay() {
		t.Fatal("SupportsAirPlay() = false before Close, want true")
	}
	if err := s.Open(player.BackendOpenRequest{URL: "http://example.test/live"}); err != nil {
		t.Fatalf("Open() = %v, want nil", err)
	}
	if len(eng.openCalls) != 1 {
		t.Fatalf("engine Open calls = %d, want 1", len(eng.openCalls))
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
	if !s.closed.Load() {
		t.Fatal("closed flag not set by Close()")
	}
	if eng.closeCalls != 1 {
		t.Fatalf("engine Close calls = %d, want 1", eng.closeCalls)
	}

	// Close is idempotent: the second call is a no-op, not native.ErrClosed.
	if err := s.Close(); err != nil {
		t.Fatalf("second Close() = %v, want nil", err)
	}
	if eng.closeCalls != 1 {
		t.Fatalf("engine Close calls after second Close = %d, want 1", eng.closeCalls)
	}

	if s.SupportsAirPlay() {
		t.Fatal("SupportsAirPlay() = true after Close, want false")
	}
	if s.CanPiP() {
		t.Fatal("CanPiP() = true after Close, want false")
	}
	if err := s.TogglePiP(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("TogglePiP() after Close = %v, want errors.ErrUnsupported", err)
	}
	if eng.pipCalls != 0 {
		t.Fatalf("engine TogglePictureInPicture calls = %d, want 0", eng.pipCalls)
	}
	if got := s.Snapshot(); !reflect.DeepEqual(got, player.BackendSnapshot{}) {
		t.Fatalf("Snapshot() after Close = %#v, want the zero snapshot", got)
	}

	// A post-close Open takes the relay fallback instead of touching the
	// closed native object.
	if err := s.Open(player.BackendOpenRequest{URL: "http://example.test/next"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Open() after Close = %v, want errors.ErrUnsupported", err)
	}
	if len(eng.openCalls) != 1 {
		t.Fatalf("engine Open calls after post-close Open = %d, want 1", len(eng.openCalls))
	}

	// OnUpdate must not allocate a native callback on a closed surface.
	if closer := s.OnUpdate(func(player.BackendSnapshot) {}); closer != nil {
		t.Fatalf("OnUpdate() after Close = %#v, want nil", closer)
	}
	if eng.updateCalls != 0 {
		t.Fatalf("engine OnUpdate calls = %d, want 0", eng.updateCalls)
	}
}

// TestPlayerBackendDarwinOpenMapsNativeClosed checks that a native object
// closed under the surface (its Open answers native.ErrClosed) also becomes the
// relay fallback sentinel, while real errors pass through unchanged.
func TestPlayerBackendDarwinOpenMapsNativeClosed(t *testing.T) {
	cases := []struct {
		name    string
		openErr error
		want    error
	}{
		{name: "native closed", openErr: native.ErrClosed, want: errors.ErrUnsupported},
		{name: "wrapped native closed", openErr: fmt.Errorf("load: %w", native.ErrClosed), want: errors.ErrUnsupported},
		{name: "other error", openErr: errors.New("boom"), want: errors.New("boom")},
		{name: "success", openErr: nil, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := &fakeAppleEngine{openErr: tc.openErr}
			s := &appleNativeSurface{engine: eng}
			err := s.Open(player.BackendOpenRequest{URL: "http://example.test/a"})
			switch {
			case tc.want == nil:
				if err != nil {
					t.Fatalf("Open() = %v, want nil", err)
				}
			case errors.Is(tc.want, errors.ErrUnsupported):
				if !errors.Is(err, errors.ErrUnsupported) {
					t.Fatalf("Open() = %v, want errors.ErrUnsupported", err)
				}
			default:
				if !errors.Is(err, tc.openErr) {
					t.Fatalf("Open() = %v, want the engine's error unchanged", err)
				}
			}
			if len(eng.openCalls) != 1 {
				t.Fatalf("engine Open calls = %d, want 1", len(eng.openCalls))
			}
		})
	}
}

// TestPlayerBackendDarwinOnUpdateNil checks fix P2-5: OnUpdate(nil) returns nil
// without asking the engine for a subscription.
func TestPlayerBackendDarwinOnUpdateNil(t *testing.T) {
	eng := &fakeAppleEngine{}
	s := &appleNativeSurface{engine: eng}

	if closer := s.OnUpdate(nil); closer != nil {
		t.Fatalf("OnUpdate(nil) = %#v, want nil", closer)
	}
	if eng.updateCalls != 0 {
		t.Fatalf("engine OnUpdate calls = %d, want 0", eng.updateCalls)
	}
}

// TestPlayerBackendDarwinOnUpdateDelivery checks that the live surface still
// converts and forwards snapshots, and that the returned closer unsubscribes.
func TestPlayerBackendDarwinOnUpdateDelivery(t *testing.T) {
	eng := &fakeAppleEngine{}
	s := &appleNativeSurface{engine: eng}

	var mu sync.Mutex
	var got []player.BackendSnapshot
	closer := s.OnUpdate(func(snap player.BackendSnapshot) {
		mu.Lock()
		got = append(got, snap)
		mu.Unlock()
	})
	if closer == nil {
		t.Fatal("OnUpdate() returned a nil closer")
	}

	eng.emit(appleplayer.PlayerSnapshot{State: "buffering", BufferingProgress: 42, PiPSupported: true})
	mu.Lock()
	if len(got) != 1 || got[0].State != "buffering" || got[0].BufferingProgress != 42 || !got[0].PiPSupported {
		mu.Unlock()
		t.Fatalf("delivered %#v, want the converted buffering snapshot", got)
	}
	mu.Unlock()

	if err := closer.Close(); err != nil {
		t.Fatalf("closer.Close() = %v, want nil", err)
	}
	eng.emit(appleplayer.PlayerSnapshot{State: "playing"})
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("listener called %d times after Close, want 1", len(got))
	}
}

// TestPlayerBackendDarwinTeardownRace runs the guarded reads against Close, so
// the race detector proves the closed flag and the engine calls are safe to
// exercise from the UI and teardown goroutines at once.
func TestPlayerBackendDarwinTeardownRace(t *testing.T) {
	eng := &fakeAppleEngine{snapshot: appleplayer.PlayerSnapshot{State: "playing", PiPSupported: true}}
	s := &appleNativeSurface{engine: eng}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				s.CanPiP()
				s.SupportsAirPlay()
				s.Snapshot()
				s.ShowAirPlay(nil, ui.Rect{})
				if closer := s.OnUpdate(nil); closer != nil {
					_ = closer.Close()
				}
				if err := s.TogglePiP(); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, native.ErrClosed) {
					t.Errorf("TogglePiP() = %v, want nil or a fallback sentinel", err)
				}
				if err := s.Open(player.BackendOpenRequest{URL: "http://example.test/race"}); err != nil && !errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("Open() = %v, want nil or errors.ErrUnsupported", err)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := s.Close(); err != nil {
			t.Errorf("Close() = %v, want nil", err)
		}
	}()
	wg.Wait()

	if !s.closed.Load() {
		t.Fatal("closed flag not set after the concurrent Close")
	}
}

func TestAppleNativeSurfaceCaptureScreenshot(t *testing.T) {
	pngBytes := makeScreenshotTestPNG(t)
	eng := &fakeAppleEngine{
		screenshotFn: func(ctx context.Context, outputPath string) error {
			return os.WriteFile(outputPath, pngBytes, 0o644)
		},
	}
	s := &appleNativeSurface{engine: eng}
	outPath := filepath.Join(t.TempDir(), "apple-shot.png")
	if err := s.CaptureScreenshot(context.Background(), outPath); err != nil {
		t.Fatalf("CaptureScreenshot failed: %v", err)
	}
	if err := player.ValidateScreenshotPNGFile(outPath); err != nil {
		t.Fatalf("invalid screenshot png: %v", err)
	}
	_ = s.Close()
	if err := s.CaptureScreenshot(context.Background(), filepath.Join(t.TempDir(), "after-close.png")); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("CaptureScreenshot after Close = %v, want errors.ErrUnsupported", err)
	}
}
