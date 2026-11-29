package source

// Round60: cloning a client for a snapshotted proxy route must keep the
// AFRetrier retry policy installed by NewHTTPClient.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type r60RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r60RoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRound60CloneClientWithProxyPreservesRetryPolicy(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		_, _ = io.WriteString(w, "guide")
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	// The first dial fails like a dropped connection; only the retrying
	// transport can turn that into a successful second attempt.
	var dials atomic.Int32
	base := newBaseHTTPTransport()
	base.Proxy = nil
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			return nil, fmt.Errorf("dial tcp %s: %w", addr, syscall.ECONNRESET)
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, addr)
	}
	client := &http.Client{Transport: &retryingRoundTripper{base: base}, Timeout: 10 * time.Second}

	clone, cleanup := CloneClientWithProxy(client, http.ProxyURL(proxyURL))
	defer cleanup()

	if clone == client {
		t.Fatal("clone reused the original client instead of a shallow copy")
	}
	if _, ok := clone.Transport.(*retryingRoundTripper); !ok {
		t.Fatalf("clone.Transport = %T, want *retryingRoundTripper", clone.Transport)
	}
	cloned := BaseHTTPTransport(clone.Transport)
	if cloned == nil || cloned == base {
		t.Fatalf("clone transport = %p, want a distinct *http.Transport", cloned)
	}
	req, err := http.NewRequest(http.MethodGet, "http://guide.invalid/epg.xml", nil)
	if err != nil {
		t.Fatal(err)
	}
	gotProxy, err := cloned.Proxy(req)
	if err != nil || gotProxy == nil || gotProxy.String() != proxy.URL {
		t.Fatalf("cloned proxy = %v, %v; want %q", gotProxy, err, proxy.URL)
	}

	resp, err := clone.Do(req)
	if err != nil {
		t.Fatalf("retrying request = %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil || string(body) != "guide" {
		t.Fatalf("response = %q, %v; want %q", body, readErr, "guide")
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2 (failed attempt plus retry)", got)
	}
	if got := proxied.Load(); got != 1 {
		t.Fatalf("proxied requests = %d, want 1 after the retry", got)
	}
}

func TestRound60CloneClientWithProxyLeavesForeignTransportsAlone(t *testing.T) {
	if got, cleanup := CloneClientWithProxy(nil, nil); got != nil {
		t.Fatalf("nil client = %v, want nil", got)
	} else {
		cleanup()
	}

	foreign := &http.Client{Transport: r60RoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("ok")),
		}, nil
	})}
	got, cleanup := CloneClientWithProxy(foreign, func(*http.Request) (*url.URL, error) {
		return nil, errors.New("must not be called")
	})
	if got != foreign {
		t.Fatalf("foreign transport client = %p, want the original %p", got, foreign)
	}
	cleanup()

	noTransport := &http.Client{}
	got, cleanup = CloneClientWithProxy(noTransport, func(*http.Request) (*url.URL, error) { return nil, nil })
	if got != noTransport {
		t.Fatalf("transport-less client = %p, want the original %p", got, noTransport)
	}
	cleanup()
}
