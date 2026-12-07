package player

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// This file is the single authority for APTV Ch. 7.1 native playback policy:
// which loads belong on the in-process native engine (KSPlayer + full AVPlayer
// on macOS, libmpv on Linux/Windows), how the app-level playback settings turn
// into a BackendOpenRequest, and when a failed native open falls back to the
// RelayServer + ui/video pipeline. The main player and the split window call
// these rules instead of re-deriving them, so the two windows cannot drift.

const (
	// nativeBackendKindLibmpv is the surface kind whose engine is always
	// EngineMPV: Linux/Windows have no AVPlayer fallback, so the user's macOS
	// engine preference does not apply there.
	nativeBackendKindLibmpv = "libmpv"

	// Volume defaults to unity for non-finite input. The ceiling rises from
	// unity to 2.0 when boost is enabled, and zero stays silent.
	nativeVolumeMin      = 0.0
	nativeVolumeMax      = 1.0
	nativeVolumeBoostMax = 2.0
	nativeVolumeDefault  = 1.0

	// Rate is clamped into [0.25, 4.0]. A non-positive or NaN rate means "not
	// chosen" and resolves to normal speed.
	nativeRateMin     = 0.25
	nativeRateMax     = 4.0
	nativeRateDefault = 1.0

	// MiniBufferSec is clamped into [0.2, 30.0]. A non-positive or NaN value
	// means "not configured" and resolves to the standard live buffer, or to the
	// shorter second-open buffer when the enhanced engine re-opens the stream.
	nativeMiniBufferMin               = 0.2
	nativeMiniBufferMax               = 30.0
	nativeMiniBufferDefault           = 0.8
	nativeMiniBufferDefaultSecondOpen = 0.5
)

// HomePodAudioDelayCompensationMs is the fixed audio advance HomePod mode adds:
// the HomePod's own output latency runs behind the picture, so the native engine
// starts the audio this much earlier. It is combined with (not substituted for)
// the channel's saved audio offset. It is exported because the app-level live
// audio-delay path applies the same compensation to an already playing surface;
// both paths must agree on the number.
const HomePodAudioDelayCompensationMs = 200

// NativeOpenConfig carries every app-level playback knob needed to plan one
// in-process native open. It is the app-facing input of PlanNativeOpenRequest:
// player_window.go and split_window.go fill it from the same settings fields
// and receive the same BackendOpenRequest.
type NativeOpenConfig struct {
	// PlayURL is the stream the native engine opens, verbatim (the caller has
	// already resolved routes, lookback windows, and local paths).
	PlayURL string

	// DefaultPlayer is the user-facing player setting ("自动 1", "自动 2",
	// "增强播放器", "系统播放器"); it selects the engine preference.
	DefaultPlayer string

	// BackendKind is the surface's BackendKind ("appleplayer", "libmpv", or a
	// test kind). A libmpv surface always plans EngineMPV.
	BackendKind string

	UserAgent string
	Referer   string
	Headers   map[string]string

	PreferredDPI   string
	TimeoutSec     int
	ForceAVSync    bool
	HardwareDecode bool
	SecondOpen     bool
	MiniBufferSec  float64
	// LiveStream marks a rolling live stream: the caller classified the load as
	// live (explicit live channel, live-following catch-up, live IPTV catalog
	// entry) rather than finite VOD, a local file or a bounded catch-up archive.
	// The engine fills its initial cache before advancing playback for it.
	LiveStream            bool
	AutoDeinterlace       bool
	DeinterlaceDoubleRate bool
	RTSPOverTCP           bool

	// HomePodMode advances the audio by the fixed HomePod latency in addition
	// to AudioOffsetMs.
	HomePodMode   bool
	AudioOffsetMs int

	QualityEnhance bool
	FrameInterp    bool
	// LowMemoryProfile is set for dense split layouts (6/9 tiles). The plan
	// forces enhancement off and carries the flag to the engine.
	LowMemoryProfile bool
	AspectMode       int
	AutoPlay         bool
	Volume           float64
	Muted            bool
	Rate             float64

	// AllowVolumeBoost raises the volume ceiling from 1.0 to 2.0. The engine
	// still decides whether it can amplify (BackendSnapshot.VolumeBoostSupported).
	AllowVolumeBoost bool
	// VideoTransform/VideoColor are the session-local picture controls.
	VideoTransform VideoTransform
	VideoColor     VideoColor
	// LoopFile asks the engine to loop the current file; A-B loop is armed by
	// ABLoopA/ABLoopB (negative A or B <= A clears it).
	LoopFile bool
	ABLoopA  float64
	ABLoopB  float64
}

