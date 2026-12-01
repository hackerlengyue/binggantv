package netx

import (
	"net/http"
	"testing"
)

func BenchmarkProxySegmentHeaders(b *testing.B) {
	headers := http.Header{
		"Content-Type":   {"video/mp2t"},
		"Cache-Control":  {"public, max-age=60"},
		"Content-Length": {"524288"},
		"Date":           {"Tue, 01 Dec 2026 00:00:00 GMT"},
		"Etag":           {`"chunk-001"`},
		"Connection":     {"keep-alive, X-Internal"},
		"Keep-Alive":     {"timeout=5"},
		"x-INTERNAL":     {"private"},
	}
	b.ReportAllocs()
	for b.Loop() {
		h := headers.Clone()
		proxyBridgeHasToken(h, "Connection", "close")
		proxyBridgeRemoveHopByHop(h, "Proxy-Authenticate")
	}
}

func BenchmarkHTTPProbeMediaType(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		for _, raw := range []string{"video/mp2t", "application/vnd.apple.mpegurl", "text/html; charset=UTF-8", "Video/MP4"} {
			HTTPMediaType(raw)
		}
	}
}

func BenchmarkResolvePlainUserAgent(b *testing.B) {
	s := NewUASession()
	const ua = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	b.ReportAllocs()
	for b.Loop() {
		if s.Resolve(ua) != ua {
			b.Fatal("plain User-Agent changed")
		}
	}
}
