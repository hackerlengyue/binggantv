package main

// Phase 3 player UI/UX polish primitives: fade curves, live EPG capsule
// progress, gesture OSD state, wheel accumulators, numeric channel zap buffer,
// A-B loop helpers, and the reactive floating picture-adjust card.

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/glass"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"

	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

const (
	playerPolishFrameInterval       = 16 * time.Millisecond
	playerIdleFrameInterval         = 200 * time.Millisecond
	playerControlsFadeDuration      = 180 * time.Millisecond
	playerControlsFadeSkipThreshold = 0.01
)

func polishClamp01(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	return min(1, v)
}

func polishEaseOutCubic(t float32) float32 {
	inv := 1 - float32(polishClamp01(float64(t)))
	return 1 - inv*inv*inv
}

// playerControlsFadeState animates the player HUD and dock between 1 and 0.
type playerControlsFadeState struct {
	lastHidden      bool
	transitionStart time.Time
	fromOpacity     float32
	targetOpacity   float32
	initialized     bool
}

func (s *playerControlsFadeState) Opacity(now time.Time, hidden bool) (opacity float32, animating bool) {
	target := float32(1)
	if hidden {
		target = 0
	}
	if !s.initialized {
		*s = playerControlsFadeState{lastHidden: hidden, transitionStart: now, fromOpacity: target, targetOpacity: target, initialized: true}
		return target, false
	}
	if hidden != s.lastHidden {
		s.fromOpacity, s.lastHidden, s.targetOpacity, s.transitionStart = s.opacityAt(now), hidden, target, now
	}
	opacity = s.opacityAt(now)
	elapsed := now.Sub(s.transitionStart)
	return opacity, elapsed >= 0 && elapsed < playerControlsFadeDuration && s.fromOpacity != s.targetOpacity
}

func (s *playerControlsFadeState) opacityAt(now time.Time) float32 {
	elapsed := now.Sub(s.transitionStart)
	if elapsed <= 0 {
		return s.fromOpacity
	}
	if elapsed >= playerControlsFadeDuration {
		return s.targetOpacity
	}
	return s.fromOpacity + (s.targetOpacity-s.fromOpacity)*polishEaseOutCubic(float32(elapsed)/float32(playerControlsFadeDuration))
}

func playerControlsFadeSkip(opacity float32, hidden bool) bool {
	return hidden && opacity <= playerControlsFadeSkipThreshold
}

func playerBufferingStatusLabel(stateLabel string, bufferingPct float64) string {
	label := strings.TrimSpace(stateLabel)
	if label == "" {
		label = "正在缓冲"
	}
	if bufferingPct > 0 && bufferingPct < 100 && !math.IsNaN(bufferingPct) {
		return fmt.Sprintf("%s %d%%", label, min(99, max(1, int(math.Round(bufferingPct)))))
	}
	return label
}

func polishTr(tr func(string) string) func(string) string {
	if tr != nil {
		return tr
	}
	return func(s string) string { return s }
}

func epgRemainingLabel(remaining time.Duration, tr func(string) string) string {
	tr = polishTr(tr)
	if remaining <= 0 {
		return tr("已结束")
	}
	mins := int(math.Round(remaining.Minutes()))
	if mins < 1 {
		return tr("剩不到 1 分钟")
	}
	if mins < 60 {
		return fmt.Sprintf(tr("剩 %d 分钟"), mins)
	}
	h, m := mins/60, mins%60
	if m == 0 {
		return fmt.Sprintf(tr("剩 %d 小时"), h)
	}
	return fmt.Sprintf(tr("剩 %d 小时 %d 分钟"), h, m)
}

func liveCapsuleEPGProgressLocalized(cur *epg.Programme, now time.Time, tr func(string) string) (title string, progress float64, remainingLabel string, ok bool) {
	if cur == nil {
		return "", 0, "", false
	}
	if title = strings.TrimSpace(cur.Title); title == "" {
		return "", 0, "", false
	}
	if cur.Start.IsZero() || cur.Stop.IsZero() || !cur.Stop.After(cur.Start) {
		return title, 0, "", true
	}
	progress = polishClamp01(float64(now.Sub(cur.Start)) / float64(cur.Stop.Sub(cur.Start)))
	if now.Before(cur.Start) {
		return title, 0, polishTr(tr)("即将播放"), true
	}
	return title, progress, epgRemainingLabel(cur.Stop.Sub(now), tr), true
}

type playerGestureOSDKind int

const (
	playerGestureOSDVolume playerGestureOSDKind = iota
	playerGestureOSDMute
	playerGestureOSDSpeed
	playerGestureOSDAudioDelay
	playerGestureOSDSubtitleOffset
	playerGestureOSDSleepTimer
)

