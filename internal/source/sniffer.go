package source

// APTV parity (Ch. 4.2 / Ch. 14.1): bounded playlist sniffing for pasted URLs.
//
// PlaylistSniffer issues a single cheap HTTP GET against a candidate address and
// classifies the first 64 KiB of the response, so the import flow can decide
// whether the address is an IPTV subscription (M3U or TXT channel list), a single
// live stream (HLS media/master playlist or binary media), or content that must
// be rejected (HTML page, JSON error, non-2xx status, empty/unknown payload).
//
// Only deterministic outcomes are cached (SniffOutcome.Cacheable); transient
// failures (timeouts, transport errors, 5xx, 408/425/429) are re-probed on the
// next call.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"

	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
)

const (
	// maxSniffPrefixBytes bounds how much of a response body the sniffer buffers.
	maxSniffPrefixBytes = 64 << 10
	// sniffCacheMaxEntries bounds how many URL outcomes the sniffer remembers.
	sniffCacheMaxEntries = 256
	// sniffCacheTTL is how long a cacheable outcome stays valid.
	sniffCacheTTL = 5 * time.Minute
	// sniffDefaultTimeout applies when NewPlaylistSniffer receives a nil client.
	sniffDefaultTimeout = 10 * time.Second
)

// SniffOutcomeKind classifies what a sniffed URL serves.
type SniffOutcomeKind string

const (
	// SniffOutcomePlaylist marks an IPTV subscription: an M3U channel list or a
	// TXT "name,url" channel list.
	SniffOutcomePlaylist SniffOutcomeKind = "playlist"
	// SniffOutcomeSingleStream marks one live stream: an HLS media/master
	// playlist or a binary media payload.
	SniffOutcomeSingleStream SniffOutcomeKind = "single_stream"
	// SniffOutcomeRejected marks content that is not a usable source, such as an
	// HTML page, a JSON error, a non-2xx response, or an empty/unknown payload.
	SniffOutcomeRejected SniffOutcomeKind = "rejected"
)

// SniffOutcome is the result of probing one URL.
type SniffOutcome struct {
	Kind SniffOutcomeKind
	// Cacheable reports whether the outcome is deterministic for this URL and may
	// be reused within sniffCacheTTL. Transient failures (timeouts, transport
	// errors, 5xx, 408/425/429) are never cacheable.
	Cacheable bool
	// ContentType carries the response Content-Type header value as received.
	ContentType string
	// StatusCode carries the final HTTP status (0 before a request is made).
	StatusCode int
	// Detail is a short human-readable explanation (Chinese, UI-facing).
	Detail string
}

type sniffCacheEntry struct {
	outcome SniffOutcome
	expires time.Time
}

// PlaylistSniffer probes candidate playlist/stream URLs with a bounded HTTP
// prefix read and caches deterministic outcomes briefly.
//
// The zero value is usable: Sniff falls back to DefaultHTTPClient and still
// caches. A nil *PlaylistSniffer also works and behaves as an uncached sniffer.
type PlaylistSniffer struct {
	client *http.Client
	// nowFn is injectable for tests; nil means time.Now.
	nowFn func() time.Time
	// cacheValid optionally gates cache reads and writes (for example,
	// rejecting results whose native system proxy drifted mid-request).
	cacheValid func(rawURL string) bool

	mu      sync.Mutex
	entries map[string]sniffCacheEntry
}

// SetCacheValidator installs an optional predicate that must return true for a
// URL's sniff result to be read from or stored into the sniffer cache.
func (s *PlaylistSniffer) SetCacheValidator(fn func(rawURL string) bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cacheValid = fn
	s.mu.Unlock()
}

func (s *PlaylistSniffer) canUseCache(rawURL string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	fn := s.cacheValid
	s.mu.Unlock()
	return fn == nil || fn(rawURL)
}

// NewPlaylistSniffer builds a sniffer around client. A nil client uses a
// default client with the standard timeout and system proxy policy.
func NewPlaylistSniffer(client *http.Client) *PlaylistSniffer {
	return &PlaylistSniffer{
		client:  client,
		nowFn:   time.Now,
		entries: make(map[string]sniffCacheEntry),
	}
}

