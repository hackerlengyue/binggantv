//go:build darwin

package main

import (
	"context"
	"errors"
	"io"
	"sync/atomic"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/native"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
	"binggantv/modules/appleplayer"
)

// appleNativeSurface adapts the macOS native player (KSPlayer + full AVPlayer)
// to nativePlayerSurface. The player is an NSView, so MyGo hosts it directly
// with ui.NativeView and it letterboxes its picture inside the view.
//
// closed records that Close ran, so every method that would reach the native
// object checks it first: window teardown and channel switches run on different
// goroutines, and a call on a closed object ranges from a wasted round trip to
// a crash (the AirPlay picker force-unwraps the window's NSWindow, which no
// longer exists once the window is destroyed).
type appleNativeSurface struct {
	engine        appleplayer.Player
	closed        atomic.Bool
	lastAspectIdx atomic.Int64
	// chromeHidden deduplicates the per-frame SetChromeHidden call the player
	// window makes while it renders, so a repeat of the state the surface
	// already forwarded never crosses into Swift (BUG-084). The engine is 1:1
	// with the surface for its lifetime, so the zero "unset" state is enough:
	// nothing ever swaps the engine under a live surface.
	chromeHidden chromeHiddenDedup
}

var (
	_ nativePlayerSurface      = (*appleNativeSurface)(nil)
	_ player.ScreenshotCapable = (*appleNativeSurface)(nil)
)

// createPlatformNativePlayerSurface builds the appleplayer surface, or returns
// the constructor's error (errors.ErrUnsupported when the Swift module or its
// frameworks are unavailable) so callers fall back to RelayServer + ui/video.
func createPlatformNativePlayerSurface() (nativePlayerSurface, error) {
	p, err := appleplayer.NewPlayer()
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errors.ErrUnsupported
	}
	return &appleNativeSurface{engine: p}, nil
}

// BackendKind implements nativePlayerSurface.
func (s *appleNativeSurface) BackendKind() string { return backendKindAppleplayer }

func (s *appleNativeSurface) isPlatformNativeView() bool { return s != nil }

// Render implements nativePlayerSurface: the native view fills its parent box
// and handles aspect ratio and letterboxing inside itself.
//
// The element is made once per mount and keeps the engine's NSView alive; the
// aspect binding is followed with a retained Watch, so a setting change
// forwards SetAspectMode without recreating the native view. A nil aspect
// binding keeps the aspect the last Open or SetAspectMode set.
func (surf *appleNativeSurface) Render(key string, aspect func() int) {
	if surf == nil || surf.engine == nil || surf.closed.Load() {
		return
	}
	ui.NativeView(surf.engine).Key(key).Style(s.Width(s.Fill), s.Height(s.Fill))
	if aspect == nil {
		return
	}
	ui.Watch(aspect, func(aspectIdx, _ int) {
		if surf == nil || surf.engine == nil || surf.closed.Load() {
			return
		}
		if surf.lastAspectIdx.Load() != int64(aspectIdx) {
			surf.SetAspectMode(aspectIdx)
		}
	})
}

// CanPiP implements nativePlayerSurface.
//
// PiPSupported is the only source of truth: a ready or playing player that
// cannot enter Picture-in-Picture (no video track, an unsupported container,
// KSPlayer) reports false here, so triggerPlayerPiP opens the floating mini
// window instead of calling TogglePictureInPicture just to receive an error.
func (s *appleNativeSurface) CanPiP() bool {
	if s == nil || s.engine == nil || s.closed.Load() {
		return false
	}
	return s.engine.Snapshot().PiPSupported
}

// TogglePiP implements nativePlayerSurface.
func (s *appleNativeSurface) TogglePiP() error {
	if s == nil || s.engine == nil || s.closed.Load() {
		return errors.ErrUnsupported
	}
	return s.engine.TogglePictureInPicture()
}

