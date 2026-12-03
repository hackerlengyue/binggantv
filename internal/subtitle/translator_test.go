package subtitle

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProviderTranslationPOSTRetriesFailedTunnel(t *testing.T) {
	const host = "provider.example.test"
	cert, roots := providerPinnedTestCA(t, host)
	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connects.Add(1)
		if r.Method != http.MethodConnect {
			t.Errorf("proxy method = %s, want CONNECT", r.Method)
			http.Error(w, "expected CONNECT", http.StatusBadRequest)
			return
		}
		if n == 1 {
			if r.Host != "[2001:db8::10]:443" {
				t.Errorf("first tunnel target = %q, want IPv6", r.Host)
			}
			http.Error(w, "IPv6 unavailable", http.StatusBadGateway)
			return
		}
		if n != 2 || r.Host != "203.0.113.10:443" {
			t.Errorf("tunnel #%d target = %q, want IPv4 on the second attempt", n, r.Host)
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = rw.Flush()
		inner := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}})
		req, err := http.ReadRequest(bufio.NewReader(inner))
		if err != nil {
			t.Error(err)
			return
		}
		defer req.Body.Close()
		body, err := io.ReadAll(req.Body)
		if err != nil || string(body) != "text=hello" || req.Method != http.MethodPost ||
			req.Host != host || inner.ConnectionState().ServerName != host {
			t.Errorf("forwarded %s %s body = %q, SNI = %q, error = %v",
				req.Method, req.Host, body, inner.ConnectionState().ServerName, err)
		}
		_, _ = io.WriteString(inner, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	}))
	defer proxy.Close()

	guard := newProviderTranslationTestTransport(t, proxy.URL, "2001:db8::10", "203.0.113.10")
	guard.base.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+"/translate", strings.NewReader("text=hello"))
	if err != nil {
		t.Fatal(err)
	}
	var replays int
	getBody := req.GetBody
	req.GetBody = func() (io.ReadCloser, error) {
		replays++
		return getBody()
	}
	original := &translationTestBody{Reader: strings.NewReader("text=hello")}
	req.Body = original
	resp, err := guard.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || replays != 1 || connects.Load() != 2 || original.closes.Load() != 1 {
		t.Fatalf("status=%d body replays=%d CONNECTs=%d original body closes=%d",
			resp.StatusCode, replays, connects.Load(), original.closes.Load())
	}
}

type translationTestBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *translationTestBody) Close() error {
	b.closes.Add(1)
	return nil
}

func TestProviderTranslationPOSTThroughForwardProxy(t *testing.T) {
	// Read the wire directly because net/http's server uses the absolute-form
	// target for Request.Host, which would hide the original Host header.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.RequestURI != "http://203.0.113.10:8989/translate%2Ftext?q=1" {
			t.Errorf("proxy received %s %s", r.Method, r.RequestURI)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "text=hello" {
			t.Errorf("proxy body = %q (%v)", body, err)
		}
		fmt.Fprint(w, "ok")
	}))
	defer proxy.Close()

	guard := newProviderTranslationTestTransport(t, proxy.URL, "203.0.113.10")
	wire := &translationRecordingConn{}
	base := guard.base.(*http.Transport)
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		wire.Conn = conn
		return wire, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://provider.example.test:8989/translate%2Ftext?q=1", strings.NewReader("text=hello"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := guard.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	if !strings.Contains(wire.sent.String(), "\r\nHost: provider.example.test:8989\r\n") {
		t.Fatalf("proxy received wrong Host header in %q", wire.sent.String())
	}
}

func TestProviderTranslationPOSTDoesNotRetryAfterForwarding(t *testing.T) {
	var received atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer proxy.Close()

	guard := newProviderTranslationTestTransport(t, proxy.URL, "2001:db8::10", "203.0.113.10")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://provider.example.test:8989/translate", strings.NewReader("text=hello"))
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := guard.RoundTrip(req); err == nil {
		resp.Body.Close()
		t.Fatal("expected the forward proxy's closed connection to fail")
	}
	if got := received.Load(); got != 1 {
		t.Fatalf("forwarded POSTs = %d, want 1", got)
	}
}

func TestProviderTranslationPOSTThroughHTTP2HTTPSForwardProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("proxy proto = %s, want HTTP/1.1", r.Proto)
		}
		if r.Method != http.MethodPost || r.RequestURI != "http://203.0.113.10:8989/translate?q=1" {
			t.Errorf("proxy received %s %s", r.Method, r.RequestURI)
		}
		if got := r.Header.Get("Proxy-Authorization"); got == "" {
			t.Errorf("expected Proxy-Authorization header on forward proxy request")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "text=hello" {
			t.Errorf("proxy body = %q (%v)", body, err)
		}
		fmt.Fprint(w, "ok")
	}))
	proxy.EnableHTTP2 = true
	proxy.StartTLS()
	defer proxy.Close()

	parsedProxy, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	parsedProxy.User = url.UserPassword("alice", "secret")
	guard := newProviderTranslationTestTransport(t, parsedProxy.String(), "203.0.113.10")
	base := guard.base.(*http.Transport)
	base.TLSClientConfig = proxy.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	base.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://provider.example.test:8989/translate?q=1", strings.NewReader("text=hello"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := guard.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}
}

type translationRecordingConn struct {
	net.Conn
	mu   sync.Mutex
	sent bytes.Buffer
}

func (c *translationRecordingConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	_, _ = c.sent.Write(p)
	c.mu.Unlock()
	return c.Conn.Write(p)
}

func newProviderTranslationTestTransport(t *testing.T, proxyURL string, addresses ...string) *providerMetadataGuardTransport {
	t.Helper()
	proxy, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	ips := make([]netip.Addr, 0, len(addresses))
	for _, addr := range addresses {
		ips = append(ips, netip.MustParseAddr(addr))
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	guard := &providerMetadataGuardTransport{
		base:  base,
		proxy: func(*http.Request) (*url.URL, error) { return proxy, nil },
		lookupNetIP: func(context.Context, string, string) ([]netip.Addr, error) {
			return ips, nil
		},
	}
	t.Cleanup(guard.CloseIdleConnections)
	return guard
}
