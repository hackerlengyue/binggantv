package netx

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestProxyConnectivityRejectsInvalidTargetBeforeDialing is the regression test
// for the probe dialing (and authenticating) before it validated targetAddr.
// The context is pre-canceled, so any dial attempt would fail with
// context.Canceled instead of the localized address error; seeing
// "无效目标地址" therefore proves validation ran before any network I/O.
func TestProxyConnectivityRejectsInvalidTargetBeforeDialing(t *testing.T) {
	invalidTargets := []string{
		":443",
		"example.com:0",
		"example.com:65536",
		"example.com:abc",
		"[not-ipv6]:443",
		// Brackets are reserved for IPv6 literals: a bracketed hostname or a
		// bracketed IPv4 address must never be normalized into something valid.
		// An IPv4-mapped IPv6 literal is a real IPv6 address and is accepted
		// below (the SOCKS encoder unmaps it to ATYP 0x01).
		"[EXAMPLE.COM]",
		"[EXAMPLE.COM]:443",
		"[127.0.0.1]",
		"[127.0.0.1]:443",
		// strconv.Atoi accepts signed text, but a port that is written verbatim
		// into an HTTP CONNECT request line must be plain ASCII digits.
		"example.com:+443",
		// Hostnames with userinfo, path/query/fragment delimiters, stray
		// brackets, or percent/zone markers must be rejected before dialing
		// even when they carry no colon.
		"alice@example.com",
		"alice@example.com:443",
		"example.com/live",
		"example.com\\live",
		"example.com?a=1",
		"example.com#frag",
		"foo]",
		"a[b]:443",
		"example.com%eth0",
		"example.com:-1",
		"example.com:0000",
		"example.com:0x1bb",
		// A zone names a client-local interface that neither SOCKS5 nor HTTP
		// CONNECT can carry, so it must not be silently dropped.
		"[fe80::1%eth0]:443",
		"fe80::1%eth0",
	}
	proxyTypes := []string{"HTTP", "HTTPS", "SOCKS5", "SOCKS5H"}

	canceledContext := func(t *testing.T) context.Context {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}

	for _, proxyType := range proxyTypes {
		for _, target := range invalidTargets {
			t.Run(proxyType+"/"+target, func(t *testing.T) {
				_, err := TestProxyConnectivity(canceledContext(t), proxyType, "127.0.0.1", 9, "user", "pass", target)
				if err == nil {
					t.Fatalf("TestProxyConnectivity(%s, %q) = nil error, want rejection", proxyType, target)
				}
				if !strings.Contains(err.Error(), "无效目标地址") {
					t.Fatalf("TestProxyConnectivity(%s, %q) err = %v, want 无效目标地址", proxyType, target, err)
				}
				if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "代理") {
					t.Fatalf("TestProxyConnectivity(%s, %q) dialed before validating: %v", proxyType, target, err)
				}
			})
		}
	}

	// Control: well-formed targets must get past validation and reach the dial,
	// which fails with the canceled context instead of the address error. This
	// keeps the assertions above from passing vacuously. Bare and port-less
	// bracketed IPv6 literals keep the historical :443 default, and a port with
	// leading zeros ("080") stays valid.
	validTargets := []string{
		"example.com:443",
		"example.com:080",
		"[::1]:443",
		"[2001:db8::1]",
		"::1",
		"2001:db8::1",
		// IPv4-mapped IPv6 literals are valid IPv6 addresses.
		"[::ffff:127.0.0.1]:443",
		"[::ffff:192.0.2.4]",
	}
	for _, proxyType := range proxyTypes {
		for _, target := range validTargets {
			t.Run("valid_target_reaches_dial/"+proxyType+"/"+target, func(t *testing.T) {
				_, err := TestProxyConnectivity(canceledContext(t), proxyType, "127.0.0.1", 9, "user", "pass", target)
				if err == nil {
					t.Fatalf("TestProxyConnectivity(%s, %q) with canceled context = nil error", proxyType, target)
				}
				if strings.Contains(err.Error(), "无效目标地址") || strings.Contains(err.Error(), "目标域名过长") {
					t.Fatalf("TestProxyConnectivity(%s, %q) rejected a valid target: %v", proxyType, target, err)
				}
			})
		}
	}
}

