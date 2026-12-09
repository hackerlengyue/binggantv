package main

import (
	"errors"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
	"binggantv/modules/appleplayer"
)

// Engine names reported by nativePlayerSurface.BackendKind, matching the
// engine tokens of player.BackendSnapshot.ActiveEngine.
const (
	backendKindAppleplayer = "appleplayer"
	backendKindLibmpv      = "libmpv"
)

// nativePlayerSurface is the platform-neutral video surface the player windows
// render: an in-process native playback engine (appleplayer, KSPlayer + full
// AVPlayer, on macOS; libmpv on Linux and Windows) plus the window affordances
// around it.
//
// The wiring in player_window.go and split_window.go renders the picture
// through Render and falls back to the RelayServer + ui/video pipeline whenever
// newNativePlayerSurface reports an error, as errors.ErrUnsupported where the
// platform has no native engine.
type nativePlayerSurface interface {
	player.PlaybackBackend

	// BackendKind names the engine behind the surface: backendKindAppleplayer,
	// backendKindLibmpv, or a test kind.
	BackendKind() string

	// Render builds the video element into the current parent. On macOS
	// the native NSView fills the box and letterboxes inside itself; on
	// Linux/Windows the latest libmpv frame is painted with the framing of
	// aspect() (0=contain, 1=16:9, 2=cover, 3=4:3).
	Render(key string, aspect func() int)

	// CanPiP reports whether Picture-in-Picture can start right now.
	CanPiP() bool

	// TogglePiP starts or stops Picture-in-Picture.
	TogglePiP() error

	// SupportsAirPlay reports whether the platform offers an AirPlay picker.
	SupportsAirPlay() bool

	// ShowAirPlay shows the AirPlay route picker over rect of win, and reports
	// whether it showed it.
	ShowAirPlay(win *mygo.Window, rect ui.Rect) bool
}

// nativeChromeHider is optionally implemented by macOS surfaces to fade out the
// native window traffic-light buttons alongside the player HUD.
type nativeChromeHider interface {
	SetChromeHidden(hidden bool)
}

// platformNativeViewSurface is implemented by surfaces embedded through MyGo's
// ui.NativeView (macOS appleplayer). MyGo's engine.close() disposes view
// ui.OnCleanup callbacks before clearing e.nodes, then fires win.OnClosed once
// e.nodes is nil. Closing a ui.NativeView inside win.OnClosed triggers
// platformView.leave() -> e.mark(...) on the empty node table and panics, so
// player and split views release these surfaces during top-level ui.OnCleanup.
type platformNativeViewSurface interface {
	isPlatformNativeView() bool
}

func isPlatformNativeViewSurface(surf nativePlayerSurface) bool {
	if surf == nil {
		return false
	}
	v, ok := surf.(platformNativeViewSurface)
	return ok && v.isPlatformNativeView()
}

// newNativePlayerSurface builds the platform's native player surface. Tests
// replace it to drive the player windows with fakeNativePlayerSurface.
var newNativePlayerSurface = createPlatformNativePlayerSurface

// openNativeSurfaceFromRequest loads req on s with one nil/error path, so a
// caller that gets an error falls back to the RelayServer + ui/video pipeline.
func openNativeSurfaceFromRequest(s nativePlayerSurface, req player.BackendOpenRequest) error {
	if s == nil {
		return errors.ErrUnsupported
	}
	return s.Open(req)
}

