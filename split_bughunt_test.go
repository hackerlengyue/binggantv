package main

import (
	"context"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

// TestSplitPresetMutationsRepublishToPopoverSignal covers P1-10: overwriting,
// renaming or save-current overwriting a preset must copy the preset slice
// before mutating it, so the presets signal sees a changed value and the
// mounted popover rows update instead of comparing an aliased value against
// itself.
func TestSplitPresetMutationsRepublishToPopoverSignal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, a *app, s *splitWindowState, id string)
		want   string
	}{
		{
			name: "rename",
			mutate: func(t *testing.T, a *app, s *splitWindowState, id string) {
				t.Helper()
				if err := a.renameSplitPreset(s, id, "改后的名字"); err != nil {
					t.Fatalf("renameSplitPreset: %v", err)
				}
			},
			want: "改后的名字",
		},
		{
			name: "overwrite",
			mutate: func(t *testing.T, a *app, s *splitWindowState, id string) {
				t.Helper()
				s.layoutMode = splitLayout3x2
				if _, err := a.overwriteSplitPreset(s, id); err != nil {
					t.Fatalf("overwriteSplitPreset: %v", err)
				}
			},
			want: "6分屏 · 1/6",
		},
		{
			name: "save current over existing name",
			mutate: func(t *testing.T, a *app, s *splitWindowState, _ string) {
				t.Helper()
				s.layoutMode = splitLayout3x2
				if _, _, err := a.saveSplitPresetCurrent(s, "原名"); err != nil {
					t.Fatalf("saveSplitPresetCurrent: %v", err)
				}
			},
			want: "6分屏 · 1/6",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, cfg, ch, _ := splitPresetTestApp(t)
			s := a.splitState()
			s.layoutMode = splitLayoutGrid
			s.slots[0] = splitPresetTestSlot(ch, cfg.ID, ch.Name(), false)
			if _, _, err := a.saveSplitPresetCurrent(s, "原名"); err != nil {
				t.Fatalf("seed preset: %v", err)
			}
			id := s.presets[0].ID
			s.presetsLoaded = true
			s.presetsEpoch = a.storeEpoch.Load()
			s.presetMenuOpen = true

			view := newUITester(t, a.splitWindowView, 900, 600)
			view.Frame()
			if !view.HasText("原名") || !view.HasText("4分屏 · 1/4") {
				t.Fatalf("popover did not render the seeded preset: %q", view.Texts())
			}

			tc.mutate(t, a, s, id)
			view.Frame()
			if !view.HasText(tc.want) {
				t.Fatalf("popover did not republish after %q: want %q in %q", tc.name, tc.want, view.Texts())
			}
			if tc.name == "rename" && view.HasText("原名") {
				t.Fatalf("popover kept the stale preset name after rename: %q", view.Texts())
			}
		})
	}
}

// TestSplitOpenChannelInSplitExitsZoomForBackgroundTarget covers P1-12:
// "在分屏中打开" while another tile fills the zoom surface must leave zoom
// before assigning a background slot, or the new channel starts invisible and
// without audio focus. Opening into the already-zoomed tile keeps zoom.
func TestSplitOpenChannelInSplitExitsZoomForBackgroundTarget(t *testing.T) {
	t.Run("background target leaves zoom", func(t *testing.T) {
		a, cfg, ch, favCh := splitPresetTestApp(t)
		prev := splitSlotPlaybackFn
		splitSlotPlaybackFn = func(*app, int, model.Channel) {}
		t.Cleanup(func() { splitSlotPlaybackFn = prev })
		s := a.splitState()
		s.layoutMode = splitLayoutGrid
		s.slots[0] = splitPresetTestSlot(ch, cfg.ID, ch.Name(), false)
		s.activeSlot = 0
		s.zoomedSlot = 0

		a.openChannelInSplitAtRoute(favCh, "", 0)

		if s.zoomedSlot != -1 {
			t.Fatalf("opening into a background slot kept zoom on %d, hiding the new channel", s.zoomedSlot)
		}
		if s.slots[1].channel == nil || s.slots[1].channel.Key() != favCh.Key() {
			t.Fatalf("new channel did not land in the first empty slot: %+v", s.slots[1].channel)
		}
		if s.activeSlot != 1 {
			t.Fatalf("audio focus = slot %d, want the newly opened slot 1", s.activeSlot)
		}
	})

	t.Run("zoomed target keeps zoom", func(t *testing.T) {
		a, cfg, ch, favCh := splitPresetTestApp(t)
		prev := splitSlotPlaybackFn
		splitSlotPlaybackFn = func(*app, int, model.Channel) {}
		t.Cleanup(func() { splitSlotPlaybackFn = prev })
		s := a.splitState()
		s.layoutMode = splitLayoutGrid
		s.slots[0] = splitPresetTestSlot(ch, cfg.ID, ch.Name(), false)
		for i := 1; i < splitLayoutSlotCount(splitLayoutGrid); i++ {
			s.slots[i] = splitPresetTestSlot(favCh, "", favCh.Name(), false)
		}
		s.activeSlot = 0
		s.zoomedSlot = 0

		a.openChannelInSplitAtRoute(favCh, "", 0)

		if s.zoomedSlot != 0 {
			t.Fatalf("replacing the zoomed tile itself must keep zoom, got %d", s.zoomedSlot)
		}
		if s.slots[0].channel == nil || s.slots[0].channel.Key() != favCh.Key() {
			t.Fatalf("new channel did not replace the zoomed slot: %+v", s.slots[0].channel)
		}
	})
}

