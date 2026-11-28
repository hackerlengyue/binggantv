package netx

import (
	"bufio"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

var round32ProxyAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte("demo-a:demo-b"))

func TestRound32DynamicProxyRoutesPlainHTTP(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != "/demo-a?demo-b" || r.Header.Get("X-Demo") != "sample-header" {
			t.Errorf("unexpected origin request: %s %v", r.RequestURI, r.Header)
		}
		for header := range r.Header {
			if strings.HasPrefix(header, "Proxy-") {
				t.Errorf("origin received %s", header)
			}
		}
		_, _ = io.WriteString(w, "demo-a")
	}))
	defer origin.Close()
	proxyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != "http://demo-b.invalid/demo-a?demo-b" || r.Header.Get("Proxy-Authorization") != round32ProxyAuth ||
			r.Header.Get("Proxy-Demo") != "" || r.Header.Get("X-Demo") != "sample-header" {
			t.Errorf("unexpected upstream proxy request: %s %v", r.RequestURI, r.Header)
		}
		_, _ = io.WriteString(w, "demo-b")
	})
	upstream := httptest.NewServer(proxyHandler)
	defer upstream.Close()
	secureUpstream := httptest.NewTLSServer(proxyHandler)
	defer secureUpstream.Close()
	proxyRoots := x509.NewCertPool()
	proxyRoots.AddCert(secureUpstream.Certificate())
	httpProxy, _ := url.Parse(upstream.URL)
	httpProxy.User = url.UserPassword("demo-a", "demo-b")
	httpsProxy, _ := url.Parse(secureUpstream.URL)
	httpsProxy.User = httpProxy.User
	socksAddr := startFakeSOCKS5Server(t, "demo-a", "demo-b")
	for _, tc := range []struct {
		name, target, host, body string
		proxy                    *url.URL
	}{
		{"direct", origin.URL, origin.Listener.Addr().String(), "demo-a", nil},
		{"HTTP proxy", "http://demo-b.invalid", "demo-b.invalid:80", "demo-b", httpProxy},
		{"HTTPS proxy", "http://demo-b.invalid", "demo-b.invalid:80", "demo-b", httpsProxy},
		{"SOCKS proxy", origin.URL, origin.Listener.Addr().String(), "demo-a", &url.URL{Scheme: "socks5h", Host: socksAddr, User: httpProxy.User}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bridge := NewDynamicProxyBridge(func(req *http.Request) (*url.URL, error) {
				if req.Method != http.MethodGet || req.URL.Scheme != "http" || req.URL.Host != tc.host || req.Host != tc.host {
					t.Errorf("unexpected route request: %s %s Host=%s", req.Method, req.URL, req.Host)
				}
				return tc.proxy, nil
			})
			bridge.proxyTLSConfig.RootCAs = proxyRoots
			addr, err := bridge.Start()
			if err != nil {
				t.Fatal(err)
			}
			defer bridge.Close()
			proxy, _ := url.Parse(addr)
			transport := &http.Transport{Proxy: http.ProxyURL(proxy)}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.target+"/demo-a?demo-b", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Proxy-Authorization", "demo-a")
			req.Header.Set("Proxy-Demo", "demo-b")
			req.Header.Set("X-Demo", "sample-header")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || string(body) != tc.body {
				t.Fatalf("HTTP %d, body=%q, error=%v", resp.StatusCode, body, err)
			}
		})
	}
}

