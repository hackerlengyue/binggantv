package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/subtitle"
)

func TestPlayerChromeIdleWithoutPointer(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 1
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "buffering"
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	visible := func(want bool) {
		t.Helper()
		if _, ok := tt.Find("静音"); ok != want {
			t.Fatalf("dock visible=%v, want %v, time=%v, texts=%v", ok, want, playerTestClock, tt.Texts())
		}
	}
	visible(true)
	tt.Advance(2 * playerControlsIdleTimeout)
	visible(true)
	a.player.nativeSnap.State = "playing"
	tt.Frame()
	tt.Advance(playerControlsIdleTimeout - time.Millisecond)
	visible(true)
	tt.Advance(time.Millisecond + playerControlsFadeDuration)
	visible(false)
	tt.MoveTo(ui.Point{X: 260, Y: 250})
	visible(true)
}

func TestPlayerChromeHUDShortcutClosesDockPopovers(t *testing.T) {
	for _, popover := range []string{"video", "volume"} {
		t.Run(popover, func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
			a.player.loadReqID = 1
			a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
			a.player.nativeSnap.State = "playing"
			tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
			tt.Frame()
			ex := a.playerExtra()
			openPopover := func(on bool) {
				switch popover {
				case "video":
					ex.videoAdjustOpen = on
					if on {
						ex.surfaceCtl.Open(playerSurfaceVideoAdjust)
					} else if ex.surfaceCtl.IsOpen(playerSurfaceVideoAdjust) {
						ex.surfaceCtl.Close()
					}
				default:
					a.player.volumePopoverOpen = on
					if on {
						ex.surfaceCtl.Open(playerSurfaceVolume)
					} else if ex.surfaceCtl.IsOpen(playerSurfaceVolume) {
						ex.surfaceCtl.Close()
					}
				}
			}
			openPopover(true)
			tt.Frame()
			if ex.chrome.hidden || !ex.videoAdjustOpen && !a.player.volumePopoverOpen {
				t.Fatal("expected the open popover to hold the dock visible")
			}
			tt.Key(0, ui.KeyH)
			tt.Frame()
			if ex.videoAdjustOpen || a.player.volumePopoverOpen || !a.player.controlsHidden || !ex.chrome.hidden {
				t.Fatalf("H state: video popover=%t, volume popover=%t, controls hidden=%t, chrome hidden=%t",
					ex.videoAdjustOpen, a.player.volumePopoverOpen, a.player.controlsHidden, ex.chrome.hidden)
			}

			// Exercise a hide arriving after the build already checked popovers.
			// MyGo's headless shortcut dispatch above commits between builds.
			tt.Key(0, ui.KeyH)
			openPopover(true)
			a.player.channel = model.Channel{model.KeyName: "Test Channel"}
			system := &desktopMediaPowerTestSystem{t: t}
			hooks := system.hooks()
			hideDuringBuild := true
			hooks.playerHidden = func() bool {
				if hideDuringBuild {
					hideDuringBuild = false
					a.player.controlsHidden = true
				}
				return false
			}
			desktopMediaPowerByApp.Store(a, &desktopMediaPowerState{hooks: hooks, started: true})
			t.Cleanup(func() { desktopMediaPowerByApp.Delete(a) })
			tt.Frame()
			if hideDuringBuild || ex.videoAdjustOpen || a.player.volumePopoverOpen || !a.player.controlsHidden || !ex.chrome.hidden {
				t.Fatalf("in-frame hide: pending=%t, video popover=%t, volume popover=%t, controls hidden=%t, chrome hidden=%t",
					hideDuringBuild, ex.videoAdjustOpen, a.player.volumePopoverOpen, a.player.controlsHidden, ex.chrome.hidden)
			}
		})
	}
}

func TestPlayerChromeHoverExitAndMenu(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.loadReqID = 1
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	checkHidden := func(want bool) {
		t.Helper()
		if a.playerExtra().chrome.hidden != want {
			t.Fatalf("hidden=%v, want %v at %v", !want, want, playerTestClock)
		}
	}
	// Tester.Advance ends with a frame one refresh on, and the frame check
	// looked at re-arms the deadline, so stop two refreshes short of a
	// deadline to land just before it.
	advanceJustBefore := func(d time.Duration) { tt.Advance(d - 2*playerPolishFrameInterval) }
	mute, ok := tt.Find("静音")
	if !ok {
		t.Fatal("missing volume button")
	}
	mutePoint := ui.Point{X: mute.X + mute.W/2, Y: mute.Y + mute.H/2}
	tt.MoveTo(mutePoint)
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	if a.player.volumePopoverOpen || a.playerExtra().surfaceCtl.HasActiveSurface() {
		t.Fatal("hovering the volume button opened a transient surface")
	}
	// Only a click opens the click-anchored volume card.
	tt.ClickAt(mutePoint)
	tt.Frame()
	if !a.player.volumePopoverOpen || !a.playerExtra().surfaceCtl.IsOpen(playerSurfaceVolume) {
		t.Fatal("clicking the volume button did not open the volume card")
	}
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	// Moving the pointer away never closes it; that is a click or Escape.
	tt.MoveTo(ui.Point{X: -5, Y: -5})
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	if !a.player.volumePopoverOpen {
		t.Fatal("pointer movement closed the volume card")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.player.volumePopoverOpen {
		t.Fatal("Escape did not close the volume card")
	}
	tt.MoveTo(ui.Point{X: 300, Y: 240})
	checkHidden(false)
	advanceJustBefore(playerControlsIdleTimeout)
	checkHidden(false)
	tt.Advance(time.Millisecond + playerControlsFadeDuration)
	checkHidden(true)
	tt.MoveTo(ui.Point{X: 320, Y: 240})
	tt.RightClickAt(ui.Point{X: 320, Y: 240})
	// The player draws its menus in the window (SetMenuPresentation), so the
	// items are part of the scene rather than the host's system menu.
	if !tt.HasText("定时关闭") {
		t.Fatal("canvas menu did not open")
	}
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	tt.Key(0, ui.KeyEscape)
	if tt.HasText("定时关闭") {
		t.Fatal("canvas menu did not close")
	}
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	checkHidden(true)
	tt.MoveTo(ui.Point{X: 380, Y: 15})
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	tt.SetWindowActive(false)
	tt.Advance(playerControlsExitDelay + playerControlsFadeDuration)
	checkHidden(true)

	// Keep the pointer stationary on the canvas while focus leaves and returns.
	tt.SetWindowActive(true)
	tt.MoveTo(ui.Point{X: 380, Y: 240})
	tt.SetWindowActive(false)
	tt.Advance(playerControlsExitDelay + playerControlsFadeDuration)
	checkHidden(true)
	tt.SetWindowActive(true)
	checkHidden(false)
	advanceJustBefore(playerControlsIdleTimeout)
	checkHidden(false)
	tt.Advance(time.Millisecond + playerControlsFadeDuration)
	checkHidden(true)

	a.player.controlsHidden = true
	tt.SetWindowActive(false)
	tt.SetWindowActive(true)
	checkHidden(true)
}

func TestPlayerChromeDeadline(t *testing.T) {
	now := time.Unix(1234, 0)
	var s playerChromeState
	playing := playerChromeInput{ready: true}
	check := func(want time.Duration, hidden bool, input playerChromeInput) {
		t.Helper()
		if got := s.update(now, input); got != want || s.hidden != hidden {
			t.Fatalf("%+v: wake in %v, hidden=%t; want %v, %t", input, got, s.hidden, want, hidden)
		}
	}
	check(0, false, playerChromeInput{manual: true})
	check(playerControlsIdleTimeout, false, playing)
	now = now.Add(time.Second)
	check(2*time.Second, false, playing)
	s.interaction = true
	check(playerControlsIdleTimeout, false, playing)
	now = now.Add(playerControlsIdleTimeout)
	check(0, true, playing)
	check(0, false, playerChromeInput{ready: true, held: true, manual: true})
	check(0, true, playerChromeInput{ready: true, manual: true})
	check(0, false, playerChromeInput{ready: true, hovered: true})
	check(playerControlsExitDelay, false, playerChromeInput{ready: true, outside: true})
	now = now.Add(playerControlsExitDelay)
	check(0, true, playerChromeInput{ready: true, outside: true})
}

type recordingChromeSurface struct {
	*fakeNativePlayerSurface
	hidden bool
}

func (s *recordingChromeSurface) SetChromeHidden(hidden bool) { s.hidden = hidden }

func TestPlayerRelayChromeRestoredWhenOwnershipEnds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		transition func(*app)
	}{
		{"native handoff", func(a *app) {
			a.player.nativeSurf = &recordingChromeSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer)}
			a.player.nativeActive = true
			a.player.nativeSnap.State = "paused"
			newUITester(t, func() { a.playerView(nil) }, 960, 560)
		}},
		{"player close", func(a *app) { a.closePlayerSession() }},
		{"relay teardown", func(a *app) { a.closeActiveVideosAndRelays() }},
		{"relay teardown with retained picture", func(a *app) { a.stopPlayerPlaybackHandles(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			win := new(mygo.Window)
			previous := applyRelayWindowChrome
			t.Cleanup(func() { applyRelayWindowChrome = previous })
			var opacity float32
			var calls int
			applyRelayWindowChrome = func(window *mygo.Window, alpha float32) bool {
				if window != win {
					t.Fatal("chrome update targeted a different window")
				}
				opacity = alpha
				calls++
				return true
			}
			a.playerExtra().relayChrome.sync(win, 0, false)
			tc.transition(a)
			if calls != 2 || opacity != 1 {
				t.Fatalf("traffic-light opacity = %g after %d updates, want 1 after hide and restore", opacity, calls)
			}
			if a.playerExtra().relayChrome != (relayWindowChrome{}) {
				t.Fatal("relay retained ownership of the traffic lights")
			}
		})
	}
}

// TestPlayerFullScreenKeepsNativeChrome proves the HUD never hides the macOS
// standard buttons while the window is in native fullscreen: AppKit reparents
// them into the fullscreen title bar and a hidden button there leaves the bar
// with no close, minimize or exit-fullscreen control.
func TestPlayerFullScreenKeepsNativeChrome(t *testing.T) {
	a := newTestAppWithStore(t)
	surface := &recordingChromeSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer)}
	a.player.nativeSurf = surface
	a.player.loadReqID = 1
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.nativeSnap.State = "playing"
	a.player.fullScreen = true
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !a.playerExtra().chrome.hidden {
		t.Fatal("fullscreen HUD did not hide")
	}
	if surface.hidden {
		t.Fatal("fullscreen HUD hid the macOS traffic lights")
	}
	a.player.fullScreen = false
	tt.Frame()
	if surface.hidden {
		t.Fatal("fullscreen exit inherited hidden traffic lights")
	}
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !a.playerExtra().chrome.hidden {
		t.Fatal("windowed HUD did not hide after leaving fullscreen")
	}
	if !surface.hidden {
		t.Fatal("windowed idle HUD left the traffic lights visible")
	}
	a.player.fullScreen = true
	tt.Frame()
	if surface.hidden {
		t.Fatal("fullscreen entry did not restore the traffic lights")
	}
}

// TestPlayerFullScreenKeepsRelayChrome is the same rule for the relay picture,
// whose window chrome is applied by applyRelayWindowChrome: it must receive
// full opacity for as long as the window is in native fullscreen, and the HUD
// state must be applied again once the window is back to windowed.
func TestPlayerFullScreenKeepsRelayChrome(t *testing.T) {
	win := new(mygo.Window)
	// Register before the app so the restore runs after the app's own cleanup,
	// which publishes the relay chrome again while shutting the session down.
	previous := applyRelayWindowChrome
	t.Cleanup(func() { applyRelayWindowChrome = previous })
	a := newTestAppWithStore(t)
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.loadReqID = 1
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	a.playerWinFn = func() *mygo.Window { return win }
	opacity := float32(-1)
	applyRelayWindowChrome = func(window *mygo.Window, alpha float32) bool {
		if window != win {
			t.Error("chrome update targeted a different window")
		}
		opacity = alpha
		return true
	}
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Frame()
	if opacity != 1 {
		t.Fatalf("initial traffic-light opacity = %g, want 1", opacity)
	}
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !a.playerExtra().chrome.hidden {
		t.Fatal("windowed HUD did not hide")
	}
	if opacity != 0 {
		t.Fatalf("windowed idle HUD left traffic-light opacity at %g, want 0", opacity)
	}
	a.player.fullScreen = true
	tt.Frame()
	if opacity != 1 {
		t.Fatalf("fullscreen entry left traffic-light opacity at %g, want 1", opacity)
	}
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !a.playerExtra().chrome.hidden {
		t.Fatal("fullscreen HUD did not hide")
	}
	if opacity != 1 {
		t.Fatalf("fullscreen idle HUD faded traffic lights to opacity %g, want 1", opacity)
	}
	a.player.fullScreen = false
	tt.Frame()
	tt.Advance(playerControlsFadeDuration)
	if opacity != 1 {
		t.Fatalf("fullscreen exit left traffic-light opacity at %g, want 1", opacity)
	}
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !a.playerExtra().chrome.hidden {
		t.Fatal("HUD did not hide after fullscreen exit")
	}
	if opacity != 0 {
		t.Fatalf("windowed idle HUD after fullscreen exit left opacity at %g, want 0", opacity)
	}
}

