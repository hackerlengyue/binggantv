package epg

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"binggantv/internal/source"

	"github.com/MoeForge/moego/ojson"
	"github.com/klauspost/compress/gzip"
)

const (
	maxJSONBytes               = 16 << 20
	maxCompressedOverheadBytes = 64 << 10
	maxParsedProgrammes        = 200_000
	maxContentEncodingLayers   = 3
	maxDeflateProbeCompressed  = 64 << 10
	deflateProbeDecompressed   = 4 << 10
)

var (
	errJSONResponseTooLarge   = errors.New("JSON EPG response exceeds 16 MiB")
	errXMLTVResponseTooLarge  = errors.New("XMLTV feed exceeds 256 MiB")
	errTooManyProgrammes      = errors.New("EPG response exceeds maximum programme count")
	errUnexpectedHTMLResponse = errors.New("unexpected HTML response (not XMLTV/DIYP)")
)

func canonicalOrigin(rawURL string) string {
	return source.CanonicalOrigin(rawURL)
}

func isCredentialHeader(name string) bool {
	return source.IsCredentialHeader(name)
}

var epgSafeDisplayQueryKeys = map[string]bool{
	"ch":        true,
	"channel":   true,
	"date":      true,
	"action":    true,
	"stream_id": true,
	"type":      true,
	"format":    true,
	"lang":      true,
	"tz":        true,
	"days":      true,
	"epg":       true,
	"id":        true,
	"page":      true,
	"limit":     true,
}

// RedactURL strips Basic Auth userinfo and masks non-public query parameter values
// (such as tokens, API keys, or credentials) before presenting or persisting a display label.
func RedactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		// Best-effort fallback for malformed URLs: strip userinfo and mask query string.
		s := trimmed
		if q := strings.IndexByte(s, '?'); q >= 0 {
			s = s[:q] + "?***"
		}
		if schemeIdx := strings.Index(s, "://"); schemeIdx >= 0 {
			rest := s[schemeIdx+3:]
			slash := strings.IndexByte(rest, '/')
			auth := rest
			if slash >= 0 {
				auth = rest[:slash]
			}
			if at := strings.LastIndexByte(auth, '@'); at >= 0 {
				s = s[:schemeIdx+3] + rest[at+1:]
			}
		}
		return s
	}
	cp := *u
	cp.User = nil
	cp.Fragment = ""
	cp.RawFragment = ""
	if cp.RawQuery != "" {
		// Split on both '&' and ';' so legacy semicolon-separated parameters like
		// "?ch=News;token=secret" cannot smuggle credentials inside an allowed key.
		parts := strings.FieldsFunc(cp.RawQuery, func(r rune) bool {
			return r == '&' || r == ';'
		})
		redacted := make([]string, 0, len(parts))
		for _, part := range parts {
			if part == "" {
				continue
			}
			k, rawVal, hasEq := strings.Cut(part, "=")
			decodedKey, decErr := url.QueryUnescape(k)
			if decErr != nil {
				decodedKey = k
			}
			safeKey := epgSafeDisplayQueryKeys[strings.ToLower(strings.TrimSpace(decodedKey))]
			safeVal := false
			if safeKey && hasEq {
				if decodedVal, valErr := url.QueryUnescape(rawVal); valErr == nil &&
					len(decodedVal) <= 64 &&
					!strings.ContainsAny(decodedVal, ";=&?@ \t\r\n") {
					safeVal = true
				}
			}
			if safeKey && safeVal {
				redacted = append(redacted, part)
			} else if hasEq {
				redacted = append(redacted, k+"=***")
			} else {
				redacted = append(redacted, "***")
			}
		}
		cp.RawQuery = strings.Join(redacted, "&")
	}
	return cp.String()
}

func applyEPGHeaders(req *http.Request, headers map[string]string) {
	source.ApplyHeaders(req, headers, "")
	if strings.TrimSpace(req.Header.Get("Accept-Encoding")) == "" {
		req.Header.Set("Accept-Encoding", "gzip, deflate")
	}
}

func stripCredentialHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	var out map[string]string
	for k, v := range headers {
		if isCredentialHeader(k) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(headers))
		}
		out[k] = v
	}
	return out
}

type sameOriginRedirectState struct {
	mu            sync.Mutex
	initialOrigin string
	leftOrigin    bool
}

func (s *sameOriginRedirectState) initOrigin(origin string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.initialOrigin == "" && origin != "" {
		s.initialOrigin = origin
	}
	return s.initialOrigin
}

