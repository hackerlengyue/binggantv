package source_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/scan"
	"kankan/internal/source"
)

const round39Manifest = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\ndemo-a.ts\n#EXT-X-ENDLIST\n"

func TestRound39SubprocessProxyHandlesManifestRanges(t *testing.T) {
	const partial = "bytes=0-15"
	const binary = "demo-a-demo-b-demo-a-demo-b-demo-a"
	for _, tc := range []struct {
		name, path, body, inputRange string
		status                       int
		ranges                       []string
		alwaysPartial                bool
	}{
		{"known playlist", "/demo-a.M3U8", round39Manifest, partial, 200, []string{""}, false},
		{"legacy playlist extension", "/demo-a.m3u", round39Manifest, partial, 200, []string{""}, false},
		{"extensionless playlist", "/demo-a", round39Manifest, partial, 200, []string{partial, ""}, false},
		{"extensionless playlist with persistent partial response", "/demo-a", round39Manifest, partial, 502, []string{partial, ""}, true},
		{"known playlist with persistent partial response", "/demo-a.m3u8", round39Manifest, partial, 502, []string{""}, true},
		{"binary initial range", "/demo-a.ts", binary, partial, 206, []string{partial}, false},
		{"binary noninitial range", "/demo-a.ts", binary, "bytes=1-16", 206, []string{"bytes=1-16"}, false},
		{"unsatisfiable noninitial range", "/demo-a", binary, "bytes=100-", 416, []string{"bytes=100-"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges := make(chan string, 8)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path || r.Header.Get("Authorization") != "sample-header" {
					t.Errorf("upstream request = %q, authorization = %q", r.URL.Path, r.Header.Get("Authorization"))
				}
				ranges <- r.Header.Get("Range")
				w.Header().Set("Content-Type", "application/octet-stream")
				if tc.alwaysPartial {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-15/%d", len(tc.body)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, tc.body[:16])
					return
				}
				http.ServeContent(w, r, tc.path, time.Time{}, strings.NewReader(tc.body))
			}))
			defer origin.Close()
			proxyURL, stop, err := source.StartSameOriginHTTPProxyWithOptions(t.Context(), origin.URL+tc.path, source.SameOriginProxyOptions{
				Headers: map[string]string{"Authorization": "sample-header"}, DisableSystemProxy: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, proxyURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", tc.inputRange)
			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.status {
				t.Fatalf("HTTP %d, body=%q, error=%v, want status %d", resp.StatusCode, body, err, tc.status)
			}
			if len(ranges) != len(tc.ranges) {
				t.Fatalf("upstream hits=%d, want %d", len(ranges), len(tc.ranges))
			}
			var gotRanges []string
			for range tc.ranges {
				gotRanges = append(gotRanges, <-ranges)
			}
			if !slices.Equal(gotRanges, tc.ranges) {
				t.Errorf("upstream ranges=%q, want %q", gotRanges, tc.ranges)
			}
			switch tc.status {
			case http.StatusOK:
				lines := strings.Split(string(body), "\n")
				if len(lines) != 7 || !strings.HasPrefix(lines[4], "/p/") || !strings.HasSuffix(lines[4], ".ts") ||
					!strings.HasPrefix(string(body), "#EXTM3U\n") || lines[5] != "#EXT-X-ENDLIST" {
					t.Errorf("proxy returned an incomplete or unrewritten manifest: %q", body)
				}
				if resp.Header.Get("Content-Length") != strconv.Itoa(len(body)) || resp.Header.Get("Content-Range") != "" {
					t.Errorf("rewritten manifest response headers = %v", resp.Header)
				}
			case http.StatusPartialContent:
				start := 0
				if tc.inputRange == "bytes=1-16" {
					start = 1
				}
				wantRange := fmt.Sprintf("bytes %d-%d/%d", start, start+15, len(tc.body))
				if string(body) != tc.body[start:start+16] || resp.Header.Get("Content-Range") != wantRange {
					t.Errorf("binary response: Content-Range=%q body=%q", resp.Header.Get("Content-Range"), body)
				}
			}
		})
	}
}

func round39Executable(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s unavailable", name)
	}
	return path
}

func TestRound39FFprobeRetriesRejectedManifestRange(t *testing.T) {
	ffprobe := round39Executable(t, "ffprobe")
	ffmpeg := round39Executable(t, "ffmpeg")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=64x64:rate=25",
		"-t", "1", "-c:v", "mpeg2video", "-f", "mpegts", "pipe:1")
	segment, err := cmd.Output()
	if err != nil || len(segment) == 0 {
		t.Fatalf("generate HLS segment: error=%v, bytes=%d", err, len(segment))
	}

	for _, path := range []string{"/demo-a.m3u8", "/demo-a"} {
		t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
			var full, rejected, segments atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "sample-header" {
					t.Errorf("missing scoped Authorization for %s", r.URL.Path)
					w.WriteHeader(http.StatusUnauthorized)
					return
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
					_, _ = io.WriteString(w, round39Manifest)
				case "/demo-a.ts":
					segments.Add(1)
					w.Header().Set("Content-Type", "video/mp2t")
					http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(segment))
				default:
					http.NotFound(w, r)
				}
			}))
			defer origin.Close()
			meta, err := scan.MediaProbe(ctx, ffprobe, origin.URL+path, "", map[string]string{"Authorization": "sample-header"}, false)
			if err != nil || meta.Codec != "mpeg2video" || meta.Width != 64 || meta.Height != 64 {
				t.Fatalf("FFprobe metadata=%+v, error=%v, requests full=%d rejected=%d segments=%d", meta, err, full.Load(), rejected.Load(), segments.Load())
			}
			wantRejected := int32(0)
			if path == "/demo-a" {
				wantRejected = 1
			}
			if full.Load() != 1 || rejected.Load() != wantRejected || segments.Load() == 0 {
				t.Errorf("FFprobe requests full=%d rejected=%d segments=%d, want one full manifest, %d rejections and at least one segment",
					full.Load(), rejected.Load(), segments.Load(), wantRejected)
			}
		})
	}
}

