package testmedia

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// GzipPayload encodes a fixture with optional padding in the gzip header.
func GzipPayload(t *testing.T, data []byte, extraBytes int, comment string) []byte {
	t.Helper()
	return gzipPayload(t, data, gzip.DefaultCompression, extraBytes, comment)
}

// StoredGzipPayload encodes a fixture with an uncompressed deflate block.
func StoredGzipPayload(t *testing.T, data []byte) []byte {
	t.Helper()
	return gzipPayload(t, data, gzip.NoCompression, 0, "")
}

func gzipPayload(t *testing.T, data []byte, level, extraBytes int, comment string) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := gzip.NewWriterLevel(&b, level)
	if err != nil {
		t.Fatal(err)
	}
	if extraBytes > 0 {
		w.Extra = bytes.Repeat([]byte("a"), extraBytes)
	}
	w.Comment = comment
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// GzipPartialProbeOrigin serves a gzip partial response when a range is requested.
func GzipPartialProbeOrigin(t *testing.T, full, partial []byte) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var ranges []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Encoding", "gzip")
		body, status := full, http.StatusOK
		if rng != "" && partial != nil {
			body, status = partial, http.StatusPartialContent
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(full)))
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(origin.Close)
	return origin, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), ranges...)
	}
}

// GzipProbeOrigin serves an encoded fixture, optionally honoring the request range.
func GzipProbeOrigin(t *testing.T, data []byte, serveRange bool) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var ranges []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("origin Accept-Encoding = %q", r.Header.Get("Accept-Encoding"))
		}
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Encoding", "gzip")
		if serveRange {
			http.ServeContent(w, r, "demo-a", time.Time{}, bytes.NewReader(data))
		} else {
			_, _ = w.Write(data)
		}
	}))
	t.Cleanup(origin.Close)
	return origin, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), ranges...)
	}
}

// GzipHLSOrigin serves the same playlist with several upstream range behaviors.
func GzipHLSOrigin(t *testing.T, segment []byte) (*httptest.Server, func(string) []string) {
	t.Helper()
	const manifest = "#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXTINF:3.0,\ndemo-b.ts\n#EXT-X-ENDLIST\n"
	playlist := GzipPayload(t, []byte(manifest), 0, "")
	binary := GzipPayload(t, segment, 0, "")
	comment := strings.Repeat("a", 120)
	longPlaylist := GzipPayload(t, []byte(manifest), 696-len(playlist)-2-len(comment)-1, comment)
	longBinary := GzipPayload(t, []byte("\x00\x01\x02demo-a"), 534, comment)
	var deflate bytes.Buffer
	deflater := zlib.NewWriter(&deflate)
	if _, err := deflater.Write(segment); err != nil {
		t.Fatal(err)
	}
	if err := deflater.Close(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	ranges := make(map[string][]string)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("origin Accept-Encoding = %q", r.Header.Get("Accept-Encoding"))
		}
		if r.Header.Get("X-Demo") != "sample-header" {
			t.Errorf("origin X-Demo = %q", r.Header.Get("X-Demo"))
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.Method == http.MethodHead {
			return
		}

		rng := r.Header.Get("Range")
		mu.Lock()
		ranges[r.URL.Path] = append(ranges[r.URL.Path], rng)
		mu.Unlock()
		body := playlist
		switch r.URL.Path {
		case "/demo-b.ts":
			_, _ = w.Write(segment)
			return
		case "/demo-c.bin":
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(deflate.Bytes())
			return
		case "/demo-d.bin":
			body = binary
		case "/demo-long":
			body = longPlaylist
		case "/demo-long.bin":
			body = longBinary
		}

		w.Header().Set("Content-Encoding", "GZip")
		if r.URL.Path == "/demo-retry" && rng != "" {
			// The range error can have a body unrelated to the media.
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		status := http.StatusOK
		if rng != "" {
			var end int
			switch r.URL.Path {
			case "/demo-partial", "/demo-d.bin":
				end = len(body) - 9 // omit the gzip trailer
			case "/demo-typed":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				end = 9 // only the gzip header
			case "/demo-header":
				end = 9
			case "/demo-long", "/demo-long.bin":
				end = 511
				w.Header().Set("Accept-Ranges", "bytes")
			}
			if end != 0 {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", end, len(body)))
				body = body[:end+1]
				status = http.StatusPartialContent
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(origin.Close)
	return origin, func(path string) []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), ranges[path]...)
	}
}

func CheckGzipHLS(t *testing.T, client *http.Client, localURL, segmentPrefix string, segment []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, localURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-")
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.HasPrefix(body, []byte("#EXTM3U\n")) ||
		!bytes.HasSuffix(body, []byte("#EXT-X-ENDLIST\n")) ||
		resp.Header.Get("Content-Encoding") != "" || resp.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" ||
		resp.ContentLength != int64(len(body)) {
		t.Fatalf("response status=%d headers=%v body=%q error=%v", resp.StatusCode, resp.Header, body, err)
	}
	var segmentPath string
	for line := range strings.Lines(string(body)) {
		if strings.HasPrefix(line, segmentPrefix) {
			segmentPath = strings.TrimSpace(line)
		}
	}
	if segmentPath == "" {
		t.Fatalf("playlist has no rewritten local segment: %s", body)
	}
	segmentURL, err := req.URL.Parse(segmentPath)
	if err != nil || segmentURL.Host != req.URL.Host {
		t.Fatalf("segment URL=%v error=%v", segmentURL, err)
	}
	checkGzipHLSSegment(t, client, segmentURL, segment)
}

func checkGzipHLSSegment(t *testing.T, client *http.Client, segmentURL *url.URL, segment []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, segmentURL.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(body, segment) {
		t.Fatalf("segment status=%d size=%d, want %d, error=%v", resp.StatusCode, len(body), len(segment), err)
	}
}

func CheckHLSWithFFTools(t *testing.T, ffmpeg, ffprobe, localURL string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	probe := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "csv=p=0", localURL)
	probeOut, err := probe.CombinedOutput()
	if err != nil || !strings.Contains(string(probeOut), fmt.Sprintf("%d,%d", Width, Height)) {
		t.Fatalf("FFprobe failed to inspect %s: %v\n%s", localURL, err, probeOut)
	}
	decode := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", localURL,
		"-map", "0:v:0", "-frames:v", "1", "-f", "null", "-")
	if out, err := decode.CombinedOutput(); err != nil {
		t.Fatalf("FFmpeg failed to decode %s: %v\n%s", localURL, err, out)
	}
}