func (s *sameOriginRedirectState) markLeftOrigin() {
	s.mu.Lock()
	s.leftOrigin = true
	s.mu.Unlock()
}

func (s *sameOriginRedirectState) hasLeftOrigin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leftOrigin
}

func (s *sameOriginRedirectState) allowOrigin(u *url.URL) bool {
	if u == nil {
		return false
	}
	origin := canonicalOrigin(u.String())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leftOrigin || s.initialOrigin == "" || origin != s.initialOrigin {
		return false
	}
	return true
}

type sameOriginJar struct {
	base  http.CookieJar
	state *sameOriginRedirectState
}

func (j *sameOriginJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if !j.state.allowOrigin(u) {
		return
	}
	j.base.SetCookies(u, cookies)
}

func (j *sameOriginJar) Cookies(u *url.URL) []*http.Cookie {
	if !j.state.allowOrigin(u) {
		return nil
	}
	return j.base.Cookies(u)
}

type onceCloseReadCloser struct {
	io.ReadCloser
	cleanup func()
	once    sync.Once
	err     error
}

func (c *onceCloseReadCloser) Close() error {
	c.once.Do(func() {
		c.err = c.ReadCloser.Close()
		if c.cleanup != nil {
			c.cleanup()
		}
	})
	return c.err
}

type onceCloseTransport struct {
	base http.RoundTripper
}

func (t *onceCloseTransport) baseTransport() http.RoundTripper {
	if t.base != nil {
		return t.base
	}
	return http.DefaultTransport
}

func (t *onceCloseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.baseTransport().RoundTrip(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, err
	}
	if resp != nil && resp.Body != nil {
		resp.Body = &onceCloseReadCloser{ReadCloser: resp.Body}
	}
	return resp, nil
}

// CloseIdleConnections forwards to the wrapped transport so a pool can be drained through
// the redirect wrapper instead of the socket pool outliving its owner unclosed.
func (t *onceCloseTransport) CloseIdleConnections() {
	if closer, ok := t.baseTransport().(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// Unwrap exposes the wrapped transport so source.BaseHTTPTransport can still reach the
// underlying *http.Transport through the redirect wrapper.
func (t *onceCloseTransport) Unwrap() http.RoundTripper { return t.baseTransport() }

var errEPGRestrictedRedirect = errors.New("EPG 禁止重定向到受限地址")

func wrapSameOriginClient(base *http.Client, initialURL *url.URL) *http.Client {
	return wrapSameOriginRedirects(base, initialURL, false)
}

// wrapSameOriginRedirects clones base with the same-origin redirect policy. When
// guardRestricted is set, a redirect that would take the request from a public origin
// onto a restricted destination (loopback, RFC1918, cloud metadata) is refused before
// the hop is dialled.
func wrapSameOriginRedirects(base *http.Client, initialURL *url.URL, guardRestricted bool) *http.Client {
	if base == nil {
		base = defaultHTTPClient
	}
	cp := *base
	state := &sameOriginRedirectState{}
	if initialURL != nil {
		state.initialOrigin = canonicalOrigin(initialURL.String())
	}
	cp.Transport = &onceCloseTransport{base: base.Transport}
	baseJar := base.Jar
	if baseJar == nil {
		baseJar, _ = cookiejar.New(nil)
	}
	if baseJar != nil {
		cp.Jar = &sameOriginJar{base: baseJar, state: state}
	}
	origCheck := base.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL == nil {
			return errors.New("invalid EPG redirect URL")
		}
		scheme := strings.ToLower(req.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return errors.New("unsupported EPG redirect scheme")
		}
		if host := req.URL.Hostname(); source.NormalizeMediaHost(host) == "" || (guardRestricted && source.IsRestrictedMediaHost(host)) {
			return errEPGRestrictedRedirect
		}
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		}
		if req.URL == nil {
			return errors.New("invalid EPG redirect URL")
		}
		scheme = strings.ToLower(req.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return errors.New("unsupported EPG redirect scheme")
		}
		if host := req.URL.Hostname(); source.NormalizeMediaHost(host) == "" || (guardRestricted && source.IsRestrictedMediaHost(host)) {
			return errEPGRestrictedRedirect
		}
		if len(via) > 0 {
			startOrigin := state.initOrigin(canonicalOrigin(via[0].URL.String()))
			same := !state.hasLeftOrigin() && startOrigin != "" && canonicalOrigin(req.URL.String()) == startOrigin
			if same {
				for _, prev := range via[1:] {
					if canonicalOrigin(prev.URL.String()) != startOrigin {
						same = false
						break
					}
				}
			}
			if !same {
				state.markLeftOrigin()
				for k := range req.Header {
					if !source.IsCrossOriginSafeHeader(k) {
						delete(req.Header, k)
					}
				}
				req.URL.User = nil
				// net/http preserves req.Host across a scheme-relative redirect
				// (Location: //other.example/...), which would leak a custom
				// virtual-host header to the new origin. Clear it with the
				// credentials; the Host header itself is already gone above.
				req.Host = ""
			}
		}
		return nil
	}
	return &cp
}

