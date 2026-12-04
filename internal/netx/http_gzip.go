package netx

import (
	"bytes"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/klauspost/compress/gzip"
)

const hlsSignature = "#EXTM3U"

// HasGzipEncoding reports whether the response uses a single gzip or x-gzip content coding.
func HasGzipEncoding(resp *http.Response) bool {
	values := resp.Header.Values("Content-Encoding")
	if len(values) != 1 {
		return false
	}
	encoding := strings.TrimSpace(values[0])
	return strings.EqualFold(encoding, "gzip") || strings.EqualFold(encoding, "x-gzip")
}

// contentEncodingTokens returns every non-empty content-coding token across all
// Content-Encoding header lines, in wire order. Splitting comma-separated values
// keeps a coding chain such as "gzip, identity" visible as two codings.
func contentEncodingTokens(header http.Header) []string {
	values := header.Values("Content-Encoding")
	if len(values) == 0 {
		return nil
	}
	var tokens []string
	for _, value := range values {
		for _, token := range strings.Split(value, ",") {
			if token = strings.TrimSpace(token); token != "" {
				tokens = append(tokens, token)
			}
		}
	}
	return tokens
}

// HasContentEncoding reports whether the response advertises any content coding,
// across every Content-Encoding header line. Header.Get only sees the first line,
// so a leading empty value must not hide a second one.
func HasContentEncoding(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	return len(contentEncodingTokens(resp.Header)) > 0
}

// NormalizeIdentityContentEncoding drops a Content-Encoding that only advertises
// the identity coding (RFC 9110 §8.4), making the response indistinguishable from
// an unencoded one so playlist sniffing and rewriting still apply. A chain with
// any real coding, including "gzip, identity", is left untouched and stays
// undecoded, which lets callers fail closed instead of forwarding it.
func NormalizeIdentityContentEncoding(resp *http.Response) {
	if resp == nil {
		return
	}
	for _, token := range contentEncodingTokens(resp.Header) {
		if !strings.EqualFold(token, "identity") {
			return
		}
	}
	if len(resp.Header.Values("Content-Encoding")) > 0 {
		resp.Header.Del("Content-Encoding")
	}
}

type pooledGzipReader struct {
	gzip.Reader
	// detachInput is owned by this reader so releasing it needs no allocation.
	detachInput strings.Reader
}

// gzipReaderPool reuses the buffered reader and inflate state across relay responses.
var gzipReaderPool = sync.Pool{
	New: func() any { return new(pooledGzipReader) },
}

// acquireGzipReader borrows a pooled reader reset onto r. A reset failure has already
// consumed the payload's header bytes, so it is reported directly instead of retrying with
// a fresh reader on an advanced stream; the error matches gzip.NewReader's.
func acquireGzipReader(r io.Reader) (*pooledGzipReader, error) {
	reader := gzipReaderPool.Get().(*pooledGzipReader)
	if err := reader.Reset(r); err != nil {
		// Close requires an initialized decompressor. Reset onto an empty input
		// to detach the failed body and retain the reader for the next borrow.
		_ = reader.Reset(http.NoBody)
		gzipReaderPool.Put(reader)
		return nil, err
	}
	return reader, nil
}

// An empty gzip member lets Reset reach the inflater after reading the header.
const emptyGzipMember = "\x1f\x8b\x08\x00\x00\x00\x00\x00\x00\xff\x03\x00\x00\x00\x00\x00\x00\x00\x00\x00"

// releaseGzipReader closes a borrowed reader and detaches its input before pooling it.
func releaseGzipReader(reader *pooledGzipReader) {
	if reader == nil {
		return
	}
	_ = reader.Close()
	// Reset(http.NoBody) resets gzip's buffer but returns at header EOF before
	// resetting the inflater, which can still point directly at an io.ByteReader.
	reader.detachInput.Reset(emptyGzipMember)
	_ = reader.Reset(&reader.detachInput)
	_ = reader.Reset(http.NoBody)
	gzipReaderPool.Put(reader)
}

