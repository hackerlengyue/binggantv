package m3u

import (
	"testing"

	"kankan/internal/model"
)

func TestRound11M3URoundTripPreservesFusionMetadata(t *testing.T) {
	raw := "#EXTM3U\n" +
		`#EXTINF:-1 tvg-id="f1" group-title="4K" is-fusion="1" fusion-video="https://v.example.test/video.m3u8" fusion-audio="https://a.example.test/audio.m3u8",Fusion 4K` + "\n" +
		"https://fallback.example.test/entry.m3u8\n"

	res, err := ParseString(raw)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("expected 1 channel, got %d", len(res.Channels))
	}
	ch := res.Channels[0]
	if ch[model.KeyIsFusion] != "1" ||
		ch[model.KeyFusionVideo] != "https://v.example.test/video.m3u8" ||
		ch[model.KeyFusionAudio] != "https://a.example.test/audio.m3u8" {
		t.Fatalf("M3U import discarded fusion metadata: %+v", ch)
	}

	exported := ExportM3U(res)
	res2, err := ParseString(exported)
	if err != nil {
		t.Fatalf("re-parse exported M3U: %v", err)
	}
	ch2 := res2.Channels[0]
	if ch2[model.KeyIsFusion] != "1" ||
		ch2[model.KeyFusionVideo] != "https://v.example.test/video.m3u8" ||
		ch2[model.KeyFusionAudio] != "https://a.example.test/audio.m3u8" {
		t.Fatalf("M3U export round-trip lost fusion metadata: %+v", ch2)
	}
}
