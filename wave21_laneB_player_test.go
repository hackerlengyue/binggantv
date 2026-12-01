package main

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

func newWave21LaneBPlayer(t *testing.T) *app {
	t.Helper()
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.settings.language = "简体中文"
	a.settings.homePodMode = false
	a.player.sessionActive = true
	a.player.channel = model.Channel{
		model.KeyName: "Wave 21",
		model.KeyURL:  "https://example.test/live",
	}
	return a
}

func attachWave21LaneBAVPlayer(a *app) {
	surface := newFakeNativePlayerSurface(player.EngineAVPlayer)
	surface.snapshot.ActiveEngine = player.EngineAVPlayer
	a.player.nativeSurf, a.player.nativeActive = surface, true
	a.player.nativeSnap = surface.snapshot
}

func TestWave21LaneBAudioOffsetResetRestartsAVPlayer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		overlay bool
	}{
		{name: "info drawer"},
		{name: "calibration overlay", overlay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newWave21LaneBPlayer(t)
			attachWave21LaneBAVPlayer(a)
			a.player.audioOffsetM = 100
			if tc.overlay {
				a.player.channel[model.KeyFusionVideo] = a.player.channel.URL()
				a.player.channel[model.KeyFusionAudio] = "https://example.test/audio"
				a.openFusionCalibration()
			} else {
				a.player.drawerOpen = true
			}
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 720)
			req := a.player.loadReqID
			if err := view.Click("归零"); err != nil {
				t.Fatal(err)
			}
			if a.player.audioOffsetM != 0 || a.player.loadReqID != req+1 {
				t.Fatalf("reset offset = %d, load request = %d, want 0 and %d", a.player.audioOffsetM, a.player.loadReqID, req+1)
			}
		})
	}
}

func TestWave21LaneBAVPlayerPreviewRestartsRelayWhenReturningToZero(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{name: "step back to zero"},
		{name: "cancel to saved zero", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newWave21LaneBPlayer(t)
			attachWave21LaneBAVPlayer(a)
			a.openFusionCalibration()
			now := time.Unix(100, 0)
			req := a.player.loadReqID
			a.fusionCalibrationStep(1, now, false)
			if a.player.audioOffsetM != fusionCalStepMs || a.player.loadReqID != req+1 || a.activeNativeSurface() != nil {
				t.Fatalf("preview offset = %d, load request = %d, native attached = %t", a.player.audioOffsetM, a.player.loadReqID, a.activeNativeSurface() != nil)
			}
			// Simulate the relay attaching after AVPlayer's headless restart.
			previewRelay := &player.Session{RelayMode: "ffmpeg-hls"}
			t.Cleanup(previewRelay.Stop)
			a.player.relaySess = previewRelay
			req = a.player.loadReqID
			if tc.cancel {
				a.cancelFusionCalibrationOverlay()
			} else {
				a.fusionCalibrationStep(-1, now, false)
			}
			if a.player.audioOffsetM != 0 || a.player.loadReqID != req+1 || a.player.relaySess != nil {
				t.Fatalf("restored offset = %d, load request = %d, preview relay attached = %t", a.player.audioOffsetM, a.player.loadReqID, a.player.relaySess != nil)
			}
			if open := a.playerExtra().fusionCalOpen; open != !tc.cancel {
				t.Fatalf("calibration open = %t, want %t", open, !tc.cancel)
			}
			if !tc.cancel {
				req = a.player.loadReqID
				a.cancelFusionCalibrationOverlay()
				if a.player.loadReqID != req {
					t.Fatal("cancel restarted playback after the saved delay had already been restored")
				}
			}
		})
	}
}

