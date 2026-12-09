package source

import (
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
	"os"
	"path"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unsafe"

	"github.com/MoeForge/moego/regexp"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/idna"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
)

// ProxyConfig configures proxy behavior for live-TV source HTTP requests.
type ProxyConfig struct {
	UseSystemProxy  bool
	UseCustomProxy  bool
	CustomProxyType string // "HTTP", "HTTPS", "SOCKS5", or "SOCKS5H"
	CustomProxyAddr string // "host:port" or full URL
}

// ParseProxyURL validates and builds a proxy URL for HTTP(S) or SOCKS5(H) settings.
// When a supported proxyType is specified, conflicting protocol families are rejected.
// When proxyType is empty (e.g. environment proxy variables), any supported scheme is accepted.
func ParseProxyURL(proxyType, rawAddr string) (*url.URL, error) {
	addr := strings.TrimSpace(rawAddr)
	if addr == "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "已启用自定义代理，但代理地址为空（请填写 host:port）"}
	}
	if strings.ContainsAny(addr, " \t\r\n") {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "自定义代理地址格式无效，不能包含空白字符"}
	}
	pt := strings.ToUpper(strings.TrimSpace(proxyType))
	defaultScheme := "http"
	switch pt {
	case "HTTPS", "SOCKS5", "SOCKS5H":
		defaultScheme = strings.ToLower(pt)
	}
	full := addr
	if !strings.Contains(full, "://") {
		full = defaultScheme + "://" + full
	}
	u, err := url.Parse(full)
	if err != nil || u.Host == "" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("自定义代理地址格式无效：%s", redactProxyAddr(addr))}
	}
	schemeLower := strings.ToLower(u.Scheme)
	switch schemeLower {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("不支持的代理协议：%s", u.Scheme)}
	}
	switch pt {
	case "SOCKS5", "SOCKS5H":
		if schemeLower != "socks5" && schemeLower != "socks5h" {
			return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("当前已选择 %s 代理，地址协议与所选类型冲突：%s", pt, u.Scheme)}
		}
	case "HTTP", "HTTPS":
		if schemeLower != "http" && schemeLower != "https" {
			return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("当前已选择 %s 代理，地址协议与所选类型冲突：%s", pt, u.Scheme)}
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n <= 0 || n > 65535 {
			return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: fmt.Sprintf("自定义代理端口无效：%s", port)}
		}
	} else if pt != "" && strings.HasPrefix(schemeLower, "socks5") {
		return nil, &model.SourceError{Kind: model.ErrKindValidation, Detail: "SOCKS5 代理地址必须包含端口号（格式 host:port）"}
	}
	return withDefaultSOCKSPort(u), nil
}

func isValidURLScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha {
				return false
			}
		} else if !isAlpha && !isDigit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// redactProxyAddr masks proxy credentials in raw address strings before reporting validation errors,
// including malformed URLs where unescaped '/', '?', '#', '@', or '://' appear inside the password.
func redactProxyAddr(raw string) string {
	lead := 0
	if i := strings.Index(raw, "://"); i > 0 && isValidURLScheme(raw[:i]) {
		lead = i + 3
	}
	rest := raw[lead:]
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return raw
	}
	userinfo := rest[:at]
	if colon := strings.IndexByte(userinfo, ':'); colon >= 0 {
		return raw[:lead+colon] + ":***" + rest[at:]
	}
	return raw[:lead] + "***" + rest[at:]
}

func withDefaultSOCKSPort(u *url.URL) *url.URL {
	if u == nil || u.Hostname() == "" || u.Port() != "" || (u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return u
	}
	normalized := *u
	normalized.Host = net.JoinHostPort(u.Hostname(), "1080")
	return &normalized
}

// NewHTTPClient returns an HTTP client configured with timeout and proxy preferences.
// Clients sharing a proxy policy share one pooled *http.Transport (see pooledHTTPTransport),
// so repeated per-channel client construction reuses connection pools and TLS state.
// The transport is wrapped in retryingRoundTripper, which applies APTV's AFRetrier
// retry/backoff policy to idempotent requests.
func NewHTTPClient(timeout time.Duration, proxy ProxyConfig) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	key, proxyURL, system, err := normalizeProxyConfig(proxy)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		// Timeout stays per client: two clients may share a transport with different deadlines.
		Timeout:   timeout,
		Transport: pooledHTTPTransport(key, proxyURL, system),
	}, nil
}

// defaultRetryBackoff matches APTV's AFRetrier: two retries with short
// exponential backoff for transient connection failures.
var defaultRetryBackoff = [...]time.Duration{150 * time.Millisecond, 350 * time.Millisecond}

// retryingRoundTripper implements AFRetrier-style retry/backoff on top of a
// RoundTripper. Only idempotent GET/HEAD requests are retried, and only for
// transient transport/connection failures (EOF, connection reset, temporary
// network errors). HTTP error responses, canceled/deadline-exceeded requests,
// TLS certificate failures and invalid hosts are returned unchanged.
type retryingRoundTripper struct {
	base    http.RoundTripper
	backoff []time.Duration                            // nil means defaultRetryBackoff
	sleep   func(context.Context, time.Duration) error // nil means a context-aware timer
}