// PlanNativeOpenRequest turns the app's playback settings into the single
// BackendOpenRequest every native call site uses. The conversion is total and
// deterministic: a given NativeOpenConfig always yields the same request, and
// invalid numeric inputs are clamped (or defaulted) rather than passed through.
//
// A nonzero audio delay selects KSPlayer on macOS so the channel calibration
// and HomePod advance survive initial engine selection and fallback.
func PlanNativeOpenRequest(cfg NativeOpenConfig) BackendOpenRequest {
	audioDelayMs := nativeAudioDelayMs(cfg.AudioOffsetMs, cfg.HomePodMode)
	// A Connection header nominates hop-by-hop fields for this hop (RFC 9110
	// §7.6.1). The map half is filtered in cloneNativeHeaders; the dedicated
	// UserAgent/Referer fields are separate request fields on the native
	// engines, so a nomination of either must suppress it too.
	nominated := connectionNominatedHeaders(cfg.Headers)
	userAgent := sanitizeNativeHeaderValue(cfg.UserAgent)
	if _, hopByHop := nominated["user-agent"]; hopByHop {
		userAgent = ""
	}
	referer := sanitizeNativeHeaderValue(cfg.Referer)
	if _, hopByHop := nominated["referer"]; hopByHop {
		referer = ""
	}
	volumeMax := nativeVolumeMax
	if cfg.AllowVolumeBoost {
		volumeMax = nativeVolumeBoostMax
	}
	return BackendOpenRequest{
		URL:                   cfg.PlayURL,
		Engine:                nativeEngineForAudioDelay(nativeOpenEngine(cfg.DefaultPlayer, cfg.BackendKind), audioDelayMs),
		UserAgent:             userAgent,
		Referer:               referer,
		Headers:               cloneNativeHeaders(cfg.Headers),
		PreferredDPI:          cfg.PreferredDPI,
		TimeoutSec:            cfg.TimeoutSec,
		ForceAVSync:           cfg.ForceAVSync,
		HardwareDecode:        cfg.HardwareDecode,
		SecondOpen:            cfg.SecondOpen,
		LiveStream:            cfg.LiveStream,
		MiniBufferSec:         nativeMiniBufferSec(cfg.MiniBufferSec, cfg.SecondOpen),
		AutoDeinterlace:       cfg.AutoDeinterlace,
		DeinterlaceDoubleRate: cfg.DeinterlaceDoubleRate,
		RTSPOverTCP:           cfg.RTSPOverTCP,
		AudioDelayMs:          audioDelayMs,
		QualityEnhance:        cfg.QualityEnhance && !cfg.LowMemoryProfile,
		FrameInterp:           cfg.FrameInterp && !cfg.LowMemoryProfile,
		LowMemoryProfile:      cfg.LowMemoryProfile,
		AspectMode:            cfg.AspectMode,
		AutoPlay:              cfg.AutoPlay,
		Volume:                nativeClampValue(cfg.Volume, nativeVolumeMin, volumeMax, nativeVolumeDefault),
		Muted:                 cfg.Muted,
		Rate:                  nativeRateValue(cfg.Rate),
		VideoTransform:        NormalizeVideoTransform(cfg.VideoTransform),
		VideoColor:            ClampVideoColor(cfg.VideoColor),
		LoopFile:              cfg.LoopFile,
		ABLoopA:               abLoopValue(cfg.ABLoopA),
		ABLoopB:               abLoopValue(cfg.ABLoopB),
	}
}

// abLoopValue normalizes one A-B loop endpoint to a non-negative finite number
// of seconds, or -1 for "unset". The backend clears the loop when B <= A.
func abLoopValue(sec float64) float64 {
	if math.IsNaN(sec) || math.IsInf(sec, 0) || sec < 0 {
		return -1
	}
	return sec
}

