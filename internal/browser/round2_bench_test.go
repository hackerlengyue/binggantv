package browser

import "testing"

func BenchmarkRound2ClassifyQueries(b *testing.B) {
	for _, fixture := range []struct {
		name, raw string
		want      bool
	}{
		{"OpaqueParams", "https://video.example/watch?id=82659028&app=mobile&profile=standard&autoplay=disabled", false},
		{"EmbeddedPlaylist", "https://video.example/watch?id=82659028&app=mobile&src=https%3A%2F%2Fcdn.example%2Flive%252Em3u8", true},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			for b.Loop() {
				if _, _, ok := ClassifyStreamURL(fixture.raw, ""); ok != fixture.want {
					b.Fatal("unexpected stream classification")
				}
			}
		})
	}
}

func BenchmarkRound2Collector(b *testing.B) {
	for _, tc := range []struct {
		name      string
		url       string
		duplicate bool
	}{
		{"Duplicate", "https://cdn.example/live.m3u8?auth=ABC%2Bxyz", true},
		{"NewCollector", "https://cdn.example/live.m3u8?auth=ABC%2Bxyz", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			c := NewStreamCollector()
			stream := SniffedStream{URL: tc.url, Kind: StreamPrimary, Format: "hls", Referer: "https://video.example/watch", UserAgent: "sample player"}
			if tc.duplicate {
				c.Add(stream)
			}
			for b.Loop() {
				if !tc.duplicate {
					c.Clear()
				}
				if c.Add(stream) == tc.duplicate {
					b.Fatal("unexpected collector change")
				}
			}
		})
	}
}
