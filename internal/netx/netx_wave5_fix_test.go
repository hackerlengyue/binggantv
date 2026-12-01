package netx

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestProxyBridgesStripNominatedHeadersWithInterimResponse(t *testing.T) {
	const body = "HTTP/1.1 200 OK\r\nX-Body: marker\r\n\r\nbody data"
	for _, lineEnding := range []struct{ name, value string }{{"CRLF", "\r\n"}, {"LF", "\n"}} {
		t.Run(lineEnding.name, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				head := strings.Join([]string{
					"HTTP/1.1 100 Continue",
					"Connection: close, X-Interim-Hop",
					"X-Interim-Hop: strip me",
					"",
					"HTTP/1.1 200 OK",
					"Connection: close,",
					" X-Hop-Header",
					"Connection: X-Other-Hop",
					"X-Hop-Header: strip me",
					"X-Other-Hop: strip me too",
					"X-Keep: preserve me",
					fmt.Sprintf("Content-Length: %d", len(body)),
					"", "",
				}, lineEnding.value)
				if _, err := io.WriteString(conn, head+body); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(origin.Close)

			socksAddr := startFakeSOCKS5Server(t, "alice", "secret")
			host, portString, err := net.SplitHostPort(socksAddr)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.ParseUint(portString, 10, 16)
			if err != nil {
				t.Fatal(err)
			}
			bridges := []struct {
				name   string
				bridge interface {
					Start() (string, error)
					Close() error
				}
				forwardsInterim bool
			}{
				{"dynamic", NewDynamicProxyBridge(nil), true},
				{"socks", NewSocksBridge(host, uint16(port), "alice", "secret"), false},
			}
			for _, tc := range bridges {
				t.Run(tc.name, func(t *testing.T) {
					addr, err := tc.bridge.Start()
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = tc.bridge.Close() })
					conn, err := net.DialTimeout("tcp", strings.TrimPrefix(addr, "http://"), time.Second)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
					if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", origin.URL, strings.TrimPrefix(origin.URL, "http://")); err != nil {
						t.Fatal(err)
					}
					reader := bufio.NewReader(conn)
					if tc.forwardsInterim {
						interim, err := http.ReadResponse(reader, nil)
						if err != nil {
							t.Fatal(err)
						}
						if interim.StatusCode != http.StatusContinue || interim.Header.Get("X-Interim-Hop") != "" {
							t.Errorf("interim response = %s, headers %v", interim.Status, interim.Header)
						}
					}
					resp, err := http.ReadResponse(reader, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Keep") != "preserve me" ||
						resp.Header.Get("X-Hop-Header") != "" || resp.Header.Get("X-Other-Hop") != "" {
						t.Errorf("final response = %s, headers %v", resp.Status, resp.Header)
					}
					if got, err := io.ReadAll(resp.Body); err != nil || string(got) != body {
						t.Fatalf("body = %q, error = %v, want %q", got, err, body)
					}
				})
			}
		})
	}
}

// lanInterface builds a candidate that looks like an up, multicast-capable
// adapter with the given IPv4 address.
func lanInterface(name, ip string) lanCandidate {
	addr := net.ParseIP(ip)
	if addr == nil {
		panic("bad IPv4 address " + ip)
	}
	return lanCandidate{Interface: name, Flags: net.FlagUp | net.FlagMulticast, Addr: addr}
}