// nativeOpenEngine resolves the engine token for one open: a libmpv surface is
// always EngineMPV (there is no AVPlayer there), every other platform follows
// the user's engine preference, whose unknown values mean 自动 1.
func nativeOpenEngine(defaultPlayer, backendKind string) string {
	if strings.EqualFold(strings.TrimSpace(backendKind), nativeBackendKindLibmpv) {
		return EngineMPV
	}
	return EnginePreferenceFromSetting(defaultPlayer)
}

// nativeEngineForAudioDelay keeps a nonzero offset on an engine that can apply
// it. Both Apple automatic modes can choose AVPlayer, which has no delay
// control. libmpv has its own delay property.
func nativeEngineForAudioDelay(engine string, audioDelayMs int) string {
	if audioDelayMs == 0 {
		return engine
	}
	switch engine {
	case EngineAVPlayer, EngineAuto1, EngineAuto2:
		return EngineKSPlayer
	default:
		return engine
	}
}

// nativeAudioDelayMs combines the channel's saved audio offset with HomePod
// mode's fixed advance. Without HomePod mode the offset is used as-is, negative
// (audio ahead) values included.
func nativeAudioDelayMs(offsetMs int, homePod bool) int {
	if !homePod {
		return offsetMs
	}
	return offsetMs - HomePodAudioDelayCompensationMs
}

// nativeMiniBufferSec resolves the live buffer window: unset values take the
// standard buffer, or the shorter second-open buffer when the enhanced engine
// re-opens the stream, and every other value is clamped into the supported range.
func nativeMiniBufferSec(sec float64, secondOpen bool) float64 {
	if sec <= 0 || math.IsNaN(sec) {
		if secondOpen {
			return nativeMiniBufferDefaultSecondOpen
		}
		return nativeMiniBufferDefault
	}
	return nativeClampValue(sec, nativeMiniBufferMin, nativeMiniBufferMax, nativeMiniBufferDefault)
}

// nativeRateValue resolves the playback rate: unset values mean normal speed,
// everything else is clamped into the range the native engines render smoothly.
func nativeRateValue(rate float64) float64 {
	if rate <= 0 || math.IsNaN(rate) {
		return nativeRateDefault
	}
	return nativeClampValue(rate, nativeRateMin, nativeRateMax, nativeRateDefault)
}

// nativeClampValue clamps v into [lo, hi]. NaN is resolved to def first: it has
// no ordering, so letting it through would leave the request dependent on how
// each engine compares NaN against its limits.
func nativeClampValue(v, lo, hi, def float64) float64 {
	if math.IsNaN(v) {
		return def
	}
	return min(hi, max(lo, v))
}

