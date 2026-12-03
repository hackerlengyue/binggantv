package netx

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type dialTestConn struct {
	net.Conn
	closed chan struct{}
}

func (c *dialTestConn) Close() error {
	close(c.closed)
	return nil
}

func TestDialValidatedIPsFallsBackAfter300ms(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		ips := []netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.1")}
		primaryCanceled := make(chan struct{})
		winner := &dialTestConn{closed: make(chan struct{})}
		start := time.Now()
		conn, err := DialValidatedIPs(ctx, "tcp", "443", ips, func(ctx context.Context, network, addr string) (net.Conn, error) {
			switch addr {
			case "[2001:db8::1]:443":
				<-ctx.Done()
				close(primaryCanceled)
				return nil, ctx.Err()
			case "192.0.2.1:443":
				return winner, nil
			default:
				return nil, errors.New("unexpected target " + addr)
			}
		})
		if err != nil || conn != winner {
			t.Fatalf("dial = %v, %v, want IPv4 connection", conn, err)
		}
		defer conn.Close()
		if got := time.Since(start); got != 300*time.Millisecond {
			t.Fatalf("IPv4 fallback took %v, want 300ms", got)
		}
		synctest.Wait()
		select {
		case <-primaryCanceled:
		default:
			t.Fatal("primary dial did not observe cancellation")
		}
	})
}

func TestDialValidatedIPsPrimaryClosesLateAlternate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		ips := []netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.1")}
		alternateStarted := make(chan struct{})
		primary := &dialTestConn{closed: make(chan struct{})}
		alternate := &dialTestConn{closed: make(chan struct{})}
		conn, err := DialValidatedIPs(ctx, "tcp", "443", ips, func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == "[2001:db8::1]:443" {
				select {
				case <-alternateStarted:
					return primary, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			close(alternateStarted)
			// Model a connection that became available as its dial was canceled.
			<-ctx.Done()
			return alternate, nil
		})
		if err != nil || conn != primary {
			t.Fatalf("dial = %v, %v, want primary connection", conn, err)
		}
		defer conn.Close()
		synctest.Wait()
		select {
		case <-alternate.closed:
		default:
			t.Fatal("canceled alternate connection was not closed")
		}
		select {
		case <-primary.closed:
			t.Fatal("winning connection was closed")
		default:
		}
	})
}

func TestDialValidatedIPsSplitsSingleFamilyDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		ips := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}
		winner := &dialTestConn{closed: make(chan struct{})}
		var attempts []string
		var deadlines []time.Duration
		conn, err := DialValidatedIPs(ctx, "tcp", "443", ips, func(ctx context.Context, network, addr string) (net.Conn, error) {
			attempts = append(attempts, addr)
			deadline, _ := ctx.Deadline()
			deadlines = append(deadlines, deadline.Sub(start))
			if addr == "192.0.2.1:443" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return winner, nil
		})
		if err != nil || conn != winner {
			t.Fatalf("dial = %v, %v, want second connection", conn, err)
		}
		defer conn.Close()
		if !slices.Equal(attempts, []string{"192.0.2.1:443", "192.0.2.2:443"}) {
			t.Fatalf("dial order = %v", attempts)
		}
		if !slices.Equal(deadlines, []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}) {
			t.Fatalf("dial deadlines = %v, want [100ms 200ms]", deadlines)
		}
	})
}

func TestDialValidatedIPsCanceledBeforeDial(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ips := []netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.1")}
	conn, err := DialValidatedIPs(ctx, "tcp", "443", ips, func(context.Context, string, string) (net.Conn, error) {
		t.Error("dial called for canceled context")
		return nil, errors.New("unexpected dial")
	})
	if conn != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("dial = %v, %v, want context.Canceled", conn, err)
	}
}

