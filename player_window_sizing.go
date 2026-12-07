package main

import (
	"math"

	"github.com/egoist/mygo"
)

// playerFitWindow is the window surface the opt-in aspect fit needs. The live
// *mygo.Window implements it; tests use a fake so geometry can be asserted
// without a native window.
type playerFitWindow interface {
	IsFullScreen() bool
	IsMaximized() bool
	IsMinimized() bool
	Bounds() mygo.Rectangle
	SetBounds(mygo.Rectangle)
}

// playerFitWindowFor returns the live player window for the opt-in aspect fit.
// Tests replace it with a fake window.
var playerFitWindowFor = func(a *app) playerFitWindow {
	win := a.currentPlayerWindow()
	if win == nil || win.IsDestroyed() {
		return nil
	}
	return win
}

// notePlayerChannelSelectionForFit advances the monotonic channel-selection
// token. It is bumped only when the user opens or switches channels, never on
// reconnect, retry, engine fallback, backend handover, or an adaptive
// resolution change, so the opt-in aspect fit runs at most once per selection.
func (a *app) notePlayerChannelSelectionForFit() {
	a.playerExtra().channelFitGen++
}

// autoFitPlayerWindowPending reports whether the current channel selection
// still awaits its single opt-in aspect fit. The zero-value settings default
// (autoFitPlayerWindow false) means the window never auto-resizes.
func (a *app) autoFitPlayerWindowPending() bool {
	if !a.settings.autoFitPlayerWindow || a.player.fullScreen || a.player.miniMode || a.player.aspectIdx != 0 {
		return false
	}
	ex := a.playerExtra()
	return ex.fittedChannelFitGen != ex.channelFitGen
}

// maybeFitPlayerWindowToVideoAspect applies the opt-in fit for a decoded size
// reported by the native backend. A snapshot from an older request is stale
// and must not resize a window belonging to the current channel.
func (a *app) maybeFitPlayerWindowToVideoAspect(reqID uint64, videoW, videoH int) bool {
	if videoW <= 0 || videoH <= 0 || reqID != a.player.loadReqID || !a.autoFitPlayerWindowPending() {
		return false
	}
	return a.applyPlayerWindowAspectFit(videoW, videoH)
}

// maybeFitPlayerWindowToRelayVideo applies the opt-in fit for the relay
// (ui/video) backend. reqID is the video request that decoded the frame; it
// must still be the attached relay and the current load, or a handover has
// already superseded it.
func (a *app) maybeFitPlayerWindowToRelayVideo(reqID uint64, videoW, videoH int) bool {
	if a.player.video == nil || reqID != a.player.videoReqID {
		return false
	}
	return a.maybeFitPlayerWindowToVideoAspect(reqID, videoW, videoH)
}

// applyPlayerWindowAspectFit resizes the eligible player window and consumes
// the selection's one attempt. A minimized, maximized, or fullscreen window
// skips the fit without consuming it, so restoring the window can still fit.
func (a *app) applyPlayerWindowAspectFit(videoW, videoH int) bool {
	if a.fitPlayerWindowToVideoAspect(videoW, videoH) {
		ex := a.playerExtra()
		ex.fittedChannelFitGen = ex.channelFitGen
		return true
	}
	return false
}

// fitPlayerWindowBoundsToVideo applies the aspect fit to win. areas are the
// connected displays' work areas: the display that holds the current frame
// bounds the result, and the width is preserved when that display can hold the
// matching height. It reports whether the frame was actually resized.
func fitPlayerWindowBoundsToVideo(win playerFitWindow, areas []mygo.Rectangle, ratio float64) bool {
	if win.IsFullScreen() || win.IsMaximized() || win.IsMinimized() {
		return false
	}
	bounds := win.Bounds()
	var workArea mygo.Rectangle
	if len(areas) > 0 {
		workArea = bestWorkAreaFor(bounds, areas)
	}
	target, ok := playerWindowAspectFitBounds(bounds, ratio, workArea)
	if !ok {
		return false
	}
	if workArea.Width > 0 && workArea.Height > 0 {
		// Centre the new height inside the work area of the monitor that held
		// the original frame, never letting it drift to another display.
		target = clampRectToWorkAreas(target, []mygo.Rectangle{workArea})
	}
	if !playerWindowBoundsUsable(target) {
		return false
	}
	win.SetBounds(target)
	return true
}

// playerWindowAspectFitBounds computes the aspect-fitted bounds for a window
// currently at bounds. The preferred shape preserves bounds.Width and centres
// the matching height vertically. When that height falls below the 640x360
// minimum or off the display, the width is scaled instead, still inside the
// monitor work area. An aspect ratio the display cannot hold at 640x360 leaves
// the frame untouched rather than distorting it; a zero workArea means no
// display information, as in headless tests.
func playerWindowAspectFitBounds(bounds mygo.Rectangle, ratio float64, workArea mygo.Rectangle) (mygo.Rectangle, bool) {
	if ratio < 0.5 || ratio > 3.0 {
		return bounds, false
	}
	if !playerWindowBoundsUsable(bounds) || bounds.Width < 320 || bounds.Height < 200 {
		return bounds, false
	}
	curRatio := float64(bounds.Width) / float64(bounds.Height)
	if math.Abs(curRatio-ratio)/math.Max(curRatio, ratio) <= 0.025 {
		return bounds, false
	}
	hasArea := workArea.Width > 0 && workArea.Height > 0

	// Preferred: keep the current width, centre the new height vertically.
	if !hasArea || (bounds.Width >= playerWindowMinWidth && bounds.Width <= workArea.Width) {
		targetH := int(math.Round(float64(bounds.Width) / ratio))
		if targetH >= playerWindowMinHeight && (!hasArea || targetH <= workArea.Height) {
			return centredAspectBounds(bounds, bounds.Width, targetH), true
		}
	}
	if !hasArea {
		return bounds, false
	}

	// The display cannot hold the width-preserving height: scale the width
	// into the band that keeps the frame at least 640x360 and inside the work
	// area. A band that closes completely means the display cannot show this
	// aspect at the minimum size, so the frame stays exactly as it is.
	minW := max(playerWindowMinWidth, int(math.Ceil(float64(playerWindowMinHeight)*ratio-1e-6)))
	maxW := min(workArea.Width, int(math.Floor(float64(workArea.Height)*ratio+1e-6)))
	if minW > maxW {
		return bounds, false
	}
	targetW := clampIntToRange(bounds.Width, minW, maxW)
	targetH := int(math.Round(float64(targetW) / ratio))
	if targetH < playerWindowMinHeight || targetH > workArea.Height {
		return bounds, false
	}
	return centredAspectBounds(bounds, targetW, targetH), true
}

// centredAspectBounds keeps the frame's left edge and centres the height
// change vertically, so a taller or shorter aspect grows both directions.
func centredAspectBounds(bounds mygo.Rectangle, width, height int) mygo.Rectangle {
	out := bounds
	out.Width = width
	out.Height = height
	out.Y += (bounds.Height - height) / 2
	return out
}