// RoundTrip retries transient transport failures of idempotent requests. A
// request whose context is already done is never retried, so client timeouts
// and explicit cancellation keep their single-shot semantics.
func (rt *retryingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	// Pin the route before the first attempt. Every retry clones this request's
	// context, so a guard below reads the first routing decision instead of
	// calling its policy again and possibly switching from the proxy to an
	// unguarded direct dial between attempts.
	req = withProxyRouteMemo(req)
	resp, err := base.RoundTrip(req)
	if err == nil || !retryEligibleRequest(req) || !retryableTransportError(err) {
		return resp, err
	}
	if req.Context().Err() != nil {
		return resp, err
	}
	closeResponseBody(resp)
	lastErr := err
	for _, delay := range rt.backoffDelays() {
		if waitErr := rt.wait(req.Context(), delay); waitErr != nil {
			return nil, waitErr
		}
		attempt := req.Clone(req.Context())
		if req.Body != nil && req.Body != http.NoBody {
			// GET/HEAD bodies are rare; replay them only when the caller supplied
			// a rewind function, which http.NewRequest does for common readers.
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return nil, lastErr
			}
			attempt.Body = body
		}
		resp, err = base.RoundTrip(attempt)
		if err == nil {
			return resp, nil
		}
		closeResponseBody(resp)
		lastErr = err
		if req.Context().Err() != nil || !retryableTransportError(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

// Unwrap exposes the effective RoundTripper for transport inspection helpers.
func (rt *retryingRoundTripper) Unwrap() http.RoundTripper {
	if rt == nil {
		return nil
	}
	if rt.base == nil {
		return http.DefaultTransport
	}
	return rt.base
}

// CloseIdleConnections forwards teardown to the explicitly wrapped transport.
// For clients built by NewHTTPClient, this closes the shared pool for the proxy policy.
func (rt *retryingRoundTripper) CloseIdleConnections() {
	if rt == nil || rt.base == nil {
		return
	}
	if closer, ok := rt.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (rt *retryingRoundTripper) backoffDelays() []time.Duration {
	if rt.backoff != nil {
		return rt.backoff
	}
	return defaultRetryBackoff[:]
}

func (rt *retryingRoundTripper) wait(ctx context.Context, d time.Duration) error {
	if rt.sleep != nil {
		return rt.sleep(ctx, d)
	}
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// retryEligibleRequest reports whether req may be replayed: only GET/HEAD, and
// only when its body is absent or rewindable.
func retryEligibleRequest(req *http.Request) bool {
	if req == nil {
		return false
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodHead:
	default:
		return false
	}
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

// retryableTransportError reports whether err is a transient transport or
// connection failure worth retrying. Permanent failures (bad host, TLS
// certificate problems, canceled contexts) are never retried, and HTTP status
// codes are responses rather than transport errors, so they never reach here.
func retryableTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// A nonexistent host or a certificate that cannot verify will not heal on retry.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsNotFound {
			return false
		}
		return dnsErr.IsTimeout || dnsErr.IsTemporary
	}
	var certVerifyErr *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidCert x509.CertificateInvalidError
	var systemRootsErr x509.SystemRootsError
	var insecureAlgorithm x509.InsecureAlgorithmError
	var recordHeaderErr tls.RecordHeaderError
	if errors.As(err, &certVerifyErr) || errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameErr) || errors.As(err, &invalidCert) ||
		errors.As(err, &systemRootsErr) || errors.As(err, &insecureAlgorithm) ||
		errors.As(err, &recordHeaderErr) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if matchesSocketError(err, syscall.ETIMEDOUT) || matchesSocketError(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || matchesSocketError(err, syscall.ECONNABORTED) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	// Some proxies and portal stacks return bare string errors for dropped
	// connections; recognize the well-known transient messages.
	msg := err.Error()
	for _, transient := range [...]string{
		"connection reset by peer", "broken pipe", "unexpected EOF",
		"http2: server sent GOAWAY", "server closed idle connection",
	} {
		if strings.Contains(msg, transient) {
			return true
		}
	}
	return false
}

func closeResponseBody(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
}

// BaseHTTPTransport returns the pooled *http.Transport behind rt, unwrapping
// the retrying transport installed by NewHTTPClient. It reports nil for a
// foreign or nil RoundTripper.
func BaseHTTPTransport(rt http.RoundTripper) *http.Transport {
	for depth := 0; rt != nil && depth < 16; depth++ {
		switch t := rt.(type) {
		case *http.Transport:
			return t
		case interface{ Unwrap() http.RoundTripper }:
			rt = t.Unwrap()
		default:
			return nil
		}
	}
	return nil
}

// TransportWrapper preserves request policy when a transport's base is rebuilt.
// A nil base represents http.DefaultTransport. CloneWithBase returns a new
// wrapper that owns the replacement base's idle-connection lifecycle.
type TransportWrapper interface {
	http.RoundTripper
	Unwrap() http.RoundTripper
	CloneWithBase(http.RoundTripper) http.RoundTripper
}

// CloneClientWithProxy returns a shallow copy of client whose reachable
// connection stack is rebuilt around a clone carrying proxyFunc. Known wrapper
// layers are rebuilt instead of flattened: a *retryingRoundTripper keeps its
// backoff and sleep hook, and a *restrictedDialTransport keeps its guarded
// direct side while its proxied side reads the proxy URL that guard selected.
// proxyFunc is therefore evaluated once per request, inside the guard only: the
// proxied transport can never re-run a stateful policy, disagree with it, and
// fall back to an unguarded direct dial. A transport that hides its connections
// behind an opaque RoundTripper is kept as it is, because replacing it would
// silently drop whatever policy it implements. A nil transport resolves to
// http.DefaultTransport, which is inspected like any other layer. The returned
// cleanup func closes idle connections on every transport this call cloned,
// never on the caller's borrowed transports.
func CloneClientWithProxy(client *http.Client, proxyFunc func(*http.Request) (*url.URL, error)) (*http.Client, func()) {
	noop := func() {}
	if client == nil {
		return nil, noop
	}
	var closers []func()
	transport, ok := cloneRoundTripperWithProxy(client.Transport, proxyFunc, &closers)
	if !ok {
		return client, noop
	}
	cloned := *client
	cloned.Transport = transport
	return &cloned, func() {
		for _, closeIdle := range closers {
			if closeIdle != nil {
				closeIdle()
			}
		}
	}
}

// cloneRoundTripperWithProxy rebuilds one layer of a transport stack so that the
// connection setup underneath uses proxyFunc. It reports false when no such
// setup is reachable and the original stack must be kept intact.
func cloneRoundTripperWithProxy(rt http.RoundTripper, proxyFunc func(*http.Request) (*url.URL, error), closers *[]func()) (http.RoundTripper, bool) {
	return cloneRoundTripperWithProxyDepth(rt, proxyFunc, closers, 0)
}

// cloneRoundTripperWithProxyDepth bounds the rebuild the way BaseHTTPTransport
// bounds its unwrap: http.DefaultTransport may itself be a wrapper whose inner
// transport is nil, and resolving that nil through the default again would
// otherwise recurse without end.
func cloneRoundTripperWithProxyDepth(rt http.RoundTripper, proxyFunc func(*http.Request) (*url.URL, error), closers *[]func(), depth int) (http.RoundTripper, bool) {
	if depth > 16 {
		return nil, false
	}
	if rt == nil {
		// A nil transport means net/http would use http.DefaultTransport. That
		// variable is replaceable and may hold a guarded or exotic RoundTripper
		// whose policy must survive the clone, so resolve it and rebuild through
		// the same layer-preserving logic instead of synthesizing a bare
		// *http.Transport that would silently drop the guard.
		if def := http.DefaultTransport; def != nil {
			return cloneRoundTripperWithProxyDepth(def, proxyFunc, closers, depth+1)
		}
		return cloneHTTPTransportWithProxy(nil, proxyFunc, closers), true
	}
	switch layer := rt.(type) {
	case *http.Transport:
		return cloneHTTPTransportWithProxy(layer, proxyFunc, closers), true
	case *retryingRoundTripper:
		if layer == nil {
			return cloneHTTPTransportWithProxy(nil, proxyFunc, closers), true
		}
		inner, ok := cloneRoundTripperWithProxyDepth(layer.Unwrap(), proxyFunc, closers, depth+1)
		if !ok {
			return nil, false
		}
		// Shallow-copy the layer so custom backoff and sleep hooks survive.
		clone := *layer
		clone.base = inner
		return &clone, true
	case *restrictedDialTransport:
		if layer == nil {
			return cloneHTTPTransportWithProxy(nil, proxyFunc, closers), true
		}
		// The proxied side must never re-run the caller's policy: a second,
		// stateful or time-varying evaluation could disagree with the first and
		// dial directly without the restricted dial guard. It reads exactly the
		// proxy URL the guard already pinned into the request context.
		proxied, ok := cloneRoundTripperWithProxyDepth(layer.proxied, selectedProxyFromContext, closers, depth+1)
		if !ok {
			return nil, false
		}
		// Keep the caller's guarded direct side: its dial guard is exactly what
		// must survive the clone. Only the proxied side is rebuilt around the new
		// proxy policy, and it stays owned by this clone.
		guard := &restrictedDialTransport{
			policy:        proxyFunc,
			direct:        layer.direct,
			proxied:       proxied,
			altProto:      layer.altProto,
			externalHTTP2: layer.externalHTTP2,
		}
		guard.closers = make([]func(), 2, max(2, len(layer.closers)))
		if closer, ok := proxied.(interface{ CloseIdleConnections() }); ok {
			guard.closers[1] = closer.CloseIdleConnections
		}
		// Hooks beyond the direct/proxied pair belong to neither rebuilt side.
		if len(layer.closers) > 2 {
			guard.closers = append(guard.closers, layer.closers[2:]...)
		}
		return guard, true
	default:
		// An opaque RoundTripper (a test double, a tracing wrapper, another
		// package's guard) cannot be rebuilt without losing its behaviour, and
		// flattening its Unwrap chain would discard that policy.
		return nil, false
	}
}

// WithDisabledCompression returns a shallow copy of client whose reachable
// *http.Transport layers have DisableCompression set, preserving retry/backoff
// wrappers and restricted-dial guards (both direct and proxied halves, plus
// the configured proxy policy) without flattening opaque RoundTrippers. It
// reports whether a new transport clone was created so the caller can close
// its idle connections when done.
func WithDisabledCompression(client *http.Client) (*http.Client, bool) {
	if client == nil {
		return nil, false
	}
	rt, changed := disableCompressionRoundTripperDepth(client.Transport, 0)
	if !changed {
		return client, false
	}
	cp := *client
	cp.Transport = rt
	return &cp, true
}

func disableCompressionRoundTripperDepth(rt http.RoundTripper, depth int) (http.RoundTripper, bool) {
	if depth > 16 {
		return rt, false
	}
	if rt == nil {
		if def := http.DefaultTransport; def != nil {
			return disableCompressionRoundTripperDepth(def, depth+1)
		}
		return rt, false
	}
	switch layer := rt.(type) {
	case *http.Transport:
		if clone, changed := DisableTransportCompression(layer); changed {
			return clone, true
		}
		return rt, false
	case *retryingRoundTripper:
		if layer == nil {
			return rt, false
		}
		inner, changed := disableCompressionRoundTripperDepth(layer.Unwrap(), depth+1)
		if !changed {
			return rt, false
		}
		clone := *layer
		clone.base = inner
		return &clone, true
	case *restrictedDialTransport:
		if layer == nil {
			return rt, false
		}
		direct, directChanged := disableCompressionRoundTripperDepth(layer.direct, depth+1)
		proxied, proxiedChanged := disableCompressionRoundTripperDepth(layer.proxied, depth+1)
		if !directChanged && !proxiedChanged {
			return rt, false
		}
		guard := &restrictedDialTransport{
			policy:        layer.policy,
			direct:        direct,
			proxied:       proxied,
			altProto:      layer.altProto,
			externalHTTP2: layer.externalHTTP2,
		}
		// Register CloseIdleConnections only for sides cloned by this call so
		// tearing down the clone never closes idle connections owned by the caller.
		guard.closers = make([]func(), 2)
		if directChanged {
			if closer, ok := direct.(interface{ CloseIdleConnections() }); ok {
				guard.closers[0] = closer.CloseIdleConnections
			}
		}
		if proxiedChanged {
			if closer, ok := proxied.(interface{ CloseIdleConnections() }); ok {
				guard.closers[1] = closer.CloseIdleConnections
			}
		}
		return guard, true
	case TransportWrapper:
		inner, changed := disableCompressionRoundTripperDepth(layer.Unwrap(), depth+1)
		if !changed {
			return rt, false
		}
		return layer.CloneWithBase(inner), true
	default:
		return rt, false
	}
}

// ExternalHTTP2Config is the method set net/http's unexported
// http2ExternalTransportConfig requires from the handler registered through
// RegisterProtocol("http/2", handler). Every method is exported, so a wrapper
// declared in this package satisfies the net/http interface structurally.
//
// net/http consults this configuration in two places: alternateRoundTripper
// dispatches its RoundTrip for https requests when ExternalRoundTrip reports a
// caller-provided ConnPool, and the bundled HTTP/2 machinery reads the
// remaining settings (DisableCompression, MaxHeaderListSize, HTTP2Config, ...)
// through the same value.
type ExternalHTTP2Config interface {
	HTTP2Config() http.HTTP2Config
	DisableCompression() bool
	MaxHeaderListSize() int64
	IdleConnTimeout() time.Duration
	ConnFromContext(context.Context) net.Conn
	DialFromContext(ctx context.Context, network, addr string) (net.Conn, error)
	ExternalRoundTrip() bool
	RoundTrip(*http.Request) (*http.Response, error)
	Registered(*http.Transport)
}

// clonedHTTP2ExternalConfig replays a golang.org/x/net/http2 configuration onto
// a cloned transport. net/http's registerProtocol calls Registered(*Transport)
// to report the registration, and the x/net/http2 handler stores that transport
// in its lazyt1 field, so replaying the original handler would rebind the
// caller's *http2.Transport to the clone and race with concurrent cloning. The
// wrapper forwards every configuration query (DisableCompression,
// MaxHeaderListSize, IdleConnTimeout, HTTP2Config, ...) to the caller's handler
// and swallows Registered, keeping lazyt1 bound to the original transport.
type clonedHTTP2ExternalConfig struct {
	ExternalHTTP2Config
}

func (clonedHTTP2ExternalConfig) Registered(*http.Transport) {}

// guardedHTTP2ExternalConfig is replayed onto a dial guard's guarded half. The
// guard dispatches the external RoundTrip itself in net/http's order, so the
// half reports ExternalRoundTrip false: a configuration that answered
// http.ErrSkipAltProtocol at the guard must not be invoked a second time by the
// transport underneath, and the fallback proceeds exactly as net/http's own
// post-skip path does. Every other configuration query still reaches the
// caller's transport through the embedded wrapper.
type guardedHTTP2ExternalConfig struct {
	clonedHTTP2ExternalConfig
}

func (guardedHTTP2ExternalConfig) ExternalRoundTrip() bool { return false }

// CloneHTTPTransport returns a copy of tr carrying the same exported settings
// as Transport.Clone, plus every caller-installed URL-scheme protocol handler
// from Transport.RegisterProtocol. Transport.Clone deliberately ignores the
// unexported altProto map, so a plain Clone silently turns a transport that
// routes a scheme through a user handler into one that always dials the network
// for it. Copying the handlers keeps guard, compression and timeout rewrites
// from changing which RoundTripper answers a request.
//
// net/http's internal HTTP/2 hooks are rebuilt rather than copied verbatim:
// an external "http/2" configuration from golang.org/x/net/http2's
// ConfigureTransports is replayed through clonedHTTP2ExternalConfig so the
// clone inherits the caller's *http2.Transport settings without rebinding it,
// and the bundled stub net/http stores in TLSNextProto as its HTTP/2
// enablement signal is dropped when Transport.Clone copied it, so the clone
// initializes its own bundled HTTP/2 state instead of failing with
// "unexpected use of stub RoundTripper".
// A nil transport returns nil.
func CloneHTTPTransport(tr *http.Transport) *http.Transport {
	return cloneHTTPTransport(tr, true)
}

// CloneHTTPTransportWithoutCallerProtocols returns a copy of tr carrying the
// same settings as CloneHTTPTransport but omitting the URL-scheme handlers
// installed with Transport.RegisterProtocol. Dial guards dispatch those
// handlers themselves, in net/http's order, and build their underlying
// transports with this function so a handler that returns
// http.ErrSkipAltProtocol is invoked exactly once per request: once by the
// guard, never again by net/http inside the transport.
// A nil transport returns nil.
func CloneHTTPTransportWithoutCallerProtocols(tr *http.Transport) *http.Transport {
	return cloneHTTPTransport(tr, false)
}

func cloneHTTPTransport(tr *http.Transport, callerProtocols bool) *http.Transport {
	if tr == nil {
		return nil
	}
	clone := tr.Clone()
	// Transport.Clone runs the original transport's lazy HTTP/2 initialization,
	// which initializes an implicitly HTTP/2-enabled transport's TLSClientConfig
	// (NextProtos ["h2", "http/1.1"]) and copies that now-non-nil config onto
	// the clone. The clone itself has Protocols == nil and ForceAttemptHTTP2 ==
	// false, so its own protocols() would treat the copied TLSClientConfig as
	// caller-supplied and disable HTTP/2 while TLS still negotiates h2, sending
	// HTTP/1.1 over an h2 connection. Restore the enablement the original
	// transport genuinely configured; transports whose HTTP/2 was disabled by a
	// caller TLSClientConfig, Protocols set, or a custom TLSNextProto["h2"]
	// entry never configured the bundled implementation and stay untouched.
	if bundledHTTP2Configured(tr) && clone.Protocols == nil && !clone.ForceAttemptHTTP2 {
		clone.ForceAttemptHTTP2 = true
	}
	handlers := registeredProtocolHandlers(tr)
	replayExternalHTTP2Registration(clone, handlers, !callerProtocols)
	if callerProtocols {
		for scheme, handler := range handlers {
			if isInternalHTTP2ProtocolHandler(scheme, handler) {
				continue
			}
			clone.RegisterProtocol(scheme, handler)
		}
	}
	dropBundledHTTP2TLSNextProtoStub(tr, clone)
	return clone
}

// replayExternalHTTP2Registration re-registers the external HTTP/2
// configuration found in handlers onto clone through the read-only wrapper.
// An unknown handler layout is skipped: RegisterProtocol would panic on a
// value that does not implement net/http's interface.
//
// dispatchByCaller is true for a dial guard's guarded half: the guard already
// dispatched the external RoundTrip itself, so the replayed configuration
// reports ExternalRoundTrip false and a skipping handler involved a second time
// by the half can never happen. A wrapper replayed from an earlier guarded half
// keeps its suppression when the half is cloned again.
func replayExternalHTTP2Registration(clone *http.Transport, handlers map[string]http.RoundTripper, dispatchByCaller bool) {
	handler := handlers["http/2"]
	if handler == nil {
		return
	}
	switch wrapper := handler.(type) {
	case guardedHTTP2ExternalConfig:
		clone.RegisterProtocol("http/2", wrapper)
		return
	case clonedHTTP2ExternalConfig:
		if dispatchByCaller {
			clone.RegisterProtocol("http/2", guardedHTTP2ExternalConfig{clonedHTTP2ExternalConfig: wrapper})
			return
		}
		clone.RegisterProtocol("http/2", wrapper)
		return
	}
	if cfg, ok := handler.(ExternalHTTP2Config); ok {
		wrapper := clonedHTTP2ExternalConfig{ExternalHTTP2Config: cfg}
		if dispatchByCaller {
			clone.RegisterProtocol("http/2", guardedHTTP2ExternalConfig{clonedHTTP2ExternalConfig: wrapper})
			return
		}
		clone.RegisterProtocol("http/2", wrapper)
	}
}

// dropBundledHTTP2TLSNextProtoStub removes net/http's bundled HTTP/2
// enablement stub from a clone that Transport.Clone copied it onto.
//
// Transport.Clone runs the original transport's lazy HTTP/2 initialization and
// then copies TLSNextProto whenever the caller had supplied a non-nil map.
// configureHTTP2 stores a stub function under "h2" purely as the historical
// enablement signal; a transport with its own h2Transport handles HTTP/2
// before the TLSNextProto lookup ever happens. The clone does not inherit
// h2Transport, so a copied stub makes its own lazy initialization return early
// and real HTTP/2 connections then fail with "unexpected use of stub
// RoundTripper". Removing the key lets the clone configure its own HTTP/2 state
// from the copied Protocols and HTTP2 settings. Every other entry (including a
// caller-supplied "h2" handler) is left untouched: a caller handler makes
// onceSetNextProtoDefaults return before configureHTTP2, so the bundle never
// installs a stub in that case and the clone keeps using the caller's handler.
func dropBundledHTTP2TLSNextProtoStub(tr, clone *http.Transport) {
	if tr == nil || clone == nil || clone.TLSNextProto == nil {
		return
	}
	stub, ok := clone.TLSNextProto["h2"]
	if !ok || !isBundledHTTP2TLSNextProtoStub(stub) {
		return
	}
	if !bundledHTTP2Configured(tr) {
		return
	}
	delete(clone.TLSNextProto, "h2")
}

// isBundledHTTP2TLSNextProtoStub reports whether fn is the anonymous function
// net/http's (*Transport).configureHTTP2 stores under TLSNextProto["h2"].
func isBundledHTTP2TLSNextProtoStub(fn func(string, *tls.Conn) http.RoundTripper) bool {
	if fn == nil {
		return false
	}
	f := runtime.FuncForPC(reflect.ValueOf(fn).Pointer())
	if f == nil {
		return false
	}
	return strings.HasPrefix(f.Name(), "net/http.(*Transport).configureHTTP2.func")
}

// bundledHTTP2Configured reports whether net/http's bundled HTTP/2
// implementation initialized tr. configureHTTP2 installs the bundled "https"
// handler; a caller's own "https" registration can make that install fail
// after the bundled transport was created, so the h2Transport field is also
// consulted when this Go version still carries it. A future net/http that
// renames the field degrades to the handler check, which only skips removing
// the stub and never deletes a caller's handler.
func bundledHTTP2Configured(tr *http.Transport) bool {
	if tr == nil {
		return false
	}
	if isInternalHTTP2ProtocolHandler("https", registeredProtocolHandlers(tr)["https"]) {
		return true
	}
	field := reflect.ValueOf(tr).Elem().FieldByName("h2Transport")
	return field.IsValid() && field.Kind() == reflect.Pointer && !field.IsNil()
}

// registeredProtocolHandlers returns the immutable map net/http publishes in
// Transport's unexported altProto atomic.Value, or nil when the field is not
// recognized. Loading the atomic.Value through its own Load method (instead of
// reflecting on the payload inside it) synchronizes with net/http's lazy
// HTTP/2 initialization and with concurrent RegisterProtocol calls: the
// published map is copy-on-write and never mutated after Store, so iterating it
// is race-free. A future net/http that changes the field's layout is reported
// as having no registered protocols, which degrades callers to plain
// Transport.Clone behavior.
func registeredProtocolHandlers(tr *http.Transport) map[string]http.RoundTripper {
	if tr == nil {
		return nil
	}
	field := reflect.ValueOf(tr).Elem().FieldByName("altProto")
	if !field.IsValid() || !field.CanAddr() || field.Type() != reflect.TypeOf(atomic.Value{}) {
		return nil
	}
	handlers, _ := (*atomic.Value)(unsafe.Pointer(field.UnsafeAddr())).Load().(map[string]http.RoundTripper)
	return handlers
}

// isInternalHTTP2ProtocolHandler reports whether scheme/handler is an HTTP/2
// hook installed into net/http's altProto map rather than a caller-registered
// URL scheme handler:
//   - "https" with net/http's bundled http2RoundTripper /
//     http2noDialH2RoundTripper, installed lazily on first use.
//   - "http/2" (Go 1.27+), registered by golang.org/x/net/http2's
//     ConfigureTransports. CloneHTTPTransport replays it through
//     clonedHTTP2ExternalConfig, which keeps the caller's *http2.Transport
//     settings without invoking Registered and rebinding lazyt1 to the clone.
//
// The bundled "https" handler is not copied: Transport.Clone preserves
// Protocols and HTTP2 settings, so each clone initializes its own bundled HTTP/2
// state instead of sharing the original's.
func isInternalHTTP2ProtocolHandler(scheme string, handler http.RoundTripper) bool {
	if handler == nil {
		return false
	}
	if scheme == "http/2" {
		return true
	}
	if scheme != "https" {
		return false
	}
	t := reflect.TypeOf(handler)
	if t.PkgPath() != "net/http" {
		return false
	}
	switch t.Name() {
	case "http2RoundTripper", "http2noDialH2RoundTripper":
		return true
	}
	return false
}

// TransportHasRegisteredProtocols reports whether tr carries a caller-installed
// URL-scheme protocol handler from Transport.RegisterProtocol. Internal HTTP/2
// hooks (net/http's bundled "https" handler and Go 1.27+'s external "http/2"
// configuration hook) are not counted: they are infrastructure, not caller URL
// schemes. The map is inspected through its atomic.Value, never mutated.
func TransportHasRegisteredProtocols(tr *http.Transport) bool {
	for scheme, handler := range registeredProtocolHandlers(tr) {
		if !isInternalHTTP2ProtocolHandler(scheme, handler) {
			return true
		}
	}
	return false
}

// CallerRegisteredProtocols returns a copy of the URL-scheme handlers installed
// with Transport.RegisterProtocol, excluding net/http's internal HTTP/2 hooks
// (the external "http/2" configuration and the bundled "https" handler). It
// returns nil when the transport carries none. Dial guards call this so they
// can dispatch a caller handler themselves, in net/http's order, before
// evaluating a proxy policy; the same handlers are left off the transports
// underneath through CloneHTTPTransportWithoutCallerProtocols so none is
// invoked twice.
func CallerRegisteredProtocols(tr *http.Transport) map[string]http.RoundTripper {
	var protocols map[string]http.RoundTripper
	for scheme, handler := range registeredProtocolHandlers(tr) {
		if isInternalHTTP2ProtocolHandler(scheme, handler) {
			continue
		}
		if protocols == nil {
			protocols = make(map[string]http.RoundTripper)
		}
		protocols[scheme] = handler
	}
	return protocols
}

// CallerExternalHTTP2Config returns the external HTTP/2 configuration a caller
// installed through RegisterProtocol("http/2", handler) — the Go 1.27+
// golang.org/x/net/http2 ConfigureTransports hook — or nil when tr carries
// none. Dial guards capture it next to the URL-scheme handlers because
// net/http's alternateRoundTripper consults it, before altProto and before
// Transport.Proxy, whenever ExternalRoundTrip reports a caller-provided
// ClientConnPool.
func CallerExternalHTTP2Config(tr *http.Transport) ExternalHTTP2Config {
	cfg, _ := registeredProtocolHandlers(tr)["http/2"].(ExternalHTTP2Config)
	return cfg
}

// CallerProtocolRoundTripper returns the caller-configured handler that
// net/http's Transport would dispatch for req before consulting
// Transport.Proxy, or nil when the transport itself must serve the request.
// The lookup mirrors net/http's alternateRoundTripper exactly: a request that
// requires HTTP/1 (a WebSocket upgrade) skips every https dispatch, an
// external HTTP/2 configuration with a caller-provided ClientConnPool takes
// precedence over the registered URL schemes, and altProto is keyed by URL
// scheme as given (url.Parse lowercases schemes and RegisterProtocol stores its
// argument verbatim).
func CallerProtocolRoundTripper(altProto map[string]http.RoundTripper, external ExternalHTTP2Config, req *http.Request) http.RoundTripper {
	if req == nil || req.URL == nil {
		return nil
	}
	if req.URL.Scheme == "https" && requestRequiresHTTP1(req) {
		return nil
	}
	if req.URL.Scheme == "https" && external != nil && external.ExternalRoundTrip() {
		return external
	}
	if len(altProto) == 0 {
		return nil
	}
	return altProto[req.URL.Scheme]
}

// requestRequiresHTTP1 mirrors net/http's unexported (*Request).requiresHTTP1.
func requestRequiresHTTP1(req *http.Request) bool {
	return headerHasToken(req.Header.Get("Connection"), "upgrade") &&
		asciiEqualFold(req.Header.Get("Upgrade"), "websocket")
}

// isTokenBoundary mirrors net/http's unexported isTokenBoundary.
func isTokenBoundary(b byte) bool {
	return b == ' ' || b == ',' || b == '\t'
}

// asciiEqualFold mirrors net/http/internal/ascii.EqualFold.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca == cb {
			continue
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// headerHasToken mirrors net/http's unexported hasToken: it reports whether
// lowercase token appears in v, ASCII case-insensitively, bounded by space,
// tab, or comma.
func headerHasToken(v, token string) bool {
	if len(token) > len(v) || token == "" {
		return false
	}
	if v == token {
		return true
	}
	for sp := 0; sp <= len(v)-len(token); sp++ {
		if b := v[sp]; b != token[0] && b|0x20 != token[0] {
			continue
		}
		if sp > 0 && !isTokenBoundary(v[sp-1]) {
			continue
		}
		if endPos := sp + len(token); endPos != len(v) && !isTokenBoundary(v[endPos]) {
			continue
		}
		if asciiEqualFold(v[sp:sp+len(token)], token) {
			return true
		}
	}
	return false
}

// readTrackingBody mirrors net/http's unexported readTrackingBody: it records
// whether the dispatched handler read or closed the caller's body so a fallback
// after http.ErrSkipAltProtocol can tell an untouched body from a spent one and
// rewind only the latter. didRead is not atomic because only the RoundTrip
// goroutine touches it; Close may run from another goroutine, matching
// net/http.
type readTrackingBody struct {
	io.ReadCloser
	didRead  bool
	didClose atomic.Bool
}

func (r *readTrackingBody) Read(data []byte) (int, error) {
	r.didRead = true
	return r.ReadCloser.Read(data)
}

func (r *readTrackingBody) Close() error {
	if !r.didClose.CompareAndSwap(false, true) {
		return nil
	}
	return r.ReadCloser.Close()
}

// ErrCallerProtocolBodySpent is returned when a caller-registered protocol
// handler consumed the request body before returning http.ErrSkipAltProtocol
// and the request has no GetBody function that can produce a fresh copy.
// Forwarding the spent body would silently send an empty request, so the
// dispatch fails instead.
var ErrCallerProtocolBodySpent = errors.New("http: RoundTripper implementation returned ErrSkipAltProtocol after reading Request.Body")

// ValidateRequestForAltProtocol mirrors the request checks net/http's
// Transport.roundTrip performs before it dispatches an alternate RoundTripper:
// a URL and header map are required, and for http/https URLs the outgoing
// headers and trailers must carry valid field names and values. Like net/http,
// a failed check closes the request body.
func ValidateRequestForAltProtocol(req *http.Request) error {
	if req == nil {
		return errors.New("http: nil Request")
	}
	if req.URL == nil {
		closeRequestBody(req)
		return errors.New("http: nil Request.URL")
	}
	if req.Header == nil {
		closeRequestBody(req)
		return errors.New("http: nil Request.Header")
	}
	switch req.URL.Scheme {
	case "http", "https":
		if field := invalidHeaderField(req.Header); field != "" {
			closeRequestBody(req)
			return fmt.Errorf("net/http: invalid header %s", field)
		}
		if field := invalidHeaderField(req.Trailer); field != "" {
			closeRequestBody(req)
			return fmt.Errorf("net/http: invalid trailer %s", field)
		}
	}
	return nil
}

// invalidHeaderField mirrors net/http's validateHeaders: it describes the first
// invalid field name or value, or returns "" when every entry is valid. Values
// are never included in the description because they may be sensitive.
func invalidHeaderField(hdrs http.Header) string {
	for k, vv := range hdrs {
		if !httpguts.ValidHeaderFieldName(k) {
			return fmt.Sprintf("field name %q", k)
		}
		for _, v := range vv {
			if !httpguts.ValidHeaderFieldValue(v) {
				return fmt.Sprintf("field value for %q", k)
			}
		}
	}
	return ""
}

// closeRequestBody mirrors net/http's (*Request).closeBody.
func closeRequestBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

// DispatchCallerProtocol invokes altRT the way net/http's Transport.roundTrip
// invokes an alternate RoundTripper: after the request validation net/http
// performs, with the body wrapped so a consumed body can be rewound, and with
// http.ErrSkipAltProtocol rewinding the body for the fallback transport.
//
// The returned nextReq is the request the fallback path must send; the caller's
// req is never modified, because http.RoundTripper implementations must not
// modify their request. skipped reports that altRT returned
// http.ErrSkipAltProtocol and nextReq should continue through the normal
// proxy/direct route. When the handler consumed the body and the request has no
// GetBody function, the spent body is not forwarded:
// ErrCallerProtocolBodySpent is returned instead.
func DispatchCallerProtocol(req *http.Request, altRT http.RoundTripper) (resp *http.Response, nextReq *http.Request, skipped bool, err error) {
	if altRT == nil {
		return nil, req, false, nil
	}
	if err := ValidateRequestForAltProtocol(req); err != nil {
		return nil, nil, false, err
	}
	altReq := req
	var tracking *readTrackingBody
	if req.Body != nil && req.Body != http.NoBody {
		cloned := *req
		tracking = &readTrackingBody{ReadCloser: req.Body}
		cloned.Body = tracking
		altReq = &cloned
	}
	resp, err = altRT.RoundTrip(altReq)
	if err != http.ErrSkipAltProtocol {
		return resp, nil, false, err
	}
	if tracking == nil {
		return nil, req, true, nil
	}
	if !tracking.didRead && !tracking.didClose.Load() {
		// Keep altReq (which carries tracking) on the fallback path so if the
		// skipping handler closes altReq.Body asynchronously while fallback
		// also closes it (e.g., on a proxy-policy error), both go through
		// tracking.Close()'s atomic CompareAndSwap and the underlying Close
		// still runs at most once.
		return nil, altReq, true, nil
	}
	// The handler is done with the original body; close through the tracking
	// wrapper's atomic CompareAndSwap so an asynchronous Close inside the
	// handler can never double-close the underlying ReadCloser.
	_ = tracking.Close()
	if req.GetBody == nil {
		return nil, nil, false, ErrCallerProtocolBodySpent
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, nil, false, err
	}
	rewound := *req
	rewound.Body = &readTrackingBody{ReadCloser: body}
	return nil, &rewound, true, nil
}

// DisableTransportCompression returns a clone of tr with DisableCompression set
// and reports whether a clone was made. A nil transport or one that already
// disables compression is returned unchanged. Protocol handlers registered
// through Transport.RegisterProtocol are carried onto the clone by
// CloneHTTPTransport, so a handler that answers a request keeps answering it,
// and one that returns http.ErrSkipAltProtocol falls through to a cloned
// transport that sends no Accept-Encoding of its own.
func DisableTransportCompression(tr *http.Transport) (*http.Transport, bool) {
	if tr == nil || tr.DisableCompression {
		return tr, false
	}
	clone := CloneHTTPTransport(tr)
	clone.DisableCompression = true
	return clone, true
}

// TransportCloneOptions configures CloneClientTransport. The zero value still
// rebuilds the stack (cloning every reachable transport) without changing any
// policy.
type TransportCloneOptions struct {
	// DisableSystemProxy clears the forward-proxy policy of every rebuilt
	// transport. A restrictedDialTransport keeps its guarded direct route and
	// loses only its forward-proxy decision.
	DisableSystemProxy bool
	// DefaultProxy is installed as the proxy policy of transports resolved
	// from a nil client transport (http.DefaultTransport). It is never applied
	// to a caller-supplied transport, whose own policy stays in force unless
	// DisableSystemProxy clears it.
	DefaultProxy func(*http.Request) (*url.URL, error)
	// DisableCompression sets DisableCompression on every rebuilt transport so
	// net/http never injects its own Accept-Encoding: gzip.
	DisableCompression bool
	// Transform is called with every rebuilt *http.Transport after the option
	// fields above are applied and before the transport is placed back into
	// the stack. Use it for per-transport settings such as startup timeouts.
	Transform func(*http.Transport)
	// WrapBase replaces each rebuilt *http.Transport with the RoundTripper the
	// function returns; a nil return keeps the rebuilt transport. Protocol
	// handlers registered through Transport.RegisterProtocol are carried onto
	// the rebuilt transport by CloneHTTPTransport, so a registered "http" or
	// "https" handler keeps owning its scheme while the rest of the stack is
	// rebuilt underneath it.
	WrapBase func(*http.Transport) http.RoundTripper
}

// CloneClientTransport returns a shallow copy of client whose reachable
// transport stack is rebuilt layer by layer. A *retryingRoundTripper keeps its
// backoff and sleep hooks around the rebuilt base, and a
// *restrictedDialTransport keeps both its guarded direct side and its proxied
// side (rebuilt too) plus its proxy policy, so a guarded or retrying client is
// never flattened into an unguarded bare transport. A nil transport resolves
// through http.DefaultTransport and is treated like any other layer. Protocol
// handlers registered through Transport.RegisterProtocol are carried onto every
// rebuilt transport, so rebuilding a stack with a registered "http"/"https"
// (or unrelated) handler neither drops the handler nor disables the rebuilt
// stack's dial guard. An opaque RoundTripper is kept untouched rather than
// losing behavior. The second result reports whether the stack was rebuilt;
// when false the input client itself is returned.
func CloneClientTransport(client *http.Client, opts TransportCloneOptions) (*http.Client, bool) {
	if client == nil {
		return nil, false
	}
	rt := client.Transport
	fromDefault := false
	if rt == nil {
		rt = http.DefaultTransport
		if rt == nil {
			return client, false
		}
		fromDefault = true
	}
	rebuilt, changed := cloneTransportStack(rt, opts, fromDefault, 0)
	if !changed {
		return client, false
	}
	cloned := *client
	cloned.Transport = rebuilt
	return &cloned, true
}

// cloneTransportStack rebuilds one layer of a transport stack. fromDefault
// marks the caller's transport as resolved from http.DefaultTransport, whose
// proxy policy may be replaced by opts.DefaultProxy. depth bounds the rebuild
// the way BaseHTTPTransport bounds its unwrap.
func cloneTransportStack(rt http.RoundTripper, opts TransportCloneOptions, fromDefault bool, depth int) (http.RoundTripper, bool) {
	if depth > 16 || rt == nil {
		return rt, false
	}
	switch layer := rt.(type) {
	case *http.Transport:
		if layer == nil {
			return rt, false
		}
		clone := CloneHTTPTransport(layer)
		switch {
		case opts.DisableSystemProxy:
			clone.Proxy = nil
		case fromDefault && opts.DefaultProxy != nil:
			clone.Proxy = opts.DefaultProxy
		}
		if opts.DisableCompression {
			clone.DisableCompression = true
		}
		if opts.Transform != nil {
			opts.Transform(clone)
		}
		if opts.WrapBase != nil {
			if wrapped := opts.WrapBase(clone); wrapped != nil {
				return wrapped, true
			}
		}
		return clone, true
	case *retryingRoundTripper:
		if layer == nil {
			return rt, false
		}
		inner, changed := cloneTransportStack(layer.Unwrap(), opts, false, depth+1)
		if !changed {
			return rt, false
		}
		// Shallow-copy the layer so custom backoff and sleep hooks survive.
		clone := *layer
		clone.base = inner
		return &clone, true
	case *restrictedDialTransport:
		if layer == nil {
			return rt, false
		}
		direct, directChanged := cloneTransportStack(layer.direct, opts, false, depth+1)
		proxied, proxiedChanged := cloneTransportStack(layer.proxied, opts, false, depth+1)
		policy := layer.policy
		policyChanged := false
		if opts.DisableSystemProxy && policy != nil {
			policy = nil
			policyChanged = true
		}
		if !directChanged && !proxiedChanged && !policyChanged {
			return rt, false
		}
		guard := &restrictedDialTransport{
			policy:        policy,
			direct:        direct,
			proxied:       proxied,
			altProto:      layer.altProto,
			externalHTTP2: layer.externalHTTP2,
		}
		// Register CloseIdleConnections only for sides cloned by this call so
		// tearing down the clone never closes connections owned by the caller.
		guard.closers = make([]func(), 2)
		if directChanged {
			if closer, ok := direct.(interface{ CloseIdleConnections() }); ok {
				guard.closers[0] = closer.CloseIdleConnections
			}
		}
		if proxiedChanged {
			if closer, ok := proxied.(interface{ CloseIdleConnections() }); ok {
				guard.closers[1] = closer.CloseIdleConnections
			}
		}
		return guard, true
	case TransportWrapper:
		base := layer.Unwrap()
		fromDefault := base == nil
		if fromDefault {
			base = http.DefaultTransport
		}
		inner, changed := cloneTransportStack(base, opts, fromDefault, depth+1)
		if !changed {
			return rt, false
		}
		return layer.CloneWithBase(inner), true
	default:
		// An opaque RoundTripper cannot be rebuilt without losing whatever
		// policy it implements, so the stack is kept as it is.
		return rt, false
	}
}

// cloneHTTPTransportWithProxy returns an independent transport whose Proxy is
// proxyFunc and registers its idle-connection teardown with closers. A nil tr
// stands for http.DefaultTransport.
func cloneHTTPTransportWithProxy(tr *http.Transport, proxyFunc func(*http.Request) (*url.URL, error), closers *[]func()) *http.Transport {
	var clone *http.Transport
	if tr == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok || base == nil {
			base = &http.Transport{}
		}
		clone = CloneHTTPTransport(base)
	} else {
		clone = CloneHTTPTransport(tr)
	}
	clone.Proxy = proxyFunc
	*closers = append(*closers, clone.CloseIdleConnections)
	return clone
}

// maxPooledHTTPTransports bounds the transport cache so arbitrary user proxy strings cannot
// grow it without limit.
const maxPooledHTTPTransports = 8

// pooledHTTPMaxIdleConnsPerHost keeps parallel HLS segment fetches reusing keep-alive
// connections instead of dialing a fresh TCP/TLS connection per segment.
const pooledHTTPMaxIdleConnsPerHost = 32

type pooledHTTPTransportEntry struct {
	key       string
	transport *http.Transport
	retrier   *retryingRoundTripper
	lastUsed  uint64
}

var pooledHTTPTransports struct {
	mu      sync.Mutex
	clock   uint64
	entries []pooledHTTPTransportEntry
}

// normalizeProxyConfig reduces a ProxyConfig to a stable cache key plus its resolver inputs.
func normalizeProxyConfig(proxy ProxyConfig) (key string, proxyURL *url.URL, system bool, err error) {
	switch {
	case proxy.UseCustomProxy:
		u, perr := ParseProxyURL(proxy.CustomProxyType, proxy.CustomProxyAddr)
		if perr != nil {
			return "", nil, false, perr
		}
		return "custom\x00" + u.String(), u, false, nil
	case proxy.UseSystemProxy:
		return "system", nil, true, nil
	default:
		return "direct", nil, false, nil
	}
}

// pooledHTTPTransport returns the shared retrying transport for a normalized
// proxy policy, creating and LRU-evicting one when the cache is full. The
// wrapper is cached with its transport so clients sharing a policy share one
// RoundTripper as well as one connection pool.
func pooledHTTPTransport(key string, proxyURL *url.URL, system bool) *retryingRoundTripper {
	pooledHTTPTransports.mu.Lock()
	defer pooledHTTPTransports.mu.Unlock()
	pooledHTTPTransports.clock++
	clock := pooledHTTPTransports.clock
	for i := range pooledHTTPTransports.entries {
		if pooledHTTPTransports.entries[i].key == key {
			pooledHTTPTransports.entries[i].lastUsed = clock
			return pooledHTTPTransports.entries[i].retrier
		}
	}
	tr := newBaseHTTPTransport()
	switch {
	case proxyURL != nil:
		tr.Proxy = http.ProxyURL(proxyURL)
	case system:
		tr.Proxy = systemProxyDynamic
	default:
		tr.Proxy = nil
	}
	entry := pooledHTTPTransportEntry{
		key: key, transport: tr,
		retrier: &retryingRoundTripper{base: tr}, lastUsed: clock,
	}
	if len(pooledHTTPTransports.entries) >= maxPooledHTTPTransports {
		oldest := 0
		for i := 1; i < len(pooledHTTPTransports.entries); i++ {
			if pooledHTTPTransports.entries[i].lastUsed < pooledHTTPTransports.entries[oldest].lastUsed {
				oldest = i
			}
		}
		evicted := pooledHTTPTransports.entries[oldest].transport
		pooledHTTPTransports.entries = append(pooledHTTPTransports.entries[:oldest], pooledHTTPTransports.entries[oldest+1:]...)
		evicted.CloseIdleConnections()
	}
	pooledHTTPTransports.entries = append(pooledHTTPTransports.entries, entry)
	return entry.retrier
}

// PooledHTTPTransportKeys returns the cache keys of the process-wide pooled
// HTTP transports. It exists so regression tests can prove a code path reused
// the configured proxy instead of inserting an ephemeral loopback endpoint.
func PooledHTTPTransportKeys() []string {
	pooledHTTPTransports.mu.Lock()
	defer pooledHTTPTransports.mu.Unlock()
	keys := make([]string, len(pooledHTTPTransports.entries))
	for i := range pooledHTTPTransports.entries {
		keys[i] = pooledHTTPTransports.entries[i].key
	}
	return keys
}

func newBaseHTTPTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || base == nil {
		return &http.Transport{MaxIdleConnsPerHost: pooledHTTPMaxIdleConnsPerHost}
	}
	tr := CloneHTTPTransport(base)
	tr.MaxIdleConnsPerHost = pooledHTTPMaxIdleConnsPerHost
	return tr
}

