package main

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

func splitZoomVODChannel(name string, n int) model.Channel {
	ch := splitNativeTestChannel(name, n)
	ch[model.KeyMediaMode] = "vod"
	return ch
}

// TestSplitZoomEOFDeferredAudioHandoffOnExitAndUnpause verifies that when the
// zoomed active tile reaches EOF while sibling tile(s) are zoomPaused, audio
// focus transfers to an eligible resumed sibling once background tiles resume
// (either on exitSplitZoom or turning off pauseOthersOnZoom), and that manual
// user selection, tile restart, or split close clears the deferred handoff.
func TestSplitZoomEOFDeferredAudioHandoffOnExitAndUnpause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release func(a *app, s *splitWindowState)
	}{
		{
			name:    "exit zoom hands audio to resumed sibling",
			release: func(a *app, s *splitWindowState) { a.exitSplitZoom(s) },
		},
		{
			name:    "disabling background pause hands audio to resumed sibling",
			release: func(a *app, s *splitWindowState) { a.toggleSplitPauseOthersOnZoom(s) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := splitNativeTestApp(t)
			var fakes []*fakeNativePlayerSurface
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
				f := newFakeNativePlayerSurface("test-native")
				fakes = append(fakes, f)
				return f, nil
			})

			cfg := a.activeConfig()
			a.assignSplitSlotChannel(0, cfg.ID, splitZoomVODChannel("点播一号", 1))
			a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("直播二号", 2))
			if len(fakes) != 2 {
				t.Fatalf("native surfaces created = %d, want 2", len(fakes))
			}
			fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
			fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 12})

			s := a.splitState()
			s.pauseOthersOnZoom = true
			if !a.enterSplitZoom(s, 0) {
				t.Fatal("enterSplitZoom(0) failed")
			}
			if !s.slots[1].zoomPaused || !fakes[1].paused {
				t.Fatalf("sibling not zoomPaused on enter: zoomPaused=%t paused=%t", s.slots[1].zoomPaused, fakes[1].paused)
			}
			// Real native engines publish a "paused" snapshot after Pause().
			fakes[1].emit(player.BackendSnapshot{State: "paused", PositionSec: 12})

			// Zoomed active tile reaches finite EOF while sibling is zoomPaused.
			fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
			if s.activeSlot != 0 {
				t.Fatalf("activeSlot while still zoomed = %d, want 0", s.activeSlot)
			}
			if !s.deferredAudioHandoff || s.deferredAudioHandoffIdx != 0 {
				t.Fatalf("deferred handoff = (%t, %d), want (true, 0)", s.deferredAudioHandoff, s.deferredAudioHandoffIdx)
			}
			if !splitNativeFakeMuted(fakes[1]) {
				t.Fatal("paused background sibling must stay muted until resumed")
			}

			tc.release(a, s)

			if s.slots[1].zoomPaused || !fakes[1].playing {
				t.Fatalf("sibling did not resume: zoomPaused=%t playing=%t", s.slots[1].zoomPaused, fakes[1].playing)
			}
			if s.activeSlot != 1 {
				t.Fatalf("activeSlot after resume = %d, want 1", s.activeSlot)
			}
			if s.deferredAudioHandoff {
				t.Fatal("deferredAudioHandoff should be cleared after handoff")
			}
			if splitNativeFakeMuted(fakes[1]) {
				t.Fatal("resumed sibling remained muted after deferred audio handoff")
			}
			if !splitNativeFakeMuted(fakes[0]) {
				t.Fatal("finished tile did not release audio")
			}
		})
	}

	t.Run("manual audio selection clears deferred handoff", func(t *testing.T) {
		a := splitNativeTestApp(t)
		var fakes []*fakeNativePlayerSurface
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
			f := newFakeNativePlayerSurface("test-native")
			fakes = append(fakes, f)
			return f, nil
		})

		cfg := a.activeConfig()
		a.assignSplitSlotChannel(0, cfg.ID, splitZoomVODChannel("点播一号", 1))
		a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("直播二号", 2))
		fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
		fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 12})

		s := a.splitState()
		s.pauseOthersOnZoom = true
		a.enterSplitZoom(s, 0)
		fakes[1].emit(player.BackendSnapshot{State: "paused", PositionSec: 12})
		fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
		if !s.deferredAudioHandoff {
			t.Fatal("expected deferredAudioHandoff to be recorded on EOF")
		}

		// Explicit manual audio selection clears the deferred handoff.
		a.focusSplitSlot(0)
		if s.deferredAudioHandoff {
			t.Fatal("manual focusSplitSlot did not clear deferredAudioHandoff")
		}

		a.exitSplitZoom(s)
		if !fakes[1].playing {
			t.Fatal("sibling did not resume on exitSplitZoom")
		}
		if s.activeSlot != 0 {
			t.Fatalf("activeSlot = %d, want 0 (manual audio choice must survive zoom exit)", s.activeSlot)
		}
	})

	t.Run("restarting finished tile clears deferred handoff", func(t *testing.T) {
		a := splitNativeTestApp(t)
		var fakes []*fakeNativePlayerSurface
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
			f := newFakeNativePlayerSurface("test-native")
			fakes = append(fakes, f)
			return f, nil
		})

		cfg := a.activeConfig()
		a.assignSplitSlotChannel(0, cfg.ID, splitZoomVODChannel("点播一号", 1))
		a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("直播二号", 2))
		fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
		fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 12})

		s := a.splitState()
		s.pauseOthersOnZoom = true
		a.enterSplitZoom(s, 0)
		fakes[1].emit(player.BackendSnapshot{State: "paused", PositionSec: 12})
		fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
		if !s.deferredAudioHandoff {
			t.Fatal("expected deferredAudioHandoff to be recorded on EOF")
		}

		// Restarting tile 0 clears the deferred handoff and resumes playback on tile 0.
		a.startSlotPlayback(0)
		if s.deferredAudioHandoff {
			t.Fatal("startSlotPlayback(0) did not clear deferredAudioHandoff")
		}
		fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 1, DurationSec: 120})

		a.exitSplitZoom(s)
		if s.activeSlot != 0 || splitNativeFakeMuted(fakes[0]) || !splitNativeFakeMuted(fakes[1]) {
			t.Fatalf("restarted tile 0 lost audio after exitSplitZoom: activeSlot=%d f0Muted=%t f1Muted=%t",
				s.activeSlot, splitNativeFakeMuted(fakes[0]), splitNativeFakeMuted(fakes[1]))
		}
	})

	t.Run("global mute plus zoom keeps handoff until both clear", func(t *testing.T) {
		a := splitNativeTestApp(t)
		var fakes []*fakeNativePlayerSurface
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
			f := newFakeNativePlayerSurface("test-native")
			fakes = append(fakes, f)
			return f, nil
		})

		cfg := a.activeConfig()
		a.assignSplitSlotChannel(0, cfg.ID, splitZoomVODChannel("点播一号", 1))
		a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("直播二号", 2))
		fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
		fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 12})

		s := a.splitState()
		s.pauseOthersOnZoom = true
		a.enterSplitZoom(s, 0)
		fakes[1].emit(player.BackendSnapshot{State: "paused", PositionSec: 12})
		a.toggleSplitGlobalMute()
		fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})

		// Exiting zoom while globally muted resumes tile 1 silently and keeps the handoff pending.
		a.exitSplitZoom(s)
		if !fakes[1].playing || !s.globalMuted || s.activeSlot != 0 || !s.deferredAudioHandoff {
			t.Fatalf("after muted exitSplitZoom: playing=%t muted=%t active=%d deferred=%t",
				fakes[1].playing, s.globalMuted, s.activeSlot, s.deferredAudioHandoff)
		}

		// Unmuting now transfers audio focus to the resumed sibling.
		a.toggleSplitGlobalMute()
		if s.activeSlot != 1 || s.deferredAudioHandoff || splitNativeFakeMuted(fakes[1]) {
			t.Fatalf("after unmute: active=%d deferred=%t f1Muted=%t",
				s.activeSlot, s.deferredAudioHandoff, splitNativeFakeMuted(fakes[1]))
		}
	})

	t.Run("closing split runtime clears deferred handoff", func(t *testing.T) {
		a := splitNativeTestApp(t)
		s := a.splitState()
		s.deferredAudioHandoff = true
		s.deferredAudioHandoffIdx = 0
		a.closeSplitRuntime()
		if s.deferredAudioHandoff {
			t.Fatal("closeSplitRuntime did not clear deferredAudioHandoff")
		}
	})
}

