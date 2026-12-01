package netx

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDynamicProxyBoundsInterimResponseWrite(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusOK)
	}))
	defer origin.Close()

	bridge := NewDynamicProxyBridge(nil)
	bridge.snapshotTunables()
	bridge.conns = make(map[net.Conn]struct{})
	bridge.upstreamTimeout = 100 * time.Millisecond
	client, proxy := net.Pipe()
	done := make(chan struct{})
	t.Cleanup(func() { _ = client.Close(); <-done })
	go func() {
		defer close(done)
		defer proxy.Close()
		bridge.handleClient(t.Context(), proxy)
	}()
	_ = client.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintf(client, "GET %s/ HTTP/1.1\r\nHost: %s\r\n\r\n", origin.URL, origin.Listener.Addr()); err != nil {
		t.Fatal(err)
	}
	// Leave the downstream unread. On net.Pipe even the interim status line
	// parks the writer until its deadline expires.
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = client.Close()
		<-done
		t.Fatal("bridge blocked writing the interim response to an unread client")
	}
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("closed bridge read = %v, want EOF", err)
	}
}

func TestDynamicProxyRejectsUnnegotiatedUpgrade(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Upgrade") != "" {
			t.Error("origin received an upgrade request")
		}
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "example")
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	defer origin.Close()
	bridge := NewDynamicProxyBridge(nil)
	addr, err := bridge.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	proxy, err := url.Parse(addr)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("bridge advertised %s without an upgraded tunnel", resp.Status)
	}
}

func TestProxyConnectivityReadsFinalCONNECTResponse(t *testing.T) {
	for _, tc := range []struct {
		name, head string
		ok         bool
	}{
		{"interim", "HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 OK\r\n\r\n", true},
		{"invalid status", "HTTP/1.1 2xx Pending\r\n\r\n", false},
		{"incomplete headers", "HTTP/1.1 200 OK\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				io.WriteString(conn, tc.head)
			}))
			defer server.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			_, err := TestProxyConnectivity(t.Context(), "HTTP", addr.IP.String(), addr.Port, "", "", "media.example:443")
			if (err == nil) != tc.ok {
				t.Fatalf("CONNECT probe = %v, want success %v", err, tc.ok)
			}
		})
	}
}

func TestSocksBridgeReportsRouteTimeout(t *testing.T) {
	for _, line := range []string{"CONNECT media.example:443", "GET http://media.example/live"} {
		t.Run(strings.Fields(line)[0], func(t *testing.T) {
			b := NewSocksBridge("127.0.0.1", 1080, "", "")
			b.snapshotTunables()
			b.dialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, context.DeadlineExceeded }
			client, proxy := net.Pipe()
			done := make(chan struct{})
			t.Cleanup(func() { _ = client.Close(); <-done })
			go func() {
				defer close(done)
				defer proxy.Close()
				b.handleClient(t.Context(), proxy)
			}()
			_ = client.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err := fmt.Fprintf(client, "%s HTTP/1.1\r\nHost: media.example\r\n\r\n", line); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(client), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusGatewayTimeout {
				t.Fatalf("timed-out route returned %s", resp.Status)
			}
		})
	}
}
