// Package subtitle parses caption tracks and translates subtitles from live feeds
// and local speech recognition.
package subtitle

import (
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
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/idna"

	"binggantv/internal/source"
)

type Provider string

const (
	ProviderSystem      Provider = "system"
	ProviderMicrosoft   Provider = "microsoft"
	ProviderGoogle      Provider = "google"
	ProviderDeepL       Provider = "deepl"
	ProviderTencent     Provider = "tencent"
	ProviderMTranServer Provider = "mtranserver"
	ProviderLLM         Provider = "llm"
)

type TranslationMode string

const (
	ModeBilingual  TranslationMode = "bilingual"
	ModeTranslated TranslationMode = "translated"
)

type MediaContext struct {
	ChannelName  string
	Category     string
	ProgramTitle string
}

// TranslatorConfig configures a provider. An empty source uses auto-detection;
// an empty target defaults to Simplified Chinese.
type TranslatorConfig struct {
	Provider   Provider
	SourceLang string
	TargetLang string

	MicrosoftAPIKey    string
	MicrosoftRegion    string
	HasCustomMicrosoft bool
	GoogleAPIKey       string
	HasCustomGoogle    bool
	DeepLAuthKey       string
	DeepLEndpoint      string
	// DeepLCustom selects the user's DeepL key and REST endpoint. The default
	// uses the keyless DeepL web endpoint.
	DeepLCustom        bool
	TencentSecretID    string
	TencentSecretKey   string
	TencentRegion      string
	MTranServerBaseURL string
	MTranServerAPIKey  string
	// MTranCustom selects a user-hosted MTranServer and its optional API key.
	// The default uses https://mt.aptv.app without credentials.
	MTranCustom        bool
	LLMBaseURL         string
	LLMAPIKey          string
	LLMModel           string
	LLMDisableThinking bool
	LLMEnableContext   bool
	LLMMaxContextLines int

	// SystemFallback optionally selects free Microsoft or Google translation
	// when Apple Translation is unavailable.
	SystemFallback Provider

	// EndpointOverride replaces the full translation endpoint, except for
	// built-in DeepL and MTranServer. For Edge free
	// translation it also uses /translate/auth on that host unless the auth
	// endpoint is set explicitly.
	EndpointOverride         string
	EdgeAuthEndpointOverride string

	// deeplWebEndpointOverride redirects the keyless DeepL web JSON-RPC
	// endpoint used in built-in mode. It is
	// unexported so that only tests and in-package callers can point it at a
	// local server.
	deeplWebEndpointOverride string

	// DisableSystemProxy disables ambient HTTP_PROXY/HTTPS_PROXY environment proxies.
	DisableSystemProxy bool

	// Optional explicit proxy configuration (mirrors global custom proxy settings).
	UseCustomProxy  bool
	CustomProxyType string
	CustomProxyAddr string
}

type translatorProxyCtxKey struct{}

// translatorProxySettings carries one request's proxy policy together with the
// Translator's cached custom-proxy client, so providerHTTP never rebuilds an
// http.Transport per translated subtitle line.
type translatorProxySettings struct {
	config source.ProxyConfig
	client *http.Client
	err    error
}

func withTranslatorProxy(ctx context.Context, settings translatorProxySettings) context.Context {
	return context.WithValue(ctx, translatorProxyCtxKey{}, settings)
}

func translatorProxyFromContext(ctx context.Context) (translatorProxySettings, bool) {
	v, ok := ctx.Value(translatorProxyCtxKey{}).(translatorProxySettings)
	return v, ok
}

var (
	ErrSystemTranslationUnavailable = errors.New("Apple Translation is unavailable in this build; configure Microsoft or Google as a fallback")
	ErrTranslationRecentlyFailed    = errors.New("translation recently failed; retry after the failure cache expires")
	ErrTranslationBusy              = errors.New("translation is busy; retry when a pending request completes")
)

// TranslationErrorCode enumerates the SubtitleTranslator.TranslationRequestError
// branches APTV reports. Values are stable strings suitable for UI switches.
type TranslationErrorCode string

const (
	TransErrMissingAPIKey        TranslationErrorCode = "missingAPIKey"
	TransErrMissingCredentials   TranslationErrorCode = "missingCredentials"
	TransErrInvalidEndpoint      TranslationErrorCode = "invalidEndpoint"
	TransErrInvalidResponse      TranslationErrorCode = "invalidResponse"
	TransErrRateLimited          TranslationErrorCode = "rateLimited"
	TransErrGoogleWebRateLimited TranslationErrorCode = "googleWebRateLimited"
	TransErrTimeout              TranslationErrorCode = "timeout"
	TransErrNetworkError         TranslationErrorCode = "networkError"
	TransErrHTTPStatus           TranslationErrorCode = "httpStatus"
	TransErrAuthFailed           TranslationErrorCode = "authFailed"
	TransErrQuotaExceeded        TranslationErrorCode = "quotaExceeded"
	TransErrSystemUnavailable    TranslationErrorCode = "systemUnavailable"
)