func (s *PlaylistSniffer) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *PlaylistSniffer) httpClient() *http.Client {
	if s != nil && s.client != nil {
		return s.client
	}
	return DefaultHTTPClient(sniffDefaultTimeout)
}

// Sniff probes rawURL and returns its classification.
//
// Deterministic outcomes are cached per URL for sniffCacheTTL. Credentials never
// enter the cache: when headers carry a credential header the cache is bypassed
// entirely, and URLs with embedded userinfo are scoped by a hash of it.
func (s *PlaylistSniffer) Sniff(ctx context.Context, rawURL string, headers map[string]string, fallbackUA string) SniffOutcome {
	target := strings.TrimSpace(rawURL)
	if target == "" {
		return SniffOutcome{Kind: SniffOutcomeRejected, Cacheable: true, Detail: "请先输入直播源地址"}
	}
	key, cacheableKey := sniffCacheKey(target, headers, fallbackUA)
	if cacheableKey && s.canUseCache(target) {
		if out, ok := s.cacheLoad(key); ok {
			return out
		}
	}
	out := s.fetchOutcome(ctx, target, headers, fallbackUA)
	if cacheableKey && out.Cacheable && s.canUseCache(target) {
		s.cacheStore(key, out)
	}
	return out
}

// ClearCache drops every cached outcome.
func (s *PlaylistSniffer) ClearCache() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = make(map[string]sniffCacheEntry)
}

func (s *PlaylistSniffer) cacheLoad(key string) (SniffOutcome, bool) {
	if s == nil || key == "" {
		return SniffOutcome{}, false
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return SniffOutcome{}, false
	}
	if !now.Before(entry.expires) {
		delete(s.entries, key)
		return SniffOutcome{}, false
	}
	return entry.outcome, true
}

func (s *PlaylistSniffer) cacheStore(key string, out SniffOutcome) {
	if s == nil || key == "" {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]sniffCacheEntry)
	}
	if _, exists := s.entries[key]; !exists && len(s.entries) >= sniffCacheMaxEntries {
		s.evictLocked(now)
	}
	s.entries[key] = sniffCacheEntry{outcome: out, expires: now.Add(sniffCacheTTL)}
}

// evictLocked removes expired entries and, when the cache is still full, the
// entry that expires first (ties broken by key for deterministic behavior).
func (s *PlaylistSniffer) evictLocked(now time.Time) {
	for k, entry := range s.entries {
		if !now.Before(entry.expires) {
			delete(s.entries, k)
		}
	}
	if len(s.entries) < sniffCacheMaxEntries {
		return
	}
	var oldestKey string
	var oldestExpiry time.Time
	for k, entry := range s.entries {
		if oldestKey == "" || entry.expires.Before(oldestExpiry) ||
			(entry.expires.Equal(oldestExpiry) && k < oldestKey) {
			oldestKey, oldestExpiry = k, entry.expires
		}
	}
	if oldestKey != "" {
		delete(s.entries, oldestKey)
	}
}

// sniffCacheKey builds the cache key for a URL and reports whether caching is
// allowed. Requests carrying credential headers are never cached, so results
// cannot leak between credentials. Embedded URL passwords are scoped through a
// hash instead of being stored verbatim, and the effective request headers are
// folded in as a digest: the same URL can serve an M3U subscription to one
// User-Agent and an HLS manifest to another, so an outcome cached for one header
// set must never be replayed to another.
func sniffCacheKey(rawURL string, headers map[string]string, fallbackUA string) (string, bool) {
	if HasCredentialHeaders(headers) {
		return "", false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", false
	}
	var b strings.Builder
	b.WriteString(strings.ToLower(u.Scheme))
	b.WriteString("://")
	b.WriteString(strings.ToLower(u.Host))
	b.WriteString(u.EscapedPath())
	if u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(u.RawQuery)
	}
	if u.User != nil {
		sum := sha256.Sum256([]byte(u.User.String()))
		b.WriteString("#userinfo=")
		b.WriteString(hex.EncodeToString(sum[:8]))
	}
	b.WriteString("#headers=")
	b.WriteString(sniffHeaderScopeDigest(headers, fallbackUA))
	return b.String(), true
}

