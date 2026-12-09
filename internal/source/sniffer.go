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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"
	"golang.org/x/text/encoding/simplifiedchinese"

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
	key        string
	outcome    SniffOutcome
	expires    time.Time
	prev, next *sniffCacheEntry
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
	entries map[string]*sniffCacheEntry
	head    *sniffCacheEntry // newest / latest expiry
	tail    *sniffCacheEntry // oldest / earliest expiry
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
		entries: make(map[string]*sniffCacheEntry),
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
	s.entries = make(map[string]*sniffCacheEntry)
	s.head = nil
	s.tail = nil
}

func (s *PlaylistSniffer) pushFrontLocked(e *sniffCacheEntry) {
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
}

func (s *PlaylistSniffer) unlinkLocked(e *sniffCacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (s *PlaylistSniffer) removeEntryLocked(e *sniffCacheEntry) {
	s.unlinkLocked(e)
	delete(s.entries, e.key)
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
		s.removeEntryLocked(entry)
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
		s.entries = make(map[string]*sniffCacheEntry)
	}
	if existing, exists := s.entries[key]; exists {
		existing.outcome = out
		existing.expires = now.Add(sniffCacheTTL)
		if s.head != existing {
			s.unlinkLocked(existing)
			s.pushFrontLocked(existing)
		}
		return
	}
	if len(s.entries) >= sniffCacheMaxEntries {
		s.evictLocked(now)
	}
	e := &sniffCacheEntry{key: key, outcome: out, expires: now.Add(sniffCacheTTL)}
	s.entries[key] = e
	s.pushFrontLocked(e)
}