// TestSplitSuspendReleasesPreOpenProbe covers P1-13a: sleep during the
// pre-open HLS probe cancels the startup token, so the probe's completion is
// ignored. Without releasing its relay session, loading flag and probe state
// the tile leaks a session and stares at a spinner forever.
func TestSplitSuspendReleasesPreOpenProbe(t *testing.T) {
	t.Run("pre-open probe", func(t *testing.T) {
		a := splitNativeTestApp(t)
		s := a.splitState()
		ch := splitNativeTestChannel("探测中", 3)
		ctx, cancel := context.WithCancel(context.Background())
		surf := newFakeNativePlayerSurface("test-native")
		sess := &player.Session{LocalURL: "http://127.0.0.1/probe.ts"}
		slot := &s.slots[0]
		slot.channel = &ch
		slot.nativeSurf = surf
		slot.relaySess = sess
		slot.nativeHLS = nativeHLSChecking
		slot.loading = true
		slot.cancel = cancel
		slot.startID = nextSplitStartID()

		var stopped int
		prevStop := splitStopSessionFn
		splitStopSessionFn = func(got *player.Session) {
			if got == sess {
				stopped++
			}
		}
		t.Cleanup(func() { splitStopSessionFn = prevStop })

		if !a.pauseSplitSlotsForSuspend() {
			t.Fatal("suspend did not park the probing tile")
		}
		if ctx.Err() == nil {
			t.Fatal("suspend did not cancel the in-flight probe")
		}
		if stopped != 1 || slot.relaySess != nil {
			t.Fatalf("probe session stopped %d times, relaySess=%p; want one stop and nil", stopped, slot.relaySess)
		}
		if slot.loading {
			t.Fatal("suspend left the probing tile loading forever")
		}
		if slot.nativeHLS != nativeHLSUnknown {
			t.Fatalf("suspend kept nativeHLS=%v, want unknown", slot.nativeHLS)
		}
		if !slot.powerPaused || slot.startID != 0 {
			t.Fatalf("parked tile state = powerPaused:%t startID:%d", slot.powerPaused, slot.startID)
		}
	})

	t.Run("relay startup without a session", func(t *testing.T) {
		a := splitNativeTestApp(t)
		s := a.splitState()
		ch := splitNativeTestChannel("中继中", 4)
		ctx, cancel := context.WithCancel(context.Background())
		slot := &s.slots[0]
		slot.channel = &ch
		slot.loading = true
		slot.cancel = cancel
		slot.startID = nextSplitStartID()

		if !a.pauseSplitSlotsForSuspend() {
			t.Fatal("suspend did not park the connecting tile")
		}
		if ctx.Err() == nil {
			t.Fatal("suspend did not cancel the relay startup")
		}
		if slot.loading || slot.relaySess != nil || slot.nativeHLS != nativeHLSUnknown {
			t.Fatalf("relay startup state after suspend = loading:%t relaySess:%p nativeHLS:%v",
				slot.loading, slot.relaySess, slot.nativeHLS)
		}
		if !slot.powerPaused || slot.startID != 0 {
			t.Fatalf("parked tile state = powerPaused:%t startID:%d", slot.powerPaused, slot.startID)
		}
	})
}

