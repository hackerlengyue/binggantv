package netx

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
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
	proxyBridgeTunables
}

type loopbackProxy struct {
	mu    sync.Mutex
	run   *loopbackProxyRun
	conns map[net.Conn]struct{}
	// mu protects authUser and authToken. A non-empty authUser requires a
	// matching Proxy-Authorization: Basic header on local requests.
	authUser   string
	authToken  string
	maxClients int
	slotWait   time.Duration
}

type loopbackProxyRun struct {
	ln      net.Listener
	cancel  context.CancelFunc
	drained chan struct{}
	// The first Close sets closeDone under the bridge mutex. Closing the channel
	// publishes closeErr to subsequent callers.
	closeDone chan struct{}
	closeErr  error
}

// localProxyAuthUser names the synthetic principal the loopback bridge accepts.
const localProxyAuthUser = "kankan"

// localProxyAuthTokenBytes is the entropy of a generated bridge token.
const localProxyAuthTokenBytes = 16

// EnableLocalAuth requires Proxy-Authorization: Basic and generates a random
// token on first use. It may be called before or after Start. For a running
// bridge, call Start again to get the proxy URL with credentials.
func (b *loopbackProxy) EnableLocalAuth() { b.EnableLocalAuthWithUser(localProxyAuthUser) }

