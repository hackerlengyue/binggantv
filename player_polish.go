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
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/epg"
)

// playerPolishFrameInterval is the repaint cadence requested while a fade is
// in flight: 16 ms keeps both the controls fade and the gesture OSD at 60 fps
// without polling when they are idle.
const playerPolishFrameInterval = 16 * time.Millisecond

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
func renderPlayerBufferingCapsule(c *ui.Context, topOffset float32, channelName string, stateLabel string, bufferingPct float64, engineTag string) {
	status := playerBufferingStatusLabel(stateLabel, bufferingPct)
	channelName = strings.TrimSpace(channelName)
	engineTag = strings.TrimSpace(engineTag)

	ui.Box(c.Key("pw-buffering-capsule")).Absolute().Top(topOffset).Left(14).
		Radius(14).Clip().Material(glass.Blur{Radius: 14}).PassThrough().Children(func() {
		ui.Row(c).Padding(6, 12).Radius(14).
			Background(ui.RGBA(18, 22, 28, 0.78)).Border(1, ui.RGBA(255, 255, 255, 0.14)).
			AlignItems(ui.Center).Gap(8).Role(ui.RoleStatus).Children(func() {
			feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil).AlignSelf(ui.Center)
			// Cap the text column at 240 DIPs: at a 640 px window the capsule
			// otherwise runs under the right-hand Channel Info HUD
			// (hudLeft ≈ 331 px). The 6/12 padding and the spinner keep the
			// whole capsule comfortably left of it.
			ui.Column(c).Gap(3).MaxWidth(240).Children(func() {
				if channelName != "" {
					ui.Text(c, channelName).FontSize(11).FontWeight(500).
						TextColor(ui.RGBA(255, 255, 255, 0.65)).SingleLine()
				}
				ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, status).FontSize(12).FontWeight(600).
						TextColor(ui.Hex("#FFFFFF")).SingleLine().Shrink(1).MinWidth(0)
					if engineTag != "" {
						ui.Row(c).Padding(1, 6).Radius(6).Shrink(0).
							Background(ui.RGBA(255, 255, 255, 0.10)).
							Border(1, ui.RGBA(255, 255, 255, 0.10)).Children(func() {
							ui.Text(c, engineTag).FontSize(9.5).FontWeight(700).
								TextColor(ui.RGBA(255, 255, 255, 0.72)).SingleLine()
						})
					}
				})
				if bufferingPct > 0 && bufferingPct < 100 {
					renderPlayerPolishMeter(c, 132, 3, bufferingPct/100, aptvCoral)
				}
			})
		})
	})
}

