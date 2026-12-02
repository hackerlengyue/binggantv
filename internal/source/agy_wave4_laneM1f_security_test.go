package source

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/netx"
)

// TestSameOriginProxyRejectsJunkSignatureOnEveryMIME is the regression for the
// extensionless 200 application/octet-stream body that began with "#EXTM3Ujunk":
// the strict header check failed, no other branch claimed the body, and it was
// streamed raw with its internal URIs intact. A body that starts with the
// signature but does not terminate the token must fail closed for every MIME
// type and status instead of reaching the streaming path.
func TestSameOriginProxyRejectsJunkSignatureOnEveryMIME(t *testing.T) {
	const leaked = "#EXTM3Ujunk\nhttp://169.254.169.254/secret.ts\n"
	for _, contentType := range []string{
		"application/octet-stream",
		"video/mp2t",
		"application/vnd.apple.mpegurl",
	} {
		t.Run(contentType, func(t *testing.T) {
			var hits atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", contentType)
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
				t.Fatalf("proxy response = HTTP %d %q, want 502 for an extended signature", resp.StatusCode, body)
			}
			for _, forbidden := range []string{"#EXTM3U", "169.254.169.254", "secret.ts"} {
				if bytes.Contains(body, []byte(forbidden)) {
					t.Fatalf("502 body leaked %q: %q", forbidden, body)
				}
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("upstream served %d requests, want exactly 1 with no retry", got)
			}
		})
	}
}

// TestSameOriginProxyRewritesValidSignatureVariants keeps the legitimate paths
// working after the strict token check: both LF- and CRLF-terminated signatures
// still mark the body as a manifest and rewrite its URIs.
func TestSameOriginProxyRewritesValidSignatureVariants(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lineEnding string
	}{
		{"LF", "\n"},
		{"CRLF", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			playlist := "#EXTM3U" + tc.lineEnding + "#EXTINF:10," + tc.lineEnding + "segment.ts" + tc.lineEnding
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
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
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("proxy response = HTTP %d %q, want 200", resp.StatusCode, body)
			}
			if !bytes.Contains(body, []byte("#EXTM3U")) || !bytes.Contains(body, []byte("/p/")) ||
				bytes.Contains(body, []byte("segment.ts")) {
				t.Fatalf("valid playlist was not rewritten: %q", body)
			}
		})
	}
}

// TestSameOriginProxyRetryRejectsJunkAcrossSampleBoundary is the regression for
// validating the retried manifest against a capped HTTPHTMLSampleSize sample:
// leading spaces push "#EXTM3U" to the very end of the 4096-byte sample, so with
// atEOF assumed the prefix looked like a complete token while the full body
// continued with "junk". The whole buffered body must be validated, and the
// extended token rejected.
func TestSameOriginProxyRetryRejectsJunkAcrossSampleBoundary(t *testing.T) {
	retriedBody := strings.Repeat(" ", netx.HTTPHTMLSampleSize-len("#EXTM3U")) +
		"#EXTM3Ujunk\nsegment.ts\n"
	var mu sync.Mutex
	var ranges []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		if rng != "" {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", "bytes 0-6/1000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "#EXTM3U")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, retriedBody)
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
	req.Header.Set("Range", "bytes=0-6")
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
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("proxy response = HTTP %d %q, want 502 for the junk token past the sample boundary", resp.StatusCode, body)
	}
	for _, forbidden := range []string{"#EXTM3U", "segment.ts"} {
		if bytes.Contains(body, []byte(forbidden)) {
			t.Fatalf("502 body leaked %q: %q", forbidden, body)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) != 2 || ranges[0] != "bytes=0-6" || ranges[1] != "" {
		t.Fatalf("origin ranges = %q, want the client range followed by one unranged retry", ranges)
	}
}

// TestSameOriginProxyDoesNotRetryShortSignatureWithoutEOF is the regression for
// treating a "#E" fragment as a truncated range before the body had ended: a
// chunked 206 whose first sample ended with leading whitespace plus "#E" and
// whose continuation was ordinary media triggered a spurious unranged playlist
// retry. Only EOF after the short fragment may select the retry; here the ranged
// body must stream through unchanged in one request.
func TestSameOriginProxyDoesNotRetryShortSignatureWithoutEOF(t *testing.T) {
	const (
		// 16 spaces + "#E" fills the 16-byte sample with only a signature
		// prefix once leading whitespace is trimmed.
		prefix = "                #E"
		suffix = "NOTPLAYLIST-0123456789abcdef"
	)
	payload := prefix + suffix
	var hits atomic.Int64
	var sawRange atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, "#EXTM3U\nsegment.ts\n")
			return
		}
		hits.Add(1)
		sawRange.Store(r.Header.Get("Range"))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", "bytes 0-45/64")
		w.WriteHeader(http.StatusPartialContent)
		// Two chunks with no EOF between them: the first sample alone sees
		// only whitespace and "#E".
		if _, err := io.WriteString(w, prefix); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		_, _ = io.WriteString(w, suffix)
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
	req.Header.Set("Range", "bytes=0-45")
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
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("proxy response = HTTP %d %q, want the streamed 206", resp.StatusCode, body)
	}
	if string(body) != payload {
		t.Fatalf("streamed body = %q, want %q", body, payload)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream served %d requests, want exactly 1 without a spurious retry", got)
	}
	if got, _ := sawRange.Load().(string); got != "bytes=0-45" {
		t.Fatalf("upstream Range = %q, want the client range once", got)
	}
}