var proxyEnvNames = [...]string{
	"HTTP_PROXY", "http_proxy", "Http_Proxy",
	"HTTPS_PROXY", "https_proxy", "Https_Proxy",
	"ALL_PROXY", "all_proxy", "All_Proxy",
	"NO_PROXY", "no_proxy",
}

// noProxyEnvSpellings lists the NO_PROXY spellings the live resolver reads directly, so a
// proxy decision never allocates a full os.Environ() snapshot. The canonical pair is what
// the spec and every standard shell/tool exports; the title-case forms are what users
// commonly type into launch scripts (and are what the round-55 mixed-case test pins down).
var noProxyEnvSpellings = [...]string{
	"NO_PROXY", "no_proxy",
	"No_Proxy", "No_proxy", "no_Proxy",
}

const httpProxyProbe = "http://proxy-probe.invalid/"
const httpsProxyProbe = "https://proxy-probe.invalid/"

// nativeSystemProxy resolves OS-level proxy settings via the full-URL CFNetwork resolver on
// macOS and MyGo's native desktop proxy resolver (Windows WinHTTP, Linux GIO/libproxy) elsewhere.
// Overridden only in unit tests.
var nativeSystemProxy = defaultNativeSystemProxy

func hasAnyProxyEnv() bool {
	if hasStandardProxyEnv() {
		return true
	}
	_, found := systemNoProxyEnvGetenv(os.Getenv)
	return found
}

