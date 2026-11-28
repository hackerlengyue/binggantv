package player

import (
	"slices"
	"testing"
	"time"

	"kankan/internal/preview"
	"kankan/internal/testmedia"
)

func TestRound46RelayRewritesGzipHLS(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	segment := []byte("demo-b")
	if ffmpeg != "" && ffprobe != "" {
		segment = testmedia.MakeSegment(t, ffmpeg, "mpegts")
	}
	origin, ranges := testmedia.GzipHLSOrigin(t, segment)
	r := NewRelayServer(false)
	t.Cleanup(func() { _ = r.Close() })
	headers := map[string]string{"Accept-Encoding": "gzip", "X-Demo": "sample-header"}
	for _, tc := range []struct {
		path       string
		proxyRange []string
	}{
		{"/demo-a.m3u8", []string{""}},
		{"/demo-a", []string{"bytes=0-"}},
		{"/demo-partial", []string{"bytes=0-", ""}},
		{"/demo-typed", []string{"bytes=0-", ""}},
		{"/demo-retry", []string{"bytes=0-", ""}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			opts := StreamOptions{URL: origin.URL + tc.path, Headers: headers, DisableSystemProxy: true, Timeout: 3 * time.Second}
			session, err := r.StartHTTPProxySession(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(session.Stop)
			testmedia.CheckGzipHLS(t, origin.Client(), session.LocalURL, "/proxy/", segment)
			if got := ranges(tc.path); !slices.Equal(got, tc.proxyRange) {
				t.Fatalf("origin ranges = %q, want %q", got, tc.proxyRange)
			}

			probe := probeHTTPMedia(t.Context(), opts)
			if !probe.finite || !probe.isPlaylist || probe.rejectedRange != (tc.path == "/demo-retry") {
				t.Fatalf("HTTP media probe = %+v", probe)
			}

			t.Run("FFmpeg and FFprobe", func(t *testing.T) {
				if ffmpeg == "" || ffprobe == "" {
					t.Skip("FFmpeg and FFprobe are required")
				}
				testmedia.CheckHLSWithFFTools(t, ffmpeg, ffprobe, session.LocalURL)
			})
		})
	}
}

func TestRound46RelayKeepsBinaryContentEncoding(t *testing.T) {
	origin, _ := testmedia.GzipHLSOrigin(t, []byte("demo-b"))
	r := NewRelayServer(false)
	t.Cleanup(func() { _ = r.Close() })
	for _, path := range []string{"/demo-c.bin", "/demo-d.bin"} {
		opts := StreamOptions{
			URL: origin.URL + path, DisableSystemProxy: true,
			Headers: map[string]string{"Accept-Encoding": "gzip", "X-Demo": "sample-header"},
		}
		session, err := r.StartHTTPProxySession(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(session.Stop)
		testmedia.CheckEncodedPassthrough(t, origin.Client(), opts.URL, session.LocalURL, opts.Headers)
	}
}
