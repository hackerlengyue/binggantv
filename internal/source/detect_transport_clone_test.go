package source

import (
	"context"
	"crypto/tls"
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
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

// Codex 6.2 Sol High Re-Review #12 (Wave-4 Lane L) findings 1 and 3:
//  1. CloneClientTransport must rebuild guarded and retrying stacks layer by
//     layer instead of flattening them to a bare *http.Transport.
//  3. Transports carrying protocols registered with RegisterProtocol must not
//     be cloned, because Transport.Clone silently drops those handlers.

type laneLCloneRoundTripFunc func(*http.Request) (*http.Response, error)

func (f laneLCloneRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func laneLClonePlaylistResponse(req *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
		Body:       io.NopCloser(strings.NewReader("#EXTM3U\n")),
		Request:    req,
	}
}

func TestWave4LaneLReview12CloneClientTransportPreservesRestrictedGuard(t *testing.T) {
	guarded := WithRestrictedDialGuard(&http.Client{Timeout: 5 * time.Second})
	if !IsRestrictedDialGuarded(guarded) {
		t.Fatal("WithRestrictedDialGuard did not install the guard")
	}
	original, ok := guarded.Transport.(*restrictedDialTransport)
	if !ok || original.policy == nil {
		t.Fatalf("unexpected original guard: %#v", guarded.Transport)
	}

	cloned, changed := CloneClientTransport(guarded, TransportCloneOptions{DisableCompression: true})
	if !changed {
		t.Fatal("CloneClientTransport did not report a rebuild")
	}
	if cloned == guarded {
		t.Fatal("CloneClientTransport returned the input client")
	}
	if !IsRestrictedDialGuarded(cloned) {
		t.Fatal("CloneClientTransport flattened the restricted dial guard")
	}
	guard, ok := cloned.Transport.(*restrictedDialTransport)
	if !ok {
		t.Fatalf("cloned transport = %T, want *restrictedDialTransport", cloned.Transport)
	}
	if guard.policy == nil {
		t.Fatal("clone lost the forward-proxy policy")
	}
	if reflect.ValueOf(guard.policy).Pointer() != reflect.ValueOf(original.policy).Pointer() {
		t.Fatal("clone replaced the forward-proxy policy")
	}
	direct, ok := guard.direct.(*http.Transport)
	if !ok || !direct.DisableCompression {
		t.Fatalf("direct half = %#v, want compression disabled", guard.direct)
	}
	proxied, ok := guard.proxied.(*http.Transport)
	if !ok || !proxied.DisableCompression {
		t.Fatalf("proxied half = %#v, want compression disabled", guard.proxied)
	}

	// The guarded direct side still rejects restricted destinations.
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:1/seg.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cloned.Do(req); !errors.Is(err, errRestrictedMediaDial) {
		t.Fatalf("guarded dial returned %v, want errRestrictedMediaDial", err)
	}
}

func TestWave4LaneLReview12CloneClientTransportClearsProxyPolicyOnly(t *testing.T) {
	guarded := WithRestrictedDialGuard(&http.Client{Timeout: 5 * time.Second})
	cloned, changed := CloneClientTransport(guarded, TransportCloneOptions{DisableSystemProxy: true})
	if !changed {
		t.Fatal("CloneClientTransport did not report a rebuild")
	}
	if !IsRestrictedDialGuarded(cloned) {
		t.Fatal("DisableSystemProxy dropped the restricted dial guard")
	}
	guard, ok := cloned.Transport.(*restrictedDialTransport)
	if !ok {
		t.Fatalf("cloned transport = %T, want *restrictedDialTransport", cloned.Transport)
	}
	if guard.policy != nil {
		t.Fatal("DisableSystemProxy left the forward-proxy policy in place")
	}
	direct, ok := guard.direct.(*http.Transport)
	if !ok {
		t.Fatalf("direct half = %T, want *http.Transport", guard.direct)
	}
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:1/seg.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := direct.RoundTrip(req); !errors.Is(err, errRestrictedMediaDial) {
		t.Fatalf("guarded direct dial returned %v, want errRestrictedMediaDial", err)
	}
}

func TestWave4LaneLReview12CloneClientTransportPreservesRetrySettings(t *testing.T) {
	var slept []time.Duration
	retrier := &retryingRoundTripper{
		base:    &http.Transport{Proxy: http.ProxyFromEnvironment},
		backoff: []time.Duration{7 * time.Millisecond},
		sleep: func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		},
	}
	client := &http.Client{Transport: retrier}

	cloned, changed := CloneClientTransport(client, TransportCloneOptions{
		DisableCompression: true,
		Transform:          func(tr *http.Transport) { tr.ResponseHeaderTimeout = 3 * time.Second },
	})
	if !changed {
		t.Fatal("CloneClientTransport did not report a rebuild")
	}
	clonedRetrier, ok := cloned.Transport.(*retryingRoundTripper)
	if !ok {
		t.Fatalf("cloned transport = %T, want *retryingRoundTripper", cloned.Transport)
	}
	if clonedRetrier == retrier {
		t.Fatal("clone reused the caller's retrying layer")
	}
	if len(clonedRetrier.backoff) != 1 || clonedRetrier.backoff[0] != 7*time.Millisecond {
		t.Fatalf("backoff = %v, want the caller's schedule", clonedRetrier.backoff)
	}
	if clonedRetrier.sleep == nil {
		t.Fatal("clone lost the caller's sleep hook")
	}
	base, ok := clonedRetrier.base.(*http.Transport)
	if !ok {
		t.Fatalf("retry base = %T, want *http.Transport", clonedRetrier.base)
	}
	if base == retrier.base {
		t.Fatal("retry base was not rebuilt")
	}
	if !base.DisableCompression || base.ResponseHeaderTimeout != 3*time.Second {
		t.Fatalf("rebuilt base compression=%v timeout=%v", base.DisableCompression, base.ResponseHeaderTimeout)
	}
	if _, ok := clonedRetrier.Unwrap().(*http.Transport); !ok {
		t.Fatalf("Unwrap = %T, want the rebuilt transport", clonedRetrier.Unwrap())
	}
}

func TestWave4LaneLReview12CloneClientTransportKeepsOpaqueAndDefaultTransport(t *testing.T) {
	t.Run("opaque transport", func(t *testing.T) {
		opaque := laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return laneLClonePlaylistResponse(req), nil
		})
		client := &http.Client{Transport: opaque}
		cloned, changed := CloneClientTransport(client, TransportCloneOptions{DisableCompression: true})
		if changed || cloned != client {
			t.Fatalf("opaque transport was rebuilt: changed=%v cloned==client=%v", changed, cloned == client)
		}
	})

	t.Run("custom default transport", func(t *testing.T) {
		orig := http.DefaultTransport
		defer func() { http.DefaultTransport = orig }()
		http.DefaultTransport = laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return laneLClonePlaylistResponse(req), nil
		})
		client := &http.Client{}
		cloned, changed := CloneClientTransport(client, TransportCloneOptions{
			DefaultProxy:       SystemProxyDynamic,
			DisableCompression: true,
		})
		if changed || cloned != client {
			t.Fatalf("custom default transport was rebuilt: changed=%v cloned==client=%v", changed, cloned == client)
		}
		if cloned.Transport != nil {
			t.Fatalf("custom default transport was replaced by %T", cloned.Transport)
		}
	})
}