func hasStandardProxyEnv() bool {
	for _, k := range proxyEnvNames {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// systemNoProxyEnvGetenv reads the recognized NO_PROXY spellings with os.Getenv, avoiding the
// per-request os.Environ() allocation the dynamic system proxy resolver used to make.
func systemNoProxyEnvGetenv(getenv func(string) string) (rules string, found bool) {
	var values [len(noProxyEnvSpellings)]string
	n := 0
	for _, name := range noProxyEnvSpellings {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			values[n] = v
			n++
			found = true
		}
	}
	if !found {
		return "", false
	}
	return joinNoProxyRules(values[:n]), true
}

func joinNoProxyRules(values []string) string {
	var bypass []string
	for _, value := range values {
		for rule := range strings.SplitSeq(value, ",") {
			if rule = strings.TrimSpace(rule); rule != "" && !slices.Contains(bypass, rule) {
				bypass = append(bypass, rule)
			}
		}
	}
	return strings.Join(bypass, ",")
}

// systemNoProxyEnv merges the canonical spellings followed by any other casing.
func systemNoProxyEnv(env []string) (rules string, found bool) {
	values := []string{"", ""}
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" || !strings.EqualFold(name, "no_proxy") {
			continue
		}
		found = true
		switch name {
		case "NO_PROXY":
			values[0] = value
		case "no_proxy":
			values[1] = value
		default:
			values = append(values, value)
		}
	}
	if !found {
		return "", false
	}
	return joinNoProxyRules(values), true
}

