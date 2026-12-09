package netx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/MoeForge/moego/base64"
)

// DynamicProxyBridge routes each local HTTP proxy request through the resolver.
// Redirects and CONNECT tunnels are resolved independently of the initial URL.
type DynamicProxyBridge struct {
	loopbackProxy
	// SuppressInterimResponses lets clients that cannot parse 1xx receive only
	// the final response. Set it before Start.
	SuppressInterimResponses bool
	routeFunc                func(*http.Request) (*url.URL, error)
	dialer                   net.Dialer
	proxyTLSConfig           tls.Config
	upstreamTLSConfig        *tls.Config
	proxyBridgeTunables
}

// proxyBridgeTunables is pinned for the lifetime of each listener.
type proxyBridgeTunables struct {
	requestHeaderTimeout time.Duration
	dialTimeout          time.Duration
	routeTimeout         time.Duration
	upstreamTimeout      time.Duration
	requestBodyIdle      time.Duration
	responseBodyIdle     time.Duration
	tunnelDrainTimeout   time.Duration
	headerLimit          int64
	tlsRootCAs           *x509.CertPool
}

const (
	defaultProxyBridgeRequestHeaderTimeout       = 15 * time.Second
	defaultProxyBridgeDialTimeout                = 10 * time.Second
	defaultProxyBridgeRouteTimeout               = 15 * time.Second
	defaultProxyBridgeUpstreamTimeout            = 15 * time.Second
	defaultProxyBridgeRequestBodyIdle            = 15 * time.Second
	defaultProxyBridgeResponseBodyIdle           = 60 * time.Second
	defaultProxyBridgeTunnelDrainTimeout         = 60 * time.Second
	defaultProxyBridgeMaxHeaderBytes       int64 = 1 << 20
	proxyBridgeStatusWriteTimeout                = 5 * time.Second
)

// Bridge timeouts are variables so tests can exercise expiry without real delays.
var (
	// proxyBridgeRequestHeaderTimeout bounds reading the local client's request headers.
	proxyBridgeRequestHeaderTimeout = defaultProxyBridgeRequestHeaderTimeout
	// proxyBridgeDialTimeout bounds the TCP connect to a target or an upstream proxy.
	proxyBridgeDialTimeout = defaultProxyBridgeDialTimeout
	// proxyBridgeRouteTimeout bounds routing, dialing, an upstream CONNECT handshake and
	// reading the upstream response headers. Established tunnels and bodies outlive it.
	proxyBridgeRouteTimeout = defaultProxyBridgeRouteTimeout
	// proxyBridgeUpstreamTimeout bounds how long one blocked upstream Write may wait for
	// the upstream to accept the request, and how long the response headers may take.
	proxyBridgeUpstreamTimeout = defaultProxyBridgeUpstreamTimeout
	// proxyBridgeRequestBodyIdleTimeout bounds how long the local client may stall while
	// sending its request body. A body that keeps making progress is never cut off.
	proxyBridgeRequestBodyIdleTimeout = defaultProxyBridgeRequestBodyIdle
	// proxyBridgeResponseBodyIdleTimeout bounds how long an upstream HTTP response body
	// may remain completely silent before the bridge closes it.
	proxyBridgeResponseBodyIdleTimeout = defaultProxyBridgeResponseBodyIdle
	// proxyBridgeTunnelDrainTimeout bounds how long the surviving direction of a CONNECT
	// tunnel may keep running after the other direction ended with EOF.
	proxyBridgeTunnelDrainTimeout = defaultProxyBridgeTunnelDrainTimeout
	// proxyBridgeMaxHeaderBytes caps the request-line/status-line + header section read
	// from local clients or upstream servers before body/tunnel streaming begins.
	proxyBridgeMaxHeaderBytes = defaultProxyBridgeMaxHeaderBytes
	// Tests may publish a read-only pool to trust a local certificate.
	// A nil pool uses the system roots.
	proxyBridgeDefaultTLSRootCAs atomic.Pointer[x509.CertPool]
)

func snapshotProxyBridgeTLSRootCAs() *x509.CertPool {
	if roots := proxyBridgeDefaultTLSRootCAs.Load(); roots != nil {
		return roots.Clone()
	}
	return nil
}

func snapshotProxyBridgeTunables() proxyBridgeTunables {
	return proxyBridgeTunables{
		requestHeaderTimeout: positiveBridgeTunable(proxyBridgeRequestHeaderTimeout, defaultProxyBridgeRequestHeaderTimeout),
		dialTimeout:          positiveBridgeTunable(proxyBridgeDialTimeout, defaultProxyBridgeDialTimeout),
		routeTimeout:         positiveBridgeTunable(proxyBridgeRouteTimeout, defaultProxyBridgeRouteTimeout),
		upstreamTimeout:      positiveBridgeTunable(proxyBridgeUpstreamTimeout, defaultProxyBridgeUpstreamTimeout),
		requestBodyIdle:      positiveBridgeTunable(proxyBridgeRequestBodyIdleTimeout, defaultProxyBridgeRequestBodyIdle),
		responseBodyIdle:     positiveBridgeTunable(proxyBridgeResponseBodyIdleTimeout, defaultProxyBridgeResponseBodyIdle),
		tunnelDrainTimeout:   positiveBridgeTunable(proxyBridgeTunnelDrainTimeout, defaultProxyBridgeTunnelDrainTimeout),
		headerLimit:          positiveBridgeTunable(proxyBridgeMaxHeaderBytes, defaultProxyBridgeMaxHeaderBytes),
		tlsRootCAs:           snapshotProxyBridgeTLSRootCAs(),
	}
}

