package main

import (
	"math"
	"strconv"
	"strings"
	"time"

	"binggantv/internal/netx"
	"binggantv/internal/player"
)

const (
	// nativeSpeedSampleInterval is the fixed cadence for the HUD "网速" readout.
	// The displayed value only changes on these ticks, so the label cannot
	// jitter at the display refresh rate.
	nativeSpeedSampleInterval = time.Second

	// nativeSpeedWindow is the sliding averaging window for native engines.
	// 10 seconds comfortably spans typical 4–10 s HLS segments (which burst in
	// quickly and then pause while KSPlayer/AVPlayer drains its buffer) so the
	// HUD shows a calm, true average download rate instead of oscillating or
	// dropping to "--" between segments.
	nativeSpeedWindow = 10 * time.Second

	// nativeSpeedStaleAfter is how long the backend byte counter may stay flat
	// before the readout decays to zero. Set to 12 s (aligned with
	// nativeLiveStallTimeout) so normal 4–10 s HLS segment gaps never falsely
	// trip stale, while a real upstream stall still decays cleanly to 0 B/s.
	nativeSpeedStaleAfter = 12 * time.Second
)

// nativeSpeedTracker turns a native backend's cumulative byte counter into a
// calm, once-per-second throughput readout for the Channel Info HUD.
//
// The tracker caches its last computed rate and only refreshes it every
// nativeSpeedSampleInterval. A change of request id (channel switch or engine
// restart) or a backwards byte counter clears the sliding window before
// sampling the new stream, so one channel's throughput never bleeds into the
// next. When the counter stops advancing for longer than nativeSpeedStaleAfter
// the readout decays to zero until bytes flow again; the first sample after
// such a gap re-baselines the window and reports 0 for one tick, so the bytes
// that accumulated during a pause can never read as a multi-MB/s spike.
//
// The sliding window itself comes from netx.SpeedSampler (5 s / 16 samples by
// default). The zero value is ready to use. It is not safe for concurrent use;
// it is driven from the UI thread.
type nativeSpeedTracker struct {
	sampler       *netx.SpeedSampler
	started       bool
	reqID         uint64
	lastSeenBytes int64
	lastSampleAt  time.Time
	lastAdvanceAt time.Time
	displayBps    float64
	stale         bool
}

func (t *nativeSpeedTracker) ensureSampler() *netx.SpeedSampler {
	if t.sampler == nil {
		t.sampler = netx.NewSpeedSampler(nativeSpeedWindow, netx.DefaultSpeedMaxSamples)
	}
	return t.sampler
}

// Sample ingests one cumulative byte reading and returns the throughput the HUD
// should show. now and bytesRead come straight from the backend snapshot poll;
// a zero now means time.Now(). The returned value is held steady between
// one-second ticks.
func (t *nativeSpeedTracker) Sample(now time.Time, reqID uint64, bytesRead int64) float64 {
	if now.IsZero() {
		now = time.Now()
	}
	if bytesRead < 0 {
		bytesRead = 0
	}

	if !t.started || reqID != t.reqID || bytesRead < t.lastSeenBytes {
		// New playback request (channel switch / engine fallback) or a counter
		// that went backwards (backend restart): start from a clean baseline so
		// the previous stream's throughput never bleeds into this one.
		t.reset(now, reqID, bytesRead)
		return 0
	}

	if bytesRead > t.lastSeenBytes {
		staleGap := now.Sub(t.lastAdvanceAt) > nativeSpeedStaleAfter
		t.lastSeenBytes = bytesRead
		t.lastAdvanceAt = now
		if t.stale || staleGap {
			// Bytes are flowing again after a pause or a real >12s stall.
			// Anchoring the arriving burst one tick in the past would report the
			// whole stall gap's bytes as one second of throughput: a fabricated
			// multi-MB/s spike that then takes a full sliding window to decay.
			// Re-baseline the sampler at the current counter instead and return 0
			// for this single recovery tick; the next tick measures real steady
			// throughput.
			t.stale = false
			s := t.ensureSampler()
			s.Reset()
			s.RecordTotal(bytesRead, now)
			t.lastSampleAt = now
			t.displayBps = 0
			return 0
		}
	}

	if now.Sub(t.lastAdvanceAt) > nativeSpeedStaleAfter {
		if !t.stale {
			t.stale = true
			t.ensureSampler().Reset()
			t.lastSampleAt = now
		}
		t.displayBps = 0
		return 0
	}

	if now.Sub(t.lastSampleAt) >= nativeSpeedSampleInterval {
		s := t.ensureSampler()
		s.RecordTotal(bytesRead, now)
		t.lastSampleAt = now
		t.displayBps = s.BytesPerSecond()
	}
	return t.displayBps
}