// TestSplitReconcileResumesPowerPausedFailoverZoom covers P1-13: after wake the
// zoomed tile's reconnect can fail while the sibling suspend parked is still
// powerPaused with its loading flag cleared (and its startup retired). Failover
// must move audio focus and zoom onto that sibling and resume it, or the window
// stays silent on a dead tile behind a frozen backup.
func TestSplitReconcileResumesPowerPausedFailoverZoom(t *testing.T) {
	a := splitNativeTestApp(t)
	prev := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(*app, int, model.Channel) {}
	t.Cleanup(func() { splitSlotPlaybackFn = prev })

	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	s.pauseOthersOnZoom = true
	failedCh := splitNativeTestChannel("重连失败", 5)
	wakeCh := splitNativeTestChannel("待唤醒", 6)
	// The post-suspend shape: suspend canceled the probing backup's startup and
	// cleared its loading flag, leaving powerPaused with startID 0, and the
	// visible tile's wake reconnect then failed with an error message.
	s.slots[0] = splitSlot{channel: &failedCh, startID: nextSplitStartID(), errMsg: "播放失败"}
	s.slots[1] = splitSlot{channel: &wakeCh, powerPaused: true}
	s.activeSlot = 0
	s.zoomedSlot = 0

	a.reconcileSplitAudioOwner(s)

	if s.activeSlot != 1 || s.zoomedSlot != 1 {
		t.Fatalf("failover focus = slot %d / zoom %d, want slot 1 / zoom 1", s.activeSlot, s.zoomedSlot)
	}
	if s.slots[1].powerPaused {
		t.Fatal("failover zoomed onto a powerPaused tile that never reconnects")
	}
	if s.slots[1].startID == 0 {
		t.Fatal("failover did not restart the parked tile's playback")
	}
}

// platformNativeViewSplitSurface is a fake engine that embeds through MyGo's
// ui.NativeView while reporting a non-appleplayer BackendKind.
type platformNativeViewSplitSurface struct {
	*fakeNativePlayerSurface
}

func (s *platformNativeViewSplitSurface) isPlatformNativeView() bool { return s != nil }

// TestSplitNativeViewTeardownIsSynchronous covers P1-16: any surface embedded
// through a platform native view must be stopped and closed synchronously on
// the UI thread before MyGo's engine.close() clears e.nodes, regardless of the
// engine kind it reports. Blocking engines without a platform view still go to
// the tracked background teardown.
func TestSplitNativeViewTeardownIsSynchronous(t *testing.T) {
	a := splitNativeTestApp(t)
	a.dispatchFn = func(fn func()) { fn() }
	t.Cleanup(func() { a.dispatchFn = nil })

	var queued []func()
	prevAsync := splitTeardownSurfacesAsync
	splitTeardownSurfacesAsync = func(fn func()) { queued = append(queued, fn) }
	t.Cleanup(func() {
		splitTeardownSurfacesAsync = prevAsync
		for _, fn := range queued {
			fn()
		}
		queued = nil
	})

	checkReleased := func(name string, surf *fakeNativePlayerSurface) {
		t.Helper()
		closed, stopped := splitNativeFakeClosed(surf)
		if !closed || !stopped {
			t.Fatalf("%s was neither stopped nor closed synchronously (closed=%t stopped=%t)", name, closed, stopped)
		}
	}

	platformView := &platformNativeViewSplitSurface{
		fakeNativePlayerSurface: newFakeNativePlayerSurface("test-native"),
	}
	a.teardownSplitNativeSurfaces([]nativePlayerSurface{platformView})
	if len(queued) != 0 {
		t.Fatalf("platform native-view surface was deferred to the async teardown (%d queued)", len(queued))
	}
	checkReleased("platform native-view surface", platformView.fakeNativePlayerSurface)

	appleplayer := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.teardownSplitNativeSurfaces([]nativePlayerSurface{appleplayer})
	if len(queued) != 0 {
		t.Fatalf("appleplayer surface was deferred to the async teardown (%d queued)", len(queued))
	}
	checkReleased("appleplayer surface", appleplayer)

	blocking := newFakeNativePlayerSurface("test-native")
	a.teardownSplitNativeSurfaces([]nativePlayerSurface{blocking})
	if len(queued) != 1 {
		t.Fatalf("plain blocking engine queued %d teardowns, want 1", len(queued))
	}
	if closed, stopped := splitNativeFakeClosed(blocking); closed || stopped {
		t.Fatal("plain blocking engine was torn down on the UI thread")
	}
	for _, fn := range queued {
		fn()
	}
	queued = nil
	checkReleased("queued blocking engine", blocking)
}