func TestWave4LaneLReview12WithDisabledCompressionPreservesRegisteredProtocols(t *testing.T) {
	var called bool
	tr := &http.Transport{}
	tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		if enc := req.Header.Get("Accept-Encoding"); enc != "" {
			t.Errorf("registered handler saw Accept-Encoding %q, want none", enc)
		}
		return laneLClonePlaylistResponse(req), nil
	}))
	client := &http.Client{Transport: tr}

	// Codex Re-Review #13: the transport is cloned now, and the clone carries
	// the registered handler instead of dropping it.
	disabled, changed := WithDisabledCompression(client)
	if !changed {
		t.Fatal("WithDisabledCompression did not clone a transport with registered protocols")
	}
	if disabled == client {
		t.Fatal("WithDisabledCompression returned the input client")
	}
	disabledTransport, ok := disabled.Transport.(*http.Transport)
	if !ok || !disabledTransport.DisableCompression {
		t.Fatalf("disabled transport = %#v, want compression disabled", disabled.Transport)
	}
	if tr.DisableCompression {
		t.Fatal("WithDisabledCompression mutated the caller's transport")
	}
	resp, err := disabled.Get("http://alt.invalid/master.m3u8")
	if err != nil {
		t.Fatalf("registered handler was bypassed: %v", err)
	}
	_ = resp.Body.Close()
	if !called {
		t.Fatal("registered protocol handler was never called")
	}
}

func TestWave4LaneLReview12DisableTransportCompression(t *testing.T) {
	if clone, changed := DisableTransportCompression(nil); clone != nil || changed {
		t.Fatalf("nil transport produced clone=%v changed=%v", clone, changed)
	}

	tr := &http.Transport{}
	clone, changed := DisableTransportCompression(tr)
	if !changed || clone == tr {
		t.Fatalf("plain transport clone changed=%v same=%v", changed, clone == tr)
	}
	if !clone.DisableCompression || tr.DisableCompression {
		t.Fatalf("clone compression=%v original compression=%v", clone.DisableCompression, tr.DisableCompression)
	}
	if again, changed := DisableTransportCompression(clone); changed || again != clone {
		t.Fatal("an already-disabled transport was cloned again")
	}

	// Codex Re-Review #13: a transport with an unrelated scheme registered is
	// cloned too, and the handler survives on the clone.
	var fileCalls int
	alt := &http.Transport{}
	alt.RegisterProtocol("file", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		fileCalls++
		return laneLClonePlaylistResponse(req), nil
	}))
	cloned, changed := DisableTransportCompression(alt)
	if !changed || cloned == alt {
		t.Fatal("a registered-protocol transport was not cloned")
	}
	if !cloned.DisableCompression {
		t.Fatal("clone did not disable compression")
	}
	if fileCalls != 0 {
		t.Fatalf("cloning invoked the registered handler %d times", fileCalls)
	}
	req, err := http.NewRequest(http.MethodGet, "file:///playlist.m3u8", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := cloned.RoundTrip(req)
	if err != nil {
		t.Fatalf("registered handler was dropped by the clone: %v", err)
	}
	_ = resp.Body.Close()
	if fileCalls != 1 {
		t.Fatalf("registered handler calls = %d, want 1", fileCalls)
	}
}

func TestWave4LaneLReview12WithDisabledCompressionStillSuppressesGzip(t *testing.T) {
	var mu sync.Mutex
	var encodings []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		encodings = append(encodings, r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	// Control: net/http injects its own gzip on an ordinary transport.
	control := &http.Client{Transport: &http.Transport{}}
	resp, err := control.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	disabled, changed := WithDisabledCompression(&http.Client{Transport: &http.Transport{}})
	if !changed {
		t.Fatal("WithDisabledCompression did not clone an ordinary transport")
	}
	resp, err = disabled.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(encodings) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(encodings))
	}
	if encodings[0] != "gzip" {
		t.Fatalf("control Accept-Encoding = %q, want gzip", encodings[0])
	}
	if encodings[1] != "" {
		t.Fatalf("disabled transport sent Accept-Encoding %q, want none", encodings[1])
	}
}

// Codex 6.2 Sol High Re-Review #13 (Wave-4 Lane L):
//
//	1. Protocol detection must read net/http's altProto atomic state through
//	   its own synchronization instead of reflecting on its payload.
//	2. Rebuilding a guarded transport must keep DNS/IP guarding for ordinary
//	   HTTP requests even when an unrelated protocol, or an http handler that
//	   skips, is registered.
//	3. Disabled compression must reach the fallback HTTP request of a
//	   registered handler that skips, and unrelated schemes must not opt out.
//	4. HLS blocking reloads must keep registered handlers when the header
//	   timeout is widened.

var errLane13Dial = errors.New("lane13: base dial reached")

