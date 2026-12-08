package subtitle

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// asrTunnelRequestContextKey carries the cancellation-bearing request context
// through net/http's dial-context detaching.
type asrTunnelRequestContextKey struct{}

// asrTunnelRequestContext returns the live request context carried by the
// dial context when present. A direct dial (tests, custom callers) falls back
// to the dial context itself.
func asrTunnelRequestContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if requestCtx, ok := ctx.Value(asrTunnelRequestContextKey{}).(context.Context); ok && requestCtx != nil {
		return requestCtx
	}
	return ctx
}

// asrProxyTunnelTimeout bounds proxy dial, CONNECT and TLS setup when the
// request context carries no deadline. It is a variable so tests can shorten
// the tunnel setup window deterministically.
var asrProxyTunnelTimeout = 30 * time.Second

// asrTunnelDeadline bounds a proxy handshake. The tunnel timeout always applies;
// a caller deadline only shortens it. A longer caller deadline must not keep an
// unanswered CONNECT (or SOCKS5 handshake) alive past the tunnel timeout.
func asrTunnelDeadline(ctx context.Context, now time.Time) time.Time {
	deadline := now.Add(asrProxyTunnelTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	return deadline
}

// pinnedProxyTunnelConfig configures one pinned HTTP CONNECT or SOCKS5 tunnel
// established to a locally validated numeric IP address.
type pinnedProxyTunnelConfig struct {
	base            *http.Transport
	proxy           *url.URL
	host            string
	ip              netip.Addr
	port            string
	useTLS          bool
	errorLabel      string // e.g. "模型下载" or "字幕服务"
	invalidHeaderEr error  // returned when a CONNECT header contains CR/LF
}

// dialPinnedProxyTunnel establishes one proxy tunnel (HTTP CONNECT or SOCKS5,
// including RFC 1929 SOCKS5 username/password authentication) to the validated
// numeric destination and, when useTLS is true, layers origin TLS on top with
// the original hostname as ServerName. No proxy ever receives a hostname: DNS
// is resolved and validated locally before calling this helper.
//
// A single setup deadline bounds the proxy TCP dial, CONNECT/SOCKS5 negotiation
// and both TLS handshakes; it is derived from the live request context (which
// net/http detaches before calling DialContext/DialTLSContext) and the tunnel
// timeout. The setup cancellation hook is removed once the handshake completes
// so an idle keep-alive connection is not tied to the request that opened it.
func dialPinnedProxyTunnel(dialCtx context.Context, cfg pinnedProxyTunnelConfig) (net.Conn, error) {
	requestCtx := asrTunnelRequestContext(dialCtx)
	setupDeadline := asrTunnelDeadline(requestCtx, time.Now())
	setupCtx, cancelSetup := context.WithDeadline(requestCtx, setupDeadline)
	defer cancelSetup()

	proxyScheme := strings.ToLower(cfg.proxy.Scheme)
	switch proxyScheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("%s代理协议不受支持：%q", cfg.errorLabel, cfg.proxy.Scheme)
	}

	proxyPort := cfg.proxy.Port()
	if proxyPort == "" {
		switch proxyScheme {
		case "https":
			proxyPort = "443"
		case "http":
			proxyPort = "80"
		default:
			proxyPort = "1080"
		}
	}
	proxyAddr := net.JoinHostPort(cfg.proxy.Hostname(), proxyPort)
	dial := cfg.base.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	raw, err := dial(setupCtx, "tcp", proxyAddr)
	if err != nil {
		return nil, err
	}
	conn := net.Conn(raw)
	_ = raw.SetDeadline(setupDeadline)
	// Raw I/O (CONNECT request/response, SOCKS5 negotiation) has no context
	// hook of its own. Cancellation or the setup deadline closes the socket
	// immediately instead of leaving an unanswered handshake open.
	stop := context.AfterFunc(setupCtx, func() {
		_ = raw.SetDeadline(time.Now())
		_ = raw.Close()
	})
	fail := func(err error) (net.Conn, error) {
		stop()
		_ = raw.Close()
		return nil, err
	}

	if proxyScheme == "https" {
		// Outer TLS belongs to the proxy and is verified against the proxy's
		// own hostname, never the origin's.
		proxyTLS := cloneASRTLSConfig(cfg.base.TLSClientConfig, cfg.proxy.Hostname())
		tlsProxy := tls.Client(raw, proxyTLS)
		if err := tlsProxy.HandshakeContext(setupCtx); err != nil {
			return fail(fmt.Errorf("%s代理 TLS 握手失败：%w", cfg.errorLabel, err))
		}
		conn = tlsProxy
	}

	target := net.JoinHostPort(cfg.ip.String(), cfg.port)
	if proxyScheme == "socks5" || proxyScheme == "socks5h" {
		if err := asrSOCKS5Tunnel(conn, cfg.proxy, cfg.ip, cfg.port); err != nil {
			return fail(err)
		}
	} else {
		headers := make(http.Header)
		if cfg.base.GetProxyConnectHeader != nil {
			// Same semantics as net/http: a dynamic header source replaces the
			// static ProxyConnectHeader and runs with the setup-bounded context.
			// It receives the logical origin authority, while the CONNECT line
			// below still carries the locally validated numeric address.
			connectHeaders, hErr := cfg.base.GetProxyConnectHeader(setupCtx, cfg.proxy, net.JoinHostPort(cfg.host, cfg.port))
			if hErr != nil {
				return fail(fmt.Errorf("%s代理请求头生成失败：%w", cfg.errorLabel, hErr))
			}
			for key, values := range connectHeaders {
				headers[key] = append([]string(nil), values...)
			}
		} else {
			for key, values := range cfg.base.ProxyConnectHeader {
				headers[key] = append([]string(nil), values...)
			}
		}
		if cfg.proxy.User != nil {
			username := cfg.proxy.User.Username()
			password, _ := cfg.proxy.User.Password()
			credentials := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
			headers.Set("Proxy-Authorization", "Basic "+credentials)
		}
		var request strings.Builder
		fmt.Fprintf(&request, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
		for key, values := range headers {
			for _, value := range values {
				if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(value, "\r\n") {
					return fail(cfg.invalidHeaderEr)
				}
				fmt.Fprintf(&request, "%s: %s\r\n", key, value)
			}
		}
		request.WriteString("\r\n")
		if _, err := io.WriteString(conn, request.String()); err != nil {
			return fail(err)
		}
		// Bound the CONNECT answer with the 64 KiB head budget; the limiter
		// turns pass-through once the final 2xx head is accepted so the origin
		// TLS handshake and body stream without bound.
		reader, err := asrReadProxyConnectResponse(conn)
		if err != nil {
			return fail(err)
		}
		if reader.Buffered() > 0 {
			// Keep bytes the proxy already sent after the CONNECT response.
			conn = &asrBufferedConn{Conn: conn, reader: reader}
		}
	}

	if !cfg.useTLS {
		stop()
		_ = conn.SetDeadline(time.Time{})
		return conn, nil
	}

	// Inner TLS belongs to the origin and is verified against the original
	// hostname even though CONNECT went to the validated IP.
	originTLS := cloneASRTLSConfig(cfg.base.TLSClientConfig, cfg.host)
	tlsOrigin := tls.Client(conn, originTLS)
	if err := tlsOrigin.HandshakeContext(setupCtx); err != nil {
		return fail(fmt.Errorf("%s TLS 握手失败：%w", cfg.errorLabel, err))
	}
	// The handshake is complete: cancellation from here on belongs to the
	// caller's request lifecycle, not to the tunnel setup.
	stop()
	_ = tlsOrigin.SetDeadline(time.Time{})
	return tlsOrigin, nil
}

// asrProxyConnectHeaderLimit caps the bytes read while parsing a proxy's
// answer to CONNECT, matching the netx proxy bridge header budget. Once the
// final response head is accepted the limiter becomes pass-through so the
// origin TLS handshake and the HTTP body stream without bound.
const asrProxyConnectHeaderLimit = 64 << 10

// asrProxyConnectInterimLimit bounds the 1xx interim responses a proxy may send
// before its final CONNECT answer. A proxy that streams 1xx forever therefore
// fails closed instead of looping.
const asrProxyConnectInterimLimit = 16

// errASRProxyConnectHeaderTooLarge reports a proxy answer whose header section
// exceeds asrProxyConnectHeaderLimit while a tunnel is being established.
var errASRProxyConnectHeaderTooLarge = errors.New("模型下载代理 CONNECT 响应头超过 64 KiB 上限")

// asrProxyHeaderLimiter caps bytes read while parsing an HTTP response head and
// then switches to pass-through mode so tunnel bytes stream without bound. It
// mirrors netx.proxyBridgeHeaderLimiter for the pinned ASR download tunnel.
type asrProxyHeaderLimiter struct {
	r         io.Reader
	remaining int64
	unlimited bool
	exceeded  bool
}

func newASRProxyHeaderLimiter(r io.Reader, limit int64) *asrProxyHeaderLimiter {
	return &asrProxyHeaderLimiter{r: r, remaining: limit}
}

func (l *asrProxyHeaderLimiter) Read(p []byte) (int, error) {
	if l.unlimited || l.remaining < 0 {
		return l.r.Read(p)
	}
	if l.remaining == 0 {
		l.exceeded = true
		return 0, errASRProxyConnectHeaderTooLarge
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

// asrReadProxyConnectResponse reads the proxy's answer to CONNECT through a
// bounded header limiter and returns the reader so the caller can preserve
// tunnel bytes the proxy already sent. The limiter turns pass-through before
// returning: capping reads after the head would truncate the origin TLS
// handshake when the response prefix had to be buffered.
func asrReadProxyConnectResponse(conn net.Conn) (*bufio.Reader, error) {
	limiter := newASRProxyHeaderLimiter(conn, asrProxyConnectHeaderLimit)
	reader := bufio.NewReader(limiter)
	if err := asrProxyConnectResponse(reader); err != nil {
		if limiter.exceeded {
			return nil, errASRProxyConnectHeaderTooLarge
		}
		return nil, err
	}
	limiter.unlimited = true
	return reader, nil
}

// asrProxyConnectResponse reads the proxy's answer to CONNECT. A rejected
// answer is returned before its body is touched: a proxy may declare a
// Content-Length and keep the socket open without sending it, and draining
// that body would block until the tunnel setup deadline, consuming the window
// in which the next validated IP candidate should be tried. The caller closes
// the raw socket on error, which discards the unread response.
//
// Per RFC 9110 §9.3.6, any 2xx CONNECT response immediately switches to tunnel
// mode after its header section and any Content-Length or Transfer-Encoding
// header must be ignored. Calling response.Body.Close() on a 2xx response that
// mistakenly carries a positive Content-Length would drain declared body bytes
// from reader and either stall until the deadline or consume buffered tunnel
// handshake bytes, so return directly with reader intact.
//
// 1xx interim responses (for example "100 Continue") are permitted before the
// final answer, up to asrProxyConnectInterimLimit. A 101 is not interim here:
// CONNECT has no protocol switch, so it is rejected like any non-2xx status.
func asrProxyConnectResponse(reader *bufio.Reader) error {
	for interim := 0; ; interim++ {
		response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
		if err != nil {
			return fmt.Errorf("模型下载代理 CONNECT 失败：%w", err)
		}
		if response.StatusCode >= 100 && response.StatusCode < 200 && response.StatusCode != http.StatusSwitchingProtocols {
			// A 1xx response has no body; Close releases the response and keeps
			// the reader positioned at the next response head.
			_ = response.Body.Close()
			if interim >= asrProxyConnectInterimLimit {
				return fmt.Errorf("模型下载代理 CONNECT 失败：1xx 临时响应超过 %d 条", asrProxyConnectInterimLimit)
			}
			continue
		}
		if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
			return fmt.Errorf("模型下载代理 CONNECT 失败：HTTP %d", response.StatusCode)
		}
		return nil
	}
}

// asrSOCKS5Tunnel performs an RFC 1928 CONNECT against a SOCKS5 proxy, with
// RFC 1929 username/password authentication when the proxy URL carries
// credentials. The destination is always the already validated numeric
// address: a DOMAINNAME request is never sent, so the proxy cannot resolve the
// origin to a different (private) address.
func asrSOCKS5Tunnel(conn net.Conn, proxy *url.URL, ip netip.Addr, port string) error {
	const (
		socksVersion   = 0x05
		authNone       = 0x00
		authUserPass   = 0x02
		authNoAccept   = 0xff
		cmdConnect     = 0x01
		atypIPv4       = 0x01
		atypIPv6       = 0x04
		authVersion    = 0x01
		maxCredentials = 255
	)
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNumber == 0 {
		return fmt.Errorf("模型下载代理端口无效：%q", port)
	}
	username, password := "", ""
	hasAuth := proxy.User != nil
	if hasAuth {
		username = proxy.User.Username()
		password, _ = proxy.User.Password()
		if len(username) > maxCredentials || len(password) > maxCredentials {
			return errors.New("模型下载 SOCKS5 代理凭据过长")
		}
	}
	greeting := []byte{socksVersion, 0x01, authNone}
	if hasAuth {
		greeting = []byte{socksVersion, 0x02, authNone, authUserPass}
	}
	if _, err := conn.Write(greeting); err != nil {
		return fmt.Errorf("模型下载 SOCKS5 握手失败：%w", err)
	}
	var choice [2]byte
	if _, err := io.ReadFull(conn, choice[:]); err != nil {
		return fmt.Errorf("模型下载 SOCKS5 握手失败：%w", err)
	}
	if choice[0] != socksVersion {
		return fmt.Errorf("模型下载 SOCKS5 代理版本不受支持：%d", choice[0])
	}
	switch choice[1] {
	case authNone:
	case authUserPass:
		if !hasAuth {
			return errors.New("模型下载 SOCKS5 代理要求认证，但代理地址未配置凭据")
		}
		auth := []byte{authVersion, byte(len(username))}
		auth = append(auth, username...)
		auth = append(auth, byte(len(password)))
		auth = append(auth, password...)
		if _, err := conn.Write(auth); err != nil {
			return fmt.Errorf("模型下载 SOCKS5 认证失败：%w", err)
		}
		var result [2]byte
		if _, err := io.ReadFull(conn, result[:]); err != nil {
			return fmt.Errorf("模型下载 SOCKS5 认证失败：%w", err)
		}
		// RFC 1929 §2: the subnegotiation reply must carry VER=0x01. Checking
		// only the status byte would accept a non-conforming 0x00 0x00 reply
		// and proceed to CONNECT.
		if result[0] != authVersion {
			return fmt.Errorf("模型下载 SOCKS5 认证应答版本不受支持：%d", result[0])
		}
		if result[1] != 0x00 {
			return errors.New("模型下载 SOCKS5 代理认证被拒绝")
		}
	case authNoAccept:
		return errors.New("模型下载 SOCKS5 代理不接受所支持的认证方式")
	default:
		return fmt.Errorf("模型下载 SOCKS5 代理选择了不支持的认证方式：%d", choice[1])
	}
	var address []byte
	if ip.Is4() {
		address = append([]byte{atypIPv4}, ip.AsSlice()...)
	} else if ip.Is6() {
		address = append([]byte{atypIPv6}, ip.AsSlice()...)
	} else {
		return errors.New("模型下载 SOCKS5 目标地址无效")
	}
	request := []byte{socksVersion, cmdConnect, 0x00}
	request = append(request, address...)
	request = append(request, byte(portNumber>>8), byte(portNumber))
	if _, err := conn.Write(request); err != nil {
		return fmt.Errorf("模型下载 SOCKS5 CONNECT 失败：%w", err)
	}
	// VER, REP, RSV, ATYP, BND.ADDR, BND.PORT
	var reply [4]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return fmt.Errorf("模型下载 SOCKS5 CONNECT 失败：%w", err)
	}
	if reply[0] != socksVersion {
		return fmt.Errorf("模型下载 SOCKS5 代理应答版本不受支持：%d", reply[0])
	}
	if reply[1] != 0x00 {
		return fmt.Errorf("模型下载 SOCKS5 CONNECT 被拒绝：代码 %d", reply[1])
	}
	addressLength := 0
	switch reply[3] {
	case atypIPv4:
		addressLength = net.IPv4len
	case atypIPv6:
		addressLength = net.IPv6len
	case 0x03:
		var domainLength [1]byte
		if _, err := io.ReadFull(conn, domainLength[:]); err != nil {
			return fmt.Errorf("模型下载 SOCKS5 CONNECT 失败：%w", err)
		}
		addressLength = int(domainLength[0])
	default:
		return fmt.Errorf("模型下载 SOCKS5 代理应答地址类型不受支持：%d", reply[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(addressLength)+2); err != nil {
		return fmt.Errorf("模型下载 SOCKS5 CONNECT 失败：%w", err)
	}
	return nil
}

// asrBufferedConn preserves bytes a CONNECT proxy sent after its response
// headers in the same read.
type asrBufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *asrBufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
