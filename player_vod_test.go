package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

type zeroDurationVODDecoder struct{ round58SplitDecoder }

func (*zeroDurationVODDecoder) Duration() time.Duration { return 0 }

func (d *zeroDurationVODDecoder) Seek(pos time.Duration) (time.Duration, error) {
	d.sent = false
	return pos, nil
}

func testVODPlayer(t *testing.T) *app {
	t.Helper()
	a := newTestAppWithStore(t)
	a.player.channel = model.Channel{
		model.KeyName:             "VOD",
		model.KeyURL:              "https://example.test/video",
		model.KeyMediaMode:        "vod",
		model.KeyMediaDurationSec: "185",
	}
	a.player.knownDuration = a.player.channel.MediaDuration()
	a.player.playing = true
	a.player.loadReqID = 1
	a.player.statusHint = ""
	return a
}

func TestPlayerVODProgressUsesPageDurationForSaveAndResume(t *testing.T) {
	for _, native := range []bool{false, true} {
		name := "relay"
		if native {
			name = "native"
		}
		t.Run(name, func(t *testing.T) {
			a := testVODPlayer(t)
			var seekPosition func() time.Duration
			if native {
				surf := newFakeNativePlayerSurface(backendKindAppleplayer)
				a.player.nativeSurf, a.player.nativeActive = surf, true
				a.player.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 33}
				seekPosition = func() time.Duration { return time.Duration(surf.seekPos * float64(time.Second)) }
			} else {
				vp, err := ui.NewVideoPlayer(&zeroDurationVODDecoder{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(vp.Close)
				vp.Seek(33 * time.Second)
				a.player.video, a.player.videoReqID = vp, a.player.loadReqID
				seekPosition = vp.Position
			}
			a.saveActivePlaybackProgress()
			id, _ := a.currentPlaybackProgressID()
			saved, ok := readPlaybackProgress(a.store, id, "", nil)
			if !ok || saved.PositionSec != 33 || saved.DurationSec != 185 {
				t.Fatalf("saved progress = %+v (found=%v)", saved, ok)
			}
			a.player.resumeSec = saved.PositionSec
			a.player.nativeSnap.PositionSec = 0
			if a.player.video != nil {
				a.player.video.Seek(0)
			}
			ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
			if got := seekPosition(); got != 33*time.Second || !a.player.appliedResume {
				t.Fatalf("resume seek = %v, applied = %v", got, a.player.appliedResume)
			}
		})
	}
}

func TestPlayerVODSeekClearsWithZeroDecoderDuration(t *testing.T) {
	for _, backend := range []string{"relay", "native"} {
		t.Run(backend, func(t *testing.T) {
			a := testVODPlayer(t)
			const target = 42 * time.Second
			if backend == "relay" {
				vp, err := ui.NewVideoPlayer(&zeroDurationVODDecoder{})
				if err != nil {
					t.Fatal(err)
				}
				a.player.video, a.player.videoReqID = vp, a.player.loadReqID
			} else {
				a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
				a.player.nativeActive = true
				a.player.nativeSnap.State = "paused"
			}
			if got := a.activePlayerDuration(); got != 0 {
				t.Fatalf("fixture reports a decoder duration of %v", got)
			}
			a.queuePlayerSeek(target)
			a.applyPlayerSeek(a.player.pendingSeek, a.effectivePlayerDuration())
			if backend == "native" {
				a.player.nativeSnap.PositionSec = target.Seconds()
			}
			if got := a.currentPlayerPosition(); got != target || a.player.pendingSeek != nil {
				t.Fatalf("position = %v, pending seek = %+v, want %v and no pending seek", got, a.player.pendingSeek, target)
			}
			if got := a.effectivePlayerDuration(); got != 185*time.Second {
				t.Fatalf("duration after seek = %v, want 185s", got)
			}
		})
	}
}

func TestPlayerForwardSeekReleasesAtEarlierKeyframe(t *testing.T) {
	a := testVODPlayer(t)
	a.player.playing = false
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive = true
	a.player.nativeSnap = player.BackendSnapshot{State: "paused", PositionSec: 10}
	const target, keyframe = 120 * time.Second, 95 * time.Second
	a.player.subtitleMode = 1
	a.replacePlayerSubtitleCues([]subtitle.Cue{
		{Start: keyframe, End: keyframe + time.Second, Text: "Keyframe caption"},
		{Start: target, End: target + 3*time.Second, Text: "Pending target caption"},
	})
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	a.queuePlayerSeek(target)
	seek := a.player.pendingSeek
	a.applyPlayerSeek(seek, a.effectivePlayerDuration())
	if seek.needsApply || seek.appliedAt.IsZero() {
		t.Fatalf("applied seek has no grace deadline: %+v", seek)
	}

	seek.appliedAt = view.Now()
	if got := a.currentPlayerPositionAt(view.Now().Add(playerSeekKeyframeGrace)); got != target || a.player.pendingSeek != seek {
		t.Fatalf("stale pre-seek position replaced pending target: position=%v, seek=%+v", got, a.player.pendingSeek)
	}
	a.player.nativeSnap.PositionSec = keyframe.Seconds()
	view.Frame()
	view.Advance(playerSeekKeyframeGrace - time.Millisecond)
	if _, ok := view.Find("Pending target caption"); !ok || a.player.pendingSeek != seek {
		t.Fatal("seek settled before the grace period")
	}
	view.Advance(time.Millisecond)
	if got := a.currentPlayerPosition(); got != keyframe || a.player.pendingSeek != nil {
		t.Fatalf("position = %v, pending seek = %+v, want %v and no pending seek", got, a.player.pendingSeek, keyframe)
	}
	if got, want := a.player.seekPos, keyframe.Seconds()/185; got != want {
		t.Fatalf("progress after keyframe seek = %v, want %v", got, want)
	}
	if _, ok := view.Find("Keyframe caption"); !ok {
		t.Fatal("subtitles did not follow the keyframe")
	}
	a.player.nativeSnap.PositionSec++
	view.Frame()
	if got := a.currentPlayerPosition(); got != keyframe+time.Second {
		t.Fatalf("playhead after keyframe = %v, want %v", got, keyframe+time.Second)
	}
}

func TestPlayerRecentlyPlayedRecordsFusionWithoutPrimaryURL(t *testing.T) {
	a := newTestAppWithStore(t)
	channels := []model.Channel{
		{
			model.KeyName:        "First split stream",
			model.KeyFusionVideo: "https://example.test/first-video.m4s",
			model.KeyFusionAudio: "https://example.test/first-audio.m4s",
		},
		{
			model.KeyName:        "Second split stream",
			model.KeyFusionVideo: "https://example.test/second-video.m4s",
			model.KeyFusionAudio: "https://example.test/second-audio.m4s",
		},
	}
	a.openPlayerChannelBuiltin("", channels[0], channels, nil, 0, true, nil, false, playerStartPoint{})
	a.switchPlayerChannel(1, false)

	recents, err := a.store.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(recents) != 2 {
		t.Fatalf("opening and switching recorded %d entries, want 2: %+v", len(recents), recents)
	}
	for i, recent := range recents {
		want := channels[1-i]
		if recent.Channel[model.KeyFusionVideo] != want[model.KeyFusionVideo] || recent.Channel[model.KeyFusionAudio] != want[model.KeyFusionAudio] {
			t.Fatalf("recent %d = %v, want %v", i, recent.Channel, want)
		}
	}
}

func TestPlayerFusionAudioRecoveryKeepsVODPositionWithoutRecording(t *testing.T) {
	for _, relayExit := range []bool{false, true} {
		name := "decoder error"
		if relayExit {
			name = "FFmpeg exit"
		}
		t.Run(name, func(t *testing.T) {
			a := testVODPlayer(t)
			a.settings.recordPlaybackProgress = false
			a.settings.defaultPlayer = "自动 1"
			a.player.channel[model.KeyFusionVideo] = a.player.channel.URL()
			a.player.channel[model.KeyFusionAudio] = "https://example.test/audio"
			vp, err := ui.NewVideoPlayer(&zeroDurationVODDecoder{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(vp.Close)
			vp.Seek(63 * time.Second)
			reqID := a.player.loadReqID
			a.player.video, a.player.videoReqID = vp, reqID
			if relayExit {
				a.player.fusionAudioRelaySess = exitedFusionAudioRelay(t)
				ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
			} else {
				a.failFusionAudioPlayback(reqID, "融合音轨播放失败", errors.New("decoder failed"))
			}
			seek := a.player.pendingSeek
			if a.player.loadReqID == reqID || !a.player.triedEnhancedFallback || a.player.video != nil ||
				seek == nil || seek.target != 63*time.Second || seek.duration != 185*time.Second || !seek.needsApply {
				t.Fatalf("recovery seek = %+v, request %d -> %d, enhanced=%v", seek, reqID, a.player.loadReqID, a.player.triedEnhancedFallback)
			}
		})
	}
}

func exitedFusionAudioRelay(t *testing.T) *player.Session {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell as the FFmpeg subprocess")
	}
	dir := t.TempDir()
	tool := filepath.Join(dir, "ffmpeg")
	exitSignal := filepath.Join(dir, "exit")
	t.Setenv("KANKAN_TEST_AUDIO_EXIT", exitSignal)
	// Publish one segment so startup succeeds, then wait for the test to
	// signal the controlled process failure.
	script := `#!/bin/sh
for playlist; do :; done
printf audio > seg_00000.ts
printf '#EXTM3U\n#EXTINF:1,\nseg_00000.ts\n' > "$playlist"
while [ ! -f "$KANKAN_TEST_AUDIO_EXIT" ]; do sleep 0.01; done
exit 7
`
	if err := os.WriteFile(tool, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(dir, "audio.aac")
	if err := os.WriteFile(input, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	relay := player.NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sess, err := relay.StartSession(ctx, player.StreamOptions{
		URL: input, AllowLocalFile: true, ForceTransmux: true, TranscodeVideo: true, IsFinite: true, FFmpegPath: tool,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exitSignal, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for sess.ExitErr() == nil {
		select {
		case <-ctx.Done():
			t.Fatal("audio relay did not observe subprocess exit")
		case <-time.After(10 * time.Millisecond):
		}
	}
	return sess
}

func TestPlayerFusionASRUsesAudioPositionAndVideoTimeBase(t *testing.T) {
	a := testVODPlayer(t)
	a.player.fusionAudioVideo = &ui.VideoPlayer{}
	a.player.fusionEngine = player.NewFusionSyncEngine(nil, nil)
	a.player.fusionEngine.SetOffsetMs(750)
	at := 30 * time.Second
	audio, correction := a.liveASRPlaybackOffsets(at, true)
	if audio != 29250*time.Millisecond || correction != 750*time.Millisecond || audio+correction != at {
		t.Fatalf("capture starts at %v with subtitle clock correction %v", audio, correction)
	}
	audio, correction = a.liveASRPlaybackOffsets(200*time.Millisecond, true)
	if audio != 0 || correction != 200*time.Millisecond {
		t.Fatalf("clamped capture = %v, correction = %v", audio, correction)
	}
	audio, correction = a.liveASRPlaybackOffsets(0, false)
	if audio != 0 || correction != 0 {
		t.Fatalf("live capture should stay at the live edge: %v, %v", audio, correction)
	}
	a.player.fusionAudioVideo = nil
}

func TestPlayerSniffedVODSeekableAndNotMisclassifiedAsLive(t *testing.T) {
	t.Run("known duration shows seek slider and skips live label", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		a.settings.language = "简体中文"
		ch := model.Channel{
			model.KeyName:             "测试点播视频",
			model.KeyURL:              "https://cdn.example.test/video/tos/no-ext?mime_type=video_mp4",
			model.KeyMediaMode:        "vod",
			model.KeyMediaDurationSec: "185",
		}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.player.knownDuration = ch.MediaDuration()
		a.notePlayerInteraction()

		if !a.isCurrentMediaFinite(0) {
			t.Fatal("expected explicit VOD channel to report finite media")
		}
		if got := a.effectivePlayerDuration(); got != 185*time.Second {
			t.Fatalf("effectivePlayerDuration = %v, want 185s", got)
		}

		view := ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
		}, 960, 600)
		view.Frame()
		if !view.HasText("播放进度") {
			t.Fatalf("expected seek slider for sniffed VOD, texts=%q", view.Texts())
		}
		if view.HasText("LIVE") {
			t.Fatalf("sniffed VOD should not render LIVE badge, texts=%q", view.Texts())
		}
	})

	t.Run("unknown duration VOD shows 点播 instead of 直播 LIVE", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		a.settings.language = "简体中文"
		ch := model.Channel{
			model.KeyName:      "未知时长点播",
			model.KeyURL:       "https://cdn.example.test/video/tos/no-ext",
			model.KeyMediaMode: "vod",
		}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.notePlayerInteraction()

		if !a.isCurrentMediaFinite(0) {
			t.Fatal("expected explicit VOD channel without duration to still report finite")
		}

		view := ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
		}, 960, 600)
		view.Frame()
		if !view.HasText("点播") {
			t.Fatalf("expected 点播 badge before duration arrives, texts=%q", view.Texts())
		}
		if view.HasText("LIVE") {
			t.Fatalf("explicit VOD should not render LIVE badge, texts=%q", view.Texts())
		}
	})

	t.Run("explicit live channel remains live", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		a.settings.language = "简体中文"
		ch := model.Channel{
			model.KeyName:      "测试直播",
			model.KeyURL:       "https://cdn.example.test/live/index.m3u8",
			model.KeyMediaMode: "live",
		}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.notePlayerInteraction()

		if a.isCurrentMediaFinite(0) {
			t.Fatal("expected explicit live channel with zero duration not to report finite")
		}
		if nativeHLSProbeCandidate("https://cdn.example.test/vod/track.m4s") {
			t.Fatal("expected .m4s DASH track not to be probed as live HLS")
		}
	})

	t.Run("stable media-id keeps resume key across CDN signature rotation", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		ch1 := model.Channel{
			model.KeyName:        "B站分P",
			model.KeyURL:         "https://cdn.bilivideo.com/v1.m4s?deadline=100",
			model.KeyIsFusion:    "1",
			model.KeyFusionVideo: "https://cdn.bilivideo.com/v1.m4s?deadline=100",
			model.KeyFusionAudio: "https://cdn.bilivideo.com/a1.m4s?deadline=100",
			model.KeyMediaMode:   "vod",
			model.KeyMediaID:     "bilibili:BV1test:9981",
		}
		ch2 := model.Channel{
			model.KeyName:        "B站分P",
			model.KeyURL:         "https://cdn.bilivideo.com/v2.m4s?deadline=999",
			model.KeyIsFusion:    "1",
			model.KeyFusionVideo: "https://cdn.bilivideo.com/v2.m4s?deadline=999",
			model.KeyFusionAudio: "https://cdn.bilivideo.com/a2.m4s?deadline=999",
			model.KeyMediaMode:   "vod",
			model.KeyMediaID:     "bilibili:BV1test:9981",
		}
		a.player.channel = ch1
		id1, kind1 := a.currentPlaybackProgressID()
		a.player.channel = ch2
		id2, kind2 := a.currentPlaybackProgressID()
		if id1 == "" || id1 != id2 || kind1 != "network" || kind2 != "network" {
			t.Fatalf("expected identical stable media progress ID across CDN rotation: (%q,%q) vs (%q,%q)", id1, kind1, id2, kind2)
		}
	})
}