// SupportsAirPlay implements nativePlayerSurface.
//
// A live surface always offers the system route picker: AVRoutePickerView is a
// window-level control, and the cast menu pairs it with the app's DLNA
// fallback, so returning false here would also hide that fallback entry.
//
// AirPlay *video* only works through the full AVPlayer engine: KSPlayer paints
// with an AVSampleBufferDisplayLayer whose allowsExternalPlayback is false,
// while the Appleplayer Swift side enables allowsExternalPlayback on
// AVQueuePlayer whenever the active engine is KSAVPlayer. On the KSPlayer
// engine the picker therefore only routes audio.
func (s *appleNativeSurface) SupportsAirPlay() bool {
	return s != nil && s.engine != nil && !s.closed.Load()
}

// ShowAirPlay implements nativePlayerSurface.
//
// A nil or destroyed window never reaches the picker: mygo encodes such a
// window as the handle 0, and the Swift side force-unwraps that handle into an
// NSWindow (fatalError when it is gone), which would abort the process instead
// of letting triggerPlayerAirPlayOrDLNA fall back to the DLNA modal.
func (s *appleNativeSurface) ShowAirPlay(win *mygo.Window, rect ui.Rect) bool {
	if s == nil || s.engine == nil || s.closed.Load() {
		return false
	}
	if win == nil || win.IsDestroyed() {
		return false
	}
	s.engine.ShowAirPlayPicker(win, rect)
	return true
}

// SetChromeHidden implements nativeChromeHider: smoothly hides/shows macOS
// window traffic lights alongside the player HUD.
//
// The player window calls this on every painted frame with the state it derived
// that frame, and the Swift side is a main-thread FFI hop that restarts an
// NSAnimationContext each time it observes a change (BUG-084). Only a state the
// surface has not already forwarded crosses into the engine.
func (s *appleNativeSurface) SetChromeHidden(hidden bool) {
	if s == nil || s.engine == nil || s.closed.Load() {
		return
	}
	if !s.chromeHidden.SwapState(hidden) {
		return
	}
	s.engine.SetChromeHidden(hidden)
}

// Open implements player.PlaybackBackend.
//
// After Close, Open reports errors.ErrUnsupported instead of reaching the
// closed native object, so a channel switch that races the window closing takes
// the ordinary relay fallback rather than crashing or hanging on a call that
// can never answer. The same mapping covers a native object that was closed
// under us, whose methods answer native.ErrClosed.
func (s *appleNativeSurface) Open(req player.BackendOpenRequest) error {
	if s == nil || s.engine == nil || s.closed.Load() {
		return errors.ErrUnsupported
	}
	nativeReq := appleOpenRequestFromBackend(req)
	err := s.engine.Open(nativeReq)
	if err == nil {
		s.lastAspectIdx.Store(int64(req.AspectMode))
	}
	if err != nil && errors.Is(err, native.ErrClosed) {
		return errors.ErrUnsupported
	}
	return err
}

// usable reports whether calls may reach the native engine. Transport and
// setter methods check it first so a call racing Close (window teardown on
// another goroutine) never reaches the closed native object.
func (s *appleNativeSurface) usable() bool {
	return s != nil && s.engine != nil && !s.closed.Load()
}

func (s *appleNativeSurface) Play() {
	if !s.usable() {
		return
	}
	s.engine.Play()
}

func (s *appleNativeSurface) Pause() {
	if !s.usable() {
		return
	}
	s.engine.Pause()
}

func (s *appleNativeSurface) Stop() {
	if !s.usable() {
		return
	}
	s.engine.Stop()
}

func (s *appleNativeSurface) Seek(posSec float64) {
	if !s.usable() {
		return
	}
	s.engine.Seek(posSec)
}

func (s *appleNativeSurface) SetVolume(v float64) {
	if !s.usable() {
		return
	}
	s.engine.SetVolume(v)
}

func (s *appleNativeSurface) SetMuted(m bool) {
	if !s.usable() {
		return
	}
	s.engine.SetMuted(m)
}

func (s *appleNativeSurface) SetRate(r float64) {
	if !s.usable() {
		return
	}
	s.engine.SetRate(r)
}

func (s *appleNativeSurface) SetAspectMode(mode int) {
	if !s.usable() {
		return
	}
	s.lastAspectIdx.Store(int64(mode))
	s.engine.SetAspectMode(mode)
}

