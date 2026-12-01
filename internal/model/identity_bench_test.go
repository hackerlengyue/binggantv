package model

import "testing"

func BenchmarkChannelIdentity(b *testing.B) {
	ch := Channel{KeyName: "Station 1234", KeyURL: "https://provider.example/live/1234.m3u8"}
	b.Run("RecomputeKey", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if len(ch.RecomputeKey()) != 16 {
				b.Fatal("invalid key")
			}
		}
	})
	b.Run("Clone", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if len(ch.Clone()) != len(ch) {
				b.Fatal("incomplete clone")
			}
		}
	})
}
