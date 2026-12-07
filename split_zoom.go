package main

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"

	"binggantv/internal/i18n"
)

// Zoom-to-single-slot: one tile fills the surface while the rest stay mounted in
// memory but unrendered. On macOS an unmounted ApplePlayerView keeps its
// playerLayer alive (viewWillMove(toWindow:) only closes PiP and restores window
// chrome), so unzooming remounts the exact live view without a reconnect.

// toggleSplitZoom zooms idx when the grid shows, or restores the grid when idx is already the
// zoomed tile.
func (a *app) toggleSplitZoom(idx int) {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	if s.zoomedSlot == idx {
		a.exitSplitZoom(s)
		return
	}
	a.enterSplitZoom(s, idx)
}

// enterSplitZoom fills the surface with one populated tile and gives it the audio focus. When
// pauseOthersOnZoom is enabled, every other actively playing tile is paused and marked
// zoomPaused (distinct from powerPaused so system sleep never collides with it).
func (a *app) enterSplitZoom(s *splitWindowState, idx int) bool {
	if s == nil || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) || s.slots[idx].channel == nil {
		return false
	}
	if s.zoomedSlot == idx {
		return true
	}
	prevZoom := s.zoomedSlot
	// Set the new zoom target before resuming or reconnecting so a synchronous
	// native open for idx sees itself as the foreground tile rather than hidden
	// behind the previous zoom target.
	s.zoomedSlot = idx
	s.clearConfirmOpen = false
	s.presetMenuOpen = false
	if prevZoom >= 0 {
		if s.pauseOthersOnZoom {
			if a.resumeSplitZoomPausedSlot(s, idx) {
				a.syncDesktopDisplayAwake()
			}
		} else {
			a.resumeSplitZoomPausedSlots(s)
		}
	}
	a.focusSplitSlot(idx)
	if s.pauseOthersOnZoom {
		a.pauseSplitBackgroundSlots(s, idx)
	}
	if !s.globalMuted && splitAnySlotPlayingOrLoading(s) {
		a.muteMainPlayerForSplit()
	}
	a.applySplitAudioFocus()
	a.resumeSplitSlotsAfterSuspend()
	return true
}

// splitSlotShouldPauseBehindZoom reports whether slot idx is currently hidden
// behind a zoomed sibling while background pause is enabled.
func splitSlotShouldPauseBehindZoom(s *splitWindowState, idx int) bool {
	return s != nil && s.pauseOthersOnZoom && s.zoomedSlot >= 0 && s.zoomedSlot != idx
}

// splitZoomBlocksDeferredAudioHandoff reports whether slot idx is zoomed while
// background siblings are held paused, so EOF audio handoff must wait until
// zoom exits or background pause turns off.
func splitZoomBlocksDeferredAudioHandoff(s *splitWindowState, idx int) bool {
	if s == nil || s.zoomedSlot != idx {
		return false
	}
	if s.pauseOthersOnZoom {
		return true
	}
	for i := range s.slots {
		if i != idx && s.slots[i].zoomPaused {
			return true
		}
	}
	return false
}

// exitSplitZoom restores the grid and resumes every tile the zoom bar paused. It reports whether
// a zoom was actually active, so Escape can fall through to fullscreen/window close.
func (a *app) exitSplitZoom(s *splitWindowState) bool {
	if s == nil || s.zoomedSlot < 0 {
		return false
	}
	s.zoomedSlot = -1
	a.resumeSplitZoomPausedSlots(s)
	a.resumeSplitSlotsAfterSuspend()
	a.applyDeferredSplitAudioHandoff(s)
	if !s.globalMuted && splitAnySlotPlayingOrLoading(s) {
		a.muteMainPlayerForSplit()
	}
	a.applySplitAudioFocus()
	return true
}

// pauseSplitBackgroundSlots pauses every playing sibling of idx for the zoom bar's background
// pause toggle. Already paused, power-paused and ended tiles are left untouched.
func (a *app) pauseSplitBackgroundSlots(s *splitWindowState, idx int) {
	if s == nil {
		return
	}
	visible := splitLayoutSlotCount(s.layoutMode)
	for i := 0; i < visible; i++ {
		if i == idx {
			continue
		}
		slot := &s.slots[i]
		if slot.channel == nil || slot.zoomPaused || slot.powerPaused || !splitSlotActivelyPlaying(slot) {
			continue
		}
		if slot.vp != nil {
			slot.vp.Pause()
		}
		if slot.nativeSurf != nil {
			slot.nativeSurf.Pause()
		}
		slot.liveProgress = splitLiveProgress{}
		slot.zoomPaused = true
	}
	a.applySplitAudioFocus()
	if !a.splitShouldHoldMainPlayerMute(s) {
		a.restoreMainPlayerAudioAfterSplit(s)
	}
	a.syncDesktopDisplayAwake()
}

