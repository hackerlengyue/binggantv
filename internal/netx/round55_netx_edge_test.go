package netx

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kankan/internal/testmedia"
)

type round55Connect struct {
	atyp byte
	host string
	port uint16
}

type round55SOCKSStub struct {
	addr     string
	requests chan round55Connect
}

// startRound55SOCKSStub serves a minimal SOCKS5 endpoint that records the
// CONNECT request it receives. requireAuth makes the stub select the RFC 1929
// username/password authentication method.
func startRound55SOCKSStub(t *testing.T, requireAuth bool) *round55SOCKSStub {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen round55 SOCKS stub: %v", err)
	}
	stub := &round55SOCKSStub{addr: ln.Addr().String(), requests: make(chan round55Connect, 16)}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				var greeting [2]byte
				if _, err := io.ReadFull(c, greeting[:]); err != nil || greeting[0] != 0x05 {
					return
				}
				methods := make([]byte, greeting[1])
				if _, err := io.ReadFull(c, methods); err != nil {
					return
				}
				if requireAuth {
					if _, err := c.Write([]byte{0x05, 0x02}); err != nil {
						return
					}
					var ver [2]byte
					if _, err := io.ReadFull(c, ver[:]); err != nil {
						return
					}
					user := make([]byte, ver[1])
					if _, err := io.ReadFull(c, user); err != nil {
						return
					}
					var plen [1]byte
					if _, err := io.ReadFull(c, plen[:]); err != nil {
						return
					}
					pass := make([]byte, plen[0])
					if _, err := io.ReadFull(c, pass); err != nil {
						return
					}
					if _, err := c.Write([]byte{0x01, 0x00}); err != nil {
						return
					}
				} else if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
					return
				}
				var hdr [4]byte
				if _, err := io.ReadFull(c, hdr[:]); err != nil {
					return
				}
				if hdr[0] != 0x05 || hdr[1] != 0x01 {
					return
				}
				var host string
				switch hdr[3] {
				case 0x01:
					var ip [4]byte
					if _, err := io.ReadFull(c, ip[:]); err != nil {
						return
					}
					host = net.IP(ip[:]).String()
				case 0x04:
					var ip [16]byte
					if _, err := io.ReadFull(c, ip[:]); err != nil {
						return
					}
					host = net.IP(ip[:]).String()
				case 0x03:
					var l [1]byte
					if _, err := io.ReadFull(c, l[:]); err != nil {
						return
					}
					domain := make([]byte, l[0])
					if _, err := io.ReadFull(c, domain); err != nil {
						return
					}
					host = string(domain)
				default:
					return
				}
				var pb [2]byte
				if _, err := io.ReadFull(c, pb[:]); err != nil {
					return
				}
				stub.requests <- round55Connect{atyp: hdr[3], host: host, port: binary.BigEndian.Uint16(pb[:])}
				_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				_, _ = io.Copy(io.Discard, c)
			}(c)
		}
	}()
	return stub
}

func TestRound55DialSOCKS5AddressTypes(t *testing.T) {
	stub := startRound55SOCKSStub(t, false)
	for _, tc := range []struct {
		target string
		atyp   byte
		host   string
		port   uint16
	}{
		{"192.0.2.5:8080", 0x01, "192.0.2.5", 8080},
		{"[2001:db8::5]:8080", 0x04, "2001:db8::5", 8080},
		{"example.com:443", 0x03, "example.com", 443},
		// IPv4-mapped IPv6 must travel as ATYP 0x01, not the 16-byte mapped form.
		{"[::ffff:192.0.2.5]:8080", 0x01, "192.0.2.5", 8080},
	} {
		t.Run(tc.target, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, err := DialSOCKS5(ctx, nil, stub.addr, "", "", tc.target)
			if err != nil {
				t.Fatalf("DialSOCKS5(%q): %v", tc.target, err)
			}
			_ = conn.Close()
			select {
			case got := <-stub.requests:
				if got.atyp != tc.atyp || got.host != tc.host || got.port != tc.port {
					t.Fatalf("CONNECT(%q) = atyp %#x host %q port %d, want atyp %#x host %q port %d",
						tc.target, got.atyp, got.host, got.port, tc.atyp, tc.host, tc.port)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("stub received no CONNECT for %q", tc.target)
			}
		})
	}
}

