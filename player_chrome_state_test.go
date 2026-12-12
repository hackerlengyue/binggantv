package main

import (
	"math/rand/v2"
	"testing"
)

// playerChromeTestSurfaces lists every real surface (everything except
// playerSurfaceNone) so tests can prove the single-active-surface invariant
// across the whole enum.
var playerChromeTestSurfaces = [...]playerTransientSurface{
	playerSurfaceVolume,
	playerSurfaceSubtitle,
	playerSurfaceEnhance,
	playerSurfaceGear,
	playerSurfaceSleep,
	playerSurfaceCast,
	playerSurfaceVideoAdjust,
	playerSurfaceFusionCal,
	playerSurfaceSubAdjust,
	playerSurfaceCanvas,
}

// playerChromeTestInvalidSurfaces lists integer values outside the enum that a
// stray cast could produce. No transition may activate them.
var playerChromeTestInvalidSurfaces = [...]playerTransientSurface{
	-1,
	-42,
	playerSurfaceCanvas + 1,
	playerTransientSurface(99),
	playerTransientSurface(1 << 20),
}

// playerChromeTestCheckInvariants asserts the structural guarantees that must
// hold after every action, whether scripted or randomized.
func playerChromeTestCheckInvariants(t *testing.T, c *playerChromeController, step int) {
	t.Helper()
	active := c.Active()
	if c.IsOpen(playerSurfaceNone) {
		t.Fatalf("step %d: playerSurfaceNone reported as open", step)
	}
	known := active == playerSurfaceNone
	openCount := 0
	for _, s := range playerChromeTestSurfaces {
		if active == s {
			known = true
		}
		if c.IsOpen(s) {
			openCount++
		}
	}
	if !known {
		t.Fatalf("step %d: active surface %d is outside the enum", step, int(active))
	}
	if openCount > 1 {
		t.Fatalf("step %d: %d surfaces open at once; single-owner invariant violated: active=%v", step, openCount, active)
	}
	if (openCount == 1) != (active != playerSurfaceNone) {
		t.Fatalf("step %d: active=%v but IsOpen reports %d open surfaces", step, active, openCount)
	}
	if c.HasActiveSurface() != (active != playerSurfaceNone) {
		t.Fatalf("step %d: HasActiveSurface disagrees with Active=%v", step, active)
	}
	if c.SubmenuDepth() < 0 {
		t.Fatalf("step %d: negative submenu depth %d", step, c.SubmenuDepth())
	}
	if c.HasSubmenu() != (c.SubmenuDepth() > 0) {
		t.Fatalf("step %d: HasSubmenu disagrees with submenu depth %d", step, c.SubmenuDepth())
	}
	if c.SubmenuDepth() > 0 && active == playerSurfaceNone {
		t.Fatalf("step %d: submenu depth %d with no root surface open", step, c.SubmenuDepth())
	}
	if active != playerSurfaceNone && c.LastTrigger() != active {
		t.Fatalf("step %d: active=%v but lastTrigger=%v", step, active, c.LastTrigger())
	}
	wantHold := active != playerSurfaceNone || c.sliderCapture || c.dockHover || c.hudHover
	if c.ShouldHoldChrome() != wantHold {
		t.Fatalf("step %d: ShouldHoldChrome=%v, want %v (active=%v capture=%v dock=%v hud=%v)",
			step, c.ShouldHoldChrome(), wantHold, active, c.sliderCapture, c.dockHover, c.hudHover)
	}
	if c.BlocksVideoWheel() != (active != playerSurfaceNone) {
		t.Fatalf("step %d: BlocksVideoWheel=%v with active=%v", step, c.BlocksVideoWheel(), active)
	}
}

// playerChromeTestWantClean asserts the fully reset state shared by window
// hide and source changes.
func playerChromeTestWantClean(t *testing.T, c *playerChromeController, step int, what string) {
	t.Helper()
	if c.HasActiveSurface() {
		t.Fatalf("step %d: %s left active=%v", step, what, c.Active())
	}
	if c.SubmenuDepth() != 0 {
		t.Fatalf("step %d: %s left submenu depth %d", step, what, c.SubmenuDepth())
	}
	if c.sliderCapture {
		t.Fatalf("step %d: %s left slider capture held", step, what)
	}
	if c.LastTrigger() != playerSurfaceNone {
		t.Fatalf("step %d: %s left lastTrigger=%v", step, what, c.LastTrigger())
	}
	if c.BlocksVideoWheel() {
		t.Fatalf("step %d: %s still blocks the video wheel", step, what)
	}
}

