package netx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

const round56Wait = 5 * time.Second

// round56BridgeGoroutines counts goroutines that belong to DynamicProxyBridge handlers,
// their tunnel relays and client watchers. Unlike runtime.NumGoroutine it ignores unrelated
// goroutines, so a leak assertion cannot be confused by test servers or timers.
func round56BridgeGoroutines() int {
	buf := make([]byte, 1<<18)
	n := runtime.Stack(buf, true)
	for n == len(buf) {
		buf = make([]byte, len(buf)*2)
		n = runtime.Stack(buf, true)
	}
	count := 0
	for _, stack := range strings.Split(string(buf[:n]), "\n\n") {
		if strings.Contains(stack, "(*DynamicProxyBridge).handleClient") ||
			strings.Contains(stack, "netx.proxyBridgeRelayTunnel") ||
			strings.Contains(stack, "netx.proxyBridgeWatchClient") {
			count++
		}
	}
	return count
}

func round56WaitNoBridgeGoroutines(t *testing.T, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		n := round56BridgeGoroutines()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d bridge goroutine(s) still running", msg, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// round56ShortTimeouts shortens every bridge timeout and restores it when the test ends.
func round56ShortTimeouts(t *testing.T, d time.Duration) {
	t.Helper()
	oldH, oldD, oldR := proxyBridgeRequestHeaderTimeout, proxyBridgeDialTimeout, proxyBridgeRouteTimeout
	oldU, oldB, oldRB, oldT := proxyBridgeUpstreamTimeout, proxyBridgeRequestBodyIdleTimeout, proxyBridgeResponseBodyIdleTimeout, proxyBridgeTunnelDrainTimeout
	proxyBridgeRequestHeaderTimeout, proxyBridgeDialTimeout, proxyBridgeRouteTimeout = d, d, d
	proxyBridgeUpstreamTimeout, proxyBridgeRequestBodyIdleTimeout, proxyBridgeResponseBodyIdleTimeout, proxyBridgeTunnelDrainTimeout = d, d, d, d
	t.Cleanup(func() {
		proxyBridgeRequestHeaderTimeout, proxyBridgeDialTimeout, proxyBridgeRouteTimeout = oldH, oldD, oldR
		proxyBridgeUpstreamTimeout, proxyBridgeRequestBodyIdleTimeout, proxyBridgeResponseBodyIdleTimeout, proxyBridgeTunnelDrainTimeout = oldU, oldB, oldRB, oldT
	})
}

func round56DirectBridge(t *testing.T) *DynamicProxyBridge {
	t.Helper()
	return round56Bridge(t, func(*http.Request) (*url.URL, error) { return nil, nil })
}

func round56Bridge(t *testing.T, route func(*http.Request) (*url.URL, error)) *DynamicProxyBridge {
	t.Helper()
	b := NewDynamicProxyBridge(route)
	if _, err := b.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func round56DialProxy(t *testing.T, b *DynamicProxyBridge) net.Conn {
	t.Helper()
	u, err := url.Parse("http://" + b.LocalAddr())
	if err != nil {
		t.Fatalf("bridge address %q: %v", b.LocalAddr(), err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		t.Fatalf("dial bridge %s: %v", u.Host, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// round56Send writes request lines followed by the terminating blank line.
func round56Send(t *testing.T, w io.Writer, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if _, err := io.WriteString(w, l+"\r\n"); err != nil {
			t.Fatalf("write %q: %v", l, err)
		}
	}
	if _, err := io.WriteString(w, "\r\n"); err != nil {
		t.Fatalf("write header terminator: %v", err)
	}
}

// round56Upstream starts a loopback listener; handle owns and closes every accepted conn.
// The test cleanup closes whatever is still open, so a handler blocked on a socket the bridge
// failed to release cannot outlive the test.
func round56Upstream(t *testing.T, handle func(conn net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var mu sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range open {
			_ = conn.Close()
		}
	})
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			open = append(open, conn)
			mu.Unlock()
			go handle(conn)
		}
	}()
	return l.Addr().String()
}

// round56Stall is an upstream that reads everything and never answers.
// It reports on released when the bridge closes its socket.
func round56Stall(t *testing.T) (addr string, released chan error) {
	t.Helper()
	released = make(chan error, 8)
	addr = round56Upstream(t, func(conn net.Conn) {
		defer conn.Close()
		buf := make([]byte, 4096)
		var err error
		for err == nil {
			_, err = conn.Read(buf)
		}
		released <- err
	})
	return addr, released
}

func round56Released(t *testing.T, released chan error, what string) {
	t.Helper()
	select {
	case err := <-released:
		if err == nil {
			t.Fatalf("%s ended without an error", what)
		}
	case <-time.After(round56Wait):
		t.Fatalf("the bridge never closed %s", what)
	}
}

// round56ReadHead reads one response head through a 5 second deadline.
func round56ReadHead(t *testing.T, conn net.Conn, br *bufio.Reader, method string) *http.Response {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
	resp, err := http.ReadResponse(br, &http.Request{Method: method})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func round56Body(t *testing.T, resp *http.Response) string {
	t.Helper()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(data)
}

// round56Seen is a request as an origin or upstream proxy received it.
type round56Seen struct {
	Method           string
	URI              string
	Host             string
	Head             http.Header
	TransferEncoding []string
	Raw              string // raw head bytes, ending at the blank line
	Body             string
	Close            bool // the request asked its recipient to close afterwards
}

// round56RecordRequest reads one request from conn into a round56Seen, or returns nil.
func round56RecordRequest(br *bufio.Reader) *round56Seen {
	req, err := http.ReadRequest(br)
	if err != nil {
		return nil
	}
	body, _ := io.ReadAll(req.Body)
	raw := new(strings.Builder)
	fmt.Fprintf(raw, "%s %s %s\r\n", req.Method, req.RequestURI, req.Proto)
	_ = req.Header.Write(raw)
	raw.WriteString("\r\n")
	return &round56Seen{
		Method:           req.Method,
		URI:              req.RequestURI,
		Host:             req.Host,
		Head:             req.Header.Clone(),
		TransferEncoding: slices.Clone(req.TransferEncoding),
		Raw:              raw.String(),
		Body:             string(body),
		Close:            req.Close,
	}
}

// round56HTTPOrigin starts a loopback server that records one request per connection.
// reply returns the raw response to write; nil closes the connection without answering.
func round56HTTPOrigin(t *testing.T, reply func(*round56Seen) []byte) (addr string, seen chan *round56Seen) {
	t.Helper()
	seen = make(chan *round56Seen, 16)
	addr = round56Upstream(t, func(conn net.Conn) {
		defer conn.Close()
		got := round56RecordRequest(bufio.NewReader(conn))
		if got == nil {
			return
		}
		seen <- got
		if out := reply(got); out != nil {
			_, _ = conn.Write(out)
		}
	})
	return addr, seen
}

// The RFC 7617 example credentials stand in for upstream proxy credentials.
const round56ProxyUser, round56ProxyPass = "Aladdin", "open sesame"

func round56ProxyAuth() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(round56ProxyUser+":"+round56ProxyPass))
}

// round56ClientAuth is the local client's own proxy credential. It belongs to the hop
// between the client and the bridge and must never travel further.
func round56ClientAuth() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("local-client:local-secret"))
}

const round56WrongPass = "not-the-password"

// round56FakeProxy is an upstream HTTP proxy that demands the test credentials. It answers
// plain requests itself and, when acceptConnect is set, accepts CONNECT and echoes back
// whatever the bridge sends through the tunnel.
func round56FakeProxy(t *testing.T, acceptConnect bool) (addr string, seen chan *round56Seen) {
	t.Helper()
	seen = make(chan *round56Seen, 16)
	addr = round56Upstream(t, func(conn net.Conn) {
		defer conn.Close()
		br := bufio.NewReader(conn)
		got := round56RecordRequest(br)
		if got == nil {
			return
		}
		seen <- got
		switch {
		case got.Head.Get("Proxy-Authorization") != round56ProxyAuth():
			_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Authentication Required\r\n"+
				"Proxy-Authenticate: Basic realm=\"upstream\"\r\nContent-Length: 13\r\n\r\nauth required")
		case got.Method != http.MethodConnect:
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nvia upstream")
		case !acceptConnect:
			_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
		default:
			_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
			_, _ = io.Copy(conn, br)
		}
	})
	return addr, seen
}

func round56Next(t *testing.T, seen chan *round56Seen) *round56Seen {
	t.Helper()
	select {
	case got := <-seen:
		return got
	case <-time.After(round56Wait):
		t.Fatal("origin never received a request")
		return nil
	}
}

func round56NoCredential(t *testing.T, where, text, secret string) {
	t.Helper()
	if strings.Contains(text, secret) {
		t.Fatalf("%s leaks the proxy credential %q:\n%s", where, secret, text)
	}
}

