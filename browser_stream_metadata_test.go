package main

import (
	"testing"
	"time"

	"binggantv/internal/browser"
	"binggantv/internal/model"
)

func TestBrowserStreamChannelMetadata(t *testing.T) {
	tr := func(s string) string { return s }
	s := browser.SniffedStream{URL: "https://v.bilivideo.com/video.m4s", Referer: "https://www.bilibili.com/video/BV1", UserAgent: "agent", AudioURL: "https://v.bilivideo.com/audio.m4s", MediaMode: "vod", DurationSec: 90.25}
	ch := browserChannelForStream(s, tr)
	if !ch.IsMediaVOD() || ch.IsMediaLive() || ch.MediaDuration() != 90250*time.Millisecond || ch[model.KeyFusionVideo] != s.URL || ch[model.KeyFusionAudio] != s.AudioURL || ch[model.KeyIsFusion] != "1" || ch[model.KeyHTTPReferrer] != s.Referer || ch[model.KeyHTTPUserAgent] != s.UserAgent {
		t.Fatalf("channel %+v", ch)
	}
	key := ch.Key()
	s.DurationSec = 0
	if ch = browserChannelForStream(s, tr); ch.Key() != key || ch.MediaDuration() != 0 || !ch.IsMediaVOD() {
		t.Fatalf("VOD without duration %+v", ch)
	}
	s.MediaMode, s.AudioURL, s.DurationSec = "live", "http://127.0.0.1/audio.m4s", 500
	if ch = browserChannelForStream(s, tr); !ch.IsMediaLive() || ch.IsMediaVOD() || ch.MediaDuration() != 0 || ch[model.KeyMediaDurationSec] != "" || ch[model.KeyFusionAudio] != "" || ch[model.KeyIsFusion] != "" {
		t.Fatalf("live channel %+v", ch)
	}
	s.MediaMode = ""
	if ch = browserChannelForStream(s, tr); ch.IsMediaLive() || ch.IsMediaVOD() || ch.MediaDuration() != 0 {
		t.Fatalf("unknown channel %+v", ch)
	}
}
