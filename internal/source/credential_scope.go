package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unsafe"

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
		if len(via) > 0 && sameOriginRedirect(req, via) {
			// net/http only carries req.Host across relative Location values, so
			// an absolute same-origin hop would bypass the caller's virtual-host
			// override. Restore it before the caller's hook observes the hop.
			restoreSameOriginHost(req, via[0])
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
		if len(via) > 0 && !sameOriginRedirect(req, via) {
			for k := range req.Header {
				if !IsCrossOriginSafeHeader(k) {
					delete(req.Header, k)
				}
			}
			if req.URL != nil {
				req.URL.User = nil
			}
			clearCrossOriginHost(req)
		}
		return nil
	}
	return &cp
}

// sameOriginRedirect reports whether req stays on the origin where the exchange
// started and every already-visited hop also stayed there.
func sameOriginRedirect(req *http.Request, via []*http.Request) bool {
	if len(via) == 0 || req == nil || req.URL == nil || via[0] == nil || via[0].URL == nil {
		return false
	}
	startOrigin := CanonicalOrigin(via[0].URL.String())
	if startOrigin == "" || CanonicalOrigin(req.URL.String()) != startOrigin {
		return false
	}
	for _, prev := range via[1:] {
		if prev == nil || prev.URL == nil || CanonicalOrigin(prev.URL.String()) != startOrigin {
			return false
		}
	}
	return true
}

// restoreSameOriginHost puts a caller Host override back on a verified
// same-origin redirect hop. net/http copies req.Host only when the Location is
// relative; an absolute same-origin Location arrives with the URL's host, which
// would send the origin's default virtual host instead of the configured one.
func restoreSameOriginHost(req *http.Request, initial *http.Request) {
	if req == nil || req.URL == nil || initial == nil || initial.URL == nil {
		return
	}
	if req.Host != "" || initial.Host == "" || strings.EqualFold(initial.Host, initial.URL.Host) {
		return
	}
	req.Host = initial.Host
}

// clearCrossOriginHost drops a caller-supplied Host override on a cross-origin
// redirect hop. net/http copies req.Host across any redirect whose Location is
// not absolute (including scheme-relative "//other.example/path"), which would
// send the original virtual host to the redirect target.
func clearCrossOriginHost(req *http.Request) {
	if req == nil {
		return
	}
	req.Host = ""
	for k := range req.Header {
		if strings.EqualFold(k, "Host") {
			delete(req.Header, k)
		}
	}
}

// ScrubURLError redacts userinfo, query strings, and provider credentials in the
// path of a *url.Error while preserving the underlying error for classification.
func ScrubURLError(err error) error {
	return scrubURLError(err)
}

func scrubURLError(err error) error {
	if err == nil {
		return nil
	}
	urls := make(map[string]string)
	collectErrorURLs(err, urls)
	if len(urls) == 0 {
		return err
	}
	redactions := make([]scrubbedURLRedaction, 0, len(urls))
	for from, to := range urls {
		redactions = append(redactions, scrubbedURLRedaction{from: from, to: to})
	}
	tree := errorTreeScrubber{urls: urls, text: scrubbedURLReplacer(redactions)}
	scrubbed, _ := tree.scrub(err)
	return scrubbed
}

// scrubbedURLRedaction records one URL whose textual form changed so wrapper
// messages that embed the original text can be rewritten as well.
type scrubbedURLRedaction struct {
	from string
	to   string
}

// scrubbedWrappedError keeps a wrapper's message (with embedded URLs redacted)
// and its unwrap chain, so errors.Is/errors.As still classify the scrubbed
// error exactly like the original. classifier is the original wrapper: it is
// consulted only for the wrapper's own Is and As classification. Unwrap
// exposes the scrubbed child.
type scrubbedWrappedError struct {
	msg        string
	err        error
	classifier error
}

func (e *scrubbedWrappedError) Error() string { return e.msg }
func (e *scrubbedWrappedError) Unwrap() error { return e.err }

func (e *scrubbedWrappedError) Is(target error) bool {
	if is, ok := e.classifier.(interface{ Is(error) bool }); ok {
		return is.Is(target)
	}
	return false
}

func (e *scrubbedWrappedError) As(target any) bool {
	if as, ok := e.classifier.(interface{ As(any) bool }); ok {
		return as.As(target)
	}
	return false
}

// scrubbedMultiWrappedError is the Unwrap() []error form of scrubbedWrappedError.
type scrubbedMultiWrappedError struct {
	msg        string
	errs       []error
	classifier error
}

func (e *scrubbedMultiWrappedError) Error() string   { return e.msg }
func (e *scrubbedMultiWrappedError) Unwrap() []error { return e.errs }

func (e *scrubbedMultiWrappedError) Is(target error) bool {
	if is, ok := e.classifier.(interface{ Is(error) bool }); ok {
		return is.Is(target)
	}
	return false
}

func (e *scrubbedMultiWrappedError) As(target any) bool {
	if as, ok := e.classifier.(interface{ As(any) bool }); ok {
		return as.As(target)
	}
	return false
}

// Collect URLs across all branches before rewriting any message. A wrapper can
// quote the URL from another branch, including a URL that extends a shorter
// one already present in its own child.
func collectErrorURLs(err error, urls map[string]string) {
	if uerr, ok := err.(*url.Error); ok && uerr != nil {
		if masked := redactURLForError(uerr.URL); masked != uerr.URL {
			urls[uerr.URL] = masked
		}
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, child := range wrapped.Unwrap() {
			collectErrorURLs(child, urls)
		}
	case interface{ Unwrap() error }:
		collectErrorURLs(wrapped.Unwrap(), urls)
	}
}

type errorTreeScrubber struct {
	urls map[string]string
	text *strings.Replacer
}

func (tree errorTreeScrubber) scrub(err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	if uerr, ok := err.(*url.Error); ok && uerr != nil {
		scrubbed := *uerr
		if masked, ok := tree.urls[uerr.URL]; ok {
			scrubbed.URL = masked
		}
		scrubbed.Op = tree.text.Replace(uerr.Op)
		inner, changed := tree.scrub(uerr.Err)
		if !changed && scrubbed.URL == uerr.URL && scrubbed.Op == uerr.Op {
			return err, false
		}
		scrubbed.Err = inner
		return &scrubbed, true
	}
	original := err.Error()
	msg := tree.text.Replace(original)
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children := multi.Unwrap()
		scrubbed := make([]error, len(children))
		changed := msg != original
		for i, child := range children {
			scrubbedChild, childChanged := tree.scrub(child)
			scrubbed[i] = scrubbedChild
			changed = changed || childChanged
		}
		if !changed {
			return err, false
		}
		return &scrubbedMultiWrappedError{msg: msg, errs: scrubbed, classifier: err}, true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		inner, changed := tree.scrub(wrapped.Unwrap())
		if !changed && msg == original {
			return err, false
		}
		if rebuilt := tree.rebuildWrapper(err); rebuilt != nil {
			return rebuilt, true
		}
		return &scrubbedWrappedError{msg: msg, err: inner, classifier: err}, true
	}
	if msg != original {
		return &scrubbedWrappedError{msg: msg, classifier: err}, true
	}
	return err, false
}

// rebuildWrapper returns a copy of wrapper with its own dynamic type and
// every error-bearing field replaced by its scrubbed form, so errors.As can
// still find the wrapper type after scrubbing. It returns nil when the wrapper
// cannot be rebuilt safely or when the copy still renders a redacted URL (for
// example a wrapper that formats a precomputed message string); the caller then
// falls back to scrubbedWrappedError, whose message is rewritten textually.
func (tree errorTreeScrubber) rebuildWrapper(wrapper error) error {
	value := reflect.ValueOf(wrapper)
	if !value.IsValid() {
		return nil
	}
	var fields reflect.Value
	var rebuiltError func() error
	switch value.Kind() {
	case reflect.Pointer:
		if value.IsNil() || value.Elem().Kind() != reflect.Struct {
			return nil
		}
		clone := reflect.New(value.Elem().Type())
		clone.Elem().Set(value.Elem())
		fields = clone.Elem()
		rebuiltError = func() error {
			rebuilt, _ := clone.Interface().(error)
			return rebuilt
		}
	case reflect.Struct:
		clone := reflect.New(value.Type()).Elem()
		clone.Set(value)
		fields = clone
		rebuiltError = func() error {
			rebuilt, _ := clone.Interface().(error)
			return rebuilt
		}
	default:
		return nil
	}
	replaced := false
	for i := 0; i < fields.NumField(); i++ {
		field := settableField(fields.Field(i))
		if !field.IsValid() || !field.CanInterface() {
			return nil
		}
		held, ok := field.Interface().(error)
		if !ok || held == nil {
			continue
		}
		scrubbed, changed := tree.scrub(held)
		if !changed {
			continue
		}
		scrubbedValue := reflect.ValueOf(scrubbed)
		if !scrubbedValue.Type().AssignableTo(field.Type()) {
			return nil
		}
		field.Set(scrubbedValue)
		replaced = true
	}
	if !replaced {
		return nil
	}
	rebuilt := rebuiltError()
	if rebuilt == nil {
		return nil
	}
	if msg := rebuilt.Error(); tree.text.Replace(msg) != msg {
		return nil
	}
	return rebuilt
}