// appleOpenRequestFromBackend converts the app's backend request into the
// appleplayer OpenRequest. The headers map is copied so later edits of either
// request cannot leak into the other.
func appleOpenRequestFromBackend(req player.BackendOpenRequest) appleplayer.OpenRequest {
	out := appleplayer.OpenRequest{
		URL:                   req.URL,
		Engine:                req.Engine,
		UserAgent:             req.UserAgent,
		Referer:               req.Referer,
		PreferredDPI:          req.PreferredDPI,
		TimeoutSec:            req.TimeoutSec,
		ForceAVSync:           req.ForceAVSync,
		HardwareDecode:        req.HardwareDecode,
		SecondOpen:            req.SecondOpen,
		MiniBufferSec:         req.MiniBufferSec,
		AutoDeinterlace:       req.AutoDeinterlace,
		DeinterlaceDoubleRate: req.DeinterlaceDoubleRate,
		RTSPOverTCP:           req.RTSPOverTCP,
		AudioDelayMs:          req.AudioDelayMs,
		QualityEnhance:        req.QualityEnhance,
		FrameInterp:           req.FrameInterp,
		AspectMode:            req.AspectMode,
		AutoPlay:              req.AutoPlay,
		Volume:                req.Volume,
		Muted:                 req.Muted,
		Rate:                  req.Rate,
		VideoRotateDeg:        req.VideoTransform.RotateDeg,
		VideoFlipH:            req.VideoTransform.FlipH,
		VideoFlipV:            req.VideoTransform.FlipV,
		VideoZoom:             req.VideoTransform.Zoom,
		VideoBrightness:       req.VideoColor.Brightness,
		VideoContrast:         req.VideoColor.Contrast,
		VideoSaturation:       req.VideoColor.Saturation,
		LoopFile:              req.LoopFile,
		ABLoopA:               req.ABLoopA,
		ABLoopB:               req.ABLoopB,
		LiveStream:            req.LiveStream,
		LowMemoryProfile:      req.LowMemoryProfile,
	}
	if len(req.Headers) > 0 {
		out.Headers = make(map[string]string, len(req.Headers))
		for k, v := range req.Headers {
			out.Headers[k] = v
		}
	}
	return out
}

// backendTrackFromApple converts one appleplayer track into the backend shape.
func backendTrackFromApple(t appleplayer.TrackInfo) player.BackendTrack {
	return player.BackendTrack{
		ID:            t.ID,
		Name:          t.Name,
		Language:      t.Language,
		Codec:         t.Codec,
		Channels:      t.Channels,
		SampleRate:    t.SampleRate,
		ChannelLayout: t.ChannelLayout,
		Selected:      t.Selected,
	}
}

// backendSnapshotFromApple converts the appleplayer telemetry into the
// platform-neutral snapshot the HUD and Info drawers consume.
func backendSnapshotFromApple(s appleplayer.PlayerSnapshot) player.BackendSnapshot {
	out := player.BackendSnapshot{
		State:                s.State,
		ActiveEngine:         s.ActiveEngine,
		Error:                s.Error,
		PositionSec:          s.PositionSec,
		DurationSec:          s.DurationSec,
		BufferingProgress:    s.BufferingProgress,
		Width:                s.Width,
		Height:               s.Height,
		FPS:                  s.FPS,
		BitrateBps:           s.BitrateBps,
		BytesRead:            s.BytesRead,
		DroppedFrames:        s.DroppedFrames,
		VideoCodec:           s.VideoCodec,
		AudioCodec:           s.AudioCodec,
		AudioChannels:        s.AudioChannels,
		AudioSampleRate:      s.AudioSampleRate,
		AudioLayout:          s.AudioLayout,
		DynamicRange:         s.DynamicRange,
		HTTPStatus:           s.HTTPStatus,
		HardwareDecode:       s.HardwareDecode,
		PiPActive:            s.PiPActive,
		PiPSupported:         s.PiPSupported,
		VolumeBoostSupported: s.VolumeBoostSupported,
	}
	for _, t := range s.AudioTracks {
		out.AudioTracks = append(out.AudioTracks, backendTrackFromApple(t))
	}
	for _, t := range s.SubtitleTracks {
		out.SubtitleTracks = append(out.SubtitleTracks, backendTrackFromApple(t))
	}
	return out
}

// nativeAspectFit maps the app's aspect setting to a MyGo fit mode: 2 (铺满)
// covers the box, every other setting keeps the whole picture inside it.
func nativeAspectFit(aspectIdx int) ui.Fit {
	if aspectIdx == 2 {
		return ui.Cover
	}
	return ui.Contain
}

// nativeAspectBox letterboxes a 16:9 (aspectIdx 1) or 4:3 (3) picture box
// inside availW×availH, mirroring the fixed-ratio framing of the player
// window.
func nativeAspectBox(availW, availH float32, aspectIdx int) (w, h float32) {
	if availW <= 0 || availH <= 0 {
		return 0, 0
	}
	ratioW, ratioH := float32(16), float32(9)
	if aspectIdx == 3 {
		ratioW, ratioH = 4, 3
	}
	w = availW
	h = w * ratioH / ratioW
	if h > availH {
		h = availH
		w = h * ratioW / ratioH
	}
	return w, h
}