// TestSelectLocalLANIPv4PrefersEthernetOverHyperVSwitches is the BUG-168
// regression: a localized Windows host names its physical adapter "以太网"
// (Simplified Chinese) or "イーサネット" (Japanese), which no Latin prefix
// recognizes, while Hyper-V, WSL and VPN software add adapters such as
// "Hyper-V Virtual Ethernet Adapter", "vEthernet (WSL)" or "ZeroTier One" whose
// private addresses never reach another device on the household LAN.
func TestSelectLocalLANIPv4PrefersEthernetOverHyperVSwitches(t *testing.T) {
	cases := []struct {
		name       string
		candidates []lanCandidate
		want       string
	}{
		{
			name: "localized physical adapter listed after the switches",
			candidates: []lanCandidate{
				lanInterface("vEthernet (WSL)", "172.29.128.1"),
				lanInterface("Hyper-V Virtual Ethernet Adapter", "172.20.16.1"),
				lanInterface("以太网", "192.168.1.20"),
			},
			want: "192.168.1.20",
		},
		{
			name: "localized physical adapter listed first",
			candidates: []lanCandidate{
				lanInterface("以太网", "192.168.1.20"),
				lanInterface("Hyper-V Virtual Ethernet Adapter", "172.20.16.1"),
			},
			want: "192.168.1.20",
		},
		{
			name: "Japanese adapter name",
			candidates: []lanCandidate{
				lanInterface("vEthernet (Default Switch)", "172.20.16.1"),
				lanInterface("イーサネット", "192.168.0.7"),
			},
			want: "192.168.0.7",
		},
		{
			name: "plain Ethernet name still wins over Hyper-V",
			candidates: []lanCandidate{
				lanInterface("Hyper-V Virtual Ethernet Adapter", "172.20.16.1"),
				lanInterface("Ethernet", "10.0.0.9"),
			},
			want: "10.0.0.9",
		},
		{
			name: "Hyper-V switch alone is still usable rather than loopback",
			candidates: []lanCandidate{
				lanInterface("Hyper-V Virtual Ethernet Adapter", "172.20.16.1"),
			},
			want: "172.20.16.1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectLocalLANIPv4(tc.candidates); got != tc.want {
				t.Fatalf("selectLocalLANIPv4 = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLANCandidateRankRecognizesLocalizedAndVirtualAdapters pins the two halves
// of the BUG-168 classification: a localized physical adapter takes the physical
// rank, and the Hyper-V / WSL / VPN adapters are classified as virtual.
func TestLANCandidateRankRecognizesLocalizedAndVirtualAdapters(t *testing.T) {
	rankOf := func(name string) int {
		candidate := lanInterface(name, "192.168.1.20")
		addr, ok := lanCandidateIPv4(candidate)
		if !ok {
			t.Fatalf("%q: candidate rejected", name)
		}
		return lanCandidateRank(candidate, addr)
	}
	for _, name := range []string{"以太网", "イーサネット", "Ethernet", "eth0"} {
		if got := rankOf(name); got != rankPrimaryPrivate {
			t.Errorf("rank(%q) = %d, want rankPrimaryPrivate (%d)", name, got, rankPrimaryPrivate)
		}
	}
	for _, name := range []string{
		"Hyper-V Virtual Ethernet Adapter", "vEthernet (WSL)", "vEthernet (Default Switch)",
		"ZeroTier One [8056c2e21c]", "Hamachi", "Radmin VPN", "wsl",
		"Ethernet (ZeroTier)", "Ethernet (Hamachi)", "Ethernet (Radmin)",
	} {
		if got := rankOf(name); got != rankVirtualPrivate {
			t.Errorf("rank(%q) = %d, want rankVirtualPrivate (%d)", name, got, rankVirtualPrivate)
		}
	}
}

// TestSelectLocalLANIPv4ClassifiesVPNAdapters proves a VPN or Hyper-V address is
// still preferred over advertising loopback when it is the only adapter up.
func TestSelectLocalLANIPv4ClassifiesVPNAdapters(t *testing.T) {
	for _, name := range []string{"ZeroTier One [8056c2e21c]", "Hamachi", "Radmin VPN", "vEthernet (WSL)", "wsl"} {
		t.Run(name, func(t *testing.T) {
			candidate := lanInterface(name, "10.8.0.6")
			if got := selectLocalLANIPv4([]lanCandidate{candidate}); got != "10.8.0.6" {
				t.Fatalf("selectLocalLANIPv4 = %q, want the only up adapter", got)
			}
			// The physical adapter behind it still wins.
			physical := lanInterface("以太网", "192.168.1.20")
			if got := selectLocalLANIPv4([]lanCandidate{candidate, physical}); got != "192.168.1.20" {
				t.Fatalf("selectLocalLANIPv4 = %q, want the physical adapter", got)
			}
		})
	}
}

// TestProxyConnectivityTimeoutKeepsDeadlineExceeded is the BUG-169 regression:
// every timeout path of the proxy tester must keep context.DeadlineExceeded in
// the chain, so a caller can render a localized timeout instead of surfacing a
// generic mixed-language proxy error.
func TestProxyConnectivityTimeoutKeepsDeadlineExceeded(t *testing.T) {
	// A listener that accepts and then never writes: the CONNECT response read
	// blocks until the test's deadline fires.
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = silent.Close()
		<-done
	})

	host, portStr, _ := net.SplitHostPort(silent.Addr().String())
	port := 0
	for _, ch := range portStr {
		port = port*10 + int(ch-'0')
	}
	for _, proxyType := range []string{"HTTP", "HTTPS", "SOCKS5"} {
		t.Run(proxyType, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := TestProxyConnectivity(ctx, proxyType, host, port, "", "", "example.test:443")
			if err == nil {
				t.Fatal("expected a timeout error")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want it to wrap context.DeadlineExceeded", err)
			}
			if !strings.Contains(err.Error(), "连接超时") {
				t.Fatalf("err = %v, want the localized timeout message", err)
			}
			if time.Since(start) > 3*time.Second {
				t.Fatalf("tester ignored the caller deadline: took %v", time.Since(start))
			}
		})
	}

	// An unreachable proxy address leaves the dial to fail; once the caller's
	// deadline has already expired while dialing, the timeout must survive too.
	t.Run("dial deadline", func(t *testing.T) {
		for _, proxyType := range []string{"HTTP", "SOCKS5"} {
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			_, err := TestProxyConnectivity(ctx, proxyType, host, port, "", "", "example.test:443")
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: err = %v, want context.DeadlineExceeded", proxyType, err)
			}
			if proxyConnectivityTimedOut(ctx, syscall.ECONNREFUSED) {
				t.Error("a connection refusal was classified as a timeout")
			}
			cancel()
		}
	})

	t.Run("CONNECT write deadline", func(t *testing.T) {
		// Exceed the TCP send buffer while the peer isn't reading.
		password := strings.Repeat("a", 8<<20)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := TestProxyConnectivity(ctx, "HTTP", host, port, "user", password, "example.test:443")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
	})
}

