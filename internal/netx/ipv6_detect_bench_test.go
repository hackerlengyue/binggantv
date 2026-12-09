package netx

import (
	"fmt"
	"testing"
	"time"
)

func BenchmarkIPv6Detector_CachedLookup20k(b *testing.B) {
	const hostCount = 256
	const channelCount = 20000

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := NewIPv6Detector()
	d.now = func() time.Time { return now }

	d.mu.Lock()
	for i := range hostCount {
		d.storeResultLocked(fmt.Sprintf("cdn-%03d.stream.example", i), i%2 == 0, DefaultIPv6CacheTTL)
	}
	d.mu.Unlock()

	urls := make([]string, channelCount)
	for i := range channelCount {
		switch i % 10 {
		case 0:
			urls[i] = fmt.Sprintf("http://[2001:db8::%x]:8080/live/ch%d.m3u8", i%64+1, i)
		case 1:
			urls[i] = fmt.Sprintf("http://198.51.100.%d:8080/live/ch%d.ts", i%250+1, i)
		default:
			urls[i] = fmt.Sprintf("https://cdn-%03d.stream.example:8443/live/ch%d.m3u8?token=abc", i%hostCount, i)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		hits := 0
		for _, raw := range urls {
			if has, known, _ := d.CachedHasIPv6Until(raw); known && has {
				hits++
			}
		}
		if hits == 0 {
			b.Fatal("expected hits")
		}
	}
}

func BenchmarkIPv6Detector_BatchLookup20k(b *testing.B) {
	const hostCount = 256
	const channelCount = 20000

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := NewIPv6Detector()
	d.now = func() time.Time { return now }

	d.mu.Lock()
	for i := range hostCount {
		d.storeResultLocked(fmt.Sprintf("cdn-%03d.stream.example", i), i%2 == 0, DefaultIPv6CacheTTL)
	}
	d.mu.Unlock()

	urls := make([]string, channelCount)
	for i := range channelCount {
		switch i % 10 {
		case 0:
			urls[i] = fmt.Sprintf("http://[2001:db8::%x]:8080/live/ch%d.m3u8", i%64+1, i)
		case 1:
			urls[i] = fmt.Sprintf("http://198.51.100.%d:8080/live/ch%d.ts", i%250+1, i)
		default:
			urls[i] = fmt.Sprintf("https://cdn-%03d.stream.example:8443/live/ch%d.m3u8?token=abc", i%hostCount, i)
		}
	}

	hosts := make([]string, channelCount)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for i, raw := range urls {
			h, ok := FastHTTPURLHost(raw)
			if !ok {
				h = ipv6HostFromURL(raw)
			}
			hosts[i] = h
		}
		res := d.CachedHasIPv6Hosts(hosts, now)
		hits := 0
		for _, st := range res {
			if st == IPv6LookupTrue {
				hits++
			}
		}
		if hits == 0 {
			b.Fatal("expected hits")
		}
	}
}

func BenchmarkIPv6Detector_Evict2kHosts(b *testing.B) {
	const totalHosts = 2000
	hosts := make([]string, totalHosts)
	for i := range totalHosts {
		hosts[i] = fmt.Sprintf("host-%04d.cdn.example", i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		d := NewIPv6Detector()
		d.now = func() time.Time { return now }
		d.mu.Lock()
		for i, h := range hosts {
			now = now.Add(time.Millisecond)
			d.storeResultLocked(h, i%2 == 0, DefaultIPv6CacheTTL)
		}
		d.mu.Unlock()
	}
}
