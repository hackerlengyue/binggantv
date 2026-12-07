//go:build linux || windows

package main

import (
	"errors"
	"image"
	"io"
	"reflect"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
)

func TestMPVNativeSurfaceNilAndZeroSafety(t *testing.T) {
	for name, s := range map[string]*mpvNativeSurface{
		"nil":          nil,
		"zero-backend": {},
	} {
		t.Run(name, func(t *testing.T) {
			if err := s.Open(player.BackendOpenRequest{}); !errors.Is(err, errors.ErrUnsupported) {
				t.Fatalf("Open() = %v, want ErrUnsupported", err)
			}
			s.Play()
			s.Pause()
			s.Stop()
			s.Seek(12.5)
			s.SetVolume(0.5)
			s.SetMuted(true)
			s.SetRate(1.5)
			s.SetAspectMode(2)
			s.SetAudioDelayMs(100)
			s.SelectAudioTrack(1)
			s.SelectSubtitleTrack(2)
			s.SetQualityEnhance(true)
			s.SetFrameInterp(true)
			s.SetVideoTransform(player.VideoTransform{RotateDeg: 90, FlipH: true, Zoom: 1.5})
			s.SetVideoColor(player.VideoColor{Brightness: 10, Contrast: -10, Saturation: 5})
			s.SetLoopFile(true)
			s.SetABLoop(10, 20)
			s.Render("k", func() int { return 0 })
			if snap := s.Snapshot(); snap.State != "" {
				t.Fatalf("Snapshot().State = %q, want empty", snap.State)
			}
			if closer := s.OnUpdate(func(player.BackendSnapshot) {}); closer != nil {
				t.Fatalf("OnUpdate() = %v, want nil", closer)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("Close() = %v, want nil", err)
			}
		})
	}
}

// fakeMPVSurfaceBackend implements mpvSurfaceBackend in memory, with no libmpv:
// it records aspect, display-size and frame-listener traffic, and hands out one
// fixed bitmap for Draw to paint.
type fakeMPVSurfaceBackend struct {
	mu sync.Mutex

	bitmap       *ui.Bitmap
	listener     func()
	listenerSets int

	aspectModes  []int
	displaySizes [][2]int
}

var (
	_ mpvSurfaceBackend     = (*fakeMPVSurfaceBackend)(nil)
	_ mpvDisplaySizeBackend = (*fakeMPVSurfaceBackend)(nil)
)

func newFakeMPVSurfaceBackend() *fakeMPVSurfaceBackend {
	return &fakeMPVSurfaceBackend{
		bitmap: ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 16, 9))),
	}
}

func (b *fakeMPVSurfaceBackend) Open(player.BackendOpenRequest) error    { return nil }
func (b *fakeMPVSurfaceBackend) Play()                                   {}
func (b *fakeMPVSurfaceBackend) Pause()                                  {}
func (b *fakeMPVSurfaceBackend) Stop()                                   {}
func (b *fakeMPVSurfaceBackend) Seek(float64)                            {}
func (b *fakeMPVSurfaceBackend) SetVolume(float64)                       {}
func (b *fakeMPVSurfaceBackend) SetMuted(bool)                           {}
func (b *fakeMPVSurfaceBackend) SetRate(float64)                         {}
func (b *fakeMPVSurfaceBackend) SetAudioDelayMs(int)                     {}
func (b *fakeMPVSurfaceBackend) SelectAudioTrack(int)                    {}
func (b *fakeMPVSurfaceBackend) SelectSubtitleTrack(int)                 {}
func (b *fakeMPVSurfaceBackend) SetQualityEnhance(bool)                  {}
func (b *fakeMPVSurfaceBackend) SetFrameInterp(bool)                     {}
func (b *fakeMPVSurfaceBackend) SetVideoTransform(player.VideoTransform) {}
func (b *fakeMPVSurfaceBackend) SetVideoColor(player.VideoColor)         {}
func (b *fakeMPVSurfaceBackend) SetLoopFile(bool)                        {}
func (b *fakeMPVSurfaceBackend) SetABLoop(float64, float64)              {}

func (b *fakeMPVSurfaceBackend) SetAspectMode(mode int) {
	b.mu.Lock()
	b.aspectModes = append(b.aspectModes, mode)
	b.mu.Unlock()
}

func (b *fakeMPVSurfaceBackend) SetDisplaySize(width, height int) {
	b.mu.Lock()
	b.displaySizes = append(b.displaySizes, [2]int{width, height})
	b.mu.Unlock()
}

func (b *fakeMPVSurfaceBackend) Snapshot() player.BackendSnapshot { return player.BackendSnapshot{} }

func (b *fakeMPVSurfaceBackend) Close() error { return nil }

func (b *fakeMPVSurfaceBackend) OnUpdate(func(player.BackendSnapshot)) io.Closer { return nil }

func (b *fakeMPVSurfaceBackend) Bitmap() *ui.Bitmap { return b.bitmap }

func (b *fakeMPVSurfaceBackend) SetFrameListener(fn func()) {
	b.mu.Lock()
	b.listener = fn
	b.listenerSets++
	b.mu.Unlock()
}

