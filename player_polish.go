package main

// Phase 3 player UI/UX polish primitives.
//
// Everything in this file is self-contained and intentionally free of player
// state so Wave 2 can wire it into player_window.go with a minimal diff:
//
//   - playerControlsFadeState animates the HUD / floating dock in and out with
//     a 180 ms cubic ease-out instead of the current hard show/hide.
//   - renderPlayerBufferingCapsule replaces the bare "正在缓冲..." badge with a
//     Liquid Glass capsule that keeps the channel name, live progress and the
//     active engine visible across channel switches.
//   - liveCapsuleEPGProgress feeds the bottom pw-center-pill with the current
//     programme title, a clamped progress ratio and a compact remaining label.
//   - playerGestureOSD is a centered-top gesture OSD for wheel volume, mute,
//     speed and audio-delay adjustments; it fades itself out after 1.1 s.
//   - seekHoverTimestamp / renderSeekHoverTooltip provide the hover preview
//     timestamp for VOD and catch-up seekbars.
//
// The rendering helpers match the APTV macOS player styling already used in
// player_window.go: glass.Blur materials, the 18/22/28 charcoal tint, a 14%
// white hairline border, white 12.5 pt labels and the coral accent.

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/glass"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

// playerPolishFrameInterval is the repaint cadence requested while a fade is
// in flight: 16 ms keeps both the controls fade and the gesture OSD at 60 fps
// without polling when they are idle.
const playerPolishFrameInterval = 16 * time.Millisecond

// playerIdleFrameInterval is the relaxed frame-clock cadence used when playback
// is steady and nothing on screen animates: watchdogs, the guide clock and the
// sleep timer stay responsive without a 16 ms timer spinning on a paused player.
const playerIdleFrameInterval = 200 * time.Millisecond

// playerControlsFadeDuration is the HUD / dock fade duration. It is short
// enough to feel instant but long enough to read as motion rather than a cut.
const playerControlsFadeDuration = 180 * time.Millisecond

// playerControlsFadeSkipThreshold is the opacity below which hidden controls
// are not worth painting at all.
const playerControlsFadeSkipThreshold = 0.01

// polishClamp01 clamps v into [0, 1]; NaN maps to 0 so a stray sensor value can
// never produce a NaN layout size.
func polishClamp01(v float64) float64 {
	switch {
	case math.IsNaN(v), v < 0:
		return 0
	case v > 1:
		return 1
	default:
		return v
	}
}

// polishEaseOutCubic is the 1 - (1 - t)^3 easing curve shared by the fades.
func polishEaseOutCubic(t float32) float32 {
	t = float32(polishClamp01(float64(t)))
	inv := 1 - t
	return 1 - inv*inv*inv
}

// playerControlsFadeState animates the player HUD and the floating bottom dock
// between fully visible (1) and fully hidden (0).
//
// Embed it in playerExtraState and call Opacity once per frame with the frame's
// timestamp and the chrome state's visibility target:
//
//	opacity, animating := ex.controlsFade.Opacity(c.Now(), hideControls)
//	if animating {
//	    c.After(playerPolishFrameInterval)
//	}
//	if !playerControlsFadeSkip(opacity, hideControls) {
//	    // paint the HUD / dock with .Opacity(opacity)
//	}
type playerControlsFadeState struct {
	lastHidden      bool
	transitionStart time.Time
	fromOpacity     float32
	targetOpacity   float32
	initialized     bool
}

// Opacity returns the current opacity in [0, 1] and whether a transition is
// still running. The first call initializes the state at the requested
// visibility without animating, so a freshly opened player does not flash.
//
// An interrupted transition starts again from the opacity that is on screen,
// which keeps the motion continuous when the pointer re-enters the dock
// halfway through a hide.
func (s *playerControlsFadeState) Opacity(now time.Time, hidden bool) (opacity float32, animating bool) {
	target := float32(1)
	if hidden {
		target = 0
	}
	if !s.initialized {
		s.initialized = true
		s.lastHidden = hidden
		s.fromOpacity = target
		s.targetOpacity = target
		s.transitionStart = now
		return target, false
	}
	if hidden != s.lastHidden {
		s.fromOpacity = s.opacityAt(now)
		s.lastHidden = hidden
		s.targetOpacity = target
		s.transitionStart = now
	}
	opacity = s.opacityAt(now)
	elapsed := now.Sub(s.transitionStart)
	animating = elapsed >= 0 && elapsed < playerControlsFadeDuration && s.fromOpacity != s.targetOpacity
	return opacity, animating
}

// opacityAt interpolates the current transition at now.
func (s *playerControlsFadeState) opacityAt(now time.Time) float32 {
	elapsed := now.Sub(s.transitionStart)
	switch {
	case elapsed <= 0:
		return s.fromOpacity
	case elapsed >= playerControlsFadeDuration:
		return s.targetOpacity
	}
	t := float32(elapsed) / float32(playerControlsFadeDuration)
	return s.fromOpacity + (s.targetOpacity-s.fromOpacity)*polishEaseOutCubic(t)
}

// playerControlsFadeSkip reports whether the caller may skip painting the
// interactive controls entirely: they are hidden and effectively transparent.
func playerControlsFadeSkip(opacity float32, hidden bool) bool {
	return hidden && opacity <= playerControlsFadeSkipThreshold
}

// playerEngineDisplayTag turns internal engine ids into the short badge shown
// in the buffering capsule ("KSPlayer", "AVPlayer", "libmpv"). Unknown values
// pass through trimmed so a future backend still gets a readable badge.
func playerEngineDisplayTag(engine string) string {
	tag := strings.TrimSpace(engine)
	switch strings.ToLower(tag) {
	case "ksplayer":
		return "KSPlayer"
	case "avplayer":
		return "AVPlayer"
	case "mpv", "libmpv":
		return "libmpv"
	default:
		return tag
	}
}

// playerBufferingStatusLabel composes the concise status line of the buffering
// capsule. A percentage in (0, 100) is appended to the translated state word,
// so an English locale can pass tr("正在缓冲") and still read naturally.
func playerBufferingStatusLabel(stateLabel string, bufferingPct float64) string {
	label := strings.TrimSpace(stateLabel)
	if label == "" {
		label = "正在缓冲"
	}
	if bufferingPct > 0 && bufferingPct < 100 && !math.IsNaN(bufferingPct) {
		pct := int(math.Round(bufferingPct))
		pct = min(99, max(1, pct))
		return fmt.Sprintf("%s %d%%", label, pct)
	}
	return label
}