func TestRound55DialSOCKS5RejectsInvalidTargets(t *testing.T) {
	stub := startRound55SOCKSStub(t, false)
	for _, tc := range []struct {
		name   string
		target string
		want   string
	}{
		{"empty host", ":443", "无效目标地址"},
		{"oversized domain", strings.Repeat("a", 256) + ":80", "目标域名过长"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, err := DialSOCKS5(ctx, nil, stub.addr, "", "", tc.target)
			if conn != nil {
				_ = conn.Close()
				t.Fatalf("DialSOCKS5(%q) returned a connection", tc.target)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("DialSOCKS5(%q) error = %v, want containing %q", tc.target, err, tc.want)
			}
		})
	}
	select {
	case got := <-stub.requests:
		t.Fatalf("stub received an invalid CONNECT request: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestRound55DialSOCKS5RejectsOversizedCredentials(t *testing.T) {
	stub := startRound55SOCKSStub(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := DialSOCKS5(ctx, nil, stub.addr, strings.Repeat("u", 256), "p", "example.com:443")
	if conn != nil {
		_ = conn.Close()
		t.Fatalf("DialSOCKS5 returned a connection for oversized credentials")
	}
	if err == nil || !strings.Contains(err.Error(), "过长") {
		t.Fatalf("error = %v, want a credential length rejection", err)
	}
}

func TestRound55SocksBridgeReleasesUpstreamAfterFiniteResponse(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.Close {
			t.Errorf("bridged request reached the origin without Connection: close")
		}
		_, _ = io.WriteString(w, "demo-a")
	}))
	defer origin.Close()
	socksAddr := startFakeSOCKS5Server(t, "", "")
	host, portStr, err := net.SplitHostPort(socksAddr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	bridge := NewSocksBridge(host, uint16(port), "", "")
	bridgeURL, err := bridge.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	proxyURL, err := url.Parse(bridgeURL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatalf("GET via SocksBridge: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil || string(body) != "demo-a" {
		t.Fatalf("bridged body = %q, error = %v", body, readErr)
	}
	transport.CloseIdleConnections()

	// A keep-alive origin would leave the handler blocked in io.Copy with both
	// sockets still tracked; the upstream must be released after the response.
	deadline := time.Now().Add(3 * time.Second)
	for {
		bridge.mu.Lock()
		tracked := len(bridge.conns)
		bridge.mu.Unlock()
		if tracked == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bridge still tracks %d connection(s) after a finite keep-alive response", tracked)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRound55DoHTTPProbeRetriesChecksumCorruptGzipRange(t *testing.T) {
	const playlist = "#EXTM3U\n#EXT-X-ENDLIST\n"
	full := testmedia.GzipPayload(t, []byte(playlist), 0, "")
	partial := slices.Clone(testmedia.StoredGzipPayload(t, []byte("demo-a")))
	partial[len(partial)-8] ^= 0xff // damage the CRC32 trailer of a complete member
	origin, ranges := testmedia.GzipPartialProbeOrigin(t, full, partial)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL+"/demo-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Range", "bytes=0-1023")
	resp, err := DoHTTPProbe(origin.Client(), req, true)
	if resp != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil {
		t.Fatalf("probe = %v, %v", resp, err)
	}
	if resp.StatusCode != http.StatusOK || !resp.Uncompressed {
		t.Fatalf("probe status = %d, decoded = %t, want HTTP 200 and a decoded body", resp.StatusCode, resp.Uncompressed)
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil || string(body) != playlist {
		t.Fatalf("probe body = %q, error = %v, want %q", body, readErr, playlist)
	}
	if got := ranges(); !slices.Equal(got, []string{"bytes=0-1023", ""}) {
		t.Fatalf("ranges = %q, want the ranged request followed by an unranged retry", got)
	}
}