// ---------------------------------------------------------------------------
// proxy_bridge.go: plain HTTP forwarding, targets, bad requests, upstream stalls
// ---------------------------------------------------------------------------

func TestRound56ProxyBridgePlainHTTPForwarding(t *testing.T) {
	payload := "#EXTM3U\n#EXTINF:10,first\nhttp://example.test/1.ts\n"
	origin, seen := round56HTTPOrigin(t, func(*round56Seen) []byte {
		return []byte("HTTP/1.1 200 OK\r\nContent-Type: application/vnd.apple.mpegurl\r\nContent-Length: " +
			fmt.Sprint(len(payload)) + "\r\nX-End-To-End: kept\r\n\r\n" + payload)
	})
	b := round56DirectBridge(t)
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	round56Send(t, conn, "GET http://"+origin+"/live/channels.m3u8?token=1 HTTP/1.1",
		"Host: "+origin, "User-Agent: round56-player", "Accept: */*")

	resp := round56ReadHead(t, conn, br, http.MethodGet)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %q, want 200", resp.Status)
	}
	if got := round56Body(t, resp); got != payload {
		t.Fatalf("body = %q, want %q", got, payload)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/vnd.apple.mpegurl" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := resp.Header.Get("X-End-To-End"); got != "kept" {
		t.Errorf("X-End-To-End = %q, want it forwarded untouched", got)
	}
	if !resp.Close {
		t.Error("the bridge serves one request per connection, so the response must carry Connection: close")
	}

	got := round56Next(t, seen)
	if got.Method != http.MethodGet || got.URI != "/live/channels.m3u8?token=1" {
		t.Errorf("upstream request line = %s %s, want origin-form GET /live/channels.m3u8?token=1", got.Method, got.URI)
	}
	if got.Host != origin {
		t.Errorf("Host = %q, want %q", got.Host, origin)
	}
	if got.Head.Get("User-Agent") != "round56-player" || got.Head.Get("Accept") != "*/*" {
		t.Errorf("end-to-end headers lost: User-Agent=%q Accept=%q", got.Head.Get("User-Agent"), got.Head.Get("Accept"))
	}
	if !got.Close {
		t.Errorf("the upstream request must ask the origin to close:\n%s", got.Raw)
	}

	_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("read after the response = %v, want EOF", err)
	}
	round56WaitNoBridgeGoroutines(t, "after a plain request")
}

func TestRound56ProxyBridgeIPv6LiteralTarget(t *testing.T) {
	t.Run("proxyTCPAddr", func(t *testing.T) {
		cases := []struct{ raw, want string }{
			{"https://[::1]:8080/x", "[::1]:8080"},
			{"https://[2001:db8::1]", "[2001:db8::1]:443"},
			{"http://[::1]", "[::1]:80"},
			{"http://127.0.0.1:8080/", "127.0.0.1:8080"},
			{"http://example.com", "example.com:80"},
			{"https://EXAMPLE.com:8443/", "example.com:8443"},
			{"socks5://[::1]", "[::1]:1080"},
			{"socks5h://proxy.test:1080", "proxy.test:1080"},
			{"socks5://[fe80::1%25lo0]:1080", "[fe80::1%lo0]:1080"},
		}
		for _, c := range cases {
			u, err := url.Parse(c.raw)
			if err != nil {
				t.Fatalf("parse %s: %v", c.raw, err)
			}
			if got := proxyTCPAddr(u); got != c.want {
				t.Errorf("proxyTCPAddr(%s) = %q, want %q", c.raw, got, c.want)
			}
		}
	})

	t.Run("route probe sees a routable host:port", func(t *testing.T) {
		type probe struct{ method, url, host string }
		probes := make(chan probe, 8)
		b := round56Bridge(t, func(r *http.Request) (*url.URL, error) {
			probes <- probe{r.Method, r.URL.String(), r.Host}
			return nil, errors.New("stop before dialing")
		})
		cases := []struct {
			lines             []string
			method, url, host string
		}{
			{[]string{"CONNECT [::1]:8080 HTTP/1.1", "Host: [::1]:8080"}, http.MethodConnect, "https://[::1]:8080", "[::1]:8080"},
			{[]string{"CONNECT [2001:db8::1] HTTP/1.1", "Host: [2001:db8::1]"}, http.MethodConnect, "https://[2001:db8::1]:443", "[2001:db8::1]:443"},
			{[]string{"CONNECT example.com HTTP/1.1", "Host: example.com"}, http.MethodConnect, "https://example.com:443", "example.com:443"},
			{[]string{"GET http://[::1]:8080/a?b=1 HTTP/1.1", "Host: [::1]:8080"}, http.MethodGet, "http://[::1]:8080/a?b=1", "[::1]:8080"},
			{[]string{"GET http://[2001:db8::1]/a HTTP/1.1", "Host: [2001:db8::1]"}, http.MethodGet, "http://[2001:db8::1]:80/a", "[2001:db8::1]:80"},
			{[]string{"GET http://example.com/a HTTP/1.1", "Host: example.com"}, http.MethodGet, "http://example.com:80/a", "example.com:80"},
		}
		for _, c := range cases {
			conn := round56DialProxy(t, b)
			br := bufio.NewReader(conn)
			round56Send(t, conn, c.lines...)
			if resp := round56ReadHead(t, conn, br, c.method); resp.Status != "502 Bad Gateway" {
				t.Errorf("%v: status = %q, want 502 from the failing route", c.lines[0], resp.Status)
			}
			select {
			case got := <-probes:
				if got.method != c.method || got.url != c.url || got.host != c.host {
					t.Errorf("%v: probe = %+v, want method=%s url=%s host=%s", c.lines[0], got, c.method, c.url, c.host)
				}
			default:
				t.Errorf("%v: route function was not called", c.lines[0])
			}
			_ = conn.Close()
		}
		round56WaitNoBridgeGoroutines(t, "after rejected probes")
	})

	t.Run("tunnel to [::1]", func(t *testing.T) {
		l, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Skipf("no IPv6 loopback on this machine: %v", err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					_, _ = io.Copy(conn, conn)
				}(conn)
			}
		}()
		b := round56DirectBridge(t)
		conn := round56DialProxy(t, b)
		br := bufio.NewReader(conn)
		round56Send(t, conn, "CONNECT "+l.Addr().String()+" HTTP/1.1", "Host: "+l.Addr().String())
		if resp := round56ReadHead(t, conn, br, http.MethodConnect); resp.Status != "200 Connection Established" {
			t.Fatalf("status = %q, want 200 Connection Established", resp.Status)
		}
		_ = conn.SetDeadline(time.Now().Add(round56Wait))
		for i := 0; i < 3; i++ {
			if _, err := io.WriteString(conn, "ping\n"); err != nil {
				t.Fatalf("write: %v", err)
			}
			line, err := br.ReadString('\n')
			if err != nil || line != "ping\n" {
				t.Fatalf("echo %d = %q, %v", i, line, err)
			}
		}
		_ = conn.Close()
		round56WaitNoBridgeGoroutines(t, "after the IPv6 tunnel closed")
	})
}

func TestRound56ProxyBridgeRejectsUnroutableRequestsWith400(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
	}{
		{"origin-form carries no target", []string{"GET /path HTTP/1.1", "Host: example.com"}},
		{"https outside CONNECT", []string{"GET https://example.com/ HTTP/1.1", "Host: example.com"}},
		{"other scheme", []string{"GET ftp://example.com/ HTTP/1.1", "Host: example.com"}},
		{"asterisk target", []string{"OPTIONS * HTTP/1.1", "Host: example.com"}},
		{"CONNECT authority with an unclosed bracket", []string{"CONNECT [::1:8080 HTTP/1.1", "Host: x"}},
		{"CONNECT without an authority", []string{"CONNECT HTTP/1.1", "Host: x"}},
		{"not an HTTP request", []string{"not-http at all"}},
		{"unknown HTTP version", []string{"GET http://example.com/ HTTP/9.9", "Host: example.com"}},
		{"CONNECT with path", []string{"CONNECT example.com:443/path HTTP/1.1", "Host: example.com:443"}},
		{"invalid port overflow", []string{"GET http://example.com:99999/ HTTP/1.1", "Host: example.com:99999"}},
		{"invalid port zero", []string{"CONNECT example.com:0 HTTP/1.1", "Host: example.com:0"}},
		{"empty port", []string{"GET http://example.com:/ HTTP/1.1", "Host: example.com:"}},
	}
	var routed atomic.Int32
	b := round56Bridge(t, func(*http.Request) (*url.URL, error) {
		routed.Add(1)
		return nil, errors.New("should not route invalid request")
	})
	for _, c := range cases {
		conn := round56DialProxy(t, b)
		br := bufio.NewReader(conn)
		round56Send(t, conn, c.lines...)
		_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
		head := new(bytes.Buffer)
		status := readRound56StatusInto(t, br, head)
		if status != "HTTP/1.1 400 Bad Request" {
			t.Errorf("%s: status line = %q, want HTTP/1.1 400 Bad Request", c.name, status)
		}
		if !strings.Contains(head.String(), "Connection: close\r\n") || !strings.Contains(head.String(), "Content-Length: 0\r\n") {
			t.Errorf("%s: head = %q, want Connection: close and Content-Length: 0", c.name, head.String())
		}
		if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
			t.Errorf("%s: connection stays open after the rejection: %v", c.name, err)
		}
		_ = conn.Close()
	}
	if n := routed.Load(); n != 0 {
		t.Errorf("route function called %d times for requests that have no target", n)
	}
	round56WaitNoBridgeGoroutines(t, "after rejected requests")
}