// EnableLocalAuthWithUser is EnableLocalAuth with an explicit username.
func (b *loopbackProxy) EnableLocalAuthWithUser(user string) {
	user = strings.TrimSpace(user)
	if user == "" {
		user = localProxyAuthUser
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.authUser = user
	// Generate eagerly (still under b.mu) so authUser != "" always pairs with a
	// usable token, whether this ran before or after start() bound the listener.
	if b.authToken == "" {
		token, err := newLocalAuthToken()
		if err != nil {
			// Fail closed: leave the bridge unauthenticated-opaque by keeping the
			// user set and the token empty; start()/authorizeLocalClient reject.
			return
		}
		b.authToken = token
	}
}

// newLocalAuthToken generates the token handed to a subprocess, failing closed.
func newLocalAuthToken() (string, error) {
	raw := make([]byte, localProxyAuthTokenBytes)
	if _, err := crand.Read(raw); err != nil {
		return "", fmt.Errorf("generate local proxy token: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// proxyURLForAddrLocked builds the proxy URL while the caller holds b.mu.
func (b *loopbackProxy) proxyURLForAddrLocked(addr string) string {
	user, token := b.authUser, b.authToken
	if user == "" || token == "" {
		return "http://" + addr
	}
	return (&url.URL{Scheme: "http", User: url.UserPassword(user, token), Host: addr}).String()
}

// authorizeLocalClient verifies the local client's Proxy-Authorization header
// against the generated token. It returns true when the request may proceed.
func (b *loopbackProxy) authorizeLocalClient(req *http.Request) bool {
	b.mu.Lock()
	user, token := b.authUser, b.authToken
	b.mu.Unlock()
	if user == "" {
		return true
	}
	if token == "" || req == nil {
		// Authentication was requested but no usable state exists: fail closed.
		return false
	}
	scheme, encoded, ok := strings.Cut(strings.TrimSpace(req.Header.Get("Proxy-Authorization")), " ")
	if !ok || !strings.EqualFold(strings.TrimSpace(scheme), "basic") {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(decoded, []byte(user+":"+token)) == 1
}

// denyLocalClient answers an unauthenticated or mis-authenticated local request.
func denyLocalClient(client net.Conn) {
	if err := proxyBridgeWriteShort(client, "HTTP/1.1 407 Proxy Authentication Required\r\n"+
		"Proxy-Authenticate: Basic realm=\"kankan\"\r\n"+
		"Connection: close\r\nContent-Length: 0\r\n\r\n"); err != nil {
		return
	}
	proxyBridgeCloseWriteAndDrain(client)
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
	addr, err := b.start(b.handleClient, b.snapshotTunables)
	if err != nil {
		return "", fmt.Errorf("SocksHttpProxyBridge listener failed: %w", err)
	}
	return addr, nil
}

// snapshotTunables copies every package-level bridge tunable into this bridge so its
// handler goroutines never read one of those variables after Start.
func (b *SocksBridge) snapshotTunables() {
	b.proxyBridgeTunables = snapshotProxyBridgeTunables()
	b.initLoopbackTunables(b.requestHeaderTimeout)
}

func (b *loopbackProxy) initLoopbackTunables(requestHeaderTimeout time.Duration) {
	if b.maxClients <= 0 {
		b.maxClients = maxLoopbackProxyClients
	}
	if b.slotWait <= 0 {
		b.slotWait = min(defaultLoopbackProxySlotWait, requestHeaderTimeout)
	}
}

// start binds the loopback listener and spawns the accept loop. snapshot, when non-nil,
// pins the package-level tunables into the bridge before the first handler can run.
func (b *loopbackProxy) start(handleClient func(context.Context, net.Conn), snapshot func()) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if run := b.run; run != nil && run.closeDone != nil {
		// A timed-out Close can leave a callback unwinding. Keep its tunables and
		// connection tracking intact until both shutdown and handler drain finish.
		select {
		case <-run.closeDone:
		default:
			return "", errors.New("proxy bridge is still closing")
		}
		select {
		case <-run.drained:
			b.run = nil
		default:
			return "", errors.New("proxy bridge is still closing")
		}
	}
	// Fallback: EnableLocalAuth normally mints the token itself, but a direct
	// authUser assignment must still never reach a listener without a token.
	if b.authUser != "" && b.authToken == "" {
		token, err := newLocalAuthToken()
		if err != nil {
			return "", err
		}
		b.authToken = token
	}
	if b.run != nil {
		return b.proxyURLForAddrLocked(b.run.ln.Addr().String()), nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	snapshot()
	ctx, cancel := context.WithCancel(context.Background())
	run := &loopbackProxyRun{ln: ln, cancel: cancel, drained: make(chan struct{})}
	b.run = run
	b.conns = make(map[net.Conn]struct{})
	go b.acceptLoop(ctx, run, handleClient)
	return b.proxyURLForAddrLocked(ln.Addr().String()), nil
}

// LocalAddr returns the local host:port of the running bridge, or "".
func (b *loopbackProxy) LocalAddr() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.run == nil || b.run.closeDone != nil {
		return ""
	}
	return b.run.ln.Addr().String()
}

// Close cancels the listener's context, closes its sockets and waits for its
// handlers. It returns an error if the handlers exceed the drain deadline.
func (b *loopbackProxy) Close() error {
	b.mu.Lock()
	run := b.run
	if run == nil {
		b.mu.Unlock()
		return nil
	}
	if done := run.closeDone; done != nil {
		b.mu.Unlock()
		<-done
		return run.closeErr
	}
	run.closeDone = make(chan struct{})
	run.cancel()
	active := b.conns
	b.conns = nil
	b.mu.Unlock()

	// Unblock Accept, then close the client and upstream sockets the handlers are parked on.
	defer close(run.closeDone)
	run.closeErr = run.ln.Close()
	for c := range active {
		_ = c.Close()
	}
	timer := time.NewTimer(loopbackProxyCloseDrain)
	defer timer.Stop()
	select {
	case <-run.drained:
	case <-timer.C:
		run.closeErr = errors.Join(run.closeErr, fmt.Errorf("proxy bridge handlers did not drain within %s", loopbackProxyCloseDrain))
	}
	return run.closeErr
}

const (
	loopbackProxyCloseDrain      = 5 * time.Second
	defaultLoopbackProxySlotWait = 2 * time.Second
	maxLoopbackProxyClients      = 256
)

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

func (b *loopbackProxy) acceptLoop(ctx context.Context, run *loopbackProxyRun, handleClient func(context.Context, net.Conn)) {
	// Only this goroutine registers handlers and it waits after Accept ends.
	var handlers sync.WaitGroup
	defer close(run.drained)
	defer handlers.Wait()
	limit := b.maxClients
	if limit <= 0 {
		limit = maxLoopbackProxyClients
	}
	slotWait := b.slotWait
	if slotWait <= 0 {
		slotWait = defaultLoopbackProxySlotWait
	}
	slots := make(chan struct{}, limit)
	var retryDelay time.Duration
	for {
		conn, err := run.ln.Accept()
		if err != nil {
			var temporary interface{ Temporary() bool }
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) || !errors.As(err, &temporary) || !temporary.Temporary() {
				return
			}
			retryDelay = min(max(5*time.Millisecond, 2*retryDelay), time.Second)
			timer := time.NewTimer(retryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		retryDelay = 0
		acquired := false
		select {
		case slots <- struct{}{}:
			acquired = true
		default:
			timer := time.NewTimer(slotWait)
			select {
			case slots <- struct{}{}:
				acquired = true
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
		if !acquired {
			_ = conn.Close()
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if err := b.trackConn(ctx, conn); err != nil {
			_ = conn.Close()
			return
		}
		handlers.Add(1)
		go func() {
			defer handlers.Done()
			defer func() {
				b.untrackConn(conn)
				_ = conn.Close()
				<-slots
			}()
			handleClient(ctx, conn)
		}()
	}
}

func (b *SocksBridge) handleClient(lifetime context.Context, client net.Conn) {
	_ = client.SetReadDeadline(time.Now().Add(b.requestHeaderTimeout))
	limiter := newProxyBridgeHeaderLimiter(client, b.headerLimit)
	br := bufio.NewReader(limiter)
	req, err := http.ReadRequest(br)
	if err != nil {
		switch {
		case errors.Is(err, io.EOF):
		case limiter.exceeded || errors.Is(err, errProxyBridgeHeaderTooLarge):
			proxyBridgeWriteStatus(client, "431 Request Header Fields Too Large")
		case proxyBridgeIsTimeout(err):
			proxyBridgeWriteStatus(client, "408 Request Timeout")
		default:
			proxyBridgeWriteStatus(client, "400 Bad Request")
		}
		return
	}
	limiter.unlimited = true
	_ = client.SetReadDeadline(time.Time{})

	if !b.authorizeLocalClient(req) {
		denyLocalClient(client)
		return
	}

	if req.ProtoMajor != 1 || (req.ProtoMinor != 0 && req.ProtoMinor != 1) {
		proxyBridgeWriteStatus(client, "400 Bad Request")
		return
	}
	connect := req.Method == http.MethodConnect
	targetURL := *req.URL
	if connect {
		if !validProxyConnectURL(&targetURL) {
			proxyBridgeWriteStatus(client, "400 Bad Request")
			return
		}
		targetURL.Scheme = "https"
	} else if targetURL.Scheme != "http" && targetURL.Scheme != "https" {
		// Forwarding requires an absolute-form HTTP or HTTPS URL.
		proxyBridgeWriteStatus(client, "405 Method Not Allowed")
		return
	}
	if !validProxyTargetHost(&targetURL) {
		proxyBridgeWriteStatus(client, "400 Bad Request")
		return
	}
	target := proxyTCPAddr(&targetURL)
	ctx, cancel := context.WithTimeout(lifetime, b.routeTimeout)
	defer cancel()
	stopDialWatch := proxyBridgeWatchClientDial(
		client,
		limiter,
		int64(br.Buffered()),
		req.ContentLength,
		!connect && req.ContentLength > 0,
		cancel,
	)
	defer stopDialWatch()

	if connect {
		up, err := b.dialSOCKS5(ctx, target)
		if err != nil {
			if !stopDialWatch() {
				writeSocksRouteError(ctx, client, err)
			}
			return
		}
		defer func() {
			b.untrackConn(up)
			_ = up.Close()
		}()
		if stopDialWatch() {
			return
		}
		if err := proxyBridgeWriteShort(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		proxyBridgeRelayTunnelWithDrain(client, br, up, up, b.tunnelDrainTimeout)
		return
	}

	up, err := b.dialSOCKS5(ctx, target)
	if err != nil {
		if !stopDialWatch() {
			writeSocksRouteError(ctx, client, err)
		}
		return
	}
	var resp *http.Response
	tracked := up
	defer func() {
		b.untrackConn(tracked)
		// A response body can drain unread data on Close. Close the socket first
		// so cleanup after a downstream write failure cannot wait on the origin.
		_ = tracked.Close()
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()
	if targetURL.Scheme == "https" {
		secure := tls.Client(up, &tls.Config{
			ServerName: req.URL.Hostname(),
			MinVersion: tls.VersionTLS12,
			RootCAs:    b.tlsRootCAs,
		})
		stopTLSWatch := context.AfterFunc(ctx, func() { _ = tracked.Close() })
		err := secure.HandshakeContext(ctx)
		stopTLSWatch()
		if err != nil {
			if !stopDialWatch() {
				writeSocksRouteError(ctx, client, err)
			}
			return
		}
		up = secure
	}
	if stopDialWatch() {
		return
	}

	// Rewrite proxy-form request URI to origin-form before writing upstream.
	// The bridge serves exactly one request per local connection, so ask the
	// origin to close its side too: a keep-alive upstream would otherwise leave
	// this handler blocked waiting for more bytes after a finite response.
	req.RequestURI = ""
	req.Close = true
	// Capture the nominations before deleting the Connection header so request
	// trailers get the same §6.5.1 allowlist, hop-by-hop and Proxy-* treatment
	// as the headers.
	requestDrop := proxyBridgeTrailerDropSet(req.Header)
	stripProxyHeaders(req.Header)
	proxyBridgeRemoveHopByHop(req.Header)
	if req.Trailer != nil {
		proxyBridgeStripTrailerFields(req.Trailer, requestDrop)
	}
	// Request.Write would otherwise inject "Go-http-client/1.1" for a client that sent no
	// User-Agent, which a transparent bridge must not fake. A nil value keeps it absent.
	if len(req.Header["User-Agent"]) == 0 {
		req.Header["User-Agent"] = nil
	}
	// A client that waits for "100 Continue" before sending its body would otherwise stall
	// the upstream write below, so answer the expectation locally and keep it off the wire,
	// mirroring DynamicProxyBridge.
	if proxyBridgeHasToken(req.Header, "Expect", "100-continue") {
		req.Header.Del("Expect")
		if req.Body != nil && req.Body != http.NoBody {
			if err := proxyBridgeWriteShort(client, "HTTP/1.1 100 Continue\r\n\r\n"); err != nil {
				return
			}
		}
	}
	if req.Body != nil && req.Body != http.NoBody {
		body := &proxyBridgeIdleBody{ReadCloser: req.Body, conn: client, timeout: b.requestBodyIdle}
		if req.Trailer != nil {
			req.Body = &proxyBridgeTrailerStripper{ReadCloser: body, trailer: req.Trailer, drop: requestDrop}
		} else {
			req.Body = body
		}
		_ = client.SetReadDeadline(time.Now().Add(b.requestBodyIdle))
	}
	requestWriter := &proxyBridgeDeadlineWriter{Conn: up, timeout: b.upstreamTimeout}
	err = req.Write(requestWriter)
	_ = client.SetReadDeadline(time.Time{})
	_ = up.SetWriteDeadline(time.Time{})
	if err != nil {
		writeProxyBadGateway(client)
		return
	}
	stopWatching := proxyBridgeWatchClient(client, tracked)
	defer stopWatching()
	// Parse the upstream response instead of relaying raw bytes: the origin may answer with
	// keep-alive framing and hop-by-hop headers that must not reach the local client, and the
	// client is waiting for an explicit "Connection: close" on a connection that serves one
	// request. The body still streams straight through under the same idle deadline.
	limiterUp := newProxyBridgeHeaderLimiter(up, b.headerLimit)
	header := socksBridgeResponseHeader{captured: new(bytes.Buffer)}
	upReader := bufio.NewReader(io.TeeReader(limiterUp, &header))
	_ = up.SetReadDeadline(time.Now().Add(b.upstreamTimeout))
	resp, err = readProxyResponse(upReader, req, nil, &header)
	_ = up.SetReadDeadline(time.Time{})
	if err != nil {
		stopWatching()
		if proxyBridgeIsTimeout(err) {
			proxyBridgeWriteStatus(client, "504 Gateway Timeout")
		} else {
			writeProxyBadGateway(client)
		}
		return
	}
	// The bridge strips request upgrades, so an upstream 101 has no negotiated
	// protocol to relay on this connection.
	if resp.StatusCode == http.StatusSwitchingProtocols {
		stopWatching()
		writeProxyBadGateway(client)
		return
	}
	limiterUp.unlimited = true
	// Apply the trailer policy to response trailers as well; the Connection
	// nominations must be read before the header is deleted. The §6.5.1
	// allowlist keeps response controls such as Retry-After and Vary out, and
	// Proxy-* names and nominations are rejected too.
	responseDrop := proxyBridgeTrailerDropSet(resp.Header)
	resp.Close = true
	proxyBridgeRemoveHopByHop(resp.Header, "Proxy-Authenticate")
	if resp.Trailer != nil {
		proxyBridgeStripTrailerFields(resp.Trailer, responseDrop)
	}
	if resp.Body != nil && resp.Body != http.NoBody {
		body := &proxyBridgeIdleBody{ReadCloser: resp.Body, conn: up, timeout: b.responseBodyIdle}
		if resp.Trailer != nil {
			resp.Body = &proxyBridgeTrailerStripper{ReadCloser: body, trailer: resp.Trailer, drop: responseDrop}
		} else {
			resp.Body = body
		}
		_ = up.SetReadDeadline(time.Now().Add(b.responseBodyIdle))
	}
	respWriter := &proxyBridgeDeadlineWriter{Conn: client, timeout: b.upstreamTimeout}
	_ = resp.Write(respWriter)
	_ = up.SetReadDeadline(time.Time{})
	_ = client.SetWriteDeadline(time.Time{})
}

// socksBridgeResponseHeader captures the raw upstream response head so the
// bridge can recover what net/http discards while parsing it.
type socksBridgeResponseHeader struct{ captured *bytes.Buffer }

type socksBridgeHeaderReader struct {
	input  bytes.Reader
	buffer *bufio.Reader
}

var socksBridgeHeaderReaders = sync.Pool{
	New: func() any {
		reader := &socksBridgeHeaderReader{}
		reader.buffer = bufio.NewReader(&reader.input)
		return reader
	},
}

func (h *socksBridgeResponseHeader) Write(p []byte) (int, error) {
	if h.captured == nil {
		return len(p), nil
	}
	return h.captured.Write(p)
}

// restoreConnection recovers the nominations net/http discards when it sees
// Connection: close. Consume only the bytes http.ReadResponse used for this
// head, leaving any buffered interim, final, or body bytes untouched.
func (h *socksBridgeResponseHeader) restoreConnection(resp *http.Response, buffered int) error {
	raw := h.captured.Next(h.captured.Len() - buffered)
	if !resp.Close || len(resp.Header["Connection"]) != 0 {
		return nil
	}
	reader := socksBridgeHeaderReaders.Get().(*socksBridgeHeaderReader)
	reader.input.Reset(raw)
	reader.buffer.Reset(&reader.input)
	defer func() {
		reader.input.Reset(nil)
		socksBridgeHeaderReaders.Put(reader)
	}()
	head := textproto.NewReader(reader.buffer)
	if _, err := head.ReadLine(); err != nil {
		return err
	}
	fields, err := head.ReadMIMEHeader()
	if err != nil {
		return err
	}
	if values := fields["Connection"]; len(values) != 0 {
		resp.Header["Connection"] = values
	}
	return nil
}

func writeSocksRouteError(ctx context.Context, client net.Conn, err error) {
	if proxyConnectivityTimedOut(ctx, err) {
		proxyBridgeWriteStatus(client, "504 Gateway Timeout")
		return
	}
	writeProxyBadGateway(client)
}

func (b *SocksBridge) dialSOCKS5(ctx context.Context, targetAddr string) (net.Conn, error) {
	dial := b.dialFunc
	if dial == nil {
		d := &net.Dialer{Timeout: b.dialTimeout}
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
	// Validate the CONNECT destination before dialing the proxy or sending
	// credentials: SOCKS5 cannot frame a domain longer than 255 bytes and
	// cannot carry an IPv6 zone, so authenticating first would spend proxy
	// credentials on a request that can never be sent. The errors stay
	// constant so URL userinfo in a pasted target is never echoed.
	target, targetErr := parseProxyConnectTarget(targetAddr)
	if targetErr != nil {
		return nil, targetErr
	}
	if !target.hasIP && len(target.host) > 255 {
		return nil, errProxyConnectTargetHostTooLong
	}
	if dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second}
		dial = d.DialContext
	}
	conn, err := dial(ctx, "tcp", socksAddr)
	if err != nil {
		return nil, fmt.Errorf("连接 SOCKS5 代理失败：%w", err)
	}
	stopWatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
	connected := false
	defer func() {
		stopWatch()
		if !connected {
			_ = conn.Close()
		}
	}()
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
		return nil, fmt.Errorf("SOCKS 握手失败：%w", err)
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		return nil, fmt.Errorf("SOCKS 响应异常：%w", err)
	}
	if methodResp[0] != 0x05 {
		return nil, errors.New("SOCKS 握手失败（非 SOCKS5 服务器？）")
	}
	switch methodResp[1] {
	case 0x00:
		// No authentication required.
	case 0x02:
		if username == "" && password == "" {
			return nil, errors.New("SOCKS 认证失败（用户名或密码错误）")
		}
		if len(username) > 255 || len(password) > 255 {
			return nil, errors.New("SOCKS 认证失败（用户名或密码过长）")
		}
		auth := make([]byte, 0, 3+len(username)+len(password))
		auth = append(auth, 0x01, byte(len(username)))
		auth = append(auth, username...)
		auth = append(auth, byte(len(password)))
		auth = append(auth, password...)
		if _, err := conn.Write(auth); err != nil {
			return nil, fmt.Errorf("SOCKS 认证失败：%w", err)
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			return nil, fmt.Errorf("SOCKS 响应异常：%w", err)
		}
		// RFC 1929 §2: the subnegotiation response must carry VER=0x01.
		// Checking only the status byte would accept a non-conforming server
		// (e.g. 0x00 0x00) and proceed to CONNECT.
		if authResp[0] != 0x01 {
			return nil, errors.New("SOCKS 响应异常")
		}
		if authResp[1] != 0x00 {
			return nil, errors.New("SOCKS 认证失败（用户名或密码错误）")
		}
	default:
		return nil, errors.New("SOCKS 不支持的认证方式")
	}

	// 2. CONNECT command (prefer ATYP=0x03 domain to avoid local DNS leak).
	reqBuf := make([]byte, 0, 7+len(target.host))
	reqBuf = append(reqBuf, 0x05, 0x01, 0x00)
	if target.hasIP {
		// IPv4-mapped IPv6 targets travel as ATYP 0x01; some SOCKS servers
		// reject the 16-byte mapped form under ATYP 0x04.
		addr := target.ip.Unmap()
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
		reqBuf = append(reqBuf, 0x03, byte(len(target.host)))
		reqBuf = append(reqBuf, target.host...)
	}
	portNum, portErr := strconv.Atoi(target.port)
	if portErr != nil {
		// parseProxyConnectTarget already validated the port; keep the error
		// constant in case that ever regresses.
		return nil, errInvalidProxyConnectTarget
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], uint16(portNum))
	reqBuf = append(reqBuf, portBytes[:]...)

	if _, err := conn.Write(reqBuf); err != nil {
		return nil, fmt.Errorf("SOCKS 连接请求发送失败：%w", err)
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, fmt.Errorf("SOCKS 响应异常：%w", err)
	}
	if hdr[0] != 0x05 {
		return nil, errors.New("SOCKS 响应异常")
	}
	if hdr[1] != 0x00 {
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
			return nil, fmt.Errorf("SOCKS 响应异常：%w", err)
		}
		addrLen = int(lb[0])
	default:
		return nil, errors.New("SOCKS 不支持的地址类型")
	}
	discard := make([]byte, addrLen+2)
	if _, err := io.ReadFull(conn, discard); err != nil {
		return nil, fmt.Errorf("SOCKS 响应异常：%w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	stopWatch()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	connected = true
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

// proxyConnectivityTimeout builds the timeout error of TestProxyConnectivity.
// It keeps the localized message the UI shows while chaining
// context.DeadlineExceeded, so a caller can still classify the failure with
// errors.Is and render a timeout instead of a generic proxy error.
func proxyConnectivityTimeout() error {
	return fmt.Errorf("连接超时: %w", context.DeadlineExceeded)
}

// proxyConnectivityTimedOut reports whether err means the probe ran out of time.
// The socket deadline is armed from the caller's context, so it fires just
// before (or just after) the context timer does; either signal, or a deadline
// error of their own, has to end up classified as a timeout.
func proxyConnectivityTimedOut(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) ||
		(errors.Is(err, net.ErrClosed) && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return true
	}
	return proxyBridgeIsTimeout(err)
}

// errInvalidProxyConnectTarget is the single constant error for a malformed
// CONNECT destination. The raw target is deliberately never interpolated: a
// user may paste a URL carrying userinfo credentials, and the message reaches
// logs and the UI.
var errInvalidProxyConnectTarget = errors.New("无效目标地址")

// errProxyConnectTargetHostTooLong rejects a domain SOCKS5 cannot frame.
var errProxyConnectTargetHostTooLong = errors.New("目标域名过长")

// proxyConnectTarget is a validated CONNECT destination.
type proxyConnectTarget struct {
	host  string
	port  string
	ip    netip.Addr
	hasIP bool
}

// validProxyConnectPort reports whether port is a non-empty ASCII decimal
// number in 1..65535. It runs before strconv.Atoi, which would otherwise
// accept "+443" or "-1"; the raw spelling is later written verbatim into an
// HTTP CONNECT request line.
func validProxyConnectPort(port string) bool {
	if port == "" {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

// parseProxyConnectTarget validates and normalizes a CONNECT destination.
//
// The bracket form of the raw target is inspected before normalization: a
// target that starts with "[" must be a bracketed IPv6 literal ("[ipv6]" or
// "[ipv6]:port"), so "[EXAMPLE.COM]" and "[127.0.0.1]:443" are rejected
// instead of being silently treated as a hostname or IPv4 address. A bare
// IPv6 literal without a port (e.g. "::1") keeps the historical :443 default;
// net.JoinHostPort re-brackets it for the wire.
func parseProxyConnectTarget(raw string) (proxyConnectTarget, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.IndexFunc(raw, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) >= 0 {
		return proxyConnectTarget{}, errInvalidProxyConnectTarget
	}
	bracketed := raw[0] == '['
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		// No explicit port. A bare IPv6 literal also lands here because
		// SplitHostPort refuses unbracketed colons.
		host, port = stripHostBrackets(raw), "443"
	}
	if host == "" || !validProxyConnectPort(port) {
		return proxyConnectTarget{}, errInvalidProxyConnectTarget
	}
	target := proxyConnectTarget{host: host, port: port}
	addr, addrErr := netip.ParseAddr(host)
	switch {
	case bracketed:
		// Brackets are reserved for IPv6 literals (RFC 3986 IP-literal). An
		// IPv4-mapped IPv6 literal ("[::ffff:192.0.2.4]") is a valid IPv6
		// address and stays accepted; the encoder unmaps it to ATYP 0x01.
		if addrErr != nil || !addr.Is6() {
			return proxyConnectTarget{}, errInvalidProxyConnectTarget
		}
	case addrErr != nil:
		if strings.ContainsAny(host, ":/\\?#@[]%") {
			// Reject colons, userinfo, path/query/fragment delimiters, stray
			// brackets, and percent/zone fragments that cannot appear in a
			// bare CONNECT hostname.
			return proxyConnectTarget{}, errInvalidProxyConnectTarget
		}
		return target, nil
	}
	if addr.Zone() != "" {
		// A zone names a client-local interface. SOCKS5 and HTTP CONNECT
		// serialization cannot carry one, so dropping it would silently
		// redirect the request to a different address.
		return proxyConnectTarget{}, errInvalidProxyConnectTarget
	}
	target.ip = addr
	target.hasIP = true
	return target, nil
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
	proxyKind := strings.ToUpper(strings.TrimSpace(proxyType))
	// Validate the probe destination before any proxy dial or authentication: a
	// malformed target would otherwise burn proxy credentials and surface as a
	// misleading "proxy unreachable" failure. parseProxyConnectTarget keeps the
	// raw bracket form, so bogus targets like "[EXAMPLE.COM]" or
	// "[127.0.0.1]:443" never reach CONNECT, and every error message stays
	// constant so pasted URL userinfo can never be echoed back.
	rawTarget := strings.TrimSpace(targetAddr)
	if rawTarget == "" {
		rawTarget = "www.apple.com:443"
	}
	target, targetErr := parseProxyConnectTarget(rawTarget)
	if targetErr != nil {
		return 0, targetErr
	}
	if !target.hasIP && len(target.host) > 255 && (proxyKind == "SOCKS5" || proxyKind == "SOCKS5H") {
		// SOCKS5 frames a domain name with a single length byte, so an
		// oversized name could never be sent; reject it before burning proxy
		// credentials on authentication.
		return 0, errProxyConnectTargetHostTooLong
	}
	wireHost := target.host
	if target.hasIP {
		// ::ffff:127.0.0.1 is an IPv4 address on the wire. DialSOCKS5 unmaps the
		// mapped form before encoding ATYP 0x01, so the probe spells the target
		// the same way.
		wireHost = target.ip.Unmap().String()
	}
	targetAddr = net.JoinHostPort(wireHost, target.port)
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
	}
	proxyAddr := net.JoinHostPort(cleanHost, strconv.Itoa(port))
	start := time.Now()

	switch proxyKind {
	case "SOCKS5", "SOCKS5H":
		conn, err := DialSOCKS5(ctx, nil, proxyAddr, username, password, targetAddr)
		if err != nil {
			if proxyConnectivityTimedOut(ctx, err) {
				return 0, proxyConnectivityTimeout()
			}
			return 0, err
		}
		_ = conn.Close()
		return time.Since(start), nil
	case "HTTP", "HTTPS":
		d := &net.Dialer{Timeout: 8 * time.Second}
		rawConn, err := d.DialContext(ctx, "tcp", proxyAddr)
		if err != nil {
			if proxyConnectivityTimedOut(ctx, err) {
				return 0, proxyConnectivityTimeout()
			}
			return 0, fmt.Errorf("无法连接 %s 代理：%w", strings.ToUpper(strings.TrimSpace(proxyType)), err)
		}
		var conn net.Conn = rawConn
		if strings.EqualFold(strings.TrimSpace(proxyType), "HTTPS") {
			tlsConn := tls.Client(rawConn, &tls.Config{
				ServerName: cleanHost,
				MinVersion: tls.VersionTLS12,
				RootCAs:    snapshotProxyBridgeTLSRootCAs(),
			})
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = rawConn.Close()
				if proxyConnectivityTimedOut(ctx, err) {
					return 0, proxyConnectivityTimeout()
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
			if proxyConnectivityTimedOut(ctx, err) {
				return 0, proxyConnectivityTimeout()
			}
			return 0, fmt.Errorf("发送 CONNECT 请求失败：%w", err)
		}
		// Use the bridge's CONNECT parser so a probe skips interim responses
		// and only succeeds after the complete final response head arrives.
		reader := bufio.NewReader(newProxyBridgeHeaderLimiter(conn, 8<<10))
		resp, err := readProxyResponse(reader, &http.Request{Method: http.MethodConnect}, nil, nil)
		if err != nil {
			if proxyConnectivityTimedOut(ctx, err) {
				return 0, proxyConnectivityTimeout()
			}
			return 0, fmt.Errorf("读取代理响应失败：%w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return 0, fmt.Errorf("HTTP 代理拒绝连接：%s %s", resp.Proto, resp.Status)
		}
		return time.Since(start), nil
	default:
		return 0, fmt.Errorf("不支持的代理协议：%s", proxyType)
	}
}