func (a *app) resumeSplitZoomPausedSlot(s *splitWindowState, i int) bool {
	if s == nil || i < 0 || i >= len(s.slots) {
		return false
	}
	slot := &s.slots[i]
	if !slot.zoomPaused {
		return false
	}
	slot.zoomPaused = false
	slot.liveProgress = splitLiveProgress{}
	if slot.channel == nil || slot.powerPaused {
		return true
	}
	if slot.vp != nil {
		if slot.vp.Ended() && !splitSlotFinite(slot) {
			a.startSlotPlayback(i)
			return true
		}
		if !slot.vp.Playing() && !slot.vp.Ended() {
			if !s.globalMuted {
				a.muteMainPlayerForSplit()
			}
			slot.vp.Play()
		}
	}
	if slot.nativeSurf != nil {
		if strings.EqualFold(strings.TrimSpace(slot.nativeSnap.State), "ended") {
			if slot.nativeHLS == nativeHLSChecking || slot.nativeHLSProbe != nil {
				// Let the pending post-open liveness probe settle before deciding
				// whether this finished tile is finite VOD or a live stream to restart.
				return true
			}
			if !splitSlotFinite(slot) {
				a.startSlotPlayback(i)
			}
			return true
		}
		if strings.EqualFold(strings.TrimSpace(slot.nativeSnap.State), "paused") {
			slot.nativeSnap.State = "playing"
		}
		if !s.globalMuted {
			a.muteMainPlayerForSplit()
		}
		slot.nativeSurf.Play()
	}
	return true
}

// resumeSplitZoomPausedSlots resumes the tiles the zoom bar paused: finite streams continue from
// their playhead, a live stream (native or relay) that reached EOF while paused reconnects, and
// every other tile just plays.
func (a *app) resumeSplitZoomPausedSlots(s *splitWindowState) {
	if s == nil {
		return
	}
	resumed := false
	for i := range s.slots {
		if a.resumeSplitZoomPausedSlot(s, i) {
			resumed = true
		}
	}
	if resumed {
		a.syncDesktopDisplayAwake()
	}
}

// toggleSplitPauseOthersOnZoom flips the zoom bar's session toggle and applies it immediately to
// the current zoom: turning it on pauses playing siblings, turning it off resumes them.
func (a *app) toggleSplitPauseOthersOnZoom(s *splitWindowState) {
	if s == nil {
		return
	}
	s.pauseOthersOnZoom = !s.pauseOthersOnZoom
	if s.zoomedSlot < 0 {
		return
	}
	if s.pauseOthersOnZoom {
		a.pauseSplitBackgroundSlots(s, s.zoomedSlot)
		return
	}
	a.resumeSplitZoomPausedSlots(s)
	a.resumeSplitSlotsAfterSuspend()
	a.applyDeferredSplitAudioHandoff(s)
	if !s.globalMuted && splitAnySlotPlayingOrLoading(s) {
		a.muteMainPlayerForSplit()
	}
	a.applySplitAudioFocus()
}

// renderSplitZoomBar draws the floating smoked-glass pill over a zoomed tile: return-to-grid,
// the slot badge, and the optional background-pause chip.
func (a *app) renderSplitZoomBar(c *ui.Context, s *splitWindowState) {
	tr := i18n.Translator(a.settings.language)
	idx := s.zoomedSlot
	if idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return
	}
	ui.Row(c.Key("sp-zoom-bar")).Absolute().Left(14).Top(14).
		Padding(5, 7).Gap(6).AlignItems(ui.Center).Radius(999).
		Background(splitGlassBarFill).Border(1, splitGlassBorder).Children(func() {
		backLabel := tr("返回分屏") + " (Esc)"
		back := ui.ButtonBase(c.Key("sp-zoom-back")).Row().Height(26).Padding(0, 10).
			Radius(999).Gap(5).AlignItems(ui.Center).Cursor(ui.CursorPointer).KeepFocus().
			Label(tr("返回分屏")).Tooltip(backLabel)
		back.Background(splitGlassFill).Border(1, splitGlassBorder)
		if back.Hovered() || back.Pressed() {
			back.Background(splitGlassFillHover)
		}
		back.Children(func() {
			ui.Icon(c, lobeDirectionalIcon(c, lucide.ArrowLeft(), lucide.ArrowRight())).FontSize(13).TextColor(splitGlassInk).Shrink(0)
			ui.Text(c, backLabel).FontSize(12).FontWeight(500).TextColor(splitGlassInk).SingleLine()
		})
		if back.Clicked() {
			a.exitSplitZoom(s)
			return
		}

		ui.Text(c, fmt.Sprintf(tr("画面 %d"), idx+1)).FontSize(11.5).
			TextColor(ui.RGBA(255, 255, 255, 0.72)).Padding(0, 2).SingleLine()

		pauseLabel := tr("暂停后台画面")
		pauseChip := ui.ButtonBase(c.Key("sp-zoom-pause")).Row().Height(24).Padding(0, 9).
			Radius(999).Gap(4).AlignItems(ui.Center).Cursor(ui.CursorPointer).KeepFocus().
			Label(pauseLabel).Tooltip(pauseLabel)
		if s.pauseOthersOnZoom {
			pauseChip.Background(splitGlassActiveFill).Border(1, splitGlassActiveInk)
		} else {
			pauseChip.Background(splitGlassFill).Border(1, splitGlassBorder)
		}
		if pauseChip.Hovered() || pauseChip.Pressed() {
			pauseChip.Background(splitGlassFillHover)
		}
		pauseChip.Children(func() {
			ink := splitGlassInk
			if s.pauseOthersOnZoom {
				ink = splitGlassActiveInk
			}
			ui.Icon(c, lucide.Pause()).FontSize(12).TextColor(ink).Shrink(0)
			ui.Text(c, pauseLabel).FontSize(11.5).FontWeight(500).TextColor(ink).SingleLine()
		})
		if pauseChip.Clicked() {
			a.toggleSplitPauseOthersOnZoom(s)
		}
	})
}
