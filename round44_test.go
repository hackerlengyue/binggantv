package main

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/source"
	"kankan/internal/subtitle"
)

func TestRound44FusionSeekPreservesCalibration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		offset    int
		homePod   bool
		target    time.Duration
		wantAudio time.Duration
	}{
		{"positive", 1500, false, 4 * time.Second, 2500 * time.Millisecond},
		{"negative", -500, false, 4 * time.Second, 4500 * time.Millisecond},
		{"HomePod", 0, true, 4 * time.Second, 4200 * time.Millisecond},
		{"combined", 1500, true, 4 * time.Second, 2700 * time.Millisecond},
		{"clamped", 1500, false, 500 * time.Millisecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const initial = 2 * time.Second
			a := &app{appCtx: t.Context()}
			a.settings.homePodMode = tc.homePod
			a.player.audioOffsetM = tc.offset
			a.player.channel = model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.m3u8"}
			t.Cleanup(a.closePlayerSession)
			video, audio := newTestVideoPlayer(t), newTestVideoPlayer(t)
			video.Seek(initial)
			audio.Seek(initial)
			a.attachVideoPlayer(video, audio, nil, nil, filepath.Join(t.TempDir(), "demo-a.mp4"), "", nil, "", false, false, a.player.loadReqID)
			engine := a.player.fusionEngine
			effective := tc.offset
			if tc.homePod {
				effective -= 200
			}
			wantInitial := initial - time.Duration(effective)*time.Millisecond
			if _, corrected := engine.Step(); !corrected || audio.Position() != wantInitial {
				t.Fatalf("startup correction=%t, audio=%s, want %s", corrected, audio.Position(), wantInitial)
			}

			a.setPlayerPlaying(false)
			a.seekPlayerTo(tc.target, video.Duration())
			a.setPlayerPlaying(true)
			if _, corrected := engine.Step(); corrected {
				t.Fatal("seek escaped the initial sync grace window")
			}
			if v, p := video.Position(), audio.Position(); v != tc.target || p != tc.wantAudio {
				t.Fatalf("resume video=%s audio=%s, want %s and %s", v, p, tc.target, tc.wantAudio)
			}

			// A queued seek may be applied before the sync engine is created.
			a.player.fusionEngine = nil
			a.setPlayerPlaying(false)
			audio.Seek(initial)
			a.seekPlayerTo(tc.target, video.Duration())
			if p := audio.Position(); p != tc.wantAudio {
				t.Fatalf("seek before FusionSync setup: audio=%s, want %s", p, tc.wantAudio)
			}
		})
	}
}

func TestRound44SelectedM3UExportPreservesAttachedCatchup(t *testing.T) {
	const catchupSource = "?start={utc}"
	primary := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.m3u8"}
	attached := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-b.m3u8"}
	detached := model.Channel{
		model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/live/demo-a/demo-b/1.ts",
		model.KeyXtreamServer: "http://127.0.0.1", model.KeyXtreamUser: "demo-a", model.KeyXtreamPass: "demo-b",
	}
	primary.SetSubChannels([]model.Channel{attached, detached})
	cfg := &model.Config{
		ID: "demo-a", Type: model.ConfigTypeRemote, Catchup: "shift", CatchupSource: catchupSource,
		Channels: []model.Channel{primary, {model.KeyName: "demo-b", model.KeyURL: "http://127.0.0.1/demo-c.m3u8"}},
	}

	path := filepath.Join(t.TempDir(), "demo-a.m3u")
	work := make(chan func(), 1)
	a := &app{
		appCtx: t.Context(), dispatchFn: func(fn func()) { work <- fn },
		testSaveM3UDialog: func(mygo.SaveDialogOptions) (string, error) { return path, nil },
	}
	a.exportSelectedChannelsM3UAsync(cfg, cfg.Channels[:1])
	round23Await(t, work)()

	imported, err := source.ImportLocalFile(path, "demo-b")
	if err != nil {
		t.Fatal(err)
	}
	if imported.Catchup != "" || imported.CatchupSource != "" {
		t.Fatalf("selected export added playlist-wide defaults: %q %q", imported.Catchup, imported.CatchupSource)
	}
	routes := make(map[string]model.Channel)
	for _, ch := range imported.Channels {
		routes[ch.URL()] = ch
		for _, sub := range ch.SubChannels() {
			routes[sub.URL()] = sub
		}
	}
	if len(routes) != 3 {
		t.Fatalf("reimported routes = %v, want only the three selected routes", routes)
	}
	for _, ch := range []model.Channel{primary, attached, detached} {
		route := routes[ch.URL()]
		if route == nil {
			t.Fatalf("reimport missing %q", ch.URL())
		}
		wantMode, wantSource := "shift", catchupSource
		if ch.URL() == detached.URL() {
			wantMode, wantSource = "", ""
		}
		if gotMode, gotSource := route[model.KeyCatchup], route[model.KeyCatchupSource]; gotMode != wantMode || gotSource != wantSource {
			t.Errorf("%s: catchup=(%q, %q), want (%q, %q)", ch.URL(), gotMode, gotSource, wantMode, wantSource)
		}
	}
	if primary[model.KeyCatchup] != "" || cfg.Channels[0].SubChannels()[0][model.KeyCatchup] != "" {
		t.Fatalf("export modified the original channels: %v", cfg.Channels)
	}
}

