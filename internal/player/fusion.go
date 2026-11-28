package player

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// FusionRole identifies either side of a split A/V fusion playback (APTV Ch. 7.4).
type FusionRole string

const (
	RoleVideo FusionRole = "video"
	RoleAudio FusionRole = "audio"
)

// FusionPlayable abstracts each player side controlled by FusionSyncEngine.
type FusionPlayable interface {
	Ready() bool
	Position() time.Duration
	Play()
	Pause()
	Seek(d time.Duration)
	SetRate(r float64)
}

// FusionSyncEngine synchronizes split video+audio streams and HomePod/manual audio delay offsets
// following APTV Ch. 7.4 (initial grace window, drift threshold, micro-rate correction, hard-seek fallback).
type FusionSyncEngine struct {
	mu sync.Mutex

	video FusionPlayable
	audio FusionPlayable

	// Tuning parameters.
	driftThresholdMs float64
	microRateDelta   float64
	initialGrace     time.Duration
	calibrationStep  int

	// Runtime state.
	baseRate                   float64
	runtimeOffsetMs            int
	homePodOffsetMs            int
	playbackScheduled          bool
	initialSyncEndsAt          time.Time
	correctingRole             FusionRole
	correctionEndsAt           time.Time
	lastDriftMs                float64
	ineffectiveCorrectionCount int
	nowFn                      func() time.Time
}

// NewFusionSyncEngine builds a sync engine for video + optional separate audio player.
func NewFusionSyncEngine(video, audio FusionPlayable) *FusionSyncEngine {
	return &FusionSyncEngine{
		video:            video,
		audio:            audio,
		driftThresholdMs: 150,
		microRateDelta:   0.05,
		initialGrace:     2500 * time.Millisecond,
		calibrationStep:  100,
		baseRate:         1.0,
		nowFn:            time.Now,
	}
}

// SetBaseRate sets the user-selected target playback speed (e.g. 0.5x–2.0x) preserved across sync steps.
// Once playback is running the new base rate is applied to both players immediately: otherwise the video
// player would keep the old speed indefinitely (the restore paths in Step are all gated on an active
// correction) and an in-flight micro-nudged audio would linger at the old base's nudged rate. Applying
// here also ends any active micro-rate correction consistently with clearing correctingRole.
// Non-finite or non-positive rates fall back to 1.0: NaN fails every comparison, so a plain rate <= 0
// check would let it (and +Inf) through and poison every subsequent SetRate call.
func (f *FusionSyncEngine) SetBaseRate(rate float64) {
	if !(rate > 0) || math.IsInf(rate, 0) {
		rate = 1.0
	}
	f.mu.Lock()
	f.baseRate = rate
	f.correctingRole = ""
	if f.playbackScheduled && f.video != nil && f.audio != nil {
		f.video.SetRate(rate)
		f.audio.SetRate(rate)
	}
	f.mu.Unlock()
}

// SetOffsetMs sets the manual A/V sync calibration offset in milliseconds (positive = audio delayed).
func (f *FusionSyncEngine) SetOffsetMs(offsetMs int) {
	f.mu.Lock()
	f.runtimeOffsetMs = offsetMs
	f.mu.Unlock()
}

// AdjustOffsetMs steps calibration by deltaMs (typically ±100ms) and returns the new offset.
func (f *FusionSyncEngine) AdjustOffsetMs(deltaMs int) int {
	f.mu.Lock()
	f.runtimeOffsetMs += deltaMs
	v := f.runtimeOffsetMs
	f.mu.Unlock()
	return v
}

// SetHomePodMode enables/disables fixed HomePod AirPlay audio latency compensation (-200ms).
func (f *FusionSyncEngine) SetHomePodMode(enabled bool) {
	f.mu.Lock()
	if enabled {
		f.homePodOffsetMs = -200
	} else {
		f.homePodOffsetMs = 0
	}
	f.mu.Unlock()
}