// renderPlayerBufferingCapsule paints the top-left Liquid Glass capsule shown
// while a channel is loading, decoding its first frame or filling its buffer.
// Unlike a full-screen black splash it keeps the previous/next channel context
// (name), the progress and the active engine legible, so zapping between
// channels feels immediate instead of interrupted.
//
// bufferingPct is 0..100; 0 means "unknown" and only stateLabel is shown.
// engineTag may be empty; playerEngineDisplayTag turns backend ids into labels.
func renderPlayerBufferingCapsule(topOffset float32, channelName string, stateLabel string, bufferingPct float64, engineTag string) {
	status := playerBufferingStatusLabel(stateLabel, bufferingPct)
	channelName = strings.TrimSpace(channelName)
	engineTag = strings.TrimSpace(engineTag)

	ui.Box().Key("pw-buffering-capsule").Style(s.Position(s.Absolute), s.Top(topOffset), s.Left(14), s.Radius(14), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 14}).PassThrough(true).Children(func() {
		ui.Row().Style(s.Padding(6, 12), s.Radius(14), s.Background(s.RGBA(18, 22, 28, 0.78)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.14)), s.Align(s.Center), s.Gap(8)).Role(ui.RoleStatus).Children(func() {
			feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(s.AlignSelf(s.Center))
			// Cap the text column at 240 DIPs: at a 640 px window the capsule
			// otherwise runs under the right-hand Channel Info HUD
			// (hudLeft ≈ 331 px). The 6/12 padding and the spinner keep the
			// whole capsule comfortably left of it.
			ui.Column().Style(s.Gap(3), s.MaxWidth(240)).Children(func() {
				if channelName != "" {
					ui.Text(channelName).Style(s.FontSize(11), s.FontWeight(500), s.TextColor(s.RGBA(255, 255, 255, 0.65)), s.SingleLine(true))
				}
				ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
					ui.Text(status).Style(s.FontSize(12), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true), s.Shrink(1), s.MinWidth(0))
					if engineTag != "" {
						ui.Row().Style(s.Padding(1, 6), s.Radius(6), s.NoShrink(true), s.Background(s.RGBA(255, 255, 255, 0.10)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.10))).Children(func() {
							ui.Text(engineTag).Style(s.FontSize(9.5), s.FontWeight(700), s.TextColor(s.RGBA(255, 255, 255, 0.72)), s.SingleLine(true))
						})
					}
				})
				if bufferingPct > 0 && bufferingPct < 100 {
					renderPlayerPolishMeter(132, 3, bufferingPct/100, aptvCoral)
				}
			})
		})
	})
}

// renderPlayerPolishMeter draws a small rounded progress track with a coral
// fill. It is shared by the buffering capsule and the volume OSD so both stay
// visually identical to the player's sliders.
func renderPlayerPolishMeter(width, height float32, ratio float64, fill s.Color) {
	width = max(width, 1)
	height = max(height, 1)
	ui.Box().Style(s.Width(width), s.Height(height), s.NoShrink(true)).Draw(func(pt *ui.Painter, r ui.Rect) {
		radius := r.H / 2
		pt.Fill(r, s.RGBA(255, 255, 255, 0.18), radius)
		frac := float32(polishClamp01(ratio))
		if frac <= 0 {
			return
		}
		// Keep at least a dot so tiny progress is still visible.
		w := min(r.W, max(r.H, r.W*frac))
		pt.Fill(ui.Rect{X: r.X, Y: r.Y, W: w, H: r.H}, fill, radius)
	})
}

// renderPlayerPolishMeterFlex draws the same coral progress track as
// renderPlayerPolishMeter, but as a flexible segment the caller can place in a
// constrained row: it may shrink to 24 DIPs and grow to 96, so the 640 px EPG
// capsule never pushes its prev/next buttons off screen.
//
// The returned handle is only valid for the current build pass, like every
// ui.Element handle.
func renderPlayerPolishMeterFlex(progress float64) *ui.Element {
	el := ui.Box().Style(s.MinWidth(24), s.MaxWidth(96), s.Height(3), s.Grow(1), s.Shrink(1))
	el.Draw(func(pt *ui.Painter, r ui.Rect) {
		radius := r.H / 2
		pt.Fill(r, s.RGBA(255, 255, 255, 0.18), radius)
		frac := float32(polishClamp01(progress))
		if frac <= 0 {
			return
		}
		// Keep at least a dot so tiny progress is still visible.
		w := min(r.W, max(r.H, r.W*frac))
		pt.Fill(ui.Rect{X: r.X, Y: r.Y, W: w, H: r.H}, aptvCoral, radius)
	})
	return &el
}

// epgRemainingLabel formats how much of the current programme is left in the
// compact form the center pill can afford: "剩 28 分钟", "剩 1 小时 5 分钟".
func epgRemainingLabel(remaining time.Duration, tr func(string) string) string {
	if tr == nil {
		tr = func(s string) string { return s }
	}
	if remaining <= 0 {
		return tr("已结束")
	}
	mins := int(math.Round(remaining.Minutes()))
	switch {
	case mins < 1:
		return tr("剩不到 1 分钟")
	case mins < 60:
		return fmt.Sprintf(tr("剩 %d 分钟"), mins)
	}
	h, m := mins/60, mins%60
	if m == 0 {
		return fmt.Sprintf(tr("剩 %d 小时"), h)
	}
	return fmt.Sprintf(tr("剩 %d 小时 %d 分钟"), h, m)
}

// formatEPGClockRange renders an EPG slot as "12:00-13:00".
func formatEPGClockRange(start, stop time.Time) string {
	if start.IsZero() || stop.IsZero() || !stop.After(start) {
		return ""
	}
	return start.Format("15:04") + "-" + stop.Format("15:04")
}

