package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/preview"
	"kankan/internal/store"
)

func TestRound48EnhancementRestartsAtZeroKeepDuration(t *testing.T) {
	path := round48MakeMP4(t, "30")
	ffprobe := player.FindFFprobe("")
	if ffprobe == "" {
		t.Skip("FFprobe is required to verify the fixture duration")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "30.000000" {
		t.Fatalf("fixture duration = %q, %v, want 30 seconds", out, err)
	}
	origin := httptest.NewServer(http.FileServer(http.Dir(filepath.Dir(path))))
	t.Cleanup(origin.Close)
	stream := origin.URL + "/demo-a.mp4"

	for _, tc := range []struct {
		name     string
		received bool
		bookmark bool
	}{
		{name: "ordinary with progress disabled"},
		{name: "DLNA receiver", received: true},
		{name: "ordinary with old SQLite bookmark", bookmark: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "demo-a.db")
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			db, err := sql.Open("sqlite3", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if _, err := db.Exec(`
				CREATE TABLE demo_writes (operation TEXT);
				CREATE TRIGGER demo_insert AFTER INSERT ON playback_progress
				BEGIN INSERT INTO demo_writes VALUES ('insert'); END;
				CREATE TRIGGER demo_update AFTER UPDATE ON playback_progress
				BEGIN INSERT INTO demo_writes VALUES ('update'); END;
				CREATE TRIGGER demo_delete AFTER DELETE ON playback_progress
				BEGIN INSERT INTO demo_writes VALUES ('delete'); END;
			`); err != nil {
				t.Fatal(err)
			}
			if tc.bookmark {
				if err := st.SavePlaybackProgress(model.PlaybackProgress{
					ID: "net:" + stream, Kind: "network", PositionSec: round46Seek.Seconds(),
					DurationSec: round46Duration.Seconds(), UpdatedAt: time.Now(),
				}); err != nil {
					t.Fatal(err)
				}
				// Simulate a checkpoint that remains in SQLite after scrubbing to zero.
				if _, err := db.Exec(`
					CREATE TRIGGER demo_keep_checkpoint BEFORE DELETE ON playback_progress
					BEGIN SELECT RAISE(IGNORE); END;
					DELETE FROM demo_writes;
				`); err != nil {
					t.Fatal(err)
				}
			}
			a := &app{disableVideoOpen: true}
			client := dlna.NewClient(nil)
			var control string
			var work <-chan func()
			if tc.received {
				a, control, work = round26Receiver(t)
				for _, receive := range []func() error{
					func() error { return client.SetAVTransportURI(t.Context(), control, stream, "demo-a") },
					func() error { return client.Play(t.Context(), control) },
					func() error { return client.Pause(t.Context(), control) },
				} {
					if err := receive(); err != nil {
						t.Fatal(err)
					}
					round23Await(t, work)()
				}
			}
			a.appCtx = t.Context()
			a.store = st
			a.settings.language = "简体中文"
			a.settings.recordPlaybackProgress = tc.bookmark
			a.settings.clearVideoOnSwitch = true
			a.settings.videoEnhanceEnabled = true
			if !tc.received {
				ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: stream}
				a.openChannelInPlayerWithAutoplay("", ch, nil, nil, 0, false)
			}
			t.Cleanup(a.closePlayerSession)
			attach := func(vp *ui.VideoPlayer) {
				a.attachVideoPlayer(vp, nil, nil, nil, path, "", nil, "", false, false, a.player.loadReqID)
			}
			attach(newRound27Video(t, &round46VideoDecoder{}))
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
			if !tc.bookmark {
				a.seekPlayerTo(round46Seek, round46Duration)
			}
			view.Frame()
			round46CheckPosition(t, a, round46Seek)
			slider, found := view.Find("播放进度")
			if !found {
				t.Fatal("playback slider missing before scrubbing")
			}
			view.ClickAt(slider.X+1, slider.Y+slider.H/2)

			checkZero := func(stage string) {
				t.Helper()
				view.Frame()
				if got := a.currentPlayerPosition(); got != 0 || a.player.seekPos != 0 ||
					a.player.knownDuration != round46Duration || !a.isCurrentMediaFinite(0) {
					t.Fatalf("%s: position=%s, slider=%v, duration=%s", stage, got, a.player.seekPos, a.player.knownDuration)
				}
				if _, found := view.Find("播放进度"); !found {
					t.Fatalf("%s: playback slider is missing", stage)
				}
				if tc.received {
					info, err := client.GetPositionInfo(t.Context(), control)
					if err != nil || info.RelTime != 0 || info.TrackDuration != round46Duration {
						t.Fatalf("%s: DLNA position = %+v, %v, want 0s of 30s", stage, info, err)
					}
				}
			}
			checkZero("after scrubbing")
			for _, toggle := range []struct {
				name    string
				enabled *bool
			}{
				{"帧率增强（2x 倍帧）", &a.player.frameInterp},
				{"画质增强 (反交错/硬件超分)", &a.player.qualityEnhance},
			} {
				reqID := a.player.loadReqID
				round46ToggleEnhance(t, view, toggle.name)
				if !*toggle.enabled || a.player.loadReqID == reqID || a.player.pendingSeek != nil ||
					a.player.video != nil || !a.player.appliedResume || a.player.resumeSec != 0 {
					t.Fatalf("%s: restart state has video=%t, pending seek=%+v, applied resume=%t, resume=%v",
						toggle.name, a.player.video != nil, a.player.pendingSeek, a.player.appliedResume, a.player.resumeSec)
				}
				checkZero(toggle.name + " before attachment")
				replacement := newRound27Video(t, &round47UnknownDurationDecoder{})
				attach(replacement)
				if replacement.Duration() != 0 || replacement.Position() != 0 {
					t.Fatalf("%s: replacement duration=%s, position=%s", toggle.name, replacement.Duration(), replacement.Position())
				}
				checkZero(toggle.name + " after attachment")
			}
			if tc.bookmark {
				attach(newRound27Video(t, &round46VideoDecoder{}))
				checkZero("after duration becomes available")
				if saved, ok, err := st.GetPlaybackProgress("net:" + stream); err != nil || !ok || saved.PositionSec != 12 {
					t.Fatalf("stale SQLite checkpoint = %+v, found=%t, error=%v", saved, ok, err)
				}
			}
			if tc.received {
				a.restartPlayerPlayback()
				if err := client.Seek(t.Context(), control, round46Seek); err != nil {
					t.Fatal(err)
				}
				for a.dlnaPendingSeek == nil {
					round23Await(t, work)()
				}
				a.restartPlayerPlayback()
				if seek := a.player.pendingSeek; seek == nil || seek.target != round46Seek ||
					seek.duration != round46Duration || a.player.seekPos != 0.4 {
					t.Fatalf("DLNA seek across restart = %+v, slider=%v", seek, a.player.seekPos)
				}
				attach(newRound27Video(t, &round47UnknownDurationDecoder{}))
				info, err := client.GetPositionInfo(t.Context(), control)
				if err != nil || info.RelTime != round46Seek || info.TrackDuration != round46Duration {
					t.Fatalf("DLNA pending seek position = %+v, %v, want 12s of 30s", info, err)
				}
			}

			live := model.Channel{model.KeyName: "demo-b", model.KeyURL: origin.URL + "/demo-b.m3u8"}
			a.openChannelInPlayerWithAutoplay("", live, nil, nil, 0, false)
			attach(newRound27Video(t, &round47UnknownDurationDecoder{}))
			view.Frame()
			if _, found := view.Find("播放进度"); found || a.player.knownDuration != 0 || a.isCurrentMediaFinite(0) {
				t.Fatalf("live stream inherited seek slider=%t, duration=%s", found, a.player.knownDuration)
			}
			var writes int
			if err := db.QueryRow("SELECT count(*) FROM demo_writes").Scan(&writes); writes != 0 || err != nil {
				t.Fatalf("progress writes = %d, %v, want zero", writes, err)
			}
		})
	}
}