// TestDialSOCKS5ValidatesAuthSubnegotiationVersion covers RFC 1929 §2: the
// version byte of the username/password response must be 0x01. Before the fix
// only the status byte was checked, so a peer replying {0x00, 0x00} was
// accepted and the client proceeded to CONNECT.
func TestDialSOCKS5ValidatesAuthSubnegotiationVersion(t *testing.T) {
	tests := []struct {
		name          string
		authReply     [2]byte
		wantConnect   bool
		wantErrSubstr string
	}{
		{
			name:        "rfc1929_success_proceeds_to_connect",
			authReply:   [2]byte{0x01, 0x00},
			wantConnect: true,
		},
		{
			name:          "version_0x00_status_ok_rejected",
			authReply:     [2]byte{0x00, 0x00},
			wantErrSubstr: "SOCKS 响应异常",
		},
		{
			name:          "version_0x00_status_fail_rejected",
			authReply:     [2]byte{0x00, 0x01},
			wantErrSubstr: "SOCKS 响应异常",
		},
		{
			name:          "version_0x02_rejected",
			authReply:     [2]byte{0x02, 0x00},
			wantErrSubstr: "SOCKS 响应异常",
		},
		{
			name:          "version_ok_status_fail_still_auth_error",
			authReply:     [2]byte{0x01, 0x01},
			wantErrSubstr: "SOCKS 认证失败",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			peerErr := runSOCKS5PipePeer(server, tc.authReply, tc.wantConnect)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := DialSOCKS5(ctx, func(context.Context, string, string) (net.Conn, error) {
				return client, nil
			}, "proxy.invalid:1080", "alice", "secret", "example.com:443")

			if tc.wantErrSubstr != "" {
				if err == nil {
					if conn != nil {
						_ = conn.Close()
					}
					t.Fatalf("DialSOCKS5 accepted auth reply %#v", tc.authReply)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("DialSOCKS5 err = %v, want substring %q", err, tc.wantErrSubstr)
				}
			} else {
				if err != nil {
					t.Fatalf("DialSOCKS5: %v", err)
				}
				if conn == nil {
					t.Fatal("DialSOCKS5 returned nil conn without error")
				}
				_ = conn.Close()
			}

			select {
			case err := <-peerErr:
				if err != nil {
					t.Fatalf("pipe peer: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for pipe peer")
			}
		})
	}
}

// runSOCKS5PipePeer drives the server side of a SOCKS5 handshake over an
// in-memory net.Pipe. It answers the method greeting with username/password
// auth, replies to the auth subnegotiation with authReply, and then either
// expects a CONNECT request (answering it with success) or verifies that the
// client sent nothing further. The returned channel carries the peer's error.
func runSOCKS5PipePeer(conn net.Conn, authReply [2]byte, wantConnect bool) <-chan error {
	done := make(chan error, 1)
	go func() {
		defer conn.Close()

		var greet [2]byte
		if _, err := io.ReadFull(conn, greet[:]); err != nil {
			done <- fmt.Errorf("read greeting: %w", err)
			return
		}
		if greet[0] != 0x05 {
			done <- fmt.Errorf("greeting version = %#x, want 0x05", greet[0])
			return
		}
		methods := make([]byte, greet[1])
		if _, err := io.ReadFull(conn, methods); err != nil {
			done <- fmt.Errorf("read methods: %w", err)
			return
		}
		offered := false
		for _, m := range methods {
			if m == 0x02 {
				offered = true
				break
			}
		}
		if !offered {
			done <- fmt.Errorf("client did not offer username/password auth: %x", methods)
			return
		}
		if _, err := conn.Write([]byte{0x05, 0x02}); err != nil {
			done <- fmt.Errorf("write method selection: %w", err)
			return
		}

		var authHdr [2]byte
		if _, err := io.ReadFull(conn, authHdr[:]); err != nil {
			done <- fmt.Errorf("read auth header: %w", err)
			return
		}
		if authHdr[0] != 0x01 {
			done <- fmt.Errorf("auth request version = %#x, want 0x01", authHdr[0])
			return
		}
		if _, err := io.ReadFull(conn, make([]byte, int(authHdr[1]))); err != nil {
			done <- fmt.Errorf("read username: %w", err)
			return
		}
		var passLen [1]byte
		if _, err := io.ReadFull(conn, passLen[:]); err != nil {
			done <- fmt.Errorf("read password length: %w", err)
			return
		}
		if _, err := io.ReadFull(conn, make([]byte, int(passLen[0]))); err != nil {
			done <- fmt.Errorf("read password: %w", err)
			return
		}
		if _, err := conn.Write(authReply[:]); err != nil {
			done <- fmt.Errorf("write auth reply: %w", err)
			return
		}

		if !wantConnect {
			// The client must abandon the handshake here. net.Pipe reads block
			// until the peer writes or closes, so arm a deadline; any byte
			// received means a CONNECT request leaked past the rejected auth.
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			buf := make([]byte, 64)
			n, _ := conn.Read(buf)
			if n > 0 {
				done <- fmt.Errorf("client sent %d bytes after rejected auth: %x", n, buf[:n])
				return
			}
			done <- nil
			return
		}

		var reqHdr [4]byte
		if _, err := io.ReadFull(conn, reqHdr[:]); err != nil {
			done <- fmt.Errorf("read CONNECT header: %w", err)
			return
		}
		if reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
			done <- fmt.Errorf("CONNECT header = %x, want 05 01", reqHdr[:2])
			return
		}
		var addrLen int
		switch reqHdr[3] {
		case 0x01:
			addrLen = 4
		case 0x04:
			addrLen = 16
		case 0x03:
			var lb [1]byte
			if _, err := io.ReadFull(conn, lb[:]); err != nil {
				done <- fmt.Errorf("read domain length: %w", err)
				return
			}
			addrLen = int(lb[0])
		default:
			done <- fmt.Errorf("unexpected ATYP %#x", reqHdr[3])
			return
		}
		if _, err := io.ReadFull(conn, make([]byte, addrLen+2)); err != nil {
			done <- fmt.Errorf("read CONNECT address: %w", err)
			return
		}
		if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0}); err != nil {
			done <- fmt.Errorf("write CONNECT reply: %w", err)
			return
		}
		done <- nil
	}()
	return done
}

