package main

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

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
}
