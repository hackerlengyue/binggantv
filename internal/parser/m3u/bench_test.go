package m3u

import (
	"bytes"
	"fmt"
	"testing"
)

var benchSinkInt int

func BenchmarkIsValidHTTPURL_20k(b *testing.B) {
	const n = 20_000
	urls := make([]string, n)
	for i := range n {
		switch i % 10 {
		case 0:
			urls[i] = fmt.Sprintf("HTTPS://CDN%d.Example.Test:8443/logos/ch_%05d.png?v=2", i%6, i)
		case 9:
			urls[i] = fmt.Sprintf("rtmp://live%d.example.test/app/stream_%05d", i%4, i)
		default:
			urls[i] = fmt.Sprintf("https://cdn%d.example.test/live/ch%05d/playlist.m3u8?token=tok_%d", i%8, i, i)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		valid := 0
		for j := range urls {
			if IsValidHTTPURL(urls[j]) {
				valid++
			}
		}
		benchSinkInt = valid
	}
}

func BenchmarkParseBytes_20kChannels(b *testing.B) {
	const n = 20_000
	var buf bytes.Buffer
	buf.Grow(n * 220)
	buf.WriteString("#EXTM3U url-tvg=\"https://epg.example.test/guide.xml\"\n")
	for i := range n {
		fmt.Fprintf(&buf,
			"#EXTINF:-1 tvg-id=\"ch%05d\" tvg-name=\"Channel %05d\" tvg-logo=\"https://logo%d.example.test/ch%05d.png\" group-title=\"Group %d\",Channel %05d HD\nhttps://cdn%d.example.test/live/ch%05d/index.m3u8\n",
			i, i, i%6, i, i%20, i, i%8, i)
	}
	payload := buf.Bytes()

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := ParseBytes(payload)
		if err != nil {
			b.Fatal(err)
		}
		benchSinkInt = len(res.Channels)
	}
}