// TestProxyConnectivityRejectsLongSOCKS5DomainBeforeDialing covers the SOCKS5
// domain framing limit: the domain travels in a single length byte, so a name
// longer than 255 bytes can never be sent. The probe must reject it before
// dialing (and therefore before authenticating). HTTP CONNECT carries the host
// as text, so the limit applies only to SOCKS5.
func TestProxyConnectivityRejectsLongSOCKS5DomainBeforeDialing(t *testing.T) {
	canceledContext := func(t *testing.T) context.Context {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	tooLong := strings.Repeat("a", 256) + ":443"

	for _, proxyType := range []string{"SOCKS5", "SOCKS5H"} {
		t.Run(proxyType, func(t *testing.T) {
			_, err := TestProxyConnectivity(canceledContext(t), proxyType, "127.0.0.1", 9, "user", "pass", tooLong)
			if err == nil {
				t.Fatal("expected an oversized SOCKS5 domain to be rejected")
			}
			if !strings.Contains(err.Error(), "目标域名过长") {
				t.Fatalf("err = %v, want 目标域名过长", err)
			}
			if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "代理") {
				t.Fatalf("probe dialed (and would have authenticated) before rejecting the target: %v", err)
			}
			if strings.Contains(err.Error(), strings.Repeat("a", 64)) {
				t.Fatalf("error echoed the raw target: %v", err)
			}
		})
	}

	// A 255-byte domain still fits the length byte, so it must pass validation
	// and reach the dial; the canceled context then fails the dial instead.
	atLimit := strings.Repeat("a", 255) + ":443"
	_, err := TestProxyConnectivity(canceledContext(t), "SOCKS5", "127.0.0.1", 9, "", "", atLimit)
	if err == nil {
		t.Fatal("expected the canceled context to fail the dial")
	}
	if strings.Contains(err.Error(), "目标域名过长") {
		t.Fatalf("255-byte domain was rejected: %v", err)
	}
}

