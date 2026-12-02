package player

import (
	"context"
	"errors"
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

	"binggantv/internal/source"
)

// Codex 6.2 Sol High Re-Review #15 (Wave 4 Lane L) findings 3 and 4, player
// side:
//
//  3. A retrying relay client must pin the proxy route chosen for the first
//     attempt; a guard below *source.retryingRoundTripper may not re-evaluate a
//     stateful policy on a retry.
//  4. A relay dial guard must try a caller-registered URL-scheme handler before
//     it evaluates the proxy policy, mirroring net/http.Transport's dispatch
//     order, and invoke a skipping handler exactly once.

var (
	errLane15RelayProxy = errors.New("lane15: relay proxy policy evaluated")
	errLane15RelayDial  = errors.New("lane15: relay base dial reached")
)

// lane15ProxyResetsOnce is a forward proxy that resets the first connection it
// serves and answers every later one, so a retrying client visibly retries.
type lane15ProxyResetsOnce struct {
	attempts atomic.Int32
	server   *httptest.Server
}

func newLane15ProxyResetsOnce(t *testing.T) *lane15ProxyResetsOnce {
	t.Helper()
	p := &lane15ProxyResetsOnce{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.attempts.Add(1) == 1 {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("test proxy does not support hijacking")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Errorf("test proxy hijack: %v", err)
				return
			}
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n")
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *lane15ProxyResetsOnce) url() *url.URL {
	u, err := url.Parse(p.server.URL)
	if err != nil {
		panic(err)
	}
	return u
}

func TestWave4LaneLReview15RelayGuardPinsProxyRouteAcrossRetries(t *testing.T) {
	proxy := newLane15ProxyResetsOnce(t)

	// A pooled retrying client gives the relay guard a *retryingRoundTripper
	// above it; the custom proxy address keeps this cache entry private.
	client, err := source.NewHTTPClient(15*time.Second, source.ProxyConfig{
		UseCustomProxy:  true,
		CustomProxyType: "http",
		CustomProxyAddr: proxy.server.Listener.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	base := source.BaseHTTPTransport(client.Transport)
	if base == nil {
		t.Fatalf("retrying client transport = %T, want an accessible *http.Transport", client.Transport)
	}

	// A stateful policy: proxy on the first evaluation, direct afterwards. With
	// a per-attempt policy call the retry would take the direct route and never
	// reach the proxy again.
	var policyCalls atomic.Int32
	base.Proxy = func(*http.Request) (*url.URL, error) {
		if policyCalls.Add(1) == 1 {
			return proxy.url(), nil
		}
		return nil, nil
	}
	t.Cleanup(func() {
		base.Proxy = http.ProxyURL(proxy.url())
		client.CloseIdleConnections()
	})

	guardRelayTransportToPublicDial(client, StreamOptions{URL: "http://public.example.invalid/live.m3u8"})
	if !isRelayDialGuarded(client) {
		t.Fatal("stream startup did not install the relay public-dial guard")
	}

	req, err := http.NewRequest(http.MethodGet, "http://public.example.invalid/live.m3u8", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("retrying relay client failed: %v", err)
	}
	_ = resp.Body.Close()

	if got := policyCalls.Load(); got != 1 {
		t.Fatalf("proxy policy calls = %d, want 1; the retry re-evaluated the route", got)
	}
	if got := proxy.attempts.Load(); got != 2 {
		t.Fatalf("proxy attempts = %d, want 2; both attempts must use the pinned proxy route", got)
	}
}

func TestWave4LaneLReview15RelayGuardDispatchesCallerProtocolBeforeProxy(t *testing.T) {
	newRelayClient := func(t *testing.T, tr *http.Transport) *http.Client {
		t.Helper()
		client, err := buildStreamHTTPClient(StreamOptions{
			URL:        "http://cdn.example/live.m3u8",
			HTTPClient: &http.Client{Transport: tr},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.CloseIdleConnections)
		if !isRelayDialGuarded(client) {
			t.Fatal("stream startup did not install the relay public-dial guard")
		}
		return client
	}

	t.Run("active handler never consults the proxy policy", func(t *testing.T) {
		var handlerCalls, proxyCalls atomic.Int32
		tr := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
			proxyCalls.Add(1)
			return nil, errLane15RelayProxy
		}}
		tr.RegisterProtocol("http", roundTripFunc(func(req *http.Request) (*http.Response, error) {
			handlerCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
				Body:       io.NopCloser(strings.NewReader("#EXTM3U\n")),
				Request:    req,
			}, nil
		}))

		client := newRelayClient(t, tr)
		resp, err := client.Get("http://alt.invalid/master.m3u8")
		if err != nil {
			t.Fatalf("registered handler was shadowed by the proxy policy: %v", err)
		}
		_ = resp.Body.Close()
		if got := handlerCalls.Load(); got != 1 {
			t.Fatalf("registered handler calls = %d, want 1", got)
		}
		if got := proxyCalls.Load(); got != 0 {
			t.Fatalf("proxy policy calls = %d, want 0 (net/http dispatches the handler first)", got)
		}
	})

	t.Run("skipping handler runs once and the proxy error is returned", func(t *testing.T) {
		var handlerCalls, proxyCalls atomic.Int32
		tr := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
			proxyCalls.Add(1)
			return nil, errLane15RelayProxy
		}}
		tr.RegisterProtocol("http", roundTripFunc(func(*http.Request) (*http.Response, error) {
			handlerCalls.Add(1)
			return nil, http.ErrSkipAltProtocol
		}))

		client := newRelayClient(t, tr)
		if _, err := client.Get("http://alt.invalid/master.m3u8"); !errors.Is(err, errLane15RelayProxy) {
			t.Fatalf("relay request returned %v, want the proxy policy error", err)
		}
		if got := handlerCalls.Load(); got != 1 {
			t.Fatalf("skip handler calls = %d, want 1", got)
		}
		if got := proxyCalls.Load(); got != 1 {
			t.Fatalf("proxy policy calls = %d, want 1", got)
		}
	})

	t.Run("skipping handler falls through to the guarded direct dial", func(t *testing.T) {
		var handlerCalls, dialCalls atomic.Int32
		tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, errLane15RelayDial
		}}
		tr.RegisterProtocol("http", roundTripFunc(func(*http.Request) (*http.Response, error) {
			handlerCalls.Add(1)
			return nil, http.ErrSkipAltProtocol
		}))

		client := newRelayClient(t, tr)
		req, err := http.NewRequest(http.MethodGet, "http://8.8.8.8:1/seg.ts", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(req); !errors.Is(err, errLane15RelayDial) {
			t.Fatalf("relay request returned %v, want the guarded dial error", err)
		}
		if got := handlerCalls.Load(); got != 1 {
			t.Fatalf("skip handler calls = %d, want 1", got)
		}
		if got := dialCalls.Load(); got != 1 {
			t.Fatalf("guarded dial calls = %d, want 1", got)
		}
	})

	t.Run("skipping handler falls through to the configured proxy", func(t *testing.T) {
		var handlerCalls atomic.Int32
		var proxied atomic.Int32
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.String() == "http://alt.invalid/master.m3u8" {
				proxied.Add(1)
			}
			_, _ = io.WriteString(w, "ok")
		}))
		defer proxySrv.Close()
		proxyURL, err := url.Parse(proxySrv.URL)
		if err != nil {
			t.Fatal(err)
		}

		tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		tr.RegisterProtocol("http", roundTripFunc(func(*http.Request) (*http.Response, error) {
			handlerCalls.Add(1)
			return nil, http.ErrSkipAltProtocol
		}))

		client := newRelayClient(t, tr)
		resp, err := client.Get("http://alt.invalid/master.m3u8")
		if err != nil {
			t.Fatalf("skipping handler did not fall through to the proxy: %v", err)
		}
		_ = resp.Body.Close()
		if got := handlerCalls.Load(); got != 1 {
			t.Fatalf("skip handler calls = %d, want 1", got)
		}
		if got := proxied.Load(); got != 1 {
			t.Fatalf("forward proxy saw %d playlist requests, want 1", got)
		}
	})
}

