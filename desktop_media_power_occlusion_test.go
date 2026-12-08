package main

import (
	"testing"
	"time"

	"github.com/egoist/mygo"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

// occlusionTestWindow stands in for the live player/split window. Tests decide
// its on-screen state through the windowOffScreen hook, so no MyGo or AppKit
// window is ever touched.
var occlusionTestWindow = &mygo.Window{}

// newOcclusionTestApp builds a started desktop media/power state whose live
// window query reports whatever the returned flag says, and whose platform
// occlusion notifications can be fired through the returned function.
func newOcclusionTestApp(t *testing.T, splitWin *mygo.Window) (a *app, system *systemOnlyTestPower, occluded *bool, fire func()) {
	t.Helper()
	a = &app{
		disableVideoOpen: true,
		settings:         uiSettings{language: "简体中文"},
		configs:          []*model.Config{{ID: "source", Title: "Test Playlist"}},
	}
	a.player.rateIdx = 2
	system = &systemOnlyTestPower{desktopMediaPowerTestSystem: desktopMediaPowerTestSystem{t: t}, allowDisplay: true}
	hooks := system.hooks()
	hooks.power = system
	occludedFlag := new(bool)
	occluded = occludedFlag
	hooks.windowOffScreen = func(*mygo.Window) bool { return *occludedFlag }
	var changed func()
	hooks.observeWindowOcclusion = func(fn func()) func() {
		changed = fn
		return func() { changed = nil }
	}
	fire = func() {
		if changed != nil {
			changed()
		}
	}
	stop := a.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() })
	t.Cleanup(stop)
	if splitWin != nil {
		registerWindowManager(a, &windowManager{app: a, splitWin: splitWin})
		t.Cleanup(func() { unregisterWindowManager(a) })
	} else {
		a.playerWinFn = func() *mygo.Window { return occlusionTestWindow }
	}
	return a, system, occluded, fire
}

// reevaluate drops the throttled hidden-state cache the way the platform
// occlusion notification does and re-evaluates the wake level.
func reevaluate(a *app) {
	if s := a.desktopMediaPower(); s != nil {
		s.hiddenCheckedAt, s.splitHiddenCheckedAt = time.Time{}, time.Time{}
	}
	a.syncDesktopDisplayAwake()
}

func TestDesktopMediaPowerOccludedPlayerWindow(t *testing.T) {
	a, system, occluded, _ := newOcclusionTestApp(t, nil)
	openDesktopMediaPowerTestChannel(a, true)
	a.syncDesktopDisplayAwake()
	if system.displayAwake != 1 || system.awake != 0 {
		t.Fatalf("visible playback should hold the display awake, display=%d system=%d", system.displayAwake, system.awake)
	}

	// Covered by another window: the display may sleep, playback keeps the
	// system awake.
	*occluded = true
	reevaluate(a)
	if system.displayAwake != 0 || system.awake != 1 {
		t.Fatalf("occluded playback should downgrade to a system-only assertion, display=%d system=%d", system.displayAwake, system.awake)
	}

	// Native PiP still presents video while the player window is covered, so
	// the display must stay awake.
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", PiPActive: true}
	reevaluate(a)
	if system.displayAwake != 1 || system.awake != 0 {
		t.Fatalf("covered player with PiP should hold the display awake, display=%d system=%d", system.displayAwake, system.awake)
	}

	// Uncovering restores the display assertion for regular playback.
	a.player.nativeActive, a.player.nativeSurf = false, nil
	a.player.nativeSnap = player.BackendSnapshot{}
	*occluded = false
	reevaluate(a)
	if system.displayAwake != 1 || system.awake != 0 {
		t.Fatalf("uncovered playback should hold the display awake, display=%d system=%d", system.displayAwake, system.awake)
	}
}

func TestDesktopMediaPowerOccludedSplitWindow(t *testing.T) {
	a, system, occluded, _ := newOcclusionTestApp(t, occlusionTestWindow)
	ch := model.Channel{model.KeyName: "Split", model.KeyURL: "https://example.test/split.m3u8"}
	split := a.splitState()
	split.slots[0] = splitSlot{
		channel:    &ch,
		nativeSurf: newFakeNativePlayerSurface(backendKindAppleplayer),
		nativeSnap: player.BackendSnapshot{State: "playing"},
	}
	t.Cleanup(func() { splitStates.Delete(a) })

	a.syncDesktopDisplayAwake()
	if system.displayAwake != 1 || system.awake != 0 {
		t.Fatalf("visible split playback should hold the display awake, display=%d system=%d", system.displayAwake, system.awake)
	}

	*occluded = true
	reevaluate(a)
	if system.displayAwake != 0 || system.awake != 1 {
		t.Fatalf("occluded split playback should downgrade to a system-only assertion, display=%d system=%d", system.displayAwake, system.awake)
	}
}

func TestDesktopMediaPowerOcclusionChangeReevaluatesImmediately(t *testing.T) {
	a, system, occluded, fire := newOcclusionTestApp(t, nil)
	openDesktopMediaPowerTestChannel(a, true)
	a.syncDesktopDisplayAwake()
	if system.displayAwake != 1 {
		t.Fatalf("visible playback should hold the display awake, display=%d", system.displayAwake)
	}

	// The platform notification itself must drop the one-second hidden-state
	// cache: no manual re-evaluation and no waiting before the wake level
	// changes.
	*occluded = true
	fire()
	if system.displayAwake != 0 || system.awake != 1 {
		t.Fatalf("occlusion notification did not release the display wake lock, display=%d system=%d", system.displayAwake, system.awake)
	}
	*occluded = false
	fire()
	if system.displayAwake != 1 || system.awake != 0 {
		t.Fatalf("un-occlusion notification did not restore the display wake lock, display=%d system=%d", system.displayAwake, system.awake)
	}

	// Shutdown removes the platform observer and releases the wake assertion;
	// a stale platform callback must not resurrect either.
	a.shutdownDesktopMediaAndPower()
	if a.desktopMediaPower() != nil {
		t.Fatal("shutdown left the desktop media state registered")
	}
	fire()
	if system.displayAwake != 0 || system.awake != 0 {
		t.Fatalf("stale occlusion callback changed wake state, display=%d system=%d", system.displayAwake, system.awake)
	}
}
