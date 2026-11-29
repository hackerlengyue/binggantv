package main

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/source"
)

func TestRound42FusionOffsetFollowsActiveRoute(t *testing.T) {
	for _, tc := range []struct{ name, alternateVideo string }{
		{"distinct video URLs", "http://127.0.0.1/demo-b.m3u8"},
		{"shared channel key", "http://127.0.0.1/demo-a.m3u8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const video = "http://127.0.0.1/demo-a.m3u8"
			const audio = "http://127.0.0.1/demo-c.m3u8"
			primary := model.Channel{
				model.KeyName: "demo-a", model.KeyURL: video, model.KeyIsFusion: "1",
				model.KeyFusionVideo: video, model.KeyFusionAudio: audio,
				model.KeyVideoDelay: "0", model.KeyAudioDelay: "0",
			}
			alternate := primary.Clone()
			alternate[model.KeyURL], alternate[model.KeyFusionVideo] = tc.alternateVideo, tc.alternateVideo
			alternate[model.KeyVideoDelay], alternate[model.KeyAudioDelay] = "200", "1700"
			primary.SetSubChannels([]model.Channel{alternate})
			cfg := &model.Config{ID: "demo-a", Title: "demo-a", Type: model.ConfigTypeLocal, Channels: []model.Channel{primary}}
			a := newTestAppWithStore(t)
			t.Cleanup(a.closePlayerSession)
			a.disableVideoOpen = true
			a.settings.defaultPlayer = "系统播放器"
			a.settings.enhancedSystemPlayer = false
			work := make(chan func(), 1)
			a.dispatchFn = func(fn func()) { work <- fn }
			dir := t.TempDir()
			playlistPath := filepath.Join(dir, "demo-a.m3u")
			a.testSaveM3UDialog = func(mygo.SaveDialogOptions) (string, error) { return playlistPath, nil }
			a.exportConfigM3UAsync(cfg)
			round23Await(t, work)()
			imported, err := source.ImportLocalFile(playlistPath, "demo-b")
			if err != nil {
				t.Fatal(err)
			}
			merge, err := source.BuildMergeResult([]*model.Config{imported})
			if err != nil || len(merge.Channels) != 1 || len(merge.Channels[0].SubChannels()) != 1 {
				t.Fatalf("merge = %+v, %v", merge, err)
			}
			ch := merge.Channels[0]
			alt := ch.SubChannels()[0]
			if alt[model.KeyVideoDelay] != "200" || alt[model.KeyAudioDelay] != "1700" {
				t.Fatalf("alternate lost delay fields: %v", alt)
			}
			a.openChannelInPlayerWithAutoplay(imported.ID, ch, merge.Channels, nil, 0, false)
			routes := ui.NewTester(func(c *ui.Context) { a.renderPlayerRoutesDrawer(c, a.currentPlayerRoutes()) }, 360, 240)
			checkOffset := func(route, offset int) {
				t.Helper()
				if a.player.activeRoute != route || a.player.audioOffsetM != offset {
					t.Fatalf("route=%d offset=%d ms, want route=%d offset=%d ms", a.player.activeRoute, a.player.audioOffsetM, route, offset)
				}
			}
			attachFusion := func(offset int) {
				t.Helper()
				a.attachVideoPlayer(newTestVideoPlayer(t), newTestVideoPlayer(t), nil, nil,
					filepath.Join(dir, "demo-b.mp4"), "", nil, "", false, false, a.player.loadReqID)
				if fe := a.player.fusionEngine; fe == nil || fe.EffectiveOffsetMs() != offset {
					t.Fatalf("attached FusionSync engine did not receive %d ms", offset)
				}
			}
			switchRoute := func(route, offset int) {
				t.Helper()
				routes.Frame()
				if err := routes.Click("切换"); err != nil {
					t.Fatal(err)
				}
				checkOffset(route, offset)
			}
			checkOffset(0, 0)
			switchRoute(1, 1500)
			attachFusion(1500)
			switchRoute(0, 0)
			a.handlePlaybackFailure(a.player.loadReqID)
			checkOffset(1, 1500)
			attachFusion(1500)

			a.player.audioOffsetM = 1600
			a.saveFusionCalibrationOffset()
			if got := a.player.fusionEngine.EffectiveOffsetMs(); got != 1600 {
				t.Fatalf("live calibration = %d ms, want 1600 ms", got)
			}
			if _, saved, err := a.store.GetFusionCalibration(ch.Key()); err != nil || saved {
				t.Fatalf("alternate calibration changed the primary record: saved=%t err=%v", saved, err)
			}
			if alt.Key() != ch.Key() {
				cal, saved, err := a.store.GetFusionCalibration(alt.Key())
				if err != nil || !saved || cal.AudioDelayMs != 1600 {
					t.Fatalf("alternate calibration = %+v, saved=%t, err=%v", cal, saved, err)
				}
			}
			switchRoute(0, 0)
			a.player.audioOffsetM = 100
			a.saveFusionCalibrationOffset()
			switchRoute(1, 1600)
			switchRoute(0, 100)
			// Channel navigation re-enters the primary route and restores its saved offset.
			other := model.Channel{model.KeyName: "demo-b", model.KeyURL: "http://127.0.0.1/demo-d.m3u8"}
			a.player.playlist = []model.Channel{ch, other}
			switchRoute(1, 1600)
			a.switchPlayerChannelInternal(1, false, false)
			checkOffset(0, 0)
			a.switchPlayerChannelInternal(-1, false, false)
			checkOffset(0, 100)
		})
	}
}
