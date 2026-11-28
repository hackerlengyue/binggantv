package source

import (
	"os/exec"
	"slices"
	"testing"

	"kankan/internal/testmedia"
)

func TestRound46SameOriginProxyRewritesGzipHLS(t *testing.T) {
	ffmpeg, _ := exec.LookPath("ffmpeg")
	ffprobe, _ := exec.LookPath("ffprobe")
	segment := []byte("demo-b")
	if ffmpeg != "" && ffprobe != "" {
		segment = testmedia.MakeSegment(t, ffmpeg, "mpegts")
	}
	origin, ranges := testmedia.GzipHLSOrigin(t, segment)
	opts := SameOriginProxyOptions{
		Headers: map[string]string{"Accept-Encoding": "gzip", "X-Demo": "sample-header"}, DisableSystemProxy: true,
	}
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
			localURL, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), origin.URL+tc.path, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stop)
			testmedia.CheckGzipHLS(t, origin.Client(), localURL, "/p/", segment)
			if got := ranges(tc.path); !slices.Equal(got, tc.proxyRange) {
				t.Fatalf("origin ranges = %q, want %q", got, tc.proxyRange)
			}
			t.Run("FFmpeg and FFprobe", func(t *testing.T) {
				if ffmpeg == "" || ffprobe == "" {
					t.Skip("FFmpeg and FFprobe are required")
				}
				testmedia.CheckHLSWithFFTools(t, ffmpeg, ffprobe, localURL)
			})
		})
	}
}

func TestRound46SameOriginProxyKeepsBinaryContentEncoding(t *testing.T) {
	origin, _ := testmedia.GzipHLSOrigin(t, []byte("demo-b"))
	opts := SameOriginProxyOptions{
		Headers: map[string]string{"Accept-Encoding": "gzip", "X-Demo": "sample-header"}, DisableSystemProxy: true,
	}
	for _, path := range []string{"/demo-c.bin", "/demo-d.bin"} {
		target := origin.URL + path
		localURL, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), target, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		testmedia.CheckEncodedPassthrough(t, origin.Client(), target, localURL, opts.Headers)
	}
}