const (
	playerGestureOSDDuration = 1100 * time.Millisecond
	playerGestureOSDFadeIn   = 120 * time.Millisecond
	playerGestureOSDFadeOut  = 200 * time.Millisecond
)

// playerGestureOSD shows transient feedback for wheel, mute, speed, offset, and sleep-timer gestures.
type playerGestureOSD struct {
	kind      playerGestureOSDKind
	label     string
	progress  float64
	startedAt time.Time
}

func (o *playerGestureOSD) Show(kind playerGestureOSDKind, label string, progress float64, now time.Time) {
	if o == nil {
		return
	}
	*o = playerGestureOSD{kind: kind, label: label, progress: polishClamp01(progress), startedAt: now}
}

func (o *playerGestureOSD) ShowVolume(now time.Time, volume float64, muted bool, tr func(string) string) {
	kind, progress := playerGestureOSDVolume, polishClamp01(volume)
	volume = sanitizeFloat64(volume, 0, 0, playerVolumeBoostMax)
	if muted || volume <= 0 {
		kind, progress = playerGestureOSDMute, 0
	}
	o.Show(kind, playerVolumeOSDLabel(tr, volume, muted), progress, now)
}

func (o *playerGestureOSD) ShowMute(now time.Time, muted bool, tr func(string) string) {
	progress := 0.0
	if !muted {
		progress = 1
	}
	o.Show(playerGestureOSDMute, playerMuteOSDLabel(tr, muted), progress, now)
}

func (o *playerGestureOSD) ShowSpeed(now time.Time, rate float64, tr func(string) string) {
	o.Show(playerGestureOSDSpeed, playerSpeedOSDLabel(tr, rate), 0, now)
}

func (o *playerGestureOSD) ShowAudioDelay(now time.Time, delayMs int, lang string) {
	o.Show(playerGestureOSDAudioDelay, playerAudioDelayOSDLabel(lang, delayMs), 0, now)
}

func (o *playerGestureOSD) ShowSubtitleOffset(now time.Time, offsetMs int, tr func(string) string) {
	o.Show(playerGestureOSDSubtitleOffset, playerSubtitleOffsetOSDLabel(tr, offsetMs), 0, now)
}

func (o *playerGestureOSD) ShowSleepTimer(now time.Time, label string) {
	o.Show(playerGestureOSDSleepTimer, label, 0, now)
}

func (o *playerGestureOSD) Active(now time.Time) bool {
	if o == nil || o.startedAt.IsZero() {
		return false
	}
	elapsed := now.Sub(o.startedAt)
	return elapsed >= 0 && elapsed < playerGestureOSDDuration
}

func (o *playerGestureOSD) Opacity(now time.Time) float32 {
	if o == nil || !o.Active(now) {
		return 0
	}
	elapsed := now.Sub(o.startedAt)
	if elapsed < playerGestureOSDFadeIn {
		return polishEaseOutCubic(float32(elapsed) / float32(playerGestureOSDFadeIn))
	}
	if remaining := playerGestureOSDDuration - elapsed; remaining < playerGestureOSDFadeOut {
		return float32(polishClamp01(float64(remaining) / float64(playerGestureOSDFadeOut)))
	}
	return 1
}

func playerVolumeOSDLabel(tr func(string) string, volume float64, muted bool) string {
	tr = polishTr(tr)
	volume = sanitizeFloat64(volume, 0, 0, playerVolumeBoostMax)
	if muted || volume <= 0 {
		return tr("静音")
	}
	return fmt.Sprintf("%s %d%%", tr("音量"), int(math.Round(volume*100)))
}

func playerMuteOSDLabel(tr func(string) string, muted bool) string {
	tr = polishTr(tr)
	if muted {
		return tr("静音")
	}
	return tr("取消静音")
}

func formatPlayerPolishRate(rate float64) string {
	if math.IsNaN(rate) || math.IsInf(rate, 0) {
		return "1.0x"
	}
	if rate == math.Trunc(rate) {
		return fmt.Sprintf("%.1fx", rate)
	}
	return fmt.Sprintf("%gx", rate)
}

func playerSpeedOSDLabel(tr func(string) string, rate float64) string {
	return fmt.Sprintf("%s %s", polishTr(tr)("播放速度"), formatPlayerPolishRate(rate))
}

func playerAudioDelayOSDLabel(lang string, delayMs int) string {
	resolved := i18n.ResolveLanguage(lang)
	value := fmt.Sprintf("%dms", delayMs)
	if delayMs > 0 {
		value = "+" + value
	}
	return i18n.TForLang(resolved, "音画偏移") + " " + i18n.IsolateDisplayLTR(resolved, value)
}