// reset clears every sample and re-establishes the cumulative-counter baseline.
func (t *nativeSpeedTracker) reset(now time.Time, reqID uint64, bytesRead int64) {
	s := t.ensureSampler()
	s.Reset()
	t.started = true
	t.reqID = reqID
	t.lastSeenBytes = bytesRead
	t.lastSampleAt = now
	t.lastAdvanceAt = now
	t.displayBps = 0
	t.stale = false
	s.RecordTotal(bytesRead, now)
}

const (
	// nativeBitrateSampleInterval is the cadence at which a new raw bitrate
	// estimate is folded into the displayed value. Between ticks the HUD keeps
	// the previous number so the label cannot jitter at the frame rate.
	nativeBitrateSampleInterval = time.Second

	// nativeBitrateEMAAlpha is the smoothing factor of the displayed bitrate:
	// each tick moves 25% of the way to the raw estimate, so two consecutive
	// steady samples land within ~6% of the truth while a single outlier moves
	// the label by at most a quarter of its distance.
	nativeBitrateEMAAlpha = 0.25

	// nativeBitrateSnapFactor is the mismatch ratio (3x either way) that ends
	// smoothing and snaps straight to the raw estimate.
	nativeBitrateSnapFactor = 3

	// nativeBitrateSnapAfter is how long the raw estimate must stay beyond
	// nativeBitrateSnapFactor before the display snaps to it. A channel change
	// or a mid-stream quality switch legitimately moves the bitrate by more
	// than 3x; waiting two seconds keeps a single spike from doing so.
	nativeBitrateSnapAfter = 2 * time.Second
)

// nativeBitrateTracker turns the backend's raw video-bitrate estimate into the
// calm "码率" readout of the Channel Info HUD.
//
// The probe's VideoBitrate seeds the display through Seed, so the HUD shows a
// plausible number before the first live sample arrives. Live samples either
// hold the previous value (rawBps <= 0, e.g. a buffering snapshot), update on a
// one-second cadence through an EMA, or — when the raw estimate stays more than
// 3x above or below the shown value for two seconds — snap straight to it
// (a real bitrate jump, not a spike). A request id change (channel switch or
// engine restart) clears all history.
//
// The zero value is ready to use. It is not safe for concurrent use; it is
// driven from the UI thread.
type nativeBitrateTracker struct {
	started      bool
	reqID        uint64
	displayBps   int64
	seeded       bool
	lastSampleAt time.Time
	// deviationAt / deviationRef track a sustained >3x mismatch. The reference
	// is frozen when the mismatch starts because the EMA is held during the
	// confirmation window; comparing against a moving display would otherwise
	// drag the ratio back under 3x before the snap could fire.
	deviationAt  time.Time
	deviationRef int64
}

// Reset forgets the current request, the seeded estimate and every sample.
func (t *nativeBitrateTracker) Reset() {
	*t = nativeBitrateTracker{}
}