func positiveBridgeTunable[T ~int64](value, fallback T) T {
	if value <= 0 {
		return fallback
	}
	return value
}

var (
	errProxyBridgeHeaderTooLarge = errors.New("proxy header exceeds limit")
	errProxyBridgeInterimWrite   = errors.New("could not forward interim response")
)

// proxyBridgeHeaderLimiter caps bytes read while parsing an HTTP head, then switches
// to pass-through mode so bodies and CONNECT tunnels can stream without bound.
type proxyBridgeHeaderLimiter struct {
	r         io.Reader
	remaining int64
	unlimited bool
	exceeded  bool
}

func newProxyBridgeHeaderLimiter(r io.Reader, limit int64) *proxyBridgeHeaderLimiter {
	return &proxyBridgeHeaderLimiter{r: r, remaining: limit}
}

func (l *proxyBridgeHeaderLimiter) Read(p []byte) (int, error) {
	if l.unlimited || l.remaining < 0 {
		return l.r.Read(p)
	}
	if l.remaining == 0 {
		l.exceeded = true
		return 0, errProxyBridgeHeaderTooLarge
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

// NewDynamicProxyBridge creates a bridge whose resolver should honor the request context.
func NewDynamicProxyBridge(routeFunc func(*http.Request) (*url.URL, error)) *DynamicProxyBridge {
	return &DynamicProxyBridge{routeFunc: routeFunc}
}

// Start opens the local listener and returns its HTTP proxy URL.
func (b *DynamicProxyBridge) Start() (string, error) {
	return b.start(b.handleClient, b.snapshotTunables)
}

// snapshotTunables copies every package-level bridge tunable into this bridge so its
// handler goroutines are independent of later changes to those variables.
func (b *DynamicProxyBridge) snapshotTunables() {
	b.proxyBridgeTunables = snapshotProxyBridgeTunables()
	b.initLoopbackTunables(b.requestHeaderTimeout)
	b.dialer.Timeout = b.dialTimeout
	config := b.proxyTLSConfig.Clone()
	if config.MinVersion == 0 {
		config.MinVersion = tls.VersionTLS12
	}
	if config.RootCAs == nil {
		config.RootCAs = b.tlsRootCAs
	} else {
		config.RootCAs = config.RootCAs.Clone()
	}
	b.upstreamTLSConfig = config
}

func (b *DynamicProxyBridge) handleClient(lifetime context.Context, client net.Conn) {
	req, clientReader, clientLimiter, ok := b.readAuthorizedProxyRequest(client, b.proxyBridgeTunables)
	if !ok {
		return
	}

	connect := req.Method == http.MethodConnect
	targetURL := *req.URL
	if connect {
		targetURL.Scheme = "https"
		if !validProxyConnectURL(&targetURL) {
			proxyBridgeWriteStatus(client, "400 Bad Request")
			return
		}
	}
	if !validProxyTargetHost(&targetURL) || (!connect && targetURL.Scheme != "http") {
		proxyBridgeWriteStatus(client, "400 Bad Request")
		return
	}
	target := proxyTCPAddr(&targetURL)
	targetURL.Host = target
	ctx, cancel := context.WithTimeout(lifetime, b.routeTimeout)
	defer cancel()
	stopDialWatch := proxyBridgeWatchClientDial(
		client,
		clientLimiter,
		int64(clientReader.Buffered()),
		req.ContentLength,
		!connect && req.ContentLength > 0,
		cancel,
	)
	defer stopDialWatch()
	probeReq := &http.Request{Method: req.Method, URL: &targetURL, Host: target}
	var proxy *url.URL
	var err error
	if b.routeFunc != nil {
		proxy, err = b.routeFunc(probeReq.WithContext(ctx))
		if err != nil {
			if !stopDialWatch() {
				writeProxyBadGateway(client)
			}
			return
		}
	}

	// Track the raw socket before any TLS, SOCKS or HTTP CONNECT handshake.
	var raw net.Conn
	defer func() {
		if raw != nil {
			_ = raw.Close()
			b.untrackConn(raw)
		}
	}()
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := b.dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		// Bound every handshake performed on this socket (TLS to the proxy, SOCKS5,
		// upstream CONNECT) even when the helper doing it ignores ctx.
		_ = conn.SetDeadline(time.Now().Add(b.routeTimeout))
		if err := b.trackConn(ctx, conn); err != nil {
			_ = conn.Close()
			return nil, err
		}
		raw = conn
		return conn, nil
	}
	upstream, viaHTTPProxy, err := b.dialRoute(ctx, dial, target, proxy)
	if err != nil {
		if !stopDialWatch() {
			writeProxyUpstreamError(client, errors.Is(ctx.Err(), context.DeadlineExceeded) || proxyBridgeIsTimeout(err))
		}
		return
	}
	closeTarget := upstream
	if raw != nil {
		closeTarget = raw
	}
	upstreamLimiter := newProxyBridgeHeaderLimiter(upstream, b.headerLimit)
	upstreamReader := bufio.NewReader(upstreamLimiter)
	if connect && viaHTTPProxy {
		stopWatch := context.AfterFunc(ctx, func() { _ = closeTarget.Close() })
		err = connectThroughProxy(upstream, upstreamReader, target, proxy)
		stopWatch()
		if err != nil {
			if !stopDialWatch() {
				writeProxyUpstreamError(client, ctx.Err() != nil || proxyBridgeIsTimeout(err))
			}
			return
		}
	}
	if stopDialWatch() {
		return
	}
	// From here the tunnel or the body may live arbitrarily long.
	_ = raw.SetDeadline(time.Time{})
	// The dial path arms one route deadline on the socket for the handshakes above. A plain
	// request still has to upload its body after that, so both halves of the deadline are
	// cleared explicitly: a slow upload that keeps progressing must not hit the dial budget
	// as a stray read deadline on the client or a write deadline on the upstream.
	_ = client.SetReadDeadline(time.Time{})
	_ = client.SetWriteDeadline(time.Time{})
	_ = upstream.SetDeadline(time.Time{})
	if ctx.Err() != nil {
		// Closing the socket without a status line leaves a CONNECT client waiting for one.
		proxyBridgeWriteStatus(client, "504 Gateway Timeout")
		return
	}
	if connect {
		upstreamLimiter.unlimited = true
		if err := proxyBridgeWriteShort(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err == nil {
			proxyBridgeRelayTunnelWithDrain(client, clientReader, upstream, upstreamReader, b.tunnelDrainTimeout)
		}
		return
	}

	if !writeProxyUpstreamRequest(client, upstream, req, b.proxyBridgeTunables, viaHTTPProxy, proxy) {
		return
	}

	// The request is fully read, so from now on the client's read side only reports disconnects.
	stopWatching := proxyBridgeWatchClient(client, closeTarget)
	defer stopWatching()

	respWriter := &proxyBridgeDeadlineWriter{Conn: client, timeout: b.upstreamTimeout}
	var interimWriter io.Writer
	if !b.SuppressInterimResponses {
		interimWriter = respWriter
	}
	_ = upstream.SetReadDeadline(time.Now().Add(b.upstreamTimeout))
	// Parse the upstream response instead of relaying raw bytes: the origin may answer with
	// a Connection header whose nominated hop-by-hop headers must not reach the local client,
	// and net/http deletes the "Connection: close" value while parsing the response. Capturing
	// the raw head keeps those nominations available for proxyBridgeRemoveHopByHop below.
	upstreamHeader := socksBridgeResponseHeader{captured: new(bytes.Buffer)}
	resp, err := readProxyResponse(bufio.NewReader(io.TeeReader(upstreamReader, &upstreamHeader)), req, interimWriter, &upstreamHeader)
	_ = upstream.SetReadDeadline(time.Time{})
	if err != nil {
		stopWatching()
		if errors.Is(err, errProxyBridgeInterimWrite) {
			return
		}
		writeProxyUpstreamError(client, proxyBridgeIsTimeout(err))
		return
	}
	upstreamLimiter.unlimited = true
	if (viaHTTPProxy && resp.StatusCode == http.StatusProxyAuthRequired) || resp.StatusCode == http.StatusSwitchingProtocols {
		// Never relay an upstream proxy's 407 challenge or an unnegotiated 101 Upgrade.
		// Close upstream BEFORE closing resp.Body so a stalled chunked body cannot hang.
		proxyBridgeCloseConn(upstream)
		_ = resp.Body.Close()
		stopWatching()
		writeProxyBadGateway(client)
		return
	}
	writeProxyClientResponse(client, upstream, resp, respWriter, b.proxyBridgeTunables)
	stopWatching()
	proxyBridgeCloseConn(upstream)
	_ = resp.Body.Close()
}

// readAuthorizedProxyRequest reads, bounds, and authorizes one HTTP/1.x proxy
// request from client, answering framing/timeout/auth errors directly.
func (b *loopbackProxy) readAuthorizedProxyRequest(client net.Conn, t proxyBridgeTunables) (*http.Request, *bufio.Reader, *proxyBridgeHeaderLimiter, bool) {
	_ = client.SetReadDeadline(time.Now().Add(t.requestHeaderTimeout))
	limiter := newProxyBridgeHeaderLimiter(client, t.headerLimit)
	br := bufio.NewReader(limiter)
	req, err := http.ReadRequest(br)
	if err != nil {
		// A client that waited gets a definitive answer; a client that left silently gets nothing.
		switch {
		case errors.Is(err, io.EOF):
		case limiter.exceeded || errors.Is(err, errProxyBridgeHeaderTooLarge):
			proxyBridgeWriteStatus(client, "431 Request Header Fields Too Large")
		case proxyBridgeIsTimeout(err):
			proxyBridgeWriteStatus(client, "408 Request Timeout")
		default:
			proxyBridgeWriteStatus(client, "400 Bad Request")
		}
		return nil, nil, nil, false
	}
	limiter.unlimited = true
	_ = client.SetReadDeadline(time.Time{})

	if !b.authorizeLocalClient(req) {
		denyLocalClient(client)
		return nil, nil, nil, false
	}
	if req.ProtoMajor != 1 || (req.ProtoMinor != 0 && req.ProtoMinor != 1) {
		proxyBridgeWriteStatus(client, "400 Bad Request")
		return nil, nil, nil, false
	}
	return req, br, limiter, true
}

func wrapProxyBridgeBody(body io.ReadCloser, conn net.Conn, timeout time.Duration, trailer http.Header, drop map[string]struct{}) io.ReadCloser {
	wrapped := io.ReadCloser(&proxyBridgeIdleBody{ReadCloser: body, conn: conn, timeout: timeout})
	if trailer != nil {
		wrapped = &proxyBridgeTrailerStripper{ReadCloser: wrapped, trailer: trailer, drop: drop}
	}
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	return wrapped
}

// writeProxyUpstreamRequest sanitizes hop-by-hop/proxy headers and trailers,
// satisfies any local Expect: 100-continue, and writes req to upstream with
// bounded per-chunk idle and write deadlines.
func writeProxyUpstreamRequest(client, upstream net.Conn, req *http.Request, t proxyBridgeTunables, viaHTTPProxy bool, proxy *url.URL) bool {
	// Capture the nominations (and the fixed hop-by-hop names) before deleting the
	// Connection header, then apply the trailer policy — the RFC 9110 §6.5.1
	// allowlist plus hop-by-hop and Proxy-* nominations — to the request
	// trailers, so neither their declaration nor their values cross the bridge.
	requestDrop := proxyBridgeTrailerDropSet(req.Header)
	stripProxyHeaders(req.Header)
	proxyBridgeRemoveHopByHop(req.Header)
	if req.Trailer != nil {
		proxyBridgeStripTrailerFields(req.Trailer, requestDrop)
	}
	// Request.Write would otherwise add "Go-http-client/1.1" for a client that sent none,
	// which upstream servers must not see from a transparent bridge. A nil value keeps it absent.
	if len(req.Header["User-Agent"]) == 0 {
		req.Header["User-Agent"] = nil
	}
	req.RequestURI = ""
	req.Close = true
	if viaHTTPProxy && proxy != nil {
		setProxyAuthorization(req.Header, proxy)
	}
	if proxyBridgeHasToken(req.Header, "Expect", "100-continue") {
		// The upstream's own 100 Continue cannot be forwarded while the bridge is still
		// writing the body, so the bridge answers the expectation itself and withholds
		// the header from the upstream.
		req.Header.Del("Expect")
		if req.Body != nil && req.Body != http.NoBody {
			if err := proxyBridgeWriteShort(client, "HTTP/1.1 100 Continue\r\n\r\n"); err != nil {
				return false
			}
		}
	}
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = wrapProxyBridgeBody(req.Body, client, t.requestBodyIdle, req.Trailer, requestDrop)
	}
	requestWriter := &proxyBridgeDeadlineWriter{Conn: upstream, timeout: t.upstreamTimeout}
	var err error
	if viaHTTPProxy {
		err = req.WriteProxy(requestWriter)
	} else {
		err = req.Write(requestWriter)
	}
	_ = client.SetReadDeadline(time.Time{})
	_ = upstream.SetWriteDeadline(time.Time{})
	if err != nil {
		writeProxyBadGateway(client)
		return false
	}
	return true
}

// writeProxyClientResponse strips hop-by-hop response headers and trailers,
// applies the upstream response-body idle deadline, and streams resp to client.
func writeProxyClientResponse(client, upstream net.Conn, resp *http.Response, respWriter io.Writer, t proxyBridgeTunables) {
	responseDrop := proxyBridgeTrailerDropSet(resp.Header)
	resp.Close = true
	proxyBridgeRemoveHopByHop(resp.Header, "Proxy-Authenticate")
	if resp.Trailer != nil {
		proxyBridgeStripTrailerFields(resp.Trailer, responseDrop)
	}
	if resp.Body != nil && resp.Body != http.NoBody {
		resp.Body = wrapProxyBridgeBody(resp.Body, upstream, t.responseBodyIdle, resp.Trailer, responseDrop)
	}
	_ = resp.Write(respWriter)
	_ = upstream.SetReadDeadline(time.Time{})
	_ = client.SetWriteDeadline(time.Time{})
}

func writeProxyUpstreamError(client net.Conn, timedOut bool) {
	if timedOut {
		proxyBridgeWriteStatus(client, "504 Gateway Timeout")
		return
	}
	writeProxyBadGateway(client)
}

func (b *DynamicProxyBridge) dialRoute(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), target string, proxy *url.URL) (net.Conn, bool, error) {
	if proxy == nil {
		conn, err := dial(ctx, "tcp", target)
		return conn, false, err
	}
	switch strings.ToLower(proxy.Scheme) {
	case "socks5", "socks5h":
		var user, pass string
		if proxy.User != nil {
			user = proxy.User.Username()
			pass, _ = proxy.User.Password()
		}
		conn, err := DialSOCKS5(ctx, dial, proxyTCPAddr(proxy), user, pass, target)
		return conn, false, err
	case "http", "https":
		if proxyTargetHasIPv6Zone(target) {
			return nil, false, errInvalidProxyConnectTarget
		}
		conn, err := dial(ctx, "tcp", proxyTCPAddr(proxy))
		if err != nil {
			return nil, false, err
		}
		if strings.EqualFold(proxy.Scheme, "https") {
			config := b.upstreamTLSConfig.Clone()
			config.ServerName = proxy.Hostname()
			secure := tls.Client(conn, config)
			if err := secure.HandshakeContext(ctx); err != nil {
				_ = conn.Close()
				return nil, false, err
			}
			conn = secure
		}
		return conn, true, nil
	default:
		return nil, false, fmt.Errorf("unsupported proxy scheme %q", proxy.Scheme)
	}
}

