package player

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRound12RelayExtensionlessHLSSniffWithRangeHeader(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nseg0.ts\n#EXT-X-ENDLIST\n"

	// Generate a tiny real MPEG-TS segment if ffmpeg is installed so we can also verify ffprobe end-to-end.
	var realTS []byte
	if ff, err := exec.LookPath("ffmpeg"); err == nil {
		tsPath := filepath.Join(t.TempDir(), "seg0.ts")
		cmd := exec.Command(ff, "-y", "-v", "error",
			"-f", "lavfi", "-i", "color=c=blue:s=64x64:d=1",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
			"-c:v", "mpeg2video", "-c:a", "mp2", "-f", "mpegts", tsPath)
		if err := cmd.Run(); err == nil {
			realTS, _ = os.ReadFile(tsPath)
		}
	}

	for _, statusMode := range []int{http.StatusOK, http.StatusPartialContent} {
		t.Run(fmt.Sprintf("upstream_%d", statusMode), func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/live":
					w.Header().Set("Content-Type", "application/octet-stream")
					if statusMode == http.StatusPartialContent && strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(playlist)-1, len(playlist)))
						w.WriteHeader(http.StatusPartialContent)
					} else {
						w.WriteHeader(http.StatusOK)
					}
					_, _ = io.WriteString(w, playlist)
				case "/seg0.ts":
					w.Header().Set("Content-Type", "video/mp2t")
					if len(realTS) > 0 {
						_, _ = w.Write(realTS)
					} else {
						_, _ = w.Write(make([]byte, 188))
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer up.Close()

			srv := NewRelayServer(false)
			defer srv.Close()

			sess, err := srv.StartHTTPProxySession(context.Background(), StreamOptions{
				URL:          up.URL + "/live",
				HLSPreselect: false,
				HTTPClient:   up.Client(),
			})
			if err != nil {
				t.Fatalf("StartHTTPProxySession failed: %v", err)
			}
			defer sess.Stop()

			req, _ := http.NewRequest(http.MethodGet, sess.LocalURL, nil)
			req.Header.Set("Range", "bytes=0-")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET relay with Range failed: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("expected 200 OK for rewritten extensionless HLS, got %d", resp.StatusCode)
			}
			if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "mpegurl") {
				t.Fatalf("expected mpegurl Content-Type, got %q", resp.Header.Get("Content-Type"))
			}
			rewritten := string(body)
			if !strings.Contains(rewritten, "/proxy/"+sess.ID+"/seg.ts?t=") {
				t.Fatalf("expected seg0.ts to be rewritten through relay proxy with opaque token, got:\n%s", rewritten)
			}

			if _, fpErr := exec.LookPath("ffprobe"); len(realTS) > 0 && fpErr == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				metrics, pErr := ProbeStreamInfo(ctx, "", sess.LocalURL, "", nil, false)
				if pErr != nil {
					t.Fatalf("ffprobe against extensionless HLS relay failed: %v", pErr)
				}
				if metrics.Width != 64 || metrics.Height != 64 {
					t.Fatalf("expected 64x64 video from ffprobe, got %dx%d", metrics.Width, metrics.Height)
				}
			}
		})
	}
}