// applySniffRequestHeaders builds the exact headers the sniffer's outgoing
// request carries: the bounded prefix Range, then ApplyHeaders' defaults and the
// configured headers. fetchOutcome and the cache-key digest both go through this
// one function so the key always reflects what is actually put on the wire.
// ApplyHeaders resolves case-insensitive duplicate keys in sorted raw-key order,
// so repeated calls on the same map deterministically agree on one winner.
func applySniffRequestHeaders(req *http.Request, headers map[string]string, fallbackUA string) {
	// Ask for just the prefix when the server honors Range; configured headers
	// applied below intentionally win over this default.
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", maxSniffPrefixBytes-1))
	ApplyHeaders(req, headers, fallbackUA)
}

// sniffHeaderScopeDigest hashes the headers the sniffer will actually send,
// resolved through applySniffRequestHeaders instead of re-deriving them. In
// particular an absent User-Agent falls back to fallbackUA, while an explicit
// empty User-Agent suppresses the header on the wire (net/http omits a present
// but empty User-Agent); the two must not share a cache entry. Hashing keeps
// custom provider tokens out of the in-memory cache key while still scoping each
// outcome to them.
func sniffHeaderScopeDigest(headers map[string]string, fallbackUA string) string {
	req := &http.Request{Header: make(http.Header)}
	applySniffRequestHeaders(req, headers, fallbackUA)
	lines := make([]string, 0, len(req.Header)+2)
	for name, values := range req.Header {
		canonical := strings.ToLower(strings.TrimSpace(name))
		if canonical == "" {
			continue
		}
		value := strings.TrimSpace(strings.Join(values, ","))
		if canonical == "user-agent" && value == "" {
			// ApplyHeaders always sets User-Agent, so an empty value only occurs
			// for an explicit empty override. That request sends no User-Agent
			// header at all; record the suppressed state distinctly from the
			// fallback User-Agent that an absent header resolves to.
			value = "\x00suppressed"
		}
		lines = append(lines, canonical+"\x00"+value)
	}
	if host := strings.TrimSpace(req.Host); host != "" {
		lines = append(lines, "host\x00"+host)
	}
	slices.Sort(lines)
	// The synthetic prefix Range and a caller-supplied Range that happens to
	// have the identical value put the same header on the wire, but only the
	// synthetic one may be retried without Range. Their outcomes can therefore
	// differ, so the two request policies must never share a cache entry.
	//
	// "Sniff-Range" is itself a valid header name, so the policy flag must be
	// hashed outside the sorted caller-header entries: as one more line it could
	// be impersonated by (or cancel out) a caller header literally named
	// "Sniff-Range". Fixed section labels plus newline-terminated entries keep
	// the two sections unambiguous, since no valid header name or value may
	// contain a newline.
	h := sha256.New()
	h.Write([]byte("range-policy="))
	if hasExplicitSniffRange(headers) {
		h.Write([]byte("explicit\n"))
	} else {
		h.Write([]byte("synthetic\n"))
	}
	h.Write([]byte("headers\n"))
	for _, line := range lines {
		h.Write([]byte(line))
		h.Write([]byte("\n"))
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

func (s *PlaylistSniffer) fetchOutcome(ctx context.Context, rawURL string, headers map[string]string, fallbackUA string) SniffOutcome {
	if ctx == nil {
		ctx = context.Background()
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return SniffOutcome{Kind: SniffOutcomeRejected, Cacheable: true, Detail: "直播源地址格式不正确"}
	}
	if scheme := strings.ToLower(u.Scheme); scheme != "http" && scheme != "https" {
		return SniffOutcome{Kind: SniffOutcomeRejected, Cacheable: true, Detail: "仅支持 HTTP/HTTPS 地址嗅探"}
	}

	// A caller-supplied Range must win: only a Range this function adds may be
	// dropped for the one full-body retry below.
	addedRange := !hasExplicitSniffRange(headers)
	doFetch := func(includeRange bool) (*http.Response, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if reqErr != nil {
			return nil, reqErr
		}
		applySniffRequestHeaders(req, headers, fallbackUA)
		if !includeRange {
			req.Header.Del("Range")
		}
		return doSourceRequest(s.httpClient(), req, false)
	}

	resp, err := doFetch(true)
	if err != nil {
		return SniffOutcome{Kind: SniffOutcomeRejected, Cacheable: false, Detail: sniffRequestFailureDetail(err)}
	}
	defer func() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()
	for attempt := 0; ; attempt++ {
		out, retry := sniffResponseOutcome(resp)
		if !retry || !addedRange || attempt > 0 {
			return out
		}
		// Some servers reject the prefix Range (416) or truncate a ranged gzip
		// stream (206). Ask once for the complete representation instead. A
		// failed retry must not overwrite resp with nil: the deferred cleanup
		// and the loop above would dereference it.
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		resp = nil
		retryResp, retryErr := doFetch(false)
		if retryErr != nil {
			return SniffOutcome{Kind: SniffOutcomeRejected, Cacheable: false, Detail: sniffRequestFailureDetail(retryErr)}
		}
		resp = retryResp
	}
}

// hasExplicitSniffRange reports whether headers carry a Range field that
// ApplyHeaders will put on the wire. Only a caller-supplied Range is preserved;
// a Range added by applySniffRequestHeaders may be retried without.
func hasExplicitSniffRange(headers map[string]string) bool {
	for name, value := range headers {
		if strings.EqualFold(strings.TrimSpace(name), "Range") &&
			httpguts.ValidHeaderFieldName(name) && httpguts.ValidHeaderFieldValue(value) {
			return true
		}
	}
	return false
}

// sniffResponseOutcome classifies one response. retry reports that the outcome
// was caused by the sniffer's own prefix Range, so a full-body retry may help.
func sniffResponseOutcome(resp *http.Response) (out SniffOutcome, retry bool) {
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	status := resp.StatusCode
	if status == http.StatusRequestedRangeNotSatisfiable {
		return SniffOutcome{
			Kind:        SniffOutcomeRejected,
			Cacheable:   sniffStatusCacheable(status),
			ContentType: contentType,
			StatusCode:  status,
			Detail:      fmt.Sprintf("服务器返回异常状态码 HTTP %d", status),
		}, true
	}
	if status < 200 || status >= 300 {
		return SniffOutcome{
			Kind:        SniffOutcomeRejected,
			Cacheable:   sniffStatusCacheable(status),
			ContentType: contentType,
			StatusCode:  status,
			Detail:      fmt.Sprintf("服务器返回异常状态码 HTTP %d", status),
		}, false
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		return SniffOutcome{
			Kind:        SniffOutcomeRejected,
			Cacheable:   false,
			ContentType: contentType,
			StatusCode:  status,
			Detail:      "响应内容解压失败",
		}, status == http.StatusPartialContent
	}

	prefix, readErr := io.ReadAll(io.LimitReader(resp.Body, maxSniffPrefixBytes))
	out = ClassifyPrefix(contentType, prefix)
	out.StatusCode = status
	if out.ContentType == "" {
		out.ContentType = contentType
	}
	if readErr != nil {
		// A ranged gzip stream that decodes a recognisable prefix before failing
		// is still a truncated representation: without the retry the partial
		// payload would be accepted and cached as a definitive classification.
		truncatedRanged := status == http.StatusPartialContent && resp.Uncompressed
		if len(prefix) == 0 || out.Kind == SniffOutcomeRejected || truncatedRanged {
			return SniffOutcome{
				Kind:        SniffOutcomeRejected,
				Cacheable:   false,
				ContentType: contentType,
				StatusCode:  status,
				Detail:      "读取响应内容失败",
			}, truncatedRanged
		}
	}
	return out, false
}

// sniffRequestFailureDetail summarizes a failed sniffer request without echoing any
// part of the request, redirect, or proxy URL. Detail is UI-facing and subscriptions
// are routinely signed in the query string (token=, sig=), the path, or userinfo, so
// the raw *url.Error text must never reach it.
func sniffRequestFailureDetail(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "网络请求超时"
	case errors.Is(err, context.Canceled):
		return "网络请求已取消"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "无法解析直播源服务器地址"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "网络请求超时"
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return "直播源服务器 TLS 证书校验失败"
	}
	return "网络请求失败"
}

// sniffStatusCacheable reports whether a non-2xx status is deterministic enough
// to cache. 4xx responses are stable for a given URL (404/410/401/403); 5xx,
// 408, 425, and 429 are transient.
func sniffStatusCacheable(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	}
	return status >= 400 && status < 500
}