// seekRecordingSurface counts the seeks that reach the backend. A live load
// must produce zero of them; a finite load must reach the target.
type seekRecordingSurface struct {
	*fakeNativePlayerSurface
	mu    sync.Mutex
	seeks []float64
}

func (s *seekRecordingSurface) Seek(posSec float64) {
	s.mu.Lock()
	s.seeks = append(s.seeks, posSec)
	s.mu.Unlock()
	s.fakeNativePlayerSurface.Seek(posSec)
}

func (s *seekRecordingSurface) seekCalls() []float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]float64(nil), s.seeks...)
}

func newClassifiedNativeApp(t *testing.T, ch model.Channel, url string) (*app, *seekRecordingSurface) {
	t.Helper()
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	if ch != nil {
		ch.EnsureKey()
	}
	a.player.channel = ch
	a.player.playing = true
	a.player.loadReqID = 1
	inner := newFakeNativePlayerSurface(backendKindAppleplayer)
	inner.snapshot = player.BackendSnapshot{
		State: "playing", PositionSec: 12, DurationSec: 185, Width: 1280, Height: 720,
	}
	surf := &seekRecordingSurface{fakeNativePlayerSurface: inner}
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = inner.Snapshot()
	a.applyNativeLoadKind(a.playerExtra(), a.nativeLoadKindForOpen(player.StreamOptions{URL: url}))
	return a, surf
}