func validProxyConnectURL(u *url.URL) bool {
	return u.Path == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.User == nil
}

func validProxyTargetHost(u *url.URL) bool {
	host := u.Hostname()
	if host == "" || strings.ContainsAny(u.Host, `\/@?#`) ||
		strings.ContainsFunc(u.Host, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return false
	}
	if _, present, valid := proxyPort(u.Host); present && !valid {
		return false
	}
	if strings.Contains(host, ":") || strings.ContainsAny(u.Host, "[]") {
		ip, err := netip.ParseAddr(host)
		return strings.HasPrefix(u.Host, "[") && err == nil && ip.Is6()
	}
	return true
}

func proxyTCPAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	host := u.Hostname()
	if zoneIdx := strings.IndexByte(host, '%'); zoneIdx >= 0 {
		host = strings.ToLower(host[:zoneIdx]) + host[zoneIdx:]
	} else {
		host = strings.ToLower(host)
	}
	return net.JoinHostPort(host, port)
}

func proxyTargetHasIPv6Zone(target string) bool {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		host = stripHostBrackets(target)
	}
	if strings.Contains(host, "%") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() != ""
}

func connectThroughProxy(upstream net.Conn, reader *bufio.Reader, target string, proxy *url.URL) error {
	if proxyTargetHasIPv6Zone(target) {
		return errInvalidProxyConnectTarget
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: target}, Host: target, Header: http.Header{"User-Agent": nil}}
	setProxyAuthorization(req.Header, proxy)
	if err := req.Write(upstream); err != nil {
		return err
	}
	resp, err := readProxyResponse(reader, req, nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		proxyBridgeCloseConn(upstream)
		_ = resp.Body.Close()
		return fmt.Errorf("upstream proxy rejected CONNECT: %s", resp.Status)
	}
	return nil
}