func TestWindowButtonsThemeRoutesThroughAppearanceHook(t *testing.T) {
	previousTheme, previousAppearance := windowButtonsThemeApplier, windowButtonsAppearanceApplier
	t.Cleanup(func() {
		windowButtonsThemeApplier, windowButtonsAppearanceApplier = previousTheme, previousAppearance
	})
	win := new(mygo.Window)

	// The test applier owns the call when set: the darwin appearance hook must
	// not also run behind it.
	var themed []mygo.ThemeSource
	windowButtonsThemeApplier = func(w *mygo.Window, theme mygo.ThemeSource) {
		if w != win {
			t.Fatal("theme applied to a different window")
		}
		themed = append(themed, theme)
	}
	var appearances []mygo.ThemeSource
	windowButtonsAppearanceApplier = func(w *mygo.Window, theme mygo.ThemeSource) bool {
		if w != win {
			t.Fatal("appearance applied to a different window")
		}
		appearances = append(appearances, theme)
		return true
	}
	applyWindowButtonsTheme(win, mygo.ThemeDark)
	if !slices.Equal(themed, []mygo.ThemeSource{mygo.ThemeDark}) || len(appearances) != 0 {
		t.Fatalf("themed=%v appearances=%v, want only the theme applier", themed, appearances)
	}

	// Without the test applier the darwin appearance hook carries the theme,
	// including the system appearance that clears it again.
	windowButtonsThemeApplier = nil
	want := []mygo.ThemeSource{mygo.ThemeDark, mygo.ThemeLight, mygo.ThemeSystem}
	for _, theme := range want {
		applyWindowButtonsTheme(win, theme)
	}
	if !slices.Equal(appearances, want) {
		t.Fatalf("appearances = %v, want %v", appearances, want)
	}
}

func TestPlayerChromePlaybackTransitions(t *testing.T) {
	a := newTestAppWithStore(t)
	surface := &recordingChromeSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer)}
	a.player.nativeSurf = surface
	a.player.loadReqID = 1
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.nativeSnap.State = "playing"
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	waitIdle := func() {
		t.Helper()
		tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
		if !surface.hidden {
			t.Fatal("native chrome did not hide")
		}
		if _, ok := tt.Find("静音"); ok {
			t.Fatal("dock survived fade-out")
		}
	}
	waitIdle()
	for _, tc := range []struct {
		name   string
		change func(bool)
	}{
		{"loading", func(on bool) { a.player.loading = on }},
		{"buffering", func(on bool) {
			if on {
				a.player.nativeSnap.State = "buffering"
			} else {
				a.player.nativeSnap.State = "playing"
			}
		}},
		{"paused", func(on bool) { a.player.playing = !on }},
		{"error", func(on bool) {
			if on {
				a.player.loadErr = "offline"
			} else {
				a.player.loadErr = ""
			}
		}},
		{"drawer", func(on bool) { a.player.drawerOpen = on }},
		{"casting", func(on bool) { a.player.dlnaModalOpen = on }},
		{"calibration", func(on bool) { a.playerExtra().fusionCalOpen = on }},
		{"subtitles", func(on bool) { a.playerExtra().subAdjustMode = on }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.change(true)
			tt.Frame()
			tt.Advance(2 * playerControlsIdleTimeout)
			if surface.hidden {
				t.Fatal("chrome hidden while held")
			}
			tc.change(false)
			tt.Frame()
			advanceJustBefore := func(d time.Duration) { tt.Advance(d - 2*playerPolishFrameInterval) }
			advanceJustBefore(playerControlsIdleTimeout)
			if surface.hidden {
				t.Fatal("previous deadline carried across hold")
			}
			tt.Advance(time.Millisecond + playerControlsFadeDuration)
			if !surface.hidden {
				t.Fatal("chrome did not hide after hold")
			}
		})
	}
	a.player.loadReqID++
	tt.Frame()
	if surface.hidden {
		t.Fatal("channel switch inherited hidden chrome")
	}
	waitIdle()
	tt.Key(0, ui.KeyH)
	if surface.hidden {
		t.Fatal("H did not reveal idle controls")
	}
	tt.Key(0, ui.KeyH)
	if !surface.hidden {
		t.Fatal("H did not hide visible controls")
	}
	// Native fullscreen hands the standard buttons to AppKit's fullscreen
	// title bar, so neither the idle HUD nor H may hide them there.
	a.player.fullScreen = true
	tt.Frame()
	if surface.hidden {
		t.Fatal("fullscreen transition inherited hidden chrome")
	}
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !a.playerExtra().chrome.hidden {
		t.Fatal("fullscreen HUD did not hide")
	}
	if surface.hidden {
		t.Fatal("fullscreen idle HUD hid the native traffic lights")
	}
	tt.Key(0, ui.KeyH)
	if surface.hidden {
		t.Fatal("H hid the native traffic lights in fullscreen")
	}
}

func TestPlayerChromeExitDuringSeek(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.loadReqID = 1
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	a.player.nativeSnap.DurationSec = 300
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	seek, ok := tt.Find("播放进度")
	if !ok {
		t.Fatal("missing seek slider")
	}
	x, y := seek.X+seek.W/2, seek.Y+seek.H/2
	tt.MoveTo(ui.Point{X: x, Y: y})
	tt.PressButton(ui.Point{X: x, Y: y}, 0, 1)
	tt.MoveTo(ui.Point{X: -8, Y: y})
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !a.playerExtra().seekDragging || a.playerExtra().chrome.hidden {
		t.Fatal("seek drag lost chrome outside window")
	}
	tt.ReleaseButton(ui.Point{X: -8, Y: y}, 0)
	tt.Advance(playerControlsExitDelay + playerControlsFadeDuration)
	if !a.playerExtra().chrome.hidden {
		t.Fatal("release outside did not use short exit deadline")
	}
}

func TestPlayerSubtitleOffsetOverlayAndReset(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 1
	a.player.subtitleMode = 1
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	a.player.nativeSnap.PositionSec = 4.4
	a.replacePlayerSubtitleCues([]subtitle.Cue{
		{Start: 1 * time.Second, End: 2 * time.Second, Text: "cue-early"},
		{Start: 4800 * time.Millisecond, End: 6 * time.Second, Text: "cue-late"},
	})

	now := time.Date(2026, 12, 3, 21, 0, 0, 0, time.UTC)

	// At 4.4s with 0ms offset, neither cue is active.
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	if tt.HasText("cue-late") || tt.HasText("cue-early") {
		t.Fatalf("expected no active cue at 4.4s with 0ms offset; texts=%v", tt.Texts())
	}

	// At +500ms the 4.8s cue starts at 5.3s, with the same sign in the OSD.
	a.adjustPlayerSubtitleOffset(500, now)
	if a.player.subOffsetMs != 500 {
		t.Fatalf("subOffsetMs = %d, want 500", a.player.subOffsetMs)
	}
	if got := a.playerExtra().gestureOSD.label; got != "字幕偏移 +0.5s" {
		t.Fatalf("OSD label = %q, want %q", got, "字幕偏移 +0.5s")
	}
	tt.Frame()
	if tt.HasText("cue-late") {
		t.Fatalf("native ActiveCue advanced the cue at 4.4s: %v", tt.Texts())
	}
	a.player.nativeSnap.PositionSec = 5.3
	tt.Frame()
	if !tt.HasText("cue-late") {
		t.Fatalf("native ActiveCue missed the delayed 5.3s boundary: %v", tt.Texts())
	}

	checkOverlay := func(name, text string) {
		t.Helper()
		pos := 4400 * time.Millisecond
		tester := newSubtitleOverlayHarness(t, func() {
			a.renderPlayerSubtitleOverlay(pos, true)
		}, 640, 360)
		if tester.HasText(text) {
			t.Errorf("%s advanced the cue at 4.4s: %v", name, tester.Texts())
		}
		pos = 5300 * time.Millisecond
		tester.rebuild()
		if !tester.HasText(text) {
			t.Errorf("%s missed the delayed 5.3s boundary: %v", name, tester.Texts())
		}
	}
	a.player.nativeActive = false
	a.player.isLocalFile = true
	checkOverlay("SortedCueAt", "cue-late")

	a.player.subCues = nil
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{
		{Original: "finite caption", MediaStart: 4800 * time.Millisecond, MediaEnd: 5200 * time.Millisecond},
	}
	checkOverlay("finite AI caption", "finite caption")

	a.player.isLocalFile = false
	// The +0.5s subtitle offset delays this caption: its timestamp sits ahead
	// of the offset display clock, and the retained overlay schedules the
	// reveal for when that delay elapses.
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{{Original: "live caption", Timestamp: playerTestClock}}
	ttLive := newSubtitleOverlayHarness(t, func() {
		a.renderPlayerSubtitleOverlay(0, true)
	}, 640, 360)
	if ttLive.HasText("live caption") {
		t.Fatal("live caption appeared before its positive delay elapsed")
	}
	ttLive.Advance(500 * time.Millisecond)
	if !ttLive.HasText("live caption") {
		t.Fatalf("live caption did not appear when its delay elapsed (wakes=%d texts=%v)", ttLive.wakeCount(), ttLive.Texts())
	}
	ttLive.Advance(11*time.Second + 750*time.Millisecond)
	if !ttLive.HasText("live caption") {
		t.Fatal("live caption expired before its delayed hold elapsed")
	}
	ttLive.Advance(250 * time.Millisecond)
	if ttLive.HasText("live caption") {
		t.Fatal("live caption remained after the delayed hold elapsed")
	}

	// Bounds clamp at ±30000ms.
	a.adjustPlayerSubtitleOffset(50000, now)
	if a.player.subOffsetMs != playerSubOffsetMaxMs {
		t.Fatalf("upper clamp = %d, want %d", a.player.subOffsetMs, playerSubOffsetMaxMs)
	}
	a.adjustPlayerSubtitleOffset(-90000, now)
	if a.player.subOffsetMs != playerSubOffsetMinMs {
		t.Fatalf("lower clamp = %d, want %d", a.player.subOffsetMs, playerSubOffsetMinMs)
	}

	// Explicit reset clears offset and arms reset OSD.
	a.resetPlayerSubtitleOffset(now)
	if a.player.subOffsetMs != 0 {
		t.Fatalf("subOffsetMs after reset = %d, want 0", a.player.subOffsetMs)
	}
	if got := a.playerExtra().gestureOSD.label; got != "字幕偏移已重置" {
		t.Fatalf("reset OSD label = %q, want %q", got, "字幕偏移已重置")
	}

	// Route/channel change and session close reset subOffsetMs to 0.
	a.adjustPlayerSubtitleOffset(500, now)
	a.resetPlayerRouteControls()
	if a.player.subOffsetMs != 0 {
		t.Fatalf("resetPlayerRouteControls left subOffsetMs = %d, want 0", a.player.subOffsetMs)
	}
	a.adjustPlayerSubtitleOffset(-500, now)
	a.closePlayerSession()
	if a.player.subOffsetMs != 0 {
		t.Fatalf("closePlayerSession left subOffsetMs = %d, want 0", a.player.subOffsetMs)
	}
}

func TestPlayerSleepTimerLifecycleAndExpiry(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	surf := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "http://example.invalid/live.m3u8"}
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 1
	a.player.nativeActive = true
	a.player.nativeSurf = surf
	a.player.nativeSnap.State = "playing"
	a.syncDesktopPlaybackState()
	if system.awake != 1 {
		t.Fatalf("initial wake locks = %d, want 1", system.awake)
	}

	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	base := playerTestClock
	a.setPlayerSleepTimer(15*time.Minute, base)
	if !a.playerSleepTimerActive() {
		t.Fatal("sleep timer should be active after setPlayerSleepTimer")
	}
	tt.Frame()
	if !tt.HasText("定时") || !tt.HasText("15:00") {
		t.Fatalf("top bar missing sleep countdown pill; texts=%v", tt.Texts())
	}

	// Canvas right-click menu exposes the active sleep timer submenu.
	tt.RightClickAt(ui.Point{X: 320, Y: 240})
	foundSleepMenu := false
	for _, item := range tt.Texts() {
		if strings.HasPrefix(item, "定时关闭") {
			foundSleepMenu = true
			break
		}
	}
	if !foundSleepMenu {
		t.Fatalf("canvas menu missing 定时关闭 submenu: %+v", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)

	a.player.playing = false
	a.player.nativeSnap.State = "paused"
	if !a.canCapturePlayerScreenshot() {
		t.Fatal("attached paused playback should still allow screenshots")
	}
	a.player.playing = true
	a.player.nativeSnap.State = "playing"

	// Before expiry, checkPlayerSleepTimer does not fire.
	if a.checkPlayerSleepTimer(base.Add(14*time.Minute + 59*time.Second)) {
		t.Fatal("sleep timer fired before deadline")
	}
	if !a.player.playing || system.awake != 1 {
		t.Fatalf("playback stopped early: playing=%v awake=%d", a.player.playing, system.awake)
	}

	// At deadline, checkPlayerSleepTimer stops playback, releases wake lock, and notifies cleanly.
	if !a.checkPlayerSleepTimer(base.Add(15 * time.Minute)) {
		t.Fatal("sleep timer did not fire at deadline")
	}
	if a.playerSleepTimerActive() {
		t.Fatal("sleep timer remained active after firing")
	}
	if a.player.playing {
		t.Fatal("a.player.playing remained true after sleep timer fired")
	}
	if a.player.nativeActive {
		t.Fatal("native playback remained active after sleep timer fired")
	}
	if !surf.stopped {
		t.Fatal("native surface was not stopped when sleep timer fired")
	}
	if system.awake != 0 {
		t.Fatalf("wake lock not released on sleep timer expiry: awake=%d", system.awake)
	}
	if a.player.statusHint != "定时关闭已生效，已停止播放" {
		t.Fatalf("statusHint = %q, want %q", a.player.statusHint, "定时关闭已生效，已停止播放")
	}
	if !a.playerExtra().playbackRecoveryDeferred {
		t.Fatal("playbackRecoveryDeferred should be armed so Play resumes cleanly")
	}

	if a.canCapturePlayerScreenshot() {
		t.Fatal("expired playback still permits screenshot fallback")
	}
	tt.Key(0, ui.KeyS)
	if a.playerExtra().screenshotBusy {
		t.Fatal("screenshot shortcut started a capture after expiry")
	}

	// EPG program-end mode arms against active programme's Stop time and fails cleanly when none exists.
	if a.setPlayerSleepTimerAtProgramEnd(base) {
		t.Fatal("setPlayerSleepTimerAtProgramEnd should fail without active EPG programme")
	}
	progStart := base.Add(-10 * time.Minute)
	progStop := base.Add(20 * time.Minute)
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{{Title: "晚间新闻", Start: progStart, Stop: progStop}},
	}
	a.player.playing = true
	a.player.nativeActive = true
	a.player.nativeSurf = surf
	if !a.setPlayerSleepTimerAtProgramEnd(base) {
		t.Fatal("setPlayerSleepTimerAtProgramEnd failed with active future EPG programme")
	}
	ex := a.playerExtra()
	if !ex.sleepTimerAtProgramEnd || !ex.sleepTimerDeadline.Equal(progStop) {
		t.Fatalf("program-end state = (atEnd=%v, deadline=%v), want (true, %v)",
			ex.sleepTimerAtProgramEnd, ex.sleepTimerDeadline, progStop)
	}
	if a.checkPlayerSleepTimer(progStop.Add(-time.Second)) {
		t.Fatal("program-end timer fired before programme stop")
	}
	if !a.checkPlayerSleepTimer(progStop) {
		t.Fatal("program-end timer did not fire at programme stop")
	}
	if a.player.playing {
		t.Fatal("playback still playing after program-end sleep timer fired")
	}
}

