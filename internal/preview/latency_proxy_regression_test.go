package preview

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"
)

const previewProxyFixtureIP = "203.0.113.42"

func unexpectedLatencyProbeDial(t *testing.T) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	return func(_ context.Context, network, addr string) (net.Conn, error) {
		t.Fatalf("unexpected direct dial(%q, %q)", network, addr)
		return nil, nil
	}
}

func probeWithFixtureDNS(t *testing.T, client *http.Client, rawURL string) LatencyEntry {
	t.Helper()
	lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if network != "ip" || host != "example.test" {
			t.Fatalf("lookup(%q, %q), want the fixture stream hostname", network, host)
		}
		return []netip.Addr{netip.MustParseAddr(previewProxyFixtureIP)}, nil
	}
	return probeStreamLatency(t.Context(), client, rawURL, "", nil, lookup, unexpectedLatencyProbeDial(t))
}

// servePreviewSOCKSOneShot accepts SOCKS5 connections on listener, reports the
// address each client asked it to reach, and refuses every request so no real
// traffic leaves the host.
func servePreviewSOCKSOneShot(t *testing.T, listener net.Listener) chan string {
	t.Helper()
	dials := make(chan string, 8)
	var workers sync.WaitGroup
	t.Cleanup(func() {
		_ = listener.Close()
		workers.Wait()
	})
	workers.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			workers.Go(func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				var greeting [2]byte
				if _, err := io.ReadFull(conn, greeting[:]); err != nil || greeting[0] != 0x05 {
					return
				}
				methods := make([]byte, greeting[1])
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
					return
				}
				var head [4]byte
				if _, err := io.ReadFull(conn, head[:]); err != nil {
					return
				}
				var target string
				switch head[3] {
				case 0x01:
					var ip [4]byte
					if _, err := io.ReadFull(conn, ip[:]); err != nil {
						return
					}
					target = net.IP(ip[:]).String()
				case 0x03:
					var length [1]byte
					if _, err := io.ReadFull(conn, length[:]); err != nil {
						return
					}
					name := make([]byte, length[0])
					if _, err := io.ReadFull(conn, name); err != nil {
						return
					}
					target = string(name)
				case 0x04:
					var ip [16]byte
					if _, err := io.ReadFull(conn, ip[:]); err != nil {
						return
					}
					target = net.IP(ip[:]).String()
				default:
					return
				}
				var portBytes [2]byte
				if _, err := io.ReadFull(conn, portBytes[:]); err != nil {
					return
				}
				target = net.JoinHostPort(target, strconv.Itoa(int(portBytes[0])<<8|int(portBytes[1])))
				select {
				case dials <- target:
				case <-t.Context().Done():
					return
				}
				// Refuse the connection so the probe terminates immediately.
				_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
			})
		}
	})
	return dials
}

// startPreviewSOCKSRecorder starts the fake SOCKS5 server on an ephemeral port
// and returns its listener and the channel of requested targets.
func startPreviewSOCKSRecorder(t *testing.T) (net.Listener, chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return listener, servePreviewSOCKSOneShot(t, listener)
}

// TestProbeStreamLatencyDefaultsPortlessSOCKS5Proxy is the BUG-171 regression: a
// portless socks5:// (or socks5h://) proxy URL is valid and means the SOCKS
// default port 1080, so an RTSP/RTMP latency probe must dial it instead of
// reporting the stream unreachable. The fake SOCKS server listens on 1080
// itself, which is the only way to observe the port the probe chooses.
func TestProbeStreamLatencyDefaultsPortlessSOCKS5Proxy(t *testing.T) {
	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:1080")
			if err != nil {
				t.Skipf("cannot bind the SOCKS default port 1080: %v", err)
			}
			dials := servePreviewSOCKSOneShot(t, listener)

			proxyURL, err := url.Parse(scheme + "://127.0.0.1")
			if err != nil {
				t.Fatalf("parse proxy URL: %v", err)
			}
			if proxyURL.Port() != "" {
				t.Fatalf("test proxy URL must be portless, got %q", proxyURL.String())
			}
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
			entry := probeWithFixtureDNS(t, client, "rtsp://example.test/live")
			if entry.Reachable {
				t.Fatal("probe reported the stream reachable although the proxy refused the tunnel")
			}
			select {
			case target := <-dials:
				if target != previewProxyFixtureIP+":554" {
					t.Fatalf("SOCKS5 request target = %q, want the validated IP on port 554", target)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("the probe never reached the portless %s proxy on 127.0.0.1:1080", scheme)
			}
		})
	}
}

// TestProbeStreamLatencyRejectsInvalidSOCKS5Port pins the validation half: an
// explicitly out-of-range port must not be dialed.
func TestProbeStreamLatencyRejectsInvalidSOCKS5Port(t *testing.T) {
	for _, port := range []string{"0", "70000", "-1", "abc", "+1080"} {
		t.Run(port, func(t *testing.T) {
			// A custom resolver can return an explicit port that url.Parse
			// would reject before ProbeStreamLatency receives it.
			proxyURL := &url.URL{Scheme: "socks5h", Host: "127.0.0.1:" + port}
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
			entry := probeWithFixtureDNS(t, client, "rtsp://example.test/live")
			if entry.Reachable {
				t.Fatalf("probe with proxy %q reported the stream reachable", proxyURL)
			}
		})
	}
}

// TestProbeStreamLatencyKeepsExplicitSOCKS5Port proves an explicit port still
// wins over the default.
func TestProbeStreamLatencyKeepsExplicitSOCKS5Port(t *testing.T) {
	listener, dials := startPreviewSOCKSRecorder(t)
	proxyURL, err := url.Parse("socks5://" + listener.Addr().String())
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	if proxyURL.Port() == "" {
		t.Fatalf("test proxy URL must carry an explicit port, got %q", proxyURL.String())
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	_ = probeWithFixtureDNS(t, client, "rtmp://example.test/live")
	select {
	case target := <-dials:
		if target != previewProxyFixtureIP+":1935" {
			t.Fatalf("SOCKS5 request target = %q, want the validated IP on port 1935", target)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the probe never dialed the SOCKS5 proxy")
	}
}

// TestProbeStreamLatencyRejectsMalformedHTTPProxyPort keeps the neighbouring
// HTTP validation honest: a port outside 1..65535 must not be dialed.
func TestProbeStreamLatencyRejectsMalformedHTTPProxyPort(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		for _, port := range []string{"70000", "0", "abc", "+80", ""} {
			t.Run(scheme+"/"+port, func(t *testing.T) {
				proxyURL := &url.URL{Scheme: scheme, Host: "127.0.0.1:" + port}
				if port, ok := latencyProbePort(proxyURL, 80); ok {
					t.Fatalf("malformed proxy address %q selected port %d", proxyURL, port)
				}
				client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
				if entry := probeWithFixtureDNS(t, client, "rtsp://example.test/live"); entry.Reachable {
					t.Fatalf("probe with proxy %q reported the stream reachable", proxyURL)
				}
			})
		}
	}
}