// DecodeGzipResponse handles explicit Accept-Encoding, which bypasses net/http's
// automatic decompression. Only a response whose entire Content-Encoding chain is
// one gzip or x-gzip coding is decoded. Any other chain — deflate, br, a second
// Content-Encoding line, or a comma-separated multi-coding value — is left
// untouched, so HasContentEncoding still reports it and the caller can fail
// closed instead of forwarding a body that playlist sniffing never saw.
// On failure the caller still owns the original body.
func DecodeGzipResponse(resp *http.Response) error {
	if !HasGzipEncoding(resp) {
		return nil
	}
	wire := &wireByteCounter{r: resp.Body}
	reader, err := acquireGzipReader(wire)
	if err != nil {
		return err
	}
	resp.Body = &gzipResponseBody{reader: reader, upstream: resp.Body, wire: wire}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	return nil
}

type wireByteCounter struct {
	r io.Reader
	n atomic.Int64
}

func (c *wireByteCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

// WireBytesRead reports the number of encoded (wire) bytes consumed from a
// response body decoded by DecodeGzipResponse, including when wrapped by
// replayedResponseBody. It returns (0, false) for bodies without a wire byte
// counter.
func WireBytesRead(r io.Reader) (int64, bool) {
	if w, ok := r.(interface{ WireBytesRead() (int64, bool) }); ok {
		return w.WireBytesRead()
	}
	return 0, false
}

var errGzipBodyClosed = errors.New("netx: gzip response body closed")

// gzipResponseBody keeps the decompressor private so io.Copy uses the guarded Read.
type gzipResponseBody struct {
	upstream  io.ReadCloser
	wire      *wireByteCounter
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error

	mu     sync.Mutex // guards the inflater for the duration of Read
	reader *pooledGzipReader
}

func (b *gzipResponseBody) WireBytesRead() (int64, bool) {
	if b.wire == nil {
		return 0, false
	}
	return b.wire.n.Load(), true
}

func (b *gzipResponseBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed.Load() {
		return 0, errGzipBodyClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	return b.reader.Read(p)
}

func (b *gzipResponseBody) Close() error {
	b.closeOnce.Do(func() {
		b.closed.Store(true)
		// Close the upstream first so a blocked Read can release mu.
		b.closeErr = b.upstream.Close()
		b.mu.Lock()
		releaseGzipReader(b.reader)
		b.reader = nil
		b.mu.Unlock()
	})
	return b.closeErr
}

type PartialGzipHLSState uint8

const (
	PartialGzipNotHLS PartialGzipHLSState = iota
	PartialGzipHLS
	PartialGzipTruncated
)

func isInitialPartialResponse(resp *http.Response) bool {
	if resp.StatusCode != http.StatusPartialContent {
		return false
	}
	// A 206 may carry at most one Content-Range. Repeated fields with
	// conflicting ranges have no trustworthy offset, so they are never treated
	// as starting at byte zero.
	values := resp.Header.Values("Content-Range")
	if len(values) != 1 {
		return false
	}
	return contentRangeStartsAtZero(values[0])
}

// ParseByteContentRange parses a strictly valid RFC 9110 §14.4 byte
// Content-Range of the form "bytes first-last/total" or "bytes first-last/*".
// Only SP and HTAB are trimmed as optional leading/trailing whitespace
// (RFC 9110 §5.6.3); signed decimals, extra internal whitespace, and invalid
// totals (total <= last) are rejected.
func ParseByteContentRange(value string) (first, last, total uint64, hasTotal, ok bool) {
	const unit = "bytes "
	s := strings.Trim(value, " \t")
	if len(s) <= len(unit) || !strings.EqualFold(s[:len(unit)], unit) {
		return 0, 0, 0, false, false
	}
	first, rest, ok := cutASCIIDigits(s[len(unit):])
	if !ok || rest == "" || rest[0] != '-' {
		return 0, 0, 0, false, false
	}
	last, rest, ok = cutASCIIDigits(rest[1:])
	if !ok || rest == "" || rest[0] != '/' || last < first {
		return 0, 0, 0, false, false
	}
	complete := rest[1:]
	if complete == "*" {
		return first, last, 0, false, true
	}
	total, tail, ok := cutASCIIDigits(complete)
	if !ok || tail != "" || total <= last {
		return 0, 0, 0, false, false
	}
	return first, last, total, true, true
}

// parseZeroStartContentRange checks whether value is a syntactically valid byte
// Content-Range ("bytes first-last/complete", where complete may be "*") whose
// first byte is zero, and also reports whether the range covers the entire
// representation (complete != "*" and total == last+1) along with that declared
// total length.
func parseZeroStartContentRange(value string) (fullTotal uint64, fullRepresentation bool, ok bool) {
	first, last, total, hasTotal, valid := ParseByteContentRange(value)
	if !valid || first != 0 {
		return 0, false, false
	}
	if hasTotal && last < math.MaxUint64 && total == last+1 {
		return total, true, true
	}
	return 0, false, true
}

func contentRangeStartsAtZero(value string) bool {
	_, _, ok := parseZeroStartContentRange(value)
	return ok
}

func partialRangeFullTotal(resp *http.Response) (uint64, bool) {
	if resp == nil {
		return 0, false
	}
	values := resp.Header.Values("Content-Range")
	if len(values) != 1 {
		return 0, false
	}
	total, full, ok := parseZeroStartContentRange(values[0])
	if !ok || !full {
		return 0, false
	}
	return total, true
}

// cutASCIIDigits consumes a non-empty run of ASCII digits at the start of s. A
// non-digit prefix or an overflowing value reports false.
func cutASCIIDigits(s string) (uint64, string, bool) {
	i := 0
	var value uint64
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

// InspectPartialGzipHLS checks a compressed range starting at byte zero for
// a playlist. Sampled wire bytes remain available for partial passthrough.
func InspectPartialGzipHLS(resp *http.Response) PartialGzipHLSState {
	if !isInitialPartialResponse(resp) || !HasGzipEncoding(resp) {
		return PartialGzipNotHLS
	}
	const maxCompressedSample = 128 << 10
	compressed, wire := sampleResponseBody(resp, maxCompressedSample)
	reader, err := acquireGzipReader(compressed)
	if err != nil {
		if bytes.HasPrefix(wire.Bytes(), []byte{0x1f, 0x8b}) && isGzipPrefixEOF(err) {
			return PartialGzipTruncated
		}
		return PartialGzipNotHLS
	}
	defer releaseGzipReader(reader)
	// When the wire buffer reaches maxCompressedSample, Content-Range shows
	// more representation bytes remain, or the observed compressed byte count
	// does not match the declared full range length, a clean gzip member
	// boundary produces io.EOF while more bytes could follow. Treat EOF in any
	// of those cases as truncated so an unterminated "#EXTM3U" is never
	// accepted without checking the full representation.
	fullTotal, fullRange := partialRangeFullTotal(resp)
	return inspectHLSPrefixWithCap(reader, func() bool {
		return !fullRange || wire.Len() >= maxCompressedSample || uint64(wire.Len()) != fullTotal
	})
}

// FetchFullGzipHLS checks an unranged retry for a playlist. fetch must arrange
// for the sampled bytes to be plaintext, either by decoding a negotiated gzip
// layer or by requesting an identity coding; a response that still advertises a
// coding is rejected. A returned response starts at the beginning of the
// manifest. Informational responses are closed and dropped.
func FetchFullGzipHLS(fetch func() (*http.Response, error)) *http.Response {
	resp := FetchFullGzipHLSOrBodyless(fetch)
	if resp != nil && !bodylessStatusCode(resp.StatusCode) {
		return resp
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	return nil
}

// FetchFullGzipHLSOrBodyless is FetchFullGzipHLS except that a mirrorable
// bodyless response (RFC 9110 §6.4.1: 204, 205 and 304) is returned to the
// caller instead of being closed and discarded, so a proxy handler can mirror
// its status and headers without a body. An informational 1xx response,
// including a 101 Switching Protocols, is never mirrorable as a plain bodyless
// response: it is closed and dropped so the caller fails closed instead of
// emitting an interim status without the protocol or body it announces. Every
// other non-manifest response is still discarded. The caller owns any returned
// body. fetch must arrange for the sample to be plaintext, either by decoding
// a negotiated gzip layer or by requesting an identity coding; any response
// that still advertises a coding is rejected.
func FetchFullGzipHLSOrBodyless(fetch func() (*http.Response, error)) *http.Response {
	resp, err := fetch()
	if err != nil {
		return nil
	}
	if IsInformationalStatus(resp.StatusCode) {
		// 1xx responses are interim (RFC 9110 §15.2) and a 101 is only
		// meaningful when its Upgrade is forwarded and the connection switches
		// protocols. Neither can be a manifest or a plain bodyless mirror.
		_ = resp.Body.Close()
		return nil
	}
	if bodylessStatusCode(resp.StatusCode) {
		return resp
	}
	if resp.StatusCode == http.StatusOK && len(resp.Header.Values("Content-Encoding")) == 0 {
		// Scan the whole playlist budget rather than a fixed 512-byte sample:
		// a manifest whose leading whitespace prelude pushes "#EXTM3U" past an
		// arbitrary sample size must still be classified exactly like the
		// plaintext proxy path. Every consumed byte is replayed through
		// resp.Body, and a non-playlist body is rejected on its first decisive
		// byte instead of being drained. One byte past the budget is sampled
		// too: the inspector probes it to tell a signature line that genuinely
		// ends at the budget from one the budget merely cuts off, so an
		// unconfirmed "#EXTM3U" followed by hidden bytes is never accepted.
		sample, _ := sampleResponseBody(resp, maxGzipHLSPlaylistBytes+1)
		if inspectHLSPrefix(sample) == PartialGzipHLS {
			return resp
		}
	}
	_ = resp.Body.Close()
	return nil
}

// bodylessStatusCode reports whether a status is one of the bodyless statuses
// a proxy handler may mirror without reading a body (RFC 9110 §6.4.1: 204, 205
// and 304). Informational 1xx statuses are excluded: a 1xx is interim and a 101
// protocol switch cannot be completed by mirroring a status alone.
func bodylessStatusCode(statusCode int) bool {
	return statusCode == http.StatusNoContent ||
		statusCode == http.StatusResetContent || statusCode == http.StatusNotModified
}

// IsInformationalStatus reports whether statusCode is an informational 1xx
// response (RFC 9110 §15.2). Such a status is interim, and the 101 protocol
// switch additionally requires forwarding the upgrade, so a same-origin proxy
// must fail closed instead of mirroring it as a bodyless response.
func IsInformationalStatus(statusCode int) bool {
	return statusCode >= 100 && statusCode < 200
}

func sampleResponseBody(resp *http.Response, limit int64) (io.Reader, *bytes.Buffer) {
	sampled := new(bytes.Buffer)
	upstream := resp.Body
	resp.Body = &replayedResponseBody{Reader: io.MultiReader(sampled, upstream), Closer: upstream}
	return io.TeeReader(io.LimitReader(upstream, limit), sampled), sampled
}

// HasExtendedM3UHeader recognizes a complete #EXTM3U header line at the start
// of a normalized prefix. The signature token must be followed only by optional
// horizontal whitespace (SP / HTAB) and then the end of its line: "\n", "\r\n",
// a lone "\r", or the end of the body (atEOF). Any other byte — whether it
// extends the token ("#EXTM3Ujunk") or trails it after whitespace
// ("#EXTM3U junk") — means the body does not begin with a manifest header line.
func HasExtendedM3UHeader(prefix []byte, atEOF bool) bool {
	rest, ok := bytes.CutPrefix(prefix, []byte(hlsSignature))
	if !ok {
		return false
	}
	for _, c := range rest {
		switch c {
		case ' ', '\t':
			continue
		case '\n', '\r':
			return true
		default:
			return false
		}
	}
	return atEOF
}

// hasPendingExtendedM3UHeader reports whether prefix begins with the complete
// #EXTM3U signature followed only by horizontal whitespace: a header line that
// is still waiting for its terminator. The next byte (or EOF) decides whether
// HasExtendedM3UHeader accepts the line or the body carries junk after the
// signature.
func hasPendingExtendedM3UHeader(prefix []byte) bool {
	rest, ok := bytes.CutPrefix(prefix, []byte(hlsSignature))
	if !ok {
		return false
	}
	for _, c := range rest {
		if c != ' ' && c != '\t' {
			return false
		}
	}
	return true
}

// maxGzipHLSPlaylistBytes bounds the decompressed prefix inspected for an HLS
// signature. It matches the same-origin proxy's playlist budget, so a manifest
// preceded by a long whitespace prelude is classified exactly like the
// plaintext path instead of being dropped at an arbitrary sample size.
const maxGzipHLSPlaylistBytes = 8 << 20

// HLSPrefixState classifies a body prefix against the HLS manifest signature.
type HLSPrefixState uint8

const (
	// HLSPrefixNeedMore reports that the bytes seen so far are a valid
	// manifest prelude: an optional BOM, leading Unicode whitespace, a partial
	// "#EXTM3U" token, or the complete signature followed only by optional
	// horizontal whitespace. More input is required before deciding.
	HLSPrefixNeedMore HLSPrefixState = iota
	// HLSPrefixPlaylist reports a complete "#EXTM3U" header line: the
	// signature followed only by optional horizontal whitespace and a line
	// terminator (or the end of the input).
	HLSPrefixPlaylist
	// HLSPrefixMalformed reports a complete "#EXTM3U" signature followed by
	// junk before its line terminator ("#EXTM3Ujunk", "#EXTM3U junk").
	HLSPrefixMalformed
	// HLSPrefixNotPlaylist reports a decisive byte that rules out a manifest
	// signature.
	HLSPrefixNotPlaylist
	// HLSPrefixIncompleteSignature reports that the input ended inside a
	// partial "#EXTM3U" token ("#", "#E", ...). Such a slice can never be a
	// valid manifest, but a ranged body may legitimately begin mid-token.
	HLSPrefixIncompleteSignature
	// HLSPrefixIncompletePrelude reports that the input ended after only an
	// optional BOM and whitespace.
	HLSPrefixIncompletePrelude
)

// hlsPrefixPhase is the scanner position within the manifest prelude.
type hlsPrefixPhase uint8

const (
	// hlsPhasePrelude consumes the optional BOM and leading Unicode
	// whitespace that may precede the signature.
	hlsPhasePrelude hlsPrefixPhase = iota
	// hlsPhaseSignature matches the bytes of "#EXTM3U".
	hlsPhaseSignature
	// hlsPhasePostSignature consumes optional horizontal whitespace after the
	// complete signature and waits for the line terminator.
	hlsPhasePostSignature
)

// HLSPrefixScanner incrementally classifies a body prefix against the HLS
// manifest signature. Each Feed call examines only the bytes it is given, so
// classification is strictly linear in the body size whatever the read
// boundaries: no byte is ever rescanned, and a multi-byte rune split across
// chunks is buffered (at most utf8.UTFMax-1 bytes) rather than misdecoded.
// The zero value is ready to use.
type HLSPrefixScanner struct {
	phase   hlsPrefixPhase
	matched int
	// pending holds the bytes of an incomplete UTF-8 rune or a partial BOM
	// that must wait for the next chunk before they can be classified.
	pending    [utf8.UTFMax]byte
	pendingLen int
	bomSeen    bool
	terminal   HLSPrefixState
}

// Feed consumes chunk and reports the classification of everything seen so
// far. Once a terminal state is returned it never changes and later chunks are
// ignored. HLSPrefixNeedMore means the prefix is still consistent with a
// manifest and the next chunk decides.
func (s *HLSPrefixScanner) Feed(chunk []byte) HLSPrefixState {
	for i := 0; i < len(chunk) && s.terminal == HLSPrefixNeedMore; {
		switch s.phase {
		case hlsPhasePrelude:
			i = s.feedPrelude(chunk, i)
		case hlsPhaseSignature:
			if chunk[i] != hlsSignature[s.matched] {
				s.terminal = HLSPrefixNotPlaylist
				break
			}
			s.matched++
			i++
			if s.matched == len(hlsSignature) {
				s.phase = hlsPhasePostSignature
			}
		case hlsPhasePostSignature:
			switch chunk[i] {
			case ' ', '\t':
			case '\r', '\n':
				s.terminal = HLSPrefixPlaylist
			default:
				s.terminal = HLSPrefixMalformed
			}
			i++
		}
	}
	return s.terminal
}

// feedPrelude consumes p[i:] while the scanner is in the prelude phase and
// returns the next unconsumed index. Bytes are appended to the pending buffer
// only when they may be part of an incomplete UTF-8 rune or BOM; everything
// else is classified in place.
func (s *HLSPrefixScanner) feedPrelude(p []byte, i int) int {
	for i < len(p) && s.phase == hlsPhasePrelude && s.terminal == HLSPrefixNeedMore {
		b := p[i]
		if s.pendingLen > 0 {
			s.pending[s.pendingLen] = b
			s.pendingLen++
			i++
			s.resolvePrelude()
			continue
		}
		switch {
		case b == '#':
			s.phase = hlsPhaseSignature
			s.matched = 1
			i++
		case b < utf8.RuneSelf:
			if isASCIIWhitespace(b) {
				i++
				continue
			}
			s.terminal = HLSPrefixNotPlaylist
			i++
		default:
			s.pending[0] = b
			s.pendingLen = 1
			i++
			s.resolvePrelude()
		}
	}
	return i
}

// resolvePrelude consumes as much of the pending buffer as can be decided. A
// valid incomplete multi-byte sequence (which includes a partial BOM) is kept
// for the next chunk: utf8.FullRune reports false only for a valid prefix of a
// longer rune, so invalid lead and continuation bytes are decided immediately.
func (s *HLSPrefixScanner) resolvePrelude() {
	for s.pendingLen > 0 && s.terminal == HLSPrefixNeedMore {
		p := s.pending[:s.pendingLen]
		if !s.bomSeen && len(p) <= len(utf8BOM) && bytes.HasPrefix([]byte(utf8BOM), p) {
			if len(p) == len(utf8BOM) {
				s.bomSeen = true
				s.consumePending(len(utf8BOM))
				continue
			}
			return
		}
		if !utf8.FullRune(p) {
			return
		}
		r, size := utf8.DecodeRune(p)
		switch {
		case r == utf8.RuneError && size == 1:
			s.terminal = HLSPrefixNotPlaylist
		case unicode.IsSpace(r):
			s.consumePending(size)
		case r == '#':
			// '#' is ASCII, so it is always the only pending byte; no
			// incomplete rune can trail it.
			s.consumePending(size)
			s.phase = hlsPhaseSignature
			s.matched = 1
		default:
			s.terminal = HLSPrefixNotPlaylist
		}
	}
}

func (s *HLSPrefixScanner) consumePending(n int) {
	copy(s.pending[:], s.pending[n:s.pendingLen])
	s.pendingLen -= n
}

// Finish reports the final classification when the input ends. A complete
// signature followed only by horizontal whitespace counts as a valid header
// line; a partial signature or a bare prelude is reported as incomplete.
func (s *HLSPrefixScanner) Finish() HLSPrefixState {
	if s.terminal != HLSPrefixNeedMore {
		return s.terminal
	}
	switch s.phase {
	case hlsPhasePostSignature:
		s.terminal = HLSPrefixPlaylist
	case hlsPhaseSignature:
		s.terminal = HLSPrefixIncompleteSignature
	default:
		s.terminal = HLSPrefixIncompletePrelude
	}
	return s.terminal
}

// isASCIIWhitespace reports whether b is one of the ASCII bytes
// unicode.IsSpace accepts.
func isASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// maxHLSPrefixBudgetProbes bounds how many zero-byte reads the budget probe
// tolerates while it waits for the byte that decides whether the input ends
// exactly at the playlist budget or continues past it.
const maxHLSPrefixBudgetProbes = 8

// inspectHLSPrefix classifies the prefix of reader with the same incremental
// scanner the same-origin proxy uses. The scan stops at the first decisive
// byte, the end of the input, or the playlist budget while the prefix is still
// only a prelude. Every read is clamped to the remaining budget, so the
// scanner never examines a byte past the cap however the input is chunked.
// PartialGzipHLS is returned only for a verified "#EXTM3U" header line: a
// terminated signature, or a complete signature followed by nothing but
// optional horizontal whitespace at the end of the input. When the budget
// fills before the signature line is decided, one extra byte is probed: a
// clean EOF decides the prefix exactly as if the final read had delivered
// io.EOF, while any byte past the budget means the prelude or signature line
// was not verified within it, so it is PartialGzipNotHLS, never an unverified
// manifest candidate.
func inspectHLSPrefix(reader io.Reader) PartialGzipHLSState {
	return inspectHLSPrefixWithCap(reader, nil)
}

func inspectHLSPrefixWithCap(reader io.Reader, sampleCapped func() bool) PartialGzipHLSState {
	var scanner HLSPrefixScanner
	var buf [4096]byte
	total := 0
	state := HLSPrefixNeedMore
	for state == HLSPrefixNeedMore {
		// Clamp the read slice to the remaining budget: a short first read
		// shifts every later chunk boundary, and handing the full buffer to
		// Read would then feed the scanner bytes past the cap.
		n, err := reader.Read(buf[:min(len(buf), maxGzipHLSPlaylistBytes-total)])
		if n > 0 {
			total += n
			state = scanner.Feed(buf[:n])
			if state != HLSPrefixNeedMore {
				break
			}
		}
		if err != nil {
			// Only a genuine io.EOF proves an unterminated "#EXTM3U" reached the
			// end of the body. io.ErrUnexpectedEOF (cut-short HTTP body or gzip
			// missing its trailer) and a synthetic io.EOF at the compressed
			// sample cap must stay PartialGzipTruncated rather than being
			// accepted as a confirmed playlist.
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return PartialGzipTruncated
			}
			if !errors.Is(err, io.EOF) {
				return PartialGzipNotHLS
			}
			if sampleCapped != nil && sampleCapped() {
				return PartialGzipTruncated
			}
			return finishHLSPrefix(scanner)
		}
		if total >= maxGzipHLSPlaylistBytes {
			// The budget is full while the signature line is still undecided.
			// A body that ends exactly here can still be a valid manifest,
			// while a body with even one more byte exceeds the budget and
			// cannot be verified within it. Probe that deciding byte instead
			// of treating the budget as EOF, so the classification does not
			// depend on whether the final data read delivered io.EOF or a
			// later read does.
			var one [1]byte
			for attempt := 0; attempt < maxHLSPrefixBudgetProbes; attempt++ {
				n, readErr := reader.Read(one[:])
				if n > 0 {
					return PartialGzipNotHLS
				}
				if readErr != nil {
					if errors.Is(readErr, io.ErrUnexpectedEOF) {
						return PartialGzipTruncated
					}
					if !errors.Is(readErr, io.EOF) {
						return PartialGzipNotHLS
					}
					if sampleCapped != nil && sampleCapped() {
						return PartialGzipTruncated
					}
					return finishHLSPrefix(scanner)
				}
			}
			return PartialGzipNotHLS
		}
	}
	switch state {
	case HLSPrefixPlaylist:
		return PartialGzipHLS
	case HLSPrefixIncompleteSignature, HLSPrefixIncompletePrelude:
		return PartialGzipTruncated
	default:
		return PartialGzipNotHLS
	}
}

// finishHLSPrefix finalizes an undecided scanner at the end of the input: a
// complete signature line (terminated, or followed only by horizontal
// whitespace) is a verified manifest, while a prefix that ended before the
// signature line was decided is only a truncated sample.
func finishHLSPrefix(scanner HLSPrefixScanner) PartialGzipHLSState {
	if scanner.Finish() == HLSPrefixPlaylist {
		return PartialGzipHLS
	}
	return PartialGzipTruncated
}

func isGzipPrefixEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// DoHTTPProbe decodes gzip bodies from which a probe can read a media prefix.
// It retries an automatically added range once when the server rejects it
// (400/403/416) or a gzip range ends before a usable sample. The caller owns
// any returned body.
func DoHTTPProbe(client *http.Client, req *http.Request, addedRange bool) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	decode := func(resp *http.Response) error {
		if resp.StatusCode == http.StatusOK || isInitialPartialResponse(resp) {
			return DecodeGzipResponse(resp)
		}
		return nil
	}
	decodeErr := decode(resp)
	truncated := false
	if decodeErr == nil && addedRange && resp.StatusCode == http.StatusPartialContent && resp.Uncompressed {
		sample, _ := sampleResponseBody(resp, HTTPHTMLSampleSize)
		n, peekErr := io.Copy(io.Discard, sample)
		// A cut-off range ends in ErrUnexpectedEOF; a complete member whose
		// trailer is damaged ends in ErrChecksum. Both are unusable as a sample
		// and recoverable by refetching without a Range header.
		truncated = n == 0 || (n < HTTPHTMLSampleSize &&
			(errors.Is(peekErr, io.ErrUnexpectedEOF) || errors.Is(peekErr, gzip.ErrChecksum)))
	}
	if addedRange && (resp.StatusCode == http.StatusRequestedRangeNotSatisfiable ||
		resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusForbidden ||
		(resp.StatusCode == http.StatusPartialContent && (decodeErr != nil || truncated))) {
		_ = resp.Body.Close()
		req = req.Clone(req.Context())
		req.Header.Del("Range")
		resp, err = client.Do(req)
		if err != nil {
			return nil, err
		}
		decodeErr = decode(resp)
	}
	if resp.Request == nil {
		resp.Request = req
	}
	return resp, decodeErr
}

type replayedResponseBody struct {
	io.Reader
	io.Closer
}

func (b *replayedResponseBody) WireBytesRead() (int64, bool) {
	if w, ok := b.Closer.(interface{ WireBytesRead() (int64, bool) }); ok {
		return w.WireBytesRead()
	}
	return 0, false
}
