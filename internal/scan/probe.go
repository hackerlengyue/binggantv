package scan

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"

	"binggantv/internal/netx"
	"binggantv/internal/source"
	"binggantv/internal/winproc"
)

// Mode selects the type of stream probe.
type Mode string

const (
	ModeHTTP     Mode = "http"
	ModeEnhanced Mode = "enhanced"
)

const (
	maxHTTPProbeBytes   = 64 * 1024
	maxFFprobeBytes     = 4 * 1024 * 1024
	defaultProbeTimeout = 15 * time.Second
)

var (
	// ErrNoMediaStream indicates ffprobe found no audio or video.
	ErrNoMediaStream = errors.New("no audio or video stream found")

	errUnsupportedContent = errors.New("HTTP response does not look like playable media")
	errFFprobeOutputLimit = errors.New("ffprobe exceeded the metadata output limit")
)

// probeProtocolWhitelist is the -protocol_whitelist handed to FFprobe. Scans
// only ever receive a validated remote URL (validateStreamURL rejects every
// scheme outside the network set), so the demuxer is limited to the network
// protocols IPTV playback needs. file, concat, subfile, data and cache are
// absent, so a scanned host cannot answer with a playlist that makes FFprobe
// open a local file or splice unrelated data into the probe.
const probeProtocolWhitelist = "http,https,tls,tcp,udp,rtp,rtsp,rtsps,rtmp,rtmps,srt,mms,mmsh,mmst,httpproxy,crypto"

// probeForbiddenHeaders are hop-by-hop and message-framing headers that must
// never be forwarded from scan configuration into FFprobe's -headers argument.
var probeForbiddenHeaders = map[string]struct{}{
	"content-length":      {},
	"transfer-encoding":   {},
	"connection":          {},
	"keep-alive":          {},
	"proxy-connection":    {},
	"proxy-authorization": {},
	"proxy-authenticate":  {},
	"te":                  {},
	"trailer":             {},
	"upgrade":             {},
	"host":                {},
}

// ProbeMetadata contains the media and transport details available from a probe.
type ProbeMetadata struct {
	Codec       string
	Width       int
	Height      int
	DPI         string
	FPS         float64
	AudioLayout string
	ContentType string
	StatusCode  int
	Latency     time.Duration
}

// FormatDPI labels a video by its vertical resolution.
func FormatDPI(_ int, height int) string {
	switch {
	case height >= 2160:
		return "4K"
	case height >= 1080:
		return "1080P"
	case height >= 720:
		return "720P"
	case height > 0:
		return "SD"
	default:
		return ""
	}
}

func validateStreamURL(rawURL string, mode Mode) (*url.URL, error) {
	if strings.ContainsRune(rawURL, '\\') {
		return nil, errors.New("invalid scan URL: backslashes are not allowed")
	}
	streamURL, err := url.Parse(rawURL)
	if err != nil || source.NormalizeMediaHost(streamURL.Hostname()) == "" {
		return nil, errors.New("invalid scan URL: expected an absolute URL with a host")
	}
	switch strings.ToLower(streamURL.Scheme) {
	case "http", "https":
		return streamURL, nil
	case "rtsp", "rtsps", "rtmp", "rtmps", "rtp", "udp", "srt", "mms", "mmsh", "mmst":
		if mode == ModeEnhanced {
			return streamURL, nil
		}
	}
	if mode == ModeHTTP {
		return nil, fmt.Errorf("HTTP mode requires an http or https URL (got %q)", streamURL.Scheme)
	}
	return nil, fmt.Errorf("enhanced mode does not support URL scheme %q", streamURL.Scheme)
}

func withProbeDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultProbeTimeout)
}

// errProbeRestrictedRedirect refuses a redirect that would take a probe launched at a
// public origin onto loopback, RFC1918, link-local or cloud metadata.
var errProbeRestrictedRedirect = errors.New("探测禁止重定向到受限地址")

// probeClient clones base with the same-origin credential policy. A probe launched at a
// public origin additionally refuses redirects to restricted destinations and dials only
// verified public addresses, so neither a 302 nor a DNS answer can pivot the scan onto an
// internal service. A restricted origin (a user-scanned LAN address) keeps its behaviour,
// and a custom RoundTripper has no dialer to guard.
func probeClient(base *http.Client, initialRestricted bool) *http.Client {
	client := source.SameOriginClient(base)
	if initialRestricted {
		return client
	}
	cp := *client
	origCheck := client.CheckRedirect
	allow := func(u *url.URL) bool {
		return u != nil && source.NormalizeMediaHost(u.Hostname()) != "" && !source.IsRestrictedMediaHost(u.Hostname())
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !allow(req.URL) {
			return errProbeRestrictedRedirect
		}
		if err := origCheck(req, via); err != nil {
			return err
		}
		if !allow(req.URL) {
			return errProbeRestrictedRedirect
		}
		return nil
	}
	return source.WithRestrictedDialGuard(&cp)
}

// HTTPProbe checks whether an HTTP response looks like a supported media stream.
// It samples up to 64 KiB of decoded data per response and may read one
// additional decoded byte to check for EOF at the sample boundary.
func HTTPProbe(ctx context.Context, client *http.Client, rawURL, userAgent string, headers map[string]string) (meta ProbeMetadata, err error) {
	streamURL, err := validateStreamURL(rawURL, ModeHTTP)
	if err != nil {
		return meta, &ConfigurationError{Reason: ConfigurationReasonInvalidURL, Detail: err.Error(), Err: err}
	}
	if client == nil {
		client = http.DefaultClient
	}
	base := client
	initialRestricted := source.IsRestrictedMediaHost(streamURL.Hostname())
	client = probeClient(base, initialRestricted)
	// The guarded clone owns its own connection pools. A standalone probe must
	// hand them back when it finishes, or every probe leaves idle sockets (and
	// their read/write-loop goroutines) parked until GC. Run shares one guarded
	// client across all its workers and closes it after the pool drains, so it
	// passes an already-guarded client and skips this.
	if !source.IsRestrictedDialGuarded(base) && source.IsRestrictedDialGuarded(client) {
		defer client.CloseIdleConnections()
	}
	return httpProbeWithClient(ctx, client, rawURL, userAgent, headers)
}