func TestRound44FiniteSeekAndResumePreserveSidecar(t *testing.T) {
	for _, tc := range []struct {
		mode int
		menu string
	}{{2, "AI 实时字幕"}, {3, "AI 双语翻译字幕"}} {
		t.Run(tc.menu, func(t *testing.T) {
			t.Setenv("KANKAN_ASR_MODEL_DIR", t.TempDir())
			a := &app{appCtx: t.Context(), dispatchFn: func(func()) {}}
			a.settings.language = "简体中文"
			a.player.sessionActive = true
			a.player.channel = model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.mp4"}
			a.player.video = newTestVideoPlayer(t)
			a.player.subtitleMode = tc.mode
			t.Cleanup(a.closePlayerSession)
			a.setPlayerPlaying(true)
			// Loading a sidecar stops live capture and installs parsed cues.
			a.stopPlayerSubtitles()
			a.player.subCues = subtitle.ParseAuto("1\n00:00:01,000 --> 00:00:04,000\ndemo-a\n")
			if len(a.player.subCues) != 1 {
				t.Fatal("expected one parsed sidecar cue")
			}
			want := slices.Clone(a.player.subCues)
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
			assertSidecar := func(pos time.Duration) {
				t.Helper()
				view.Frame()
				if p := a.currentPlayerPosition(); p != pos {
					t.Errorf("position=%s, want %s", p, pos)
				}
				if a.player.subSession != nil || a.player.subASRCancel != nil || !slices.Equal(a.player.subCues, want) {
					t.Fatalf("sidecar changed at %s: %v, capture=%v", pos, a.player.subCues, a.player.subSession != nil)
				}
			}

			a.seekPlayerTo(2*time.Second, a.player.video.Duration())
			assertSidecar(2 * time.Second)
			a.setPlayerPlaying(false)
			a.seekPlayerTo(3*time.Second, a.player.video.Duration())
			assertSidecar(3 * time.Second)
			a.setPlayerPlaying(true)
			assertSidecar(3 * time.Second)

			// Choosing a live subtitle mode explicitly while paused enables ASR on resume.
			a.setPlayerPlaying(false)
			view.Frame()
			if err := view.Click("字幕设置"); err != nil {
				t.Fatal(err)
			}
			if err := view.ChooseMenuItem(tc.menu); err != nil {
				t.Fatal(err)
			}
			if a.player.subtitleMode != tc.mode || len(a.player.subCues) != 0 || a.player.subSession != nil {
				t.Fatal("explicit subtitle selection did not clear the timed cues while paused")
			}
			a.setPlayerPlaying(true)
			if a.player.subSession == nil || !a.player.subSessionFinite {
				t.Fatal("resume after explicit subtitle selection did not start finite ASR")
			}
		})
	}
}