func TestRound39FFprobeUsesHostSpecificNativeProxyAfterRedirect(t *testing.T) {
	ffprobe := round39Executable(t, "ffprobe")
	var media bytes.Buffer
	if err := png.Encode(&media, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	const host = "demo-a.test"
	const remote = "http://" + host + "/demo-b.png"
	var redirects, proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Scheme != "http" || r.URL.Hostname() != host || r.URL.Path != "/demo-b.png" || r.URL.RawQuery != "" {
			t.Errorf("proxy received %q, want %q", r.URL, remote)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(media.Bytes())
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	source.SetRound38NativeProxy(t, func(r *http.Request) (*url.URL, error) {
		if r.URL.Hostname() == host {
			return proxyURL, nil
		}
		return nil, nil
	})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		http.Redirect(w, r, remote, http.StatusFound)
	}))
	defer origin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	meta, err := scan.MediaProbe(ctx, ffprobe, origin.URL+"/demo-a", "", nil, false)
	if err != nil || meta.Codec != "png" || meta.Width != 2 || meta.Height != 2 || proxyHits.Load() == 0 || redirects.Load() == 0 {
		t.Fatalf("FFprobe metadata=%+v, error=%v, redirects=%d, proxy hits=%d", meta, err, redirects.Load(), proxyHits.Load())
	}
}

func TestRound39ConcurrentXMLTVUsesCurrentNativeRedirectProxy(t *testing.T) {
	const redirectURL = "http://demo-a.test/demo-a.xml"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var hitsA, hitsB atomic.Int32
	atA, releaseA := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(releaseA) }) }
	proxy := func(title string, hits *atomic.Int32) *url.URL {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.String() != redirectURL {
				t.Errorf("proxy received %q, want %q", r.URL, redirectURL)
			}
			if hits.Add(1) == 1 && title == "demo-a" {
				close(atA)
				select {
				case <-releaseA:
				case <-r.Context().Done():
					return
				}
			}
			_, _ = fmt.Fprintf(w, `<tv><channel id="demo-a"><display-name>demo-a</display-name></channel>
<programme channel="demo-a" start="20261128100000 +0000" stop="20261128110000 +0000"><title>%s</title></programme></tv>`, title)
		}))
		t.Cleanup(server.Close)
		parsed, err := url.Parse(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	proxyA, proxyB := proxy("demo-a", &hitsA), proxy("demo-b", &hitsB)
	var active atomic.Pointer[url.URL]
	active.Store(proxyA)
	source.SetRound38NativeProxy(t, func(r *http.Request) (*url.URL, error) {
		if r.URL.Hostname() == "demo-a.test" {
			return active.Load(), nil
		}
		return nil, nil
	})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectURL, http.StatusFound)
	}))
	defer origin.Close()
	defer unblock()
	initial := origin.URL + "/demo-a.xml"
	key := source.CaptureSystemProxySnapshot().TransportKey(initial)
	manager := epg.NewManager(t.TempDir(), time.Hour)
	lookup := func() <-chan epg.LookupResult {
		t.Helper()
		snapshot := source.CaptureSystemProxySnapshot()
		if snapshot.TransportKey(initial) != key {
			t.Fatal("redirect-only proxy drift changed the initial transport key")
		}
		spec := epg.SourceSpec{
			URL: initial, TransportKey: key,
			CacheValid: func() bool { return snapshot.CacheValid(initial) },
			NativeHops: snapshot.ObservedNativeHops, ValidateHops: snapshot.ValidateNativeHops,
		}
		result := make(chan epg.LookupResult, 1)
		go func() {
			transport := &http.Transport{Proxy: snapshot.ProxyFunc()}
			defer transport.CloseIdleConnections()
			ch := model.Channel{model.KeyTvgID: "demo-a"}
			result <- manager.Lookup(ctx, &http.Client{Transport: transport}, ch, []epg.SourceSpec{spec}, time.Now())
		}()
		return result
	}
	assertLookup := func(result <-chan epg.LookupResult, title string, cached bool) {
		t.Helper()
		select {
		case got := <-result:
			if len(got.Programs) != 1 || got.Programs[0].Title != title || len(got.Attempts) != 1 ||
				!got.Attempts[0].Success || got.Attempts[0].FromCache != cached {
				t.Fatalf("lookup = %+v, want title=%q and cached=%t", got, title, cached)
			}
		case <-ctx.Done():
			t.Fatalf("lookup for %s blocked", title)
		}
	}
	first := lookup()
	select {
	case <-atA:
	case <-ctx.Done():
		t.Fatal("first lookup did not reach proxy A")
	}
	active.Store(proxyB)
	assertLookup(lookup(), "demo-b", false)
	unblock()
	assertLookup(first, "demo-a", false)
	assertLookup(lookup(), "demo-b", true)
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Errorf("XMLTV proxy requests = %d and %d, want one each", hitsA.Load(), hitsB.Load())
	}
}
