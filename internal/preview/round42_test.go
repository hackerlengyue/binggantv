package preview

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"kankan/internal/testmedia"
)

func TestRound42LatencyPreservesCallerRange(t *testing.T) {
	const callerRange = "bytes=20-49"
	for _, accepted := range []bool{true, false} {
		name := "rejected"
		if accepted {
			name = "accepted"
		}
		t.Run(name, func(t *testing.T) {
			requests := make(chan string, 4)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got := r.Header.Get("Range")
				requests <- got
				if !accepted || got != callerRange {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Range", "bytes 20-49/100")
				w.Header().Set("Content-Type", "video/mp2t")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(make([]byte, 30))
			}))
			defer origin.Close()
			got := ProbeStreamLatency(t.Context(), origin.Client(), origin.URL+"/demo-a.php", "", map[string]string{"range": callerRange})
			if got.Reachable != accepted || len(requests) != 1 || <-requests != callerRange {
				t.Fatalf("latency=%+v, want reachable=%t and one request with %q", got, accepted, callerRange)
			}
		})
	}
}

func TestRound42LatencyRejectsHTMLAfterComments(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
		retry, reachable        bool
	}{
		{"doctype", "application/octet-stream", "<!--demo-a--><!DOCTYPE html><html>demo-b</html>", false, false},
		{"retry", "application/octet-stream", "<!--demo-a--><!DOCTYPE html><html>demo-b</html>", true, false},
		{"BOM and repeated comments", "application/octet-stream", " \xef\xbb\xbf <!--demo-a-->\n<!--" + strings.Repeat("x", 700) + "--><TiTlE>demo-b</TiTlE>", true, false},
		{"declared XHTML", "application/xhtml+xml; charset=utf-8", "demo-a", false, false},
		{"media", "application/octet-stream", "#EXTM3U\n#EXTINF:2,\ndemo-b.ts\n", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan string, 4)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rng := r.Header.Get("Range")
				requests <- rng
				if tc.retry && rng != "" {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer origin.Close()
			got := ProbeStreamLatency(t.Context(), origin.Client(), origin.URL+"/demo-a.php", "", nil)
			var ranges []string
			for len(requests) != 0 {
				ranges = append(ranges, <-requests)
			}
			want := []string{"bytes=0-1023"}
			if tc.retry {
				want = append(want, "")
			}
			if got.Reachable != tc.reachable || !slices.Equal(ranges, want) {
				t.Fatalf("latency=%+v, ranges=%q, want reachable=%t with ranges=%q", got, ranges, tc.reachable, want)
			}
		})
	}
}

func TestRound42PreviewCapturesScriptHLSSegments(t *testing.T) {
	ffmpeg := FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg required")
	}
	testmedia.RunScriptHLS(t, ffmpeg, func(t *testing.T, f *testmedia.ScriptHLS) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		manager := NewManager(t.TempDir(), ffmpeg, 1, 5*time.Second)
		img, _, err := manager.grabFrameSync(ctx, ffmpeg, ThumbnailRequest{
			StreamURL: f.URL, Headers: f.Headers, ProxyURL: f.ProxyURL, DisableSystemProxy: true,
		})
		if err != nil || img == nil || img.Bounds().Dx() != 360 {
			t.Fatalf("grab HLS frame: image=%t, err=%v", img != nil, err)
		}
	})
}
