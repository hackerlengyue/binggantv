package model

import (
	"fmt"
	"testing"
)

var benchSinkString string
var benchSinkInt int

func BenchmarkChannelKey_20kWithHeaders(b *testing.B) {
	const n = 20_000
	channels := make([]Channel, n)
	for i := range n {
		ch := Channel{
			KeyName:          fmt.Sprintf("Channel %05d HD", i),
			KeyURL:           fmt.Sprintf("https://cdn%d.example.test/live/ch%05d/index.m3u8", i%8, i),
			KeyHTTPUserAgent: "KankanPlayer/2.0 (Macintosh; Intel Mac OS X)",
		}
		if i%5 == 0 {
			ch[KeyHTTPReferrer] = "https://portal.example.test/"
		}
		ch.EnsureKey()
		channels[i] = ch
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		total := 0
		for j := range channels {
			total += len(channels[j].Key())
		}
		benchSinkInt = total
	}
}

func BenchmarkRequestHeaderIdentity_SingleUA(b *testing.B) {
	ch := Channel{
		KeyName:          "CCTV-1 HD",
		KeyURL:           "https://cdn0.example.test/live/cctv1/index.m3u8",
		KeyHTTPUserAgent: "KankanPlayer/2.0 (Macintosh; Intel Mac OS X)",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchSinkString = ch.RequestHeaderIdentity()
	}
}