func TestRound32DynamicProxyTunnelsConnect(t *testing.T) {
	for _, scheme := range []string{"direct", "http", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			upstream, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer upstream.Close()
			_ = upstream.SetDeadline(time.Now().Add(3 * time.Second))
			target := upstream.Addr().String()
			var proxy *url.URL
			switch scheme {
			case "http":
				target = "demo-b.invalid:443"
				proxy = &url.URL{Scheme: scheme, Host: upstream.Addr().String(), User: url.UserPassword("demo-a", "demo-b")}
			case "socks5":
				proxy = &url.URL{Scheme: scheme, Host: startFakeSOCKS5Server(t, "", "")}
			}
			bridge := NewDynamicProxyBridge(func(req *http.Request) (*url.URL, error) {
				if req.Method != http.MethodConnect || req.URL.Scheme != "https" || req.URL.Host != target {
					t.Errorf("unexpected CONNECT route: %s %s", req.Method, req.URL)
				}
				return proxy, nil
			})
			client := round32BridgeClient(t, bridge)
			if _, err := io.WriteString(client, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\ndemo-a"); err != nil {
				t.Fatal(err)
			}
			server, err := upstream.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			_ = server.SetDeadline(time.Now().Add(3 * time.Second))
			reader := bufio.NewReader(server)
			if scheme == "http" {
				req, err := http.ReadRequest(reader)
				if err != nil || req.Method != http.MethodConnect || req.Host != target ||
					req.Header.Get("Proxy-Authorization") != round32ProxyAuth {
					t.Fatalf("upstream CONNECT: %+v, %v", req, err)
				}
				_, _ = io.WriteString(server, "HTTP/1.1 200 Connection Established\r\n\r\ndemo-b")
			} else {
				_, _ = io.WriteString(server, "demo-b")
			}
			clientReader := bufio.NewReader(client)
			resp, err := http.ReadResponse(clientReader, &http.Request{Method: http.MethodConnect})
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("CONNECT response: %+v, %v", resp, err)
			}
			var buf [6]byte
			if _, err := io.ReadFull(clientReader, buf[:]); err != nil || string(buf[:]) != "demo-b" {
				t.Fatalf("downstream data: %q, %v", buf, err)
			}
			if _, err := io.ReadFull(reader, buf[:]); err != nil || string(buf[:]) != "demo-a" {
				t.Fatalf("upstream data: %q, %v", buf, err)
			}
			if err := bridge.Close(); err != nil {
				t.Fatal(err)
			}
			for _, conn := range []net.Conn{client, server} {
				if _, err := conn.Read(buf[:]); !errors.Is(err, io.EOF) {
					t.Fatalf("tunnel socket did not close: %v", err)
				}
			}
		})
	}
}

func TestRound32DynamicProxyClosesStalledHandshakes(t *testing.T) {
	for _, tc := range []struct {
		scheme, request string
		firstByte       byte
	}{
		{"http", "CONNECT demo-b.invalid:443 HTTP/1.1\r\nHost: demo-b.invalid:443\r\n\r\n", 'C'},
		{"http", "GET http://demo-b.invalid/demo-a HTTP/1.1\r\nHost: demo-b.invalid\r\n\r\n", 'G'},
		{"https", "CONNECT demo-b.invalid:443 HTTP/1.1\r\nHost: demo-b.invalid:443\r\n\r\n", 0x16},
		{"socks5h", "CONNECT demo-b.invalid:443 HTTP/1.1\r\nHost: demo-b.invalid:443\r\n\r\n", 0x05},
	} {
		t.Run(tc.scheme+"/"+strings.Fields(tc.request)[0], func(t *testing.T) {
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			_ = listener.SetDeadline(time.Now().Add(3 * time.Second))
			bridge := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) {
				return &url.URL{Scheme: tc.scheme, Host: listener.Addr().String()}, nil
			})
			client := round32BridgeClient(t, bridge)
			partial := round32BridgeClient(t, bridge)
			_, _ = io.WriteString(partial, "GET ")
			if _, err := io.WriteString(client, tc.request); err != nil {
				t.Fatal(err)
			}
			upstream, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer upstream.Close()
			_ = upstream.SetDeadline(time.Now().Add(3 * time.Second))
			reader := bufio.NewReader(upstream)
			if first, err := reader.ReadByte(); err != nil || first != tc.firstByte {
				t.Fatalf("first upstream byte=%#x, error=%v", first, err)
			}
			addr := bridge.LocalAddr()
			if err := bridge.Close(); err != nil {
				t.Fatal(err)
			}
			for _, conn := range []net.Conn{client, partial, upstream} {
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				if _, err := io.Copy(io.Discard, conn); err != nil {
					var netErr net.Error
					if !errors.As(err, &netErr) || netErr.Timeout() {
						t.Errorf("connection did not close promptly: %v", err)
					}
				}
			}
			if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				_ = conn.Close()
				t.Error("bridge still listening after Close")
			}
		})
	}
}

func round32BridgeClient(t *testing.T, bridge *DynamicProxyBridge) net.Conn {
	t.Helper()
	if _, err := bridge.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	conn, err := net.DialTimeout("tcp", bridge.LocalAddr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	return conn
}