func isLoopbackHost(host string) bool {
	host = normalizeHostName(host)
	return isLoopbackName(host) || parseHostIP(host).IsLoopback()
}

func isLoopbackName(name string) bool {
	// A scoped IPv6 literal can end in .localhost without being a DNS name.
	return name == "localhost" || (strings.HasSuffix(name, ".localhost") && !strings.ContainsRune(name, ':'))
}

func normalizeHostName(host string) string {
	return NormalizeMediaHost(host)
}

// NormalizeMediaHost canonicalizes a hostname for comparisons by media destination guards.
// An invalid IDNA name becomes empty so callers can reject it.
func NormalizeMediaHost(host string) string {
	if strings.IndexFunc(host, func(r rune) bool {
		return r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return ""
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		addr, err := netip.ParseAddr(host[1 : len(host)-1])
		if err != nil || !addr.Is6() {
			return ""
		}
		return addr.String()
	}
	// A zone is an interface name, outside the scope of DNS IDNA processing.
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String()
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return ""
	}
	name := strings.TrimSuffix(ascii, ".")
	if len(name) > 253 {
		return ""
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 {
			return ""
		}
	}
	return strings.ToLower(name)
}

// parseHostIP also recognizes legacy IPv4 spellings accepted by native resolvers.
func parseHostIP(host string) netip.Addr {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap()
	}
	if host == "" || host[0] < '0' || host[0] > '9' {
		return netip.Addr{}
	}
	var addr [4]byte
	parts := strings.SplitN(host, ".", 5)
	if len(parts) > len(addr) {
		return netip.Addr{}
	}
	for i, part := range parts {
		if part == "" || part[0] < '0' || part[0] > '9' {
			return netip.Addr{}
		}
		last := i == len(parts)-1
		bits := 8
		if last {
			bits = 8 * (len(addr) - i)
		}
		base := 10
		if strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X") {
			part, base = part[2:], 16
		} else if len(part) > 1 && part[0] == '0' {
			base = 8
		}
		value, err := strconv.ParseUint(part, base, bits)
		if err != nil {
			return netip.Addr{}
		}
		if last {
			for j := len(addr) - 1; j >= i; j-- {
				addr[j] = byte(value)
				value >>= 8
			}
		} else {
			addr[i] = byte(value)
		}
	}
	return netip.AddrFrom4(addr)
}