// readProxyResponse reads the final response, forwarding interim responses when there is a downstream writer.
func readProxyResponse(reader *bufio.Reader, req *http.Request, interimWriter io.Writer, header *socksBridgeResponseHeader) (*http.Response, error) {
	if header != nil {
		defer func() { header.captured = nil }()
	}
	const maxInterimResponses = 16
	for interim := 0; ; interim++ {
		resp, err := http.ReadResponse(reader, req)
		if err != nil {
			return nil, err
		}
		if header != nil {
			if err := header.restoreConnection(resp, reader.Buffered()); err != nil {
				return nil, err
			}
		}
		if resp.StatusCode < 100 || resp.StatusCode >= 200 || resp.StatusCode == http.StatusSwitchingProtocols {
			return resp, nil
		}
		_ = resp.Body.Close()
		if interim == maxInterimResponses {
			return nil, fmt.Errorf("upstream sent too many interim responses")
		}
		if interimWriter != nil {
			proxyBridgeRemoveHopByHop(resp.Header)
			if _, err := fmt.Fprintf(interimWriter, "%s %s\r\n", resp.Proto, resp.Status); err != nil {
				return nil, errors.Join(errProxyBridgeInterimWrite, err)
			}
			if err := resp.Header.Write(interimWriter); err != nil {
				return nil, errors.Join(errProxyBridgeInterimWrite, err)
			}
			if _, err := io.WriteString(interimWriter, "\r\n"); err != nil {
				return nil, errors.Join(errProxyBridgeInterimWrite, err)
			}
		}
	}
}

