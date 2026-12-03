package source

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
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

func agyWave4M1bGzip(t *testing.T, payload string) []byte {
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

func agyWave4M1bDeflate(t *testing.T, payload string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := io.WriteString(zw, payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestSameOriginProxyRejectsUndecodedMediaEncoding covers the two bypasses Codex
// found in Lane M1: a coded 206 from a known playlist URL was demoted to opaque
// media by a generic video/* Content-Type, and an extensionless video/* response
// was streamed with its coding intact because the check only applied to HTTP 200.
// Only identity, or a single gzip layer the proxy decoded and inspected, may
// reach the player.
func TestSameOriginProxyRejectsUndecodedMediaEncoding(t *testing.T) {
	const internalPlaylist = "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/\n#EXTINF:10,\nfile:///etc/passwd\n"
	const mediaPayload = "raw MP4 media segment bytes, not a playlist"
	for _, tc := range []struct {
		name        string
		path        string
		status      int
		contentType string
		encoding    string
		body        []byte
		wantStatus  int
		wantBody    string
	}{
		{
			name: "known playlist 206 labelled as video with deflate", path: "/index.m3u8",
			status: http.StatusPartialContent, contentType: "video/mp4", encoding: "deflate",
			body: agyWave4M1bDeflate(t, internalPlaylist), wantStatus: http.StatusBadGateway,
		},
		{
			name: "extensionless 206 video with deflate", path: "/live",
			status: http.StatusPartialContent, contentType: "video/mp4", encoding: "deflate",
			body: agyWave4M1bDeflate(t, internalPlaylist), wantStatus: http.StatusBadGateway,
		},
		{
			name: "extensionless 200 video with deflate", path: "/live",
			status: http.StatusOK, contentType: "video/mp4", encoding: "deflate",
			body: agyWave4M1bDeflate(t, internalPlaylist), wantStatus: http.StatusBadGateway,
		},
		{
			name: "extensionless 206 gzip media", path: "/live",
			status: http.StatusPartialContent, contentType: "video/mp4", encoding: "gzip",
			body: agyWave4M1bGzip(t, mediaPayload), wantStatus: http.StatusBadGateway,
		},
		{
			name: "extensionless 200 gzip media is decoded", path: "/live",
			status: http.StatusOK, contentType: "video/mp4", encoding: "gzip",
			body: agyWave4M1bGzip(t, mediaPayload), wantStatus: http.StatusOK, wantBody: mediaPayload,
		},
		{
			name: "extensionless identity media streams", path: "/live",
			status: http.StatusOK, contentType: "video/mp4",
			body: []byte(mediaPayload), wantStatus: http.StatusOK, wantBody: mediaPayload,
		},
		{
			name: "playlist body under a success status cannot stream unrewritten", path: "/index.m3u8",
			status: http.StatusNonAuthoritativeInfo, contentType: "application/vnd.apple.mpegurl",
			body: []byte(internalPlaylist), wantStatus: http.StatusBadGateway,
		},
		{
			name: "playlist body under an error status cannot stream unrewritten", path: "/index.m3u8",
			status: http.StatusNotFound, contentType: "application/vnd.apple.mpegurl",
			body: []byte(internalPlaylist), wantStatus: http.StatusNotFound, wantBody: "upstream media request failed\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				w.Header().Set("Content-Type", tc.contentType)
				if tc.status == http.StatusPartialContent {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.body)-1, len(tc.body)))
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write(tc.body)
			}))
			defer upstream.Close()

			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10"+tc.path, SameOriginProxyOptions{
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
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("proxy response = HTTP %d %q, want %d", resp.StatusCode, body, tc.wantStatus)
			}
			if tc.wantBody != "" && string(body) != tc.wantBody {
				t.Fatalf("proxy body = %q, want %q", body, tc.wantBody)
			}
			for _, leaked := range []string{"#EXTM3U", "169.254.169.254", "file:///etc/passwd"} {
				if bytes.Contains(body, []byte(leaked)) {
					t.Fatalf("proxy body leaked %q: %q", leaked, body)
				}
			}
		})
	}
}

// TestSameOriginProxyRequestsIdentityForRanges pins that a range request never
// invites a coding the proxy refuses to forward: only a full response can be the
// single gzip layer it decodes, so a 206 asks the origin for identity bytes and
// its Range header is preserved.
func TestSameOriginProxyRequestsIdentityForRanges(t *testing.T) {
	var sawAcceptEncoding atomic.Value
	var sawRange atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAcceptEncoding.Store(r.Header.Get("Accept-Encoding"))
		sawRange.Store(r.Header.Get("Range"))
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-3/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "medi")
	}))
	defer upstream.Close()

	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/live.ts", SameOriginProxyOptions{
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
	if got, _ := sawAcceptEncoding.Load().(string); got != "identity" {
		t.Fatalf("upstream Accept-Encoding = %q, want identity for a range request", got)
	}
	if got, _ := sawRange.Load().(string); got != "bytes=0-3" {
		t.Fatalf("upstream Range = %q, want the client's range", got)
	}
}