// liveCapsuleEPGProgress computes what pw-center-pill needs to show the live
// programme inside the bottom capsule: the title, a clamped progress ratio and
// a compact remaining-time label.
//
// ok is false when there is nothing useful to display (nil programme or an
// empty title). A programme without a usable start/stop window still returns
// ok with its title so the pill can show the title alone.
func liveCapsuleEPGProgress(cur *epg.Programme, now time.Time) (title string, progress float64, remainingLabel string, ok bool) {
	return liveCapsuleEPGProgressLocalized(cur, now, nil)
}

// liveCapsuleEPGProgressLocalized is liveCapsuleEPGProgress with a translator
// for the remaining-time labels; Wave 2 passes a.settings language's tr.
func liveCapsuleEPGProgressLocalized(cur *epg.Programme, now time.Time, tr func(string) string) (title string, progress float64, remainingLabel string, ok bool) {
	if cur == nil {
		return "", 0, "", false
	}
	title = strings.TrimSpace(cur.Title)
	if title == "" {
		return "", 0, "", false
	}
	if cur.Start.IsZero() || cur.Stop.IsZero() || !cur.Stop.After(cur.Start) {
		return title, 0, "", true
	}
	total := cur.Stop.Sub(cur.Start)
	elapsed := now.Sub(cur.Start)
	progress = polishClamp01(float64(elapsed) / float64(total))
	if now.Before(cur.Start) {
		// The programme has not started: "剩 N 分钟" would read as if it were
		// already running. Reuse the existing "即将播放" (Up Next) key instead of
		// inventing an untranslated literal.
		if tr == nil {
			return title, 0, "即将播放", true
		}
		return title, 0, tr("即将播放"), true
	}
	return title, progress, epgRemainingLabel(cur.Stop.Sub(now), tr), true
}

// playerGestureOSDKind selects the icon and the optional progress bar of the
// gesture OSD.
type playerGestureOSDKind int

const (
	// playerGestureOSDVolume is a wheel volume change; progress carries 0..1.
	playerGestureOSDVolume playerGestureOSDKind = iota
	// playerGestureOSDMute is a mute toggle.
	playerGestureOSDMute
	// playerGestureOSDSpeed is a playback-rate change.
	playerGestureOSDSpeed
	// playerGestureOSDAudioDelay is an audio/video offset adjustment.
	playerGestureOSDAudioDelay
	// playerGestureOSDSubtitleOffset is a subtitle timing offset adjustment.
	playerGestureOSDSubtitleOffset
	// playerGestureOSDSleepTimer is a sleep timer confirmation or cancellation.
	playerGestureOSDSleepTimer
)

// Gesture OSD timing: visible long enough to read after the last wheel notch,
// with a short fade in and a slightly longer fade out.
const (
	playerGestureOSDDuration = 1100 * time.Millisecond
	playerGestureOSDFadeIn   = 120 * time.Millisecond
	playerGestureOSDFadeOut  = 200 * time.Millisecond
)

// playerGestureOSD is the compact feedback pill shown for transient gestures
// that have no permanent control of their own: wheel volume, mute, speed and
// audio-delay changes.
//
// Every gesture calls one of the Show* methods with the frame's clock; the
// caller then renders renderPlayerGestureOSD each frame. The OSD refreshes its
// lifetime on every Show, so holding the wheel keeps it on screen and it fades
// out 1.1 s after the last notch.
type playerGestureOSD struct {
	kind      playerGestureOSDKind
	label     string
	progress  float64
	startedAt time.Time
}

// Show arms the OSD with an already-localized label. progress is the 0..1
// value of the optional mini bar (only the volume kind draws it).
func (o *playerGestureOSD) Show(kind playerGestureOSDKind, label string, progress float64, now time.Time) {
	if o == nil {
		return
	}
	o.kind = kind
	o.label = label
	o.progress = polishClamp01(progress)
	o.startedAt = now
}

// ShowVolume arms the OSD for a wheel volume change. A muted player unmutes as
// soon as the wheel raises the volume.
func (o *playerGestureOSD) ShowVolume(now time.Time, volume float64, muted bool, tr func(string) string) {
	kind := playerGestureOSDVolume
	progress := polishClamp01(volume)
	volume = sanitizeFloat64(volume, 0, 0, playerVolumeBoostMax)
	if muted || volume <= 0 {
		kind = playerGestureOSDMute
		progress = 0
	}
	o.Show(kind, playerVolumeOSDLabel(tr, volume, muted), progress, now)
}

// ShowMute arms the OSD for a mute toggle.
func (o *playerGestureOSD) ShowMute(now time.Time, muted bool, tr func(string) string) {
	progress := 0.0
	if !muted {
		progress = 1
	}
	o.Show(playerGestureOSDMute, playerMuteOSDLabel(tr, muted), progress, now)
}

// ShowSpeed arms the OSD for a playback-rate change.
func (o *playerGestureOSD) ShowSpeed(now time.Time, rate float64, tr func(string) string) {
	o.Show(playerGestureOSDSpeed, playerSpeedOSDLabel(tr, rate), 0, now)
}

// ShowAudioDelay arms the OSD for an audio/video offset change.
func (o *playerGestureOSD) ShowAudioDelay(now time.Time, delayMs int, lang string) {
	o.Show(playerGestureOSDAudioDelay, playerAudioDelayOSDLabel(lang, delayMs), 0, now)
}

// ShowSubtitleOffset arms the OSD for a subtitle delay adjustment or reset.
func (o *playerGestureOSD) ShowSubtitleOffset(now time.Time, offsetMs int, tr func(string) string) {
	o.Show(playerGestureOSDSubtitleOffset, playerSubtitleOffsetOSDLabel(tr, offsetMs), 0, now)
}

// ShowSleepTimer arms the OSD for a sleep timer update.
func (o *playerGestureOSD) ShowSleepTimer(now time.Time, label string) {
	o.Show(playerGestureOSDSleepTimer, label, 0, now)
}

// Active reports whether the OSD is still within its 1.1 s lifetime.
func (o *playerGestureOSD) Active(now time.Time) bool {
	if o == nil || o.startedAt.IsZero() {
		return false
	}
	elapsed := now.Sub(o.startedAt)
	return elapsed >= 0 && elapsed < playerGestureOSDDuration
}

