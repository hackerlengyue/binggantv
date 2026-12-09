// Package appleplayer provides the macOS native playback engine backed by
// KSPlayer (in-process FFmpeg + VideoToolbox + Metal) and full AVFoundation
// AVPlayer (with Picture-in-Picture, AirPlay, AVPlayerItemAccessLog stats, and
// native track selection), mirroring APTV's macOS VideoPlayer stack.
//
// On non-macOS platforms, NewPlayer returns errors.ErrUnsupported so the app
// compiles cleanly everywhere with CGO_ENABLED=0 and routes Linux/Windows to
// the unified libmpv backend.
package appleplayer

import (
	"context"
	"io"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/native"
	"github.com/egoist/mygo/ui"
)

// OpenRequest configures one media load on the native macOS player.
type OpenRequest struct {
	URL                   string
	Engine                string // "auto1" (KSPlayer->AVPlayer), "auto2" (AVPlayer->KSPlayer), "ksplayer", "avplayer"
	UserAgent             string
	Referer               string
	Headers               map[string]string
	PreferredDPI          string
	TimeoutSec            int
	ForceAVSync           bool
	HardwareDecode        bool
	SecondOpen            bool
	MiniBufferSec         float64
	AutoDeinterlace       bool
	DeinterlaceDoubleRate bool
	RTSPOverTCP           bool
	AudioDelayMs          int
	QualityEnhance        bool
	FrameInterp           bool
	AspectMode            int // 0=contain/auto, 1=16:9, 2=cover/fill, 3=4:3
	AutoPlay              bool
	Volume                float64
	Muted                 bool
	Rate                  float64

	// Session-local picture controls (flat primitives for the native bridge).
	VideoRotateDeg  int
	VideoFlipH      bool
	VideoFlipV      bool
	VideoZoom       float64
	VideoBrightness int
	VideoContrast   int
	VideoSaturation int

	// LoopFile loops the current item; ABLoopA/ABLoopB arm an A-B loop
	// (negative A or B <= A means unset).
	LoopFile bool
	ABLoopA  float64
	ABLoopB  float64

	// LiveStream marks a rolling live stream (such as IPTV live HLS whose
	// sliding-window duration is positive) so the engine keeps live buffering,
	// catchup, and frame-capacity behavior even when FFmpeg reports duration > 0.
	LiveStream bool
	// LowMemoryProfile trades buffering and decoder parallelism for lower RAM
	// usage in dense multi-tile split-screen layouts.
	LowMemoryProfile bool
}

// TrackInfo describes one live audio or embedded subtitle track exposed by the
// active player engine.
type TrackInfo struct {
	ID            int
	Name          string
	Language      string
	Codec         string
	Channels      int
	SampleRate    int
	ChannelLayout string
	Selected      bool
}

// PlayerSnapshot is the live state and telemetry pushed from Swift to Go.
type PlayerSnapshot struct {
	State             string // "idle", "loading", "buffering", "ready", "playing", "paused", "ended", "failed"
	ActiveEngine      string // "ksplayer" or "avplayer"
	Error             string
	PositionSec       float64
	DurationSec       float64
	BufferingProgress float64 // 0..100
	Width             int
	Height            int
	FPS               float64
	BitrateBps        int64
	BytesRead         int64
	DroppedFrames     int
	VideoCodec        string
	AudioCodec        string
	AudioChannels     int
	AudioSampleRate   int
	AudioLayout       string
	HardwareDecode    bool
	PiPActive         bool
	PiPSupported      bool
	AudioTracks       []TrackInfo
	SubtitleTracks    []TrackInfo
	DynamicRange      string // "SDR", "HDR10", "HLG", "Dolby Vision", or "" when unknown
	HTTPStatus        int    // last HTTP status seen opening the stream, 0 when unknown
	// VolumeBoostSupported reports whether the active engine can amplify past
	// 100% (KSPlayer and progressive AVPlayer can; AVPlayer HLS cannot).
	VolumeBoostSupported bool
}

// Player is a macOS NSView-backed dual-engine video player (KSPlayer + AVPlayer).
//
//mygo:native
type Player interface {
	native.View
	io.Closer

	Open(req OpenRequest) error
	Play()
	Pause()
	Stop()
	Seek(posSec float64)
	SetVolume(v float64)
	SetMuted(m bool)
	SetRate(r float64)
	SetAspectMode(mode int)
	SetAudioDelayMs(ms int)
	SelectAudioTrack(trackID int)
	SelectSubtitleTrack(trackID int)
	SetQualityEnhance(enabled bool)
	SetFrameInterp(enabled bool)
	SetVideoTransform(rotateDeg int, flipH bool, flipV bool, zoom float64)
	SetVideoColor(brightness int, contrast int, saturation int)
	SetLoopFile(enabled bool)
	SetABLoop(aSec float64, bSec float64)
	TogglePictureInPicture() error
	ShowAirPlayPicker(win *mygo.Window, rect ui.Rect)
	SetChromeHidden(hidden bool)
	CaptureScreenshot(ctx context.Context, outputPath string) error
	Snapshot() PlayerSnapshot
	OnUpdate(fn func(PlayerSnapshot)) io.Closer
}