// TranslationRequestError is the typed provider failure APTV surfaces instead
// of one generic message. Code names the branch, Message carries the
// user-facing guidance, and Err preserves the wrapped cause for errors.Is.
type TranslationRequestError struct {
	Code       TranslationErrorCode
	Provider   Provider
	StatusCode int
	Message    string
	Err        error
	// RetryAfter is the server's Retry-After hint for HTTP failures, or zero.
	RetryAfter time.Duration
}

func (e *TranslationRequestError) Error() string {
	if e == nil {
		return ""
	}
	message := e.Message
	if message == "" {
		message = "translation request failed"
	}
	if e.Err != nil {
		return message + ": " + e.Err.Error()
	}
	return message
}

func (e *TranslationRequestError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

const deepLQuotaExceededStatus = 456

var errLLMTruncated = errors.New("LLM translation was truncated")

// translationStatusErrorCode maps an HTTP status onto APTV's error branches so
// callers can react to auth, quota, and rate-limit failures separately.
func translationStatusErrorCode(status int) TranslationErrorCode {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return TransErrAuthFailed
	case http.StatusPaymentRequired, deepLQuotaExceededStatus:
		return TransErrQuotaExceeded
	case http.StatusTooManyRequests:
		return TransErrRateLimited
	default:
		return TransErrHTTPStatus
	}
}

const (
	failureCacheTTL     = 30 * time.Second
	maxCacheEntries     = 4096
	cacheEvictionRatio  = 4 // evict the oldest 25% instead of the whole cache
	maxContextLines     = 20
	defaultContextLines = 5
)

var translationHTTPClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = source.SystemProxyDynamic
	tr.DialContext = translationDialer.DialContext
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: guardProviderMetadata(tr),
		// Custom provider credentials must stay on the configured endpoint.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}()

var translationDirectHTTPClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = translationDialer.DialContext
	return &http.Client{
		Timeout:       15 * time.Second,
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}()

var translationDialer = net.Dialer{
	Timeout:   30 * time.Second,
	KeepAlive: 30 * time.Second,
	ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
		// net.Dialer passes the numeric address it is about to connect to,
		// including addresses obtained through DNS and its fallback dials.
		addr, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if isProviderMetadataAddr(addr.Addr()) {
			return errProviderMetadataEndpoint
		}
		return nil
	},
}

type providerMetadataGuardTransport struct {
	base        http.RoundTripper
	proxy       func(*http.Request) (*url.URL, error)
	lookupNetIP func(context.Context, string, string) ([]netip.Addr, error)

	// pinned caches one connection stack per (proxy, scheme, host, port,
	// validated IP). Every stack dials the proxy itself and hands it only the
	// numeric destination, so the proxy can never resolve the hostname. The
	// table is bounded so CDN rotation cannot grow it without limit.
	mu     sync.Mutex
	pinned map[string]*http.Transport
}

// maxPinnedProviderTransports bounds the per-transport cache. A provider
// rotating through CDN edges would otherwise keep one connection stack per
// observed address for the process lifetime.
const maxPinnedProviderTransports = 64

type providerSelectedProxyKey struct{}

// guardProviderMetadata snapshots the proxy decision so the route checked by
// the guard is the same one the transport uses. base must own its transport.
func guardProviderMetadata(base http.RoundTripper) *providerMetadataGuardTransport {
	tr := source.BaseHTTPTransport(base)
	guard := &providerMetadataGuardTransport{
		base:        base,
		proxy:       tr.Proxy,
		lookupNetIP: net.DefaultResolver.LookupNetIP,
	}
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		proxy, _ := req.Context().Value(providerSelectedProxyKey{}).(*url.URL)
		return proxy, nil
	}
	return guard
}

