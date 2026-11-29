package netx

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/MoeForge/moego/base64"
)

// stripHostBrackets trims surrounding whitespace and a single matching pair of IPv6 literal
// brackets (e.g. "[::1]" -> "::1") so callers can safely pass the result to net.JoinHostPort
// or tls.Config.ServerName without double-bracketing.
func stripHostBrackets(host string) string {
	h := strings.TrimSpace(host)
	if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
		return h[1 : len(h)-1]
	}
	return h
}

// SocksBridge is a local HTTP-to-SOCKS5 proxy bridge matching APTV's SocksHttpProxyBridge (Ch. 6.4.3).
// It exposes a local HTTP proxy listener on 127.0.0.1:<ephemeralPort> that tunnels both HTTP CONNECT
// (HTTPS / AVPlayer / FFmpeg) and plain HTTP requests over RFC 1928/1929 SOCKS5.
type SocksBridge struct {
	loopbackProxy
	socksAddr string
	username  string
	password  string
	dialFunc  func(ctx context.Context, network, addr string) (net.Conn, error)
}

type loopbackProxy struct {
	mu     sync.Mutex
	ln     net.Listener
	cancel context.CancelFunc
	conns  map[net.Conn]struct{}
}

// NewSocksBridge creates a local HTTP proxy bridge forwarding to socksHost:socksPort.
func NewSocksBridge(socksHost string, socksPort uint16, username, password string) *SocksBridge {
	return &SocksBridge{
		socksAddr: net.JoinHostPort(stripHostBrackets(socksHost), strconv.Itoa(int(socksPort))),
		username:  username,
		password:  password,
	}
}

// Start binds 127.0.0.1:0 and starts accepting local HTTP proxy connections.
func (b *SocksBridge) Start() (string, error) {
	addr, err := b.start(b.handleClient)
	if err != nil {
		return "", fmt.Errorf("SocksHttpProxyBridge listener failed: %w", err)
	}
	return addr, nil
}

func (b *loopbackProxy) start(handleClient func(context.Context, net.Conn)) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ln != nil {
		return "http://" + b.ln.Addr().String(), nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	b.ln = ln
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.conns = make(map[net.Conn]struct{})
	go b.acceptLoop(ctx, ln, handleClient)
	return "http://" + ln.Addr().String(), nil
}

// LocalAddr returns the local host:port of the running bridge, or "".
func (b *loopbackProxy) LocalAddr() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ln == nil {
		return ""
	}
	return b.ln.Addr().String()
}

// Close stops the listener and tears down all active bridged connections cleanly.
func (b *loopbackProxy) Close() error {
	b.mu.Lock()
	if b.cancel != nil {
		b.cancel()
		b.cancel = nil
	}
	ln := b.ln
	b.ln = nil
	active := make([]net.Conn, 0, len(b.conns))
	for c := range b.conns {
		active = append(active, c)
	}
	clear(b.conns)
	b.mu.Unlock()

	for _, c := range active {
		_ = c.Close()
	}
	if ln != nil {
		return ln.Close()
	}
	return nil
}

func (b *loopbackProxy) trackConn(ctx context.Context, c net.Conn) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	b.conns[c] = struct{}{}
	return nil
}

func (b *loopbackProxy) untrackConn(c net.Conn) {
	b.mu.Lock()
	delete(b.conns, c)
	b.mu.Unlock()
}

func (b *loopbackProxy) acceptLoop(ctx context.Context, ln net.Listener, handleClient func(context.Context, net.Conn)) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		if err := b.trackConn(ctx, conn); err != nil {
			_ = conn.Close()
			return
		}
		go func() {
			defer func() {
				b.untrackConn(conn)
				_ = conn.Close()
			}()
			handleClient(ctx, conn)
		}()
	}
}

