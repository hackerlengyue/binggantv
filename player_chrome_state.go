package main

// playerTransientSurface identifies the single transient overlay the player
// chrome may show at a time. The old chrome tracked this state in independent
// booleans (volumePopoverOpen, videoAdjustOpen, fusionCalOpen, subAdjustMode
// and each MyGo PopoverMenuButton), so two overlays could be open at once and
// interactions fought each other: hover-opening the volume popover closed on
// the next click, clicking the speaker both toggled mute and forced volume
// open, and a newly opened menu could leave picture adjustment stuck behind
// it.
//
// This enum is the single source of truth that makes "at most one surface"
// structural. The zero value is playerSurfaceNone, so an uninitialized
// controller is closed.
type playerTransientSurface int

const (
	// playerSurfaceNone means no transient overlay is open. It is never
	// reported as open by IsOpen.
	playerSurfaceNone playerTransientSurface = iota
	// playerSurfaceVolume is the click-anchored volume popover opened by the
	// speaker button. It carries an explicit mute button inside, and the
	// keyboard mute shortcut remains available while it is open.
	playerSurfaceVolume
	// playerSurfaceSubtitle is the subtitle track menu.
	playerSurfaceSubtitle
	// playerSurfaceEnhance is the video enhancement menu.
	playerSurfaceEnhance
	// playerSurfaceGear is the settings menu.
	playerSurfaceGear
	// playerSurfaceSleep is the sleep-timer menu.
	playerSurfaceSleep
	// playerSurfaceCast is the cast chooser menu.
	playerSurfaceCast
	// playerSurfaceVideoAdjust is the anchored picture-adjustment slider card.
	// It stays open during continuous edits and is dismissible like a menu.
	playerSurfaceVideoAdjust
	// playerSurfaceFusionCal is the modal-like audio/video sync calibration
	// mode. It ends through Save, Cancel or Escape — never through an
	// accidental outside click or window blur.
	playerSurfaceFusionCal
	// playerSurfaceSubAdjust is the subtitle position/size adjustment bar with
	// Save/Cancel. Like fusion calibration it survives outside clicks and
	// window blur so a stray click cannot discard edits.
	playerSurfaceSubAdjust
	// playerSurfaceCanvas is the picture's right-click context menu. The MyGo
	// menu trigger draws and closes the menu itself; the controller owns when
	// it may show, so opening it closes any other surface and window blur,
	// window hide and a source change dismiss it like every other menu.
	playerSurfaceCanvas
)

// String names each surface for debugging and test failures.
func (s playerTransientSurface) String() string {
	switch s {
	case playerSurfaceNone:
		return "playerSurfaceNone"
	case playerSurfaceVolume:
		return "playerSurfaceVolume"
	case playerSurfaceSubtitle:
		return "playerSurfaceSubtitle"
	case playerSurfaceEnhance:
		return "playerSurfaceEnhance"
	case playerSurfaceGear:
		return "playerSurfaceGear"
	case playerSurfaceSleep:
		return "playerSurfaceSleep"
	case playerSurfaceCast:
		return "playerSurfaceCast"
	case playerSurfaceVideoAdjust:
		return "playerSurfaceVideoAdjust"
	case playerSurfaceFusionCal:
		return "playerSurfaceFusionCal"
	case playerSurfaceSubAdjust:
		return "playerSurfaceSubAdjust"
	case playerSurfaceCanvas:
		return "playerSurfaceCanvas"
	default:
		return "playerTransientSurface(unknown)"
	}
}

// isValid reports whether s names a defined surface. Open and Toggle reject
// undefined values so a stray integer cast can never become active, hold the
// chrome visible or steal pointer-wheel input.
func (s playerTransientSurface) isValid() bool {
	return s >= playerSurfaceNone && s <= playerSurfaceCanvas
}

// isSaveCancelMode reports whether s is an editing mode with explicit
// Save/Cancel actions. These modes own the user's pending edits, so an
// accidental outside click or an Alt+Tab blur must not dismiss them; only
// their buttons, Escape, window hide or a source change end them.
func (s playerTransientSurface) isSaveCancelMode() bool {
	return s == playerSurfaceFusionCal || s == playerSurfaceSubAdjust
}

// blocksVideoWheel reports whether s owns pointer-wheel input while open.
// Every overlay is listed explicitly so the root video wheel handler can ask
// the controller instead of re-deriving the rule, and so a future non-blocking
// surface must opt out deliberately. Unknown surfaces fail safe: while any
// unrecognized overlay is active the video must not steal scroll input.
func (s playerTransientSurface) blocksVideoWheel() bool {
	switch s {
	case playerSurfaceNone:
		return false
	case playerSurfaceVolume,
		playerSurfaceSubtitle,
		playerSurfaceEnhance,
		playerSurfaceGear,
		playerSurfaceSleep,
		playerSurfaceCast,
		playerSurfaceVideoAdjust,
		playerSurfaceFusionCal,
		playerSurfaceSubAdjust,
		playerSurfaceCanvas:
		return true
	default:
		return true
	}
}

