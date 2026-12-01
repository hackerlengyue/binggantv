package main

import (
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func TestPlayerChromeIdleWithoutPointer(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 1
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "buffering"
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	visible := func(want bool) {
		t.Helper()
		if _, ok := tt.Find("静音"); ok != want {
			t.Fatalf("dock visible=%v, want %v, time=%v, texts=%v", ok, want, tt.Now(), tt.Texts())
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
	tt.Move(260, 250)
	visible(true)
}

func TestPlayerChromeHoverExitAndMenu(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.loadReqID = 1
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	checkHidden := func(want bool) {
		t.Helper()
		if a.playerExtra().chrome.hidden != want {
			t.Fatalf("hidden=%v, want %v at %v", !want, want, tt.Now())
		}
	}
	mute, ok := tt.Find("静音")
	if !ok {
		t.Fatal("missing volume button")
	}
	tt.Move(mute.X+mute.W/2, mute.Y+mute.H/2)
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	if !a.player.volumePopoverOpen {
		t.Fatal("volume capsule did not open")
	}
	tt.Move(-5, -5)
	tt.Advance(playerControlsExitDelay - time.Millisecond)
	checkHidden(false)
	tt.Advance(time.Millisecond + playerControlsFadeDuration)
	checkHidden(true)
	if a.player.volumePopoverOpen {
		t.Fatal("volume capsule retained hover outside window")
	}
	tt.Move(300, 240)
	checkHidden(false)
	tt.Advance(playerControlsIdleTimeout - time.Millisecond)
	checkHidden(false)
	tt.Advance(time.Millisecond + playerControlsFadeDuration)
	checkHidden(true)
	tt.Move(320, 240)
	tt.RightClickAt(320, 240)
	if len(tt.Menu()) == 0 {
		t.Fatal("canvas menu did not open")
	}
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	tt.Key(0, ui.KeyEscape)
	if len(tt.Menu()) != 0 {
		t.Fatal("canvas menu did not close")
	}
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	checkHidden(true)
	tt.Move(380, 15)
	tt.Advance(2 * playerControlsIdleTimeout)
	checkHidden(false)
	tt.SetWindowActive(false)
	tt.Advance(playerControlsExitDelay + playerControlsFadeDuration)
	checkHidden(true)

	// Keep the pointer stationary on the canvas while focus leaves and returns.
	tt.SetWindowActive(true)
	tt.Move(380, 240)
	tt.SetWindowActive(false)
	tt.Advance(playerControlsExitDelay + playerControlsFadeDuration)
	checkHidden(true)
	tt.SetWindowActive(true)
	checkHidden(false)
	tt.Advance(playerControlsIdleTimeout - time.Millisecond)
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
			ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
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

func TestPlayerChromePlaybackTransitions(t *testing.T) {
	a := newTestAppWithStore(t)
	surface := &recordingChromeSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer)}
	a.player.nativeSurf = surface
	a.player.loadReqID = 1
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.nativeSnap.State = "playing"
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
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
			tt.Advance(playerControlsIdleTimeout - time.Millisecond)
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
	a.player.fullScreen = true
	tt.Frame()
	if surface.hidden {
		t.Fatal("fullscreen transition inherited hidden chrome")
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
}

func TestPlayerChromeExitDuringSeek(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing, a.player.nativeActive, a.player.sessionActive = true, true, true
	a.player.loadReqID = 1
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	a.player.nativeSnap.DurationSec = 300
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	seek, ok := tt.Find("播放进度")
	if !ok {
		t.Fatal("missing seek slider")
	}
	x, y := seek.X+seek.W/2, seek.Y+seek.H/2
	tt.Move(x, y)
	tt.PressButton(0, x, y)
	tt.Move(-8, y)
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !a.playerExtra().seekDragging || a.playerExtra().chrome.hidden {
		t.Fatal("seek drag lost chrome outside window")
	}
	tt.ReleaseButton(0, -8, y)
	tt.Advance(playerControlsExitDelay + playerControlsFadeDuration)
	if !a.playerExtra().chrome.hidden {
		t.Fatal("release outside did not use short exit deadline")
	}
}