type subtitleDelayTestSurface struct {
	*fakeNativePlayerSurface
	delays                 []int
	delayWritesAtSelection int
}

func (s *subtitleDelayTestSurface) SetSubtitleDelayMs(ms int) {
	s.delays = append(s.delays, ms)
}

func (s *subtitleDelayTestSurface) SelectSubtitleTrack(trackID int) {
	s.delayWritesAtSelection = len(s.delays)
	s.fakeNativePlayerSurface.SelectSubtitleTrack(trackID)
}

func TestPlayerSubtitleImportClearsOffset(t *testing.T) {
	a := newTestAppWithStore(t)
	surf := &subtitleDelayTestSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindLibmpv)}
	a.player.nativeActive, a.player.nativeSurf = true, surf
	a.player.loadReqID = 1
	a.player.subtitleMode = 1
	a.adjustPlayerSubtitleOffset(500, time.Now())

	path := filepath.Join(t.TempDir(), "episode.srt")
	if err := os.WriteFile(path, []byte("1\n00:00:01,000 --> 00:00:03,000\nImported caption\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, seq := a.beginSidecarImport()
	a.loadSidecarSubtitleFile(ctx, path, a.player.loadReqID, seq)
	if !a.hasImportedSubtitleCues() || a.player.subCues[0].Text != "Imported caption" || surf.subtitleTrack != subtitleTrackOffID {
		t.Fatalf("sidecar import left cues %v and native track %d", a.player.subCues, surf.subtitleTrack)
	}
	if a.player.subOffsetMs != 0 || !slices.Equal(surf.delays, []int{500, 0}) {
		t.Fatalf("sidecar import left offset %d and native delay writes %v", a.player.subOffsetMs, surf.delays)
	}
}

func TestPlayerSubtitleMenuClearsOffsetOnSourceOrTrackChange(t *testing.T) {
	for _, tc := range []struct {
		name, choice string
		mode         int
		sidecar      bool
		auto         bool
		wantMode     int
		wantTrack    int
		wantOffset   int
	}{
		{name: "different embedded track", choice: "Track Two", mode: 1, wantMode: 1, wantTrack: 1},
		{name: "same embedded track", choice: "Track One", mode: 1, wantMode: 1, wantOffset: 500},
		{name: "sidecar to same track index", choice: "Track One", mode: 1, sidecar: true, wantMode: 1},
		{name: "off to automatic embedded", choice: "自动内嵌字幕", auto: true, wantMode: 1},
		{name: "embedded to off", choice: "关闭字幕", mode: 1},
		{name: "embedded to realtime", choice: "AI 实时字幕", mode: 1, wantMode: 2},
		{name: "sidecar to bilingual realtime", choice: "AI 双语翻译字幕", mode: 3, sidecar: true, wantMode: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			surf := &subtitleDelayTestSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindLibmpv)}
			a.player.nativeActive, a.player.nativeSurf, a.player.sessionActive = true, surf, true
			a.player.loadReqID = 1
			a.player.nativeSnap.State = "paused"
			a.player.subtitleMode = tc.mode
			if !tc.auto {
				a.player.nativeSnap.SubtitleTracks = []player.BackendTrack{{ID: 10, Name: "Track One"}, {ID: 11, Name: "Track Two"}}
				a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Title: "Track One"}, {Title: "Track Two"}}}
			}
			if tc.sidecar {
				a.replacePlayerSubtitleCues([]subtitle.Cue{{Start: time.Second, End: 2 * time.Second, Text: "sidecar"}})
			}
			a.adjustPlayerSubtitleOffset(500, time.Now())

			tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
			if err := tt.Click("字幕设置"); err != nil {
				t.Fatal(err)
			}
			if err := tt.Click(tc.choice); err != nil {
				t.Fatal(err)
			}
			if a.player.subtitleMode != tc.wantMode || a.player.subTrackIdx != tc.wantTrack || a.hasImportedSubtitleCues() {
				t.Fatalf("menu choice left mode %d, track index %d, and cues %v", a.player.subtitleMode, a.player.subTrackIdx, a.player.subCues)
			}
			if a.player.subOffsetMs != tc.wantOffset || surf.delays[len(surf.delays)-1] != tc.wantOffset ||
				slices.Contains(surf.delays, 0) != (tc.wantOffset == 0) {
				t.Fatalf("offset %d, native delays %v, want %d", a.player.subOffsetMs, surf.delays, tc.wantOffset)
			}
		})
	}
}

func TestPlayerSubtitleOffsetLibmpvReplayFallback(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.player.channel = model.Channel{model.KeyName: "Episode", model.KeyURL: "https://example.test/episode.mp4", model.KeyMediaMode: "vod"}
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindLibmpv)
	a.player.loadReqID = 1
	a.player.subtitleMode = 1
	a.player.subOffsetMs = 500
	a.player.nativeSnap = player.BackendSnapshot{State: "ended", DurationSec: 60, PositionSec: 60}
	cues := []subtitle.Cue{{Start: time.Second, End: 2 * time.Second, Text: "caption", Translated: "字幕"}}
	a.replacePlayerSubtitleCues(cues)

	a.replayPlayerFromBeginning()
	ex := a.playerExtra()
	if ex.libmpvReplayPendingReqID != 1 {
		t.Fatal("replay did not arm fallback after terminal EOF")
	}
	ex.libmpvReplayAt = time.Now().Add(-time.Second)
	newUITester(t, func() { a.updateNativePlaybackWatchdogs(ex, 60*time.Second) }, 100, 100)
	if a.player.loadReqID != 2 || a.player.pendingSeek != nil || !a.player.appliedResume {
		t.Fatalf("replay did not reload from the beginning: request %d, seek %v, applied resume %v",
			a.player.loadReqID, a.player.pendingSeek, a.player.appliedResume)
	}
	if !a.hasImportedSubtitleCues() || !slices.Equal(a.player.subCues, cues) || a.player.subOffsetMs != 500 ||
		a.player.subtitleMode != 1 {
		t.Fatalf("replay lost the sidecar selection or timing: mode %d, cues %v, offset %d",
			a.player.subtitleMode, a.player.subCues, a.player.subOffsetMs)
	}
}

func TestPlayerSubtitleOffsetNativeEmbedded(t *testing.T) {
	a := &app{settings: uiSettings{language: "简体中文"}}
	surf := &subtitleDelayTestSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindLibmpv)}
	a.player.nativeActive = true
	a.player.nativeSurf = surf
	a.player.subtitleMode = 1
	a.player.nativeSnap.SubtitleTracks = []player.BackendTrack{{ID: 3}}
	now := time.Now()
	if !a.playerSubtitleOffsetAvailable() {
		t.Fatal("the native delay setter should enable the embedded offset controls")
	}
	a.adjustPlayerSubtitleOffset(500, now)
	a.selectNativeSubtitleTrackOnce(surf, 0, 0, 0)
	a.selectNativeSubtitleTrackOnce(surf, 0, 0, 0)
	a.player.nativeSnap.ActiveEngine = "replacement"
	a.selectNativeSubtitleTrackOnce(surf, 0, 0, 0)
	a.resetPlayerSubtitleOffset(now)
	if !slices.Equal(surf.delays, []int{500, 500, 500, 0}) {
		t.Fatalf("native delay writes = %v, want adjust, track selection, handover, and reset", surf.delays)
	}
	if surf.subtitleTrack != 3 {
		t.Fatalf("native subtitle track = %d, want 3", surf.subtitleTrack)
	}

	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	if a.playerSubtitleOffsetAvailable() {
		t.Fatal("embedded offset controls are enabled on a backend without a delay setter")
	}
	a.player.subOffsetMs = 500
	tt := newUITester(t, func() {
		c := ui.Current()
		ui.Box().Style(style.Width(style.Fill), style.Height(style.Fill)).ContextMenu(func(m *ui.Menu) { a.buildPlayerSubtitleOffsetSubmenu(m, c.Now()) })
	}, 480, 300)
	tt.RightClickAt(ui.Point{X: 120, Y: 100})
	if err := tt.ChooseMenuItem("字幕偏移", "此播放器不支持内嵌字幕偏移"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected a disabled explanation for the native track, got %v", err)
	}

	a.player.subCues = []subtitle.Cue{{Text: "sidecar"}}
	if !a.playerSubtitleOffsetAvailable() {
		t.Fatal("a Go-rendered sidecar should still have offset controls")
	}
	tt.CloseMenu()
	tt.RightClickAt(ui.Point{X: 120, Y: 100})
	if !slices.Contains(tt.Menu(), "字幕偏移 (+0.5s)") {
		t.Fatalf("available offset submenu has no current value: %v", tt.Menu())
	}
}

func TestPlayerSubtitleOffsetNativeEmbeddedRouteChange(t *testing.T) {
	a := &app{}
	surf := &subtitleDelayTestSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindLibmpv)}
	a.player.nativeActive = true
	a.player.nativeSurf = surf
	a.player.subtitleMode = 1
	a.player.nativeSnap = player.BackendSnapshot{
		State:          "playing",
		ActiveEngine:   player.EngineMPV,
		SubtitleTracks: []player.BackendTrack{{ID: 3}},
	}
	now := time.Date(2026, 12, 3, 21, 0, 0, 0, time.UTC)
	a.adjustPlayerSubtitleOffset(2000, now)
	a.resetPlayerRouteControls()
	if a.player.subOffsetMs != 0 || !slices.Equal(surf.delays, []int{2000, 0}) {
		t.Errorf("after route reset: offset = %d, delay writes = %v, want 0 and [2000 0]", a.player.subOffsetMs, surf.delays)
	}

	prev := player.BackendSnapshot{State: "loading", ActiveEngine: player.EngineMPV}
	next := player.BackendSnapshot{
		State:          "playing",
		ActiveEngine:   player.EngineMPV,
		SubtitleTracks: []player.BackendTrack{{ID: 7}},
	}
	a.player.loadReqID++
	a.player.nativeSnap = next
	a.reapplyNativeSubtitleTrack(a.player.loadReqID, surf, prev, next)
	if surf.subtitleTrack != 7 || surf.delayWritesAtSelection != 3 || !slices.Equal(surf.delays, []int{2000, 0, 0}) {
		t.Errorf("new route: track = %d, delay writes = %v (%d before selection), want 7 and [2000 0 0] before selection",
			surf.subtitleTrack, surf.delays, surf.delayWritesAtSelection)
	}

	// A handover on this route must preserve the offset picked for it.
	a.adjustPlayerSubtitleOffset(-500, now)
	prev = next
	next.ActiveEngine = "replacement"
	next.SubtitleTracks = []player.BackendTrack{{ID: 9}}
	a.player.nativeSnap = next
	a.reapplyNativeSubtitleTrack(a.player.loadReqID, surf, prev, next)
	if surf.subtitleTrack != 9 || surf.delayWritesAtSelection != 5 || !slices.Equal(surf.delays, []int{2000, 0, 0, -500, -500}) {
		t.Errorf("after handover: track = %d, delay writes = %v (%d before selection), want 9 and [2000 0 0 -500 -500] before selection",
			surf.subtitleTrack, surf.delays, surf.delayWritesAtSelection)
	}
}

func TestPlayerSleepTimerDispatchWithoutFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &app{}
		surf := newFakeNativePlayerSurface(backendKindAppleplayer)
		a.player.sessionActive = true
		a.player.playing = true
		a.player.nativeSurf = surf
		a.player.nativeActive = true
		dispatch := make(chan func(), 2)
		a.dispatchUIFn = func(changes uiChange, fn func()) {
			if changes&(changePlayerChrome|changePlayerTransport|changePlayerGuide|changePlayerCaptions) != 0 {
				dispatch <- fn
			}
		}
		a.setPlayerSleepTimer(time.Minute, time.Now())
		nextExpiry := func() func() {
			t.Helper()
			select {
			case fn := <-dispatch:
				return fn
			case <-time.After(time.Minute + time.Second):
				t.Fatal("timer failed to dispatch without a render")
				return nil
			}
		}
		stale := nextExpiry()
		if !a.player.playing {
			t.Fatal("timer changed playback before the UI callback ran")
		}

		a.setPlayerSleepTimer(time.Minute, time.Now())
		stale()
		if !a.player.playing || !a.playerSleepTimerActive() {
			t.Fatal("an expiry queued by the old timer affected the new one")
		}
		nextExpiry()()
		if a.player.playing || !surf.stopped || a.playerSleepTimerActive() {
			t.Fatal("timer did not stop playback independently of rendering")
		}
	})
}

func TestPlayerSleepTimerCancelsOnClearCloseAndShutdown(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*app)
	}{
		{"clear", (*app).clearPlayerSleepTimer},
		{"close", (*app).closePlayerSession},
		{"shutdown", (*app).shutdown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, system := newDesktopMediaPowerTestApp(t)
			clock := a.desktopMediaPower()
			now := time.Now()
			clock.hooks.now = func() time.Time { return now }
			a.setPlayerSleepTimer(time.Minute, now)
			queued := system.resumeTimer
			if queued == nil {
				t.Fatal("sleep timer did not schedule expiry")
			}
			tc.stop(a)
			if system.resumeTimer != nil || system.cancelledTimers != 1 {
				t.Fatal("sleep timer was not cancelled")
			}
			// Simulate a callback that was already delivered when we cancelled.
			now = now.Add(time.Minute)
			queued()
			if a.playerSleepTimerActive() || a.player.statusHint == "定时关闭已生效，已停止播放" {
				t.Fatal("the cancelled timer expired")
			}
		})
	}
}