// playerChromeController is the single owner of the player chrome's transient
// surface state. It is plain UI-thread state: no globals, no timers, no
// rendering dependencies. player_window.go embeds it and drives it from
// pointer/keyboard handlers, and the view reads it back. The zero value is a
// ready-to-use controller with every surface closed and every hold released.
//
// Deliberate rules encoded here:
//   - At most one surface is open. Opening another surface switches from A to
//     B in the same click instead of stacking overlays.
//   - Hover is a chrome-hold input only. Hovering a neighboring dock button
//     must not open, close or switch any surface; only a click does that.
//   - Escape closes one submenu level first, then the root surface, and only
//     an Escape with nothing open may leave fullscreen.
//   - Clicking the video while a dismissible surface is open dismisses it and
//     swallows the click, so the same click never toggles play/pause.
//   - FusionCal and SubAdjust are Save/Cancel modes: outside clicks and window
//     blur leave them running; only their buttons, Escape, window hide or a
//     source change end them.
type playerChromeController struct {
	active        playerTransientSurface
	submenuDepth  int
	lastTrigger   playerTransientSurface
	sliderCapture bool
	dockHover     bool
	hudHover      bool
}

// Active returns the currently open surface, or playerSurfaceNone.
func (c *playerChromeController) Active() playerTransientSurface {
	return c.active
}

// IsOpen reports whether s is the open surface. playerSurfaceNone and
// undefined enum values are never reported open.
func (c *playerChromeController) IsOpen(s playerTransientSurface) bool {
	return s != playerSurfaceNone && s.isValid() && c.active == s
}

// HasActiveSurface reports whether any transient surface is open.
func (c *playerChromeController) HasActiveSurface() bool {
	return c.active != playerSurfaceNone
}

// HasSubmenu reports whether a multi-level menu is deeper than its root.
func (c *playerChromeController) HasSubmenu() bool {
	return c.submenuDepth > 0
}

// SubmenuDepth returns the current menu level above the root surface (0 at the
// root). It is always 0 while no surface is open.
func (c *playerChromeController) SubmenuDepth() int {
	return c.submenuDepth
}

// LastTrigger returns the surface whose trigger most recently opened a
// surface. It is retained across closing so the caller can return focus to the
// right control; window hide and source changes clear it.
func (c *playerChromeController) LastTrigger() playerTransientSurface {
	return c.lastTrigger
}

// SetSubmenuDepth records how many levels above the root a multi-level menu is.
// Negative depths are clamped to 0, and a depth set while nothing is open is
// ignored: a stale depth must never make a later Escape get consumed with no
// visible menu to pop.
func (c *playerChromeController) SetSubmenuDepth(depth int) {
	if depth < 0 || c.active == playerSurfaceNone {
		depth = 0
	}
	c.submenuDepth = depth
}

// Toggle owns the dock button click transition. Clicking the trigger of the
// open surface closes it; clicking another surface's trigger closes the
// previous surface and opens the new one in the same click. In both cases the
// submenu depth returns to the root and a newly opened surface becomes
// lastTrigger. The return values are the new open state and the surface the
// controller switched away from (the just-closed surface when opening).
// Undefined enum values are rejected before any state change: the controller
// stays exactly as it was and reports (false, Active()).
func (c *playerChromeController) Toggle(s playerTransientSurface) (opened bool, prev playerTransientSurface) {
	if !s.isValid() {
		return false, c.active
	}
	prev = c.active
	if s == playerSurfaceNone {
		c.active = playerSurfaceNone
		c.submenuDepth = 0
		return false, prev
	}
	if prev == s {
		c.active = playerSurfaceNone
		c.submenuDepth = 0
		return false, s
	}
	c.active = s
	c.submenuDepth = 0
	c.lastTrigger = s
	return true, prev
}

// Open switches to s. It is idempotent when s is already open (no state change,
// including the submenu depth), switches from the previous surface otherwise,
// and closes the active surface when s is playerSurfaceNone. Undefined enum
// values are rejected before any state change: the controller stays exactly as
// it was and reports (false, Active()).
func (c *playerChromeController) Open(s playerTransientSurface) (changed bool, prev playerTransientSurface) {
	if !s.isValid() {
		return false, c.active
	}
	prev = c.active
	if s == playerSurfaceNone {
		c.active = playerSurfaceNone
		c.submenuDepth = 0
		return prev != playerSurfaceNone, prev
	}
	if prev == s {
		return false, s
	}
	c.active = s
	c.submenuDepth = 0
	c.lastTrigger = s
	return true, prev
}

// Close closes the active surface, resets the submenu depth and returns the
// surface that was closed (playerSurfaceNone if nothing was open).
func (c *playerChromeController) Close() (prev playerTransientSurface) {
	prev = c.active
	c.active = playerSurfaceNone
	c.submenuDepth = 0
	return prev
}

