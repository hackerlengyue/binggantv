package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"

	"binggantv/internal/netx"
)

// CanonicalOrigin returns a normalized "scheme://host:port" origin string for HTTP(S) URLs,
// canonicalizing IPv4/IPv6 hex while preserving RFC 6874 IPv6 zone identifier case.
func CanonicalOrigin(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := NormalizeMediaHost(u.Hostname())
	if host == "" {
		return ""
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.Unmap().String()
	}
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return ""
		}
		port = strconv.Itoa(p)
	} else {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// IsCrossOriginSafeHeader reports whether an HTTP request header is explicitly safe to
// forward across origin boundaries (cross-origin redirects or cross-origin sub-resources).
// All other user-configured headers (Authorization, Cookie, Referer, X-API-Key, custom
// provider tokens, etc.) are scoped strictly to the initial origin.
func IsCrossOriginSafeHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "user-agent", "accept", "accept-encoding", "accept-language",
		"range", "if-range", "if-modified-since", "if-none-match",
		"cache-control", "pragma":
		return true
	default:
		return false
	}
}

// IsCredentialHeader reports whether name is an origin-scoped header that must never
// cross origin boundaries. Any non-empty header outside IsCrossOriginSafeHeader is
// scoped to its original origin so custom API keys (such as X-API-Key) cannot leak.
func IsCredentialHeader(name string) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return false
	}
	return !IsCrossOriginSafeHeader(n)
}

// HasCredentialHeaders reports whether headers contains a non-empty Authorization,
// Proxy-Authorization, or Cookie header.
func HasCredentialHeaders(headers map[string]string) bool {
	for k, v := range headers {
		if IsCredentialHeader(k) && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// StripCredentialHeaders returns a copy of headers with Authorization, Proxy-Authorization,
// and Cookie removed.
func StripCredentialHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	var out map[string]string
	for k, v := range headers {
		if IsCredentialHeader(k) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(headers))
		}
		out[k] = v
	}
	return out
}

// SameOriginClient clones base with a CheckRedirect policy that strips Authorization,
// Proxy-Authorization, and Cookie headers whenever a redirect crosses scheme, host, or port,
// or bounces back after leaving the initial origin.
func SameOriginClient(base *http.Client) *http.Client {
	if base == nil {
		base = DefaultHTTPClient(sourceRequestTimeout)
	}
	cp := *base
	origCheck := base.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL == nil || NormalizeMediaHost(req.URL.Hostname()) == "" {
			return errRestrictedMediaRedirect
		}
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL == nil || NormalizeMediaHost(req.URL.Hostname()) == "" {
			return errRestrictedMediaRedirect
		}
		if len(via) > 0 {
			startOrigin := CanonicalOrigin(via[0].URL.String())
			same := startOrigin != "" && CanonicalOrigin(req.URL.String()) == startOrigin
			if same {
				for _, prev := range via[1:] {
					if CanonicalOrigin(prev.URL.String()) != startOrigin {
						same = false
						break
					}
				}
			}
			if !same {
				for k := range req.Header {
					if !IsCrossOriginSafeHeader(k) {
						delete(req.Header, k)
					}
				}
				if req.URL != nil {
					req.URL.User = nil
				}
			}
		}
		return nil
	}
	return &cp
}

// ScrubURLError redacts userinfo, query strings, and provider credentials in the
// path of a *url.Error while preserving the underlying error for classification.
func ScrubURLError(err error) error {
	return scrubURLError(err)
}

func scrubURLError(err error) error {
	uerr, ok := err.(*url.Error)
	if !ok || uerr == nil {
		return err
	}
	scrubbed := *uerr
	scrubbed.URL = redactURLForError(uerr.URL)
	return &scrubbed
}

func redactURLForError(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Opaque != "" {
		return redactRawURLForError(raw)
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	if path := u.EscapedPath(); path != "" {
		if masked := redactStreamPath(path); masked != path {
			u.Path, _ = url.PathUnescape(masked)
			u.RawPath = masked
		}
	}
	return u.String()
}

// redactRawURLForError scrubs a URL that does not parse, without ever returning the
// credential-bearing parts.
func redactRawURLForError(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	prefix, rest := "", raw
	if i := strings.Index(raw, "://"); i >= 0 {
		prefix, rest = raw[:i+3], raw[i+3:]
	} else if strings.HasPrefix(raw, "//") {
		prefix, rest = "//", raw[2:]
	}
	authority, path, hasPath := strings.Cut(rest, "/")
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	if hasPath {
		return prefix + authority + redactStreamPath("/"+path)
	}
	return prefix + authority
}

func redactStreamPath(path string) string {
	segments := strings.Split(path, "/")
	changed := false
	for i := 1; i+2 < len(segments); i++ {
		segment, _ := url.PathUnescape(segments[i])
		if strings.EqualFold(segment, "live") || strings.EqualFold(segment, "timeshift") {
			segments[i+1], segments[i+2] = "REDACTED", "REDACTED"
			changed = true
			i += 2
		}
	}
	if changed {
		return strings.Join(segments, "/")
	}
	return path
}

func readInitialPrefix(r io.Reader, buf []byte, minBytes int) (int, error) {
	total := 0
	for total < minBytes && total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// proxyCopyBufPool recycles the 32 KiB streaming buffers of the loopback proxy so a busy
// playlist or segment stream does not allocate one buffer per request.
var proxyCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 32*1024)
		return &buf
	},
}

