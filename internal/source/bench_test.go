package source

import (
	"fmt"
	"testing"

	"binggantv/internal/model"
)

var benchSinkBool bool
var benchSinkInt int

func BenchmarkIsDetachedSourceSnapshot_20kMerge(b *testing.B) {
	const n = 20_000
	cfg := &model.Config{
		ID:   "merge-1",
		Type: model.ConfigTypeMerge,
	}
	channels := make([]model.Channel, n)
	for i := range n {
		var u string
		if i%5 == 0 {
			u = fmt.Sprintf("http://xtream%d.example.test:8080/live/alice/secretpass/%d.ts", i%4, 1000+i)
		} else {
			u = fmt.Sprintf("https://cdn%d.example.test/streams/channel_%05d/playlist.m3u8", i%8, i)
		}
		channels[i] = model.Channel{
			model.KeyName: fmt.Sprintf("Channel %05d", i),
			model.KeyURL:  u,
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		detached := 0
		for j := range channels {
			if IsDetachedSourceSnapshot(cfg, channels[j]) {
				detached++
			}
		}
		benchSinkInt = detached
	}
}

func BenchmarkSnapshotChannelKeyWithContext_20k(b *testing.B) {
	const n = 20_000
	cfg := &model.Config{
		ID:        "remote-1",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://portal.example.test/playlist.m3u",
		Headers: map[string]string{
			"User-Agent": "KankanPlayer/2.0",
			"Referer":    "https://portal.example.test/",
			"X-Token":    "abc123",
		},
	}
	channels := make([]model.Channel, n)
	for i := range n {
		channels[i] = model.Channel{
			model.KeyName: fmt.Sprintf("Channel %05d", i),
			model.KeyURL:  fmt.Sprintf("https://cdn%d.example.test/live/ch%05d/index.m3u8", i%8, i),
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sctx := NewMergeSourceContext(cfg)
		total := 0
		for j := range channels {
			total += len(SnapshotChannelKeyWithContext(channels[j], cfg, sctx))
		}
		benchSinkInt = total
	}
}