func TestWave4LaneLReview13CloneHTTPTransportPreservesRegisteredProtocols(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	record := func(scheme string) laneLCloneRoundTripFunc {
		return func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			calls[scheme]++
			mu.Unlock()
			return laneLClonePlaylistResponse(req), nil
		}
	}

	tr := &http.Transport{}
	tr.RegisterProtocol("https", record("https"))
	tr.RegisterProtocol("http", record("http"))
	tr.RegisterProtocol("file", record("file"))

	clone := CloneHTTPTransport(tr)
	if clone == nil || clone == tr {
		t.Fatal("CloneHTTPTransport did not return a new transport")
	}
	if !TransportHasRegisteredProtocols(tr) || !TransportHasRegisteredProtocols(clone) {
		t.Fatal("registered protocols were not reported before or after cloning")
	}
	handlers := registeredProtocolHandlers(clone)
	if len(handlers) != 3 {
		t.Fatalf("clone carries %d protocol handlers, want 3", len(handlers))
	}
	for _, scheme := range []string{"https", "http", "file"} {
		if handlers[scheme] == nil {
			t.Fatalf("clone lost the %q handler", scheme)
		}
	}

	for _, tc := range [...]struct {
		scheme string
		url    string
	}{
		{"https", "https://alt.invalid/master.m3u8"},
		{"http", "http://alt.invalid/master.m3u8"},
		{"file", "file:///master.m3u8"},
	} {
		req, err := http.NewRequest(http.MethodGet, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := clone.RoundTrip(req)
		if err != nil {
			t.Fatalf("%s handler was dropped by the clone: %v", tc.scheme, err)
		}
		_ = resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	for _, scheme := range []string{"https", "http", "file"} {
		if calls[scheme] != 1 {
			t.Fatalf("%s handler calls = %d, want 1", scheme, calls[scheme])
		}
	}
}

func TestWave4LaneLReview13CloneHTTPTransportSkipsBundledHTTP2(t *testing.T) {
	tr := &http.Transport{}
	// Clone materializes net/http's lazily installed bundled HTTP/2 handler for
	// "https" on the original transport.
	_ = tr.Clone()
	if got := len(registeredProtocolHandlers(tr)); got == 0 {
		t.Fatal("net/http did not install its bundled HTTP/2 handler")
	}
	if TransportHasRegisteredProtocols(tr) {
		t.Fatal("bundled HTTP/2 handler was reported as a caller registration")
	}
	clone := CloneHTTPTransport(tr)
	if got := len(registeredProtocolHandlers(clone)); got != 0 {
		t.Fatalf("clone copied %d handlers, want none (bundled HTTP/2 must not be copied)", got)
	}
	if TransportHasRegisteredProtocols(clone) {
		t.Fatal("clone reports a caller registration after cloning a bare transport")
	}
}

func TestWave4LaneLReview13CloneHTTPTransportRaceFree(t *testing.T) {
	tr := &http.Transport{}
	const workers = 8
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Triggers net/http's lazy HTTP/2 initialization concurrently with
			// the protocol reads and copies below.
			_ = tr.Clone()
		}()
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = CloneHTTPTransport(tr)
			_ = TransportHasRegisteredProtocols(tr)
			_, _ = DisableTransportCompression(tr)
			if client, changed := WithDisabledCompression(&http.Client{Transport: tr}); changed {
				client.CloseIdleConnections()
			}
		}()
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tr.RegisterProtocol(fmt.Sprintf("lane13-%d", i), laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return laneLClonePlaylistResponse(req), nil
			}))
		}(i)
	}
	wg.Wait()
	if !TransportHasRegisteredProtocols(tr) {
		t.Fatal("concurrent registrations were not observed")
	}
}

func TestWave4LaneLReview13DisableTransportCompressionCoversFallback(t *testing.T) {
	var mu sync.Mutex
	var encodings []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		encodings = append(encodings, r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	t.Run("unrelated registered scheme", func(t *testing.T) {
		tr := &http.Transport{}
		tr.RegisterProtocol("file", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return laneLClonePlaylistResponse(req), nil
		}))
		disabled, changed := WithDisabledCompression(&http.Client{Transport: tr})
		if !changed {
			t.Fatal("WithDisabledCompression did not clone the transport")
		}
		defer disabled.CloseIdleConnections()
		resp, err := disabled.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	})

	t.Run("skip handler falls through", func(t *testing.T) {
		var calls int32
		tr := &http.Transport{}
		tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return nil, http.ErrSkipAltProtocol
		}))
		disabled, changed := WithDisabledCompression(&http.Client{Transport: tr})
		if !changed {
			t.Fatal("WithDisabledCompression did not clone the transport")
		}
		defer disabled.CloseIdleConnections()
		resp, err := disabled.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if atomic.LoadInt32(&calls) != 1 {
			t.Fatalf("skip handler calls = %d, want 1", calls)
		}
	})

	mu.Lock()
	defer mu.Unlock()
	if len(encodings) != 2 {
		t.Fatalf("origin saw %d requests, want 2", len(encodings))
	}
	for i, enc := range encodings {
		if enc != "" {
			t.Fatalf("request %d sent Accept-Encoding %q, want none", i, enc)
		}
	}
}

func TestWave4LaneLReview13RestrictedGuardKeepsRegisteredProtocols(t *testing.T) {
	t.Run("unrelated scheme still blocks loopback", func(t *testing.T) {
		tr := &http.Transport{}
		tr.RegisterProtocol("file", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return laneLClonePlaylistResponse(req), nil
		}))
		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		defer guarded.CloseIdleConnections()
		req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:1/seg.ts", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := guarded.Do(req); !errors.Is(err, errRestrictedMediaDial) {
			t.Fatalf("guarded dial returned %v, want errRestrictedMediaDial", err)
		}
	})

	t.Run("skip handler falls through to guarded dial", func(t *testing.T) {
		var handlerCalls, dialCalls int32
		var dialed atomic.Value
		tr := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				atomic.AddInt32(&dialCalls, 1)
				dialed.Store(addr)
				return nil, errLane13Dial
			},
		}
		tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			atomic.AddInt32(&handlerCalls, 1)
			return nil, http.ErrSkipAltProtocol
		}))
		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		defer guarded.CloseIdleConnections()
		req, err := http.NewRequest(http.MethodGet, "http://8.8.8.8:1/seg.ts", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := guarded.Do(req); !errors.Is(err, errLane13Dial) {
			t.Fatalf("guarded request returned %v, want the base dial error", err)
		}
		if atomic.LoadInt32(&handlerCalls) != 1 {
			t.Fatalf("skip handler calls = %d, want 1", handlerCalls)
		}
		if atomic.LoadInt32(&dialCalls) != 1 {
			t.Fatalf("base dial calls = %d, want 1", dialCalls)
		}
		if got, _ := dialed.Load().(string); got != "8.8.8.8:1" {
			t.Fatalf("base dial address = %q, want 8.8.8.8:1", got)
		}
	})

	t.Run("active handler still answers public host", func(t *testing.T) {
		var calls int32
		tr := &http.Transport{}
		tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return laneLClonePlaylistResponse(req), nil
		}))
		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		defer guarded.CloseIdleConnections()
		req, err := http.NewRequest(http.MethodGet, "http://alt.invalid/master.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := guarded.Do(req)
		if err != nil {
			t.Fatalf("registered handler was dropped by the guard: %v", err)
		}
		_ = resp.Body.Close()
		if atomic.LoadInt32(&calls) != 1 {
			t.Fatalf("registered handler calls = %d, want 1", calls)
		}
	})
}

func TestWave4LaneLReview13HLSBlockingReloadClientKeepsRegisteredProtocols(t *testing.T) {
	var calls int32
	tr := &http.Transport{ResponseHeaderTimeout: 5 * time.Second}
	tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return laneLClonePlaylistResponse(req), nil
	}))
	base := &http.Client{Transport: tr}

	blocking := HLSBlockingReloadClient(base)
	if blocking == base {
		t.Fatal("HLSBlockingReloadClient reused the unwidened client")
	}
	widened, ok := blocking.Transport.(*http.Transport)
	if !ok || widened == tr {
		t.Fatalf("blocking transport = %T, want a widened clone", blocking.Transport)
	}
	if widened.ResponseHeaderTimeout < 20*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want at least 20s", widened.ResponseHeaderTimeout)
	}
	resp, err := blocking.Get("http://alt.invalid/live.m3u8")
	if err != nil {
		t.Fatalf("registered handler was dropped while widening: %v", err)
	}
	_ = resp.Body.Close()
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("registered handler calls = %d, want 1", calls)
	}
}

