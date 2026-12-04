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
	Playing() bool
	Position() time.Duration
	Play()
	Pause()
	Seek(d time.Duration)
	SetRate(r float64)
}

// The MyGo playback adapter exposes Ended through its embedded VideoPlayer.
func fusionPlaybackEnded(p FusionPlayable) bool {
	state, ok := p.(interface{ Ended() bool })
	return ok && state.Ended()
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
	transportPlaying           bool
	initialSyncEndsAt          time.Time
	correctingRole             FusionRole
	correctionEndsAt           time.Time
	correctionStartDriftMs     float64
	ineffectiveCorrectionCount int
	// heldRole is the leading side briefly paused so the lagging side catches up
	// (APTV Ch. 7.4 heldRole); holdEndsAt bounds that pause.
	heldRole   FusionRole
	holdEndsAt time.Time
	// seekEscalations counts consecutive hard seeks that did not narrow the
	// drift. From the second one the engine switches to the symmetric dual-role
	// model instead of only re-seeking the audio clock.
	seekEscalations int
	// hardSeekSettlesAt is the end of the settling window a hard seek gets
	// before it may be judged ineffective or replaced by another one.
	hardSeekSettlesAt time.Time
	// videoCorrectionTried records that the lagging video side already received
	// a micro-rate correction, so a further failed escalation holds audio.
	videoCorrectionTried bool
	nowFn                func() time.Time
}

const (
	// fusionCorrectionWindow is how long one micro-rate nudge runs before it is
	// judged effective or not.
	fusionCorrectionWindow = 2 * time.Second
	// fusionHoldDuration bounds how long a leading side is paused before it
	// resumes, so a hold can never park playback indefinitely.
	fusionHoldDuration = time.Second
	// fusionHardSeekSettleWindow is how long a hard seek is given to land
	// before the engine may judge it ineffective and escalate again. An
	// asynchronous seek keeps reporting the old position until it completes, so
	// stepping during this window must not stack seeks or escalate the ladder.
	// It matches the micro-rate correction window, giving a seek that starts
	// the dual-role fallback one full window before the next escalation.
	fusionHardSeekSettleWindow = fusionCorrectionWindow
)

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
		transportPlaying: true,
		nowFn:            time.Now,
	}
}

// SetTransportPlaying records the user's play or pause intent. Call it before
// applying the corresponding controls to the players. Playback starts by
// default once Step sees ready tracks. Pausing clears drift holds and corrections.
func (f *FusionSyncEngine) SetTransportPlaying(playing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.transportPlaying = playing
	if !playing {
		f.resetCorrectionLocked(f.baseRate)
		f.clearHoldLocked()
	}
}

// SetBaseRate sets the user-selected target playback speed (e.g. 0.5x–2.0x) preserved across sync steps.
// Once playback is running the new base rate is applied to both players immediately: otherwise the video
// player would keep the old speed indefinitely (the restore paths in Step are all gated on an active
// correction) and an in-flight micro-nudged audio would linger at the old base's nudged rate. Applying
// here also ends any active micro-rate correction consistently with clearing correctingRole, and resumes
// a side the dual-role fallback is briefly holding.
// Non-finite or non-positive rates fall back to 1.0: NaN fails every comparison, so a plain rate <= 0
// check would let it (and +Inf) through and poison every subsequent SetRate call.
func (f *FusionSyncEngine) SetBaseRate(rate float64) {
	if !(rate > 0) || math.IsInf(rate, 0) {
		rate = 1.0
	}
	f.mu.Lock()
	f.baseRate = rate
	f.correctingRole = ""
	f.ineffectiveCorrectionCount = 0
	f.seekEscalations = 0
	f.videoCorrectionTried = false
	f.hardSeekSettlesAt = time.Time{}
	f.resumeHeldLocked()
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
	f.runtimeOffsetMs = addOffsetMs(f.runtimeOffsetMs, deltaMs)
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
	return addOffsetMs(f.runtimeOffsetMs, f.homePodOffsetMs)
}

// DriftThreshold returns the drift tolerance the engine judges against. The
// calibration overlay renders it, so the value must be read under the same lock
// Step uses instead of reaching into the tuning fields directly.
func (f *FusionSyncEngine) DriftThreshold() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return time.Duration(f.driftThresholdMs * float64(time.Millisecond))
}

