package scan

import "testing"

func BenchmarkExpandTemplate10K(b *testing.B) {
	const tmpl = "http://192.168.1.(1-100):8080/live/ch(001-100).m3u8"
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		candidates, err := ExpandTemplate(tmpl, 10000)
		if err != nil || len(candidates) != 10000 {
			b.Fatalf("ExpandTemplate = %d, %v", len(candidates), err)
		}
	}
}