func TestPlayerSleepTimerPreventsWakeReconnect(t *testing.T) {
	for _, duringGrace := range []bool{false, true} {
		t.Run(fmt.Sprintf("duringGrace=%v", duringGrace), func(t *testing.T) {
			a, system := newDesktopMediaPowerTestApp(t)
			openDesktopMediaPowerTestChannel(a, false)
			a.player.playing = true
			s := a.desktopMediaPower()
			now := time.Now()
			s.hooks.now = func() time.Time { return now }
			a.setPlayerSleepTimer(time.Minute, now)
			if deadline := a.playerExtra().sleepTimerDeadline; deadline != deadline.Round(0) {
				t.Fatal("sleep timer uses a monotonic deadline that can pause during suspend")
			}
			s.suspend(a)
			if s.resume == nil {
				t.Fatal("suspend did not park the live stream for wake recovery")
			}
			if duringGrace {
				now = now.Add(time.Minute - time.Millisecond)
				s.wake(a)
				if s.resume == nil || system.resumeDelay != 800*time.Millisecond || system.resumeTimer == nil {
					t.Fatal("wake did not queue delayed recovery")
				}
				now = now.Add(time.Millisecond)
				system.resumeTimer()
			} else {
				now = now.Add(time.Minute)
				s.wake(a)
			}
			if s.resume != nil || a.player.playing || a.playerSleepTimerActive() || !a.playerExtra().playbackRecoveryDeferred {
				t.Fatal("wake recovery won over an expired sleep timer")
			}
		})
	}
}

func TestDLNARelayOptionsKeepBrowserHandoffClient(t *testing.T) {
	a := &app{}
	target := dlnaCastRelayTarget{
		URL:      "https://video.example.test/live",
		ProxyURL: "http://proxy.example.test:8080",
		Client:   &http.Client{},
	}
	if got := a.dlnaRelayStreamOptions(target); got.ProxyURL != target.ProxyURL || got.HTTPClient != target.Client {
		t.Fatalf("ordinary relay lost proxy or client: %+v", got)
	}
	target.Client = browserHandoffCookieTransportWithJar(target.Client, &browserPlaybackCookieJar{}, target.URL)
	if got := a.dlnaRelayStreamOptions(target); got.ProxyURL != "" || got.HTTPClient != target.Client {
		t.Fatalf("handoff relay would replace its cookie transport: %+v", got)
	}
}

func TestDLNACastPreparationSurvivesOpeningDevicePicker(t *testing.T) {
	a := &app{dlnaCtrl: dlna.NewController(dlna.NewClient(nil))}
	preparing := dlna.CastStatus{State: dlna.CastPreparing, DeviceID: "renderer"}
	a.player.dlnaStatus = preparing
	a.refreshDLNACastStatus()
	if got := a.player.dlnaStatus; got.State != preparing.State || got.DeviceID != preparing.DeviceID {
		t.Fatalf("idle controller overwrote preparation: %+v", got)
	}
	if got := dlnaCastStateLabel(dlna.CastConnecting); got != "正在连接..." {
		t.Fatalf("connecting state label = %q", got)
	}
}

func TestDLNAReplacementPreparationSurvivesOpeningDevicePicker(t *testing.T) {
	tv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tv.Close()

	ctrl := dlna.NewController(dlna.NewClient(tv.Client()))
	defer ctrl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dev := dlna.Device{ID: "uuid:active-renderer", AVTransportURL: tv.URL}
	if err := ctrl.Cast(ctx, dev, "News", "https://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if got := ctrl.Status(); got.State != dlna.CastCasting || got.DeviceID != dev.ID {
		t.Fatalf("controller status = %+v, want active cast on %q", got, dev.ID)
	}

	a := &app{dlnaCtrl: ctrl}
	preparing := dlna.CastStatus{State: dlna.CastPreparing, DeviceID: "uuid:replacement-renderer"}
	a.player.dlnaStatus = preparing
	a.refreshDLNACastStatus()
	if got := a.player.dlnaStatus; got != preparing {
		t.Fatalf("picker refresh status = %+v, want %+v", got, preparing)
	}
}

func TestPlayerSleepTimerCancelsPendingDLNACast(t *testing.T) {
	for _, state := range []dlna.CastState{dlna.CastPreparing, dlna.CastConnecting, dlna.CastIdle} {
		t.Run(string(state), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &app{dlnaCtrl: dlna.NewController(dlna.NewClient(nil))}
				// The sleep timer dispatches both the cast-stop completion and
				// its expiry notice while the stop goroutine runs; a one-slot
				// channel deadlocked the second send. Queue every job instead
				// and run them on the test goroutine.
				var queueMu sync.Mutex
				var queue []func()
				a.dispatchFn = func(fn func()) {
					queueMu.Lock()
					queue = append(queue, fn)
					queueMu.Unlock()
				}
				a.player.dlnaStatus.State = state
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if state == dlna.CastIdle {
					a.player.dlnaCastCancel = cancel
				}
				now := time.Now()
				a.playerExtra().sleepTimerDeadline = now
				if !a.checkPlayerSleepTimer(now) || a.player.dlnaStatus.State != dlna.CastStopping {
					t.Fatalf("sleep timer did not stop %q cast", state)
				}
				if state == dlna.CastIdle && ctx.Err() != context.Canceled {
					t.Fatal("unpublished cast was not canceled")
				}
				synctest.Wait()
				// The sleep timer also queues its notice on the same
				// dispatcher, so run every queued job until the cast stop
				// completion lands.
				drain := func() int {
					n := 0
					for {
						queueMu.Lock()
						batch := queue
						queue = nil
						queueMu.Unlock()
						if len(batch) == 0 {
							return n
						}
						for _, fn := range batch {
							fn()
							n++
						}
					}
				}
				if drain() == 0 {
					t.Fatal("cast stop did not dispatch completion")
				}
				synctest.Wait()
				drain()
				if a.player.dlnaStatus.State != dlna.CastIdle || a.player.dlnaCastCancel != nil {
					t.Fatalf("cast state did not reset after stopping: state=%q err=%q cancel=%v", a.player.dlnaStatus.State, a.player.dlnaStatus.Error, a.player.dlnaCastCancel != nil)
				}
			})
		})
	}
}

func TestPlayerSleepTimerUsesNextStartForOpenEndedProgramme(t *testing.T) {
	a, _ := newDesktopMediaPowerTestApp(t)
	now := time.Now()
	cur := epg.Programme{Title: "News", Start: now.Add(-time.Minute)}
	next := epg.Programme{Title: "Sports", Start: now.Add(time.Minute)}
	update := func(programmes ...epg.Programme) {
		a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &epg.LookupResult{Programs: programmes})
	}
	update(cur)
	if a.setPlayerSleepTimerAtProgramEnd(now) {
		t.Fatal("armed open-ended programme without a following start")
	}
	update(cur, next)
	if !a.setPlayerSleepTimerAtProgramEnd(now) || !a.playerExtra().sleepTimerDeadline.Equal(next.Start) {
		t.Fatal("did not arm sleep timer at the next start")
	}
	next.Start = next.Start.Add(time.Minute)
	update(cur, next)
	if !a.playerExtra().sleepTimerDeadline.Equal(next.Start) {
		t.Fatal("deadline did not follow the revised next start")
	}
	cur.Stop = next.Start.Add(-30 * time.Second)
	update(cur, next)
	if !a.playerExtra().sleepTimerDeadline.Equal(cur.Stop) || !a.checkPlayerSleepTimer(cur.Stop) {
		t.Fatal("explicit stop did not take precedence as the deadline")
	}
}

func TestPlayerSleepTimerFollowsProgrammeRefreshAndSwitches(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, false)
	now := time.Now()
	a.desktopMediaPower().hooks.now = func() time.Time { return now }
	prog := epg.Programme{Title: "News", Start: now.Add(-time.Minute), Stop: now.Add(time.Minute)}
	update := func(p epg.Programme) {
		a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &epg.LookupResult{Programs: []epg.Programme{p}})
	}
	update(prog)
	if !a.setPlayerSleepTimerAtProgramEnd(now) {
		t.Fatal("could not arm the initial programme")
	}
	oldExpiry := system.resumeTimer
	oldStop := prog.Stop
	prog.Stop = now.Add(5 * time.Minute)
	update(prog)
	if deadline := a.playerExtra().sleepTimerDeadline; !deadline.Equal(prog.Stop) {
		t.Fatalf("deadline after refreshed stop = %v, want %v", deadline, prog.Stop)
	}
	now = oldStop
	oldExpiry()
	if !a.playerSleepTimerActive() {
		t.Fatal("the old deadline expired after a guide correction")
	}

	next := epg.Programme{Title: "Sports", Start: now, Stop: now.Add(time.Hour)}
	update(next)
	if a.playerSleepTimerActive() {
		t.Fatal("a replacement programme inherited the sleep deadline")
	}
	if !a.setPlayerSleepTimerAtProgramEnd(now) {
		t.Fatal("could not arm the replacement programme")
	}
	a.resetPlayerRouteControls()
	if a.playerSleepTimerActive() || system.resumeTimer != nil {
		t.Fatal("route switch left the programme timer armed")
	}
	if !a.setPlayerSleepTimerAtProgramEnd(now) {
		t.Fatal("could not rearm before channel switch")
	}
	a.switchPlayerChannel(1, false)
	if a.player.playlistIdx != 1 || a.playerSleepTimerActive() {
		t.Fatal("channel switch left the programme timer armed")
	}

	a.setPlayerSleepTimer(time.Hour, now)
	a.switchPlayerChannel(-1, false)
	if !a.playerSleepTimerActive() {
		t.Fatal("channel switch cleared a duration-based timer")
	}
	a.clearPlayerSleepTimer()
}

func TestPlayerArabicOffsetAndSleepLabels(t *testing.T) {
	a, _ := newDesktopMediaPowerTestApp(t)
	a.settings.language = "ar"
	a.player.subOffsetMs = 500
	const token = "\u206615:00\u2069"
	label, countdown, tooltip := a.playerSleepTimerPillLabels(15 * time.Minute)
	if label != i18n.T("ar", "定时") || countdown != token || !strings.HasSuffix(tooltip, token) {
		t.Fatalf("Arabic sleep pill = (%q, %q, %q)", label, countdown, tooltip)
	}
	a.player.miniMode = true
	if label, countdown, _ := a.playerSleepTimerPillLabels(15 * time.Minute); label != "" || countdown != token {
		t.Fatalf("Arabic mini sleep pill = (%q, %q)", label, countdown)
	}
	tr := i18n.Translator(a.settings.language)
	tt := newUITester(t, func() {
		c := ui.Current()
		ui.Box().Style(style.Width(style.Fill), style.Height(style.Fill)).ContextMenu(func(m *ui.Menu) {
			a.buildPlayerSubtitleOffsetSubmenu(m, c.Now())
			a.buildPlayerSleepTimerSubmenu(m, c.Now())
		})
	}, 480, 300)
	a.setPlayerSleepTimer(15*time.Minute, playerTestClock)
	defer a.clearPlayerSleepTimer()
	sleepMenu := tr("定时关闭") + localeColon(a.settings.language) + token
	// Drive each real menu action by its full label, including the isolate marks.
	for _, step := range []struct {
		label string
		ms    int
	}{{"-0.5s", -500}, {"+0.5s", 500}, {"-0.1s", -100}, {"+0.1s", 100}} {
		a.player.subOffsetMs = 500
		tt.RightClickAt(ui.Point{X: 120, Y: 100})
		if !slices.Contains(tt.Menu(), sleepMenu) {
			t.Fatalf("Arabic context menu is missing %q: %q", sleepMenu, tt.Menu())
		}
		offsetMenu := fmt.Sprintf(tr("字幕偏移 (%s)"), "+0.5s")
		if err := tt.ChooseMenuItem(offsetMenu, "\u2066"+step.label+"\u2069"); err != nil {
			t.Fatal(err)
		}
		if got := a.player.subOffsetMs; got != 500+step.ms {
			t.Fatalf("Arabic offset %q produced %dms", step.label, got)
		}
	}
}

