package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/player"
	"kankan/internal/store"
)

func TestRound49CastControlsKeepSeekThroughEnhancementRestart(t *testing.T) {
	const stream = "http://127.0.0.1/demo-a.mp4"
	ctrl, device := round23Renderer(t, func(*http.Request, string) {})
	if err := ctrl.Cast(t.Context(), device, "demo-a", stream, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	a := &app{appCtx: t.Context(), disableVideoOpen: true, dlnaCtrl: ctrl}
	a.settings.language = "简体中文"
	a.settings.clearVideoOnSwitch = true
	a.settings.videoEnhanceEnabled = true
	a.openChannelInPlayerWithAutoplay("", model.Channel{model.KeyName: "demo-a", model.KeyURL: stream}, nil, nil, 0, false)
	t.Cleanup(a.closePlayerSession)
	a.player.dlnaStatus = ctrl.Status()
	attach := func(vp *ui.VideoPlayer) {
		a.attachVideoPlayer(vp, nil, nil, nil, stream, "", nil, "", false, false, a.player.loadReqID)
	}
	attach(newRound27Video(t, &round46VideoDecoder{}))
	main := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 650)
	cast := ui.NewTester(a.playerCastWindowView, 480, 650)
	check := func(stage string) {
		t.Helper()
		a.player.dlnaModalOpen = true
		main.Frame()
		cast.Frame()
		a.player.dlnaModalOpen = false
		for _, view := range []struct {
			name   string
			tester *ui.Tester
		}{{"standalone", cast}, {"embedded", main}} {
			if slider, ok := view.tester.AccessByRole(ui.RoleSlider, "进度"); !ok || slider.Disabled {
				t.Fatalf("%s: %s cast seek slider = %+v, present=%t", stage, view.name, slider, ok)
			}
		}
		main.Frame()
	}

	check("initial")
	reqID := a.player.loadReqID
	round46ToggleEnhance(t, main, "帧率增强（2x 倍帧）")
	if !a.player.frameInterp || a.player.loadReqID == reqID || a.hasCurrentAttachedVideo() {
		t.Fatalf("frame interpolation did not restart playback: request=%d attached=%t", a.player.loadReqID, a.hasCurrentAttachedVideo())
	}
	check("waiting for replacement")
	replacement := newRound27Video(t, &round47UnknownDurationDecoder{})
	attach(replacement)
	if replacement.Duration() != 0 || a.effectivePlayerDuration() != round46Duration {
		t.Fatalf("replacement duration=%s, effective duration=%s", replacement.Duration(), a.effectivePlayerDuration())
	}
	check("replacement with unknown duration")
}