func (t *providerMetadataGuardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reject := func(err error) (*http.Response, error) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	if req.URL == nil {
		return reject(errProviderMetadataEndpoint)
	}
	rawHost := req.URL.Hostname()
	host := source.NormalizeMediaHost(rawHost)
	if host == "" {
		return reject(errProviderMetadataEndpoint)
	}
	if _, err := parseEndpoint(req.URL.String()); err != nil {
		return reject(errProviderMetadataEndpoint)
	}
	if t.proxy == nil {
		return t.base.RoundTrip(req)
	}
	proxy, err := t.proxy(req)
	if err != nil {
		return reject(err)
	}
	if proxy == nil {
		return t.base.RoundTrip(req)
	}

	// Resolve the destination locally and validate every answer before the
	// proxy is contacted. The request target is then pinned to one of these
	// addresses, so a split-horizon or rebinding answer on the proxy side can
	// never redirect the request to cloud metadata.
	var ips []netip.Addr
	if literal := providerLiteralIP(host); literal.IsValid() {
		ips = []netip.Addr{literal}
	} else {
		// Keep any trailing DNS root dot so the lookup uses the exact name
		// that the proxy would receive, including for internationalized names.
		lookupHost, err := idna.Lookup.ToASCII(rawHost)
		if err != nil {
			return reject(errProviderMetadataEndpoint)
		}
		ips, err = t.lookupNetIP(req.Context(), "ip", lookupHost)
		if err != nil {
			return reject(fmt.Errorf("resolve provider host before proxying: %w", err))
		}
		if len(ips) == 0 {
			return reject(errProviderMetadataEndpoint)
		}
	}
	normalized := make([]netip.Addr, 0, len(ips))
	seen := make(map[netip.Addr]struct{}, len(ips))
	for _, ip := range ips {
		// The lookup may answer with a 4-in-6 mapped address or a zoned IPv6
		// address. Normalize before validating and pinning: the zone would leak
		// into the CONNECT target and make SOCKS5's AsSlice panic, and the
		// mapped form would be sent as a 16-byte address instead of IPv4.
		ip = ip.Unmap().WithZone("")
		if !ip.IsValid() || isProviderMetadataAddr(ip) {
			return reject(errProviderMetadataEndpoint)
		}
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		normalized = append(normalized, ip)
	}
	if len(normalized) == 0 {
		return reject(errProviderMetadataEndpoint)
	}
	ips = normalized

	scheme := strings.ToLower(req.URL.Scheme)
	port := req.URL.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return reject(errProviderMetadataEndpoint)
		}
	}
	originalHost := req.URL.Host
	bodyless := req.Body == nil || req.Body == http.NoBody
	requestCtx := req.Context()
	var lastErr error
	attempted := false
	for _, ip := range ips {
		if err := requestCtx.Err(); err != nil {
			lastErr = err
			break
		}
		pinned := t.pinnedTransportFor(proxy, scheme, host, port, ip)
		if pinned == nil {
			lastErr = errProviderMetadataEndpoint
			break
		}
		// net/http dials with a context detached from the request
		// (context.WithoutCancel), which keeps values but drops cancellation and
		// the caller's deadline. Carry the live request context as a value so the
		// tunnel dialer binds the proxy dial, CONNECT/SOCKS5 and both TLS
		// handshakes to it, aborting a stalled handshake as soon as the caller
		// cancels or its deadline expires.
		attempt := req.Clone(context.WithValue(requestCtx, asrTunnelRequestContextKey{}, requestCtx))
		attempt.URL.Host = net.JoinHostPort(ip.String(), port)
		if attempt.Host == "" {
			// The proxy receives the validated numeric CONNECT target while
			// the HTTP Host header keeps the origin authority.
			attempt.Host = originalHost
		}
		if pinned.Proxy != nil {
			// WriteProxy normally builds the absolute target from Request.Host.
			// Keep that header for the origin and send the validated IP in the URI.
			path := attempt.URL.EscapedPath()
			if path == "" {
				path = "/"
			}
			attempt.URL.Opaque = "//" + attempt.URL.Host + path
		}
		if attempted && req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			attempt.Body = body
		}
		attempted = true
		resp, err := pinned.RoundTrip(attempt)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		var dialErr providerTunnelDialError
		if !errors.As(err, &dialErr) || (!bodyless && req.GetBody == nil) {
			break
		}
	}
	if !attempted {
		// http.Transport closes the body of any request it received; only a
		// request that was never attempted may be closed here.
		if req.Body != nil {
			_ = req.Body.Close()
		}
	}
	if lastErr == nil {
		lastErr = errProviderMetadataEndpoint
	}
	return nil, lastErr
}

// pinnedTransportFor returns the connection stack pinned to one proxy, one
// validated destination IP and one port. HTTP forward proxies get a numeric
// absolute-form URL. CONNECT and SOCKS5 tunnels dial the numeric address and
// keep the origin hostname for TLS SNI. RoundTrip preserves the Host header.
func (t *providerMetadataGuardTransport) pinnedTransportFor(proxy *url.URL, scheme, host, port string, ip netip.Addr) *http.Transport {
	base := source.BaseHTTPTransport(t.base)
	if base == nil {
		// An opaque transport cannot be rebuilt around a pinned dialer, so the
		// request fails closed instead of falling back to proxy-side DNS.
		return nil
	}
	key := proxy.String() + "\x00" + scheme + "\x00" + host + "\x00" + port + "\x00" + ip.String()
	t.mu.Lock()
	if tr := t.pinned[key]; tr != nil {
		t.mu.Unlock()
		return tr
	}
	tr := base.Clone()
	tr.Proxy = nil
	tr.DialTLS = nil
	tr.DialTLSContext = nil
	useTLS := scheme == "https"
	proxyScheme := strings.ToLower(proxy.Scheme)
	if !useTLS && (proxyScheme == "http" || proxyScheme == "https") {
		// Numeric absolute-form URL pinning via URL.Opaque relies on HTTP/1.1
		// Request.WriteProxy; disable HTTP/2 on https:// forward proxies so
		// net/http does not reject the opaque :path or drop Proxy-Authorization.
		tr.Proxy = http.ProxyURL(proxy)
		tr.ForceAttemptHTTP2 = false
		tr.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
		protocols := new(http.Protocols)
		protocols.SetHTTP1(true)
		tr.Protocols = protocols
		if tr.TLSClientConfig != nil {
			cfg := tr.TLSClientConfig.Clone()
			cfg.NextProtos = []string{"http/1.1"}
			tr.TLSClientConfig = cfg
		}
	} else if useTLS {
		tr.DialTLSContext = t.tunnelDialer(proxy, host, port, ip, true)
		tr.TLSClientConfig = cloneASRTLSConfig(base.TLSClientConfig, host)
		// A cleartext fallback would bypass the pinned tunnel.
		tr.DialContext = func(context.Context, string, string) (net.Conn, error) {
			return nil, errProviderMetadataEndpoint
		}
	} else {
		tr.DialContext = t.tunnelDialer(proxy, host, port, ip, false)
	}
	if t.pinned == nil {
		t.pinned = make(map[string]*http.Transport)
	}
	// Evict an arbitrary stale stack when the cache is full. An in-flight
	// request keeps its own reference, and closing only idle connections
	// releases the evicted stack's pool without disturbing it.
	var evicted []*http.Transport
	for len(t.pinned) >= maxPinnedProviderTransports {
		for staleKey, stale := range t.pinned {
			delete(t.pinned, staleKey)
			evicted = append(evicted, stale)
			break
		}
	}
	t.pinned[key] = tr
	t.mu.Unlock()
	for _, stale := range evicted {
		stale.CloseIdleConnections()
	}
	return tr
}