func TestPlayerRoutesDrawerSpeedTestAndLatencyBadges(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.showDelay = true
	a.settings.useSystemHTTPProxy = false

	retesting := make(chan struct{})
	releaseRetest := make(chan struct{})
	requestHeaders := make(chan http.Header, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/video.m3u8" {
			http.NotFound(w, r)
			return
		}
		requestHeaders <- r.Header.Clone()
		select {
		case <-retesting:
			select {
			case <-releaseRetest:
			case <-r.Context().Done():
				return
			}
			http.NotFound(w, r)
		default:
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n"))
		}
	}))
	defer server.Close()

	routes := []model.Channel{
		{model.KeyName: "Primary", model.KeyURL: server.URL + "/failed"},
		{
			model.KeyName: "Split", model.KeyIsFusion: "1",
			model.KeyFusionVideo: server.URL + "/video.m3u8", model.KeyFusionAudio: server.URL + "/audio.m3u8",
			model.KeyHTTPUserAgent: "RouteLatencyTest/1", model.KeyHTTPHeader: "Referer: " + server.URL + "/watch",
		},
	}
	a.player.channel = routes[0].Clone()
	// Non-probe player publications are not what this test inspects; record a
	// few without ever blocking a worker.
	completed := make(chan uiChange, 8)
	a.dispatchUIFn = func(changes uiChange, fn func()) {
		select {
		case completed <- changes:
		default:
		}
	}
	// Probe completions publish through the quiet lane, as the window
	// manager's do. Queue each closure and run it on the test goroutine: two
	// probe workers incrementing routeProbeRev inline raced each other.
	quietProbes := make(chan func() uiChange, 8)
	a.dispatchUIQuietFn = func(fn func() uiChange) { quietProbes <- fn }
	// The retained drawer reads the probe manager at each build, so the test
	// rebuilds it from its own revision as the window manager's publications
	// would.
	drawerRev := ui.NewSignal[uint64](0)
	waitForProbes := func() {
		t.Helper()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for range routes {
			select {
			case fn := <-quietProbes:
				changes := fn()
				if changes&(changePlayerChrome|changePlayerTransport|changePlayerGuide|changePlayerCaptions) == 0 {
					t.Errorf("probe completion did not publish player change: %v", changes)
				}
				drawerRev.Set(drawerRev.Peek() + 1)
			case <-deadline.C:
				t.Fatal("timed out waiting for route completion dispatch")
			}
		}
	}
	tt := newUITester(t, func() {
		ui.DynamicOn(func() uint64 { return drawerRev.Get() }, func(_ uint64) {
			a.renderPlayerRoutesDrawer(routes)
		})
	}, 360, 480)
	testAll := func() {
		t.Helper()
		btn, ok := tt.Find("全部测速")
		if !ok {
			t.Fatalf("routes drawer is missing the Test All button: %v", tt.Texts())
		}
		tt.ClickAt(ui.Point{X: btn.X + btn.W/2, Y: btn.Y + btn.H/2})
		drawerRev.Set(drawerRev.Peek() + 1)
		tt.Frame()
	}
	testAll()
	waitForProbes()
	var headers http.Header
	select {
	case headers = <-requestHeaders:
	default:
		t.Fatal("Fusion video URL did not reach the server")
	}
	if headers.Get("User-Agent") != "RouteLatencyTest/1" || headers.Get("Referer") != server.URL+"/watch" {
		t.Fatalf("Fusion video probe lost the route headers: %v", headers)
	}

	key := a.playerRouteProbeTarget(nil, routes[1]).key
	first, ok := a.previewMgr.GetLatency(key)
	if !ok || !first.Reachable || first.DelayMs <= 0 {
		t.Fatalf("initial Fusion latency = (%+v, %v), want a reachable result", first, ok)
	}
	tt.Frame()
	oldBadge := formatChannelLatency(first.DelayMs)
	if !tt.HasText(oldBadge) || !tt.HasText("超时") {
		t.Fatalf("drawer is missing the Fusion result or timeout badge: %v", tt.Texts())
	}

	close(retesting)
	testAll()
	tt.Frame()
	if !tt.HasText("测速中...") || tt.HasText(oldBadge) {
		t.Fatalf("drawer showed a cached badge during the forced retest: %v", tt.Texts())
	}
	if !a.previewMgr.LatencyPending(key) {
		t.Fatal("the held retest did not register as pending")
	}
	close(releaseRetest)
	waitForProbes()
	entry, ok := a.previewMgr.GetLatency(key)
	if !ok || entry.Reachable || a.previewMgr.LatencyPending(key) {
		t.Fatalf("completion was dispatched before publishing the new result and clearing pending: (%+v, %v)", entry, ok)
	}
	tt.Frame()
	if !tt.HasText("超时") || !tt.HasText("全部测速") || tt.HasText("测速中...") || tt.HasText(oldBadge) {
		t.Fatalf("drawer retained stale retest state after completion: %v", tt.Texts())
	}
}

func TestPlayerRoutesSpeedTestReportsQueueOverflow(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	mgr := preview.NewManager("", "", 1, time.Second)
	a := &app{
		appCtx: ctx, previewMgr: mgr,
		settings: uiSettings{language: "简体中文", showDelay: true},
	}
	release := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		mgr.CancelAll()
		close(release)
		wait, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := mgr.Wait(wait); err != nil {
			t.Error(err)
		}
	})

	// Occupy the worker slots synchronously with automatic probes. Their fake
	// transport does not release a slot until the test has inspected the queue.
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		<-release
		return nil, errors.New("probe released")
	})}
	for i := range 32 {
		mgr.RequestLatency(ctx, client, fmt.Sprintf("occupied-%d", i), "http://127.0.0.1/held", "", nil, nil)
	}

	const capacity = 4096
	const overflow = 15
	targets := make([]playerRouteProbe, capacity+overflow)
	for i := range targets {
		ch := model.Channel{model.KeyURL: fmt.Sprintf("http://127.0.0.1/route/%d", i)}
		targets[i] = a.playerRouteProbeTarget(nil, ch)
	}
	a.startPlayerRoutesSpeedTest(nil, targets)
	count := 0
	for _, target := range targets {
		if mgr.LatencyPending(target.key) {
			count++
		}
	}
	if count != capacity {
		t.Fatalf("queued %d routes, want %d", count, capacity)
	}
	want := fmt.Sprintf("有 %d 条线路未能加入测速队列", overflow)
	if notices := a.scopedNotices; len(notices) != 1 || notices[0].scope != winScopePlayer || notices[0].toast.Title != want {
		t.Fatalf("queue saturation notice = %+v, want %q in the player", notices, want)
	}
}

func TestEPGFetchedDIYPDayKeepsShiftedRowsOutsideBackfill(t *testing.T) {
	a := &app{}
	t.Cleanup(a.clearPlayerExtra)
	today := time.Date(2026, time.January, 12, 0, 0, 0, 0, time.Local)
	fetchedDay := today.AddDate(0, 0, -epg.MaxEPGBackfillDays)
	shiftedDay := fetchedDay.AddDate(0, 0, -1)
	res := &epg.LookupResult{UsedDIYP: true, Programs: epg.ApplyTVGShift([]epg.Programme{
		{Title: "Overnight news", Start: fetchedDay.Add(30 * time.Minute), Stop: fetchedDay.Add(3 * time.Hour)},
	}, "-2")}
	a.setPlayerEPGSelectedDate(fetchedDay)
	a.applyPlayerEPGLookup(a.player.epgReqID, fetchedDay, today, res)

	todayKey, shiftedKey := today.Format(time.DateOnly), shiftedDay.Format(time.DateOnly)
	_, _, buckets := a.cachedEPGDays(todayKey, "en", i18n.Translator("en"))
	if len(buckets[shiftedKey]) != 1 {
		t.Fatalf("shifted day %q buckets = %v", shiftedKey, buckets)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.player.epgLoading = true
	a.player.epgCancel = cancel

	a.selectPlayerEPGDay(shiftedKey, todayKey, len(buckets[shiftedKey]) > 0, true)
	if a.player.epgResult != res || a.player.epgSelectedDay != shiftedKey || !a.playerEPGSelectedDate().Equal(shiftedDay) {
		t.Fatal("selecting the shifted day did not retain the fetched guide and select the shifted date")
	}
	if got := a.playerExtra().epgFetchedDay; got != fetchedDay.Format(time.DateOnly) {
		t.Fatalf("fetched day = %q, want %s", got, fetchedDay.Format(time.DateOnly))
	}
	if ctx.Err() != context.Canceled || a.player.epgLoading {
		t.Fatal("selecting cached rows did not invalidate the pending lookup")
	}
}

func TestPlayerEPGCompanionEscapeClearsThenCloses(t *testing.T) {
	a := newTestAppWithStore(t)
	closed := 0
	ex := a.playerExtra()
	now := playerTestClock
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "News", Start: now.Add(-time.Minute), Stop: now.Add(time.Hour)},
	}}
	ex.epgSearchQuery = "News"
	tt := newUITester(t, func() { a.playerEPGWindowView(func() { closed++ }) }, 550, 620)
	if err := tt.Click(a.trPlayer("搜索节目")); err != nil {
		t.Fatal(err)
	}
	// The field takes the first Escape to clear the active query without
	// closing. (MyGo 1.0's Tester sends no key repeat; the repeat guard is
	// covered by the ui package's own ShortcutRepeated test.)
	tt.Key(0, ui.KeyEscape)
	if ex.epgSearchQuery != "" || closed != 0 {
		t.Fatalf("after first Escape: search=%q closes=%d", ex.epgSearchQuery, closed)
	}
	tt.Key(0, ui.KeyEscape)
	if closed != 1 {
		t.Fatalf("second physical Escape closed %d times", closed)
	}
}

func TestPlayerSleepTimerRearmedOnWakeAndExpiresOnRender(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	s := a.desktopMediaPower()
	view := newUITester(t, func() { a.playerView(nil) }, 720, 420)
	now := playerTestClock
	s.hooks.now = func() time.Time { return now }

	a.setPlayerSleepTimer(30*time.Minute, now)
	a.player.playing = true
	s.suspended = true
	now = now.Add(25 * time.Minute)
	s.wake(a)
	if system.cancelledTimers != 1 || system.resumeDelay != 5*time.Minute {
		t.Fatalf("wake scheduled %v after %d cancels, want 5m after one cancel", system.resumeDelay, system.cancelledTimers)
	}
	view.Frame()
	view.Advance(30 * time.Minute)
	if a.player.playing || a.playerSleepTimerActive() {
		t.Fatal("render at the wall-clock deadline left the sleep timer armed")
	}
}

func TestPlayerRouteProbeUsesResolvedStalkerMedia(t *testing.T) {
	a := newApp()
	cfg := &model.Config{ID: "portal", Type: model.ConfigTypeStalker, RemoteURL: "https://portal.example.test"}
	active := model.Channel{model.KeyName: "Episode", model.KeyStalkerCmd: "/media/ep.mp4", model.KeyStalkerMediaType: "series"}
	a.player.channel = active
	a.player.activeProbeURL = "https://media.example.test/episode.mp4"
	target := a.playerRouteProbeTarget(cfg, active)
	if target.url != a.player.activeProbeURL || target.key == "" || target.key == a.channelProbeCacheKey(cfg, active) {
		t.Fatalf("resolved Stalker target = %+v", target)
	}
	other := model.Channel{model.KeyURL: "https://portal.example.test/placeholder", model.KeyStalkerCmd: "ffmpeg /live/2"}
	if target := a.playerRouteProbeTarget(cfg, other); target.key != "" || target.url != "" {
		t.Fatalf("unresolved route produced a probe target: %+v", target)
	}
}

func TestCatchupAutoAdvanceResetsRouteControls(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	ch := model.Channel{
		model.KeyURL:           "https://example.test/live.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?start={utc}",
	}
	now := time.Now()
	a.player.sessionActive = true
	a.player.channel = ch
	a.player.lookback = &player.LookBackSession{
		ProgramStart: now.Add(-3 * time.Hour),
		ProgramEnd:   now.Add(-2 * time.Hour),
		FollowingPrograms: []player.LookBackProgram{{
			Title: "Next", Start: now.Add(-2 * time.Hour), End: now.Add(-time.Hour),
		}},
	}
	a.player.subOffsetMs = 800
	a.player.subTrackIdx = 2
	a.player.audioTrackIdx = 2
	a.playerExtra().subAdjustMode = true
	a.handleCatchupPlaybackEnded()
	if a.player.lookback == nil || a.player.lookback.ProgramTitle != "Next" {
		t.Fatal("catchup did not advance to the next programme")
	}
	if a.player.subOffsetMs != 0 || a.player.subTrackIdx != 0 || a.player.audioTrackIdx != 0 || a.playerExtra().subAdjustMode {
		t.Fatal("next catchup programme inherited the previous route controls")
	}
}

func TestPlayerRoutesSpeedTestCancelsOnReplacementAndPlaybackStop(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.previewMgr = preview.NewManager("", "", 1, time.Second)
	started := make(chan string, 3)
	canceled := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- r.URL.Path
		<-r.Context().Done()
		canceled <- r.URL.Path
	}))
	defer server.Close()
	defer a.previewMgr.CancelAll()
	take := func(ch <-chan string, want string) {
		t.Helper()
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("route = %q, want %q", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s", want)
		}
	}
	for i, path := range []string{"/first", "/second", "/third"} {
		target := a.playerRouteProbeTarget(nil, model.Channel{model.KeyURL: server.URL + path})
		a.startPlayerRoutesSpeedTest(nil, []playerRouteProbe{target})
		take(started, path)
		switch i {
		case 1:
			take(canceled, "/first")
			a.stopPlayerPlaybackHandles(true)
		case 2:
			a.closePlayerSession()
		}
		if i != 0 {
			take(canceled, path)
			if a.previewMgr.LatencyPending(target.key) || a.playerExtra().routeSpeedCancel != nil {
				t.Fatal("route test survived player teardown")
			}
			if _, ok := a.previewMgr.GetLatency(target.key); ok {
				t.Fatal("canceled route probe published a result")
			}
		}
	}
}

func TestPlayerEPGSearchCacheFollowsLookupAndDay(t *testing.T) {
	a := &app{}
	t.Cleanup(a.clearPlayerExtra)
	progs := []epg.Programme{{Title: "Morning News"}, {Title: "Sports", Desc: "News bulletin"}}
	a.player.epgResult = &epg.LookupResult{Programs: progs}
	tr := i18n.Translator("en")
	a.cachedEPGDays("2026-12-04", "en", tr)
	ex := a.playerExtra()
	filter := ex.filteredEPGProgrammeIndices
	first := filter("2026-12-04", progs, []int{0}, false, "news")
	if !slices.Equal(first, []int{0}) {
		t.Fatalf("day search returned %v", first)
	}
	if again := filter("2026-12-04", progs, []int{0}, false, "news"); len(again) != 1 || &again[0] != &first[0] {
		t.Fatal("same guide and search did not reuse indices")
	}
	if next := filter("2026-12-05", progs, []int{1}, false, "news"); !slices.Equal(next, []int{1}) {
		t.Fatalf("day change returned %v", next)
	}
	if all := filter("2026-12-05", progs, nil, true, "news"); !slices.Equal(all, []int{0, 1}) {
		t.Fatalf("all-row search returned %v", all)
	}
	if sports := filter("2026-12-05", progs, nil, true, "sports"); !slices.Equal(sports, []int{1}) {
		t.Fatalf("query change returned %v", sports)
	}
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{{Title: "Sports"}, {Title: "News"}}}
	a.cachedEPGDays("2026-12-05", "en", tr)
	if updated := filter("2026-12-05", a.player.epgResult.Programs, nil, true, "sports"); !slices.Equal(updated, []int{0}) {
		t.Fatalf("lookup changes returned %v", updated)
	}
}