func (b *SocksBridge) handleClient(lifetime context.Context, client net.Conn) {
	_ = client.SetReadDeadline(time.Now().Add(15 * time.Second))
	limiter := newProxyBridgeHeaderLimiter(client, proxyBridgeMaxHeaderBytes)
	br := bufio.NewReader(limiter)
	req, err := http.ReadRequest(br)
	if err != nil {
		if limiter.exceeded || errors.Is(err, errProxyBridgeHeaderTooLarge) {
			proxyBridgeWriteStatus(client, "431 Request Header Fields Too Large")
		}
		return
	}
	limiter.unlimited = true
	_ = client.SetReadDeadline(time.Time{})

	ctx, cancel := context.WithTimeout(lifetime, 15*time.Second)
	defer cancel()

	if req.Method == http.MethodConnect {
		target := strings.TrimSpace(req.Host)
		if target == "" && req.URL != nil {
			target = strings.TrimSpace(req.URL.Host)
		}
		if stripHostBrackets(target) == "" {
			proxyBridgeWriteStatus(client, "400 Bad Request")
			return
		}
		if _, _, splitErr := net.SplitHostPort(target); splitErr != nil {
			target = net.JoinHostPort(stripHostBrackets(target), "443")
		}
		up, err := b.dialSOCKS5(ctx, target)
		if err != nil {
			_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain; charset=utf-8\r\nConnection: close\r\n\r\n"+err.Error())
			return
		}
		defer func() {
			b.untrackConn(up)
			_ = up.Close()
		}()
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		proxyBridgeRelayTunnel(client, br, up, up)
		return
	}

	// Plain HTTP proxy forwarding (e.g. FFmpeg http_proxy=http://127.0.0.1:<port> for http:// streams).
	if req.URL == nil || strings.TrimSpace(req.URL.Host) == "" {
		_, _ = io.WriteString(client, "HTTP/1.1 405 Method Not Allowed\r\nConnection: close\r\n\r\n")
		return
	}
	target := strings.TrimSpace(req.URL.Host)
	if _, _, splitErr := net.SplitHostPort(target); splitErr != nil {
		port := "80"
		if strings.EqualFold(req.URL.Scheme, "https") {
			port = "443"
		}
		target = net.JoinHostPort(stripHostBrackets(target), port)
	}
	up, err := b.dialSOCKS5(ctx, target)
	if err != nil {
		_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain; charset=utf-8\r\nConnection: close\r\n\r\n"+err.Error())
		return
	}
	defer func() {
		b.untrackConn(up)
		_ = up.Close()
	}()

	// Rewrite proxy-form request URI to origin-form before writing upstream.
	// The bridge serves exactly one request per local connection, so ask the
	// origin to close its side too: a keep-alive upstream would otherwise leave
	// this handler blocked in io.Copy after the finite response was delivered.
	req.RequestURI = ""
	req.Close = true
	stripProxyHeaders(req.Header)
	proxyBridgeRemoveHopByHop(req.Header)
	// A client that waits for "100 Continue" before sending its body would otherwise stall
	// the upstream write below, so answer the expectation locally and keep it off the wire,
	// mirroring DynamicProxyBridge.
	if proxyBridgeHasToken(req.Header, "Expect", "100-continue") {
		req.Header.Del("Expect")
		if req.Body != nil && req.Body != http.NoBody {
			if _, err := io.WriteString(client, "HTTP/1.1 100 Continue\r\n\r\n"); err != nil {
				return
			}
		}
	}
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = &proxyBridgeIdleBody{ReadCloser: req.Body, conn: client, timeout: proxyBridgeRequestBodyIdleTimeout}
		_ = client.SetReadDeadline(time.Now().Add(proxyBridgeRequestBodyIdleTimeout))
	}
	requestWriter := &proxyBridgeDeadlineWriter{Conn: up, timeout: proxyBridgeUpstreamTimeout}
	err = req.Write(requestWriter)
	_ = client.SetReadDeadline(time.Time{})
	_ = up.SetWriteDeadline(time.Time{})
	if err != nil {
		writeProxyBadGateway(client)
		return
	}
	stopWatching := proxyBridgeWatchClient(client, up)
	defer stopWatching()
	_ = up.SetReadDeadline(time.Now().Add(proxyBridgeResponseBodyIdleTimeout))
	idleUp := &proxyBridgeIdleBody{ReadCloser: io.NopCloser(up), conn: up, timeout: proxyBridgeResponseBodyIdleTimeout}
	respWriter := &proxyBridgeDeadlineWriter{Conn: client, timeout: proxyBridgeUpstreamTimeout}
	_, _ = netxCopyBuffer(respWriter, idleUp)
	_ = up.SetReadDeadline(time.Time{})
	_ = client.SetWriteDeadline(time.Time{})
}

func (b *SocksBridge) dialSOCKS5(ctx context.Context, targetAddr string) (net.Conn, error) {
	dial := b.dialFunc
	if dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second}
		dial = d.DialContext
	}
	var upstream net.Conn
	trackedDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if err := b.trackConn(ctx, conn); err != nil {
			_ = conn.Close()
			return nil, err
		}
		upstream = conn
		return conn, nil
	}
	conn, err := DialSOCKS5(ctx, trackedDial, b.socksAddr, b.username, b.password, targetAddr)
	if err != nil && upstream != nil {
		b.untrackConn(upstream)
	}
	return conn, err
}