var carrierGradeNAT = netip.MustParsePrefix("100.64.0.0/10")
var ipv4LimitedBroadcast = netip.MustParseAddr("255.255.255.255")

var (
	// The well-known NAT64 prefix carries an IPv4 address in the low 32 bits (RFC 6052).
	nat64WellKnownNAT64 = netip.MustParsePrefix("64:ff9b::/96")
	// The local-use prefix permits operator-defined layouts (RFC 8215).
	nat64LocalUse = netip.MustParsePrefix("64:ff9b:1::/48")
	// Deprecated IPv4-compatible addresses carry IPv4 in the low 32 bits (RFC 4291).
	ipv4Compatible = netip.MustParsePrefix("::/96")
	// SIIT IPv4-translated addresses carry IPv4 in the low 32 bits (RFC 2765).
	ipv4Translated = netip.MustParsePrefix("::ffff:0:0:0/96")
	// sixToFourNAT64 embeds an IPv4 address in bits 16-47 (RFC 3056).
	sixToFourNAT64 = netip.MustParsePrefix("2002::/16")
	// Teredo carries both the server and the inverted client IPv4 address (RFC 4380).
	teredoNAT64 = netip.MustParsePrefix("2001::/32")
)

// cloudMetadataHostNames are the well-known instance-metadata names. They answer from a
// link-local address on the platform that defines them, so a media URL must never reach
// one, even though the name itself resolves through ordinary DNS.
var cloudMetadataHostNames = map[string]struct{}{
	"metadata":                   {},
	"metadata.google.internal":   {},
	"metadata.goog":              {},
	"metadata.azure.internal":    {},
	"instance-data":              {},
	"instance-data.ec2.internal": {},
}

// embeddedMediaIPv4 returns the IPv4 endpoints carried by a transition address.
func embeddedMediaIPv4(addr netip.Addr) [3]netip.Addr {
	var embedded [3]netip.Addr
	if !addr.Is6() || addr.Is4In6() {
		return embedded
	}
	b := addr.As16()
	switch {
	case nat64WellKnownNAT64.Contains(addr), ipv4Compatible.Contains(addr), ipv4Translated.Contains(addr):
		embedded[0] = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	case sixToFourNAT64.Contains(addr):
		embedded[0] = netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
	case teredoNAT64.Contains(addr):
		embedded[0] = netip.AddrFrom4([4]byte{b[4], b[5], b[6], b[7]})
		embedded[1] = netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]})
	}
	// ISATAP's interface ID is independent of the routing prefix (RFC 5214).
	if (b[8] == 0 || b[8] == 2) && b[9] == 0 && b[10] == 0x5e && b[11] == 0xfe {
		embedded[2] = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	return embedded
}

