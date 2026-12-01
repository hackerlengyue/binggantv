package m3u

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkParseM3U10K(b *testing.B) {
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n")
	for i := range 10_000 {
		fmt.Fprintf(&playlist, "#EXTINF:-1 tvg-id=\"station-%d\" tvg-name=\"Station %d\" tvg-logo=\"https://example.com/logo/%d.png\" group-title=\"News\",Station %d\nhttps://example.com/live/%d.m3u8\n", i, i, i, i, i)
	}
	raw := playlist.String()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		if result, err := ParseString(raw); err != nil || len(result.Channels) != 10_000 {
			b.Fatalf("unexpected playlist result: %v", err)
		}
	}
}
