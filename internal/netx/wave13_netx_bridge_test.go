package netx

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWave13LoopbackProxyConnectionLimit(t *testing.T) {
	var bridge loopbackProxy
	started := make(chan struct{}, maxLoopbackProxyClients+1)
	_, err := bridge.start(func(_ context.Context, client net.Conn) {
		started <- struct{}{}
		_, _ = client.Read(make([]byte, 1))
	}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	dial := func() net.Conn {
		t.Helper()
		conn, err := net.DialTimeout("tcp", bridge.LocalAddr(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	waitStarted := func() {
		t.Helper()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("accepted connection never entered handler")
		}
	}
	var first net.Conn
	for i := range maxLoopbackProxyClients {
		conn := dial()
		if i == 0 {
			first = conn
		}
		waitStarted()
	}
	excess := dial()
	_ = excess.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := excess.Read(make([]byte, 1)); err == nil || proxyBridgeIsTimeout(err) {
		t.Fatalf("excess connection read returned %v, want immediate close", err)
	}
	if len(started) != 0 {
		t.Fatal("excess connection started a handler")
	}

	_ = first.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		replacement := dial()
		select {
		case <-started:
			_ = replacement.Close()
			return
		case <-time.After(5 * time.Millisecond):
			_ = replacement.Close()
		}
	}
	t.Fatal("closing a client did not release a slot")
}

func TestWave13SocksBridgeRejectsInvalidTargets(t *testing.T) {
	bridge := NewSocksBridge("127.0.0.1", 1080, "", "")
	var dials atomic.Int32
	bridge.dialFunc = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("unexpected dial")
	}
	if _, err := bridge.Start(); err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	for _, line := range []string{
		"CONNECT example.test:80:443 HTTP/1.1",
		"CONNECT example.test: HTTP/1.1",
		"CONNECT example.test:0 HTTP/1.1",
		"CONNECT example.test:65536 HTTP/1.1",
		"CONNECT [::1]:bad HTTP/1.1",
		"CONNECT example.test? HTTP/1.1",
		"CONNECT example.test/invalid HTTP/1.1",
		"CONNECT [fe80::1%25zone%01]:443 HTTP/1.1",
		"CONNECT example.test:80 HTTP/2.0",
		"GET http://example.test:80:443/ HTTP/1.1",
		"GET https://example.test:70000/ HTTP/1.1",
	} {
		t.Run(line, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", bridge.LocalAddr(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			_, err = fmt.Fprintf(conn, "%s\r\nHost: example.test\r\n\r\n", line)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("invalid target returned %s", resp.Status)
			}
		})
	}
	if calls := dials.Load(); calls != 0 {
		t.Fatalf("invalid requests reached the SOCKS dialer %d times", calls)
	}
}

type wave13DeadlineConn struct {
	net.Conn
	deadlines []time.Time
}

func (c *wave13DeadlineConn) SetWriteDeadline(deadline time.Time) error {
	c.deadlines = append(c.deadlines, deadline)
	if limit := time.Now().Add(40 * time.Millisecond); !deadline.IsZero() && deadline.After(limit) {
		// Exercise the blocked write without waiting for the production timeout.
		deadline = limit
	}
	return c.Conn.SetWriteDeadline(deadline)
}

func TestWave13ProxyStatusWritesHaveDeadline(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(net.Conn)
	}{
		{"status", func(c net.Conn) { proxyBridgeWriteStatus(c, "400 Bad Request") }},
		{"auth denial", denyLocalClient},
		{"route error", func(c net.Conn) { writeSocksRouteError(t.Context(), c, errors.New("no route")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, proxy := net.Pipe()
			defer client.Close()
			defer proxy.Close()
			conn := &wave13DeadlineConn{Conn: proxy}
			done := make(chan struct{})
			start := time.Now()
			go func() {
				defer close(done)
				tc.write(conn)
			}()
			select {
			case <-done:
			case <-time.After(time.Second):
				_ = client.Close()
				<-done
				t.Fatal("status write blocked on an unread client")
			}
			checkWave13WriteDeadline(t, conn.deadlines, start)
		})
	}
}

