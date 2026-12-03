package player

import (
	"context"
	"io"
	"math"
)

// EnginePreference selects the player engine order on native backends.
const (
	EngineAuto1    = "auto1"    // APTV Ch. 7.1: KSPlayer (or mpv) first -> System AVPlayer fallback
	EngineAuto2    = "auto2"    // System AVPlayer first -> KSPlayer (or mpv) fallback
	EngineKSPlayer = "ksplayer" // Force KSPlayer (macOS)
	EngineAVPlayer = "avplayer" // Force full AVPlayer (macOS)
	EngineMPV      = "mpv"      // Unified in-process libmpv (Linux / Windows)
)

// BackendOpenRequest configures one stream load on an in-process native backend
// (macOS KSPlayer/AVPlayer or Linux/Windows libmpv).
type BackendOpenRequest struct {
	URL                   string
	Engine                string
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
	// LowMemoryProfile asks the engine to trade buffering and enhancement work
	// for a smaller footprint, as dense split-screen grids require. It caps the
	// demuxer cache, limits decoder threads and disables enhancement filters.
	LowMemoryProfile bool
	AspectMode       int
	DisplayWidth     int // optional tile width bounding the software render target
	DisplayHeight    int // optional tile height bounding the software render target
	AutoPlay         bool
	Volume           float64
	Muted            bool
	Rate             float64
}

// BackendTrack describes one live audio or embedded subtitle track reported by
// an in-process player engine.
type BackendTrack struct {
	ID            int
	Name          string
	Language      string
	Codec         string
	Channels      int
	SampleRate    int
	ChannelLayout string
	Selected      bool
}

// BackendSnapshot holds live state and real-time telemetry reported by an
// in-process player backend (bitrate, FPS, dropped frames, bytes read, tracks,
// dynamic range).
type BackendSnapshot struct {
	State             string // "idle", "loading", "buffering", "ready", "playing", "paused", "ended", "failed"
	ActiveEngine      string // "ksplayer", "avplayer", "mpv"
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
	// DynamicRange is the classified HDR kind ("SDR", "HDR10", "HLG",
	// "Dolby Vision", "HDR"), or "" when the engine has not reported color
	// metadata yet.
	DynamicRange string
	// HTTPStatus is the last HTTP status the engine saw opening the stream, or
	// 0 when it did not report one. Callers use it to explain a failed load and
	// to decide whether retrying another engine can help.
	HTTPStatus     int
	HardwareDecode bool
	PiPActive      bool
	PiPSupported   bool
	AudioTracks    []BackendTrack
	SubtitleTracks []BackendTrack
}

// ToStreamMetrics converts live backend telemetry into the StreamMetrics shape
// used by the Channel Info HUD and Info drawer.
func (s BackendSnapshot) ToStreamMetrics() *StreamMetrics {
	if s.Width <= 0 && s.Height <= 0 && s.VideoCodec == "" && s.AudioCodec == "" &&
		len(s.AudioTracks) == 0 && len(s.SubtitleTracks) == 0 && s.BitrateBps <= 0 {
		return nil
	}
	m := &StreamMetrics{
		BytesRead:       s.BytesRead,
		Width:           s.Width,
		Height:          s.Height,
		FPS:             s.FPS,
		VideoBitrate:    s.BitrateBps,
		VideoCodec:      s.VideoCodec,
		AudioCodec:      s.AudioCodec,
		AudioLayout:     s.AudioLayout,
		AudioChannels:   s.AudioChannels,
		AudioSampleRate: s.AudioSampleRate,
		DynamicRange:    s.DynamicRange,
		RelayMode:       s.ActiveEngine,
		HardwareDecode:  s.HardwareDecode,
	}
	for _, t := range s.AudioTracks {
		m.AudioTracks = append(m.AudioTracks, TrackItem{
			Index:         t.ID,
			Language:      t.Language,
			Title:         t.Name,
			Codec:         t.Codec,
			Channels:      t.Channels,
			ChannelLayout: t.ChannelLayout,
			SampleRate:    t.SampleRate,
		})
	}
	for _, t := range s.SubtitleTracks {
		m.SubtitleTracks = append(m.SubtitleTracks, TrackItem{
			Index:    t.ID,
			Language: t.Language,
			Title:    t.Name,
			Codec:    t.Codec,
		})
	}
	return m
}

// NativeFrameAspectPaddingTolerance is the largest relative aspect difference
// between the render canvas and a decoded frame that the player treats as
// encoder padding rather than a real letterbox. H.264 stores macroblock-aligned
// frames (1920x1088 for a 1080-line picture, 960x544 for 540), so their aspect
// is up to about 0.75% off the canvas; a slightly wider window also absorbs
// odd container dimensions. Within this window the MPV surface renders with
// Cover so the padding is cropped away instead of showing thin black bars.
const NativeFrameAspectPaddingTolerance = 0.025

// NativeFrameAspectMatchesCanvas reports whether a frame's aspect ratio matches
// the canvas within NativeFrameAspectPaddingTolerance. Non-positive or
// non-finite dimensions never match: without a measured frame the caller keeps
// the regular Contain framing and the box stays black.
func NativeFrameAspectMatchesCanvas(canvasW, canvasH, frameW, frameH float64) bool {
	if !(canvasW > 0) || !(canvasH > 0) || !(frameW > 0) || !(frameH > 0) {
		return false
	}
	canvas := canvasW / canvasH
	frame := frameW / frameH
	if math.IsInf(canvas, 0) || math.IsInf(frame, 0) || math.IsNaN(canvas) || math.IsNaN(frame) {
		return false
	}
	diff := math.Abs(canvas-frame) / math.Max(canvas, frame)
	return diff <= NativeFrameAspectPaddingTolerance
}

// EnginePreferenceFromSetting maps the user-facing Chinese setting string
// ("自动 1" / "自动 2" / "增强播放器" / "系统播放器") to the backend engine token.
func EnginePreferenceFromSetting(defaultPlayer string) string {
	switch defaultPlayer {
	case "自动 2":
		return EngineAuto2
	case "增强播放器":
		return EngineKSPlayer
	case "系统播放器":
		return EngineAVPlayer
	default:
		return EngineAuto1
	}
}

// PlaybackBackend is the platform-neutral contract implemented by the macOS
// Apple backend (KSPlayer + full AVPlayer) and the Linux/Windows libmpv backend.
type PlaybackBackend interface {
	io.Closer
	Open(req BackendOpenRequest) error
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
	Snapshot() BackendSnapshot
	OnUpdate(fn func(BackendSnapshot)) io.Closer
}

// ScreenshotCapable is optionally implemented by PlaybackBackend engines that
// can capture the currently displayed video frame directly to a PNG file.
type ScreenshotCapable interface {
	CaptureScreenshot(ctx context.Context, outputPath string) error
}