type aspectFitTestWindow struct {
	fakeMiniModeWindow
	minimized bool
}

func (w *aspectFitTestWindow) IsMinimized() bool { return w.minimized }

// useAspectFitTestWindow points the opt-in window fit at a fake window.
func useAspectFitTestWindow(t *testing.T, win *aspectFitTestWindow) {
	t.Helper()
	prev := playerFitWindowFor
	playerFitWindowFor = func(*app) playerFitWindow { return win }
	t.Cleanup(func() { playerFitWindowFor = prev })
}

func newAspectFitTestApp(t *testing.T) *app {
	t.Helper()
	a := &app{}
	t.Cleanup(a.clearPlayerExtra)
	a.player.loadReqID = 7
	return a
}

func TestPlayerAspectFitRejectsMinimizedAndIconicBounds(t *testing.T) {
	normal := mygo.Rectangle{X: 100, Y: 100, Width: 1024, Height: 768}
	for _, tc := range []struct {
		name      string
		bounds    mygo.Rectangle
		minimized bool
		wantCalls int
	}{
		{name: "windowed", bounds: normal, wantCalls: 1},
		{name: "minimized", bounds: normal, minimized: true},
		{name: "iconic", bounds: mygo.Rectangle{X: -32000, Width: 1024, Height: 768}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: tc.bounds}, minimized: tc.minimized}
			fitPlayerWindowBoundsToVideo(win, nil, 16.0/9.0)
			if win.setBoundsCalls != tc.wantCalls {
				t.Fatalf("SetBounds calls = %d, want %d", win.setBoundsCalls, tc.wantCalls)
			}
			if tc.wantCalls == 1 && win.bounds.Height != 576 {
				t.Fatalf("fitted height = %d, want 576", win.bounds.Height)
			}
		})
	}
}

func TestPlayerAspectFitStaysSteadyByDefault(t *testing.T) {
	a := newAspectFitTestApp(t)
	steady := mygo.Rectangle{X: 120, Y: 80, Width: 960, Height: 540}
	win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: steady}}
	useAspectFitTestWindow(t, win)
	for _, size := range [][2]int{{1920, 1080}, {640, 480}, {1920, 1080}} {
		a.notePlayerChannelSelectionForFit()
		a.player.loadReqID++
		if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, size[0], size[1]) {
			t.Fatalf("default settings fitted %dx%d", size[0], size[1])
		}
	}
	if win.setBoundsCalls != 0 || win.bounds != steady {
		t.Fatalf("steady window changed: calls=%d bounds=%+v", win.setBoundsCalls, win.bounds)
	}
}

func TestPlayerAspectFitRunsOncePerChannelSelection(t *testing.T) {
	a := newAspectFitTestApp(t)
	a.settings.autoFitPlayerWindow = true
	win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 160, Y: 90, Width: 1024, Height: 768}}}
	useAspectFitTestWindow(t, win)

	// Native backend: the selection's first decoded size fits the window.
	a.notePlayerChannelSelectionForFit()
	if !a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("native decoded size did not fit the window")
	}
	if win.setBoundsCalls != 1 || win.bounds.Height != 576 {
		t.Fatalf("native fit calls=%d bounds=%+v", win.setBoundsCalls, win.bounds)
	}

	// A reconnect advances only the load request, never the selection token.
	a.player.loadReqID++
	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 640, 480) {
		t.Fatal("reconnect refitted the window")
	}

	// A native -> relay handover and adaptive resolution changes keep it too.
	a.player.video = newDummyVideoPlayer(t)
	a.player.videoReqID = a.player.loadReqID
	if a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID, 1280, 720) {
		t.Fatal("backend handover refitted the window")
	}
	if a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID, 640, 480) {
		t.Fatal("resolution change refitted the window")
	}
	if win.setBoundsCalls != 1 {
		t.Fatalf("SetBounds calls = %d, want 1", win.setBoundsCalls)
	}

	// The next user selection fits once, through the relay path this time.
	a.notePlayerChannelSelectionForFit()
	a.player.loadReqID++
	a.player.videoReqID = a.player.loadReqID
	if !a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID, 640, 480) {
		t.Fatal("new selection did not fit on the relay path")
	}
	if win.setBoundsCalls != 2 || win.bounds.Width != 1024 || win.bounds.Height != 768 {
		t.Fatalf("relay fit calls=%d bounds=%+v", win.setBoundsCalls, win.bounds)
	}
	if a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID, 1920, 1080) {
		t.Fatal("relay refitted the same selection")
	}
}

func TestPlayerAspectFitRejectsStaleRequests(t *testing.T) {
	a := newAspectFitTestApp(t)
	a.settings.autoFitPlayerWindow = true
	win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 100, Y: 100, Width: 1024, Height: 768}}}
	useAspectFitTestWindow(t, win)
	a.player.video = newDummyVideoPlayer(t)
	a.player.videoReqID = a.player.loadReqID
	a.notePlayerChannelSelectionForFit()

	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID-1, 1920, 1080) {
		t.Fatal("stale native request fitted the window")
	}
	if a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID-1, 1920, 1080) {
		t.Fatal("stale relay request fitted the window")
	}
	// A relay request whose load has been replaced is stale even when the
	// video request id itself still matches.
	a.player.loadReqID++
	if a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID, 1920, 1080) {
		t.Fatal("replaced load fitted the window")
	}
	if win.setBoundsCalls != 0 {
		t.Fatalf("SetBounds calls = %d, want 0", win.setBoundsCalls)
	}
}

func TestPlayerAspectFitSkipsBlockedModes(t *testing.T) {
	for _, tc := range []struct {
		name string
		prep func(a *app, win *aspectFitTestWindow)
	}{
		{name: "mini", prep: func(a *app, _ *aspectFitTestWindow) { a.player.miniMode = true }},
		{name: "fullscreen flag", prep: func(a *app, _ *aspectFitTestWindow) { a.player.fullScreen = true }},
		{name: "manual aspect", prep: func(a *app, _ *aspectFitTestWindow) { a.player.aspectIdx = 1 }},
		{name: "window fullscreen", prep: func(_ *app, w *aspectFitTestWindow) { w.fullScreen = true }},
		{name: "maximized", prep: func(_ *app, w *aspectFitTestWindow) { w.maximized = true }},
		{name: "minimized", prep: func(_ *app, w *aspectFitTestWindow) { w.minimized = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAspectFitTestApp(t)
			a.settings.autoFitPlayerWindow = true
			win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 100, Y: 100, Width: 1024, Height: 768}}}
			useAspectFitTestWindow(t, win)
			a.notePlayerChannelSelectionForFit()
			tc.prep(a, win)
			if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
				t.Fatal("fit ran in a blocked mode")
			}
			if win.setBoundsCalls != 0 {
				t.Fatalf("SetBounds calls = %d, want 0", win.setBoundsCalls)
			}
		})
	}
}

func TestPlayerAspectFitClampsToSecondaryWorkArea(t *testing.T) {
	areas := []mygo.Rectangle{
		{Width: 1920, Height: 1040},
		{X: 1920, Y: 0, Width: 1280, Height: 720},
	}
	win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 2000, Y: 50, Width: 1200, Height: 1000}}}
	fitPlayerWindowBoundsToVideo(win, areas, 4.0/3.0)
	if win.setBoundsCalls != 1 {
		t.Fatalf("SetBounds calls = %d, want 1", win.setBoundsCalls)
	}
	got := win.bounds
	if got.X != 2000 || got.Y != 0 || got.Width != 960 || got.Height != 720 {
		t.Fatalf("secondary fit = %+v, want {2000 0 960 720}", got)
	}
}

func TestPlayerAspectFitKeepsFrameWhenDisplayCannotFit(t *testing.T) {
	steady := mygo.Rectangle{X: 40, Y: 40, Width: 800, Height: 600}
	win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: steady}}
	fitPlayerWindowBoundsToVideo(win, []mygo.Rectangle{{Width: 640, Height: 360}}, 4.0/3.0)
	if win.setBoundsCalls != 0 || win.bounds != steady {
		t.Fatalf("undersized display distorted the frame: calls=%d bounds=%+v", win.setBoundsCalls, win.bounds)
	}
}

func TestPlayerAspectFitExactHeightAndWaylandMultiMonitor(t *testing.T) {
	// A 960x550 frame is within 2.5% of 16:9, but 960x540 is feasible and must fit.
	win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 100, Y: 100, Width: 960, Height: 550}}}
	if !fitPlayerWindowBoundsToVideo(win, []mygo.Rectangle{{Width: 1920, Height: 1040}}, 16.0/9.0) {
		t.Fatal("expected 960x550 to snap to 960x540 for 16:9")
	}
	if win.bounds.Width != 960 || win.bounds.Height != 540 {
		t.Fatalf("fitted bounds = %+v, want 960x540", win.bounds)
	}

	// On Linux Wayland with unequal monitors and (0,0) local bounds, intersect
	// work areas conservatively and keep (0,0) without fabricating coordinates.
	waylandWin := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 0, Y: 0, Width: 1200, Height: 1000}}}
	areas := []mygo.Rectangle{
		{Width: 1920, Height: 1040},
		{X: 1920, Y: 0, Width: 1280, Height: 720},
	}
	if !fitPlayerWindowBoundsToVideoWithPositionMode(waylandWin, areas, 4.0/3.0, true) {
		t.Fatal("expected Wayland multi-monitor fit to resize within shared bounds")
	}
	if waylandWin.bounds.X != 0 || waylandWin.bounds.Y != 0 || waylandWin.bounds.Width != 960 || waylandWin.bounds.Height != 720 {
		t.Fatalf("wayland fit = %+v, want {0 0 960 720}", waylandWin.bounds)
	}

	// Even if Wayland session env vars are set, a window with non-zero global
	// coordinates (e.g. GDK_BACKEND=x11 inside Wayland) must still clamp inside
	// its monitor work area instead of drifting above Y=0.
	x11InWayland := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 100, Y: 20, Width: 960, Height: 540}}}
	if !fitPlayerWindowBoundsToVideoWithPositionMode(x11InWayland, []mygo.Rectangle{{Width: 1920, Height: 1040}}, 4.0/3.0, true) {
		t.Fatal("expected X11-in-Wayland window to fit to 4:3")
	}
	if x11InWayland.bounds.Y < 0 || x11InWayland.bounds.Width != 960 || x11InWayland.bounds.Height != 720 {
		t.Fatalf("X11-in-Wayland fit drifted off work area: %+v", x11InWayland.bounds)
	}

	// GDK_BACKEND=wayland,x11 without WAYLAND_DISPLAY or default wayland-0
	// socket falls back to X11, so a window at (0,0) on the primary monitor uses
	// the primary 1920x1040 area (1200x900) rather than intersecting with the
	// smaller secondary display.
	if isLinuxWaylandEnv("wayland,x11", "", "wayland", ":0", false) {
		t.Fatal("GDK_BACKEND=wayland,x11 without WAYLAND_DISPLAY or wayland-0 socket should detect X11 fallback")
	}
	if !isLinuxWaylandEnv("wayland,x11", "", "wayland", ":0", true) {
		t.Fatal("GDK_BACKEND=wayland,x11 with default wayland-0 socket should detect Wayland")
	}
	if !isLinuxWaylandEnv("wayland", "", "", ":0", false) {
		t.Fatal("GDK_BACKEND=wayland alone must detect Wayland even when WAYLAND_DISPLAY is unset")
	}
	if !isLinuxWaylandEnv("wayland,x11", "wayland-0", "wayland", ":0", false) {
		t.Fatal("GDK_BACKEND=wayland,x11 with WAYLAND_DISPLAY should detect Wayland")
	}
	if isLinuxWaylandEnv("x11,wayland", "wayland-0", "wayland", ":0", true) {
		t.Fatal("GDK_BACKEND=x11,wayland with DISPLAY should detect X11")
	}
	x11FallbackWin := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 0, Y: 0, Width: 1200, Height: 1000}}}
	if !fitPlayerWindowBoundsToVideoWithPositionMode(x11FallbackWin, areas, 4.0/3.0, isLinuxWaylandEnv("wayland,x11", "", "wayland", ":0", false)) {
		t.Fatal("expected X11 fallback window at (0,0) to fit on primary monitor")
	}
	if x11FallbackWin.bounds.Width != 1200 || x11FallbackWin.bounds.Height != 900 {
		t.Fatalf("X11 fallback fit = %+v, want 1200x900 on primary monitor", x11FallbackWin.bounds)
	}
}

func TestPlayerAspectFitEnablingMidPlaybackWaitsForNextChannel(t *testing.T) {
	a := newAspectFitTestApp(t)
	steady := mygo.Rectangle{X: 120, Y: 80, Width: 960, Height: 550}
	win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: steady}}
	useAspectFitTestWindow(t, win)

	// Channel selected while opt-in auto-fit is off.
	a.notePlayerChannelSelectionForFit()
	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("auto-fit should stay off before toggle")
	}

	// User enables auto-fit in Settings while this channel is already playing.
	a.settings.autoFitPlayerWindow = true
	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("enabling auto-fit resized the already-playing channel")
	}
	if win.setBoundsCalls != 0 || win.bounds != steady {
		t.Fatalf("already-playing window changed after enabling auto-fit: calls=%d bounds=%+v", win.setBoundsCalls, win.bounds)
	}

	// The next channel selection honors the enabled setting cleanly.
	a.notePlayerChannelSelectionForFit()
	a.player.loadReqID++
	if !a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("next channel selection did not fit after enabling auto-fit")
	}
	if win.setBoundsCalls != 1 || win.bounds.Width != 960 || win.bounds.Height != 540 {
		t.Fatalf("next channel fit = calls=%d bounds=%+v, want 1 call 960x540", win.setBoundsCalls, win.bounds)
	}

	// Maximized relay start with auto-fit on -> disable -> restore -> re-enable
	// must NOT retroactively resize the already-playing relay channel.
	relayWin := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 100, Y: 100, Width: 960, Height: 540}}}
	relayWin.maximized = true
	useAspectFitTestWindow(t, relayWin)
	a.settings.autoFitPlayerWindow = true
	a.notePlayerChannelSelectionForFit()
	a.player.loadReqID++
	a.player.video = newDummyVideoPlayer(t)
	a.player.videoReqID = a.player.loadReqID
	if a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID, 640, 480) {
		t.Fatal("maximized relay window should not fit")
	}
	// User turns auto-fit off while still playing, restores window, then turns it back on.
	a.settings.autoFitPlayerWindow = false
	if a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID, 640, 480) {
		t.Fatal("disabled auto-fit should not resize relay")
	}
	relayWin.maximized = false
	a.settings.autoFitPlayerWindow = true
	if a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID, 640, 480) {
		t.Fatal("re-enabling auto-fit resized the already-playing relay channel")
	}
	if relayWin.setBoundsCalls != 0 {
		t.Fatalf("relay SetBounds calls = %d, want 0", relayWin.setBoundsCalls)
	}
}