// TestDialSOCKS5RejectsUnframeableTargetsBeforeDial covers the same guarantees
// at the DialSOCKS5 level used by the local bridge: an oversized domain, a
// scoped IPv6 literal, a bracketed IPv4 literal, or a non-decimal port must be
// rejected without dialing the proxy, so no credentials are sent.
func TestDialSOCKS5RejectsUnframeableTargetsBeforeDial(t *testing.T) {
	targets := []string{
		strings.Repeat("a", 256) + ":443",
		"[fe80::1%eth0]:443",
		"fe80::1%eth0",
		"[127.0.0.1]:443",
		"[EXAMPLE.COM]:443",
		"example.com:+443",
	}
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			dialed := false
			dial := func(context.Context, string, string) (net.Conn, error) {
				dialed = true
				return nil, errors.New("unexpected dial")
			}
			_, err := DialSOCKS5(context.Background(), dial, "proxy.invalid:1080", "proxy-user-marker", "proxy-pass-marker", target)
			if err == nil {
				t.Fatalf("DialSOCKS5(%q) = nil error, want rejection", target)
			}
			if dialed {
				t.Fatalf("DialSOCKS5(%q) dialed the proxy before validating the target", target)
			}
			for _, secret := range []string{"proxy-user-marker", "proxy-pass-marker", target} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("DialSOCKS5(%q) error leaked %q: %v", target, secret, err)
				}
			}
		})
	}
}

// TestProxyConnectivityDoesNotEchoTargetCredentials is the regression for the
// invalid-target errors interpolating the raw targetAddr: a pasted URL with
// userinfo must never place its username or password (nor the proxy's own
// credentials) into the error the UI and logs render.
func TestProxyConnectivityDoesNotEchoTargetCredentials(t *testing.T) {
	const targetPassword = "password"
	const proxyUserName = "proxy-user-marker"
	const proxyPassword = "proxy-pass-marker"
	targetAddr := "https://alice:" + targetPassword + "@example.com/live"

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for _, proxyType := range []string{"HTTP", "HTTPS", "SOCKS5", "SOCKS5H"} {
		t.Run(proxyType, func(t *testing.T) {
			_, err := TestProxyConnectivity(ctx, proxyType, "127.0.0.1", 9, proxyUserName, proxyPassword, targetAddr)
			if err == nil {
				t.Fatal("expected an invalid target error")
			}
			if err.Error() != "无效目标地址" {
				t.Fatalf("err = %q, want the constant 无效目标地址", err)
			}
			if errors.Is(err, context.Canceled) {
				t.Fatalf("probe dialed before rejecting the target: %v", err)
			}
			for _, secret := range []string{targetPassword, "alice", proxyUserName, proxyPassword} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error %q leaked %q", err, secret)
				}
			}
		})
	}
}

// TestProxyConnectivityLeadingZeroPortWireEncoding verifies on real loopback
// proxy listeners that example.com:080 preserves ":080" on HTTP CONNECT and
// encodes decimal 80 (0x0050) on SOCKS5 CONNECT.
func TestProxyConnectivityLeadingZeroPortWireEncoding(t *testing.T) {
	t.Run("HTTP CONNECT preserves :080", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		reqLineCh := make(chan string, 1)
		errCh := make(chan error, 1)
		go func() {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				errCh <- acceptErr
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			r := bufio.NewReader(conn)
			line, readErr := r.ReadString('\n')
			if readErr != nil {
				errCh <- readErr
				return
			}
			reqLineCh <- strings.TrimRight(line, "\r\n")
			for {
				hdr, hdrErr := r.ReadString('\n')
				if hdrErr != nil {
					errCh <- hdrErr
					return
				}
				if hdr == "\r\n" || hdr == "\n" {
					break
				}
			}
			_, writeErr := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
			errCh <- writeErr
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		if _, err := TestProxyConnectivity(context.Background(), "HTTP", "127.0.0.1", port, "", "", "example.com:080"); err != nil {
			t.Fatalf("TestProxyConnectivity(HTTP, example.com:080) error: %v", err)
		}
		if srvErr := <-errCh; srvErr != nil {
			t.Fatalf("HTTP proxy peer error: %v", srvErr)
		}
		if got := <-reqLineCh; got != "CONNECT example.com:080 HTTP/1.1" {
			t.Fatalf("HTTP CONNECT line = %q, want %q", got, "CONNECT example.com:080 HTTP/1.1")
		}
	})

	t.Run("SOCKS5 CONNECT encodes decimal 80", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		portCh := make(chan uint16, 1)
		errCh := make(chan error, 1)
		go func() {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				errCh <- acceptErr
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			var greet [2]byte
			if _, err := io.ReadFull(conn, greet[:]); err != nil {
				errCh <- err
				return
			}
			if _, err := io.ReadFull(conn, make([]byte, int(greet[1]))); err != nil {
				errCh <- err
				return
			}
			if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
				errCh <- err
				return
			}
			var hdr [4]byte
			if _, err := io.ReadFull(conn, hdr[:]); err != nil {
				errCh <- err
				return
			}
			if hdr[3] != 0x03 {
				errCh <- fmt.Errorf("unexpected ATYP %#x", hdr[3])
				return
			}
			var lb [1]byte
			if _, err := io.ReadFull(conn, lb[:]); err != nil {
				errCh <- err
				return
			}
			body := make([]byte, int(lb[0])+2)
			if _, err := io.ReadFull(conn, body); err != nil {
				errCh <- err
				return
			}
			if gotHost := string(body[:lb[0]]); gotHost != "example.com" {
				errCh <- fmt.Errorf("CONNECT host = %q, want example.com", gotHost)
				return
			}
			portCh <- binary.BigEndian.Uint16(body[lb[0]:])
			_, writeErr := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
			errCh <- writeErr
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		if _, err := TestProxyConnectivity(context.Background(), "SOCKS5", "127.0.0.1", port, "", "", "example.com:080"); err != nil {
			t.Fatalf("TestProxyConnectivity(SOCKS5, example.com:080) error: %v", err)
		}
		if srvErr := <-errCh; srvErr != nil {
			t.Fatalf("SOCKS5 proxy peer error: %v", srvErr)
		}
		if gotPort := <-portCh; gotPort != 80 {
			t.Fatalf("SOCKS5 CONNECT wire port = %d, want 80", gotPort)
		}
	})
}