// Escape handles the Escape key in the player window. A submenu level pops
// first and reports no surface to restore. Otherwise the root surface closes
// and is returned as both restoreFocusTo and exitedMode: restoreFocusTo tells
// the caller which trigger regains focus, and exitedMode tells it to run the
// cancel path when the closed surface was FusionCal or SubAdjust. Only when
// nothing is open does Escape report consumed=false, which is what lets the
// fullscreen/window Escape handler run on a second press.
func (c *playerChromeController) Escape() (consumed bool, restoreFocusTo playerTransientSurface, exitedMode playerTransientSurface) {
	if c.submenuDepth > 0 {
		c.submenuDepth--
		return true, playerSurfaceNone, playerSurfaceNone
	}
	if c.active != playerSurfaceNone {
		exited := c.active
		c.active = playerSurfaceNone
		c.submenuDepth = 0
		return true, exited, exited
	}
	return false, playerSurfaceNone, playerSurfaceNone
}

// OutsideClick handles a pointer press that landed outside the open surface.
// With nothing open it consumes nothing, so a plain video click still plays or
// pauses. A Save/Cancel mode ignores the click entirely, but the video click
// is still swallowed. Any other open surface is dismissed, and swallowVideoClick
// mirrors onVideo so the very click that dismisses a popover on the video never
// also toggles playback.
func (c *playerChromeController) OutsideClick(onVideo bool) (dismissed playerTransientSurface, swallowVideoClick bool) {
	switch {
	case c.active == playerSurfaceNone:
		return playerSurfaceNone, false
	case c.active.isSaveCancelMode():
		return playerSurfaceNone, onVideo
	default:
		dismissed = c.active
		c.active = playerSurfaceNone
		c.submenuDepth = 0
		return dismissed, onVideo
	}
}

// SetSliderCapture records that a seek/volume/picture slider is being dragged.
// Captured sliders hold the chrome visible so the bar cannot fade out from
// under the pointer mid-drag.
func (c *playerChromeController) SetSliderCapture(captured bool) {
	c.sliderCapture = captured
}

// SetDockHover records whether the pointer is over the bottom dock. Hover only
// holds the chrome; it never opens, closes or switches a surface.
func (c *playerChromeController) SetDockHover(hovered bool) {
	c.dockHover = hovered
}

// SetHUDHover records whether the pointer is over the channel info HUD. Like
// dock hover it only holds the chrome.
func (c *playerChromeController) SetHUDHover(hovered bool) {
	c.hudHover = hovered
}

// ShouldHoldChrome reports whether the chrome must stay visible: any transient
// surface is open, a slider is captured, or the dock/HUD is hovered.
func (c *playerChromeController) ShouldHoldChrome() bool {
	return c.active != playerSurfaceNone || c.sliderCapture || c.dockHover || c.hudHover
}

// BlocksVideoWheel reports whether the open overlay owns scroll input. When it
// is true the root video wheel handler must not seek or change volume.
func (c *playerChromeController) BlocksVideoWheel() bool {
	return c.active.blocksVideoWheel()
}

// OnWindowBlur handles Alt+Tab and focus loss. It dismisses menus, the volume
// popover and the picture-adjust card and releases slider capture, but leaves
// Save/Cancel modes running so pending edits survive. The submenu depth always
// resets. Pointer-hover flags are left to the view's pointer tracking, which
// refreshes them on the next pointer event.
func (c *playerChromeController) OnWindowBlur() (clearedSurface bool, clearedCapture bool) {
	clearedCapture = c.sliderCapture
	c.sliderCapture = false
	c.submenuDepth = 0
	if c.active != playerSurfaceNone && !c.active.isSaveCancelMode() {
		c.active = playerSurfaceNone
		clearedSurface = true
	}
	return clearedSurface, clearedCapture
}

// OnWindowHide handles the player window going away. It releases every surface
// (including Save/Cancel modes), the submenu depth, slider capture and the
// remembered trigger. It reports whether there was anything to clear.
func (c *playerChromeController) OnWindowHide() (cleared bool) {
	return c.resetAll()
}

// OnSourceChange handles a channel or media switch. Like OnWindowHide it
// releases every surface and hold, because state anchored to the previous
// source must never leak into the new one.
func (c *playerChromeController) OnSourceChange() (cleared bool) {
	return c.resetAll()
}

// resetAll clears every piece of state that must not survive a teardown.
// Pointer-hover flags are not owned by this controller's surface lifecycle and
// are refreshed by the next pointer event, so they stay untouched.
func (c *playerChromeController) resetAll() bool {
	cleared := c.active != playerSurfaceNone || c.submenuDepth > 0 || c.sliderCapture
	c.active = playerSurfaceNone
	c.submenuDepth = 0
	c.sliderCapture = false
	c.lastTrigger = playerSurfaceNone
	return cleared
}
