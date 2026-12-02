package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSameOriginProxyBlocksEncodedHLSPlaylistBypass covers the five ways an
// encoded playlist used to skip the rewrite/SSRF validation: a known .m3u8 with
// identity, deflate or a gzip+identity chain, and an extensionless
// application/octet-stream body with identity or deflate. Every one must fail
// closed instead of streaming "#EXTM3U" and internal URIs to the player.
func TestSameOriginProxyBlocksEncodedHLSPlaylistBypass(t *testing.T) {
	const internalPlaylist = "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/\n#EXTINF:10,\nfile:///etc/passwd\n"
	for _, tc := range []struct {
		name        string
		path        string
		contentType string
		encodings   []string
	}{
		{"known playlist identity", "/index.m3u8", "application/vnd.apple.mpegurl", []string{"identity"}},
		{"known playlist deflate", "/index.m3u8", "application/vnd.apple.mpegurl", []string{"deflate"}},
		{"known playlist gzip identity chain", "/index.m3u8", "application/vnd.apple.mpegurl", []string{"gzip", "identity"}},
		{"extensionless identity", "/live", "application/octet-stream", []string{"identity"}},
		{"extensionless deflate", "/live", "application/octet-stream", []string{"deflate"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, encoding := range tc.encodings {
					w.Header().Add("Content-Encoding", encoding)
				}
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, internalPlaylist)
			}))
			defer upstream.Close()

			// The initial stream origin is a public address reached through the test
			// server acting as a forward proxy, so the playlist guard treats it as a
			// public manifest that may not reference internal targets.
			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10"+tc.path, SameOriginProxyOptions{
				ProxyURL: upstream.URL,
				Headers:  map[string]string{"Accept-Encoding": "gzip, deflate"},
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
			for _, leaked := range []string{"#EXTM3U", "169.254.169.254", "file:///etc/passwd"} {
				if bytes.Contains(body, []byte(leaked)) {
					t.Fatalf("502 body leaked %q: %q", leaked, body)
				}
			}
		})
	}
}

// TestSameOriginProxyRewritesIdentityPlaylist keeps the legitimate case working:
// a benign playlist served with Content-Encoding: identity is still parsed and
// its segments rewritten to loopback capability URLs.
func TestSameOriginProxyRewritesIdentityPlaylist(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Encoding", "identity")
		_, _ = io.WriteString(w, playlist)
	}))
	defer upstream.Close()

	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/index.m3u8", SameOriginProxyOptions{
		ProxyURL: upstream.URL,
		Headers:  map[string]string{"Accept-Encoding": "gzip"},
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
	if !bytes.Contains(body, []byte("#EXTM3U")) || !bytes.Contains(body, []byte("/p/")) || !bytes.Contains(body, []byte(".ts")) {
		t.Fatalf("identity playlist was not rewritten: %q", body)
	}
	if bytes.Contains(body, []byte("segment.ts")) {
		t.Fatalf("identity playlist kept its original segment URI: %q", body)
	}
}