func TestRound49PreparedDLNAPlaybackReportsDurationThroughRestart(t *testing.T) {
	path := round48MakeMP4(t, "30")
	origin := httptest.NewServer(http.FileServer(http.Dir(filepath.Dir(path))))
	t.Cleanup(origin.Close)
	stream := origin.URL + "/demo-a.mp4"
	a, control, work := round26Receiver(t)
	a.settings.language = "简体中文"
	a.settings.clearVideoOnSwitch = true
	a.settings.videoEnhanceEnabled = true
	t.Cleanup(a.closePlayerSession)
	client := dlna.NewClient(nil)
	if err := client.SetAVTransportURI(t.Context(), control, stream, "demo-a"); err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
	attach := func(vp *ui.VideoPlayer) {
		a.attachVideoPlayer(vp, nil, nil, nil, stream, "", nil, "", false, false, a.player.loadReqID)
	}
	attach(newRound27Video(t, &round46VideoDecoder{}))
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 650)
	check := func(stage string, pos, dur time.Duration) {
		t.Helper()
		info, err := client.GetPositionInfo(t.Context(), control)
		if err != nil || info.RelTime != pos || info.TrackDuration != dur || a.player.playing {
			t.Fatalf("%s: position=%+v error=%v playing=%t, want %s of %s, stopped", stage, info, err, a.player.playing, pos, dur)
		}
	}
	check("prepared", 0, round46Duration)
	a.seekPlayerTo(round46Seek, round46Duration)
	check("seek to 12s", round46Seek, round46Duration)
	view.Frame()
	slider, found := view.Find("播放进度")
	if !found {
		t.Fatal("playback seek slider missing")
	}
	view.ClickAt(slider.X+1, slider.Y+slider.H/2)
	check("scrub to 0s", 0, round46Duration)
	round46ToggleEnhance(t, view, "帧率增强（2x 倍帧）")
	if a.hasCurrentAttachedVideo() || !a.player.frameInterp {
		t.Fatal("frame interpolation did not reload the decoder")
	}
	check("waiting for replacement", 0, round46Duration)
	attach(newRound27Video(t, &round47UnknownDurationDecoder{}))
	check("replacement", 0, round46Duration)
	a.seekPlayerTo(round46Seek, a.effectivePlayerDuration())
	check("seek with replacement", round46Seek, round46Duration)
	if err := client.Stop(t.Context(), control); err != nil {
		t.Fatal(err)
	}
	check("SOAP Stop acknowledgment", 0, round46Duration)
	round23Await(t, work)()
	check("SOAP Stop applied", 0, round46Duration)
	if err := client.SetAVTransportURI(t.Context(), control, origin.URL+"/demo-b.mp4", "demo-b"); err != nil {
		t.Fatal(err)
	}
	check("new track before attachment", 0, 0)
	round23Await(t, work)()
	check("new track after load starts", 0, 0)
}