func TestPlayerChromeStateZeroValueAndToggle(t *testing.T) {
	var c playerChromeController
	playerChromeTestCheckInvariants(t, &c, 0)
	if c.HasActiveSurface() {
		t.Fatalf("zero value has active surface %v", c.Active())
	}
	if c.HasSubmenu() || c.SubmenuDepth() != 0 {
		t.Fatalf("zero value has submenu state: has=%v depth=%d", c.HasSubmenu(), c.SubmenuDepth())
	}
	if c.LastTrigger() != playerSurfaceNone {
		t.Fatalf("zero value lastTrigger = %v, want none", c.LastTrigger())
	}
	if c.ShouldHoldChrome() {
		t.Fatal("zero value should not hold chrome")
	}
	if c.BlocksVideoWheel() {
		t.Fatal("zero value should not block the video wheel")
	}

	// First click opens the surface.
	opened, prev := c.Toggle(playerSurfaceVolume)
	if !opened || prev != playerSurfaceNone {
		t.Fatalf("first Toggle(volume) = (%v, %v), want (true, none)", opened, prev)
	}
	playerChromeTestCheckInvariants(t, &c, 1)
	if !c.IsOpen(playerSurfaceVolume) || c.Active() != playerSurfaceVolume {
		t.Fatalf("volume not open after Toggle: active=%v", c.Active())
	}
	if !c.ShouldHoldChrome() {
		t.Fatal("an open surface must hold the chrome")
	}
	if !c.BlocksVideoWheel() {
		t.Fatal("an open volume popover must block the video wheel")
	}
	if c.LastTrigger() != playerSurfaceVolume {
		t.Fatalf("lastTrigger = %v, want volume", c.LastTrigger())
	}

	// Second click on the same trigger closes it.
	opened, prev = c.Toggle(playerSurfaceVolume)
	if opened || prev != playerSurfaceVolume {
		t.Fatalf("second Toggle(volume) = (%v, %v), want (false, volume)", opened, prev)
	}
	playerChromeTestCheckInvariants(t, &c, 2)

	// Clicking another trigger switches A→B in a single click: the previous
	// surface closes in the same transition, nothing stacks.
	c.Toggle(playerSurfaceVolume)
	opened, prev = c.Toggle(playerSurfaceSubtitle)
	if !opened || prev != playerSurfaceVolume {
		t.Fatalf("Toggle(volume→subtitle) = (%v, %v), want (true, volume)", opened, prev)
	}
	playerChromeTestCheckInvariants(t, &c, 3)
	if !c.IsOpen(playerSurfaceSubtitle) || c.IsOpen(playerSurfaceVolume) {
		t.Fatalf("A→B switch left volume=%v subtitle=%v", c.IsOpen(playerSurfaceVolume), c.IsOpen(playerSurfaceSubtitle))
	}

	// A switch away from a root with an open submenu resets the depth.
	c.SetSubmenuDepth(2)
	if !c.HasSubmenu() {
		t.Fatal("SetSubmenuDepth(2) did not register")
	}
	opened, prev = c.Toggle(playerSurfaceGear)
	if !opened || prev != playerSurfaceSubtitle {
		t.Fatalf("Toggle(subtitle→gear) = (%v, %v), want (true, subtitle)", opened, prev)
	}
	if c.HasSubmenu() || c.SubmenuDepth() != 0 {
		t.Fatalf("A→B switch kept submenu depth %d, want 0", c.SubmenuDepth())
	}
	playerChromeTestCheckInvariants(t, &c, 4)

	// Toggle(none) is a defensive close, never an "open none".
	opened, prev = c.Toggle(playerSurfaceNone)
	if opened || prev != playerSurfaceGear {
		t.Fatalf("Toggle(none) = (%v, %v), want (false, gear)", opened, prev)
	}
	if c.HasActiveSurface() {
		t.Fatalf("Toggle(none) left active=%v", c.Active())
	}
	// Already closed: same non-open result without state change.
	opened, prev = c.Toggle(playerSurfaceNone)
	if opened || prev != playerSurfaceNone {
		t.Fatalf("Toggle(none) while closed = (%v, %v), want (false, none)", opened, prev)
	}
	playerChromeTestCheckInvariants(t, &c, 5)
}

func TestPlayerChromeStateOpenIsIdempotentAndSwitches(t *testing.T) {
	var c playerChromeController
	changed, prev := c.Open(playerSurfaceGear)
	if !changed || prev != playerSurfaceNone {
		t.Fatalf("first Open(gear) = (%v, %v), want (true, none)", changed, prev)
	}
	playerChromeTestCheckInvariants(t, &c, 1)

	// Re-opening the active surface is a no-op, including menu depth.
	c.SetSubmenuDepth(2)
	changed, prev = c.Open(playerSurfaceGear)
	if changed || prev != playerSurfaceGear {
		t.Fatalf("idempotent Open(gear) = (%v, %v), want (false, gear)", changed, prev)
	}
	if c.SubmenuDepth() != 2 {
		t.Fatalf("idempotent Open reset submenu depth to %d, want 2", c.SubmenuDepth())
	}

	// Opening a different surface switches and resets depth in one step.
	changed, prev = c.Open(playerSurfaceSleep)
	if !changed || prev != playerSurfaceGear {
		t.Fatalf("Open(gear→sleep) = (%v, %v), want (true, gear)", changed, prev)
	}
	if !c.IsOpen(playerSurfaceSleep) || c.HasSubmenu() {
		t.Fatalf("Open(sleep) left active=%v depth=%d", c.Active(), c.SubmenuDepth())
	}
	if c.LastTrigger() != playerSurfaceSleep {
		t.Fatalf("lastTrigger = %v, want sleep", c.LastTrigger())
	}
	playerChromeTestCheckInvariants(t, &c, 2)

	// Open(none) closes the active surface and reports it.
	changed, prev = c.Open(playerSurfaceNone)
	if !changed || prev != playerSurfaceSleep {
		t.Fatalf("Open(none) = (%v, %v), want (true, sleep)", changed, prev)
	}
	if c.HasActiveSurface() {
		t.Fatalf("Open(none) left active=%v", c.Active())
	}
	changed, prev = c.Open(playerSurfaceNone)
	if changed || prev != playerSurfaceNone {
		t.Fatalf("Open(none) while closed = (%v, %v), want (false, none)", changed, prev)
	}

	// Idempotent Open also leaves an open Save/Cancel mode and its depth
	// untouched, and Open(none) still ends it programmatically.
	c.Open(playerSurfaceFusionCal)
	c.SetSubmenuDepth(1)
	changed, prev = c.Open(playerSurfaceFusionCal)
	if changed || prev != playerSurfaceFusionCal || c.SubmenuDepth() != 1 {
		t.Fatalf("idempotent Open(fusion) = (%v, %v, depth=%d), want (false, fusion, depth=1)",
			changed, prev, c.SubmenuDepth())
	}
	changed, prev = c.Open(playerSurfaceNone)
	if !changed || prev != playerSurfaceFusionCal {
		t.Fatalf("Open(none) over fusion = (%v, %v), want (true, fusion)", changed, prev)
	}
	playerChromeTestCheckInvariants(t, &c, 3)
}

