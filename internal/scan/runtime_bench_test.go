package scan

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func BenchmarkHTTPMediaSample(b *testing.B) {
	const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg01.ts\n"
	reader := strings.NewReader(playlist)
	b.ReportAllocs()
	for b.Loop() {
		reader.Reset(playlist)
		if err := checkHTTPMedia(reader, "application/vnd.apple.mpegurl"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRunLocalHTTP256(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:6,\nseg01.ts\n")
	}))
	defer server.Close()
	client := server.Client()
	client.Transport.(*http.Transport).MaxIdleConnsPerHost = 8
	cfg := Config{
		Template: server.URL + "/stream/(1-256).m3u8",
		Mode:     ModeHTTP, Concurrency: 8, Client: client, Timeout: 2 * time.Second, MaxCandidates: 256,
	}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		results, phase, err := Run(ctx, cfg, nil)
		if err != nil || phase != PhaseCompleted || len(results) != 256 || !results[0].Reachable {
			b.Fatalf("scan: %d results, %s, %v", len(results), phase, err)
		}
	}
}

func BenchmarkRunBufferedHTTP256(b *testing.B) {
	cfg := Config{
		Template: "http://127.0.0.1/live/(1-256)", Mode: ModeHTTP, Concurrency: 8,
		Timeout: time.Second, MaxCandidates: 256,
		Client: &http.Client{Transport: secProbeTransport(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/vnd.apple.mpegurl"}},
				Body: io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg.ts\n")), Request: req}, nil
		})},
	}
	for b.Loop() {
		results, phase, err := Run(b.Context(), cfg, nil)
		if err != nil || phase != PhaseCompleted || len(results) != 256 || !results[0].Reachable {
			b.Fatal("scan failed", err)
		}
	}
}