func TestRound56ProxyBridgeIncompleteRequestHeadersTimeOutWith408(t *testing.T) {
	round56ShortTimeouts(t, 300*time.Millisecond)
	b := round56DirectBridge(t)
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	// Headers that never end: the read deadline must cut the client off with an answer.
	if _, err := io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("no status line within %s: %v", round56Wait, err)
	}
	if line != "HTTP/1.1 408 Request Timeout\r\n" {
		t.Fatalf("status line = %q, want 408 Request Timeout", line)
	}
	round56WaitNoBridgeGoroutines(t, "after a client that never finished its headers")
}

func TestRound56ProxyBridgeSilentClientLeavesNothingBehind(t *testing.T) {
	b := round56DirectBridge(t)
	for i := 0; i < 20; i++ {
		conn := round56DialProxy(t, b)
		if i%2 == 0 {
			_, _ = io.WriteString(conn, "GET http://example.com/ HT") // abandoned mid-line
		}
		_ = conn.Close()
	}
	round56WaitNoBridgeGoroutines(t, "after clients that left without a request")
}

func TestRound56ProxyBridgeUpstreamStallBeforeHeadersAnswers504(t *testing.T) {
	round56ShortTimeouts(t, 300*time.Millisecond)
	origin, released := round56Stall(t)
	b := round56DirectBridge(t)
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	round56Send(t, conn, "GET http://"+origin+"/stream HTTP/1.1", "Host: "+origin)

	// The route timeout alone used to be the only guard, and nothing closed the upstream
	// socket when it expired: the client hung and the handler stayed for good.
	resp := round56ReadHead(t, conn, br, http.MethodGet)
	if resp.Status != "504 Gateway Timeout" {
		t.Fatalf("status = %q, want 504 Gateway Timeout", resp.Status)
	}
	if got := round56Body(t, resp); got != "" {
		t.Errorf("504 body = %q, want empty", got)
	}
	round56Released(t, released, "the stalled upstream socket")
	round56WaitNoBridgeGoroutines(t, "after an upstream that never sent headers")
}

func TestRound56ProxyBridgeUpstreamStallingCONNECTThroughProxyAnswers504(t *testing.T) {
	round56ShortTimeouts(t, 300*time.Millisecond)
	proxyAddr, released := round56Stall(t)
	b := round56Bridge(t, func(*http.Request) (*url.URL, error) {
		u, _ := url.Parse("http://" + proxyAddr)
		return u, nil
	})
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	round56Send(t, conn, "CONNECT example.test:443 HTTP/1.1", "Host: example.test:443")

	resp := round56ReadHead(t, conn, br, http.MethodConnect)
	// The bridge used to close the socket without a status line, leaving CONNECT clients waiting.
	if resp.Status != "504 Gateway Timeout" {
		t.Fatalf("status = %q, want 504 Gateway Timeout", resp.Status)
	}
	round56Released(t, released, "the stalled upstream proxy socket")
	round56WaitNoBridgeGoroutines(t, "after an upstream proxy that never answered CONNECT")
}

// ---------------------------------------------------------------------------
// proxy_bridge.go: client disconnects, request bodies, Expect, hop-by-hop headers
// ---------------------------------------------------------------------------

func TestRound56ProxyBridgeClientDisconnectWhileWaitingForHeadersReleasesUpstream(t *testing.T) {
	// 1. Half-closed client (CloseWrite) keeps the response path alive for delayed responses.
	delayedOrigin := round56Upstream(t, func(conn net.Conn) {
		defer conn.Close()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		time.Sleep(120 * time.Millisecond)
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\ndone")
	})
	b := round56DirectBridge(t)
	halfConn := round56DialProxy(t, b)
	br := bufio.NewReader(halfConn)
	round56Send(t, halfConn, "GET http://"+delayedOrigin+"/half HTTP/1.1", "Host: "+delayedOrigin)
	if tcp, ok := halfConn.(*net.TCPConn); ok {
		if err := tcp.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
	}
	resp := round56ReadHead(t, halfConn, br, http.MethodGet)
	if resp.StatusCode != 200 || round56Body(t, resp) != "done" {
		t.Fatalf("half-closed response = %s", resp.Status)
	}
	_ = halfConn.Close()
	round56WaitNoBridgeGoroutines(t, "after half-closed request completed")

	// 2. Abrupt disconnect (TCP RST) releases a stalled upstream immediately even with default timeouts.
	origin, released := round56Stall(t)
	for i := 0; i < 3; i++ {
		conn := round56DialProxy(t, b)
		round56Send(t, conn, "GET http://"+origin+"/slow HTTP/1.1", "Host: "+origin)
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
		_ = conn.Close()
		round56Released(t, released, "the upstream socket of a client that reset")
		round56WaitNoBridgeGoroutines(t, "after a client reset while the upstream stayed silent")
	}
}

func TestRound56ProxyBridgeClientDisconnectDuringBodyStreamReleasesUpstream(t *testing.T) {
	round56ShortTimeouts(t, 300*time.Millisecond)
	released := make(chan error, 8)
	origin := round56Upstream(t, func(conn net.Conn) {
		defer conn.Close()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: video/mp2t\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nfirst\r\n")
		buf := make([]byte, 4096)
		var err error
		for err == nil {
			_, err = conn.Read(buf)
		}
		released <- err
	})
	b := round56DirectBridge(t)
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	round56Send(t, conn, "GET http://"+origin+"/live.ts HTTP/1.1", "Host: "+origin)
	resp := round56ReadHead(t, conn, br, http.MethodGet)
	got := make([]byte, 5)
	_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
	if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != "first" {
		t.Fatalf("first chunk = %q, %v", got, err)
	}
	_ = conn.Close()
	// A stream that stalls mid-body is bounded by the response-body idle timeout and never leaks.
	round56Released(t, released, "the stalled upstream socket of a client that left")
	round56WaitNoBridgeGoroutines(t, "after a client left during a stalled body")
}

func TestRound56ProxyBridgeClientStallingRequestBodyIsCutOff(t *testing.T) {
	round56ShortTimeouts(t, 300*time.Millisecond)
	origin, seen := round56HTTPOrigin(t, func(*round56Seen) []byte {
		return []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	})
	b := round56DirectBridge(t)
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	// A body that promises 100 bytes and delivers 3, then goes quiet.
	_, _ = io.WriteString(conn, "POST http://"+origin+"/upload HTTP/1.1\r\nHost: "+origin+
		"\r\nContent-Length: 100\r\n\r\nabc")

	resp := round56ReadHead(t, conn, br, http.MethodPost)
	if resp.Status != "502 Bad Gateway" {
		t.Fatalf("status = %q, want 502 after the idle body timeout", resp.Status)
	}
	// The upstream must be released instead of waiting for the remaining 97 bytes.
	select {
	case got := <-seen:
		if len(got.Body) > 3 || !strings.HasPrefix("abc", got.Body) {
			t.Errorf("upstream received unexpected body %q", got.Body)
		}
	case <-time.After(round56Wait):
		t.Fatal("the bridge never closed the upstream of a stalled request body")
	}
	round56WaitNoBridgeGoroutines(t, "after a client stalled in the middle of its body")
}

func TestRound56ProxyBridgeSlowRequestBodyIsNotCutOff(t *testing.T) {
	round56ShortTimeouts(t, 800*time.Millisecond)
	origin, seen := round56HTTPOrigin(t, func(*round56Seen) []byte {
		return []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	})
	b := round56DirectBridge(t)
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	_, _ = io.WriteString(conn, "POST http://"+origin+"/upload HTTP/1.1\r\nHost: "+origin+
		"\r\nContent-Length: 8\r\n\r\n")
	// Eight bytes spaced further apart than any scheduler jitter, but closer than the idle
	// timeout: the upload takes longer than the timeout in total and must still complete.
	for i := 0; i < 8; i++ {
		time.Sleep(150 * time.Millisecond)
		if _, err := conn.Write([]byte{byte('a' + i)}); err != nil {
			t.Fatalf("write byte %d: %v", i, err)
		}
	}
	resp := round56ReadHead(t, conn, br, http.MethodPost)
	if resp.Status != "200 OK" || round56Body(t, resp) != "ok" {
		t.Fatalf("response = %s %q, want 200 ok", resp.Status, round56Body(t, resp))
	}
	if got := round56Next(t, seen).Body; got != "abcdefgh" {
		t.Errorf("upstream body = %q, want abcdefgh", got)
	}
	round56WaitNoBridgeGoroutines(t, "after a slow request body")
}

