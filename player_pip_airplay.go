package main

import (
	"errors"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// pipActionOutcome reports which affordance the "迷你小窗 / 画中画" action (the
// gear-menu item and the P shortcut in player_window.go) ended up using.
type pipActionOutcome int

const (
	// pipOutcomeNativeToggled means the native surface started or stopped
	// Picture-in-Picture itself (appleplayer on macOS).
	pipOutcomeNativeToggled pipActionOutcome = iota
	// pipOutcomeFallbackMiniMode means the floating mini window keeps the
	// picture visible instead.
	pipOutcomeFallbackMiniMode
	// pipOutcomeFailed means neither path ran; triggerPlayerPiP returns the
	// surface's error alongside it.
	pipOutcomeFailed
)

// String keeps test failures and logs readable.
func (o pipActionOutcome) String() string {
	switch o {
	case pipOutcomeNativeToggled:
		return "native-toggled"
	case pipOutcomeFallbackMiniMode:
		return "fallback-mini-mode"
	case pipOutcomeFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// triggerPlayerPiP tries native Picture-in-Picture first and falls back to the
// in-app floating mini window when the platform cannot provide it.
//
// The fallback covers every surface without native PiP: libmpv paints into a
// Go bitmap, and appleplayer reports ErrUnsupported before its view is ready.
// A surface that does not report CanPiP yet (still opening, stopped, load
// error) is treated the same way, so the button always produces a visible
// result instead of a dead click.
//
// The only failure path left is TogglePiP returning an error for a ready
// surface that still claims it can enter PiP; that error is returned unchanged
// so the caller can show a toast with the engine's reason.
func triggerPlayerPiP(surf nativePlayerSurface, toggleMiniFallback func()) (outcome pipActionOutcome, err error) {
	if surf != nil && surf.CanPiP() {
		toggleErr := surf.TogglePiP()
		if toggleErr == nil {
			return pipOutcomeNativeToggled, nil
		}
		// PiP was unavailable or stopped being ready during the toggle: keep
		// the picture floating in the mini window instead of failing.
		if errors.Is(toggleErr, errors.ErrUnsupported) || !surf.CanPiP() {
			if toggleMiniFallback == nil {
				return pipOutcomeFailed, toggleErr
			}
			toggleMiniFallback()
			return pipOutcomeFallbackMiniMode, nil
		}
		return pipOutcomeFailed, toggleErr
	}
	if toggleMiniFallback == nil {
		return pipOutcomeFailed, errors.ErrUnsupported
	}
	toggleMiniFallback()
	return pipOutcomeFallbackMiniMode, nil
}

// triggerPlayerAirPlayOrDLNA routes the player's cast button (the pw-cast
// toolbar icon in player_window.go): the platform AirPlay route picker when the
// surface offers one, the app's DLNA modal otherwise.
//
// anchor is in window-relative DIPs and should come from airPlayAnchorRect, so
// a reported-zero toolbar rect still anchors the picker near the cast button.
// The DLNA fallback is also used when the picker reports it could not show
// (for example, no window yet), keeping the button responsive on every path.
func triggerPlayerAirPlayOrDLNA(surf nativePlayerSurface, win *mygo.Window, anchor ui.Rect, openDLNAFallback func()) (usedAirPlay bool) {
	if surf != nil && surf.SupportsAirPlay() && win != nil {
		if surf.ShowAirPlay(win, anchor) {
			return true
		}
	}
	if openDLNAFallback != nil {
		openDLNAFallback()
	}
	return false
}

// Default anchor geometry for the AirPlay route picker. The values mirror the
// pw-cast button built by aptvTopBarIcon (26×22), so a caller that has not
// measured the button yet still anchors the popover at the right place.
const (
	airPlayAnchorMinW = 26
	airPlayAnchorMinH = 22
	// airPlayAnchorInset keeps the unreported-button anchor off the window
	// edge; the cast icon lives at the top-right of the player's top bar.
	airPlayAnchorInset = 8
)

// airPlayAnchorRect normalizes the cast button's rect into a non-empty anchor
// rectangle fully inside the window of winW×winH DIPs.
//
// macOS anchors AVRoutePickerView's popover to this rect in window coordinates.
// A zero, negative, or oversized rect would make the picker originate from a
// window corner or stretch across the whole window, so:
//
//   - a non-positive window size means there is nothing to anchor against and
//     returns the zero rect (the caller should keep the DLNA path for now);
//   - a non-positive or larger-than-window button width/height is replaced by
//     the pw-cast button's default size;
//   - a completely zero button rect is treated as "not measured" and anchors
//     at the top-right corner, where the cast button lives;
//   - the result is clamped into [0,winW]×[0,winH] and is never empty.
func airPlayAnchorRect(winW, winH float32, btnRect ui.Rect) ui.Rect {
	if winW <= 0 || winH <= 0 {
		return ui.Rect{}
	}
	w := btnRect.W
	if w <= 0 || w > winW {
		w = airPlayAnchorMinW
	}
	h := btnRect.H
	if h <= 0 || h > winH {
		h = airPlayAnchorMinH
	}
	// A window narrower than the default button size still gets a full-window
	// anchor instead of one that overflows.
	w = min(w, winW)
	h = min(h, winH)

	x, y := btnRect.X, btnRect.Y
	if btnRect == (ui.Rect{}) {
		x = winW - w - airPlayAnchorInset
		y = airPlayAnchorInset
	}
	x = min(max(x, 0), winW-w)
	y = min(max(y, 0), winH-h)
	return ui.Rect{X: x, Y: y, W: w, H: h}
}