// isRestrictedMediaAddr reports whether addr reaches a host the media proxy must not
// contact: loopback, RFC1918 / ULA, link-local (including cloud metadata), unspecified,
// multicast, carrier-grade NAT, the local-use NAT64 prefix, 0.0.0.0/8 or limited
// broadcast. It also checks the IPv4 host embedded in transition addresses with a fixed layout.
func isRestrictedMediaAddr(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return false
	}
	if (addr.Is4() && addr.As4()[0] == 0) || addr == ipv4LimitedBroadcast ||
		!addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() ||
		carrierGradeNAT.Contains(addr) || nat64LocalUse.Contains(addr) {
		return true
	}
	for _, embedded := range embeddedMediaIPv4(addr) {
		if embedded.IsValid() && isRestrictedMediaAddr(embedded) {
			return true
		}
	}
	return false
}

// IsRestrictedMediaAddr classifies an IP address for public media connections.
func IsRestrictedMediaAddr(addr netip.Addr) bool {
	return isRestrictedMediaAddr(addr)
}

func isRestrictedMediaHost(host string) bool {
	return host == "" || IsRestrictedMediaHost(host)
}

// isRestrictedNormalizedMediaHost is the portal policy for destinations that
// require a same-host Stalker link. Stalker handles .local hostnames separately
// so a LAN portal can return streams on other mDNS hosts.
func isRestrictedNormalizedMediaHost(name string) bool {
	if addr := parseHostIP(name); addr.IsValid() {
		return isRestrictedMediaAddr(addr)
	}
	if isLoopbackName(name) || name == "local" {
		return true
	}
	_, metadata := cloudMetadataHostNames[name]
	return metadata
}

func isRestrictedPublicMediaHost(name string) bool {
	// A normalized IPv6 literal can have a zone whose name ends in .local.
	return isRestrictedNormalizedMediaHost(name) ||
		(strings.HasSuffix(name, ".local") && !strings.ContainsRune(name, ':'))
}

// isRestrictedMediaTarget reports whether host names or is a destination the media proxy
// must never contact. It is the one rule behind both a playlist URI and a redirect target.
func isRestrictedMediaTarget(host string) bool {
	name := NormalizeMediaHost(host)
	return name == "" || isRestrictedPublicMediaHost(name)
}

// IsRestrictedMediaHost classifies host without a DNS lookup. It covers loopback
// and mDNS names, cloud metadata hostnames, and restricted IP literals, including
// IPv6 transition addresses that embed an internal IPv4 address. Callers that
// block unsafe destinations must also reject hosts that fail NormalizeMediaHost.
func IsRestrictedMediaHost(host string) bool {
	return isRestrictedPublicMediaHost(NormalizeMediaHost(host))
}

// systemProxyDynamic resolves the proxy for req when "系统 HTTP 代理" is enabled:
//  1. Loopback hosts always connect directly.
//  2. When any proxy environment variable (HTTP_PROXY/HTTPS_PROXY/ALL_PROXY/NO_PROXY) is set,
//     evaluate it dynamically (without net/http's process-wide sync.Once cache) so explicit
//     environment settings win and reflect runtime changes immediately. The NO_PROXY
//     spellings are read with os.Getenv, so a decision allocates no environment snapshot.
//  3. Otherwise delegate to MyGo's native OS proxy resolver (CFNetwork / WinHTTP / GIO).
func systemProxyDynamic(req *http.Request) (*url.URL, error) {
	return systemProxyWithFallback(req, "")
}

func systemProxyWithFallback(req *http.Request, fallbackScheme string) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	if isLoopbackHost(req.URL.Hostname()) {
		return nil, nil
	}
	if noProxy, found := systemNoProxyEnvGetenv(os.Getenv); found || hasStandardProxyEnv() {
		return proxyFromEnvironmentWithFallback(req, os.Getenv, noProxy, fallbackScheme)
	}
	proxy, err := nativeSystemProxy(req)
	return withDefaultSOCKSPort(proxy), err
}

// SystemProxyDynamic resolves the proxy for req using dynamic environment evaluation
// (HTTP_PROXY/HTTPS_PROXY/ALL_PROXY in upper, lower or title case, plus NO_PROXY and native OS proxy).
func SystemProxyDynamic(req *http.Request) (*url.URL, error) {
	return systemProxyDynamic(req)
}

// ResolveStreamProbeProxy resolves the proxy for a raw TCP media probe using
// an HTTP-family request. The known dynamic resolver can borrow the other
// scheme's environment rule when the primary rule is absent. Other policies
// get one request so their DIRECT decision is honored.
func ResolveStreamProbeProxy(rt http.RoundTripper, req *http.Request, fallbackScheme string) (*url.URL, error) {
	var policy func(*http.Request) (*url.URL, error)
	for depth := 0; rt != nil && depth < 16; depth++ {
		switch layer := rt.(type) {
		case *http.Transport:
			if layer != nil {
				policy = layer.Proxy
			}
		case *restrictedDialTransport:
			if layer != nil {
				policy = layer.policy
			}
		case interface{ Unwrap() http.RoundTripper }:
			rt = layer.Unwrap()
			continue
		}
		break
	}
	if policy == nil {
		return nil, nil
	}
	// Compare the entry points of the two named resolver functions. Arbitrary
	// closures, including those using the environment internally, own their
	// result and may return DIRECT intentionally.
	switch reflect.ValueOf(policy).Pointer() {
	case reflect.ValueOf(SystemProxyDynamic).Pointer(), reflect.ValueOf(systemProxyDynamic).Pointer():
		return systemProxyWithFallback(req, fallbackScheme)
	default:
		return policy(req)
	}
}

// EffectiveSystemProxyForURL resolves the effective system proxy URL string for rawURL
// using the exact same dynamic resolver (including NO_PROXY / lowercase env vars / native OS proxy)
// used by managed HTTP clients, or "" when rawURL connects directly or resolution fails.
func EffectiveSystemProxyForURL(rawURL string) string {
	p, err := EffectiveSystemProxyForURLWithError(rawURL)
	if err != nil {
		return ""
	}
	return p
}

// EffectiveSystemProxyForURLWithError resolves the effective system proxy URL string for rawURL,
// distinguishing a valid direct route ("", nil) from a proxy configuration or resolver error.
func EffectiveSystemProxyForURLWithError(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return "", nil
	}
	req := &http.Request{URL: u}
	p, pErr := systemProxyDynamic(req)
	if pErr != nil {
		return "", pErr
	}
	if p != nil {
		return p.String(), nil
	}
	return "", nil
}

// SystemProxyTransportKey identifies the system proxy policy for a cached request.
// A redirect can use a proxy even when the first hop bypasses it.
func SystemProxyTransportKey(rawURL string) string {
	return CaptureSystemProxySnapshot().TransportKey(rawURL)
}

func getEnvAny(keys ...string) string {
	return firstProxyEnv(os.Getenv, keys...)
}

func firstProxyEnv(getenv func(string) string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func proxyFromEnvironment(req *http.Request, getenv func(string) string, noProxy string) (*url.URL, error) {
	return proxyFromEnvironmentWithFallback(req, getenv, noProxy, "")
}

func proxyFromEnvironmentWithFallback(req *http.Request, getenv func(string) string, noProxy, fallbackScheme string) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	host := req.URL.Hostname()
	if isLoopbackHost(host) {
		return nil, nil
	}
	if matchesNoProxy(req.URL.Scheme, req.URL.Host, host, noProxy) {
		return nil, nil
	}
	proxy, err := proxyForScheme(req.URL.Scheme, getenv)
	if proxy == nil && err == nil && fallbackScheme != "" {
		return proxyForScheme(fallbackScheme, getenv)
	}
	return proxy, err
}

func proxyForSchemeFromEnv(scheme string) (*url.URL, error) {
	return proxyForScheme(scheme, os.Getenv)
}

func proxyForScheme(scheme string, getenv func(string) string) (*url.URL, error) {
	var raw string
	switch strings.ToLower(scheme) {
	case "https":
		raw = firstProxyEnv(getenv, "HTTPS_PROXY", "https_proxy", "Https_Proxy")
	case "http":
		raw = firstProxyEnv(getenv, "HTTP_PROXY", "http_proxy", "Http_Proxy")
	}
	if raw == "" {
		raw = firstProxyEnv(getenv, "ALL_PROXY", "all_proxy", "All_Proxy")
	}
	if raw == "" {
		return nil, nil
	}
	return ParseProxyURL("", raw)
}

func matchesNoProxy(scheme, hostPort, hostname, noProxy string) bool {
	if strings.TrimSpace(noProxy) == "" {
		return false
	}
	hostname = strings.TrimSuffix(hostname, ".")
	reqIP, err := netip.ParseAddr(hostname)
	if err != nil {
		reqIP = parseHostIP(hostname)
	}
	dnsName := strings.ToLower(hostname)
	reqPort := ""
	if _, p, err := net.SplitHostPort(hostPort); err == nil {
		reqPort = p
	} else {
		switch strings.ToLower(scheme) {
		case "http":
			reqPort = "80"
		case "https":
			reqPort = "443"
		}
	}
	for entry := range strings.SplitSeq(noProxy, ",") {
		p := strings.TrimSpace(entry)
		if p == "" {
			continue
		}
		if p == "*" {
			return true
		}
		if reqIP.IsValid() && strings.Contains(p, "/") {
			if _, cidr, err := net.ParseCIDR(p); err == nil && cidr.Contains(reqIP.AsSlice()) {
				return true
			}
			continue
		}
		pHost, pPort := p, ""
		if h, pt, err := net.SplitHostPort(p); err == nil {
			pHost, pPort = h, pt
		}
		if strings.HasPrefix(pHost, "[") && strings.HasSuffix(pHost, "]") {
			pHost = pHost[1 : len(pHost)-1]
		}
		if pPort != "" && pPort != reqPort {
			continue
		}
		pHost = strings.TrimSuffix(pHost, ".")
		if entryIP := parseHostIP(pHost); entryIP.IsValid() {
			if entryIP == reqIP.Unmap() {
				return true
			}
			continue
		}
		if reqIP.IsValid() {
			continue
		}
		pHost = strings.ToLower(pHost)
		if strings.HasPrefix(pHost, "*.") && len(pHost) > 2 {
			pHost = pHost[1:]
		}
		if strings.HasPrefix(pHost, ".") {
			// Leading-dot NO_PROXY entries match subdomains only, never the parent host itself.
			if strings.HasSuffix(dnsName, pHost) && len(dnsName) > len(pHost) {
				return true
			}
		} else if dnsName == pHost || strings.HasSuffix(dnsName, "."+pHost) {
			return true
		}
	}
	return false
}