func (a *app) assertLiveDock(t *testing.T) {
	t.Helper()
	a.notePlayerInteraction()
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
	view.Frame()
	if !view.HasText("LIVE") {
		t.Fatalf("live stream did not render the LIVE badge, texts=%q", view.Texts())
	}
	if view.HasText("播放进度") {
		t.Fatalf("live stream rendered a seek slider, texts=%q", view.Texts())
	}
	for _, text := range view.Texts() {
		if strings.Contains(text, " / ") {
			t.Fatalf("live stream rendered a duration readout %q, texts=%q", text, view.Texts())
		}
	}
}

// TestPlayerLiveNativeLoadsStayLive covers a live stream whose libmpv duration
// (the sliding-window length) is positive: the dock must show LIVE, the
// timeline must stay absent, no backend seek may fire, and no snapshot may
// latch that window as the media length.
func TestPlayerLiveNativeLoadsStayLive(t *testing.T) {
	tests := []struct {
		name   string
		ch     model.Channel
		url    string
		config string
		setup  func(a *app)
	}{
		{
			name: "explicit live HLS",
			ch: model.Channel{
				model.KeyName:      "直播频道",
				model.KeyURL:       "https://cdn.example.test/live/index.m3u8",
				model.KeyMediaMode: "live",
			},
			url: "https://cdn.example.test/live/index.m3u8",
		},
		{
			name: "Xtream catalog live TS",
			ch: model.Channel{
				model.KeyName:     "IPTV TS",
				model.KeyURL:      "https://cdn.example.test/live/1001.ts",
				model.KeyStreamID: "1001",
			},
			url:    "https://cdn.example.test/live/1001.ts",
			config: "xtream-config",
			setup: func(a *app) {
				cfg := &model.Config{ID: "xtream-config", Type: model.ConfigTypeXtream}
				a.configs = append(a.configs, cfg)
				if a.configsByID != nil {
					a.configsByID[cfg.ID] = cfg
				}
			},
		},
		{
			name: "Stalker catalog live FLV",
			ch: model.Channel{
				model.KeyName:    "IPTV FLV",
				model.KeyURL:     "https://cdn.example.test/live/1002.flv",
				model.KeyStalkerCmd: "ffrt http://portal.test/ch/1002",
			},
			url: "https://cdn.example.test/live/1002.flv",
		},
		{
			name: "RTSP live transport outside catalog",
			ch: model.Channel{
				model.KeyName: "RTSP 直播",
				model.KeyURL:  "rtsp://cam.example.test/live/1",
			},
			url: "rtsp://cam.example.test/live/1",
		},
		{
			name: "UDP live transport outside catalog",
			ch: model.Channel{
				model.KeyName: "UDP 组播",
				model.KeyURL:  "udp://@239.1.1.1:5000",
			},
			url: "udp://@239.1.1.1:5000",
		},
		{
			name: "RTMP live transport outside catalog",
			ch: model.Channel{
				model.KeyName: "RTMP 直播",
				model.KeyURL:  "rtmp://live.example.test/app/stream",
			},
			url: "rtmp://live.example.test/app/stream",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, surf := newClassifiedNativeApp(t, tc.ch, tc.url)
			if tc.config != "" {
				a.player.configID = tc.config
				a.applyNativeLoadKind(a.playerExtra(), a.nativeLoadKindForOpen(player.StreamOptions{URL: tc.url}))
			}
			if tc.setup != nil {
				tc.setup(a)
				a.applyNativeLoadKind(a.playerExtra(), a.nativeLoadKindForOpen(player.StreamOptions{URL: tc.url}))
			}
			if !a.nativeOpenLiveStream(a.nativeLoadKind(), tc.url) {
				t.Fatalf("nativeOpenLiveStream() = false, want true")
			}
			if got := a.nativeLoadKind(); got != nativeLoadLive {
				t.Fatalf("nativeLoadKind() = %v, want live", got)
			}
			if got := a.effectivePlayerDuration(); got != 0 {
				t.Fatalf("effectivePlayerDuration() = %v, want 0 for a live stream", got)
			}
			if a.isCurrentMediaFinite(0) {
				t.Fatal("live stream reported finite")
			}
			// A saved checkpoint from an earlier play must never drive a resume.
			a.player.resumeSec = 120
			if got := a.resumeSavedPlayback(10*time.Second, 185*time.Second, true); got != 10*time.Second {
				t.Fatalf("resumeSavedPlayback moved a live playhead to %v", got)
			}
			// No seek — resume, restart or DLNA — may reach the backend.
			a.queuePlayerSeek(90 * time.Second)
			a.applyPlayerSeek(a.player.pendingSeek, a.effectivePlayerDuration())
			if seeks := surf.seekCalls(); len(seeks) != 0 {
				t.Fatalf("live stream forwarded seeks %v to the backend", seeks)
			}
			if a.player.pendingSeek != nil {
				t.Fatalf("live stream kept a pending seek: %+v", a.player.pendingSeek)
			}
			// A positive sliding-window duration must not latch as media length.
			a.applyNativeSnapshot(surf, a.player.loadReqID, player.BackendSnapshot{
				State: "playing", PositionSec: 20, DurationSec: 300, Width: 1280, Height: 720,
			})
			if a.player.knownDuration != 0 {
				t.Fatalf("live snapshot latched knownDuration = %v", a.player.knownDuration)
			}
			if got := a.effectivePlayerDuration(); got != 0 {
				t.Fatalf("duration after live snapshot = %v, want 0", got)
			}
			a.assertLiveDock(t)
		})
	}
}