func TestRound56ProxyBridgeChunkedRequestBodyIsForwarded(t *testing.T) {
	origin, seen := round56HTTPOrigin(t, func(*round56Seen) []byte {
		return []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	})
	b := round56DirectBridge(t)
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	_, _ = io.WriteString(conn, "POST http://"+origin+"/upload HTTP/1.1\r\nHost: "+origin+
		"\r\nTransfer-Encoding: chunked\r\nContent-Type: application/octet-stream\r\n\r\n"+
		"3\r\nabc\r\n4\r\ndefg\r\n0\r\n\r\n")
	resp := round56ReadHead(t, conn, br, http.MethodPost)
	if resp.Status != "200 OK" {
		t.Fatalf("status = %q, want 200", resp.Status)
	}
	got := round56Next(t, seen)
	if got.Body != "abcdefg" || !slices.Equal(got.TransferEncoding, []string{"chunked"}) {
		t.Errorf("upstream got body %q, TransferEncoding %v; want abcdefg, [chunked]", got.Body, got.TransferEncoding)
	}
	round56WaitNoBridgeGoroutines(t, "after a chunked request body")
}

func TestRound56ProxyBridgeExpect100ContinueIsAnsweredByTheBridge(t *testing.T) {
	for _, suppress := range []bool{false, true} {
		name := "forward interim responses"
		if suppress {
			name = "suppress interim responses"
		}
		t.Run(name, func(t *testing.T) {
			origin, seen := round56HTTPOrigin(t, func(*round56Seen) []byte {
				return []byte("HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\ncreated")
			})
			b := round56DirectBridge(t)
			b.SuppressInterimResponses = suppress
			conn := round56DialProxy(t, b)
			br := bufio.NewReader(conn)
			_, _ = io.WriteString(conn, "POST http://"+origin+"/put HTTP/1.1\r\nHost: "+origin+
				"\r\nContent-Length: 5\r\nExpect: 100-Continue\r\n\r\n")

			// A strict client sends its body only after the interim response. The bridge
			// cannot relay the origin's own 100 Continue while it is still writing the body,
			// so it has to answer the expectation itself.
			_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
			if line, err := br.ReadString('\n'); err != nil || line != "HTTP/1.1 100 Continue\r\n" {
				t.Fatalf("first line = %q, %v; want 100 Continue", line, err)
			}
			if line, err := br.ReadString('\n'); err != nil || line != "\r\n" {
				t.Fatalf("after 100 Continue = %q, %v; want the blank line", line, err)
			}
			if _, err := io.WriteString(conn, "hello"); err != nil {
				t.Fatalf("send body: %v", err)
			}
			resp := round56ReadHead(t, conn, br, http.MethodPost)
			if resp.Status != "200 OK" || round56Body(t, resp) != "created" {
				t.Fatalf("response = %s %q, want 200 created", resp.Status, round56Body(t, resp))
			}
			got := round56Next(t, seen)
			if got.Body != "hello" {
				t.Errorf("upstream body = %q, want hello", got.Body)
			}
			if got.Head.Get("Expect") != "" {
				t.Errorf("the origin still received Expect: %s", got.Raw)
			}
			round56WaitNoBridgeGoroutines(t, "after an Expect request")
		})
	}
}

func TestRound56ProxyBridgeExpectOnBodylessRequestSendsNo100(t *testing.T) {
	origin, seen := round56HTTPOrigin(t, func(*round56Seen) []byte {
		return []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	})
	b := round56DirectBridge(t)
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	round56Send(t, conn, "GET http://"+origin+"/x HTTP/1.1", "Host: "+origin, "Expect: 100-continue")
	if resp := round56ReadHead(t, conn, br, http.MethodGet); resp.Status != "200 OK" || round56Body(t, resp) != "ok" {
		t.Fatalf("response = %s %q, want the final 200 with no interim response first", resp.Status, round56Body(t, resp))
	}
	if got := round56Next(t, seen); got.Head.Get("Expect") != "" {
		t.Errorf("the origin still received Expect: %s", got.Raw)
	}
}

func TestRound56ProxyBridgeStripsHopByHopHeadersBothWays(t *testing.T) {
	origin, seen := round56HTTPOrigin(t, func(*round56Seen) []byte {
		return []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n" +
			"Connection: keep-alive, X-Internal-Hop\r\nKeep-Alive: timeout=5\r\nProxy-Connection: keep-alive\r\n" +
			"TE: trailers\r\nUpgrade: h2c\r\nProxy-Authenticate: Basic realm=\"upstream\"\r\n" +
			"X-Internal-Hop: secret\r\nX-End-To-End: kept\r\n\r\nok")
	})
	b := round56DirectBridge(t)
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	round56Send(t, conn, "GET http://"+origin+"/x HTTP/1.1", "Host: "+origin,
		"Connection: keep-alive, X-Client-Hop", "Keep-Alive: timeout=9", "Proxy-Connection: keep-alive",
		"TE: trailers", "Upgrade: websocket", "Proxy-Authorization: Basic Y2xpZW50OnNlY3JldA==",
		"Proxy-Custom: x", "X-Client-Hop: 1", "X-Keep: yes")

	resp := round56ReadHead(t, conn, br, http.MethodGet)
	if resp.Status != "200 OK" || round56Body(t, resp) != "ok" {
		t.Fatalf("response = %s %q", resp.Status, round56Body(t, resp))
	}
	for _, name := range []string{"X-Internal-Hop", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Upgrade", "Proxy-Authenticate"} {
		if got := resp.Header.Values(name); len(got) != 0 {
			t.Errorf("client received hop-by-hop response header %s: %q", name, got)
		}
	}
	if !resp.Close {
		t.Error("client did not receive Connection: close")
	}
	for _, name := range []string{"Content-Type", "X-End-To-End"} {
		if resp.Header.Get(name) == "" {
			t.Errorf("end-to-end response header %s was dropped", name)
		}
	}

	got := round56Next(t, seen)
	for _, name := range []string{"X-Client-Hop", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Proxy-Authorization", "Proxy-Custom"} {
		if got.Head.Values(name) != nil {
			t.Errorf("origin received hop-by-hop request header %s:\n%s", name, got.Raw)
		}
	}
	if !got.Close {
		t.Error("origin request does not carry Connection: close")
	}
	if got.Host != origin {
		t.Errorf("end-to-end Host = %q, want %q", got.Host, origin)
	}
	if got.Head.Get("X-Keep") == "" {
		t.Errorf("end-to-end request header X-Keep was dropped:\n%s", got.Raw)
	}
	round56WaitNoBridgeGoroutines(t, "after a request with hop-by-hop headers")
}

func TestRound56ProxyBridgeRemoveHopByHopUnit(t *testing.T) {
	h := http.Header{}
	h["connection"] = []string{"X-A , , close", "x-b"}
	h["X-A"] = []string{"1"}
	h["x-b"] = []string{"2"}
	h["Keep-Alive"] = []string{"timeout=5"}
	h["Proxy-Connection"] = []string{"keep-alive"}
	h["Te"] = []string{"trailers"}
	h["Trailer"] = []string{"X-Checksum"}
	h["Transfer-Encoding"] = []string{"chunked"}
	h["Upgrade"] = []string{"websocket"}
	h["X-Keep"] = []string{"yes"}
	h["X-Extra"] = []string{"e"}

	proxyBridgeRemoveHopByHop(h)
	for _, name := range []string{"Connection", "X-A", "X-B", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		if _, ok := h[http.CanonicalHeaderKey(name)]; ok {
			t.Errorf("%s survived: %v", name, h)
		}
	}
	if h.Get("X-Keep") != "yes" || h.Get("X-Extra") != "e" {
		t.Errorf("end-to-end headers lost: %v", h)
	}

	h = http.Header{"Keep-Alive": {"1"}, "Proxy-Authenticate": {"Basic"}, "X-Keep": {"yes"}}
	proxyBridgeRemoveHopByHop(h, "Proxy-Authenticate")
	if h.Get("Keep-Alive") != "" || h.Get("Proxy-Authenticate") != "" || h.Get("X-Keep") != "yes" {
		t.Errorf("extra hop-by-hop name not removed: %v", h)
	}
	proxyBridgeRemoveHopByHop(nil)
}