func parseEndpoint(endpoint string) (*url.URL, error) {
	if strings.ContainsRune(endpoint, '\\') {
		return nil, errors.New("invalid EPG HTTP URL")
	}
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || source.NormalizeMediaHost(u.Hostname()) == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("invalid EPG HTTP URL")
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("invalid EPG HTTP URL")
	}
	if port := u.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return nil, errors.New("invalid EPG HTTP URL")
		}
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u, nil
}

type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }

func scrubEPGError(err error, endpoint *url.URL) error {
	if err == nil {
		return nil
	}
	safe := sanitizeErrorMessage(err, endpoint)
	if safe == err.Error() {
		return err
	}
	return &scrubbedError{msg: safe, err: err}
}

func sanitizeErrorMessage(err error, endpoint *url.URL) string {
	if err == nil {
		return ""
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		errs := multi.Unwrap()
		parts := make([]string, 0, len(errs))
		for _, sub := range errs {
			if sub == nil {
				continue
			}
			if s := sanitizeErrorMessage(sub, endpoint); s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
		return "request failed"
	}
	if ue, ok := err.(*url.Error); ok {
		if ue.Err == nil {
			return "request failed"
		}
		return sanitizeErrorMessage(ue.Err, endpoint)
	}
	return scrubErrorText(err.Error(), endpoint)
}

func scrubErrorText(msg string, endpoint *url.URL) string {
	out := redactURLsInText(msg)
	if endpoint != nil {
		if endpoint.User != nil {
			if userInfo := endpoint.User.String(); userInfo != "" {
				out = strings.ReplaceAll(out, userInfo+"@", "[redacted]@")
				if strings.Contains(userInfo, ":") {
					out = strings.ReplaceAll(out, userInfo, "[redacted]")
				}
			}
			if pass, hasPass := endpoint.User.Password(); hasPass && pass != "" {
				rawUserPass := endpoint.User.Username() + ":" + pass
				out = strings.ReplaceAll(out, rawUserPass+"@", "[redacted]@")
				out = strings.ReplaceAll(out, rawUserPass, "[redacted]")
			}
		}
		if endpoint.RawQuery != "" {
			out = strings.ReplaceAll(out, endpoint.RawQuery, "[redacted]")
			if unescaped, err := url.QueryUnescape(endpoint.RawQuery); err == nil && unescaped != "" && unescaped != endpoint.RawQuery {
				out = strings.ReplaceAll(out, unescaped, "[redacted]")
			}
		}
	}
	out = redactRelativeAndUserinfoTokens(out)
	out = redactSensitiveKeyValues(out)
	return out
}

func hasASCIIPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

func indexHTTPScheme(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == 'h' || s[i] == 'H' {
			if hasASCIIPrefixFold(s[i:], "http://") || hasASCIIPrefixFold(s[i:], "https://") {
				return i
			}
		}
	}
	return -1
}

func redactURLsInText(msg string) string {
	first := indexHTTPScheme(msg)
	if first < 0 {
		return msg
	}
	var b strings.Builder
	b.Grow(len(msg))
	for i := 0; i < len(msg); {
		rel := indexHTTPScheme(msg[i:])
		if rel < 0 {
			b.WriteString(msg[i:])
			break
		}
		start := i + rel
		b.WriteString(msg[i:start])
		end := start
		for end < len(msg) && !isURLDelimiter(msg[end]) {
			end++
		}
		token := msg[start:end]
		trimmed := strings.TrimRight(token, ".:")
		suffix := token[len(trimmed):]
		if u, err := url.Parse(trimmed); err == nil && u.Host != "" && (u.User != nil || u.RawQuery != "" || u.Fragment != "") {
			u.User = nil
			u.RawQuery = ""
			u.Fragment = ""
			u.RawFragment = ""
			b.WriteString(u.String())
			b.WriteString(suffix)
		} else if strings.ContainsAny(trimmed, "@?#") {
			b.WriteString("[redacted-url]")
			b.WriteString(suffix)
		} else {
			b.WriteString(token)
		}
		i = end
	}
	return b.String()
}