// Seed primes the display from the probe's VideoBitrate estimate. It only
// applies while nothing is displayed yet, so repeated probes cannot overwrite a
// live-smoothed value, and a new request id starts from a clean state.
func (t *nativeBitrateTracker) Seed(reqID uint64, bps int64) {
	if bps <= 0 {
		return
	}
	if !t.started || t.reqID != reqID {
		t.Reset()
		t.started = true
		t.reqID = reqID
	}
	if t.displayBps <= 0 {
		t.displayBps = bps
		t.seeded = true
	}
}

// Sample ingests one raw bitrate estimate and returns the bitrate the HUD
// should show. now is the snapshot poll time; a zero now means time.Now().
// rawBps <= 0 holds the previous display value. The first valid sample after an
// unseeded reset is shown immediately; every later update moves on the
// one-second cadence unless a sustained >3x mismatch snaps the value.
func (t *nativeBitrateTracker) Sample(reqID uint64, rawBps int64, now time.Time) int64 {
	if now.IsZero() {
		now = time.Now()
	}
	if !t.started || reqID != t.reqID {
		t.Reset()
		t.started = true
		t.reqID = reqID
	}
	if rawBps <= 0 {
		return t.displayBps
	}
	if t.seeded {
		// Keep the probe estimate for the rest of this second: the first live
		// sample only starts the cadence clock, so the label does not move the
		// instant playback begins.
		t.seeded = false
		t.lastSampleAt = now
		return t.displayBps
	}
	if t.displayBps <= 0 {
		t.displayBps = rawBps
		t.lastSampleAt = now
		return t.displayBps
	}

	ref := t.displayBps
	if !t.deviationAt.IsZero() {
		ref = t.deviationRef
	}
	if nativeBitrateFarOff(rawBps, ref) {
		if t.deviationAt.IsZero() {
			t.deviationAt = now
			t.deviationRef = t.displayBps
		}
		if now.Sub(t.deviationAt) >= nativeBitrateSnapAfter {
			t.displayBps = rawBps
			t.lastSampleAt = now
			t.deviationAt = time.Time{}
			t.deviationRef = 0
			return t.displayBps
		}
		// Hold the shown value while the jump is confirmed, and keep the
		// cadence clock fresh so the first post-snap EMA waits a full second.
		t.lastSampleAt = now
		return t.displayBps
	}
	t.deviationAt = time.Time{}
	t.deviationRef = 0
	if now.Sub(t.lastSampleAt) >= nativeBitrateSampleInterval {
		t.displayBps = nativeBitrateEMAStep(t.displayBps, rawBps)
		t.lastSampleAt = now
	}
	return t.displayBps
}

// nativeBitrateEMAStep advances the displayed bitrate one EMA tick toward raw.
func nativeBitrateEMAStep(displayBps, rawBps int64) int64 {
	delta := float64(rawBps-displayBps) * nativeBitrateEMAAlpha
	return displayBps + int64(math.Round(delta))
}

// nativeBitrateFarOff reports whether raw is more than nativeBitrateSnapFactor
// times away from ref in either direction. Float comparison avoids overflowing
// the 3x scaling for very large estimates.
func nativeBitrateFarOff(rawBps, refBps int64) bool {
	if rawBps <= 0 || refBps <= 0 {
		return false
	}
	raw, ref := float64(rawBps), float64(refBps)
	return raw > nativeBitrateSnapFactor*ref || raw*nativeBitrateSnapFactor < ref
}