// TestSplitLoadingTileStaysPausedBehindZoomBackgroundPause verifies that when a
// background tile finishes async relay startup (or deferred native proxy lookup)
// while a sibling is zoomed with pauseOthersOnZoom enabled, the tile attaches
// paused and muted with zoomPaused=true, and resumes cleanly when zoom exits or
// background pause is turned off.
func TestSplitLoadingTileStaysPausedBehindZoomBackgroundPause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release func(a *app, s *splitWindowState)
	}{
		{
			name:    "relay startup resumes on exit zoom",
			release: func(a *app, s *splitWindowState) { a.exitSplitZoom(s) },
		},
		{
			name:    "relay startup resumes when background pause turns off",
			release: func(a *app, s *splitWindowState) { a.toggleSplitPauseOthersOnZoom(s) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := splitNativeTestApp(t)
			s := a.splitState()
			s.layoutMode = splitLayoutGrid

			ch0 := splitNativeTestChannel("主缩放", 1)
			ch1 := splitNativeTestChannel("后台加载", 2)
			f0 := newFakeNativePlayerSurface("test-native")
			s.slots[0] = splitSlot{
				channel:    &ch0,
				title:      ch0.Name(),
				startID:    nextSplitStartID(),
				nativeSurf: f0,
				nativeSnap: player.BackendSnapshot{State: "playing"},
			}
			// Simulate tile 1 mid-way through async relay startup before zoom enters.
			loadingStartID := nextSplitStartID()
			s.slots[1] = splitSlot{
				channel: &ch1,
				title:   ch1.Name(),
				startID: loadingStartID,
				loading: true,
			}
			s.activeSlot = 0

			// Zoom tile 0 with background pause enabled BEFORE tile 1's relay callback arrives.
			s.pauseOthersOnZoom = true
			if !a.enterSplitZoom(s, 0) {
				t.Fatal("enterSplitZoom(0) failed")
			}

			a.testOpenVideoURL = func(string) (*ui.VideoPlayer, error) {
				return ui.NewVideoPlayer(&round58SplitDecoder{})
			}

			// Deliver the held relay startup callback for tile 1.
			a.finishSplitStartup(loadingStartID, s.windowGen, &player.Session{LocalURL: "http://127.0.0.1/relay.ts"}, nil)

			slot1 := &s.slots[1]
			if slot1.vp == nil {
				t.Fatal("finishSplitStartup did not attach VideoPlayer to tile 1")
			}
			if slot1.loading {
				t.Fatal("tile 1 stayed loading after finishSplitStartup")
			}
			if slot1.vp.Playing() {
				t.Fatal("background tile started playing while behind a paused zoom")
			}
			if !slot1.zoomPaused {
				t.Fatal("background tile was not marked zoomPaused on attach")
			}
			if !slot1.vp.Muted() || s.activeSlot != 0 {
				t.Fatalf("background tile audio state wrong: muted=%t activeSlot=%d", slot1.vp.Muted(), s.activeSlot)
			}

			// Stale generation callback must still be rejected without disturbing tile 1.
			stoppedStale := false
			prevStop := splitStopSessionFn
			splitStopSessionFn = func(sess *player.Session) {
				if sess != nil && sess.LocalURL == "http://127.0.0.1/stale.ts" {
					stoppedStale = true
				}
			}
			t.Cleanup(func() { splitStopSessionFn = prevStop })
			a.finishSplitStartup(loadingStartID, s.windowGen+99, &player.Session{LocalURL: "http://127.0.0.1/stale.ts"}, nil)
			if !stoppedStale {
				t.Fatal("stale windowGen callback did not stop its orphaned session")
			}

			// Exit zoom or disable background pause -> tile 1 resumes cleanly.
			tc.release(a, s)

			if slot1.zoomPaused {
				t.Fatal("tile 1 stayed zoomPaused after release")
			}
			if !slot1.vp.Playing() {
				t.Fatal("tile 1 did not resume playing after release")
			}
		})
	}

	t.Run("deferred native proxy lookup stays paused behind zoom until release", func(t *testing.T) {
		a := splitNativeTestApp(t)
		s := a.splitState()
		s.layoutMode = splitLayoutGrid

		ch0 := splitNativeTestChannel("主缩放", 1)
		ch1 := splitNativeTestChannel("延迟代理原生", 2)
		f0 := newFakeNativePlayerSurface("test-native")
		f1 := newFakeNativePlayerSurface("test-native")

		s.slots[0] = splitSlot{
			channel:    &ch0,
			title:      ch0.Name(),
			startID:    nextSplitStartID(),
			nativeSurf: f0,
			nativeSnap: player.BackendSnapshot{State: "playing"},
		}
		loadingStartID := nextSplitStartID()
		s.slots[1] = splitSlot{
			channel:           &ch1,
			title:             ch1.Name(),
			startID:           loadingStartID,
			loading:           true,
			nativeSurf:        f1,
			claimAudioOnStart: true,
			claimAudioRev:     s.audioRev,
		}
		s.activeSlot = 0
		s.pauseOthersOnZoom = true
		if !a.enterSplitZoom(s, 0) {
			t.Fatal("enterSplitZoom(0) failed")
		}

		// Deliver the deferred Darwin proxy lookup continuation while tile 0 is zoomed.
		a.finishSplitDarwinProxyLookup(loadingStartID, s.windowGen, ch1.URL(), player.StreamOptions{URL: ch1.URL()}, "test-native", "mpv", false)

		slot1 := &s.slots[1]
		if slot1.loading {
			t.Fatal("native tile 1 stayed loading after finishSplitDarwinProxyLookup")
		}
		if req := splitNativeFakeOpen(f1); req.AutoPlay {
			t.Fatal("background native tile opened with AutoPlay=true behind paused zoom")
		}
		if !f1.paused || !slot1.zoomPaused {
			t.Fatalf("background native tile not paused on open: paused=%t zoomPaused=%t", f1.paused, slot1.zoomPaused)
		}
		if !splitNativeFakeMuted(f1) || s.activeSlot != 0 {
			t.Fatalf("background native tile stole audio: muted=%t activeSlot=%d", splitNativeFakeMuted(f1), s.activeSlot)
		}

		a.exitSplitZoom(s)
		if slot1.zoomPaused || !f1.playing {
			t.Fatalf("background native tile did not resume on exitSplitZoom: zoomPaused=%t playing=%t", slot1.zoomPaused, f1.playing)
		}
	})
}