var (
	// hlsSingleStreamMarkers identify an HLS media or master playlist. An IPTV
	// M3U channel list never uses these tags, so their presence means the URL is
	// a single stream rather than a subscription.
	hlsSingleStreamMarkers = [...]string{
		"#EXT-X-TARGETDURATION",
		"#EXT-X-STREAM-INF",
		"#EXT-X-MEDIA-SEQUENCE",
		"#EXT-X-PLAYLIST-TYPE",
		"#EXT-X-ENDLIST",
		"#EXT-X-MAP",
		"#EXT-X-KEY",
		"#EXT-X-VERSION",
		"#EXT-X-BYTERANGE",
		"#EXT-X-DISCONTINUITY",
		"#EXT-X-DISCONTINUITY-SEQUENCE",
		"#EXT-X-I-FRAME-STREAM-INF",
	}

	// htmlLeadMarkers are tags that reveal an HTML document even when the
	// Content-Type header is missing or wrong.
	htmlLeadMarkers = [...]string{
		"<!DOCTYPE", "<HTML", "<HEAD", "<BODY", "<META", "<TITLE", "<DIV", "<SCRIPT", "<CENTER", "<SPAN", "<TABLE",
	}

	// hlsContentTypes are the registered MIME types for HLS playlists.
	hlsContentTypes = map[string]struct{}{
		"application/vnd.apple.mpegurl": {},
		"application/x-mpegurl":         {},
		"application/mpegurl":           {},
		"audio/mpegurl":                 {},
		"audio/x-mpegurl":               {},
	}

	// sniffStreamSchemes are the schemes a TXT channel line may point at.
	sniffStreamSchemes = [...]string{
		"http://", "https://", "rtsp://", "rtsps://", "rtmp://", "rtmps://",
		"rtp://", "udp://", "mms://", "mmsh://", "mmst://", "srt://",
	}
)