func TestRound56ProxyBridgeHelperUnits(t *testing.T) {
	h := http.Header{"Expect": {"other, 100-Continue ,x", "y"}}
	if !proxyBridgeHasToken(h, "Expect", "100-continue") {
		t.Error("token with mixed case and surrounding spaces not found")
	}
	for _, value := range []string{"100-continue-x", "x100-continue", "", "101-continue"} {
		if proxyBridgeHasToken(http.Header{"Expect": {value}}, "Expect", "100-continue") {
			t.Errorf("value %q wrongly matches 100-continue", value)
		}
	}
	if proxyBridgeHasToken(http.Header{}, "Expect", "100-continue") {
		t.Error("missing header matches")
	}

	if !proxyBridgeIsTimeout(context.DeadlineExceeded) || !proxyBridgeIsTimeout(fmt.Errorf("wrapped: %w", context.DeadlineExceeded)) {
		t.Error("deadline errors are timeouts")
	}
	if proxyBridgeIsTimeout(nil) || proxyBridgeIsTimeout(io.EOF) || proxyBridgeIsTimeout(errors.New("x")) {
		t.Error("non-timeout errors reported as timeouts")
	}

	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	responses := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(server)
		responses <- string(data)
	}()
	proxyBridgeWriteStatus(client, "504 Gateway Timeout")
	writeProxyBadGateway(client)
	_ = client.Close()
	select {
	case got := <-responses:
		want := "HTTP/1.1 504 Gateway Timeout\r\nConnection: close\r\nContent-Length: 0\r\n\r\n" +
			"HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"
		if got != want {
			t.Errorf("status responses = %q, want %q", got, want)
		}
	case <-time.After(round56Wait):
		t.Fatal("status responses not written")
	}
}

// ---------------------------------------------------------------------------
// proxy_bridge.go: upstream proxies (HTTP, HTTPS), credentials
// ---------------------------------------------------------------------------

func round56RouteTo(t *testing.T, raw string) func(*http.Request) (*url.URL, error) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse proxy %q: %v", raw, err)
	}
	return func(*http.Request) (*url.URL, error) { return u, nil }
}

func TestRound56ProxyBridgePlainHTTPThroughUpstreamProxy(t *testing.T) {
	proxyAddr, seen := round56FakeProxy(t, false)
	origin := "origin.example.test:8080"
	proxyURL := &url.URL{Scheme: "http", User: url.UserPassword(round56ProxyUser, round56ProxyPass), Host: proxyAddr}
	b := round56Bridge(t, func(*http.Request) (*url.URL, error) { return proxyURL, nil })
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	// The local client sends its own proxy credentials and headers. They belong to the
	// bridge's hop and must never reach the upstream proxy.
	round56Send(t, conn, "GET http://"+origin+"/list?x=1 HTTP/1.1", "Host: "+origin,
		"Proxy-Authorization: "+round56ClientAuth(), "Proxy-Connection: keep-alive", "Proxy-Leak: yes")

	resp := round56ReadHead(t, conn, br, http.MethodGet)
	if resp.Status != "200 OK" || round56Body(t, resp) != "via upstream" {
		t.Fatalf("response = %s %q, want the upstream proxy's 200", resp.Status, round56Body(t, resp))
	}

	got := round56Next(t, seen)
	if got.URI != "http://"+origin+"/list?x=1" {
		t.Errorf("upstream proxy saw request line %s %s, want the absolute-form target", got.Method, got.URI)
	}
	if got.Host != origin {
		t.Errorf("Host = %q, want %q", got.Host, origin)
	}
	if auth := got.Head.Get("Proxy-Authorization"); auth != round56ProxyAuth() {
		t.Errorf("Proxy-Authorization = %q, want the configured upstream credentials", auth)
	}
	for _, name := range []string{"Proxy-Connection", "Proxy-Leak"} {
		if got.Head.Values(name) != nil {
			t.Errorf("client header %s leaked to the upstream proxy:\n%s", name, got.Raw)
		}
	}
	if strings.Count(got.Raw, "Proxy-Authorization") != 1 {
		t.Errorf("want exactly one Proxy-Authorization on the upstream request:\n%s", got.Raw)
	}
	round56WaitNoBridgeGoroutines(t, "after a request through an upstream proxy")
}

func TestRound56ProxyBridgeUpstreamProxyRejectionBecomesCredentialFree502(t *testing.T) {
	proxyAddr, _ := round56FakeProxy(t, false)
	// Wrong password: the upstream proxy answers 407 with its own challenge and body.
	b := round56Bridge(t, round56RouteTo(t, "http://"+round56ProxyUser+":"+round56WrongPass+"@"+proxyAddr))
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	round56Send(t, conn, "GET http://origin.example.test:8080/x HTTP/1.1", "Host: origin.example.test:8080")

	raw := new(bytes.Buffer)
	_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
	status := readRound56StatusInto(t, br, raw)
	if status != "HTTP/1.1 502 Bad Gateway" {
		t.Fatalf("status = %q, want HTTP/1.1 502 Bad Gateway", status)
	}
	round56NoCredential(t, "502 response", raw.String(), round56ProxyUser)
	round56NoCredential(t, "502 response", raw.String(), round56WrongPass)
	for _, text := range []string{"Proxy-Authenticate", "auth required", "407"} {
		if strings.Contains(raw.String(), text) {
			t.Errorf("502 response carries upstream material %q: %q", text, raw.String())
		}
	}
	round56WaitNoBridgeGoroutines(t, "after an upstream proxy rejection")
}

// readRound56StatusInto returns the status line and copies the whole head into head.
func readRound56StatusInto(t *testing.T, br *bufio.Reader, head *bytes.Buffer) string {
	t.Helper()
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	head.WriteString(status)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read head after %q: %v", status, err)
		}
		head.WriteString(line)
		if line == "\r\n" {
			return strings.TrimRight(status, "\r\n")
		}
	}
}


// ---------------------------------------------------------------------------
// proxy_bridge.go: header caps, concurrency, idempotent Close, nil routeFunc
// ---------------------------------------------------------------------------

func TestRound56ProxyBridgeHeaderLimitAndLargeBody(t *testing.T) {
	oldLimit := proxyBridgeMaxHeaderBytes
	proxyBridgeMaxHeaderBytes = 256
	t.Cleanup(func() { proxyBridgeMaxHeaderBytes = oldLimit })

	origin, seen := round56HTTPOrigin(t, func(got *round56Seen) []byte {
		return []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(got.Body), got.Body))
	})
	b := round56DirectBridge(t)

	// Oversized request headers are rejected with 431 without dialing upstream.
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	round56Send(t, conn, "GET http://"+origin+"/x HTTP/1.1", "Host: "+origin,
		"X-Huge: "+strings.Repeat("a", 400))
	_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
	head := new(bytes.Buffer)
	if status := readRound56StatusInto(t, br, head); status != "HTTP/1.1 431 Request Header Fields Too Large" {
		t.Fatalf("oversized header status = %q, want 431", status)
	}
	_ = conn.Close()

	// Normal headers followed by a body larger than proxyBridgeMaxHeaderBytes still succeed.
	payload := strings.Repeat("Z", 1024)
	conn2 := round56DialProxy(t, b)
	br2 := bufio.NewReader(conn2)
	_, _ = io.WriteString(conn2, fmt.Sprintf("POST http://%s/upload HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n%s",
		origin, origin, len(payload), payload))
	resp := round56ReadHead(t, conn2, br2, http.MethodPost)
	if resp.Status != "200 OK" || round56Body(t, resp) != payload {
		t.Fatalf("large body response = %s len=%d", resp.Status, len(payload))
	}
	if got := round56Next(t, seen); got.Body != payload {
		t.Fatalf("origin body len = %d, want %d", len(got.Body), len(payload))
	}
	_ = conn2.Close()
	round56WaitNoBridgeGoroutines(t, "after header limit test")
}

func TestRound56ProxyBridgeConcurrencyIdempotentCloseAndNilRoute(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok:"+r.URL.Path)
	}))
	defer origin.Close()

	// Nil routeFunc defaults safely to direct without panicking.
	b := NewDynamicProxyBridge(nil)
	addr, err := b.Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Start is idempotent while running.
	if addr2, err := b.Start(); err != nil || addr2 != addr {
		t.Fatalf("second Start = %q, %v; want %q", addr2, err, addr)
	}
	proxyURL, _ := url.Parse(addr)
	tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: round56Wait}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := client.Get(fmt.Sprintf("%s/item-%d", origin.URL, i))
			if err != nil {
				errs <- err
				return
			}
			body, rErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if rErr != nil {
				errs <- rErr
				return
			}
			want := fmt.Sprintf("ok:/item-%d", i)
			if string(body) != want {
				errs <- fmt.Errorf("body = %q, want %q", body, want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Idempotent Close must succeed repeatedly and leave no goroutines behind.
	if err := b.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if b.LocalAddr() != "" {
		t.Fatalf("LocalAddr after Close = %q, want empty", b.LocalAddr())
	}
	round56WaitNoBridgeGoroutines(t, "after concurrent requests and idempotent Close")
}

// ---------------------------------------------------------------------------
// Audit 1 P1 #1: https:// proxy bridged through loopback HTTP in proxy_env.go
// ---------------------------------------------------------------------------

func round56SelfSignedCert(t *testing.T, ips ...net.IP) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "round56-test-proxy"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: leaf}, pool
}

