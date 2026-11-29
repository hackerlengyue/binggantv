package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// piPSurfaceWithState scripts CanPiP independently of the snapshot so tests can
// model the surface losing PiP readiness during the toggle attempt.
type piPSurfaceWithState struct {
	*fakeNativePlayerSurface
	ready     bool
	toggleErr error
	toggles   int
}

func (s *piPSurfaceWithState) CanPiP() bool { return s.ready }

func (s *piPSurfaceWithState) TogglePiP() error {
	s.toggles++
	s.ready = false
	return s.toggleErr
}

// noAirPlaySurface is a non-Apple surface (libmpv reports SupportsAirPlay
// false) that still implements the full interface.
type noAirPlaySurface struct{ *fakeNativePlayerSurface }

func (noAirPlaySurface) SupportsAirPlay() bool { return false }

// refusingAirPlaySurface claims AirPlay support but cannot present the picker.
type refusingAirPlaySurface struct{ *fakeNativePlayerSurface }

func (refusingAirPlaySurface) ShowAirPlay(*mygo.Window, ui.Rect) bool { return false }

func TestPlayerPiPNativeToggle(t *testing.T) {
	fake := newFakeNativePlayerSurface("fake")
	fake.snapshot.PiPSupported = true

	fallbacks := 0
	outcome, err := triggerPlayerPiP(fake, func() { fallbacks++ })
	if err != nil {
		t.Fatalf("triggerPlayerPiP() err = %v, want nil", err)
	}
	if outcome != pipOutcomeNativeToggled {
		t.Fatalf("triggerPlayerPiP() = %v, want %v", outcome, pipOutcomeNativeToggled)
	}
	if fake.pipToggles != 1 {
		t.Fatalf("TogglePiP calls = %d, want 1", fake.pipToggles)
	}
	if fallbacks != 0 {
		t.Fatalf("mini-mode fallback called %d times, want 0", fallbacks)
	}
}

func TestPlayerPiPUnsupportedFallsBackToMiniMode(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "sentinel", err: errors.ErrUnsupported},
		{name: "wrapped", err: fmt.Errorf("native view not attached: %w", errors.ErrUnsupported)},
		{name: "joined", err: errors.Join(errors.ErrUnsupported, errors.New("libmpv not found"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeNativePlayerSurface("fake")
			fake.snapshot.PiPSupported = true
			fake.pipErr = tc.err

			fallbacks := 0
			outcome, err := triggerPlayerPiP(fake, func() { fallbacks++ })
			if err != nil {
				t.Fatalf("triggerPlayerPiP() err = %v, want nil (fallback succeeded)", err)
			}
			if outcome != pipOutcomeFallbackMiniMode {
				t.Fatalf("triggerPlayerPiP() = %v, want %v", outcome, pipOutcomeFallbackMiniMode)
			}
			if fake.pipToggles != 1 {
				t.Fatalf("TogglePiP calls = %d, want 1", fake.pipToggles)
			}
			if fallbacks != 1 {
				t.Fatalf("mini-mode fallback called %d times, want 1", fallbacks)
			}
		})
	}
}

func TestPlayerPiPNotReadyFallsBackToMiniMode(t *testing.T) {
	// CanPiP false before the attempt: native PiP is never tried, the mini
	// window opens directly (covers libmpv and an unopened appleplayer view).
	surf := &piPSurfaceWithState{ready: false}
	surf.fakeNativePlayerSurface = newFakeNativePlayerSurface("fake")
	fallbacks := 0
	outcome, err := triggerPlayerPiP(surf, func() { fallbacks++ })
	if err != nil {
		t.Fatalf("triggerPlayerPiP() err = %v, want nil", err)
	}
	if outcome != pipOutcomeFallbackMiniMode {
		t.Fatalf("triggerPlayerPiP() = %v, want %v", outcome, pipOutcomeFallbackMiniMode)
	}
	if surf.toggles != 0 {
		t.Fatalf("TogglePiP calls = %d, want 0 while PiP is not ready", surf.toggles)
	}
	if fallbacks != 1 {
		t.Fatalf("mini-mode fallback called %d times, want 1", fallbacks)
	}

	// PiP was ready but the attempt made the surface not-ready (generic error,
	// not ErrUnsupported): still fall back instead of surfacing the error.
	lost := &piPSurfaceWithState{ready: true, toggleErr: errors.New("no active video")}
	lost.fakeNativePlayerSurface = newFakeNativePlayerSurface("fake")
	fallbacks = 0
	outcome, err = triggerPlayerPiP(lost, func() { fallbacks++ })
	if err != nil {
		t.Fatalf("lost-readiness err = %v, want nil", err)
	}
	if outcome != pipOutcomeFallbackMiniMode || lost.toggles != 1 || fallbacks != 1 {
		t.Fatalf("lost-readiness = (%v, toggles=%d, fallbacks=%d), want (fallback, 1, 1)",
			outcome, lost.toggles, fallbacks)
	}
}