// DialSOCKS5 performs an RFC 1928 / RFC 1929 SOCKS5 handshake to targetAddr with APTV-localized error reporting.
func DialSOCKS5(
	ctx context.Context,
	dial func(ctx context.Context, network, addr string) (net.Conn, error),
	socksAddr, username, password, targetAddr string,
) (net.Conn, error) {
	if dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second}
		dial = d.DialContext
	}
	conn, err := dial(ctx, "tcp", socksAddr)
	if err != nil {
		return nil, fmt.Errorf("连接 SOCKS5 代理失败：%w", err)
	}
	stopWatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopWatch()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	// 1. Greeting: VER=0x05, NMETHODS, METHODS.
	var greeting []byte
	if username != "" || password != "" {
		greeting = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greeting = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greeting); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS 握手失败：%w", err)
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		_ = conn.Close()
		return nil, errors.New("SOCKS 响应异常")
	}
	if methodResp[0] != 0x05 {
		_ = conn.Close()
		return nil, errors.New("SOCKS 握手失败（非 SOCKS5 服务器？）")
	}
	switch methodResp[1] {
	case 0x00:
		// No authentication required.
	case 0x02:
		if username == "" && password == "" {
			_ = conn.Close()
			return nil, errors.New("SOCKS 认证失败（用户名或密码错误）")
		}
		if len(username) > 255 || len(password) > 255 {
			_ = conn.Close()
			return nil, errors.New("SOCKS 认证失败（用户名或密码过长）")
		}
		auth := make([]byte, 0, 3+len(username)+len(password))
		auth = append(auth, 0x01, byte(len(username)))
		auth = append(auth, username...)
		auth = append(auth, byte(len(password)))
		auth = append(auth, password...)
		if _, err := conn.Write(auth); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SOCKS 认证失败：%w", err)
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			_ = conn.Close()
			return nil, errors.New("SOCKS 响应异常")
		}
		if authResp[1] != 0x00 {
			_ = conn.Close()
			return nil, errors.New("SOCKS 认证失败（用户名或密码错误）")
		}
	default:
		_ = conn.Close()
		return nil, errors.New("SOCKS 不支持的认证方式")
	}

	// 2. CONNECT command (prefer ATYP=0x03 domain to avoid local DNS leak).
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil || host == "" {
		_ = conn.Close()
		return nil, fmt.Errorf("无效目标地址：%s", targetAddr)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum <= 0 || portNum > 65535 {
		_ = conn.Close()
		return nil, fmt.Errorf("无效目标端口：%s", portStr)
	}
	reqBuf := make([]byte, 0, 7+len(host))
	reqBuf = append(reqBuf, 0x05, 0x01, 0x00)
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		// IPv4-mapped IPv6 targets travel as ATYP 0x01; some SOCKS servers
		// reject the 16-byte mapped form under ATYP 0x04.
		addr = addr.Unmap()
		if addr.Is4() {
			ip4 := addr.As4()
			reqBuf = append(reqBuf, 0x01)
			reqBuf = append(reqBuf, ip4[:]...)
		} else {
			ip6 := addr.As16()
			reqBuf = append(reqBuf, 0x04)
			reqBuf = append(reqBuf, ip6[:]...)
		}
	} else {
		if len(host) > 255 {
			_ = conn.Close()
			return nil, errors.New("目标域名过长")
		}
		reqBuf = append(reqBuf, 0x03, byte(len(host)))
		reqBuf = append(reqBuf, host...)
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], uint16(portNum))
	reqBuf = append(reqBuf, portBytes[:]...)

	if _, err := conn.Write(reqBuf); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS 连接请求发送失败：%w", err)
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		_ = conn.Close()
		return nil, errors.New("SOCKS 响应异常")
	}
	if hdr[0] != 0x05 {
		_ = conn.Close()
		return nil, errors.New("SOCKS 响应异常")
	}
	if hdr[1] != 0x00 {
		_ = conn.Close()
		return nil, socksReplyError(hdr[1])
	}
	// Consume BND.ADDR + BND.PORT.
	var addrLen int
	switch hdr[3] {
	case 0x01:
		addrLen = 4
	case 0x04:
		addrLen = 16
	case 0x03:
		var lb [1]byte
		if _, err := io.ReadFull(conn, lb[:]); err != nil {
			_ = conn.Close()
			return nil, errors.New("SOCKS 响应异常")
		}
		addrLen = int(lb[0])
	default:
		_ = conn.Close()
		return nil, errors.New("SOCKS 不支持的地址类型")
	}
	discard := make([]byte, addrLen+2)
	if _, err := io.ReadFull(conn, discard); err != nil {
		_ = conn.Close()
		return nil, errors.New("SOCKS 响应异常")
	}
	_ = conn.SetDeadline(time.Time{})
	stopWatch()
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func socksReplyError(rep byte) error {
	switch rep {
	case 0x02:
		return errors.New("SOCKS 连接不被规则允许")
	case 0x03:
		return errors.New("SOCKS 网络不可达")
	case 0x04:
		return errors.New("SOCKS 主机不可达")
	case 0x05:
		return errors.New("SOCKS 连接被拒绝")
	case 0x06:
		return errors.New("SOCKS TTL 超时")
	case 0x07:
		return errors.New("SOCKS 不支持的命令")
	case 0x08:
		return errors.New("SOCKS 不支持的地址类型")
	default:
		return fmt.Errorf("SOCKS 连接失败（代码 %d）", rep)
	}
}