func TestUAExprParseEvaluateAndErrors(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))

	// Valid expression with alternatives, char class, repetition, RANDOM, SHUFFLE, and escaped parens.
	got, err := EvaluateUAExpr(`AptvPlayer/[1-9]\.[0-9] \(Mac|Win\) [A-F]{4}-RANDOM(6)-SHUFFLE(abc)`, rng, 512)
	if err != nil {
		// Note: unescaped | inside escaped \( \) splits the whole expression! Use unescaped grouping instead.
		t.Fatalf("unexpected error: %v", err)
	}
	if got == "" {
		t.Fatal("expected non-empty evaluated UA")
	}

	got2, err := EvaluateUAExpr(`AptvPlayer/[1-9]\.[0-9] (Mac|Win) [A-F]{4}-RANDOM(6)-SHUFFLE(abc)`, rand.New(rand.NewPCG(7, 8)), 512)
	if err != nil {
		t.Fatalf("EvaluateUAExpr grouped: %v", err)
	}
	if !strings.HasPrefix(got2, "AptvPlayer/") || (!strings.Contains(got2, " Mac ") && !strings.Contains(got2, " Win ")) {
		t.Fatalf("unexpected evaluated UA: %q", got2)
	}

	// Session stability + literal browser UA passthrough.
	sess := NewUASession()
	plain := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15"
	if HasUAExpressionSyntax(plain) {
		t.Fatalf("plain browser UA should not trigger expression syntax")
	}
	if sess.Resolve(plain) != plain {
		t.Fatalf("plain browser UA must pass through verbatim")
	}
	expr := `Kankan/[1-9]{2}/(Alpha|Beta)/[a-f]{8}`
	first := sess.Resolve(expr)
	second := sess.Resolve(expr)
	if first == expr || first != second {
		t.Fatalf("UASession must evaluate once and stay stable per session: first=%q second=%q", first, second)
	}

	// EscapeUATemplate round-trips literal browser UA cleanly.
	escaped := EscapeUATemplate(plain)
	out, err := EvaluateUAExpr(escaped, rng, 512)
	if err != nil || out != plain {
		t.Fatalf("EscapeUATemplate round-trip failed: out=%q err=%v", out, err)
	}

	// Typed error checks matching APTV Ch. 6.3.
	errCases := []struct {
		expr string
		want UAExprErrorKind
	}{
		{"(a|)", ErrUAEmptyAlternative},
		{"(|b)", ErrUAEmptyAlternative},
		{"[]", ErrUAEmptyCharacterClass},
		{"[z-a]", ErrUAInvalidCharacterRange},
		{"a{5,2}", ErrUAInvalidRepetition},
		{"{3}", ErrUAInvalidRepetition},
		{"(unclosed", ErrUAInvalidSyntax},
		{"a{300}b{300}", ErrUAOutputTooLong},
	}
	for _, tc := range errCases {
		_, err := EvaluateUAExpr(tc.expr, rand.New(rand.NewPCG(1, 2)), 512)
		var ue *UAExprError
		if !errors.As(err, &ue) || ue.Kind != tc.want {
			t.Fatalf("EvaluateUAExpr(%q) err=%v, want kind=%s", tc.expr, err, tc.want)
		}
	}
}

func startFakeSOCKS5Server(t *testing.T, wantUser, wantPass string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake socks5: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		workers.Wait()
	})
	workers.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			workers.Go(func() {
				defer conn.Close()
				stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
				defer stop()
				var hdr [2]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil || hdr[0] != 0x05 {
					return
				}
				methods := make([]byte, hdr[1])
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				if wantUser != "" || wantPass != "" {
					_, _ = conn.Write([]byte{0x05, 0x02})
					var authVer [2]byte
					if _, err := io.ReadFull(conn, authVer[:]); err != nil {
						return
					}
					ubuf := make([]byte, authVer[1])
					if _, err := io.ReadFull(conn, ubuf); err != nil {
						return
					}
					var plen [1]byte
					if _, err := io.ReadFull(conn, plen[:]); err != nil {
						return
					}
					pbuf := make([]byte, plen[0])
					if _, err := io.ReadFull(conn, pbuf); err != nil {
						return
					}
					if string(ubuf) != wantUser || string(pbuf) != wantPass {
						_, _ = conn.Write([]byte{0x01, 0x01})
						return
					}
					_, _ = conn.Write([]byte{0x01, 0x00})
				} else {
					_, _ = conn.Write([]byte{0x05, 0x00})
				}

				var reqHdr [4]byte
				if _, err := io.ReadFull(conn, reqHdr[:]); err != nil {
					return
				}
				var host string
				switch reqHdr[3] {
				case 0x01:
					var ip [4]byte
					_, _ = io.ReadFull(conn, ip[:])
					host = net.IP(ip[:]).String()
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(conn, l[:])
					dom := make([]byte, l[0])
					_, _ = io.ReadFull(conn, dom)
					host = string(dom)
				case 0x04:
					var ip [16]byte
					_, _ = io.ReadFull(conn, ip[:])
					host = net.IP(ip[:]).String()
				default:
					_, _ = conn.Write([]byte{0x05, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				var pbytes [2]byte
				_, _ = io.ReadFull(conn, pbytes[:])
				port := binary.BigEndian.Uint16(pbytes[:])

				up, err := net.DialTimeout("tcp", net.JoinHostPort(host, itoaPort(port)), 5*time.Second)
				if err != nil {
					_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer up.Close()
				stopUpstream := context.AfterFunc(ctx, func() { _ = up.Close() })
				defer stopUpstream()
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				workers.Go(func() {
					_, _ = io.Copy(up, conn)
					if tc, ok := up.(interface{ CloseWrite() error }); ok {
						_ = tc.CloseWrite()
					}
				})
				_, _ = io.Copy(conn, up)
			})
		}
	})
	return ln.Addr().String()
}

