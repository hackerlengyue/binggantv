package m3u

import (
	"fmt"
	"testing"

	"binggantv/internal/model"
)

func BenchmarkExportM3U10K(b *testing.B) {
	channels := make([]model.Channel, 10000)
	for i := range channels {
		channels[i] = model.Channel{
			model.KeyName:         fmt.Sprintf("CCTV-%d HD", i+1),
			model.KeyURL:          fmt.Sprintf("http://live.example.com:8080/hls/ch%05d/index.m3u8", i+1),
			model.KeyGroupTitle:   fmt.Sprintf("Group %d", i%20),
			model.KeyTvgID:        fmt.Sprintf("cctv%d", i+1),
			model.KeyTvgName:      fmt.Sprintf("CCTV-%d", i+1),
			model.KeyTvgLogo:      fmt.Sprintf("https://cdn.example.com/logos/ch%05d.png", i+1),
			model.KeyHTTPReferrer: "https://player.example.com/live/index.html",
		}
	}
	res := &model.PlaylistResult{
		URLTvgs:  []string{"https://epg.example.com/guide.xml.gz"},
		Channels: channels,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out := ExportM3U(res)
		if len(out) == 0 {
			b.Fatal("empty export")
		}
	}
}
