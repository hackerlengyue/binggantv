package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
)

func TestRound43FusionChannelSeeksAudioUsingRouteCalibration(t *testing.T) {
	const videoURL = "http://127.0.0.1/demo-a.m3u8"
	const audioURL = "http://127.0.0.1/demo-b.m3u8"
	ch := model.Channel{
		model.KeyName: "demo-a", model.KeyURL: videoURL, model.KeyIsFusion: "1",
		model.KeyFusionVideo: videoURL, model.KeyFusionAudio: audioURL,
		model.KeyVideoDelay: "200", model.KeyAudioDelay: "1700",
	}
	alternate := ch.Clone()
	alternate[model.KeyURL] = "http://127.0.0.1/demo-c.m3u8"
	alternate[model.KeyFusionVideo] = alternate.URL()
	alternate[model.KeyVideoDelay], alternate[model.KeyAudioDelay] = "700", "200"
	ch.SetSubChannels([]model.Channel{alternate})

	a := newTestAppWithStore(t)
	defer a.closePlayerSession()
	a.disableVideoOpen = true
	a.settings.enhancedSystemPlayer = false
	a.openChannelInPlayerWithAutoplay("demo-a", ch, []model.Channel{ch}, nil, 0, false)
	probeTarget := filepath.Join(t.TempDir(), "demo-a.mp4")
	checkAudio := func(offset int, want time.Duration) {
		t.Helper()
		video, audio := newTestVideoPlayer(t), newTestVideoPlayer(t)
		video.Seek(2 * time.Second)
		audio.Seek(2 * time.Second)
		a.attachVideoPlayer(video, audio, nil, nil, probeTarget, "", nil, "", false, false, a.player.loadReqID)
		engine := a.player.fusionEngine
		if engine == nil || engine.EffectiveOffsetMs() != offset {
			t.Fatalf("active route %d did not attach FusionSync with %d ms", a.player.activeRoute, offset)
		}
		if _, corrected := engine.Step(); !corrected || audio.Position() != want || video.Position() != 2*time.Second {
			t.Fatalf("offset %d ms: corrected=%t, video=%s, audio=%s; want video=2s, audio=%s",
				offset, corrected, video.Position(), audio.Position(), want)
		}
	}
	checkAudio(1500, 500*time.Millisecond)

	routes := ui.NewTester(func(c *ui.Context) { a.renderPlayerRoutesDrawer(c, a.currentPlayerRoutes()) }, 360, 240)
	if err := routes.Click("切换"); err != nil {
		t.Fatal(err)
	}
	checkAudio(-500, 2500*time.Millisecond)
}
