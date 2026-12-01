package main

import (
	"context"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

func TestWave21LaneCSplitSetupFailureReconcilesAudio(t *testing.T) {
	for _, tc := range []struct {
		name       string
		local      bool
		fusion     bool
		relay      bool
		dispatcher bool
		wantErr    string
	}{
		{name: "local origin", local: true, wantErr: remoteLocalPlaybackError},
		{name: "local fusion audio", fusion: true, wantErr: remoteLocalPlaybackError},
		{name: "missing relay", dispatcher: true, wantErr: "播放运行时未就绪"},
		{name: "missing dispatcher", relay: true, wantErr: "播放运行时未就绪"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, next := range []string{"main player", "remaining tile"} {
				t.Run(next, func(t *testing.T) {
					const failedSlot = 1
					a := &app{disableVideoOpen: true}
					a.settings.language = "简体中文"
					t.Cleanup(func() {
						a.dispatchFn = nil
						a.closeSplitRuntime()
					})
					if tc.relay {
						a.relaySrv = player.NewRelayServer(false)
						t.Cleanup(func() { _ = a.relaySrv.Close() })
					}
					if tc.dispatcher {
						a.dispatchFn = func(fn func()) { fn() }
					}
					cfg := &model.Config{ID: "remote", Type: model.ConfigTypeRemote}
					a.configs = []*model.Config{cfg}
					main := newFakeNativePlayerSurface("main")
					a.player.nativeSurf, a.player.nativeActive, a.player.playing = main, true, true
					s := a.splitState()
					a.setSplitSlotChannel(&s.slots[0], cfg.ID, splitNativeTestChannel("Idle", 0), 0)
					slot := &s.slots[failedSlot]
					a.setSplitSlotChannel(slot, cfg.ID, splitNativeTestChannel("Audio owner", 1), 0)
					slot.nativeSurf = newFakeNativePlayerSurface("previous tile")
					slot.claimAudioOnStart = true
					a.claimSplitSlotAudio(s, failedSlot)
					if !splitSlotAudible(s, failedSlot) || !s.mutedMainPlayerBySplit || !a.player.muted || !splitNativeFakeMuted(main) {
						t.Fatal("split did not take audio from the main player")
					}
					var remaining *fakeNativePlayerSurface
					if next == "remaining tile" {
						a.setSplitSlotChannel(&s.slots[2], cfg.ID, splitNativeTestChannel("Playing", 2), 0)
						remaining = newFakeNativePlayerSurface("remaining")
						s.slots[2].nativeSurf = remaining
						a.applySplitAudioFocus()
						if !splitNativeFakeMuted(remaining) {
							t.Fatal("the remaining tile started with audio focus")
						}
					}

					ch := splitNativeTestChannel("Replacement", 3)
					if tc.local {
						ch[model.KeyURL] = "file:///tmp/blocked.mp4"
					}
					if tc.fusion {
						ch[model.KeyFusionVideo] = ch.URL()
						ch[model.KeyFusionAudio] = "file:///tmp/blocked.m4a"
					}
					ch.SetSubChannels([]model.Channel{splitNativeTestChannel("Backup", 4)})
					a.assignSplitSlotChannel(failedSlot, cfg.ID, ch)

					if slot.errMsg != tc.wantErr || slot.activeRoute != 0 {
						t.Errorf("failed slot error = %q, route = %d, want %q on route 0", slot.errMsg, slot.activeRoute, tc.wantErr)
					}
					if slot.claimAudioOnStart || slot.loading || slot.startID != 0 {
						t.Errorf("failed slot retained startup state: audio claim = %t, loading = %t, start ID = %d",
							slot.claimAudioOnStart, slot.loading, slot.startID)
					}
					if slot.nativeSurf != nil {
						t.Error("failed slot retained the previous native surface")
					}
					wantActive, wantMainMuted := 0, remaining != nil
					if wantMainMuted {
						wantActive = 2
						if splitNativeFakeMuted(remaining) {
							t.Error("remaining tile did not take audio focus")
						}
					}
					if s.activeSlot != wantActive || s.mutedMainPlayerBySplit != wantMainMuted ||
						a.player.muted != wantMainMuted || splitNativeFakeMuted(main) != wantMainMuted {
						t.Errorf("active slot = %d, split owns mute = %t, main muted = %t, main surface muted = %t, want slot %d and mute %t",
							s.activeSlot, s.mutedMainPlayerBySplit, a.player.muted, splitNativeFakeMuted(main), wantActive, wantMainMuted)
					}
				})
			}
		})
	}
}

