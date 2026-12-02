package player

import (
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

	"binggantv/internal/source"
)

// Codex 6.2 Sol High Re-Review #12 (Wave-4 Lane L) findings 1, 2 and 3:
//  1. Stream startup must keep a caller-supplied restricted-dial guard and its
//     proxy policy instead of flattening the client to a bare transport.
//  2. A custom http.DefaultTransport must never panic stream startup.
//  3. A transport with protocols registered through RegisterProtocol must keep
//     its handlers when Accept-Encoding is nominated.

func TestWave4LaneLReview12StreamClientPreservesRestrictedDialGuard(t *testing.T) {
	var mu sync.Mutex
	var proxyEncodings []string
	proxyHits := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxyHits++
		proxyEncodings = append(proxyEncodings, r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		if r.URL.Hostname() != "cdn.example" {
			t.Errorf("proxy got unexpected target %q", r.URL.Hostname())
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	guarded := source.WithRestrictedDialGuard(&http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	})
	t.Cleanup(guarded.CloseIdleConnections)
	if !source.IsRestrictedDialGuarded(guarded) {
		t.Fatal("test setup did not install the restricted dial guard")
	}

	client, err := buildStreamHTTPClient(StreamOptions{
		URL:        "http://cdn.example/live.m3u8",
		HTTPClient: guarded,
		Headers: map[string]string{
			"Connection":      "Accept-Encoding",
			"Accept-Encoding": "gzip",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	if !source.IsRestrictedDialGuarded(client) {
		t.Fatal("stream startup flattened the restricted dial guard")
	}

	// The guard's direct side must still reject loopback destinations.
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("restricted dial guard let a loopback request through")
	}))
	defer loopback.Close()
	resp, err := client.Get(loopback.URL + "/seg.ts")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("guarded client reached a loopback destination")
	}

	// The preserved proxy policy still routes public requests through the proxy,
	// and the nominated Accept-Encoding never reaches the wire.
	resp, err = client.Get("http://cdn.example/live.m3u8")
	if err != nil {
		t.Fatalf("proxied request failed: %v", err)
	}
	_ = resp.Body.Close()
	mu.Lock()
	hits := proxyHits
	encodings := append([]string(nil), proxyEncodings...)
	mu.Unlock()
	if hits != 1 {
		t.Fatalf("proxy hits = %d, want 1", hits)
	}
	for i, enc := range encodings {
		if enc != "" {
			t.Fatalf("request %d sent Accept-Encoding %q, want none", i, enc)
		}
	}
}