// TestSplitFollowsLiveSystemLocale covers P1-14: while the language setting is
// "跟随系统", an OS locale change must relabel the mounted Split Window, its
// Presets popover and Zoom controls without remounting, because their bindings
// read the resolved language signal rather than the unchanged setting.
func TestSplitFollowsLiveSystemLocale(t *testing.T) {
	a := splitNativeTestApp(t)
	a.settings.language = i18n.FollowSystem
	prevLocale := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prevLocale) })
	i18n.SetRuntimeSystemLocale("en-US")

	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	ch := splitNativeTestChannel("Locale", 9)
	s.slots[0] = splitSlot{channel: &ch, title: ch.Name()}
	s.presets = []splitPreset{{
		ID: "locale-preset", Name: "Locale preset", LayoutMode: splitLayoutGrid,
		Slots: []splitPresetSlotRef{{Slot: 0, ChannelKey: ch.Key(), DisplayName: ch.Name()}},
	}}
	s.presetsLoaded = true
	s.presetsEpoch = a.storeEpoch.Load()
	s.presetMenuOpen = true

	view := newUITester(t, a.splitWindowView, 900, 600)
	view.Frame()
	if !view.HasText("Split presets (1/24)") {
		t.Fatalf("initial follow-system locale did not use English: %q", view.Texts())
	}

	i18n.SetRuntimeSystemLocale("de-DE")
	a.publishUI(changeAppearance)
	view.Frame()
	if !view.HasText("Split-Voreinstellungen (1/24)") {
		t.Fatalf("live OS locale change did not relabel the presets popover: %q", view.Texts())
	}
}

// splitAccessTextFieldValue returns the value of the text field labeled label
// in the tester's accessibility tree.
func splitAccessTextFieldValue(tt *ui.Tester, label string) (string, bool) {
	for _, n := range tt.Access().Nodes {
		if n.Role == ui.RoleTextField && n.Label == label {
			return n.Value, true
		}
	}
	return "", false
}

// TestSplitSavePresetModalFollowsLiveSystemLocale covers P1-14: with the
// language following the system, an OS locale switch while the Save Preset
// dialog is open must relabel both the dialog title and the field label (and
// the name assistive technology reads for the input) without a reopen, while
// the text the user already typed stays in the input.
func TestSplitSavePresetModalFollowsLiveSystemLocale(t *testing.T) {
	a := splitNativeTestApp(t)
	a.settings.language = i18n.FollowSystem
	prevLocale := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prevLocale) })
	i18n.SetRuntimeSystemLocale("en-US")

	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	ch := splitNativeTestChannel("Locale saved", 10)
	s.slots[0] = splitPresetTestSlot(ch, "", ch.Name(), false)

	view := newUITester(t, a.splitWindowView, 900, 600)
	view.Frame()

	a.openSplitPresetSaveModal(s)
	view.Frame()
	if !view.HasText("Save preset") || !view.HasText("Preset name") {
		t.Fatalf("initial follow-system locale did not label the save dialog in English: %q", view.Texts())
	}

	view.Type("Mein Sender")
	if got := s.presetModalName; got != "Mein Sender" {
		t.Fatalf("typed preset name = %q, want %q", got, "Mein Sender")
	}

	i18n.SetRuntimeSystemLocale("de-DE")
	a.publishUI(changeAppearance)
	view.Frame()
	if !view.HasText("Voreinstellung speichern") || !view.HasText("Name der Voreinstellung") {
		t.Fatalf("live OS locale change did not relabel the save dialog: %q", view.Texts())
	}
	if got, ok := splitAccessTextFieldValue(view, "Name der Voreinstellung"); !ok || got != "Mein Sender" {
		t.Fatalf("field after the live locale switch = %q (found=%t), want the typed text kept", got, ok)
	}
}