func getProxyCopyBuf() *[]byte {
	buf, _ := proxyCopyBufPool.Get().(*[]byte)
	if buf == nil {
		b := make([]byte, 32*1024)
		return &b
	}
	return buf
}

// HasMPEGTransportStreamPrefix checks for recurring sync bytes in common TS packet layouts.
func HasMPEGTransportStreamPrefix(prefix []byte) bool {
	for _, size := range [...]int{188, 192, 204} {
		// M2TS packets start with a four-byte timestamp before the sync byte.
		offset := 0
		if size == 192 {
			offset = 4
		}
		if len(prefix) > offset+size && prefix[offset] == 0x47 && prefix[offset+size] == 0x47 &&
			(len(prefix) <= offset+2*size || prefix[offset+2*size] == 0x47) {
			return true
		}
	}
	return false
}

func canSniffPlaylist(statusCode int, contentRange string) bool {
	if statusCode == http.StatusOK {
		return true
	}
	if statusCode == http.StatusPartialContent {
		cr := strings.ToLower(strings.TrimSpace(contentRange))
		return strings.HasPrefix(cr, "bytes 0-")
	}
	return false
}

func isKnownPlaylistPath(path string) bool {
	path = strings.ToLower(path)
	return strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".m3u")
}

type storedProxyCookie struct {
	name   string
	value  string
	path   string
	secure bool
	expiry time.Time
}

// Bounds keep an unbounded set of upstream origins from growing the proxy cookie jar without
// limit: every origin may contribute at most maxProxyJarCookies cookies of at most
// maxProxyJarValueLen bytes, and only maxProxyJarOrigins origins are tracked at once.
const (
	maxProxyJarOrigins  = 32
	maxProxyJarCookies  = 100
	maxProxyJarValueLen = 4096
	// maxProxyCookieMaxAgeSeconds caps Max-Age before it is multiplied by time.Second so a
	// hostile or broken server cannot overflow time.Duration.
	maxProxyCookieMaxAgeSeconds = 10 * 365 * 86400
)

type originScopedProxyJar struct {
	mu      sync.RWMutex
	origins map[string][]storedProxyCookie
}

func newOriginScopedProxyJar() *originScopedProxyJar {
	return &originScopedProxyJar{origins: make(map[string][]storedProxyCookie)}
}

// sanitizeProxyCookiePart removes characters that could split a stored cookie pair or a
// Cookie header when the jar replays it upstream.
func sanitizeProxyCookiePart(s string) string {
	if !strings.ContainsAny(s, "\r\n\x00") {
		return s
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case '\r', '\n', 0:
			return -1
		default:
			return r
		}
	}, s)
}

func truncateProxyCookieValue(s string) string {
	if len(s) <= maxProxyJarValueLen {
		return s
	}
	return s[:maxProxyJarValueLen]
}

func proxyCookieExpired(sc storedProxyCookie, now time.Time) bool {
	return !sc.expiry.IsZero() && !sc.expiry.After(now)
}

func proxyDefaultCookiePath(reqPath string) string {
	if reqPath == "" || !strings.HasPrefix(reqPath, "/") {
		return "/"
	}
	if idx := strings.LastIndexByte(reqPath, '/'); idx > 0 {
		return reqPath[:idx]
	}
	return "/"
}

func proxyCookiePathMatches(reqPath, cookiePath string) bool {
	if cookiePath == "" || cookiePath == "/" {
		return true
	}
	if reqPath == "" {
		reqPath = "/"
	}
	if reqPath == cookiePath {
		return true
	}
	if strings.HasPrefix(reqPath, cookiePath) {
		if strings.HasSuffix(cookiePath, "/") {
			return true
		}
		return len(reqPath) > len(cookiePath) && reqPath[len(cookiePath)] == '/'
	}
	return false
}

