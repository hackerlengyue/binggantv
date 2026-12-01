package subtitle

import (
	"strings"
	"testing"
)

func BenchmarkParseWebVTT10K(b *testing.B) {
	const cue = "00:01:02.500 --> 00:01:04.500 position:50% align:center\nNews &amp; highlights\n\n"
	raw := "WEBVTT\n\n" + strings.Repeat(cue, 10_000)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		if cues := ParseWebVTT(raw); len(cues) != 10_000 {
			b.Fatalf("parsed %d cues", len(cues))
		}
	}
}