func TestDynamicProxyBridgeRejectsZonedIPv6ForUpstreamHTTPProxy(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		for _, tc := range []struct {
			name string
			req  string
		}{
			{
				name: "CONNECT",
				req:  "CONNECT [fe80::1%25en0]:443 HTTP/1.1\r\nHost: [fe80::1%25en0]:443\r\n\r\n",
			},
			{
				name: "GET",
				req:  "GET http://[fe80::1%25en0]:8080/live.ts HTTP/1.1\r\nHost: [fe80::1%25en0]:8080\r\n\r\n",
			},
		} {
			t.Run(scheme+"/"+tc.name, func(t *testing.T) {
				upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("listen upstream: %v", err)
				}
				defer upstreamLn.Close()
				upstreamDialed := make(chan struct{}, 1)
				go func() {
					conn, err := upstreamLn.Accept()
					if err == nil {
						_ = conn.Close()
						upstreamDialed <- struct{}{}
					}
				}()

				proxyURL := &url.URL{
					Scheme: scheme,
					User:   url.UserPassword("proxy-user", "proxy-secret"),
					Host:   upstreamLn.Addr().String(),
				}
				bridge := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) {
					cp := *proxyURL
					return &cp, nil
				})
				localProxy, err := bridge.Start()
				if err != nil {
					t.Fatalf("bridge.Start: %v", err)
				}
				defer func() { _ = bridge.Close() }()

				pu, err := url.Parse(localProxy)
				if err != nil {
					t.Fatalf("parse local proxy %q: %v", localProxy, err)
				}
				conn, err := net.DialTimeout("tcp", pu.Host, 2*time.Second)
				if err != nil {
					t.Fatalf("dial bridge: %v", err)
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				if _, err := io.WriteString(conn, tc.req); err != nil {
					t.Fatalf("write request: %v", err)
				}
				resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: tc.name})
				if err != nil {
					t.Fatalf("read response: %v", err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusBadGateway {
					t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
				}
				select {
				case <-upstreamDialed:
					t.Fatal("upstream proxy was dialed for a zoned IPv6 target")
				default:
				}
			})
		}
	}

	// Direct guard in connectThroughProxy refuses zoned targets without writing to upstream.
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	pipeDeadline := time.Now().Add(time.Second)
	_ = c1.SetDeadline(pipeDeadline)
	_ = c2.SetDeadline(pipeDeadline)
	wrote := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 64)
		n, _ := c2.Read(buf)
		wrote <- buf[:n]
	}()
	proxyURL, _ := url.Parse("http://user:pass@proxy.example:8080")
	if err := connectThroughProxy(c1, bufio.NewReader(c1), "[fe80::1%en0]:443", proxyURL); !errors.Is(err, errInvalidProxyConnectTarget) {
		t.Fatalf("connectThroughProxy err = %v, want errInvalidProxyConnectTarget", err)
	}
	_ = c1.Close()
	if got := <-wrote; len(got) != 0 {
		t.Fatalf("connectThroughProxy wrote %q to upstream for zoned IPv6 target", string(got))
	}
}