func TestPlayerChromeStateHoverNeverOpensOrClosesSurfaces(t *testing.T) {
	var c playerChromeController

	// Hover with nothing open must not open a surface; only a click owns them.
	c.SetDockHover(true)
	c.SetHUDHover(true)
	if c.HasActiveSurface() {
		t.Fatalf("hover opened surface %v without a click", c.Active())
	}
	if !c.ShouldHoldChrome() {
		t.Fatal("hover should still hold the chrome visible")
	}
	c.SetDockHover(false)
	if !c.ShouldHoldChrome() {
		t.Fatal("HUD hover should still hold the chrome after dock hover ends")
	}
	c.SetHUDHover(false)
	if c.ShouldHoldChrome() {
		t.Fatal("chrome should be free to fade once all hover ends")
	}

	// Hover churn while the volume popover is open must not close it or open
	// a neighboring menu, and must not disturb an open submenu.
	c.Toggle(playerSurfaceVolume)
	c.SetSubmenuDepth(1)
	c.SetDockHover(true)
	c.SetHUDHover(true)
	c.SetDockHover(false)
	c.SetHUDHover(false)
	c.SetHUDHover(true)
	c.SetDockHover(true)
	if !c.IsOpen(playerSurfaceVolume) {
		t.Fatalf("hover churn closed the volume popover: active=%v", c.Active())
	}
	if c.SubmenuDepth() != 1 {
		t.Fatalf("hover churn changed submenu depth to %d, want 1", c.SubmenuDepth())
	}
	for _, s := range playerChromeTestSurfaces {
		if s != playerSurfaceVolume && c.IsOpen(s) {
			t.Fatalf("hover opened neighboring surface %v", s)
		}
	}
	playerChromeTestCheckInvariants(t, &c, 1)

	// Releasing all hover leaves the surface exactly as it was.
	c.SetDockHover(false)
	c.SetHUDHover(false)
	if !c.IsOpen(playerSurfaceVolume) || c.SubmenuDepth() != 1 {
		t.Fatalf("ending hover changed surface state: active=%v depth=%d", c.Active(), c.SubmenuDepth())
	}
}

func TestPlayerChromeStateEscapePopsSubmenuBeforeSurface(t *testing.T) {
	var c playerChromeController

	// With nothing open Escape is not consumed, so fullscreen handling runs.
	consumed, restoreFocusTo, exitedMode := c.Escape()
	if consumed || restoreFocusTo != playerSurfaceNone || exitedMode != playerSurfaceNone {
		t.Fatalf("idle Escape = (%v, %v, %v), want (false, none, none)", consumed, restoreFocusTo, exitedMode)
	}

	c.Open(playerSurfaceSubtitle)
	c.SetSubmenuDepth(2)
	if !c.HasSubmenu() {
		t.Fatal("SetSubmenuDepth(2) did not register")
	}

	// First Escape pops one menu level and leaves the root surface open.
	consumed, restoreFocusTo, exitedMode = c.Escape()
	if !consumed || restoreFocusTo != playerSurfaceNone || exitedMode != playerSurfaceNone {
		t.Fatalf("submenu Escape = (%v, %v, %v), want (true, none, none)", consumed, restoreFocusTo, exitedMode)
	}
	if !c.IsOpen(playerSurfaceSubtitle) || c.SubmenuDepth() != 1 {
		t.Fatalf("after submenu Escape: active=%v depth=%d, want subtitle depth 1", c.Active(), c.SubmenuDepth())
	}

	// Second Escape pops the last level; the root is still open.
	consumed, restoreFocusTo, exitedMode = c.Escape()
	if !consumed || restoreFocusTo != playerSurfaceNone || exitedMode != playerSurfaceNone {
		t.Fatalf("last submenu Escape = (%v, %v, %v), want (true, none, none)", consumed, restoreFocusTo, exitedMode)
	}
	if !c.IsOpen(playerSurfaceSubtitle) || c.HasSubmenu() {
		t.Fatalf("after last submenu Escape: active=%v depth=%d", c.Active(), c.SubmenuDepth())
	}

	// Third Escape closes the root and reports both the focus target and the
	// mode to exit; it is consumed, so fullscreen must not also exit.
	consumed, restoreFocusTo, exitedMode = c.Escape()
	if !consumed || restoreFocusTo != playerSurfaceSubtitle || exitedMode != playerSurfaceSubtitle {
		t.Fatalf("root Escape = (%v, %v, %v), want (true, subtitle, subtitle)", consumed, restoreFocusTo, exitedMode)
	}
	if c.HasActiveSurface() || c.HasSubmenu() {
		t.Fatalf("root Escape left active=%v depth=%d", c.Active(), c.SubmenuDepth())
	}
	playerChromeTestCheckInvariants(t, &c, 1)

	// The next Escape is free for the fullscreen/window handler.
	consumed, restoreFocusTo, exitedMode = c.Escape()
	if consumed || restoreFocusTo != playerSurfaceNone || exitedMode != playerSurfaceNone {
		t.Fatalf("post-close Escape = (%v, %v, %v), want (false, none, none)", consumed, restoreFocusTo, exitedMode)
	}

	// Save/Cancel modes come back as exitedMode so the caller can run cancel.
	for _, mode := range []playerTransientSurface{playerSurfaceFusionCal, playerSurfaceSubAdjust} {
		var m playerChromeController
		m.Open(mode)
		consumed, restoreFocusTo, exitedMode = m.Escape()
		if !consumed || restoreFocusTo != mode || exitedMode != mode {
			t.Fatalf("Escape(%v) = (%v, %v, %v), want (true, %v, %v)",
				mode, consumed, restoreFocusTo, exitedMode, mode, mode)
		}
		if m.HasActiveSurface() {
			t.Fatalf("Escape(%v) left active=%v", mode, m.Active())
		}
	}

	// Depth is clamped both ways so a stale count cannot eat Escape presses.
	c.SetSubmenuDepth(3) // no surface open: ignored
	if c.HasSubmenu() {
		t.Fatalf("depth 3 registered with no open surface: %d", c.SubmenuDepth())
	}
	c.Open(playerSurfaceGear)
	c.SetSubmenuDepth(-1)
	if c.HasSubmenu() {
		t.Fatalf("negative depth registered: %d", c.SubmenuDepth())
	}
	c.SetSubmenuDepth(4)
	if c.SubmenuDepth() != 4 {
		t.Fatalf("depth 4 = %d, want 4", c.SubmenuDepth())
	}
	c.Close()
	if c.HasSubmenu() {
		t.Fatalf("Close left depth %d, want 0", c.SubmenuDepth())
	}
}