// Codex 6.2 Sol High Re-Review #16 (Wave 4 Lane L) findings 2-4, player side:
//
//  2. The relay guard must rewind a body consumed by a skipping caller handler
//     and never mutate the caller's request or forward a spent body.
//  3. An external HTTP/2 configuration with a caller-provided ClientConnPool is
//     dispatched before the proxy policy, exactly as net/http does.
//  4. Malformed headers and trailers are rejected before any caller handler.

type lane16RelayHTTP2Config struct {
	external bool
	skip     bool
	calls    atomic.Int32
}

var _ source.ExternalHTTP2Config = (*lane16RelayHTTP2Config)(nil)

func (*lane16RelayHTTP2Config) HTTP2Config() http.HTTP2Config            { return http.HTTP2Config{} }
func (*lane16RelayHTTP2Config) DisableCompression() bool                 { return false }
func (*lane16RelayHTTP2Config) MaxHeaderListSize() int64                 { return 0 }
func (*lane16RelayHTTP2Config) IdleConnTimeout() time.Duration           { return 0 }
func (*lane16RelayHTTP2Config) ConnFromContext(context.Context) net.Conn { return nil }
func (*lane16RelayHTTP2Config) DialFromContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("lane16: unexpected external dial")
}
func (c *lane16RelayHTTP2Config) ExternalRoundTrip() bool { return c.external }
func (c *lane16RelayHTTP2Config) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	if c.skip {
		return nil, http.ErrSkipAltProtocol
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
		Body:       io.NopCloser(strings.NewReader("#EXTM3U\n")),
		Request:    req,
	}, nil
}
func (*lane16RelayHTTP2Config) Registered(*http.Transport) {}