// evictLocked drops expired oldest entries in O(1) amortized time and, when the
// cache is still at capacity, evicts the least-recently-stored entry in O(1).
func (s *PlaylistSniffer) evictLocked(now time.Time) {
	for s.tail != nil && !now.Before(s.tail.expires) {
		s.removeEntryLocked(s.tail)
	}
	for len(s.entries) >= sniffCacheMaxEntries && s.tail != nil {
		s.removeEntryLocked(s.tail)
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
	b.WriteString(sniffHeaderScopeDigestForURL(rawURL, headers, fallbackUA))
	return b.String(), true
}

func sniffURLSkipsSyntheticRange(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return strings.EqualFold(path.Ext(u.Path), ".m3u8")
}

// applySniffRequestHeadersWithRange builds the exact headers the sniffer's
// outgoing request carries: the bounded prefix Range (unless skipped for .m3u8
// URLs), then ApplyHeaders' defaults and the configured headers. fetchOutcome
// and the cache-key digest both go through this one function so the key always
// reflects what is actually put on the wire.
// ApplyHeaders resolves case-insensitive duplicate keys in sorted raw-key order,
// so repeated calls on the same map deterministically agree on one winner.
func applySniffRequestHeadersWithRange(req *http.Request, headers map[string]string, fallbackUA string, includeSyntheticRange bool) {
	// Ask for just the prefix when the server honors Range; configured headers
	// applied below intentionally win over this default.
	if includeSyntheticRange {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", maxSniffPrefixBytes-1))
	}
	ApplyHeaders(req, headers, fallbackUA)
	if !includeSyntheticRange && !hasExplicitSniffRange(headers) {
		req.Header.Del("Range")
		if req.Header.Get("Accept-Encoding") == "" {
			req.Header.Set("Accept-Encoding", "gzip")
		}
	}
}

// sniffHeaderScopeDigestForURL hashes the headers the sniffer will actually
// send, resolved through applySniffRequestHeadersWithRange instead of
// re-deriving them. In particular an absent User-Agent falls back to
// fallbackUA, while an explicit empty User-Agent suppresses the header on the
// wire (net/http omits a present but empty User-Agent); the two must not share
// a cache entry. Hashing keeps custom provider tokens out of the in-memory
// cache key while still scoping each outcome to them.
func sniffHeaderScopeDigestForURL(rawURL string, headers map[string]string, fallbackUA string) string {
	req := &http.Request{Header: make(http.Header)}
	applySniffRequestHeadersWithRange(req, headers, fallbackUA, !sniffURLSkipsSyntheticRange(rawURL))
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
	// dropped for the one full-body retry below. For .m3u8 URLs without an
	// explicit Range, use a bounded unranged GET from the start so HLS origins
	// that reject Range with HTTP 400/403 are still classified cleanly.
	explicitRange := hasExplicitSniffRange(headers)
	useSyntheticRange := !explicitRange && !sniffURLSkipsSyntheticRange(rawURL)
	addedRange := useSyntheticRange
	doFetch := func(includeRange bool) (*http.Response, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if reqErr != nil {
			return nil, reqErr
		}
		applySniffRequestHeadersWithRange(req, headers, fallbackUA, includeRange && !explicitRange)
		return doSourceRequest(s.httpClient(), req, false)
	}

	resp, err := doFetch(useSyntheticRange)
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
		// Some servers reject the synthetic prefix Range (400/403/416) or return a
		// slice that cannot be classified. Ask once for the complete representation
		// without the app-added Range header. A failed retry must not overwrite
		// resp with nil: the deferred cleanup and the loop above would dereference it.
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

var errSniffRangeMismatch = errors.New("response body length contradicts Content-Range")

type sniffSpanChecker struct {
	io.ReadCloser
	expected int64
	read     int64
	eofSeen  bool
	mismatch bool
}

func (c *sniffSpanChecker) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.read += int64(n)
	if c.read > c.expected {
		c.mismatch = true
		return n, errSniffRangeMismatch
	}
	if err == io.EOF {
		c.eofSeen = true
		if c.read != c.expected {
			c.mismatch = true
			return n, errSniffRangeMismatch
		}
	} else if err != nil && c.read < c.expected {
		// A premature framing error (io.ErrUnexpectedEOF when Content-Length
		// promised more bytes than the server sent, or any other mid-body read
		// error) leaves the declared range incomplete. Treat it like a short
		// body so the outcome is never cached as a valid stream.
		c.mismatch = true
		return n, errSniffRangeMismatch
	}
	return n, err
}

// readSniffPrefix reads up to limit bytes from r without issuing an extra read
// once limit bytes have been buffered. hitEOF reports whether r returned io.EOF.
func readSniffPrefix(r io.Reader, limit int) (buf []byte, hitEOF bool, err error) {
	buf = make([]byte, 0, min(limit, 8<<10))
	for len(buf) < limit {
		if len(buf) == cap(buf) {
			nextCap := min(limit, max(cap(buf)*2, 8<<10))
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
		}
		n, rerr := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if rerr == io.EOF {
			return buf, true, nil
		}
		if rerr != nil {
			return buf, false, rerr
		}
	}
	return buf, false, nil
}

// sniffResponseOutcome classifies one response. retry reports whether a
// full-body retry may help if the sniffer supplied the Range.
func sniffResponseOutcome(resp *http.Response) (out SniffOutcome, retry bool) {
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	status := resp.StatusCode
	if status == http.StatusRequestedRangeNotSatisfiable ||
		status == http.StatusBadRequest ||
		status == http.StatusForbidden {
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
	partial := status == http.StatusPartialContent
	var spanChecker *sniffSpanChecker
	var completeRangeSize int64
	if partial {
		start, _, spanLen, total, hasTotal, ok := parseContentRange(resp.Header.Values("Content-Range"))
		if !ok || start != 0 {
			return SniffOutcome{
				Kind:        SniffOutcomeRejected,
				ContentType: contentType,
				StatusCode:  status,
				Detail:      "响应范围未从起始位置开始，无法识别直播源",
			}, true
		}
		if resp.Uncompressed || (resp.ContentLength >= 0 && resp.ContentLength != spanLen) {
			return SniffOutcome{
				Kind:        SniffOutcomeRejected,
				Cacheable:   false,
				ContentType: contentType,
				StatusCode:  status,
				Detail:      "响应范围长度与响应体长度不一致，无法识别直播源",
			}, true
		}
		if hasTotal && total == uint64(spanLen) {
			completeRangeSize = spanLen
		}
		spanChecker = &sniffSpanChecker{ReadCloser: resp.Body, expected: spanLen}
		resp.Body = spanChecker
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		return SniffOutcome{
			Kind:        SniffOutcomeRejected,
			Cacheable:   false,
			ContentType: contentType,
			StatusCode:  status,
			Detail:      "响应内容解压失败",
		}, partial
	}

	prefix, hitEOF, readErr := readSniffPrefix(resp.Body, maxSniffPrefixBytes)
	rangeMismatch := SniffOutcome{
		Kind:        SniffOutcomeRejected,
		ContentType: contentType,
		StatusCode:  status,
		Detail:      "响应范围长度与响应体长度不一致，无法识别直播源",
	}
	if spanChecker != nil && spanChecker.mismatch {
		return rangeMismatch, true
	}
	capped := readErr == nil && !hitEOF && len(prefix) == maxSniffPrefixBytes
	if capped && !partial && resp.ContentLength == int64(len(prefix)) {
		hitEOF = true
	}
	// Validate the wire boundary even when a decisive prefix would otherwise let
	// us stop reading at the cap.
	spanUnverified := false
	if spanChecker != nil && !spanChecker.eofSeen && readErr == nil {
		switch {
		case capped && spanChecker.read == spanChecker.expected:
			var extra [1]byte
			if _, err := spanChecker.Read(extra[:]); err != io.EOF || spanChecker.mismatch {
				return rangeMismatch, true
			}
			if !resp.Uncompressed {
				hitEOF = true
			}
		case capped && spanChecker.read < spanChecker.expected:
			// The declared span extends past the capped prefix. Probe one byte so
			// an origin that closes before the declared span cannot have the
			// truncated body cached as a complete stream.
			var extra [1]byte
			n, err := spanChecker.Read(extra[:])
			switch {
			case spanChecker.mismatch || (err != nil && err != io.EOF):
				return rangeMismatch, true
			case n > 0 && spanChecker.read == spanChecker.expected:
				// The probe completed the declared span; the body must end there.
				if !spanChecker.eofSeen {
					var tail [1]byte
					if _, err := spanChecker.Read(tail[:]); err != io.EOF || spanChecker.mismatch {
						return rangeMismatch, true
					}
				}
				if !resp.Uncompressed {
					hitEOF = true
				}
			case n == 0 && err != nil:
				return rangeMismatch, true
			default:
				// The declared span is longer than the read budget can verify.
				// Keep the classification but never cache an unverified range.
				spanUnverified = true
			}
		case hitEOF && resp.Uncompressed:
			var extra [1]byte
			if _, err := spanChecker.Read(extra[:]); err != io.EOF || spanChecker.mismatch {
				return rangeMismatch, true
			}
		}
	}

	var finalURL *url.URL
	if resp.Request != nil {
		finalURL = resp.Request.URL
	}
	binary, binaryDetail := sniffBinaryMedia(prefix)
	// A raw media MIME type classifies the payload by the header, not by its
	// line structure: newline-free PCM (audio/L16) and other continuous media
	// must not be pruned by complete-line filtering.
	rawMedia := isRawMediaContentType(normalizeSniffContentType(contentType), prefix)
	var text, jsonText, completeLines string
	textReliable := false
	if partial && readErr == nil && hitEOF && !capped && completeRangeSize > 0 &&
		spanChecker != nil && !spanChecker.mismatch && spanChecker.read == spanChecker.expected &&
		(resp.Uncompressed || completeRangeSize == int64(len(prefix))) {
		// Whole-body 206 proven before decoding: validate text as a complete
		// body rather than tolerating partial trailing bytes or surrogates.
		partial = false
	}
	rejection := false
	maybeEXTM3U := false
	maybeTXT := false
	possibleJSON := false
	incompletePrefix := false
	if !binary {
		incompletePrefix = partial || capped || readErr != nil
		text, textReliable = sniffTextReliable(prefix, incompletePrefix)
		// Body signatures may only override a raw-media MIME type when the
		// decoded bytes are trustworthy: a lossy decode (dropped 0xFF bytes after
		// a UTF-8 BOM, unpaired UTF-16 surrogates, ...) can manufacture an
		// M3U/HTML/JSON/TXT signature out of raw PCM.
		bodyTrust := textReliable || !rawMedia
		jsonText = text
		if end := strings.LastIndexAny(text, "\r\n"); end >= 0 {
			completeLines = text[:end+1]
		}
		if incompletePrefix && hasTrailingIncompleteUTF8(prefix) {
			// Preserve evidence of a split trailing UTF-8 multibyte sequence so a
			// closed JSON array followed by e.g. the leading 0xC2 byte of U+00A0
			// is never mistaken for a clean JSON-whitespace tail.
			jsonText = text + "\uFFFD"
		}
		headerText := text
		if incompletePrefix {
			headerText = normalizedIncompleteHeaderText(prefix, text)
		}
		maybeEXTM3U = (bodyTrust && hasEXTM3UHeader(headerText)) ||
			(incompletePrefix && (hasPartialEXTM3UPrefix(prefix, headerText, bodyTrust) || (!rawMedia && isWhitespaceOnlyIncompleteText(prefix))))
		// A definitive HTML/JSON lead rejects the URL even when the body is cut
		// at the cap, so the specific cacheable rejection survives instead of
		// the generic inconclusive outcome. A body that starts with #EXTM3U (or
		// is cut inside #EXTM3U / its BOM on an incomplete response) is a playlist
		// candidate, never an HTML/JSON rejection.
		rejection = bodyTrust && !maybeEXTM3U && decisiveSniffRejection(contentType, jsonText, partial)
		if incompletePrefix && !maybeEXTM3U && !rejection {
			_, possibleJSON = looksLikeJSONArrayState(trimJSONLeadingSpace(jsonText), true, partial)
			// TXT evidence is only trustworthy when the decoded text is reliable:
			// malformed raw-media bytes (PCM after a UTF-8 BOM) decode into a
			// spurious "name,url" line and must stay a raw-media single stream.
			txtEvidence := bodyTrust
			maybeTXT = (txtEvidence && (isTXTPlaylist(text) || possibleJSON)) ||
				(textReliable && (hasPartialTXTChannelLine(text) || hasPartialTXTChannelLine(headerText))) ||
				// A range boundary can split a GBK/GB18030 character, hiding the
				// real separator or later channel lines behind the broken tail.
				hasIncompleteGB18030TXTEvidence(prefix)
		}
	}
	decisivePrefix := decisiveSniffPrefix(completeLines, finalURL, textReliable || !rawMedia)
	ambiguousPlaylist := !binary && (maybeEXTM3U || maybeTXT) && !decisivePrefix
	decisive := binary || (rawMedia && !ambiguousPlaylist) || rejection || decisivePrefix
	// Only inconclusive prefixes need an EOF probe on open streams.
	truncated := capped && !hitEOF
	wholeRangeAtCap := partial && readErr == nil && completeRangeSize > 0 &&
		spanChecker != nil && !spanChecker.mismatch && spanChecker.read == spanChecker.expected
	// A raw-media MIME type at the cap boundary is where a complete body can end
	// with a truncated UTF-8 sequence that the partial decode tolerates as a
	// split rune. If the strict (complete-body) decode rejects the prefix, probe
	// one byte: EOF proves the body ended and the strict revalidation below drops
	// the raw-media fallback, while a live stream keeps its decisive prefix.
	strictDisagrees := false
	if truncated && rawMedia && textReliable {
		if _, strictOK := sniffTextReliable(prefix, false); !strictOK {
			strictDisagrees = true
		}
	}
	if truncated && (!decisive || wholeRangeAtCap || strictDisagrees) {
		var extra [1]byte
		n, probeErr := resp.Body.Read(extra[:])
		if spanChecker != nil && spanChecker.mismatch {
			return rangeMismatch, true
		}
		if probeErr != nil && probeErr != io.EOF {
			readErr = probeErr
		} else if n == 0 && probeErr == io.EOF {
			hitEOF, truncated = true, false
		}
	}
	if partial && readErr == nil && hitEOF && !truncated && completeRangeSize > 0 &&
		spanChecker != nil && !spanChecker.mismatch && spanChecker.read == spanChecker.expected &&
		(resp.Uncompressed || completeRangeSize == int64(len(prefix))) {
		// The range covers the whole declared representation: this is a complete
		// body, not one window of a larger one. A gzip 206 has fewer decoded
		// bytes than its wire span, so completeness is proven by the validated
		// wire byte count instead of the decoded prefix length.
		partial = false
	}
	// Complete-line filtering applies to every incomplete playlist candidate so
	// a truncated line can never become a cached playlist, while raw media keeps
	// its raw prefix bytes for the MIME fallback and HTML/JSON rejections keep
	// their raw unpruned text detail even without a newline.
	incomplete := truncated || partial || readErr != nil
	if !binary && incompletePrefix && !incomplete {
		// An exact-cap EOF probe just proved this 206 covers the whole body;
		// revalidate text strictness without partial-tail leniency.
		text, textReliable = sniffTextReliable(prefix, false)
	}
	playlistText := text
	classifyRawText := text
	if incomplete {
		classifyRawText = jsonText
	}
	classifyPrefix := prefix
	if !binary && incomplete {
		playlistText = completeLines
		if !rawMedia && !rejection {
			classifyPrefix = []byte(completeLines)
		}
	}
	out = classifySniffText(contentType, classifyPrefix, classifyRawText, playlistText, binaryDetail, incomplete, textReliable)
	out.StatusCode = status
	if spanUnverified {
		out.Cacheable = false
	}
	// A failed read remains inconclusive even if it produced a recognizable
	// prefix. A ranged 206 must also end on a clean body boundary: a body that
	// closes before its terminal chunk (io.ErrUnexpectedEOF) can be missing
	// bytes the declared span promised, so it is never cached. Both a partial
	// response and the local read cap can cut off the bytes that distinguish
	// HLS from an IPTV list.
	failedRead := readErr != nil && (out.Kind == SniffOutcomeRejected || partial)
	if failedRead ||
		(partial || truncated || readErr != nil) && !decisive {
		detail := "未能读取足够的响应内容以识别直播源"
		if readErr != nil {
			detail = "读取响应内容失败"
		}
		return SniffOutcome{
			Kind:        SniffOutcomeRejected,
			Cacheable:   false,
			ContentType: contentType,
			StatusCode:  status,
			Detail:      detail,
		}, partial
	}
	return out, false
}

func hasEXTM3UHeader(text string) bool {
	trimmed := strings.TrimLeftFunc(strings.TrimPrefix(text, "\uFEFF"), unicode.IsSpace)
	const header = "#EXTM3U"
	return len(trimmed) >= len(header) && strings.EqualFold(trimmed[:len(header)], header)
}

func hasUTF16BOM(prefix []byte) bool {
	return bytes.HasPrefix(prefix, []byte{0xFF, 0xFE}) ||
		bytes.HasPrefix(prefix, []byte{0xFE, 0xFF})
}

func isIncompleteBOMPrefix(prefix []byte) bool {
	return bytes.Equal(prefix, []byte{0xEF}) ||
		bytes.Equal(prefix, []byte{0xEF, 0xBB}) ||
		bytes.Equal(prefix, []byte{0xFF}) ||
		bytes.Equal(prefix, []byte{0xFE})
}

func normalizedIncompleteHeaderText(prefix []byte, text string) string {
	if len(prefix)%2 == 1 && (hasUTF16BOM(prefix) || bytes.IndexByte(prefix, 0) >= 0) {
		return sniffText(prefix[:len(prefix)-1])
	}
	return text
}

func isUTF16SpaceUnit(u uint16) bool {
	return u == 0xFEFF || unicode.IsSpace(rune(u))
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// isUTF16SpaceByte reports whether b can be the leading byte (low byte for LE,
// high byte for BE) of a BMP Unicode whitespace code unit or BOM (U+FEFF).
func isUTF16SpaceByte(b byte, le bool) bool {
	if !le {
		switch b {
		case 0x00, 0x16, 0x20, 0x30, 0xFE:
			return true
		}
		return false
	}
	switch b {
	case 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x20, 0x85, 0xA0,
		0x80,
		0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x28, 0x29, 0x2F, 0x5F,
		0xFF:
		return true
	}
	return false
}

// isPartialUTF8SpacePrefix reports whether tail (1..2 bytes) is a proper prefix
// of a multi-byte UTF-8 Unicode whitespace rune or UTF-8 BOM.
func isPartialUTF8SpacePrefix(tail []byte) bool {
	switch len(tail) {
	case 1:
		switch tail[0] {
		case 0xC2, 0xE1, 0xE2, 0xE3, 0xEF:
			return true
		}
	case 2:
		b0, b1 := tail[0], tail[1]
		return (b0 == 0xE1 && b1 == 0x9A) ||
			(b0 == 0xE2 && (b1 == 0x80 || b1 == 0x81)) ||
			(b0 == 0xE3 && b1 == 0x80) ||
			(b0 == 0xEF && b1 == 0xBB)
	}
	return false
}

// isWhitespaceOnlyIncompleteText reports whether an incomplete non-raw-media
// prefix consists solely of Unicode whitespace (including a split trailing
// UTF-8 or BOM-less UTF-16LE/BE whitespace character) before any content.
func isWhitespaceOnlyIncompleteText(prefix []byte) bool {
	if len(prefix) == 0 {
		return false
	}
	// Check UTF-8 (with optional UTF-8 BOM) first.
	if !hasUTF16BOM(prefix) && bytes.IndexByte(prefix, 0) < 0 {
		raw := bytes.TrimPrefix(prefix, []byte{0xEF, 0xBB, 0xBF})
		if len(raw) > 0 {
			trim := trailingIncompleteUTF8Len(raw)
			head := raw[:len(raw)-trim]
			if utf8.Valid(head) && (trim == 0 || isPartialUTF8SpacePrefix(raw[len(raw)-trim:])) {
				allSpace := true
				for _, r := range string(head) {
					if r != '\uFEFF' && !unicode.IsSpace(r) {
						allSpace = false
						break
					}
				}
				if allSpace {
					return true
				}
			}
		}
	}
	// Check BOM-less UTF-16LE / UTF-16BE (1 byte, even, or odd length).
	if hasTextBOM(prefix) {
		return false
	}
	if len(prefix) == 1 {
		return isUTF16SpaceByte(prefix[0], true) || isUTF16SpaceByte(prefix[0], false)
	}
	allUTF16Space := func(le bool) bool {
		pairs := len(prefix) / 2
		for i := 0; i < pairs; i++ {
			var u uint16
			if le {
				u = uint16(prefix[2*i]) | uint16(prefix[2*i+1])<<8
			} else {
				u = uint16(prefix[2*i])<<8 | uint16(prefix[2*i+1])
			}
			if !isUTF16SpaceUnit(u) {
				return false
			}
		}
		if len(prefix)%2 == 1 {
			return isUTF16SpaceByte(prefix[len(prefix)-1], le)
		}
		return true
	}
	return allUTF16Space(true) || allUTF16Space(false)
}

// hasPartialBOMLessUTF16EXTM3UPrefix matches a short BOM-less UTF-16LE or
// UTF-16BE prefix consisting of optional leading Unicode whitespace followed by
// an incomplete (or full) "#EXTM3U" header, including an odd dangling byte.
// Even-length whitespace-only payloads (e.g. repeated big-endian 0x0020 PCM
// samples with zero header units matched) return false so raw PCM stays valid.
func hasPartialBOMLessUTF16EXTM3UPrefix(prefix []byte) bool {
	if len(prefix) < 2 || hasTextBOM(prefix) {
		return false
	}
	const header = "#extm3u"
	matchEndian := func(le bool) bool {
		pairs := len(prefix) / 2
		matched := 0
		for i := 0; i < pairs; i++ {
			var u uint16
			if le {
				u = uint16(prefix[2*i]) | uint16(prefix[2*i+1])<<8
			} else {
				u = uint16(prefix[2*i])<<8 | uint16(prefix[2*i+1])
			}
			if matched == 0 && isUTF16SpaceUnit(u) {
				continue
			}
			if matched >= len(header) || u > 0x7F || asciiLowerByte(byte(u)) != header[matched] {
				return false
			}
			matched++
		}
		if len(prefix)%2 == 1 {
			last := prefix[len(prefix)-1]
			if le {
				if matched == 0 {
					return last == '#'
				}
				return matched < len(header) && asciiLowerByte(last) == header[matched]
			}
			// UTF-16BE: the dangling byte is the high byte of the next ASCII
			// header code unit, which must be 0x00.
			return last == 0x00
		}
		return matched > 0
	}
	return matchEndian(true) || matchEndian(false)
}

// hasPartialEXTM3UPrefix matches an incomplete #EXTM3U header. Raw BOM
// fragments and BOM-less UTF-16 headers are structural byte evidence and are
// always honored; the decoded-text prefix match is skipped when trustText is
// false because a lossy decode can manufacture the header out of raw media.
func hasPartialEXTM3UPrefix(prefix []byte, headerText string, trustText bool) bool {
	if isIncompleteBOMPrefix(prefix) || hasPartialBOMLessUTF16EXTM3UPrefix(prefix) {
		return true
	}
	trimmed := strings.TrimLeftFunc(strings.TrimPrefix(headerText, "\uFEFF"), unicode.IsSpace)
	const header = "#EXTM3U"
	if trimmed == "" {
		return hasTextBOM(prefix)
	}
	if !trustText {
		return false
	}
	if len(trimmed) >= len(header) {
		return false
	}
	return strings.EqualFold(trimmed, header[:len(trimmed)])
}

// A partial or failed read proves only what the bytes establish independently
// of MIME or EOF. In particular, #EXTM3U alone is shared by IPTV and HLS playlists.
// trustTXT must be false when the decoded text is unreliable for a raw-media
// MIME type: a damaged PCM prefix can decode into a TXT-shaped line.
func decisiveSniffPrefix(completeLines string, finalURL *url.URL, trustTXT bool) bool {
	text := strings.TrimLeftFunc(strings.TrimPrefix(completeLines, "\uFEFF"), unicode.IsSpace)
	const header = "#EXTM3U"
	if trustTXT && len(text) >= len(header) && strings.EqualFold(text[:len(header)], header) {
		return hasHLSDirective(text) || hasCompleteM3UChannelEntry(text, finalURL)
	}
	if strings.HasPrefix(text, "{") {
		return false
	}
	if _, possibleJSON := looksLikeJSONArrayState(trimJSONLeadingSpace(completeLines), true, true); possibleJSON {
		return false
	}
	return trustTXT && isTXTPlaylist(text)
}

// hasCompleteM3UChannelEntry checks only terminated lines, using the same
// CR, LF and CRLF boundaries as the importer. The importer accepts an #EXTINF
// entry as well as a bare stream route (relative routes resolve against the
// playlist URL), so both are validated through the same parser. This keeps
// detection and import in agreement on which complete lines form an entry.
func hasCompleteM3UChannelEntry(text string, finalURL *url.URL) bool {
	pending := false
	for text != "" {
		end := strings.IndexAny(text, "\r\n")
		if end < 0 {
			break
		}
		line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text[:end]), "\uFEFF"))
		text = text[end+1:]
		if line == "" {
			continue
		}
		if line[0] == '#' {
			const tag = "#EXTINF"
			if len(line) >= len(tag) && strings.EqualFold(line[:len(tag)], tag) &&
				(len(line) == len(tag) || strings.ContainsRune(": \t,", rune(line[len(tag)]))) {
				pending = true
			}
			continue
		}
		document := "#EXTM3U\n" + line + "\n"
		if pending {
			document = "#EXTM3U\n#EXTINF:-1,Channel\n" + line + "\n"
			pending = false
		}
		result, err := m3u.ParseBytesWithBase([]byte(document), finalURL)
		if err == nil && len(result.Channels) > 0 {
			return true
		}
	}
	return false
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
	binary, detail := sniffBinaryMedia(prefix)
	textReliable := true
	var text string
	if !binary {
		text, textReliable = sniffTextReliable(prefix, false)
	}
	return classifySniffText(contentType, prefix, text, text, detail, false, textReliable)
}

