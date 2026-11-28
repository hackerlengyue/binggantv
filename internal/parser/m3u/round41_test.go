package m3u

import (
	"strings"
	"testing"

	"kankan/internal/model"
)

func TestRound41M3UFusionDelaysRoundTripForEveryRoute(t *testing.T) {
	const input = `#EXTM3U
#EXTINF:-1 is-fusion="1" fusion-video="http://127.0.0.1/demo-a" fusion-audio="http://127.0.0.1/demo-b" video-delay="200" audio-delay="1700",demo-a
http://127.0.0.1/demo-a
#EXTINF:-1 is-fusion="1" fusion-video="http://127.0.0.1/demo-a" fusion-audio="http://127.0.0.1/demo-b" video-delay="-350" audio-delay="0" x-kankan-route="1",demo-a
http://127.0.0.1/demo-a
#EXTINF:-1, demo-c
http://127.0.0.1/demo-c
`
	check := func(content string) *model.PlaylistResult {
		t.Helper()
		parsed, err := ParseString(content)
		if err != nil || len(parsed.Channels) != 2 {
			t.Fatalf("parse result = %+v, %v", parsed, err)
		}
		primary := parsed.Channels[0]
		subs := primary.SubChannels()
		if len(subs) != 1 {
			t.Fatalf("alternate routes = %+v", subs)
		}
		for _, route := range []struct {
			ch           model.Channel
			video, audio string
		}{
			{primary, "200", "1700"},
			{subs[0], "-350", "0"},
		} {
			if route.ch[model.KeyIsFusion] != "1" || route.ch[model.KeyFusionVideo] != "http://127.0.0.1/demo-a" ||
				route.ch[model.KeyFusionAudio] != "http://127.0.0.1/demo-b" ||
				route.ch[model.KeyVideoDelay] != route.video || route.ch[model.KeyAudioDelay] != route.audio {
				t.Errorf("fusion route = %v, want delays %s/%s", route.ch, route.video, route.audio)
			}
		}
		plain := parsed.Channels[1]
		if plain[model.KeyIsFusion] != "" || plain[model.KeyVideoDelay] != "" || plain[model.KeyAudioDelay] != "" {
			t.Errorf("plain channel inherited fusion fields: %v", plain)
		}
		return parsed
	}
	parsed := check(input)
	exported, written, skipped := ExportM3UWithStats(parsed)
	if written != 3 || skipped != 0 ||
		!strings.Contains(exported, `video-delay="200" audio-delay="1700"`) ||
		!strings.Contains(exported, `video-delay="-350" audio-delay="0" x-kankan-route="1"`) {
		t.Fatalf("exported %d, skipped %d, M3U:\n%s", written, skipped, exported)
	}
	check(exported)
}