// settableField returns a view of field that can be read and written even when
// the struct field is unexported. The view belongs to the caller's fresh copy,
// never to the original error value.
func settableField(field reflect.Value) reflect.Value {
	if !field.IsValid() || !field.CanAddr() {
		return reflect.Value{}
	}
	if field.CanSet() {
		return field
	}
	return reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
}

// scrubbedURLReplacer builds a single-pass replacer over every redacted URL.
// Longest patterns come first so an overlapping shorter URL can never rewrite a
// prefix of a longer one (joined errors commonly share a prefix: "?start=1" is a
// prefix of "?start=1&token=..."). Go-quoted forms are included because
// url.Error renders its URL with %q, where a literal quote appears escaped.
func scrubbedURLReplacer(redactions []scrubbedURLRedaction) *strings.Replacer {
	type replacerPair struct{ from, to string }
	pairs := make([]replacerPair, 0, len(redactions)*2)
	seen := make(map[string]struct{}, len(redactions)*2)
	for _, redaction := range redactions {
		if redaction.from == "" || redaction.from == redaction.to {
			continue
		}
		for _, candidate := range [2]replacerPair{
			{redaction.from, redaction.to},
			{strconv.Quote(redaction.from), strconv.Quote(redaction.to)},
		} {
			if _, duplicate := seen[candidate.from]; duplicate {
				continue
			}
			seen[candidate.from] = struct{}{}
			pairs = append(pairs, candidate)
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		return len(pairs[i].from) > len(pairs[j].from)
	})
	args := make([]string, 0, len(pairs)*2)
	for _, pair := range pairs {
		args = append(args, pair.from, pair.to)
	}
	return strings.NewReplacer(args...)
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
	end := len(segments)
	for end > 0 && segments[end-1] == "" {
		end--
	}

	// Locate markers by suffix length because panel paths and credentials
	// can themselves contain segments named after the routes.
	stream, shift := end-4, end-6
	streamRoute := false
	if stream >= 1 {
		marker, _ := url.PathUnescape(segments[stream])
		switch strings.ToLower(marker) {
		case "live", "movie", "series":
			streamRoute = true
		}
	}
	if shift >= 1 {
		marker, _ := url.PathUnescape(segments[shift])
		if strings.EqualFold(marker, "timeshift") {
			// When both markers are present, check the timeshift window before
			// treating a panel prefix as a second credential-bearing route.
			duration, durErr := strconv.ParseUint(segments[shift+3], 10, 64)
			start, _ := url.PathUnescape(segments[shift+4])
			_, timeErr := time.Parse("2006-01-02:15-04", start)
			_, unixErr := strconv.ParseUint(start, 10, 64)
			if !streamRoute || (durErr == nil && duration > 0 && (timeErr == nil || unixErr == nil)) {
				segments[shift+1], segments[shift+2] = "REDACTED", "REDACTED"
				if !streamRoute {
					return strings.Join(segments, "/")
				}
			}
		}
	}
	if streamRoute {
		segments[stream+1], segments[stream+2] = "REDACTED", "REDACTED"
		return strings.Join(segments, "/")
	}
	// Older provider URLs may carry additional path segments after the credentials.
	changed := false
	for i := 1; i+2 < end; i++ {
		segment, _ := url.PathUnescape(segments[i])
		if strings.EqualFold(segment, "live") || strings.EqualFold(segment, "timeshift") ||
			strings.EqualFold(segment, "movie") || strings.EqualFold(segment, "series") {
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

// maxProxyPlaylistBytes bounds the body the proxy buffers to validate and
// rewrite an HLS playlist. The same budget caps how much leading BOM,
// whitespace, or unfinished signature the sniff may consume before it has to
// decide that the body cannot be a playlist.
const maxProxyPlaylistBytes = 8 << 20

// maxProxyXMLPreambleBytes bounds the extra prefix buffered to classify a DASH
// manifest whose XML declaration, comments, or DOCTYPE precede the root. It
// matches the relay's plaintext DASH preamble budget.
const maxProxyXMLPreambleBytes = 256 << 10

// maxSniffBudgetProbes bounds how many zero-byte reads the sniff tolerates at
// the playlist budget while it waits for the byte that decides whether the body
// ends exactly at the cap or continues past it.
const maxSniffBudgetProbes = 8

// errPlaylistSniffInconclusive reports that the playlist sniff consumed its
// whole budget without a decisive byte. The body must fail closed instead of
// streaming a leading prelude past a manifest signature that follows it.
var errPlaylistSniffInconclusive = errors.New("source: playlist sniff budget exhausted before classification")

// playlistSniffBOM is the optional UTF-8 byte order mark a playlist body may
// carry before its first token.
var playlistSniffBOM = []byte("\xef\xbb\xbf")

// readPlaylistSniffPrefix reads the body prefix used to classify a playlist
// signature. It feeds every read directly into the shared incremental
// netx.HLSPrefixScanner, which examines each byte exactly once and buffers at
// most a partial UTF-8 rune across read boundaries, so classification is
// linear and independent of how the body is fragmented. Reads stop at a
// decisive byte, at EOF, after any other read error, or when
// maxProxyPlaylistBytes has been buffered and one probed byte shows the body
// continues past the budget, which lets the caller fail closed. A body that
// ends exactly at the budget is decided as if the final read had delivered EOF.
// The caller receives every consumed byte so the prefix can be forwarded or
// validated with the rest of the body.
func readPlaylistSniffPrefix(r io.Reader, initial []byte, minBytes int) ([]byte, bool, netx.HLSPrefixState, error) {
	var scanner netx.HLSPrefixScanner
	total, err := readInitialPrefix(r, initial, minBytes)
	state := scanner.Feed(initial[:total])
	if err != nil {
		return initial[:total], errors.Is(err, io.EOF), scanner.Finish(), err
	}
	buf := initial
	for state == netx.HLSPrefixNeedMore {
		if total == len(buf) {
			if len(buf) >= maxProxyPlaylistBytes {
				// The sniff budget is full while the prefix is still only a
				// prelude or a signature awaiting its terminator. A body that
				// ends exactly here can still be a valid manifest, while a body
				// with even one more byte exceeds the budget and must fail
				// closed. Probe that one byte instead of growing past the cap:
				// when the final data read returned (n, nil), the zero-byte EOF
				// read would otherwise never happen, and a complete signature at
				// the cap would be misreported as inconclusive.
				var extra [1]byte
				for attempt := 0; attempt < maxSniffBudgetProbes; attempt++ {
					n, readErr := r.Read(extra[:])
					if n > 0 {
						// The body continues past the playlist budget, so its
						// classification cannot be verified within it.
						return buf[:total], false, state, errPlaylistSniffInconclusive
					}
					if readErr != nil {
						// A clean EOF at the cap decides the prefix with the
						// scanner, exactly as if the last data read had
						// delivered io.EOF itself.
						return buf[:total], errors.Is(readErr, io.EOF), scanner.Finish(), readErr
					}
				}
				return buf[:total], false, state, errPlaylistSniffInconclusive
			}
			grown := make([]byte, min(2*len(buf), maxProxyPlaylistBytes))
			copy(grown, buf[:total])
			buf = grown
		}
		n, readErr := r.Read(buf[total:])
		state = scanner.Feed(buf[total : total+n])
		total += n
		if readErr != nil {
			return buf[:total], errors.Is(readErr, io.EOF), scanner.Finish(), readErr
		}
	}
	// The HLS scanner rules out a playlist at the first non-signature byte, but
	// an XML preamble is not decisive there: a DASH manifest can begin with an
	// XML declaration, one or more comments, a DOCTYPE, or a namespace-prefixed
	// root (<dash:MPD>). A read boundary that delivers only "<" (even after a
	// long whitespace prelude flushed in an earlier chunk) must not end the
	// sniff before the root is classified. An SDP version line can span reads
	// in the same way, so continue within the preamble budget for either format.
	emptyReads := 0
	for unsupportedManifestPrefixIncomplete(buf[:total]) {
		if total >= maxProxyXMLPreambleBytes {
			return buf[:total], false, state, errPlaylistSniffInconclusive
		}
		if total == len(buf) {
			grown := make([]byte, min(2*len(buf), maxProxyXMLPreambleBytes))
			copy(grown, buf[:total])
			buf = grown
		}
		n, readErr := r.Read(buf[total:min(len(buf), maxProxyXMLPreambleBytes)])
		total += n
		if readErr != nil {
			return buf[:total], errors.Is(readErr, io.EOF), scanner.Finish(), readErr
		}
		if n > 0 {
			emptyReads = 0
			continue
		}
		// A reader that neither produces bytes nor fails must not hang the
		// sniff; the consumed prefix is still classified by the caller.
		if emptyReads++; emptyReads >= maxSniffBudgetProbes {
			break
		}
	}
	return buf[:total], false, state, nil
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

// canSniffPlaylist reports whether an upstream body may start a representation
// and can therefore carry a playlist signature. This includes a 206: Content-Range is untrusted, origin-supplied
// metadata, so a manifest body must never skip rewriting and URI validation just
// because the origin claims to answer with a mid-representation slice. A genuine
// mid-stream 206 whose bytes are ordinary media still streams through with its
// status and Content-Range intact.
func canSniffPlaylist(statusCode int) bool {
	return statusCode < http.StatusMultipleChoices && responseBodyMayBeForwarded(statusCode)
}

func proxyPartialResponse(resp *http.Response) bool {
	size, err := completeResponseRangeSize(resp.Header.Values("Content-Range"))
	return resp.StatusCode == http.StatusPartialContent || err != nil ||
		(size > 0 && resp.ContentLength >= 0 && resp.ContentLength != size)
}

// trimPlaylistSniffPrefix removes the optional UTF-8 BOM and the leading
// Unicode whitespace that a media body may carry before its first token. It
// accepts the same prelude grammar as netx.HLSPrefixScanner: whitespace, then
// an optional BOM, then whitespace, so the full-body validation of a retried
// manifest agrees with the incremental sniff.
func trimPlaylistSniffPrefix(b []byte) []byte {
	b = bytes.TrimLeftFunc(b, unicode.IsSpace)
	b = bytes.TrimPrefix(b, playlistSniffBOM)
	return bytes.TrimLeftFunc(b, unicode.IsSpace)
}

// hasHLSPlaylistHeaderLine reports whether b begins with a complete "#EXTM3U"
// header line after an optional UTF-8 BOM and leading whitespace. Only optional
// horizontal whitespace may follow the token before the line terminator; an
// extended token ("#EXTM3Ujunk") or trailing junk ("#EXTM3U junk") is not a
// manifest signature.
func hasHLSPlaylistHeaderLine(b []byte) bool {
	return netx.HasExtendedM3UHeader(trimPlaylistSniffPrefix(b), true)
}

// trimHTTPOWS trims only the optional whitespace (SP / HTAB) that RFC 9110
// §5.6.3 allows around a field value. Other Unicode spaces such as NBSP are
// malformed there and must not be normalized away.
func trimHTTPOWS(s string) string {
	return strings.Trim(s, " \t")
}

// cutASCIIDecimal consumes a non-empty run of ASCII digits at the start of s.
// It reports false for an empty run, a non-digit prefix, or a value that
// overflows uint64, so callers treat all three as malformed input.
func cutASCIIDecimal(s string) (value uint64, rest string, ok bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		digit := uint64(s[i] - '0')
		if value > (math.MaxUint64-digit)/10 {
			return 0, "", false
		}
		value = value*10 + digit
		i++
	}
	if i == 0 {
		return 0, "", false
	}
	return value, s[i:], true
}

// contentRangeHasNonZeroStart reports whether values is exactly one strictly
// valid RFC 9110 Content-Range ("bytes first-last/complete", where complete may
// be "*") whose first byte is not zero. Missing, repeated, empty, malformed,
// unsatisfied ("bytes */N") and zero-starting values all return false, so the
// body remains a playlist sniffing candidate instead of being trusted as
// mid-representation.
func contentRangeHasNonZeroStart(values []string) bool {
	first, ok := contentRangeStart(values)
	return ok && first > 0
}

func contentRangeStart(values []string) (uint64, bool) {
	start, _, _, _, _, ok := parseContentRange(values)
	return start, ok
}

// parseContentRange parses a single RFC 9110 byte Content-Range
// ("bytes first-last/complete" where complete is digits > last or "*").
// It returns start, end (inclusive), spanLen (end-start+1), total (valid when
// hasTotal is true), and ok.
func parseContentRange(values []string) (start, end uint64, spanLen int64, total uint64, hasTotal bool, ok bool) {
	// Missing or repeated Content-Range fields have no trustworthy offset.
	if len(values) != 1 {
		return 0, 0, 0, 0, false, false
	}
	const unit = "bytes "
	s := trimHTTPOWS(values[0])
	if len(s) <= len(unit) || !strings.EqualFold(s[:len(unit)], unit) {
		return 0, 0, 0, 0, false, false
	}
	first, rest, ok := cutASCIIDecimal(s[len(unit):])
	if !ok || rest == "" || rest[0] != '-' {
		return 0, 0, 0, 0, false, false
	}
	last, rest, ok := cutASCIIDecimal(rest[1:])
	if !ok || rest == "" || rest[0] != '/' || last < first {
		return 0, 0, 0, 0, false, false
	}
	if complete := rest[1:]; complete != "*" {
		parsedTotal, tail, ok := cutASCIIDecimal(complete)
		if !ok || tail != "" || parsedTotal <= last {
			return 0, 0, 0, 0, false, false
		}
		total = parsedTotal
		hasTotal = true
	}
	diff := last - first
	if diff >= uint64(math.MaxInt64) {
		return 0, 0, 0, 0, false, false
	}
	return first, last, int64(diff + 1), total, hasTotal, true
}

// isByteZeroRangeHeader reports whether hdr is a Range request for bytes from
// offset zero ("bytes=0-", "bytes=00-1023", ...). Only such a range is retried
// without Range when the origin rejects it with 416.
func isByteZeroRangeHeader(hdr string) bool {
	const prefix = "bytes="
	s := strings.TrimSpace(hdr)
	if len(s) <= len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return false
	}
	first, rest, ok := cutASCIIDecimal(strings.TrimSpace(s[len(prefix):]))
	if !ok || rest == "" || rest[0] != '-' {
		return false
	}
	return first == 0
}

// byteZeroRangeRejected reports whether resp is a 416 to a Range request that
// started at byte zero. Such a response is retried without Range, so it must not
// be decoded or otherwise processed as the representation.
func byteZeroRangeRejected(resp *http.Response) bool {
	if resp == nil || resp.StatusCode != http.StatusRequestedRangeNotSatisfiable || resp.Request == nil {
		return false
	}
	return isByteZeroRangeHeader(resp.Request.Header.Get("Range"))
}

// writeBodylessProxyResponse mirrors a bodyless status that the proxy supports
// (RFC 9110 §6.4.1: 204, 205 and 304) without copying one byte of the upstream
// body. Go's net/http only enforces bodyless framing for 204 and 304, so a 205
// body would otherwise be streamed to the player. Informational 1xx responses
// are not mirrorable here: they are interim, and a 101 protocol switch cannot be
// completed without forwarding the upgrade, so writeIfBodyless rejects them
// before this point. A 204, 205 or 304 response forwards no Content-Length,
// Content-Encoding or Transfer-Encoding: a body framer on a response without
// content would describe bytes that never arrive or invite the player to read a
// body that does not exist. A 304 may keep representation metadata, but still no
// body framer.
func writeBodylessProxyResponse(w http.ResponseWriter, resp *http.Response, head bool) {
	copyProxyHeaders(w, resp, "Content-Type")
	if !head {
		copyProxyHeaders(w, resp, "Content-Range", "Accept-Ranges")
	}
	if resp.StatusCode == http.StatusNotModified {
		// A 304 carries representation metadata (RFC 9110 §15.4.5) but still no
		// content, so only metadata headers are mirrored alongside it.
		copyProxyHeaders(w, resp, "Cache-Control", "Expires", "Vary", "Content-Location")
		if !head {
			copyProxyHeaders(w, resp, "ETag", "Last-Modified")
		}
		for _, encoding := range resp.Header.Values("Content-Encoding") {
			w.Header().Add("Content-Encoding", encoding)
		}
	}
	if resp.StatusCode == http.StatusResetContent {
		// RFC 9110 §15.3.6: a 205 response is terminated by the end of its
		// header section. Go's net/http instead auto-frames a bodyless 205 as
		// "Content-Length: 0", and hiding only that header makes it fall back
		// to chunked framing. A nil Content-Length entry opts out of the
		// automatic framing, and an identity Transfer-Encoding makes net/http
		// end the message at the header section and close the connection.
		w.Header()["Content-Length"] = nil
		w.Header().Set("Transfer-Encoding", "identity")
	}
	w.WriteHeader(resp.StatusCode)
}

// responseBodyMayBeForwarded reports whether an upstream status can carry a body
// the proxy may stream. Interim responses, 204, 205 and 304 never have one
// (RFC 9110 §6.4.1), so only a status that can be body-bearing is subject to the
// content checks that protect the player.
func responseBodyMayBeForwarded(statusCode int) bool {
	if statusCode < 200 {
		return false
	}
	switch statusCode {
	case http.StatusNoContent, http.StatusResetContent, http.StatusNotModified:
		return false
	}
	return true
}

// writeIfBodyless mirrors a supported bodyless response and reports whether it
// handled one. Every path that can replace resp consults it before touching a
// body: an unranged playlist retry may answer 205 (or another bodyless status),
// and such a response must never reach the sniffing or streaming code.
// Informational 1xx responses (including 100 Continue and a 101 Switching
// Protocols) fail closed with 502: mirroring a 1xx downstream would announce a
// protocol switch or interim state whose upgrade headers and protocol the proxy
// never forwards.
func writeIfBodyless(w http.ResponseWriter, resp *http.Response, head bool) bool {
	if netx.IsInformationalStatus(resp.StatusCode) {
		http.Error(w, "upstream returned unsupported informational status", http.StatusBadGateway)
		return true
	}
	if responseBodyMayBeForwarded(resp.StatusCode) {
		return false
	}
	writeBodylessProxyResponse(w, resp, head)
	return true
}

// writeProxyStatus handles bodyless statuses and sanitizes non-success bodies
// before playlist inspection, including errors from LL-HLS blocking reloads.
func writeProxyStatus(w http.ResponseWriter, resp *http.Response, head bool) bool {
	if writeIfBodyless(w, resp, head) {
		return true
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		copyProxyHeaders(w, resp, "Retry-After")
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && !head {
			copyProxyHeaders(w, resp, "Content-Range")
		}
		http.Error(w, "upstream media request failed", resp.StatusCode)
		return true
	}
	return false
}

func copyProxyHeaders(w http.ResponseWriter, resp *http.Response, names ...string) {
	for _, name := range names {
		if value := resp.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
}

func isKnownPlaylistPath(path string) bool {
	path = strings.ToLower(path)
	return strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".m3u")
}

// xmlManifestPrefixState classifies a body prefix against the XML preamble a
// DASH manifest may carry.
type xmlManifestPrefixState uint8

const (
	// xmlManifestPrefixNo reports that the prefix cannot begin a DASH manifest.
	xmlManifestPrefixNo xmlManifestPrefixState = iota
	// xmlManifestPrefixYes reports an MPD root element, allowing an optional
	// BOM, whitespace, an XML declaration, processing instructions, comments, a
	// DOCTYPE, and a namespace prefix on the root name.
	xmlManifestPrefixYes
	// xmlManifestPrefixIncomplete reports that more bytes are needed before the
	// root can be classified.
	xmlManifestPrefixIncomplete
)

// classifyXMLManifestPrefix inspects a body prefix for a DASH MPD root element.
// A manifest may precede its root with an XML declaration, comments, a DOCTYPE
// with an internal subset, or a namespace-prefixed root (<dash:MPD>), none of
// which the HLS signature scanner recognizes: it rules out a playlist at the
// first byte of the XML preamble. A still-open construct reports incomplete so
// the caller keeps reading instead of streaming a manifest it never saw.
func classifyXMLManifestPrefix(prefix []byte) xmlManifestPrefixState {
	rest := bytes.TrimSpace(bytes.TrimPrefix(prefix, playlistSniffBOM))
	for {
		if len(rest) == 0 {
			return xmlManifestPrefixIncomplete
		}
		if rest[0] != '<' {
			return xmlManifestPrefixNo
		}
		if len(rest) < 2 {
			return xmlManifestPrefixIncomplete
		}
		switch rest[1] {
		case '?':
			end := bytes.Index(rest[2:], []byte("?>"))
			if end < 0 {
				return xmlManifestPrefixIncomplete
			}
			rest = bytes.TrimSpace(rest[2+end+2:])
		case '!':
			if len(rest) < 3 {
				return xmlManifestPrefixIncomplete
			}
			if rest[2] == '-' {
				if len(rest) < 4 {
					return xmlManifestPrefixIncomplete
				}
				if rest[3] != '-' {
					return xmlManifestPrefixNo
				}
				end := bytes.Index(rest[4:], []byte("-->"))
				if end < 0 {
					return xmlManifestPrefixIncomplete
				}
				rest = bytes.TrimSpace(rest[4+end+3:])
				continue
			}
			const doctype = "<!DOCTYPE"
			if len(rest) < len(doctype) {
				if bytes.HasPrefix([]byte(doctype), rest) {
					return xmlManifestPrefixIncomplete
				}
				return xmlManifestPrefixNo
			}
			if !bytes.HasPrefix(rest, []byte(doctype)) {
				return xmlManifestPrefixNo
			}
			if len(rest) == len(doctype) {
				return xmlManifestPrefixIncomplete
			}
			if !isXMLManifestSpace(rest[len(doctype)]) {
				return xmlManifestPrefixNo
			}
			next, closed := skipXMLDoctypePrefix(rest[len(doctype):])
			if !closed {
				return xmlManifestPrefixIncomplete
			}
			rest = bytes.TrimSpace(next)
		default:
			i := 1
			for i < len(rest) && isXMLManifestNameByte(rest[i]) {
				i++
			}
			if i == len(rest) {
				// The buffer ends inside the root name. A complete "MPD" local
				// name already identifies the manifest (as the byte-prefix
				// classifier always did); everything else needs more bytes.
				if string(xmlManifestLocalName(rest[1:i])) == "MPD" {
					return xmlManifestPrefixYes
				}
				return xmlManifestPrefixIncomplete
			}
			if string(xmlManifestLocalName(rest[1:i])) == "MPD" {
				return xmlManifestPrefixYes
			}
			return xmlManifestPrefixNo
		}
	}
}

func xmlManifestLocalName(name []byte) []byte {
	if colon := bytes.LastIndexByte(name, ':'); colon >= 0 {
		return name[colon+1:]
	}
	return name
}

func isXMLManifestSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// isXMLManifestNameByte reports whether c may continue an XML element name. A
// non-ASCII byte is accepted so a Unicode namespace prefix is not misread as a
// decisive delimiter; a control byte rules the name out immediately.
func isXMLManifestNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '_' || c == '.' || c == '-' || c == ':' || c >= 0x80
}

// skipXMLDoctypePrefix consumes a DOCTYPE declaration up to and including its
// closing '>' outside quoted values and an optional internal subset. b starts
// immediately after "<!DOCTYPE". It reports false while the declaration is
// still open, so the caller can keep reading.
func skipXMLDoctypePrefix(b []byte) ([]byte, bool) {
	var quote byte
	bracketDepth := 0
	for i := 0; i < len(b); i++ {
		c := b[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if bracketDepth > 0 && bytes.HasPrefix(b[i:], []byte("<!--")) {
			end := bytes.Index(b[i+4:], []byte("-->"))
			if end < 0 {
				return nil, false
			}
			i += 4 + end + 2
			continue
		}
		if bracketDepth > 0 && bytes.HasPrefix(b[i:], []byte("<?")) {
			end := bytes.Index(b[i+2:], []byte("?>"))
			if end < 0 {
				return nil, false
			}
			i += 2 + end + 1
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case '>':
			if bracketDepth == 0 {
				return b[i+1:], true
			}
		}
	}
	return nil, false
}

func sdpPrefixIncomplete(prefix []byte) bool {
	switch string(trimPlaylistSniffPrefix(prefix)) {
	case "v", "v=", "v=0":
		return true
	}
	return false
}

func unsupportedManifestPrefixIncomplete(prefix []byte) bool {
	return classifyXMLManifestPrefix(prefix) == xmlManifestPrefixIncomplete || sdpPrefixIncomplete(prefix)
}

// unsupportedSameOriginManifest reports whether the upstream response is a
// manifest format this loopback proxy cannot rewrite. Streaming a DASH manifest
// or an SDP session description raw would hand the player unproxied media URLs
// that skip credential scoping and the restricted-destination policy, so those
// formats fail closed. The prefix is the decoded body sample the playlist sniff
// already gathered; it is only inspected when the body was actually decoded.
func unsupportedSameOriginManifest(paths []string, contentType string, prefix []byte) bool {
	for _, p := range paths {
		switch strings.ToLower(path.Ext(p)) {
		case ".mpd", ".sdp":
			return true
		}
	}
	switch netx.HTTPMediaType(contentType) {
	case "application/dash+xml", "application/sdp":
		return true
	}
	p := trimPlaylistSniffPrefix(prefix)
	// Media segments never start with an XML declaration. Any XML document
	// reaching a player through this proxy is a manifest it cannot rewrite.
	if bytes.HasPrefix(p, []byte("<?xml")) {
		return true
	}
	// A DASH manifest may hide its root behind comments, a DOCTYPE, or a
	// namespace prefix; classify the whole preamble, not just the first tag.
	if classifyXMLManifestPrefix(prefix) == xmlManifestPrefixYes {
		return true
	}
	// SDP always begins with its version line "v=0".
	return len(p) > len("v=0") && bytes.HasPrefix(p, []byte("v=0")) &&
		(p[3] == '\r' || p[3] == '\n')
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
	base        *originScopedProxyJar
	startOrigin string
	leftOrigin  *atomic.Bool
}

func (h *hopScopedProxyJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if h == nil || h.base == nil || (h.leftOrigin != nil && h.leftOrigin.Load() && u != nil && CanonicalOrigin(u.String()) == h.startOrigin) {
		return
	}
	h.base.SetCookies(u, cookies)
}

func (h *hopScopedProxyJar) Cookies(u *url.URL) []*http.Cookie {
	if h == nil || h.base == nil || (h.leftOrigin != nil && h.leftOrigin.Load() && u != nil && CanonicalOrigin(u.String()) == h.startOrigin) {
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
// deliberately configured loopback proxy that the user chose. altProto holds the URL-scheme
// handlers the caller registered with Transport.RegisterProtocol: the guard dispatches them
// itself, with net/http's precedence, so they run before any proxy decision.
type restrictedDialTransport struct {
	policy        func(*http.Request) (*url.URL, error)
	direct        http.RoundTripper
	proxied       http.RoundTripper
	altProto      map[string]http.RoundTripper
	externalHTTP2 ExternalHTTP2Config
	closers       []func()
}

type selectedMediaProxyKey struct{}

// proxyRouteMemo pins the first routing decision of one request. A
// *retryingRoundTripper above a *restrictedDialTransport re-enters the guard for
// every retry attempt; without a memo each attempt would call the proxy policy
// again, so a stateful policy could answer "proxy" on the first attempt and
// "direct" on the second, silently switching routes mid-request. The memo is
// attached to the request context before the retry loop, travels along with
// every clone, and records both a proxy URL and a nil (direct) decision.
type proxyRouteMemo struct {
	once  sync.Once
	proxy *url.URL
	err   error
}

type proxyRouteMemoKey struct{}

// withProxyRouteMemo attaches a fresh routing memo to req unless it already
// carries one, so nested retriers still share a single decision.
func withProxyRouteMemo(req *http.Request) *http.Request {
	if req.Context().Value(proxyRouteMemoKey{}) != nil {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), proxyRouteMemoKey{}, &proxyRouteMemo{}))
}

// proxyRouteMemoFrom returns the request's routing memo, or nil when no retry
// layer pinned one.
func proxyRouteMemoFrom(req *http.Request) *proxyRouteMemo {
	memo, _ := req.Context().Value(proxyRouteMemoKey{}).(*proxyRouteMemo)
	return memo
}

// decide returns the request's pinned route, evaluating policy only on the first
// caller. A nil memo means there is no retry layer to share with, so policy is
// consulted directly.
func (m *proxyRouteMemo) decide(req *http.Request, policy func(*http.Request) (*url.URL, error)) (*url.URL, error) {
	if m == nil {
		return policy(req)
	}
	m.once.Do(func() {
		if policy != nil {
			m.proxy, m.err = policy(req)
		}
	})
	return m.proxy, m.err
}

// selectedProxyFromContext returns the proxy URL that restrictedDialTransport's
// policy chose for the current request and pinned into its context. The proxied
// transport reads that selection instead of calling the policy a second time, so
// a stateful or time-varying policy is evaluated exactly once and can never
// return nil on the second call and take an unguarded direct dial.
func selectedProxyFromContext(req *http.Request) (*url.URL, error) {
	proxy, _ := req.Context().Value(selectedMediaProxyKey{}).(*url.URL)
	return proxy, nil
}

// ResolveProxyRoute returns the forward-proxy route for req. A request that
// already carries the routing memo attached by *retryingRoundTripper keeps the
// route pinned for its first attempt; without a memo (no retry layer above)
// policy is consulted directly. Guards below a retry layer call this instead of
// their policy so every retry attempt keeps the route chosen for the first
// attempt, even when the policy is stateful or time-varying.
func ResolveProxyRoute(req *http.Request, policy func(*http.Request) (*url.URL, error)) (*url.URL, error) {
	return proxyRouteMemoFrom(req).decide(req, policy)
}

func (rt *restrictedDialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || isRestrictedMediaTarget(req.URL.Hostname()) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errRestrictedMediaDial
	}
	// net/http validates the request and dispatches a caller-registered
	// URL-scheme handler before it consults Transport.Proxy, so a handler that
	// answers the request must not be shadowed by a proxy-policy error, and a
	// malformed header or trailer must be rejected before any caller handler
	// sees it. The external HTTP/2 configuration with a caller-provided
	// ClientConnPool takes the same precedence net/http gives it over altProto.
	// direct and proxied are built with CloneHTTPTransportWithoutCallerProtocols,
	// so a handler that returns http.ErrSkipAltProtocol runs once here and never
	// again underneath.
	if len(rt.altProto) > 0 || rt.externalHTTP2 != nil {
		if err := ValidateRequestForAltProtocol(req); err != nil {
			return nil, err
		}
		if altRT := CallerProtocolRoundTripper(rt.altProto, rt.externalHTTP2, req); altRT != nil {
			resp, nextReq, skipped, err := DispatchCallerProtocol(req, altRT)
			if !skipped {
				return resp, err
			}
			req = nextReq
		}
	}
	if rt.policy != nil {
		proxy, err := ResolveProxyRoute(req, rt.policy)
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
// the original transport's HTTP/2 defaults. Protocol handlers registered through
// Transport.RegisterProtocol are taken over by the guard itself: it dispatches
// them before any proxy decision, exactly where net/http would, and both guarded
// halves are built without them so a skipping handler runs once. A registered
// "http"/"https" handler therefore keeps answering its scheme while direct dials
// behind it stay guarded. Clients whose underlying transport has no accessible
// dialer are returned as supplied.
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
	// The guard owns the caller-registered handlers and the external HTTP/2
	// configuration: it dispatches them before the proxy decision, the same
	// place net/http would, and the guarded halves are built without them so a
	// handler that returns http.ErrSkipAltProtocol is invoked exactly once.
	altProto := CallerRegisteredProtocols(tr)
	externalHTTP2 := CallerExternalHTTP2Config(tr)
	direct := CloneHTTPTransportWithoutCallerProtocols(tr)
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
	proxied := CloneHTTPTransportWithoutCallerProtocols(tr)
	proxied.Proxy = selectedProxyFromContext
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
		policy:        tr.Proxy,
		direct:        wrap(direct),
		proxied:       wrap(proxied),
		altProto:      altProto,
		externalHTTP2: externalHTTP2,
		closers:       []func(){direct.CloseIdleConnections, proxied.CloseIdleConnections},
	}
	return &cloned
}

// suppressProxyUserAgent writes the canonical "send no User-Agent" sentinel
// into req.Header. net/http only substitutes its default agent when the field
// is absent, and both its HTTP/1 writer and its HTTP/2 encoder omit an empty
// User-Agent value, so this entry keeps the agent off the wire entirely.
func suppressProxyUserAgent(header http.Header) {
	header["User-Agent"] = []string{""}
}

func sameOriginClientWithJar(base *http.Client, jar *originScopedProxyJar, initial *url.URL) *http.Client {
	return sameOriginClientWithJarSuppressingHopFields(base, jar, initial, initial, false, false)
}

// sameOriginClientWithJarSuppressingHopFields enforces the same-origin
// redirect policy and keeps suppressed hop fields off every hop.
func sameOriginClientWithJarSuppressingHopFields(base *http.Client, jar *originScopedProxyJar, initial, requestURL *url.URL, suppressUserAgent, suppressReferer bool) *http.Client {
	cp := *base
	origCheck := base.CheckRedirect
	var leftOrigin atomic.Bool
	if jar != nil {
		cp.Jar = &hopScopedProxyJar{base: jar, startOrigin: CanonicalOrigin(requestURL.String()), leftOrigin: &leftOrigin}
	}
	initialRestricted := IsRestrictedMediaHost(initial.Hostname())
	allowed := func(u *url.URL) bool {
		return u != nil && (u.Scheme == "http" || u.Scheme == "https") && NormalizeMediaHost(u.Hostname()) != "" &&
			(initialRestricted || !isRestrictedMediaHost(u.Hostname()))
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) (err error) {
		defer func() {
			// net/http typically drains small redirect bodies even when
			// CheckRedirect rejects the hop. Skip the potentially blocking read.
			if prev := req.Response; prev != nil && err != http.ErrUseLastResponse {
				_ = prev.Body.Close()
				prev.Body = http.NoBody
			}
		}()
		if !allowed(req.URL) {
			return errRestrictedMediaRedirect
		}
		if len(via) > 0 && sameOriginRedirect(req, via) {
			// Restore a virtual-host override before the caller's hook runs:
			// net/http drops req.Host on absolute redirects.
			restoreSameOriginHost(req, via[0])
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
		if len(via) > 0 && !sameOriginRedirect(req, via) {
			leftOrigin.Store(true)
			for k := range req.Header {
				if !IsCrossOriginSafeHeader(k) {
					delete(req.Header, k)
				}
			}
			if req.URL != nil {
				req.URL.User = nil
			}
			clearCrossOriginHost(req)
		}
		if suppressUserAgent {
			// net/http copies the initial request's headers onto every redirect
			// hop, but a caller-installed CheckRedirect runs first and may
			// rewrite them. Restore the sentinel so a suppressed agent stays
			// off the wire on this hop too.
			if req.Header == nil {
				req.Header = make(http.Header)
			}
			suppressProxyUserAgent(req.Header)
		}
		if suppressReferer {
			// net/http copies the initial request's headers and then fills in a
			// Referer synthesized from the previous hop's URL before this hook
			// runs. Delete every spelling afterwards so a suppressed Referer
			// stays off the wire on same-origin redirects too.
			for k := range req.Header {
				if strings.EqualFold(k, "Referer") {
					delete(req.Header, k)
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

func rewriteSameOriginProxyPlaylist(text string, baseURL *url.URL, inherited HLSVariables, allowed *HLSProxyTargets, initialRestricted bool, owner ...string) (string, error) {
	ownerToken := ""
	if len(owner) != 0 {
		ownerToken = owner[0]
	}
	return rewriteSameOriginProxyPlaylistWithFetchSeq(text, baseURL, inherited, allowed, initialRestricted, ownerToken, 0)
}

func rewriteSameOriginProxyPlaylistWithFetchSeq(text string, baseURL *url.URL, inherited HLSVariables, allowed *HLSProxyTargets, initialRestricted bool, owner string, fetchSeq uint64) (string, error) {
	batch := allowed.NewBatch()
	defer batch.Abort()
	batch.owner = owner
	batch.fetchSeq = fetchSeq
	rewritten, err := rewriteProxyHLSPlaylist(text, baseURL, inherited, MaxExpandedHLSPlaylistBytes, &batch.window, func(absURL, ext string, vars HLSVariables, kind hlsResourceType, role hlsReferenceRole) (string, error) {
		if !initialRestricted && publicPlaylistURIDisallowed(absURL) {
			return "", ErrHLSDisallowedURI
		}
		token, err := batch.registerReference(absURL, vars, kind, role)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("/p/%s%s", token, ext), nil
	})
	if err != nil {
		return "", err
	}
	if err := batch.Commit(); err != nil {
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
	clone := CloneHTTPTransport(transport)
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
	UserAgent string
	// SuppressUserAgent sends no User-Agent field on proxied upstream requests
	// at all, including redirect hops. A hop whose User-Agent a Connection
	// header nominated as hop-by-hop must carry none: merely clearing
	// UserAgent would make the proxy substitute DefaultUserAgent, and leaving
	// the field absent would let net/http write its own default agent.
	SuppressUserAgent bool
	// SuppressReferer sends no Referer field on proxied upstream requests at
	// all, including redirect hops. Merely clearing Referer is not enough:
	// net/http synthesizes one from the previous hop's URL on a same-origin
	// redirect after the initial headers were copied, so the proxy deletes
	// every spelling again in the redirect hook.
	SuppressReferer    bool
	Referer            string
	Headers            map[string]string
	ProxyURL           string
	DisableSystemProxy bool
}

// ValidateHeaders rejects malformed HTTP headers before a proxy or subprocess starts.
func (opts SameOriginProxyOptions) ValidateHeaders() error {
	// A suppressed User-Agent is never sent, so its value cannot inject a field.
	if !opts.SuppressUserAgent && !httpguts.ValidHeaderFieldValue(opts.UserAgent) {
		return errors.New("invalid stream user agent")
	}
	// A suppressed Referer is never sent either.
	if !opts.SuppressReferer && !httpguts.ValidHeaderFieldValue(opts.Referer) {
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
	if opts.SuppressReferer {
		// ApplyHeaders replays the configured map verbatim, so every spelling
		// of the field has to go; the dedicated option is ignored too. The
		// redirect hook re-applies the suppression on every hop.
		for k := range hdrs {
			if strings.EqualFold(k, "Referer") {
				delete(hdrs, k)
			}
		}
	} else if r := strings.TrimSpace(opts.Referer); r != "" {
		for k := range hdrs {
			if strings.EqualFold(k, "Referer") {
				delete(hdrs, k)
			}
		}
		hdrs["Referer"] = r
	}
	ua := strings.TrimSpace(opts.UserAgent)
	if opts.SuppressUserAgent {
		// ApplyHeaders always installs a User-Agent (its default when the
		// fallback is empty), so the empty sentinel is written over it right
		// after the headers are applied.
		ua = ""
	} else if ua == "" {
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
		entry, ok := allowed.lookup(tok)
		target, inherited := entry.url, entry.inherited
		if !ok || target == "" {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
		fetchSeq := allowed.nextFetchSeq()
		if proxyCtx.Err() != nil {
			http.Error(w, "proxy closed", http.StatusGone)
			return
		}

		headers := hdrs
		if origOrigin == "" || CanonicalOrigin(target) != origOrigin {
			headers = StripCredentialHeaders(hdrs)
		}
		rng := strings.TrimSpace(req.Header.Get("Range"))
		// Only a range the client itself asked for can authorize an unranged
		// playlist retry. A Range configured for the upstream request says
		// nothing about what the player requested.
		clientHasRange := rng != ""
		query := req.URL.Query()
		head := req.Method == http.MethodHead
		// fetch retrieves target for this handler. decodeGzip selects the gzip
		// coding for an unranged request whose body may be decoded and sniffed;
		// a retry that only verifies a ranged playlist asks for identity
		// instead and fails closed on any coding it receives.
		fetch := func(withoutRange, decodeGzip bool) (*http.Response, error) {
			method := http.MethodGet
			if head {
				// A HEAD probe must stay HEAD upstream: Go's client drains a
				// small redirect body before following it, and an origin that
				// stalls that body would pin the probe until its timeout.
				method = http.MethodHead
			}
			upReq, err := http.NewRequestWithContext(req.Context(), method, target, nil)
			if err != nil {
				return nil, err
			}
			ForwardHLSDeliveryDirectives(upReq.URL, query)
			ApplyHeaders(upReq, headers, ua)
			if opts.SuppressUserAgent {
				// A Connection header nominated User-Agent as hop-by-hop for
				// this hop, so nothing may put it back: overwrite whatever
				// ApplyHeaders installed (configured agent or default) with
				// the canonical empty sentinel.
				suppressProxyUserAgent(upReq.Header)
			}
			if head || withoutRange {
				// A HEAD probe never needs a range: the GET path can rewrite a
				// full manifest regardless of the unrewritten representation's
				// bytes, and forwarding Range after dropping Content-Range would
				// describe the wrong body. Strip it even when the client or the
				// configured headers supplied one.
				upReq.Header.Del("Range")
				upReq.Header.Del("If-Range")
			} else if rng != "" {
				upReq.Header.Set("Range", rng)
				if validator := req.Header.Get("If-Range"); validator != "" {
					upReq.Header.Set("If-Range", validator)
				}
			}
			// The proxy always selects the content coding itself, overriding any
			// configured value. An empty or whitespace-only configured
			// Accept-Encoding would let net/http's transport negotiate gzip on its
			// own, decompress only the first Content-Encoding layer, and delete
			// every Content-Encoding line — erasing a second coding (deflate, br,
			// or a gzip, identity chain) before the fail-closed check below can see
			// it. A range response is never decoded here, so a ranged fetch asks
			// for identity unconditionally; an unranged fetch asks for gzip, the
			// one coding this proxy decodes and validates, unless the caller
			// requires identity.
			if upReq.Header.Get("Range") != "" || !decodeGzip {
				upReq.Header.Set("Accept-Encoding", "identity")
			} else {
				upReq.Header.Set("Accept-Encoding", "gzip")
			}
			resp, err := sameOriginClientWithJarSuppressingHopFields(baseClient, jar, parsed, upReq.URL, opts.SuppressUserAgent, opts.SuppressReferer).Do(upReq)
			if err == nil {
				// "identity" is not a coding at all. Dropping it here keeps the sniff and
				// rewrite paths below in charge of the body instead of treating the
				// response as an opaque, undecodable stream.
				netx.NormalizeIdentityContentEncoding(resp)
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
		knownPlaylist := entry.kind.isPlaylist(targetURL.Path)
		withoutRange := knownPlaylist
		resp, err := fetch(withoutRange, true)
		if !withoutRange && err == nil && byteZeroRangeRejected(resp) {
			resp.Body.Close()
			withoutRange = true
			resp, err = fetch(withoutRange, true)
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

		// RFC 9110 §6.4.1: 1xx, 204, 205 and 304 responses never carry content.
		// Go's net/http enforces that for 204 and 304, but it happily copies a
		// 205 body, so the proxy must return before reading a single byte.
		if writeProxyStatus(w, resp, head) {
			return
		}

		ct := resp.Header.Get("Content-Type")
		// A HEAD probe needs no body. Answer from the upstream headers before any
		// sniffing, playlist buffering or rewriting: those steps read the body,
		// which a HEAD response never forwards, and would let an origin that
		// stalls its body hold the probe open.
		if head {
			// A GET rejects a DASH manifest or SDP session description this
			// proxy cannot rewrite. Mirror that decision from the extension
			// and Content-Type instead of answering 200 with headers that
			// promise a body the GET path would never forward.
			if unsupportedSameOriginManifest([]string{targetURL.Path, resp.Request.URL.Path}, ct, nil) {
				http.Error(w, "upstream manifest format is not supported by this proxy", http.StatusBadGateway)
				return
			}
			// GET can detect and rewrite a manifest regardless of the
			// target's extension or Content-Type, so omit origin validators,
			// length, and range headers that describe unrewritten bytes.
			copyProxyHeaders(w, resp, "Content-Type")
			status := resp.StatusCode
			if status == http.StatusPartialContent {
				// The upstream answered the unranged HEAD with an unsolicited
				// 206. A partial response must carry Content-Range (RFC 9110
				// §15.3.7.1), but that header describes the unrewritten bytes
				// and is stripped here. A GET of the same complete
				// representation would be rewritten and served as 200, so the
				// probe mirrors that status instead of forwarding an invalid
				// partial response.
				status = http.StatusOK
			}
			w.WriteHeader(status)
			return
		}
		// Keep partial bodies coded for the range inspector. For full gzip
		// responses, check any declared Content-Range against the wire body.
		var wireBody *lengthCheckedBody
		if canSniffPlaylist(resp.StatusCode) && !proxyPartialResponse(resp) && netx.HasGzipEncoding(resp) {
			if size, _ := completeResponseRangeSize(resp.Header.Values("Content-Range")); size > 0 {
				wireBody = &lengthCheckedBody{ReadCloser: resp.Body, remaining: size}
				resp.Body = wireBody
			}
			if err := netx.DecodeGzipResponse(resp); err != nil {
				http.Error(w, "upstream media request failed", http.StatusBadGateway)
				return
			}
		}
		var sniffed []byte
		var sniffEOF bool
		var sniffState netx.HLSPrefixState
		// A genuine mid-stream slice is one the client asked for at a non-zero
		// offset and the origin confirmed with a trustworthy non-zero
		// Content-Range. Its bytes are one window of a larger representation,
		// so an incomplete leading fragment of the manifest signature is
		// ordinary binary data rather than a truncated manifest.
		genuineMidStreamSlice := clientHasRange && !isByteZeroRangeHeader(rng) &&
			contentRangeHasNonZeroStart(resp.Header.Values("Content-Range"))
		manifestRetried := false
		for !netx.HasContentEncoding(resp) && canSniffPlaylist(resp.StatusCode) {
			headBuf := make([]byte, 512)
			var sErr error
			sniffed, sniffEOF, sniffState, sErr = readPlaylistSniffPrefix(resp.Body, headBuf, 16)
			incomplete := unsupportedManifestPrefixIncomplete(sniffed)
			partialAtStart := proxyPartialResponse(resp) && !genuineMidStreamSlice
			retry := incomplete && partialAtStart && !withoutRange && clientHasRange
			if sErr != nil && sErr != io.EOF && !(retry && errors.Is(sErr, errPlaylistSniffInconclusive)) {
				message := "upstream media read failed"
				switch {
				case errors.Is(sErr, io.ErrUnexpectedEOF):
					message = "unexpected EOF"
				case errors.Is(sErr, errPlaylistSniffInconclusive):
					// Leading BOM, whitespace, or an unfinished signature used the
					// whole sniff budget without a decisive byte. Streaming now
					// could forward a manifest whose signature follows the buffered
					// prelude, so fail closed.
					message = "upstream returned invalid HLS playlist"
				}
				http.Error(w, message, http.StatusBadGateway)
				return
			}
			if retry {
				// A range can end inside an XML preamble or an SDP version line.
				// Verify the full representation before any bytes reach the player.
				resp.Body.Close()
				resp, err = fetch(true, false)
				if err != nil {
					http.Error(w, "upstream media request failed", http.StatusBadGateway)
					return
				}
				if resp.StatusCode != http.StatusOK || proxyPartialResponse(resp) || netx.HasContentEncoding(resp) {
					http.Error(w, "upstream did not return a complete unencoded body", http.StatusBadGateway)
					return
				}
				ct = resp.Header.Get("Content-Type")
				withoutRange, manifestRetried = true, true
				continue
			}
			if incomplete && (!sniffEOF || partialAtStart || manifestRetried) {
				http.Error(w, "upstream returned an incomplete manifest prefix", http.StatusBadGateway)
				return
			}
			break
		}

		mediaType := netx.HTTPMediaType(ct)
		finalPlaylist := entry.kind.isPlaylist(resp.Request.URL.Path)
		// A playlist-shaped URL is a playlist whatever Content-Type the origin
		// attaches. A generic video/* or audio/* label must not be able to turn a
		// manifest into an opaque stream that skips rewriting and SSRF validation.
		isPlaylist := knownPlaylist || strings.Contains(mediaType, "mpegurl") || finalPlaylist
		typedMedia := strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/")
		redirected := resp.Request.Response != nil
		playlistRetried := false
		if !isPlaylist {
			state := netx.InspectPartialGzipHLS(resp)
			isPlaylist = state == netx.PartialGzipHLS ||
				(state == netx.PartialGzipTruncated && !withoutRange && clientHasRange)
		}

		var sniffedTS bool
		if len(sniffed) > 0 {
			switch sniffState {
			case netx.HLSPrefixPlaylist:
				isPlaylist = true
			case netx.HLSPrefixMalformed:
				// An extended token such as "#EXTM3Ujunk" or junk later on the
				// signature line ("#EXTM3U junk") is not a manifest for any
				// media type or status. Fail closed before the streaming path
				// instead of forwarding raw bytes whose internal URIs would
				// skip rewriting and validation.
				http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
				return
			case netx.HLSPrefixIncompleteSignature, netx.HLSPrefixIncompletePrelude:
				// A body that ends inside the manifest signature ("#", "#E",
				// ...) or after only the optional BOM/whitespace prelude.
				// readPlaylistSniffPrefix keeps reading past a partial
				// token, so only a body that actually ends there reaches this
				// branch. A byte-zero client range explains the truncation:
				// retry without Range to verify the full body instead of
				// streaming a manifest prefix, or a prelude whose signature
				// follows the requested window, as media. A genuine
				// mid-stream 206 is not a truncated manifest: the slice
				// begins inside the representation, so the bytes stream
				// through unchanged with their status and Content-Range
				// intact.
				if sniffEOF && proxyPartialResponse(resp) &&
					clientHasRange && !genuineMidStreamSlice {
					isPlaylist = true
				}
			case netx.HLSPrefixNotPlaylist:
				// The scanner ruled out a signature, so the bytes are
				// ordinary media. These bodies override a playlist-shaped
				// MIME type: a transport stream keeps its video/mp2t label,
				// a typed audio/video segment or a redirect target streams
				// instead of being buffered against the playlist cap. Any
				// other body keeps its MIME-derived treatment so a manifest
				// appearing after junk is still rewritten, or rejected.
				switch {
				case HasMPEGTransportStreamPrefix(sniffed):
					isPlaylist, sniffedTS = false, true
				case typedMedia:
					isPlaylist = false
				case redirected && resp.StatusCode == http.StatusOK:
					isPlaylist = false
				}
			}
		}

		// A DASH manifest or SDP session description forwarded through this
		// proxy would hand the player media URLs that bypass both credential
		// scoping and the restricted-destination policy. This proxy can only
		// rewrite HLS, so those formats fail closed before any passthrough,
		// while ordinary binary segments (including a 206 slice) stay intact.
		if unsupportedSameOriginManifest([]string{targetURL.Path, resp.Request.URL.Path}, ct, sniffed) {
			http.Error(w, "upstream manifest format is not supported by this proxy", http.StatusBadGateway)
			return
		}

		if isPlaylist && proxyPartialResponse(resp) {
			// A body that starts with a complete manifest signature under a
			// genuine mid-stream slice cannot be streamed or rewritten safely: the
			// client asked for a non-zero offset and the origin's Content-Range
			// confirms the body is only one window of the representation. Retrying
			// without Range would substitute a different body for the requested
			// bytes, so fail closed instead of forwarding internal URIs raw.
			if genuineMidStreamSlice {
				http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
				return
			}
			if !withoutRange && clientHasRange {
				resp.Body.Close()
				// Verify the full representation with a coding the proxy never
				// decodes: a coded retry must fail closed below rather than
				// supply rewritten-looking bytes through a second layer.
				resp, err = fetch(true, false)
				if err != nil {
					http.Error(w, "upstream media request failed", http.StatusBadGateway)
					return
				}
				// The unranged retry may itself answer with a bodyless status
				// (205, 304, ...). It must be mirrored without its body instead
				// of falling through to the streaming loop.
				if writeProxyStatus(w, resp, false) {
					return
				}
				playlistRetried = true
				sniffed, sniffEOF = nil, false
				wireBody = nil
				ct = resp.Header.Get("Content-Type")
			}
			if proxyPartialResponse(resp) {
				http.Error(w, "upstream returned a partial HLS playlist without a range request", http.StatusBadGateway)
				return
			}
		}
		// Only full 200 manifests can be rewritten. Reject other successful
		// playlist responses before any upstream URIs reach the player.
		if isPlaylist && resp.StatusCode != http.StatusOK && canSniffPlaylist(resp.StatusCode) {
			http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
			return
		}

		playlistLike := isPlaylist || knownPlaylist || finalPlaylist
		undecodedEncoding := netx.HasContentEncoding(resp)
		badPlaylistType := playlistLike &&
			(netx.IsHTMLMediaType(netx.HTTPMediaType(ct)) || netx.LooksLikeHTML(sniffed))
		// A playlist-shaped response that still carries a coding this proxy could not
		// decode must never be streamed: it would reach the player as raw, unrewritten
		// bytes. That covers identity/deflate/br and multi-coding chains, whether or
		// not a retry happened, and every body-bearing status — a 206 is as
		// forwardable as a 200.
		if canSniffPlaylist(resp.StatusCode) && (badPlaylistType || (playlistLike && undecodedEncoding)) {
			http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
			return
		}
		if isPlaylist && resp.StatusCode == http.StatusOK && (resp.Uncompressed || !undecodedEncoding) {
			if playlistRetried {
				// Verify the signature before buffering. The retry may answer
				// with a media stream that stays open indefinitely.
				var sniffErr error
				sniffed, sniffEOF, sniffState, sniffErr = readPlaylistSniffPrefix(resp.Body, make([]byte, 512), 1)
				if (sniffErr != nil && !sniffEOF) || sniffState != netx.HLSPrefixPlaylist {
					http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
					return
				}
			}
			// Count the sniffed prefix and the decoded stream in one buffer. Read one
			// extra byte to distinguish a full budget from an oversized playlist.
			var manifest strings.Builder
			_, _ = manifest.Write(sniffed)
			if !sniffEOF {
				limit := int64(maxProxyPlaylistBytes+1) - int64(len(sniffed))
				if _, err := io.Copy(&manifest, io.LimitReader(resp.Body, limit)); err != nil {
					http.Error(w, "upstream HLS playlist read failed", http.StatusBadGateway)
					return
				}
			}
			if manifest.Len() > maxProxyPlaylistBytes {
				http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
				return
			}
			text := manifest.String()
			rangeSize, _ := completeResponseRangeSize(resp.Header.Values("Content-Range"))
			actualSize := int64(manifest.Len())
			if wireBody != nil {
				actualSize = rangeSize - wireBody.remaining
			}
			if rangeSize > 0 && rangeSize != actualSize {
				http.Error(w, "upstream returned a partial HLS playlist", http.StatusBadGateway)
				return
			}
			sample := text[:min(len(text), netx.HTTPHTMLSampleSize)]
			leadingPlaylistHeader := hasHLSPlaylistHeaderLine([]byte(text))
			trimmedText := trimPlaylistSniffPrefix([]byte(text))
			if netx.LooksLikeHTML([]byte(sample)) || (playlistRetried && !leadingPlaylistHeader) ||
				(bytes.HasPrefix(trimmedText, []byte("#EXTM3U")) && !leadingPlaylistHeader) {
				http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
				return
			}
			// Rewrite whenever the signature appears in the body: a playlist-shaped
			// response whose leading token is not exactly "#EXTM3U" must still never
			// reach the player with its internal URIs intact.
			if strings.Contains(text, "#EXTM3U") {
				rewritten, rwErr := rewriteSameOriginProxyPlaylistWithFetchSeq(text, resp.Request.URL, inherited, &allowed, initialRestricted, tok, fetchSeq)
				if rwErr != nil {
					switch {
					case errors.Is(rwErr, ErrHLSProxyBudgetExceeded):
						http.Error(w, "upstream HLS playlist references too many segments", http.StatusBadGateway)
					case errors.Is(rwErr, errHLSInvalidIV):
						http.Error(w, "upstream HLS playlist has an invalid IV variable", http.StatusBadGateway)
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
			copyProxyHeaders(w, resp, "Content-Type")
			if !resp.Uncompressed {
				copyProxyHeaders(w, resp, "ETag", "Last-Modified")
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.WriteString(w, text)
			return
		}

		if undecodedEncoding && responseBodyMayBeForwarded(resp.StatusCode) {
			// Only identity, or a single gzip layer this proxy decoded and inspected
			// above, may reach the player. Any other coding (deflate, br, a
			// multi-coding chain) or an undecoded second layer hid the bytes from
			// playlist sniffing, and media servers do not legitimately code raw
			// audio/video segments, so even a typed media response fails closed.
			http.Error(w, "upstream returned an unsupported content encoding", http.StatusBadGateway)
			return
		}

		copyProxyHeaders(w, resp, "Content-Type", "Content-Length", "Content-Range", "Accept-Ranges")
		if !resp.Uncompressed {
			copyProxyHeaders(w, resp, "ETag", "Last-Modified")
		}
		if sniffedTS {
			w.Header().Set("Content-Type", "video/mp2t")
		}
		for _, encoding := range resp.Header.Values("Content-Encoding") {
			w.Header().Add("Content-Encoding", encoding)
		}
		w.WriteHeader(resp.StatusCode)
		// HEAD probes were answered from the upstream headers before any body
		// was read, so no further body handling can apply here.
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