func classifySniffText(contentType string, prefix []byte, rawText, playlistText, binaryDetail string, incomplete, textReliable bool) SniffOutcome {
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
	if binaryDetail != "" {
		out.Kind = SniffOutcomeSingleStream
		out.Cacheable = true
		out.Detail = binaryDetail
		return out
	}

	trimmedRaw := strings.TrimSpace(rawText)
	upperRaw := strings.ToUpper(trimmedRaw)
	trimmedPlaylist := strings.TrimSpace(playlistText)
	upperPlaylist := strings.ToUpper(trimmedPlaylist)
	// Body signatures (M3U, HTML, JSON, TXT) are only trustworthy when the decoded
	// text is reliable. Malformed raw-media bytes (PCM after a UTF-8 BOM, an
	// invalid 0xFF byte the decoder drops) can decode into a spurious M3U/HTML/
	// JSON/TXT signature and must fall through to the raw-media MIME fallback.
	rawMedia := isRawMediaContentType(ct, prefix)
	trustTXT := textReliable || !rawMedia

	if trustTXT && strings.HasPrefix(upperPlaylist, "#EXTM3U") {
		out.Cacheable = true
		if hasHLSDirective(upperPlaylist) {
			out.Kind = SniffOutcomeSingleStream
			out.Detail = "HLS 播放列表"
			return out
		}
		out.Kind = SniffOutcomePlaylist
		out.Detail = "M3U 频道列表"
		return out
	}

	if trustTXT && (isHTMLContentType(ct) || looksLikeHTML(upperRaw)) {
		out.Kind = SniffOutcomeRejected
		out.Cacheable = true
		out.Detail = "返回内容为 HTML 网页而非直播源列表"
		return out
	}

	if trustTXT && (isJSONContentType(ct) || strings.HasPrefix(trimmedRaw, "{")) {
		out.Kind = SniffOutcomeRejected
		out.Cacheable = true
		out.Detail = "返回内容为 JSON 数据而非直播源列表"
		return out
	}

	if trustTXT && looksLikeJSONArray(trimJSONLeadingSpace(rawText), incomplete, false) {
		out.Kind = SniffOutcomeRejected
		out.Cacheable = true
		out.Detail = "返回内容为 JSON 数据而非直播源列表"
		return out
	}

	if trustTXT && isTXTPlaylist(trimmedPlaylist) {
		out.Kind = SniffOutcomePlaylist
		out.Cacheable = true
		out.Detail = "TXT 频道列表"
		return out
	}

	// Only a payload with no recognizable playlist or HTML/JSON signature is
	// judged by a raw media MIME type. Raw PCM and other continuous media that
	// carry no line structure must still be accepted, but a server that serves
	// an M3U list, an error page, or a JSON body as audio/mpeg must not turn it
	// into a single stream.
	if rawMedia {
		out.Kind = SniffOutcomeSingleStream
		out.Cacheable = true
		out.Detail = "媒体流"
		return out
	}

	// A body that is exactly one stream URL is a single stream, not a list.
	if !strings.ContainsAny(trimmedPlaylist, " \t\r\n") && m3u.IsSupportedStreamURL(trimmedPlaylist) {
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

// isRawMediaContentType reports whether ct names a continuous media payload
// whose bytes must be classified by the header instead of by line structure.
// Playlist MIME types are excluded: their bodies are line-oriented text that
// the playlist checks still have to inspect.
func isRawMediaContentType(ct string, prefix []byte) bool {
	if _, playlist := hlsContentTypes[ct]; playlist {
		return false
	}
	return isMediaContentType(ct, prefix)
}

// looksLikeJSONArray validates JSON array syntax using encoding/json so
// bracketed TXT channel labels (e.g. "[4,8K] Channel,https://" or
// "[[HD]] Channel,https://") never trigger a cached JSON rejection.
// When incomplete is true (for 206 or cap-truncated responses), the entire
// prefix must be valid JSON syntax with zero syntax errors and must already
// contain a nested JSON object key-value pair before bypassing retry.
func looksLikeJSONArray(trimmed string, incomplete, partial bool) bool {
	decisive, _ := looksLikeJSONArrayState(trimmed, incomplete, partial)
	return decisive
}

func looksLikeJSONArrayState(trimmed string, incomplete, partial bool) (decisive bool, possible bool) {
	if !strings.HasPrefix(trimmed, "[") {
		return false, false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	type containerKind byte
	const (
		containerArray containerKind = iota
		containerObject
	)
	var stack []containerKind
	var objHasKey []bool
	sawObjectPair := false
	for {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF || errors.Is(err, io.ErrUnexpectedEOF) {
				// A clean token boundary in a single-line 206 can still be a
				// truncated TXT label (e.g. `[{"tag":"HD"` followed by
				// `}],https://…`), so any open container depth stays tentative.
				// The same holds for a cut inside an object (depth >= 2, e.g.
				// `[{"tag":"HD","label":"Ea` continuing into `st"}],https://…`).
				// A cut at array level after a complete element keeps the
				// existing decisive JSON rejection.
				if partial && len(stack) > 0 && !strings.ContainsAny(trimmed, "\r\n") &&
					(err == io.EOF || len(stack) >= 2) {
					return false, true
				}
				return incomplete && sawObjectPair, true
			}
			return false, false
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '[':
				if len(stack) > 0 && stack[len(stack)-1] == containerObject && objHasKey[len(objHasKey)-1] {
					sawObjectPair = true
					objHasKey[len(objHasKey)-1] = false
				}
				stack = append(stack, containerArray)
				objHasKey = append(objHasKey, false)
			case '{':
				if len(stack) > 0 && stack[len(stack)-1] == containerObject && objHasKey[len(objHasKey)-1] {
					sawObjectPair = true
					objHasKey[len(objHasKey)-1] = false
				}
				stack = append(stack, containerObject)
				objHasKey = append(objHasKey, false)
			case ']', '}':
				if len(stack) == 0 {
					return false, false
				}
				stack = stack[:len(stack)-1]
				objHasKey = objHasKey[:len(objHasKey)-1]
				if len(stack) == 0 {
					// Once the top-level JSON array closes, every remaining byte
					// in the prefix must be JSON whitespace; trailing tokens or
					// partial strings (e.g. `[{"tag":"HD"}] "East,https://`) are
					// not JSON.
					rem := trimmed[dec.InputOffset():]
					for i := 0; i < len(rem); i++ {
						switch rem[i] {
						case ' ', '\t', '\r', '\n':
						default:
							return false, false
						}
					}
					return !incomplete || strings.ContainsAny(rem, "\r\n") || (sawObjectPair && !partial), true
				}
			}
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1] == containerObject {
			if objHasKey[len(objHasKey)-1] {
				sawObjectPair = true
				objHasKey[len(objHasKey)-1] = false
			} else {
				objHasKey[len(objHasKey)-1] = true
			}
		}
	}
}

func trimJSONLeadingSpace(s string) string {
	s = strings.TrimPrefix(s, "\uFEFF")
	i := 0
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return s[i:]
		}
	}
	return ""
}

