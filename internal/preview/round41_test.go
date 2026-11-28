package preview

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound41PreviewCapturesExtensionAgnosticHLS(t *testing.T) {
	ffmpeg := FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg required")
	}
	segment := filepath.Join(t.TempDir(), "demo-b.ts")
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"color=c=blue:s=160x90:r=10:d=1", "-c:v", "mpeg2video", "-f", "mpegts", segment)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create HLS segment: %v (%s)", err, out)
	}
	media, err := os.ReadFile(segment)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/demo-a.php", "/demo-a.m3u8", "/demo-a", "/demo-a.asp", "/demo-a.txt", "/demo-a.stream", "/demo-a.ts"} {
		for _, proxied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/proxy=%t", path, proxied), func(t *testing.T) {
				var ranged, manifests, segments, proxyHits atomic.Int32
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if got := r.Header.Get("X-Demo"); got != "sample-header" {
						t.Errorf("upstream X-Demo = %q", got)
					}
					switch r.URL.Path {
					case path:
						if r.Header.Get("Range") != "" {
							ranged.Add(1)
							w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
							return
						}
						manifests.Add(1)
						w.Header().Set("Content-Type", "application/octet-stream")
						fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\ndemo-b.ts\n#EXT-X-ENDLIST\n")
					case "/demo-b.ts":
						segments.Add(1)
						w.Header().Set("Content-Type", "video/mp2t")
						w.Write(media)
					default:
						http.NotFound(w, r)
					}
				}))
				defer origin.Close()
				proxyURL := ""
				if proxied {
					target, err := url.Parse(origin.URL)
					if err != nil {
						t.Fatal(err)
					}
					forward := httputil.NewSingleHostReverseProxy(target)
					proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						proxyHits.Add(1)
						if !r.URL.IsAbs() || r.URL.Host != target.Host {
							t.Errorf("expected absolute proxy request, got %s", r.URL)
						}
						forward.ServeHTTP(w, r)
					}))
					defer proxy.Close()
					proxyURL = proxy.URL
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				manager := NewManager(t.TempDir(), ffmpeg, 1, 5*time.Second)
				img, _, err := manager.grabFrameSync(ctx, ffmpeg, ThumbnailRequest{
					StreamURL: origin.URL + path, Headers: map[string]string{"X-Demo": "sample-header"},
					ProxyURL: proxyURL, DisableSystemProxy: true,
				})
				if err != nil || img == nil || img.Bounds().Dx() != 360 {
					t.Fatalf("grab HLS frame: image=%v, err=%v", img != nil, err)
				}
				if manifests.Load() == 0 || segments.Load() == 0 || (proxied && proxyHits.Load() < 2) {
					t.Fatalf("manifest=%d segment=%d proxy=%d", manifests.Load(), segments.Load(), proxyHits.Load())
				}
				if path != "/demo-a.m3u8" && ranged.Load() == 0 {
					t.Fatal("FFmpeg did not exercise the upstream 416 retry")
				}
			})
		}
	}
}

func TestRound41LatencyRetriesWithoutRange(t *testing.T) {
	for _, tc := range []struct {
		path        string
		status      int
		contentType string
		body        string
		want        bool
	}{
		{"/demo-a.m3u8", 200, "text/plain", "#EXTM3U\n", true},
		{"/demo-a", 200, "text/plain", "#EXTM3U\n", true},
		{"/demo-a.php", 200, "text/plain", "#EXTM3U\n", true},
		{"/demo-b", 404, "text/plain", "#EXTM3U\n", false},
		{"/demo-c", 500, "text/plain", "#EXTM3U\n", false},
		{"/demo-d", 200, "text/html; charset=utf-8", "<html>demo-a</html>", false},
		{"/demo-e", 200, "application/octet-stream", " \n\xef\xbb\xbf<!DOCTYPE html><html>demo-a</html>", false},
		{"/demo-f", 416, "text/plain", "#EXTM3U\n", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var requests []string
			observed := make(chan string, 4)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path || r.Method != http.MethodGet ||
					r.Header.Get("X-Demo") != "sample-header" || r.UserAgent() != "demo-a" {
					t.Errorf("unexpected request: %s %s %v", r.Method, r.URL, r.Header)
				}
				rng := r.Header.Get("Range")
				observed <- rng
				if rng != "" {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			entry := ProbeStreamLatency(t.Context(), srv.Client(), srv.URL+tc.path, "demo-a", map[string]string{"X-Demo": "sample-header"})
			for len(observed) > 0 {
				requests = append(requests, <-observed)
			}
			if !slices.Equal(requests, []string{"bytes=0-1023", ""}) {
				t.Errorf("Range requests = %q", requests)
			}
			if entry.Reachable != tc.want || entry.DelayMs < 1 {
				t.Errorf("latency = %+v, want reachable=%t and positive delay", entry, tc.want)
			}
		})
	}
}

