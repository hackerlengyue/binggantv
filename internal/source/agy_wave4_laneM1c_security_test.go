package source

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// agyWave4M1cGzip encodes payload as a single gzip member.
func agyWave4M1cGzip(t *testing.T, payload string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := io.WriteString(zw, payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestSameOriginProxySniffsNonOKBodiesForPlaylists is the regression for the
// non-200 sniffing hole: prefix sniffing used to run only for 200 and byte-zero
// 206 responses, so an extensionless 203 or 4xx body with a generic media type
// reached the player with "#EXTM3U" and its internal URIs intact. Successful
// responses are sniffed. Error statuses are mirrored with a sanitized body.
func TestSameOriginProxySniffsNonOKBodiesForPlaylists(t *testing.T) {
	const internalPlaylist = "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/\n#EXTINF:10,\nfile:///etc/passwd\n"
	for _, tc := range []struct {
		name        string
		status      int
		contentType string
	}{
		{"203 video/mp2t", http.StatusNonAuthoritativeInfo, "video/mp2t"},
		{"203 application/octet-stream", http.StatusNonAuthoritativeInfo, "application/octet-stream"},
		{"404 video/mp2t", http.StatusNotFound, "video/mp2t"},
		{"404 application/octet-stream", http.StatusNotFound, "application/octet-stream"},
		// A 206 without a Content-Range has an unknown offset, not a provably
		// non-zero one, so it cannot be trusted to start mid-representation.
		{"206 without Content-Range", http.StatusPartialContent, "video/mp2t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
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
			wantStatus := http.StatusBadGateway
			if tc.status == http.StatusNotFound {
				wantStatus = tc.status
			}
			if resp.StatusCode != wantStatus {
				t.Fatalf("proxy response = HTTP %d %q, want %d for a %d playlist body", resp.StatusCode, body, wantStatus, tc.status)
			}
			for _, leaked := range []string{"#EXTM3U", "169.254.169.254", "file:///etc/passwd"} {
				if bytes.Contains(body, []byte(leaked)) {
					t.Fatalf("proxy body leaked %q: %q", leaked, body)
				}
			}
		})
	}

	t.Run("non-playlist 404 body is replaced", func(t *testing.T) {
		const page = "not found"
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, page)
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
		if resp.StatusCode != http.StatusNotFound || string(body) != "upstream media request failed\n" {
			t.Fatalf("proxy response = HTTP %d %q, want sanitized 404", resp.StatusCode, body)
		}
	})
}

// TestSameOriginProxyNeverCopiesBodylessStatusBodies is the regression for the
// 205 body copy: Go's net/http treats 205 as body-bearing even though RFC 9110
// forbids content on it, so the proxy used to stream the upstream body to the
// player. A bodyless status must return before a single byte is read, and its
// content framing headers must not be forwarded either.
func TestSameOriginProxyNeverCopiesBodylessStatusBodies(t *testing.T) {
	const leaked = "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/\n"
	var upstreamHits, upstreamBytes atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusResetContent)
		n, _ := io.WriteString(w, leaked)
		upstreamBytes.Store(int64(n))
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
	if upstreamHits.Load() != 1 || upstreamBytes.Load() != int64(len(leaked)) {
		t.Fatalf("upstream served %d hits with %d body bytes, want the fixture's 205 body", upstreamHits.Load(), upstreamBytes.Load())
	}
	if resp.StatusCode != http.StatusResetContent {
		t.Fatalf("proxy response = HTTP %d, want 205", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatalf("proxy copied %d bytes of a 205 body: %q", len(body), body)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("proxy forwarded Content-Encoding %q on a bodyless response", got)
	}
	if resp.ContentLength > 0 {
		t.Fatalf("proxy forwarded Content-Length %d on a bodyless response", resp.ContentLength)
	}
}

// TestSameOriginProxyForcesExplicitAcceptEncoding is the regression for the
// whitespace-only configured value: Go's transport silently adds gzip when the
// header is empty, decompresses only the first coding and deletes every
// Content-Encoding line, so a hidden deflate layer reached the player. The proxy
// now always selects the coding itself; a multi-coding chain stays visible and
// fails closed.
func TestSameOriginProxyForcesExplicitAcceptEncoding(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	wire := agyWave4M1cGzip(t, playlist)
	var sawEncoding atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawEncoding.Store(r.Header.Get("Accept-Encoding"))
		w.Header().Add("Content-Encoding", "gzip")
		w.Header().Add("Content-Encoding", "deflate")
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write(wire)
	}))
	defer upstream.Close()

	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/index.m3u8", SameOriginProxyOptions{
		ProxyURL: upstream.URL,
		Headers:  map[string]string{"Accept-Encoding": "   "},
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
	if got, _ := sawEncoding.Load().(string); got != "gzip" {
		t.Fatalf("upstream Accept-Encoding = %q, want the proxy's explicit gzip", got)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("proxy response = HTTP %d %q, want 502 instead of a decoded multi-coding chain", resp.StatusCode, body)
	}
	if bytes.Contains(body, []byte("#EXTM3U")) || bytes.Contains(body, []byte("segment.ts")) {
		t.Fatalf("502 body exposed playlist content: %q", body)
	}
}