func TestRound49BatchSplitFusionKeepsFavoritesAndHistoryDistinct(t *testing.T) {
	const video = "http://127.0.0.1/demo-a.mp4"
	const audioB, audioC = "http://127.0.0.1/demo-b.aac", "http://127.0.0.1/demo-c.aac"
	text := fmt.Sprintf("#EXTM3U\n#EXTINF:-1 is-fusion=\"1\" fusion-audio=%q,demo-a\n%s\n"+
		"#EXTINF:-1 fusion-video=%q fusion-audio=%q,demo-a\n%s\n", audioB, video, video, audioC, video)
	parsed, err := m3u.ParseString(text)
	if err != nil || len(parsed.Channels) != 2 || parsed.Channels[0].Key() == parsed.Channels[1].Key() {
		t.Fatalf("parse split Fusion: %+v, error=%v", parsed, err)
	}
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	cfg := &model.Config{ID: "demo-a", Type: model.ConfigTypeBlank, Title: "demo-a"}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.openAddChannelModal(cfg.ID)
	a.chFormBatchText = text
	a.submitBatchChannelsAsync()
	for a.channelModalBusy {
		round23Await(t, work)()
	}
	cfg = a.findConfigByID(cfg.ID)
	if a.channelFormError != "" || len(cfg.Channels) != 2 {
		t.Fatalf("batch import left %d channels: %s", len(cfg.Channels), a.channelFormError)
	}
	saved, err := a.store.ListConfigs()
	if err != nil || len(saved) != 1 || len(saved[0].Channels) != 2 {
		t.Fatalf("SQLite config = %+v, %v", saved, err)
	}
	ordinary := model.Channel{model.KeyName: "demo-a", model.KeyURL: video}
	var keys [2]string
	var progressIDs [2]string
	for i, audio := range []string{audioB, audioC} {
		ch := cfg.Channels[i]
		key := parsed.Channels[i].Key()
		keys[i] = key
		if ch.FusionIdentity() != "fusion:"+video+"\x00"+audio || ch.Key() != key ||
			ch[model.KeyChannelKey] != key || saved[0].Channels[i][model.KeyChannelKey] != key {
			t.Fatalf("channel for %s lost its key: config=%v SQLite=%v", audio, ch, saved[0].Channels[i])
		}
		stale := ch.Clone()
		stale[model.KeyChannelKey] = ordinary.Key()
		if stale.Key() != key {
			t.Fatal("a cached video-only key shadowed the split Fusion pair")
		}
		stale.EnsureKey()
		if stale[model.KeyChannelKey] != key || stale.RecomputeKey() != key {
			t.Fatal("EnsureKey or RecomputeKey lost split Fusion identity")
		}
		a.openChannelInPlayerWithAutoplay(cfg.ID, ch, cfg.Channels, nil, i, false)
		progressIDs[i], _ = a.currentPlaybackProgressID()
	}
	t.Cleanup(a.closePlayerSession)
	if keys[0] == keys[1] || progressIDs[0] == progressIDs[1] || cfg.Channels[0].EntryID() == cfg.Channels[1].EntryID() {
		t.Fatalf("identities collided: channel keys=%q, progress IDs=%q", keys, progressIDs)
	}

	checkFavorites := func(wantA, wantB bool) {
		t.Helper()
		favorites, err := a.store.ListFavorites()
		if err != nil {
			t.Fatal(err)
		}
		persisted := make(map[string]bool, len(favorites))
		for _, favorite := range favorites {
			persisted[favorite.Key] = true
		}
		for i, want := range []bool{wantA, wantB} {
			if a.isChannelFavorited(cfg, cfg.Channels[i]) != want || persisted[keys[i]] != want {
				t.Fatalf("favorite %d: SQLite=%v app=%v, want %t", i, persisted, a.favoriteKeys, want)
			}
		}
	}
	for _, step := range []struct {
		index        int
		wantA, wantB bool
	}{{0, true, false}, {1, true, true}, {0, false, true}, {1, false, false}} {
		if err := a.toggleFavorite(cfg.Channels[step.index]); err != nil {
			t.Fatal(err)
		}
		checkFavorites(step.wantA, step.wantB)
	}
	history, err := a.store.ListRecentlyPlayed(10)
	if err != nil || len(history) != 2 || len(a.recentPlayed) != 2 ||
		history[0].Key != keys[1] || history[1].Key != keys[0] ||
		history[0].Channel[model.KeyFusionAudio] != audioC || history[1].Channel[model.KeyFusionAudio] != audioB {
		t.Fatalf("recently played = %+v, app=%+v, error=%v", history, a.recentPlayed, err)
	}
}

func TestRound49LegacySplitFusionHistoryKeepsTheAudioIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo-a.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	ordinary := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.mp4"}
	ordinary.EnsureKey()
	fusion := ordinary.Clone()
	fusion[model.KeyIsFusion] = "1"
	fusion[model.KeyFusionAudio] = "http://127.0.0.1/demo-b.aac"
	legacy, err := json.Marshal(fusion)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.Exec(
		"INSERT INTO recently_play (key, config_id, channel_json, seq, played_at) VALUES (?, ?, ?, 5, 5)",
		ordinary.Key(), "demo-a", string(legacy),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.RecordRecentlyPlayed("demo-a", ordinary, 10); err != nil {
		t.Fatal(err)
	}
	history, err := st.ListRecentlyPlayed(10)
	if err != nil || len(history) != 2 || history[0].Key != ordinary.Key() ||
		history[1].Key != fusion.Key() || history[1].Channel[model.KeyChannelKey] != fusion.Key() ||
		history[1].Seq != 5 || history[1].PlayedAt.Unix() != 5 {
		t.Fatalf("legacy history = %+v, %v", history, err)
	}
	if err := st.RecordRecentlyPlayed("demo-a", fusion, 10); err != nil {
		t.Fatal(err)
	}
	history, err = st.ListRecentlyPlayed(10)
	if err != nil || len(history) != 2 || history[0].Key != fusion.Key() || history[1].Key != ordinary.Key() {
		t.Fatalf("replayed history = %+v, %v", history, err)
	}
}