// proxyBridgeTrailerAllowlist lists the fields a bridge forwards in HTTP
// trailers (RFC 9110 §6.5.1). Trailer forwarding is an allowlist rather than a
// denylist: response controls such as Retry-After and Vary, routing, caching,
// authentication, proxy and framing fields can never cross the bridge, even
// when a future RFC extends the set of forbidden fields.
var proxyBridgeTrailerAllowlist = map[string]struct{}{
	"server-timing":           {},
	"grpc-status":             {},
	"grpc-message":            {},
	"grpc-status-details-bin": {},
	"digest":                  {},
	"repr-digest":             {},
	"content-digest":          {},
	"signature":               {},
	"signature-input":         {},
}

// proxyBridgeAllowsTrailerField reports whether one trailer field may cross the
// bridge: only explicitly allowlisted end-to-end trailer fields are permitted.
func proxyBridgeAllowsTrailerField(name string) bool {
	_, ok := proxyBridgeTrailerAllowlist[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// proxyBridgeHopByHopHeaders exist for a single connection and must never cross a proxy.
var proxyBridgeHopByHopHeaders = map[string]struct{}{
	"connection": {}, "proxy-connection": {}, "keep-alive": {}, "te": {},
	"trailer": {}, "transfer-encoding": {}, "upgrade": {},
}

// proxyBridgeForbiddenTrailerFields lists the RFC 9110 fields a trailer must
// never carry: message framing (Transfer-Encoding, Content-Length), routing
// (Host), authentication (Authorization, Proxy-Authorization, *-Authenticate),
// request conditionals, response control data, and payload processing
// (Content-Encoding, Content-Type, Content-Range, Trailer, ...). A peer that
// smuggles one into a trailer could change how a message is interpreted after
// its head was already forwarded. The map feeds both the trailer drop set and
// the head policy even though the §6.5.1 allowlist in
// proxyBridgeAllowsTrailerField is what actually decides forwarding.
var proxyBridgeForbiddenTrailerFields = map[string]struct{}{
	"transfer-encoding":   {},
	"content-length":      {},
	"host":                {},
	"trailer":             {},
	"te":                  {},
	"connection":          {},
	"keep-alive":          {},
	"upgrade":             {},
	"proxy-connection":    {},
	"authorization":       {},
	"proxy-authorization": {},
	"www-authenticate":    {},
	"proxy-authenticate":  {},
	"cache-control":       {},
	"max-forwards":        {},
	"content-encoding":    {},
	"content-type":        {},
	"content-range":       {},
	"range":               {},
	"expect":              {},
	"if-match":            {},
	"if-none-match":       {},
	"if-modified-since":   {},
	"if-unmodified-since": {},
	"if-range":            {},
}

// proxyBridgeTrailerDropSet builds the nominated-name drop set applied to one
// message's Trailer declaration and to the trailer values parsed after the
// body: the hop-by-hop policy (including Connection nominations) plus every RFC
// 9110 forbidden trailer field. proxyBridgeStripTrailerFields additionally
// enforces the §6.5.1 allowlist, so a field is forwarded only when the
// allowlist admits it and no Connection nomination removed it.
func proxyBridgeTrailerDropSet(headers http.Header) map[string]struct{} {
	drop := proxyBridgeHopByHopDropSet(headers)
	for name := range proxyBridgeForbiddenTrailerFields {
		drop[name] = struct{}{}
	}
	return drop
}

// proxyBridgeHopByHopDropSet returns every lowercase field name that must not
// cross the bridge: the fixed hop-by-hop headers, the names nominated by the
// Connection header, and any extra names the caller supplies. It is computed
// before the Connection header itself is deleted, so callers can apply the same
// policy to a parsed Trailer map.
func proxyBridgeHopByHopDropSet(headers http.Header, extra ...string) map[string]struct{} {
	drop := make(map[string]struct{}, len(proxyBridgeHopByHopHeaders)+len(extra)+4)
	for name := range proxyBridgeHopByHopHeaders {
		drop[name] = struct{}{}
	}
	for _, name := range extra {
		if n := strings.ToLower(strings.TrimSpace(name)); n != "" {
			drop[n] = struct{}{}
		}
	}
	for k, vals := range headers {
		if !strings.EqualFold(k, "Connection") {
			continue
		}
		for _, value := range vals {
			for token := range strings.SplitSeq(value, ",") {
				if name := strings.ToLower(strings.TrimSpace(token)); name != "" {
					drop[name] = struct{}{}
				}
			}
		}
	}
	return drop
}

// proxyBridgeRemoveHopByHop deletes the fixed hop-by-hop headers, every header the Connection
// header nominates, and any extra names the caller supplies. It matches keys case-insensitively
// so non-canonical header maps are cleaned completely as well.
func proxyBridgeRemoveHopByHop(headers http.Header, extra ...string) {
	if headers == nil {
		return
	}
	drop := proxyBridgeHopByHopDropSet(headers, extra...)
	for k := range headers {
		if _, ok := drop[strings.ToLower(k)]; ok {
			delete(headers, k)
		}
	}
}

// proxyBridgeStripTrailerFields removes every trailer field that may not cross
// the bridge, so neither the "Trailer:" declaration built from its keys nor the
// values written after the body can carry a response control (Retry-After,
// Vary), a hop-by-hop field, an RFC 9110 forbidden trailer field, or any Proxy-*
// header. The RFC 9110 §6.5.1 allowlist is authoritative; drop names every
// Connection nomination as well, so a nominated field is removed even if it
// ever appears in the allowlist.
func proxyBridgeStripTrailerFields(trailer http.Header, drop map[string]struct{}) {
	for k := range trailer {
		name := strings.ToLower(strings.TrimSpace(k))
		if _, nominated := drop[name]; nominated || !proxyBridgeAllowsTrailerField(name) {
			delete(trailer, k)
		}
	}
}

// proxyBridgeTrailerStripper re-applies the trailer policy while a body
// streams. net/http merges trailer fields received after the head into the same
// Trailer map the transfer writer reads after the body, so a field removed
// before the head was written would otherwise reappear in the trailing block.
type proxyBridgeTrailerStripper struct {
	io.ReadCloser
	trailer http.Header
	drop    map[string]struct{}
}

func (b *proxyBridgeTrailerStripper) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		proxyBridgeStripTrailerFields(b.trailer, b.drop)
	}
	return n, err
}