type lane16RelayBodyProxy struct {
	server *httptest.Server
	mu     sync.Mutex
	bodies [][]byte
}

func newLane16RelayBodyProxy(t *testing.T) *lane16RelayBodyProxy {
	t.Helper()
	p := &lane16RelayBodyProxy{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("lane16 relay proxy read body: %v", err)
			return
		}
		p.mu.Lock()
		p.bodies = append(p.bodies, body)
		p.mu.Unlock()
		_, _ = io.WriteString(w, "proxied")
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *lane16RelayBodyProxy) url() *url.URL {
	u, err := url.Parse(p.server.URL)
	if err != nil {
		panic(err)
	}
	return u
}

func (p *lane16RelayBodyProxy) recorded() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.bodies...)
}

type lane16RelayTrackedBody struct {
	*strings.Reader
	closed bool
}

func (b *lane16RelayTrackedBody) Close() error {
	b.closed = true
	return nil
}

func TestWave4LaneLReview16RelayGuardRewindsCallerProtocolBody(t *testing.T) {
	const payload = "lane16-relay-payload"

	newGuard := func(t *testing.T, handler http.RoundTripper, proxy *url.URL) *relayDialTransport {
		t.Helper()
		tr := &http.Transport{Proxy: http.ProxyURL(proxy)}
		tr.RegisterProtocol("http", handler)
		guard := relayPublicDialGuard(tr, StreamOptions{URL: "https://cdn.example/master.m3u8"})
		t.Cleanup(guard.CloseIdleConnections)
		return guard
	}

	readingHandler := func(calls *atomic.Int32) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				return nil, err
			}
			return nil, http.ErrSkipAltProtocol
		})
	}

	t.Run("consumed body without GetBody is never forwarded empty", func(t *testing.T) {
		proxy := newLane16RelayBodyProxy(t)
		var handlerCalls atomic.Int32
		guard := newGuard(t, readingHandler(&handlerCalls), proxy.url())

		body := &lane16RelayTrackedBody{Reader: strings.NewReader(payload)}
		req, err := http.NewRequest(http.MethodPost, "http://alt.invalid/master.m3u8", body)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = int64(len(payload))
		if req.GetBody != nil {
			t.Fatal("precondition: request must have no GetBody")
		}
		resp, err := guard.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, source.ErrCallerProtocolBodySpent) {
			t.Fatalf("RoundTrip error = %v, want ErrCallerProtocolBodySpent", err)
		}
		if got := handlerCalls.Load(); got != 1 {
			t.Fatalf("skip handler calls = %d, want 1", got)
		}
		if bodies := proxy.recorded(); len(bodies) != 0 {
			t.Fatalf("fallback forwarded %d bodies (%q), want none", len(bodies), bodies)
		}
		if !body.closed {
			t.Fatal("consumed body was not closed after the failed rewind")
		}
	})

	t.Run("consumed body with GetBody is rewound without mutating the caller request", func(t *testing.T) {
		proxy := newLane16RelayBodyProxy(t)
		var handlerCalls atomic.Int32
		guard := newGuard(t, readingHandler(&handlerCalls), proxy.url())

		body := &lane16RelayTrackedBody{Reader: strings.NewReader(payload)}
		req, err := http.NewRequest(http.MethodPost, "http://alt.invalid/master.m3u8", body)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = int64(len(payload))
		req.GetBody = func() (io.ReadCloser, error) {
			return &lane16RelayTrackedBody{Reader: strings.NewReader(payload)}, nil
		}
		resp, err := guard.RoundTrip(req)
		if err != nil {
			t.Fatalf("rewound fallback failed: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if got := handlerCalls.Load(); got != 1 {
			t.Fatalf("skip handler calls = %d, want 1", got)
		}
		bodies := proxy.recorded()
		if len(bodies) != 1 || string(bodies[0]) != payload {
			t.Fatalf("fallback bodies = %q, want one %q", bodies, payload)
		}
		if req.Body != body {
			t.Fatal("guard replaced the caller request's Body (RoundTripper contract violation)")
		}
	})
}

