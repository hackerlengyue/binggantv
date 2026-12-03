package main

import (
	"context"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

func TestWave33LaneCEmbeddedSubtitleDiscovery(t *testing.T) {
	pinEmbeddedSubtitleExtraction(t, true, nil)
	for _, first := range []string{"snapshot", "probe"} {
		t.Run(first, func(t *testing.T) {
			a, surf, req := round70TestApp(t, player.BackendSnapshot{State: "loading"})
			a.settings.enableSubTranslation = true
			a.player.subtitleMode = 1
			a.player.activeProbeURL = "https://channel.invalid/live"
			a.player.channel = model.Channel{model.KeyURL: a.player.activeProbeURL}
			if a.shouldStartNativePlayerProbe() {
				t.Fatal("ordinary network playback should rely on native track discovery")
			}
			// Exercise worker startup without letting ffmpeg open a network connection.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			a.appCtx = ctx
			a.dispatchFn = func(func()) {}
			t.Cleanup(a.stopPlayerSubtitles)
			snap := player.BackendSnapshot{State: "buffering", ActiveEngine: "mpv", SubtitleTracks: []player.BackendTrack{{ID: 5}, {ID: 9}}}
			snapshot := func() { a.applyNativeSnapshot(surf, req, snap) }
			probe := func() {
				a.applyNativeProbeMetrics(req, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Index: 2}, {Index: 6}}})
			}
			if first == "snapshot" {
				snapshot()
			} else {
				a.player.isLocalFile = true
				a.player.localPath = "movie.mkv"
				probe()
			}
			if !a.player.subFromEmbedded || a.player.subEmbedCancel == nil || surf.subtitleTrack != subtitleTrackOffID {
				t.Fatal("first discovery did not start the Go extractor and hide native subtitles")
			}
			// A duplicate launch would cancel and replace the first worker.
			snap.State = "ready"
			workerCancel := a.player.subEmbedCancel
			canceled := false
			a.player.subEmbedCancel = func() { canceled = true; workerCancel() }
			snapshot()
			probe()
			snapshot()
			if canceled {
				t.Fatal("repeated discovery replaced the active extraction")
			}

			a.stopPlayerSubtitles()
			a.player.subTrackIdx = 1
			snapshot()
			if !canceled || a.player.subEmbedCancel == nil {
				t.Fatal("new track did not acquire its own extractor")
			}
			a.stopPlayerSubtitles()
			a.player.loadReqID++
			req = a.player.loadReqID
			snapshot()
			if a.player.subEmbedCancel == nil {
				t.Fatal("new load did not acquire its own extractor")
			}

			a.stopPlayerSubtitles()
			a.replacePlayerSubtitleCues([]subtitle.Cue{{Text: "sidecar"}})
			snapshot()
			probe()
			if a.player.subEmbedCancel != nil || !a.hasImportedSubtitleCues() {
				t.Fatal("automatic discovery took ownership from sidecar")
			}
			a.stopPlayerSubtitles()
			a.player.subtitleMode = 0
			probe()
			snapshot()
			if a.player.subEmbedCancel != nil {
				t.Fatal("automatic discovery overrode explicit off")
			}
		})
	}
}

func TestWave33LaneCAutoNextOnePass(t *testing.T) {
	a, surf, _ := round70TestApp(t, player.BackendSnapshot{})
	a.settings.autoPlayNext = true
	a.disableVideoOpen = true
	a.player.playlist = []model.Channel{
		{model.KeyName: "One", model.KeyURL: "https://one.invalid/live"},
		{model.KeyName: "Two", model.KeyURL: "https://two.invalid/live"},
	}
	a.player.channel = a.player.playlist[0]
	a.player.playing = true
	for i := range a.player.playlist {
		req := a.player.loadReqID
		a.attachNativePlayer(surf, req, a.player.channel.URL(), "", nil, "", false, false)
		a.applyNativeSnapshot(surf, req, player.BackendSnapshot{State: "ready"})
		ui.NewTester(func(c *ui.Context) {
			a.updateNativePlaybackWatchdogs(c, a.playerExtra(), 0)
		}, 960, 560)
		a.applyNativeSnapshot(surf, req, player.BackendSnapshot{State: "failed", HTTPStatus: 404, Error: "404"})
		if a.player.playlistIdx != 1 || a.player.autoNextHops != 1 || a.player.playing != (i == 0) {
			t.Fatalf("failure %d: index=%d hops=%d playing=%v", i+1, a.player.playlistIdx, a.player.autoNextHops, a.player.playing)
		}
	}
}

func TestWave33LaneCAutoNextProgress(t *testing.T) {
	a, surf, req := round70TestApp(t, player.BackendSnapshot{State: "loading"})
	a.player.autoNextHops = 1
	snap := player.BackendSnapshot{State: "playing", Width: 1920, Height: 1080}
	a.applyNativeSnapshot(surf, req, snap)
	if a.player.autoNextHops != 1 {
		t.Fatal("playing metadata without advancement reset hop count")
	}
	snap.PositionSec = 0.25
	a.applyNativeSnapshot(surf, req, snap)
	if a.player.autoNextHops != 0 {
		t.Fatal("playing with an advancing position did not reset hop count")
	}
}

func TestWave33LaneCRelayAutoNextProgress(t *testing.T) {
	a, _ := newDesktopMediaPowerTestApp(t)
	ch := model.Channel{model.KeyName: "One", model.KeyURL: "https://one.invalid/live"}
	a.openPlayerChannelBuiltin("", ch, nil, nil, 0, true, nil, false, playerStartPoint{})
	vp, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(vp.Close)
	a.player.autoNextHops = 1
	a.attachVideoPlayer(vp, nil, &player.Session{}, nil, ch.URL(), "", nil, "", false, false, a.player.loadReqID)
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	if !vp.Ready() || a.player.autoNextHops != 1 {
		t.Fatal("ready relay without progress should retain hop count")
	}
	view.Advance(250 * time.Millisecond)
	view.Frame()
	if vp.Position() <= 0 || a.player.autoNextHops != 0 {
		t.Fatalf("relay position=%v hops=%d, want playback progress and zero hops", vp.Position(), a.player.autoNextHops)
	}
}

func TestWave33LaneCTranslatorSourceLang(t *testing.T) {
	a := &app{}
	a.player.channel = model.Channel{model.KeyName: "NHK", model.KeyURL: "https://nhk.invalid/live"}
	a.settings.asrModelName = "未选择"
	a.channelASRModelMap = map[string]string{a.player.channel.Key(): "japanese"}
	if got := a.translatorSourceLang(); got != "ja" {
		t.Fatalf("Japanese channel override: got %q, want ja", got)
	}
	delete(a.channelASRModelMap, a.player.channel.Key())
	for _, unset := range []string{"未选择", ""} {
		a.settings.asrModelName = unset
		if got := a.translatorSourceLang(); got != "auto" {
			t.Fatalf("no override and global %q: got %q, want auto", unset, got)
		}
	}
}