// providerTunnelDialError marks failure before the origin request was sent.
type providerTunnelDialError struct{ err error }

func (e providerTunnelDialError) Error() string { return e.err.Error() }
func (e providerTunnelDialError) Unwrap() error { return e.err }

func (t *providerMetadataGuardTransport) tunnelDialer(proxy *url.URL, host, port string, ip netip.Addr, useTLS bool) func(context.Context, string, string) (net.Conn, error) {
	expected := net.JoinHostPort(ip.String(), port)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != expected {
			return nil, errProviderMetadataEndpoint
		}
		conn, err := t.dialPinnedTunnel(ctx, proxy, host, ip, port, useTLS)
		if err != nil {
			return nil, providerTunnelDialError{err: err}
		}
		return conn, nil
	}
}

// dialPinnedTunnel establishes one proxy tunnel (HTTP CONNECT or SOCKS5,
// including SOCKS5 authentication) to the validated numeric destination. The
// origin TLS handshake, when the target is https, is layered on top with the
// original hostname as ServerName. No proxy ever receives a hostname.
func (t *providerMetadataGuardTransport) dialPinnedTunnel(dialCtx context.Context, proxy *url.URL, host string, ip netip.Addr, port string, useTLS bool) (net.Conn, error) {
	requestCtx := asrTunnelRequestContext(dialCtx)
	setupDeadline := asrTunnelDeadline(requestCtx, time.Now())
	setupCtx, cancelSetup := context.WithDeadline(requestCtx, setupDeadline)
	defer cancelSetup()
	proxyScheme := strings.ToLower(proxy.Scheme)
	switch proxyScheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("字幕服务代理协议不受支持：%q", proxy.Scheme)
	}
	if !ip.IsValid() || isProviderMetadataAddr(ip) {
		return nil, errProviderMetadataEndpoint
	}
	proxyPort := proxy.Port()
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
	proxyAddr := net.JoinHostPort(proxy.Hostname(), proxyPort)
	base := source.BaseHTTPTransport(t.base)
	if base == nil {
		return nil, errProviderMetadataEndpoint
	}
	dial := base.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	raw, err := dial(setupCtx, "tcp", proxyAddr)
	if err != nil {
		return nil, err
	}
	conn := net.Conn(raw)
	_ = raw.SetDeadline(setupDeadline)
	// Raw I/O (CONNECT, SOCKS5 negotiation) has no context hook of its own;
	// cancellation closes the socket instead of leaving a hung handshake.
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
		// Outer TLS authenticates the proxy, never the origin.
		proxyTLS := tls.Client(raw, cloneASRTLSConfig(base.TLSClientConfig, proxy.Hostname()))
		if err := proxyTLS.HandshakeContext(setupCtx); err != nil {
			return fail(fmt.Errorf("字幕服务代理 TLS 握手失败：%w", err))
		}
		conn = proxyTLS
	}
	target := net.JoinHostPort(ip.String(), port)
	if proxyScheme == "socks5" || proxyScheme == "socks5h" {
		if err := asrSOCKS5Tunnel(conn, proxy, ip, port); err != nil {
			return fail(err)
		}
	} else {
		headers := make(http.Header)
		if base.GetProxyConnectHeader != nil {
			connectHeaders, hErr := base.GetProxyConnectHeader(setupCtx, proxy, net.JoinHostPort(host, port))
			if hErr != nil {
				return fail(fmt.Errorf("字幕服务代理请求头生成失败：%w", hErr))
			}
			for key, values := range connectHeaders {
				headers[key] = append([]string(nil), values...)
			}
		} else {
			for key, values := range base.ProxyConnectHeader {
				headers[key] = append([]string(nil), values...)
			}
		}
		if proxy.User != nil {
			username := proxy.User.Username()
			pass, _ := proxy.User.Password()
			headers.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+pass)))
		}
		var request strings.Builder
		fmt.Fprintf(&request, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
		for key, values := range headers {
			for _, value := range values {
				if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(value, "\r\n") {
					return fail(errProviderMetadataEndpoint)
				}
				fmt.Fprintf(&request, "%s: %s\r\n", key, value)
			}
		}
		request.WriteString("\r\n")
		if _, err := io.WriteString(conn, request.String()); err != nil {
			return fail(err)
		}
		// Bound the CONNECT answer with the same 64 KiB head budget as the ASR
		// download tunnel; the limiter turns pass-through once the final 2xx
		// head is accepted so the origin TLS handshake is never capped.
		reader, err := asrReadProxyConnectResponse(conn)
		if err != nil {
			return fail(err)
		}
		if reader.Buffered() > 0 {
			conn = &asrBufferedConn{Conn: conn, reader: reader}
		}
	}
	if !useTLS {
		stop()
		_ = conn.SetDeadline(time.Time{})
		return conn, nil
	}
	// Inner TLS authenticates the origin even though CONNECT went to the IP.
	originTLS := tls.Client(conn, cloneASRTLSConfig(base.TLSClientConfig, host))
	if err := originTLS.HandshakeContext(setupCtx); err != nil {
		return fail(fmt.Errorf("字幕服务 TLS 握手失败：%w", err))
	}
	// The handshake is done; idle keep-alive connections are no longer tied to
	// the request that opened them.
	stop()
	_ = originTLS.SetDeadline(time.Time{})
	return originTLS, nil
}