func TestWave4LaneLReview12StreamClientPreservesRetryLayer(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	var encodings []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		n := attempts
		encodings = append(encodings, r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		if n == 1 {
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer proxy.Close()

	retrying, err := source.NewHTTPClient(5*time.Second, source.ProxyConfig{
		UseCustomProxy:  true,
		CustomProxyType: "HTTP",
		CustomProxyAddr: proxy.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(retrying.CloseIdleConnections)

	client, err := buildStreamHTTPClient(StreamOptions{
		URL:        "http://cdn.example/live.m3u8",
		HTTPClient: retrying,
		Headers:    map[string]string{"Connection": "Accept-Encoding"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	if !isRelayDialGuarded(client) {
		t.Fatal("stream startup flattened the public-dial guard layer")
	}
	if _, bare := client.Transport.(*http.Transport); bare {
		t.Fatal("stream startup flattened the retrying transport to *http.Transport")
	}

	resp, err := client.Get("http://cdn.example/seg.ts")
	if err != nil {
		t.Fatalf("retried request failed: %v", err)
	}
	_ = resp.Body.Close()
	mu.Lock()
	gotAttempts := attempts
	encs := append([]string(nil), encodings...)
	mu.Unlock()
	if gotAttempts < 2 {
		t.Fatalf("attempts = %d, want a retry (>= 2)", gotAttempts)
	}
	if len(encs) != gotAttempts {
		t.Fatalf("recorded %d encodings for %d attempts", len(encs), gotAttempts)
	}
	for i, enc := range encs {
		if enc != "" {
			t.Fatalf("attempt %d sent Accept-Encoding %q, want none", i, enc)
		}
	}
}

func TestWave4LaneLReview12CustomDefaultTransportDoesNotPanic(t *testing.T) {
	origDefault := http.DefaultTransport
	defer func() { http.DefaultTransport = origDefault }()

	var calls atomic.Int32
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
			Body:       io.NopCloser(strings.NewReader("#EXTM3U\n")),
			Request:    req,
		}, nil
	})

	t.Run("caller client with nil transport stays intact", func(t *testing.T) {
		before := calls.Load()
		client, err := buildStreamHTTPClient(StreamOptions{
			URL:        "http://cdn.example/live.m3u8",
			HTTPClient: &http.Client{},
			Headers:    map[string]string{"Connection": "Accept-Encoding"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if client == nil || client.Transport != nil {
			t.Fatalf("custom default transport was replaced by %T", client.Transport)
		}
		resp, err := client.Get("http://cdn.example/live.m3u8")
		if err != nil {
			t.Fatalf("custom default transport failed: %v", err)
		}
		_ = resp.Body.Close()
		if calls.Load() == before {
			t.Fatal("custom default transport was never called")
		}
	})

	t.Run("explicit proxy URL uses a working transport", func(t *testing.T) {
		client, err := buildStreamHTTPClient(StreamOptions{
			URL:      "http://cdn.example/live.m3u8",
			ProxyURL: "http://127.0.0.1:1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if client == nil || client.Transport == nil {
			t.Fatal("explicit proxy branch produced no transport")
		}
		if !isRelayDialGuarded(client) {
			t.Fatalf("explicit proxy branch transport = %T, want the public-dial guard", client.Transport)
		}
	})

	t.Run("default client uses a working transport", func(t *testing.T) {
		client, err := buildStreamHTTPClient(StreamOptions{
			URL:                "http://cdn.example/live.m3u8",
			DisableSystemProxy: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if client == nil || client.Transport == nil {
			t.Fatal("default branch produced no transport")
		}
		if !isRelayDialGuarded(client) {
			t.Fatalf("default branch transport = %T, want the public-dial guard", client.Transport)
		}
	})
}

func TestWave4LaneLReview12RegisteredProtocolHandlerSurvivesPreselect(t *testing.T) {
	var called atomic.Int32
	var seenEncoding atomic.Value
	tr := &http.Transport{}
	tr.RegisterProtocol("http", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		called.Add(1)
		seenEncoding.Store(req.Header.Get("Accept-Encoding"))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
			Body:       io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\n720p.m3u8\n")),
			Request:    req,
		}, nil
	}))
	client := &http.Client{Transport: tr}

	res, err := ResolveHLSPreselect(context.Background(), client, "http://alt.invalid/master.m3u8", DPIMain, map[string]string{
		"Connection": "Accept-Encoding",
	}, "TestUA/1.0")
	if err != nil {
		t.Fatalf("registered protocol handler was bypassed: %v", err)
	}
	if called.Load() == 0 {
		t.Fatal("registered protocol handler was never called")
	}
	if enc, _ := seenEncoding.Load().(string); enc != "" {
		t.Fatalf("registered handler saw Accept-Encoding %q, want none", enc)
	}
	if res == nil || !strings.HasSuffix(res.URL, "/720p.m3u8") {
		t.Fatalf("unexpected resolution: %+v", res)
	}
}

func TestWave4LaneLReview12OrdinaryTransportStillSuppressesPreselectEncoding(t *testing.T) {
	var mu sync.Mutex
	var encodings []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		encodings = append(encodings, r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\n720p.m3u8\n")
	}))
	defer srv.Close()

	res, err := ResolveHLSPreselect(context.Background(), &http.Client{Transport: &http.Transport{}}, srv.URL+"/master.m3u8", DPIMain, map[string]string{
		"Connection": "Accept-Encoding",
	}, "TestUA/1.0")
	if err != nil {
		t.Fatalf("ResolveHLSPreselect failed: %v", err)
	}
	if res == nil || !strings.HasSuffix(res.URL, "/720p.m3u8") {
		t.Fatalf("unexpected resolution: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(encodings) == 0 {
		t.Fatal("origin never received the preselect request")
	}
	for i, enc := range encodings {
		if enc != "" {
			t.Fatalf("request %d sent Accept-Encoding %q, want none", i, enc)
		}
	}
}