// mergeBackendMetrics folds a live native-backend snapshot into the metrics
// already shown in the Channel Info HUD and Info drawer.
//
// A snapshot taken while the engine is (re)buffering can carry zeros for fields
// that were already probed (resolution, FPS, codecs, HDR kind, bitrate, audio
// layout, track lists). Those cached values are kept until the backend reports
// fresh values again; once it does, the fresh value wins. A snapshot without
// any media telemetry returns existing untouched, so a transient empty poll
// cannot blank the HUD.
//
// The merged value is a new StreamMetrics when the snapshot has telemetry;
// existing is never mutated.
func mergeBackendMetrics(existing *player.StreamMetrics, snap player.BackendSnapshot) *player.StreamMetrics {
	fresh := snap.ToStreamMetrics()
	if fresh == nil {
		return existing
	}
	if existing == nil {
		return fresh
	}

	// Live counters that a buffering snapshot may momentarily report as zero.
	if fresh.BytesRead <= 0 && existing.BytesRead > 0 {
		fresh.BytesRead = existing.BytesRead
	}
	if fresh.BytesPerSec <= 0 && existing.BytesPerSec > 0 {
		fresh.BytesPerSec = existing.BytesPerSec
	}
	if fresh.VideoBitrate <= 0 && existing.VideoBitrate > 0 {
		fresh.VideoBitrate = existing.VideoBitrate
	}
	if fresh.FPS <= 0 && existing.FPS > 0 {
		fresh.FPS = existing.FPS
	}

	// Probed video description.
	if fresh.Width <= 0 && existing.Width > 0 {
		fresh.Width = existing.Width
	}
	if fresh.Height <= 0 && existing.Height > 0 {
		fresh.Height = existing.Height
	}
	if strings.TrimSpace(fresh.VideoCodec) == "" && strings.TrimSpace(existing.VideoCodec) != "" {
		fresh.VideoCodec = existing.VideoCodec
	}
	// DynamicRange follows the same rule: a mid-buffer snapshot may not have
	// classified the colour metadata yet, and blanking the badge would make a
	// probed HDR stream flicker to SDR/unknown.
	if strings.TrimSpace(fresh.DynamicRange) == "" && strings.TrimSpace(existing.DynamicRange) != "" {
		fresh.DynamicRange = existing.DynamicRange
	}

	// Probed audio description.
	if strings.TrimSpace(fresh.AudioCodec) == "" && strings.TrimSpace(existing.AudioCodec) != "" {
		fresh.AudioCodec = existing.AudioCodec
	}
	if strings.TrimSpace(fresh.AudioLayout) == "" && strings.TrimSpace(existing.AudioLayout) != "" {
		fresh.AudioLayout = existing.AudioLayout
	}
	if fresh.AudioChannels <= 0 && existing.AudioChannels > 0 {
		fresh.AudioChannels = existing.AudioChannels
	}
	if fresh.AudioSampleRate <= 0 && existing.AudioSampleRate > 0 {
		fresh.AudioSampleRate = existing.AudioSampleRate
	}

	// Track lists: an empty list means "not probed yet", not "no tracks".
	if len(fresh.AudioTracks) == 0 && len(existing.AudioTracks) > 0 {
		fresh.AudioTracks = existing.AudioTracks
	}
	if len(fresh.SubtitleTracks) == 0 && len(existing.SubtitleTracks) > 0 {
		fresh.SubtitleTracks = existing.SubtitleTracks
	}
	if strings.TrimSpace(fresh.RelayMode) == "" && strings.TrimSpace(existing.RelayMode) != "" {
		fresh.RelayMode = existing.RelayMode
	}

	// HardwareDecode is authoritative once the snapshot describes a decoded
	// picture. While it has no video description yet, keep the previous badge
	// so it does not flicker to 软解 during a buffer.
	if !fresh.HardwareDecode && existing.HardwareDecode &&
		snap.Width <= 0 && snap.Height <= 0 && strings.TrimSpace(snap.VideoCodec) == "" {
		fresh.HardwareDecode = true
	}

	return fresh
}