func round56EnvValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v, true
		}
	}
	return "", false
}

func TestRound56SubprocessProxyEnvBridgesHTTPSProxyOverTLS(t *testing.T) {
	cert, pool := round56SelfSignedCert(t, net.ParseIP("127.0.0.1"))
	oldRoots := proxyBridgeDefaultTLSRootCAs
	proxyBridgeDefaultTLSRootCAs = pool
	t.Cleanup(func() { proxyBridgeDefaultTLSRootCAs = oldRoots })

	seen := make(chan *round56Seen, 8)
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tls proxy: %v", err)
	}
	tlsLn := tls.NewListener(rawLn, &tls.Config{Certificates: []tls.Certificate{cert}})
	t.Cleanup(func() { _ = tlsLn.Close() })
	go func() {
		for {
			conn, err := tlsLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(round56Wait))
				br := bufio.NewReader(c)
				got := round56RecordRequest(br)
				if got == nil {
					return
				}
				seen <- got
				if got.Head.Get("Proxy-Authorization") != round56ProxyAuth() {
					_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
					return
				}
				if got.Method == http.MethodConnect {
					_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
					_, _ = io.Copy(c, br)
					return
				}
				// Send an interim 103 before 200 to prove SuppressInterimResponses is enabled for FFmpeg.
				_, _ = io.WriteString(c, "HTTP/1.1 103 Early Hints\r\nLink: </x>; rel=preload\r\n\r\n"+
					"HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nvia-https!")
			}(conn)
		}
	}()

	httpsProxy := (&url.URL{
		Scheme: "https",
		User:   url.UserPassword(round56ProxyUser, round56ProxyPass),
		Host:   tlsLn.Addr().String(),
	}).String()

	baseEnv := []string{
		"PATH=/usr/bin",
		"Http_Proxy=http://stale:1",
		"HTTP_PROXY=http://stale:2",
		"https_proxy=http://stale:3",
		"ALL_PROXY=socks5://stale:4",
		"NO_PROXY=old-bypass",
		"no_proxy=old-lower",
	}
	env, cleanup, err := SubprocessProxyEnvWithNoProxy(baseEnv, httpsProxy, "internal.local,127.0.0.1")
	if err != nil {
		t.Fatalf("SubprocessProxyEnvWithNoProxy(https): %v", err)
	}
	defer cleanup()

	// Every proxy env var must point at the local http://127.0.0.1:<port> loopback bridge, NEVER https://.
	localHTTP, ok := round56EnvValue(env, "http_proxy")
	if !ok || !strings.HasPrefix(localHTTP, "http://127.0.0.1:") {
		t.Fatalf("http_proxy = %q (ok=%t), want local http://127.0.0.1:<port> bridge", localHTTP, ok)
	}
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY"} {
		if v, ok := round56EnvValue(env, k); !ok || v != localHTTP {
			t.Errorf("%s = %q (ok=%t), want %q", k, v, ok, localHTTP)
		}
	}
	for _, k := range []string{"no_proxy", "NO_PROXY"} {
		if v, ok := round56EnvValue(env, k); !ok || v != "internal.local,127.0.0.1" {
			t.Errorf("%s = %q (ok=%t), want internal.local,127.0.0.1", k, v, ok)
		}
	}
	for _, kv := range env {
		if strings.Contains(kv, "stale") || strings.Contains(kv, "old-bypass") || strings.Contains(kv, "old-lower") {
			t.Errorf("inherited proxy env var leaked: %q", kv)
		}
		if strings.Contains(kv, round56ProxyPass) {
			t.Errorf("upstream proxy password leaked into subprocess env: %q", kv)
		}
	}

	bridgeAddr := strings.TrimPrefix(localHTTP, "http://")

	// 1. Plain HTTP request through the local bridge -> TLS upstream proxy -> interim 103 suppressed.
	conn, err := net.DialTimeout("tcp", bridgeAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial local https bridge: %v", err)
	}
	br := bufio.NewReader(conn)
	round56Send(t, conn, "GET http://origin.example.test/live.m3u8 HTTP/1.1", "Host: origin.example.test")
	resp := round56ReadHead(t, conn, br, http.MethodGet)
	if resp.StatusCode != http.StatusOK || round56Body(t, resp) != "via-https!" {
		t.Fatalf("plain HTTP via HTTPS bridge = %s %q, want 200 via-https! (interim 103 must be suppressed)", resp.Status, round56Body(t, resp))
	}
	_ = conn.Close()
	got := round56Next(t, seen)
	if got.Method != http.MethodGet || got.Head.Get("Proxy-Authorization") != round56ProxyAuth() {
		t.Fatalf("upstream TLS proxy received unexpected GET: %+v", got)
	}

	// 2. CONNECT tunnel through the local bridge -> TLS upstream proxy -> echoes tunneled bytes.
	conn2, err := net.DialTimeout("tcp", bridgeAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial local https bridge for CONNECT: %v", err)
	}
	br2 := bufio.NewReader(conn2)
	round56Send(t, conn2, "CONNECT stream.example.test:443 HTTP/1.1", "Host: stream.example.test:443")
	if resp2 := round56ReadHead(t, conn2, br2, http.MethodConnect); resp2.Status != "200 Connection Established" {
		t.Fatalf("CONNECT via HTTPS bridge = %q, want 200 Connection Established", resp2.Status)
	}
	_ = conn2.SetDeadline(time.Now().Add(round56Wait))
	if _, err := io.WriteString(conn2, "tls-tunnel-ping\n"); err != nil {
		t.Fatalf("write tunneled data: %v", err)
	}
	line, err := br2.ReadString('\n')
	if err != nil || line != "tls-tunnel-ping\n" {
		t.Fatalf("tunneled echo = %q, %v", line, err)
	}
	_ = conn2.Close()
	gotConnect := round56Next(t, seen)
	if gotConnect.Method != http.MethodConnect || gotConnect.Host != "stream.example.test:443" {
		t.Fatalf("upstream TLS proxy received unexpected CONNECT: %+v", gotConnect)
	}

	// 3. Cleanup closes the local bridge listener cleanly.
	cleanup()
	if c, err := net.DialTimeout("tcp", bridgeAddr, 500*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatalf("local HTTPS proxy bridge still listening at %s after cleanup()", bridgeAddr)
	}
	round56WaitNoBridgeGoroutines(t, "after HTTPS subprocess proxy bridge cleanup")
}

func TestRound56ProxyEnvHelpersAndDeduplication(t *testing.T) {
	base := []string{
		"KEEP=1",
		"NO_EQUAL_ENTRY",
		"http_proxy=http://a:1",
		"HTTP_PROXY=http://b:2",
		"Http_Proxy=http://c:3",
		"https_proxy=http://d:4",
		"HTTPS_PROXY=http://e:5",
		"all_proxy=socks5://f:6",
		"ALL_PROXY=socks5://g:7",
		"no_proxy=x",
		"NO_PROXY=y",
	}
	direct := LocalLoopbackDirectEnv(base)
	for _, want := range []string{"KEEP=1", "NO_EQUAL_ENTRY", "no_proxy=127.0.0.1,localhost,::1", "NO_PROXY=127.0.0.1,localhost,::1"} {
		if !slices.Contains(direct, want) {
			t.Errorf("LocalLoopbackDirectEnv missing %q in %v", want, direct)
		}
	}
	if len(direct) != 4 {
		t.Errorf("LocalLoopbackDirectEnv did not deduplicate proxy vars: %v", direct)
	}

	cleared := NoProxyEnv(base)
	if !slices.Equal(cleared, []string{"KEEP=1", "NO_EQUAL_ENTRY"}) {
		t.Errorf("NoProxyEnv = %v, want [KEEP=1 NO_EQUAL_ENTRY]", cleared)
	}

	// Control characters in noProxy or rawProxyURL fail closed without leaking listeners.
	if _, cleanup, err := SubprocessProxyEnvWithNoProxy(base, "https://127.0.0.1:8443", "a\x00b"); err == nil {
		cleanup()
		t.Fatal("expected control char in noProxy to fail")
	}
	if _, cleanup, err := SubprocessProxyEnvWithNoProxy(base, "https://127.0.0.1:99999", ""); err == nil {
		cleanup()
		t.Fatal("expected invalid HTTPS port to fail")
	}
	if _, cleanup, err := SubprocessProxyEnvWithNoProxy(base, "ftp://127.0.0.1:21", ""); err == nil {
		cleanup()
		t.Fatal("expected unsupported scheme to fail")
	}
}

// ---------------------------------------------------------------------------
// Audit 1 P1 #3: RedactProxyURL password redaction safety
// ---------------------------------------------------------------------------