func (j *originScopedProxyJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if j == nil || u == nil || len(cookies) == 0 {
		return
	}
	orig := CanonicalOrigin(u.String())
	if orig == "" {
		return
	}
	now := time.Now()
	reqHost := strings.ToLower(u.Hostname())

	j.mu.Lock()
	defer j.mu.Unlock()
	cur, known := j.origins[orig]
	if !known && len(j.origins) >= maxProxyJarOrigins {
		// Expired cookies on hosts we no longer visit must release their slots.
		for origin, entries := range j.origins {
			if !slices.ContainsFunc(entries, func(sc storedProxyCookie) bool { return !proxyCookieExpired(sc, now) }) {
				delete(j.origins, origin)
			}
		}
		if len(j.origins) >= maxProxyJarOrigins {
			return
		}
	}
	cur = slices.DeleteFunc(cur, func(sc storedProxyCookie) bool { return proxyCookieExpired(sc, now) })
	for _, ck := range cookies {
		if ck == nil {
			continue
		}
		name := sanitizeProxyCookiePart(strings.TrimSpace(ck.Name))
		if name == "" || !httpguts.ValidHeaderFieldName(name) {
			continue
		}
		if d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ck.Domain), ".")); d != "" {
			if reqHost != d && !strings.HasSuffix(reqHost, "."+d) {
				continue
			}
		}
		path := strings.TrimSpace(ck.Path)
		if path == "" || !strings.HasPrefix(path, "/") {
			path = proxyDefaultCookiePath(u.Path)
		}
		var expiry time.Time
		expired := false
		switch {
		case ck.MaxAge < 0:
			expired = true
		case ck.MaxAge > 0:
			// Clamp before converting so Max-Age cannot overflow time.Duration.
			seconds := min(ck.MaxAge, maxProxyCookieMaxAgeSeconds)
			expiry = now.Add(time.Duration(seconds) * time.Second)
		case !ck.Expires.IsZero():
			expiry = ck.Expires
			if !expiry.After(now) {
				expired = true
			}
		}
		idx := -1
		for i, existing := range cur {
			if existing.name == name && existing.path == path {
				idx = i
				break
			}
		}
		if expired {
			if idx >= 0 {
				cur = append(cur[:idx], cur[idx+1:]...)
			}
			continue
		}
		sc := storedProxyCookie{
			name:   name,
			value:  truncateProxyCookieValue(sanitizeProxyCookiePart(ck.Value)),
			path:   path,
			secure: ck.Secure,
			expiry: expiry,
		}
		switch {
		case idx >= 0:
			cur[idx] = sc
		case len(cur) >= maxProxyJarCookies:
			// Keep the newest session state: drop the oldest pair to stay within the cap.
			cur = append(cur[:0], cur[1:]...)
			cur = append(cur, sc)
		default:
			cur = append(cur, sc)
		}
	}
	if len(cur) == 0 {
		// Never hold an origin slot for a jar entry that stores nothing.
		delete(j.origins, orig)
		return
	}
	j.origins[orig] = cur
}

func (j *originScopedProxyJar) Cookies(u *url.URL) []*http.Cookie {
	if j == nil || u == nil {
		return nil
	}
	orig := CanonicalOrigin(u.String())
	if orig == "" {
		return nil
	}
	now := time.Now()
	isHTTPS := strings.EqualFold(u.Scheme, "https")
	reqPath := u.Path
	if reqPath == "" {
		reqPath = "/"
	}

	j.mu.Lock()
	cur := j.origins[orig]
	if len(cur) > 0 {
		pruned := slices.DeleteFunc(cur, func(sc storedProxyCookie) bool { return proxyCookieExpired(sc, now) })
		if len(pruned) == 0 {
			delete(j.origins, orig)
		} else if len(pruned) != len(cur) {
			j.origins[orig] = pruned
		}
		cur = pruned
	}
	var matched []storedProxyCookie
	for _, sc := range cur {
		if sc.secure && !isHTTPS {
			continue
		}
		if !proxyCookiePathMatches(reqPath, sc.path) {
			continue
		}
		matched = append(matched, sc)
	}
	j.mu.Unlock()

	if len(matched) == 0 {
		return nil
	}
	sort.SliceStable(matched, func(i, j int) bool {
		return len(matched[i].path) > len(matched[j].path)
	})
	out := make([]*http.Cookie, len(matched))
	for i, sc := range matched {
		out[i] = &http.Cookie{Name: sc.name, Value: sc.value}
	}
	return out
}

type hopScopedProxyJar struct {
	base       *originScopedProxyJar
	leftOrigin *atomic.Bool
}

func (h *hopScopedProxyJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if h == nil || h.base == nil || (h.leftOrigin != nil && h.leftOrigin.Load()) {
		return
	}
	h.base.SetCookies(u, cookies)
}

func (h *hopScopedProxyJar) Cookies(u *url.URL) []*http.Cookie {
	if h == nil || h.base == nil || (h.leftOrigin != nil && h.leftOrigin.Load()) {
		return nil
	}
	return h.base.Cookies(u)
}

var errRestrictedMediaRedirect = errors.New("upstream media redirect to a restricted destination")

// errRestrictedMediaDial reports a connection attempt whose resolved address is internal:
// a public origin must not pivot the proxy onto loopback, RFC1918, link-local or cloud
// metadata addresses through DNS.
var errRestrictedMediaDial = errors.New("upstream media dial to a restricted destination")

