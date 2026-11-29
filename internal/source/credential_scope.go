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
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"

	"kankan/internal/netx"
)

// CanonicalOrigin returns a normalized "scheme://host:port" origin string for HTTP(S) URLs,
// canonicalizing IPv4/IPv6 hex while preserving RFC 6874 IPv6 zone identifier case.
func CanonicalOrigin(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	rawHost := u.Hostname()
	var host string
	if addr, err := netip.ParseAddr(rawHost); err == nil {
		host = addr.String()
	} else {
		host = strings.ToLower(rawHost)
	}
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 0 || p > 65535 {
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
		base = DefaultHTTPClient(15 * time.Second)
	}
	cp := *base
	origCheck := base.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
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

// scrubURLError strips userinfo and query strings from the URL carried by a *url.Error so
// provider credentials (Xtream username/password, Stalker token=) never reach a
// SourceError message. Only the URL text is replaced, so the error chain, net.Error
// classification, and context/timeout detection still work on the returned value.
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
	if err != nil || u == nil {
		return redactRawURLForError(raw)
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	return u.String()
}

// redactRawURLForError scrubs a URL that does not parse, without ever returning the
// credential-bearing parts.
func redactRawURLForError(raw string) string {
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	if i := strings.Index(raw, "://"); i >= 0 {
		rest := raw[i+3:]
		if at := strings.IndexByte(rest, '@'); at >= 0 {
			raw = raw[:i+3] + rest[at+1:]
		}
	}
	return raw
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

// hlsFlushWriter forwards each write and flushes it immediately, preserving live-stream
// latency while letting io.CopyBuffer drive the transfer.
type hlsFlushWriter struct {
	w       io.Writer
	flusher http.Flusher
}

func (fw hlsFlushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if n > 0 && fw.flusher != nil {
		fw.flusher.Flush()
	}
	return n, err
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
		// Bound the number of tracked origins instead of letting every upstream host grow the jar.
		return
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
		if len(pruned) != len(cur) {
			j.origins[orig] = pruned
			cur = pruned
		}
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

func sameOriginClientWithJar(base *http.Client, jar *originScopedProxyJar) *http.Client {
	cp := *base
	origCheck := base.CheckRedirect
	var leftOrigin atomic.Bool
	if jar != nil {
		cp.Jar = &hopScopedProxyJar{base: jar, leftOrigin: &leftOrigin}
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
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
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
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
	baseClient.Timeout = 0 // Keep active media responses open until the subprocess or context stops.
	blockingClient := HLSBlockingReloadClient(baseClient)
	jar := newOriginScopedProxyJar()

	hdrs := make(map[string]string, len(opts.Headers)+1)
	for k, v := range opts.Headers {
		hdrs[k] = v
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

	if ctx == nil {
		ctx = context.Background()
	}
	srvCtx, srvCancel := context.WithCancel(ctx)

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
		if srvCtx.Err() != nil {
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
			client := baseClient
			if ForwardHLSDeliveryDirectives(upReq.URL, query) {
				client = blockingClient
			}
			ApplyHeaders(upReq, headers, ua)
			if withoutRange {
				upReq.Header.Del("Range")
			} else if rng != "" {
				upReq.Header.Set("Range", rng)
			}
			resp, err := sameOriginClientWithJar(client, jar).Do(upReq)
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
			http.Error(w, err.Error(), http.StatusBadGateway)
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
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() {
			if resp != nil {
				resp.Body.Close()
			}
		}()

		ct := resp.Header.Get("Content-Type")
		isPlaylist := knownPlaylist || isKnownPlaylistPath(resp.Request.URL.Path) ||
			strings.Contains(strings.ToLower(ct), "mpegurl")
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
		if !isPlaylist && resp.Header.Get("Content-Encoding") == "" && canSniffPlaylist(resp.StatusCode, resp.Header.Get("Content-Range")) {
			head := make([]byte, 512)
			n, sErr := readInitialPrefix(resp.Body, head, 16)
			if n > 0 {
				sniffed = head[:n]
				trimmed := bytes.TrimSpace(bytes.TrimPrefix(sniffed, []byte("\xef\xbb\xbf")))
				if bytes.HasPrefix(trimmed, []byte("#EXTM3U")) {
					isPlaylist = true
				}
			}
			if sErr == io.EOF {
				sniffEOF = true
			} else if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusBadGateway)
				return
			}
		}

		if isPlaylist && resp.StatusCode == http.StatusPartialContent {
			if !withoutRange && resp.Request.Header.Get("Range") != "" {
				resp.Body.Close()
				resp, err = fetch(true)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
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

		if isPlaylist && resp.StatusCode == http.StatusOK &&
			(netx.IsHTMLMediaType(netx.HTTPMediaType(ct)) || (playlistRetried && resp.Header.Get("Content-Encoding") != "")) {
			http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
			return
		}
		if isPlaylist && resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Encoding") == "" {
			const maxPlaylistBytes = 8 << 20
			var raw []byte
			if sniffEOF {
				raw = sniffed
			} else {
				limit := int64(maxPlaylistBytes+1) - int64(len(sniffed))
				rest, rErr := io.ReadAll(io.LimitReader(resp.Body, limit))
				if rErr != nil {
					http.Error(w, rErr.Error(), http.StatusBadGateway)
					return
				}
				raw = append(sniffed, rest...)
				if len(raw) > maxPlaylistBytes {
					http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
					return
				}
			}
			text := string(raw)
			hasPlaylistHeader := strings.Contains(text, "#EXTM3U")
			if netx.LooksLikeHTML(raw) || (playlistRetried && !hasPlaylistHeader) {
				http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
				return
			}
			if hasPlaylistHeader {
				// Stage every rewritten URI of this response as one batch: the manifest either
				// resolves completely or the proxy returns an error, so no segment URL handed
				// to the player was already evicted by a later segment of the same manifest.
				batch := allowed.NewBatch()
				rewritten, rwErr := RewriteProxyHLSPlaylistWithVariablesBoundedErr(text, resp.Request.URL, inherited, MaxExpandedHLSPlaylistBytes, func(absURL, ext string, vars HLSVariables) (string, error) {
					token, regErr := batch.Register(absURL, vars)
					if regErr != nil {
						return "", regErr
					}
					return fmt.Sprintf("/p/%s%s", token, ext), nil
				})
				if rwErr != nil {
					batch.Abort()
					if errors.Is(rwErr, ErrHLSProxyBudgetExceeded) {
						http.Error(w, "upstream HLS playlist references too many segments", http.StatusBadGateway)
						return
					}
					http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
					return
				}
				if cErr := batch.Commit(); cErr != nil {
					http.Error(w, "upstream HLS playlist references too many segments", http.StatusBadGateway)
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
			_, _ = w.Write(raw)
			return
		}

		for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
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
		_, _ = io.CopyBuffer(hlsFlushWriter{w: w, flusher: flusher}, resp.Body, *buf)
	})

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return srvCtx },
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	var stopOnce sync.Once
	closeProxy := func() {
		stopOnce.Do(func() {
			_ = srv.Close()
			_ = ln.Close()
			allowed.Clear()
			baseClient.CloseIdleConnections()
			if blockingClient != baseClient {
				blockingClient.CloseIdleConnections()
			}
		})
	}
	context.AfterFunc(srvCtx, closeProxy)
	stopFn := func() {
		srvCancel()
		closeProxy()
	}

	ext := filepath.Ext(parsed.Path)
	if len(ext) > 6 {
		ext = ""
	}
	return fmt.Sprintf("http://%s/p/%s%s", baseAddr, initialToken, ext), stopFn, nil
}
