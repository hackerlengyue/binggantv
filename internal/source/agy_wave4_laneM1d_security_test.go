package source

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// TestSameOriginProxySniffsZeroPaddedOrMalformedContentRange is the regression
// for the Content-Range prefix check: "bytes 00-..." and a malformed header both
// slipped past the literal "bytes 0-" test, so an extensionless 206 could stream
// a manifest without sniffing, rewriting or URI validation.
func TestSameOriginProxySniffsZeroPaddedOrMalformedContentRange(t *testing.T) {
	const internalPlaylist = "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/\n"
	for _, tc := range []struct {
		name         string
		contentRange string
	}{
		{"zero offset", "bytes 0-511/1024"},
		{"zero-padded offset", "bytes 00-511/1024"},
		{"malformed", "bogus"},
		{"unsatisfied range", "bytes */1024"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				w.Header().Set("Content-Range", tc.contentRange)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, internalPlaylist)
			}))
			defer upstream.Close()

			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/live", SameOriginProxyOptions{
				ProxyURL: upstream.URL,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()

			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Get(local)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("proxy response = HTTP %d %q, want 502 for a sniffed %q playlist", resp.StatusCode, body, tc.contentRange)
			}
			for _, leaked := range []string{"#EXTM3U", "169.254.169.254"} {
				if bytes.Contains(body, []byte(leaked)) {
					t.Fatalf("502 body leaked %q: %q", leaked, body)
				}
			}
		})
	}
}

// TestSameOriginProxyRejectsBodylessPlaylistRetry is the regression for the
// unranged playlist retry: when a ranged 206 was retried without Range, a 205
// (or any other bodyless status) from the retry skipped the bodyless gate and
// its body reached the streaming loop.
func TestSameOriginProxyRejectsBodylessPlaylistRetry(t *testing.T) {
	const leaked = "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/\n"
	var mu sync.Mutex
	var ranges []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		if rng != "" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Range", "bytes 0-1/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "#E")
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusResetContent)
		_, _ = io.WriteString(w, leaked)
	}))
	defer upstream.Close()

	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/live", SameOriginProxyOptions{
		ProxyURL: upstream.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-1")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusResetContent {
		t.Fatalf("proxy response = HTTP %d %q, want the retry's 205", resp.StatusCode, body)
	}
	if len(body) != 0 {
		t.Fatalf("proxy copied %d bytes of the retried 205 body: %q", len(body), body)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("proxy forwarded Content-Encoding %q on a bodyless response", got)
	}
	if resp.ContentLength > 0 {
		t.Fatalf("proxy forwarded Content-Length %d on a bodyless response", resp.ContentLength)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) != 2 || ranges[0] != "bytes=0-1" || ranges[1] != "" {
		t.Fatalf("origin ranges = %q, want the client's range followed by one unranged retry", ranges)
	}
}

// TestSameOriginProxyRangedPlaylistRetryKeepsValidation pins the extensionless
// HLS contract AVPlayer relies on: a client range answered with a 206 manifest
// is retried without Range, and the retried 200 is fully revalidated and
// rewritten rather than forwarded raw.
func TestSameOriginProxyRangedPlaylistRetryKeepsValidation(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	for _, tc := range []struct {
		name        string
		contentType string
		body        string
		wantStatus  int
		wantRewrite bool
	}{
		{name: "retried full playlist is rewritten", contentType: "video/mp2t", body: playlist, wantStatus: http.StatusOK, wantRewrite: true},
		{name: "retried non-manifest is rejected", contentType: "video/mp2t", body: "not a playlist", wantStatus: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					// A generic MIME type must not hide the ranged manifest: the
					// signature prefix alone selects the unranged retry.
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Range", "bytes 0-1/100")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, "#E")
					return
				}
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer upstream.Close()

			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/live", SameOriginProxyOptions{
				ProxyURL: upstream.URL,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", "bytes=0-1")
			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("proxy response = HTTP %d %q, want %d", resp.StatusCode, body, tc.wantStatus)
			}
			if tc.wantRewrite {
				if !bytes.Contains(body, []byte("/p/")) || bytes.Contains(body, []byte("segment.ts")) {
					t.Fatalf("retried playlist was not rewritten: %q", body)
				}
			} else if bytes.Contains(body, []byte("#EXTM3U")) {
				t.Fatalf("rejected retry leaked playlist content: %q", body)
			}
		})
	}
}