func (b *fakeMPVSurfaceBackend) currentListener() func() {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.listener
}

func (b *fakeMPVSurfaceBackend) listenerSetCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.listenerSets
}

func (b *fakeMPVSurfaceBackend) aspectModeCalls() []int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]int(nil), b.aspectModes...)
}

func (b *fakeMPVSurfaceBackend) displaySizeCalls() [][2]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([][2]int(nil), b.displaySizes...)
}

// TestMPVNativeSurfaceRenderOwnsFrameListener proves the retained paint keeps
// one box and one driver callback: frame notifications coalesce into a single
// posted repaint, and unmounting unregisters the listener so late frames post
// nothing and never repaint a disposed element.
func TestMPVNativeSurfaceRenderOwnsFrameListener(t *testing.T) {
	backend := newFakeMPVSurfaceBackend()
	s := &mpvNativeSurface{backend: backend}
	aspect := ui.NewSignal(0)
	mounted := ui.NewSignal(true)
	tt := newUITester(t, func() {
		ui.Show(mounted, func() {
			s.Render("mpv-native-video", func() int { return aspect.Get() })
		})
	}, 640, 360)
	tt.Frame()
	tt.Frame()

	listener := backend.currentListener()
	if listener == nil {
		t.Fatal("Render did not install a frame listener")
	}
	if got := backend.listenerSetCount(); got != 1 {
		t.Fatalf("frame listener installed %d times, want 1", got)
	}
	mount := s.frameMount
	if mount == nil {
		t.Fatal("Render did not retain a frame mount")
	}
	if got := s.drawAspect.Load(); got != 0 {
		t.Fatalf("initial draw aspect = %d, want 0", got)
	}
	if got := backend.aspectModeCalls(); !reflect.DeepEqual(got, []int{0}) {
		t.Fatalf("initial aspect calls = %v, want [0]", got)
	}
	// The layout size, not the window size, is the Fill-mode render target.
	if got := backend.displaySizeCalls(); len(got) == 0 || got[len(got)-1] != [2]int{640, 360} {
		t.Fatalf("display size calls = %v, want the 640x360 layout box", got)
	}

	// Many frames before the next UI turn coalesce into one pending repaint,
	// and never replace the driver callback.
	for range 8 {
		listener()
	}
	if !mount.pending.Load() {
		t.Fatal("frame notification did not queue a repaint")
	}
	if got := backend.listenerSetCount(); got != 1 {
		t.Fatalf("frame notifications replaced the listener %d times, want 1", got)
	}
	tt.Frame()
	if mount.pending.Load() {
		t.Fatal("posted repaint left the coalescing flag set")
	}

	// Unmount: the listener goes away, and a frame that arrives later must not
	// post work for the disposed element.
	mounted.Set(false)
	tt.Frame()
	if got := backend.currentListener(); got != nil {
		t.Fatal("unmount left the frame listener installed")
	}
	if mount.alive.Load() {
		t.Fatal("unmount left the frame mount alive")
	}
	listener()
	tt.Frame() // must not panic: nothing was posted, and Repaint is gated
}

// TestMPVNativeSurfaceRenderFollowsAspectBinding proves an aspect setting
// change reaches libmpv and repaints the retained box once per change.
func TestMPVNativeSurfaceRenderFollowsAspectBinding(t *testing.T) {
	backend := newFakeMPVSurfaceBackend()
	s := &mpvNativeSurface{backend: backend}
	aspect := ui.NewSignal(0)
	tt := newUITester(t, func() {
		s.Render("mpv-aspect", func() int { return aspect.Get() })
	}, 320, 180)
	tt.Frame()

	if got := backend.aspectModeCalls(); !reflect.DeepEqual(got, []int{0}) {
		t.Fatalf("initial aspect calls = %v, want [0]", got)
	}
	aspect.Set(2)
	tt.Frame()
	if got := backend.aspectModeCalls(); !reflect.DeepEqual(got, []int{0, 2}) {
		t.Fatalf("aspect calls after change = %v, want [0 2]", got)
	}
	if got := s.drawAspect.Load(); got != 2 {
		t.Fatalf("draw aspect after change = %d, want 2", got)
	}
	tt.Frame()
	if got := backend.aspectModeCalls(); !reflect.DeepEqual(got, []int{0, 2}) {
		t.Fatalf("unchanged aspect forwarded again: calls = %v", got)
	}
}

// TestMPVNativeSurfaceRenderNilAspect keeps the nil binding safe: the box and
// its frame listener mount, and no aspect settings are forwarded.
func TestMPVNativeSurfaceRenderNilAspect(t *testing.T) {
	backend := newFakeMPVSurfaceBackend()
	s := &mpvNativeSurface{backend: backend}
	tt := newUITester(t, func() {
		s.Render("mpv-nil-aspect", nil)
	}, 320, 180)
	tt.Frame()

	if backend.currentListener() == nil {
		t.Fatal("nil aspect binding skipped the retained paint")
	}
	if got := backend.aspectModeCalls(); len(got) != 0 {
		t.Fatalf("nil aspect binding forwarded settings: %v", got)
	}
}