func TestPlayerChromeStateOutsideClickDismissal(t *testing.T) {
	var c playerChromeController

	// Nothing open: a video click is a normal play/pause click, never swallowed.
	if dismissed, swallow := c.OutsideClick(true); dismissed != playerSurfaceNone || swallow {
		t.Fatalf("idle video OutsideClick = (%v, %v), want (none, false)", dismissed, swallow)
	}
	if dismissed, swallow := c.OutsideClick(false); dismissed != playerSurfaceNone || swallow {
		t.Fatalf("idle chrome OutsideClick = (%v, %v), want (none, false)", dismissed, swallow)
	}

	// Every dismissible surface closes on an outside click. A click on the
	// video is swallowed so dismissal never toggles play/pause; a click on
	// chrome has no video action to swallow.
	dismissible := []playerTransientSurface{
		playerSurfaceVolume,
		playerSurfaceSubtitle,
		playerSurfaceEnhance,
		playerSurfaceGear,
		playerSurfaceSleep,
		playerSurfaceCast,
		playerSurfaceVideoAdjust,
	}
	for _, s := range dismissible {
		c.Open(s)
		c.SetSubmenuDepth(1)
		dismissed, swallow := c.OutsideClick(true)
		if dismissed != s || !swallow {
			t.Fatalf("video OutsideClick(%v) = (%v, %v), want (%v, true)", s, dismissed, swallow, s)
		}
		if c.HasActiveSurface() || c.HasSubmenu() {
			t.Fatalf("video OutsideClick(%v) left active=%v depth=%d", s, c.Active(), c.SubmenuDepth())
		}
		playerChromeTestCheckInvariants(t, &c, 1)

		c.Open(s)
		dismissed, swallow = c.OutsideClick(false)
		if dismissed != s || swallow {
			t.Fatalf("chrome OutsideClick(%v) = (%v, %v), want (%v, false)", s, dismissed, swallow, s)
		}
		if c.HasActiveSurface() {
			t.Fatalf("chrome OutsideClick(%v) left active=%v", s, c.Active())
		}
		playerChromeTestCheckInvariants(t, &c, 2)
	}
}

func TestPlayerChromeStateOutsideClickPreservesSaveCancelModes(t *testing.T) {
	for _, mode := range []playerTransientSurface{playerSurfaceFusionCal, playerSurfaceSubAdjust} {
		var c playerChromeController
		c.Open(mode)

		// Repeated outside clicks must not discard pending edits. Video clicks
		// are still swallowed; chrome clicks are not.
		for i := 0; i < 3; i++ {
			dismissed, swallow := c.OutsideClick(true)
			if dismissed != playerSurfaceNone || !swallow {
				t.Fatalf("%v video OutsideClick #%d = (%v, %v), want (none, true)", mode, i, dismissed, swallow)
			}
			if !c.IsOpen(mode) {
				t.Fatalf("%v dismissed by video click #%d", mode, i)
			}
			dismissed, swallow = c.OutsideClick(false)
			if dismissed != playerSurfaceNone || swallow {
				t.Fatalf("%v chrome OutsideClick #%d = (%v, %v), want (none, false)", mode, i, dismissed, swallow)
			}
			if !c.IsOpen(mode) {
				t.Fatalf("%v dismissed by chrome click #%d", mode, i)
			}
		}
		playerChromeTestCheckInvariants(t, &c, 1)

		// Escape still ends the mode and reports it for the cancel path.
		consumed, restoreFocusTo, exitedMode := c.Escape()
		if !consumed || restoreFocusTo != mode || exitedMode != mode {
			t.Fatalf("Escape after outside clicks = (%v, %v, %v), want (true, %v, %v)",
				consumed, restoreFocusTo, exitedMode, mode, mode)
		}
		if c.HasActiveSurface() {
			t.Fatalf("Escape left %v open", c.Active())
		}
	}
}

func TestPlayerChromeStateShouldHoldChrome(t *testing.T) {
	var c playerChromeController
	if c.ShouldHoldChrome() {
		t.Fatal("idle chrome should be free to fade")
	}

	// Every hold source keeps the chrome visible on its own.
	c.SetSliderCapture(true)
	if !c.ShouldHoldChrome() {
		t.Fatal("slider capture should hold the chrome")
	}
	c.SetSliderCapture(false)
	if c.ShouldHoldChrome() {
		t.Fatal("released slider capture should not hold the chrome")
	}

	c.SetDockHover(true)
	if !c.ShouldHoldChrome() {
		t.Fatal("dock hover should hold the chrome")
	}
	c.SetDockHover(false)

	c.SetHUDHover(true)
	if !c.ShouldHoldChrome() {
		t.Fatal("HUD hover should hold the chrome")
	}
	c.SetHUDHover(false)
	if c.ShouldHoldChrome() {
		t.Fatal("chrome should be free to fade with no hold source")
	}

	// An open surface holds the chrome even with no pointer or capture hold.
	c.Toggle(playerSurfaceVolume)
	if !c.ShouldHoldChrome() {
		t.Fatal("open volume surface should hold the chrome")
	}
	c.Toggle(playerSurfaceVolume)
	if c.ShouldHoldChrome() {
		t.Fatal("closed volume surface should release the chrome")
	}

	// Save/Cancel modes hold too.
	c.Open(playerSurfaceFusionCal)
	if !c.ShouldHoldChrome() {
		t.Fatal("fusion calibration should hold the chrome")
	}
	c.Close()
	if c.ShouldHoldChrome() {
		t.Fatal("closed fusion calibration should release the chrome")
	}

	// Idle transition: releasing hold sources one at a time keeps the chrome
	// visible until the last one goes away.
	c.Toggle(playerSurfaceGear)
	c.SetSliderCapture(true)
	c.SetDockHover(true)
	c.SetHUDHover(true)
	releases := []struct {
		name    string
		release func()
	}{
		{"surface", func() { c.Close() }},
		{"slider", func() { c.SetSliderCapture(false) }},
		{"dock", func() { c.SetDockHover(false) }},
		{"hud", func() { c.SetHUDHover(false) }},
	}
	for i, rel := range releases {
		rel.release()
		want := i != len(releases)-1
		if c.ShouldHoldChrome() != want {
			t.Fatalf("after releasing %s hold should be %v, got %v", rel.name, want, c.ShouldHoldChrome())
		}
	}
	playerChromeTestCheckInvariants(t, &c, 1)
}

