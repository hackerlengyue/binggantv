package player

import (
	"math"
	"strings"
)

// This file is the single authority for APTV Ch. 7.6 video-enhancement status.
// The player surfaces two independent filters, 画质增强 (sharpening / hardware
// super-resolution) and 帧率增强 (2x frame interpolation), on top of a media
// pipeline that may be a native Apple engine (KSPlayer + AVPlayer), the
// in-process libmpv engine, or the FFmpeg relay. The UI must not re-derive
// what the pipeline is doing from backend internals: call sites describe the
// pipeline with an EnhanceCapabilityInput and receive one EnhanceStatus.
//
// The statuses are:
//
//	Off           the filter is not enabled;
//	Detecting     enabled, but the engine or the stream facts are not known yet;
//	Active        enabled and running on a pipeline that supports it;
//	Fallback      enabled but degraded: the engine fell back, or a native
//	              filter runs on the software path;
//	Unsupported   the active engine cannot run this filter at all;
//	NeedsNewerOS  the host OS predates the Metal video-filter pipeline.
//
// The evaluators are total and deterministic: every input combination yields a
// status, and unknown backend/engine tokens mean "not known yet" (Detecting)
// rather than guessing a capability the pipeline never reported.

// EnhanceStatus is the user-visible state of one picture-enhancement filter.
type EnhanceStatus int

const (
	// EnhanceStatusOff means the user has not enabled the filter.
	EnhanceStatusOff EnhanceStatus = iota
	// EnhanceStatusDetecting means the filter is enabled but the pipeline has
	// not yet reported the engine, the video dimensions, or (for frame
	// interpolation) the source frame rate.
	EnhanceStatusDetecting
	// EnhanceStatusActive means the filter is enabled and the current pipeline
	// supports it without degradation.
	EnhanceStatusActive
	// EnhanceStatusFallback means the filter is enabled but running degraded:
	// playback fell back to another engine, or a native filter had to use the
	// software path because hardware decode is off.
	EnhanceStatusFallback
	// EnhanceStatusUnsupported means the current engine cannot run the filter
	// at all (the system AVPlayer exposes no custom video filters).
	EnhanceStatusUnsupported
	// EnhanceStatusNeedsNewerOS means the host OS is older than the Metal
	// video-filter stack the Apple native engines rely on.
	EnhanceStatusNeedsNewerOS
)

// String returns the stable diagnostic token for the status. It is not the
// display text: use Label for the Chinese UI label.
func (s EnhanceStatus) String() string {
	switch s {
	case EnhanceStatusOff:
		return "off"
	case EnhanceStatusDetecting:
		return "detecting"
	case EnhanceStatusActive:
		return "active"
	case EnhanceStatusFallback:
		return "fallback"
	case EnhanceStatusUnsupported:
		return "unsupported"
	case EnhanceStatusNeedsNewerOS:
		return "needsNewerOS"
	default:
		return "unknown"
	}
}

// Label returns the Chinese display label shown next to the enhancement toggle.
func (s EnhanceStatus) Label() string {
	switch s {
	case EnhanceStatusOff:
		return "已关闭"
	case EnhanceStatusDetecting:
		return "检测中"
	case EnhanceStatusActive:
		return "已生效"
	case EnhanceStatusFallback:
		return "已回退"
	case EnhanceStatusUnsupported:
		return "不支持"
	case EnhanceStatusNeedsNewerOS:
		return "需要更高系统版本"
	default:
		return "未知"
	}
}

// EnhanceFilter identifies one toggleable picture-enhancement filter.
type EnhanceFilter int

const (
	// EnhanceFilterQuality is 画质增强: anisotropic sharpening plus the
	// hardware super-resolution pass. It only needs the video dimensions to
	// report a final status.
	EnhanceFilterQuality EnhanceFilter = iota
	// EnhanceFilterFrameInterp is 帧率增强: 2x frame interpolation. It needs
	// both the video dimensions and the source frame rate, and only the FFmpeg
	// relay pipeline can run it: the native engines report Unsupported.
	EnhanceFilterFrameInterp
)

// String returns the stable diagnostic token for the filter.
func (f EnhanceFilter) String() string {
	switch f {
	case EnhanceFilterQuality:
		return "quality"
	case EnhanceFilterFrameInterp:
		return "frameInterp"
	default:
		return "unknown"
	}
}

// Label returns the Chinese display name of the filter.
func (f EnhanceFilter) Label() string {
	switch f {
	case EnhanceFilterQuality:
		return "画质增强"
	case EnhanceFilterFrameInterp:
		return "帧率增强"
	default:
		return "画面增强"
	}
}