// TestPlayerFiniteNativeLoadsKeepSeekbar covers the other half: every
// explicitly finite target, a probe-confirmed VOD playlist, and a DLNA handoff
// whose liveness probe failed all keep their timeline.
func TestPlayerFiniteNativeLoadsKeepSeekbar(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name  string
		ch    model.Channel
		url   string
		setup func(a *app)
	}{
		{
			name: "explicit VOD",
			ch: model.Channel{
				model.KeyName:             "点播",
				model.KeyURL:              "https://cdn.example.test/vod/movie.mp4",
				model.KeyMediaMode:        "vod",
				model.KeyMediaDurationSec: "185",
			},
			url: "https://cdn.example.test/vod/movie.mp4",
		},
		{
			name: "local file",
			ch: model.Channel{
				model.KeyName: "本地视频",
				model.KeyURL:  "https://cdn.example.test/anything",
			},
			url: "https://cdn.example.test/anything",
			setup: func(a *app) {
				a.player.isLocalFile = true
				a.player.localPath = "/media/movie.mkv"
			},
		},
		{
			name: "bounded catch-up",
			ch: model.Channel{
				model.KeyName:     "已结束回看",
				model.KeyURL:      "https://cdn.example.test/live/2001.ts",
				model.KeyStreamID: "2001",
			},
			url: "https://cdn.example.test/timeshift/2001.ts",
			setup: func(a *app) {
				a.player.lookback = &player.LookBackSession{
					ProgramStart: now.Add(-90 * time.Minute),
					ProgramEnd:   now.Add(-30 * time.Minute),
					CatchupURL:   "https://cdn.example.test/timeshift/2001.ts",
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, surf := newClassifiedNativeApp(t, tc.ch, tc.url)
			if tc.setup != nil {
				tc.setup(a)
				a.applyNativeLoadKind(a.playerExtra(), a.nativeLoadKindForOpen(player.StreamOptions{URL: tc.url}))
			}
			if got := a.nativeLoadKind(); got != nativeLoadFinite {
				t.Fatalf("nativeLoadKind() = %v, want finite", got)
			}
			if got := a.effectivePlayerDuration(); got != 185*time.Second {
				t.Fatalf("effectivePlayerDuration() = %v, want 185s", got)
			}
			if !a.isCurrentMediaFinite(0) {
				t.Fatal("finite stream reported live")
			}
			a.queuePlayerSeek(60 * time.Second)
			a.applyPlayerSeek(a.player.pendingSeek, a.effectivePlayerDuration())
			if seeks := surf.seekCalls(); len(seeks) != 1 || seeks[0] != 60 {
				t.Fatalf("finite stream seeks = %v, want one seek to 60s", seeks)
			}
			a.notePlayerInteraction()
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
			view.Frame()
			if !view.HasText("播放进度") {
				t.Fatalf("finite stream rendered no seek slider, texts=%q", view.Texts())
			}
			if view.HasText("LIVE") {
				t.Fatalf("finite stream rendered LIVE, texts=%q", view.Texts())
			}
		})
	}
}

// TestNativeHLSProbeClassifyTriState pins the probe contract that Fix 5 needs:
// only an explicit ENDLIST/VOD playlist is finite; a live media playlist is
// live; every failure is inconclusive rather than a VOD verdict.
func TestNativeHLSProbeClassifyTriState(t *testing.T) {
	const livePlaylist = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n"
	const vodPlaylist = "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n#EXT-X-ENDLIST\n"
	const masterLive = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\n/media.m3u8\n"
	tests := []struct {
		name   string
		status int
		body   string
		path   string
		want   nativeHLSProbeResult
	}{
		{name: "live media playlist", status: http.StatusOK, body: livePlaylist, path: "/live.m3u8", want: nativeHLSProbeLive},
		{name: "master playlist to live media playlist", status: http.StatusOK, body: masterLive, path: "/master.m3u8", want: nativeHLSProbeLive},
		{name: "ENDLIST playlist", status: http.StatusOK, body: vodPlaylist, path: "/vod.m3u8", want: nativeHLSProbeFinite},
		{name: "403", status: http.StatusForbidden, body: "forbidden", path: "/live.m3u8", want: nativeHLSProbeInconclusive},
		{name: "non HLS body", status: http.StatusOK, body: "not a playlist", path: "/live.m3u8", want: nativeHLSProbeInconclusive},
		{name: "static DASH MPD", status: http.StatusOK, body: `<?xml version="1.0"?><MPD type="static" mediaPresentationDuration="PT185S"></MPD>`, path: "/vod/stream.mpd", want: nativeHLSProbeFinite},
		{name: "default-static DASH MPD", status: http.StatusOK, body: `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"></MPD>`, path: "/vod/default.mpd", want: nativeHLSProbeFinite},
		{name: "dynamic DASH MPD", status: http.StatusOK, body: `<?xml version="1.0"?><MPD type="dynamic"></MPD>`, path: "/live/stream.mpd", want: nativeHLSProbeLive},
		{name: "bounded FLV recording on extensionless path", status: http.StatusOK, body: "FLV\x01\x05\x00\x00\x00\x09", path: "/vod/channel42", want: nativeHLSProbeFinite},
		{name: "raw MP4 ftyp magic on extensionless path", status: http.StatusOK, body: "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00", path: "/vod/clip42", want: nativeHLSProbeFinite},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.path == "/master.m3u8" && r.URL.Path == "/media.m3u8" {
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					_, _ = io.WriteString(w, livePlaylist)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			probe := nativeHLSProbe{client: srv.Client(), url: srv.URL + tc.path, ownedRelay: true}
			if got := probe.classify(t.Context()); got != tc.want {
				t.Fatalf("classify() = %v, want %v", got, tc.want)
			}
			// The legacy bool view keeps meaning "live", never "finite".
			if got := probe.isLive(t.Context()); got != (tc.want == nativeHLSProbeLive) {
				t.Fatalf("isLive() = %v for result %v", got, tc.want)
			}
		})
	}
}

// TestNativeHLSProbeResultDrivesClassification covers the probe callbacks: a
// live result hides the timeline and drops a queued seek, a finite result
// applies the deferred resume seek, and a failed probe keeps a live-shaped
// IPTV load live instead of turning it into a fake VOD seekbar.
func TestNativeHLSProbeResultDrivesClassification(t *testing.T) {
	const liveURL = "https://cdn.example.test/live/index.m3u8"

	t.Run("live result drops timeline and seek", func(t *testing.T) {
		a, surf := newClassifiedNativeApp(t, model.Channel{
			model.KeyName:     "IPTV",
			model.KeyURL:      liveURL,
			model.KeyStreamID: "3001",
		}, liveURL)
		a.playerExtra().nativeHLS = nativeHLSChecking
		a.player.knownDuration = 300 * time.Second
		a.queuePlayerSeek(90 * time.Second)
		a.applyNativeHLSProbeResult(surf, a.player.loadReqID, liveURL, nativeHLSProbeLive)
		if got := a.nativeLoadKind(); got != nativeLoadLive {
			t.Fatalf("nativeLoadKind() = %v, want live", got)
		}
		if a.player.knownDuration != 0 || a.player.pendingSeek != nil {
			t.Fatalf("live probe result kept knownDuration=%v seek=%+v", a.player.knownDuration, a.player.pendingSeek)
		}
		if seeks := surf.seekCalls(); len(seeks) != 0 {
			t.Fatalf("live probe result forwarded seeks %v", seeks)
		}
		if got := a.effectivePlayerDuration(); got != 0 {
			t.Fatalf("effectivePlayerDuration() = %v, want 0", got)
		}
	})

	t.Run("finite result applies the deferred seek", func(t *testing.T) {
		a, surf := newClassifiedNativeApp(t, model.Channel{
			model.KeyName:      "VOD HLS",
			model.KeyURL:       "https://cdn.example.test/vod/index.m3u8",
			model.KeyMediaMode: "vod",
		}, "https://cdn.example.test/vod/index.m3u8")
		a.playerExtra().nativeHLS = nativeHLSChecking
		a.player.nativeSnap.DurationSec = 185
		a.queuePlayerSeek(60 * time.Second)
		a.applyNativeHLSProbeResult(surf, a.player.loadReqID, "https://cdn.example.test/vod/index.m3u8", nativeHLSProbeFinite)
		if got := a.nativeLoadKind(); got != nativeLoadFinite {
			t.Fatalf("nativeLoadKind() = %v, want finite", got)
		}
		if seeks := surf.seekCalls(); len(seeks) != 1 || seeks[0] != 60 {
			t.Fatalf("finite probe result seeks = %v, want one seek to 60s", seeks)
		}
		if a.player.pendingSeek != nil && a.player.pendingSeek.needsApply {
			t.Fatalf("finite probe result left the seek unapplied: %+v", a.player.pendingSeek)
		}
	})

	t.Run("failed probe keeps a live IPTV channel live", func(t *testing.T) {
		a, surf := newClassifiedNativeApp(t, model.Channel{
			model.KeyName:     "IPTV HLS",
			model.KeyURL:      liveURL,
			model.KeyStreamID: "3002",
		}, liveURL)
		a.playerExtra().nativeHLS = nativeHLSChecking
		a.player.knownDuration = 300 * time.Second
		a.applyNativeHLSProbeResult(surf, a.player.loadReqID, liveURL, nativeHLSProbeInconclusive)
		if got := a.nativeLoadKind(); got != nativeLoadLive {
			t.Fatalf("inconclusive probe on an IPTV channel gave %v, want live", got)
		}
		if a.player.knownDuration != 0 {
			t.Fatalf("inconclusive probe kept knownDuration = %v", a.player.knownDuration)
		}
	})

	t.Run("failed probe on DLNA received media stays finite", func(t *testing.T) {
		dlnaURL := "https://cdn.example.test/cast/index.m3u8"
		a, surf := newClassifiedNativeApp(t, model.Channel{
			model.KeyName: "投屏",
			model.KeyURL:  dlnaURL,
		}, dlnaURL)
		a.player.isDLNAReceived = true
		a.playerExtra().nativeHLS = nativeHLSChecking
		a.applyNativeHLSProbeResult(surf, a.player.loadReqID, dlnaURL, nativeHLSProbeInconclusive)
		if got := a.nativeLoadKind(); got != nativeLoadFinite {
			t.Fatalf("inconclusive DLNA probe gave %v, want finite", got)
		}
	})

	t.Run("failed probe on an untyped QuickPlay clip stays finite", func(t *testing.T) {
		// A single address typed into Quick Play carries no catalog identity: a
		// failed probe must not invent a live stream and take its seekbar away.
		clipURL := "https://cdn.example.test/direct/stream"
		a, surf := newClassifiedNativeApp(t, model.Channel{
			model.KeyName: "快速播放",
			model.KeyURL:  clipURL,
		}, clipURL)
		a.playerExtra().nativeHLS = nativeHLSChecking
		a.applyNativeHLSProbeResult(surf, a.player.loadReqID, clipURL, nativeHLSProbeInconclusive)
		if got := a.nativeLoadKind(); got != nativeLoadFinite {
			t.Fatalf("inconclusive QuickPlay probe gave %v, want finite", got)
		}
	})

	t.Run("stale callback is ignored", func(t *testing.T) {
		a, surf := newClassifiedNativeApp(t, model.Channel{
			model.KeyName:     "IPTV",
			model.KeyURL:      liveURL,
			model.KeyStreamID: "3003",
		}, liveURL)
		a.playerExtra().nativeHLS = nativeHLSChecking
		stale := a.player.loadReqID
		a.player.loadReqID++
		a.applyNativeHLSProbeResult(surf, stale, liveURL, nativeHLSProbeLive)
		if got := a.playerExtra().nativeHLS; got != nativeHLSChecking {
			t.Fatalf("stale probe callback changed state to %v", got)
		}
	})
}

