package source

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSameOriginProxySniffsUntrustedContentRange is the regression for the
// ambiguous 206 offset: only the first Content-Range line was consulted, so
// "bytes 1-31/64" followed by "bytes 0-30/64" looked mid-representation and the
// manifest body was streamed raw. strings.TrimSpace also accepted a trailing
// NBSP as a valid field value. Missing, repeated or non-HTTP-whitespace-wrapped
// ranges keep the body a sniffing candidate and a detected manifest is rejected.
func TestSameOriginProxySniffsUntrustedContentRange(t *testing.T) {
	const internalPlaylist = "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/\n"
	for _, tc := range []struct {
		name   string
		values []string
	}{
		{"duplicate non-zero first", []string{"bytes 1-31/64", "bytes 0-30/64"}},
		{"duplicate zero first", []string{"bytes 0-30/64", "bytes 1-31/64"}},
		{"trailing NBSP", []string{"bytes 1-31/64 "}},
		{"leading NBSP", []string{" bytes 1-31/64"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				for _, value := range tc.values {
					w.Header().Add("Content-Range", value)
				}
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
				t.Fatalf("proxy response = HTTP %d %q, want 502 for an ambiguous Content-Range %q", resp.StatusCode, body, tc.values)
			}
			for _, leaked := range []string{"#EXTM3U", "169.254.169.254"} {
				if bytes.Contains(body, []byte(leaked)) {
					t.Fatalf("502 body leaked %q: %q", leaked, body)
				}
			}
		})
	}
}

// TestSameOriginProxyConfiguredRangeDoesNotAuthorizePlaylistRetry pins the
// client-range contract: a Range configured for the upstream request must never
// authorize an unranged playlist retry when the player sent no Range at all.
// The unsolicited 206 is rejected instead of being rewritten and served.
func TestSameOriginProxyConfiguredRangeDoesNotAuthorizePlaylistRetry(t *testing.T) {
	const internalPlaylist = "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/\n"
	var hits, ranges atomic.Int64
	var sawRange atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Range") != "" {
			ranges.Add(1)
		}
		sawRange.Store(r.Header.Get("Range"))
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Content-Range", "bytes 0-511/1024")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, internalPlaylist)
	}))
	defer upstream.Close()

	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/live", SameOriginProxyOptions{
		ProxyURL: upstream.URL,
		Headers:  map[string]string{"Range": "bytes=0-511"},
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
		t.Fatalf("proxy response = HTTP %d %q, want 502 for an unsolicited ranged playlist", resp.StatusCode, body)
	}
	if bytes.Contains(body, []byte("#EXTM3U")) || bytes.Contains(body, []byte("169.254.169.254")) {
		t.Fatalf("502 body leaked playlist content: %q", body)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream served %d requests, want exactly 1 without a client-authorized retry", got)
	}
	if got := ranges.Load(); got != 1 {
		t.Fatalf("upstream saw %d ranged requests, want the configured range once", got)
	}
	if got, _ := sawRange.Load().(string); got != "bytes=0-511" {
		t.Fatalf("upstream Range = %q, want the configured range", got)
	}
}

// TestSameOriginProxyRetriesTruncatedManifestSignature is the regression for a
// range that ends inside the manifest signature. A client asking for
// "bytes=0-1" received "#E", which is shorter than "#EXTM3U" and was streamed
// as generic media. The fragment now selects the unranged retry, which must ask
// for identity and rewrite the verified manifest.
func TestSameOriginProxyRetriesTruncatedManifestSignature(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	type upstreamHit struct {
		rng, encoding string
	}
	var mu sync.Mutex
	var hits []upstreamHit
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, upstreamHit{rng: r.Header.Get("Range"), encoding: r.Header.Get("Accept-Encoding")})
		mu.Unlock()
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", "bytes 0-1/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "#E")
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
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy response = HTTP %d %q, want 200 from the verified retry", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte("#EXTM3U")) || !bytes.Contains(body, []byte("/p/")) || bytes.Contains(body, []byte("segment.ts")) {
		t.Fatalf("retried playlist was not rewritten: %q", body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 2 {
		t.Fatalf("upstream hits = %+v, want the ranged probe and one unranged retry", hits)
	}
	if hits[0].rng != "bytes=0-1" || hits[0].encoding != "identity" {
		t.Fatalf("ranged probe = %+v, want the client range with identity", hits[0])
	}
	if hits[1].rng != "" || hits[1].encoding != "identity" {
		t.Fatalf("unranged retry = %+v, want no range and identity", hits[1])
	}
}

// TestSameOriginProxyRangedRetryRejectsExtendedSignature is the regression for
// "#EXTM3Ujunk": the retried manifest check used strings.Contains, so a body
// that merely began with the signature plus junk was rewritten as a playlist.
// The token must end the line before a retried body is accepted.
func TestSameOriginProxyRangedRetryRejectsExtendedSignature(t *testing.T) {
	var mu sync.Mutex
	var ranges []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", "bytes 0-6/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "#EXTM3U")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, "#EXTM3Ujunk\nsegment.ts\n")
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
		t.Fatalf("proxy response = HTTP %d %q, want 502 for the extended signature", resp.StatusCode, body)
	}
	if bytes.Contains(body, []byte("#EXTM3U")) || bytes.Contains(body, []byte("segment.ts")) {
		t.Fatalf("rejected retry leaked manifest content: %q", body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) != 2 || ranges[0] != "bytes=0-6" || ranges[1] != "" {
		t.Fatalf("origin ranges = %q, want the client range followed by one unranged retry", ranges)
	}
}

