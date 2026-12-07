package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
			newUITester(t, func() { a.playerView(nil) }, 960, 560)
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
	view := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	a.queuePlayerSeek(target)
	seek := a.player.pendingSeek
	a.applyPlayerSeek(seek, a.effectivePlayerDuration())
	if seek.needsApply || seek.appliedAt.IsZero() {
		t.Fatalf("applied seek has no grace deadline: %+v", seek)
	}

	seek.appliedAt = playerTestClock
	if got := a.currentPlayerPositionAt(playerTestClock.Add(playerSeekKeyframeGrace)); got != target || a.player.pendingSeek != seek {
		t.Fatalf("stale pre-seek position replaced pending target: position=%v, seek=%+v", got, a.player.pendingSeek)
	}
	a.player.nativeSnap.PositionSec = keyframe.Seconds()
	// Tester.Advance ends with a frame one refresh on, so stop two refreshes
	// and a millisecond short of the grace window: the check below lands just
	// inside it, and the next Advance's frame crosses it.
	view.Advance(playerSeekKeyframeGrace - 2*playerPolishFrameInterval - time.Millisecond)
	if _, ok := view.Find("Pending target caption"); !ok || a.player.pendingSeek != seek {
		t.Fatalf("seek settled before the grace period: caption=%t pending=%v texts=%q", ok, a.player.pendingSeek != nil, view.Texts())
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
				newUITester(t, func() { a.playerView(nil) }, 960, 560)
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
	a.player.fusionAudioVideo = newDummyVideoPlayer(t)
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

		view := newUITester(t, func() {
			a.playerView(nil)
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

		view := newUITester(t, func() {
			a.playerView(nil)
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