// renderPlayerPolishMeter draws a small rounded progress track with a coral
// fill. It is shared by the buffering capsule and the volume OSD so both stay
// visually identical to the player's sliders.
func renderPlayerPolishMeter(c *ui.Context, width, height float32, ratio float64, fill ui.Color) {
	width = max(width, 1)
	height = max(height, 1)
	ui.Box(c).Width(width).Height(height).Shrink(0).Draw(func(pt *ui.Painter, r ui.Rect) {
		radius := r.H / 2
		pt.Fill(r, ui.RGBA(255, 255, 255, 0.18), radius)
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
func renderPlayerPolishMeterFlex(c *ui.Context, progress float64) *ui.Element {
	el := ui.Box(c).MinWidth(24).MaxWidth(96).Height(3).Grow(1).Shrink(1)
	el.Draw(func(pt *ui.Painter, r ui.Rect) {
		radius := r.H / 2
		pt.Fill(r, ui.RGBA(255, 255, 255, 0.18), radius)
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
func (o *playerGestureOSD) ShowAudioDelay(now time.Time, delayMs int, tr func(string) string) {
	o.Show(playerGestureOSDAudioDelay, playerAudioDelayOSDLabel(tr, delayMs), 0, now)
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
	if muted || volume <= 0 {
		return tr("静音")
	}
	pct := int(math.Round(polishClamp01(volume) * 100))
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
func playerAudioDelayOSDLabel(tr func(string) string, delayMs int) string {
	if tr == nil {
		tr = func(s string) string { return s }
	}
	if delayMs > 0 {
		return fmt.Sprintf("%s +%dms", tr("音画偏移"), delayMs)
	}
	return fmt.Sprintf("%s %dms", tr("音画偏移"), delayMs)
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
}

// Reset discards any buffered sub-step scroll delta.
func (a *playerWheelVolumeAccumulator) Reset() {
	if a == nil {
		return
	}
	a.accumDIPs = 0
	a.lastAt = time.Time{}
}

// Apply folds deltaY into the current scroll gesture and returns the updated
// volume and mute state. changed is false while the gesture is still below one
// whole 1% step or when the clamped output is unchanged.
func (a *playerWheelVolumeAccumulator) Apply(now time.Time, currentVol float64, muted bool, deltaY float32) (newVol float64, newMuted bool, changed bool) {
	newVol = polishClamp01(currentVol)
	newMuted = muted
	if deltaY == 0 || math.IsNaN(float64(deltaY)) || math.IsInf(float64(deltaY), 0) {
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
	a.accumDIPs += float64(deltaY)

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

// renderPlayerGestureOSD paints the top gesture pill. It is a no-op
// once the OSD expires. The fades request animation frames and the plateau
// requests one wakeup at the start of fade-out.
//
// Call it after the video canvas and before the bottom dock so the pill stays
// unobstructed; topOffset is the usual titlebar offset used by the other
// overlays, and the pill sits 10 DIPs below it so it clears the titlebar over
// bright frames.
func renderPlayerGestureOSD(c *ui.Context, topOffset float32, osd *playerGestureOSD, now time.Time, overlays ...playerGestureOSDOverlays) {
	if osd == nil || !osd.Active(now) {
		return
	}
	elapsed := now.Sub(osd.startedAt)
	fadeOutStart := playerGestureOSDDuration - playerGestureOSDFadeOut
	switch {
	case elapsed < playerGestureOSDFadeIn:
		c.After(min(playerPolishFrameInterval, playerGestureOSDFadeIn-elapsed))
	case elapsed < fadeOutStart:
		c.After(fadeOutStart - elapsed)
	default:
		c.After(min(playerPolishFrameInterval, playerGestureOSDDuration-elapsed))
	}
	alpha := osd.Opacity(now)
	if alpha <= playerControlsFadeSkipThreshold {
		return
	}
	left, right := float32(14), float32(14)
	if len(overlays) > 0 {
		occupied := overlays[0]
		if winW, _ := c.Size(); occupied.hudWidth > 0 && winW < 2*occupied.hudWidth+300 {
			right += occupied.hudWidth + 8
		}
		if occupied.buffering {
			topOffset += 54
		}
	}
	ui.Box(c).Absolute().Top(topOffset + 10).Left(left).Right(right).Center().
		PassThrough().Opacity(alpha).Children(func() {
		ui.Box(c.Key("pw-gesture-osd")).MaxWidthPercent(100).MaxWidth(280).Radius(16).Clip().Material(glass.Blur{Radius: 14}).Children(func() {
			ui.Row(c).Height(30).Radius(15).Padding(0, 12).Gap(8).AlignItems(ui.Center).
				Background(ui.RGBA(8, 10, 15, 0.82)).Border(1, ui.RGBA(255, 255, 255, 0.14)).
				Role(ui.RoleStatus).Children(func() {
				ui.Icon(c, playerGestureOSDIcon(osd.kind, osd.progress)).FontSize(14).
					TextColor(ui.Hex("#FFFFFF")).Shrink(0)
				ui.Text(c, osd.label).FontSize(12.5).FontWeight(600).
					TextColor(ui.Hex("#FFFFFF")).Shrink(1).MinWidth(0).SingleLine()
				if osd.kind == playerGestureOSDVolume {
					renderPlayerPolishMeter(c, 64, 3, osd.progress, aptvCoral)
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
func renderSeekHoverTooltip(c *ui.Context, xCenter float32, label string) {
	label = strings.TrimSpace(label)
	if label == "" {
		return
	}
	ui.Box(c.Key("pw-seek-hover-tip")).Absolute().Left(xCenter).
		TranslatePercent(-50, 0).Translate(0, -32).PassThrough().Children(func() {
		ui.Box(c).Radius(8).Clip().Material(glass.Blur{Radius: 10}).Children(func() {
			ui.Row(c).Padding(3, 8).Radius(8).
				Background(ui.RGBA(18, 22, 28, 0.86)).Border(1, ui.RGBA(255, 255, 255, 0.16)).Children(func() {
				ui.Text(c, label).FontSize(11).FontWeight(600).Font("monospace").
					TextColor(ui.Hex("#FFFFFF")).SingleLine()
			})
		})
	})
}