// cloneNativeHeaders copies the request headers so neither the config's map nor
// the returned request can observe later edits of the other. An empty map is
// normalized to nil, which every backend treats as "no extra headers".
//
// Every entry is also filtered before it reaches a native engine. The keys and
// values come from a playlist and a portal, i.e. from whoever wrote the source
// the user added, and the native engines hand them straight to FFmpeg/AVPlayer.
// A malformed key or a value carrying CR/LF/NUL is a header-injection attempt,
// and the framing/hop-by-hop headers below are owned by the HTTP stack, so an
// upstream value must never be able to set them. Dropping the entry (rather than
// forwarding a repaired one) keeps the rule total and easy to reason about.
func cloneNativeHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	nominated := connectionNominatedHeaders(headers)
	out := make(map[string]string, len(headers))
	seen := make(map[string]struct{}, len(headers))
	// For duplicate spellings, retain the first valid one in lexical order.
	for _, k := range slices.Sorted(maps.Keys(headers)) {
		name := strings.ToLower(k)
		_, hopByHop := nominated[name]
		_, duplicate := seen[name]
		if hopByHop || duplicate || !httpguts.ValidHeaderFieldName(k) || isForbiddenFFmpegHeader(name) {
			continue
		}
		if value := sanitizeNativeHeaderValue(headers[k]); value != "" {
			out[k] = value
			seen[name] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sanitizeNativeHeaderValue returns the validated value or an empty string.
func sanitizeNativeHeaderValue(v string) string {
	v, _ = sanitizeHeaderValue(v)
	return v
}

// ShouldUseNativeBackend reports whether one stream load belongs on the
// in-process native engine instead of the RelayServer + ui/video pipeline.
//
// The native surface serves regular playback in the live player window. It is
// not used when video opening is disabled (headless capture, tests), when no
// live UI exists, for split fusion channels (their independent video and audio
// streams are joined by the relay-side fusion sync engine), or for Stalker
// portal commands (the portal session resolves the real link first).
//
// isLocalFile does not participate in the decision: local files are already
// routed by the call sites that resolved them to a path, and the native engines
// open them directly. The parameter stays in the signature so callers pass the
// target description they computed anyway and a future routing rule can use it
// without another signature change.
func ShouldUseNativeBackend(disableVideoOpen, isLiveUI, isSplitFusion, isLocalFile bool, stalkerCmd string) bool {
	_ = isLocalFile // Local files are eligible for the native path like any other target.
	if disableVideoOpen || !isLiveUI || isSplitFusion {
		return false
	}
	return strings.TrimSpace(stalkerCmd) == ""
}

// NativeFailureShouldFallbackToRelay reports whether a failed in-process native
// open should be retried on the RelayServer + ui/video pipeline.
//
// The answer is false when there is no failure to route (nil), when the relay
// already ran and failed for this stream (a second attempt would repeat the
// exact pipeline that just failed), and for a cancelled load (the user left the
// channel, the window closed, or a newer load replaced this one: a deliberate
// stop is not a verdict on the engine).
//
// Everything else earns one relay attempt: errors.ErrUnsupported means the
// platform has no usable native engine for this stream (missing Swift module,
// absent libmpv, a codec the engine cannot decode) and the relay is the only
// remaining path, while any other fatal init error is likewise worth trying on
// the relay. backendKind is carried so call sites can report which engine
// failed; the routing rule itself is deliberately engine-agnostic, so a fake or
// test surface behaves exactly like a real one.
func NativeFailureShouldFallbackToRelay(err error, backendKind string, alreadyTriedRelay bool) bool {
	switch {
	case err == nil:
		return false
	case alreadyTriedRelay:
		return false
	case errors.Is(err, context.Canceled):
		return false
	case errors.Is(err, errors.ErrUnsupported):
		return true
	default:
		return true
	}
}

// permanentPlaybackFailureMarkers are the lowercased error fragments that mean
// the stream can never play as requested: the origin answered a client error
// (the URL is wrong, expired, or forbidden) or the host does not resolve.
// Transient conditions are deliberately absent: 5xx responses, timeouts, EOFs
// and codec/decoder errors all deserve a retry or another engine.
var permanentPlaybackFailureMarkers = []string{
	// FFmpeg / AVFoundation HTTP client errors.
	"server returned 401", "server returned 403", "server returned 404", "server returned 410",
	"http error 401", "http error 403", "http error 404", "http error 410",
	"status 401", "status 403", "status 404", "status 410",
	"status=401", "status=403", "status=404", "status=410",
	"status: 401", "status: 403", "status: 404", "status: 410",
	"401 unauthorized", "403 forbidden", "404 not found", "410 gone",
	// DNS failures that retrying the same origin cannot fix.
	"no such host",
	"name or service not known",
	"nodename nor servname",
}

// PermanentPlaybackFailure reports whether errText describes a failure that no
// retry, alternative engine, or FFmpeg spawn can fix, so call sites can stop
// the fallback chain and surface the real reason to the user.
//
// The classifier is intentionally conservative: it matches only explicit HTTP
// 401/403/404/410 responses and unresolvable-host errors. Everything else,
// including 5xx responses, timeouts, EOFs and decode errors, returns false
// because those can be transient or engine-specific.
func PermanentPlaybackFailure(errText string) bool {
	text := strings.ToLower(errText)
	if strings.TrimSpace(text) == "" {
		return false
	}
	for _, marker := range permanentPlaybackFailureMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}