func CheckEncodedPassthrough(t *testing.T, client *http.Client, upstream, local string, headers map[string]string) {
	t.Helper()
	fetch := func(target string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		req.Header.Set("Range", "bytes=0-")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, data
	}
	want, wantBody := fetch(upstream)
	got, gotBody := fetch(local)
	if !bytes.Equal(gotBody, wantBody) || got.StatusCode != want.StatusCode {
		t.Fatalf("passthrough status=%d headers=%v body=%x, want status=%d headers=%v body=%x",
			got.StatusCode, got.Header, gotBody, want.StatusCode, want.Header, wantBody)
	}
	for _, header := range []string{"Content-Encoding", "Content-Range", "Content-Length", "Content-Type", "Accept-Ranges"} {
		if got.Header.Get(header) != want.Header.Get(header) {
			t.Errorf("passthrough %s = %q, want %q", header, got.Header.Get(header), want.Header.Get(header))
		}
	}
}

// CheckInvalidGzipPlaylists exercises error responses before a relay sends its headers.
func CheckInvalidGzipPlaylists(t *testing.T, start func(*testing.T, string) string) {
	t.Helper()
	manifest := StoredGzipPayload(t, []byte("#EXTM3U\n#EXTINF:3,demo-a\ndemo-b.ts\n"))
	for _, tc := range []struct {
		name, rangeHeader, mediaType string
		payload                      []byte
		want                         string
	}{
		{name: "truncated sniff", mediaType: "application/octet-stream", payload: manifest[:18], want: "unexpected EOF"},
		{name: "HTML MIME", rangeHeader: "bytes=0-", mediaType: "text/html; charset=utf-8",
			payload: GzipPayload(t, []byte("demo-a"), 0, ""), want: "upstream returned invalid HLS playlist"},
		{name: "HTML body containing a playlist marker", rangeHeader: "bytes=0-", mediaType: "application/octet-stream",
			payload: GzipPayload(t, []byte("<!DOCTYPE html><html><body>#EXTM3U</body></html>"), 0, ""), want: "upstream returned invalid HLS playlist"},
		{name: "missing playlist marker", rangeHeader: "bytes=0-", mediaType: "application/octet-stream",
			payload: GzipPayload(t, []byte("demo-a"), 0, ""), want: "upstream returned invalid HLS playlist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var ranges []string
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rng := r.Header.Get("Range")
				mu.Lock()
				ranges = append(ranges, rng)
				mu.Unlock()
				payload, mediaType, code := tc.payload, tc.mediaType, http.StatusOK
				if rng != "" {
					payload, mediaType, code = manifest[:10], "application/vnd.apple.mpegurl", http.StatusPartialContent
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-9/%d", len(manifest)))
				}
				w.Header().Set("Content-Type", mediaType)
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				w.WriteHeader(code)
				_, _ = w.Write(payload)
			}))
			t.Cleanup(origin.Close)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, start(t, origin.URL+"/demo-a"), nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", tc.rangeHeader)
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusBadGateway || strings.TrimSpace(string(body)) != tc.want {
				t.Fatalf("relay HTTP %d body=%q error=%v, want 502 %q", resp.StatusCode, body, err, tc.want)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.rangeHeader == "" {
				if len(ranges) != 1 || ranges[0] != "" {
					t.Fatalf("origin ranges = %q, want one unranged GET", ranges)
				}
			} else if len(ranges) != 2 || ranges[0] != tc.rangeHeader || ranges[1] != "" {
				t.Fatalf("origin ranges = %q, want range followed by one unranged GET", ranges)
			}
		})
	}
}
