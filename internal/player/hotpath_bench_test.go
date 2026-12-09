package player

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func buildBenchHLSPlaylist(segments int, targetDuration int) string {
	var b strings.Builder
	b.Grow(segments * 36)
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:100\n", targetDuration)
	for i := range segments {
		fmt.Fprintf(&b, "#EXTINF:4.000,\nseg-%05d.ts\n", i)
	}
	return b.String()
}

func BenchmarkClampLocalHLSTargetDuration_2000Segs(b *testing.B) {
	noClamp := buildBenchHLSPlaylist(2000, 4)
	clampZero := buildBenchHLSPlaylist(2000, 0)

	b.Run("NoClamp", func(b *testing.B) {
		b.ReportAllocs()
		var out string
		for b.Loop() {
			out = clampLocalHLSTargetDuration(noClamp)
		}
		if len(out) != len(noClamp) {
			b.Fatalf("unexpected length: %d", len(out))
		}
	})

	b.Run("ClampZero", func(b *testing.B) {
		b.ReportAllocs()
		var out string
		for b.Loop() {
			out = clampLocalHLSTargetDuration(clampZero)
		}
		if !strings.Contains(out, "#EXT-X-TARGETDURATION:1\n") {
			b.Fatalf("expected clamped target duration")
		}
	})
}

func BenchmarkMPEG2CRC32(b *testing.B) {
	sec64 := make([]byte, 64)
	for i := range sec64 {
		sec64[i] = byte(i*31 + 7)
	}
	buf4k := make([]byte, 4096)
	for i := range buf4k {
		buf4k[i] = byte(i*17 + 3)
	}

	b.Run("PSISection64B", func(b *testing.B) {
		b.SetBytes(int64(len(sec64)))
		b.ReportAllocs()
		var sum uint32
		for b.Loop() {
			sum ^= mpeg2CRC32(sec64)
		}
		if sum == 0xdeadbeef && len(sec64) == 0 {
			b.Fatal("unreachable")
		}
	})

	b.Run("Chunk4KB", func(b *testing.B) {
		b.SetBytes(int64(len(buf4k)))
		b.ReportAllocs()
		var sum uint32
		for b.Loop() {
			sum ^= mpeg2CRC32(buf4k)
		}
		if sum == 0xdeadbeef && len(buf4k) == 0 {
			b.Fatal("unreachable")
		}
	})
}

type noopBenchRT struct{}

func (noopBenchRT) RoundTrip(*http.Request) (*http.Response, error) { return nil, nil }
func (noopBenchRT) CloseIdleConnections()                           {}

func BenchmarkRelayTransportPoolEvict(b *testing.B) {
	const numKeys = 64
	keys := make([]relayTransportKey, numKeys)
	for i := range numKeys {
		keys[i] = relayTransportKey{
			proxyURL: fmt.Sprintf("http://proxy-%02d.example:8080", i),
			timeout:  10 * time.Second,
		}
	}
	create := func() (http.RoundTripper, error) { return noopBenchRT{}, nil }

	p := newRelayTransportPool()
	defer p.Close()
	// Pre-fill to capacity.
	for i := range relayTransportPoolMaxEntries {
		_, _, rel, err := p.getOrCreate(keys[i], create)
		if err != nil {
			b.Fatal(err)
		}
		rel()
	}

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		_, _, rel, err := p.getOrCreate(keys[i%numKeys], create)
		if err != nil {
			b.Fatal(err)
		}
		rel()
		i++
	}
}

func BenchmarkCookieJarTrimOrigins(b *testing.B) {
	const numOrigins = 128
	urls := make([]*url.URL, numOrigins)
	for i := range numOrigins {
		u, _ := url.Parse(fmt.Sprintf("https://origin-%03d.example/live/index.m3u8", i))
		urls[i] = u
	}
	ck := []*http.Cookie{{Name: "sid", Value: "abc1234567890", Path: "/"}}

	jar := newOriginScopedCookieJar()
	for i := range cookieJarMaxOrigins {
		jar.SetCookies(urls[i], ck)
	}

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		jar.SetCookies(urls[i%numOrigins], ck)
		i++
	}
}