func TestPlayerPiPNilSurfaceFallsBackToMiniMode(t *testing.T) {
	var surf nativePlayerSurface // no native engine on this platform yet
	fallbacks := 0
	outcome, err := triggerPlayerPiP(surf, func() { fallbacks++ })
	if err != nil {
		t.Fatalf("triggerPlayerPiP(nil) err = %v, want nil", err)
	}
	if outcome != pipOutcomeFallbackMiniMode {
		t.Fatalf("triggerPlayerPiP(nil) = %v, want %v", outcome, pipOutcomeFallbackMiniMode)
	}
	if fallbacks != 1 {
		t.Fatalf("mini-mode fallback called %d times, want 1", fallbacks)
	}
}

func TestPlayerPiPErrorPropagatesWhenSurfaceStaysReady(t *testing.T) {
	boom := errors.New("decoder busy")
	fake := newFakeNativePlayerSurface("fake")
	fake.snapshot.PiPSupported = true
	fake.pipErr = boom

	fallbacks := 0
	outcome, err := triggerPlayerPiP(fake, func() { fallbacks++ })
	if !errors.Is(err, boom) {
		t.Fatalf("triggerPlayerPiP() err = %v, want %v", err, boom)
	}
	if outcome != pipOutcomeFailed {
		t.Fatalf("triggerPlayerPiP() = %v, want %v", outcome, pipOutcomeFailed)
	}
	if fake.pipToggles != 1 {
		t.Fatalf("TogglePiP calls = %d, want 1", fake.pipToggles)
	}
	if fallbacks != 0 {
		t.Fatalf("mini-mode fallback called %d times, want 0", fallbacks)
	}
}

func TestPlayerPiPNilFallbackIsSafe(t *testing.T) {
	// No surface and no fallback: report failure instead of panicking.
	outcome, err := triggerPlayerPiP(nil, nil)
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("triggerPlayerPiP(nil, nil) err = %v, want errors.ErrUnsupported", err)
	}
	if outcome != pipOutcomeFailed {
		t.Fatalf("triggerPlayerPiP(nil, nil) = %v, want %v", outcome, pipOutcomeFailed)
	}

	// Unsupported native PiP and no fallback: the surface's error is still
	// reported so the caller can explain it.
	fake := newFakeNativePlayerSurface("fake")
	fake.snapshot.PiPSupported = true
	fake.pipErr = errors.ErrUnsupported
	outcome, err = triggerPlayerPiP(fake, nil)
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("triggerPlayerPiP(unsupported, nil) err = %v, want errors.ErrUnsupported", err)
	}
	if outcome != pipOutcomeFailed {
		t.Fatalf("triggerPlayerPiP(unsupported, nil) = %v, want %v", outcome, pipOutcomeFailed)
	}
}

func TestPlayerAirPlayPickerPath(t *testing.T) {
	fake := newFakeNativePlayerSurface("fake")
	win := &mygo.Window{}
	anchor := ui.Rect{X: 1242, Y: 8, W: 30, H: 28}

	fallbacks := 0
	used := triggerPlayerAirPlayOrDLNA(fake, win, anchor, func() { fallbacks++ })
	if !used {
		t.Fatal("triggerPlayerAirPlayOrDLNA() = false, want true when the picker shows")
	}
	if fallbacks != 0 {
		t.Fatalf("DLNA fallback called %d times, want 0", fallbacks)
	}
	if fake.airplayCall != 1 {
		t.Fatalf("ShowAirPlay calls = %d, want 1", fake.airplayCall)
	}
	if fake.airplayWin != win {
		t.Fatalf("ShowAirPlay win = %p, want %p", fake.airplayWin, win)
	}
	if fake.airplayRect != anchor {
		t.Fatalf("ShowAirPlay rect = %#v, want %#v", fake.airplayRect, anchor)
	}
}

func TestPlayerAirPlayDLNAFallback(t *testing.T) {
	win := &mygo.Window{}
	anchor := ui.Rect{X: 10, Y: 8, W: 30, H: 28}

	cases := []struct {
		name string
		surf nativePlayerSurface
		win  *mygo.Window
	}{
		{name: "no-surface", surf: nil, win: win},
		{name: "no-window", surf: newFakeNativePlayerSurface("fake"), win: nil},
		{name: "no-airplay-support", surf: noAirPlaySurface{newFakeNativePlayerSurface("fake")}, win: win},
		{name: "picker-refused", surf: refusingAirPlaySurface{newFakeNativePlayerSurface("fake")}, win: win},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fallbacks := 0
			used := triggerPlayerAirPlayOrDLNA(tc.surf, tc.win, anchor, func() { fallbacks++ })
			if used {
				t.Fatal("triggerPlayerAirPlayOrDLNA() = true, want false")
			}
			if fallbacks != 1 {
				t.Fatalf("DLNA fallback called %d times, want 1", fallbacks)
			}
		})
	}

	// A nil DLNA callback must not panic; the caller simply gets false.
	if used := triggerPlayerAirPlayOrDLNA(nil, win, anchor, nil); used {
		t.Fatal("triggerPlayerAirPlayOrDLNA() = true with nil fallback, want false")
	}
}