// Opacity returns the fade-in/fade-out opacity at now. It is 0 once expired,
// so callers can render unconditionally without checking Active first.
func (o *playerGestureOSD) Opacity(now time.Time) float32 {
	if o == nil || !o.Active(now) {
		return 0
	}
	elapsed := now.Sub(o.startedAt)
	if elapsed < playerGestureOSDFadeIn {
		return polishEaseOutCubic(float32(elapsed) / float32(playerGestureOSDFadeIn))
	}
	remaining := playerGestureOSDDuration - elapsed
	if remaining < playerGestureOSDFadeOut {
		return float32(polishClamp01(float64(remaining) / float64(playerGestureOSDFadeOut)))
	}
	return 1
}

// playerVolumeOSDLabel formats the wheel-volume pill: "音量 75%" or "静音".
func playerVolumeOSDLabel(tr func(string) string, volume float64, muted bool) string {
	if tr == nil {
		tr = func(s string) string { return s }
	}
	volume = sanitizeFloat64(volume, 0, 0, playerVolumeBoostMax)
	if muted || volume <= 0 {
		return tr("静音")
	}
	// Show the real output level up to the 200% boost ceiling instead of
	// clamping every boosted level to a misleading "100%".
	pct := int(math.Round(volume * 100))
	return fmt.Sprintf("%s %d%%", tr("音量"), pct)
}

// playerMuteOSDLabel formats a mute toggle: "静音" or "取消静音".
func playerMuteOSDLabel(tr func(string) string, muted bool) string {
	if tr == nil {
		tr = func(s string) string { return s }
	}
	if muted {
		return tr("静音")
	}
	return tr("取消静音")
}

// formatPlayerPolishRate renders a playback rate without float noise:
// 1.5 -> "1.5x", 2 -> "2.0x", 1.25 -> "1.25x".
func formatPlayerPolishRate(rate float64) string {
	if math.IsNaN(rate) || math.IsInf(rate, 0) {
		return "1.0x"
	}
	if rate == math.Trunc(rate) {
		return fmt.Sprintf("%.1fx", rate)
	}
	return fmt.Sprintf("%sx", fmt.Sprintf("%g", rate))
}

// playerSpeedOSDLabel formats a rate change: "播放速度 1.5x".
func playerSpeedOSDLabel(tr func(string) string, rate float64) string {
	if tr == nil {
		tr = func(s string) string { return s }
	}
	return fmt.Sprintf("%s %s", tr("播放速度"), formatPlayerPolishRate(rate))
}

// playerAudioDelayOSDLabel formats an audio/video offset: "音画偏移 +100ms".
func playerAudioDelayOSDLabel(lang string, delayMs int) string {
	resolved := i18n.ResolveLanguage(lang)
	value := fmt.Sprintf("%dms", delayMs)
	if delayMs > 0 {
		value = "+" + value
	}
	return i18n.TForLang(resolved, "音画偏移") + " " + i18n.IsolateDisplayLTR(resolved, value)
}

// formatPlayerSubOffsetSeconds renders a millisecond subtitle offset as a
// signed seconds string: 0 -> "0s", 500 -> "+0.5s", -100 -> "-0.1s".
func formatPlayerSubOffsetSeconds(offsetMs int) string {
	if offsetMs == 0 {
		return "0s"
	}
	sec := float64(offsetMs) / 1000.0
	if offsetMs > 0 {
		return fmt.Sprintf("+%.1fs", sec)
	}
	return fmt.Sprintf("%.1fs", sec)
}

// playerSubtitleOffsetOSDLabel formats a subtitle offset toast:
// "字幕偏移 +0.5s" or "字幕偏移已重置".
func playerSubtitleOffsetOSDLabel(tr func(string) string, offsetMs int) string {
	if tr == nil {
		tr = func(s string) string { return s }
	}
	if offsetMs == 0 {
		return tr("字幕偏移已重置")
	}
	return fmt.Sprintf(tr("字幕偏移 %s"), formatPlayerSubOffsetSeconds(offsetMs))
}

// applyWheelVolumeDelta turns one wheel event into a volume change.
//
// deltaY is the MyGo wheel delta in DIPs (a mouse notch is about 40 DIPs;
// negative is wheel-up and raises the volume). Each notch adjusts the volume by
// 5% and the result is quantized to whole percent to avoid float drift. Deltas
// within the deadzone are ignored so trackpad jitter does not move the volume.
//
// Scrolling up can unmute the player. A filtered or unchanged result lets
// callers skip persisting and showing the OSD.
func applyWheelVolumeDelta(currentVol float64, muted bool, deltaY float32) (newVol float64, newMuted bool, changed bool) {
	newVol = polishClamp01(currentVol)
	newMuted = muted
	if math.IsNaN(float64(deltaY)) || math.Abs(float64(deltaY)) <= playerWheelVolumeDeadzoneDIPs {
		return newVol, newMuted, false
	}
	delta := float64(deltaY) / playerWheelVolumeNotchDIPs * playerWheelVolumeStep
	newVol = math.Round(polishClamp01(newVol-delta)*100) / 100
	if newMuted && delta < 0 && newVol > 0 {
		newMuted = false
	}
	return newVol, newMuted, math.Abs(newVol-currentVol) > 1e-9 || newMuted != muted
}

const (
	// playerWheelVolumeNotchDIPs is the approximate wheel travel of one notch.
	playerWheelVolumeNotchDIPs = 40
	// playerWheelVolumeStep is the volume change of one notch.
	playerWheelVolumeStep = 0.05
	// playerWheelVolumeDeadzoneDIPs filters trackpad jitter.
	playerWheelVolumeDeadzoneDIPs = 2
	// playerWheelVolumePercentDIPs is the wheel travel corresponding to one 1%
	// volume step (40 DIPs / 5% = 8 DIPs per 1%).
	playerWheelVolumePercentDIPs = playerWheelVolumeNotchDIPs / (playerWheelVolumeStep * 100)
	// playerWheelVolumeGestureGap resets stale sub-step accumulation between
	// separate trackpad gestures so a stray bump never leaks into a later scroll.
	playerWheelVolumeGestureGap = 350 * time.Millisecond
)

// playerWheelVolumeAccumulator accumulates fine-grained scroll deltas (such as
// macOS trackpad sub-2-DIP events) within one gesture until a whole 1% volume
// step is reached. Discrete mouse wheel notches (>= 8 DIPs) still apply
// immediately with identical 5%-per-40-DIP sensitivity.
type playerWheelVolumeAccumulator struct {
	accumDIPs float64
	lastAt    time.Time
	// boostDetentDIPs is the extra upward travel accumulated at the 100%
	// soft detent within one gesture.
	boostDetentDIPs       float64
	gestureStartedAtUnity bool
}