func TestWave21LaneBFusionPreviewAndCancelApplyLive(t *testing.T) {
	a := newWave21LaneBPlayer(t)
	a.settings.homePodMode = true
	a.player.audioOffsetM = 35
	a.saveFusionCalibrationOffset()
	engine := player.NewFusionSyncEngine(nil, nil)
	engine.SetHomePodMode(true)
	engine.SetOffsetMs(a.player.audioOffsetM)
	a.player.fusionEngine = engine
	req := a.player.loadReqID

	a.openFusionCalibration()
	a.fusionCalibrationStep(1, time.Unix(100, 0), false)
	if want := 35 + fusionCalStepMs - player.HomePodAudioDelayCompensationMs; engine.EffectiveOffsetMs() != want {
		t.Fatalf("live preview delay = %d, want %d", engine.EffectiveOffsetMs(), want)
	}
	a.cancelFusionCalibrationOverlay()
	if want := 35 - player.HomePodAudioDelayCompensationMs; engine.EffectiveOffsetMs() != want {
		t.Fatalf("live restored delay = %d, want %d", engine.EffectiveOffsetMs(), want)
	}
	if a.player.audioOffsetM != 35 || a.player.loadReqID != req || a.player.fusionEngine != engine {
		t.Fatalf("cancel offset = %d, load request = %d, same engine = %t", a.player.audioOffsetM, a.player.loadReqID, a.player.fusionEngine == engine)
	}
}

func TestWave21LaneBPlayerEnterYieldsToFocusedSwitch(t *testing.T) {
	a := newWave21LaneBPlayer(t)
	a.player.drawerOpen = true
	var on bool
	var focus ui.Handle
	focus.Focus()
	view := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
		ui.Switch(c.Key("wave21-test-switch"), &on).Label("Test switch").Bind(&focus)
	}, 960, 560)
	if !view.Focused("Test switch") {
		t.Fatal("switch never took focus")
	}
	view.Key(0, ui.KeyEnter)
	if !on {
		t.Fatal("Enter did not activate the focused switch with the drawer open")
	}

	a.openFusionCalibration()
	view.Frame()
	view.Key(0, ui.KeyEnter)
	if !on || a.playerExtra().fusionCalOpen {
		t.Fatal("Enter should save Fusion calibration without toggling the focused switch")
	}
	a.beginSubtitlePositionAdjust()
	view.Frame()
	view.Key(0, ui.KeyEnter)
	if !on || a.playerExtra().subAdjustMode || !a.settings.subFloating {
		t.Fatal("Enter should save subtitle position without toggling the focused switch")
	}
	view.Key(0, ui.KeyEnter)
	if on {
		t.Fatal("Enter did not return to the switch after leaving adjustment mode")
	}
}

func TestWave21LaneBPlayerVerticalArrows(t *testing.T) {
	a := newWave21LaneBPlayer(t)
	a.player.playlist = []model.Channel{
		{model.KeyName: "Previous", model.KeyURL: "https://example.test/previous"},
		a.player.channel,
		{model.KeyName: "Next", model.KeyURL: "https://example.test/next"},
	}
	a.player.playlistIdx = 1
	a.player.drawerOpen = true
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	infoRow := func() ui.Rect {
		t.Helper()
		rect, ok := view.Find("分辨率")
		if !ok {
			t.Fatal("missing resolution row in the info drawer")
		}
		return rect
	}
	before := infoRow()
	view.Move(before.X+before.W/2, before.Y+before.H/2)
	view.Key(0, ui.KeyDown)
	if after := infoRow(); after.Y >= before.Y {
		t.Fatalf("Down did not scroll the info drawer, row Y = %v before and %v after", before.Y, after.Y)
	}
	view.Key(0, ui.KeyUp)
	if after := infoRow(); after.Y != before.Y {
		t.Fatalf("Up did not scroll back, row Y = %v, want %v", after.Y, before.Y)
	}
	if a.player.playlistIdx != 1 {
		t.Fatal("drawer scrolling changed the channel")
	}

	a.beginSubtitlePositionAdjust()
	view.Frame()
	ex := a.playerExtra()
	startY := ex.subAdjustDraftY
	view.Key(0, ui.KeyUp)
	if ex.subAdjustDraftY >= startY {
		t.Fatal("Up did not move the subtitle draft up with the drawer open")
	}
	view.Key(0, ui.KeyDown)
	if ex.subAdjustDraftY != startY || a.player.playlistIdx != 1 {
		t.Fatal("Down did not move the subtitle draft back on the same channel")
	}

	a.cancelSubtitlePositionAdjust()
	a.player.drawerOpen = false
	view.Frame()
	view.Key(0, ui.KeyDown)
	if a.player.playlistIdx != 2 {
		t.Fatalf("Down selected channel %d, want 2", a.player.playlistIdx)
	}
	view.Key(0, ui.KeyUp)
	if a.player.playlistIdx != 1 {
		t.Fatalf("Up selected channel %d, want 1", a.player.playlistIdx)
	}
}