// proxyBridgeHasToken reports whether a comma-separated header field carries the token.
func proxyBridgeHasToken(headers http.Header, name, token string) bool {
	for k, vals := range headers {
		if !strings.EqualFold(k, name) {
			continue
		}
		for _, value := range vals {
			for part := range strings.SplitSeq(value, ",") {
				if strings.EqualFold(strings.TrimSpace(part), token) {
					return true
				}
			}
		}
	}
	return false
}

// proxyBridgeIdleBody keeps the client's read deadline moving while its request body is
// uploaded, so a client that stops midway cannot pin the handler for good.
type proxyBridgeIdleBody struct {
	io.ReadCloser
	conn    net.Conn
	timeout time.Duration
}

func (b *proxyBridgeIdleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		_ = b.conn.SetReadDeadline(time.Now().Add(b.timeout))
	}
	return n, err
}

// Close does nothing: the body is backed by the client socket, which the handler owns, and
// draining a body the upstream did not take would only keep that client waiting.
func (b *proxyBridgeIdleBody) Close() error { return nil }

// proxyBridgeDeadlineWriter bounds one blocked upstream Write without capping how long a
// large or slow request body may take as a whole.
type proxyBridgeDeadlineWriter struct {
	net.Conn
	timeout time.Duration
}

func (w *proxyBridgeDeadlineWriter) Write(p []byte) (int, error) {
	_ = w.Conn.SetWriteDeadline(time.Now().Add(w.timeout))
	return w.Conn.Write(p)
}