// formatNativeEngineBadge returns the compact engine/decode tag shown next to
// native playback status ("KSPlayer · 硬解", "AVPlayer · 软解", "libmpv · 硬解").
// Engine tokens are matched case-insensitively; unknown non-empty tokens are
// kept verbatim, and an empty engine yields no badge. Without a translator,
// known engines use the base-language constants without allocating.
func formatNativeEngineBadge(engine string, hwDecode bool, translators ...func(string) string) string {
	name := nativePlayerEngineDisplayName(engine)
	if name == "" {
		return ""
	}
	if len(translators) > 0 && translators[0] != nil {
		tr := translators[0]
		if hwDecode {
			return name + " · " + tr("硬解")
		}
		return name + " · " + tr("软解")
	}
	switch name {
	case "KSPlayer":
		if hwDecode {
			return "KSPlayer · 硬解"
		}
		return "KSPlayer · 软解"
	case "AVPlayer":
		if hwDecode {
			return "AVPlayer · 硬解"
		}
		return "AVPlayer · 软解"
	case "libmpv":
		if hwDecode {
			return "libmpv · 硬解"
		}
		return "libmpv · 软解"
	}
	if hwDecode {
		return name + " · 硬解"
	}
	return name + " · 软解"
}

// formatDroppedFramesBadge renders the dropped-frame counter as a compact tag,
// hiding the badge entirely while no frames have been dropped.
func formatDroppedFramesBadge(dropped int, translators ...func(string) string) string {
	if dropped <= 0 {
		return ""
	}
	if len(translators) > 0 && translators[0] != nil {
		tr := translators[0]
		return tr("丢帧") + " " + strconv.Itoa(dropped)
	}
	return "丢帧 " + strconv.Itoa(dropped)
}

const (
	// nativeLiveStallTimeout is how long a live stream may remain mid-playback
	// without position or byte progress before it is considered stalled.
	nativeLiveStallTimeout = 12 * time.Second

	// nativeLiveStallPositionEpsilon absorbs float jitter in the reported
	// playback position; movement smaller than this is not progress.
	nativeLiveStallPositionEpsilon = 0.05
)

// nativeLiveStallDetector watches live playback progress and flags a true
// mid-playback stall: no forward position movement and no new bytes for longer
// than nativeLiveStallTimeout while the backend reports "playing" or
// "buffering". During continuous buffering, forward position movement is
// required because playlist polls can keep the byte counter advancing.
//
// Channel switches (reqID change), pauses and other non-playing states, byte
// counter resets, and recovery all re-arm the detector cleanly, so a stale
// deadline can never fire after the user paused or switched channels. The zero
// value is ready to use. It is not safe for concurrent use.
type nativeLiveStallDetector struct {
	started             bool
	reqID               uint64
	lastPosition        float64
	positionBeforeReset float64
	lastBytes           int64
	lastProgressAt      time.Time
	bufferingSince      time.Time
	stalled             bool
}