func redactRelativeAndUserinfoTokens(msg string) string {
	if !strings.ContainsAny(msg, "@?#") {
		return msg
	}
	var b strings.Builder
	b.Grow(len(msg))
	for i := 0; i < len(msg); {
		if isURLDelimiter(msg[i]) {
			b.WriteByte(msg[i])
			i++
			continue
		}
		end := i
		for end < len(msg) && !isURLDelimiter(msg[end]) {
			end++
		}
		token := msg[i:end]
		b.WriteString(scrubSingleToken(token))
		i = end
	}
	return b.String()
}

func scrubSingleToken(token string) string {
	if !strings.ContainsAny(token, "@?#") {
		return token
	}
	out := token
	// Strip query and fragment from any URL-like token (relative or scheme-relative,
	// with or without leading '/', e.g. /next?password=secret#%zz or next?k=v#frag).
	if cut := strings.IndexAny(out, "?#"); cut >= 0 && cut < len(out)-1 {
		out = out[:cut] + "[redacted]"
	}
	// Scrub userinfo from scheme-relative (//user:pass@host) or bare (user:pass@host) tokens,
	// including passwords containing '@' or other punctuation.
	if strings.HasPrefix(out, "//") {
		if at := strings.LastIndexByte(out, '@'); at > 2 {
			out = "//[redacted]" + out[at:]
		}
		return out
	}
	if at := strings.LastIndexByte(out, '@'); at > 0 {
		prefix := out[:at]
		if strings.ContainsRune(prefix, ':') && !strings.HasPrefix(prefix, "[redacted]") {
			return "[redacted]" + out[at:]
		}
	}
	return out
}

var sensitiveQueryKeys = []string{
	"authorization=",
	"access_token=",
	"credentials=",
	"credential=",
	"auth_token=",
	"password=",
	"username=",
	"api_key=",
	"passwd=",
	"apikey=",
	"secret=",
	"token=",
	"pass=",
	"auth=",
	"user=",
	"pwd=",
	"key=",
}

func isKeyBoundaryByte(b byte) bool {
	return !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_')
}

func isParamValueDelimiter(b byte) bool {
	return isURLDelimiter(b) || b == '&' || b == '#' || b == '?' || b == '/'
}

func redactSensitiveKeyValues(msg string) string {
	if !strings.ContainsRune(msg, '=') {
		return msg
	}
	var b strings.Builder
	changed := false
	for i := 0; i < len(msg); {
		if i == 0 || isKeyBoundaryByte(msg[i-1]) {
			matchedLen := 0
			for _, key := range sensitiveQueryKeys {
				if hasASCIIPrefixFold(msg[i:], key) {
					matchedLen = len(key)
					break
				}
			}
			if matchedLen > 0 {
				if !changed {
					b.Grow(len(msg))
					b.WriteString(msg[:i])
					changed = true
				}
				end := i + matchedLen
				for end < len(msg) && !isParamValueDelimiter(msg[end]) {
					end++
				}
				b.WriteString("[redacted]")
				i = end
				continue
			}
		}
		if changed {
			b.WriteByte(msg[i])
		}
		i++
	}
	if !changed {
		return msg
	}
	return b.String()
}

func isURLDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '"', '\'', '<', '>', ')', ']', '}', ',', ';':
		return true
	default:
		return false
	}
}