// TestSameOriginProxyRejectsMultiLineContentEncodingChain is the regression for
// Go's implicit gzip negotiation erasing a second header line. When the upstream
// request carries no Accept-Encoding, net/http adds gzip, decompresses only the
// first coding, and deletes every Content-Encoding line, so a trailing deflate
// layer disappeared before validation. The proxy now selects its own coding and
// must see the complete chain and fail closed.
func TestSameOriginProxyRejectsMultiLineContentEncodingChain(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	wire := agyWave4M1bGzip(t, playlist)
	for _, encodings := range [][]string{
		{"gzip", "deflate"},
		{"gzip", "identity"},
		{"gzip, identity"},
	} {
		t.Run(strings.Join(encodings, "+"), func(t *testing.T) {
			var sawAcceptEncoding atomic.Value
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sawAcceptEncoding.Store(r.Header.Get("Accept-Encoding"))
				for _, encoding := range encodings {
					w.Header().Add("Content-Encoding", encoding)
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = w.Write(wire)
			}))
			defer upstream.Close()

			// The options deliberately omit Accept-Encoding: the proxy itself must
			// send an explicit value, otherwise net/http negotiates one and erases
			// the multi-coding chain before validation.
			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/index.m3u8", SameOriginProxyOptions{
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
				t.Fatalf("proxy response = HTTP %d %q, want 502 Bad Gateway", resp.StatusCode, body)
			}
			if got, _ := sawAcceptEncoding.Load().(string); got != "gzip" {
				t.Fatalf("upstream Accept-Encoding = %q, want the proxy's explicit gzip", got)
			}
			if bytes.Contains(body, []byte("/p/")) || bytes.Contains(body, []byte("#EXTM3U")) {
				t.Fatalf("502 body exposed playlist content: %q", body)
			}
		})
	}
}

// TestCloneClientWithProxyEvaluatesProxyFuncOnce pins that the proxied side of a
// cloned restrictedDialTransport does not call the caller's policy again. A
// stateful selector that answers a proxy on the first call and nil on the second
// must still send the request through that proxy, never through an unguarded
// direct dial.
func TestCloneClientWithProxyEvaluatesProxyFuncOnce(t *testing.T) {
	var proxyHits atomic.Int32
	forward := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer forward.Close()
	proxyURL, err := url.Parse(forward.URL)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	proxyFunc := func(*http.Request) (*url.URL, error) {
		if calls.Add(1) == 1 {
			return proxyURL, nil
		}
		// A second evaluation would silently fall back to a direct dial.
		return nil, nil
	}
	guarded := WithRestrictedDialGuard(&http.Client{Transport: &http.Transport{}})
	cloned, cleanup := CloneClientWithProxy(&http.Client{Timeout: 5 * time.Second, Transport: guarded.Transport}, proxyFunc)
	defer cleanup()

	resp, err := cloned.Get("http://media.example.test/segment.ts")
	if err != nil {
		t.Fatalf("proxied request failed: %v (proxyFunc calls: %d)", err, calls.Load())
	}
	resp.Body.Close()
	if got := calls.Load(); got != 1 {
		t.Fatalf("proxyFunc evaluated %d times, want exactly 1", got)
	}
	if resp.StatusCode != http.StatusNoContent || proxyHits.Load() != 1 {
		t.Fatalf("proxied request = HTTP %d with %d proxy hits, want 204 and 1", resp.StatusCode, proxyHits.Load())
	}
}