// proxyBridgeWatchClientDial monitors client while the bridge resolves, dials, or
// handshakes upstream. Any non-EOF read error (such as TCP RST) or an early EOF before
// a declared Content-Length body arrives cancels ctx immediately; a clean half-close
// (SHUT_WR / io.EOF after a complete request) is preserved, and any body or optimistic
// tunnel bytes read during the dial are replayed onto limiter in order when stopped.
func proxyBridgeWatchClientDial(
	client net.Conn,
	limiter *proxyBridgeHeaderLimiter,
	initialBuffered int64,
	contentLength int64,
	requireFullBody bool,
	cancel context.CancelFunc,
) func() bool {
	const maxStagedBytes = 64 << 10
	done := make(chan struct{})
	exited := make(chan struct{})
	var (
		staged  []byte
		aborted atomic.Bool
	)
	go func() {
		defer close(exited)
		var scratch [4096]byte
		for len(staged) < maxStagedBytes {
			select {
			case <-done:
				return
			default:
			}
			want := min(len(scratch), maxStagedBytes-len(staged))
			n, err := client.Read(scratch[:want])
			if n > 0 {
				staged = append(staged, scratch[:n]...)
			}
			select {
			case <-done:
				return
			default:
			}
			if err == nil {
				continue
			}
			if errors.Is(err, io.EOF) {
				if requireFullBody && initialBuffered+int64(len(staged)) < contentLength {
					aborted.Store(true)
					cancel()
				}
				return
			}
			if proxyBridgeIsTimeout(err) {
				_ = client.SetReadDeadline(time.Time{})
				continue
			}
			aborted.Store(true)
			cancel()
			return
		}
		select {
		case <-done:
			return
		default:
		}
		if proxyBridgeWatchPeerCloseAfterStage(client, done, initialBuffered+int64(len(staged)), contentLength, requireFullBody) {
			select {
			case <-done:
				return
			default:
			}
			aborted.Store(true)
			cancel()
		}
	}()
	var stopOnce sync.Once
	return func() bool {
		stopOnce.Do(func() {
			close(done)
			_ = client.SetReadDeadline(time.Unix(1, 0))
			<-exited
			_ = client.SetReadDeadline(time.Time{})
			if len(staged) > 0 && limiter != nil {
				limiter.r = io.MultiReader(bytes.NewReader(staged), limiter.r)
			}
		})
		return aborted.Load()
	}
}