func itoaPort(p uint16) string {
	return (&url.URL{Host: net.JoinHostPort("127.0.0.1", string(rune(0)))}).Port() + formatUint16(p)
}

func formatUint16(p uint16) string {
	var b [5]byte
	i := len(b)
	for {
		i--
		b[i] = byte('0' + p%10)
		p /= 10
		if p == 0 {
			return string(b[i:])
		}
	}
}

func TestSocksBridgeAndConnectivityTester(t *testing.T) {
	// Target HTTP server.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("OK-VIA-SOCKS5"))
	}))
	defer origin.Close()

	socksAddr := startFakeSOCKS5Server(t, "alice", "secret")
	h, portStr, _ := net.SplitHostPort(socksAddr)
	var portNum int
	for _, ch := range portStr {
		portNum = portNum*10 + int(ch-'0')
	}

	// 1. Connectivity test succeeds with valid credentials and fails with wrong password.
	originAddr := strings.TrimPrefix(origin.URL, "http://")
	d, err := TestProxyConnectivity(context.Background(), "SOCKS5", h, portNum, "alice", "secret", originAddr)
	if err != nil || d <= 0 {
		t.Fatalf("TestProxyConnectivity SOCKS5 failed: d=%v err=%v", d, err)
	}
	if _, err := TestProxyConnectivity(context.Background(), "SOCKS5", h, portNum, "alice", "wrong", originAddr); err == nil {
		t.Fatal("expected wrong SOCKS5 credentials to fail")
	}

	// 2. SocksBridge proxies plain HTTP AND HTTP CONNECT cleanly to origin via SOCKS5.
	bridge := NewSocksBridge(h, uint16(portNum), "alice", "secret")
	bridgeURLStr, err := bridge.Start()
	if err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	defer bridge.Close()

	bridgeURL, _ := url.Parse(bridgeURLStr)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(bridgeURL)},
		Timeout:   5 * time.Second,
	}
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatalf("GET via SocksBridge: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "OK-VIA-SOCKS5" {
		t.Fatalf("unexpected bridged body: %q", string(body))
	}

	// 3. Test HTTP proxy connectivity via SocksBridge's CONNECT support.
	bh, bpStr, _ := net.SplitHostPort(bridge.LocalAddr())
	var bp int
	for _, ch := range bpStr {
		bp = bp*10 + int(ch-'0')
	}
	// Test direct raw CONNECT tunnel through SocksBridge.
	rawConn, err := net.DialTimeout("tcp", bridge.LocalAddr(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	_, _ = io.WriteString(rawConn, "CONNECT "+originAddr+" HTTP/1.1\r\nHost: "+originAddr+"\r\n\r\n")
	br := bufio.NewReader(rawConn)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "200") {
		_ = rawConn.Close()
		t.Fatalf("CONNECT via SocksBridge failed: line=%q err=%v", line, err)
	}
	_, _ = br.ReadString('\n') // blank line
	_, _ = io.WriteString(rawConn, "GET / HTTP/1.1\r\nHost: "+originAddr+"\r\nConnection: close\r\n\r\n")
	tunneled, _ := io.ReadAll(br)
	_ = rawConn.Close()
	if !strings.Contains(string(tunneled), "OK-VIA-SOCKS5") {
		t.Fatalf("CONNECT tunneled response mismatch: %q", string(tunneled))
	}

	if dHTTP, err := TestProxyConnectivity(context.Background(), "HTTP", bh, bp, "", "", originAddr); err != nil || dHTTP <= 0 {
		t.Fatalf("TestProxyConnectivity HTTP failed: d=%v err=%v", dHTTP, err)
	}

	// 4. Network monitor smoke check.
	st := DetectNetworkStatus()
	if st.DisplayName() == "" {
		t.Fatalf("empty network status label for %q", st)
	}
}