// Codex 6.2 Sol High Re-Review #14 (Wave 4 Lane L) finding 2:
// applyHLSSourceProxyHeaderDeadlines must use CloneHTTPTransport so the
// same-origin HLS proxy preserves caller-registered protocol handlers.

// Codex 6.2 Sol High Re-Review #15 (Wave 4 Lane L) findings 1 and 2 replace the
// review-14 assumption that external "http/2" registrations are dropped:
//
//  1. The external golang.org/x/net/http2 configuration is replayed through a
//     read-only wrapper, so the clone inherits DisableCompression and the rest
//     of the *http2.Transport settings while Registered(clone) never rebinds
//     the caller's lazyt1.
//  2. Transport.Clone copies the bundled TLSNextProto["h2"] stub when the
//     caller supplied a non-nil TLSNextProto; the clone must drop that stub so
//     it can initialize its own bundled HTTP/2 state.

func TestWave4LaneLReview15CloneHTTPTransportPreservesExternalHTTP2Config(t *testing.T) {
	var mu sync.Mutex
	var encodings []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		encodings = append(encodings, r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tr := &http.Transport{TLSClientConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig}
	tr2, err := http2.ConfigureTransports(tr)
	if err != nil {
		t.Fatalf("http2.ConfigureTransports: %v", err)
	}
	if tr2 == nil {
		t.Fatal("http2.ConfigureTransports returned nil")
	}
	// The setting lives only on the *http2.Transport; net/http reads it through
	// the "http/2" registration.
	tr2.DisableCompression = true

	if _, ok := registeredProtocolHandlers(tr)["http/2"]; !ok {
		t.Fatal("expected Go 1.27+ http2.ConfigureTransports to install an \"http/2\" registration")
	}
	if TransportHasRegisteredProtocols(tr) {
		t.Fatal("external http/2 config hook was reported as a caller URL-scheme handler")
	}

	var fileCalls int32
	tr.RegisterProtocol("file", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&fileCalls, 1)
		return laneLClonePlaylistResponse(req), nil
	}))
	if !TransportHasRegisteredProtocols(tr) {
		t.Fatal("custom file protocol handler was not reported")
	}

	const workers = 16
	const iters = 32
	var wg sync.WaitGroup
	clones := make([]*http.Transport, workers)
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			var last *http.Transport
			for j := 0; j < iters; j++ {
				last = CloneHTTPTransport(tr)
			}
			clones[i] = last
		}()
	}
	wg.Wait()

	// tr2 stays bound to tr rather than being rebound to a clone.
	lazyt1 := reflect.ValueOf(tr2).Elem().FieldByName("lazyt1")
	if !lazyt1.IsValid() || lazyt1.Kind() != reflect.Pointer {
		t.Fatal("x/net/http2 Transport no longer exposes lazyt1 for this check")
	}
	if lazyt1.Pointer() != reflect.ValueOf(tr).Pointer() {
		t.Fatal("CloneHTTPTransport rebound caller's x/net/http2 transport to a clone")
	}

	for idx, clone := range clones {
		if clone == nil || clone == tr {
			t.Fatalf("clone[%d] = %p, want distinct transport", idx, clone)
		}
		// The external config is replayed through the read-only wrapper, not
		// dropped and not re-registered as the caller's original handler.
		handler, ok := registeredProtocolHandlers(clone)["http/2"]
		if !ok {
			t.Fatalf("clone[%d] lost the external \"http/2\" configuration", idx)
		}
		if _, isWrapper := handler.(clonedHTTP2ExternalConfig); !isWrapper {
			t.Fatalf("clone[%d] replayed the caller's http/2 handler (%T) instead of the read-only wrapper", idx, handler)
		}
		if !TransportHasRegisteredProtocols(clone) {
			t.Fatalf("clone[%d] lost the caller's file handler", idx)
		}
		if clone.Protocols == nil || !clone.Protocols.HTTP2() {
			t.Fatalf("clone[%d] lost HTTP2 protocol enablement: %#v", idx, clone.Protocols)
		}
		req, err := http.NewRequest(http.MethodGet, "file:///stream.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := clone.RoundTrip(req)
		if err != nil {
			t.Fatalf("clone[%d] dropped registered file handler: %v", idx, err)
		}
		_ = resp.Body.Close()
	}
	if got := atomic.LoadInt32(&fileCalls); got != workers {
		t.Fatalf("registered file handler calls = %d, want %d", got, workers)
	}

	// Prove the external HTTP/2 settings reach real connections: both the
	// original transport and a clone must negotiate HTTP/2 without sending
	// Accept-Encoding, because tr2.DisableCompression is true.
	fetch := func(client *http.Client, label string) {
		t.Helper()
		resp, err := client.Get(srv.URL + "/" + label)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.ProtoMajor != 2 {
			t.Fatalf("%s negotiated %s, want HTTP/2", label, resp.Proto)
		}
	}
	fetch(&http.Client{Transport: tr}, "original")
	fetch(&http.Client{Transport: clones[0]}, "clone")

	mu.Lock()
	defer mu.Unlock()
	if len(encodings) != 2 {
		t.Fatalf("origin saw %d requests, want 2", len(encodings))
	}
	for i, enc := range encodings {
		if enc != "" {
			t.Fatalf("request %d sent Accept-Encoding %q, want none (tr2.DisableCompression was dropped)", i, enc)
		}
	}
}