func formatPlayerSubOffsetSeconds(offsetMs int) string {
	if offsetMs == 0 {
		return "0s"
	}
	if offsetMs > 0 {
		return fmt.Sprintf("+%.1fs", float64(offsetMs)/1000.0)
	}
	return fmt.Sprintf("%.1fs", float64(offsetMs)/1000.0)
}

func playerSubtitleOffsetOSDLabel(tr func(string) string, offsetMs int) string {
	tr = polishTr(tr)
	if offsetMs == 0 {
		return tr("字幕偏移已重置")
	}
	return fmt.Sprintf(tr("字幕偏移 %s"), formatPlayerSubOffsetSeconds(offsetMs))
}

const (
	playerWheelVolumeNotchDIPs      = 40
	playerWheelVolumeStep           = 0.05
	playerWheelVolumePercentDIPs    = playerWheelVolumeNotchDIPs / (playerWheelVolumeStep * 100)
	playerWheelVolumeGestureGap     = 350 * time.Millisecond
	playerChannelZapMaxDigits       = 5
	playerChannelZapCommitDelay     = 1500 * time.Millisecond
	playerWheelChannelThresholdDIPs = 40
	playerWheelChannelCooldown      = 220 * time.Millisecond
	playerWheelBoostDetentDIPs      = 80
	playerVolumeBoostMax            = 2.0
)

type playerWheelVolumeAccumulator struct {
	accumDIPs             float64
	lastAt                time.Time
	boostDetentDIPs       float64
	gestureStartedAtUnity bool
}

func (a *playerWheelVolumeAccumulator) Reset() {
	if a != nil {
		*a = playerWheelVolumeAccumulator{}
	}
}

func playerGestureOSDIcon(kind playerGestureOSDKind, progress float64) *ui.SVG {
	switch kind {
	case playerGestureOSDVolume:
		if progress <= 0 {
			return lucide.VolumeX()
		}
		if progress < 0.5 {
			return lucide.Volume1()
		}
		return lucide.Volume2()
	case playerGestureOSDMute:
		if progress <= 0 {
			return lucide.VolumeX()
		}
		return lucide.Volume2()
	case playerGestureOSDSpeed:
		return lucide.Gauge()
	case playerGestureOSDAudioDelay:
		return lucide.AudioLines()
	case playerGestureOSDSubtitleOffset:
		return lucide.Captions()
	case playerGestureOSDSleepTimer:
		return lucide.Moon()
	default:
		return lucide.Volume2()
	}
}

func seekHoverTimestamp(pointerX, barLeft, barWidth float32, duration time.Duration) (pos time.Duration, label string, ratio float32, ok bool) {
	if barWidth <= 0 || duration <= 0 ||
		math.IsNaN(float64(pointerX)) || math.IsNaN(float64(barLeft)) || math.IsNaN(float64(barWidth)) ||
		math.IsInf(float64(pointerX), 0) || math.IsInf(float64(barLeft), 0) || math.IsInf(float64(barWidth), 0) ||
		pointerX < barLeft || pointerX > barLeft+barWidth {
		return 0, "", 0, false
	}
	ratio = float32(polishClamp01(float64((pointerX - barLeft) / barWidth)))
	pos = min(duration, max(0, time.Duration(math.Round(float64(duration)*float64(ratio)))))
	return pos, formatMediaDuration(pos.Round(time.Second)), ratio, true
}

type playerChannelZapBuffer struct {
	digits    string
	updatedAt time.Time
}

func (z *playerChannelZapBuffer) Active() bool { return z != nil && z.digits != "" }