func TestGzipPlaylistRetryRequiresCompleteHLSToken(t *testing.T) {
	for _, tc := range []struct {
		tail string
		want bool
	}{{"UNKNOWN", false}, {"\n#EXTINF:1,", true}, {"", true}} {
		resp := FetchFullGzipHLS(func() (*http.Response, error) {
			body := io.MultiReader(strings.NewReader("#EXTM3U"), strings.NewReader(tc.tail))
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
		})
		if resp != nil {
			data, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(data) != "#EXTM3U"+tc.tail {
				t.Fatalf("replayed body = %q, %v", data, err)
			}
		}
		if (resp != nil) != tc.want {
			t.Errorf("retry accepted split #EXTM3U%q = %v, want %v", tc.tail, resp != nil, tc.want)
		}
	}
}

func TestNetworkStatusFromSnapshots(t *testing.T) {
	addr := func(raw string) netip.Addr {
		t.Helper()
		a, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("ParseAddr(%q): %v", raw, err)
		}
		return a
	}
	up := net.FlagUp | net.FlagMulticast
	iface := func(name string, flags net.Flags, addrs ...string) networkInterfaceSnapshot {
		snapshot := networkInterfaceSnapshot{Name: name, Flags: flags}
		for _, raw := range addrs {
			snapshot.Addrs = append(snapshot.Addrs, addr(raw))
		}
		return snapshot
	}
	cases := []struct {
		name   string
		ifaces []networkInterfaceSnapshot
		want   NetworkStatus
	}{
		{"no interfaces", nil, StatusOffline},
		{"down interface", []networkInterfaceSnapshot{iface("en0", net.FlagMulticast, "192.168.1.20")}, StatusOffline},
		{"loopback interface", []networkInterfaceSnapshot{iface("lo0", net.FlagUp|net.FlagLoopback, "127.0.0.1", "::1")}, StatusOffline},
		{"ipv4 only", []networkInterfaceSnapshot{iface("en0", up, "192.168.1.20", "fe80::1")}, StatusIPv4Only},
		{"dual stack", []networkInterfaceSnapshot{iface("en0", up, "192.168.1.20", "2001:db8::1")}, StatusDualStack},
		{"public ipv6 only", []networkInterfaceSnapshot{iface("en0", up, "2606:4700::1")}, StatusIPv6Only},
		{"ula only is not connectivity", []networkInterfaceSnapshot{iface("en0", up, "fd12:3456::1")}, StatusOffline},
		{"ula does not add ipv6 to ipv4", []networkInterfaceSnapshot{iface("en0", up, "192.168.1.20", "fc00::1")}, StatusIPv4Only},
		{"docker0 ignored", []networkInterfaceSnapshot{iface("docker0", up, "172.17.0.2", "fd00::1")}, StatusOffline},
		{"br- ignored", []networkInterfaceSnapshot{iface("br-3f2a", up, "172.18.0.1")}, StatusOffline},
		{"veth ignored", []networkInterfaceSnapshot{iface("veth12ab", up, "10.0.0.2")}, StatusOffline},
		{"vmnet ignored", []networkInterfaceSnapshot{iface("vmnet8", up, "192.168.64.1")}, StatusOffline},
		{"vboxnet ignored", []networkInterfaceSnapshot{iface("vboxnet0", up, "192.168.56.1")}, StatusOffline},
		{"virbr ignored", []networkInterfaceSnapshot{iface("virbr0", up, "192.168.122.1")}, StatusOffline},
		{"awdl and llw ignored", []networkInterfaceSnapshot{iface("awdl0", up, "fe80::1234"), iface("llw0", up, "fe80::5678")}, StatusOffline},
		{"vEthernet ignored", []networkInterfaceSnapshot{iface("vEthernet (WSL)", up, "172.20.0.1")}, StatusOffline},
		{"multicast ignored", []networkInterfaceSnapshot{iface("en0", up, "239.1.2.3")}, StatusOffline},
		{"link local ignored", []networkInterfaceSnapshot{iface("en0", up, "169.254.7.9", "fe80::1")}, StatusOffline},
		{"ipv4 mapped ipv6 counted as ipv4", []networkInterfaceSnapshot{iface("en0", up, "::ffff:192.168.1.9")}, StatusIPv4Only},
		{"vpn tunnel counts", []networkInterfaceSnapshot{iface("utun3", up, "10.8.0.2")}, StatusIPv4Only},
		{"host bridge does not hide real link", []networkInterfaceSnapshot{
			iface("docker0", up, "172.17.0.2"),
			iface("en0", up, "192.168.1.20"),
		}, StatusIPv4Only},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := networkStatusFromSnapshots(tc.ifaces); got != tc.want {
				t.Fatalf("networkStatusFromSnapshots = %q, want %q", got, tc.want)
			}
		})
	}
}