// EffectiveOffsetMs returns total manual + HomePod delay offset in ms.
func (f *FusionSyncEngine) EffectiveOffsetMs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runtimeOffsetMs + f.homePodOffsetMs
}

// TargetAudioPosition returns the calibrated audio position for a video timestamp.
func (f *FusionSyncEngine) TargetAudioPosition(videoPos time.Duration) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.targetAudioPositionLocked(videoPos)
}

func (f *FusionSyncEngine) targetAudioPositionLocked(videoPos time.Duration) time.Duration {
	return max(0, videoPos-time.Duration(f.runtimeOffsetMs+f.homePodOffsetMs)*time.Millisecond)
}

// StatusLabel formats APTV's calibration overlay status ("未微调 (0 ms)", "音频延后 +100 ms", "音频提前 -100 ms").
func FormatCalibrationOffset(offsetMs int) string {
	switch {
	case offsetMs > 0:
		return fmt.Sprintf("音频延后 +%d ms", offsetMs)
	case offsetMs < 0:
		return fmt.Sprintf("音频提前 %d ms", offsetMs)
	default:
		return "未微调 (0 ms)"
	}
}

// Step evaluates one sync tick across video and audio clocks.
// Returns current measured drift (ms) and whether a correction action was taken.
func (f *FusionSyncEngine) Step() (driftMs float64, corrected bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.video == nil || f.audio == nil {
		return 0, false
	}
	base := f.baseRate
	if !(base > 0) || math.IsInf(base, 0) {
		base = 1.0
	}
	now := f.nowFn()
	if !f.playbackScheduled {
		if !f.video.Ready() || !f.audio.Ready() {
			return 0, false
		}
		f.audio.Seek(f.targetAudioPositionLocked(f.video.Position()))
		f.video.SetRate(base)
		f.audio.SetRate(base)
		f.video.Play()
		f.audio.Play()
		f.playbackScheduled = true
		f.initialSyncEndsAt = now.Add(f.initialGrace)
		return 0, true
	}

	if now.Before(f.initialSyncEndsAt) {
		return 0, false
	}

	// Restore target base rate once a micro-rate correction window completes.
	if f.correctingRole != "" && !now.Before(f.correctionEndsAt) {
		f.video.SetRate(base)
		f.audio.SetRate(base)
		f.correctingRole = ""
	}

	targetAudio := f.targetAudioPositionLocked(f.video.Position())
	driftMs = float64((f.audio.Position() - targetAudio).Milliseconds())

	if math.Abs(driftMs) < f.driftThresholdMs {
		f.ineffectiveCorrectionCount = 0
		f.lastDriftMs = driftMs
		if f.correctingRole != "" {
			f.video.SetRate(base)
			f.audio.SetRate(base)
			f.correctingRole = ""
		}
		return driftMs, false
	}

	// Track whether previous micro-rate attempt failed to narrow drift.
	if f.lastDriftMs != 0 && math.Abs(driftMs) >= math.Abs(f.lastDriftMs)-15 {
		f.ineffectiveCorrectionCount++
	}
	f.lastDriftMs = driftMs

	// After 3 ineffective micro-adjustments or extreme drift (> 1.5s), perform a hard seek on audio.
	if f.ineffectiveCorrectionCount >= 3 || math.Abs(driftMs) > 1500 {
		f.audio.SetRate(base)
		f.audio.Seek(targetAudio)
		f.correctingRole = ""
		f.ineffectiveCorrectionCount = 0
		return driftMs, true
	}

	// Micro-rate adjustment on audio around base speed to smoothly converge with video clock.
	if driftMs > 0 {
		// Audio is ahead of its target: slow audio slightly relative to base rate.
		f.audio.SetRate(base * (1.0 - f.microRateDelta))
	} else {
		// Audio is behind its target: speed audio slightly relative to base rate.
		f.audio.SetRate(base * (1.0 + f.microRateDelta))
	}
	f.correctingRole = RoleAudio
	f.correctionEndsAt = now.Add(2 * time.Second)
	return driftMs, true
}