func (z *playerChannelZapBuffer) AppendDigit(d byte, now time.Time) bool {
	if z == nil || d < '0' || d > '9' {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	z.digits += string(d)
	if len(z.digits) > playerChannelZapMaxDigits {
		z.digits = z.digits[len(z.digits)-playerChannelZapMaxDigits:]
	}
	z.updatedAt = now
	return true
}

func (z *playerChannelZapBuffer) Backspace(now time.Time) bool {
	if z == nil || z.digits == "" {
		return false
	}
	z.digits, z.updatedAt = z.digits[:len(z.digits)-1], now
	return z.digits != ""
}

func (z *playerChannelZapBuffer) Reset() {
	if z != nil {
		*z = playerChannelZapBuffer{}
	}
}

func (z *playerChannelZapBuffer) Due(now time.Time) bool {
	return z != nil && z.digits != "" && !now.Before(z.updatedAt.Add(playerChannelZapCommitDelay))
}

func (z *playerChannelZapBuffer) Remaining(now time.Time) time.Duration {
	if z == nil || z.digits == "" {
		return 0
	}
	return max(0, min(playerChannelZapCommitDelay, z.updatedAt.Add(playerChannelZapCommitDelay).Sub(now)))
}

func (z *playerChannelZapBuffer) CountdownRatio(now time.Time) float64 {
	if z == nil || z.digits == "" || playerChannelZapCommitDelay <= 0 {
		return 0
	}
	return polishClamp01(float64(z.Remaining(now)) / float64(playerChannelZapCommitDelay))
}

// parseChannelNumber turns a channel number ("05", " 12 ") into its integer
// value. Leading zeros are insignificant, so "05" matches tvg-chno="5".
func parseChannelNumber(raw string) (int, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	for _, r := range trimmed {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, false
	}
	return n, true
}

// resolveChannelZapIndex resolves typed digits against the playlist. Order:
// exact integer match against tvg-chno, then the 1-based playlist position.
// The returned index is 0-based; ok is false when neither matches.
func resolveChannelZapIndex(playlist []model.Channel, digits string) (idx int, ok bool) {
	num, valid := parseChannelNumber(digits)
	if !valid || len(playlist) == 0 {
		return 0, false
	}
	for i, ch := range playlist {
		if ch == nil {
			continue
		}
		if chno, chnoOK := parseChannelNumber(ch[model.KeyTvgChno]); chnoOK && chno == num {
			return i, true
		}
	}
	if num >= 1 && num <= len(playlist) {
		return num - 1, true
	}
	return 0, false
}

type playerChannelZapTarget struct {
	playlist playerChannelListKey
	digits   string
	idx      int
	name     string
	ok       bool
}

func (ex *playerExtraState) resolveChannelZapTarget(playlist []model.Channel, digits string) (idx int, name string, ok bool) {
	key := ex.playlistCacheKey(playlist)
	target := &ex.channelZapTarget
	if target.playlist != key || target.digits != digits {
		idx, name, ok = resolveChannelZapTarget(playlist, digits)
		*target = playerChannelZapTarget{playlist: key, digits: digits, idx: idx, name: name, ok: ok}
	}
	return target.idx, target.name, target.ok
}

// resolveChannelZapTarget is resolveChannelZapIndex plus the matched channel's
// display name for the OSD preview.
func resolveChannelZapTarget(playlist []model.Channel, digits string) (idx int, name string, ok bool) {
	idx, ok = resolveChannelZapIndex(playlist, digits)
	if !ok {
		return 0, "", false
	}
	return idx, playlist[idx].Name(), true
}

// playerWheelChannelAccumulator turns wheel travel into channel steps with a
// fixed threshold and a cooldown, so inertial scrolling cannot skip channels.
type playerWheelChannelAccumulator struct {
	accumDIPs  float64
	lastAt     time.Time
	lastStepAt time.Time
}

// Reset discards any buffered travel.
func (a *playerWheelChannelAccumulator) Reset() {
	if a == nil {
		return
	}
	*a = playerWheelChannelAccumulator{}
}

// Apply folds one wheel event into the accumulator. It returns -1 for the
// previous channel, +1 for the next channel and 0 when no step is due.
func (a *playerWheelChannelAccumulator) Apply(now time.Time, deltaY float32) int {
	if a == nil || deltaY == 0 || math.IsNaN(float64(deltaY)) || math.IsInf(float64(deltaY), 0) {
		return 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	if !a.lastAt.IsZero() && now.Sub(a.lastAt) > playerWheelVolumeGestureGap {
		a.accumDIPs = 0
	}
	if a.accumDIPs != 0 && (a.accumDIPs > 0) != (deltaY > 0) {
		a.accumDIPs = 0
	}
	a.lastAt = now
	a.accumDIPs += float64(deltaY)
	if math.Abs(a.accumDIPs) < playerWheelChannelThresholdDIPs {
		return 0
	}
	if !a.lastStepAt.IsZero() && now.Sub(a.lastStepAt) < playerWheelChannelCooldown {
		// Cooldown: hold the travel, but never let inertia bank more than one
		// further step.
		a.accumDIPs = math.Max(-playerWheelChannelThresholdDIPs, math.Min(playerWheelChannelThresholdDIPs, a.accumDIPs))
		return 0
	}
	dir := 1
	if a.accumDIPs < 0 {
		dir = -1
	}
	a.accumDIPs -= float64(dir) * playerWheelChannelThresholdDIPs
	a.lastStepAt = now
	return dir
}

// ApplyBoosted folds a wheel event into the volume accumulator with a boost
// ceiling. It behaves like Apply but keeps a soft detent at 100%: a continuous
// gesture that reaches 1.0 must travel playerWheelBoostDetentDIPs further
// before it may enter the 100%-200% range. A fresh gesture (a gap longer than
// playerWheelVolumeGestureGap) may cross immediately, which keeps an explicit
// second scroll from feeling stuck.
func (a *playerWheelVolumeAccumulator) ApplyBoosted(now time.Time, currentVol float64, muted bool, deltaY float32, maxVol float64) (newVol float64, newMuted bool, changed bool) {
	maxVol = sanitizeFloat64(maxVol, 1, 1, playerVolumeBoostMax)
	currentVol = sanitizeFloat64(currentVol, 0, 0, maxVol)
	newVol = currentVol
	newMuted = muted
	if a == nil || deltaY == 0 || math.IsNaN(float64(deltaY)) || math.IsInf(float64(deltaY), 0) {
		return newVol, newMuted, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	// Whether this event starts a new gesture. The detent is per gesture, so a
	// deliberate second scroll can reach the boost range without extra travel.
	freshGesture := a.lastAt.IsZero() || now.Sub(a.lastAt) > playerWheelVolumeGestureGap
	if freshGesture {
		a.accumDIPs = 0
		a.boostDetentDIPs = 0
		a.gestureStartedAtUnity = newVol >= 1.0-1e-9
	}
	if deltaY > 0 {
		a.gestureStartedAtUnity = false
	}
	if a.accumDIPs != 0 && (a.accumDIPs > 0) != (deltaY > 0) {
		a.accumDIPs = 0
	}
	a.lastAt = now
	a.accumDIPs = math.Max(-1e6, math.Min(1e6, a.accumDIPs+float64(deltaY)))

	steps := math.Trunc(-a.accumDIPs / playerWheelVolumePercentDIPs)
	if steps == 0 {
		return newVol, newMuted, false
	}
	a.accumDIPs += steps * playerWheelVolumePercentDIPs

	if steps < 0 {
		newVol = math.Round(math.Max(0, math.Min(maxVol, newVol+steps*0.01))*100) / 100
		a.boostDetentDIPs = 0
	} else {
		for range int(math.Min(steps, 250)) {
			if newVol >= maxVol-1e-9 {
				break
			}
			next := math.Round((newVol+0.01)*100) / 100
			if next > 1.0+1e-9 && newVol <= 1.0+1e-9 {
				// Crossing 100% from the top of the normal range is the detent.
				// Once the level is already in the boost range, further steps
				// apply freely up to the ceiling.
				if !a.gestureStartedAtUnity && a.boostDetentDIPs < playerWheelBoostDetentDIPs {
					a.boostDetentDIPs += playerWheelVolumePercentDIPs
					continue
				}
				a.boostDetentDIPs = 0
				a.gestureStartedAtUnity = false
			}
			newVol = math.Min(maxVol, next)
		}
	}
	if newMuted && steps > 0 && newVol > 0 {
		newMuted = false
	}
	if math.Abs(newVol-currentVol) <= 1e-9 && newMuted == muted {
		return newVol, newMuted, false
	}
	return newVol, newMuted, true
}

// playerWheelChannelDirection maps one accumulator step to switchPlayerChannel's
// delta: wheel up (negative DY) goes to the previous channel, wheel down to the
// next one. switchPlayerChannel applies the user's reversal preference itself.
func playerWheelChannelDirection(step int) int {
	switch {
	case step < 0:
		return -1
	case step > 0:
		return 1
	default:
		return 0
	}
}

// playerLoopMode normalizes the persisted loop mode ("off"/"single"/"list").
func playerLoopMode(mode string) string {
	switch strings.TrimSpace(mode) {
	case "single", "list":
		return strings.TrimSpace(mode)
	default:
		return "off"
	}
}

// playerLoopFileEnabled reports whether the engine should loop the current
// file: only single-item mode on finite, non-catch-up media. Live streams and
// catch-up queues keep their own end-of-stream handling.
func playerLoopFileEnabled(mode string, finite, lookback bool) bool {
	return playerLoopMode(mode) == "single" && finite && !lookback
}

// playerABLoopArmed reports whether (a, b) describes a usable range.
func playerABLoopArmed(aSec, bSec float64) bool {
	const maxSeconds = float64(math.MaxInt64 / int64(time.Second))
	return aSec >= 0 && bSec > aSec && bSec <= maxSeconds
}

// playerABLoopRange formats an armed A-B range as "01:12 – 01:45". The caller
// supplies the localized separator dash through tr when needed; the default
// en dash is language-neutral.
func playerABLoopRange(aSec, bSec float64) string {
	if !playerABLoopArmed(aSec, bSec) {
		return ""
	}
	toDuration := func(sec float64) time.Duration {
		return time.Duration(math.Round(sec * float64(time.Second)))
	}
	return formatMediaDuration(toDuration(aSec)) + " – " + formatMediaDuration(toDuration(bSec))
}

// clampPlayerVolume normalizes the persisted playback volume. Without the
// volume-boost preference the value is clamped to 100%; with it, to 200%.
func clampPlayerVolume(v float64, allowBoost bool) float64 {
	maxVol := 1.0
	if allowBoost {
		maxVol = playerVolumeBoostMax
	}
	return sanitizeFloat64(v, defaultPlaybackVolume, 0, maxVol)
}

// dlnaVolumePercent maps the player's linear volume to UPnP's strictly
// 0..100 rendering volume, regardless of the local boost setting.
func dlnaVolumePercent(v float64) int {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return min(100, int(math.Round(math.Min(1, v)*100)))
}

// neutralPlayerVideoTransform is the identity transform a fresh session uses.
func neutralPlayerVideoTransform() player.VideoTransform {
	return player.NormalizeVideoTransform(player.VideoTransform{})
}

// playerZoomPresets are the gear menu's fixed zoom choices.
var playerZoomPresets = []float64{0.5, 0.75, 1.0, 1.25, 1.5, 2.0}

// keyboardVolumeStep applies one "=" press. It never crosses 100% on the same
// press that reaches it: the first press lands on full volume, and the next
// discrete press enters the 100%-200% boost range.
func keyboardVolumeStep(current, ceiling float64, unityStop bool) (next float64, nextUnityStop bool) {
	ceiling = sanitizeFloat64(ceiling, 1, 1, playerVolumeBoostMax)
	current = sanitizeFloat64(current, 0, 0, ceiling)
	next = math.Min(ceiling, current+0.05)
	switch {
	case next > 1 && current < 1-1e-9 && ceiling > 1:
		return 1, true
	case current >= 1-1e-9 && current <= 1+1e-9 && next > 1 && ceiling > 1:
		if !unityStop {
			return 1, true
		}
		return next, false
	default:
		return next, false
	}
}

func (a *app) setPlayerVideoAdjustOpen(open bool) {
	ex := a.playerExtra()
	if open {
		// The picture-adjust card is a transient surface like any menu: open
		// it through the controller so an open volume card or menu closes in
		// the same action, and leave Save/Cancel editing modes alone.
		if ex.surfaceCtl.Active().isSaveCancelMode() {
			return
		}
		ex.videoAdjustOpen = true
		ex.surfaceCtl.Open(playerSurfaceVideoAdjust)
		a.player.volumePopoverOpen = false
		a.player.drawerOpen = false
		return
	}
	ex.videoAdjustOpen = false
	if ex.surfaceCtl.IsOpen(playerSurfaceVideoAdjust) {
		ex.surfaceCtl.Close()
	}
}

func (a *app) renderPlayerVideoAdjustCardReactive(dockInset func() float32, barH float32, tr func(string) string) {
	c := ui.Current()
	winSize := c.Size().Peek()
	cardW := func() float32 { return min(292, c.Size().Get().Width-dockInset()-12) }
	shieldPlayerChrome(ui.Box().Key("pw-video-adjust")).Style(s.Position(s.Absolute), s.Bottom(54), s.Right(dockInset), s.Width(cardW)).
		KeepFocus().Children(func() {
		ui.Box().Style(s.Radius(18), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 20}).Children(func() {
			layout.ScrollArea(layout.ScrollAreaProps{}, func() {
				ui.Column().Style(s.Padding(12, 14), s.Radius(18), s.Gap(8), s.Background(s.RGBA(18, 22, 28, 0.86)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.16))).
					Children(func() {
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
							ui.Text(tr("画面与色彩调节")).Style(s.FontSize(12.5), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.Grow(1), s.SingleLine(true))
							playerPolishGlassIcon("pw-adjust-close", lucide.X(), tr("关闭"), false).OnClick(func() {
								a.setPlayerVideoAdjustOpen(false)
								a.notePlayerInteraction()
								a.publishUI(changePlayerChrome)
							})
						})
						transform := player.NormalizeVideoTransform(a.player.videoTransform)
						zoom, rotSig, flipHSig, flipVSig := ui.NewSignal(transform.Zoom), ui.NewSignal(transform.RotateDeg != 0), ui.NewSignal(transform.FlipH), ui.NewSignal(transform.FlipV)
						sliderRow := func(key string, sig *ui.Signal[float64], lo, hi float64, label string, readout func() string, onChange func()) {
							_, pressed := playerGlassSlider(playerGlassSliderConfig{key: key, value: sig, lo: lo, hi: hi, label: label, compact: true, onChange: onChange})
							ui.Watch(func() bool { return pressed.Get() }, func(down, _ bool) {
								a.playerExtra().surfaceCtl.SetSliderCapture(down)
							})
							ui.OnCleanup(func() { a.playerExtra().surfaceCtl.SetSliderCapture(false) })
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
								ui.Text(label).Style(s.FontSize(10.5), s.TextColor(s.RGBA(255, 255, 255, 0.62)), s.NoShrink(true))
								ui.Text(readout).Style(s.FontSize(10.5), s.Font("monospace"), s.TextColor(s.RGBA(255, 255, 255, 0.78)), s.Grow(1), s.TextAlign(s.End), s.SingleLine(true))
							})
						}
						sliderRow("pw-adjust-zoom", zoom, 0.5, 3.0, tr("缩放"),
							func() string { return fmt.Sprintf("%d%%", int(math.Round(zoom.Get()*100))) },
							func() {
								next := player.NormalizeVideoTransform(a.player.videoTransform)
								next.Zoom = min(3.0, max(0.5, zoom.Peek()))
								a.applyPlayerVideoTransform(next)
							})
						applyColorSlider := func(key, label string, get func() int, set func(*player.VideoColor, int)) *ui.Signal[float64] {
							sig := ui.NewSignal(float64(get()))
							sliderRow(key, sig, -100, 100, tr(label),
								func() string {
									return i18n.IsolateDisplayLTR(i18n.ResolveLanguage(a.settings.language), fmt.Sprintf("%+d", int(math.Round(sig.Get()))))
								},
								func() {
									color := player.ClampVideoColor(a.player.videoColor)
									set(&color, max(-100, min(100, int(math.Round(sig.Peek())))))
									a.applyPlayerVideoColor(color)
								})
							return sig
						}
						brightSig := applyColorSlider("pw-adjust-brightness", "亮度",
							func() int { return a.player.videoColor.Brightness },
							func(c *player.VideoColor, v int) { c.Brightness = v })
						contrastSig := applyColorSlider("pw-adjust-contrast", "对比度",
							func() int { return a.player.videoColor.Contrast },
							func(c *player.VideoColor, v int) { c.Contrast = v })
						satSig := applyColorSlider("pw-adjust-saturation", "饱和度",
							func() int { return a.player.videoColor.Saturation },
							func(c *player.VideoColor, v int) { c.Saturation = v })
						syncFromModel := func() {
							t := player.NormalizeVideoTransform(a.player.videoTransform)
							setSigIfChanged(zoom, t.Zoom)
							setSigIfChanged(rotSig, t.RotateDeg != 0)
							setSigIfChanged(flipHSig, t.FlipH)
							setSigIfChanged(flipVSig, t.FlipV)
							color := player.ClampVideoColor(a.player.videoColor)
							setSigIfChanged(brightSig, float64(color.Brightness))
							setSigIfChanged(contrastSig, float64(color.Contrast))
							setSigIfChanged(satSig, float64(color.Saturation))
						}
						a.watchChanges(changePlayerChrome|changeSettings, syncFromModel)
						ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(6)).Children(func() {
							for _, toggle := range [...]struct {
								label  string
								sig    *ui.Signal[bool]
								mutate func(*player.VideoTransform) bool
							}{
								{"旋转 90°", rotSig, func(t *player.VideoTransform) bool { t.RotateDeg = (t.RotateDeg + 90) % 360; return t.RotateDeg != 0 }},
								{"水平翻转", flipHSig, func(t *player.VideoTransform) bool { t.FlipH = !t.FlipH; return t.FlipH }},
								{"垂直翻转", flipVSig, func(t *player.VideoTransform) bool { t.FlipV = !t.FlipV; return t.FlipV }},
							} {
								playerCinemaTogglePill(tr(toggle.label), func() bool { return toggle.sig.Get() }, func() {
									next := player.NormalizeVideoTransform(a.player.videoTransform)
									active := toggle.mutate(&next)
									a.applyPlayerVideoTransform(next)
									toggle.sig.Set(active)
								})
							}
						})
						playerCinemaActionPill(tr("重置全部"), false, func() {
							a.resetPlayerPictureAdjustments()
							syncFromModel()
						})
					})
			}).Key("pw-video-adjust-scroll").Style(s.Width(s.Fill)).Style(s.MaxHeight(max(120, winSize.Height-barH-84)))
		})
	})
}