func TestRound56RedactProxyURLAndErrorRedaction(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		want   string
		secret string
	}{
		{"plain user:pass", "http://alice:s3cr3t@127.0.0.1:7890", "http://alice:***@127.0.0.1:7890", "s3cr3t"},
		{"password with hash", "http://user:p#ss@127.0.0.1:7890", "http://user:***@127.0.0.1:7890", "p#ss"},
		{"password with slash", "http://user:a/b@127.0.0.1:7890", "http://user:***@127.0.0.1:7890", "a/b"},
		{"password with query", "http://user:a?b@127.0.0.1:7890", "http://user:***@127.0.0.1:7890", "a?b"},
		{"password with at-sign", "http://user:p@ss@127.0.0.1:7890", "http://user:***@127.0.0.1:7890", "p@ss"},
		{"password with all specials", "https://user:p/a?s#s@word%21@127.0.0.1:8443", "https://user:***@127.0.0.1:8443", "word"},
		{"password with percent", "socks5://user:sec%23ret@127.0.0.1:1080", "socks5://user:***@127.0.0.1:1080", "sec%23ret"},
		{"empty username", "http://:onlypass@127.0.0.1:7890", "http://:***@127.0.0.1:7890", "onlypass"},
		{"user or token only", "http://bearer-secret@127.0.0.1:7890", "http://***@127.0.0.1:7890", "bearer-secret"},
		{"empty userinfo", "http://@127.0.0.1:7890", "http://***@127.0.0.1:7890", ""},
		{"ipv6 host with specials in pass", "http://user:p/a?b#c@[::1]:7890", "http://user:***@[::1]:7890", "p/a"},
		{"no scheme with hash in pass", "user:p#ss@127.0.0.1:7890", "user:***@127.0.0.1:7890", "p#ss"},
		{"malformed with control char", "http://user:my\x00secret@bad host:99999", "http://user:***@bad host:99999", "secret"},
		{"malformed without scheme or colon", "mysecret@bad host", "***@bad host", "mysecret"},
		{"no credentials unchanged", "http://127.0.0.1:7890", "http://127.0.0.1:7890", ""},
		{"ipv6 no credentials unchanged", "socks5://[::1]:1080", "socks5://[::1]:1080", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactProxyURL(tc.raw)
			if got != tc.want {
				t.Errorf("RedactProxyURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if redactProxyURL(tc.raw) != got {
				t.Errorf("redactProxyURL(%q) diverged from RedactProxyURL", tc.raw)
			}
			if tc.secret != "" && strings.Contains(got, tc.secret) {
				t.Errorf("RedactProxyURL(%q) leaked %q in %q", tc.raw, tc.secret, got)
			}
		})
	}

	// SubprocessProxyEnv error messages must NEVER leak passwords even when '/', '?', '#' appear before '@'.
	leakers := []struct {
		raw    string
		secret string
	}{
		{"http://user:top#secret@127.0.0.1:7890", "top"},
		{"http://user:top#secret@127.0.0.1:7890", "secret"},
		{"http://user:top/secret@127.0.0.1:7890", "top"},
		{"http://user:top?secret@127.0.0.1:7890", "top"},
		{"https://user:top#secret@127.0.0.1:8443", "secret"},
		{"socks5://user:top#secret@127.0.0.1:1080", "top"},
		{"http://user:top secret@127.0.0.1:7890", "secret"},
		{"http://user:top@secret@127.0.0.1:badport", "secret"},
		{"http://user:top@secret@[::1", "top"},
	}
	for _, tc := range leakers {
		_, cleanup, err := SubprocessProxyEnv(nil, tc.raw)
		cleanup()
		if err == nil {
			t.Errorf("SubprocessProxyEnv(%q) succeeded, want error", tc.raw)
			continue
		}
		if strings.Contains(err.Error(), tc.secret) {
			t.Errorf("SubprocessProxyEnv(%q) error %q leaked %q", tc.raw, err.Error(), tc.secret)
		}
	}
}

// ---------------------------------------------------------------------------
// Audit 1 P1 #2: IPv6 double-bracketing in SocksBridge & TestProxyConnectivity
// ---------------------------------------------------------------------------

func TestRound56SocksBridgeIPv6AddressesAndPortlessTargets(t *testing.T) {
	// 1. NewSocksBridge strips outer brackets without double-bracketing.
	for _, tc := range []struct {
		host string
		port uint16
		want string
	}{
		{"[::1]", 1080, "[::1]:1080"},
		{"::1", 1080, "[::1]:1080"},
		{" [2001:db8::1] ", 9050, "[2001:db8::1]:9050"},
		{"2001:db8::1", 9050, "[2001:db8::1]:9050"},
		{"127.0.0.1", 1080, "127.0.0.1:1080"},
	} {
		b := NewSocksBridge(tc.host, tc.port, "", "")
		if b.socksAddr != tc.want {
			t.Errorf("NewSocksBridge(%q, %d).socksAddr = %q, want %q", tc.host, tc.port, b.socksAddr, tc.want)
		}
	}

	// 2. Port-less bracketed IPv6 targets in SocksBridge.handleClient (plain HTTP & CONNECT).
	type socksReq struct {
		atyp byte
		host string
		port uint16
	}
	reqs := make(chan socksReq, 8)
	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock socks5: %v", err)
	}
	t.Cleanup(func() { _ = socksLn.Close() })
	go func() {
		for {
			c, err := socksLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(round56Wait))
				var g [2]byte
				if _, err := io.ReadFull(c, g[:]); err != nil {
					return
				}
				m := make([]byte, g[1])
				if _, err := io.ReadFull(c, m); err != nil {
					return
				}
				_, _ = c.Write([]byte{0x05, 0x00})
				var h [4]byte
				if _, err := io.ReadFull(c, h[:]); err != nil {
					return
				}
				var host string
				switch h[3] {
				case 0x01:
					var ip [4]byte
					_, _ = io.ReadFull(c, ip[:])
					host = net.IP(ip[:]).String()
				case 0x04:
					var ip [16]byte
					_, _ = io.ReadFull(c, ip[:])
					host = net.IP(ip[:]).String()
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(c, l[:])
					dom := make([]byte, l[0])
					_, _ = io.ReadFull(c, dom)
					host = string(dom)
				}
				var pb [2]byte
				_, _ = io.ReadFull(c, pb[:])
				port := binary.BigEndian.Uint16(pb[:])
				reqs <- socksReq{atyp: h[3], host: host, port: port}
				_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				if port == 80 {
					br := bufio.NewReader(c)
					if _, err := http.ReadRequest(br); err == nil {
						_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nipv6")
					}
					return
				}
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	sh, spStr, _ := net.SplitHostPort(socksLn.Addr().String())
	sp, _ := strconv.Atoi(spStr)
	bridge := NewSocksBridge(sh, uint16(sp), "", "")
	localURL, err := bridge.Start()
	if err != nil {
		t.Fatalf("SocksBridge.Start: %v", err)
	}
	defer bridge.Close()
	bridgeAddr := strings.TrimPrefix(localURL, "http://")

	// (a) Plain HTTP port-less bracketed IPv6 target.
	c1, err := net.DialTimeout("tcp", bridgeAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial SocksBridge: %v", err)
	}
	br1 := bufio.NewReader(c1)
	round56Send(t, c1, "GET http://[2001:db8::1]/live.m3u8 HTTP/1.1", "Host: [2001:db8::1]")
	resp1 := round56ReadHead(t, c1, br1, http.MethodGet)
	if resp1.StatusCode != http.StatusOK || round56Body(t, resp1) != "ipv6" {
		t.Fatalf("port-less IPv6 HTTP via SocksBridge = %s %q", resp1.Status, round56Body(t, resp1))
	}
	_ = c1.Close()
	got1 := <-reqs
	if got1.atyp != 0x04 || got1.host != "2001:db8::1" || got1.port != 80 {
		t.Fatalf("plain HTTP SOCKS5 target = %+v, want atyp=0x04 host=2001:db8::1 port=80", got1)
	}

	// (b) CONNECT port-less bracketed IPv6 target.
	c2, err := net.DialTimeout("tcp", bridgeAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial SocksBridge for CONNECT: %v", err)
	}
	br2 := bufio.NewReader(c2)
	round56Send(t, c2, "CONNECT [2001:db8::1] HTTP/1.1", "Host: [2001:db8::1]")
	if resp2 := round56ReadHead(t, c2, br2, http.MethodConnect); resp2.Status != "200 Connection Established" {
		t.Fatalf("port-less IPv6 CONNECT via SocksBridge = %q", resp2.Status)
	}
	_ = c2.SetDeadline(time.Now().Add(round56Wait))
	_, _ = io.WriteString(c2, "ok\n")
	if line, err := br2.ReadString('\n'); err != nil || line != "ok\n" {
		t.Fatalf("CONNECT echo = %q, %v", line, err)
	}
	_ = c2.Close()
	got2 := <-reqs
	if got2.atyp != 0x04 || got2.host != "2001:db8::1" || got2.port != 443 {
		t.Fatalf("CONNECT SOCKS5 target = %+v, want atyp=0x04 host=2001:db8::1 port=443", got2)
	}
}

