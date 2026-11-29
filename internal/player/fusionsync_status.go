package player

import (
	"fmt"
	"time"
)

// FusionDriftKind classifies the measured A/V drift that the player calibration
// overlay and the Info drawer display for split audio/video fusion playback
// (APTV Ch. 7.4).
type FusionDriftKind int

const (
	// FusionDriftUncalibrated means no manual audio offset is saved and the
	// measured drift sits inside the sync deadzone. APTV shows 未微调.
	FusionDriftUncalibrated FusionDriftKind = iota
	// FusionDriftSyncing means the engine is actively holding a leading side so
	// the other one can catch up. APTV shows 正在同步音画.
	FusionDriftSyncing
	// FusionDriftSynced means a saved calibration offset is active and the
	// measured drift sits inside the sync deadzone. APTV shows 已同步.
	FusionDriftSynced
	// FusionDriftAudioAhead means the audio clock leads the calibrated target by
	// at least the deadzone. APTV shows 音频提前 Nms.
	FusionDriftAudioAhead
	// FusionDriftAudioBehind means the audio clock lags the calibrated target by
	// at least the deadzone. APTV shows 音频延后 Nms.
	FusionDriftAudioBehind
)

// zh-Hans phrases of the APTV Ch. 7.4 sync statuses. They are handed to the
// caller's translator as whole format strings, so a dictionary entry can move
// the %d placeholder for languages with a different word order. Languages
// without an entry fall back to the input text (see i18n.TForLang).
const (
	fusionDriftLabelSyncing        = "正在同步音画"
	fusionDriftLabelSynced         = "已同步"
	fusionDriftLabelUncalibrated   = "未微调"
	fusionDriftLabelAudioAheadFmt  = "音频提前 %dms"
	fusionDriftLabelAudioBehindFmt = "音频延后 %dms"
)

// ClassifyFusionDrift turns one FusionSync measurement into the state shown by
// the calibration overlay and the Info drawer.
//
// measuredDrift follows FusionSyncEngine.Step's sign convention: it is the audio
// position minus the calibrated audio target, so a positive value means audio
// leads the video (音频提前) and a negative value means audio lags it (音频延后).
// Pass the duration form of Step's driftMs directly.
//
// syncedThreshold is the deadzone half-width and matches the engine's tolerance
// rule: |drift| < syncedThreshold is in sync, and a drift of exactly the
// threshold is out of sync, exactly where Step starts correcting. A negative
// threshold is treated as zero, so only an exactly aligned clock counts as in
// sync.
//
// A held side means a correction is in flight, so holding wins over every other
// state. Inside the deadzone a saved manual offset distinguishes 已同步 (some
// calibration was applied) from 未微调 (nothing was tuned yet); outside it the
// measured direction is reported so the user can calibrate.
func ClassifyFusionDrift(holding bool, measuredDrift time.Duration, savedOffsetMs int, syncedThreshold time.Duration) FusionDriftKind {
	if holding {
		return FusionDriftSyncing
	}
	if syncedThreshold < 0 {
		syncedThreshold = 0
	}
	if measuredDrift != 0 && fusionDriftMagnitude(measuredDrift) >= syncedThreshold {
		if measuredDrift > 0 {
			return FusionDriftAudioAhead
		}
		return FusionDriftAudioBehind
	}
	if savedOffsetMs != 0 {
		return FusionDriftSynced
	}
	return FusionDriftUncalibrated
}

// FormatFusionDriftLabel renders a classified drift as the localized status
// line APTV Ch. 7.4 shows, e.g. "已同步" or "音频提前 120ms".
//
// The kind decides the direction word and measuredDrift supplies the magnitude,
// which is rendered without a sign and truncated to whole milliseconds (Step
// already reports whole milliseconds). savedOffsetMs is accepted so call sites
// can forward the same calibration inputs they classified with; the
// classification already encodes it, so it does not change the rendered text.
// A nil tr is treated as the identity, which yields the zh-Hans phrases.
func FormatFusionDriftLabel(kind FusionDriftKind, measuredDrift time.Duration, savedOffsetMs int, tr func(string) string) string {
	if tr == nil {
		tr = func(s string) string { return s }
	}
	switch kind {
	case FusionDriftSyncing:
		return tr(fusionDriftLabelSyncing)
	case FusionDriftSynced:
		return tr(fusionDriftLabelSynced)
	case FusionDriftAudioAhead:
		return fmt.Sprintf(tr(fusionDriftLabelAudioAheadFmt), fusionDriftMagnitude(measuredDrift).Milliseconds())
	case FusionDriftAudioBehind:
		return fmt.Sprintf(tr(fusionDriftLabelAudioBehindFmt), fusionDriftMagnitude(measuredDrift).Milliseconds())
	default:
		// Uncalibrated and any unknown value render the neutral 未微调 state.
		return tr(fusionDriftLabelUncalibrated)
	}
}

// fusionDriftMagnitude returns the absolute value of d.
func fusionDriftMagnitude(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