// DefaultUserAgent returns a platform-derived default User-Agent matching the host OS.
func DefaultUserAgent() string {
	switch runtime.GOOS {
	case "darwin":
		return "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15"
	case "windows":
		return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	default:
		return "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	}
}

// DefaultHTTPClient returns a configured HTTP client for live-TV source fetching.
func DefaultHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	c, _ := NewHTTPClient(timeout, ProxyConfig{UseSystemProxy: true})
	return c
}

// ParseCustomHeaders parses APTV-style custom header assignments.
func ParseCustomHeaders(raw string) map[string]string {
	return m3u.ParseCustomHeaders(raw)
}

// IsValidHostHeaderValue reports whether raw is a syntactically valid HTTP Host
// header value (RFC 9110 §7.2: uri-host [ ":" port ]), rejecting control chars,
// whitespace, userinfo, paths, queries, fragments, non-ASCII, zone IDs, and
// malformed ports or IP literals.
func IsValidHostHeaderValue(raw string) bool {
	if raw == "" || !httpguts.ValidHostHeader(raw) {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return false
		}
	}
	if strings.HasPrefix(raw, "[") {
		closeIdx := strings.IndexByte(raw, ']')
		if closeIdx <= 1 {
			return false
		}
		ipStr := raw[1:closeIdx]
		if strings.ContainsAny(ipStr, "%[]") {
			return false
		}
		addr, err := netip.ParseAddr(ipStr)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return false
		}
		rest := raw[closeIdx+1:]
		if rest == "" {
			return true
		}
		return strings.HasPrefix(rest, ":") && isValidHostHeaderPort(rest[1:])
	}
	if strings.ContainsAny(raw, "[]") || strings.Count(raw, ":") > 1 {
		return false
	}
	hostPart := raw
	if h, p, hasColon := strings.Cut(raw, ":"); hasColon {
		if h == "" || !isValidHostHeaderPort(p) {
			return false
		}
		hostPart = h
	}
	if addr, err := netip.ParseAddr(hostPart); err == nil && addr.Is4() {
		return true
	}
	return isValidHostHeaderDNSName(hostPart)
}

func isValidHostHeaderPort(port string) bool {
	// RFC 9110 / RFC 3986 allow leading zeros in numeric ports (port = *DIGIT, e.g. :080, :00443);
	// require non-empty ASCII digits within a bounded length whose numeric value is in 1..65535.
	if port == "" || len(port) > 16 {
		return false
	}
	n := 0
	for i := 0; i < len(port); i++ {
		c := port[i]
		if c < '0' || c > '9' {
			return false
		}
		if n <= 65535 {
			n = n*10 + int(c-'0')
		}
	}
	return n >= 1 && n <= 65535
}

func isValidHostHeaderDNSName(host string) bool {
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" || len(trimmed) > 253 {
		return false
	}
	var lastLabel string
	for _, label := range strings.Split(trimmed, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
				return false
			}
		}
		lastLabel = label
	}
	// Reject all-numeric final labels (e.g. "2130706433", "127.1", "0177.0.0.1")
	// that failed strict dotted-decimal IPv4 parsing above.
	for i := 0; i < len(lastLabel); i++ {
		if lastLabel[i] < '0' || lastLabel[i] > '9' {
			return true
		}
	}
	return false
}

// ApplyHeaders merges defaults and validated config-level headers onto a request.
// Explicit local Host overrides use req.Host. Playlist headers cannot supply Host.
//
// Raw map keys are applied in sorted order so that case-insensitive duplicates
// ("User-Agent" and "user-agent" with different values) always resolve to the
// same winner: Go's map iteration order is randomized, and without the sort the
// header actually sent on the wire could differ between identical calls (for
// example the sniffer's cache-key digest and its outgoing request, which each
// resolve the same map independently).
func ApplyHeaders(req *http.Request, headers map[string]string, fallbackUA string) {
	if !httpguts.ValidHeaderFieldValue(fallbackUA) || strings.TrimSpace(fallbackUA) == "" {
		fallbackUA = DefaultUserAgent()
	}
	req.Header.Set("User-Agent", strings.TrimSpace(fallbackUA))
	req.Header.Set("Accept", "*/*")
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, rawKey := range keys {
		value := headers[rawKey]
		if !httpguts.ValidHeaderFieldName(rawKey) || !httpguts.ValidHeaderFieldValue(value) {
			continue
		}
		name := http.CanonicalHeaderKey(rawKey)
		value = strings.Trim(value, " \t")
		if name == "Host" {
			if IsValidHostHeaderValue(value) {
				req.Host = value
			}
			continue
		}
		if !m3u.IsBlockedRequestHeader(name) {
			req.Header.Set(name, value)
		}
	}
}

// URLKind represents the auto-detected source type when a user pastes a URL.
type URLKind string

const (
	URLKindRemote        URLKind = "remote"
	URLKindXtreamList    URLKind = "xtream_playlist"
	URLKindXtreamChannel URLKind = "xtream_channel"
	URLKindSingleChannel URLKind = "single_channel"
)

// URLDetection holds auto-detected URL classification and prefill credentials.
type URLDetection struct {
	Kind      URLKind
	ServerURL string
	Username  string
	Password  string
	StreamID  string
	Title     string
}

var reXtreamLivePath = regexp.MustCompile(`^(.*?)/live/([^/]+)/([^/]+)/([^/]+)$`)

// DetectURL inspects a pasted URL to replicate APTV's smart import decision tree.
func DetectURL(rawURL string) URLDetection {
	raw := strings.TrimSpace(rawURL)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return URLDetection{Kind: URLKindRemote}
	}

	schemeLower := strings.ToLower(u.Scheme)
	// Non-HTTP stream protocols are always single channels.
	switch schemeLower {
	case "rtsp", "rtsps", "rtmp", "rtmps", "rtp", "udp", "mms", "mmsh", "mmst", "srt":
		return URLDetection{
			Kind:  URLKindSingleChannel,
			Title: guessTitleFromURL(u),
		}
	}
	if schemeLower != "http" && schemeLower != "https" {
		return URLDetection{Kind: URLKindRemote}
	}

	// Format scheme + authority via url.URL.String so RFC 6874 IPv6 zone IDs re-escape '%' as '%25'.
	serverRoot := (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
	// Use EscapedPath so percent-encoded characters like %3F survive path.Clean/path.Dir.
	escapedRaw := u.EscapedPath()
	cleanPath := "/"
	if escapedRaw != "" {
		cleanPath = path.Clean(escapedRaw)
	}

	// 1. Xtream get.php?username=...&password=... (preserving service subpath such as /panel or /site%3Fgroup)
	if strings.HasSuffix(strings.ToLower(cleanPath), "/get.php") || strings.EqualFold(cleanPath, "get.php") {
		q := u.Query()
		user := strings.TrimSpace(q.Get("username"))
		pass := strings.TrimSpace(q.Get("password"))
		if user != "" && pass != "" {
			serverBase := serverRoot
			if dir := path.Dir(cleanPath); dir != "/" && dir != "." {
				serverBase += dir
			}
			return URLDetection{
				Kind:      URLKindXtreamList,
				ServerURL: serverBase,
				Username:  user,
				Password:  pass,
				Title:     u.Host,
			}
		}
	}

	// 2. Xtream single channel: [prefix]/live/{user}/{pass}/{stream_id}.ts|.m3u8
	if m := reXtreamLivePath.FindStringSubmatch(cleanPath); len(m) == 5 {
		serverBase := serverRoot
		if prefix := strings.TrimRight(m[1], "/"); prefix != "" {
			serverBase += prefix
		}
		user := m[2]
		if unesc, err := url.PathUnescape(user); err == nil {
			user = unesc
		}
		pass := m[3]
		if unesc, err := url.PathUnescape(pass); err == nil {
			pass = unesc
		}
		streamID := strings.TrimSuffix(m[4], path.Ext(m[4]))
		streamID, _ = url.PathUnescape(streamID)
		return URLDetection{
			Kind:      URLKindXtreamChannel,
			ServerURL: serverBase,
			Username:  user,
			Password:  pass,
			StreamID:  streamID,
			Title:     u.Host,
		}
	}

	// 3. Direct single media stream extension (.ts, .flv, .mp4, .mkv; note .m3u8 can be a single HLS stream).
	ext := strings.ToLower(path.Ext(cleanPath))
	switch ext {
	case ".ts", ".flv", ".mp4", ".mkv", ".m3u8":
		return URLDetection{
			Kind:  URLKindSingleChannel,
			Title: guessTitleFromURL(u),
		}
	}

	return URLDetection{
		Kind:  URLKindRemote,
		Title: guessTitleFromURL(u),
	}
}

func guessTitleFromURL(u *url.URL) string {
	base := path.Base(u.Path)
	if base != "" && base != "." && base != "/" {
		if ext := path.Ext(base); ext != "" {
			base = strings.TrimSuffix(base, ext)
		}
		if base != "" {
			return base
		}
	}
	return u.Host
}