// EnhanceOSSupport is the platform probe's verdict on whether the host OS
// ships the Metal video-filter pipeline. The zero value means "not probed" so
// callers that do not perform an OS check keep engine-only behaviour.
type EnhanceOSSupport int

const (
	// EnhanceOSUnknown means the host OS was not probed; engine rules decide.
	EnhanceOSUnknown EnhanceOSSupport = iota
	// EnhanceOSReady means the host OS is new enough for the native filters.
	EnhanceOSReady
	// EnhanceOSTooOld means the host OS predates the Metal video-filter stack.
	EnhanceOSTooOld
)

// Backend kinds the enhancement evaluator understands.
const (
	enhanceBackendApplePlayer = "appleplayer"
	enhanceBackendLibmpv      = "libmpv"
	enhanceBackendRelay       = "relay"
)

// EnhanceCapabilityInput describes the pipeline one filter is being evaluated
// against. Callers fill it from the settings and the latest backend snapshot;
// zero values mean "not reported yet" and resolve to EnhanceStatusDetecting.
type EnhanceCapabilityInput struct {
	// Enabled is the user's toggle for this filter.
	Enabled bool

	// BackendKind is the surface carrying playback: "appleplayer", "libmpv",
	// or "relay". Empty means the surface has not been chosen yet.
	BackendKind string

	// ActiveEngine is the engine currently rendering: "ksplayer", "avplayer",
	// or "mpv". The relay has no engine, so it stays empty there.
	ActiveEngine string

	// HardwareDecode reports whether the native engine decodes on the GPU.
	// The relay always filters in software; this flag is ignored for it.
	HardwareDecode bool

	// Width and Height are the decoded video dimensions; zero means the first
	// frames have not been measured yet.
	Width  int
	Height int

	// FPS is the source frame rate; zero, NaN, or infinite means it has not
	// been measured yet. Only frame interpolation depends on it.
	FPS float64

	// FallbackOccurred reports that the preferred engine failed and playback
	// moved to another engine. The filter may still run, but degraded.
	FallbackOccurred bool

	// OSSupport is the platform probe's verdict (EnhanceOSUnknown when the
	// caller did not probe). It only gates the Apple native pipeline.
	OSSupport EnhanceOSSupport
}

// EvaluateEnhanceCapability is the single decision function behind both
// filter-specific wrappers. The rules are applied in this order:
//
//  1. a disabled filter is Off;
//  2. on the Apple native pipeline, an OS below the Metal filter minimum is
//     NeedsNewerOS, even when playback already fell back to AVPlayer;
//  3. a reported engine fallback is Fallback (the filter was lost because of
//     the fallback, not because the engine can never run it);
//  4. AVPlayer is Unsupported (it exposes no custom video filters);
//  5. frame interpolation on KSPlayer or libmpv is Unsupported: neither engine
//     runs a 2x interpolator, only the FFmpeg relay does;
//  6. a pipeline that has not reported one of the known engines is Detecting;
//  7. missing video dimensions, or missing frame rate for frame
//     interpolation, is Detecting;
//  8. a native engine without hardware decode runs the filter on the software
//     path and is Fallback;
//  9. anything else is Active.
//
// The relay path is special-cased before the engine rules: FFmpeg applies
// both filters server-side regardless of the reported engine, hardware decode,
// or OS version, so it is Active as soon as the stream facts are known.
func EvaluateEnhanceCapability(filter EnhanceFilter, in EnhanceCapabilityInput) EnhanceStatus {
	if !in.Enabled {
		return EnhanceStatusOff
	}
	backend := normalizeEnhanceToken(in.BackendKind)
	engine := normalizeEnhanceToken(in.ActiveEngine)

	// The Metal filter stack is an Apple-platform feature. libmpv filters and
	// the FFmpeg relay do not depend on the OS version, so a stale OS only
	// downgrades the Apple surface.
	if in.OSSupport == EnhanceOSTooOld && enhanceUsesApplePipeline(backend, engine) {
		return EnhanceStatusNeedsNewerOS
	}

	// The relay renders through FFmpeg's yadif/unsharp chain. It reports no
	// engine, always transcodes in software, and is not gated by the OS, so
	// only the runtime fallback flag and the stream facts matter here.
	if backend == enhanceBackendRelay {
		if in.FallbackOccurred {
			return EnhanceStatusFallback
		}
		if !enhanceStreamKnown(filter, in) {
			return EnhanceStatusDetecting
		}
		return EnhanceStatusActive
	}

	// A fallback is the reason the filter is degraded; report that before
	// judging the engine that happens to be active now, so Auto 1's
	// KSPlayer -> AVPlayer retry reads as 已回退 rather than 不支持.
	if in.FallbackOccurred {
		return EnhanceStatusFallback
	}

	switch engine {
	case EngineAVPlayer:
		return EnhanceStatusUnsupported
	case EngineKSPlayer, EngineMPV:
		// Neither native engine runs a frame interpolator: 帧率增强 only maps
		// onto the FFmpeg relay's yadif chain. Reporting Active here told the
		// user a filter was running that never ran.
		if filter == EnhanceFilterFrameInterp {
			return EnhanceStatusUnsupported
		}
	default:
		// Empty (still starting) or unknown: the pipeline has not told us
		// enough to judge, so keep showing 检测中 instead of guessing.
		return EnhanceStatusDetecting
	}

	if !enhanceStreamKnown(filter, in) {
		return EnhanceStatusDetecting
	}
	if !in.HardwareDecode {
		return EnhanceStatusFallback
	}
	return EnhanceStatusActive
}