func TestPlayerAspectFitAdvancesOnCatchupAndReturnToLive(t *testing.T) {
	a := newAspectFitTestApp(t)
	a.settings.autoFitPlayerWindow = true
	win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 120, Y: 80, Width: 960, Height: 540}}}
	useAspectFitTestWindow(t, win)

	// Consume the live selection's fit budget (already 16:9).
	a.notePlayerChannelSelectionForFit()
	if !a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("eligible live selection should consume fit budget")
	}
	beforeGen := a.playerExtra().channelFitGen

	ch := model.Channel{
		model.KeyName:          "CCTV-7",
		model.KeyURL:           "http://example.test/live/ch7.m3u8",
		model.KeyCatchup:       "default",
		model.KeyCatchupSource: "http://example.test/replay/ch7.m3u8?start=${(b)yyyyMMddHHmmss}&end=${(e)yyyyMMddHHmmss}",
	}
	ch.EnsureKey()
	a.player.channel = ch
	now := time.Now()
	prog := epg.Programme{Title: "回看节目", Start: now.Add(-2 * time.Hour), Stop: now.Add(-1 * time.Hour)}
	if !a.startCatchupPlaybackWithEffectiveStop(prog, prog.Stop) {
		t.Fatal("startCatchupPlaybackWithEffectiveStop returned false")
	}
	if a.playerExtra().channelFitGen <= beforeGen {
		t.Fatal("catch-up selection did not advance channelFitGen")
	}
	if !a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 640, 480) {
		t.Fatal("4:3 catch-up recording did not fit window")
	}
	if win.bounds.Height != 720 {
		t.Fatalf("catch-up fitted height = %d, want 720", win.bounds.Height)
	}

	catchupGen := a.playerExtra().channelFitGen
	a.exitCatchupToLive()
	if a.playerExtra().channelFitGen <= catchupGen {
		t.Fatal("exitCatchupToLive did not advance channelFitGen")
	}
	if !a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("returning to 16:9 live did not fit window back")
	}
	if win.bounds.Height != 540 {
		t.Fatalf("live fitted height = %d, want 540", win.bounds.Height)
	}

	// Automatic catch-up transitions (live-edge handover and automatic next-program
	// advance on EOF) must NOT create a fresh auto-fit opportunity without user action.
	prog1 := epg.Programme{Title: "历史节目1", Start: now.Add(-3 * time.Hour), Stop: now.Add(-2 * time.Hour)}
	prog2 := epg.Programme{Title: "历史节目2", Start: now.Add(-2 * time.Hour), Stop: now.Add(-1 * time.Hour)}
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{prog1, prog2}}
	if !a.startCatchupPlaybackWithEffectiveStop(prog1, prog1.Stop) {
		t.Fatal("user catchup selection of prog1 failed")
	}
	if !a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 640, 480) {
		t.Fatal("user-selected 4:3 prog1 did not fit")
	}
	if win.bounds.Height != 720 {
		t.Fatalf("prog1 fitted height = %d, want 720", win.bounds.Height)
	}
	// Clear FollowingPrograms so handleCatchupPlaybackEnded exercises the EPG
	// fallback path (startCatchupPlaybackAuto).
	a.player.lookback.FollowingPrograms = nil
	genBeforeAutoNext := a.playerExtra().channelFitGen
	a.handleCatchupPlaybackEnded()
	if a.playerExtra().channelFitGen != genBeforeAutoNext {
		t.Fatalf("automatic next-program fallback advanced channelFitGen %d -> %d", genBeforeAutoNext, a.playerExtra().channelFitGen)
	}
	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("automatic next-program fallback resized the window")
	}
	if win.bounds.Height != 720 {
		t.Fatalf("window resized on automatic next-program fallback: height=%d", win.bounds.Height)
	}
	// Automatic live-edge handover must also keep the window steady.
	a.exitCatchupToLiveAuto()
	if a.playerExtra().channelFitGen != genBeforeAutoNext {
		t.Fatalf("automatic live-edge handover advanced channelFitGen %d -> %d", genBeforeAutoNext, a.playerExtra().channelFitGen)
	}
	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("automatic live-edge handover resized the window")
	}
	if win.bounds.Height != 720 {
		t.Fatalf("window resized on automatic live-edge handover: height=%d", win.bounds.Height)
	}

	// Opening catch-up while maximized leaves its fit pending; an automatic
	// return to live (or automatic queued next-program advance) must retire that
	// pending fit so restoring the window later does NOT resize the live stream.
	maxWin := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 120, Y: 80, Width: 960, Height: 600}}}
	maxWin.maximized = true
	useAspectFitTestWindow(t, maxWin)
	if !a.startCatchupPlaybackWithEffectiveStop(prog1, prog1.Stop) {
		t.Fatal("maximized catchup start failed")
	}
	if !a.autoFitPlayerWindowPending() {
		t.Fatal("expected pending fit after maximized catchup start")
	}
	a.exitCatchupToLiveAuto()
	maxWin.maximized = false
	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("automatic return to live inherited pending maximized catchup fit")
	}
	if maxWin.setBoundsCalls != 0 || maxWin.bounds.Height != 600 {
		t.Fatalf("restored window resized after automatic return to live: calls=%d bounds=%+v", maxWin.setBoundsCalls, maxWin.bounds)
	}

	// Same guard when advancing automatically to a queued next programme while maximized.
	maxWin.maximized = true
	if !a.startCatchupPlaybackWithEffectiveStop(prog1, prog1.Stop) {
		t.Fatal("second maximized catchup start failed")
	}
	if !a.autoFitPlayerWindowPending() {
		t.Fatal("expected pending fit before automatic queued next-program advance")
	}
	a.handleCatchupPlaybackEnded()
	maxWin.maximized = false
	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 1920, 1080) {
		t.Fatal("automatic queued next-program advance inherited pending maximized catchup fit")
	}
	if maxWin.setBoundsCalls != 0 || maxWin.bounds.Height != 600 {
		t.Fatalf("restored window resized after automatic queued advance: calls=%d bounds=%+v", maxWin.setBoundsCalls, maxWin.bounds)
	}

	// Automatic playlist advance (auto-play-next failover or list loop) while
	// maximized must also retire any unconsumed pending fit from the previous
	// channel so restoring the window later does NOT resize to the new channel.
	autoWin := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 120, Y: 80, Width: 960, Height: 540}}}
	autoWin.maximized = true
	useAspectFitTestWindow(t, autoWin)
	ch1 := model.Channel{model.KeyName: "Ch-1", model.KeyURL: "http://example.test/ch1.m3u8"}
	ch2 := model.Channel{model.KeyName: "Ch-2", model.KeyURL: "http://example.test/ch2.m3u8"}
	ch1.EnsureKey()
	ch2.EnsureKey()
	a.settings.autoPlayNext = true
	a.player.playlist = []model.Channel{ch1, ch2}
	a.player.playlistIdx = 0
	a.player.channel = ch1
	a.player.playing = true
	a.player.autoNextHops = 0
	a.notePlayerChannelSelectionForFit()
	if !a.autoFitPlayerWindowPending() {
		t.Fatal("expected pending fit after maximized channel open")
	}
	if !a.tryAutoPlayNextChannel() {
		t.Fatal("tryAutoPlayNextChannel returned false")
	}
	autoWin.maximized = false
	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 640, 480) {
		t.Fatal("automatic playlist advance inherited pending maximized fit")
	}
	if autoWin.setBoundsCalls != 0 || autoWin.bounds.Height != 540 {
		t.Fatalf("restored window resized after automatic playlist advance: calls=%d bounds=%+v", autoWin.setBoundsCalls, autoWin.bounds)
	}
}

func TestPlayerAspectFitBackupRestoreConsumesPendingFit(t *testing.T) {
	a := newAspectFitTestApp(t)
	win := &aspectFitTestWindow{fakeMiniModeWindow: fakeMiniModeWindow{bounds: mygo.Rectangle{X: 120, Y: 80, Width: 960, Height: 540}}}
	win.maximized = true
	useAspectFitTestWindow(t, win)

	// Start maximized with auto-fit on; fit stays pending while maximized.
	a.settings.autoFitPlayerWindow = true
	a.notePlayerChannelSelectionForFit()
	if !a.autoFitPlayerWindowPending() {
		t.Fatal("expected pending fit after maximized channel start")
	}

	// Simulate restoring a backup that turns auto-fit off, then restoring one
	// that turns it back on, while playback is paused (no snapshot delivered).
	offDTO := defaultUISettings().toDTO(a.sidebarWidth, a.collapsed)
	offDTO.AutoFitPlayerWindow = false
	a.applyPersistedSettings(offDTO)

	onDTO := defaultUISettings().toDTO(a.sidebarWidth, a.collapsed)
	onDTO.AutoFitPlayerWindow = true
	a.applyPersistedSettings(onDTO)

	// Unmaximizing and resuming must NOT resize the already-playing channel.
	win.maximized = false
	if a.maybeFitPlayerWindowToVideoAspect(a.player.loadReqID, 640, 480) {
		t.Fatal("backup restore off->on resized the already-playing channel after unmaximize")
	}
	if win.setBoundsCalls != 0 {
		t.Fatalf("SetBounds calls = %d, want 0", win.setBoundsCalls)
	}
}

// subtitleOverlayHarness mounts the standalone subtitle overlay the way the
// pre-1.0 frame ran it: the whole view rebuilds when the overlay's own
// scheduling asks for a repaint (a caption hold, a cue boundary or a
// translation retry) and when the test moves the playhead and calls rebuild.
// The layer around the view is what a retained window does not provide, so
// tests of the immediate overlay need it.
type subtitleOverlayHarness struct {
	*ui.Tester
	tick  *ui.Signal[uint64]
	wakes int
}

// rebuild re-runs the harness's view for the current player state.
func (h *subtitleOverlayHarness) rebuild() {
	h.tick.Set(h.tick.Peek() + 1)
	h.Frame()
}

// wakeCount is how many repaints the overlay's own scheduling requested.
func (h *subtitleOverlayHarness) wakeCount() int { return h.wakes }

var playerSubtitleOverlayRepaint func()

func (a *app) renderPlayerSubtitleOverlay(pos time.Duration, paintControls ...bool) {
	if a.player.subtitleMode == 0 {
		return
	}
	c := ui.Current()
	ex := a.playerExtra()
	controlsVisible := !ex.chrome.hidden
	if len(paintControls) > 0 {
		controlsVisible = paintControls[0]
	}
	w := &windowSignals{
		kind:     windowPlayer,
		scope:    winScopePlayer,
		alive:    true,
		size:     c.Size(),
		titleBar: c.TitleBar(),
	}
	repaint := ui.NewSignal[uint64](0)
	var cancel func()
	ui.DynamicOn(func() uint64 { return repaint.Get() }, func(_ uint64) {
		ui.OnCleanup(func() {
			if cancel != nil {
				cancel()
				cancel = nil
			}
		})
		cx, cy := a.floatingSubtitleCenter()
		m := &playerMount{
			a: a,
			w: w,
			ui: playerUISignals{
				paintControls: ui.NewSignal(controlsVisible),
				captionEmpty:  ui.NewSignal(true),
				subCenterX:    ui.NewSignal(float32(cx)),
				subCenterY:    ui.NewSignal(float32(cy)),
			},
		}
		view := m.playerCaptionAt(c.Now(), pos)
		m.ui.caption = ui.NewSignal(view)
		if m.captionWait > 0 {
			if cancel != nil {
				cancel()
			}
			cancel = c.After(m.captionWait, func() {
				cancel = nil
				if playerSubtitleOverlayRepaint != nil {
					playerSubtitleOverlayRepaint()
					return
				}
				repaint.Set(repaint.Peek() + 1)
			})
		}
		if view.orig == "" && view.trans == "" && view.status == "" && view.warning == "" {
			return
		}
		m.buildSubtitleOverlay()
	})
}

func newSubtitleOverlayHarness(t *testing.T, render func(), width, height float32) *subtitleOverlayHarness {
	t.Helper()
	h := &subtitleOverlayHarness{tick: ui.NewSignal[uint64](0)}
	prev := playerSubtitleOverlayRepaint
	playerSubtitleOverlayRepaint = func() {
		h.wakes++
		h.tick.Set(h.tick.Peek() + 1)
	}
	t.Cleanup(func() { playerSubtitleOverlayRepaint = prev })
	h.Tester = newUITester(t, func() {
		ui.DynamicOn(func() uint64 { return h.tick.Get() }, func(_ uint64) {
			render()
		})
	}, width, height)
	return h
}

