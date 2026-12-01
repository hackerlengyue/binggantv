//go:build linux || windows

package main

import (
	"errors"
	"io"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
	"binggantv/internal/player/mpvbackend"
)

// mpvNativeSurface adapts the in-process libmpv backend to
// nativePlayerSurface. libmpv renders RGBA frames into a ui.Bitmap, so the
// surface paints them with ui.Image under the MyGo HUD.
type mpvNativeSurface struct {
	backend       mpvSurfaceBackend
	aspectMu      sync.Mutex
	lastAspectIdx int
	aspectSet     bool
	frameServices ui.Services
}

type mpvSurfaceBackend interface {
	player.PlaybackBackend
	Bitmap() *ui.Bitmap
	SetFrameListener(func())
}

var _ nativePlayerSurface = (*mpvNativeSurface)(nil)

// createPlatformNativePlayerSurface builds the libmpv surface, or returns the
// constructor's error (for example when libmpv is not installed) so callers
// fall back to RelayServer + ui/video.
func createPlatformNativePlayerSurface() (nativePlayerSurface, error) {
	b, err := mpvbackend.New()
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, errors.ErrUnsupported
	}
	return &mpvNativeSurface{backend: b}, nil
}

// BackendKind implements nativePlayerSurface.
func (s *mpvNativeSurface) BackendKind() string { return backendKindLibmpv }

// Render implements nativePlayerSurface: the latest libmpv frame fills the box
// with the framing of aspectIdx (0=contain, 1=16:9, 2=cover, 3=4:3), and the
// box stays black until the first frame arrives.
func (s *mpvNativeSurface) Render(c *ui.Context, key string, aspectIdx int) {
	if c == nil || s == nil || s.backend == nil {
		return
	}
	if services := c.Services(); s.frameServices != services {
		s.frameServices = services
		s.backend.SetFrameListener(services.Invalidate)
	}
	s.aspectMu.Lock()
	if !s.aspectSet || s.lastAspectIdx != aspectIdx {
		s.backend.SetAspectMode(aspectIdx)
		s.aspectSet = true
		s.lastAspectIdx = aspectIdx
	}
	s.aspectMu.Unlock()
	bmp := s.backend.Bitmap()
	if bmp == nil {
		ui.Box(c.Key(key)).Fill().Background(ui.Hex("#000000"))
		return
	}
	if aspectIdx == 1 || aspectIdx == 3 {
		ui.Box(c.Key(key)).Fill().Background(ui.Hex("#000000")).
			Draw(func(p *ui.Painter, tile ui.Rect) {
				if tile.W <= 0 || tile.H <= 0 {
					return
				}
				w, h := nativeAspectBox(tile.W, tile.H, aspectIdx)
				if w <= 0 || h <= 0 {
					return
				}
				p.Image(bmp, ui.Rect{X: tile.X + (tile.W-w)/2, Y: tile.Y + (tile.H-h)/2, W: w, H: h}, ui.FillBox)
			})
		return
	}
	// Auto: absorb codec macroblock padding. A 1080-line H.264 picture decodes
	// as 1920x1088 (and 960x544 for 540), about 0.75% off 16:9; Contain would
	// show hairline bars on every side. When the frame and the canvas agree
	// within NativeFrameAspectPaddingTolerance, Cover crops the padding away
	// (matching the macOS surface); otherwise the regular Contain framing stays.
	//
	// The canvas is the tile this surface was asked to paint, not the window:
	// in split-screen a 16:9 window holds ~4:3 tiles, and comparing against the
	// window size made every tile look like a padded frame, so Cover cropped
	// 20-25% of the picture away.
	ui.Box(c.Key(key)).Fill().Background(ui.Hex("#000000")).
		Draw(func(p *ui.Painter, tile ui.Rect) {
			if tile.W <= 0 || tile.H <= 0 {
				return
			}
			frameW, frameH := bmp.Size()
			fit := nativeAspectFit(aspectIdx)
			if nativeAspectMatchesTile(tile.W, tile.H, frameW, frameH) {
				fit = ui.Cover
			}
			p.Image(bmp, tile, fit)
		})
}

// CanPiP implements nativePlayerSurface: libmpv paints into a Go bitmap, which
// the system Picture-in-Picture cannot host.
func (s *mpvNativeSurface) CanPiP() bool { return false }

// TogglePiP implements nativePlayerSurface.
func (s *mpvNativeSurface) TogglePiP() error { return errors.ErrUnsupported }

// SupportsAirPlay implements nativePlayerSurface.
func (s *mpvNativeSurface) SupportsAirPlay() bool { return false }

// ShowAirPlay implements nativePlayerSurface.
func (s *mpvNativeSurface) ShowAirPlay(*mygo.Window, ui.Rect) bool { return false }

// Open implements player.PlaybackBackend.
func (s *mpvNativeSurface) Open(req player.BackendOpenRequest) error {
	if s == nil || s.backend == nil {
		return errors.ErrUnsupported
	}
	s.aspectMu.Lock()
	defer s.aspectMu.Unlock()
	if err := s.backend.Open(req); err != nil {
		return err
	}
	s.aspectSet = true
	s.lastAspectIdx = req.AspectMode
	return nil
}

func (s *mpvNativeSurface) Play() {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.Play()
}

func (s *mpvNativeSurface) Pause() {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.Pause()
}

func (s *mpvNativeSurface) Stop() {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.Stop()
}

func (s *mpvNativeSurface) Seek(posSec float64) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.Seek(posSec)
}

func (s *mpvNativeSurface) SetVolume(v float64) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.SetVolume(v)
}

func (s *mpvNativeSurface) SetMuted(m bool) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.SetMuted(m)
}

func (s *mpvNativeSurface) SetRate(r float64) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.SetRate(r)
}

func (s *mpvNativeSurface) SetAspectMode(mode int) {
	if s == nil || s.backend == nil {
		return
	}
	s.aspectMu.Lock()
	defer s.aspectMu.Unlock()
	s.backend.SetAspectMode(mode)
	s.aspectSet = true
	s.lastAspectIdx = mode
}

func (s *mpvNativeSurface) SetAudioDelayMs(ms int) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.SetAudioDelayMs(ms)
}

func (s *mpvNativeSurface) SelectAudioTrack(trackID int) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.SelectAudioTrack(trackID)
}

func (s *mpvNativeSurface) SelectSubtitleTrack(trackID int) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.SelectSubtitleTrack(trackID)
}

func (s *mpvNativeSurface) SetQualityEnhance(enabled bool) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.SetQualityEnhance(enabled)
}

func (s *mpvNativeSurface) SetFrameInterp(enabled bool) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.SetFrameInterp(enabled)
}

// Snapshot implements player.PlaybackBackend.
func (s *mpvNativeSurface) Snapshot() player.BackendSnapshot {
	if s == nil || s.backend == nil {
		return player.BackendSnapshot{}
	}
	return s.backend.Snapshot()
}

// OnUpdate implements player.PlaybackBackend.
func (s *mpvNativeSurface) OnUpdate(fn func(player.BackendSnapshot)) io.Closer {
	if s == nil || s.backend == nil {
		return nil
	}
	return s.backend.OnUpdate(fn)
}

// Close implements io.Closer.
func (s *mpvNativeSurface) Close() error {
	if s == nil || s.backend == nil {
		return nil
	}
	// Backend.Close detaches the frame listener under its lock. frameServices
	// is a weak UI handle owned by Render; split teardown can run off-thread.
	return s.backend.Close()
}