func (t *providerMetadataGuardTransport) Unwrap() http.RoundTripper { return t.base }

func (t *providerMetadataGuardTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
	t.mu.Lock()
	transports := make([]*http.Transport, 0, len(t.pinned))
	for _, tr := range t.pinned {
		transports = append(transports, tr)
	}
	t.mu.Unlock()
	for _, tr := range transports {
		tr.CloseIdleConnections()
	}
}

// Translator is safe for concurrent use. Construct one with NewTranslator and
// reuse it across subtitle requests.
type Translator struct {
	mu            sync.Mutex
	config        TranslatorConfig
	configVersion uint64
	cache         map[string]string
	cacheOrder    []string // insertion order of cache keys, for age-based eviction
	failureCache  map[string]failureEntry
	inFlight      map[string]*inFlightCall
	activeCalls   int // includes canceled calls and calls from prior configurations until they exit
	edge          *edgeTokenCache
	breakers      map[Provider]*providerBreaker
	sem           chan struct{} // bounds concurrent provider requests

	// customProxyClient is built once per configuration and reused by every
	// request; UpdateConfig and Close release the previous client's idle
	// connections.
	customProxyClient *http.Client
	customProxyErr    error
}

// failureEntry remembers when a translation failed and why, so a cached
// failure still tells the caller the real cause (for example an invalid key).
type failureEntry struct {
	at  time.Time
	err error
}

// providerBreaker backs a provider off after an authentication, quota, or
// rate-limit rejection so a live subtitle stream does not hammer an endpoint
// that will keep refusing it (and risk an account ban).
type providerBreaker struct {
	until    time.Time
	failures int
	err      error
}

const (
	breakerMinBackoff = 30 * time.Second
	breakerMaxBackoff = 5 * time.Minute

	// maxConcurrentProviderRequests bounds simultaneous provider calls from
	// one Translator.
	maxConcurrentProviderRequests = 4
	maxPendingTranslations        = 64
)

// breakerTripsOn reports whether err is a provider rejection that should open
// the circuit breaker.
func breakerTripsOn(err error) bool {
	var reqErr *TranslationRequestError
	if errors.As(err, &reqErr) {
		switch translationStatusErrorCode(reqErr.StatusCode) {
		case TransErrAuthFailed, TransErrQuotaExceeded, TransErrRateLimited:
			return true
		}
		switch reqErr.Code {
		case TransErrAuthFailed, TransErrQuotaExceeded, TransErrRateLimited:
			return true
		}
		if reqErr.StatusCode == http.StatusServiceUnavailable && reqErr.RetryAfter > 0 {
			return true
		}
	}
	return false
}

// breakerDelay returns how long to back off after the failures-th consecutive
// rejection: the server's Retry-After when it sent one, otherwise 30s doubling
// up to 5m.
func breakerDelay(err error, failures int) time.Duration {
	var reqErr *TranslationRequestError
	if errors.As(err, &reqErr) && reqErr.RetryAfter > 0 {
		return min(max(reqErr.RetryAfter, time.Second), maxRetryAfter)
	}
	delay := breakerMinBackoff
	for i := 1; i < failures && delay < breakerMaxBackoff; i++ {
		delay *= 2
	}
	return min(delay, breakerMaxBackoff)
}

type inFlightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int // protected by Translator.mu
	result  string
	err     error
}

func NewTranslator(config TranslatorConfig) *Translator {
	t := &Translator{}
	t.UpdateConfig(config)
	return t
}

// ConfigVersion returns a monotonically increasing generation bumped on every UpdateConfig.
func (t *Translator) ConfigVersion() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.configVersion
}