func TestPlayerRoutesDrawerClearsStaleProxyTimeoutOnProxyEdit(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.showDelay = true
	a.settings.useSystemHTTPProxy = false

	// Local closed listener acts as a deterministic dead proxy producing "超时".
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	deadHost, deadPort, ok := strings.Cut(strings.TrimPrefix(deadSrv.URL, "http://"), ":")
	if !ok {
		t.Fatalf("unexpected dead server URL %q", deadSrv.URL)
	}
	deadSrv.Close()

	a.userProxies = []model.UserProxy{{
		ID:   "proxy-ce4",
		Name: "Named Proxy",
		Type: "HTTP",
		Host: deadHost,
		Port: deadPort,
	}}
	ch := model.Channel{
		model.KeyName:          "Proxy Route Channel",
		model.KeyURL:           "http://192.0.2.99/live.m3u8",
		model.KeySourceProxyID: "proxy-ce4",
	}
	ch.EnsureKey()
	a.player.channel = ch.Clone()
	a.player.playlist = []model.Channel{ch.Clone()}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.loadReqID = 1
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	a.player.drawerOpen = true
	a.player.drawerTab = 2

	targetBefore := a.playerRouteProbeTarget(nil, a.player.channel)
	if targetBefore.key == "" {
		t.Fatal("expected non-empty route probe key for named proxy channel")
	}
	done := make(chan preview.LatencyEntry, 1)
	client, err := a.httpClientForChannel(nil, a.player.channel)
	if err != nil {
		t.Fatalf("httpClientForChannel: %v", err)
	}
	if !a.previewMgr.RefreshLatency(t.Context(), client, targetBefore.key, targetBefore.url, "", nil, func(e preview.LatencyEntry) {
		done <- e
	}) {
		t.Fatal("RefreshLatency did not enqueue probe")
	}
	select {
	case entry := <-done:
		if entry.Reachable {
			t.Fatalf("expected unreachable probe through dead proxy, got %+v", entry)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for dead proxy probe")
	}

	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Frame()
	if !tt.HasText("超时") {
		t.Fatalf("expected initial 超时 badge in open Routes drawer, texts=%v", tt.Texts())
	}

	// Edit the named proxy's host/port in Settings while leaving the Routes
	// drawer open and publish changeAll, just as Settings save does.
	a.userProxies[0].Host = "127.0.0.1"
	a.userProxies[0].Port = "18889"
	targetAfter := a.playerRouteProbeTarget(nil, a.player.channel)
	if targetAfter.key == "" || targetAfter.key == targetBefore.key {
		t.Fatalf("expected route probe key to change after proxy edit: before=%q after=%q", targetBefore.key, targetAfter.key)
	}
	a.publishUI(changeAll)
	tt.Frame()
	if tt.HasText("超时") {
		t.Fatalf("stale 超时 badge remained in Routes drawer after named proxy edit: texts=%v", tt.Texts())
	}
}

func BenchmarkProjectPlayerChrome_20kPlaylist(b *testing.B) {
	a := newApp()
	defer a.shutdown()

	const n = 20_000
	playlist := make([]model.Channel, n)
	cfgIDs := make([]string, n)
	for i := range n {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Channel %05d HD", i),
			model.KeyURL:        fmt.Sprintf("http://example.test/live/%05d.m3u8", i),
			model.KeyGroupTitle: fmt.Sprintf("Group %02d", i%32),
			model.KeyTvgLogo:    fmt.Sprintf("http://example.test/logo/%05d.png", i),
			model.KeyTvgID:      fmt.Sprintf("tvg-%05d", i),
		}
		ch.EnsureKey()
		playlist[i] = ch
		cfgIDs[i] = "cfg-bench"
	}
	a.player.configID = "cfg-bench"
	a.player.channel = playlist[0].Clone()
	a.player.playlist = playlist
	a.player.playlistConfigIDs = cfgIDs
	a.player.playlistIdx = 0
	a.player.sessionActive = true
	a.player.playing = true

	w := &windowSignals{kind: windowPlayer, scope: winScopePlayer, alive: true}
	a.initPlayerSignals(w)
	a.projectPlayerChrome(w)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		a.projectPlayerChrome(w)
	}
}

func BenchmarkPlayerTickReadoutsAndCaptions(b *testing.B) {
	a := newApp()
	defer a.shutdown()

	ch := model.Channel{
		model.KeyName: "Bench VOD",
		model.KeyURL:  "http://example.test/vod.mp4",
	}
	ch.EnsureKey()
	a.player.channel = ch
	a.player.sessionActive = true
	a.player.playing = true
	a.player.loadReqID = 1
	a.player.subtitleMode = 1
	a.settings.subTranslationMode = "双语"
	a.player.metrics = &player.StreamMetrics{
		Width:        1920,
		Height:       1080,
		FPS:          60,
		VideoBitrate: 8_500_000,
	}
	a.player.subCues = []subtitle.Cue{
		{Start: 10 * time.Second, End: 20 * time.Second, Text: "Hello world", Translated: "你好，世界"},
		{Start: 25 * time.Second, End: 35 * time.Second, Text: "Next line", Translated: "下一句"},
	}
	a.playerExtra().subCuesGen = 1

	w := &windowSignals{kind: windowPlayer, scope: winScopePlayer, alive: true}
	a.initPlayerSignals(w)
	m := &playerMount{
		a: a,
		w: w,
		p: &w.player,
		ui: playerUISignals{
			seekReadout:    ui.NewSignal(""),
			hudBitrate:     ui.NewSignal(""),
			hudSpeed:       ui.NewSignal(""),
			seekMarks:      ui.NewSignal(aptvSliderMarks{}),
			screenshotBusy: ui.NewSignal(false),
			subtitleOn:     ui.NewSignal(true),
			subCenterX:     ui.NewSignal[float32](0.5),
			subCenterY:     ui.NewSignal[float32](0.9),
			caption:        ui.NewSignal(playerCaptionView{}),
			captionEmpty:   ui.NewSignal(false),
			volumeBucket:   ui.NewSignal(2),
			muted:          ui.NewSignal(false),
			sleepText:      ui.NewSignal(""),
			hudResolution:  ui.NewSignal(""),
		},
	}
	now := time.Unix(1_700_000_000, 0)
	dur := 2 * time.Hour
	m.tickReadouts(now, 15*time.Second, dur)
	m.tickCaptions(now, 15*time.Second)
	m.syncReadoutSignals()

	b.ReportAllocs()
	b.ResetTimer()
	var step int64
	for b.Loop() {
		// Advance within the same whole second (60Hz ticks at +16ms mod 900ms).
		pos := 15*time.Second + time.Duration((step*16)%900)*time.Millisecond
		step++
		m.tickReadouts(now, pos, dur)
		m.tickCaptions(now, pos)
		m.syncReadoutSignals()
	}
}

func BenchmarkCurrentPlayerRoutes(b *testing.B) {
	a := newApp()
	defer a.shutdown()

	ch := model.Channel{
		model.KeyName: "Multi Route",
		model.KeyURL:  "http://example.test/r1.m3u8",
	}
	ch.EnsureKey()
	ch.SetSubChannels([]model.Channel{
		{model.KeyName: "Backup 1", model.KeyURL: "http://example.test/r2.m3u8"},
		{model.KeyName: "Backup 2", model.KeyURL: "http://example.test/r3.m3u8"},
	})
	a.player.channel = ch
	_ = a.currentPlayerRoutes()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = a.currentPlayerRoutes()
	}
}

func BenchmarkResolveFavoriteLocalConfigIDs_500Favs_20k(b *testing.B) {
	a := newApp()
	defer a.shutdown()

	const totalChannels = 20_000
	const favCount = 500
	cfg := &model.Config{
		ID:       "local-bench-20k",
		Title:    "Local 20k",
		Type:     model.ConfigTypeLocal,
		Channels: make([]model.Channel, totalChannels),
	}
	for i := range totalChannels {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Local Channel %05d", i),
			model.KeyURL:        fmt.Sprintf("/media/local/channel_%05d.ts", i),
			model.KeyGroupTitle: fmt.Sprintf("Group %02d", i%20),
		}
		ch.EnsureEntryID(fmt.Sprintf("local-entry-%05d", i))
		ch.EnsureKey()
		cfg.Channels[i] = ch
	}
	a.configs = []*model.Config{cfg}
	a.configsByID = nil

	favs := make([]model.Channel, favCount)
	for i := range favCount {
		idx := (i * (totalChannels / favCount)) + 37
		if idx >= totalChannels {
			idx = totalChannels - 1
		}
		src := cfg.Channels[idx]
		fav := src.Clone()
		fav[model.KeySourceConfigID] = cfg.ID
		if i%5 != 0 {
			fav[model.KeySourceEntryID] = src.EntryID()
		}
		favs[i] = fav
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out := a.resolveFavoriteLocalConfigIDs(favs)
		if out[0] != cfg.ID || out[favCount-1] != cfg.ID {
			b.Fatalf("unexpected resolved IDs: first=%q last=%q", out[0], out[favCount-1])
		}
	}
}

func makeBenchEPGProgrammes(n int) []epg.Programme {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)
	progs := make([]epg.Programme, n)
	titles := []string{"Morning News Live", "Prime Sports Arena", "World Cinema Special", "Nature Documentary", "Evening Talk Show", "Late Night Music"}
	descs := []string{"Daily headlines and live weather updates", "Championship highlights and expert analysis", "Award-winning feature presentation in HD", "Wildlife exploration across remote continents", "Interviews with guests and cultural commentary", "Live studio concert performance"}
	for i := range n {
		st := base.Add(time.Duration(i) * time.Minute)
		progs[i] = epg.Programme{
			ChannelID: "bench-ch-1",
			Start:     st,
			Stop:      st.Add(time.Minute),
			Title:     fmt.Sprintf("%s #%05d", titles[i%len(titles)], i),
			Desc:      descs[i%len(descs)],
		}
	}
	return progs
}

func BenchmarkCachedEPGDays_10k(b *testing.B) {
	a := newApp()
	defer a.shutdown()

	res := &epg.LookupResult{Programs: makeBenchEPGProgrammes(10_000)}
	a.player.epgResult = res
	tr := i18n.Translator("简体中文")
	ex := a.playerExtra()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ex.epgCacheResult = nil
		days, _, _ := a.cachedEPGDays("2026-12-04", i18n.LangZhHans, tr)
		if len(days) == 0 {
			b.Fatal("expected non-empty EPG days")
		}
	}
}

func BenchmarkFilterEPGProgrammeIndices_10k(b *testing.B) {
	a := newApp()
	defer a.shutdown()

	progs := makeBenchEPGProgrammes(10_000)
	a.player.epgResult = &epg.LookupResult{Programs: progs}
	tr := i18n.Translator("简体中文")
	a.cachedEPGDays("2026-12-04", i18n.LangZhHans, tr)
	ex := a.playerExtra()
	queries := []string{"news", "sports", "cinema", "wildlife", "concert", "documentary", "headlines", "talk"}

	b.ReportAllocs()
	b.ResetTimer()
	qIdx := 0
	for b.Loop() {
		q := queries[qIdx%len(queries)]
		qIdx++
		got := ex.filteredEPGProgrammeIndices("", progs, nil, true, q)
		if len(got) == 0 {
			b.Fatalf("expected matches for %q", q)
		}
	}
}

func BenchmarkMergeEPGMembers_20k(b *testing.B) {
	a := newApp()
	defer a.shutdown()

	makeMember := func(id string, base int) *model.Config {
		chs := make([]model.Channel, 10_000)
		for i := range chs {
			ch := model.Channel{
				model.KeyName:  fmt.Sprintf("Ch %05d", base+i),
				model.KeyURL:   fmt.Sprintf("http://cdn.example.test/live/%05d.m3u8", base+i),
				model.KeyTvgID: fmt.Sprintf("tvg-%05d", base+i),
			}
			ch.EnsureEntryID(fmt.Sprintf("%s-entry-%05d", id, i))
			ch.EnsureKey()
			chs[i] = ch
		}
		return &model.Config{ID: id, Title: id, Type: model.ConfigTypeRemote, Channels: chs}
	}
	m1 := makeMember("merge-src-1", 0)
	m2 := makeMember("merge-src-2", 10_000)
	mergeCfg := &model.Config{
		ID:             "merge-cfg",
		Title:          "Merged",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{m1.ID, m2.ID},
	}
	a.configs = []*model.Config{m1, m2, mergeCfg}
	a.configsByID = nil
	target := m2.Channels[9_950].Clone()
	delete(target, model.KeyMergeSourceID)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		delete(target, model.KeyMergeSourceID)
		members, _ := a.mergeEPGMembers(mergeCfg, target)
		if len(members) != 2 || members[0].ID != m2.ID {
			b.Fatalf("unexpected owner order: %v", members)
		}
	}
}

func BenchmarkFindLegacyXtreamOwner_20k(b *testing.B) {
	a := newApp()
	defer a.shutdown()

	makeXtream := func(id, host string, base int) *model.Config {
		chs := make([]model.Channel, 10_000)
		for i := range chs {
			ch := model.Channel{
				model.KeyName:     fmt.Sprintf("Xt %05d", base+i),
				model.KeyURL:      fmt.Sprintf("http://%s:8080/live/alice/secret/%d.ts", host, base+i),
				model.KeyStreamID: fmt.Sprintf("%d", base+i),
			}
			ch.EnsureEntryID(fmt.Sprintf("%s-entry-%05d", id, i))
			ch.EnsureKey()
			chs[i] = ch
		}
		return &model.Config{
			ID:        id,
			Title:     id,
			Type:      model.ConfigTypeXtream,
			RemoteURL: "http://" + host + ":8080",
			Username:  "alice",
			Password:  "secret",
			Channels:  chs,
		}
	}
	x1 := makeXtream("xt-1", "panel1.example.test", 0)
	x2 := makeXtream("xt-2", "panel2.example.test", 10_000)
	mergeCfg := &model.Config{
		ID:             "merge-xt",
		Title:          "Merged Xtream",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{x1.ID, x2.ID},
	}
	a.configs = []*model.Config{x1, x2, mergeCfg}
	a.configsByID = nil
	target := x2.Channels[9_950].Clone()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		owner := a.findLegacyXtreamOwner(mergeCfg, target)
		if owner == nil || owner.ID != x2.ID {
			b.Fatalf("unexpected xtream owner: %v", owner)
		}
	}
}