func TestWave4LaneLReview15CloneHTTPTransportRebuildsBundledHTTP2WithExplicitTLSNextProto(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tr := &http.Transport{
		TLSClientConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
		// A documented way to keep HTTP/2 off; here the explicit Protocols
		// below enable it, so net/http's configureHTTP2 stores its stub in this
		// non-nil map and Transport.Clone copies the stub onto the clone.
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
		Protocols:    new(http.Protocols),
	}
	tr.Protocols.SetHTTP1(true)
	tr.Protocols.SetHTTP2(true)

	resp, err := (&http.Client{Transport: tr}).Get(srv.URL + "/original")
	if err != nil {
		t.Fatalf("original transport: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("original transport negotiated %s, want HTTP/2", resp.Proto)
	}
	if stub, ok := tr.TLSNextProto["h2"]; !ok || !isBundledHTTP2TLSNextProtoStub(stub) {
		t.Fatalf("expected net/http to install its bundled h2 stub, got %v", ok)
	}

	clone := CloneHTTPTransport(tr)
	if _, ok := clone.TLSNextProto["h2"]; ok {
		t.Fatal("clone kept net/http's bundled h2 stub and will fail with \"unexpected use of stub RoundTripper\"")
	}
	resp, err = (&http.Client{Transport: clone}).Get(srv.URL + "/clone")
	if err != nil {
		t.Fatalf("cloned transport: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("cloned transport negotiated %s, want HTTP/2", resp.Proto)
	}
}

func TestWave4LaneLReview15CloneHTTPTransportKeepsCallerH2TLSNextProto(t *testing.T) {
	custom := func(string, *tls.Conn) http.RoundTripper {
		return laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return laneLClonePlaylistResponse(req), nil
		})
	}
	tr := &http.Transport{
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{"h2": custom},
	}
	// net/http returns early when the caller owns "h2", so no bundled stub
	// exists and the clone must keep the caller's handler untouched.
	clone := CloneHTTPTransport(tr)
	got, ok := clone.TLSNextProto["h2"]
	if !ok || got == nil {
		t.Fatal("clone dropped the caller's custom h2 handler")
	}
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(custom).Pointer() {
		t.Fatal("clone replaced the caller's custom h2 handler")
	}
}

func TestWave4LaneLReview14ApplyHLSSourceProxyHeaderDeadlinesPreservesRegisteredProtocols(t *testing.T) {
	deadlines := hlsProxyHeaderDeadlines{
		ResponseHeader: 2 * time.Second,
		TLSHandshake:   3 * time.Second,
	}

	t.Run("plain transport", func(t *testing.T) {
		var calls int32
		tr := &http.Transport{
			ResponseHeaderTimeout: 30 * time.Second,
			TLSHandshakeTimeout:   30 * time.Second,
		}
		tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return laneLClonePlaylistResponse(req), nil
		}))
		client := &http.Client{Transport: tr}

		applyHLSSourceProxyHeaderDeadlines(client, deadlines)

		cloned, ok := client.Transport.(*http.Transport)
		if !ok || cloned == tr {
			t.Fatalf("client.Transport = %T (same=%v), want distinct *http.Transport", client.Transport, cloned == tr)
		}
		if cloned.ResponseHeaderTimeout != 2*time.Second || cloned.TLSHandshakeTimeout != 3*time.Second {
			t.Fatalf("deadlines = (%v, %v), want (2s, 3s)", cloned.ResponseHeaderTimeout, cloned.TLSHandshakeTimeout)
		}
		if tr.ResponseHeaderTimeout != 30*time.Second {
			t.Fatalf("original transport was mutated: ResponseHeaderTimeout=%v", tr.ResponseHeaderTimeout)
		}
		resp, err := client.Get("http://alt.invalid/master.m3u8")
		if err != nil {
			t.Fatalf("registered protocol handler was dropped: %v", err)
		}
		_ = resp.Body.Close()
		if atomic.LoadInt32(&calls) != 1 {
			t.Fatalf("registered handler calls = %d, want 1", calls)
		}
	})

	t.Run("retrying transport", func(t *testing.T) {
		var calls int32
		tr := &http.Transport{ResponseHeaderTimeout: 30 * time.Second}
		tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return laneLClonePlaylistResponse(req), nil
		}))
		retrier := &retryingRoundTripper{base: tr}
		client := &http.Client{Transport: retrier}

		applyHLSSourceProxyHeaderDeadlines(client, deadlines)

		clonedRetrier, ok := client.Transport.(*retryingRoundTripper)
		if !ok || clonedRetrier == retrier {
			t.Fatalf("client.Transport = %T, want cloned *retryingRoundTripper", client.Transport)
		}
		clonedBase, ok := clonedRetrier.base.(*http.Transport)
		if !ok || clonedBase == tr {
			t.Fatalf("retrying base = %T, want cloned *http.Transport", clonedRetrier.base)
		}
		if clonedBase.ResponseHeaderTimeout != 2*time.Second {
			t.Fatalf("ResponseHeaderTimeout = %v, want 2s", clonedBase.ResponseHeaderTimeout)
		}
		resp, err := client.Get("http://alt.invalid/master.m3u8")
		if err != nil {
			t.Fatalf("registered protocol handler was dropped under retryingRoundTripper: %v", err)
		}
		_ = resp.Body.Close()
		if atomic.LoadInt32(&calls) != 1 {
			t.Fatalf("registered handler calls = %d, want 1", calls)
		}
	})
}

// Codex 6.2 Sol High Re-Review #15 (Wave 4 Lane L) finding 4: a dial guard must
// mirror net/http.Transport's dispatch order, trying a caller-registered
// URL-scheme handler before it evaluates the proxy policy, and invoking a
// skipping handler exactly once.

var (
	errLane15ProxyPolicy = errors.New("lane15: proxy policy evaluated")
	errLane15BaseDial    = errors.New("lane15: guarded base dial reached")
)