// proxyBridgeCloseConn closes an upstream socket without letting (*tls.Conn).Close
// block on a TLS close_notify write over a full or unresponsive TCP window (stdlib's
// crypto/tls.Conn.closeNotify overwrites any caller SetWriteDeadline with 5s). Closing
// the underlying transport NetConn first makes close_notify fail immediately while
// still marking the tls.Conn closed.
func proxyBridgeCloseConn(conn net.Conn) {
	if conn == nil {
		return
	}
	if tlsConn, ok := conn.(*tls.Conn); ok {
		if raw := tlsConn.NetConn(); raw != nil {
			_ = raw.Close()
		}
	}
	_ = conn.Close()
}

// proxyBridgeWatchClient closes upstream as soon as the local client goes away while the
// bridge waits on it. The returned function stops the watcher and waits for it to exit.
func proxyBridgeWatchClient(client, upstream net.Conn) func() {
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		buf := make([]byte, 4096)
		for {
			select {
			case <-done:
				return
			default:
			}
			// Anything the client sends after its request belongs to a later request
			// that this one-request connection will not serve.
			_, err := client.Read(buf)
			select {
			case <-done:
				return
			default:
			}
			if err == nil {
				continue
			}
			if errors.Is(err, io.EOF) {
				// The client half-closed its write side after sending a complete request;
				// keep upstream open so a delayed or streaming response can still finish.
				return
			}
			if proxyBridgeIsTimeout(err) {
				// Not a disconnect: somebody else's deadline. Wait again.
				_ = client.SetReadDeadline(time.Time{})
				continue
			}
			_ = upstream.Close()
			return
		}
	}()
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			close(done)
			// Interrupt a Read that is still blocked.
			_ = client.SetReadDeadline(time.Unix(1, 0))
			<-exited
			_ = client.SetReadDeadline(time.Time{})
		})
	}
}

// proxyBridgeHalfCloser is a connection that can signal EOF to its peer and keep reading.
type proxyBridgeHalfCloser interface {
	CloseWrite() error
}

// proxyBridgeRelayTunnelWithDrain copies an established CONNECT tunnel in both directions. A
// copy that ends because its source reached EOF half-closes the far end, so the peer can still
// finish and reply. Any other end, and a surviving direction that outlives drainTimeout,
// closes both sockets so that no goroutine or file descriptor outlives the tunnel.
func proxyBridgeRelayTunnelWithDrain(client net.Conn, clientReader io.Reader, upstream net.Conn, upstreamReader io.Reader, drainTimeout time.Duration) {
	done := make(chan struct{}, 2)
	relay := func(dst net.Conn, src io.Reader) {
		_, err := netxCopyBuffer(dst, src)
		if half, ok := dst.(proxyBridgeHalfCloser); ok {
			_ = half.CloseWrite()
		}
		if err != nil {
			_ = client.Close()
			_ = upstream.Close()
		}
		done <- struct{}{}
	}
	go relay(upstream, clientReader)
	go relay(client, upstreamReader)
	<-done
	timer := time.NewTimer(drainTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		_ = client.Close()
		_ = upstream.Close()
		<-done
	}
}

// proxyBridgeIsTimeout reports whether err is a network timeout.
func proxyBridgeIsTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func proxyBridgeWriteStatus(client net.Conn, status string) {
	if err := proxyBridgeWriteShort(client, "HTTP/1.1 "+status+"\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"); err != nil {
		return
	}
	proxyBridgeCloseWriteAndDrain(client)
}

func proxyBridgeCloseWriteAndDrain(client net.Conn) {
	if half, ok := client.(proxyBridgeHalfCloser); ok {
		_ = half.CloseWrite()
		// Drain a small bounded amount of unread client bytes with a brief deadline so the
		// subsequent Close() sends a clean TCP FIN instead of a TCP RST that could discard
		// the error response before the client finishes reading it (RFC 7230 §6.6).
		const maxDrainBytes = 16 << 10
		_ = client.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		_, _ = io.CopyN(io.Discard, client, maxDrainBytes)
		_ = client.SetReadDeadline(time.Time{})
	}
}

func proxyBridgeWriteShort(client net.Conn, response string) error {
	if err := client.SetWriteDeadline(time.Now().Add(proxyBridgeStatusWriteTimeout)); err != nil {
		return err
	}
	n, err := io.WriteString(client, response)
	if err == nil && n < len(response) {
		err = io.ErrShortWrite
	}
	return errors.Join(err, client.SetWriteDeadline(time.Time{}))
}

func stripProxyHeaders(headers http.Header) {
	for name := range headers {
		if strings.HasPrefix(strings.ToLower(name), "proxy-") {
			delete(headers, name)
		}
	}
}

func setProxyAuthorization(headers http.Header, proxy *url.URL) {
	if proxy.User != nil {
		password, _ := proxy.User.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(proxy.User.Username() + ":" + password))
		headers.Set("Proxy-Authorization", "Basic "+credentials)
	}
}

func writeProxyBadGateway(client net.Conn) {
	proxyBridgeWriteStatus(client, "502 Bad Gateway")
}