// decisiveSniffRejection reports whether the prefix already proves the response
// is an HTML page or JSON document rather than a playlist or stream. The raw,
// unpruned text is checked so a minified body without newlines keeps its
// specific rejection when the body is cut at the sniff cap.
func decisiveSniffRejection(contentType, text string, partial bool) bool {
	ct := normalizeSniffContentType(contentType)
	if isHTMLContentType(ct) || isJSONContentType(ct) {
		return true
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "{") || looksLikeJSONArray(trimJSONLeadingSpace(text), true, partial) {
		return true
	}
	return looksLikeHTML(strings.ToUpper(trimmed))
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

// trailingIncompleteUTF8Len returns 1..3 when b ends with a valid truncated
// multi-byte UTF-8 sequence (lead byte 0xC2..0xF4 followed only by valid
// continuation bytes, strictly shorter than its full rune width) and every
// preceding byte is valid UTF-8. Invalid bytes such as 0xFF return 0.
func trailingIncompleteUTF8Len(b []byte) int {
	if len(b) == 0 || utf8.Valid(b) {
		return 0
	}
	for trim := 1; trim <= 3 && trim <= len(b); trim++ {
		tail := b[len(b)-trim:]
		lead := tail[0]
		var want int
		switch {
		case lead >= 0xC2 && lead <= 0xDF:
			want = 2
		case lead >= 0xE0 && lead <= 0xEF:
			want = 3
		case lead >= 0xF0 && lead <= 0xF4:
			want = 4
		default:
			continue
		}
		if trim >= want {
			continue
		}
		validTail := true
		for i := 1; i < len(tail); i++ {
			if tail[i] < 0x80 || tail[i] > 0xBF {
				validTail = false
				break
			}
		}
		if !validTail {
			continue
		}
		if len(tail) >= 2 {
			b1 := tail[1]
			if (lead == 0xE0 && b1 < 0xA0) || (lead == 0xED && b1 >= 0xA0) ||
				(lead == 0xF0 && b1 < 0x90) || (lead == 0xF4 && b1 >= 0x90) {
				continue
			}
		}
		if utf8.Valid(b[:len(b)-trim]) {
			return trim
		}
	}
	return 0
}

func hasTrailingIncompleteUTF8(prefix []byte) bool {
	raw := bytes.TrimPrefix(prefix, []byte{0xEF, 0xBB, 0xBF})
	if len(raw) == 0 || hasTextBOM(raw) {
		return false
	}
	return trailingIncompleteUTF8Len(raw) > 0
}

func sniffText(prefix []byte) string {
	text, _ := sniffTextReliable(prefix, true)
	return text
}

// sniffTextReliable decodes a body prefix into UTF-8 and reports whether the
// bytes decoded cleanly under a supported text encoding (valid UTF-8 with an
// optional truncated trailing rune, structurally valid BOM-prefixed UTF-16, or
// legacy CJK bytes that were neither replaced nor dropped). partial reports that
// the prefix may end inside a character because the response was cut at a range
// or sniff-cap boundary; only then is a trailing incomplete UTF-16 code unit
// tolerated. Malformed raw media bytes (such as 0xFF) return reliable=false so
// they keep the raw-media fallback, while literal U+FFFD encoded in valid UTF-8
// returns reliable=true.
func sniffTextReliable(prefix []byte, partial bool) (string, bool) {
	if len(prefix) == 0 {
		return "", true
	}
	if bytes.HasPrefix(prefix, []byte{0xEF, 0xBB, 0xBF}) {
		rest := prefix[3:]
		if utf8.Valid(rest) {
			return string(rest), true
		}
		if partial {
			if trim := trailingIncompleteUTF8Len(rest); trim > 0 {
				return string(rest[:len(rest)-trim]), true
			}
		}
		// A UTF-8 BOM explicitly declares UTF-8; malformed bytes after it
		// (such as 0xFF in raw PCM) are not reliable text.
		return strings.TrimPrefix(m3u.DecodeToUTF8(prefix), "\xEF\xBB\xBF"), false
	}
	if hasTextBOM(prefix) {
		if decoded, ok := decodeUTF16BOMText(prefix, partial); ok {
			return decoded, true
		}
		return strings.TrimPrefix(m3u.DecodeToUTF8(prefix), "\xEF\xBB\xBF"), false
	}
	if utf8.Valid(prefix) {
		// UTF-16LE/BE text without a BOM is "valid" UTF-8 because NUL bytes are
		// legal UTF-8; defer to the decoder's alternating-NUL heuristic.
		if bytes.IndexByte(prefix, 0) < 0 {
			return string(prefix), true
		}
		if decoded := strings.TrimPrefix(m3u.DecodeToUTF8(prefix), "\xEF\xBB\xBF"); utf8.ValidString(decoded) && !strings.ContainsRune(decoded, 0) {
			return decoded, true
		}
		return string(prefix), true
	}
	if partial {
		if trim := trailingIncompleteUTF8Len(prefix); trim > 0 {
			return string(prefix[:len(prefix)-trim]), true
		}
	}
	decoded := m3u.DecodeToUTF8(prefix)
	if !partial && !utf8.Valid(prefix) && trailingIncompleteUTF8Len(prefix) > 0 {
		// A complete body whose only non-UTF-8 bytes are a truncated multi-byte
		// sequence at the very end is malformed, not legacy text: the playlist
		// decoder's ISO-8859-1/Windows-1252 fallback turns the dangling lead byte
		// into a printable character and would bless the truncated tail as a
		// reliable TXT line. Keep the raw-media fallback instead.
		return decoded, false
	}
	if strings.ContainsRune(decoded, utf8.RuneError) {
		return decoded, false
	}
	// The playlist decoder's UTF-8 fallbacks (mostly-UTF-8 payloads, a chardet
	// UTF-8 verdict, and unknown charsets) call bytes.ToValidUTF8, which silently
	// drops malformed bytes such as 0xFF instead of replacing them. When the
	// decoded text is exactly that drop result, the surviving line structure is
	// not trustworthy: raw PCM must not be read as a "name,url" TXT entry.
	if decoded == string(bytes.ToValidUTF8(prefix, nil)) {
		return decoded, false
	}
	return decoded, true
}

// decodeUTF16BOMText decodes a BOM-prefixed UTF-16 prefix and validates its
// code-unit structure. Unpaired surrogates are rejected; an odd trailing byte
// or a dangling high surrogate is tolerated only when partial reports a read or
// range boundary that may have split the final code unit.
func decodeUTF16BOMText(prefix []byte, partial bool) (string, bool) {
	if len(prefix) < 2 {
		return "", false
	}
	le := prefix[0] == 0xFF
	body := prefix[2:]
	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i+1 < len(body); i += 2 {
		var u uint16
		if le {
			u = uint16(body[i]) | uint16(body[i+1])<<8
		} else {
			u = uint16(body[i])<<8 | uint16(body[i+1])
		}
		switch {
		case u >= 0xD800 && u <= 0xDBFF:
			if i+3 >= len(body) {
				// A high surrogate with no complete following code unit can only
				// be the read boundary cutting the pair, never a complete body.
				// For UTF-16BE, even a single trailing byte is the low
				// surrogate's high byte and must lie in 0xDC..0xDF.
				if !partial {
					return "", false
				}
				if i+2 < len(body) && !le && (body[i+2] < 0xDC || body[i+2] > 0xDF) {
					return "", false
				}
				return b.String(), true
			}
			var lo uint16
			if le {
				lo = uint16(body[i+2]) | uint16(body[i+3])<<8
			} else {
				lo = uint16(body[i+2])<<8 | uint16(body[i+3])
			}
			if lo < 0xDC00 || lo > 0xDFFF {
				return "", false
			}
			b.WriteRune(utf16.DecodeRune(rune(u), rune(lo)))
			i += 2
		case u >= 0xDC00 && u <= 0xDFFF:
			return "", false
		default:
			b.WriteRune(rune(u))
		}
	}
	if len(body)%2 == 1 {
		if !partial {
			return "", false
		}
		// UTF-16BE: a lone final byte 0xDC..0xDF can only be the high byte of a
		// low surrogate (U+DC00..U+DFFF), which no following byte can pair with.
		// Reject it even at a partial boundary. 0xD8..0xDB may begin a valid
		// surrogate pair once the next code unit arrives, so it stays tolerated.
		if !le && body[len(body)-1] >= 0xDC && body[len(body)-1] <= 0xDF {
			return "", false
		}
	}
	return b.String(), true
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
	for start := 0; start < len(text); {
		end := start
		for end < len(text) && text[end] != '\n' && text[end] != '\r' {
			end++
		}
		line := strings.TrimSpace(text[start:end])
		if line != "" && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "//") && hasNamedChannelLine(line) {
			return true
		}
		if end < len(text) && text[end] == '\r' && end+1 < len(text) && text[end+1] == '\n' {
			start = end + 2
		} else {
			start = end + 1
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
		if hasSniffStreamScheme(strings.TrimLeftFunc(line[i+1:], unicode.IsSpace)) {
			return true
		}
	}
	return false
}

// hasPartialTXTChannelLine recognizes an unterminated trailing TXT channel line
// cut at the separator (e.g. "News," or "News,\u00A0") or inside a supported
// stream scheme (e.g. "News,https:/") so a partial 206 under a media MIME type
// retries full GET instead of caching single_stream. Non-printable control
// bytes reject raw binary/PCM payloads.
func hasPartialTXTChannelLine(text string) bool {
	if text == "" || strings.HasSuffix(text, "\n") || strings.HasSuffix(text, "\r") {
		return false
	}
	if !utf8.ValidString(text) {
		return false
	}
	for i := 0; i < len(text); i++ {
		b := text[i]
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\v' && b != '\f' && b != '\r') || b == 0x7F {
			return false
		}
	}
	line := text
	if idx := strings.LastIndexAny(text, "\r\n"); idx >= 0 {
		line = text[idx+1:]
	}
	line = strings.TrimLeftFunc(line, unicode.IsSpace)
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
		return false
	}
	for i := 0; i < len(line); i++ {
		if line[i] != ',' {
			continue
		}
		if strings.TrimSpace(line[:i]) == "" {
			continue
		}
		rest := strings.TrimLeftFunc(line[i+1:], unicode.IsSpace)
		if rest == "" {
			return true
		}
		for _, scheme := range sniffStreamSchemes {
			if len(rest) < len(scheme) && strings.EqualFold(rest, scheme[:len(rest)]) {
				return true
			}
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

// incompleteGB18030SuffixLen walks raw forward as a GB18030 byte stream and
// returns the exact 1..3 byte length of a structurally incomplete GBK/GB18030
// sequence at the end of raw, or 0 when raw ends on a complete character or
// contains an invalid GB18030 byte sequence earlier in the prefix. Walking
// forward avoids mistaking a valid two-byte trail byte (0x81..0xFE) followed
// by an ASCII digit for a four-byte lead sequence.
func incompleteGB18030SuffixLen(raw []byte) int {
	n := len(raw)
	i := 0
	for i < n {
		b1 := raw[i]
		if b1 <= 0x80 {
			i++
			continue
		}
		if b1 == 0xFF {
			return 0
		}
		// b1 is a GBK/GB18030 lead byte (0x81..0xFE).
		if i+1 >= n {
			return 1
		}
		b2 := raw[i+1]
		if (b2 >= 0x40 && b2 <= 0x7E) || (b2 >= 0x80 && b2 <= 0xFE) {
			i += 2
			continue
		}
		if b2 >= 0x30 && b2 <= 0x39 {
			if i+2 >= n {
				return 2
			}
			b3 := raw[i+2]
			if b3 < 0x81 || b3 > 0xFE {
				return 0
			}
			if i+3 >= n {
				return 3
			}
			b4 := raw[i+3]
			if b4 < 0x30 || b4 > 0x39 {
				return 0
			}
			i += 4
			continue
		}
		return 0
	}
	return 0
}

// hasIncompleteGB18030TXTEvidence reports whether an incomplete read ends inside
// a GBK/GB18030 character while the preceding bytes decode cleanly as GB18030
// text that already establishes a TXT entry. A range boundary can split a
// character and leave a clean "name," or partial-URL tail, or hide later lines
// behind the broken character; either way a full GET must be retried rather than
// caching the prefix as a raw-media single stream. Only the final physical line
// is judged as an unfinished entry, with the same comment checks used for
// tentative TXT lines, so a comma on a previous line (or inside a comment) never
// makes raw media look like a playlist.
func hasIncompleteGB18030TXTEvidence(prefix []byte) bool {
	trim := incompleteGB18030SuffixLen(prefix)
	if trim == 0 {
		return false
	}
	decoded, err := simplifiedchinese.GB18030.NewDecoder().Bytes(prefix[:len(prefix)-trim])
	if err != nil || !utf8.Valid(decoded) || bytes.ContainsRune(decoded, utf8.RuneError) {
		return false
	}
	for _, b := range decoded {
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\v' && b != '\f' && b != '\r') || b == 0x7F {
			return false
		}
	}
	text := string(decoded)
	return isTXTPlaylist(text) || hasPartialTXTChannelLine(text)
}

// looksBinary reports whether a prefix contains binary data that a text
// playlist could not contain (a NUL byte, or bytes that are not UTF-8 even
// after tolerating a valid multi-byte rune cut at the prefix boundary).
func looksBinary(prefix []byte) bool {
	if bytes.IndexByte(prefix, 0) >= 0 {
		return true
	}
	if len(prefix) < 4 || utf8.Valid(prefix) {
		return false
	}
	return trailingIncompleteUTF8Len(prefix) == 0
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