// TestSameOriginProxyHeadPlaylistDoesNotReadBody is the regression for HEAD
// probes: they used to run through playlist buffering and rewriting, reading an
// upstream body they never forward. A HEAD must answer from the upstream headers
// immediately, even when the origin stalls the body after its headers.
func TestSameOriginProxyHeadPlaylistDoesNotReadBody(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	for _, path := range []string{"/index.m3u8", "/live"} {
		t.Run(path, func(t *testing.T) {
			headersSent := make(chan struct{})
			var headersOnce sync.Once
			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				w.Header().Set("Content-Length", strconv.Itoa(len(playlist)))
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				headersOnce.Do(func() { close(headersSent) })
				<-release
				_, _ = io.WriteString(w, playlist)
			}))
			defer upstream.Close()
			defer releaseOnce()

			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10"+path, SameOriginProxyOptions{
				ProxyURL: upstream.URL,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, local, nil)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("HEAD %s: %v (the proxy waited for a body it must not read)", path, err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-headersSent:
			case <-time.After(time.Second):
				t.Fatal("upstream never reached its header flush")
			}
			if resp.StatusCode != http.StatusOK || len(body) != 0 {
				t.Fatalf("HEAD response = HTTP %d with %d body bytes, want 200 and none", resp.StatusCode, len(body))
			}
			if resp.ContentLength > 0 {
				t.Fatalf("HEAD forwarded upstream playlist Content-Length %d, which a GET would rewrite", resp.ContentLength)
			}
			releaseOnce()
		})
	}
}

// TestSameOriginProxyRetriesZeroPaddedByteZero416 is the regression for the
// literal "bytes=0-" prefix: "Range: bytes=00-" missed the byte-zero check, so a
// coded empty 416 was never retried without Range and the player received the
// error instead of the rewritten playlist.
func TestSameOriginProxyRetriesZeroPaddedByteZero416(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	var mu sync.Mutex
	var ranges []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		if rng != "" {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "video/mp2t")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, playlist)
	}))
	defer upstream.Close()

	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/live", SameOriginProxyOptions{
		ProxyURL: upstream.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=00-")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy response = HTTP %d %q, want 200 from the zero-padded 416 retry", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte("#EXTM3U")) || !bytes.Contains(body, []byte("/p/")) || bytes.Contains(body, []byte("segment.ts")) {
		t.Fatalf("retried playlist was not rewritten: %q", body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) != 2 || ranges[0] != "bytes=00-" || ranges[1] != "" {
		t.Fatalf("origin ranges = %q, want the zero-padded range followed by one unranged GET", ranges)
	}
}

func TestContentRangeHasNonZeroStart(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   bool
	}{
		{nil, false},
		{[]string{""}, false},
		{[]string{"bytes 0-511/1024"}, false},
		{[]string{"bytes 00-511/1024"}, false},
		{[]string{"bytes 000-511/1024"}, false},
		{[]string{"bytes */1024"}, false},
		{[]string{"bogus"}, false},
		{[]string{"bytes 1-511/1024"}, true},
		{[]string{"BYTES 1-511/1024"}, true},
		{[]string{"bytes 1-511/*"}, true},
		{[]string{"bytes 1-511/511"}, false},
		{[]string{"bytes 1-0/1024"}, false},
		{[]string{"bytes  1-511/1024"}, false},
		{[]string{"bytes 1-511"}, false},
		{[]string{" bytes 1-511/1024 "}, true},
		{[]string{"\tbytes 1-511/1024\t"}, true},
		{[]string{"bytes 1-511/1024 "}, false},
		{[]string{" bytes 1-511/1024"}, false},
		// Repeated Content-Range fields have no trustworthy offset, whichever
		// of the two the header parser lists first.
		{[]string{"bytes 1-31/64", "bytes 0-30/64"}, false},
		{[]string{"bytes 0-30/64", "bytes 1-31/64"}, false},
	} {
		if got := contentRangeHasNonZeroStart(tc.values); got != tc.want {
			t.Errorf("contentRangeHasNonZeroStart(%q) = %v, want %v", tc.values, got, tc.want)
		}
	}
}

func TestIsByteZeroRangeHeader(t *testing.T) {
	for _, tc := range []struct {
		hdr  string
		want bool
	}{
		{"", false},
		{"bytes=0-", true},
		{"bytes=00-", true},
		{"bytes=000-1023", true},
		{"BYTES=0-1023", true},
		{"bytes= 0-1023", true},
		{"bytes=1-1023", false},
		{"bytes=-1023", false},
		{"items=0-", false},
		{"bytes=0", false},
	} {
		if got := isByteZeroRangeHeader(tc.hdr); got != tc.want {
			t.Errorf("isByteZeroRangeHeader(%q) = %v, want %v", tc.hdr, got, tc.want)
		}
	}
}