// TestPlayerLiveEOFReconnectClassification routes EOF through the same
// classification: a live window reconnects, a finite file does not, and a
// probe still in flight defers.
func TestPlayerLiveEOFReconnectClassification(t *testing.T) {
	tests := []struct {
		name  string
		state nativeHLSState
		want  bool
	}{
		{name: "live", state: nativeHLSLive, want: true},
		{name: "finite", state: nativeHLSFinite, want: false},
		{name: "checking", state: nativeHLSChecking, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newClassifiedNativeApp(t, model.Channel{
				model.KeyName:     "IPTV",
				model.KeyURL:      "https://cdn.example.test/live/index.m3u8",
				model.KeyStreamID: "4001",
			}, "https://cdn.example.test/live/index.m3u8")
			a.playerExtra().nativeHLS = tc.state
			a.player.nativeSnap = player.BackendSnapshot{State: "ended", PositionSec: 300, DurationSec: 300}
			if got := a.nativeLiveEOFReconnect(); got != tc.want {
				t.Fatalf("nativeLiveEOFReconnect() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestPlayerRollingCatchupKeepsDVRTimelineAndStartupBuffer pins the P1 rolling
// catch-up invariant: a live-following catch-up session (185s DVR window,
// playhead at 180s) keeps its duration, accepts seeks, hands over to live near
// the edge, and still opens with LiveStream=true for initial cache buffering.
func TestPlayerRollingCatchupKeepsDVRTimelineAndStartupBuffer(t *testing.T) {
	now := time.Now()
	ch := model.Channel{
		model.KeyName:     "回看窗口",
		model.KeyURL:      "https://cdn.example.test/live/1003.m3u8",
		model.KeyStreamID: "1003",
	}
	a, surf := newClassifiedNativeApp(t, ch, "https://cdn.example.test/timeshift/1003.m3u8")
	a.player.configID = "xtream-config"
	a.player.lookback = &player.LookBackSession{
		ProgramStart:        now.Add(-30 * time.Minute),
		ProgramEnd:          now.Add(10 * time.Second),
		CatchupURL:          "https://cdn.example.test/timeshift/1003.m3u8",
		FollowsLiveTimeline: true,
	}
	kind := a.nativeLoadKindForOpen(player.StreamOptions{URL: a.player.lookback.CatchupURL})
	a.applyNativeLoadKind(a.playerExtra(), kind)

	if kind != nativeLoadFinite {
		t.Fatalf("rolling catch-up nativeLoadKindForOpen() = %v, want finite DVR timeline", kind)
	}
	if !a.nativeOpenLiveStream(kind, a.player.lookback.CatchupURL) {
		t.Fatal("rolling catch-up nativeOpenLiveStream() = false, want true for startup buffering")
	}
	if got := a.effectivePlayerDuration(); got != 185*time.Second {
		t.Fatalf("rolling catch-up effectivePlayerDuration() = %v, want 185s", got)
	}
	if !a.isCurrentMediaFinite(0) {
		t.Fatal("rolling catch-up isCurrentMediaFinite(0) = false, want true")
	}
	a.queuePlayerSeek(120 * time.Second)
	a.applyPlayerSeek(a.player.pendingSeek, a.effectivePlayerDuration())
	if seeks := surf.seekCalls(); len(seeks) != 1 || seeks[0] != 120 {
		t.Fatalf("rolling catch-up seeks = %v, want [120]", seeks)
	}
	a.player.pendingSeek = nil
	if action := a.catchupNearEndAction(nil, 180*time.Second); action != player.LookBackNearEndLive {
		t.Fatalf("catchupNearEndAction(180s/185s) = %v, want LookBackNearEndLive", action)
	}
}

// TestPlayerPreOpenProbeSetsLiveStreamBeforeOpen verifies that ambiguous HTTP
// feeds opened through the native loopback proxy (the production Windows/Linux
// libmpv path) resolve LiveStream BEFORE openNativeSurfaceFromRequest while
// sharing the single upstream GET with playback (preserving single-use URLs),
// distinguishing bounded HTTP MPEG-TS recordings from unbounded live TS streams,
// and keeping timed-out probes eligible for post-open classification.
func TestPlayerPreOpenProbeSetsLiveStreamBeforeOpen(t *testing.T) {
	const liveHLS = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n"
	const vodHLS = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n#EXT-X-ENDLIST\n"
	const staticMPD = `<?xml version="1.0"?><MPD type="static" mediaPresentationDuration="PT185S"></MPD>`
	const dynamicMPD = `<?xml version="1.0"?><MPD type="dynamic"></MPD>`
	tsBytes := make([]byte, 564)
	tsBytes[0], tsBytes[188], tsBytes[376] = 0x47, 0x47, 0x47

	var singleUseHLSHits, singleUseTSHits atomic.Int32
	var slowThenLiveHits atomic.Int32

	writeChunkedTS := func(w http.ResponseWriter, r *http.Request, ct string) {
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write(tsBytes)
		if flusher != nil {
			flusher.Flush()
		}
		// Keep the chunked stream open briefly so Content-Length stays -1,
		// then finish cleanly when the client/playback finishes reading.
		select {
		case <-r.Context().Done():
		case <-time.After(150 * time.Millisecond):
			_, _ = w.Write(tsBytes)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, liveHLS)
		case "/vod.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, vodHLS)
		case "/single-use.m3u8":
			if singleUseHLSHits.Add(1) > 1 {
				w.WriteHeader(http.StatusGone)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, liveHLS)
		case "/single-use-live.ts":
			if singleUseTSHits.Add(1) > 1 {
				w.WriteHeader(http.StatusGone)
				return
			}
			writeChunkedTS(w, r, "video/mp2t")
		case "/live/123":
			writeChunkedTS(w, r, "video/mp2t")
		case "/live/rawts":
			writeChunkedTS(w, r, "application/octet-stream")
		case "/vod/recording.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(tsBytes)
		case "/vod/bounded-ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(tsBytes)
		case "/catalog/static.mpd":
			w.Header().Set("Content-Type", "application/dash+xml")
			_, _ = io.WriteString(w, staticMPD)
		case "/catalog/dynamic.mpd":
			w.Header().Set("Content-Type", "application/dash+xml")
			_, _ = io.WriteString(w, dynamicMPD)
		case "/catalog/nonhls":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "plain payload without live evidence")
		case "/flaky-live.m3u8":
			if slowThenLiveHits.Add(1) == 1 {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, liveHLS)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	tests := []struct {
		name           string
		path           string
		wantLiveStream bool
		wantKind       nativeLoadKind
		wantDur        time.Duration
	}{
		{name: "untyped M3U live HLS", path: "/live.m3u8", wantLiveStream: true, wantKind: nativeLoadLive, wantDur: 0},
		{name: "untyped M3U HLS VOD", path: "/vod.m3u8", wantLiveStream: false, wantKind: nativeLoadFinite, wantDur: 185 * time.Second},
		{name: "extensionless live video/mp2t", path: "/live/123", wantLiveStream: true, wantKind: nativeLoadLive, wantDur: 0},
		{name: "extensionless live raw TS magic", path: "/live/rawts", wantLiveStream: true, wantKind: nativeLoadLive, wantDur: 0},
		{name: "bounded HTTP .ts recording keeps timeline", path: "/vod/recording.ts", wantLiveStream: false, wantKind: nativeLoadFinite, wantDur: 185 * time.Second},
		{name: "bounded extensionless video/mp2t keeps timeline", path: "/vod/bounded-ts", wantLiveStream: false, wantKind: nativeLoadFinite, wantDur: 185 * time.Second},
		{name: "imported static DASH", path: "/catalog/static.mpd", wantLiveStream: false, wantKind: nativeLoadFinite, wantDur: 185 * time.Second},
		{name: "imported dynamic DASH", path: "/catalog/dynamic.mpd", wantLiveStream: true, wantKind: nativeLoadLive, wantDur: 0},
		{name: "catalog non-HLS without live evidence", path: "/catalog/nonhls", wantLiveStream: false, wantKind: nativeLoadUnknown, wantDur: 185 * time.Second},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newAppWithStore(openMemoryStore(t))
			defer a.shutdown()
			a.relaySrv = player.NewRelayServer(false)
			defer a.relaySrv.Close()
			a.settings.language = "简体中文"
			a.player.configID = "m3u-catalog"
			ch := model.Channel{
				model.KeyName: tc.name,
				model.KeyURL:  srv.URL + tc.path,
			}
			ch.EnsureKey()
			a.player.channel = ch
			a.player.playing = true
			a.player.loadReqID = 1
			fake := newFakeNativePlayerSurface(backendKindLibmpv)
			fake.snapshot = player.BackendSnapshot{State: "playing", PositionSec: 5, DurationSec: 185, Width: 1280, Height: 720}
			a.player.nativeSurf = fake

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts := player.StreamOptions{
				URL:                srv.URL + tc.path,
				HTTPClient:         srv.Client(),
				DisableSystemProxy: true,
			}
			if ok := a.startNativePlayerPlayback(ctx, cancel, 1, opts, "", nil); !ok {
				t.Fatalf("startNativePlayerPlayback() = false, want true")
			}
			if !fake.opened {
				t.Fatal("backend surface was not opened")
			}
			if fake.openReq.LiveStream != tc.wantLiveStream {
				t.Fatalf("openReq.LiveStream = %v, want %v", fake.openReq.LiveStream, tc.wantLiveStream)
			}
			if got := a.nativeLoadKind(); got != tc.wantKind {
				t.Fatalf("nativeLoadKind() = %v, want %v", got, tc.wantKind)
			}
			a.applyNativeSnapshot(fake, 1, fake.snapshot)
			if got := a.effectivePlayerDuration(); got != tc.wantDur {
				t.Fatalf("effectivePlayerDuration() = %v, want %v", got, tc.wantDur)
			}
		})
	}

	t.Run("single-use playlist URL serves 200 to playback with only one upstream GET", func(t *testing.T) {
		singleUseHLSHits.Store(0)
		a := newAppWithStore(openMemoryStore(t))
		defer a.shutdown()
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		a.settings.language = "简体中文"
		ch := model.Channel{model.KeyName: "Single-Use HLS", model.KeyURL: srv.URL + "/single-use.m3u8"}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.player.loadReqID = 2
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		a.player.nativeSurf = fake

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: srv.Client(), DisableSystemProxy: true}
		if !a.startNativePlayerPlayback(ctx, cancel, 2, opts, "", nil) {
			t.Fatal("startNativePlayerPlayback() failed")
		}
		if !fake.opened || !fake.openReq.LiveStream {
			t.Fatalf("opened=%v LiveStream=%v, want true/true", fake.opened, fake.openReq.LiveStream)
		}
		// Simulate the native player fetching its initial playlist from the proxy.
		resp, err := http.Get(fake.openReq.URL)
		if err != nil {
			t.Fatalf("playback GET failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "#EXTM3U") {
			t.Fatalf("playback GET = %d %q, want 200 #EXTM3U", resp.StatusCode, string(body))
		}
		if hits := singleUseHLSHits.Load(); hits != 1 {
			t.Fatalf("single-use upstream GET count = %d, want 1", hits)
		}
	})

	t.Run("single-use live TS URL hands off open stream to playback with one upstream GET", func(t *testing.T) {
		singleUseTSHits.Store(0)
		a := newAppWithStore(openMemoryStore(t))
		defer a.shutdown()
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		a.settings.language = "简体中文"
		ch := model.Channel{model.KeyName: "Single-Use TS", model.KeyURL: srv.URL + "/single-use-live.ts"}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.player.loadReqID = 3
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		a.player.nativeSurf = fake

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: srv.Client(), DisableSystemProxy: true}
		if !a.startNativePlayerPlayback(ctx, cancel, 3, opts, "", nil) {
			t.Fatal("startNativePlayerPlayback() failed")
		}
		if !fake.opened || !fake.openReq.LiveStream {
			t.Fatalf("opened=%v LiveStream=%v, want true/true", fake.opened, fake.openReq.LiveStream)
		}
		resp, err := http.Get(fake.openReq.URL)
		if err != nil {
			t.Fatalf("playback GET failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(body) < len(tsBytes) || body[0] != 0x47 {
			t.Fatalf("playback TS GET = %d len=%d, want 200 >=%d TS bytes", resp.StatusCode, len(body), len(tsBytes))
		}
		if hits := singleUseTSHits.Load(); hits != 1 {
			t.Fatalf("single-use TS upstream GET count = %d, want 1", hits)
		}
	})

	t.Run("failed pre-open probe on Quick Play live HLS keeps post-open probe armed and startup buffering enabled", func(t *testing.T) {
		slowThenLiveHits.Store(0)
		a := newAppWithStore(openMemoryStore(t))
		defer a.shutdown()
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		a.settings.language = "简体中文"
		// Quick Play: empty configID, no StreamID.
		ch := model.Channel{model.KeyName: "Quick Play Live", model.KeyURL: srv.URL + "/flaky-live.m3u8"}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.player.loadReqID = 5
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		a.player.nativeSurf = fake

		dispatched := make(chan func(), 8)
		a.dispatchMu.Lock()
		a.dispatchFn = func(fn func()) { dispatched <- fn }
		a.dispatchMu.Unlock()
		defer func() {
			a.dispatchMu.Lock()
			a.dispatchFn = nil
			a.dispatchMu.Unlock()
		}()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: srv.Client(), DisableSystemProxy: true}
		if !a.startNativePlayerPlayback(ctx, cancel, 5, opts, "", nil) {
			t.Fatal("startNativePlayerPlayback() failed")
		}
		select {
		case fn := <-dispatched:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for pre-open probe dispatch")
		}
		if !fake.opened || !fake.openReq.LiveStream {
			t.Fatalf("opened=%v LiveStream=%v, want true/true", fake.opened, fake.openReq.LiveStream)
		}
		if a.playerExtra().nativeHLSProbe == nil {
			t.Fatal("inconclusive pre-open probe cleared post-open nativeHLSProbe instead of keeping it armed")
		}
		// Backend reports a positive sliding-window duration -> triggers post-open probe (2nd GET succeeds!).
		a.applyNativeSnapshot(fake, 5, player.BackendSnapshot{State: "playing", PositionSec: 4, DurationSec: 185, Width: 1280, Height: 720})
		select {
		case fn := <-dispatched:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for post-open probe dispatch")
		}
		if got := a.nativeLoadKind(); got != nativeLoadLive {
			t.Fatalf("nativeLoadKind() after post-open retry = %v, want live", got)
		}
		if got := a.effectivePlayerDuration(); got != 0 {
			t.Fatalf("effectivePlayerDuration() after post-open retry = %v, want 0", got)
		}
	})

	t.Run("async dispatcher defers Open until untyped M3U live HLS probe resolves", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		defer a.shutdown()
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		a.settings.language = "简体中文"
		a.player.configID = "m3u-catalog"
		ch := model.Channel{
			model.KeyName: "Async M3U Live",
			model.KeyURL:  srv.URL + "/live.m3u8",
		}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.player.loadReqID = 7
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		a.player.nativeSurf = fake

		dispatched := make(chan func(), 4)
		a.dispatchMu.Lock()
		a.dispatchFn = func(fn func()) { dispatched <- fn }
		a.dispatchMu.Unlock()
		defer func() {
			a.dispatchMu.Lock()
			a.dispatchFn = nil
			a.dispatchMu.Unlock()
		}()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := player.StreamOptions{URL: srv.URL + "/live.m3u8", HTTPClient: srv.Client(), DisableSystemProxy: true}
		if ok := a.startNativePlayerPlayback(ctx, cancel, 7, opts, "", nil); !ok {
			t.Fatal("startNativePlayerPlayback() = false, want true")
		}
		if fake.opened {
			t.Fatal("async pre-open probe should defer Open until probe completes")
		}
		select {
		case fn := <-dispatched:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for player pre-open probe dispatch")
		}
		if !fake.opened {
			t.Fatal("backend surface was not opened after probe dispatch")
		}
		if !fake.openReq.LiveStream {
			t.Fatal("async untyped M3U live HLS opened with LiveStream=false, want true")
		}
		if got := a.nativeLoadKind(); got != nativeLoadLive {
			t.Fatalf("nativeLoadKind() = %v, want live", got)
		}
	})

	t.Run("ranged first playback request (Range: bytes=0-1) reuses single-use HLS, DASH, and TS", func(t *testing.T) {
		var hlsHits, dashHits, tsHits atomic.Int32
		rangeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/one.m3u8":
				if hlsHits.Add(1) > 1 {
					w.WriteHeader(http.StatusGone)
					return
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, vodHLS)
			case "/one.mpd":
				if dashHits.Add(1) > 1 {
					w.WriteHeader(http.StatusGone)
					return
				}
				w.Header().Set("Content-Type", "application/dash+xml")
				_, _ = io.WriteString(w, staticMPD)
			case "/one.ts":
				if tsHits.Add(1) > 1 {
					w.WriteHeader(http.StatusGone)
					return
				}
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(tsBytes)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(rangeSrv.Close)

		for _, tc := range []struct {
			name       string
			path       string
			hits       *atomic.Int32
			wantStatus int
		}{
			{name: "single-use HLS", path: "/one.m3u8", hits: &hlsHits, wantStatus: http.StatusOK},
			{name: "single-use DASH", path: "/one.mpd", hits: &dashHits, wantStatus: http.StatusOK},
			{name: "single-use TS", path: "/one.ts", hits: &tsHits, wantStatus: http.StatusPartialContent},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a := newAppWithStore(openMemoryStore(t))
				defer a.shutdown()
				a.relaySrv = player.NewRelayServer(false)
				defer a.relaySrv.Close()
				ch := model.Channel{model.KeyName: tc.name, model.KeyURL: rangeSrv.URL + tc.path}
				ch.EnsureKey()
				a.player.channel = ch
				a.player.playing = true
				a.player.loadReqID = 11
				fake := newFakeNativePlayerSurface(backendKindLibmpv)
				a.player.nativeSurf = fake

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				opts := player.StreamOptions{URL: ch.URL(), HTTPClient: rangeSrv.Client(), DisableSystemProxy: true}
				if !a.startNativePlayerPlayback(ctx, cancel, 11, opts, "", nil) {
					t.Fatal("startNativePlayerPlayback() failed")
				}
				// Playback first sends Range: bytes=0-1 startup probe.
				r1, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fake.openReq.URL, nil)
				r1.Header.Set("Range", "bytes=0-1")
				resp1, err := http.DefaultClient.Do(r1)
				if err != nil {
					t.Fatalf("ranged GET failed: %v", err)
				}
				b1, _ := io.ReadAll(resp1.Body)
				_ = resp1.Body.Close()
				if resp1.StatusCode != tc.wantStatus || len(b1) == 0 {
					t.Fatalf("ranged GET = %d len=%d, want %d non-empty", resp1.StatusCode, len(b1), tc.wantStatus)
				}
				// Follow-up full GET still succeeds without a 2nd upstream GET.
				resp2, err := http.Get(fake.openReq.URL)
				if err != nil {
					t.Fatalf("full GET failed: %v", err)
				}
				b2, _ := io.ReadAll(resp2.Body)
				_ = resp2.Body.Close()
				if resp2.StatusCode != http.StatusOK || len(b2) == 0 {
					t.Fatalf("full GET = %d len=%d, want 200 non-empty", resp2.StatusCode, len(b2))
				}
				if got := tc.hits.Load(); got != 1 {
					t.Fatalf("upstream GET count = %d, want 1", got)
				}
			})
		}
	})

	t.Run("slow 1.8s single-use manifest survives 1.5s pre-open probe timeout via session takeover", func(t *testing.T) {
		var hits atomic.Int32
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) > 1 {
				w.WriteHeader(http.StatusGone)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "#EXTM3U\n")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(1750 * time.Millisecond):
				_, _ = io.WriteString(w, "#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n#EXT-X-ENDLIST\n")
			}
		}))
		t.Cleanup(slowSrv.Close)

		a := newAppWithStore(openMemoryStore(t))
		defer a.shutdown()
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		ch := model.Channel{model.KeyName: "Slow Single-Use", model.KeyURL: slowSrv.URL + "/slow.m3u8"}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.player.loadReqID = 12
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		a.player.nativeSurf = fake

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: slowSrv.Client(), DisableSystemProxy: true}
		if !a.startNativePlayerPlayback(ctx, cancel, 12, opts, "", nil) {
			t.Fatal("startNativePlayerPlayback() failed")
		}
		// Playback takes over the still-running upstream fetch (completes ~0.25s later).
		resp, err := http.Get(fake.openReq.URL)
		if err != nil {
			t.Fatalf("playback GET failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "#EXT-X-ENDLIST") {
			t.Fatalf("playback GET = %d %q, want 200 #EXT-X-ENDLIST", resp.StatusCode, string(body))
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("slow single-use upstream GET count = %d, want 1", got)
		}
		if got := a.player.relaySess.ManifestLiveness(); got != player.ManifestLivenessFinite {
			t.Fatalf("sess.ManifestLiveness() = %v, want finite", got)
		}
	})

	t.Run("handed-off parked stream cancels stalled origin when playback disconnects", func(t *testing.T) {
		originCanceled := make(chan struct{}, 1)
		stalledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(tsBytes)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done()
			select {
			case originCanceled <- struct{}{}:
			default:
			}
		}))
		t.Cleanup(stalledSrv.Close)

		a := newAppWithStore(openMemoryStore(t))
		defer a.shutdown()
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		ch := model.Channel{model.KeyName: "Stalled TS", model.KeyURL: stalledSrv.URL + "/live.ts"}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.player.loadReqID = 13
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		a.player.nativeSurf = fake

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: stalledSrv.Client(), DisableSystemProxy: true}
		if !a.startNativePlayerPlayback(ctx, cancel, 13, opts, "", nil) {
			t.Fatal("startNativePlayerPlayback() failed")
		}
		playCtx, cancelPlay := context.WithCancel(t.Context())
		req, _ := http.NewRequestWithContext(playCtx, http.MethodGet, fake.openReq.URL, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("playback GET failed: %v", err)
		}
		buf := make([]byte, 188)
		if _, err := io.ReadFull(resp.Body, buf); err != nil {
			t.Fatalf("read prefix failed: %v", err)
		}
		// Disconnect playback while origin is stalled; upstream must cancel promptly.
		cancelPlay()
		_ = resp.Body.Close()
		select {
		case <-originCanceled:
		case <-time.After(400 * time.Millisecond):
			t.Fatal("parked upstream connection stayed open after playback disconnected")
		}
	})

	t.Run("gzip-compressed TS recording with fixed Content-Length keeps finite duration", func(t *testing.T) {
		rawRec := bytes.Repeat(tsBytes, 4) // 2256 bytes
		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		_, _ = gz.Write(rawRec)
		_ = gz.Close()
		compressed := gzBuf.Bytes()

		gzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(compressed)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(compressed)
		}))
		t.Cleanup(gzSrv.Close)

		a := newAppWithStore(openMemoryStore(t))
		defer a.shutdown()
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		ch := model.Channel{model.KeyName: "Gzip TS Recording", model.KeyURL: gzSrv.URL + "/rec.ts"}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.player.loadReqID = 14
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		fake.snapshot = player.BackendSnapshot{State: "playing", PositionSec: 5, DurationSec: 185, Width: 1280, Height: 720}
		a.player.nativeSurf = fake

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: gzSrv.Client(), DisableSystemProxy: true}
		if !a.startNativePlayerPlayback(ctx, cancel, 14, opts, "", nil) {
			t.Fatal("startNativePlayerPlayback() failed")
		}
		if fake.openReq.LiveStream {
			t.Fatal("gzip bounded TS recording opened with LiveStream=true, want false")
		}
		if got := a.nativeLoadKind(); got != nativeLoadFinite {
			t.Fatalf("nativeLoadKind() = %v, want finite", got)
		}
		resp, err := http.Get(fake.openReq.URL)
		if err != nil {
			t.Fatalf("playback GET failed: %v", err)
		}
		decoded, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if len(decoded) != len(rawRec) {
			t.Fatalf("decoded playback len = %d, want %d", len(decoded), len(rawRec))
		}
		a.applyNativeSnapshot(fake, 14, fake.snapshot)
		if got := a.effectivePlayerDuration(); got != 185*time.Second {
			t.Fatalf("effectivePlayerDuration() = %v, want 185s", got)
		}
	})

	t.Run("direct gzip-compressed TS recording with standard Go client classifies finite", func(t *testing.T) {
		rawRec := bytes.Repeat(tsBytes, 4) // 2256 bytes
		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		_, _ = gz.Write(rawRec)
		_ = gz.Close()
		compressed := gzBuf.Bytes()

		gzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				t.Errorf("direct probe did not negotiate Accept-Encoding: gzip (got %q)", r.Header.Get("Accept-Encoding"))
			}
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(compressed)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(compressed)
		}))
		t.Cleanup(gzSrv.Close)

		// Use the standard Go http.Client (DisableCompression=false) directly
		// without the loopback relay to verify explicit gzip negotiation preserves
		// wire Content-Length before decompression.
		probe := nativeHLSProbe{
			client:     &http.Client{},
			url:        gzSrv.URL + "/rec.ts",
			mediaURL:   gzSrv.URL + "/rec.ts",
			ownedRelay: true,
		}
		if got := probe.classify(t.Context()); got != nativeHLSProbeFinite {
			t.Fatalf("direct gzip TS probe.classify() = %v, want finite", got)
		}
	})

	t.Run("direct gzip-compressed TS recording with Connection-nominated Accept-Encoding classifies finite", func(t *testing.T) {
		rawRec := bytes.Repeat(tsBytes, 4)
		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		_, _ = gz.Write(rawRec)
		_ = gz.Close()
		compressed := gzBuf.Bytes()

		gzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ae := r.Header.Get("Accept-Encoding"); ae != "" {
				t.Errorf("nominated Accept-Encoding leaked onto wire: %q", ae)
			}
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(compressed)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(compressed)
		}))
		t.Cleanup(gzSrv.Close)

		probe := nativeHLSProbe{
			client:     &http.Client{},
			url:        gzSrv.URL + "/rec.ts",
			mediaURL:   gzSrv.URL + "/rec.ts",
			headers:    map[string]string{"Connection": "Accept-Encoding", "Accept-Encoding": "gzip"},
			ownedRelay: true,
		}
		if got := probe.classify(t.Context()); got != nativeHLSProbeFinite {
			t.Fatalf("nominated direct gzip TS probe.classify() = %v, want finite", got)
		}
	})

	t.Run("direct single-use HLS recording preserves timeline when post-open re-fetch returns 410", func(t *testing.T) {
		goneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusGone)
		}))
		t.Cleanup(goneSrv.Close)

		a := newAppWithStore(openMemoryStore(t))
		defer a.shutdown()
		a.settings.language = "简体中文"
		a.player.configID = "m3u-catalog"
		ch := model.Channel{model.KeyName: "4s Recording", model.KeyURL: goneSrv.URL + "/clip.m3u8"}
		ch.EnsureKey()
		a.player.channel = ch
		a.player.playing = true
		a.player.loadReqID = 15
		fake := newFakeNativePlayerSurface(backendKindAppleplayer)
		fake.snapshot = player.BackendSnapshot{State: "playing", PositionSec: 1, DurationSec: 4, Width: 1280, Height: 720}
		a.player.nativeSurf = fake
		a.player.nativeActive = true
		a.player.nativeSnap = fake.snapshot

		dispatched := make(chan func(), 4)
		a.dispatchMu.Lock()
		a.dispatchFn = func(fn func()) { dispatched <- fn }
		a.dispatchMu.Unlock()
		defer func() {
			a.dispatchMu.Lock()
			a.dispatchFn = nil
			a.dispatchMu.Unlock()
		}()

		a.playerExtra().nativeHLSProbe = &nativeHLSProbe{
			client: goneSrv.Client(), url: ch.URL(), mediaURL: ch.URL(), ownedRelay: true,
		}
		a.maybeProbeNativeHLS(a.playerExtra())
		select {
		case fn := <-dispatched:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for post-open 410 probe dispatch")
		}
		if got := a.nativeLoadKind(); got != nativeLoadFinite {
			t.Fatalf("nativeLoadKind() after 410 re-fetch = %v, want finite", got)
		}
		if got := a.effectivePlayerDuration(); got != 4*time.Second {
			t.Fatalf("effectivePlayerDuration() after 410 re-fetch = %v, want 4s", got)
		}
		a.player.nativeSnap.State = "ended"
		if a.nativeLiveEOFReconnect() {
			t.Fatal("direct single-use finite recording armed EOF reconnect after 410 re-fetch")
		}
	})
}
