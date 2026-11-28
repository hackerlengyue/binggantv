// Package testmedia provides generated media and loopback origins for integration tests.
package testmedia

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

const Width, Height = 160, 90

// ScriptHLS is an HLS master, variant and segment served from script-style paths.
type ScriptHLS struct {
	URL, ProxyURL string
	Headers       map[string]string
	rejected      atomic.Int32
	playlists     [2]atomic.Int32
	segments      atomic.Int32
	proxySegments atomic.Int32
}

// CheckTraffic verifies that the reader traversed the master, variant and media segment.
func (f *ScriptHLS) CheckTraffic(t *testing.T) {
	t.Helper()
	if f.rejected.Load() == 0 || f.playlists[0].Load() == 0 || f.playlists[1].Load() == 0 || f.segments.Load() == 0 {
		t.Errorf("upstream requests: rejected=%d master=%d variant=%d segments=%d",
			f.rejected.Load(), f.playlists[0].Load(), f.playlists[1].Load(), f.segments.Load())
	}
	if f.ProxyURL != "" && f.proxySegments.Load() != f.segments.Load() {
		t.Errorf("forwarded %d of %d segment requests through the explicit proxy", f.proxySegments.Load(), f.segments.Load())
	}
}

// RunScriptHLS exercises script-style MPEG-TS and MP4 HLS, with and without an explicit proxy.
func RunScriptHLS(t *testing.T, ffmpeg string, run func(*testing.T, *ScriptHLS)) {
	t.Helper()
	for _, format := range []string{"mpegts", "mp4"} {
		t.Run(format, func(t *testing.T) {
			segment := MakeSegment(t, ffmpeg, format)
			for _, transport := range []string{"direct", "proxy"} {
				t.Run(transport, func(t *testing.T) {
					f := serveScriptHLS(t, format, segment, transport == "proxy")
					run(t, f)
					f.CheckTraffic(t)
				})
			}
		})
	}
}

// MakeSegment generates a short MPEG-TS or MP4 clip with video and audio.
func MakeSegment(t *testing.T, ffmpeg, format string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	segment := filepath.Join(dir, "demo-b."+format)
	args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("color=c=blue:s=%dx%d:r=10:d=3", Width, Height),
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=3"}
	if format == "mp4" {
		captions := filepath.Join(dir, "demo-a.srt")
		if err := os.WriteFile(captions, []byte("1\n00:00:00,100 --> 00:00:01,500\ndemo-a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-i", captions, "-map", "2:s:0", "-c:s", "mov_text", "-movflags", "+faststart")
	} else {
		args = append(args, "-muxdelay", "0", "-muxpreload", "0")
	}
	args = append(args, "-map", "0:v:0", "-map", "1:a:0", "-c:v", "mpeg2video", "-g", "10", "-bf", "0", "-c:a", "aac", "-f", format, segment)
	if out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("generate %s segment: %v\n%s", format, err, out)
	}
	data, err := os.ReadFile(segment)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func serveScriptHLS(t *testing.T, format string, segment []byte, proxied bool) *ScriptHLS {
	t.Helper()
	f := &ScriptHLS{Headers: map[string]string{"X-Demo": "sample-header"}}
	const variant = "#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXTINF:3.0,\n%s\n#EXT-X-ENDLIST\n"
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000\nvariant.php\n"
	if format == "mpegts" {
		master = "#EXTM3U\n#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"demo-a\",NAME=\"demo-a\",DEFAULT=YES,URI=\"captions.php\"\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=64000,SUBTITLES=\"demo-a\"\nvariant.php\n"
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Demo") != "sample-header" {
			t.Errorf("origin X-Demo = %q for %s", r.Header.Get("X-Demo"), r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Range") != "" {
			f.rejected.Add(1)
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		switch r.URL.Path {
		case "/demo-a.php":
			if r.Method == http.MethodGet {
				f.playlists[0].Add(1)
			}
			fmt.Fprint(w, master)
		case "/variant.php":
			f.playlists[1].Add(1)
			fmt.Fprintf(w, variant, "demo-b.php")
		case "/demo-b.php":
			f.segments.Add(1)
			_, _ = w.Write(segment)
		case "/captions.php":
			fmt.Fprintf(w, variant, "demo-a.vtt")
		case "/demo-a.vtt":
			fmt.Fprint(w, "WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:3240\n\n00:00:02.000 --> 00:00:02.900\ndemo-a\n\n")
		default:
			t.Errorf("unexpected origin path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	f.URL = origin.URL + "/demo-a.php"
	if proxied {
		target, err := url.Parse(origin.URL)
		if err != nil {
			t.Fatal(err)
		}
		forward := httputil.NewSingleHostReverseProxy(target)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !r.URL.IsAbs() || r.URL.Host != target.Host || r.Header.Get("X-Demo") != "sample-header" {
				t.Errorf("unexpected proxy request %s with X-Demo=%q", r.URL, r.Header.Get("X-Demo"))
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if r.URL.Path == "/demo-b.php" && r.Header.Get("Range") == "" {
				f.proxySegments.Add(1)
			}
			forward.ServeHTTP(w, r)
		}))
		t.Cleanup(proxy.Close)
		f.ProxyURL = proxy.URL
	}
	return f
}