// ClassifyPrefix inspects a response Content-Type and body prefix (at most
// maxSniffPrefixBytes) and returns the corresponding outcome. It performs no
// network or file I/O and is therefore safe to reuse for offline inspection.
//
// StatusCode is left at zero; Sniff fills in the final HTTP status.
func ClassifyPrefix(contentType string, prefix []byte) SniffOutcome {
	rawCT := strings.TrimSpace(contentType)
	ct := normalizeSniffContentType(rawCT)
	out := SniffOutcome{ContentType: rawCT}

	if len(bytes.TrimSpace(prefix)) == 0 {
		out.Kind = SniffOutcomeRejected
		out.Cacheable = true
		out.Detail = "响应内容为空"
		return out
	}

	// Definitive binary media magic wins over a wrong or missing Content-Type.
	if ok, detail := sniffBinaryMedia(prefix); ok {
		out.Kind = SniffOutcomeSingleStream
		out.Cacheable = true
		out.Detail = detail
		return out
	}

	text := sniffText(prefix)
	trimmed := strings.TrimSpace(text)
	upper := strings.ToUpper(trimmed)

	if strings.HasPrefix(upper, "#EXTM3U") {
		out.Cacheable = true
		if hasHLSDirective(upper) {
			out.Kind = SniffOutcomeSingleStream
			out.Detail = "HLS 播放列表"
			return out
		}
		out.Kind = SniffOutcomePlaylist
		out.Detail = "M3U 频道列表"
		return out
	}

	if isHTMLContentType(ct) || looksLikeHTML(upper) {
		out.Kind = SniffOutcomeRejected
		out.Cacheable = true
		out.Detail = "返回内容为 HTML 网页而非直播源列表"
		return out
	}

	if isJSONContentType(ct) || strings.HasPrefix(trimmed, "{") {
		out.Kind = SniffOutcomeRejected
		out.Cacheable = true
		out.Detail = "返回内容为 JSON 数据而非直播源列表"
		return out
	}

	if isTXTPlaylist(trimmed) {
		out.Kind = SniffOutcomePlaylist
		out.Cacheable = true
		out.Detail = "TXT 频道列表"
		return out
	}

	if strings.HasPrefix(trimmed, "[") {
		out.Kind = SniffOutcomeRejected
		out.Cacheable = true
		out.Detail = "返回内容为 JSON 数据而非直播源列表"
		return out
	}

	// A body that is exactly one stream URL is a single stream, not a list.
	if !strings.ContainsAny(trimmed, " \t\r\n") && m3u.IsSupportedStreamURL(trimmed) {
		out.Kind = SniffOutcomeSingleStream
		out.Cacheable = true
		out.Detail = "单个流地址"
		return out
	}

	if isMediaContentType(ct, prefix) {
		out.Kind = SniffOutcomeSingleStream
		out.Cacheable = true
		out.Detail = "媒体流"
		return out
	}

	out.Kind = SniffOutcomeRejected
	out.Cacheable = true
	out.Detail = "无法识别的响应内容"
	return out
}