// Holding reports whether the engine is currently pausing a leading side so the
// lagging one can catch up (the dual-role fallback's heldRole). The playback
// UI uses it to explain why one side is briefly paused.
func (f *FusionSyncEngine) Holding() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heldRole != ""
}

// TargetAudioPosition returns the calibrated audio position for a video timestamp.
func (f *FusionSyncEngine) TargetAudioPosition(videoPos time.Duration) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.targetAudioPositionLocked(videoPos)
}

func addOffsetMs(offset, delta int) int {
	switch {
	case delta > 0 && offset > math.MaxInt-delta:
		return math.MaxInt
	case delta < 0 && offset < math.MinInt-delta:
		return math.MinInt
	default:
		return offset + delta
	}
}

func (f *FusionSyncEngine) targetAudioPositionLocked(videoPos time.Duration) time.Duration {
	if videoPos < 0 {
		return 0
	}
	offset := int64(addOffsetMs(f.runtimeOffsetMs, f.homePodOffsetMs))
	// Compare in milliseconds before multiplying so even a stored extreme
	// calibration cannot wrap a seek across the duration boundary.
	if offset > videoPos.Milliseconds() {
		return 0
	}
	if offset < -(time.Duration(math.MaxInt64) - videoPos).Milliseconds() {
		return time.Duration(math.MaxInt64)
	}
	return videoPos - time.Duration(offset)*time.Millisecond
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

// HandleVideoEOF clears any active rate correction or drift hold and pauses
// the companion audio track when the video stream reaches terminal EOF, even
// if the video adapter's cached Ended() flag has not refreshed yet.
func (f *FusionSyncEngine) HandleVideoEOF() {
	f.mu.Lock()
	defer f.mu.Unlock()
	base := f.baseRate
	if !(base > 0) || math.IsInf(base, 0) {
		base = 1.0
	}
	f.clearHoldLocked()
	if f.audio != nil && !fusionPlaybackEnded(f.audio) && f.audio.Playing() {
		f.audio.Pause()
	}
	f.resetCorrectionLocked(base)
}

// Step evaluates one sync tick across video and audio clocks.
// Returns current measured drift (ms) and whether a correction action was taken.
func (f *FusionSyncEngine) Step() (driftMs float64, corrected bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.transportPlaying {
		f.resetCorrectionLocked(f.baseRate)
		f.clearHoldLocked()
		return 0, false
	}
	if f.video == nil || f.audio == nil {
		return 0, false
	}
	base := f.baseRate
	if !(base > 0) || math.IsInf(base, 0) {
		base = 1.0
	}
	now := f.nowFn()
	audioEnded := fusionPlaybackEnded(f.audio)
	videoEnded := fusionPlaybackEnded(f.video)
	if videoEnded {
		// Terminal video EOF: stop the companion audio instead of letting it
		// play past the end of the video, and never unpause a held audio track.
		f.clearHoldLocked()
		if !audioEnded && f.audio.Playing() {
			f.audio.Pause()
		}
		f.resetCorrectionLocked(base)
		return 0, false
	}
	if !f.playbackScheduled {
		if !f.video.Ready() || (!audioEnded && !f.audio.Ready()) {
			return 0, false
		}
		videoPos := f.video.Position()
		if videoPos < 0 {
			return 0, false
		}
		f.video.SetRate(base)
		if !audioEnded {
			f.audio.Seek(f.targetAudioPositionLocked(videoPos))
			f.audio.SetRate(base)
		}
		f.video.Play()
		if !audioEnded {
			f.audio.Play()
		}
		f.playbackScheduled = true
		f.initialSyncEndsAt = now.Add(f.initialGrace)
		return 0, true
	}

	if audioEnded || !f.syncPlaybackActiveLocked() {
		// Release the hold when the companion ends or stops playing, so
		// the held track can continue during active transport.
		f.resetCorrectionLocked(base)
		f.resumeHeldLocked()
		return 0, false
	}

	if now.Before(f.initialSyncEndsAt) {
		return 0, false
	}

	// A micro-rate correction is judged exactly once, when its 2-second window
	// elapses. Rapid Step calls from UI rebuilds inside the window must not count
	// as failed attempts: the players have not had time to respond to the nudge
	// yet, and counting them escalated to a hard audio seek almost immediately.
	correctionCompleted := false
	if f.correctingRole != "" && !now.Before(f.correctionEndsAt) {
		f.restoreBaseRatesLocked(base)
		correctionCompleted = true
	}

	videoPos, audioPos := f.video.Position(), f.audio.Position()
	if videoPos < 0 || audioPos < 0 {
		if f.heldRole != "" && !now.Before(f.holdEndsAt) {
			f.resumeHeldLocked()
		}
		return 0, false
	}
	targetAudio := f.targetAudioPositionLocked(videoPos)
	driftMs = float64((audioPos - targetAudio).Milliseconds())

	// Resume a held leading side once its hold window elapsed or the drift is
	// back in tolerance: the pause only ever exists to let the other side catch
	// up, so it must never outlive that purpose.
	if f.heldRole != "" && (!now.Before(f.holdEndsAt) || math.Abs(driftMs) < f.driftThresholdMs) {
		f.resumeHeldLocked()
		if !f.syncPlaybackActiveLocked() {
			f.resetCorrectionLocked(base)
			return driftMs, false
		}
	}

	if math.Abs(driftMs) < f.driftThresholdMs {
		f.resetCorrectionLocked(base)
		return driftMs, false
	}

	// A hard seek is asynchronous: the players keep reporting their old
	// positions until it lands. Issuing another seek on the next tick would
	// reset the video correction the previous one started and escalate to a
	// hold before it had any chance to work, so the engine waits the settling
	// window out. Only drift that is still excessive after the window counts as
	// a failed seek and may escalate.
	if f.hardSeekSettlingLocked(now) {
		return driftMs, false
	}

	if correctionCompleted {
		if math.Abs(driftMs) >= math.Abs(f.correctionStartDriftMs)-15 {
			// The finished window failed to narrow drift by at least 15 ms.
			f.ineffectiveCorrectionCount++
		} else {
			// The correction worked: the hard-seek escalation ladder starts over.
			f.ineffectiveCorrectionCount = 0
			f.seekEscalations = 0
			f.videoCorrectionTried = false
		}
	}

	// After 3 ineffective completed corrections or extreme drift (> 1.5s), perform
	// a hard seek on audio. Extreme drift seeks immediately even mid-window,
	// because no micro-rate nudging can close a gap that large in time.
	if f.ineffectiveCorrectionCount >= 3 || math.Abs(driftMs) > 1500 {
		f.hardSeekLocked(base, driftMs, targetAudio, now)
		return driftMs, true
	}

	// While a side is held, do not stack a rate nudge on top of the pause.
	if f.heldRole != "" {
		return driftMs, true
	}
	// Continue a symmetric video-side correction for its whole window instead of
	// switching roles mid-window.
	if f.correctingRole == RoleVideo {
		f.video.SetRate(f.correctionRate(base, driftMs >= 0))
		return driftMs, true
	}

	// Micro-rate adjustment on audio around base speed to smoothly converge with
	// the video clock. Audio leads (drift > 0) -> slow it down; audio lags
	// (drift < 0) -> speed it up.
	f.nudgeAudioLocked(base, driftMs, now)
	return driftMs, true
}

func (f *FusionSyncEngine) resetCorrectionLocked(base float64) {
	if f.correctingRole != "" {
		f.restoreBaseRatesLocked(base)
	}
	f.correctionEndsAt = time.Time{}
	f.correctionStartDriftMs = 0
	f.ineffectiveCorrectionCount = 0
	f.seekEscalations = 0
	f.videoCorrectionTried = false
	f.hardSeekSettlesAt = time.Time{}
}

// restoreBaseRatesLocked returns both players to the base rate and ends the
// active correction.
func (f *FusionSyncEngine) restoreBaseRatesLocked(base float64) {
	if f.video != nil {
		f.video.SetRate(base)
	}
	if f.audio != nil {
		f.audio.SetRate(base)
	}
	f.correctingRole = ""
}

func (f *FusionSyncEngine) correctionRate(base float64, speedUp bool) float64 {
	if speedUp {
		return min(math.MaxFloat64, base*(1+f.microRateDelta))
	}
	return base * (1 - f.microRateDelta)
}

// nudgeAudioLocked applies the first-line micro-rate correction to the audio
// clock. A fresh window starts unless the audio side is already correcting.
func (f *FusionSyncEngine) nudgeAudioLocked(base, driftMs float64, now time.Time) {
	f.audio.SetRate(f.correctionRate(base, driftMs <= 0))
	if f.correctingRole != RoleAudio {
		// Start a fresh evaluation window and remember the drift it must narrow.
		// Re-nudges inside an active window keep the original baseline and
		// deadline, so a burst of Step calls cannot fake repeated failures.
		f.correctionStartDriftMs = driftMs
		f.correctionEndsAt = now.Add(fusionCorrectionWindow)
	}
	f.correctingRole = RoleAudio
}

// hardSeekLocked re-aligns the audio clock to the calibrated target and then,
// when previous hard seeks already failed, hands over to the symmetric
// dual-role fallback. The seek opens a settling window so the next ticks do not
// stack another seek on top of it before it lands.
func (f *FusionSyncEngine) hardSeekLocked(base, driftMs float64, targetAudio time.Duration, now time.Time) {
	f.restoreBaseRatesLocked(base)
	f.ineffectiveCorrectionCount = 0
	f.audio.Seek(targetAudio)
	f.hardSeekSettlesAt = now.Add(fusionHardSeekSettleWindow)
	f.seekEscalations++
	f.applyDualRoleFallbackLocked(base, driftMs, now)
}

// hardSeekSettlingLocked reports whether the previously issued hard seek is
// still inside its settling window.
func (f *FusionSyncEngine) hardSeekSettlingLocked(now time.Time) bool {
	return !f.hardSeekSettlesAt.IsZero() && now.Before(f.hardSeekSettlesAt)
}

// applyDualRoleFallbackLocked implements APTV Ch. 7.4's symmetric model once a
// hard seek has failed to narrow the drift twice in a row: instead of only
// re-seeking the audio clock, correct the lagging side directly through
// RoleVideo, then briefly hold the leading side through heldRole when even
// that does not help.
//
//	drift > 0: the audio clock leads, so video lags -> speed RoleVideo up,
//	           and hold RoleAudio if the video nudge already proved ineffective.
//	drift < 0: the audio clock lags -> hold the leading RoleVideo so the audio
//	           clock can catch up.
func (f *FusionSyncEngine) applyDualRoleFallbackLocked(base, driftMs float64, now time.Time) {
	if f.seekEscalations < 2 {
		return
	}
	if driftMs > 0 {
		if f.videoCorrectionTried {
			f.holdRoleLocked(base, RoleAudio, now)
			return
		}
		// Speed the lagging video side up instead of only pulling audio back.
		f.restoreBaseRatesLocked(base)
		f.video.SetRate(f.correctionRate(base, true))
		f.correctingRole = RoleVideo
		f.correctionStartDriftMs = driftMs
		f.correctionEndsAt = now.Add(fusionCorrectionWindow)
		f.videoCorrectionTried = true
		return
	}
	// Audio lags the video clock: pause the leading video side so audio catches up.
	f.holdRoleLocked(base, RoleVideo, now)
}

// holdRoleLocked briefly pauses the given side so the other player can catch
// up. Resuming happens from Step/SetBaseRate once the hold window elapses or the
// drift returns to tolerance.
func (f *FusionSyncEngine) holdRoleLocked(base float64, role FusionRole, now time.Time) {
	if f.heldRole == role {
		return
	}
	f.resumeHeldLocked()
	f.restoreBaseRatesLocked(base)
	var player FusionPlayable
	switch role {
	case RoleVideo:
		player = f.video
	case RoleAudio:
		player = f.audio
	}
	if player != nil {
		player.Pause()
	}
	f.heldRole = role
	f.holdEndsAt = now.Add(fusionHoldDuration)
}

// Sync needs both playing tracks, except for the side paused by a drift hold.
func (f *FusionSyncEngine) syncPlaybackActiveLocked() bool {
	switch f.heldRole {
	case RoleVideo:
		return f.audio.Playing()
	case RoleAudio:
		return f.video.Playing()
	default:
		return f.video.Playing() && f.audio.Playing()
	}
}

func (f *FusionSyncEngine) clearHoldLocked() {
	f.heldRole = ""
	f.holdEndsAt = time.Time{}
}

// resumeHeldLocked releases the hold and resumes the track during playback.
func (f *FusionSyncEngine) resumeHeldLocked() {
	role := f.heldRole
	if role == "" {
		return
	}
	f.clearHoldLocked()
	if !f.transportPlaying || (f.video != nil && fusionPlaybackEnded(f.video)) {
		return
	}
	var player FusionPlayable
	switch role {
	case RoleVideo:
		player = f.video
	case RoleAudio:
		player = f.audio
	}
	// MyGo's Play would rewind a side that already reached its end.
	if player != nil && !fusionPlaybackEnded(player) {
		player.Play()
	}
}