// TestSameOriginProxyTruncatedGzipRetryIsIdentityOnly is the regression for the
// truncated-gzip 206 retry fetching with gzip negotiation: a coded 200 retry was
// decoded and accepted, bypassing the identity-only contract of the 206
// playlist retry. The retry must ask for identity; a coded body fails closed,
// while an identity manifest is still rewritten and served.
func TestSameOriginProxyTruncatedGzipRetryIsIdentityOnly(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	wire := agyWave4M1cGzip(t, playlist)

	for _, tc := range []struct {
		name     string
		coded    bool
		wantCode int
	}{
		{"coded retry fails closed", true, http.StatusBadGateway},
		{"identity retry is rewritten", false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var retryEncoding atomic.Value
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Type", "video/mp2t")
					w.Header().Set("Content-Encoding", "gzip")
					w.Header().Set("Content-Range", "bytes 0-1/100")
					w.WriteHeader(http.StatusPartialContent)
					// A gzip header cut off after its magic bytes: the proxy
					// cannot sample it and must retry without Range.
					_, _ = w.Write([]byte{0x1f, 0x8b})
					return
				}
				retryEncoding.Store(r.Header.Get("Accept-Encoding"))
				if tc.coded {
					w.Header().Set("Content-Encoding", "gzip")
					w.Header().Set("Content-Type", "application/octet-stream")
					_, _ = w.Write(wire)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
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
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("proxy response = HTTP %d %q, want %d", resp.StatusCode, body, tc.wantCode)
			}
			if got, _ := retryEncoding.Load().(string); got != "identity" {
				t.Fatalf("retry Accept-Encoding = %q, want identity", got)
			}
			if tc.coded {
				for _, forbidden := range []string{"#EXTM3U", "segment.ts"} {
					if bytes.Contains(body, []byte(forbidden)) {
						t.Fatalf("502 body leaked %q: %q", forbidden, body)
					}
				}
				return
			}
			if !bytes.Contains(body, []byte("#EXTM3U")) || !bytes.Contains(body, []byte("/p/")) ||
				bytes.Contains(body, []byte("segment.ts")) {
				t.Fatalf("identity retry was not rewritten: %q", body)
			}
		})
	}
}

// TestSameOriginProxyRejectsInformationalStatus is the regression for mirroring
// an upstream 101 Switching Protocols (and any other 1xx) without forwarding the
// upgrade: the proxy emitted an incomplete protocol switch. Informational
// responses now fail closed with 502, directly and on a retry.
func TestSameOriginProxyRejectsInformationalStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Range", "bytes 0-1/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte{0x1f, 0x8b})
			return
		}
		w.Header().Set("Upgrade", "websocket")
		w.Header().Set("Connection", "Upgrade")
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	defer upstream.Close()

	for _, tc := range []struct {
		name string
		rng  string
	}{
		{"direct 101", ""},
		{"101 on retry", "bytes=0-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			if tc.rng != "" {
				req.Header.Set("Range", tc.rng)
			}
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
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("proxy response = HTTP %d %q, want 502 for an informational upstream", resp.StatusCode, body)
			}
			if bytes.Contains(body, []byte("Switching Protocols")) || bytes.Contains(body, []byte("websocket")) {
				t.Fatalf("502 body leaked the upgrade response: %q", body)
			}
		})
	}
}

// TestSameOriginProxyMirrorsSupportedBodylessStatuses pins the remaining
// bodyless mirror contract: 204, 205 and 304 still pass through with their
// status and no body bytes.
func TestSameOriginProxyMirrorsSupportedBodylessStatuses(t *testing.T) {
	const leaked = "#EXTM3U\nsegment.ts\n"
	for _, status := range []int{
		http.StatusNoContent,
		http.StatusResetContent,
		http.StatusNotModified,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				w.WriteHeader(status)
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
			if resp.StatusCode != status {
				t.Fatalf("proxy response = HTTP %d %q, want %d", resp.StatusCode, body, status)
			}
			if len(body) != 0 {
				t.Fatalf("bodyless %d response carried %d bytes: %q", status, len(body), body)
			}
		})
	}
}