func TestWave4LaneLReview15RestrictedGuardDispatchesCallerProtocolBeforeProxy(t *testing.T) {
	t.Run("active handler never consults the proxy policy", func(t *testing.T) {
		var handlerCalls, proxyCalls int32
		tr := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
			atomic.AddInt32(&proxyCalls, 1)
			return nil, errLane15ProxyPolicy
		}}
		tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			atomic.AddInt32(&handlerCalls, 1)
			return laneLClonePlaylistResponse(req), nil
		}))

		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		defer guarded.CloseIdleConnections()
		req, err := http.NewRequest(http.MethodGet, "http://alt.invalid/master.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := guarded.Do(req)
		if err != nil {
			t.Fatalf("registered handler was shadowed by the proxy policy: %v", err)
		}
		_ = resp.Body.Close()
		if got := atomic.LoadInt32(&handlerCalls); got != 1 {
			t.Fatalf("registered handler calls = %d, want 1", got)
		}
		if got := atomic.LoadInt32(&proxyCalls); got != 0 {
			t.Fatalf("proxy policy calls = %d, want 0 (net/http dispatches the handler first)", got)
		}
	})

	t.Run("skipping handler runs once and the proxy error is returned", func(t *testing.T) {
		var handlerCalls, proxyCalls int32
		tr := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
			atomic.AddInt32(&proxyCalls, 1)
			return nil, errLane15ProxyPolicy
		}}
		tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&handlerCalls, 1)
			return nil, http.ErrSkipAltProtocol
		}))

		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		defer guarded.CloseIdleConnections()
		req, err := http.NewRequest(http.MethodGet, "http://alt.invalid/master.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := guarded.Do(req); !errors.Is(err, errLane15ProxyPolicy) {
			t.Fatalf("guarded request returned %v, want the proxy policy error", err)
		}
		if got := atomic.LoadInt32(&handlerCalls); got != 1 {
			t.Fatalf("skip handler calls = %d, want 1", got)
		}
		if got := atomic.LoadInt32(&proxyCalls); got != 1 {
			t.Fatalf("proxy policy calls = %d, want 1", got)
		}
	})

	t.Run("skipping handler falls through to the guarded direct dial", func(t *testing.T) {
		var handlerCalls, dialCalls int32
		tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			atomic.AddInt32(&dialCalls, 1)
			return nil, errLane15BaseDial
		}}
		tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&handlerCalls, 1)
			return nil, http.ErrSkipAltProtocol
		}))

		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		defer guarded.CloseIdleConnections()
		req, err := http.NewRequest(http.MethodGet, "http://8.8.8.8:1/seg.ts", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := guarded.Do(req); !errors.Is(err, errLane15BaseDial) {
			t.Fatalf("guarded request returned %v, want the guarded dial error", err)
		}
		if got := atomic.LoadInt32(&handlerCalls); got != 1 {
			t.Fatalf("skip handler calls = %d, want 1", got)
		}
		if got := atomic.LoadInt32(&dialCalls); got != 1 {
			t.Fatalf("guarded dial calls = %d, want 1", got)
		}
	})

	t.Run("skipping handler falls through to the configured proxy", func(t *testing.T) {
		var handlerCalls int32
		var mu sync.Mutex
		var proxied []string
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			proxied = append(proxied, r.URL.String())
			mu.Unlock()
			_, _ = io.WriteString(w, "ok")
		}))
		defer proxySrv.Close()
		proxyURL, err := url.Parse(proxySrv.URL)
		if err != nil {
			t.Fatal(err)
		}

		tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&handlerCalls, 1)
			return nil, http.ErrSkipAltProtocol
		}))

		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		defer guarded.CloseIdleConnections()
		req, err := http.NewRequest(http.MethodGet, "http://alt.invalid/master.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := guarded.Do(req)
		if err != nil {
			t.Fatalf("skipping handler did not fall through to the proxy: %v", err)
		}
		_ = resp.Body.Close()
		if got := atomic.LoadInt32(&handlerCalls); got != 1 {
			t.Fatalf("skip handler calls = %d, want 1", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(proxied) != 1 || proxied[0] != "http://alt.invalid/master.m3u8" {
			t.Fatalf("forward proxy saw %v, want a single request for the playlist", proxied)
		}
	})
}

func TestWave4LaneLReview15CloneClientTransportPreservesGuardProtocols(t *testing.T) {
	var handlerCalls, proxyCalls int32
	tr := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
		atomic.AddInt32(&proxyCalls, 1)
		return nil, errLane15ProxyPolicy
	}}
	tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&handlerCalls, 1)
		if enc := req.Header.Get("Accept-Encoding"); enc != "" {
			t.Errorf("registered handler saw Accept-Encoding %q, want none", enc)
		}
		return laneLClonePlaylistResponse(req), nil
	}))

	guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
	original, ok := guarded.Transport.(*restrictedDialTransport)
	if !ok || len(original.altProto) != 1 {
		t.Fatalf("guarded transport = %#v, want one caller protocol", guarded.Transport)
	}
	defer guarded.CloseIdleConnections()

	cloned, changed := CloneClientTransport(guarded, TransportCloneOptions{
		DisableCompression: true,
		Transform:          func(*http.Transport) {},
	})
	if !changed || cloned == guarded {
		t.Fatalf("CloneClientTransport did not rebuild the guard (changed=%v)", changed)
	}
	defer cloned.CloseIdleConnections()
	guard, ok := cloned.Transport.(*restrictedDialTransport)
	if !ok {
		t.Fatalf("cloned transport = %T, want *restrictedDialTransport", cloned.Transport)
	}
	if len(guard.altProto) != 1 || guard.altProto["http"] == nil {
		t.Fatalf("clone lost the guard's caller protocol: %#v", guard.altProto)
	}

	req, err := http.NewRequest(http.MethodGet, "http://alt.invalid/master.m3u8", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := cloned.Do(req)
	if err != nil {
		t.Fatalf("clone shadowed the registered handler with the proxy policy: %v", err)
	}
	_ = resp.Body.Close()
	if got := atomic.LoadInt32(&handlerCalls); got != 1 {
		t.Fatalf("registered handler calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&proxyCalls); got != 0 {
		t.Fatalf("proxy policy calls = %d, want 0", got)
	}
}

// Codex 6.2 Sol High Re-Review #16 (Wave 4 Lane L) findings 1-4, source side:
//
//  1. CloneHTTPTransport must keep an implicitly HTTP/2-enabled transport's
//     clone on HTTP/2: Transport.Clone initializes the original's
//     TLSClientConfig, which otherwise makes the clone treat HTTP/2 as
//     caller-disabled while TLS still advertises h2.
//  2. A guard must rewind a body consumed by a skipping caller handler and
//     never mutate the caller's request or forward a spent body.
//  3. An external HTTP/2 configuration with a caller-provided ClientConnPool is
//     dispatched before the proxy policy, exactly as net/http does.
//  4. Malformed headers and trailers are rejected before any caller handler.

type lane16ExternalHTTP2Config struct {
	external bool
	skip     bool
	calls    atomic.Int32
}

func (*lane16ExternalHTTP2Config) HTTP2Config() http.HTTP2Config { return http.HTTP2Config{} }
func (*lane16ExternalHTTP2Config) DisableCompression() bool      { return false }
func (*lane16ExternalHTTP2Config) MaxHeaderListSize() int64      { return 0 }
func (*lane16ExternalHTTP2Config) IdleConnTimeout() time.Duration {
	return 0
}
func (*lane16ExternalHTTP2Config) ConnFromContext(context.Context) net.Conn { return nil }
func (*lane16ExternalHTTP2Config) DialFromContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("lane16: unexpected external dial")
}
func (c *lane16ExternalHTTP2Config) ExternalRoundTrip() bool { return c.external }
func (c *lane16ExternalHTTP2Config) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	if c.skip {
		return nil, http.ErrSkipAltProtocol
	}
	return laneLClonePlaylistResponse(req), nil
}
func (*lane16ExternalHTTP2Config) Registered(*http.Transport) {}

type lane16BodyProxy struct {
	server *httptest.Server
	mu     sync.Mutex
	bodies [][]byte
}

func newLane16BodyProxy(t *testing.T) *lane16BodyProxy {
	t.Helper()
	p := &lane16BodyProxy{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("lane16 proxy read body: %v", err)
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

func (p *lane16BodyProxy) url() *url.URL {
	u, err := url.Parse(p.server.URL)
	if err != nil {
		panic(err)
	}
	return u
}

func (p *lane16BodyProxy) recorded() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.bodies...)
}

type lane16TrackedBody struct {
	*strings.Reader
	closed bool
}