// publicPlaylistURIDisallowed reports whether a playlist served by a public origin may not
// register absURL as a proxy target. It is the whole policy behind the manifest guard, so
// the callback below and its regression test share one rule. isRestrictedMediaHost already
// covers loopback names, cloud metadata hostnames and the IPv6 transition forms that embed
// an internal IPv4 address.
func publicPlaylistURIDisallowed(absURL string) bool {
	u, err := url.Parse(absURL)
	if err != nil || u == nil {
		return true
	}
	return isRestrictedMediaTarget(u.Hostname())
}

// dialRestrictedMediaGuard verifies the entire DNS answer before dialing any address.
// The dialer receives only verified IP literals, while http.Transport retains the
// requested hostname for TLS verification and connection pooling.
func dialRestrictedMediaGuard(
	base func(context.Context, string, string) (net.Conn, error),
	lookupIP func(context.Context, string, string) ([]netip.Addr, error),
) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if isRestrictedMediaTarget(host) {
			return nil, errRestrictedMediaDial
		}
		literal, err := netip.ParseAddr(host)
		if err != nil {
			literal = parseHostIP(normalizeHostName(host))
		}
		if literal.IsValid() {
			if isRestrictedMediaAddr(literal.WithZone("")) {
				return nil, errRestrictedMediaDial
			}
			return base(ctx, network, net.JoinHostPort(literal.String(), port))
		}

		family := "ip"
		switch network {
		case "tcp4":
			family = "ip4"
		case "tcp6":
			family = "ip6"
		}
		resolved, err := lookupIP(ctx, family, host)
		if err != nil {
			return nil, err
		}
		if len(resolved) == 0 {
			return nil, errRestrictedMediaDial
		}
		for _, ip := range resolved {
			if !ip.IsValid() || isRestrictedMediaAddr(ip.WithZone("")) {
				return nil, errRestrictedMediaDial
			}
		}
		for _, ip := range resolved {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var conn net.Conn
			conn, err = base(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
		}
		return nil, err
	}
}

// restrictedDialTransport routes each request to the dial-guarded transport when it goes
// directly to its origin, and to the untouched transport when a forward proxy is configured
// for it. A forward proxy dials its own endpoint, so guarding that hop would reject a
// deliberately configured loopback proxy that the user chose.
type restrictedDialTransport struct {
	policy  func(*http.Request) (*url.URL, error)
	direct  http.RoundTripper
	proxied http.RoundTripper
	closers []func()
}

type selectedMediaProxyKey struct{}

func (rt *restrictedDialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || isRestrictedMediaTarget(req.URL.Hostname()) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errRestrictedMediaDial
	}
	if rt.policy != nil {
		proxy, err := rt.policy(req)
		if err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
		if proxy != nil {
			ctx := context.WithValue(req.Context(), selectedMediaProxyKey{}, proxy)
			return rt.proxied.RoundTrip(req.WithContext(ctx))
		}
	}
	return rt.direct.RoundTrip(req)
}

func (rt *restrictedDialTransport) Unwrap() http.RoundTripper { return rt.proxied }

func (rt *restrictedDialTransport) CloseIdleConnections() {
	for _, closeIdle := range rt.closers {
		if closeIdle != nil {
			closeIdle()
		}
	}
}

// WithRestrictedDialGuard copies client and clones its underlying *http.Transport
// to limit direct connections to public addresses. Transport.Clone may initialize
// the original transport's HTTP/2 defaults. Clients whose underlying transport
// has no accessible dialer are returned as supplied.
func WithRestrictedDialGuard(client *http.Client) *http.Client {
	return withRestrictedDialGuard(client)
}