// UpdateConfig invalidates cached translations, failures, and Edge credentials.
// Calls already in progress may complete against their original configuration.
// A custom proxy client is rebuilt here (never per request) and the previous
// client's idle connections are closed.
func (t *Translator) UpdateConfig(config TranslatorConfig) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.config = normalizeConfig(config)
	t.configVersion++
	t.cache = make(map[string]string)
	t.cacheOrder = nil
	t.failureCache = make(map[string]failureEntry)
	t.breakers = make(map[Provider]*providerBreaker)
	if t.sem == nil {
		t.sem = make(chan struct{}, maxConcurrentProviderRequests)
	}
	t.inFlight = make(map[string]*inFlightCall)
	t.edge = &edgeTokenCache{gate: make(chan struct{}, 1)}
	previous := t.customProxyClient
	t.customProxyClient, t.customProxyErr = newCustomProxyClient(t.config)
	if previous != nil && previous != t.customProxyClient {
		previous.CloseIdleConnections()
	}
}

// newCustomProxyClient builds the pooled client for a custom proxy setting.
// A nil client with a nil error means no custom proxy is configured.
func newCustomProxyClient(config TranslatorConfig) (*http.Client, error) {
	if !config.UseCustomProxy {
		return nil, nil
	}
	client, err := source.NewHTTPClient(15*time.Second, source.ProxyConfig{
		UseCustomProxy:  true,
		CustomProxyType: config.CustomProxyType,
		CustomProxyAddr: config.CustomProxyAddr,
	})
	if err != nil {
		return nil, fmt.Errorf("invalid translation proxy: %w", err)
	}
	// Install the guard on a private transport. The source client shares its
	// transport with playback and source downloads.
	client, _ = source.CloneClientWithProxy(client, source.BaseHTTPTransport(client.Transport).Proxy)
	source.BaseHTTPTransport(client.Transport).DialContext = translationDialer.DialContext
	client.Transport = guardProviderMetadata(client.Transport)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client, nil
}

// Close releases idle connections held by the cached custom-proxy client while
// keeping the client itself reusable. The Translator can keep translating
// afterwards: the next request reuses the same pooled client (or the settings
// configured by the last UpdateConfig), so closing sockets never breaks a
// custom-proxy configuration.
func (t *Translator) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	client := t.customProxyClient
	t.mu.Unlock()
	if client != nil {
		client.CloseIdleConnections()
	}
}

// AvailableCapacity reports how many additional pending translation calls the
// translator can accept before returning ErrTranslationBusy.
func (t *Translator) AvailableCapacity() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	avail := maxPendingTranslations - t.activeCalls
	t.mu.Unlock()
	if avail < 0 {
		return 0
	}
	return avail
}

func normalizeConfig(config TranslatorConfig) TranslatorConfig {
	if config.Provider == "" {
		config.Provider = ProviderSystem
	}
	config.SourceLang = strings.TrimSpace(config.SourceLang)
	if config.SourceLang == "" || strings.EqualFold(config.SourceLang, "auto") {
		config.SourceLang = "auto"
	} else {
		config.SourceLang = canonicalLanguage(config.SourceLang)
	}
	config.TargetLang = strings.TrimSpace(config.TargetLang)
	if config.TargetLang == "" || strings.EqualFold(config.TargetLang, "auto") {
		config.TargetLang = langSimplifiedChinese
	} else {
		config.TargetLang = canonicalLanguage(config.TargetLang)
	}
	if config.TencentRegion == "" {
		config.TencentRegion = "ap-guangzhou"
	}
	if config.LLMMaxContextLines == 0 {
		config.LLMMaxContextLines = defaultContextLines
	}
	config.LLMMaxContextLines = min(max(config.LLMMaxContextLines, 1), maxContextLines)
	return config
}

func (c TranslatorConfig) resolved() (TranslatorConfig, error) {
	if c.Provider != ProviderSystem {
		return c, nil
	}
	switch c.SystemFallback {
	case ProviderMicrosoft:
		c.Provider = ProviderMicrosoft
		c.HasCustomMicrosoft = false
	case ProviderGoogle:
		c.Provider = ProviderGoogle
		c.HasCustomGoogle = false
	default:
		return c, &TranslationRequestError{
			Code:     TransErrSystemUnavailable,
			Provider: ProviderSystem,
			Message:  "系统翻译不可用",
			Err:      ErrSystemTranslationUnavailable,
		}
	}
	return c, nil
}

// Translate translates one subtitle. For LLM requests, only the context sent
// with the request participates in the cache key.
func (t *Translator) Translate(ctx context.Context, text string, contextLines []string, media MediaContext) (string, error) {
	return t.TranslateWithSource(ctx, text, contextLines, media, "")
}