func TestRound41PreviewCancellationClosesProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	ffmpeg := FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg required")
	}
	dir := t.TempDir()
	wrapper, captured := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "input")
	t.Setenv("KANKAN_TEST_PREVIEW_BIN", ffmpeg)
	t.Setenv("KANKAN_TEST_PREVIEW_INPUT", captured)
	script := `#!/bin/sh
previous=''
for arg do
	if [ "$previous" = "-i" ]; then
		printf '%s\n' "$arg" > "$KANKAN_TEST_PREVIEW_INPUT"
		break
	fi
	previous="$arg"
done
exec "$KANKAN_TEST_PREVIEW_BIN" "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, useDeadline := range []bool{false, true} {
		t.Run(fmt.Sprintf("deadline=%t", useDeadline), func(t *testing.T) {
			var ctx context.Context
			var cancel context.CancelFunc
			if useDeadline {
				ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
			} else {
				ctx, cancel = context.WithCancel(t.Context())
			}
			started, closed := make(chan struct{}), make(chan struct{})
			var startOnce, closeOnce sync.Once
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				startOnce.Do(func() { close(started) })
				select {
				case <-r.Context().Done():
					closeOnce.Do(func() { close(closed) })
				case <-time.After(7 * time.Second):
					t.Error("upstream request did not close")
				}
			}))
			defer origin.Close()
			defer cancel()
			manager := NewManager(t.TempDir(), wrapper, 1, 5*time.Second)
			done := make(chan error, 1)
			go func() {
				_, _, err := manager.grabFrameSync(ctx, wrapper, ThumbnailRequest{
					StreamURL: origin.URL + "/demo-a.php", DisableSystemProxy: true,
				})
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("preview exited before connecting: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("preview did not connect")
			}
			raw, err := os.ReadFile(captured)
			if err != nil {
				t.Fatal(err)
			}
			local, err := url.Parse(strings.TrimSpace(string(raw)))
			if err != nil || local.Hostname() != "127.0.0.1" || local.Host == strings.TrimPrefix(origin.URL, "http://") {
				t.Fatalf("expected an ephemeral loopback proxy, got %q (%v)", raw, err)
			}
			if !useDeadline {
				cancel()
			}
			select {
			case err := <-done:
				if err == nil || ctx.Err() == nil {
					t.Fatalf("preview after cancellation: %v, context: %v", err, ctx.Err())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("preview did not stop")
			}
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("upstream connection stayed open")
			}
			conn, err := net.DialTimeout("tcp", local.Host, time.Second)
			if err == nil {
				conn.Close()
				t.Fatal("proxy listener stayed open")
			}
		})
	}
}

func TestRound41PreviewRejectsInvalidHeadersBeforeFFmpeg(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	ffmpeg, marker := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "ran")
	t.Setenv("KANKAN_TEST_PREVIEW_RAN", marker)
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nprintf 'demo-a' > \"$KANKAN_TEST_PREVIEW_RAN\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(t.TempDir(), ffmpeg, 1, time.Second)
	for _, tc := range []struct {
		req  ThumbnailRequest
		want string
	}{
		{ThumbnailRequest{Headers: map[string]string{"X-Demo": "sample-header\r\nX-Demo: demo-b"}}, "预览请求配置无效：invalid stream header"},
		{ThumbnailRequest{UserAgent: "demo-a\x00"}, "预览请求配置无效：invalid stream user agent"},
		{ThumbnailRequest{Referer: "demo-a\n"}, "预览请求配置无效：invalid stream referer"},
		{ThumbnailRequest{ProxyURL: "://demo-a"}, `预览代理配置无效：invalid proxy URL "://demo-a"`},
	} {
		tc.req.StreamURL = "http://127.0.0.1:1/demo-a.php"
		if _, _, err := manager.grabFrameSync(t.Context(), ffmpeg, tc.req); err == nil || err.Error() != tc.want {
			t.Errorf("got %v, want %q", err, tc.want)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("FFmpeg started with invalid input: %v", err)
	}
}