func TestRound48KnownDurationClearsOnRouteLookbackAndClose(t *testing.T) {
	const base = "http://127.0.0.1/"
	route := model.Channel{model.KeyName: "demo-b", model.KeyURL: base + "demo-b.m3u8",
		model.KeyCatchupSource: base + "demo-b.mp4"}
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: base + "demo-a.mp4"}
	ch.SetSubChannels([]model.Channel{route})
	a := &app{disableVideoOpen: true, appCtx: t.Context()}
	t.Cleanup(a.closePlayerSession)
	a.openChannelInPlayerWithAutoplay("", ch, nil, nil, 0, false)
	attach := func() {
		a.attachVideoPlayer(newRound27Video(t, &round46VideoDecoder{}), nil, nil, nil,
			filepath.Join(t.TempDir(), "demo-a.mp4"), "", nil, "", false, false, a.player.loadReqID)
		if a.player.knownDuration != round46Duration {
			t.Fatalf("attached duration = %s", a.player.knownDuration)
		}
	}
	cleared := func(stage string) {
		t.Helper()
		if a.player.knownDuration != 0 || a.player.pendingSeek != nil {
			t.Fatalf("%s retained duration=%s, seek=%+v", stage, a.player.knownDuration, a.player.pendingSeek)
		}
	}

	attach()
	a.handlePlaybackFailure(a.player.loadReqID)
	if a.activePlayerURL() != route.URL() {
		t.Fatalf("active route = %q, want %q", a.activePlayerURL(), route.URL())
	}
	cleared("route switch")
	attach()
	start := time.Unix(1795860000, 0)
	a.startCatchupPlayback(epg.Programme{Title: "demo-b", Start: start, Stop: start.Add(time.Hour)})
	if a.player.lookback == nil {
		t.Fatal("lookback did not start")
	}
	cleared("lookback entry")
	attach()
	a.exitCatchupToLive()
	cleared("lookback exit")
	attach()
	a.closePlayerSession()
	cleared("session close")
}