// httpProbeWithClient uses a client with the redirect and dial policies already installed.
func httpProbeWithClient(ctx context.Context, client *http.Client, rawURL, userAgent string, headers map[string]string) (meta ProbeMetadata, err error) {
	ctx, cancel := withProbeDeadline(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		err = source.ScrubURLError(err)
		return meta, &ProbeError{Reason: ProbeReasonRequestFailed, Detail: err.Error(), Err: err}
	}
	source.ApplyHeaders(req, headers, userAgent)
	_, hasExplicitRange := req.Header["Range"]
	addedRange := !hasExplicitRange
	if addedRange {
		req.Header.Set("Range", "bytes=0-65535")
	}
	started := time.Now()
	defer func() { meta.Latency = time.Since(started) }()
	for {
		resp, probeErr := netx.DoHTTPProbe(client, req, addedRange)
		if resp != nil {
			meta.StatusCode = resp.StatusCode
			meta.ContentType = resp.Header.Get("Content-Type")
		}
		if probeErr != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return meta, newProbeTransportError(probeErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return meta, &ProbeError{
				Reason:     ProbeReasonHTTPStatus,
				StatusCode: resp.StatusCode,
				Detail:     fmt.Sprintf("HTTP media probe returned status %d", resp.StatusCode),
			}
		}
		err = checkHTTPMediaWithRange(resp.Body, meta.ContentType, probeMediaRange(resp))
		_ = resp.Body.Close()
		// The scanner reads beyond the shared probe sample when it needs more bytes.
		if !addedRange || resp.StatusCode != http.StatusPartialContent || !resp.Uncompressed ||
			resp.Request == nil || resp.Request.Header.Get("Range") == "" ||
			(!errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, gzip.ErrChecksum)) {
			return meta, newProbeContentError(err)
		}
		req = req.Clone(ctx)
		req.Header.Del("Range")
		addedRange = false
	}
}

var httpProbeSamplePool = sync.Pool{
	New: func() any { return new([maxHTTPProbeBytes]byte) },
}

// maxPlaylistHeaderSample is the initial prefix window checked for JSON text.
const maxPlaylistHeaderSample = 512

// maxProbeEOFAttempts bounds zero-byte reads while probing for io.EOF right at
// the 64 KiB sample boundary.
const maxProbeEOFAttempts = 8

// httpMediaSampleRange describes how a sampled response body ends. For a 206
// response the body may stop at the Content-Range boundary while the
// representation continues, so a byte EOF alone never proves the representation
// ended.
type httpMediaSampleRange struct {
	bounded bool  // the response is 206 and its body is a partial representation
	length  int64 // range length (wire bytes), or Content-Length for a full response
	atEnd   bool  // Content-Range end+1 == total
	encoded bool  // body was decompressed from Content-Encoding; length counts wire bytes
}

// representationEOF reports whether a byte EOF after decodedSize body bytes
// ends the representation rather than a partial-content range. For compressed
// 206 responses Content-Range counts encoded (wire) bytes per RFC 9110 §14.1.2,
// so length is compared against the wire byte counter rather than decodedSize.
func (r httpMediaSampleRange) representationEOF(decodedSize int, body io.Reader) bool {
	if !r.bounded {
		return r.encoded || r.length <= int64(decodedSize)
	}
	if !r.atEnd || r.length < 0 {
		return false
	}
	if r.encoded {
		wireSize, ok := netx.WireBytesRead(body)
		return ok && wireSize == r.length
	}
	return int64(decodedSize) == r.length
}

// mayEndAtSampleBoundary reports whether the response metadata allows the
// representation to end right at the sample boundary.
func (r httpMediaSampleRange) mayEndAtSampleBoundary(decodedSize int, body io.Reader) bool {
	if !r.bounded {
		return r.representationEOF(decodedSize, body)
	}
	if !r.atEnd || r.length < 0 {
		return false
	}
	if r.encoded {
		_, ok := netx.WireBytesRead(body)
		return ok
	}
	return int64(decodedSize) == r.length
}

