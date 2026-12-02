package player

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Codex 6.2 Sol High Re-Review #13 (Wave-4 Lane L) findings 2 and 3, player
// side:
//  2. A registered protocol handler must neither disable the relay's
//     public-dial guard nor be dropped when that guard rebuilds the transport.
//  3. A nominated Accept-Encoding must stay off the wire when a registered
//     handler skips (or when an unrelated scheme is registered) and the
//     request falls through to ordinary HTTP.

var errLane13RelayDial = errors.New("lane13: relay base dial reached")

func TestWave4LaneLReview13RelayGuardKeepsRegisteredProtocols(t *testing.T) {
	t.Run("skip handler falls through to guarded dial", func(t *testing.T) {
		var handlerCalls, dialCalls atomic.Int32
		tr := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				dialCalls.Add(1)
				return nil, errLane13RelayDial
			},
		}
		tr.RegisterProtocol("http", roundTripFunc(func(req *http.Request) (*http.Response, error) {
			handlerCalls.Add(1)
			return nil, http.ErrSkipAltProtocol
		}))

		client, err := buildStreamHTTPClient(StreamOptions{
			URL:        "http://cdn.example/live.m3u8",
			HTTPClient: &http.Client{Transport: tr},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.CloseIdleConnections)
		if !isRelayDialGuarded(client) {
			t.Fatal("stream startup did not install the public-dial guard")
		}

		// A public host reaches the registered handler, which skips, so the
		// request falls through to the transport's (guarded) dialer.
		req, err := http.NewRequest(http.MethodGet, "http://8.8.8.8:1/seg.ts", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(req); !errors.Is(err, errLane13RelayDial) {
			t.Fatalf("guarded request returned %v, want the base dial error", err)
		}
		if handlerCalls.Load() != 1 {
			t.Fatalf("skip handler calls = %d, want 1", handlerCalls.Load())
		}
		if dialCalls.Load() != 1 {
			t.Fatalf("base dial calls = %d, want 1", dialCalls.Load())
		}
	})

	t.Run("loopback rejected before the handler", func(t *testing.T) {
		var handlerCalls atomic.Int32
		tr := &http.Transport{}
		tr.RegisterProtocol("http", roundTripFunc(func(req *http.Request) (*http.Response, error) {
			handlerCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}))
		client, err := buildStreamHTTPClient(StreamOptions{
			URL:        "http://cdn.example/live.m3u8",
			HTTPClient: &http.Client{Transport: tr},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.CloseIdleConnections)
		if !isRelayDialGuarded(client) {
			t.Fatal("stream startup did not install the public-dial guard")
		}
		req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:1/seg.ts", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(req); !errors.Is(err, errRelayRestrictedTarget) {
			t.Fatalf("guarded dial returned %v, want errRelayRestrictedTarget", err)
		}
		if handlerCalls.Load() != 0 {
			t.Fatalf("registered handler answered %d loopback requests, want 0", handlerCalls.Load())
		}
	})

	t.Run("unrelated scheme still blocks private dials", func(t *testing.T) {
		tr := &http.Transport{}
		tr.RegisterProtocol("file", roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}))
		client, err := buildStreamHTTPClient(StreamOptions{
			URL:        "http://cdn.example/live.m3u8",
			HTTPClient: &http.Client{Transport: tr},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.CloseIdleConnections)
		if !isRelayDialGuarded(client) {
			t.Fatal("stream startup did not install the public-dial guard")
		}
		req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:1/seg.ts", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(req); !errors.Is(err, errRelayRestrictedTarget) {
			t.Fatalf("guarded dial returned %v, want errRelayRestrictedTarget", err)
		}
	})

	t.Run("active handler still answers its scheme", func(t *testing.T) {
		var calls atomic.Int32
		tr := &http.Transport{}
		tr.RegisterProtocol("http", roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
				Body:       io.NopCloser(strings.NewReader("#EXTM3U\n")),
				Request:    req,
			}, nil
		}))
		client, err := buildStreamHTTPClient(StreamOptions{
			URL:        "http://cdn.example/live.m3u8",
			HTTPClient: &http.Client{Transport: tr},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.CloseIdleConnections)
		if !isRelayDialGuarded(client) {
			t.Fatal("stream startup did not install the public-dial guard")
		}
		resp, err := client.Get("http://alt.invalid/master.m3u8")
		if err != nil {
			t.Fatalf("registered handler was dropped by the guard: %v", err)
		}
		_ = resp.Body.Close()
		if calls.Load() != 1 {
			t.Fatalf("registered handler calls = %d, want 1", calls.Load())
		}
	})
}

func TestWave4LaneLReview13PreselectFallbackSuppressesEncoding(t *testing.T) {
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

	t.Run("skip handler falls through", func(t *testing.T) {
		var calls atomic.Int32
		tr := &http.Transport{}
		tr.RegisterProtocol("http", roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, http.ErrSkipAltProtocol
		}))
		res, err := ResolveHLSPreselect(context.Background(), &http.Client{Transport: tr}, srv.URL+"/master.m3u8", DPIMain, map[string]string{
			"Connection": "Accept-Encoding",
		}, "TestUA/1.0")
		if err != nil {
			t.Fatalf("ResolveHLSPreselect: %v", err)
		}
		if res == nil || !strings.HasSuffix(res.URL, "/720p.m3u8") {
			t.Fatalf("unexpected resolution: %+v", res)
		}
		if calls.Load() != 1 {
			t.Fatalf("skip handler calls = %d, want 1", calls.Load())
		}
	})

	t.Run("unrelated scheme", func(t *testing.T) {
		tr := &http.Transport{}
		tr.RegisterProtocol("file", roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}))
		res, err := ResolveHLSPreselect(context.Background(), &http.Client{Transport: tr}, srv.URL+"/master.m3u8", DPIMain, map[string]string{
			"Connection": "Accept-Encoding",
		}, "TestUA/1.0")
		if err != nil {
			t.Fatalf("ResolveHLSPreselect: %v", err)
		}
		if res == nil || !strings.HasSuffix(res.URL, "/720p.m3u8") {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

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