// TestCloneClientWithProxyPreservesDefaultTransportGuard covers a client that
// relies on http.DefaultTransport after that variable was replaced with a guarded
// RoundTripper: the clone must rebuild the guard instead of substituting a bare
// *http.Transport and silently dropping the private-address policy.
func TestCloneClientWithProxyPreservesDefaultTransportGuard(t *testing.T) {
	var proxyHits atomic.Int32
	forward := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer forward.Close()
	proxyURL, err := url.Parse(forward.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyFunc := func(req *http.Request) (*url.URL, error) {
		if req.URL != nil && req.URL.Hostname() == "media.example.test" {
			return proxyURL, nil
		}
		return nil, nil
	}

	guarded := WithRestrictedDialGuard(&http.Client{Transport: &http.Transport{}})
	previous := http.DefaultTransport
	http.DefaultTransport = guarded.Transport
	t.Cleanup(func() { http.DefaultTransport = previous })

	cloned, cleanup := CloneClientWithProxy(&http.Client{Timeout: 5 * time.Second}, proxyFunc)
	defer cleanup()
	if cloned == nil || cloned.Transport == nil {
		t.Fatal("CloneClientWithProxy did not clone http.DefaultTransport")
	}
	if !IsRestrictedDialGuarded(cloned) {
		t.Fatalf("clone transport = %T, want the restricted dial guard to survive", cloned.Transport)
	}

	resp, err := cloned.Get("http://127.0.0.1:9/secret")
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, errRestrictedMediaDial) {
		t.Fatalf("direct private request = %v, want errRestrictedMediaDial", err)
	}

	resp, err = cloned.Get("http://media.example.test/segment.ts")
	if err != nil {
		t.Fatalf("proxied request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || proxyHits.Load() != 1 {
		t.Fatalf("proxied request = HTTP %d with %d proxy hits, want 204 and 1", resp.StatusCode, proxyHits.Load())
	}
}

// TestCloneClientWithProxyTerminatesOnRecursiveDefaultTransport pins the depth
// bound added with the http.DefaultTransport resolution: a default wrapper with
// no inner transport must not make the rebuild recurse until the stack dies.
func TestCloneClientWithProxyTerminatesOnRecursiveDefaultTransport(t *testing.T) {
	previous := http.DefaultTransport
	http.DefaultTransport = &retryingRoundTripper{}
	t.Cleanup(func() { http.DefaultTransport = previous })

	cloned, cleanup := CloneClientWithProxy(&http.Client{}, func(*http.Request) (*url.URL, error) { return nil, nil })
	defer cleanup()
	if cloned == nil {
		t.Fatal("CloneClientWithProxy returned nil")
	}
}

// agyWave4M1bHeldBody blocks the first read until resume is closed, keeping a
// pre-auth form handler inside its body read.
type agyWave4M1bHeldBody struct {
	io.Reader
	started chan<- struct{}
	resume  <-chan struct{}
}

func (b *agyWave4M1bHeldBody) Read(p []byte) (int, error) {
	if b.started != nil {
		b.started <- struct{}{}
		b.started = nil
		<-b.resume
	}
	return b.Reader.Read(p)
}

// TestLANUploadReleasesPreAuthFormSlotAfterVerification pins that a urlencoded
// form whose token is verified in the body releases its pre-auth slot as soon as
// the upload slot is taken, matching the multipart path. Holding it through the
// upload callback let one verified form starve every other unauthenticated form.
func TestLANUploadReleasesPreAuthFormSlotAfterVerification(t *testing.T) {
	uploadStarted := make(chan struct{})
	resumeUpload := make(chan struct{})
	var startOnce sync.Once
	srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error {
		startOnce.Do(func() { close(uploadStarted) })
		<-resumeUpload
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	verifiedForm := "content=playlist&token=" + url.QueryEscape(srv.Token())
	verifiedReq := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(verifiedForm))
	verifiedReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	verifiedDone := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(w, verifiedReq)
		verifiedDone <- w.Code
	}()

	select {
	case <-uploadStarted:
	case code := <-verifiedDone:
		t.Fatalf("verified form finished with status %d before the upload callback", code)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the verified upload to reach its callback")
	}

	// While the verified upload is parked inside its callback, both pre-auth slots
	// must be available to unauthenticated forms.
	const unauthForm = "content=playlist"
	started := make(chan struct{}, maxConcurrentLANPreAuthForms)
	done := make(chan int, maxConcurrentLANPreAuthForms)
	resume := make(chan struct{})
	releaseForms := sync.OnceFunc(func() { close(resume) })
	defer releaseForms()
	for range maxConcurrentLANPreAuthForms {
		req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(unauthForm))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Body = io.NopCloser(&agyWave4M1bHeldBody{Reader: req.Body, started: started, resume: resume})
		go func() {
			w := httptest.NewRecorder()
			srv.server.Handler.ServeHTTP(w, req)
			done <- w.Code
		}()
	}
	for range maxConcurrentLANPreAuthForms {
		select {
		case <-started:
		case code := <-done:
			t.Fatalf("unauthenticated form finished with status %d before reading its body; the verified form kept its pre-auth slot", code)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for unauthenticated forms to start")
		}
	}
	releaseForms()
	for range maxConcurrentLANPreAuthForms {
		select {
		case code := <-done:
			if code != http.StatusForbidden {
				t.Errorf("unauthenticated form status = %d, want 403", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for unauthenticated forms to finish")
		}
	}

	close(resumeUpload)
	select {
	case code := <-verifiedDone:
		if code != http.StatusOK {
			t.Errorf("verified form status = %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the verified upload to finish")
	}
}