// probeBodyEOF checks for EOF with a bounded 1-byte read. An extra byte
// rules out EOF at the sample boundary. A transport error is still reported.
func probeBodyEOF(body io.Reader) error {
	var one [1]byte
	for range maxProbeEOFAttempts {
		n, err := body.Read(one[:])
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if n > 0 {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// probeMediaRange derives the sample range from a response. Only a 206 can cut
// the body before the representation ends; a 206 with missing, repeated, or
// malformed Content-Range can never prove the representation ended.
func probeMediaRange(resp *http.Response) httpMediaSampleRange {
	if resp == nil {
		return httpMediaSampleRange{}
	}
	if resp.StatusCode != http.StatusPartialContent {
		return httpMediaSampleRange{length: resp.ContentLength, encoded: resp.Uncompressed}
	}
	values := resp.Header.Values("Content-Range")
	if len(values) == 1 {
		if parsed, ok := parseProbeContentRange(values[0]); ok {
			parsed.encoded = resp.Uncompressed
			return parsed
		}
	}
	return httpMediaSampleRange{bounded: true, length: -1, encoded: resp.Uncompressed}
}

// parseProbeContentRange parses an RFC 9110 §14.4 Content-Range value of the
// form "bytes start-end/total" or "bytes start-end/*" strictly (unsigned ASCII
// digits only, exact single space after "bytes", start <= end < total). An
// unknown total reports bounded=true with atEnd=false, so the range cutoff is
// never taken for the end of the representation.
func parseProbeContentRange(value string) (httpMediaSampleRange, bool) {
	first, last, total, hasTotal, ok := netx.ParseByteContentRange(value)
	if !ok {
		return httpMediaSampleRange{}, false
	}
	diff := last - first
	var length int64
	if diff >= math.MaxInt64 {
		// The declared range overflowed; no sampled body can match it.
		length = math.MaxInt64
	} else {
		length = int64(diff) + 1
	}
	r := httpMediaSampleRange{bounded: true, length: length}
	if hasTotal && last < math.MaxUint64 && total == last+1 {
		r.atEnd = true
	}
	return r, true
}

func checkHTTPMedia(body io.Reader, contentType string) error {
	// A plain body reader reports representation EOF as byte EOF.
	return checkHTTPMediaWithRange(body, contentType, httpMediaSampleRange{})
}

// checkHTTPMediaWithRange classifies a sampled HTTP body. sampleRange tells the
// classifier whether the transport can end the body before the representation
// does (a 206 range cutoff), so an unterminated directive at a range boundary is
// never confirmed as an HLS playlist.
//
// Classification is incremental: each read feeds only its new bytes to the
// streaming header scanners and advances the directive cursor forward, so a
// 64 KiB header delivered in 1-byte reads costs O(n) work instead of rescanning
// the accumulated prefix on every read.
func checkHTTPMediaWithRange(body io.Reader, contentType string, sampleRange httpMediaSampleRange) error {
	mediaType := netx.HTTPMediaType(contentType)
	if netx.IsHTMLMediaType(mediaType) || mediaType == "audio/x-scpls" || mediaType == "application/pls+xml" {
		return errUnsupportedContent
	}
	mediaTypeMatches := strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/")
	switch mediaType {
	case "audio/mpegurl", "audio/x-mpegurl":
		mediaTypeMatches = false
	}

	sample := httpProbeSamplePool.Get().(*[maxHTTPProbeBytes]byte)
	defer httpProbeSamplePool.Put(sample)

	scan := httpMediaSampleScan{mediaTypeMatches: mediaTypeMatches}
	size := 0
	var readErr error
	for {
		windowFull := size == len(sample)
		// A body EOF at a 206 range cutoff may leave representation bytes unread.
		representationEOF := errors.Is(readErr, io.EOF) && sampleRange.representationEOF(size, body)
		done, err, eofDependent := scan.observe(sample[:size], windowFull, readErr != nil, representationEOF, readErr)
		if done {
			return err
		}
		if readErr != nil {
			return errUnsupportedContent
		}
		if windowFull {
			// Probe only if EOF could change the classification of the sample.
			if !eofDependent || !sampleRange.mayEndAtSampleBoundary(size, body) {
				return errUnsupportedContent
			}
			readErr = probeBodyEOF(body)
			if readErr == nil {
				return errUnsupportedContent
			}
			continue
		}
		n, err := body.Read(sample[size:])
		size += n
		readErr = err
	}
}

// httpMediaSampleScan is the incremental classifier for one sampled HTTP body.
// Each observe call consumes only the bytes that arrived since the previous
// call: the HLS and IPTV scanners see each byte once and the directive cursor
// only moves forward, so short reads cannot make classification quadratic.
type httpMediaSampleScan struct {
	mediaTypeMatches bool
	hls              netx.HLSPrefixScanner
	hlsState         netx.HLSPrefixState
	iptv             netx.IPTVHeaderScanner
	dash             dashPrefixScanner
	dashState        dashPrefixState
	fedBytes         int
	prefixStart      int
	iptvFed          int
	dashFed          int
	bomSeen          bool
	htmlChecked      int
	jsonSettled      bool
	playlist         bool
	playlistLine     int
	playlistScanned  int
}

// observe feeds the newly received bytes to the streaming classifiers and
// reports the definitive outcome, if any. eofDependent reports that an
// undecided result could still change if the representation were confirmed to
// end at this sample boundary.
func (s *httpMediaSampleScan) observe(data []byte, windowFull, noMoreData, representationEOF bool, readErr error) (done bool, err error, eofDependent bool) {
	// The prefix is the body after an optional BOM and leading Unicode
	// whitespace. trimLeadingPlaylistPrefixFrom only walks bytes it has not
	// skipped yet, so repeated calls stay linear.
	prefix, partialRune := trimLeadingPlaylistPrefixFrom(data[s.prefixStart:], representationEOF, &s.bomSeen)
	if newStart := len(data) - len(prefix); newStart != s.prefixStart {
		s.prefixStart = newStart
		s.iptvFed = newStart
		s.dashFed = newStart
		s.htmlChecked = 0
		s.jsonSettled = false
	}
	if s.iptvFed < s.prefixStart {
		s.iptvFed = s.prefixStart
	}
	if s.dashFed < s.prefixStart {
		s.dashFed = s.prefixStart
	}
	// The HLS scanner consumes raw body bytes (it performs its own prelude
	// handling); the IPTV and DASH scanners consume the normalized prefix,
	// holding back while a leading multi-byte rune is split across reads.
	if s.fedBytes < len(data) {
		s.hlsState = s.hls.Feed(data[s.fedBytes:])
		s.fedBytes = len(data)
	}
	if !partialRune && s.iptvFed < len(data) {
		s.iptv.Feed(data[s.iptvFed:])
		s.iptvFed = len(data)
	}
	if !partialRune && s.dashFed < len(data) {
		s.dashState = s.dash.Feed(data[s.dashFed:])
		s.dashFed = len(data)
	}

	// Mislabeled HTML is sniffed from the normalized prefix, so a long
	// whitespace/BOM preamble cannot hide the document (finding 6). The checks
	// are rate-limited to a constant number of bytes so a 64 KiB short-read
	// stream stays linear. Defer HTML rejection while a valid XML/DASH prolog
	// (for example <!DOCTYPE MPD> before <MPD>) is still being scanned, and
	// skip HTML rejection once <MPD> is confirmed.
	if s.dashState == dashPrefixNotDASH || (s.dashState != dashPrefixMPD && (noMoreData || windowFull)) {
		if s.htmlChecked == 0 || len(prefix) > s.htmlChecked || noMoreData || windowFull {
			if s.htmlChecked == 0 || len(prefix) <= 64 || len(prefix)-s.htmlChecked >= 512 || noMoreData || windowFull {
				s.htmlChecked = len(prefix)
				if netx.LooksLikeHTML(prefix[:min(len(prefix), netx.HTTPHTMLSampleSize)]) {
					return true, errUnsupportedContent, false
				}
			}
		}
	}
	if !s.jsonSettled {
		if isJSONText(prefix[:min(len(prefix), maxPlaylistHeaderSample)]) {
			return true, errUnsupportedContent, false
		}
		if len(prefix) >= maxPlaylistHeaderSample || noMoreData || windowFull {
			// The first 512 bytes are fixed; a later prefix cannot change the
			// classification of that window.
			s.jsonSettled = true
		}
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return true, fmt.Errorf("reading HTTP media sample: %w", readErr), false
	}

	// A terminated #EXTM3U signature line or a complete attribute-bearing
	// header line proves this is a playlist. At the end of the sample window a
	// header cut by the window is classified as if its line ended there.
	if !s.playlist && (s.hlsState == netx.HLSPrefixPlaylist || s.iptv.Complete()) {
		s.beginPlaylist()
	}
	if !s.playlist && (windowFull || noMoreData) {
		if s.iptv.Cutoff(representationEOF) {
			s.beginPlaylist()
		}
		if representationEOF && s.hls.Finish() == netx.HLSPrefixPlaylist {
			s.beginPlaylist()
		}
	}

	if s.playlist {
		// Inspect each directive once, including when it spans two reads.
		for s.playlistScanned < len(data) {
			end := bytes.IndexAny(data[s.playlistScanned:], "\r\n")
			if end < 0 {
				s.playlistScanned = len(data)
				break
			}
			end += s.playlistScanned
			if source.IsHLSDirective(string(data[s.playlistLine:end])) {
				return true, nil, false
			}
			s.playlistLine, s.playlistScanned = end+1, end+1
		}
		if representationEOF {
			if source.IsHLSDirective(string(data[s.playlistLine:])) {
				return true, nil, false
			}
			return true, errUnsupportedContent, false
		}
		if noMoreData {
			// The transport stopped mid-representation (a 206 range
			// boundary): an unterminated directive line is not proof of an
			// HLS playlist, and no further bytes can arrive.
			return true, errUnsupportedContent, false
		}
		// Only a complete unterminated directive line can be confirmed by
		// discovering that the representation ends exactly at the boundary.
		return false, nil, windowFull && source.IsHLSDirective(string(data[s.playlistLine:]))
	}

	// Wait for more bytes if the body could start with a split BOM, HTML/XML
	// tag, JSON, or a leading multi-byte rune (BOM or Unicode whitespace) that
	// the current read cut in half: decoding the fragment as U+FFFD would
	// otherwise let the Content-Type fallback accept a channel list.
	uncertainPrefix := len(prefix) == 0 || prefix[0] == '<' || prefix[0] == '{' || prefix[0] == '[' ||
		s.hlsState == netx.HLSPrefixNeedMore ||
		s.iptv.Pending() ||
		(!noMoreData && partialRune)
	last := noMoreData || windowFull
	if looksLikeMedia(data, last) ||
		s.dashState == dashPrefixMPD ||
		(s.mediaTypeMatches && len(prefix) > 0 && (!uncertainPrefix || representationEOF)) {
		return true, nil, false
	}
	// A pending playlist header never falls back to the MIME type at a
	// mid-representation range cutoff: only a real representation end resolves
	// an incomplete header (finding 6).
	return false, nil, !representationEOF && s.mediaTypeMatches && len(prefix) > 0 && uncertainPrefix
}

// beginPlaylist switches the scan into directive mode, starting at the header
// line of the normalized prefix. The header line itself never matches an HLS
// directive, so starting there only saves a scan over leading whitespace.
func (s *httpMediaSampleScan) beginPlaylist() {
	if s.playlist {
		return
	}
	s.playlist = true
	s.playlistLine = s.prefixStart
	s.playlistScanned = s.prefixStart
}

// trimLeadingPlaylistPrefixFrom advances past any leading Unicode whitespace
// and at most one UTF-8 BOM (tracked via bomSeen across incremental reads),
// matching how the same bytes are classified when they arrive whole. A
// multi-byte rune cut by the read boundary is left in the prefix and reported
// through partial, so callers hold the Content-Type fallback until its
// remaining bytes arrive instead of treating the fragment as an ordinary
// non-whitespace byte.
func trimLeadingPlaylistPrefixFrom(data []byte, eof bool, bomSeen *bool) (prefix []byte, partial bool) {
	i := 0
	for i < len(data) {
		if !utf8.FullRune(data[i:]) {
			if eof {
				break
			}
			return data[i:], true
		}
		r, size := utf8.DecodeRune(data[i:])
		if r == 0xFEFF && !*bomSeen {
			*bomSeen = true
			i += size
			continue
		}
		if unicode.IsSpace(r) {
			i += size
			continue
		}
		break
	}
	return data[i:], false
}

func isJSONText(prefix []byte) bool {
	if len(prefix) == 0 {
		return false
	}
	if prefix[0] != '{' && prefix[0] != '[' {
		return false
	}
	// Check that the prefix consists of printable UTF-8 JSON-like text rather than binary container bytes.
	for _, b := range prefix {
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			return false
		}
	}
	return true
}

type dashPrefixState uint8

const (
	dashPrefixNeedMore dashPrefixState = iota
	dashPrefixMPD
	dashPrefixNotDASH
)

type dashScanStage uint8

const (
	dashStageProlog dashScanStage = iota
	dashStageAfterLT
	dashStagePIStart
	dashStagePIBody
	dashStagePIQuestion
	dashStageBang
	dashStageCommentOpen2
	dashStageCommentBody
	dashStageCommentDash1
	dashStageCommentDash2
	dashStageDoctypeKeyword
	dashStageDoctypeBody
	dashStageRootName
	dashStageRootSelfClose
)

const (
	dashDoctypeSubNone uint8 = iota
	dashDoctypeSubLT
	dashDoctypeSubBang
	dashDoctypeSubBangDash
	dashDoctypeSubComment
	dashDoctypeSubCommentDash1
	dashDoctypeSubCommentDash2
	dashDoctypeSubPI
	dashDoctypeSubPIQuestion
)

// dashPrefixScanner incrementally classifies whether an XML document's root
// element is an MPEG-DASH <MPD> (with an optional XML namespace prefix),
// skipping XML declarations/processing instructions, comments, DOCTYPE
// declarations, and whitespace in a single O(n) pass. It mirrors the root-name
// rules in internal/player's looksLikeDASH so valid MPDs are accepted while
// arbitrary XML and HTML error pages are rejected.
type dashPrefixScanner struct {
	state               dashPrefixState
	stage               dashScanStage
	doctypeMatch        int
	doctypeQuote        byte
	doctypeBracketDepth int
	doctypeSub          uint8
	seenColon           bool
	hasPrefix           bool
	localBuf            [4]byte
	localLen            int
	runeBuf             [utf8.UTFMax]byte
	runeLen             int
}

func (s *dashPrefixScanner) Feed(chunk []byte) dashPrefixState {
	if s.state != dashPrefixNeedMore {
		return s.state
	}
	for _, b := range chunk {
		s.feedByte(b)
		if s.state != dashPrefixNeedMore {
			return s.state
		}
	}
	return s.state
}

func (s *dashPrefixScanner) feedByte(b byte) {
	switch s.stage {
	case dashStageProlog:
		if isXMLSpace(b) {
			return
		}
		if b == '<' {
			s.stage = dashStageAfterLT
			return
		}
		s.state = dashPrefixNotDASH
	case dashStageAfterLT:
		switch b {
		case '?':
			s.stage = dashStagePIStart
		case '!':
			s.stage = dashStageBang
		default:
			s.stage = dashStageRootName
			s.feedRootNameByte(b)
		}
	case dashStagePIStart:
		if s.runeLen > 0 || b >= utf8.RuneSelf {
			r, ok, needMore := s.feedRune(b)
			if needMore {
				return
			}
			if !ok || !isXMLNameStartRune(r) {
				s.state = dashPrefixNotDASH
				return
			}
			s.stage = dashStagePIBody
			return
		}
		if isXMLASCIINameStart(b) {
			s.stage = dashStagePIBody
			return
		}
		s.state = dashPrefixNotDASH
	case dashStagePIBody:
		if b == 0 {
			s.state = dashPrefixNotDASH
			return
		}
		if b == '?' {
			s.stage = dashStagePIQuestion
		}
	case dashStagePIQuestion:
		switch b {
		case '>':
			s.stage = dashStageProlog
		case '?':
		case 0:
			s.state = dashPrefixNotDASH
		default:
			s.stage = dashStagePIBody
		}
	case dashStageBang:
		switch b {
		case '-':
			s.stage = dashStageCommentOpen2
		case 'D':
			s.stage = dashStageDoctypeKeyword
			s.doctypeMatch = 1
		default:
			s.state = dashPrefixNotDASH
		}
	case dashStageCommentOpen2:
		if b == '-' {
			s.stage = dashStageCommentBody
			return
		}
		s.state = dashPrefixNotDASH
	case dashStageCommentBody:
		if b == 0 {
			s.state = dashPrefixNotDASH
			return
		}
		if b == '-' {
			s.stage = dashStageCommentDash1
		}
	case dashStageCommentDash1:
		switch b {
		case '-':
			s.stage = dashStageCommentDash2
		case 0:
			s.state = dashPrefixNotDASH
		default:
			s.stage = dashStageCommentBody
		}
	case dashStageCommentDash2:
		switch b {
		case '>':
			s.stage = dashStageProlog
		case '-':
		case 0:
			s.state = dashPrefixNotDASH
		default:
			s.stage = dashStageCommentBody
		}
	case dashStageDoctypeKeyword:
		const keyword = "DOCTYPE"
		if s.doctypeMatch < len(keyword) {
			if b == keyword[s.doctypeMatch] {
				s.doctypeMatch++
				return
			}
			s.state = dashPrefixNotDASH
			return
		}
		if isXMLSpace(b) {
			s.stage = dashStageDoctypeBody
			s.doctypeQuote = 0
			s.doctypeBracketDepth = 0
			s.doctypeSub = dashDoctypeSubNone
			return
		}
		s.state = dashPrefixNotDASH
	case dashStageDoctypeBody:
		s.feedDoctypeBodyByte(b)
	case dashStageRootName:
		s.feedRootNameByte(b)
	case dashStageRootSelfClose:
		if b == '>' {
			s.state = dashPrefixMPD
			return
		}
		s.state = dashPrefixNotDASH
	}
}

func (s *dashPrefixScanner) feedDoctypeBodyByte(b byte) {
	if b == 0 {
		s.state = dashPrefixNotDASH
		return
	}
	if s.doctypeQuote != 0 {
		if b == s.doctypeQuote {
			s.doctypeQuote = 0
		}
		return
	}
	switch s.doctypeSub {
	case dashDoctypeSubComment:
		if b == '-' {
			s.doctypeSub = dashDoctypeSubCommentDash1
		}
		return
	case dashDoctypeSubCommentDash1:
		if b == '-' {
			s.doctypeSub = dashDoctypeSubCommentDash2
		} else {
			s.doctypeSub = dashDoctypeSubComment
		}
		return
	case dashDoctypeSubCommentDash2:
		switch b {
		case '>':
			s.doctypeSub = dashDoctypeSubNone
		case '-':
		default:
			s.doctypeSub = dashDoctypeSubComment
		}
		return
	case dashDoctypeSubPI:
		if b == '?' {
			s.doctypeSub = dashDoctypeSubPIQuestion
		}
		return
	case dashDoctypeSubPIQuestion:
		switch b {
		case '>':
			s.doctypeSub = dashDoctypeSubNone
		case '?':
		default:
			s.doctypeSub = dashDoctypeSubPI
		}
		return
	case dashDoctypeSubLT:
		switch b {
		case '!':
			s.doctypeSub = dashDoctypeSubBang
			return
		case '?':
			s.doctypeSub = dashDoctypeSubPI
			return
		case '<':
			return
		default:
			s.doctypeSub = dashDoctypeSubNone
		}
	case dashDoctypeSubBang:
		if b == '-' {
			s.doctypeSub = dashDoctypeSubBangDash
			return
		}
		s.doctypeSub = dashDoctypeSubNone
	case dashDoctypeSubBangDash:
		if b == '-' {
			s.doctypeSub = dashDoctypeSubComment
			return
		}
		s.doctypeSub = dashDoctypeSubNone
	}
	if s.doctypeBracketDepth > 0 && b == '<' {
		s.doctypeSub = dashDoctypeSubLT
		return
	}
	switch b {
	case '"', '\'':
		s.doctypeQuote = b
	case '[':
		s.doctypeBracketDepth++
	case ']':
		if s.doctypeBracketDepth > 0 {
			s.doctypeBracketDepth--
		}
	case '>':
		if s.doctypeBracketDepth == 0 {
			s.stage = dashStageProlog
		}
	}
}

func (s *dashPrefixScanner) feedRootNameByte(b byte) {
	if s.runeLen > 0 || b >= utf8.RuneSelf {
		r, ok, needMore := s.feedRune(b)
		if needMore {
			return
		}
		if !ok || s.seenColon {
			s.state = dashPrefixNotDASH
			return
		}
		if !s.hasPrefix {
			if !isXMLNameStartRune(r) {
				s.state = dashPrefixNotDASH
				return
			}
			s.hasPrefix = true
		} else if !isXMLNameRune(r) {
			s.state = dashPrefixNotDASH
			return
		}
		// A non-ASCII rune can only belong to a namespace prefix, not "MPD".
		s.localLen = len(s.localBuf)
		return
	}
	if b == ':' {
		if s.seenColon || !s.hasPrefix {
			s.state = dashPrefixNotDASH
			return
		}
		s.seenColon = true
		s.localLen = 0
		return
	}
	if isXMLSpace(b) || b == '>' {
		if s.localLen == 3 && s.localBuf[0] == 'M' && s.localBuf[1] == 'P' && s.localBuf[2] == 'D' {
			s.state = dashPrefixMPD
		} else {
			s.state = dashPrefixNotDASH
		}
		return
	}
	if b == '/' {
		if s.localLen == 3 && s.localBuf[0] == 'M' && s.localBuf[1] == 'P' && s.localBuf[2] == 'D' {
			s.stage = dashStageRootSelfClose
		} else {
			s.state = dashPrefixNotDASH
		}
		return
	}
	atStart := (!s.seenColon && !s.hasPrefix) || (s.seenColon && s.localLen == 0)
	if atStart {
		if !isXMLASCIINameStart(b) {
			s.state = dashPrefixNotDASH
			return
		}
	} else if !isXMLASCIINameChar(b) {
		s.state = dashPrefixNotDASH
		return
	}
	if !s.seenColon {
		s.hasPrefix = true
	}
	if s.localLen < len(s.localBuf) {
		s.localBuf[s.localLen] = b
		s.localLen++
	}
}

func (s *dashPrefixScanner) feedRune(b byte) (r rune, ok, needMore bool) {
	s.runeBuf[s.runeLen] = b
	s.runeLen++
	if !utf8.FullRune(s.runeBuf[:s.runeLen]) {
		return 0, false, true
	}
	r, size := utf8.DecodeRune(s.runeBuf[:s.runeLen])
	s.runeLen = 0
	if r == utf8.RuneError && size == 1 {
		return 0, false, false
	}
	return r, true, false
}

func isXMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func isXMLASCIINameStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isXMLASCIINameChar(b byte) bool {
	return isXMLASCIINameStart(b) || (b >= '0' && b <= '9') || b == '-' || b == '.'
}

func isXMLNameStartRune(r rune) bool {
	return (r >= 0xC0 && r <= 0xD6) ||
		(r >= 0xD8 && r <= 0xF6) ||
		(r >= 0xF8 && r <= 0x2FF) ||
		(r >= 0x370 && r <= 0x37D) ||
		(r >= 0x37F && r <= 0x1FFF) ||
		(r >= 0x200C && r <= 0x200D) ||
		(r >= 0x2070 && r <= 0x218F) ||
		(r >= 0x2C00 && r <= 0x2FEF) ||
		(r >= 0x3001 && r <= 0xD7FF) ||
		(r >= 0xF900 && r <= 0xFDCF) ||
		(r >= 0xFDF0 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0xEFFFF)
}

func isXMLNameRune(r rune) bool {
	return isXMLNameStartRune(r) || r == 0xB7 || (r >= 0x0300 && r <= 0x036F) || (r >= 0x203F && r <= 0x2040)
}

func looksLikeMedia(data []byte, last bool) bool {
	if isFLVHeader(data) ||
		bytes.HasPrefix(data, []byte("\x1a\x45\xdf\xa3")) || // EBML (MKV/WebM)
		(len(data) >= 5 && bytes.HasPrefix(data, []byte("OggS")) && data[4] == 0x00) ||
		(len(data) >= 5 && bytes.HasPrefix(data, []byte("fLaC")) && (data[4]&0x7f) <= 6) ||
		(len(data) >= 6 && bytes.HasPrefix(data, []byte("ID3")) && data[3] >= 2 && data[3] <= 4 && data[4] == 0x00) ||
		bytes.HasPrefix(data, []byte("\x30\x26\xb2\x75")) || // ASF/WMV
		bytes.HasPrefix(data, []byte("\x00\x00\x01\xba")) || // MPEG-PS
		bytes.HasPrefix(data, []byte("\x00\x00\x01\xb3")) || // MPEG video
		isISOBMFFHeader(data) ||
		isRIFFMediaHeader(data) ||
		isMP3FrameHeader(data) ||
		(len(data) >= 7 && data[0] == 0xff && (data[1]&0xf6) == 0xf0 && ((data[2]&0x3c)>>2) < 13) { // AAC ADTS
		return true
	}
	// Check TS packet spacing and the four-byte timestamp prefix found in M2TS.
	for _, packet := range []struct{ offset, size int }{{0, 188}, {4, 192}, {0, 204}} {
		if len(data) > packet.offset+packet.size && data[packet.offset] == 0x47 && data[packet.offset+packet.size] == 0x47 {
			return true
		}
	}
	// Short single TS packet must have at least a full 4-byte MPEG-TS header with valid
	// adaptation_field_control (01/10/11) and non-text binary content (never plain "G").
	return last && len(data) >= 4 && len(data) <= 204 && data[0] == 0x47 && (data[3]&0x30) != 0 &&
		http.DetectContentType(data) == "application/octet-stream"
}

func isMP3FrameHeader(data []byte) bool {
	return len(data) >= 4 && data[0] == 0xff && data[1]&0xe0 == 0xe0 &&
		data[1]&0x18 != 0x08 && data[1]&0x06 == 0x02 && // Valid version, Layer III.
		data[2]&0xf0 != 0xf0 && data[2]&0x0c != 0x0c && data[3]&0x03 != 0x02
}

func isFLVHeader(data []byte) bool {
	// FLV header: "FLV" + version(0x01) + flags(only audio 0x04 / video 0x01 bits allowed).
	return len(data) >= 5 && bytes.HasPrefix(data, []byte("FLV")) && data[3] == 0x01 && (data[4]&0xfa) == 0
}

func isISOBMFFHeader(data []byte) bool {
	if len(data) < 8 {
		return false
	}
	box := string(data[4:8])
	if box != "ftyp" && box != "moov" && box != "mdat" {
		return false
	}
	return data[0] == 0 && data[1] == 0 && (data[2] != 0 || data[3] >= 8)
}

func isRIFFMediaHeader(data []byte) bool {
	if len(data) < 12 || !bytes.HasPrefix(data, []byte("RIFF")) {
		return false
	}
	kind := string(data[8:12])
	if kind != "WAVE" && kind != "AVI " {
		return false
	}
	return http.DetectContentType(data) != "text/plain; charset=utf-8"
}

// MediaProbe runs ffprobe to identify streams and extract their metadata.
func MediaProbe(ctx context.Context, ffprobePath, rawURL, userAgent string, headers map[string]string, rtspOverTCP bool) (ProbeMetadata, error) {
	streamURL, err := validateStreamURL(rawURL, ModeEnhanced)
	if err != nil {
		return ProbeMetadata{}, &ConfigurationError{Reason: ConfigurationReasonInvalidURL, Detail: err.Error(), Err: err}
	}
	ffprobe, err := locateFFprobe(ffprobePath)
	if err != nil {
		return ProbeMetadata{}, err
	}
	return probeMedia(ctx, ffprobe, streamURL, userAgent, headers, rtspOverTCP)
}

// lookPathFFprobe resolves an executable name. It is a variable so tests can
// simulate hosts where FFprobe is not installed.
var lookPathFFprobe = exec.LookPath

func locateFFprobe(path string) (string, error) {
	var bundled []string
	if exe, err := os.Executable(); err == nil {
		bundled = bundledFFprobePaths(filepath.Dir(exe), runtime.GOOS)
	}
	if runtime.GOOS == "windows" {
		if resolved := winproc.FindMediaTool("ffprobe", path, bundled...); resolved != "" {
			return resolved, nil
		}
	} else {
		candidates := append([]string{strings.TrimSpace(path)}, bundled...)
		candidates = append(candidates, "ffprobe", "/opt/homebrew/bin/ffprobe", "/usr/local/bin/ffprobe")
		for _, candidate := range candidates {
			if candidate != "" {
				if resolved, err := lookPathFFprobe(candidate); err == nil {
					return resolved, nil
				}
			}
		}
	}
	if path != "" {
		detail := fmt.Sprintf("ffprobe is unavailable (configured path %q)", path)
		return "", &MediaProbeError{Reason: MediaProbeReasonFFprobeUnavailable, Detail: detail}
	}
	detail := "ffprobe is unavailable. Install it or configure its executable path"
	return "", &MediaProbeError{Reason: MediaProbeReasonFFprobeUnavailable, Detail: detail}
}

// Match the packaging layout used by player.FindBundledBinary.
func bundledFFprobePaths(exeDir, goos string) []string {
	name := "ffprobe"
	if goos == "windows" {
		name += ".exe"
	}
	paths := []string{filepath.Join(exeDir, "bin", name), filepath.Join(exeDir, name)}
	if goos == "darwin" {
		resources := filepath.Join(exeDir, "..", "Resources")
		paths = append(paths, filepath.Join(resources, "bin", name), filepath.Join(resources, name))
	}
	return paths
}

func probeMedia(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, rtspOverTCP bool) (ProbeMetadata, error) {
	return probeMediaWithProxyOpts(ctx, ffprobe, streamURL, userAgent, headers, "", false, rtspOverTCP)
}

// scanProbeOptions carries the scan policy that is not part of the standalone probe API.
type scanProbeOptions struct {
	proxyURL           string
	disableSystemProxy bool
	rtspOverTCP        bool
	// proxyBridge lazily supplies the loopback proxy FFprobe needs when it
	// connects to the origin directly. Go HTTP upstream traffic uses proxyURL
	// itself and leaves the bridge untouched.
	proxyBridge *scanProxyBridge
	// fast requests a small demuxer probe window, suitable for one-shot live scans.
	fast bool
}

func probeMediaWithProxyOpts(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy, rtspOverTCP bool) (ProbeMetadata, error) {
	return probeMediaWithScanOptions(ctx, ffprobe, streamURL, userAgent, headers, scanProbeOptions{
		proxyURL:           proxyURL,
		disableSystemProxy: disableSystemProxy,
		rtspOverTCP:        rtspOverTCP,
	})
}

func probeMediaWithScanOptions(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, probeOpts scanProbeOptions) (ProbeMetadata, error) {
	ctx, cancel := withProbeDeadline(ctx)
	defer cancel()

	isHTTP := streamURL.Scheme == "http" || streamURL.Scheme == "https"
	if p := strings.TrimSpace(probeOpts.proxyURL); p != "" {
		parsedProxy, pErr := source.ParseProxyURL("", p)
		if pErr != nil {
			return ProbeMetadata{}, &ConfigurationError{
				Reason: ConfigurationReasonInvalidProxy,
				Detail: fmt.Sprintf("invalid scan proxy: %v", pErr),
				Err:    pErr,
			}
		}
		// Fail closed: ffprobe cannot enforce HTTP/SOCKS5 proxy settings on
		// RTSP/RTMP/UDP/RTP streams.
		if !isHTTP {
			return ProbeMetadata{}, &ConfigurationError{
				Reason: ConfigurationReasonInvalidProxy,
				Detail: fmt.Sprintf("proxy routing is not supported for %s scan streams", streamURL.Scheme),
			}
		}
		// Normalize so a bare "host:port" reaches the subprocess environment as a
		// complete proxy URL.
		probeOpts.proxyURL = parsedProxy.String()
	}

	var httpArgs []string
	if isHTTP {
		var err error
		httpArgs, err = mediaHTTPArgs(userAgent, headers)
		if err != nil {
			return ProbeMetadata{}, err
		}
	}
	opts := source.SameOriginProxyOptions{
		UserAgent:          userAgent,
		Headers:            headers,
		ProxyURL:           probeOpts.proxyURL,
		DisableSystemProxy: probeOpts.disableSystemProxy,
	}
	useProxyUpstream := isHTTP && (source.HasCredentialHeaders(headers) || !source.IsRestrictedMediaHost(streamURL.Hostname()) || streamURL.User != nil)
	meta, err := runMediaProbe(ctx, ffprobe, streamURL, httpArgs, opts, probeOpts.proxyBridge, useProxyUpstream, probeOpts.rtspOverTCP, probeOpts.fast)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && ctx.Err() == nil && errors.As(err, &exitErr) && !errors.Is(err, errDefinitiveProbeHTTP) {
		// A playlist can reject FFprobe's initial Range request even when its URL
		// has no extension. The proxy retries that request without Range.
		retryMeta, retryErr := runMediaProbe(ctx, ffprobe, streamURL, httpArgs, opts, probeOpts.proxyBridge, true, probeOpts.rtspOverTCP, probeOpts.fast)
		retryMeta.Latency += meta.Latency
		return retryMeta, classifyMediaProbeError(retryErr)
	}
	return meta, classifyMediaProbeError(err)
}

func ffprobeInputTarget(streamURL *url.URL) string {
	lower := strings.ToLower(streamURL.Scheme)
	if lower == "mms" {
		rewritten := *streamURL
		rewritten.Scheme = "mmsh"
		return rewritten.String()
	}
	if streamURL.Scheme != lower {
		rewritten := *streamURL
		rewritten.Scheme = lower
		return rewritten.String()
	}
	return streamURL.String()
}

func runMediaProbe(ctx context.Context, ffprobe string, streamURL *url.URL, httpArgs []string, opts source.SameOriginProxyOptions, proxyBridge *scanProxyBridge, useProxyUpstream, rtspOverTCP, fast bool) (ProbeMetadata, error) {
	scheme := strings.ToLower(streamURL.Scheme)
	isHTTP := scheme == "http" || scheme == "https"
	inputTarget := ffprobeInputTarget(streamURL)
	if useProxyUpstream {
		// ApplyHeaders ignores padded User-Agent names. Run passes the resolved
		// value separately, so omit those names before the proxy validates headers.
		opts.Headers = maps.Clone(opts.Headers)
		maps.DeleteFunc(opts.Headers, func(name, _ string) bool {
			trimmed := strings.TrimSpace(name)
			return name != trimmed && strings.EqualFold(trimmed, "User-Agent")
		})
		localURL, stopProxy, err := source.StartSameOriginHTTPProxyWithOptions(ctx, inputTarget, opts)
		if err != nil {
			return ProbeMetadata{}, err
		}
		defer stopProxy()
		inputTarget = localURL
	}
	argsHTTP := httpArgs
	if useProxyUpstream {
		// The loopback same-origin proxy supplies all headers; ffprobe must not send them.
		argsHTTP = nil
	}
	args := mediaProbeArgs(scheme, inputTarget, argsHTTP, rtspOverTCP, fast)
	cmd := exec.CommandContext(ctx, ffprobe, args...)
	configureScanSubprocess(cmd)
	// A direct FFprobe connection needs a proxy endpoint it can speak itself.
	// The Go relay above dials the original proxy natively, so the ephemeral
	// bridge is only materialized for this direct path.
	ffprobeProxy := opts.ProxyURL
	if !useProxyUpstream && proxyBridge != nil && strings.TrimSpace(ffprobeProxy) != "" {
		localProxy, bridgeErr := proxyBridge.open()
		if bridgeErr != nil {
			return ProbeMetadata{}, bridgeErr
		}
		ffprobeProxy = localProxy
	}
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), streamURL.String(), ffprobeProxy, isHTTP, opts.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return ProbeMetadata{}, fmt.Errorf("invalid scan proxy: %w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env
	var output ffprobeOutput
	var diagnostic probeDiagnostic
	cmd.Stderr = &diagnostic
	cmd.Stdout = &output
	started := time.Now()
	err := winproc.RunInProcessGroup(cmd)
	meta := ProbeMetadata{Latency: time.Since(started)}
	if output.truncated {
		return meta, errFFprobeOutputLimit
	}
	if err != nil {
		if ctx.Err() != nil {
			return meta, ctx.Err()
		}
		if code := probeHTTPStatus.FindSubmatch(diagnostic); len(code) > 0 {
			return meta, fmt.Errorf("running ffprobe: %w %s: %w", errDefinitiveProbeHTTP, code[1], err)
		}
		return meta, fmt.Errorf("running ffprobe: %w", err)
	}
	return parseMediaMetadata(meta, output.data.Bytes())
}

// mediaProbeArgs builds the FFprobe command line. Scan runs request a small demuxer
// probe window so a stalled live stream cannot occupy a worker for the whole timeout.
func mediaProbeArgs(scheme, inputTarget string, httpArgs []string, rtspOverTCP, fast bool) []string {
	args := []string{"-v", "warning", "-print_format", "json", "-show_entries", probeEntries}
	if fast {
		args = append(args, "-probesize", "512k", "-analyzeduration", "1000000")
	}
	switch scheme {
	case "http", "https":
		args = append(args, httpArgs...)
	case "rtsp", "rtsps":
		if rtspOverTCP {
			args = append(args, "-rtsp_transport", "tcp")
		}
	}
	return append(args, "-protocol_whitelist", probeProtocolWhitelist, "-i", inputTarget)
}

func mediaHTTPArgs(userAgent string, headers map[string]string) ([]string, error) {
	if strings.ContainsAny(userAgent, "\r\n\x00") {
		return nil, &ConfigurationError{
			Reason: ConfigurationReasonInvalidUserAgent,
			Detail: "invalid User-Agent for media probe",
		}
	}
	for name, value := range headers {
		if strings.ContainsAny(name+value, "\r\n\x00") {
			return nil, &ConfigurationError{
				Reason: ConfigurationReasonInvalidHeader,
				Detail: fmt.Sprintf("invalid media probe header %q", name),
			}
		}
	}
	req := &http.Request{Header: make(http.Header)}
	source.ApplyHeaders(req, headers, userAgent)
	args := []string{"-user_agent", req.Header.Get("User-Agent")}
	req.Header.Del("User-Agent")
	for name := range req.Header {
		if _, forbidden := probeForbiddenHeaders[strings.ToLower(strings.TrimSpace(name))]; forbidden {
			req.Header.Del(name)
		}
	}
	var lines strings.Builder
	if err := req.Header.Write(&lines); err != nil {
		return nil, fmt.Errorf("encoding media probe headers: %w", err)
	}
	return append(args, "-headers", lines.String()), nil
}

const probeEntries = "stream=codec_type,codec_name,width,height,avg_frame_rate,r_frame_rate,channel_layout,channels:stream_disposition=attached_pic"

var errDefinitiveProbeHTTP = errors.New("HTTP status")
var probeHTTPStatus = regexp.MustCompile(`(?:HTTP error |Server returned )(401|403|404|410)\b`)

// Retain only bounded diagnostics for retry classification. Raw stderr can
// include a credentialed URL and must never be included in the reported error.
type probeDiagnostic []byte

func (d *probeDiagnostic) Write(p []byte) (int, error) {
	const limit = 8192
	*d = append(*d, p[:min(len(p), limit-len(*d))]...)
	return len(p), nil
}

type ffprobeOutput struct {
	data      bytes.Buffer
	truncated bool
}

func (out *ffprobeOutput) Write(p []byte) (int, error) {
	limit := maxFFprobeBytes - out.data.Len()
	if len(p) > limit {
		out.truncated = true
		n, _ := out.data.Write(p[:limit])
		return n, errFFprobeOutputLimit
	}
	return out.data.Write(p)
}

func parseMediaMetadata(meta ProbeMetadata, data []byte) (ProbeMetadata, error) {
	if !ojson.ValidBytes(data) {
		return meta, &MediaProbeError{
			Reason: MediaProbeReasonDecodeFailed,
			Detail: "ffprobe returned invalid JSON metadata",
		}
	}
	var video, audio ojson.Result
	for _, stream := range ojson.ParseBytes(data).Get("streams").Array() {
		switch stream.Get("codec_type").String() {
		case "video":
			if !video.Exists() && stream.Get("disposition.attached_pic").Int() == 0 {
				video = stream
			}
		case "audio":
			if !audio.Exists() {
				audio = stream
			}
		}
	}
	if !video.Exists() && !audio.Exists() {
		return meta, &MediaProbeError{
			Reason: MediaProbeReasonNoMediaStream,
			Detail: ErrNoMediaStream.Error(),
			Err:    ErrNoMediaStream,
		}
	}
	if video.Exists() {
		meta.Codec = video.Get("codec_name").String()
		meta.Width = int(video.Get("width").Int())
		meta.Height = int(video.Get("height").Int())
		meta.DPI = FormatDPI(meta.Width, meta.Height)
		meta.FPS = parseFrameRate(video.Get("avg_frame_rate").String())
		if meta.FPS == 0 {
			meta.FPS = parseFrameRate(video.Get("r_frame_rate").String())
		}
	} else {
		meta.Codec = audio.Get("codec_name").String()
	}
	meta.AudioLayout = strings.TrimSpace(audio.Get("channel_layout").String())
	if meta.AudioLayout == "" || meta.AudioLayout == "unknown" {
		meta.AudioLayout = ""
		switch channels := audio.Get("channels").Int(); {
		case channels == 1:
			meta.AudioLayout = "1 channel"
		case channels > 1:
			meta.AudioLayout = strconv.FormatInt(channels, 10) + " channels"
		}
	}
	return meta, nil
}

func parseFrameRate(value string) float64 {
	numerator, denominator, fraction := strings.Cut(value, "/")
	rate, err := strconv.ParseFloat(numerator, 64)
	if err != nil {
		return 0
	}
	if fraction {
		divisor, err := strconv.ParseFloat(denominator, 64)
		if err != nil || divisor <= 0 {
			return 0
		}
		rate /= divisor
	}
	if rate <= 0 || math.IsInf(rate, 0) || math.IsNaN(rate) {
		return 0
	}
	return rate
}