// TestDynamicProxyBridgeStripsConnectionNominatedHeaders is the BUG-170
// regression: an upstream "Connection: close" makes net/http delete the whole
// Connection header, so the hop-by-hop names it nominated were never stripped
// and leaked to the local client.
func TestDynamicProxyBridgeStripsConnectionNominatedHeaders(t *testing.T) {
	const body = "origin payload"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close, X-Hop-Only")
		w.Header().Set("X-Hop-Only", "must not reach the client")
		w.Header().Set("X-End-To-End", "relayed")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(origin.Close)

	bridge := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) { return nil, nil })
	bridgeAddr, err := bridge.Start()
	if err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	bridgeURL, err := url.Parse(bridgeAddr)
	if err != nil {
		t.Fatalf("parse bridge URL: %v", err)
	}

	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(bridgeURL)},
		Timeout:   5 * time.Second,
	}
	resp, err := client.Get(origin.URL + "/live")
	if err != nil {
		t.Fatalf("GET via bridge: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Hop-Only"); got != "" {
		t.Fatalf("Connection-nominated header leaked to the client: X-Hop-Only=%q", got)
	}
	if got := resp.Header.Get("X-End-To-End"); got != "relayed" {
		t.Fatalf("end-to-end header was dropped: X-End-To-End=%q", got)
	}
	if got := resp.Header.Get("Connection"); got != "" {
		t.Fatalf("Connection header leaked to the client: %q", got)
	}
}