// TranslateWithSource translates one subtitle with an optional per-request
// source language override. An empty sourceLang uses the configured source
// language, so existing callers keep their exact behavior.
//
// The effective source language is part of the cache key and the in-flight
// coalescing key. Cue translation may request auto-detection while live ASR
// knows the model's language (for example en or yue); without the source in
// the key, one result would be served for the other and their provider
// requests would be merged even though they ask different questions.
func (t *Translator) TranslateWithSource(ctx context.Context, text string, contextLines []string, media MediaContext, sourceLang string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}
	text = truncateRunes(text, maxTranslateTextRunes)
	override := strings.TrimSpace(sourceLang)

	t.mu.Lock()
	config := t.config
	if override != "" {
		config.SourceLang = override
	}
	config, err := normalizeConfig(config).resolved()
	if err != nil {
		t.mu.Unlock()
		return "", err
	}
	var llmMessage string
	cacheText := text
	if config.Provider == ProviderLLM {
		llmMessage = llmUserMessage(config, text, contextLines, media)
		cacheText = llmMessage
	}
	key := "src=" + config.SourceLang + "\x00" + cacheText
	if result, ok := t.cache[key]; ok {
		t.mu.Unlock()
		return result, nil
	}
	if failed, ok := t.failureCache[key]; ok {
		if time.Since(failed.at) < failureCacheTTL {
			t.mu.Unlock()
			return "", recentFailure(failed.err)
		}
		delete(t.failureCache, key)
	}
	if err := t.providerBackoffLocked(config.Provider); err != nil {
		t.mu.Unlock()
		return "", err
	}

	version := t.configVersion
	proxyClient, proxyErr := t.customProxyClient, t.customProxyErr
	call := t.inFlight[key]
	if call == nil {
		if t.activeCalls >= maxPendingTranslations {
			t.mu.Unlock()
			return "", ErrTranslationBusy
		}
		// A subscriber cancellation only stops the request once all subscribers
		// have left. The HTTP client provides the request deadline.
		requestCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &inFlightCall{done: make(chan struct{}), cancel: cancel}
		t.inFlight[key] = call
		t.activeCalls++
		go t.translateShared(requestCtx, call, version, config, t.edge, proxyClient, proxyErr, t.sem, text, llmMessage, key)
	}
	call.waiters++
	t.mu.Unlock()

	select {
	case <-call.done:
		return call.result, call.err
	case <-ctx.Done():
		t.mu.Lock()
		call.waiters--
		if call.waiters == 0 && t.configVersion == version && t.inFlight[key] == call {
			delete(t.inFlight, key)
		}
		if call.waiters == 0 {
			call.cancel()
		}
		t.mu.Unlock()
		return "", ctx.Err()
	}
}

// recentFailure wraps the cached cause so callers can match
// ErrTranslationRecentlyFailed and still see why the translation failed.
func recentFailure(cause error) error {
	if cause == nil {
		return ErrTranslationRecentlyFailed
	}
	return fmt.Errorf("%w: %w", ErrTranslationRecentlyFailed, cause)
}

func (t *Translator) translateShared(ctx context.Context, call *inFlightCall, version uint64, config TranslatorConfig, edge *edgeTokenCache, proxyClient *http.Client, proxyErr error, sem chan struct{}, text, llmMessage, key string) {
	// close(call.done) must run on every path (it is registered first, so it
	// runs last): a waiter blocked on done would otherwise hang forever.
	defer close(call.done)
	defer call.cancel()
	defer func() {
		// Last-resort guard for a panic in the bookkeeping below. The
		// deferred Unlock registered there has already run.
		t.mu.Lock()
		defer t.mu.Unlock()
		t.activeCalls--
		if r := recover(); r != nil {
			if call.err == nil {
				call.result, call.err = "", fmt.Errorf("translation failed unexpectedly: %v", r)
			}
			if t.inFlight[key] == call {
				delete(t.inFlight, key)
			}
		}
	}()
	// Publish this request's outcome before another queued line takes its slot.
	if sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			call.err = ctx.Err()
			return
		}
	}
	t.mu.Lock()
	if t.configVersion == version {
		if call.err = t.providerBackoffLocked(config.Provider); call.err != nil {
			if t.inFlight[key] == call {
				delete(t.inFlight, key)
			}
			t.mu.Unlock()
			return
		}
	}
	t.mu.Unlock()
	call.result, call.err = runProviderRequest(ctx, config, edge, proxyClient, proxyErr, text, llmMessage)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.configVersion == version && t.inFlight[key] == call {
		// Only the registered call may update provider state. A request whose
		// last subscriber canceled can still return a late provider response.
		t.recordBreakerLocked(config.Provider, call.err)
		delete(t.inFlight, key)
		if call.err == nil {
			t.cacheTranslationLocked(key, call.result)
		} else if ctx.Err() == nil && !errors.Is(call.err, errLLMTruncated) {
			now := time.Now()
			if len(t.failureCache) >= maxCacheEntries {
				for key, failed := range t.failureCache {
					if now.Sub(failed.at) >= failureCacheTTL {
						delete(t.failureCache, key)
					}
				}
			}
			if len(t.failureCache) < maxCacheEntries {
				t.failureCache[key] = failureEntry{at: now, err: call.err}
			}
		}
	}
}

// runProviderRequest converts a provider panic into an error for its subscribers.
func runProviderRequest(ctx context.Context, config TranslatorConfig, edge *edgeTokenCache, proxyClient *http.Client, proxyErr error, text, llmMessage string) (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			result, err = "", fmt.Errorf("%s translation: provider panic: %v", config.Provider, r)
		}
	}()
	return requestTranslation(ctx, config, edge, proxyClient, proxyErr, text, llmMessage)
}

func (t *Translator) providerBackoffLocked(provider Provider) error {
	if breaker := t.breakers[provider]; breaker != nil && time.Now().Before(breaker.until) {
		return recentFailure(breaker.err)
	}
	return nil
}