func TestRound48SplitFusionExternalPlayback(t *testing.T) {
	const catchup = "http://127.0.0.1/demo-c.mp4"
	for _, scheme := range []string{"http://127.0.0.1/", "file:///"} {
		for _, declaration := range []string{model.KeyIsFusion, model.KeyFusionVideo} {
			t.Run(scheme+declaration, func(t *testing.T) {
				ch := model.Channel{
					model.KeyName: "demo-a", model.KeyURL: scheme + "demo-a.mp4",
					model.KeyFusionAudio: " " + scheme + "demo-b.aac" + " ",
				}
				if declaration == model.KeyIsFusion {
					ch[declaration] = " 1 "
				} else {
					ch[declaration] = " " + ch.URL() + " "
				}
				type handoff struct {
					kind   player.ExternalPlayerKind
					target string
				}
				var calls []handoff
				a := &app{
					disableVideoOpen: true,
					dispatchFn:       func(fn func()) { fn() },
					testLaunchExternalPlayer: func(kind player.ExternalPlayerKind, target string) error {
						calls = append(calls, handoff{kind, target})
						return nil
					},
				}
				a.player.channel = ch
				for _, kind := range []player.ExternalPlayerKind{player.ExternalIINA, player.ExternalVLC} {
					for _, launch := range []func(){
						func() { a.launchChannelInExternal("", ch, kind) },
						func() { a.launchCurrentInExternal(kind) },
					} {
						a.pendingToasts = nil
						launch()
						if len(calls) != 0 || len(a.recentPlayed) != 0 || len(a.pendingToasts) != 1 ||
							a.pendingToasts[0].Type != "error" || !strings.Contains(a.pendingToasts[0].Title, "独立音视频流") {
							t.Fatalf("blocked %s handoff: calls=%v history=%v notices=%v", kind, calls, a.recentPlayed, a.pendingToasts)
						}
					}
				}
				opened := 0
				a.openPlayerFn = func() { opened++ }
				a.settings.defaultPlayer = "IINA"
				a.pendingToasts = nil
				a.openChannelInPlayerWithAutoplay("", ch, nil, nil, 0, false)
				if len(calls) != 0 || opened != 1 || !a.player.sessionActive || a.activePlayerURL() != ch.URL() ||
					len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != "info" ||
					!strings.Contains(a.pendingToasts[0].Title, "内置播放器") {
					t.Fatalf("built-in fallback: calls=%v opened=%d active=%t notices=%v", calls, opened, a.player.sessionActive, a.pendingToasts)
				}

				a.player.lookback = &player.LookBackSession{CatchupURL: catchup}
				a.launchCurrentInExternal(player.ExternalVLC)
				if len(calls) != 1 || calls[0] != (handoff{player.ExternalVLC, catchup}) {
					t.Fatalf("lookback handoff = %v, want VLC for %s", calls, catchup)
				}
				a.closePlayerSession()

				ordinary := model.Channel{model.KeyName: "demo-b", model.KeyURL: catchup, model.KeyIsFusion: "1"}
				a.openChannelInPlayerWithAutoplay("", ordinary, nil, nil, 0, false)
				if len(calls) != 2 || calls[1] != (handoff{player.ExternalIINA, catchup}) || opened != 1 {
					t.Fatalf("ordinary handoff = %v, built-in opens=%d", calls, opened)
				}
			})
		}
	}
}