func TestRound49SplitFusionAudioFailureStopsBothTracks(t *testing.T) {
	path := round48MakeMP4(t, "3")
	videoLocal := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
	audioMissing := (&url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(filepath.Dir(path), "demo-missing.aac"))}).String()
	origin := httptest.NewServer(http.FileServer(http.Dir(filepath.Dir(path))))
	t.Cleanup(origin.Close)
	videoHTTP := origin.URL + "/demo-a.mp4"
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	audioUnreachable := "http://" + listener.Addr().String() + "/demo-b.aac"
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	audioOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "demo-b")
	}))
	t.Cleanup(audioOrigin.Close)

	for _, tc := range []struct {
		name, video, audio, message string
		openError, alternate        bool
	}{
		{"missing local file", videoLocal, audioMissing, "融合音轨启动失败", false, false},
		{"unreachable HTTP audio", videoHTTP, audioUnreachable, "融合音轨启动失败", false, false},
		{"native audio open fails", videoHTTP, audioOrigin.URL + "/demo-b.aac", "融合音轨打开失败", true, false},
		{"alternate route", videoHTTP, audioUnreachable, "融合音轨启动失败", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := player.NewRelayServer(false)
			t.Cleanup(func() { _ = relay.Close() })
			work := make(chan func(), 16)
			var opened []string
			a := &app{
				appCtx: t.Context(), enableAutoProbes: true, relaySrv: relay,
				dispatchFn: func(fn func()) { work <- fn },
				testOpenVideoURL: func(target string) (*ui.VideoPlayer, error) {
					opened = append(opened, target)
					if tc.openError && len(opened) == 2 {
						return nil, errors.New("demo-b decoder refused the audio stream")
					}
					return newTestVideoPlayer(t), nil
				},
			}
			t.Cleanup(a.closePlayerSession)
			a.settings.defaultPlayer = "系统播放器"
			a.settings.playTimeout = 2
			ch := model.Channel{
				model.KeyName: "demo-a", model.KeyURL: tc.video,
				model.KeyFusionVideo: tc.video, model.KeyFusionAudio: tc.audio,
			}
			if tc.alternate {
				ch.SetSubChannels([]model.Channel{{model.KeyName: "demo-c", model.KeyURL: origin.URL + "/demo-c.mp4"}})
			}
			a.openChannelInPlayerWithAutoplay("", ch, nil, nil, 0, false)
			for a.player.loading {
				round23Await(t, work)()
			}
			if tc.alternate {
				if a.player.activeRoute != 1 || a.player.loadErr != "" || !a.hasCurrentAttachedVideo() ||
					a.player.relaySess == nil || a.player.relaySess.OriginalURL != origin.URL+"/demo-c.mp4" || len(opened) != 1 {
					t.Fatalf("alternate route was not attached: route=%d error=%q opened=%q", a.player.activeRoute, a.player.loadErr, opened)
				}
				return
			}
			if !strings.Contains(a.player.loadErr, tc.message) || !strings.Contains(a.player.statusHint, tc.message) ||
				!a.player.failoverHandled || a.player.video != nil || a.player.fusionAudioVideo != nil ||
				a.player.relaySess != nil || a.player.fusionAudioRelaySess != nil {
				t.Fatalf("audio failure left playback attached or unreported: opened=%q error=%q status=%q",
					opened, a.player.loadErr, a.player.statusHint)
			}
			if tc.openError {
				if len(opened) != 2 {
					t.Fatalf("native open calls = %q", opened)
				}
				for _, target := range opened {
					resp, err := origin.Client().Get(target)
					if err != nil {
						t.Fatal(err)
					}
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusNotFound {
						t.Fatalf("failed playback relay stayed active: HTTP %d", resp.StatusCode)
					}
				}
			} else if len(opened) != 0 {
				t.Fatalf("native player opened after audio relay startup failed: %q", opened)
			}
		})
	}
}