func TestAirPlayAnchorRect(t *testing.T) {
	cases := []struct {
		name string
		winW float32
		winH float32
		btn  ui.Rect
		want ui.Rect
	}{
		{
			name: "zero-button-anchors-top-right",
			winW: 1280, winH: 800,
			btn:  ui.Rect{},
			want: ui.Rect{X: 1280 - airPlayAnchorMinW - airPlayAnchorInset, Y: airPlayAnchorInset, W: airPlayAnchorMinW, H: airPlayAnchorMinH},
		},
		{
			name: "zero-button-small-window",
			winW: 320, winH: 200,
			btn:  ui.Rect{},
			want: ui.Rect{X: 320 - airPlayAnchorMinW - airPlayAnchorInset, Y: airPlayAnchorInset, W: airPlayAnchorMinW, H: airPlayAnchorMinH},
		},
		{
			name: "measured-button-passes-through",
			winW: 1280, winH: 800,
			btn:  ui.Rect{X: 100, Y: 20, W: 30, H: 28},
			want: ui.Rect{X: 100, Y: 20, W: 30, H: 28},
		},
		{
			name: "button-clamped-inside-bottom-right",
			winW: 1280, winH: 800,
			btn:  ui.Rect{X: 1270, Y: 790, W: 30, H: 28},
			want: ui.Rect{X: 1250, Y: 772, W: 30, H: 28},
		},
		{
			name: "negative-origin-clamped",
			winW: 1280, winH: 800,
			btn:  ui.Rect{X: -12, Y: -5, W: 30, H: 28},
			want: ui.Rect{X: 0, Y: 0, W: 30, H: 28},
		},
		{
			name: "point-button-gets-default-size",
			winW: 1280, winH: 800,
			btn:  ui.Rect{X: 200, Y: 12},
			want: ui.Rect{X: 200, Y: 12, W: airPlayAnchorMinW, H: airPlayAnchorMinH},
		},
		{
			name: "oversized-button-gets-default-size",
			winW: 1280, winH: 800,
			btn:  ui.Rect{X: 10, Y: 10, W: 5000, H: 5000},
			want: ui.Rect{X: 10, Y: 10, W: airPlayAnchorMinW, H: airPlayAnchorMinH},
		},
		{
			name: "small-button-kept",
			winW: 1280, winH: 800,
			btn:  ui.Rect{X: 20, Y: 20, W: 10, H: 10},
			want: ui.Rect{X: 20, Y: 20, W: 10, H: 10},
		},
		{
			name: "window-smaller-than-default-button",
			winW: 20, winH: 16,
			btn:  ui.Rect{},
			want: ui.Rect{X: 0, Y: 0, W: 20, H: 16},
		},
		{
			name: "zero-width-window",
			winW: 0, winH: 800,
			btn:  ui.Rect{X: 10, Y: 10, W: 30, H: 28},
			want: ui.Rect{},
		},
		{
			name: "negative-window",
			winW: -100, winH: -50,
			btn:  ui.Rect{X: 10, Y: 10, W: 30, H: 28},
			want: ui.Rect{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := airPlayAnchorRect(tc.winW, tc.winH, tc.btn)
			if got != tc.want {
				t.Fatalf("airPlayAnchorRect(%v, %v, %#v) = %#v, want %#v",
					tc.winW, tc.winH, tc.btn, got, tc.want)
			}
		})
	}
}

func TestAirPlayAnchorRectAlwaysInsideWindow(t *testing.T) {
	rects := []ui.Rect{
		{},
		{X: -1000, Y: -1000, W: -5, H: -5},
		{X: 0, Y: 0, W: 0.5, H: 0.5},
		{X: 5, Y: 6, W: 30, H: 28},
		{X: 1279, Y: 799, W: 30, H: 28},
		{X: 640, Y: 400, W: 1e6, H: 1e6},
		{X: 1920, Y: 1080, W: 30, H: 28},
	}
	windows := [][2]float32{{1280, 800}, {320, 200}, {1, 1}, {1920, 1080}}
	for _, win := range windows {
		for _, btn := range rects {
			got := airPlayAnchorRect(win[0], win[1], btn)
			if got.W <= 0 || got.H <= 0 {
				t.Fatalf("airPlayAnchorRect(%v, %v, %#v) = %#v, want a non-empty anchor",
					win[0], win[1], btn, got)
			}
			if got.X < 0 || got.Y < 0 || got.X+got.W > win[0] || got.Y+got.H > win[1] {
				t.Fatalf("airPlayAnchorRect(%v, %v, %#v) = %#v is outside the window",
					win[0], win[1], btn, got)
			}
		}
	}
}
