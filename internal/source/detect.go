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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/MoeForge/moego/regexp"
	"github.com/egoist/mygo/netproxy"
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

// CloneClientWithProxy returns a shallow copy of client whose underlying
// *http.Transport is cloned with proxyFunc, preserving retryingRoundTripper
// if installed. The returned cleanup func closes idle connections on the clone.
func CloneClientWithProxy(client *http.Client, proxyFunc func(*http.Request) (*url.URL, error)) (*http.Client, func()) {
	noop := func() {}
	if client == nil {
		return client, noop
	}
	tr := BaseHTTPTransport(client.Transport)
	if tr == nil {
		return client, noop
	}
	clone := tr.Clone()
	clone.Proxy = proxyFunc
	cloned := *client
	if _, retrying := client.Transport.(*retryingRoundTripper); retrying {
		// Keep the AFRetrier policy on the cloned connection setup, so a
		// snapshotted proxy route still retries transient failures.
		cloned.Transport = &retryingRoundTripper{base: clone}
	} else {
		cloned.Transport = clone
	}
	return &cloned, clone.CloseIdleConnections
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

func newBaseHTTPTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || base == nil {
		return &http.Transport{MaxIdleConnsPerHost: pooledHTTPMaxIdleConnsPerHost}
	}
	tr := base.Clone()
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

// nativeSystemProxy resolves OS-level proxy settings via MyGo's native desktop proxy resolver
// (macOS CFNetwork, Windows WinHTTP, Linux GIO/libproxy). Overridden only in unit tests.
var nativeSystemProxy = netproxy.Proxy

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
	if req == nil || req.URL == nil {
		return nil, nil
	}
	if isLoopbackHost(req.URL.Hostname()) {
		return nil, nil
	}
	if noProxy, found := systemNoProxyEnvGetenv(os.Getenv); found || hasStandardProxyEnv() {
		return proxyFromEnvironment(req, os.Getenv, noProxy)
	}
	proxy, err := nativeSystemProxy(req)
	return withDefaultSOCKSPort(proxy), err
}

// SystemProxyDynamic resolves the proxy for req using dynamic environment evaluation
// (HTTP_PROXY/HTTPS_PROXY/ALL_PROXY in upper, lower or title case, plus NO_PROXY and native OS proxy).
func SystemProxyDynamic(req *http.Request) (*url.URL, error) {
	return systemProxyDynamic(req)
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
	return proxyForScheme(req.URL.Scheme, getenv)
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
			if value != "" && httpguts.ValidHostHeader(value) {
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