func playerPolishGlassIcon(key string, svg *ui.SVG, label string, active bool) ui.Element {
	b := ui.ButtonBase()
	if key != "" {
		b.Key(key)
	}
	b.Style(
		s.Width(24), s.Height(24), s.Radius(12), s.Align(s.Center), s.Justify(s.Center),
		s.Cursor(s.CursorPointer), s.Hover(s.Background(s.RGBA(255, 255, 255, 0.14))),
	)
	if active {
		b.Style(s.Background(aptvCoral.Alpha(0.22)))
	}
	b.Label(label).Tooltip(label).Children(func() {
		ui.Icon(svg).Style(s.FontSize(13), s.TextColor(s.Hex("#FFFFFF")))
	})
	return b
}

// playerGlassSliderConfig configures the unified custom-painted cinema slider
// shared by the bottom dock (seek/volume) and the floating picture-adjust card.
type playerGlassSliderConfig struct {
	key      string
	value    *ui.Signal[float64]
	lo, hi   float64
	label    string
	tooltip  string
	marks    *ui.Signal[aptvSliderMarks]
	compact  bool
	onChange func()
}

func playerGlassSlider(cfg playerGlassSliderConfig) (ui.Element, *ui.Signal[bool]) {
	const trackPad = float32(4)
	height, trackH, trackAlpha, thumbW, thumbH, hoverDW := float32(24), float32(4), float32(0.28), float32(16), float32(12), float32(2)
	if cfg.compact {
		height, trackH, trackAlpha, thumbW, thumbH, hoverDW = 20, 3, 0.26, 12, 10, 1.5
	}
	hot, pressed := ui.NewSignal(false), ui.NewSignal(false)
	sl := ui.SliderBase(cfg.value, cfg.lo, cfg.hi)
	if cfg.key != "" {
		sl.Key(cfg.key)
	}
	if cfg.compact {
		sl.Style(s.Height(height), s.Width(s.Fill), s.Cursor(s.CursorPointer))
	} else {
		sl.Style(s.Height(height), s.Padding(0, trackPad, 0, trackPad), s.Width(s.Fill), s.Cursor(s.CursorPointer))
	}
	// Sliders always run low-to-high left-to-right, even in an RTL window.
	sl.Direction(ui.LeftToRight).Label(cfg.label)
	if cfg.tooltip != "" {
		sl.Tooltip(cfg.tooltip)
	}
	sl.OnHover(hot.Set)
	sl.OnPress(pressed.Set)
	sl.Draw(func(pt *ui.Painter, r ui.Rect) {
		frac := float32(0)
		if cfg.hi > cfg.lo {
			frac = float32(polishClamp01((cfg.value.Peek() - cfg.lo) / (cfg.hi - cfg.lo)))
		}
		var ms aptvSliderMarks
		if cfg.marks != nil {
			ms = cfg.marks.Peek()
		}
		x0, w, cy := r.X+trackPad, max(float32(0), r.W-2*trackPad), r.Y+r.H/2
		x, halfH := x0+w*frac, trackH/2
		pt.Fill(ui.Rect{X: x0, Y: cy - halfH, W: w, H: trackH}, s.RGBA(255, 255, 255, trackAlpha), halfH)
		if fillW := x - x0; fillW > 0 {
			unity := float32(ms.Unity)
			if unity > 0 && unity < 1 && frac > unity {
				pt.Fill(ui.Rect{X: x0, Y: cy - halfH, W: w * unity, H: trackH}, aptvCoral, halfH)
				pt.Fill(ui.Rect{X: x0 + w*unity, Y: cy - halfH, W: fillW - w*unity, H: trackH}, aptvBoostAmber, halfH)
			} else {
				pt.Fill(ui.Rect{X: x0, Y: cy - halfH, W: fillW, H: trackH}, aptvCoral, halfH)
			}
		}
		if unity := float32(ms.Unity); unity > 0 && unity < 1 {
			pt.Fill(ui.Rect{X: x0 + w*unity - 0.75, Y: cy - 6, W: 1.5, H: 12}, s.RGBA(255, 255, 255, 0.72), 0.75)
		}
		if ms.ABDuration > 0 && ms.ABEnd > ms.ABStart {
			aFrac := float32(polishClamp01(ms.ABStart / ms.ABDuration))
			bFrac := float32(polishClamp01(ms.ABEnd / ms.ABDuration))
			if bFrac > aFrac {
				pt.Fill(ui.Rect{X: x0 + w*aFrac, Y: cy - 3, W: w * (bFrac - aFrac), H: 6}, aptvBoostAmber.Alpha(0.28), 3)
			}
			for _, f := range [...]float32{aFrac, bFrac} {
				pt.Fill(ui.Rect{X: x0 + w*f - 1, Y: cy - 6, W: 2, H: 12}, aptvBoostAmber, 1)
			}
		}
		tw, th := thumbW, thumbH
		if hot.Peek() || pressed.Peek() {
			tw += hoverDW
			th++
		}
		tx := max(r.X, min(r.X+r.W-tw, x-tw/2))
		pt.Fill(ui.Rect{X: tx, Y: cy - th/2, W: tw, H: th}, s.Hex("#FFFFFF"), th/2)
	})
	ui.Effect(func() {
		cfg.value.Get()
		hot.Get()
		pressed.Get()
		if cfg.marks != nil {
			cfg.marks.Get()
		}
		sl.Repaint()
	})
	if cfg.onChange != nil {
		sl.OnChange(cfg.onChange)
	}
	return sl, pressed
}