// TestDynamicProxyBridgeStripsNominatedHeadersOnRawResponse checks the same
// strip on the raw response bytes, which is what a plain HTTP proxy client
// actually consumes.
func TestDynamicProxyBridgeStripsNominatedHeadersOnRawResponse(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close, X-Nominated")
		w.Header().Set("X-Nominated", "leak")
		w.Header().Set("X-Keep", "keep")
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(origin.Close)

	bridge := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) { return nil, nil })
	bridgeAddr, err := bridge.Start()
	if err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	_, bridgePort, err := net.SplitHostPort(strings.TrimPrefix(bridgeAddr, "http://"))
	if err != nil {
		t.Fatalf("split bridge address %q: %v", bridgeAddr, err)
	}
	originHost := strings.TrimPrefix(origin.URL, "http://")
	var raw net.Conn
	for i := 0; i < 20; i++ {
		raw, err = net.Dial("tcp", net.JoinHostPort("127.0.0.1", bridgePort))
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := raw.Write([]byte("GET " + origin.URL + "/raw HTTP/1.1\r\nHost: " + originHost + "\r\n\r\n")); err != nil {
		t.Fatalf("write request: %v", err)
	}
	response := new(strings.Builder)
	buf := make([]byte, 4096)
	for {
		n, err := raw.Read(buf)
		response.Write(buf[:n])
		if err != nil || strings.Contains(response.String(), "keep") {
			break
		}
	}
	if strings.Contains(strings.ToLower(response.String()), "x-nominated") {
		t.Fatalf("Connection-nominated header leaked in the raw response:\n%s", response.String())
	}
	if !strings.Contains(response.String(), "X-Keep: keep") {
		t.Fatalf("end-to-end header missing from the raw response:\n%s", response.String())
	}
}

// TestDynamicProxyBridgeKeepsConnectionNominationOnTunnel pins that a CONNECT
// tunnel is unaffected: its 200 has no upstream head to nominate from.
func TestDynamicProxyBridgeKeepsConnectionNominationOnTunnel(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("tunneled"))
	}))
	t.Cleanup(origin.Close)

	bridge := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) { return nil, nil })
	bridgeAddr, err := bridge.Start()
	if err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	bridgeURL, err := url.Parse(bridgeAddr)
	if err != nil {
		t.Fatalf("parse bridge URL: %v", err)
	}
	conn, err := net.Dial("tcp", bridgeURL.Host)
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	originHost := strings.TrimPrefix(origin.URL, "http://")
	if _, err := conn.Write([]byte("CONNECT " + originHost + " HTTP/1.1\r\nHost: " + originHost + "\r\n\r\n")); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	reply := make([]byte, 512)
	n, err := conn.Read(reply)
	if err != nil || !strings.Contains(string(reply[:n]), "200") {
		t.Fatalf("CONNECT reply = %q, %v", string(reply[:n]), err)
	}
	var tunneled atomic.Int32
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: " + originHost + "\r\nConnection: close\r\n\r\n")); err != nil {
		t.Fatalf("write tunneled request: %v", err)
	}
	if n, err = conn.Read(reply); err == nil && n > 0 {
		tunneled.Add(1)
	}
	if tunneled.Load() != 1 {
		t.Fatal("CONNECT tunnel did not relay the origin response")
	}
}

func TestWindowsVirtualEthernetNamesDoNotWinLANSelection(t *testing.T) {
	for _, name := range []string{"VMware Network Adapter VMnet8", "VirtualBox Host-Only Ethernet Adapter", "Ethernet (WireGuard)", "OpenVPN TAP-Windows", "Docker Desktop Switch"} {
		candidates := []lanCandidate{lanInterface(name, "10.8.0.1"), lanInterface("Ethernet", "192.0.2.10")}
		if got := selectLocalLANIPv4(candidates); got != "192.0.2.10" {
			t.Errorf("%s won LAN selection with %s", name, got)
		}
	}
}