func TestPlayerChromeStateBlocksVideoWheel(t *testing.T) {
	var c playerChromeController
	if c.BlocksVideoWheel() {
		t.Fatal("idle player must leave wheel input to the video")
	}
	for _, s := range playerChromeTestSurfaces {
		c.Open(s)
		if !c.BlocksVideoWheel() {
			t.Fatalf("%v open must block the video wheel", s)
		}
		c.Close()
		if c.BlocksVideoWheel() {
			t.Fatalf("closed %v still blocks the video wheel", s)
		}
	}

	// The picture-adjust card is the scroll-card case that used to leak wheel
	// events to the root video handler.
	c.Open(playerSurfaceVideoAdjust)
	if !c.BlocksVideoWheel() {
		t.Fatal("open picture adjustment must block the video wheel")
	}
	c.SetSubmenuDepth(1)
	if !c.BlocksVideoWheel() {
		t.Fatal("submenu depth must not change wheel ownership")
	}
	playerChromeTestCheckInvariants(t, &c, 1)
}

func TestPlayerChromeStateWindowBlur(t *testing.T) {
	// Blur dismisses a dismissible surface, releases capture and resets depth,
	// while hover flags (owned by pointer tracking) stay as they were.
	var c playerChromeController
	c.Open(playerSurfaceVolume)
	c.SetSubmenuDepth(1)
	c.SetSliderCapture(true)
	c.SetDockHover(true)
	clearedSurface, clearedCapture := c.OnWindowBlur()
	if !clearedSurface || !clearedCapture {
		t.Fatalf("blur = (%v, %v), want (true, true)", clearedSurface, clearedCapture)
	}
	if c.HasActiveSurface() || c.HasSubmenu() {
		t.Fatalf("blur left active=%v depth=%d", c.Active(), c.SubmenuDepth())
	}
	if !c.ShouldHoldChrome() {
		t.Fatal("blur should leave the dock hover hold in place")
	}
	c.SetDockHover(false)
	if c.ShouldHoldChrome() {
		t.Fatal("chrome should be free to fade after hover ends")
	}

	// Clean blur reports nothing cleared.
	clearedSurface, clearedCapture = c.OnWindowBlur()
	if clearedSurface || clearedCapture {
		t.Fatalf("clean blur = (%v, %v), want (false, false)", clearedSurface, clearedCapture)
	}

	// Blur dismisses every dismissible surface but preserves Save/Cancel modes.
	for _, s := range playerChromeTestSurfaces {
		var m playerChromeController
		m.Open(s)
		m.SetSubmenuDepth(2)
		m.SetSliderCapture(true)
		clearedSurface, clearedCapture = m.OnWindowBlur()
		if clearedCapture != true {
			t.Fatalf("blur(%v) clearedCapture = %v, want true", s, clearedCapture)
		}
		if wantCleared := !s.isSaveCancelMode(); clearedSurface != wantCleared {
			t.Fatalf("blur(%v) clearedSurface = %v, want %v", s, clearedSurface, wantCleared)
		}
		if m.HasSubmenu() {
			t.Fatalf("blur(%v) left submenu depth %d", s, m.SubmenuDepth())
		}
		if s.isSaveCancelMode() {
			if !m.IsOpen(s) {
				t.Fatalf("blur(%v) dismissed a Save/Cancel mode", s)
			}
			if !m.ShouldHoldChrome() {
				t.Fatalf("blur(%v) released the chrome hold for a mode still open", s)
			}
		} else if m.HasActiveSurface() {
			t.Fatalf("blur(%v) left active=%v", s, m.Active())
		}
		playerChromeTestCheckInvariants(t, &m, 1)
	}
}

func TestPlayerChromeStateWindowHideClearsEverything(t *testing.T) {
	// Hiding the window clears every surface, including modes that survive a
	// blur, plus depth, capture and the remembered trigger.
	for _, s := range playerChromeTestSurfaces {
		var c playerChromeController
		c.Open(s)
		c.SetSubmenuDepth(2)
		c.SetSliderCapture(true)
		if !c.OnWindowHide() {
			t.Fatalf("OnWindowHide(%v) reported nothing cleared", s)
		}
		playerChromeTestWantClean(t, &c, 1, "OnWindowHide after "+s.String())
		playerChromeTestCheckInvariants(t, &c, 2)

		// Second hide is a no-op on already-clean state.
		if c.OnWindowHide() {
			t.Fatalf("OnWindowHide(%v) reported a clear on clean state", s)
		}
	}

	// Capture alone counts as something to clear.
	var c playerChromeController
	c.SetSliderCapture(true)
	if !c.OnWindowHide() {
		t.Fatal("OnWindowHide did not report clearing slider capture")
	}
	if c.ShouldHoldChrome() {
		t.Fatal("OnWindowHide left a capture hold")
	}

	// An open surface alone likewise.
	c.Open(playerSurfaceGear)
	if !c.OnWindowHide() {
		t.Fatal("OnWindowHide did not report clearing the surface")
	}
	if c.OnWindowHide() {
		t.Fatal("OnWindowHide reported a clear twice")
	}
}

func TestPlayerChromeStateSourceChangeClearsEverything(t *testing.T) {
	var c playerChromeController
	c.Open(playerSurfaceSubAdjust)
	c.SetSubmenuDepth(1)
	c.SetSliderCapture(true)
	if !c.OnSourceChange() {
		t.Fatal("OnSourceChange reported nothing cleared")
	}
	playerChromeTestWantClean(t, &c, 1, "OnSourceChange")
	playerChromeTestCheckInvariants(t, &c, 2)
	if c.OnSourceChange() {
		t.Fatal("clean OnSourceChange reported a clear")
	}

	// Hover is pointer state, not source state: a source change with only a
	// hover hold has nothing to clear and leaves the hold for the view's
	// pointer tracking.
	c.SetDockHover(true)
	if c.OnSourceChange() {
		t.Fatal("OnSourceChange reported clearing pointer hover")
	}
	if !c.ShouldHoldChrome() {
		t.Fatal("OnSourceChange dropped the pointer hover hold")
	}
	c.SetDockHover(false)
}

