package netx

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"testing"
)

func TestRound54ProxyTCPAddr(t *testing.T) {
	tests := []struct {
		rawURL string
		want   string
	}{
		{rawURL: "socks5://proxy.local", want: "proxy.local:1080"},
		{rawURL: "socks5h://[::1]", want: "[::1]:1080"},
		{rawURL: "socks5://127.0.0.1:9050", want: "127.0.0.1:9050"},
		{rawURL: "http://example.com", want: "example.com:80"},
		{rawURL: "https://example.com", want: "example.com:443"},
		{rawURL: "http://[::1]:8080", want: "[::1]:8080"},
		{rawURL: "https://[::1]", want: "[::1]:443"},
	}
	for _, tc := range tests {
		t.Run(tc.rawURL, func(t *testing.T) {
			u, err := url.Parse(tc.rawURL)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", tc.rawURL, err)
			}
			if got := proxyTCPAddr(u); got != tc.want {
				t.Fatalf("proxyTCPAddr(%q) = %q, want %q", tc.rawURL, got, tc.want)
			}
		})
	}
}

func TestRound54DynamicProxyBridgeDialRouteDefaultSOCKS5Port(t *testing.T) {
	bridge := NewDynamicProxyBridge(nil)
	sentinelErr := errors.New("dial intercepted")

	tests := []struct {
		name     string
		proxyURL string
		wantAddr string
	}{
		{
			name:     "portless socks5 hostname defaults to 1080",
			proxyURL: "socks5://proxy.local",
			wantAddr: "proxy.local:1080",
		},
		{
			name:     "portless socks5h ipv6 defaults to 1080",
			proxyURL: "socks5h://[::1]",
			wantAddr: "[::1]:1080",
		},
		{
			name:     "explicit socks5 port is preserved",
			proxyURL: "socks5://127.0.0.1:9050",
			wantAddr: "127.0.0.1:9050",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			proxy, err := url.Parse(tc.proxyURL)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", tc.proxyURL, err)
			}
			var gotNetwork, gotAddr string
			dial := func(_ context.Context, network, addr string) (net.Conn, error) {
				gotNetwork = network
				gotAddr = addr
				return nil, sentinelErr
			}
			conn, viaHTTPProxy, err := bridge.dialRoute(t.Context(), dial, "example.com:443", proxy)
			if conn != nil {
				_ = conn.Close()
				t.Fatalf("expected nil conn on dial error")
			}
			if viaHTTPProxy {
				t.Fatalf("viaHTTPProxy = true, want false")
			}
			if !errors.Is(err, sentinelErr) {
				t.Fatalf("err = %v, want wrapped %v", err, sentinelErr)
			}
			if gotNetwork != "tcp" || gotAddr != tc.wantAddr {
				t.Fatalf("dialed (%q, %q), want (%q, %q)", gotNetwork, gotAddr, "tcp", tc.wantAddr)
			}
		})
	}

	t.Run("portless socks5 completes handshake", func(t *testing.T) {
		proxy, err := url.Parse("socks5://proxy.local")
		if err != nil {
			t.Fatalf("url.Parse: %v", err)
		}
		var gotAddr string
		serverDone := make(chan error, 1)
		dial := func(_ context.Context, network, addr string) (net.Conn, error) {
			gotAddr = addr
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				var greeting [3]byte
				if _, err := io.ReadFull(server, greeting[:]); err != nil {
					serverDone <- err
					return
				}
				if _, err := server.Write([]byte{0x05, 0x00}); err != nil {
					serverDone <- err
					return
				}
				var reqHdr [5]byte
				if _, err := io.ReadFull(server, reqHdr[:]); err != nil {
					serverDone <- err
					return
				}
				rest := make([]byte, int(reqHdr[4])+2)
				if _, err := io.ReadFull(server, rest); err != nil {
					serverDone <- err
					return
				}
				_, err := server.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0x04, 0x38})
				serverDone <- err
			}()
			return client, nil
		}
		conn, viaHTTPProxy, err := bridge.dialRoute(t.Context(), dial, "example.com:443", proxy)
		if err != nil {
			t.Fatalf("dialRoute: %v", err)
		}
		defer conn.Close()
		if viaHTTPProxy {
			t.Fatalf("viaHTTPProxy = true, want false")
		}
		if gotAddr != "proxy.local:1080" {
			t.Fatalf("dialed %q, want %q", gotAddr, "proxy.local:1080")
		}
		if srvErr := <-serverDone; srvErr != nil {
			t.Fatalf("mock socks5 server: %v", srvErr)
		}
	})
}
