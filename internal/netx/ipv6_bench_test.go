package netx

import (
	"fmt"
	"testing"
	"time"

	"binggantv/internal/model"
)

func BenchmarkChannelIsIPv6(b *testing.B) {
	ch := model.Channel{
		model.KeyURL: "http://live.cdn.example.com:8080/live/cctv1/index.m3u8",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if ch.IsIPv6() {
			b.Fatal("expected non-IPv6")
		}
	}
}

func BenchmarkIPv6CacheFill1024(b *testing.B) {
	hosts := make([]string, 1024)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("stream-%04d.cdn.example.com", i)
	}
	fixedNow := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		d := &IPv6Detector{
			cache:      make(map[string]ipv6CacheEntry, 1024),
			now:        func() time.Time { return fixedNow },
			ttl:        DefaultIPv6CacheTTL,
			maxEntries: 1024,
		}
		for _, host := range hosts {
			d.storeResultLocked(host, true, DefaultIPv6CacheTTL)
		}
		if len(d.cache) != 1024 {
			b.Fatalf("cache len = %d, want 1024", len(d.cache))
		}
	}
}