// Reset discards any buffered sub-step scroll delta.
func (a *playerWheelVolumeAccumulator) Reset() {
	if a == nil {
		return
	}
	*a = playerWheelVolumeAccumulator{}
}

// Apply folds deltaY into the current scroll gesture and returns the updated
// volume and mute state. changed is false while the gesture is still below one
// whole 1% step or when the clamped output is unchanged.
func (a *playerWheelVolumeAccumulator) Apply(now time.Time, currentVol float64, muted bool, deltaY float32) (newVol float64, newMuted bool, changed bool) {
	currentVol = sanitizeFloat64(currentVol, 0, 0, 1)
	newVol = currentVol
	newMuted = muted
	if a == nil || deltaY == 0 || math.IsNaN(float64(deltaY)) || math.IsInf(float64(deltaY), 0) {
		return newVol, newMuted, false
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
	a.accumDIPs = math.Max(-1e6, math.Min(1e6, a.accumDIPs+float64(deltaY)))

	steps := math.Trunc(-a.accumDIPs / playerWheelVolumePercentDIPs)
	if steps == 0 {
		return newVol, newMuted, false
	}
	a.accumDIPs += steps * playerWheelVolumePercentDIPs
	newVol = math.Round(polishClamp01(newVol+steps*0.01)*100) / 100
	if newMuted && steps > 0 && newVol > 0 {
		newMuted = false
	}
	if math.Abs(newVol-currentVol) <= 1e-9 && newMuted == muted {
		a.accumDIPs = 0
		return newVol, newMuted, false
	}
	return newVol, newMuted, true
}

// playerGestureOSDIcon picks the icon for the OSD kind.
func playerGestureOSDIcon(kind playerGestureOSDKind, progress float64) *ui.SVG {
	switch kind {
	case playerGestureOSDVolume:
		switch {
		case progress <= 0:
			return lucide.VolumeX()
		case progress < 0.5:
			return lucide.Volume1()
		default:
			return lucide.Volume2()
		}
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

type playerGestureOSDOverlays struct {
	hudWidth  float32
	buffering bool
}

func (o playerGestureOSDOverlays) position(topOffset float32) (top, left, right float32) {
	c := ui.Current()
	top, left, right = topOffset+10, 14, 14
	// The window's size is read once here: callers rebuild on a resize, and
	// the OSD is a transient overlay whose position need only be right at the
	// frame it appears in.
	if winW := c.Size().Peek().Width; o.hudWidth > 0 && winW < 2*o.hudWidth+300 {
		right += o.hudWidth + 8
	}
	if o.buffering {
		top += 54
	}
	return top, left, right
}

// renderPlayerGestureOSD paints the top gesture pill. It is a no-op
// once the OSD expires. The fades request animation frames and the plateau
// requests one wakeup at the start of fade-out.
//
// Call it after the video canvas and before the bottom dock so the pill stays
// unobstructed; topOffset is the usual titlebar offset used by the other
// overlays, and the pill sits 10 DIPs below it so it clears the titlebar over
// bright frames.
func renderPlayerGestureOSD(topOffset float32, osd *playerGestureOSD, now time.Time, overlays ...playerGestureOSDOverlays) {
	c := ui.Current()
	if osd == nil || !osd.Active(now) {
		return
	}
	alpha := osd.Opacity(now)
	if c.Preferences().ReduceMotion {
		// Reduced motion paints the pill at full opacity for its whole life;
		// the mount's frame clock (or the next view) retires it.
		alpha = 1
	}
	if alpha <= playerControlsFadeSkipThreshold {
		return
	}
	var occupied playerGestureOSDOverlays
	if len(overlays) > 0 {
		occupied = overlays[0]
	}
	top, left, right := occupied.position(topOffset)
	// TODO(mygo 1.0): .Top(top) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Top(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
	// TODO(mygo 1.0): .Left(left) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Left(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
	// TODO(mygo 1.0): .Right(right) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Right(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
	ui.Box().Style(s.Position(s.Absolute), s.Top(top), s.Left(left), s.Right(right), s.Align(s.Center), s.Justify(s.Center), s.Opacity(alpha)).PassThrough(true).Children(func() {
		ui.Box().Key("pw-gesture-osd").Style(s.MaxWidth(280), s.Radius(16), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 14}).Children(func() {
			ui.Row().Style(s.Height(30), s.Radius(15), s.Padding(0, 12), s.Gap(8), s.Align(s.Center), s.Background(s.RGBA(8, 10, 15, 0.82)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.14))).
				Role(ui.RoleStatus).Children(func() {
				ui.Icon(playerGestureOSDIcon(osd.kind, osd.progress)).Style(s.FontSize(14), s.TextColor(s.Hex("#FFFFFF")), s.NoShrink(true))
				ui.Text(osd.label).Style(s.FontSize(12.5), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.Shrink(1), s.MinWidth(0), s.SingleLine(true))
				if osd.kind == playerGestureOSDVolume {
					renderPlayerPolishMeter(64, 3, osd.progress, aptvCoral)
				}
			})
		})
	})
}

// seekHoverTimestamp maps a pointer position over the seekbar to a preview
// timestamp. pointerX, barLeft and barWidth are DIPs; barWidth is the full
// interactive track width. ok is false when the bar or duration is unusable or
// the pointer is outside the track.
//
// The returned ratio is clamped to [0, 1]. pos keeps sub-second precision for
// seeking; the label is rounded to the nearest second so the tooltip reads
// cleanly.
func seekHoverTimestamp(pointerX, barLeft, barWidth float32, duration time.Duration) (pos time.Duration, label string, ratio float32, ok bool) {
	if barWidth <= 0 || duration <= 0 ||
		math.IsNaN(float64(pointerX)) || math.IsNaN(float64(barLeft)) || math.IsNaN(float64(barWidth)) ||
		math.IsInf(float64(pointerX), 0) || math.IsInf(float64(barLeft), 0) || math.IsInf(float64(barWidth), 0) {
		return 0, "", 0, false
	}
	if pointerX < barLeft || pointerX > barLeft+barWidth {
		return 0, "", 0, false
	}
	ratio = float32(polishClamp01(float64((pointerX - barLeft) / barWidth)))
	pos = time.Duration(math.Round(float64(duration) * float64(ratio)))
	if pos < 0 {
		pos = 0
	}
	if pos > duration {
		pos = duration
	}
	return pos, formatMediaDuration(pos.Round(time.Second)), ratio, true
}

// renderSeekHoverTooltip paints the small dark timestamp bubble for the
// seekbar hover preview, centered on xCenter and floating above the caller's
// container. Call it inside the seekbar's own positioned container so the
// bubble anchors to the bar instead of the window.
func renderSeekHoverTooltip(xCenter float32, label string) {
	label = strings.TrimSpace(label)
	if label == "" {
		return
	}
	// TODO(mygo 1.0): transforms are attributes in 1.0 (s.X, s.Y, s.Scale, s.Rotate…, or s.Pose(s.Transform{…})), animated with ui.Animate(…); ui.Transforms([]s.Transform{…}) composes them in the order given, as the calls did
	// TODO(mygo 1.0): transforms are attributes in 1.0 (s.TranslatePercent(x, y)), animated with ui.Animate(…)
	ui.Box().Key("pw-seek-hover-tip").Style(s.Position(s.Absolute), s.Left(xCenter)).Style(s.TranslatePercent(-50, 0)).Style(s.Translate(0, -32)).PassThrough(true).Children(func() {
		ui.Box().Style(s.Radius(8), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 10}).Children(func() {
			ui.Row().Style(s.Padding(3, 8), s.Radius(8), s.Background(s.RGBA(18, 22, 28, 0.86)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.16))).Children(func() {
				ui.Text(label).Style(s.FontSize(11), s.FontWeight(600), s.Font("monospace"), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
			})
		})
	})
}