// EvaluateQualityEnhanceStatus evaluates 画质增强 (quality enhancement).
func EvaluateQualityEnhanceStatus(in EnhanceCapabilityInput) EnhanceStatus {
	return EvaluateEnhanceCapability(EnhanceFilterQuality, in)
}

// EvaluateFrameInterpStatus evaluates 帧率增强 (2x frame interpolation).
func EvaluateFrameInterpStatus(in EnhanceCapabilityInput) EnhanceStatus {
	return EvaluateEnhanceCapability(EnhanceFilterFrameInterp, in)
}

// NeedsHeavyFilterConfirmation reports whether the requested filter mix is
// heavy enough that the player should ask the user before applying it.
//
// Frame interpolation and double-rate deinterlace both double the processed
// frame rate (yadif=1 / 2x interpolation), so either one alone warrants the
// confirmation. Quality enhancement is a single sharpening pass and is cheap
// enough to apply without a prompt; the parameter is accepted so call sites
// can pass the full checkbox state unchanged.
func NeedsHeavyFilterConfirmation(qualityEnhance, frameInterp, deinterlaceDoubleRate bool) bool {
	return frameInterp || deinterlaceDoubleRate
}

// EnhanceStatusNotice returns the user-facing Chinese notice for one status
// and filter, or "" when there is nothing to tell the user (Off, Detecting,
// Active).
func EnhanceStatusNotice(filter EnhanceFilter, status EnhanceStatus) string {
	switch status {
	case EnhanceStatusFallback:
		return filter.Label() + "已回退为软件处理，CPU 占用可能升高"
	case EnhanceStatusUnsupported:
		return filter.Label() + "在当前播放器上不可用，请切换到增强播放器"
	case EnhanceStatusNeedsNewerOS:
		return filter.Label() + "需要更高版本的系统"
	default:
		return ""
	}
}

// EnhanceFallbackNotice evaluates the filter and returns its degradation
// notice, or "" when the filter is Off, still Detecting, or Active. Deriving
// the status here (instead of accepting it) keeps the notice and the status
// badge from ever disagreeing.
func EnhanceFallbackNotice(filter EnhanceFilter, in EnhanceCapabilityInput) string {
	return EnhanceStatusNotice(filter, EvaluateEnhanceCapability(filter, in))
}

// enhanceUsesApplePipeline reports whether the described pipeline runs the
// Apple native engines, whose filters need the Metal video-filter stack. The
// backend decides when it is known; the engine token is only a fallback for
// callers that have not chosen a surface yet.
func enhanceUsesApplePipeline(backend, engine string) bool {
	switch backend {
	case enhanceBackendRelay, enhanceBackendLibmpv:
		return false
	case enhanceBackendApplePlayer:
		return true
	}
	switch engine {
	case EngineKSPlayer, EngineAVPlayer:
		return true
	default:
		return false
	}
}

// enhanceStreamKnown reports whether the stream facts the filter needs have
// been measured: dimensions for every filter, plus a finite positive frame
// rate for frame interpolation.
func enhanceStreamKnown(filter EnhanceFilter, in EnhanceCapabilityInput) bool {
	if in.Width <= 0 || in.Height <= 0 {
		return false
	}
	if filter == EnhanceFilterFrameInterp {
		return enhanceFPSKnown(in.FPS)
	}
	return true
}

// enhanceFPSKnown rejects the values a backend snapshot uses before the first
// frames arrive: zero, negatives, NaN, and infinities.
func enhanceFPSKnown(fps float64) bool {
	return fps > 0 && !math.IsNaN(fps) && !math.IsInf(fps, 0)
}

// normalizeEnhanceToken folds a backend or engine token the same way the
// native open planner does, so " LibMPV " and "libmpv" agree.
func normalizeEnhanceToken(token string) string {
	return strings.ToLower(strings.TrimSpace(token))
}