// recordBreakerLocked opens, extends, or clears the provider's circuit breaker
// from one request outcome. Callers hold t.mu.
func (t *Translator) recordBreakerLocked(provider Provider, err error) {
	switch {
	case err == nil:
		// A request already in flight when another was rejected cannot end
		// the provider's advertised cooldown.
		if breaker := t.breakers[provider]; breaker != nil && !time.Now().Before(breaker.until) {
			delete(t.breakers, provider)
		}
	case breakerTripsOn(err):
		breaker := t.breakers[provider]
		if breaker == nil {
			breaker = &providerBreaker{}
			t.breakers[provider] = breaker
		}
		breaker.failures++
		if until := time.Now().Add(breakerDelay(err, breaker.failures)); until.After(breaker.until) {
			breaker.until = until
			breaker.err = err
		}
	}
}

// cacheTranslationLocked stores a translation and evicts the oldest quarter of
// the cache when it is full. A full clear would reprocess every visible
// subtitle at once; age-based eviction keeps the popular recent tail.
func (t *Translator) cacheTranslationLocked(key, value string) {
	if len(t.cache) >= maxCacheEntries {
		t.evictOldestCacheLocked(len(t.cache) / cacheEvictionRatio)
	}
	if _, exists := t.cache[key]; !exists {
		t.cacheOrder = append(t.cacheOrder, key)
	}
	t.cache[key] = value
}

func (t *Translator) evictOldestCacheLocked(count int) {
	if count < 1 {
		count = 1
	}
	if count > len(t.cacheOrder) {
		count = len(t.cacheOrder)
	}
	for _, key := range t.cacheOrder[:count] {
		delete(t.cache, key)
	}
	remaining := copy(t.cacheOrder, t.cacheOrder[count:])
	t.cacheOrder = t.cacheOrder[:remaining]
}

// TestConnection sends an uncached English sample to the configured provider.
func (t *Translator) TestConnection(ctx context.Context) (latency time.Duration, sample string, err error) {
	start := time.Now()
	t.mu.Lock()
	config, edge := normalizeConfig(t.config), t.edge
	proxyClient, proxyErr := t.customProxyClient, t.customProxyErr
	t.mu.Unlock()
	config, err = config.resolved()
	if err != nil {
		return time.Since(start), "", err
	}

	const text = "Hello world"
	config.SourceLang = "en"
	sample, err = requestTranslation(ctx, config, edge, proxyClient, proxyErr, text, llmUserMessage(config, text, nil, MediaContext{}))
	return time.Since(start), sample, err
}

func requestTranslation(ctx context.Context, config TranslatorConfig, edge *edgeTokenCache, proxyClient *http.Client, proxyErr error, text, llmMessage string) (string, error) {
	ctx = withTranslatorProxy(ctx, translatorProxySettings{
		config: source.ProxyConfig{
			UseSystemProxy:  !config.DisableSystemProxy,
			UseCustomProxy:  config.UseCustomProxy,
			CustomProxyType: config.CustomProxyType,
			CustomProxyAddr: config.CustomProxyAddr,
		},
		client: proxyClient,
		err:    proxyErr,
	})
	ctx = withRedactions(ctx, translationSecrets(config, text, llmMessage)...)
	var result string
	var err error
	switch config.Provider {
	case ProviderLLM:
		result, err = requestLLM(ctx, config, llmMessage)
	case ProviderMicrosoft:
		result, err = requestMicrosoft(ctx, config, edge, text)
	case ProviderGoogle:
		result, err = requestGoogle(ctx, config, text)
	case ProviderDeepL:
		result, err = requestDeepL(ctx, config, text)
	case ProviderTencent:
		result, err = requestTencent(ctx, config, text)
	case ProviderMTranServer:
		result, err = requestMTranServer(ctx, config, text)
	default:
		return "", fmt.Errorf("unknown translation provider %q", config.Provider)
	}
	if err != nil {
		var reqErr *TranslationRequestError
		if errors.As(err, &reqErr) && reqErr.Provider == "" {
			reqErr.Provider = config.Provider
		}
		return "", fmt.Errorf("%s translation: %w", config.Provider, err)
	}
	result = strings.TrimSpace(result)
	if result == "" {
		return "", fmt.Errorf("%s translation: empty translation response", config.Provider)
	}
	return result, nil
}

// translationSecrets lists the credentials and request text of one translation
// so provider error bodies that echo them back can be scrubbed.
func translationSecrets(config TranslatorConfig, text, llmMessage string) []string {
	secrets := []string{
		config.MicrosoftAPIKey, config.GoogleAPIKey, config.DeepLAuthKey, config.TencentSecretID,
		config.TencentSecretKey, config.MTranServerAPIKey, config.LLMAPIKey, text,
	}
	if config.Provider == ProviderLLM {
		secrets = append(secrets, llmMessage)
		for line := range strings.SplitSeq(llmMessage, "\n") {
			if line = strings.TrimSpace(line); len([]rune(line)) >= 4 {
				secrets = append(secrets, line)
			}
		}
	}
	return secrets
}