// TestSameOriginProxyForcesIdentityForRanges is the ranged half of the same
// regression: a configured Accept-Encoding must never override the identity
// request a range needs, because the proxy never decodes partial content.
func TestSameOriginProxyForcesIdentityForRanges(t *testing.T) {
	var sawEncoding, sawRange atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawEncoding.Store(r.Header.Get("Accept-Encoding"))
		sawRange.Store(r.Header.Get("Range"))
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-3/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "medi")
	}))
	defer upstream.Close()

	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/live.ts", SameOriginProxyOptions{
		ProxyURL: upstream.URL,
		Headers:  map[string]string{"Accept-Encoding": "gzip"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-3")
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
	if resp.StatusCode != http.StatusPartialContent || string(body) != "medi" {
		t.Fatalf("proxy response = HTTP %d %q, want 206 %q", resp.StatusCode, body, "medi")
	}
	if got, _ := sawEncoding.Load().(string); got != "identity" {
		t.Fatalf("upstream Accept-Encoding = %q, want identity for a range request", got)
	}
	if got, _ := sawRange.Load().(string); got != "bytes=0-3" {
		t.Fatalf("upstream Range = %q, want the client's range", got)
	}
}

// agyWave4M1cFlakyRT fails the first attempt with io.EOF and succeeds after, so
// the retrier above it exercises a second attempt.
type agyWave4M1cFlakyRT struct {
	hits atomic.Int32
	fail bool
}

func (rt *agyWave4M1cFlakyRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.fail && rt.hits.Add(1) == 1 {
		return nil, io.EOF
	}
	if !rt.fail {
		rt.hits.Add(1)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("retried")),
		Request:    req,
	}, nil
}

// TestRestrictedDialTransportPinsRouteAcrossRetries is the regression for the
// outer retrier re-evaluating the proxy policy: a stateful policy answered
// "proxy" for attempt one and "direct" for attempt two, so the retry silently
// switched routes (and could bypass the dial guard). The route must be pinned
// once per request and reused by every attempt.
func TestRestrictedDialTransportPinsRouteAcrossRetries(t *testing.T) {
	proxyURL, err := url.Parse("http://proxy.example.test:8080")
	if err != nil {
		t.Fatal(err)
	}
	var policyCalls atomic.Int32
	policy := func(*http.Request) (*url.URL, error) {
		if policyCalls.Add(1) == 1 {
			return proxyURL, nil
		}
		return nil, nil
	}
	proxied := &agyWave4M1cFlakyRT{fail: true}
	direct := &agyWave4M1cFlakyRT{}
	retrier := &retryingRoundTripper{
		base:    &restrictedDialTransport{policy: policy, direct: direct, proxied: proxied},
		backoff: []time.Duration{time.Millisecond},
		sleep:   func(context.Context, time.Duration) error { return nil },
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://media.example.test/segment.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := retrier.RoundTrip(req)
	if err != nil {
		t.Fatalf("retried request failed: %v (policy calls: %d)", err, policyCalls.Load())
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "retried" {
		t.Fatalf("retried response = HTTP %d %q, want 200 %q", resp.StatusCode, body, "retried")
	}
	if got := policyCalls.Load(); got != 1 {
		t.Fatalf("proxy policy evaluated %d times, want exactly 1 across both attempts", got)
	}
	if got := proxied.hits.Load(); got != 2 {
		t.Fatalf("proxied transport saw %d attempts, want both attempts through the pinned proxy", got)
	}
	if got := direct.hits.Load(); got != 0 {
		t.Fatalf("direct transport saw %d attempts; the second attempt re-evaluated the route", got)
	}
}

// TestSameOriginProxyRetriesByteZero416BeforeDecoding is the regression for the
// 416 fallback: a coded, empty 416 body used to fail gzip decoding inside fetch
// before the handler could retry without Range. The status must be classified
// first, and the retry must still return the rewritten 200 playlist.
func TestSameOriginProxyRetriesByteZero416BeforeDecoding(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	var mu sync.Mutex
	var ranges []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		if rng != "" {
			// A byte-zero range is rejected with a coded, empty error body.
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
	req.Header.Set("Range", "bytes=0-")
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
		t.Fatalf("proxy response = HTTP %d %q, want 200 from the 416 retry (gzip decoding must not preempt it)", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte("#EXTM3U")) || !bytes.Contains(body, []byte("/p/")) || bytes.Contains(body, []byte("segment.ts")) {
		t.Fatalf("retried playlist was not rewritten: %q", body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) != 2 || !strings.HasPrefix(ranges[0], "bytes=0-") || ranges[1] != "" {
		t.Fatalf("origin ranges = %q, want a byte-zero range followed by one unranged GET", ranges)
	}
}