func TestRound56TestProxyConnectivityIPv6BracketedAndBare(t *testing.T) {
	// Skip gracefully only if the host OS disables IPv6 loopback.
	probeLn, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback on this machine: %v", err)
	}
	_ = probeLn.Close()

	// 1. HTTPS proxy on [::1] with IP SAN ::1 -> verifies both proxyAddr and TLS ServerName strip brackets!
	cert, pool := round56SelfSignedCert(t, net.ParseIP("::1"))
	oldRoots := proxyBridgeDefaultTLSRootCAs
	proxyBridgeDefaultTLSRootCAs = pool
	t.Cleanup(func() { proxyBridgeDefaultTLSRootCAs = oldRoots })

	rawTLSLn, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("listen [::1] tls proxy: %v", err)
	}
	tlsLn := tls.NewListener(rawTLSLn, &tls.Config{Certificates: []tls.Certificate{cert}})
	t.Cleanup(func() { _ = tlsLn.Close() })
	go func() {
		for {
			c, err := tlsLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(round56Wait))
				br := bufio.NewReader(c)
				if req, err := http.ReadRequest(br); err == nil && req.Method == http.MethodConnect {
					_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				}
			}(c)
		}
	}()
	_, tlsPortStr, _ := net.SplitHostPort(tlsLn.Addr().String())
	tlsPort, _ := strconv.Atoi(tlsPortStr)

	for _, host := range []string{"[::1]", "::1", " [::1] "} {
		d, err := TestProxyConnectivity(t.Context(), "HTTPS", host, tlsPort, "", "", "[2001:db8::1]")
		if err != nil || d <= 0 {
			t.Errorf("TestProxyConnectivity(HTTPS, %q, %d) = %v, %v; want success", host, tlsPort, d, err)
		}
	}

	// 2. SOCKS5 proxy on [::1] tested with both "[::1]" and "::1" (and NewSocksBridge live dial).
	socksLn, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("listen [::1] socks5: %v", err)
	}
	t.Cleanup(func() { _ = socksLn.Close() })
	go func() {
		for {
			c, err := socksLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(round56Wait))
				var g [2]byte
				if _, err := io.ReadFull(c, g[:]); err != nil {
					return
				}
				m := make([]byte, g[1])
				if _, err := io.ReadFull(c, m); err != nil {
					return
				}
				_, _ = c.Write([]byte{0x05, 0x00})
				var h [4]byte
				if _, err := io.ReadFull(c, h[:]); err != nil {
					return
				}
				switch h[3] {
				case 0x01:
					var b [6]byte
					_, _ = io.ReadFull(c, b[:])
				case 0x04:
					var b [18]byte
					_, _ = io.ReadFull(c, b[:])
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(c, l[:])
					b := make([]byte, int(l[0])+2)
					_, _ = io.ReadFull(c, b)
				}
				_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	_, socksPortStr, _ := net.SplitHostPort(socksLn.Addr().String())
	socksPort, _ := strconv.Atoi(socksPortStr)

	for _, host := range []string{"[::1]", "::1"} {
		d, err := TestProxyConnectivity(t.Context(), "SOCKS5", host, socksPort, "", "", "[2001:db8::1]:443")
		if err != nil || d <= 0 {
			t.Errorf("TestProxyConnectivity(SOCKS5, %q, %d) = %v, %v; want success", host, socksPort, d, err)
		}
	}

	// NewSocksBridge with bracketed "[::1]" succeeds end-to-end.
	sb := NewSocksBridge("[::1]", uint16(socksPort), "", "")
	sbURL, err := sb.Start()
	if err != nil {
		t.Fatalf("NewSocksBridge([::1]).Start: %v", err)
	}
	defer sb.Close()
	c, err := net.DialTimeout("tcp", strings.TrimPrefix(sbURL, "http://"), 2*time.Second)
	if err != nil {
		t.Fatalf("dial ipv6 socks bridge: %v", err)
	}
	br := bufio.NewReader(c)
	round56Send(t, c, "CONNECT [2001:db8::1] HTTP/1.1", "Host: [2001:db8::1]")
	if resp := round56ReadHead(t, c, br, http.MethodConnect); resp.Status != "200 Connection Established" {
		t.Fatalf("CONNECT via [::1] SocksBridge = %q", resp.Status)
	}
	_ = c.Close()

	// Reject empty bracket host and CRLF in targetAddr.
	if _, err := TestProxyConnectivity(t.Context(), "HTTP", "[]", 8080, "", "", "example.com:443"); err == nil {
		t.Error("expected empty bracket host [] to fail")
	}
	if _, err := TestProxyConnectivity(t.Context(), "HTTP", "::1", tlsPort, "", "", "example.com:443\r\nX-Inject: 1"); err == nil {
		t.Error("expected CRLF in targetAddr to fail")
	}
}

// ---------------------------------------------------------------------------
// http_content.go: nil safety, malformed headers, bounds, misbehaving readers
// ---------------------------------------------------------------------------

type round56BadCountReader struct{ n int }

func (r round56BadCountReader) Read(p []byte) (int, error) { return r.n, nil }

type round56EmptyReader struct{}

func (round56EmptyReader) Read(p []byte) (int, error) { return 0, nil }

func TestRound56HTTPContentEdgeCases(t *testing.T) {
	// 1. Nil response, nil body, nil reader never panic.
	if html, err := ReadResponseLooksLikeHTML(nil); html || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("ReadResponseLooksLikeHTML(nil) = %t, %v; want false, ErrUnexpectedEOF", html, err)
	}
	if html, err := ReadResponseLooksLikeHTML(&http.Response{}); html || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("ReadResponseLooksLikeHTML(nil body) = %t, %v; want false, ErrUnexpectedEOF", html, err)
	}
	if html, err := ReadLooksLikeHTML(nil); html || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("ReadLooksLikeHTML(nil) = %t, %v; want false, ErrUnexpectedEOF", html, err)
	}

	// 2. HTTPMediaType & IsHTMLMediaType with malformed / mixed-case headers.
	for _, tc := range []struct {
		raw      string
		wantType string
		wantHTML bool
	}{
		{"TEXT/HTML; charset=UTF-8", "text/html", true},
		{"application/xhtml+xml; charset=utf-8", "application/xhtml+xml", true},
		{"text/html; charset=utf-8; charset=latin1", "text/html", true},
		{"  Text/Html ; malformed==;;", "text/html", true},
		{"application/vnd.apple.mpegurl; charset=utf-8", "application/vnd.apple.mpegurl", false},
		{"; charset=utf-8", "", false},
		{"", "", false},
	} {
		if got := HTTPMediaType(tc.raw); got != tc.wantType {
			t.Errorf("HTTPMediaType(%q) = %q, want %q", tc.raw, got, tc.wantType)
		}
		if got := IsHTMLMediaType(tc.raw); got != tc.wantHTML {
			t.Errorf("IsHTMLMediaType(%q) = %t, want %t", tc.raw, got, tc.wantHTML)
		}
	}

	// 3. LooksLikeHTML caps inspection at HTTPHTMLSampleSize.
	padded := append(bytes.Repeat([]byte(" "), HTTPHTMLSampleSize), []byte("<!DOCTYPE html><html></html>")...)
	if LooksLikeHTML(padded) {
		t.Error("LooksLikeHTML inspected past HTTPHTMLSampleSize")
	}

	// 4. Misbehaving io.Reader: repeated empty reads -> io.ErrNoProgress; bad counts -> error (no panic).
	if html, err := ReadLooksLikeHTML(round56EmptyReader{}); html || !errors.Is(err, io.ErrNoProgress) {
		t.Errorf("empty reader = %t, %v; want false, ErrNoProgress", html, err)
	}
	for _, n := range []int{-1, HTTPHTMLSampleSize + 1} {
		if html, err := ReadLooksLikeHTML(round56BadCountReader{n: n}); html || err == nil {
			t.Errorf("bad count reader (%d) = %t, %v; want error", n, html, err)
		}
	}

	// 5. ReadResponseLooksLikeHTML propagates decompression errors on Uncompressed responses.
	decompErr := errors.New("corrupt gzip checksum")
	resp := &http.Response{
		Uncompressed: true,
		Body: io.NopCloser(&round43ChunkReader{
			t:      t,
			chunks: []string{"#EXTM3U\n"},
			endErr: decompErr,
		}),
	}
	if html, err := ReadResponseLooksLikeHTML(resp); html || !errors.Is(err, decompErr) {
		t.Errorf("ReadResponseLooksLikeHTML(decompression error) = %t, %v; want false, %v", html, err, decompErr)
	}
}