// normalizeSniffContentType lowercases a media type and drops parameters.
func normalizeSniffContentType(ct string) string {
	ct = strings.TrimSpace(ct)
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func isHTMLContentType(ct string) bool {
	return ct == "text/html" || ct == "application/xhtml+xml"
}

func isJSONContentType(ct string) bool {
	return ct == "application/json" || ct == "text/json" || strings.HasSuffix(ct, "+json")
}

// isMediaContentType reports whether a non-text classification is justified by
// the MIME type alone. application/octet-stream is only trusted for payloads
// that actually look binary.
func isMediaContentType(ct string, prefix []byte) bool {
	if strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/") {
		return true
	}
	if _, ok := hlsContentTypes[ct]; ok {
		return true
	}
	switch ct {
	case "application/mp2t", "application/mpeg", "application/ogg":
		return true
	case "application/octet-stream", "binary/octet-stream":
		return looksBinary(prefix)
	}
	return false
}

// looksLikeHTML reports whether the upper-cased text starts like an HTML tag.
func looksLikeHTML(upper string) bool {
	if !strings.HasPrefix(upper, "<") {
		return false
	}
	head := upper
	if len(head) > 512 {
		head = head[:512]
	}
	for _, marker := range htmlLeadMarkers {
		if strings.HasPrefix(head, marker) {
			return true
		}
	}
	return false
}

func hasHLSDirective(text string) bool {
	for text != "" {
		line := text
		if end := strings.IndexAny(line, "\r\n"); end >= 0 {
			line, text = line[:end], line[end+1:]
		} else {
			text = ""
		}
		if IsHLSDirective(line) {
			return true
		}
	}
	return false
}

// IsHLSDirective reports whether a playlist line contains a recognized HLS tag.
func IsHLSDirective(line string) bool {
	line = strings.TrimSpace(line)
	name, _, _ := strings.Cut(line, ":")
	if len(name) < len("#EXT-X-") || !strings.EqualFold(name[:len("#EXT-X-")], "#EXT-X-") {
		return false
	}
	for _, marker := range hlsSingleStreamMarkers {
		if strings.EqualFold(name, marker) {
			return true
		}
	}
	return false
}

// isHLSSingleStreamPlaylist reports whether raw looks like an HLS media or
// master playlist (a single playable stream, never an IPTV channel subscription).
func isHLSSingleStreamPlaylist(raw []byte) bool {
	// Importers have the whole playlist. The network sniffer bounds its own read.
	text := strings.TrimSpace(m3u.DecodeToUTF8(raw))
	const header = "#EXTM3U"
	return len(text) >= len(header) && strings.EqualFold(text[:len(header)], header) && hasHLSDirective(text)
}

// sniffText decodes a body prefix into UTF-8. BOM-prefixed UTF-8/UTF-16 lists,
// BOM-less UTF-16 (recognized by alternating NUL bytes), and legacy CJK
// encodings (GBK/GB18030/Big5) are supported through the playlist parser's
// decoder; a prefix that cuts a multi-byte rune at the 64 KiB boundary is still
// treated as UTF-8.
func sniffText(prefix []byte) string {
	if len(prefix) == 0 {
		return ""
	}
	if hasTextBOM(prefix) {
		return strings.TrimPrefix(m3u.DecodeToUTF8(prefix), "\xEF\xBB\xBF")
	}
	if utf8.Valid(prefix) {
		// UTF-16LE/BE text without a BOM is "valid" UTF-8 because NUL bytes are
		// legal UTF-8; defer to the decoder's alternating-NUL heuristic.
		if bytes.IndexByte(prefix, 0) < 0 {
			return string(prefix)
		}
		if decoded := strings.TrimPrefix(m3u.DecodeToUTF8(prefix), "\xEF\xBB\xBF"); utf8.ValidString(decoded) && !strings.ContainsRune(decoded, 0) {
			return decoded
		}
		return string(prefix)
	}
	for trim := 1; trim <= 3 && trim < len(prefix); trim++ {
		if utf8.Valid(prefix[:len(prefix)-trim]) {
			return string(prefix[:len(prefix)-trim])
		}
	}
	return m3u.DecodeToUTF8(prefix)
}