func TestWave21LaneCScanModalHeaderCloseDuringSave(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a := &app{scanModalOpen: true, scanRunning: true, scanCancel: cancel}
	a.settings.language = "简体中文"
	view := ui.NewTester(a.renderScanModal, 940, 760)
	closeButton := func() ui.AccessInfo {
		t.Helper()
		button, ok := view.AccessByRole(ui.RoleButton, "关闭")
		if !ok || button.Bounds.W <= 0 || button.Bounds.H <= 0 {
			t.Fatalf("scan header close button is missing or hidden: %+v", button)
		}
		return button
	}
	gen := a.scanWinGeneration()
	button := closeButton()
	if button.Disabled {
		t.Fatal("the close button started disabled")
	}
	x, y := button.Bounds.X+button.Bounds.W/2, button.Bounds.Y+button.Bounds.H/2
	view.Press(x, y)
	token := a.beginScanSave()
	if token == 0 {
		t.Fatal("could not begin scan save")
	}
	t.Cleanup(func() { a.endScanSave(token) })
	view.Release(x, y)
	if !a.scanModalOpen || !a.snapshotScanState().running || ctx.Err() != nil || a.scanWinGeneration() != gen {
		t.Fatal("a click started before the save closed the modal or stopped the scan")
	}
	button = closeButton()
	if !button.Disabled {
		t.Error("the close button is enabled during the save")
	}
	view.ClickAt(button.Bounds.X+button.Bounds.W/2, button.Bounds.Y+button.Bounds.H/2)
	if !a.scanModalOpen || !a.snapshotScanState().running || ctx.Err() != nil || a.scanWinGeneration() != gen || !a.isCurrentScanSave(token) {
		t.Fatal("the close button disrupted the scan or save")
	}

	a.endScanSave(token)
	view.Frame()
	if closeButton().Disabled {
		t.Fatal("the close button stayed disabled after the save")
	}
	if err := view.Click("关闭"); err != nil {
		t.Fatal(err)
	}
	if a.scanModalOpen || a.snapshotScanState().running || ctx.Err() != context.Canceled || a.scanWinGeneration() != gen+1 {
		t.Fatal("the close button did not close the modal and cancel the scan after the save")
	}
}

func TestWave21LaneCMemoryPressureResetsLiveSubtitleMode(t *testing.T) {
	for _, tc := range []struct {
		name          string
		selection     string
		mode, want    int
		cue, embedded bool
	}{
		{name: "realtime to auto", selection: "自动", mode: 2, want: 1},
		{name: "bilingual to auto", selection: "自动", mode: 3, want: 1},
		{name: "realtime to off", selection: "关闭", mode: 2, want: 0},
		{name: "bilingual to off", selection: "关闭", mode: 3, want: 0},
		{name: "embedded cue does not retain ASR", selection: "自动", mode: 2, want: 1, cue: true, embedded: true},
		{name: "imported cue retains bilingual", selection: "自动", mode: 3, want: 3, cue: true},
		{name: "imported cue remains visible with default off", selection: "关闭", mode: 3, want: 3, cue: true},
		{name: "automatic mode retained", selection: "自动", mode: 1, want: 1},
		{name: "off mode retained", selection: "自动", mode: 0, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{}
			a.settings.subtitleSelection = tc.selection
			a.player.subtitleMode = tc.mode
			a.player.subTransGen, a.player.subGen = 7, 12
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			if tc.mode >= 2 && (!tc.cue || tc.embedded) {
				a.player.subASRCancel = cancel
				a.player.subSession = &subtitle.LiveASRSession{}
				a.player.subLiveLines = []subtitle.LiveSubtitleLine{{ID: 1}}
			}
			if tc.cue {
				a.player.subCues = []subtitle.Cue{{Text: "Retained caption"}}
				a.player.subFromEmbedded = tc.embedded
			}
			hadASR := a.player.subSession != nil

			a.handleMemoryPressure()

			if got := a.player.subtitleMode; got != tc.want {
				t.Errorf("subtitle mode = %d, want %d", got, tc.want)
			}
			if a.player.subTransGen != 8 || a.player.subGen != 13 {
				t.Errorf("translation generation = %d, subtitle generation = %d, want 8 and 13", a.player.subTransGen, a.player.subGen)
			}
			if hadASR && (ctx.Err() != context.Canceled || a.player.subASRCancel != nil || a.player.subSession != nil || len(a.player.subLiveLines) != 0) {
				t.Error("live ASR capture or output survived memory pressure")
			}
			if tc.cue && (len(a.player.subCues) != 1 || a.player.subCues[0].Text != "Retained caption" || a.player.subFromEmbedded != tc.embedded) {
				t.Errorf("existing subtitle cue was lost: %+v", a.player.subCues)
			}
		})
	}
}