func TestPlayerChromeStateSurfaceNames(t *testing.T) {
	cases := []struct {
		surface playerTransientSurface
		name    string
	}{
		{playerSurfaceNone, "playerSurfaceNone"},
		{playerSurfaceVolume, "playerSurfaceVolume"},
		{playerSurfaceSubtitle, "playerSurfaceSubtitle"},
		{playerSurfaceEnhance, "playerSurfaceEnhance"},
		{playerSurfaceGear, "playerSurfaceGear"},
		{playerSurfaceSleep, "playerSurfaceSleep"},
		{playerSurfaceCast, "playerSurfaceCast"},
		{playerSurfaceVideoAdjust, "playerSurfaceVideoAdjust"},
		{playerSurfaceFusionCal, "playerSurfaceFusionCal"},
		{playerSurfaceSubAdjust, "playerSurfaceSubAdjust"},
		{playerSurfaceCanvas, "playerSurfaceCanvas"},
		{playerTransientSurface(99), "playerTransientSurface(unknown)"},
	}
	for _, tc := range cases {
		if got := tc.surface.String(); got != tc.name {
			t.Fatalf("playerTransientSurface(%d).String() = %q, want %q", int(tc.surface), got, tc.name)
		}
	}
}

// TestPlayerChromeStateRejectsUndefinedSurfaces proves a stray integer cast can
// never open a surface: undefined enum values are complete no-ops in every
// controller state, so they cannot hold the chrome visible, steal wheel input
// or consume Escape.
func TestPlayerChromeStateRejectsUndefinedSurfaces(t *testing.T) {
	for _, s := range playerChromeTestInvalidSurfaces {
		// Idle zero-value controller: nothing opens, nothing holds, and Escape
		// still reaches the fullscreen/window handler.
		var idle playerChromeController
		if idle.IsOpen(s) {
			t.Fatalf("IsOpen(%d) = true on idle controller", int(s))
		}
		if opened, prev := idle.Toggle(s); opened || prev != playerSurfaceNone {
			t.Fatalf("idle Toggle(%d) = (%v, %v), want (false, none)", int(s), opened, prev)
		}
		if changed, prev := idle.Open(s); changed || prev != playerSurfaceNone {
			t.Fatalf("idle Open(%d) = (%v, %v), want (false, none)", int(s), changed, prev)
		}
		if idle.HasActiveSurface() || idle.ShouldHoldChrome() || idle.BlocksVideoWheel() {
			t.Fatalf("idle Open/Toggle(%d) changed state: active=%v hold=%v wheel=%v",
				int(s), idle.Active(), idle.ShouldHoldChrome(), idle.BlocksVideoWheel())
		}
		if consumed, restoreFocusTo, exitedMode := idle.Escape(); consumed ||
			restoreFocusTo != playerSurfaceNone || exitedMode != playerSurfaceNone {
			t.Fatalf("idle Escape after %d = (%v, %v, %v), want (false, none, none)",
				int(s), consumed, restoreFocusTo, exitedMode)
		}
		playerChromeTestCheckInvariants(t, &idle, 0)

		// With a surface open, a submenu raised and a slider captured, undefined
		// values must leave every piece of state exactly as it was.
		var c playerChromeController
		c.Toggle(playerSurfaceGear)
		c.SetSubmenuDepth(2)
		c.SetSliderCapture(true)
		if c.IsOpen(s) {
			t.Fatalf("IsOpen(%d) = true with gear open", int(s))
		}
		if opened, prev := c.Toggle(s); opened || prev != playerSurfaceGear {
			t.Fatalf("Toggle(%d) over gear = (%v, %v), want (false, gear)", int(s), opened, prev)
		}
		if c.Active() != playerSurfaceGear || c.SubmenuDepth() != 2 ||
			c.LastTrigger() != playerSurfaceGear || !c.sliderCapture {
			t.Fatalf("Toggle(%d) touched open state: active=%v depth=%d trigger=%v capture=%v",
				int(s), c.Active(), c.SubmenuDepth(), c.LastTrigger(), c.sliderCapture)
		}
		if changed, prev := c.Open(s); changed || prev != playerSurfaceGear {
			t.Fatalf("Open(%d) over gear = (%v, %v), want (false, gear)", int(s), changed, prev)
		}
		if c.Active() != playerSurfaceGear || c.SubmenuDepth() != 2 ||
			c.LastTrigger() != playerSurfaceGear || !c.sliderCapture {
			t.Fatalf("Open(%d) touched open state: active=%v depth=%d trigger=%v capture=%v",
				int(s), c.Active(), c.SubmenuDepth(), c.LastTrigger(), c.sliderCapture)
		}
		if !c.ShouldHoldChrome() || !c.BlocksVideoWheel() {
			t.Fatalf("Open/Toggle(%d) dropped hold=%v wheel=%v",
				int(s), c.ShouldHoldChrome(), c.BlocksVideoWheel())
		}
		playerChromeTestCheckInvariants(t, &c, 1)

		// Idle-but-dirty controller: lastTrigger survives a close, and undefined
		// values must neither clear nor overwrite it.
		var dirty playerChromeController
		dirty.Toggle(playerSurfaceVolume)
		dirty.Toggle(playerSurfaceVolume)
		if dirty.LastTrigger() != playerSurfaceVolume {
			t.Fatalf("setup: lastTrigger = %v, want volume", dirty.LastTrigger())
		}
		dirty.Open(s)
		dirty.Toggle(s)
		if dirty.HasActiveSurface() || dirty.LastTrigger() != playerSurfaceVolume {
			t.Fatalf("idle Open/Toggle(%d) touched state: active=%v trigger=%v",
				int(s), dirty.Active(), dirty.LastTrigger())
		}
		// Rejecting the value must not wedge the controller: the next real
		// trigger still works.
		if opened, _ := dirty.Toggle(playerSurfaceSleep); !opened || dirty.Active() != playerSurfaceSleep {
			t.Fatalf("controller unusable after rejecting %d: active=%v", int(s), dirty.Active())
		}
	}
}