func hasTextBOM(prefix []byte) bool {
	return bytes.HasPrefix(prefix, []byte{0xEF, 0xBB, 0xBF}) ||
		bytes.HasPrefix(prefix, []byte{0xFF, 0xFE}) ||
		bytes.HasPrefix(prefix, []byte{0xFE, 0xFF})
}

// isTXTPlaylist reports whether any line looks like an APTV-style TXT channel
// entry: a channel name followed by a comma and a supported stream URL.
// The scan is linear in the prefix size, which is bounded by maxSniffPrefixBytes.
func isTXTPlaylist(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if hasNamedChannelLine(line) {
			return true
		}
	}
	return false
}

func hasNamedChannelLine(line string) bool {
	for i := 0; i < len(line); i++ {
		if line[i] != ',' {
			continue
		}
		left := strings.TrimSpace(line[:i])
		if left == "" {
			continue
		}
		if hasSniffStreamScheme(strings.TrimLeft(line[i+1:], " \t")) {
			return true
		}
	}
	return false
}

func hasSniffStreamScheme(s string) bool {
	for _, scheme := range sniffStreamSchemes {
		if len(s) >= len(scheme) && strings.EqualFold(s[:len(scheme)], scheme) {
			return true
		}
	}
	return false
}

// looksBinary reports whether a prefix contains binary data that a text
// playlist could not contain (a NUL byte, or bytes that are not UTF-8 even
// after tolerating a multi-byte rune cut at the prefix boundary).
func looksBinary(prefix []byte) bool {
	if bytes.IndexByte(prefix, 0) >= 0 {
		return true
	}
	if len(prefix) < 4 || utf8.Valid(prefix) {
		return false
	}
	for trim := 1; trim <= 3 && trim < len(prefix); trim++ {
		if utf8.Valid(prefix[:len(prefix)-trim]) {
			return false
		}
	}
	return true
}

// sniffBinaryMedia recognizes common live media containers by magic bytes.
// UTF-16 BOMs are excluded so UTF-16 playlists are decoded as text instead.
func sniffBinaryMedia(prefix []byte) (bool, string) {
	if hasTextBOM(prefix) {
		return false, ""
	}
	if isMPEGTSPrefix(prefix) {
		return true, "MPEG-TS 媒体流"
	}
	switch {
	case bytes.HasPrefix(prefix, []byte("FLV\x01")):
		return true, "FLV 媒体流"
	case len(prefix) >= 12 && string(prefix[4:8]) == "ftyp":
		return true, "MP4 媒体流"
	case bytes.HasPrefix(prefix, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return true, "Matroska 媒体流"
	case bytes.HasPrefix(prefix, []byte("OggS")):
		return true, "Ogg 媒体流"
	case bytes.HasPrefix(prefix, []byte("RIFF")) && len(prefix) >= 12 &&
		(string(prefix[8:12]) == "WAVE" || string(prefix[8:12]) == "AVI "):
		return true, "RIFF 媒体流"
	case bytes.HasPrefix(prefix, []byte("ID3")):
		return true, "MP3 媒体流"
	case bytes.HasPrefix(prefix, []byte{0x00, 0x00, 0x01, 0xBA}), bytes.HasPrefix(prefix, []byte{0x00, 0x00, 0x01, 0xB3}):
		return true, "MPEG-PS 媒体流"
	case len(prefix) >= 2 && prefix[0] == 0xFF && prefix[1]&0xE0 == 0xE0:
		return true, "MPEG 音频流"
	}
	return false, ""
}

// isMPEGTSPrefix detects MPEG-TS by its 0x47 sync byte at 188-byte intervals.
func isMPEGTSPrefix(prefix []byte) bool {
	if len(prefix) < 189 || prefix[0] != 0x47 || prefix[188] != 0x47 {
		return false
	}
	if len(prefix) >= 377 && prefix[376] != 0x47 {
		return false
	}
	return true
}