func (b *lane16TrackedBody) Close() error {
	b.closed = true
	return nil
}

func TestWave4LaneLReview16CloneHTTPTransportKeepsImplicitHTTP2(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("origin saw %s, want HTTP/2", r.Proto)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tr := &http.Transport{}
	if tr.TLSClientConfig != nil || tr.Protocols != nil || tr.ForceAttemptHTTP2 {
		t.Fatal("precondition: transport must start with implicit HTTP/2 defaults")
	}
	clone := CloneHTTPTransport(tr)
	if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.NextProtos) == 0 {
		t.Fatal("Transport.Clone did not initialize the original transport's HTTP/2 TLS state")
	}
	if !clone.ForceAttemptHTTP2 {
		t.Fatal("clone of an implicitly HTTP/2-enabled transport lost HTTP/2 enablement")
	}
	if half := CloneHTTPTransportWithoutCallerProtocols(tr); !half.ForceAttemptHTTP2 {
		t.Fatal("guarded-half clone of an implicitly HTTP/2-enabled transport lost HTTP/2 enablement")
	}
	if clone.TLSClientConfig == nil {
		t.Fatal("clone lost the TLS config net/http initialized for HTTP/2")
	}
	clone.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	resp, err := (&http.Client{Transport: clone}).Get(srv.URL + "/implicit")
	if err != nil {
		t.Fatalf("cloned implicit HTTP/2 transport failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("clone negotiated %s, want HTTP/2", resp.Proto)
	}
}

func TestWave4LaneLReview16RestrictedGuardRewindsCallerProtocolBody(t *testing.T) {
	const payload = "lane16-payload"

	newGuard := func(t *testing.T, handler http.RoundTripper, proxy *url.URL) (*restrictedDialTransport, func()) {
		t.Helper()
		tr := &http.Transport{Proxy: http.ProxyURL(proxy)}
		tr.RegisterProtocol("http", handler)
		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		guard, ok := guarded.Transport.(*restrictedDialTransport)
		if !ok {
			t.Fatalf("guarded transport = %T, want *restrictedDialTransport", guarded.Transport)
		}
		return guard, guarded.CloseIdleConnections
	}

	readingHandler := func(calls *atomic.Int32) http.RoundTripper {
		return laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				return nil, err
			}
			return nil, http.ErrSkipAltProtocol
		})
	}

	t.Run("consumed body without GetBody is never forwarded empty", func(t *testing.T) {
		proxy := newLane16BodyProxy(t)
		var handlerCalls atomic.Int32
		guard, closeIdle := newGuard(t, readingHandler(&handlerCalls), proxy.url())
		defer closeIdle()

		body := &lane16TrackedBody{Reader: strings.NewReader(payload)}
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
		if !errors.Is(err, ErrCallerProtocolBodySpent) {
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
		proxy := newLane16BodyProxy(t)
		var handlerCalls atomic.Int32
		guard, closeIdle := newGuard(t, readingHandler(&handlerCalls), proxy.url())
		defer closeIdle()

		body := &lane16TrackedBody{Reader: strings.NewReader(payload)}
		req, err := http.NewRequest(http.MethodPost, "http://alt.invalid/master.m3u8", body)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = int64(len(payload))
		req.GetBody = func() (io.ReadCloser, error) {
			return &lane16TrackedBody{Reader: strings.NewReader(payload)}, nil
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

	t.Run("unread body falls through untouched without GetBody", func(t *testing.T) {
		proxy := newLane16BodyProxy(t)
		var handlerCalls atomic.Int32
		guard, closeIdle := newGuard(t, laneLCloneRoundTripFunc(func(*http.Request) (*http.Response, error) {
			handlerCalls.Add(1)
			return nil, http.ErrSkipAltProtocol
		}), proxy.url())
		defer closeIdle()

		body := &lane16TrackedBody{Reader: strings.NewReader(payload)}
		req, err := http.NewRequest(http.MethodPost, "http://alt.invalid/master.m3u8", body)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = int64(len(payload))
		resp, err := guard.RoundTrip(req)
		if err != nil {
			t.Fatalf("unread-body fallback failed: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		bodies := proxy.recorded()
		if len(bodies) != 1 || string(bodies[0]) != payload {
			t.Fatalf("fallback bodies = %q, want one %q", bodies, payload)
		}
	})
}

func TestWave4LaneLReview16RestrictedGuardDispatchesExternalHTTP2BeforeProxy(t *testing.T) {
	t.Run("external round trip answers before the proxy policy", func(t *testing.T) {
		cfg := &lane16ExternalHTTP2Config{external: true}
		var proxyCalls int32
		tr := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
			atomic.AddInt32(&proxyCalls, 1)
			return nil, errLane15ProxyPolicy
		}}
		tr.RegisterProtocol("http/2", cfg)

		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		defer guarded.CloseIdleConnections()
		guard, ok := guarded.Transport.(*restrictedDialTransport)
		if !ok || guard.externalHTTP2 == nil {
			t.Fatalf("guard = %#v, want the external HTTP/2 configuration captured", guarded.Transport)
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
		if got := atomic.LoadInt32(&proxyCalls); got != 0 {
			t.Fatalf("proxy policy calls = %d, want 0 (net/http dispatches the external config first)", got)
		}
	})

	t.Run("skipping external config is not invoked twice underneath", func(t *testing.T) {
		cfg := &lane16ExternalHTTP2Config{external: true, skip: true}
		tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errLane15BaseDial
		}}
		tr.RegisterProtocol("http/2", cfg)

		guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
		defer guarded.CloseIdleConnections()
		guard, ok := guarded.Transport.(*restrictedDialTransport)
		if !ok {
			t.Fatalf("guarded transport = %T, want *restrictedDialTransport", guarded.Transport)
		}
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

func TestWave4LaneLReview16RestrictedGuardValidatesRequestBeforeCallerProtocol(t *testing.T) {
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
			var handlerCalls int32
			tr := &http.Transport{}
			tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				atomic.AddInt32(&handlerCalls, 1)
				return laneLClonePlaylistResponse(req), nil
			}))
			guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
			defer guarded.CloseIdleConnections()
			guard, ok := guarded.Transport.(*restrictedDialTransport)
			if !ok {
				t.Fatalf("guarded transport = %T, want *restrictedDialTransport", guarded.Transport)
			}

			body := &lane16TrackedBody{Reader: strings.NewReader("payload")}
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
			if got := atomic.LoadInt32(&handlerCalls); got != 0 {
				t.Fatalf("caller protocol handler calls = %d, want 0 (validation must run first)", got)
			}
			if !body.closed {
				t.Fatal("invalid request body was not closed")
			}
		})
	}
}

