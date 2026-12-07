package main

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"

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
// When opt-in auto-fit is off at selection time, the token is consumed up front
// so enabling the setting later only affects subsequent channel selections and
// never resizes a channel that is already playing.
func (a *app) notePlayerChannelSelectionForFit() {
	ex := a.playerExtra()
	ex.channelFitGen++
	if !a.settings.autoFitPlayerWindow {
		ex.fittedChannelFitGen = ex.channelFitGen
	}
}

// consumePlayerChannelSelectionForFit marks the current channel selection's
// opt-in aspect-fit budget as spent, so toggling autoFitPlayerWindow off/on
// never retroactively resizes the channel that is already playing.
func (a *app) consumePlayerChannelSelectionForFit() {
	ex := a.playerExtra()
	ex.fittedChannelFitGen = ex.channelFitGen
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
	if videoW <= 0 || videoH <= 0 || reqID != a.player.loadReqID {
		return false
	}
	if !a.settings.autoFitPlayerWindow {
		a.consumePlayerChannelSelectionForFit()
		return false
	}
	if !a.autoFitPlayerWindowPending() {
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

// linuxWaylandNoGlobalBounds reports whether the current platform is Linux
// Wayland, where MyGo windows have no global screen coordinates and bounds.X/Y
// are reported at (0,0).
func linuxWaylandNoGlobalBounds() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	return isLinuxWaylandEnv(
		os.Getenv("GDK_BACKEND"),
		os.Getenv("WAYLAND_DISPLAY"),
		os.Getenv("XDG_SESSION_TYPE"),
		os.Getenv("DISPLAY"),
		linuxDefaultWaylandSocketExists(os.Getenv("XDG_RUNTIME_DIR")),
	)
}

// linuxDefaultWaylandSocketExists checks for libwayland-client's implicit
// default socket ($XDG_RUNTIME_DIR/wayland-0) used when WAYLAND_DISPLAY is unset.
func linuxDefaultWaylandSocketExists(xdgRuntimeDir string) bool {
	dir := strings.TrimSpace(xdgRuntimeDir)
	if dir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, "wayland-0"))
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// isLinuxWaylandEnv mirrors GTK3's backend selection order on Linux so that
// GDK_BACKEND fallback lists (e.g. "wayland,x11" without WAYLAND_DISPLAY),
// libwayland's default wayland-0 socket, and forced backends (e.g. "wayland"
// or "x11") match GTK's active display backend.
func isLinuxWaylandEnv(gdkBackend, waylandDisplay, xdgSessionType, display string, hasDefaultWaylandSocket bool) bool {
	hasWayland := strings.TrimSpace(waylandDisplay) != "" || hasDefaultWaylandSocket
	hasX11 := strings.TrimSpace(display) != ""
	if gdk := strings.ToLower(strings.TrimSpace(gdkBackend)); gdk != "" {
		sawWayland := false
		for part := range strings.SplitSeq(gdk, ",") {
			switch strings.TrimSpace(part) {
			case "wayland":
				if hasWayland {
					return true
				}
				sawWayland = true
			case "x11":
				if hasX11 {
					return false
				}
			case "*":
				if hasWayland {
					return true
				}
				if hasX11 {
					return false
				}
				if strings.EqualFold(strings.TrimSpace(xdgSessionType), "wayland") {
					return true
				}
			}
		}
		return sawWayland
	}
	if hasWayland {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(xdgSessionType), "wayland") && !hasX11
}

// selectPlayerFitWorkArea picks the bounding work area for aspect fitting.
// When global window coordinates are unavailable (Linux Wayland reporting
// (0,0)) and multiple displays are connected, it intersects their dimensions
// conservatively so the fitted window stays within whichever monitor currently
// hosts it. Any non-zero window coordinate proves global positioning is active
// and always enables clamping to that monitor's work area.
func selectPlayerFitWorkArea(bounds mygo.Rectangle, areas []mygo.Rectangle, noGlobalPos bool) (workArea mygo.Rectangle, clampPos bool) {
	if len(areas) == 0 {
		return mygo.Rectangle{}, false
	}
	originUnknown := noGlobalPos && bounds.X == 0 && bounds.Y == 0
	if originUnknown && len(areas) > 1 {
		minW, minH := 0, 0
		for _, a := range areas {
			if a.Width <= 0 || a.Height <= 0 {
				continue
			}
			if minW == 0 || a.Width < minW {
				minW = a.Width
			}
			if minH == 0 || a.Height < minH {
				minH = a.Height
			}
		}
		if minW > 0 && minH > 0 {
			return mygo.Rectangle{Width: minW, Height: minH}, false
		}
		return mygo.Rectangle{}, false
	}
	return bestWorkAreaFor(bounds, areas), !originUnknown
}

// fitPlayerWindowBoundsToVideo applies the aspect fit to win. areas are the
// connected displays' work areas: the display that holds the current frame
// bounds the result, and the width is preserved when that display can hold the
// matching height. It reports whether the frame was actually resized.
func fitPlayerWindowBoundsToVideo(win playerFitWindow, areas []mygo.Rectangle, ratio float64) bool {
	return fitPlayerWindowBoundsToVideoWithPositionMode(win, areas, ratio, linuxWaylandNoGlobalBounds())
}

func fitPlayerWindowBoundsToVideoWithPositionMode(win playerFitWindow, areas []mygo.Rectangle, ratio float64, noGlobalPos bool) bool {
	if win.IsFullScreen() || win.IsMaximized() || win.IsMinimized() {
		return false
	}
	bounds := win.Bounds()
	workArea, clampPos := selectPlayerFitWorkArea(bounds, areas, noGlobalPos)
	target, ok := playerWindowAspectFitBounds(bounds, ratio, workArea)
	if !ok {
		return false
	}
	if noGlobalPos && bounds.X == 0 && bounds.Y == 0 {
		// On Wayland global origin is unknown; keep (0,0) and let the compositor
		// position the resized surface cleanly.
		target.X = bounds.X
		target.Y = bounds.Y
	} else if clampPos && workArea.Width > 0 && workArea.Height > 0 {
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
	hasArea := workArea.Width > 0 && workArea.Height > 0

	// Preferred: keep the current width, centre the new height vertically.
	if !hasArea || (bounds.Width >= playerWindowMinWidth && bounds.Width <= workArea.Width) {
		targetH := int(math.Round(float64(bounds.Width) / ratio))
		if targetH >= playerWindowMinHeight && (!hasArea || targetH <= workArea.Height) {
			if math.Abs(float64(targetH-bounds.Height)) <= 1 {
				return bounds, false
			}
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
	if targetW == bounds.Width && math.Abs(float64(targetH-bounds.Height)) <= 1 {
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