// TestSameOriginProxyRejectsJunkPrefixedPlaylistBody guards the strict token
// check for playlist-shaped responses: a body whose leading token is not exactly
// "#EXTM3U" is not a valid manifest, so it fails closed with 502 instead of
// being rewritten or streamed raw.
func TestSameOriginProxyRejectsJunkPrefixedPlaylistBody(t *testing.T) {
	const body = "#EXTM3Ujunk\nsegment.ts\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, body)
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
	rejected, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("proxy response = HTTP %d %q, want 502 for the extended signature", resp.StatusCode, rejected)
	}
	if bytes.Contains(rejected, []byte("#EXTM3U")) || bytes.Contains(rejected, []byte("segment.ts")) {
		t.Fatalf("rejected junk-prefixed playlist leaked content: %q", rejected)
	}
}

// TestSameOriginProxyRangedRetryFailsClosedOnContentCoding pins the coding
// contract for the unranged playlist retry: it negotiates identity and never
// decodes, so an origin that codes the retried manifest anyway is rejected
// with 502 instead of being decoded and rewritten.
func TestSameOriginProxyRangedRetryFailsClosedOnContentCoding(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	wire := agyWave4M1cGzip(t, playlist)
	var mu sync.Mutex
	var retryEncoding atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", "bytes 0-6/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "#EXTM3U")
			return
		}
		mu.Lock()
		retryEncoding.Store(r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(wire)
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
		t.Fatalf("proxy response = HTTP %d %q, want 502 for a coded retry", resp.StatusCode, body)
	}
	if bytes.Contains(body, []byte("#EXTM3U")) || bytes.Contains(body, []byte("segment.ts")) {
		t.Fatalf("rejected coded retry leaked manifest content: %q", body)
	}
	if got, _ := retryEncoding.Load().(string); got != "identity" {
		t.Fatalf("retry Accept-Encoding = %q, want identity", got)
	}
}

// TestSameOriginProxyTruncatedGzipRetryMirrorsBodyless is the regression for a
// truncated-gzip 206 whose unranged retry answers with a bodyless status. The
// retry used to be closed and dropped, so the handler kept the coded 206 and
// returned 502 instead of mirroring the 205 without its body.
func TestSameOriginProxyTruncatedGzipRetryMirrorsBodyless(t *testing.T) {
	const leaked = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	var mu sync.Mutex
	var ranges []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		if rng != "" {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Range", "bytes 0-1/100")
			w.WriteHeader(http.StatusPartialContent)
			// A gzip header cut off after its magic bytes: the proxy cannot
			// sample it and must retry without Range.
			_, _ = w.Write([]byte{0x1f, 0x8b})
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
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) != 2 || ranges[0] != "bytes=0-1" || ranges[1] != "" {
		t.Fatalf("origin ranges = %q, want the client range followed by one unranged retry", ranges)
	}
}

// m1eRawResponse reads a proxy response over a raw TCP connection so the test
// can inspect the actual HTTP/1.1 framing headers net/http writes.
func m1eRawResponse(t *testing.T, rawURL string) (head, body string) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", u.RequestURI(), u.Host); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	var headBuilder strings.Builder
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read response headers: %v (got %q)", err, headBuilder.String())
		}
		headBuilder.WriteString(line)
		if line == "\r\n" {
			break
		}
	}
	rest, _ := io.ReadAll(br)
	return headBuilder.String(), string(rest)
}

// TestSameOriginProxyBodyless205OmitsFramingHeaders pins the wire contract for
// 205: net/http otherwise auto-frames the empty body as "Content-Length: 0",
// and merely hiding Content-Length switches it to chunked framing. A bodyless
// response must carry neither framer.
func TestSameOriginProxyBodyless205OmitsFramingHeaders(t *testing.T) {
	const leaked = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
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

	head, body := m1eRawResponse(t, local)
	if !strings.HasPrefix(head, "HTTP/1.1 205 ") {
		t.Fatalf("raw response head = %q, want a 205 status line", head)
	}
	lowerHead := strings.ToLower(head)
	for _, name := range []string{"content-length", "transfer-encoding"} {
		if strings.Contains(lowerHead, name) {
			t.Fatalf("205 response carries %s on the wire: %q", name, head)
		}
	}
	if !strings.Contains(lowerHead, "connection: close") {
		t.Fatalf("205 response does not terminate the connection: %q", head)
	}
	if body != "" {
		t.Fatalf("205 response carried %d body bytes: %q", len(body), body)
	}
}

// TestSameOriginProxyHeadRedirectStaysHead is the regression for a HEAD probe
// being sent upstream as GET: Go's client drains a small redirect body before
// following it, so an origin that flushes a 302 and stalls that body pinned the
// probe until its timeout. The probe must stay HEAD on every hop.
func TestSameOriginProxyHeadRedirectStaysHead(t *testing.T) {
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	var mu sync.Mutex
	var hits []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/start":
			w.Header().Set("Location", "http://203.0.113.11/final")
			w.Header().Set("Content-Length", "1024")
			// Keep the stalled connection out of the redirect's pool so the
			// second hop cannot wait for this handler to finish.
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusFound)
			w.(http.Flusher).Flush()
			<-release
		case "/final":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	defer releaseOnce()

	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/start", SameOriginProxyOptions{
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
		t.Fatalf("HEAD through a redirect: %v (the proxy did not keep the probe a HEAD)", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD response = HTTP %d with %d body bytes, want 200 and none", resp.StatusCode, len(body))
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"HEAD /start", "HEAD /final"}
	if len(hits) != len(want) || hits[0] != want[0] || hits[1] != want[1] {
		t.Fatalf("upstream hits = %q, want %q", hits, want)
	}
}