// TestCloneClientWithProxyPreservesRestrictedDialGuard covers the SSRF hole: the
// clone must keep the guarded direct side (loopback/RFC1918/metadata refused) and
// apply the new proxyFunc only to the proxied side, including under a retrier.
func TestCloneClientWithProxyPreservesRestrictedDialGuard(t *testing.T) {
	var proxyHits int
	forward := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer forward.Close()
	proxyURL, err := url.Parse(forward.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyFunc := func(*http.Request) (*url.URL, error) { return proxyURL, nil }

	for _, tc := range []struct {
		name string
		wrap func(http.RoundTripper) http.RoundTripper
	}{
		{"direct guard", func(rt http.RoundTripper) http.RoundTripper { return rt }},
		{"retrier over guard", func(rt http.RoundTripper) http.RoundTripper {
			return &retryingRoundTripper{
				base:    rt,
				backoff: []time.Duration{time.Millisecond},
				sleep:   func(context.Context, time.Duration) error { return nil },
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guarded := WithRestrictedDialGuard(&http.Client{Transport: &http.Transport{}})
			client := &http.Client{Transport: tc.wrap(guarded.Transport)}
			cloned, cleanup := CloneClientWithProxy(client, proxyFunc)
			defer cleanup()
			if cloned == client {
				t.Fatal("CloneClientWithProxy returned the original client")
			}
			if !IsRestrictedDialGuarded(cloned) {
				t.Fatal("the restricted dial guard was dropped from the clone")
			}

			resp, err := cloned.Get("http://127.0.0.1:9/secret")
			if resp != nil {
				resp.Body.Close()
			}
			if !errors.Is(err, errRestrictedMediaDial) {
				t.Fatalf("direct private request = %v, want errRestrictedMediaDial", err)
			}

			proxyHits = 0
			resp, err = cloned.Get("http://media.example.test/segment.ts")
			if err != nil {
				t.Fatalf("proxied request: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent || proxyHits != 1 {
				t.Fatalf("proxied request = HTTP %d with %d proxy hits, want 204 and 1", resp.StatusCode, proxyHits)
			}
		})
	}
}

// TestCloneClientWithProxyHandlesNilTransport pins that a client without an
// explicit transport gets a cloned http.DefaultTransport carrying proxyFunc
// instead of silently keeping the direct default.
func TestCloneClientWithProxyHandlesNilTransport(t *testing.T) {
	var proxyHits int
	forward := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer forward.Close()
	proxyURL, err := url.Parse(forward.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyFunc := func(*http.Request) (*url.URL, error) { return proxyURL, nil }

	client := &http.Client{Timeout: 5 * time.Second}
	cloned, cleanup := CloneClientWithProxy(client, proxyFunc)
	defer cleanup()
	if cloned == client || cloned == nil {
		t.Fatal("CloneClientWithProxy did not return a clone")
	}
	if client.Transport != nil {
		t.Fatal("the caller's nil transport was replaced")
	}
	if cloned.Timeout != client.Timeout {
		t.Fatalf("clone timeout = %v, want %v", cloned.Timeout, client.Timeout)
	}
	transport, ok := cloned.Transport.(*http.Transport)
	if !ok || transport == nil {
		t.Fatalf("clone transport = %T, want *http.Transport", cloned.Transport)
	}
	proxied, err := transport.Proxy(secProxyRequest(t, "http://media.example.test/"))
	if err != nil || proxied == nil || proxied.String() != proxyURL.String() {
		t.Fatalf("clone Proxy = %v, %v; want %v", proxied, err, proxyURL)
	}
	resp, err := cloned.Get("http://media.example.test/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || proxyHits != 1 {
		t.Fatalf("proxied request = HTTP %d with %d proxy hits, want 204 and 1", resp.StatusCode, proxyHits)
	}
}

func TestCloneClientWithProxyPreservesRetrierSettings(t *testing.T) {
	backoff := []time.Duration{3 * time.Millisecond, 7 * time.Millisecond}
	sleepCalls := 0
	sleep := func(context.Context, time.Duration) error {
		sleepCalls++
		return nil
	}
	base := &http.Client{Transport: &retryingRoundTripper{
		base:    &http.Transport{},
		backoff: backoff,
		sleep:   sleep,
	}}
	proxyFunc := func(*http.Request) (*url.URL, error) { return nil, nil }

	cloned, cleanup := CloneClientWithProxy(base, proxyFunc)
	defer cleanup()
	retrier, ok := cloned.Transport.(*retryingRoundTripper)
	if !ok {
		t.Fatalf("clone transport = %T, want *retryingRoundTripper", cloned.Transport)
	}
	if !reflect.DeepEqual(retrier.backoff, backoff) {
		t.Fatalf("clone backoff = %v, want %v", retrier.backoff, backoff)
	}
	if retrier.sleep == nil {
		t.Fatal("clone dropped the custom sleep hook")
	}
	_ = retrier.sleep(context.Background(), 0)
	if sleepCalls != 1 {
		t.Fatalf("sleep hook calls = %d, want 1", sleepCalls)
	}
	if retrier.base == base.Transport.(*retryingRoundTripper).base {
		t.Fatal("clone reused the caller's transport instead of cloning it")
	}

	// A foreign wrapper with Unwrap must be preserved whole, never flattened.
	foreign := &agyWave4M1OpaqueRT{base: &http.Transport{}}
	opaqueClient := &http.Client{Transport: foreign}
	opaqueCloned, opaqueCleanup := CloneClientWithProxy(opaqueClient, proxyFunc)
	defer opaqueCleanup()
	if opaqueCloned != opaqueClient || opaqueCloned.Transport != foreign {
		t.Fatalf("foreign wrapper was replaced: %T", opaqueCloned.Transport)
	}
}

type agyWave4M1OpaqueRT struct {
	base http.RoundTripper
}

func (rt *agyWave4M1OpaqueRT) RoundTrip(req *http.Request) (*http.Response, error) {
	return rt.base.RoundTrip(req)
}

func (rt *agyWave4M1OpaqueRT) Unwrap() http.RoundTripper { return rt.base }

// setLANUploadTestTimeouts shrinks the upload deadlines so slow-drip tests end
// in well under a second.
func setLANUploadTestTimeouts(t *testing.T) {
	t.Helper()
	readTimeout, idleTimeout, maxDuration := lanUploadReadTimeout, lanUploadIdleTimeout, lanUploadMaxDuration
	lanUploadReadTimeout = 120 * time.Millisecond
	lanUploadIdleTimeout = 80 * time.Millisecond
	lanUploadMaxDuration = 3 * time.Second
	t.Cleanup(func() {
		lanUploadReadTimeout, lanUploadIdleTimeout, lanUploadMaxDuration = readTimeout, idleTimeout, maxDuration
	})
}

// agyWave4M1Drip posts a request with a declared body and drips one byte at a
// time until the server closes the connection or answers. It returns how long
// the connection survived.
func agyWave4M1Drip(addr, contentType string) (time.Duration, error) {
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "POST /upload HTTP/1.1\r\nHost: %s\r\nContent-Type: %s\r\nContent-Length: 1048576\r\n\r\n", addr, contentType); err != nil {
		return 0, err
	}
	start := time.Now()
	buf := make([]byte, 256)
	for time.Since(start) < 5*time.Second {
		if _, err := conn.Write([]byte("a")); err != nil {
			break
		}
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
		n, err := conn.Read(buf)
		if n > 0 {
			break // the server answered or closed with a final response
		}
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			break
		}
	}
	return time.Since(start), nil
}

type agyWave4M1DripResult struct {
	elapsed time.Duration
	err     error
}

// TestLANUploadPreAuthSlowDripRespectsReadTimeout covers the pre-auth DoS: two
// unauthenticated slow-drip forms must be cut by http.Server.ReadTimeout instead
// of holding the pre-auth slots for the long upload budget, and a valid upload
// must succeed afterwards.
func TestLANUploadPreAuthSlowDripRespectsReadTimeout(t *testing.T) {
	setLANUploadTestTimeouts(t)
	srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	addr := srv.listener.Addr().String()

	results := make(chan agyWave4M1DripResult, maxConcurrentLANPreAuthForms)
	for range maxConcurrentLANPreAuthForms {
		go func() {
			elapsed, err := agyWave4M1Drip(addr, "application/x-www-form-urlencoded")
			results <- agyWave4M1DripResult{elapsed: elapsed, err: err}
		}()
	}
	for range maxConcurrentLANPreAuthForms {
		select {
		case result := <-results:
			if result.err != nil {
				t.Fatalf("slow-drip connection: %v", result.err)
			}
			if result.elapsed > time.Second {
				t.Errorf("unauthenticated slow drip survived %v, want it cut near ReadTimeout (120ms)", result.elapsed)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("unauthenticated slow-drip connections were not closed")
		}
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(srv.UploadURL(), "application/x-www-form-urlencoded", strings.NewReader("content=%23EXTM3U"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated upload after slow drips = HTTP %d %q, want 200", resp.StatusCode, body)
	}
}

// TestLANUploadPreAuthMultipartSlowDripTimesOut covers the multipart variant of
// the same DoS: without the token, body reads must not renew the read deadline.
func TestLANUploadPreAuthMultipartSlowDripTimesOut(t *testing.T) {
	setLANUploadTestTimeouts(t)
	srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	elapsed, err := agyWave4M1Drip(srv.listener.Addr().String(), "multipart/form-data; boundary=agyWave4M1")
	if err != nil {
		t.Fatalf("slow-drip connection: %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("unauthenticated multipart drip survived %v, want it cut near ReadTimeout (120ms)", elapsed)
	}
}

// agyWave4M1HeldBody blocks the first read until resume is closed, keeping a
// pre-auth multipart handler inside its body read.
type agyWave4M1HeldBody struct {
	io.Reader
	started chan<- struct{}
	resume  <-chan struct{}
}

func (b *agyWave4M1HeldBody) Read(p []byte) (int, error) {
	if b.started != nil {
		b.started <- struct{}{}
		b.started = nil
		<-b.resume
	}
	return b.Reader.Read(p)
}

// TestLANUploadBoundsConcurrentPreAuthMultipart covers the unbounded multipart
// hole: unverified multipart readers beyond the small budget are refused, while
// an authenticated upload still proceeds.
func TestLANUploadBoundsConcurrentPreAuthMultipart(t *testing.T) {
	srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	const boundary = "agyWave4M1Boundary"
	body := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"content\"\r\n\r\nhello\r\n--" + boundary + "--\r\n"

	started := make(chan struct{}, maxConcurrentLANPreAuthMultipart)
	done := make(chan int, maxConcurrentLANPreAuthMultipart)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	for range maxConcurrentLANPreAuthMultipart {
		req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(body))
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
		req.Body = io.NopCloser(&agyWave4M1HeldBody{Reader: req.Body, started: started, resume: resume})
		go func() {
			w := httptest.NewRecorder()
			srv.server.Handler.ServeHTTP(w, req)
			done <- w.Code
		}()
	}
	for range maxConcurrentLANPreAuthMultipart {
		select {
		case <-started:
		case code := <-done:
			t.Fatalf("unauthenticated multipart finished with status %d before reading its body", code)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for multipart handlers to start reading")
		}
	}

	third := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(body))
	third.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	w := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(w, third)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("excess unauthenticated multipart status = %d, want 503", w.Code)
	}

	authReq := httptest.NewRequest(http.MethodPost, "/upload?token="+url.QueryEscape(srv.Token()), strings.NewReader(body))
	authReq.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	authW := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(authW, authReq)
	if authW.Code != http.StatusOK {
		t.Errorf("authenticated multipart during saturation = %d %q, want 200", authW.Code, authW.Body.String())
	}

	release()
	for range maxConcurrentLANPreAuthMultipart {
		select {
		case code := <-done:
			if code != http.StatusForbidden {
				t.Errorf("released unauthenticated multipart status = %d, want 403", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for released multipart handlers")
		}
	}
}