// IsRestrictedDialGuarded reports whether the client's transport already uses
// the guard installed by WithRestrictedDialGuard, including under retry layers.
func IsRestrictedDialGuarded(client *http.Client) bool {
	if client == nil {
		return false
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	for depth := 0; depth < 16; depth++ {
		switch rt := transport.(type) {
		case *restrictedDialTransport:
			return rt != nil
		case *retryingRoundTripper:
			transport = rt.Unwrap()
		default:
			return false
		}
	}
	return false
}

// withRestrictedDialGuard returns a copy of client whose direct connections may only reach
// public addresses. A client whose transport is not an *http.Transport (a custom round
// tripper from a test or another caller) is returned unchanged, and has no dialer to guard.
func withRestrictedDialGuard(client *http.Client) *http.Client {
	if client == nil {
		return client
	}
	// Already guarded: reuse the installed guard instead of unwrapping it. The guard's
	// Unwrap exposes only the proxied half, whose Proxy policy always answers nil, so
	// rebuilding from it would silently drop the caller's forward-proxy decision and
	// clone two more transports on every wrap.
	if IsRestrictedDialGuarded(client) {
		cloned := *client
		return &cloned
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	tr := BaseHTTPTransport(transport)
	if tr == nil {
		return client
	}
	direct := tr.Clone()
	direct.Proxy = nil
	baseDial := direct.DialContext
	if baseDial == nil {
		baseDial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	direct.DialContext = dialRestrictedMediaGuard(baseDial, net.DefaultResolver.LookupNetIP)
	// Use the transport's TLS handshake so it verifies the original hostname on
	// the socket opened by the guarded DialContext.
	direct.DialTLSContext = nil
	direct.DialTLS = nil
	proxied := tr.Clone()
	proxied.Proxy = func(req *http.Request) (*url.URL, error) {
		proxy, _ := req.Context().Value(selectedMediaProxyKey{}).(*url.URL)
		return proxy, nil
	}
	wrap := func(base *http.Transport) http.RoundTripper {
		if retrying, ok := client.Transport.(*retryingRoundTripper); ok {
			// Keep the AFRetrier policy on both connection setups.
			clone := *retrying
			clone.base = base
			return &clone
		}
		return base
	}
	cloned := *client
	cloned.Transport = &restrictedDialTransport{
		policy:  tr.Proxy,
		direct:  wrap(direct),
		proxied: wrap(proxied),
		closers: []func(){direct.CloseIdleConnections, proxied.CloseIdleConnections},
	}
	return &cloned
}

func sameOriginClientWithJar(base *http.Client, jar *originScopedProxyJar, initial *url.URL) *http.Client {
	cp := *base
	origCheck := base.CheckRedirect
	var leftOrigin atomic.Bool
	if jar != nil {
		cp.Jar = &hopScopedProxyJar{base: jar, leftOrigin: &leftOrigin}
	}
	initialRestricted := IsRestrictedMediaHost(initial.Hostname())
	allowed := func(u *url.URL) bool {
		return u != nil && (u.Scheme == "http" || u.Scheme == "https") && NormalizeMediaHost(u.Hostname()) != "" &&
			(initialRestricted || !isRestrictedMediaHost(u.Hostname()))
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !allowed(req.URL) {
			return errRestrictedMediaRedirect
		}
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if !allowed(req.URL) {
			return errRestrictedMediaRedirect
		}
		if len(via) > 0 {
			startOrigin := CanonicalOrigin(via[0].URL.String())
			same := startOrigin != "" && CanonicalOrigin(req.URL.String()) == startOrigin
			if same {
				for _, prev := range via[1:] {
					if CanonicalOrigin(prev.URL.String()) != startOrigin {
						same = false
						break
					}
				}
			}
			if !same {
				leftOrigin.Store(true)
				for k := range req.Header {
					if !IsCrossOriginSafeHeader(k) {
						delete(req.Header, k)
					}
				}
				if req.URL != nil {
					req.URL.User = nil
				}
			}
		}
		return nil
	}
	return &cp
}

func rewriteLocalProxyPlaylist(text string, baseURL *url.URL, register func(absURL string) string) string {
	return RewriteProxyHLSPlaylist(text, baseURL, func(absURL, ext string) string {
		return fmt.Sprintf("/p/%s%s", register(absURL), ext)
	})
}

func rewriteSameOriginProxyPlaylist(text string, baseURL *url.URL, inherited HLSVariables, allowed *HLSProxyTargets, initialRestricted bool) (string, error) {
	batch := allowed.NewBatch()
	rewritten, err := RewriteProxyHLSPlaylistWithVariablesBoundedErr(text, baseURL, inherited, MaxExpandedHLSPlaylistBytes, func(absURL, ext string, vars HLSVariables) (string, error) {
		if !initialRestricted && publicPlaylistURIDisallowed(absURL) {
			return "", ErrHLSDisallowedURI
		}
		token, err := batch.Register(absURL, vars)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("/p/%s%s", token, ext), nil
	})
	if err != nil {
		batch.Abort()
		return "", err
	}
	if err := batch.Commit(); err != nil {
		batch.Abort()
		return "", err
	}
	return rewritten, nil
}

const (
	hlsProxyResponseHeaderTimeout = 20 * time.Second
	hlsProxyTLSHandshakeTimeout   = 10 * time.Second
)

type hlsProxyHeaderDeadlines struct {
	ResponseHeader time.Duration
	TLSHandshake   time.Duration
}

// applyHLSSourceProxyHeaderDeadlines installs those deadlines on a copy of the
// client's transport. The pooled transport is shared with every other caller of
// the same proxy policy, so it must never be mutated: the copy is what the
// caller then tracks for CloseIdleConnections. A round tripper with no accessible
// *http.Transport (a test double, or another caller's custom stack) is left alone.
func applyHLSSourceProxyHeaderDeadlines(client *http.Client, deadlines hlsProxyHeaderDeadlines) {
	if client == nil {
		return
	}
	rt := client.Transport
	retrying, _ := rt.(*retryingRoundTripper)
	if retrying != nil {
		rt = retrying.Unwrap()
	}
	transport, ok := rt.(*http.Transport)
	if !ok || transport == nil {
		return
	}
	clone := transport.Clone()
	if v := deadlines.ResponseHeader; v > 0 &&
		(clone.ResponseHeaderTimeout <= 0 || clone.ResponseHeaderTimeout > v) {
		clone.ResponseHeaderTimeout = v
	}
	if v := deadlines.TLSHandshake; v > 0 &&
		(clone.TLSHandshakeTimeout <= 0 || clone.TLSHandshakeTimeout > v) {
		clone.TLSHandshakeTimeout = v
	}
	if retrying != nil {
		// Keep the AFRetrier policy on the replacement connection setup.
		cloneRetrying := *retrying
		cloneRetrying.base = clone
		client.Transport = &cloneRetrying
		return
	}
	client.Transport = clone
}

// SameOriginProxyOptions configures StartSameOriginHTTPProxyWithOptions.
type SameOriginProxyOptions struct {
	UserAgent          string
	Referer            string
	Headers            map[string]string
	ProxyURL           string
	DisableSystemProxy bool
}

// ValidateHeaders rejects malformed HTTP headers before a proxy or subprocess starts.
func (opts SameOriginProxyOptions) ValidateHeaders() error {
	if !httpguts.ValidHeaderFieldValue(opts.UserAgent) {
		return errors.New("invalid stream user agent")
	}
	if !httpguts.ValidHeaderFieldValue(opts.Referer) {
		return errors.New("invalid stream referer")
	}
	for name, value := range opts.Headers {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return errors.New("invalid stream header")
		}
	}
	return nil
}

// StartSameOriginHTTPProxy starts an ephemeral loopback HTTP proxy for subprocesses (FFmpeg / FFprobe)
// so HTTP(S) requests and redirects never leak Authorization, Proxy-Authorization, Cookie, or Referer
// across origins, preserve same-origin session cookies, and strictly allow only app-selected upstream URLs.
func StartSameOriginHTTPProxy(
	ctx context.Context,
	rawURL, userAgent, referer string,
	headers map[string]string,
	proxyURL string,
) (localURL string, stop func(), err error) {
	return StartSameOriginHTTPProxyWithOptions(ctx, rawURL, SameOriginProxyOptions{
		UserAgent: userAgent,
		Referer:   referer,
		Headers:   headers,
		ProxyURL:  proxyURL,
	})
}

// StartSameOriginHTTPProxyWithOptions starts an ephemeral loopback HTTP proxy with explicit proxy policy.
func StartSameOriginHTTPProxyWithOptions(
	ctx context.Context,
	rawURL string,
	opts SameOriginProxyOptions,
) (localURL string, stop func(), err error) {
	return startSameOriginHTTPProxy(ctx, rawURL, opts, hlsProxyHeaderDeadlines{
		ResponseHeader: hlsProxyResponseHeaderTimeout,
		TLSHandshake:   hlsProxyTLSHandshakeTimeout,
	})
}

func startSameOriginHTTPProxy(
	ctx context.Context,
	rawURL string,
	opts SameOriginProxyOptions,
	deadlines hlsProxyHeaderDeadlines,
) (localURL string, stop func(), err error) {
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || NormalizeMediaHost(parsed.Hostname()) == "" || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
		return "", nil, errors.New("invalid HTTP(S) URL for same-origin proxy")
	}
	if err := opts.ValidateHeaders(); err != nil {
		return "", nil, err
	}

	baseClient, err := NewHTTPClient(0, ProxyConfig{
		UseSystemProxy:  !opts.DisableSystemProxy,
		UseCustomProxy:  strings.TrimSpace(opts.ProxyURL) != "",
		CustomProxyAddr: opts.ProxyURL,
	})
	if err != nil {
		return "", nil, err
	}
	jar := newOriginScopedProxyJar()

	hdrs := make(map[string]string, len(opts.Headers)+1)
	for k, v := range opts.Headers {
		if !strings.EqualFold(k, "Host") {
			hdrs[k] = v
		}
	}
	if r := strings.TrimSpace(opts.Referer); r != "" {
		for k := range hdrs {
			if strings.EqualFold(k, "Referer") {
				delete(hdrs, k)
			}
		}
		hdrs["Referer"] = r
	}
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = DefaultUserAgent()
	}
	origOrigin := CanonicalOrigin(rawURL)

	// Capability-based allowlist: only the initial stream URL and URIs rewritten from
	// its fetched playlists can ever be requested through this loopback listener.
	var allowed HLSProxyTargets
	initialToken := allowed.RegisterRoot(rawURL, HLSVariables{})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	baseAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(tcpAddr.Port))

	sharedTransport := baseClient.Transport
	baseClient.Timeout = 0 // Keep active media responses open until the subprocess or context stops.
	// Ordinary media and blocking reloads use the same phase deadlines.
	// Applying a reload minimum would widen a stricter transport deadline.
	applyHLSSourceProxyHeaderDeadlines(baseClient, deadlines)
	initialRestricted := IsRestrictedMediaHost(parsed.Hostname())
	if !initialRestricted {
		baseClient = withRestrictedDialGuard(baseClient)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	// Handler requests inherit this context through srv.BaseContext, so cancelling it in
	// closeProxy aborts every in-flight upstream fetch at once instead of leaving a
	// stream body to finish reading from a hung CDN edge.
	proxyCtx, proxyCancel := context.WithCancel(ctx)

	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.URL.Path, "/p/") {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
		leaf := strings.TrimPrefix(req.URL.Path, "/p/")
		if leaf == "" || strings.Contains(leaf, "/") {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
		tok := leaf
		if dot := strings.IndexByte(tok, '.'); dot > 0 {
			tok = tok[:dot]
		}
		target, inherited, ok := allowed.Lookup(tok)
		if !ok || target == "" {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
		if proxyCtx.Err() != nil {
			http.Error(w, "proxy closed", http.StatusGone)
			return
		}

		headers := hdrs
		if origOrigin == "" || CanonicalOrigin(target) != origOrigin {
			headers = StripCredentialHeaders(hdrs)
		}
		rng := strings.TrimSpace(req.Header.Get("Range"))
		query := req.URL.Query()
		fetch := func(withoutRange bool) (*http.Response, error) {
			upReq, err := http.NewRequestWithContext(req.Context(), http.MethodGet, target, nil)
			if err != nil {
				return nil, err
			}
			ForwardHLSDeliveryDirectives(upReq.URL, query)
			ApplyHeaders(upReq, headers, ua)
			if withoutRange {
				upReq.Header.Del("Range")
			} else if rng != "" {
				upReq.Header.Set("Range", rng)
			}
			resp, err := sameOriginClientWithJar(baseClient, jar, parsed).Do(upReq)
			if err == nil && resp.StatusCode == http.StatusOK {
				if err = netx.DecodeGzipResponse(resp); err != nil {
					resp.Body.Close()
					return nil, err
				}
			}
			return resp, err
		}
		targetURL, err := url.Parse(target)
		if err != nil {
			http.Error(w, "invalid upstream media URL", http.StatusBadGateway)
			return
		}
		// Belt and braces for the playlist guard: nothing registered by a public origin may
		// resolve to an internal destination, whichever path registered it.
		if NormalizeMediaHost(targetURL.Hostname()) == "" || (!initialRestricted && isRestrictedMediaHost(targetURL.Hostname())) {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
		knownPlaylist := isKnownPlaylistPath(targetURL.Path)
		withoutRange := knownPlaylist
		resp, err := fetch(withoutRange)
		if !withoutRange && err == nil && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable &&
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Request.Header.Get("Range"))), "bytes=0-") {
			resp.Body.Close()
			withoutRange = true
			resp, err = fetch(withoutRange)
		}
		if err != nil {
			http.Error(w, "upstream media request failed", http.StatusBadGateway)
			return
		}
		defer func() {
			if resp != nil {
				resp.Body.Close()
			}
		}()

		ct := resp.Header.Get("Content-Type")
		mediaType := netx.HTTPMediaType(ct)
		typedMedia := strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/")
		redirected := resp.Request.Response != nil
		finalPlaylist := isKnownPlaylistPath(resp.Request.URL.Path)
		isPlaylist := strings.Contains(mediaType, "mpegurl") || (!typedMedia && finalPlaylist)
		playlistRetried := false
		if !isPlaylist {
			switch netx.InspectPartialGzipHLS(resp) {
			case netx.PartialGzipHLS:
				isPlaylist = true
			case netx.PartialGzipTruncated:
				if !withoutRange && resp.Request.Header.Get("Range") != "" {
					fullResp := netx.FetchFullGzipHLS(func() (*http.Response, error) { return fetch(true) })
					if fullResp != nil {
						_ = resp.Body.Close()
						resp = fullResp
						ct = resp.Header.Get("Content-Type")
						isPlaylist = true
						playlistRetried = true
					}
				}
			}
		}

		var sniffed []byte
		var sniffEOF bool
		var sniffedTS bool
		if !playlistRetried && resp.Header.Get("Content-Encoding") == "" && canSniffPlaylist(resp.StatusCode, resp.Header.Get("Content-Range")) {
			head := make([]byte, 512)
			n, sErr := readInitialPrefix(resp.Body, head, 16)
			if n > 0 {
				sniffed = head[:n]
				trimmed := bytes.TrimSpace(bytes.TrimPrefix(sniffed, []byte("\xef\xbb\xbf")))
				if bytes.HasPrefix(trimmed, []byte("#EXTM3U")) {
					isPlaylist = true
				} else if HasMPEGTransportStreamPrefix(sniffed) {
					isPlaylist, sniffedTS = false, true
				} else if redirected && resp.StatusCode == http.StatusOK && !bytes.HasPrefix([]byte("#EXTM3U"), trimmed) {
					// A redirected response can carry the entry playlist's MIME type.
					isPlaylist = false
				}
			}
			if sErr == io.EOF {
				sniffEOF = true
			} else if sErr != nil {
				message := "upstream media read failed"
				if errors.Is(sErr, io.ErrUnexpectedEOF) {
					message = "unexpected EOF"
				}
				http.Error(w, message, http.StatusBadGateway)
				return
			}
		}

		if isPlaylist && resp.StatusCode == http.StatusPartialContent {
			if !withoutRange && resp.Request.Header.Get("Range") != "" {
				resp.Body.Close()
				resp, err = fetch(true)
				if err != nil {
					http.Error(w, "upstream media request failed", http.StatusBadGateway)
					return
				}
				playlistRetried = true
				sniffed, sniffEOF = nil, false
				ct = resp.Header.Get("Content-Type")
			}
			if resp.StatusCode == http.StatusPartialContent {
				http.Error(w, "upstream returned a partial HLS playlist without a range request", http.StatusBadGateway)
				return
			}
		}

		badPlaylistType := (isPlaylist || knownPlaylist || finalPlaylist) &&
			(netx.IsHTMLMediaType(netx.HTTPMediaType(ct)) || netx.LooksLikeHTML(sniffed))
		if resp.StatusCode == http.StatusOK && (badPlaylistType || (playlistRetried && resp.Header.Get("Content-Encoding") != "")) {
			http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
			return
		}
		if isPlaylist && resp.StatusCode == http.StatusOK && (resp.Uncompressed || resp.Header.Get("Content-Encoding") == "") {
			// Count the sniffed prefix and the decoded stream in one buffer. Read one
			// extra byte to distinguish a full budget from an oversized playlist.
			const maxPlaylistBytes = 8 << 20
			var manifest strings.Builder
			_, _ = manifest.Write(sniffed)
			if !sniffEOF {
				limit := int64(maxPlaylistBytes+1) - int64(len(sniffed))
				if _, err := io.Copy(&manifest, io.LimitReader(resp.Body, limit)); err != nil {
					http.Error(w, "upstream HLS playlist read failed", http.StatusBadGateway)
					return
				}
			}
			if manifest.Len() > maxPlaylistBytes {
				http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
				return
			}
			text := manifest.String()
			hasPlaylistHeader := strings.Contains(text, "#EXTM3U")
			sample := text[:min(len(text), netx.HTTPHTMLSampleSize)]
			if netx.LooksLikeHTML([]byte(sample)) || (playlistRetried && !hasPlaylistHeader) {
				http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
				return
			}
			if hasPlaylistHeader {
				rewritten, rwErr := rewriteSameOriginProxyPlaylist(text, resp.Request.URL, inherited, &allowed, initialRestricted)
				if rwErr != nil {
					switch {
					case errors.Is(rwErr, ErrHLSProxyBudgetExceeded):
						http.Error(w, "upstream HLS playlist references too many segments", http.StatusBadGateway)
					case errors.Is(rwErr, ErrHLSDisallowedURI):
						http.Error(w, "upstream HLS playlist references a disallowed URI", http.StatusBadGateway)
					default:
						http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
					}
					return
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, rewritten)
				return
			}
			if ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.WriteString(w, text)
			return
		}

		for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		if sniffedTS {
			w.Header().Set("Content-Type", "video/mp2t")
		}
		for _, encoding := range resp.Header.Values("Content-Encoding") {
			w.Header().Add("Content-Encoding", encoding)
		}
		w.WriteHeader(resp.StatusCode)
		flusher, _ := w.(http.Flusher)
		if len(sniffed) > 0 {
			if _, wErr := w.Write(sniffed); wErr != nil {
				return
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
		if sniffEOF {
			return
		}
		buf := getProxyCopyBuf()
		defer proxyCopyBufPool.Put(buf)
		for {
			n, readErr := resp.Body.Read(*buf)
			if n > 0 {
				if _, writeErr := w.Write((*buf)[:n]); writeErr != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if readErr == io.EOF {
				return
			}
			if readErr != nil {
				// Headers are committed. A clean chunked terminator would hide the upstream failure.
				panic(http.ErrAbortHandler)
			}
		}
	})

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return proxyCtx },
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	var stopOnce sync.Once
	closeProxy := func() {
		stopOnce.Do(func() {
			// Cancel first: every handler's request context, and therefore every
			// upstream request it started, is released before the listener goes away.
			proxyCancel()
			_ = srv.Close()
			_ = ln.Close()
			allowed.Clear()
			// The pool is shared with other clients.
			if baseClient.Transport != sharedTransport {
				baseClient.CloseIdleConnections()
			}
		})
	}
	stopOnParentCancel := context.AfterFunc(ctx, closeProxy)
	stopFn := func() {
		stopOnParentCancel()
		closeProxy()
	}

	// Path is percent-decoded. Only append a URL-safe media extension.
	ext := path.Ext(parsed.Path)
	if len(ext) < 2 || len(ext) > 6 {
		ext = ""
	}
	for i := 1; i < len(ext); i++ {
		b := ext[i]
		if !('0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z') {
			ext = ""
			break
		}
	}
	return fmt.Sprintf("http://%s/p/%s%s", baseAddr, initialToken, ext), stopFn, nil
}
