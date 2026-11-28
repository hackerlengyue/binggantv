package scan

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/player"
	"kankan/internal/preview"
)

func TestRound40UnauthenticatedHLSRejectsManifestRange(t *testing.T) {
	ffprobe, err := locateFFprobe("")
	if err != nil {
		t.Skip(err)
	}
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("ffmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=64x64:rate=25",
		"-t", "1", "-c:v", "mpeg2video", "-f", "mpegts", "pipe:1")
	segment, err := cmd.Output()
	if err != nil || len(segment) == 0 {
		t.Fatalf("generate HLS segment: bytes=%d, error=%v", len(segment), err)
	}

	const manifest = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\ndemo-b.ts\n#EXT-X-ENDLIST\n"
	for _, path := range []string{"/demo-a.m3u8", "/demo-a"} {
		t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
			var full, rejected, segments atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("received an unexpected Authorization header")
				}
				switch r.URL.Path {
				case path:
					if r.Header.Get("Range") != "" {
						rejected.Add(1)
						w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
						return
					}
					full.Add(1)
					w.Header().Set("Content-Type", "application/octet-stream")
					_, _ = io.WriteString(w, manifest)
				case "/demo-b.ts":
					segments.Add(1)
					w.Header().Set("Content-Type", "video/mp2t")
					http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(segment))
				default:
					http.NotFound(w, r)
				}
			}))
			defer origin.Close()
			target := origin.URL + path

			t.Run("scan metadata", func(t *testing.T) {
				meta, err := MediaProbe(ctx, ffprobe, target, "", nil, false)
				if err != nil || meta.Codec != "mpeg2video" || meta.Width != 64 || meta.Height != 64 || meta.FPS != 25 {
					t.Fatalf("scan metadata = %+v, error=%v", meta, err)
				}
				if full.Load() != 1 || segments.Load() == 0 {
					t.Fatalf("scan fetched %d complete manifests and %d segments after %d range rejections",
						full.Load(), segments.Load(), rejected.Load())
				}
			})
			t.Run("player metadata", func(t *testing.T) {
				info, err := player.ProbeStreamInfo(ctx, ffprobe, target, "", nil, false)
				if err != nil || info == nil || info.VideoCodec != "mpeg2video" || info.Width != 64 || info.Height != 64 || info.FPS != 25 {
					t.Fatalf("player metadata = %+v, error=%v", info, err)
				}
			})
			t.Run("preview frame", func(t *testing.T) {
				manager := preview.NewManager(t.TempDir(), ffmpeg, 1, 5*time.Second)
				defer manager.CancelAll()
				result := make(chan preview.ThumbnailResult, 1)
				manager.RequestThumbnail(ctx, preview.ThumbnailRequest{Key: "demo-a", StreamURL: target}, func(res preview.ThumbnailResult) {
					result <- res
				})
				select {
				case res := <-result:
					if res.Err != nil || res.Image == nil || res.Image.Bounds().Dx() != 360 {
						t.Fatalf("preview result = %+v", res)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			})
		})
	}
}

func TestRound40ScanProxySetupFailsClosed(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ffprobe-ran")
	t.Setenv("ROUND40_FFPROBE_MARKER", marker)
	ffprobe := fakeFFprobe(t, `: > "$ROUND40_FFPROBE_MARKER"`)
	target, err := url.Parse("http://127.0.0.1/demo-a.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, ua, proxyURL, wantErr string
		headers                     map[string]string
	}{
		{name: "invalid direct header", headers: map[string]string{"X-Demo": "sample-header\r\nX-Sample: demo-b"}, wantErr: "invalid media probe header"},
		{name: "invalid scoped header", headers: map[string]string{"Authorization": "sample-header\r\nX-Sample: demo-b"}, wantErr: "invalid media probe header"},
		{name: "invalid scoped user agent", ua: "sample-header\n", headers: map[string]string{"Authorization": "sample-header"}, wantErr: "invalid User-Agent"},
		{name: "invalid explicit proxy", proxyURL: "://malformed-proxy"},
		{name: "invalid explicit proxy with scoped headers", proxyURL: "://malformed-proxy", headers: map[string]string{"Authorization": "sample-header"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := probeMediaWithProxyOpts(t.Context(), ffprobe, target, tc.ua, tc.headers, tc.proxyURL, false, false)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("probe error = %v, want an error containing %q", err, tc.wantErr)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("ffprobe started with invalid HTTP options: marker check = %v", err)
			}
		})
	}
}