// Codex 6.2 Sol High Re-Review #17 (Wave-4 Lane L):
//  1. Rewind must close through readTrackingBody.Close so an async Close in a
//     skipping handler can never double-close the underlying body.
//  2. requestRequiresHTTP1 must treat space/tab/comma as token boundaries
//     (matching net/http.hasToken), so "Connection: keep-alive upgrade" with
//     "Upgrade: websocket" skips external HTTP/2 dispatch.
//  3. Request header/trailer validation must run before calling
//     external.ExternalRoundTrip().

type laneL17CountCloseBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *laneL17CountCloseBody) Close() error {
	b.closes.Add(1)
	return nil
}

type laneL17SpyExternalHTTP2 struct {
	externalCalls atomic.Int32
	roundTrips    atomic.Int32
}

func (s *laneL17SpyExternalHTTP2) HTTP2Config() http.HTTP2Config            { return http.HTTP2Config{} }
func (s *laneL17SpyExternalHTTP2) DisableCompression() bool                 { return false }
func (s *laneL17SpyExternalHTTP2) MaxHeaderListSize() int64                 { return 0 }
func (s *laneL17SpyExternalHTTP2) IdleConnTimeout() time.Duration           { return 0 }
func (s *laneL17SpyExternalHTTP2) ConnFromContext(context.Context) net.Conn { return nil }
func (s *laneL17SpyExternalHTTP2) DialFromContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("unused")
}
func (s *laneL17SpyExternalHTTP2) ExternalRoundTrip() bool {
	s.externalCalls.Add(1)
	return true
}
func (s *laneL17SpyExternalHTTP2) RoundTrip(req *http.Request) (*http.Response, error) {
	s.roundTrips.Add(1)
	return laneLClonePlaylistResponse(req), nil
}
func (s *laneL17SpyExternalHTTP2) Registered(*http.Transport) {}

func TestWave4LaneLReview17DispatchCallerProtocolSingleCloseUnderAsyncClose(t *testing.T) {
	for iter := 0; iter < 64; iter++ {
		origBody := &laneL17CountCloseBody{Reader: strings.NewReader("payload")}
		req, err := http.NewRequest(http.MethodPost, "http://alt.invalid/upload", origBody)
		if err != nil {
			t.Fatal(err)
		}
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("payload")), nil
		}

		var asyncDone sync.WaitGroup
		asyncDone.Add(1)
		handler := laneLCloneRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			buf := make([]byte, 4)
			_, _ = r.Body.Read(buf)
			go func(b io.Closer) {
				defer asyncDone.Done()
				_ = b.Close()
			}(r.Body)
			return nil, http.ErrSkipAltProtocol
		})

		_, nextReq, skipped, err := DispatchCallerProtocol(req, handler)
		asyncDone.Wait()
		if err != nil || !skipped || nextReq == nil {
			t.Fatalf("iter %d: skipped=%v nextReq=%v err=%v", iter, skipped, nextReq, err)
		}
		_ = nextReq.Body.Close()
		if got := origBody.closes.Load(); got != 1 {
			t.Fatalf("iter %d: underlying body Close() called %d times, want 1", iter, got)
		}
	}
}

func TestWave4LaneLReview17WebSocketUpgradeSpaceSeparatedSkipsExternalHTTP2(t *testing.T) {
	spy := &laneL17SpyExternalHTTP2{}
	alt := map[string]http.RoundTripper{
		"https": laneLCloneRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return laneLClonePlaylistResponse(req), nil
		}),
	}

	for _, connVal := range []string{"keep-alive upgrade", "keep-alive\tUpgrade", "keep-alive, upgrade"} {
		req, err := http.NewRequest(http.MethodGet, "https://example.com/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Connection", connVal)
		req.Header.Set("Upgrade", "WebSocket")
		if got := CallerProtocolRoundTripper(alt, spy, req); got != nil {
			t.Fatalf("Connection=%q: CallerProtocolRoundTripper = %T, want nil", connVal, got)
		}
	}
	if got := spy.externalCalls.Load(); got != 0 {
		t.Fatalf("ExternalRoundTrip() called %d times on WebSocket upgrade, want 0", got)
	}
}

func TestWave4LaneLReview17RestrictedGuardValidatesHeadersBeforeExternalHTTP2(t *testing.T) {
	spy := &laneL17SpyExternalHTTP2{}
	tr := &http.Transport{}
	tr.RegisterProtocol("http/2", spy)
	guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
	defer guarded.CloseIdleConnections()

	t.Run("invalid header", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "https://example.com/live.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header["Bad Header"] = []string{"v"}
		if _, err := guarded.Do(req); err == nil {
			t.Fatal("invalid header was not rejected")
		}
		if got := spy.externalCalls.Load(); got != 0 {
			t.Fatalf("ExternalRoundTrip() called %d times before header validation, want 0", got)
		}
	})

	t.Run("invalid trailer", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "https://example.com/live.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Trailer = http.Header{"Bad\r\nTrailer": []string{"v"}}
		if _, err := guarded.Do(req); err == nil {
			t.Fatal("invalid trailer was not rejected")
		}
		if got := spy.externalCalls.Load(); got != 0 {
			t.Fatalf("ExternalRoundTrip() called %d times before trailer validation, want 0", got)
		}
	})
}

// Codex 6.2 Sol High Re-Review #18 (Wave-4 Lane L):
// When a skipping handler does not read the body but schedules a delayed Close
// on altReq.Body, returning altReq (carrying the tracking wrapper) to fallback
// ensures fallback's Close (e.g., on a proxy error) and the handler's delayed
// Close share tracking.Close()'s atomic CAS so underlying Close runs once.
func TestWave4LaneLReview18UnreadSkipDelayedCloseRunsUnderlyingCloseOnce(t *testing.T) {
	proxyErr := errors.New("proxy selection failed")
	origBody := &laneL17CountCloseBody{Reader: strings.NewReader("payload")}
	releaseClose := make(chan struct{})
	asyncDone := make(chan struct{})

	tr := &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) {
			return nil, proxyErr
		},
	}
	tr.RegisterProtocol("http", laneLCloneRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		go func(b io.Closer) {
			defer close(asyncDone)
			<-releaseClose
			_ = b.Close()
		}(r.Body)
		return nil, http.ErrSkipAltProtocol
	}))

	guarded := WithRestrictedDialGuard(&http.Client{Transport: tr})
	defer guarded.CloseIdleConnections()

	req, err := http.NewRequest(http.MethodPost, "http://alt.invalid/upload", origBody)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guarded.Do(req); !errors.Is(err, proxyErr) {
		t.Fatalf("guarded.Do returned %v, want %v", err, proxyErr)
	}
	close(releaseClose)
	<-asyncDone

	if got := origBody.closes.Load(); got != 1 {
		t.Fatalf("underlying body Close() called %d times, want 1", got)
	}
}
