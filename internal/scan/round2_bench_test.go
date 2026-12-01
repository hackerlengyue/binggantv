package scan

import "testing"

func BenchmarkRound2ExpandTemplate(b *testing.B) {
	for b.Loop() {
		candidates, err := ExpandTemplate("https://example.test/live/(001-256)/index(00A-00D).m3u8", 1024)
		if err != nil || len(candidates) != 1024 {
			b.Fatalf("expanded %d candidates: %v", len(candidates), err)
		}
	}
}
