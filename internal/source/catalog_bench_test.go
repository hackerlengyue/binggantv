package source

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func BenchmarkMerge10K(b *testing.B) {
	for _, overlap := range []bool{false, true} {
		name := "Distinct"
		if overlap {
			name = "AlternateRoutes"
		}
		b.Run(name, func(b *testing.B) {
			sources := make([]*model.Config, 2)
			for i := range sources {
				channels := make([]model.Channel, 10_000)
				for j := range channels {
					nameIndex := j
					if !overlap {
						nameIndex += i * len(channels)
					}
					channels[j] = model.Channel{
						model.KeyName: fmt.Sprintf("Station %d", nameIndex),
						model.KeyURL:  fmt.Sprintf("https://example.com/feed/%d/live/%d.m3u8", i, j),
					}
				}
				sources[i] = &model.Config{
					ID: fmt.Sprintf("source-%d", i), Channels: channels,
					Headers: map[string]string{"User-Agent": "Player", "Cookie": "region=us", "X-Region": "us"},
				}
			}
			want := 20_000
			if overlap {
				want = 10_000
			}
			b.ReportAllocs()
			for b.Loop() {
				if result, err := BuildMergeResult(sources); err != nil || len(result.Channels) != want {
					b.Fatalf("unexpected merge result: %v", err)
				}
			}
		})
	}
}

func BenchmarkDecodeXtream10K(b *testing.B) {
	var catalog strings.Builder
	catalog.WriteByte('[')
	for i := range 10_000 {
		if i != 0 {
			catalog.WriteByte(',')
		}
		fmt.Fprintf(&catalog, `{"stream_id":%d,"name":"Station %d","category_id":"1","stream_icon":"https://example.com/logo/%d.png","epg_channel_id":"guide-%d","tv_archive":%d}`, i, i, i, i, i%2)
	}
	catalog.WriteByte(']')
	raw := catalog.String()
	client := &XtreamClient{Username: "test viewer", Password: "abc+&"}
	categories := map[string]string{"1": "News"}
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		if channels, _, err := client.decodeLiveStreams(strings.NewReader(raw), "https://example.com", "ts", categories, 0, 0); err != nil || len(channels) != 10_000 {
			b.Fatalf("unexpected catalog result: %v", err)
		}
	}
}

func BenchmarkDecodeStalker10K(b *testing.B) {
	var catalog strings.Builder
	catalog.WriteString(`{"js":{"data":[`)
	for i := range 10_000 {
		if i != 0 {
			catalog.WriteByte(',')
		}
		fmt.Fprintf(&catalog, `{"id":%d,"name":"Station %d","tv_genre_id":"1","cmd":"ffmpeg https://example.com/live/%d","xmltv_id":"guide-%d","logo":"https://example.com/logo/%d.png"}`, i, i, i, i, i)
	}
	catalog.WriteString(`]}}`)
	raw := catalog.String()
	genres := map[string]string{"1": "News"}
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		channels, _, err := decodeStalkerChannels(strings.NewReader(raw), "https://example.com", "00:1A:79:00:00:00", genres, 0, 0)
		if err != nil || len(channels) != 10_000 {
			b.Fatalf("unexpected catalog result: %v", err)
		}
	}
}

func BenchmarkRewriteHLS1K(b *testing.B) {
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n#EXT-X-DEFINE:NAME=\"dir\",VALUE=\"chunks\"\n")
	for i := range 1000 {
		fmt.Fprintf(&playlist, "#EXTINF:4,\n{$dir}/segment-%d.ts\n", i)
	}
	base, _ := url.Parse("https://provider.example/hls/index.m3u8")
	raw := playlist.String()
	b.ReportAllocs()
	for b.Loop() {
		out, err := RewriteProxyHLSPlaylistWithVariablesBounded(raw, base, HLSVariables{}, 0, func(absoluteURL, ext string, _ HLSVariables) string {
			return "/proxy/" + absoluteURL + ext
		})
		if err != nil || !strings.Contains(out, "/proxy/https://provider.example/hls/chunks/segment-999.ts") {
			b.Fatalf("unexpected manifest: %v", err)
		}
	}
}

func BenchmarkSnapshotChannelWithSource(b *testing.B) {
	ch := model.Channel{
		model.KeyName: "Station",
		model.KeyURL:  "https://example.com/live.m3u8",
	}
	ch.SetSubChannels([]model.Channel{
		{model.KeyName: "Station", model.KeyURL: "https://example.com/backup.m3u8"},
		{model.KeyName: "Station", model.KeyURL: "https://example.com/backup2.m3u8"},
	})
	src := &model.Config{Headers: map[string]string{"User-Agent": "Player", "X-Region": "us"}}
	b.ReportAllocs()
	for b.Loop() {
		if snapshot := SnapshotChannelWithSource(ch, src); snapshot.SubChannelCount() != 2 {
			b.Fatal("missing alternate routes")
		}
	}
}