// ---------------------------------------------------------------------------
// APTV Tier-2 player controls: numeric channel zap, wheel modes, 200% volume
// boost, A-B loop and session-local picture controls.
// ---------------------------------------------------------------------------

const (
	// playerChannelZapMaxDigits bounds the numeric buffer so a resting hand
	// cannot grow it without limit.
	playerChannelZapMaxDigits = 5
	// playerChannelZapCommitDelay is how long the buffer waits for another digit
	// before resolving and switching.
	playerChannelZapCommitDelay = 1500 * time.Millisecond

	// playerWheelChannelThresholdDIPs and playerWheelChannelCooldown keep a
	// trackpad's inertial scroll from skipping ten channels at once.
	playerWheelChannelThresholdDIPs = 40
	playerWheelChannelCooldown      = 220 * time.Millisecond

	// playerWheelBoostDetentDIPs is the extra upward travel a mid-gesture
	// scroll needs before it may cross 100% into the boost range.
	playerWheelBoostDetentDIPs = 80
	// playerVolumeBoostMax is the hard ceiling of the 200% boost.
	playerVolumeBoostMax = 2.0
)

// playerChannelZapBuffer accumulates the digits typed over the picture. The
// zero value is idle; the maximum is playerChannelZapMaxDigits ("99999").
type playerChannelZapBuffer struct {
	digits    string
	updatedAt time.Time
}

// Active reports whether digits are buffered.
func (z *playerChannelZapBuffer) Active() bool {
	return z != nil && z.digits != ""
}

// AppendDigit adds one ASCII digit. A full buffer drops the oldest digit so
// the newest keypress is still visible (like a set-top box channel display).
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

// Backspace removes the last digit and reports whether any remain.
func (z *playerChannelZapBuffer) Backspace(now time.Time) bool {
	if z == nil || z.digits == "" {
		return false
	}
	z.digits = z.digits[:len(z.digits)-1]
	z.updatedAt = now
	return z.digits != ""
}

// Reset clears the buffer.
func (z *playerChannelZapBuffer) Reset() {
	if z == nil {
		return
	}
	z.digits = ""
	z.updatedAt = time.Time{}
}

// Due reports whether the commit delay has elapsed since the last digit.
func (z *playerChannelZapBuffer) Due(now time.Time) bool {
	if z == nil || z.digits == "" {
		return false
	}
	return !now.Before(z.updatedAt.Add(playerChannelZapCommitDelay))
}

// Remaining is the countdown until Due, clamped to [0, commit delay].
func (z *playerChannelZapBuffer) Remaining(now time.Time) time.Duration {
	if z == nil || z.digits == "" {
		return 0
	}
	remaining := z.updatedAt.Add(playerChannelZapCommitDelay).Sub(now)
	return max(0, min(playerChannelZapCommitDelay, remaining))
}

// CountdownRatio is the remaining time as a 1→0 fraction for the OSD bar.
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