func checkWave13WriteDeadline(t *testing.T, deadlines []time.Time, start time.Time) {
	t.Helper()
	if len(deadlines) < 2 || !deadlines[len(deadlines)-1].IsZero() {
		t.Fatalf("write deadline was not cleared: %v", deadlines)
	}
	for _, deadline := range deadlines[:len(deadlines)-1] {
		if deadline.After(start) && time.Until(deadline) <= 5*time.Second {
			return
		}
	}
	t.Fatalf("no short write deadline was armed: %v", deadlines)
}

func TestWave13ConnectStatusDeadlineAndTarget(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer origin.Close()
	socksAddr := startFakeSOCKS5Server(t, "", "")
	socksHost, port, err := net.SplitHostPort(socksAddr)
	if err != nil {
		t.Fatal(err)
	}
	socksPort, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	socks := NewSocksBridge(socksHost, uint16(socksPort), "", "")
	socks.snapshotTunables()
	socks.conns = make(map[net.Conn]struct{})
	dynamic := NewDynamicProxyBridge(nil)
	dynamic.snapshotTunables()
	dynamic.conns = make(map[net.Conn]struct{})

	for _, tc := range []struct {
		name   string
		handle func(context.Context, net.Conn)
	}{
		{"SOCKS", socks.handleClient},
		{"dynamic", dynamic.handleClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, proxy := net.Pipe()
			conn := &wave13DeadlineConn{Conn: proxy}
			done := make(chan struct{})
			defer func() {
				_ = client.Close()
				<-done
			}()
			start := time.Now()
			go func() {
				defer close(done)
				defer proxy.Close()
				tc.handle(t.Context(), conn)
			}()
			_ = client.SetDeadline(time.Now().Add(time.Second))
			// The request-target selects the tunnel even with a conflicting Host header.
			if _, err := fmt.Fprintf(client, "CONNECT %s HTTP/1.0\r\nHost: invalid.example:1234\r\n\r\n", origin.Listener.Addr()); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: http.MethodConnect})
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("CONNECT returned %s", resp.Status)
			}
			_ = client.Close()
			<-done
			checkWave13WriteDeadline(t, conn.deadlines, start)
		})
	}
}

func TestWave13ProxyTLSRootSnapshots(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.WriteString(w, "trusted origin")
	}))
	defer origin.Close()
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	previous := proxyBridgeDefaultTLSRootCAs.Swap(roots)
	defer proxyBridgeDefaultTLSRootCAs.Store(previous)

	socksAddr := startFakeSOCKS5Server(t, "", "")
	addr, err := net.ResolveTCPAddr("tcp", socksAddr)
	if err != nil {
		t.Fatal(err)
	}
	socks := NewSocksBridge(addr.IP.String(), uint16(addr.Port), "", "")
	if _, err := socks.Start(); err != nil {
		t.Fatal(err)
	}
	defer socks.Close()

	proxyBridgeDefaultTLSRootCAs.Store(x509.NewCertPool())
	// The running SOCKS bridge must continue using the roots captured at Start.
	conn, err := net.DialTimeout("tcp", socks.LocalAddr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = fmt.Fprintf(conn, "GET %s/ HTTP/1.1\r\nHost: %s\r\n\r\n", origin.URL, origin.Listener.Addr())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	content, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(content) != "trusted origin" {
		t.Fatalf("SOCKS TLS response = %s %q, %v", resp.Status, content, err)
	}

	// Concurrent probes may use either published pool. Both trust this proxy.
	roots2 := roots.Clone()
	proxyBridgeDefaultTLSRootCAs.Store(roots)
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				proxyBridgeDefaultTLSRootCAs.Store(roots)
				proxyBridgeDefaultTLSRootCAs.Store(roots2)
			}
		}
	})
	defer func() {
		close(stop)
		writer.Wait()
	}()
	tlsAddr := origin.Listener.Addr().(*net.TCPAddr)
	for range 8 {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		_, err := TestProxyConnectivity(ctx, "HTTPS", tlsAddr.IP.String(), tlsAddr.Port, "", "", "example.test:443")
		cancel()
		if err != nil {
			t.Fatalf("HTTPS proxy probe failed with a published root pool: %v", err)
		}
	}
}