// Observe feeds one playback sample and reports whether a stall was detected.
// It returns true exactly once per stall episode, on the sample that crosses
// the timeout, so a caller can drive one reconnect instead of re-firing on
// every UI frame. Stalled reports whether the episode is still active; call
// Reset after acting on a reported stall to arm a fresh episode.
func (d *nativeLiveStallDetector) Observe(now time.Time, reqID uint64, state string, positionSec float64, bytesRead int64) bool {
	if now.IsZero() {
		now = time.Now()
	}
	if bytesRead < 0 {
		bytesRead = 0
	}

	if !d.started || d.reqID != reqID {
		d.rearm(now, reqID, positionSec, bytesRead)
		positionSec = d.lastPosition
	} else {
		positionSec = nativeLiveSanitizePosition(positionSec, d.lastPosition)
	}

	state = strings.TrimSpace(state)
	if !nativeLiveStatePlaying(state) {
		// Paused, loading, ready, ended, failed, or idle: not a mid-playback
		// stall. Re-arm so the countdown starts fresh when playback resumes.
		d.stalled = false
		d.lastPosition = positionSec
		d.positionBeforeReset = 0
		d.lastBytes = bytesRead
		d.lastProgressAt = now
		d.bufferingSince = time.Time{}
		return false
	}

	// A sample back near the old anchor before the new timeline advances
	// cancels the reset. Alternating between two timestamps cannot show progress.
	if d.positionBeforeReset > 0 && positionSec >= d.positionBeforeReset-nativeLiveStallPositionEpsilon {
		d.lastPosition = d.positionBeforeReset
		d.positionBeforeReset = 0
	}

	// Keep an anchor across sub-epsilon samples so small forward steps can
	// accumulate into progress between HLS segment fetches.
	positionAdvanced := positionSec > d.lastPosition+nativeLiveStallPositionEpsilon
	bytesAdvanced := bytesRead > d.lastBytes
	counterReset := bytesRead < d.lastBytes
	switch {
	case positionAdvanced:
		d.lastPosition = positionSec
		d.positionBeforeReset = 0
	case positionSec < d.lastPosition-nativeLiveStallPositionEpsilon:
		// A backward jump can be a seek or a timestamp wrap. Give the lower
		// timeline an anchor and let subsequent movement confirm progress.
		if d.positionBeforeReset == 0 {
			d.positionBeforeReset = d.lastPosition
		}
		d.lastPosition = positionSec
	}
	d.lastBytes = bytesRead

	buffering := strings.EqualFold(state, "buffering")
	if buffering {
		if d.bufferingSince.IsZero() || positionAdvanced {
			d.bufferingSince = now
		}
	} else {
		d.bufferingSince = time.Time{}
	}
	// Playlist polling can advance the byte counter during a real buffer stall.
	if buffering && now.Sub(d.bufferingSince) > nativeLiveStallTimeout {
		if d.stalled {
			return false
		}
		d.stalled = true
		return true
	}

	// Byte movement only proves liveness while the backend reports playing; a
	// buffering stream needs forward position movement because playlist polls
	// keep bytesRead advancing without delivering any media. d.lastBytes above
	// was still updated, so these buffering bytes cannot masquerade as fresh
	// playing progress once the state leaves buffering.
	progressed := positionAdvanced || (!buffering && (bytesAdvanced || counterReset))
	switch {
	case progressed:
		d.lastProgressAt = now
		d.stalled = false
		return false
	case d.stalled:
		// Same episode: keep the flag set but do not report the edge again.
		return false
	case now.Sub(d.lastProgressAt) > nativeLiveStallTimeout:
		d.stalled = true
		return true
	default:
		return false
	}
}

// ObserveSnapshot is Observe fed directly from a native backend snapshot.
func (d *nativeLiveStallDetector) ObserveSnapshot(now time.Time, reqID uint64, snap player.BackendSnapshot) bool {
	return d.Observe(now, reqID, snap.State, snap.PositionSec, snap.BytesRead)
}

// Stalled reports whether the current stall episode is still active.
func (d *nativeLiveStallDetector) Stalled() bool { return d.stalled }

// Reset forgets all progress and clears any active stall.
func (d *nativeLiveStallDetector) Reset() { *d = nativeLiveStallDetector{} }

// rearm starts a fresh progress window for a new playback request.
func (d *nativeLiveStallDetector) rearm(now time.Time, reqID uint64, positionSec float64, bytesRead int64) {
	if now.IsZero() {
		now = time.Now()
	}
	if bytesRead < 0 {
		bytesRead = 0
	}
	d.started = true
	d.reqID = reqID
	d.lastPosition = nativeLiveSanitizePosition(positionSec, 0)
	d.positionBeforeReset = 0
	d.lastBytes = bytesRead
	d.lastProgressAt = now
	d.bufferingSince = time.Time{}
	d.stalled = false
}

// nativeLiveSanitizePosition substitutes the current anchor for an unusable
// sample. A fresh request starts at zero until it has a valid position.
func nativeLiveSanitizePosition(positionSec, fallback float64) float64 {
	if math.IsNaN(positionSec) || math.IsInf(positionSec, 0) || positionSec < 0 {
		return fallback
	}
	return positionSec
}

// nativeLiveStatePlaying reports whether a backend state is one where a stalled
// live stream is meaningful. Buffering counts because a buffer that makes no
// progress for the whole timeout is stuck, not merely warming up.
func nativeLiveStatePlaying(state string) bool {
	return strings.EqualFold(state, "playing") || strings.EqualFold(state, "buffering")
}