// renderPlayerChannelZapOSD paints the numeric channel-entry pill: the typed
// digits, the resolved channel preview (or "无对应频道") and a countdown bar.
// A failed commit lingers for a moment after the buffer was cleared so the
// viewer sees why nothing switched.
func (a *app) renderPlayerChannelZapOSD(topOffset float32, tr func(string) string, overlays playerGestureOSDOverlays) {
	c := ui.Current()
	ex := a.playerExtra()
	now := c.Now()
	digits := ex.channelZap.digits
	errorText := ""
	if digits == "" {
		if ex.channelZapError == "" || !now.Before(ex.channelZapErrorUntil) {
			ex.channelZapError = ""
			return
		}
		errorText = tr(ex.channelZapError)
	}
	preview := errorText
	matched := false
	if digits != "" {
		if _, name, ok := ex.resolveChannelZapTarget(a.player.playlist, digits); ok {
			preview = name
			matched = true
		} else {
			preview = tr("无对应频道")
		}
	}
	glassFill := s.RGBA(18, 22, 28, 0.78)
	if errorText != "" || (!matched && digits != "") {
		glassFill = s.RGBA(42, 16, 22, 0.82)
	}
	top, left, right := overlays.position(topOffset)
	// TODO(mygo 1.0): .Top(top) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Top(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
	// TODO(mygo 1.0): .Left(left) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Left(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
	// TODO(mygo 1.0): .Right(right) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Right(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
	ui.Box().Style(s.Position(s.Absolute), s.Top(top), s.Left(left), s.Right(right), s.Align(s.Center), s.Justify(s.Center)).PassThrough(true).
		Children(func() {
			ui.Box().Key("pw-channel-zap").Style(s.MaxWidth(s.Percent(100)), s.Radius(16), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 16}).Children(func() {
				ui.Row().Style(s.Padding(8, 14), s.Radius(16), s.Gap(12), s.Align(s.Center), s.Background(glassFill), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.16))).
					Role(ui.RoleStatus).Children(func() {
					shownDigits := digits
					if shownDigits == "" {
						shownDigits = "—"
					}
					ui.Text(shownDigits).Style(s.FontSize(22), s.FontWeight(700), s.Font("monospace"), s.TextColor(s.Hex("#FFFFFF")), s.NoShrink(true), s.SingleLine(true))
					ui.Column().Style(s.Gap(4), s.MaxWidth(200), s.MinWidth(0), s.Shrink(1)).Children(func() {
						// TODO(mygo 1.0): .TextColor(func() s.Color { if errorText != "" || !matched { return s.Hex("#FCA5A5") } return s.RGBA(255, 255, 255, 0.78) }()) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Text(preview).Style(s.FontSize(11.5), s.FontWeight(500), s.TextColor(func() s.Color {
							if errorText != "" || !matched {
								return s.Hex("#FCA5A5")
							}
							return s.RGBA(255, 255, 255, 0.78)
						}()), s.SingleLine(true), s.Shrink(1), s.MinWidth(0))
						if digits != "" {
							progress := 1.0
							if !c.Preferences().ReduceMotion {
								progress = ex.channelZap.CountdownRatio(now)
							}
							renderPlayerPolishMeter(96, 3, progress, aptvBoostAmber)
						}
					})
				})
			})
		})
}

func (a *app) setPlayerVideoAdjustOpen(open bool) {
	a.playerExtra().videoAdjustOpen = open
	if open {
		a.player.drawerOpen = false
	}
}

// renderPlayerVideoAdjustCard paints the compact floating 画面与色彩调节 card
// above the bottom-right dock. Zoom, brightness, contrast and saturation are
// live (they reach the native engine on every drag frame); the rotate/flip
// toggles mirror the gear menu.
// renderPlayerVideoAdjustCard builds the picture-adjust card at a fixed dock
// inset. The retained player window uses the reactive variant so a resize
// moves the card with the dock.
func (a *app) renderPlayerVideoAdjustCard(dockSideInset, barH float32, tr func(string) string) {
	a.renderPlayerVideoAdjustCardReactive(func() float32 { return dockSideInset }, barH, tr)
}

// renderPlayerVideoAdjustCardReactive paints the compact floating card with a
// live dock inset: both its trailing edge and width follow the window resize.
func (a *app) renderPlayerVideoAdjustCardReactive(dockInset func() float32, barH float32, tr func(string) string) {
	c := ui.Current()
	ex := a.playerExtra()
	// The card is rebuilt when the window resizes; the height is read once as
	// the card appears, while its trailing edge and width follow the dock's
	// live inset so a resize never leaves the card detached from the dock.
	winSize := c.Size().Peek()
	cardW := func() float32 {
		return min(292, c.Size().Get().Width-dockInset()-12)
	}
	shieldPlayerChrome(ui.Box().Key("pw-video-adjust")).Style(s.Position(s.Absolute), s.Bottom(54), s.Right(dockInset), s.Width(cardW)).
		KeepFocus().Children(func() {
		ui.Box().Style(s.Radius(18), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 20}).Children(func() {
			layout.ScrollArea(layout.ScrollAreaProps{}, func() {
				ui.Column().Style(s.Padding(12, 14), s.Radius(18), s.Gap(8), s.Background(s.RGBA(18, 22, 28, 0.86)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.16))).
					Children(func() {
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
							ui.Text(tr("画面与色彩调节")).Style(s.FontSize(12.5), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.Grow(1), s.SingleLine(true))
							closeBtn := playerPolishGlassIcon("pw-adjust-close", lucide.X(), tr("关闭"), false)
							closeBtn.OnClick(func() {
								ex.videoAdjustOpen = false
								a.notePlayerInteraction()
							})
						})
						transform := player.NormalizeVideoTransform(a.player.videoTransform)
						zoom := ui.NewSignal(transform.Zoom)
						rotSig := ui.NewSignal(transform.RotateDeg != 0)
						flipHSig := ui.NewSignal(transform.FlipH)
						flipVSig := ui.NewSignal(transform.FlipV)
						playerPolishGlassSlider("pw-adjust-zoom", zoom, 0.5, 3.0, tr("缩放"), func() {
							next := player.NormalizeVideoTransform(a.player.videoTransform)
							next.Zoom = min(3.0, max(0.5, zoom.Peek()))
							a.applyPlayerVideoTransform(next)
						})
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
							ui.Text(tr("缩放")).Style(s.FontSize(10.5), s.TextColor(s.RGBA(255, 255, 255, 0.62)), s.NoShrink(true))
							ui.Text(func() string {
								return fmt.Sprintf("%d%%", int(math.Round(zoom.Get()*100)))
							}).Style(s.FontSize(10.5), s.Font("monospace"), s.TextColor(s.RGBA(255, 255, 255, 0.78)), s.Grow(1), s.TextAlign(s.End), s.SingleLine(true))
						})
						// Each color slider keeps its own value signal, and every
						// label binds it: a drag repaints the readout in place,
						// and 重置全部 pushes the neutral values back into both
						// the sliders and their labels.
						applyColorSlider := func(key, label string, get func() int, set func(*player.VideoColor, int)) *ui.Signal[float64] {
							sig := ui.NewSignal(float64(get()))
							playerPolishGlassSlider(key, sig, -100, 100, tr(label), func() {
								color := player.ClampVideoColor(a.player.videoColor)
								set(&color, max(-100, min(100, int(math.Round(sig.Peek())))))
								a.applyPlayerVideoColor(color)
							})
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
								ui.Text(tr(label)).Style(s.FontSize(10.5), s.TextColor(s.RGBA(255, 255, 255, 0.62)), s.NoShrink(true))
								ui.Text(func() string {
									return i18n.IsolateDisplayLTR(i18n.ResolveLanguage(a.settings.language), fmt.Sprintf("%+d", int(math.Round(sig.Get()))))
								}).Style(s.FontSize(10.5), s.Font("monospace"), s.TextColor(s.RGBA(255, 255, 255, 0.78)), s.Grow(1), s.TextAlign(s.End), s.SingleLine(true))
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
						// A shortcut (Shift+R/H/V, Alt+=/-/0) or a menu action can
						// change the canonical transform and color while this card
						// is open. Re-project the card's bindings whenever the
						// player chrome is republished, so the sliders and toggles
						// never keep showing the state the card opened with.
						syncFromModel := func() {
							t := player.NormalizeVideoTransform(a.player.videoTransform)
							if zoom.Peek() != t.Zoom {
								zoom.Set(t.Zoom)
							}
							if rotSig.Peek() != (t.RotateDeg != 0) {
								rotSig.Set(t.RotateDeg != 0)
							}
							if flipHSig.Peek() != t.FlipH {
								flipHSig.Set(t.FlipH)
							}
							if flipVSig.Peek() != t.FlipV {
								flipVSig.Set(t.FlipV)
							}
							color := player.ClampVideoColor(a.player.videoColor)
							for _, pair := range []struct {
								sig *ui.Signal[float64]
								v   int
							}{
								{brightSig, color.Brightness},
								{contrastSig, color.Contrast},
								{satSig, color.Saturation},
							} {
								if pair.sig.Peek() != float64(pair.v) {
									pair.sig.Set(float64(pair.v))
								}
							}
						}
						revSig := a.ensureRevisionSignal()
						ui.Watch(func() uiRevisions {
							return maskRevisions(revSig.Get(), changePlayerChrome|changeSettings)
						}, func(_, _ uiRevisions) { syncFromModel() })
						ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(6)).Children(func() {
							playerCinemaTogglePill(tr("旋转 90°"), func() bool { return rotSig.Get() }, func() {
								next := player.NormalizeVideoTransform(a.player.videoTransform)
								next.RotateDeg = (next.RotateDeg + 90) % 360
								a.applyPlayerVideoTransform(next)
								rotSig.Set(next.RotateDeg != 0)
							})
							playerCinemaTogglePill(tr("水平翻转"), func() bool { return flipHSig.Get() }, func() {
								next := player.NormalizeVideoTransform(a.player.videoTransform)
								next.FlipH = !next.FlipH
								a.applyPlayerVideoTransform(next)
								flipHSig.Set(next.FlipH)
							})
							playerCinemaTogglePill(tr("垂直翻转"), func() bool { return flipVSig.Get() }, func() {
								next := player.NormalizeVideoTransform(a.player.videoTransform)
								next.FlipV = !next.FlipV
								a.applyPlayerVideoTransform(next)
								flipVSig.Set(next.FlipV)
							})
						})
						playerCinemaActionPill(tr("重置全部"), false, func() {
							a.resetPlayerPictureAdjustments()
							next := player.NormalizeVideoTransform(a.player.videoTransform)
							zoom.Set(next.Zoom)
							rotSig.Set(next.RotateDeg != 0)
							flipHSig.Set(next.FlipH)
							flipVSig.Set(next.FlipV)
							color := player.ClampVideoColor(a.player.videoColor)
							brightSig.Set(float64(color.Brightness))
							contrastSig.Set(float64(color.Contrast))
							satSig.Set(float64(color.Saturation))
						})
					})
			}).Key("pw-video-adjust-scroll").Style(s.Width(s.Fill)).Style(s.MaxHeight(max(120, winSize.Height-barH-84)))
		})
	})
}

