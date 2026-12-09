//go:build darwin && !ios && (amd64 || arm64)

package source

import (
	"fmt"
	"net/http"
	"testing"
)

func BenchmarkResolveDarwinSystemProxy_HLSSegments(b *testing.B) {
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		b.Setenv(k, "")
	}
	const numSegs = 1000
	reqs := make([]*http.Request, numSegs)
	for i := range numSegs {
		origin := i % 5
		u := fmt.Sprintf("https://cdn%d.hls.example.test/live/ch1/seg%04d.ts?token=abc%d", origin, i, i)
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			b.Fatal(err)
		}
		reqs[i] = req
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		InvalidateSystemProxyCaches()
		count := 0
		for _, req := range reqs {
			p, err := defaultNativeSystemProxy(req)
			if err != nil {
				b.Fatal(err)
			}
			if p != nil {
				count++
			}
		}
		benchSinkInt = count
	}
}