func TestWave4LaneLReview16RelayGuardDispatchesExternalHTTP2BeforeProxy(t *testing.T) {
	t.Run("external round trip answers before the proxy policy", func(t *testing.T) {
		cfg := &lane16RelayHTTP2Config{external: true}
		var proxyCalls atomic.Int32
		tr := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
			proxyCalls.Add(1)
			return nil, errLane15RelayProxy
		}}
		tr.RegisterProtocol("http/2", cfg)

		guard := relayPublicDialGuard(tr, StreamOptions{URL: "https://cdn.example/master.m3u8"})
		defer guard.CloseIdleConnections()
		if guard.externalHTTP2 == nil {
			t.Fatal("relay guard did not capture the external HTTP/2 configuration")
		}
		req, err := http.NewRequest(http.MethodGet, "https://alt.invalid/master.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := guard.RoundTrip(req)
		if err != nil {
			t.Fatalf("external HTTP/2 handler was shadowed by the proxy policy: %v", err)
		}
		_ = resp.Body.Close()
		if got := cfg.calls.Load(); got != 1 {
			t.Fatalf("external RoundTrip calls = %d, want 1", got)
		}
		if got := proxyCalls.Load(); got != 0 {
			t.Fatalf("proxy policy calls = %d, want 0 (net/http dispatches the external config first)", got)
		}
	})

	t.Run("skipping external config is not invoked twice underneath", func(t *testing.T) {
		cfg := &lane16RelayHTTP2Config{external: true, skip: true}
		tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errLane15RelayDial
		}}
		tr.RegisterProtocol("http/2", cfg)

		guard := relayPublicDialGuard(tr, StreamOptions{URL: "https://cdn.example/master.m3u8"})
		defer guard.CloseIdleConnections()
		req, err := http.NewRequest(http.MethodGet, "https://alt.invalid/master.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := guard.RoundTrip(req); err == nil {
			t.Fatal("skipping external config unexpectedly answered the request")
		}
		if got := cfg.calls.Load(); got != 1 {
			t.Fatalf("external RoundTrip calls = %d, want 1 (guarded half must not redispatch)", got)
		}
	})
}

func TestWave4LaneLReview16RelayGuardValidatesRequestBeforeCallerProtocol(t *testing.T) {
	cases := []struct {
		name    string
		header  http.Header
		trailer http.Header
		want    string
	}{
		{"invalid header name", http.Header{"Bad Header": []string{"x"}}, nil, `net/http: invalid header field name "Bad Header"`},
		{"invalid header value", http.Header{"X-Test": []string{"bad\nvalue"}}, nil, `net/http: invalid header field value for "X-Test"`},
		{"invalid trailer name", nil, http.Header{"Bad Trailer": []string{"x"}}, `net/http: invalid trailer field name "Bad Trailer"`},
		{"invalid trailer value", nil, http.Header{"X-Test": []string{"bad\nvalue"}}, `net/http: invalid trailer field value for "X-Test"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var handlerCalls atomic.Int32
			tr := &http.Transport{}
			tr.RegisterProtocol("http", roundTripFunc(func(req *http.Request) (*http.Response, error) {
				handlerCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
					Body:       io.NopCloser(strings.NewReader("#EXTM3U\n")),
					Request:    req,
				}, nil
			}))
			guard := relayPublicDialGuard(tr, StreamOptions{URL: "https://cdn.example/master.m3u8"})
			defer guard.CloseIdleConnections()

			body := &lane16RelayTrackedBody{Reader: strings.NewReader("payload")}
			req, err := http.NewRequest(http.MethodPost, "http://alt.invalid/master.m3u8", body)
			if err != nil {
				t.Fatal(err)
			}
			if tc.header != nil {
				req.Header = tc.header
			}
			if tc.trailer != nil {
				req.Trailer = tc.trailer
			}
			resp, err := guard.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RoundTrip error = %v, want %q", err, tc.want)
			}
			if got := handlerCalls.Load(); got != 0 {
				t.Fatalf("caller protocol handler calls = %d, want 0 (validation must run first)", got)
			}
			if !body.closed {
				t.Fatal("invalid request body was not closed")
			}
		})
	}
}