// playerPolishGlassIcon builds one compact smoked-glass icon button for the
// floating picture-adjust card.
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
	b.Label(label).Tooltip(label)
	b.Children(func() {
		ui.Icon(svg).Style(s.FontSize(13), s.TextColor(s.Hex("#FFFFFF")))
	})
	return b
}

// playerPolishGlassSlider is a compact labelled slider for the picture-adjust
// card; onChange hears the user's own moves. The slider is custom painted from
// its bound signal: a SliderBase alone draws nothing, so the card's rows would
// otherwise collapse into invisible hit areas.
func playerPolishGlassSlider(key string, value *ui.Signal[float64], lo, hi float64, label string, onChange func()) ui.Element {
	const trackPad = float32(4)
	const thumbW = float32(12)
	const thumbH = float32(10)
	hot := ui.NewSignal(false)
	pressed := ui.NewSignal(false)
	sl := ui.SliderBase(value, lo, hi)
	if key != "" {
		sl.Key(key)
	}
	sl.Style(s.Height(20), s.Width(s.Fill), s.Cursor(s.CursorPointer))
	// Sliders always run low-to-high left-to-right, even in an RTL window:
	// dragging right must raise the value on screen regardless of the
	// surrounding reading direction.
	sl.Direction(ui.LeftToRight)
	sl.Label(label)
	sl.OnHover(hot.Set)
	sl.OnPress(pressed.Set)
	sl.Draw(func(pt *ui.Painter, r ui.Rect) {
		frac := float32(0)
		if hi > lo {
			frac = float32(polishClamp01((value.Peek() - lo) / (hi - lo)))
		}
		x0 := r.X + trackPad
		w := max(float32(0), r.W-2*trackPad)
		cy := r.Y + r.H/2
		x := x0 + w*frac
		pt.Fill(ui.Rect{X: x0, Y: cy - 1.5, W: w, H: 3}, s.RGBA(255, 255, 255, 0.26), 1.5)
		if fillW := x - x0; fillW > 0 {
			pt.Fill(ui.Rect{X: x0, Y: cy - 1.5, W: fillW, H: 3}, aptvCoral, 1.5)
		}
		tw, th := thumbW, thumbH
		if hot.Peek() || pressed.Peek() {
			tw += 1.5
			th += 1
		}
		tx := max(r.X, min(r.X+r.W-tw, x-tw/2))
		pt.Fill(ui.Rect{X: tx, Y: cy - th/2, W: tw, H: th}, s.Hex("#FFFFFF"), th/2)
	})
	ui.Effect(func() {
		value.Get()
		hot.Get()
		pressed.Get()
		sl.Repaint()
	})
	if onChange != nil {
		sl.OnChange(onChange)
	}
	return sl
}