// TestPlayerChromeStateRandomizedInvariants drives the controller through
// arbitrary action sequences and checks the single-active-surface and
// clean-reset invariants against a deterministic model of each method's
// contract after every step.
func TestPlayerChromeStateRandomizedInvariants(t *testing.T) {
	const (
		actToggle = iota
		actOpen
		actClose
		actEscape
		actOutsideClick
		actSetDepth
		actSetCapture
		actSetDockHover
		actSetHUDHover
		actBlur
		actHide
		actSourceChange
		actReadOnly
		actCount
	)

	rng := rand.New(rand.NewPCG(0x5eedc0de, 0x0badf00d))
	choices := make([]playerTransientSurface, 0, len(playerChromeTestSurfaces)+len(playerChromeTestInvalidSurfaces)+1)
	choices = append(choices, playerSurfaceNone)
	choices = append(choices, playerChromeTestSurfaces[:]...)
	// Undefined enum values are driven through Toggle/Open too: they must be
	// complete no-ops rather than opportunities to poison the controller.
	choices = append(choices, playerChromeTestInvalidSurfaces[:]...)

	var c playerChromeController
	for step := 0; step < 20000; step++ {
		before := c.Active()
		depthBefore := c.SubmenuDepth()
		triggerBefore := c.LastTrigger()
		captureBefore := c.sliderCapture

		switch rng.IntN(actCount) {
		case actToggle:
			s := choices[rng.IntN(len(choices))]
			opened, prev := c.Toggle(s)
			if prev != before {
				t.Fatalf("step %d: Toggle(%v) prev = %v, want %v", step, s, prev, before)
			}
			switch {
			case !s.isValid():
				if opened {
					t.Fatalf("step %d: Toggle(%v) on undefined surface reported opened", step, s)
				}
				if c.Active() != before || c.SubmenuDepth() != depthBefore || c.LastTrigger() != triggerBefore {
					t.Fatalf("step %d: Toggle(%v) on undefined surface changed state: active=%v depth=%d trigger=%v, want %v depth=%d trigger=%v",
						step, s, c.Active(), c.SubmenuDepth(), c.LastTrigger(), before, depthBefore, triggerBefore)
				}
			case s == playerSurfaceNone:
				if opened {
					t.Fatalf("step %d: Toggle(none) reported opened", step)
				}
				if c.HasActiveSurface() {
					t.Fatalf("step %d: Toggle(none) left active=%v", step, c.Active())
				}
			case before == s:
				if opened {
					t.Fatalf("step %d: closing Toggle(%v) reported opened", step, s)
				}
				if c.HasActiveSurface() {
					t.Fatalf("step %d: closing Toggle(%v) left active=%v", step, s, c.Active())
				}
			default:
				if !opened {
					t.Fatalf("step %d: opening Toggle(%v) reported closed", step, s)
				}
				if c.Active() != s {
					t.Fatalf("step %d: Toggle(%v) left active=%v", step, s, c.Active())
				}
				if c.SubmenuDepth() != 0 {
					t.Fatalf("step %d: Toggle(%v) left depth %d, want 0", step, s, c.SubmenuDepth())
				}
			}
		case actOpen:
			s := choices[rng.IntN(len(choices))]
			changed, prev := c.Open(s)
			if prev != before {
				t.Fatalf("step %d: Open(%v) prev = %v, want %v", step, s, prev, before)
			}
			switch {
			case !s.isValid():
				if changed {
					t.Fatalf("step %d: Open(%v) on undefined surface reported changed", step, s)
				}
				if c.Active() != before || c.SubmenuDepth() != depthBefore || c.LastTrigger() != triggerBefore {
					t.Fatalf("step %d: Open(%v) on undefined surface changed state: active=%v depth=%d trigger=%v, want %v depth=%d trigger=%v",
						step, s, c.Active(), c.SubmenuDepth(), c.LastTrigger(), before, depthBefore, triggerBefore)
				}
			case s == playerSurfaceNone:
				if changed != (before != playerSurfaceNone) {
					t.Fatalf("step %d: Open(none) changed = %v with active=%v", step, changed, before)
				}
				if c.HasActiveSurface() || c.HasSubmenu() {
					t.Fatalf("step %d: Open(none) left active=%v depth=%d", step, c.Active(), c.SubmenuDepth())
				}
			case before == s:
				if changed {
					t.Fatalf("step %d: idempotent Open(%v) reported changed", step, s)
				}
				if c.Active() != s || c.SubmenuDepth() != depthBefore {
					t.Fatalf("step %d: idempotent Open(%v) changed state: active=%v depth=%d want depth=%d",
						step, s, c.Active(), c.SubmenuDepth(), depthBefore)
				}
			default:
				if !changed {
					t.Fatalf("step %d: switching Open(%v) reported unchanged", step, s)
				}
				if c.Active() != s || c.SubmenuDepth() != 0 {
					t.Fatalf("step %d: Open(%v) left active=%v depth=%d", step, s, c.Active(), c.SubmenuDepth())
				}
			}
		case actClose:
			prev := c.Close()
			if prev != before {
				t.Fatalf("step %d: Close() = %v, want %v", step, prev, before)
			}
			if c.HasActiveSurface() || c.HasSubmenu() {
				t.Fatalf("step %d: Close left active=%v depth=%d", step, c.Active(), c.SubmenuDepth())
			}
		case actEscape:
			consumed, restoreFocusTo, exitedMode := c.Escape()
			switch {
			case depthBefore > 0:
				if !consumed || restoreFocusTo != playerSurfaceNone || exitedMode != playerSurfaceNone {
					t.Fatalf("step %d: submenu Escape = (%v, %v, %v), want (true, none, none)",
						step, consumed, restoreFocusTo, exitedMode)
				}
				if c.Active() != before || c.SubmenuDepth() != depthBefore-1 {
					t.Fatalf("step %d: submenu Escape left active=%v depth=%d, want %v depth=%d",
						step, c.Active(), c.SubmenuDepth(), before, depthBefore-1)
				}
			case before != playerSurfaceNone:
				if !consumed || restoreFocusTo != before || exitedMode != before {
					t.Fatalf("step %d: root Escape = (%v, %v, %v), want (true, %v, %v)",
						step, consumed, restoreFocusTo, exitedMode, before, before)
				}
				if c.HasActiveSurface() || c.HasSubmenu() {
					t.Fatalf("step %d: root Escape left active=%v depth=%d", step, c.Active(), c.SubmenuDepth())
				}
			default:
				if consumed || restoreFocusTo != playerSurfaceNone || exitedMode != playerSurfaceNone {
					t.Fatalf("step %d: idle Escape = (%v, %v, %v), want (false, none, none)",
						step, consumed, restoreFocusTo, exitedMode)
				}
			}
		case actOutsideClick:
			onVideo := rng.IntN(2) == 0
			dismissed, swallow := c.OutsideClick(onVideo)
			switch {
			case before == playerSurfaceNone:
				if dismissed != playerSurfaceNone || swallow {
					t.Fatalf("step %d: idle OutsideClick(video=%v) = (%v, %v), want (none, false)",
						step, onVideo, dismissed, swallow)
				}
			case before.isSaveCancelMode():
				if dismissed != playerSurfaceNone || swallow != onVideo {
					t.Fatalf("step %d: OutsideClick(%v, video=%v) = (%v, %v), want (none, %v)",
						step, before, onVideo, dismissed, swallow, onVideo)
				}
				if c.Active() != before || c.SubmenuDepth() != depthBefore {
					t.Fatalf("step %d: OutsideClick dismissed Save/Cancel mode %v (active=%v depth=%d)",
						step, before, c.Active(), c.SubmenuDepth())
				}
			default:
				if dismissed != before || swallow != onVideo {
					t.Fatalf("step %d: OutsideClick(%v, video=%v) = (%v, %v), want (%v, %v)",
						step, before, onVideo, dismissed, swallow, before, onVideo)
				}
				if c.HasActiveSurface() || c.HasSubmenu() {
					t.Fatalf("step %d: OutsideClick(%v) left active=%v depth=%d",
						step, before, c.Active(), c.SubmenuDepth())
				}
			}
		case actSetDepth:
			depth := rng.IntN(6) - 2
			c.SetSubmenuDepth(depth)
			switch {
			case before == playerSurfaceNone || depth < 0:
				if c.SubmenuDepth() != 0 {
					t.Fatalf("step %d: SetSubmenuDepth(%d) with active=%v left depth %d, want 0",
						step, depth, before, c.SubmenuDepth())
				}
			default:
				if c.SubmenuDepth() != depth {
					t.Fatalf("step %d: SetSubmenuDepth(%d) = %d", step, depth, c.SubmenuDepth())
				}
			}
		case actSetCapture:
			want := rng.IntN(2) == 0
			c.SetSliderCapture(want)
			if c.sliderCapture != want {
				t.Fatalf("step %d: SetSliderCapture(%v) left capture=%v", step, want, c.sliderCapture)
			}
		case actSetDockHover:
			want := rng.IntN(2) == 0
			c.SetDockHover(want)
			if c.dockHover != want {
				t.Fatalf("step %d: SetDockHover(%v) left hover=%v", step, want, c.dockHover)
			}
		case actSetHUDHover:
			want := rng.IntN(2) == 0
			c.SetHUDHover(want)
			if c.hudHover != want {
				t.Fatalf("step %d: SetHUDHover(%v) left hover=%v", step, want, c.hudHover)
			}
		case actBlur:
			clearedSurface, clearedCapture := c.OnWindowBlur()
			if clearedCapture != captureBefore {
				t.Fatalf("step %d: blur clearedCapture = %v, want %v", step, clearedCapture, captureBefore)
			}
			wantCleared := before != playerSurfaceNone && !before.isSaveCancelMode()
			if clearedSurface != wantCleared {
				t.Fatalf("step %d: blur(%v) clearedSurface = %v, want %v", step, before, clearedSurface, wantCleared)
			}
			if before.isSaveCancelMode() {
				if c.Active() != before {
					t.Fatalf("step %d: blur dismissed Save/Cancel mode %v (active=%v)", step, before, c.Active())
				}
			} else if c.HasActiveSurface() {
				t.Fatalf("step %d: blur(%v) left active=%v", step, before, c.Active())
			}
			if c.HasSubmenu() {
				t.Fatalf("step %d: blur left submenu depth %d", step, c.SubmenuDepth())
			}
		case actHide:
			cleared := c.OnWindowHide()
			want := before != playerSurfaceNone || depthBefore > 0 || captureBefore
			if cleared != want {
				t.Fatalf("step %d: OnWindowHide cleared = %v, want %v (active=%v depth=%d capture=%v)",
					step, cleared, want, before, depthBefore, captureBefore)
			}
			playerChromeTestWantClean(t, &c, step, "OnWindowHide")
		case actSourceChange:
			cleared := c.OnSourceChange()
			want := before != playerSurfaceNone || depthBefore > 0 || captureBefore
			if cleared != want {
				t.Fatalf("step %d: OnSourceChange cleared = %v, want %v (active=%v depth=%d capture=%v)",
					step, cleared, want, before, depthBefore, captureBefore)
			}
			playerChromeTestWantClean(t, &c, step, "OnSourceChange")
		case actReadOnly:
			// Pure getters must agree with each other and change nothing.
			if c.IsOpen(playerSurfaceNone) {
				t.Fatalf("step %d: IsOpen(none) = true", step)
			}
			for _, s := range playerChromeTestInvalidSurfaces {
				if c.IsOpen(s) {
					t.Fatalf("step %d: IsOpen(%d) = true", step, int(s))
				}
			}
			if c.BlocksVideoWheel() != c.HasActiveSurface() {
				t.Fatalf("step %d: BlocksVideoWheel=%v but HasActiveSurface=%v",
					step, c.BlocksVideoWheel(), c.HasActiveSurface())
			}
			if c.HasSubmenu() != (c.SubmenuDepth() > 0) {
				t.Fatalf("step %d: HasSubmenu disagrees with depth %d", step, c.SubmenuDepth())
			}
			if c.Active() != before {
				t.Fatalf("step %d: read-only getters changed active surface", step)
			}
		}
		playerChromeTestCheckInvariants(t, &c, step)
	}
}