type cappedReader struct {
	r         io.Reader
	remaining int64
	err       error
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.remaining <= 0 {
		var one [1]byte
		n, err := c.r.Read(one[:])
		if n > 0 {
			return 0, c.err
		}
		if err != nil {
			return 0, err
		}
		return 0, nil
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	return n, err
}

type decodingReadCloser struct {
	reader  io.Reader
	closers []io.Closer
}

func (d *decodingReadCloser) Read(p []byte) (int, error) {
	return d.reader.Read(p)
}

func (d *decodingReadCloser) Close() error {
	var firstErr error
	for _, c := range d.closers {
		if c == nil {
			continue
		}
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.overflow {
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.limit {
		b.overflow = true
		b.buf.Reset()
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

type probeReader struct {
	r     io.Reader
	sniff *limitedBuffer
}

func (p *probeReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	if n > 0 && p.sniff != nil {
		_, _ = p.sniff.Write(buf[:n])
	}
	return n, err
}

func (p *probeReader) stopSniff() {
	p.sniff = nil
}

type deflateFallbackReader struct {
	raw          io.Reader
	pr           *probeReader
	sniff        *limitedBuffer
	active       io.ReadCloser
	tooLargeErr  error
	pendingProbe bool
	buffered     []byte
	bufferedErr  error
}

func newDeflateFallbackReader(r io.Reader, tooLargeErr error) (io.ReadCloser, error) {
	sniff := &limitedBuffer{limit: maxDeflateProbeCompressed}
	pr := &probeReader{r: r, sniff: sniff}
	zr, err := zlib.NewReader(pr)
	if err != nil {
		if tooLargeErr != nil && errors.Is(err, tooLargeErr) {
			return nil, tooLargeErr
		}
		if !sniff.overflow && sniff.buf.Len() > 0 &&
			(errors.Is(err, zlib.ErrHeader) || errors.Is(err, zlib.ErrDictionary) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return flate.NewReader(io.MultiReader(bytes.NewReader(sniff.buf.Bytes()), r)), nil
		}
		return nil, err
	}
	return &deflateFallbackReader{
		raw:          r,
		pr:           pr,
		sniff:        sniff,
		active:       zr,
		tooLargeErr:  tooLargeErr,
		pendingProbe: true,
	}, nil
}

func (d *deflateFallbackReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if d.pendingProbe {
		d.pendingProbe = false
		var probeOut bytes.Buffer
		var tmp [deflateProbeDecompressed]byte
		var probeErr error
		for probeOut.Len() < deflateProbeDecompressed {
			n, err := d.active.Read(tmp[:deflateProbeDecompressed-probeOut.Len()])
			if n > 0 {
				probeOut.Write(tmp[:n])
			}
			if err != nil {
				probeErr = err
				break
			}
			if d.sniff.overflow && probeOut.Len() > 0 {
				break
			}
		}
		if probeErr != nil && !errors.Is(probeErr, io.EOF) {
			if d.tooLargeErr != nil && errors.Is(probeErr, d.tooLargeErr) {
				d.pr.stopSniff()
				d.sniff.buf.Reset()
				return 0, d.tooLargeErr
			}
			if !d.sniff.overflow && d.sniff.buf.Len() > 0 {
				_ = d.active.Close()
				replay := bytes.NewReader(d.sniff.buf.Bytes())
				d.pr.stopSniff()
				d.sniff = nil
				d.active = flate.NewReader(io.MultiReader(replay, d.raw))
				return d.active.Read(p)
			}
		}
		d.pr.stopSniff()
		d.sniff.buf.Reset()
		d.buffered = probeOut.Bytes()
		d.bufferedErr = probeErr
	}
	if len(d.buffered) > 0 {
		n := copy(p, d.buffered)
		d.buffered = d.buffered[n:]
		if len(d.buffered) == 0 && d.bufferedErr != nil {
			err := d.bufferedErr
			d.bufferedErr = nil
			return n, err
		}
		return n, nil
	}
	if d.bufferedErr != nil {
		err := d.bufferedErr
		d.bufferedErr = nil
		return 0, err
	}
	return d.active.Read(p)
}

func (d *deflateFallbackReader) Close() error {
	if d.active != nil {
		return d.active.Close()
	}
	return nil
}

func parseContentEncodings(values []string) ([]string, error) {
	var encodings []string
	var hasXZ bool
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			token := strings.ToLower(strings.TrimSpace(part))
			if token == "" || token == "identity" {
				continue
			}
			switch token {
			case "gzip", "x-gzip", "deflate", "x-deflate", "xz", "x-xz":
				if token == "xz" || token == "x-xz" {
					if hasXZ {
						return nil, errMultipleXZLayers
					}
					hasXZ = true
				}
				encodings = append(encodings, token)
				if len(encodings) > maxContentEncodingLayers {
					return nil, errors.New("too many Content-Encoding layers")
				}
			default:
				return nil, fmt.Errorf("unsupported Content-Encoding %q", token)
			}
		}
	}
	return encodings, nil
}

func identityLimit(maxCompressed, maxDecompressed int64) int64 {
	switch {
	case maxDecompressed > 0 && maxCompressed > 0:
		return min(maxCompressed, maxDecompressed)
	case maxDecompressed > 0:
		return maxDecompressed
	case maxCompressed > 0:
		return maxCompressed
	default:
		return 0
	}
}

func closeAllReverse(closers []io.Closer) {
	for i := len(closers) - 1; i >= 0; i-- {
		if closers[i] != nil {
			_ = closers[i].Close()
		}
	}
}

func openResponse(ctx context.Context, client *http.Client, endpoint *url.URL, headers map[string]string) (io.ReadCloser, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	xzBudget := xzLimits{inputBytes: maxGuideBytes, dictBytes: xzMaxDictSize}
	body, err := openResponseWithLimits(ctx, client, endpoint, headers, maxXMLTVBytes+maxCompressedOverheadBytes, maxXMLTVBytes, xzBudget, errXMLTVResponseTooLarge, source.HTTPDownloadIdleTimeout, true)
	if err != nil {
		cancel()
		return nil, err
	}
	return &downloadReadCloser{ReadCloser: body, cancel: cancel}, nil
}

type downloadReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (d *downloadReadCloser) Close() error {
	defer d.cancel()
	return d.ReadCloser.Close()
}

// defaultPublicEPGClient is the one client every public EPG fetch with no caller-supplied
// client is built on. It carries the restricted-dial guard and its own keep-alive pool for
// the life of the process, so a feed refresh reuses warm TCP/TLS connections instead of
// cloning two fresh *http.Transport values (the guarded direct and proxied halves) per
// request and abandoning their idle sockets and cleanup goroutines.
var defaultPublicEPGClient = source.WithRestrictedDialGuard(defaultHTTPClient)

// epgFetchClient builds the client used to fetch one feed: the same-origin redirect and
// cookie policy every feed gets, plus — for a public origin only — the restricted-dial guard
// and the refusal of redirects to internal destinations. A restricted origin (a user-typed
// loopback or LAN guide URL) keeps its previous behaviour so local providers still work.
func epgFetchClient(client *http.Client, endpoint *url.URL) *http.Client {
	guarded, _ := epgFetchClientWithCleanup(client, endpoint)
	return guarded
}

// epgFetchClientWithCleanup is epgFetchClient plus the release for the transport it had to
// build. The returned cleanup drains the idle connections of a guarded transport that exists
// only for this call. Shared transports have no cleanup.
func epgFetchClientWithCleanup(client *http.Client, endpoint *url.URL) (*http.Client, func()) {
	guardRestricted := endpoint != nil && !source.IsRestrictedMediaHost(endpoint.Hostname())
	var cleanup func()
	if client == nil {
		client = defaultHTTPClient
		if guardRestricted {
			client = defaultPublicEPGClient
		}
	} else if guardRestricted && !epgHasRestrictedDialGuard(client) {
		guarded := source.WithRestrictedDialGuard(client)
		if guarded != client && source.IsRestrictedDialGuarded(guarded) {
			cleanup = guarded.CloseIdleConnections
		}
		client = guarded
	}
	return wrapSameOriginRedirects(client, endpoint, guardRestricted), cleanup
}

func epgHasRestrictedDialGuard(client *http.Client) bool {
	// Cap the walk like source.IsRestrictedDialGuarded: a caller-supplied wrapper
	// whose Unwrap returns itself or an ancestor must not hang the fetch.
	for depth := 0; depth < 16 && client != nil; depth++ {
		if source.IsRestrictedDialGuarded(client) {
			return true
		}
		// Keep the caller's wrapper and pool if its dialer is already guarded.
		wrapper, ok := client.Transport.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			return false
		}
		next := wrapper.Unwrap()
		if next == nil {
			// The depth bound above terminates a self-cycle or an N-cycle
			// without comparing the transports, whose dynamic types need not
			// be comparable.
			return false
		}
		client = &http.Client{Transport: next}
	}
	return false
}

func openResponseWithLimits(
	ctx context.Context,
	client *http.Client,
	endpoint *url.URL,
	headers map[string]string,
	maxCompressed, maxDecompressed int64,
	xzBudget xzLimits,
	tooLargeErr error,
	idleTimeout time.Duration,
	requireFullGuide bool,
) (io.ReadCloser, error) {
	if endpoint == nil {
		return nil, errors.New("invalid EPG HTTP URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("invalid EPG HTTP request")
	}
	applyEPGHeaders(req, headers)
	if requireFullGuide {
		req.Header.Del("Range")
	}
	// A public EPG origin may not pivot this fetch onto an internal destination, neither
	// through a redirect nor through a DNS answer that resolves to loopback, RFC1918 or a
	// cloud metadata address. A restricted origin (a user-typed LAN or loopback guide URL)
	// keeps its current behaviour, and a custom RoundTripper has no dialer to guard.
	// The guard is installed first so the redirect wrapper stays the outermost transport
	// and keeps closing each redirect body exactly once.
	client, closeIdle := epgFetchClientWithCleanup(client, endpoint)
	defer func() {
		if closeIdle != nil {
			closeIdle()
		}
	}()
	withCleanup := func(body io.ReadCloser) io.ReadCloser {
		if closeIdle == nil {
			return body
		}
		wrapped := &onceCloseReadCloser{ReadCloser: body, cleanup: closeIdle}
		closeIdle = nil
		return wrapped
	}
	do := client.Do
	if idleTimeout > 0 {
		client.Timeout = 0
		do = func(req *http.Request) (*http.Response, error) {
			return source.DoWithBodyIdle(client, req, idleTimeout)
		}
	}
	resp, err := do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, fmt.Errorf("request EPG: %w", scrubEPGError(err, endpoint))
	}
	fail := func(err error) (io.ReadCloser, error) {
		_ = resp.Body.Close()
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fail(fmt.Errorf("EPG request returned HTTP %d", resp.StatusCode))
	}
	if requireFullGuide {
		if resp.StatusCode != http.StatusOK {
			return fail(fmt.Errorf("expected complete XMLTV guide, received HTTP %d", resp.StatusCode))
		}
		if err := source.CheckCompleteResponseBody(resp); err != nil {
			return fail(err)
		}
	}
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if strings.EqualFold(strings.TrimSpace(mediaType), "text/html") {
		return fail(errUnexpectedHTMLResponse)
	}
	encodings, err := parseContentEncodings(resp.Header.Values("Content-Encoding"))
	if err != nil {
		return fail(fmt.Errorf("EPG response encoding: %w", err))
	}
	if len(encodings) == 0 {
		limit := identityLimit(maxCompressed, maxDecompressed)
		if limit > 0 && resp.ContentLength > limit {
			return fail(tooLargeErr)
		}
		if limit > 0 {
			return withCleanup(&decodingReadCloser{
				reader:  &cappedReader{r: resp.Body, remaining: limit, err: tooLargeErr},
				closers: []io.Closer{resp.Body},
			}), nil
		}
		return withCleanup(resp.Body), nil
	}
	if maxCompressed > 0 && resp.ContentLength > maxCompressed {
		return fail(tooLargeErr)
	}
	var current io.Reader = resp.Body
	if maxCompressed > 0 {
		current = &cappedReader{r: current, remaining: maxCompressed, err: tooLargeErr}
	}
	closers := make([]io.Closer, 0, len(encodings)+1)
	closers = append(closers, resp.Body)
	var decodedXZ bool
	for i := len(encodings) - 1; i >= 0; i-- {
		enc := encodings[i]
		var decoder io.ReadCloser
		var decErr error
		switch enc {
		case "gzip", "x-gzip":
			decoder, decErr = gzip.NewReader(current)
			if decErr != nil {
				closeAllReverse(closers)
				if tooLargeErr != nil && errors.Is(decErr, tooLargeErr) {
					return nil, tooLargeErr
				}
				return nil, fmt.Errorf("open gzip EPG response: %w", scrubEPGError(decErr, endpoint))
			}
		case "deflate", "x-deflate":
			decoder, decErr = newDeflateFallbackReader(current, tooLargeErr)
			if decErr != nil {
				closeAllReverse(closers)
				if tooLargeErr != nil && errors.Is(decErr, tooLargeErr) {
					return nil, tooLargeErr
				}
				return nil, fmt.Errorf("open deflate EPG response: %w", scrubEPGError(decErr, endpoint))
			}
		case "xz", "x-xz":
			reader, decErr := newXZReaderWithLimit(current, xzBudget.inputBytes, xzBudget.dictBytes, tooLargeErr)
			if decErr != nil {
				closeAllReverse(closers)
				if tooLargeErr != nil && errors.Is(decErr, tooLargeErr) {
					return nil, tooLargeErr
				}
				return nil, fmt.Errorf("open XZ EPG response: %w", scrubEPGError(decErr, endpoint))
			}
			decoder = io.NopCloser(reader)
			decodedXZ = true
		}
		closers = append(closers, decoder)
		current = decoder
		var layerCap int64
		if i == 0 {
			layerCap = identityLimit(maxCompressed, maxDecompressed)
		} else if maxCompressed > 0 {
			layerCap = maxCompressed
		} else {
			layerCap = maxDecompressed
		}
		if layerCap > 0 {
			current = &cappedReader{r: current, remaining: layerCap, err: tooLargeErr}
		}
	}
	if decodedXZ {
		// Downloaded guides may be spooled to disk before format detection.
		// Check the decoded body here, while its transport encodings are known.
		reader := bufio.NewReaderSize(current, len(xzMagic))
		prefix, err := reader.Peek(len(xzMagic))
		if bytes.Equal(prefix, []byte(xzMagic)) {
			closeAllReverse(closers)
			return nil, errMultipleXZLayers
		}
		if err != nil && !errors.Is(err, io.EOF) {
			closeAllReverse(closers)
			return nil, fmt.Errorf("read XZ EPG response: %w", scrubEPGError(err, endpoint))
		}
		current = reader
	}
	// Close decoders from innermost to outermost, ending with resp.Body.
	for l, r := 0, len(closers)-1; l < r; l, r = l+1, r-1 {
		closers[l], closers[r] = closers[r], closers[l]
	}
	return withCleanup(&decodingReadCloser{reader: current, closers: closers}), nil
}

var defaultHTTPClient = source.DefaultHTTPClient(0)

func fetchJSON(ctx context.Context, client *http.Client, endpoint *url.URL, headers map[string]string) ([]byte, error) {
	xzBudget := xzLimits{inputBytes: maxJSONBytes, dictBytes: maxJSONBytes}
	body, err := openResponseWithLimits(ctx, client, endpoint, headers, maxJSONBytes+maxCompressedOverheadBytes, maxJSONBytes, xzBudget, errJSONResponseTooLarge, 0, false)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	reader, closeReader, err := openEPGReaderWithXZLimits(body, xzBudget, errJSONResponseTooLarge)
	if err != nil {
		if errors.Is(err, errJSONResponseTooLarge) {
			return nil, errJSONResponseTooLarge
		}
		return nil, scrubEPGError(err, endpoint)
	}
	defer closeReader()
	data, err := io.ReadAll(io.LimitReader(reader, maxJSONBytes+1))
	if err != nil {
		if errors.Is(err, errJSONResponseTooLarge) {
			return nil, errJSONResponseTooLarge
		}
		return nil, fmt.Errorf("read JSON EPG: %w", scrubEPGError(err, endpoint))
	}
	if len(data) > maxJSONBytes {
		return nil, errJSONResponseTooLarge
	}
	if hasHTMLDocumentPrefix(jsonWithoutBOM(data)) {
		return nil, errUnexpectedHTMLResponse
	}
	return data, nil
}

const htmlResponsePrefixSize = len("<!doctype html") + 1

func hasHTMLDocumentPrefix(data []byte) bool {
	for _, prefix := range [...]string{"<!doctype html", "<html"} {
		n := len(prefix)
		if len(data) < n || !bytes.EqualFold(data[:n], []byte(prefix)) {
			continue
		}
		if len(data) == n || data[n] == '>' || data[n] == '/' || isASCIISpace(data[n]) {
			return true
		}
	}
	return false
}

func jsonWithoutBOM(body []byte) []byte {
	body = bytes.TrimSpace(body)
	return bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\ufeff")))
}

func isJSONPayload(body []byte) bool {
	trimmed := jsonWithoutBOM(body)
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && ojson.ValidBytes(trimmed)
}

func hasLeadingByte(body []byte, target byte) bool {
	i := 0
	for i < len(body) && isASCIISpace(body[i]) {
		i++
	}
	if len(body)-i >= 3 && body[i] == 0xef && body[i+1] == 0xbb && body[i+2] == 0xbf {
		i += 3
		for i < len(body) && isASCIISpace(body[i]) {
			i++
		}
	}
	return i < len(body) && body[i] == target
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\v' || b == '\f'
}

func jsonString(v ojson.Result) string {
	switch v.Type {
	case ojson.String, ojson.Number:
		return strings.ToValidUTF8(v.String(), "\uFFFD")
	default:
		return ""
	}
}

func programmeJSON(body []byte, format, key string) (ojson.Result, ojson.Result, error) {
	if len(body) > maxJSONBytes {
		return ojson.Result{}, ojson.Result{}, fmt.Errorf("%s EPG response exceeds 16 MiB", format)
	}
	body = jsonWithoutBOM(body)
	if !ojson.ValidBytes(body) {
		return ojson.Result{}, ojson.Result{}, fmt.Errorf("invalid %s EPG JSON", format)
	}
	doc := ojson.ParseBytes(body)
	items := doc.Get(key)
	if !doc.IsObject() || !items.IsArray() {
		return ojson.Result{}, ojson.Result{}, fmt.Errorf("%s EPG response is missing the %s array", format, key)
	}
	return doc, items, nil
}