func TestRound48LocalFusionFallbackAttachesBothTracks(t *testing.T) {
	videoPath := round48MakeMP4(t, "3")
	audioPath := filepath.Join(filepath.Dir(videoPath), "demo-b.aac")
	round48FFmpeg(t, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=3", "-c:a", "aac", audioPath)
	fileURL := func(path string) string {
		return (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}).String()
	}
	ch := model.Channel{
		model.KeyName: "demo-a", model.KeyURL: fileURL(videoPath),
		model.KeyFusionVideo: fileURL(videoPath), model.KeyFusionAudio: fileURL(audioPath),
	}
	relay := player.NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	work := make(chan func(), 8)
	var opened []string
	a := &app{
		appCtx: t.Context(), enableAutoProbes: true, relaySrv: relay,
		dispatchFn: func(fn func()) { work <- fn },
		testLaunchExternalPlayer: func(player.ExternalPlayerKind, string) error {
			t.Fatal("split local Fusion attempted an external handoff")
			return nil
		},
		testOpenVideoURL: func(target string) (*ui.VideoPlayer, error) {
			opened = append(opened, target)
			return newTestVideoPlayer(t), nil
		},
	}
	t.Cleanup(a.closePlayerSession)
	a.settings.defaultPlayer = "IINA"
	a.openChannelInPlayerWithAutoplay("", ch, nil, nil, 0, false)
	select {
	case apply := <-work:
		apply()
	case <-time.After(12 * time.Second):
		t.Fatal("Fusion relays did not start")
	}
	if a.player.loadErr != "" || len(opened) != 2 || opened[0] == opened[1] ||
		a.player.fusionEngine == nil || a.player.fusionAudioVideo == nil || a.player.fusionAudioRelaySess == nil {
		t.Fatalf("Fusion fallback did not attach both tracks: opened=%q, load error=%q, status=%q",
			opened, a.player.loadErr, a.player.statusHint)
	}
	if got := a.player.fusionAudioRelaySess.OriginalURL; got != audioPath {
		t.Fatalf("audio relay input = %q, want %q", got, audioPath)
	}
}

func round48MakeMP4(t *testing.T, seconds string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "demo-a.mp4")
	round48FFmpeg(t, "-f", "lavfi", "-i", "color=c=blue:s=32x24:r=2", "-t", seconds,
		"-c:v", "mpeg4", "-movflags", "+faststart", path)
	return path
}

func round48FFmpeg(t *testing.T, args ...string) {
	t.Helper()
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required to generate the media fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, ffmpeg, append([]string{"-nostdin", "-v", "error"}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("generate media: %v\n%s", err, out)
	}
}