func (s *appleNativeSurface) SetAudioDelayMs(ms int) {
	if !s.usable() {
		return
	}
	s.engine.SetAudioDelayMs(ms)
}

func (s *appleNativeSurface) SelectAudioTrack(trackID int) {
	if !s.usable() {
		return
	}
	s.engine.SelectAudioTrack(trackID)
}

func (s *appleNativeSurface) SelectSubtitleTrack(trackID int) {
	if !s.usable() {
		return
	}
	s.engine.SelectSubtitleTrack(trackID)
}

func (s *appleNativeSurface) SetQualityEnhance(enabled bool) {
	if !s.usable() {
		return
	}
	s.engine.SetQualityEnhance(enabled)
}

func (s *appleNativeSurface) SetFrameInterp(enabled bool) {
	if !s.usable() {
		return
	}
	s.engine.SetFrameInterp(enabled)
}

// CaptureScreenshot implements player.ScreenshotCapable using the native
// macOS player's current video frame (KSPlayer pixel buffer or AVPlayer).
func (s *appleNativeSurface) CaptureScreenshot(ctx context.Context, outputPath string) error {
	if !s.usable() {
		return errors.ErrUnsupported
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := s.engine.CaptureScreenshot(ctx, outputPath)
	if err != nil {
		if errors.Is(err, native.ErrClosed) {
			return errors.ErrUnsupported
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return player.ValidateScreenshotPNGFile(outputPath)
}

// SetVideoTransform implements player.PlaybackBackend. The Swift side clamps
// and normalizes the values again, so this is a thin bridge.
func (s *appleNativeSurface) SetVideoTransform(t player.VideoTransform) {
	if !s.usable() {
		return
	}
	t = player.NormalizeVideoTransform(t)
	s.engine.SetVideoTransform(t.RotateDeg, t.FlipH, t.FlipV, t.Zoom)
}

// SetVideoColor implements player.PlaybackBackend.
func (s *appleNativeSurface) SetVideoColor(c player.VideoColor) {
	if !s.usable() {
		return
	}
	c = player.ClampVideoColor(c)
	s.engine.SetVideoColor(c.Brightness, c.Contrast, c.Saturation)
}

// SetLoopFile implements player.PlaybackBackend.
func (s *appleNativeSurface) SetLoopFile(enabled bool) {
	if !s.usable() {
		return
	}
	s.engine.SetLoopFile(enabled)
}

// SetABLoop implements player.PlaybackBackend. A negative A or B <= A clears
// the loop on the Swift side as well.
func (s *appleNativeSurface) SetABLoop(aSec, bSec float64) {
	if !s.usable() {
		return
	}
	s.engine.SetABLoop(aSec, bSec)
}

// Snapshot implements player.PlaybackBackend. A closed surface answers the
// zero snapshot without a native round trip.
func (s *appleNativeSurface) Snapshot() player.BackendSnapshot {
	if s == nil || s.engine == nil || s.closed.Load() {
		return player.BackendSnapshot{}
	}
	return backendSnapshotFromApple(s.engine.Snapshot())
}

// OnUpdate implements player.PlaybackBackend.
//
// A nil fn or a closed surface returns a nil closer without allocating a native
// callback: mygo turns fn into a Go function the Swift side can call back into,
// and registering one for a nil handler or a surface that is already closed
// would only leak it.
func (s *appleNativeSurface) OnUpdate(fn func(player.BackendSnapshot)) io.Closer {
	if s == nil || s.engine == nil || s.closed.Load() || fn == nil {
		return nil
	}
	return s.engine.OnUpdate(func(snap appleplayer.PlayerSnapshot) {
		fn(backendSnapshotFromApple(snap))
	})
}

// Close implements io.Closer. The first call marks the surface closed and
// closes the engine; later calls are no-ops, so the teardown paths of the
// player and split windows can both close a surface without racing into
// native.ErrClosed.
func (s *appleNativeSurface) Close() error {
	if s == nil || s.engine == nil {
		return nil
	}
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	if err := s.engine.Close(); err != nil && !errors.Is(err, native.ErrClosed) {
		return err
	}
	return nil
}