// TestProxyConnectivity probes an HTTP or SOCKS5 proxy by tunneling CONNECT to targetAddr
// (default "www.apple.com:443" per APTV Ch. 6.4.4) and returning the measured round-trip duration.
func TestProxyConnectivity(
	ctx context.Context,
	proxyType, host string,
	port int,
	username, password, targetAddr string,
) (time.Duration, error) {
	cleanHost := stripHostBrackets(host)
	if cleanHost == "" || port <= 0 || port > 65535 {
		return 0, errors.New("代理地址或端口无效")
	}
	targetAddr = strings.TrimSpace(targetAddr)
	if targetAddr == "" {
		targetAddr = "www.apple.com:443"
	} else {
		if strings.IndexFunc(targetAddr, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
			return 0, fmt.Errorf("无效目标地址：%s", targetAddr)
		}
		if _, _, splitErr := net.SplitHostPort(targetAddr); splitErr != nil {
			targetAddr = net.JoinHostPort(stripHostBrackets(targetAddr), "443")
		}
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
	}
	proxyAddr := net.JoinHostPort(cleanHost, strconv.Itoa(port))
	start := time.Now()

	switch strings.ToUpper(strings.TrimSpace(proxyType)) {
	case "SOCKS5", "SOCKS5H":
		conn, err := DialSOCKS5(ctx, nil, proxyAddr, username, password, targetAddr)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return 0, errors.New("连接超时")
			}
			return 0, err
		}
		_ = conn.Close()
		return time.Since(start), nil
	case "HTTP", "HTTPS":
		d := &net.Dialer{Timeout: 8 * time.Second}
		rawConn, err := d.DialContext(ctx, "tcp", proxyAddr)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return 0, errors.New("连接超时")
			}
			return 0, fmt.Errorf("无法连接 %s 代理：%w", strings.ToUpper(strings.TrimSpace(proxyType)), err)
		}
		var conn net.Conn = rawConn
		if strings.EqualFold(strings.TrimSpace(proxyType), "HTTPS") {
			tlsConn := tls.Client(rawConn, &tls.Config{
				ServerName: cleanHost,
				MinVersion: tls.VersionTLS12,
				RootCAs:    proxyBridgeDefaultTLSRootCAs,
			})
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = rawConn.Close()
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return 0, errors.New("连接超时")
				}
				return 0, fmt.Errorf("HTTPS 代理 TLS 握手失败：%w", err)
			}
			conn = tlsConn
		}
		defer conn.Close()
		stopWatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stopWatch()
		if dl, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(dl)
		}
		var req strings.Builder
		fmt.Fprintf(&req, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetAddr, targetAddr)
		if username != "" || password != "" {
			cred := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
			fmt.Fprintf(&req, "Proxy-Authorization: Basic %s\r\n", cred)
		}
		req.WriteString("Connection: close\r\n\r\n")
		if _, err := io.WriteString(conn, req.String()); err != nil {
			return 0, fmt.Errorf("发送 CONNECT 请求失败：%w", err)
		}
		// Bound the status line so an adversarial proxy cannot make the tester buffer an
		// unbounded response line (8 KiB is far beyond any legitimate HTTP status line).
		br := bufio.NewReader(io.LimitReader(conn, 8<<10))
		statusLine, err := br.ReadString('\n')
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return 0, errors.New("连接超时")
			}
			return 0, fmt.Errorf("读取代理响应失败：%w", err)
		}
		fields := strings.Fields(statusLine)
		if len(fields) < 2 || !strings.HasPrefix(fields[1], "2") {
			return 0, fmt.Errorf("HTTP 代理拒绝连接：%s", strings.TrimSpace(statusLine))
		}
		return time.Since(start), nil
	default:
		return 0, fmt.Errorf("不支持的代理协议：%s", proxyType)
	}
}
