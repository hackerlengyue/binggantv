package m3u

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"math"
	"math/bits"
	"net/netip"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"

	"binggantv/internal/model"
)

// knownChannelAttrKeys holds the kebab-case attributes imported from #EXTINF
// lines. Attribute parsing itself is a hand-written scanner (see
// parseQuotedAttrsInto) so the hot path never pays regexp bookkeeping costs.
var knownChannelAttrKeys = map[string]struct{}{
	model.KeyTvgID:                {},
	model.KeyTvgName:              {},
	model.KeyTvgLogo:              {},
	model.KeyTvgCountry:           {},
	model.KeyTvgLanguage:          {},
	model.KeyTvgChno:              {},
	model.KeyTvgShift:             {},
	model.KeyGroupTitle:           {},
	model.KeyCatchup:              {},
	model.KeyCatchupSource:        {},
	model.KeyHTTPUserAgent:        {},
	model.KeyHTTPUserAgentLiteral: {},
	model.KeyHTTPReferrer:         {},
	model.KeyHTTPHeader:           {},
	keyHTTPOriginAttr:             {},
	model.KeyHTTPProxy:            {},
	model.KeySOCKS5Proxy:          {},
	model.KeyIsFusion:             {},
	model.KeyFusionVideo:          {},
	model.KeyFusionAudio:          {},
	model.KeyVideoDelay:           {},
	model.KeyAudioDelay:           {},
	model.KeyMediaMode:            {},
	model.KeyMediaDurationSec:     {},
	model.KeyMediaID:              {},
}

const (
	keyKankanRouteMarker = "x-kankan-route"
	keyKankanSplitFusion = "x-kankan-split-fusion"
	keyKankanNameMarker  = "x-kankan-name"
	keyKankanEPGList     = "x-kankan-epg-list"
	keyHTTPRefererAlias  = "http-referer"
	keyHTTPOriginAttr    = "http-origin"
	keyCatchupTypeAlias  = "catchup-type"
)

// Parsing resource limits. They keep hostile or corrupted playlists from
// consuming unbounded CPU or memory while leaving generous headroom for real
// IPTV sources (even the largest public playlists stay well under these caps).
const (
	// maxPlaylistLineBytes caps a single physical playlist line (including its
	// terminator). Longer lines are rejected instead of being assembled in
	// unbounded memory.
	maxPlaylistLineBytes = 1 << 20 // 1 MiB

	// maxPlaylistEPGURLs caps the number of EPG sources a playlist can declare.
	maxPlaylistEPGURLs = 64

	// MaxConfigEPGURLs bounds the guide list in merged configs and backups.
	MaxConfigEPGURLs = 256

	// maxParsedChannels caps primary channels plus alternate routes across the
	// whole playlist, bounding peak heap for playlists made of millions of
	// tiny entries.
	maxParsedChannels = 250_000

	// MaxSubChannelsPerChannel caps alternate routes attached to any single
	// channel (via '#' multi-route lines or x-kankan-route="1" entries),
	// preventing single-channel quadratic cloning and JSON blowup while
	// preserving large merged channels (e.g. 4,000-route round6 regression).
	MaxSubChannelsPerChannel = 8_192

	// maxTotalParsedBytes caps cumulative materialized channel + sub-channel
	// string bytes across a playlist so large inherited metadata (e.g. a 500 KB
	// name or group-title duplicated across many routes) cannot amplify into
	// gigabytes of heap before rejection.
	maxTotalParsedBytes = 64 << 20 // 64 MiB

	// maxNamedLineProbes caps how many full URL validations one TXT channel
	// line may spend, so crafted lines full of scheme-like comma positions
	// cannot rescan the line tail quadratically.
	maxNamedLineProbes = 64

	// maxChannelMapHint caps the initial map capacity of one imported channel.
	// The hint follows only the supported attributes that are actually retained,
	// never the raw parsed count of the line.
	maxChannelMapHint = 12
)

// Sentinel causes wrapped in model.SourceError (errors.Is reaches them).
var (
	// ErrLineTooLong reports a single playlist line above maxPlaylistLineBytes.
	ErrLineTooLong = errors.New("m3u: playlist line exceeds 1 MiB")
	// ErrTooManyChannels reports a playlist above maxParsedChannels entries or
	// a single channel above MaxSubChannelsPerChannel alternate routes.
	ErrTooManyChannels = errors.New("m3u: playlist exceeds channel or route limit")
	// ErrPlaylistTooLarge reports a playlist whose materialized channels exceed
	// maxTotalParsedBytes.
	ErrPlaylistTooLarge = errors.New("m3u: playlist materialized size exceeds 64 MiB")
)

func channelMaterializedBytes(ch model.Channel) int {
	total := 0
	for k, v := range ch {
		if k == model.KeySubChannels || k == model.KeySubChannelsCount {
			continue
		}
		total += len(k) + len(v)
	}
	return total
}

// checkChannelBudget enforces per-channel route count, total channel/route count,
// and materialized byte limits BEFORE cloning or JSON-marshaling alternate routes.
// extraOriginBytes is the total materialized Origin header cost across the routes,
// already limited to the sources applyRouteAndOrigins really appends so an
// overridden fallback cannot overcharge the byte budget.
func checkChannelBudget(totalChannels, totalBytes *int, ch model.Channel, routes []streamRoute, extraOriginBytes int) error {
	if len(routes) == 0 {
		return nil
	}
	subCount := len(routes) - 1
	if subCount > MaxSubChannelsPerChannel {
		return ErrTooManyChannels
	}
	if *totalChannels+len(routes) > maxParsedChannels {
		return ErrTooManyChannels
	}
	baseBytes := int64(channelMaterializedBytes(ch))
	routeBytes := int64(extraOriginBytes)
	for _, route := range routes {
		routeBytes += int64(route.materializedBytes())
	}
	// Account for both the in-memory channel/sub-channel maps and the JSON
	// copy stored inside KeySubChannels when subCount > 0.
	est := baseBytes*int64(len(routes)) + routeBytes
	if subCount > 0 {
		est += baseBytes*int64(subCount) + routeBytes
	}
	if int64(*totalBytes)+est > maxTotalParsedBytes {
		return ErrPlaylistTooLarge
	}
	*totalChannels += len(routes)
	*totalBytes += int(est)
	return nil
}

// trimLeadingSpace removes leading whitespace using the same definition as
// strings.TrimSpace, but never rescans the tail of the string. Summed over
// every '#' or ',' in a line the skipped runs are disjoint, so callers stay
// linear even on crafted input.
func trimLeadingSpace(s string) string {
	for len(s) > 0 {
		c := s[0]
		if c < utf8.RuneSelf {
			if c != ' ' && c != '\t' && c != '\n' && c != '\v' && c != '\f' && c != '\r' {
				return s
			}
			s = s[1:]
			continue
		}
		r, size := utf8.DecodeRuneInString(s)
		if !unicode.IsSpace(r) {
			return s
		}
		s = s[size:]
	}
	return s
}

// isAttrNameByte reports whether b belongs to the [A-Za-z0-9_-] attribute-name
// class of the original `(?:^|\s)([A-Za-z0-9_-]+)="([^"]*)"` pattern.
func isAttrNameByte(b byte) bool {
	return b >= 'a' && b <= 'z' ||
		b >= 'A' && b <= 'Z' ||
		b >= '0' && b <= '9' ||
		b == '-' || b == '_'
}

// isAttrBoundaryByte mirrors the regexp `\s` class that may precede an
// attribute name: space, tab, newline, form feed or carriage return.
func isAttrBoundaryByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\f', '\r':
		return true
	}
	return false
}

// parseQuotedAttrsInto extracts double-quoted `name="value"` attributes from
// raw into dst, lowercasing names and keeping the first occurrence of each
// name. It is semantically identical to matching the historical regexp
// `(?:^|\s)([A-Za-z0-9_-]+)="([^"]*)"` repeatedly (leftmost, non-overlapping)
// but allocates nothing beyond lowercased names and unescaped values.
func parseQuotedAttrsInto(dst map[string]string, raw string) {
	scanQuotedAttrs(dst, raw, nil)
}

// isChannelAttrKey reports whether a lowercased #EXTINF attribute is imported
// into channels (or is one of the internal x-kankan-* markers).
func isChannelAttrKey(key string) bool {
	if _, ok := knownChannelAttrKeys[key]; ok {
		return true
	}
	return key == keyKankanRouteMarker || key == keyKankanSplitFusion || key == keyKankanNameMarker || key == keyCatchupTypeAlias || isSingleLineHeaderAttr(key)
}

// parseChannelAttrsInto extracts the recognized #EXTINF attributes from raw
// into dst. The entire (line-length-bounded) attribute section is scanned and
// unsupported names are skipped without occupying map space and without ending
// the scan, so recognized attributes are always imported no matter how many
// unknown attributes precede them, while a hostile line full of custom keys
// still cannot grow the reusable scratch map.
//
// Forwarded header attributes are additionally rejected at scan time when the
// raw value would decode into a CR/LF: dst is reused across lines, so a value
// that was only deleted after the fact could survive into a later entry.
func parseChannelAttrsInto(dst map[string]string, raw string) {
	scanQuotedAttrsFiltered(dst, raw, isChannelAttrKey, isSingleLineHeaderAttr, headerAttrLikelyInjects)
	sanitizeSingleLineHeaderAttrs(dst)
	applyPlaylistAttrAliases(dst)
	if value, ok := dst[model.KeyHTTPHeader]; ok {
		dst[model.KeyHTTPHeader] = sanitizePlaylistHeaderAttribute(value)
	}
}

func applyPlaylistAttrAliases(attrs map[string]string) {
	if attrs[model.KeyHTTPReferrer] == "" && attrs[keyHTTPRefererAlias] != "" {
		attrs[model.KeyHTTPReferrer] = attrs[keyHTTPRefererAlias]
	}
	if attrs[model.KeyCatchup] == "" && attrs[keyCatchupTypeAlias] != "" {
		attrs[model.KeyCatchup] = attrs[keyCatchupTypeAlias]
	}
}

var singleLineHeaderAttrs = [...]string{
	model.KeyHTTPUserAgent,
	model.KeyHTTPReferrer,
	keyHTTPRefererAlias,
	keyHTTPOriginAttr,
}

// hasHeaderInjection reports whether value carries a line break or NUL. Those are the
// only bytes that can split one header into two on the wire, so they are the injection
// test used for values that legitimately contain spaces or high bytes (which are
// forgiving in a User-Agent/Referer, but never a CR/LF/NUL).
func hasHeaderInjection(value string) bool {
	return strings.ContainsAny(value, "\r\n\x00")
}

// hasUnsafeHeaderValue reports whether value carries a line break or NUL, or otherwise
// fails RFC 7230 field-value grammar. Use it for values that become generic header lines.
func hasUnsafeHeaderValue(value string) bool {
	return hasHeaderInjection(value) || !httpguts.ValidHeaderFieldValue(value)
}

func isASCIIControl(r rune) bool {
	return r < 0x20 || r == 0x7f
}

// stripMultilineAttrControls cleans a decoded attribute value that may keep
// real line breaks. CR, LF, CRLF and tab round-trip exactly; every other ASCII
// control byte (including NUL, VT and DEL) is dropped. Only ASCII bytes are
// inspected, so UTF-8 sequences pass through unchanged.
func stripMultilineAttrControls(s string) string {
	if !strings.ContainsFunc(s, isASCIIControl) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\r' || c == '\n' || c == '\t':
			b.WriteByte(c)
		case c < 0x20 || c == 0x7f:
			// Other controls carry no display meaning; drop them.
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// stripSingleLineAttrControls cleans a decoded attribute value that may not
// span lines. Line-breaking and spacing controls become a space so a wrapped
// title keeps its word spacing; every other ASCII control byte is dropped.
// Only ASCII bytes are inspected, so UTF-8 sequences pass through unchanged.
func stripSingleLineAttrControls(s string) string {
	if !strings.ContainsFunc(s, isASCIIControl) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\r' || c == '\n' || c == '\t':
			b.WriteByte(' ')
		case c < 0x20 || c == 0x7f:
			// Other controls carry no display meaning; drop them.
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isPlaylistProxyOption(key string) bool {
	return key == model.KeyHTTPProxy || key == model.KeySOCKS5Proxy
}

// headerAttrLikelyInjects reports whether a raw (still entity-encoded) value would decode
// into a line break. The check runs on the raw text because scanQuotedAttrs shares one
// reusable scratch map across every #EXTINF line of a playlist, so a rejected value can
// still sit in the map while the next line is scanned. Deciding on the raw text lets the
// scanner stop at the attribute instead of writing it, so nothing hostile is ever stored.
func headerAttrLikelyInjects(rawValue string) bool {
	return hasHeaderInjection(rawValue) || strings.Contains(rawValue, "&#13;") || strings.Contains(rawValue, "&#10;")
}

func isSingleLineHeaderAttr(key string) bool {
	switch key {
	case model.KeyHTTPUserAgent, model.KeyHTTPReferrer, keyHTTPRefererAlias, keyHTTPOriginAttr:
		return true
	default:
		return false
	}
}

func sanitizeSingleLineHeaderAttrs(attrs map[string]string) {
	for _, key := range singleLineHeaderAttrs {
		if value, ok := attrs[key]; ok && (hasUnsafeHeaderValue(value) || headerAttrLikelyInjects(value)) {
			delete(attrs, key)
		}
	}
}

// scanQuotedAttrs is the hand-written scanner shared by the header and channel
// attribute parsers. A nil keep stores every attribute name; otherwise only
// names accepted by keep are stored.
func scanQuotedAttrs(dst map[string]string, raw string, keep func(string) bool) {
	scanQuotedAttrsFiltered(dst, raw, keep, nil, nil)
}

// scanQuotedAttrsFiltered is scanQuotedAttrs with a pre-decode value rejection:
// when a name accepted by rejectName carries a raw value accepted by rejectRaw,
// the attribute is skipped entirely instead of being stored and deleted later.
// That matters for a map reused across lines, where a rejected value could
// otherwise survive into the next line that omits the attribute.
func scanQuotedAttrsFiltered(dst map[string]string, raw string, keep, rejectName func(string) bool, rejectRaw func(string) bool) {
	for i := 0; i < len(raw); {
		// A name may only begin at the start of raw or right after ASCII
		// whitespace, so only the first byte of a name-byte run is a
		// candidate. Positions inside a run cannot begin a match because
		// their predecessor is itself a name byte.
		for i < len(raw) && (!isAttrNameByte(raw[i]) || (i > 0 && !isAttrBoundaryByte(raw[i-1]))) {
			i++
		}
		if i >= len(raw) {
			return
		}
		nameStart := i
		j := nameStart
		for j < len(raw) && isAttrNameByte(raw[j]) {
			j++
		}
		if j+2 > len(raw) || raw[j] != '=' || raw[j+1] != '"' {
			i = j
			continue
		}
		valueStart := j + 2
		rel := strings.IndexByte(raw[valueStart:], '"')
		if rel < 0 {
			// Unterminated value: the token is not an attribute. Continue one
			// byte later because the value itself may contain a boundary.
			i++
			continue
		}
		valueEnd := valueStart + rel
		key := strings.ToLower(raw[nameStart:j])
		if keep != nil && !keep(key) {
			i = valueEnd + 1
			continue
		}
		if rejectName != nil && rejectName(key) && rejectRaw != nil && rejectRaw(raw[valueStart:valueEnd]) {
			// Drop the attribute at scan time so neither the reusable scratch
			// map nor a fresh map ever holds the hostile value.
			delete(dst, key)
			i = valueEnd + 1
			continue
		}
		if _, exists := dst[key]; !exists {
			value := unescapeAttr(raw[valueStart:valueEnd])
			isProxy := isPlaylistProxyOption(key)
			// Channel attributes are single-line values, and character
			// references are decoded above, after the physical line was read.
			// The scrub therefore has to run on the decoded value: otherwise
			// an entity-encoded CR/LF (&#13;&#10;) or control byte survives
			// into the channel map and eventually into SQLite. The internal
			// x-kankan-name marker that round-trips wrapped titles keeps its
			// decoded line breaks but loses every other control byte.
			// http-header is not scrubbed here: its lines are validated below
			// by sanitizePlaylistHeaderAttribute, which drops a line carrying
			// an unsafe byte instead of silently repairing it. Playlist-header
			// attributes such as url-tvg are not scrubbed either.
			switch {
			case keep != nil && key == keyKankanNameMarker:
				value = stripMultilineAttrControls(value)
			case keep != nil && !isSingleLineHeaderAttr(key) && key != model.KeyHTTPHeader && !isProxy:
				value = stripSingleLineAttrControls(value)
			}
			if !isProxy || !strings.ContainsFunc(value, isASCIIControl) {
				dst[key] = value
			}
		}
		i = valueEnd + 1
	}
}

// parseQuotedAttrs returns all attributes in raw, or nil when raw has none.
func parseQuotedAttrs(raw string) map[string]string {
	if !strings.Contains(raw, `="`) {
		return nil
	}
	out := make(map[string]string, 8)
	parseQuotedAttrsInto(out, raw)
	if len(out) == 0 {
		return nil
	}
	return out
}

// exportAttrOrder defines the stable attribute order for lossless M3U round-trips.
var exportAttrOrder = []string{
	model.KeyTvgID,
	model.KeyTvgName,
	model.KeyTvgLogo,
	model.KeyTvgCountry,
	model.KeyTvgLanguage,
	model.KeyTvgChno,
	model.KeyTvgShift,
	model.KeyGroupTitle,
	model.KeyCatchup,
	model.KeyCatchupSource,
	model.KeyHTTPUserAgent,
	model.KeyHTTPUserAgentLiteral,
	model.KeyHTTPReferrer,
	model.KeyHTTPHeader,
	model.KeyHTTPProxy,
	model.KeySOCKS5Proxy,
	model.KeyIsFusion,
	model.KeyFusionVideo,
	model.KeyFusionAudio,
	model.KeyVideoDelay,
	model.KeyAudioDelay,
	model.KeyMediaMode,
	model.KeyMediaDurationSec,
	model.KeyMediaID,
}

// ParseBytes decodes arbitrary charset bytes and parses either M3U or TXT playlists.
func ParseBytes(raw []byte) (*model.PlaylistResult, error) {
	return ParseBytesWithBase(raw, nil)
}

// ParseBytesWithBase resolves relative stream and logo URLs against the playlist URL.
func ParseBytesWithBase(raw []byte, base *url.URL) (*model.PlaylistResult, error) {
	return parseReader(bytes.NewReader(decodeToUTF8Bytes(raw)), base)
}

// ParseString parses UTF-8 M3U or TXT playlist text into a unified PlaylistResult.
func ParseString(content string) (*model.PlaylistResult, error) {
	return ParseReader(strings.NewReader(content))
}

// ParseReader streams a playlist line-by-line using bufio.Reader (no 64KB line limit).
func ParseReader(r io.Reader) (*model.PlaylistResult, error) {
	return parseReader(r, nil)
}

func playlistLine(line string) string {
	return strings.TrimSpace(strings.TrimPrefix(trimLeadingSpace(line), "\uFEFF"))
}

func parseReader(r io.Reader, base *url.URL) (*model.PlaylistResult, error) {
	lr := newPlaylistLineReader(r)

	var firstNonEmpty string
	// firstLine keeps the physical first line (minus its line terminator and
	// leading whitespace) for the TXT parser, whose route tail validation must
	// see a trailing tab or VT exactly as it does on every later line.
	var firstLine string
	for {
		line, err := lr.readLine()
		if err != nil && err != io.EOF {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: err}
		}
		raw := strings.TrimPrefix(trimLeadingSpace(line), "\uFEFF")
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			firstNonEmpty = trimmed
			firstLine = raw
			break
		}
		if err == io.EOF {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent}
		}
	}

	// Quick reject obvious HTML error pages.
	lowerFirst := strings.ToLower(firstNonEmpty)
	if strings.HasPrefix(lowerFirst, "<!doctype html") || strings.HasPrefix(lowerFirst, "<html") {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Detail: "返回内容为 HTML 网页而非直播源列表"}
	}

	if strings.HasPrefix(strings.ToUpper(firstNonEmpty), "#EXTM3U") {
		return parseM3U(firstNonEmpty, lr, base)
	}
	return parseTXT(firstLine, lr, base)
}

func parseM3U(headerLine string, lr *playlistLineReader, base *url.URL) (*model.PlaylistResult, error) {
	res := &model.PlaylistResult{}

	// Parse #EXTM3U header global attributes using exact delimiter-bounded tokens.
	hdrAttrs := parseQuotedAttrs(headerLine)
	sanitizeSingleLineHeaderAttrs(hdrAttrs)
	applyPlaylistAttrAliases(hdrAttrs)
	res.URLTvgs = parseHeaderEPGURLs(hdrAttrs)

	res.Catchup = hdrAttrs[model.KeyCatchup]
	res.CatchupSource = hdrAttrs[model.KeyCatchupSource]
	globalUA := hdrAttrs[model.KeyHTTPUserAgent]
	globalRef := hdrAttrs[model.KeyHTTPReferrer]
	globalOrigin := hdrAttrs[keyHTTPOriginAttr]
	globalProxy := hdrAttrs[model.KeyHTTPProxy]
	globalSOCKS5 := hdrAttrs[model.KeySOCKS5Proxy]
	globalShift := hdrAttrs[model.KeyTvgShift]

	var (
		hasInfo           bool
		currentInfo       string
		infoComma         int
		infoContinued     strings.Builder
		infoOpenQuote     bool
		currentExtGrp     string
		pendingOptions    playlistRequestOptions
		pendingHeaders    strings.Builder
		pendingExtGrp     string
		pendingSubs       []model.Channel
		canAttachAltRoute bool
	)

	// attrScratch is reused for every #EXTINF line so parsing a playlist does
	// not allocate one throwaway attribute map per channel.
	attrScratch := make(map[string]string, 24)

	var routeScratch [1]streamRoute

	resetPendingEntry := func() {
		hasInfo = false
		currentInfo = ""
		infoContinued.Reset()
		infoOpenQuote = false
		pendingOptions = playlistRequestOptions{}
		pendingHeaders.Reset()
		pendingExtGrp = ""
	}
	flushPendingSubs := func() {
		if len(pendingSubs) > 0 && len(res.Channels) > 0 {
			res.Channels[len(res.Channels)-1].SetSubChannels(pendingSubs)
			pendingSubs = nil
		}
	}

	// totalChannels counts primary channels plus alternate routes and
	// totalParsedBytes tracks materialized metadata bytes so hostile playlists
	// are rejected BEFORE cloning or JSON-marshaling large route slices.
	totalChannels := 0
	totalParsedBytes := 0

	for {
		line, err := lr.readLine()
		if err != nil && err != io.EOF {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: err}
		}
		trimmed := playlistLine(line)
		if trimmed != "" {
			if infoOpenQuote && trimmed[0] != '#' && !looksLikePlaylistStream(trimmed, base) {
				if infoContinued.Len() == 0 {
					infoContinued.WriteString(currentInfo)
				}
				if infoContinued.Len()+1+len(trimmed) > maxPlaylistLineBytes {
					return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: ErrLineTooLong}
				}
				infoContinued.WriteByte('\n')
				infoContinued.WriteString(trimmed)
				currentInfo = infoContinued.String()
				comma, open := scanExtInfSeparator(trimmed, true)
				infoOpenQuote = open
				if comma >= 0 {
					infoComma = len(currentInfo) - len(trimmed) + comma
				}
				if err == io.EOF {
					break
				}
				continue
			}
			infoOpenQuote = false
			// Case-insensitive directive detection without allocating an
			// uppercased copy of every playlist line.
			switch {
			case isExtInfDirective(trimmed):
				// If a previous #EXTINF had no source URL, discard it cleanly and sever
				// alternate-route attachment to any earlier primary channel. The
				// abandoned entry's #EXTVLCOPT overrides go with it, so they can never
				// leak into the entry that replaces it.
				if hasInfo {
					flushPendingSubs()
					canAttachAltRoute = false
					resetPendingEntry()
				}
				// A clean state=header -> state=info transition keeps pending
				// #EXTVLCOPT UA/Referer options: APTV accumulates player options
				// before the entry header, so
				//   #EXTVLCOPT:http-user-agent=...
				//   #EXTINF:-1,channel
				//   http://...
				// must still apply the option to that channel. They are consumed
				// (and cleared) only by the stream URL below.
				currentInfo = trimmed
				infoComma, infoOpenQuote = scanExtInfSeparator(trimmed, false)
				hasInfo = true
				pendingExtGrp = ""
			case hasASCIIPrefixFold(trimmed, "#extgrp:"):
				grp := strings.TrimSpace(trimmed[len("#EXTGRP:"):])
				// #EXTGRP persists for following entries; when an entry header is
				// already open it also becomes that entry's own group, which wins
				// over the batch group but still loses to group-title.
				currentExtGrp = grp
				if hasInfo {
					pendingExtGrp = grp
				}
			case hasASCIIPrefixFold(trimmed, "#extvlcopt:"), hasASCIIPrefixFold(trimmed, "#kodiprop:"):
				_, opt, _ := strings.Cut(line, ":")
				if k, v, ok := strings.Cut(opt, "="); ok {
					k = strings.ToLower(strings.TrimSpace(k))
					kodiHeaders := k == "inputstream.adaptive.stream_headers" || k == "inputstream.ffmpegdirect.stream_headers" ||
						k == "inputstream.adaptive.common_headers" || k == "inputstream.adaptive.manifest_headers"
					if hasASCIIPrefixFold(trimmed, "#kodiprop:") && kodiHeaders {
						options, _ := parsePlaylistHeaderOptions(unquotePlaylistOption(v))
						if pendingHeaders.Len()+len(options.headers)+1 > maxPlaylistLineBytes {
							return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: ErrLineTooLong}
						}
						options.merge(&pendingOptions)
						appendPlaylistHeaders(&pendingHeaders, options.headers)
					} else {
						pendingOptions.setOption(k, v)
					}
				}
			case trimmed[0] == '#':
				// Ignore private APTV metadata and other comments / metadata.
			default:
				// The physical URI line keeps the trailing control whitespace
				// playlistLine trims, so a pipe option value ending in a tab or
				// VT reaches validation and is refused instead of silently
				// repaired into an Origin header.
				uriLine := strings.TrimPrefix(trimLeadingSpace(line), "\uFEFF")
				if routes := parseStreamRoutesInto(uriLine, base, routeScratch[:0]); len(routes) > 0 {
					var attrPart, titlePart string
					if hasInfo {
						attrPart = currentInfo
						if infoComma >= 0 {
							attrPart = currentInfo[:infoComma]
							titlePart = strings.TrimSpace(currentInfo[infoComma+1:])
						}
						parseChannelAttrsInto(attrScratch, attrPart)
						importExtInfDuration(attrScratch, attrPart)
					}
					// The dedicated Origin sources are settled after the routes'
					// explicit headers; capture them before the scratch map is
					// cleared, then charge the parse budget for exactly the header
					// bytes those sources will append.
					entryOrigin := attrScratch[keyHTTPOriginAttr]
					ch := buildM3UChannelMeta(attrScratch, titlePart, hasInfo, pendingExtGrp, currentExtGrp,
						pendingOptions, pendingHeaders.String(), globalUA, globalRef, globalProxy, globalSOCKS5)
					if ch[model.KeyTvgShift] == "" && globalShift != "" {
						ch[model.KeyTvgShift] = globalShift
					}
					if logo := sanitizePlaylistLogo(ch[model.KeyTvgLogo], base); logo != "" {
						ch[model.KeyTvgLogo] = logo
					} else {
						delete(ch, model.KeyTvgLogo)
					}
					isAltRoute := hasInfo && attrScratch[keyKankanRouteMarker] == "1"
					splitFusion := hasInfo && attrScratch[keyKankanSplitFusion] == "1" && len(routes) == 1 &&
						routes[0].url == splitFusionExportURL(ch)
					clear(attrScratch)
					originExtra := 0
					for _, route := range routes {
						originExtra += routeOriginHeaderBytes(ch[model.KeyHTTPHeader], route, entryOrigin, pendingOptions.origin, globalOrigin)
					}
					if berr := checkChannelBudget(&totalChannels, &totalParsedBytes, ch, routes, originExtra); berr != nil {
						return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: berr}
					}
					if isAltRoute && canAttachAltRoute && len(res.Channels) > 0 {
						if pendingSubs == nil {
							pendingSubs = res.Channels[len(res.Channels)-1].SubChannels()
						}
						// Every '#'-delimited URL on the line becomes its own flat
						// alternate route, so all of them share the per-channel cap
						// and no route may be dropped to dodge it.
						if len(pendingSubs)+len(routes) > MaxSubChannelsPerChannel {
							return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: ErrTooManyChannels}
						}
						// Account for the JSON serialization copy produced by
						// flushPendingSubs for every appended route.
						baseAltBytes := channelMaterializedBytes(ch)
						altJSONBytes := 0
						for _, route := range routes {
							altJSONBytes += baseAltBytes + route.materializedBytes() +
								routeOriginHeaderBytes(ch[model.KeyHTTPHeader], route, entryOrigin, pendingOptions.origin, globalOrigin)
						}
						if int64(totalParsedBytes)+int64(altJSONBytes) > maxTotalParsedBytes {
							return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: ErrPlaylistTooLarge}
						}
						totalParsedBytes += altJSONBytes
						for i, route := range routes {
							alt := ch
							if i < len(routes)-1 {
								alt = ch.Clone()
							}
							route.applyRouteAndOrigins(alt, entryOrigin, pendingOptions.origin, globalOrigin)
							if splitFusion {
								delete(alt, model.KeyURL)
							}
							alt.EnsureKey()
							pendingSubs = append(pendingSubs, alt)
						}
					} else {
						applyStreamRoutesWithOrigins(ch, routes, entryOrigin, pendingOptions.origin, globalOrigin)
						if splitFusion {
							delete(ch, model.KeyURL)
						}
						ch.EnsureKey()
						flushPendingSubs()
						res.Channels = append(res.Channels, ch)
						canAttachAltRoute = true
					}
				} else {
					// Malformed non-comment line consumes any pending entry metadata and closes
					// any open alternate-route block so neither metadata nor subsequent alt routes
					// can attach to an unrelated preceding channel.
					flushPendingSubs()
					canAttachAltRoute = false
				}
				resetPendingEntry()
			}
		}

		if err == io.EOF {
			break
		}
	}
	flushPendingSubs()

	if len(res.Channels) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels}
	}
	finalizePlaylist(res)
	return res, nil
}

func buildM3UChannelMeta(
	attrs map[string]string,
	titlePart string,
	hasInfo bool,
	entryExtGrp, batchExtGrp string,
	pending playlistRequestOptions,
	pendingHeaders string,
	globalUA, globalRef, globalProxy, globalSOCKS5 string,
) model.Channel {
	// Size the channel map from the attributes that will actually be retained,
	// never from the raw parsed count: a hostile #EXTINF line carrying hundreds of
	// unknown keys would otherwise force a large map bucket allocation for every
	// channel while the retained channel stays tiny. Supported attributes are
	// bounded by knownChannelAttrKeys, and the hint is capped so even that stays
	// small.
	// The display name, URL, and channel key are always set after the attributes.
	type channelAttr struct{ key, value string }
	var attrScratch [maxChannelMapHint]channelAttr
	retained := attrScratch[:0]
	if hasInfo {
		for key, value := range attrs {
			if _, ok := knownChannelAttrKeys[key]; ok && value != "" {
				retained = append(retained, channelAttr{key, value})
			}
		}
	}
	hint := 3 + len(retained)
	if attrs[model.KeyGroupTitle] == "" {
		hint++
	}
	if attrs[model.KeyHTTPUserAgent] == "" && (pending.userAgent != "" || globalUA != "") {
		hint++
	}
	if attrs[model.KeyHTTPReferrer] == "" && (pending.referrer != "" || globalRef != "") {
		hint++
	}
	if attrs[model.KeyHTTPProxy] == "" && (pending.proxy != "" || globalProxy != "") {
		hint++
	}
	if attrs[model.KeyHTTPHeader] == "" && pendingHeaders != "" {
		hint++
	}
	if attrs[model.KeySOCKS5Proxy] == "" && (pending.socks5Proxy != "" || globalSOCKS5 != "") {
		hint++
	}
	ch := make(model.Channel, min(hint, maxChannelMapHint))
	if hasInfo {
		for _, attr := range retained {
			ch[attr.key] = attr.value
		}
		if exactName := attrs[keyKankanNameMarker]; exactName != "" {
			ch[model.KeyName] = exactName
		} else if titlePart != "" {
			ch[model.KeyName] = titlePart
		}
	}

	// Group priority: group-title > entry #EXTGRP > batch #EXTGRP > 未分类.
	if strings.TrimSpace(ch[model.KeyGroupTitle]) == "" {
		switch {
		case entryExtGrp != "":
			ch[model.KeyGroupTitle] = entryExtGrp
		case batchExtGrp != "":
			ch[model.KeyGroupTitle] = batchExtGrp
		default:
			ch[model.KeyGroupTitle] = model.DefaultUncategorizedGroup
		}
	}

	// Name fallback: display name > tvg-name > 无标题.
	if strings.TrimSpace(ch[model.KeyName]) == "" {
		if tn := strings.TrimSpace(ch[model.KeyTvgName]); tn != "" {
			ch[model.KeyName] = tn
		} else {
			ch[model.KeyName] = model.DefaultUntitledChannel
		}
	}

	// Retain the literal User-Agent marker only for an explicit #EXTINF
	// http-user-agent attribute with value "1", never for a rejected attribute
	// that fell back to a playlist/header default.
	if ch[model.KeyHTTPUserAgentLiteral] != "1" || strings.TrimSpace(attrs[model.KeyHTTPUserAgent]) == "" {
		delete(ch, model.KeyHTTPUserAgentLiteral)
	}

	// Apply player options and header-level fallbacks after explicit channel attributes.
	if ch[model.KeyHTTPUserAgent] == "" {
		if pending.userAgent != "" {
			ch[model.KeyHTTPUserAgent] = pending.userAgent
		} else if globalUA != "" {
			ch[model.KeyHTTPUserAgent] = globalUA
		}
	}
	if ch[model.KeyHTTPReferrer] == "" {
		if pending.referrer != "" {
			ch[model.KeyHTTPReferrer] = pending.referrer
		} else if globalRef != "" {
			ch[model.KeyHTTPReferrer] = globalRef
		}
	}
	if ch[model.KeyHTTPProxy] == "" {
		if pending.proxy != "" {
			ch[model.KeyHTTPProxy] = pending.proxy
		} else if globalProxy != "" {
			ch[model.KeyHTTPProxy] = globalProxy
		}
	}
	if pendingHeaders != "" {
		ch[model.KeyHTTPHeader] = joinPlaylistHeaders(pendingHeaders, ch[model.KeyHTTPHeader])
	}
	// http-origin is folded into http-header instead of being kept as its own
	// channel field, so every player path and export sees a regular header.
	// No dedicated Origin source is merged here: the #EXTINF attribute, the
	// #EXTVLCOPT option, the |http-origin= route option, and the playlist-wide
	// #EXTM3U attribute are all settled after the route's explicit header lines
	// are joined (see applyRouteAndOrigins), so an explicit Origin line always
	// wins and is never duplicated by a fallback.
	delete(ch, keyHTTPOriginAttr)
	if ch[model.KeySOCKS5Proxy] == "" {
		if pending.socks5Proxy != "" {
			ch[model.KeySOCKS5Proxy] = pending.socks5Proxy
		} else if globalSOCKS5 != "" {
			ch[model.KeySOCKS5Proxy] = globalSOCKS5
		}
	}

	return ch
}

func finalizePlaylist(res *model.PlaylistResult) {
	res.Categories = model.ExtractCategories(res.Channels)
	model.AssignPlaylistEntryIDs(res.Channels)
}

func parseTXT(firstLine string, lr *playlistLineReader, base *url.URL) (*model.PlaylistResult, error) {
	res := &model.PlaylistResult{}
	currentGroup := model.DefaultUncategorizedGroup

	// totalChannels and totalParsedBytes enforce channel, route, and byte
	// limits BEFORE cloning or JSON-marshaling multi-route entries.
	totalChannels := 0
	totalParsedBytes := 0
	var routeScratch [1]streamRoute

	processLine := func(line string) error {
		// Keep the physical line tail TrimSpace removes: a TXT route whose
		// final pipe-option value ends in a tab or VT must be validated as
		// written, exactly like an M3U URI line, so |http-origin= refuses the
		// source instead of letting playlistLine repair it into a header.
		raw := strings.TrimPrefix(trimLeadingSpace(line), "\uFEFF")
		trimmed := strings.TrimSpace(raw)
		lineTail := playlistRouteTail(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") ||
			(strings.HasPrefix(trimmed, "//") && (base == nil || !playlistProtocolRelativeStream(trimmed))) {
			return nil
		}
		addChannel := func(name string, routes []streamRoute) error {
			ch := model.Channel{model.KeyName: name, model.KeyGroupTitle: currentGroup}
			// TXT routes carry no channel-level Origin sources, but a route's own
			// |http-origin= pipe option still materializes an Origin header, so it
			// must be charged exactly like an explicit |Origin= line.
			originExtra := 0
			for _, route := range routes {
				originExtra += routeOriginHeaderBytes(ch[model.KeyHTTPHeader], route, "", "", "")
			}
			if err := checkChannelBudget(&totalChannels, &totalParsedBytes, ch, routes, originExtra); err != nil {
				return err
			}
			applyStreamRoutes(ch, routes)
			ch.EnsureKey()
			res.Channels = append(res.Channels, ch)
			return nil
		}

		// 1. Bare single stream or multi-route URL line (checked BEFORE comma/group splitting so
		// bare URLs with commas in query strings like "http://a?next=1,http://b" or trailing
		// ",#genre#" fragments are never split or discarded).
		optionLimit, validatedComma := playlistTXTOptionLimit(trimmed, base)
		validatedSeparator := -1
		if validatedComma >= 0 && validatedComma < optionLimit && trimmed[validatedComma] == ',' {
			// The option scan validated this route up to its option pipe. Reserve
			// its separator so a trailing stream is still tried after decoys
			// exhaust the regular probe budget.
			validatedSeparator = validatedComma
		}
		relativeSeparator := -1
		if base != nil {
			beforeOptions := trimmed[:optionLimit]
			// Query and fragment commas belong to the stream reference.
			// Examine each comma-delimited field only once, keeping names
			// such as "News, Local" and option values intact.
			start := 0
			for field := range strings.SplitSeq(beforeOptions, ",") {
				if end := strings.IndexAny(field, "?#"); end >= 0 &&
					looksLikePlaylistStream(strings.TrimSpace(field[:end]), base) {
					break
				}
				start += len(field) + 1
				if start <= len(beforeOptions) {
					relativeSeparator = start - 1
				}
			}
		}
		if hasStreamSchemePrefix(trimmed) || (base != nil && base.Scheme == "file" && absoluteFilePrefix(trimmed)) || (relativeSeparator == -1 && looksLikePlaylistStream(trimmed, base)) {
			if routes := parseStreamRoutesInto(raw, base, routeScratch[:0]); len(routes) > 0 {
				return addChannel(model.DefaultUntitledChannel, routes)
			}
		}

		// 2. Named TXT channel line: scan commas left-to-right for the first comma whose right-hand side
		// is a valid stream/multi-route URL. Handles commas in names ("CCTV-1,综合,http://..."),
		// commas in URLs ("News,http://host/live?a=1,2"), query URLs ("News,http://a?next=1,http://b"),
		// named URLs ending in ",#genre#" ("News,http://a/live?x=1,#genre#"), and a double-quoted
		// path such as News,"video/news,local.mp4" whose commas never separate fields.
		//
		// Bound validations of the unread tail and filesystem probes. Keep
		// independent slots for the first route-shaped candidate and the final
		// separator so an invalid early candidate cannot exhaust both.
		preferredComma, finalComma := namedPlaylistCommas(trimmed, base, relativeSeparator, optionLimit)
		reserved := 0
		if preferredComma >= 0 {
			reserved++
		}
		if finalComma >= 0 && finalComma != preferredComma {
			reserved++
		}
		if validatedSeparator >= 0 && validatedSeparator != preferredComma && validatedSeparator != finalComma {
			reserved++
		}
		probes := maxNamedLineProbes - reserved
		isReserved := func(idx int) bool {
			return idx == preferredComma || idx == finalComma || idx == validatedSeparator
		}
		spendProbe := func(idx int) bool {
			if isReserved(idx) {
				return true
			}
			if probes == 0 {
				return false
			}
			probes--
			return true
		}
		for i := 0; i < optionLimit; i++ {
			if probes == 0 && !isReserved(i) {
				next := -1
				if preferredComma > i {
					next = preferredComma
				}
				if finalComma > i && (next < 0 || finalComma < next) {
					next = finalComma
				}
				if validatedSeparator > i && (next < 0 || validatedSeparator < next) {
					next = validatedSeparator
				}
				if next < 0 {
					break
				}
				i = next
			}
			if trimmed[i] != ',' {
				continue
			}
			idx := i
			rightStart := len(trimmed) - len(trimLeadingSpace(trimmed[idx+1:]))
			right := trimmed[rightStart:]
			// 2a. A double-quoted path is recognized only where the candidate
			// field starts (immediately after the comma, trimmed), so a quote
			// inside the channel name such as Kids 12",http://... never hides
			// the separating comma. Commas between the quotes belong to the
			// path; "|key=value" options follow the closing quote and nothing
			// inside the quotes is read as options or a route separator.
			if right != "" && right[0] == '"' {
				if !spendProbe(idx) {
					continue
				}
				path, tail, ok := quotedPlaylistPath(right)
				if ok {
					// The quoted field's pipe options run to the end of the
					// physical line, so re-attach the trailing whitespace
					// TrimSpace removed: a final |http-origin= value ending in
					// a tab or VT must be validated exactly as written, while
					// every non-origin option still trims it before decoding.
					if route, valid := quotedPlaylistRoute(path, tail+lineTail, base); valid {
						name := strings.TrimSpace(trimmed[:idx])
						if name == "" {
							name = model.DefaultUntitledChannel
						}
						return addChannel(name, append(routeScratch[:0], route))
					}
					// The commas inside the quoted path must not become candidates.
					i = rightStart + len(path) + 1
				}
				continue
			}
			// 2b. A relative local path may itself contain commas. Only a file that
			// actually exists proves the name ends at an earlier comma, so names such
			// as "News, Local" keep their historical last-comma split. The final
			// reserved comma can introduce a relative route even if an earlier
			// query candidate set relativeSeparator and then failed validation.
			localBase := base != nil && base.Scheme == "file"
			routeShaped := hasStreamSchemePrefix(right) || localBase && absoluteFilePrefix(right) ||
				(idx == relativeSeparator || idx == finalComma || idx == validatedSeparator) &&
					looksLikePlaylistStream(strings.TrimSpace(trimmed[rightStart:optionLimit]), base)
			probeFile := !routeShaped && localBase && idx != relativeSeparator && !isReserved(idx)
			if !routeShaped && !probeFile {
				continue
			}
			// Each candidate spends one slot, including any existence check.
			if !spendProbe(idx) {
				continue
			}
			routes := routeScratch[:0]
			if probeFile {
				end := playlistRouteEnd(right, base)
				var path string
				var options playlistRequestOptions
				if end == len(right) {
					// The local path's pipe options run to the physical line
					// end, so the re-attached trailing whitespace is part of
					// the final option value, exactly like every other route.
					path, options = splitPlaylistRouteOptionsTail(right[:end], lineTail)
				} else {
					path, options = splitPlaylistRouteOptions(right[:end])
				}
				if !looksLikeLocalPath(path) {
					continue
				}
				resolved := playlistExistingLocalFileURL(path, base)
				if resolved == "" {
					continue
				}
				routes = append(routes, streamRoute{url: resolved, options: options})
				if end < len(right) {
					routes = parseStreamRoutesInto(right[end+1:]+lineTail, base, routes)
				}
			} else {
				routes = parseTXTStreamRoutesInto(right+lineTail, base, routes)
			}
			if len(routes) > 0 {
				name := strings.TrimSpace(trimmed[:idx])
				if name == "" {
					name = model.DefaultUntitledChannel
				}
				return addChannel(name, routes)
			}
		}

		// 3. Group declaration line: "央视,#genre#" (checked after valid stream URL lines).
		if idx := strings.LastIndexByte(trimmed[:optionLimit], ','); idx >= 0 {
			left := strings.TrimSpace(trimmed[:idx])
			right := strings.TrimSpace(trimmed[idx+1:])
			if strings.EqualFold(right, "#genre#") {
				if left != "" {
					currentGroup = left
				} else {
					currentGroup = model.DefaultUncategorizedGroup
				}
			}
		}
		return nil
	}

	if err := processLine(firstLine); err != nil {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: err}
	}
	for {
		line, err := lr.readLine()
		if perr := processLine(line); perr != nil {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: perr}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: err}
		}
	}

	if len(res.Channels) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindInvalidContent}
	}
	finalizePlaylist(res)
	return res, nil
}

func isExtInfDirective(line string) bool {
	const tag = "#extinf"
	if !hasASCIIPrefixFold(line, tag) {
		return false
	}
	if len(line) == len(tag) {
		return true
	}
	// Keep legacy colonless entries while ignoring longer comment tags.
	switch line[len(tag)] {
	case ':', ' ', '\t', ',':
		return true
	}
	return false
}

func importExtInfDuration(attrs map[string]string, header string) {
	if _, explicit := attrs[model.KeyMediaMode]; explicit {
		return
	}
	if _, explicit := attrs[model.KeyMediaDurationSec]; explicit {
		return
	}
	body := strings.TrimSpace(strings.TrimPrefix(header[len("#EXTINF"):], ":"))
	if end := strings.IndexAny(body, " \t\r\n"); end >= 0 {
		body = body[:end]
	}
	if seconds, ok := positiveExtInfDuration(body); ok {
		attrs[model.KeyMediaMode] = "vod"
		attrs[model.KeyMediaDurationSec] = strconv.FormatFloat(seconds, 'f', -1, 64)
	}
}

func positiveExtInfDuration(value string) (float64, bool) {
	if value == "" {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(value, 64)
	return seconds, err == nil && seconds > 0 && !math.IsInf(seconds, 0)
}

func scanExtInfSeparator(text string, open bool) (comma int, openQuote bool) {
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '"':
			open = !open
		case ',':
			if !open {
				return i, false
			}
		}
	}
	return -1, open
}

func looksLikePlaylistStream(line string, base *url.URL) bool {
	if hasSupportedStreamSchemePrefix(line) {
		return true
	}
	if base == nil {
		return false
	}
	path, _, _ := strings.Cut(line, "|")
	if base.Scheme == "file" && !strings.ContainsRune(path, ',') && looksLikeLocalPath(path) {
		return true
	}
	if strings.ContainsAny(path, "\" \t\r\n") {
		return false
	}
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	if strings.ContainsRune(path, ',') {
		return false
	}
	return looksLikeRelativeStreamPath(path)
}

func looksLikeRelativeStreamPath(path string) bool {
	if strings.Contains(path, "/") {
		return true
	}
	if i := strings.LastIndexByte(path, '.'); i >= 0 {
		switch strings.ToLower(path[i:]) {
		case ".m3u8", ".m3u", ".ts", ".mpd", ".mp4", ".aac", ".mp3":
			return true
		}
	}
	return false
}

// playlistProtocolRelativeStream reports whether a "//"-prefixed TXT line is a
// protocol-relative stream reference rather than a spaceless comment banner.
// A network-path reference needs an authority followed by a path, query, or
// fragment; banners such as "//------央视频道------" or "//=====" have no
// such separator and would otherwise be resolved into a bogus host and
// imported as an untitled channel. An authority that is unmistakably a host —
// a dotted hostname, an IP literal, or an explicit host:port — is also a stream
// even without a trailing path, so "//root.example.test:8080" is not dropped.
func playlistProtocolRelativeStream(line string) bool {
	line, _, _ = strings.Cut(line, "|")
	if !strings.HasPrefix(line, "//") {
		return false
	}
	rest := line[2:]
	// The separator must follow a non-empty authority; "///path" and "//?x"
	// carry no host and stay banners.
	if strings.IndexAny(rest, "/?#") > 0 {
		return true
	}
	return playlistProtocolRelativeAuthority(rest)
}

// playlistProtocolRelativeAuthority reports whether an authority alone names a
// real host: a bracketed IPv6 literal, an IPv4 literal, a dotted hostname with
// valid domain labels, or another hostname carrying an explicit port. Plain
// spaceless words such as "CCTV" or "---" are comment banners, not hosts.
func playlistProtocolRelativeAuthority(authority string) bool {
	if authority == "" || strings.ContainsAny(authority, " \t\r\n") {
		return false
	}
	host, port := authority, ""
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return false
		}
		if _, err := netip.ParseAddr(host[1:end]); err != nil {
			return false
		}
		rest := host[end+1:]
		if rest != "" {
			if rest[0] != ':' {
				return false
			}
			port = rest[1:]
		}
		if port != "" {
			return validPlaylistAuthorityPort(port)
		}
		return true
	}
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		// More than one colon outside brackets is an unbracketed IPv6 address,
		// which is not a valid authority in a URL.
		if strings.IndexByte(host, ':') != i {
			return false
		}
		host, port = host[:i], host[i+1:]
	}
	if port != "" && !validPlaylistAuthorityPort(port) {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Is4() || port != ""
	}
	if !validPlaylistAuthorityHostname(host) {
		return false
	}
	return port != "" || strings.ContainsRune(host, '.')
}

func validPlaylistAuthorityPort(port string) bool {
	if port == "" {
		return false
	}
	value, err := strconv.Atoi(port)
	return err == nil && value >= 1 && value <= 65535 && !strings.HasPrefix(port, "+")
}

// validPlaylistAuthorityHostname accepts ASCII domain labels only: letters,
// digits and interior hyphens. The final label must look like a TLD (at least
// two characters and not all digits) for a bare dotted host to count.
func validPlaylistAuthorityHostname(host string) bool {
	if host == "" || len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	tld := host[strings.LastIndexByte(host, '.')+1:]
	if len(tld) < 2 {
		return false
	}
	for i := 0; i < len(tld); i++ {
		c := tld[i]
		if c >= '0' && c <= '9' {
			continue
		}
		return true
	}
	return false
}

func absoluteFilePrefix(raw string) bool {
	return hasASCIIPrefixFold(raw, "file:") || strings.HasPrefix(raw, `\\`) ||
		strings.HasPrefix(raw, "/") || (len(raw) >= 3 && raw[1] == ':' && (raw[2] == '/' || raw[2] == '\\'))
}

// absoluteNativePathPrefix reports whether s starts a local absolute native
// path (POSIX, Windows drive, or UNC share). Unlike absoluteFilePrefix it
// excludes the "file:" URI scheme, whose remainder is a URL where a space is
// never literal.
func absoluteNativePathPrefix(s string) bool {
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\\`) ||
		(len(s) >= 3 && s[1] == ':' && (s[2] == '/' || s[2] == '\\'))
}

// TXT has both bare paths and "name,path" records. An extension or path
// separator distinguishes a bare local file from a channel or genre label.
func looksLikeLocalPath(raw string) bool {
	return !strings.ContainsAny(raw, "\"\t\r\n") &&
		(strings.ContainsAny(raw, `/\`) || strings.LastIndexByte(raw, '.') >= 0)
}

// quotedPlaylistPath splits a double-quoted TXT path field. Commas between the
// quotes belong to the path, so "News,\"video/news,local.mp4\"" names one file
// no matter how many commas it carries. tail is the text after the closing
// quote and may only carry player options ("|http-user-agent=...").
func quotedPlaylistPath(raw string) (path, tail string, ok bool) {
	if raw == "" || raw[0] != '"' {
		return "", "", false
	}
	end := strings.IndexByte(raw[1:], '"')
	if end < 0 {
		return "", "", false
	}
	end++
	tail = strings.TrimSpace(raw[end+1:])
	if tail != "" && tail[0] != '|' {
		return "", "", false
	}
	return raw[1:end], tail, true
}

// resolveQuotedPlaylistReference resolves the literal path inside double quotes
// of a TXT record. Under a file:// base, native paths keep literal '%' bytes
// verbatim instead of letting LocalFileURL percent-decode forward-slash relative
// paths, while explicit file: URIs and stream URLs keep standard URI semantics.
func resolveQuotedPlaylistReference(path string, base *url.URL) string {
	if path == "" || base == nil {
		return path
	}
	if base.Scheme == "file" {
		if hasStreamSchemePrefix(path) {
			return path
		}
		raw := path
		if !absoluteFilePrefix(raw) && !strings.ContainsRune(raw, '\\') && strings.ContainsRune(raw, '%') {
			raw = strings.ReplaceAll(raw, "%", "%25")
		}
		if u, ok := model.LocalFileURL(raw, base); ok {
			return u.String()
		}
		return ""
	}
	if !strings.ContainsAny(path, " \t\r\n") {
		return resolvePlaylistReference(path, base)
	}
	return path
}

// quotedPlaylistRoute builds the one route named by a double-quoted TXT path.
// Everything between the quotes is literal: a '|' or '#' there belongs to the
// filename ("clips/live,|foo=bar.mp4") instead of starting player options or an
// alternate route, and spaces are part of a valid POSIX filename (" clips/x.mp4 ").
// Only the suffix after the closing quote is parsed for "|key=value" options.
func quotedPlaylistRoute(path, tail string, base *url.URL) (streamRoute, bool) {
	if path == "" {
		return streamRoute{}, false
	}
	route := streamRoute{url: resolveQuotedPlaylistReference(path, base)}
	if strings.HasPrefix(tail, "|") {
		if playlistOptionTailOwnsLaterStream(tail[1:], base) {
			// The tail's ampersand options belong to a later stream reference,
			// so this pipe is not the quoted path's option boundary.
			return streamRoute{}, false
		}
		options, found := parsePlaylistHeaderOptions(tail[1:])
		if !found {
			return streamRoute{}, false
		}
		route.options = options
	}
	if IsSupportedStreamURL(route.url) ||
		(base != nil && base.Scheme == "file" && strings.HasPrefix(route.url, "file://")) {
		return route, true
	}
	return streamRoute{}, false
}

// quotedPlaylistPathEligible reports whether path resolves to an accepted
// stream or file route target under base, matching quotedPlaylistRoute without
// parsing route options.
func quotedPlaylistPathEligible(path string, base *url.URL) bool {
	if path == "" {
		return false
	}
	resolved := resolveQuotedPlaylistReference(path, base)
	return IsSupportedStreamURL(resolved) ||
		(base != nil && base.Scheme == "file" && strings.HasPrefix(resolved, "file://"))
}

// playlistStatFile performs the link-free existence probe. It is a variable so
// the comma-heavy regression test can count filesystem probes.
var playlistStatFile = playlistStatNoFollow

// playlistLocalityCheck reports whether a path is on a filesystem that this
// process can probe without network I/O. It is a variable so tests can pin
// unknown or remote locations; the platform implementations read mount tables
// instead of touching the path, so a hung share cannot block parsing.
var playlistLocalityCheck = playlistPathLocality

// playlistPathUnder reports whether abs lies at or below mountPoint. Both
// arguments are slash-separated absolute paths.
func playlistPathUnder(abs, mountPoint string) bool {
	if mountPoint == "/" {
		return strings.HasPrefix(abs, "/")
	}
	if abs == mountPoint {
		return true
	}
	return len(abs) > len(mountPoint) && strings.HasPrefix(abs, mountPoint) && abs[len(mountPoint)] == '/'
}

// playlistMountEntry is one mount-table row reduced to the facts locality
// needs. local carries the platform's own locality flag (Darwin's MNT_LOCAL);
// Linux derives locality from the filesystem type alone.
type playlistMountEntry struct {
	mountPoint string
	fsType     string
	local      bool
	mountID    uint64   // Linux mount ID
	fsID       [2]int32 // Darwin filesystem ID
}

// playlistLocalFilesystemType reports whether fsType is on the platform's
// positive local-filesystem allowlist. An unrecognized type — including a
// network filesystem or a FUSE mount with an arbitrary subtype — is never
// treated as local, so the parser keeps the historical last-comma split instead
// of probing a path that could block on a remote server.
func playlistLocalFilesystemType(fsType string) bool {
	_, ok := playlistLocalFilesystemTypes[strings.ToLower(fsType)]
	return ok
}

// playlistMountTableLocal reports whether abs is local. Every mount point
// crossed on the way from the root to abs must itself be local: inspecting only
// the deepest mount would miss a remote ancestor above a local bind mount.
func playlistMountTableLocal(abs string, mounts []playlistMountEntry) (local, known bool) {
	matched := false
	for _, mount := range mounts {
		if !playlistPathUnder(abs, mount.mountPoint) {
			continue
		}
		matched = true
		if !mount.local || !playlistLocalFilesystemType(mount.fsType) {
			return false, true
		}
	}
	if !matched {
		return false, false
	}
	return true, true
}

// playlistRouteTargetValid reports whether raw resolves to a valid single
// stream or local-file route target under base, matching parseStreamRoutesInto.
func playlistRouteTargetValid(raw string, base *url.URL) bool {
	part := strings.TrimSpace(raw)
	if part == "" || (base == nil && !hasStreamSchemePrefix(part)) {
		return false
	}
	resolved := part
	if base != nil && (base.Scheme == "file" || !strings.ContainsAny(part, " \t\r\n")) {
		resolved = resolvePlaylistReference(part, base)
	}
	return IsSupportedStreamURL(resolved) ||
		(base != nil && base.Scheme == "file" && strings.HasPrefix(resolved, "file://"))
}

// playlistRouteCandidateShaped reports whether field has the syntax of a
// stream URL, local file path, or relative stream route under base.
func playlistRouteCandidateShaped(field string, base *url.URL) bool {
	return hasStreamSchemePrefix(field) || looksLikePlaylistStream(field, base) ||
		(base != nil && base.Scheme == "file" && absoluteFilePrefix(field))
}

type playlistMultiCommaRouteKind uint8

const (
	playlistMultiCommaNone playlistMultiCommaRouteKind = iota
	playlistMultiCommaScheme
	playlistMultiCommaAbsoluteFile
	playlistMultiCommaRelativeQuery
)

// playlistMultiCommaRouteStart reports whether a comma-free TXT field without
// '|' can begin a route-shaped span that crosses subsequent commas before '|'
// or '#'. Ordinary relative paths without '?' or '#' never start a multi-comma
// route in parseTXT unless an actual local file exists on disk (handled by
// probeFile), so they must not establish an early option boundary.
func playlistMultiCommaRouteStart(field string, base *url.URL) playlistMultiCommaRouteKind {
	if hasStreamSchemePrefix(field) {
		if playlistRouteTargetValid(field, base) {
			return playlistMultiCommaScheme
		}
		return playlistMultiCommaNone
	}
	if base == nil {
		return playlistMultiCommaNone
	}
	if base.Scheme == "file" && absoluteFilePrefix(field) {
		if strings.ContainsAny(field, "\t\r\n") {
			return playlistMultiCommaNone
		}
		if !hasASCIIPrefixFold(field, "file:") ||
			strings.HasSuffix(field, ".") || strings.HasSuffix(field, " ") ||
			playlistRouteTargetValid(field, base) {
			return playlistMultiCommaAbsoluteFile
		}
		return playlistMultiCommaNone
	}
	if q := strings.IndexAny(field, "?#"); q >= 0 &&
		!strings.ContainsAny(field, "\" \t\r\n") &&
		looksLikeRelativeStreamPath(field[:q]) &&
		((base.Scheme == "file" && strings.HasSuffix(field, ".")) || playlistRouteTargetValid(field, base)) {
		return playlistMultiCommaRelativeQuery
	}
	return playlistMultiCommaNone
}

// playlistMultiCommaSpanValid validates a multi-comma route span s[routeStart:end]
// according to how parseTXT will validate that same span.
func playlistMultiCommaSpanValid(span string, kind playlistMultiCommaRouteKind, base *url.URL) bool {
	if kind == playlistMultiCommaRelativeQuery {
		return looksLikePlaylistStream(strings.TrimSpace(span), base) && playlistRouteTargetValid(span, base)
	}
	return playlistRouteTargetValid(span, base)
}

// playlistOptionTailOwnsLaterStream reports whether tail carries an ampersand
// option that belongs to a later comma-separated stream reference. When a comma
// in the tail is followed by a stream reference (commas inside that reference's
// query stay inside its span) and a valid "&key=value" follows that comma, the
// option is a query parameter of the later reference rather than an option of
// the stream before the pipe, so the pipe is not an option boundary. A comma
// followed by URL-shaped text alone stays inside the option value (for example
// "User-Agent=Foo,https://...").
func playlistOptionTailOwnsLaterStream(tail string, base *url.URL) bool {
	return lastPlaylistRouteFieldComma(tail, base, lastPlaylistAmpOption(tail)) >= 0
}

// lastPlaylistRouteFieldComma returns the last comma below limit whose
// following comma-free field begins a stream reference carrying its own query
// start before limit, or -1 when no such comma exists. A pipe at or before that
// comma would leave the later reference (including commas in its query) on the
// pipe's option side. Two guards keep legitimate option values intact:
//   - leading whitespace after the separator is trimmed, so "name, https://..."
//     is the same later candidate as "name,https://...";
//   - the field must start an unescaped '?' query before limit and before its
//     first '#' fragment delimiter, so a bare URL inside an option value
//     ("Referer=...,https://ref/s&User-Agent=Foo") never overrides the option
//     boundary and a question mark inside a fragment ("/s#chapter?tab=one")
//     is not mistaken for query evidence. Without that evidence the '&' option
//     belongs to the earlier stream's option tail.
//
// The scan is a single pass over route, keeping comma-heavy lines linear.
func lastPlaylistRouteFieldComma(route string, base *url.URL, limit int) int {
	if limit <= 0 {
		return -1
	}
	if limit > len(route) {
		limit = len(route)
	}
	last := -1
	for i := 0; i < limit; {
		rel := strings.IndexAny(route[i:limit], `,"`)
		if rel < 0 {
			return last
		}
		pos := i + rel
		if route[pos] == '"' {
			// Skip matched double-quoted spans (such as quoted option values
			// like User-Agent="Device,https://example.test/b?x=1" or quoted
			// channel names) so commas inside quotes are not mistaken for a
			// later stream separator. An unmatched quote is left literal.
			if closeRel := strings.IndexByte(route[pos+1:], '"'); closeRel >= 0 {
				i = pos + 1 + closeRel + 1
				continue
			}
			i = pos + 1
			continue
		}
		comma := pos
		start := comma + 1
		end := len(route)
		if next := strings.IndexByte(route[start:], ','); next >= 0 {
			end = start + next
		}
		if pipe := strings.IndexByte(route[start:end], '|'); pipe >= 0 {
			end = start + pipe
		}
		field := route[start:end]
		field = field[len(field)-len(trimLeadingSpace(field)):]
		if field != "" && playlistMultiCommaRouteStart(field, base) != playlistMultiCommaNone &&
			limit > start && playlistSpanHasQueryBeforeFragment(route[start:min(end, limit)]) {
			last = comma
		}
		i = start
	}
	return last
}

// playlistSpanHasQueryBeforeFragment reports whether span carries a '?' before
// its first '#' fragment delimiter. A question mark inside a fragment is
// fragment text, not a query the candidate owns.
func playlistSpanHasQueryBeforeFragment(span string) bool {
	query := strings.IndexByte(span, '?')
	if query < 0 {
		return false
	}
	fragment := strings.IndexByte(span, '#')
	return fragment < 0 || query < fragment
}

// hasPlaylistHeaderOptionAt reports whether s[afterPipe:] carries at least one
// valid header option, matching parsePlaylistHeaderOptions in O(1) amortized
// time by pairing a precomputed lastAmpOption index with the first comma field.
func hasPlaylistHeaderOptionAt(s string, afterPipe, lastAmpOption int) bool {
	if lastAmpOption >= afterPipe {
		return true
	}
	seg, _, _ := strings.Cut(s[afterPipe:], ",")
	seg, _, _ = strings.Cut(seg, "&")
	return playlistHeaderOptionName(seg) != ""
}

// playlistTXTOptionLimit finds the first option pipe belonging to a valid
// stream candidate. Both the regular comma scan and the reserved candidates
// stop there, even if an option value contains another pipe or a stream URL.
// It also returns the comma that precedes the validated route, so the named
// line scan can reserve that separator even after its probe budget is spent.
// A route that ends the line reserves its separator too, so lines without an
// option pipe still keep a trailing stream after decoy candidates.
func playlistTXTOptionLimit(s string, base *url.URL) (limit, routeComma int) {
	fullAmpOption := -2
	// tailOwnerBoundary caches, over the whole line, the last comma that starts
	// a later stream whose query owns a following "&option". A quoted tail owns
	// such an option exactly when this boundary is at or after the tail start,
	// so repeated quoted tails never rescan the line suffix.
	tailOwnerBoundary := -2
	// primarySepComma preserves, across '#' alternate-route delimiters, the
	// validated primary separator once the primary span validates. No later
	// alternate candidate or option pipe may replace it.
	primarySepComma := -1
	primaryValid := false
	canStartAtZero := true
	for start := 0; start < len(s); {
		end := start + playlistRouteEnd(s[start:], base)
		route := s[start:end]
		ampOption := lastPlaylistAmpOption(route)
		// ampUsable caches whether ampOption may justify a pipe boundary:
		// -1 unchecked, 0 no (a later stream candidate owns it), 1 yes.
		ampUsable := -1
		routeStart := -1
		routeStartComma := -1
		routeKind := playlistMultiCommaNone
		// latestStart retains the most recent route-shaped field as a bounded
		// fallback. An earlier candidate can absorb decoy commas into a span
		// that fails validation, while the latest candidate still validates the
		// real trailing stream and yields the separator the named scan needs.
		latestStart := -1
		latestStartComma := -1
		latestKind := playlistMultiCommaNone
		// queryStart retains the first query-bearing candidate of the current
		// route span. Commas after it belong to its query, so a later bare
		// route-shaped field must not overwrite the fallback separator: the
		// validated query-bearing route keeps its own leading separator when the
		// probe budget is already spent on decoys.
		queryStart := -1
		queryStartComma := -1
		queryKind := playlistMultiCommaNone
		// lastRouteFieldComma is computed on demand: every comma after it (in
		// particular one inside a later stream's query) belongs to a later
		// stream reference, so a pipe before it is not an option boundary.
		lastRouteFieldComma := -1
		routeFieldScanDone := false
		for fieldStart := 0; fieldStart < len(route); {
			right := trimLeadingSpace(route[fieldStart:])
			offset := end - len(right)
			// After a '#' with no valid primary route before it, the text up to
			// the first comma is part of the channel name, not a route candidate.
			if fieldStart == 0 && !canStartAtZero {
				field, _, _ := strings.Cut(right, ",")
				fieldStart = offset - start + len(field) + 1
				continue
			}
			// Whitespace immediately after a comma breaks any active multi-comma
			// route that forbids those whitespace characters.
			if routeStart >= 0 && offset > start+fieldStart {
				leading := route[fieldStart : offset-start]
				if (routeKind == playlistMultiCommaAbsoluteFile && strings.ContainsAny(leading, "\t\r\n\v\f")) ||
					(routeKind != playlistMultiCommaAbsoluteFile && strings.ContainsAny(leading, " \t\r\n")) {
					routeStart = -1
					routeStartComma = -1
					routeKind = playlistMultiCommaNone
					queryStart = -1
					queryStartComma = -1
					queryKind = playlistMultiCommaNone
				}
			}
			afterComma := fieldStart > 0 || (start > 0 && canStartAtZero && !primaryValid)
			if afterComma && strings.HasPrefix(right, `"`) {
				if path, tail, ok := quotedPlaylistPath(s[offset:]); ok {
					afterQuote := offset + len(path) + 2
					tailStart := len(s) - len(trimLeadingSpace(s[afterQuote:]))
					if quotedPlaylistPathEligible(path, base) {
						tailValid := tail == ""
						if !tailValid {
							if fullAmpOption == -2 {
								fullAmpOption = lastPlaylistAmpOption(s)
								tailOwnerBoundary = lastPlaylistRouteFieldComma(s, base, fullAmpOption)
							}
							tailValid = tailOwnerBoundary < tailStart+1 &&
								hasPlaylistHeaderOptionAt(s, tailStart+1, fullAmpOption)
						}
						if tailValid {
							quotedComma := -1
							if primaryValid {
								quotedComma = primarySepComma
							} else if fieldStart > 0 {
								quotedComma = start + fieldStart - 1
							}
							if tail != "" {
								return tailStart, quotedComma
							}
							return afterQuote, quotedComma
						}
					}
					routeStart = -1
					routeStartComma = -1
					routeKind = playlistMultiCommaNone
					queryStart = -1
					queryStartComma = -1
					queryKind = playlistMultiCommaNone
					if afterQuote >= end {
						if comma := strings.IndexByte(s[afterQuote:], ','); comma >= 0 {
							start = afterQuote + comma + 1
							canStartAtZero = true
							goto nextRoute
						}
						if primaryValid {
							return len(s), primarySepComma
						}
						return len(s), -1
					}
					if comma := strings.IndexByte(route[afterQuote-start:], ','); comma >= 0 {
						fieldStart = afterQuote - start + comma + 1
						continue
					}
					break
				}
			}
			field, _, _ := strings.Cut(right, ",")
			pipe := strings.IndexByte(field, '|')
			if pipe >= 0 {
				pipePos := offset - start + pipe
				beforePipe := field[:pipe]
				valid := false
				validComma := -1
				if routeStart >= 0 {
					valid = playlistMultiCommaSpanValid(s[routeStart:offset+pipe], routeKind, base)
					if valid {
						validComma = routeStartComma
					}
				}
				if !valid && queryStart >= 0 && queryStart != routeStart {
					valid = playlistMultiCommaSpanValid(s[queryStart:offset+pipe], queryKind, base)
					if valid {
						validComma = queryStartComma
					}
				}
				if !valid && latestStart >= 0 && latestStart != routeStart {
					valid = playlistMultiCommaSpanValid(s[latestStart:offset+pipe], latestKind, base)
					if valid {
						validComma = latestStartComma
					}
				}
				if !valid {
					trimmedBefore := strings.TrimSpace(beforePipe)
					valid = playlistRouteCandidateShaped(trimmedBefore, base) &&
						playlistRouteTargetValid(trimmedBefore, base)
					if valid && fieldStart > 0 {
						validComma = start + fieldStart - 1
					}
				}
				if valid {
					if primaryValid {
						// Inside a '#' alternate span, every '|' begins an
						// explicit option tail rather than a named-TXT comma
						// candidate, and the line's primary separator stays
						// pinned to primarySepComma.
						suffix, _, _ := strings.Cut(field[pipe+1:], "&")
						if playlistHeaderOptionName(suffix) != "" || ampOption > pipePos {
							return offset + pipe, primarySepComma
						}
					} else {
						if !routeFieldScanDone {
							// Only commas before the last valid amp option can put an
							// amp option inside a later stream span; commas after it
							// just extend an option value.
							lastRouteFieldComma = lastPlaylistRouteFieldComma(route, base, ampOption)
							routeFieldScanDone = true
						}
						if lastRouteFieldComma <= pipePos {
							suffix, _, _ := strings.Cut(field[pipe+1:], "&")
							if playlistHeaderOptionName(suffix) != "" {
								return offset + pipe, validComma
							}
							if ampOption > pipePos {
								if ampUsable < 0 {
									// Query parameters of a later comma-separated stream
									// candidate must not establish this earlier pipe.
									if playlistAmpOptionInStreamCandidate(route, ampOption, base) {
										ampUsable = 0
									} else {
										ampUsable = 1
									}
								}
								if ampUsable == 1 {
									return offset + pipe, validComma
								}
							}
						}
					}
				}
				// A route parser considers only its first pipe. A later
				// comma field may still start a different candidate. The
				// rejected pipe also invalidates every fallback that spans it:
				// keeping them would rescan a growing prefix at each later
				// pipe (quadratic on crafted pipe-heavy lines).
				routeStart = -1
				routeStartComma = -1
				routeKind = playlistMultiCommaNone
				latestStart = -1
				latestStartComma = -1
				latestKind = playlistMultiCommaNone
				queryStart = -1
				queryStartComma = -1
				queryKind = playlistMultiCommaNone
			} else {
				if (routeKind == playlistMultiCommaScheme && strings.ContainsAny(field, " \t\r\n")) ||
					(routeKind == playlistMultiCommaRelativeQuery && strings.ContainsAny(field, "\" \t\r\n")) ||
					(routeKind == playlistMultiCommaAbsoluteFile && strings.ContainsAny(field, "\t\r\n")) {
					routeStart = -1
					routeStartComma = -1
					routeKind = playlistMultiCommaNone
					queryStart = -1
					queryStartComma = -1
					queryKind = playlistMultiCommaNone
				}
				if kind := playlistMultiCommaRouteStart(field, base); kind != playlistMultiCommaNone {
					if routeStart < 0 {
						routeStart = offset
						routeStartComma = -1
						if fieldStart > 0 {
							routeStartComma = start + fieldStart - 1
						}
						routeKind = kind
					}
					latestStart = offset
					latestStartComma = -1
					if fieldStart > 0 {
						latestStartComma = start + fieldStart - 1
					}
					latestKind = kind
					if queryStart < 0 && strings.ContainsAny(field, "?#") {
						queryStart = offset
						queryStartComma = -1
						if fieldStart > 0 {
							queryStartComma = start + fieldStart - 1
						}
						queryKind = kind
					}
				}
			}
			fieldStart = offset - start + len(field) + 1
		}
		if end < len(s) {
			if !primaryValid {
				switch {
				case routeStart >= 0 && playlistMultiCommaSpanValid(s[routeStart:end], routeKind, base):
					primaryValid = true
					primarySepComma = routeStartComma
				case queryStart >= 0 && queryStart != routeStart &&
					playlistMultiCommaSpanValid(s[queryStart:end], queryKind, base):
					primaryValid = true
					primarySepComma = queryStartComma
				case latestStart >= 0 && latestStart != routeStart &&
					playlistMultiCommaSpanValid(s[latestStart:end], latestKind, base):
					primaryValid = true
					primarySepComma = latestStartComma
				default:
					lastField := route
					lastComma := -1
					if comma := strings.LastIndexByte(route, ','); comma >= 0 {
						lastField = trimLeadingSpace(route[comma+1:])
						lastComma = start + comma
					} else if !canStartAtZero {
						lastField = ""
					}
					if playlistRouteCandidateShaped(lastField, base) && playlistRouteTargetValid(lastField, base) {
						primaryValid = true
						primarySepComma = lastComma
					}
				}
			}
		} else {
			// Once the primary span has validated before a '#' alternate, keep
			// its separator unconditionally so no candidate or malformed text in
			// an alternate span can displace the primary URL.
			if primaryValid {
				return len(s), primarySepComma
			}
			// The line ends without a usable pipe: still reserve the separator
			// of a validated trailing route so the named scan can try it even
			// when every probe was already spent on decoys.
			if routeStart >= 0 && playlistMultiCommaSpanValid(s[routeStart:end], routeKind, base) {
				return len(s), routeStartComma
			}
			// A query-bearing route owns every following comma until the line
			// ends, so its separator is the one a later bare route-shaped field
			// must not displace.
			if queryStart >= 0 && queryStart != routeStart &&
				playlistMultiCommaSpanValid(s[queryStart:end], queryKind, base) {
				return len(s), queryStartComma
			}
			if latestStart >= 0 && latestStart != routeStart &&
				playlistMultiCommaSpanValid(s[latestStart:end], latestKind, base) {
				return len(s), latestStartComma
			}
		}
		canStartAtZero = primaryValid
		start = end + 1
	nextRoute:
	}
	if primaryValid {
		return len(s), primarySepComma
	}
	return len(s), -1
}

// lastPlaylistAmpOption locates the last valid ampersand-separated option in
// a route, so checking successive candidate pipes never rescans their suffixes.
func lastPlaylistAmpOption(route string) int {
	for end := len(route); end > 0; {
		amp := strings.LastIndexByte(route[:end], '&')
		if amp < 0 || playlistHeaderOptionName(route[amp+1:end]) != "" {
			return amp
		}
		end = amp
	}
	return -1
}

// playlistAmpOptionInStreamCandidate reports whether the option at amp lies in
// a comma-delimited field that is itself a valid stream candidate. Such an
// option is a query parameter of that candidate, not part of an earlier pipe's
// option tail.
func playlistAmpOptionInStreamCandidate(route string, amp int, base *url.URL) bool {
	if amp <= 0 || amp >= len(route) {
		return false
	}
	fieldStart := strings.LastIndexByte(route[:amp], ',') + 1
	fieldEnd := len(route)
	if comma := strings.IndexByte(route[amp:], ','); comma >= 0 {
		fieldEnd = amp + comma
	}
	field := strings.TrimSpace(route[fieldStart:fieldEnd])
	if field == "" {
		return false
	}
	primary := playlistPrimaryRouteText(field, base)
	return playlistRouteCandidateShaped(primary, base) && playlistRouteTargetValid(primary, base)
}

// namedPlaylistCommas reserves the earliest route-shaped separator (or the
// relative-path split) and the last separator outside quotes and options.
func namedPlaylistCommas(s string, base *url.URL, relativeSeparator, optionLimit int) (preferred, last int) {
	preferred, last = -1, -1
	fields := s[:optionLimit]
	relativeEligible := false
	ampOption := -2
	// ownerBoundary is computed once over the whole line: a quoted tail owns a
	// following "&option" exactly when the last query-owning comma lies at or
	// after the tail start, so repeated quoted tails stay linear.
	ownerBoundary := -2
	for i := 0; i < len(fields); i++ {
		if fields[i] != ',' {
			continue
		}
		last = i
		relativeEligible = relativeEligible || i == relativeSeparator
		right := trimLeadingSpace(fields[i+1:])
		if strings.HasPrefix(right, `"`) {
			quoteStart := len(fields) - len(right)
			if path, tail, ok := quotedPlaylistPath(s[quoteStart:]); ok {
				if preferred < 0 && quotedPlaylistPathEligible(path, base) {
					tailValid := tail == ""
					if !tailValid {
						if ampOption == -2 {
							ampOption = lastPlaylistAmpOption(s)
							ownerBoundary = lastPlaylistRouteFieldComma(s, base, ampOption)
						}
						tailStart := len(s) - len(trimLeadingSpace(s[quoteStart+len(path)+2:]))
						tailValid = ownerBoundary < tailStart+1 &&
							hasPlaylistHeaderOptionAt(s, tailStart+1, ampOption)
					}
					if tailValid {
						preferred = i
					}
				}
				i = quoteStart + len(path) + 1
				continue
			}
		}
		if preferred >= 0 || (!hasStreamSchemePrefix(right) &&
			!(base != nil && base.Scheme == "file" && absoluteFilePrefix(right))) {
			continue
		}
		// Validate just this comma-free segment. Full suffix validation
		// belongs to the bounded candidate scan.
		seg, _, _ := strings.Cut(right, ",")
		primary := playlistPrimaryRouteText(seg, base)
		if playlistRouteTargetValid(primary, base) {
			preferred = i
		}
	}
	if preferred < 0 && relativeEligible {
		preferred = relativeSeparator
	}
	return preferred, last
}

// playlistPrimaryRouteText returns the exact primary reference imported by the
// route parser, including any fragment that does not introduce another route.
func playlistPrimaryRouteText(raw string, base *url.URL) string {
	s := strings.TrimSpace(raw)
	part, _ := splitPlaylistRouteOptions(s[:playlistRouteEnd(s, base)])
	return part
}

// playlistRouteEnd finds a hash that introduces an alternate stream. Other
// hashes are part of the current URL or its options.
func playlistRouteEnd(s string, base *url.URL) int {
	for i := 0; i < len(s); {
		rel := strings.IndexByte(s[i:], '#')
		if rel < 0 {
			break
		}
		hash := i + rel
		next := trimLeadingSpace(s[hash+1:])
		if hasSupportedStreamSchemePrefix(next) ||
			(base != nil && (strings.HasPrefix(next, "//") || base.Scheme == "file" && absoluteFilePrefix(next))) {
			return hash
		}
		i = hash + 1
	}
	return len(s)
}

func splitPlaylistRouteOptions(part string) (string, playlistRequestOptions) {
	return splitPlaylistRouteOptionsTail(part, "")
}

// splitPlaylistRouteOptionsTail parses a route span and its pipe options.
// tail is the physical line's trailing whitespace, re-attached to the option
// suffix so that a final option value ending in a control byte (a tab, VT, or
// other whitespace byte) is validated as written instead of being silently
// repaired by TrimSpace.
func splitPlaylistRouteOptionsTail(part, tail string) (string, playlistRequestOptions) {
	part = strings.TrimSpace(part)
	if stream, suffix, ok := strings.Cut(part, "|"); ok {
		if options, found := parsePlaylistHeaderOptions(suffix + tail); found {
			return strings.TrimSpace(stream), options
		}
	}
	return part, playlistRequestOptions{}
}

// playlistRouteTail returns the trailing whitespace bytes that TrimSpace
// removes from raw, but only when the tail carries more than plain spaces.
// Plain-space padding is dropped because option values already tolerate it;
// every other whitespace byte (tab, VT, form feed, Unicode spaces) is kept so
// the final pipe-option value fails validation instead of being repaired into
// a request header.
func playlistRouteTail(raw string) string {
	tail := raw[len(strings.TrimRightFunc(raw, unicode.IsSpace)):]
	if strings.Trim(tail, " ") == "" {
		return ""
	}
	return tail
}

// splitOwnedPlaylistRouteOptions splits a route span at its option pipe exactly
// like splitPlaylistRouteOptions, but rejects a pipe whose ampersand options
// actually belong to a later comma-separated stream reference. ok is false for
// that ambiguous span, so the caller skips it instead of importing a channel
// label as the stream and a later URL's query parameter as a header.
func splitOwnedPlaylistRouteOptions(part string, base *url.URL) (string, playlistRequestOptions, bool) {
	return splitOwnedPlaylistRouteOptionsTail(part, "", base)
}

// splitOwnedPlaylistRouteOptionsTail is splitOwnedPlaylistRouteOptions with the
// physical line's trailing whitespace re-attached to the option suffix, so a
// final pipe-option value on a named TXT record is validated exactly as
// written: |http-origin= keeps a trailing tab or VT and is refused, while the
// non-origin options trim that whitespace in parsePlaylistHeaderOptions.
func splitOwnedPlaylistRouteOptionsTail(part, tail string, base *url.URL) (string, playlistRequestOptions, bool) {
	part = strings.TrimSpace(part)
	if stream, suffix, ok := strings.Cut(part, "|"); ok {
		if options, found := parsePlaylistHeaderOptions(suffix + tail); found {
			if playlistOptionTailOwnsLaterStream(suffix, base) {
				return part, playlistRequestOptions{}, false
			}
			return strings.TrimSpace(stream), options, true
		}
	}
	return part, playlistRequestOptions{}, true
}

// playlistExistingLocalFileURL resolves raw to a regular file on a local
// filesystem. A mapped network drive, remote mount, or symlink anywhere in
// the path returns an empty URL.
func playlistExistingLocalFileURL(raw string, base *url.URL) string {
	if raw == "" || strings.ContainsAny(raw, "\"\t\r\n") {
		return ""
	}
	u, ok := model.LocalFileURL(raw, base)
	if !ok || u.Host != "" {
		return ""
	}
	p := filepath.FromSlash(u.Path)
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '\\' && p[2] == ':' {
		p = p[1:]
	}
	// file:// with an empty host is still only a syntactically local path: the
	// drive may be a mapped share or the mount may be remote. Probe only when
	// locality is established, and keep the last-comma split when it is not.
	if local, known := playlistLocalityCheck(p); !known || !local {
		return ""
	}
	// Walk from the volume root without following any symlink (including in the
	// playlist base directory or its ancestors) and inspect the final entry's
	// metadata directly from that handle-relative walk.
	info, err := playlistStatFile(p)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return u.String()
}

// epgGuideExtensions are the guide document suffixes recognized in a legacy
// comma-delimited url-tvg / x-tvg-url value.
var epgGuideExtensions = [...]string{
	".xml", ".xml.gz", ".xml.bz2", ".xml.xz", ".xmltv",
	".gz", ".bz2", ".xz", ".zip", ".php", ".json",
}

// parseHeaderEPGURLs collects up to maxPlaylistEPGURLs unique EPG URLs from
// #EXTM3U header attributes. It stops scanning immediately after appending the
// 64th unique guide and skips subsequent aliases once full.
func parseHeaderEPGURLs(hdrAttrs map[string]string) []string {
	urlTvgs := make([]string, 0, 2)
	seenTvg := make(map[string]struct{})
	addTvgs := func(raw string, escaped bool) {
		if len(urlTvgs) >= maxPlaylistEPGURLs {
			return
		}
		visit := func(part string) bool {
			if len(urlTvgs) >= maxPlaylistEPGURLs {
				// The cap stops the scan itself: a huge comma-heavy value must
				// not be walked past the last guide the playlist can keep.
				return false
			}
			// Trim horizontal spaces/tabs around comma-separated URLs while preserving
			// literal CR/LF characters decoded from &#13;/&#10; entities. Percent
			// escapes are kept verbatim: "%2C" is a real path byte, not an escape the
			// importer may rewrite.
			u := strings.Trim(part, " \t")
			if u == "" {
				return true
			}
			if _, ok := seenTvg[u]; ok {
				return true
			}
			seenTvg[u] = struct{}{}
			urlTvgs = append(urlTvgs, u)
			return len(urlTvgs) < maxPlaylistEPGURLs
		}
		if escaped {
			forEachEscapedEPGListEntry(raw, visit)
			return
		}
		forEachEPGListEntry(raw, visit)
	}
	if v := hdrAttrs["url-tvg"]; v != "" {
		addTvgs(v, hdrAttrs[keyKankanEPGList] == "1")
	}
	if len(urlTvgs) < maxPlaylistEPGURLs {
		if v := hdrAttrs["x-tvg-url"]; v != "" {
			addTvgs(v, false)
		}
	}
	return urlTvgs
}

// forEachEscapedEPGListEntry visits each entry in an unambiguously escaped
// url-tvg list emitted by ExportM3U (where literal ',' and '\' inside entries
// are backslash-escaped), stopping as soon as visit returns false.
func forEachEscapedEPGListEntry(raw string, visit func(entry string) bool) {
	start := 0
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			if i+1 < len(raw) {
				i++
			}
		case ',':
			if !visit(unescapeEPGListEntry(raw[start:i])) {
				return
			}
			start = i + 1
		}
	}
	visit(unescapeEPGListEntry(raw[start:]))
}

// forEachEPGListEntry visits each comma-delimited guide reference in raw and
// stops as soon as visit returns false, so a caller enforcing a guide cap never
// scans past the last entry it can keep.
//
// Literal commas inside one guide reference are backslash-escaped by
// escapeEPGListEntry ("a,b.xml" is written "a\,b.xml"), so only unescaped
// commas are list separators. A candidate comma splits when the entry so far is
// a complete guide reference — a directory root ending in "/", a guide document
// name, or a URL carrying a query/fragment — and the text after it starts a new
// reference: an absolute URL, or a relative guide path such as
// "guides/local.xml" or "child.xml?token=abc". Query commas
// ("https://guide.example/epg?channels=news,sports") and path commas
// ("https://guide.test/a,b.xml") therefore stay inside one entry.
// A comma with adjacent whitespace can also split an extensionless absolute
// URL or relative guide path from a recognizable guide reference.
//
// Empty legacy fields are discarded: a trailing comma after a complete guide
// ("https://guide.test/epg.xml,") and consecutive commas ("a.xml,,b.xml") are
// delimiters, not part of the adjacent URL. Consecutive commas also split an
// extensionless relative guide on the left ("guides/east,,guides/west"), while
// a scheme-bearing URL keeps them ("https://guide.test/a,,b.xml") because its
// path may itself contain ",,".
//
// The completeness of the current entry is tracked incrementally, so the scan
// uses bounded suffix checks per comma and validates extensionless references
// at most twice per entry, keeping the scan linear.
func forEachEPGListEntry(raw string, visit func(entry string) bool) {
	start := 0
	state := epgEntryState{lastNonSpace: -1}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '\\' {
			// The escaped byte is content: it can never terminate the entry.
			if i+1 < len(raw) {
				state.observe(c, i)
				i++
				c = raw[i]
			}
			state.observe(c, i)
			continue
		}
		if c == ',' {
			// Inspect the whole delimiter run once. In a query an interior
			// run can be literal, even when it contains several commas.
			next := i + 1
			for next < len(raw) && (raw[next] == ' ' || raw[next] == '\t' || raw[next] == ',') {
				next++
			}
			entryEmpty := state.lastNonSpace < start
			split := entryEmpty
			if next == len(raw) {
				split = split || state.complete(raw, start) || state.extensionlessReference(raw, start)
			} else {
				delimiters := raw[i+1 : next]
				doubled := strings.ContainsRune(delimiters, ',')
				// Whitespace immediately before the comma marks the delimiter
				// just like whitespace after it, so "guides/main ,/tmp/extra"
				// splits like "guides/main, /tmp/extra".
				spaced := strings.ContainsAny(delimiters, " \t") ||
					(i > 0 && (raw[i-1] == ' ' || raw[i-1] == '\t'))
				split = split || (startsWithURIScheme(raw[next:]) && epgNextFieldControlFree(raw, next)) ||
					(state.complete(raw, start) && (doubled && !state.query && epgNextFieldControlFree(raw, next) || epgNextIsReference(raw, next, spaced, state.query)))
				if !split && !state.checkedExtensionless {
					if doubled && !state.query && epgNextFieldControlFree(raw, next) &&
						!startsWithURIScheme(strings.TrimLeft(raw[start:state.lastNonSpace+1], " \t")) {
						// An empty field ("a,,b" or "a, ,b") is unambiguous delimiter
						// evidence, so an extensionless relative guide on the left
						// splits there like it did before the incremental splitter.
						// A scheme-bearing URL keeps the run: its path may itself
						// contain ",," and the historical record stays one guide.
						state.checkedExtensionless = true
						split = state.extensionlessReference(raw, start)
					} else if (state.lastNonSpace < i-1 || spaced) &&
						epgNextIsReference(raw, next, spaced, state.query) {
						// A failed reference parse must not rescan a growing prefix
						// at every whitespace-delimited comma.
						state.checkedExtensionless = true
						split = state.extensionlessReference(raw, start)
					}
				}
			}
			if split {
				if !entryEmpty && !visit(unescapeLegacyEPGListEntry(raw[start:i])) {
					return
				}
				start = next
				state = epgEntryState{lastNonSpace: -1}
			} else {
				// Keep the delimiter run verbatim and leave the next field
				// for the regular entry scan.
				state.observe(',', i)
			}
			i = next - 1
			continue
		}
		state.observe(c, i)
	}
	// A trailing delimiter leaves an empty final field; discard it like every
	// other empty legacy entry.
	if tail := raw[start:]; strings.Trim(tail, " \t") != "" {
		visit(unescapeLegacyEPGListEntry(tail))
	}
}

// epgEntryState is the incremental completeness state of one list entry.
type epgEntryState struct {
	lastNonSpace         int  // byte index of the last non-space byte, -1 when none
	invalid              bool // a quote or line break: never a complete reference
	query                bool // the entry carries a '?' or '#'
	checkedExtensionless bool // checked an extensionless reference at a spaced comma
}

func (s *epgEntryState) observe(c byte, index int) {
	switch c {
	case ' ', '\t':
		return
	case '"', '\r', '\n':
		s.invalid = true
	case '?', '#':
		s.query = true
	}
	s.lastNonSpace = index
}

// complete reports whether the entry raw[start:] scanned so far is a complete
// guide reference.
func (s *epgEntryState) complete(raw string, start int) bool {
	if s.invalid || s.lastNonSpace < start {
		return false
	}
	// A query or fragment proves the entry is a complete URL rather than a path
	// that continues through a literal comma.
	if s.query || raw[s.lastNonSpace] == '/' {
		return true
	}
	return epgEntryHasGuideSuffix(raw, start, s.lastNonSpace+1)
}

// extensionlessReference checks whether an extensionless entry is an absolute
// URL or a valid relative/local guide path (such as "guides/main").
func (s *epgEntryState) extensionlessReference(raw string, start int) bool {
	if s.invalid || s.lastNonSpace < start {
		return false
	}
	ref := strings.TrimLeft(raw[start:s.lastNonSpace+1], " \t")
	if ref == "" {
		return false
	}
	unescaped := unescapeLegacyEPGListEntry(ref)
	if strings.ContainsFunc(unescaped, isASCIIControl) {
		return false
	}
	if absoluteNativePathPrefix(unescaped) && !strings.HasPrefix(unescaped, "//") {
		return true
	}
	if strings.ContainsAny(ref, " \t") {
		return false
	}
	if startsWithURIScheme(ref) {
		u, err := url.Parse(unescaped)
		return err == nil && u.Scheme != "" && (u.Hostname() != "" || u.Scheme == "file" && u.Path != "")
	}
	if absoluteFilePrefix(unescaped) {
		return true
	}
	if strings.ContainsRune(unescaped, '\\') {
		first, _, _ := strings.Cut(unescaped, `\`)
		return !strings.ContainsRune(first, ':')
	}
	if !strings.ContainsRune(unescaped, '/') {
		return false
	}
	u, err := url.Parse(unescaped)
	if err != nil {
		// Native relative paths may carry literal '%' bytes (for example
		// "guides/100%/main"). They are not URI escapes, so validate the path
		// shape with every percent sign treated as literal data.
		if !strings.ContainsRune(unescaped, '%') {
			return false
		}
		u, err = url.Parse(strings.ReplaceAll(unescaped, "%", "%25"))
	}
	return err == nil && u.Scheme == "" &&
		(u.Host == "" && u.Path != "" || strings.HasPrefix(unescaped, "//") && u.Hostname() != "")
}

// epgEntryHasGuideSuffix reports whether the entry raw[start:end] ends with a
// guide document extension. Only a bounded suffix window is unescaped, so the
// check stays constant-time per comma and allocates nothing.
func epgEntryHasGuideSuffix(raw string, start, end int) bool {
	var buf [16]byte
	n := 0
	w := end - len(buf)
	if w < start {
		w = start
	}
	for k := w; k < end && n < len(buf); k++ {
		if raw[k] == '\\' && k+1 < end && (raw[k+1] == '\\' || raw[k+1] == ',') {
			k++
		}
		buf[n] = raw[k]
		n++
	}
	return epgHasGuideExtensionFold(buf[:n])
}

func epgHasGuideExtensionFold(s []byte) bool {
	for _, ext := range epgGuideExtensions {
		if len(s) < len(ext) {
			continue
		}
		tail := s[len(s)-len(ext):]
		match := true
		for i := 0; i < len(ext); i++ {
			c := tail[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != ext[i] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// epgNextIsReference reports whether the text after a list comma starts a new
// guide reference. Relative references may carry a query or fragment
// ("child.xml?token=abc"), so the extension check looks only at the path part.
// A value that lacks a URI scheme, directory suffix, or recognized EPG
// extension (such as "sports" or "west/coast") may continue a query.
//
// nativePath enables the extensionless absolute native-path recognition
// ("/tmp/guides", "C:\guides", "\\server\share") at spaced list commas.
// queryOwned reports whether the entry before the comma carries a '?' query or
// '#' fragment that could own it. After an unspaced comma, a slash-prefixed
// continuation such as "https://guide.test/epg?region=east,/west" belongs to
// the current guide URL only in that case; without query or fragment evidence
// a complete absolute guide document ("/guides/west.xml") starts a new entry.
// epgNextFieldControlFree reports whether the comma-delimited field starting at
// from (after skipping leading delimiter whitespace) contains no ASCII control
// bytes. Legacy list escapes only rewrite "\\" and "\,", neither of which can
// add or remove an ASCII control byte, so checking raw bytes directly avoids
// any allocation on capped tails.
func epgNextFieldControlFree(raw string, from int) bool {
	i := from
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	end := len(raw)
	for j := i; j < len(raw); j++ {
		c := raw[j]
		if c == '\\' {
			j++
			continue
		}
		if c == ',' {
			end = j
			break
		}
	}
	ref := strings.TrimRight(raw[i:end], " \t")
	for k := 0; k < len(ref); k++ {
		if ref[k] < 0x20 || ref[k] == 0x7f {
			return false
		}
	}
	return true
}

func epgNextIsReference(raw string, from int, nativePath, queryOwned bool) bool {
	i := from
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	if i >= len(raw) {
		return false
	}
	if startsWithURIScheme(raw[i:]) {
		return epgNextFieldControlFree(raw, i)
	}
	end := len(raw)
	// Scan the full comma-delimited candidate field so embedded CR/LF, other
	// ASCII controls, or unexpected whitespace invalidate the candidate instead
	// of validating only a truncated prefix.
	schemeRelative := strings.HasPrefix(raw[i:], "//")
	nativeAbsolute := absoluteNativePathPrefix(raw[i:]) && !schemeRelative
	for j := i; j < len(raw); j++ {
		c := raw[j]
		if c == '\\' {
			j++
			continue
		}
		if c == ',' {
			end = j
			break
		}
	}
	ref := strings.TrimRight(raw[i:end], " \t")
	if ref == "" || strings.ContainsAny(ref, "\"\r\n") {
		return false
	}
	for k := 0; k < len(ref); k++ {
		if ref[k] < 0x20 || ref[k] == 0x7f {
			return false
		}
	}
	if !nativeAbsolute && strings.ContainsAny(ref, " \t") {
		return false
	}
	pathEnd := len(ref)
	if k := strings.IndexAny(ref, "?#"); k >= 0 {
		pathEnd = k
	}
	if schemeRelative {
		if !epgValidSchemeRelativeRef(ref) {
			return false
		}
		if nativePath {
			return true
		}
		if queryOwned {
			return false
		}
		return (pathEnd > 0 && ref[pathEnd-1] == '/') || epgEntryHasGuideSuffix(ref, 0, pathEnd)
	}
	// An absolute native path (POSIX, Windows drive, or UNC share) is a guide
	// reference at a spaced comma. At an unspaced comma it is one only when the
	// preceding entry cannot own the comma through a query or fragment: then a
	// complete guide document splits the list, while an extensionless suffix
	// such as "/suffix" keeps the historical single-entry continuation.
	if absoluteFilePrefix(ref[:pathEnd]) {
		if nativePath {
			return true
		}
		if queryOwned {
			return false
		}
	}
	return (pathEnd > 0 && ref[pathEnd-1] == '/') || epgEntryHasGuideSuffix(ref, 0, pathEnd)
}

// epgValidSchemeRelativeRef validates a "//authority..." EPG reference with the
// exact parsing rules of net/url.Parse (requiring Scheme == "" and Hostname() != "")
// without allocating so capped lookahead tails stay zero-allocation.
func epgValidSchemeRelativeRef(ref string) bool {
	if !strings.HasPrefix(ref, "//") {
		return false
	}
	rest := ref[2:]
	// net/url.Parse rejects ASCII control bytes and DEL in the raw URL before
	// it splits off the fragment, so the same byte scan rejects
	// "//guide.test/g\x01.xml" and "//guide.test/g.xml?q=\x7f". Scanning only
	// the pre-fragment part matches url.Parse exactly: a control byte inside
	// the fragment is accepted there. The scan is a plain byte loop with no
	// allocation, so capped lookahead tails stay zero-allocation.
	fragIdx := strings.IndexByte(rest, '#')
	head := rest
	if fragIdx >= 0 {
		head = rest[:fragIdx]
	}
	for k := 0; k < len(head); k++ {
		if head[k] < 0x20 || head[k] == 0x7f {
			return false
		}
	}
	beforeFrag := rest
	if fragIdx >= 0 {
		if !epgValidPercentEscapes(rest[fragIdx+1:]) {
			return false
		}
		beforeFrag = rest[:fragIdx]
	}
	beforeQuery := beforeFrag
	if queryIdx := strings.IndexByte(beforeFrag, '?'); queryIdx >= 0 {
		// net/url.Parse leaves RawQuery unescaped (e.g. "?label=50%").
		beforeQuery = beforeFrag[:queryIdx]
	}
	authority := beforeQuery
	if slashIdx := strings.IndexByte(beforeQuery, '/'); slashIdx >= 0 {
		authority = beforeQuery[:slashIdx]
		if !epgValidPercentEscapes(beforeQuery[slashIdx:]) {
			return false
		}
	}
	if authority == "" {
		return false
	}
	hostPort := authority
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		userinfo := authority[:at]
		if !epgValidURLUserinfo(userinfo) {
			return false
		}
		hostPort = authority[at+1:]
	}
	if hostPort == "" {
		return false
	}
	if open := strings.LastIndexByte(hostPort, '['); open > 0 {
		return false
	} else if open == 0 {
		closeBracket := strings.LastIndexByte(hostPort, ']')
		if closeBracket <= 1 {
			return false
		}
		colonPort := hostPort[closeBracket+1:]
		if !epgValidOptionalPort(colonPort) {
			return false
		}
		inner := hostPort[1:closeBracket]
		ipPart := inner
		if zoneIdx := strings.Index(inner, "%25"); zoneIdx >= 0 {
			ipPart = inner[:zoneIdx]
			zonePart := inner[zoneIdx:]
			// netip.ParseAddr rejects an empty zone ("fe80::1%") and accepts any
			// non-empty zone string; validate percent escapes directly in place
			// with zero allocation and no length limit.
			if len(zonePart) <= 3 || !epgValidHostEscapes(zonePart, true) {
				return false
			}
		}
		// A percent escape in the address part (before the zone) always decodes
		// to a byte >= 0x80: net/url's host unescape only admits non-ASCII bytes
		// (and %25, which would have started the zone above). netip.ParseAddr
		// rejects such bytes, so reject the escape directly. Parsing the escaped
		// text would misread a raw "%80" as a zone specifier and accept
		// "[fe80::1%80]", which url.Parse rejects.
		if strings.IndexByte(ipPart, '%') >= 0 {
			return false
		}
		// A valid IPv6 address literal never contains percent escapes or commas;
		// validate ipPart directly without copying.
		addr, err := netip.ParseAddr(ipPart)
		return err == nil && !addr.Is4()
	}
	host := hostPort
	if colon := strings.LastIndexByte(hostPort, ':'); colon >= 0 {
		if !epgValidOptionalPort(hostPort[colon:]) {
			return false
		}
		host = hostPort[:colon]
	}
	if host == "" {
		return false
	}
	return epgValidHostEscapes(host, false)
}

func epgValidPercentEscapes(s string) bool {
	for k := 0; k < len(s); k++ {
		if s[k] == '%' {
			if k+2 >= len(s) || !isHexDigit(s[k+1]) || !isHexDigit(s[k+2]) {
				return false
			}
			k += 2
		}
	}
	return true
}

func epgValidOptionalPort(port string) bool {
	if port == "" {
		return true
	}
	if port[0] != ':' {
		return false
	}
	for k := 1; k < len(port); k++ {
		if port[k] < '0' || port[k] > '9' {
			return false
		}
	}
	return true
}

func epgValidURLUserinfo(s string) bool {
	for k := 0; k < len(s); k++ {
		c := s[k]
		if c == '\\' && k+1 < len(s) && s[k+1] == ',' {
			// Legacy list escape "\," unescapes to ",", which is valid in userinfo.
			k++
			continue
		}
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '-', '.', '_', ':', '~', '!', '$', '&', '\'',
			'(', ')', '*', '+', ',', ';', '=', '@':
			continue
		case '%':
			if k+2 >= len(s) || !isHexDigit(s[k+1]) || !isHexDigit(s[k+2]) {
				return false
			}
			k += 2
			continue
		default:
			return false
		}
	}
	return true
}

func epgValidHostEscapes(s string, zone bool) bool {
	for k := 0; k < len(s); k++ {
		c := s[k]
		if c == '\\' && k+1 < len(s) && s[k+1] == ',' {
			// Legacy list escape "\," unescapes to ",", which is valid in host/zone.
			k++
			continue
		}
		if c == '%' {
			if k+2 >= len(s) || !isHexDigit(s[k+1]) || !isHexDigit(s[k+2]) {
				return false
			}
			isPct25 := s[k+1] == '2' && s[k+2] == '5'
			if !zone {
				if epgUnhex(s[k+1]) < 8 && !isPct25 {
					return false
				}
			} else {
				v := epgUnhex(s[k+1])<<4 | epgUnhex(s[k+2])
				if !isPct25 && v != ' ' && epgShouldEscapeHost(v) {
					return false
				}
			}
			k += 2
			continue
		}
		if c < 0x80 && epgShouldEscapeHost(c) {
			return false
		}
	}
	return true
}

func epgShouldEscapeHost(c byte) bool {
	if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') {
		return false
	}
	switch c {
	case '-', '_', '.', '~',
		'!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=', ':', '[', ']', '<', '>', '"':
		return false
	}
	return true
}

func epgUnhex(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10
	}
	return 0
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// escapeEPGListEntry escapes one guide reference for the comma-delimited
// url-tvg list: a backslash escapes the next byte, so "a,b.xml" becomes
// "a\,b.xml" and a literal backslash becomes "\\". Percent escapes are never
// rewritten, so "https://guide.test/a%2Cb.xml" round-trips verbatim and never
// collides with the literal-comma URL.
func escapeEPGListEntry(raw string) string {
	if !strings.ContainsAny(raw, `\,`) {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw) + 4)
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' || raw[i] == ',' {
			b.WriteByte('\\')
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

// unescapeEPGListEntry reverses escapeEPGListEntry. Only "\\" and "\," are
// unescaped, so a legacy value carrying an unrelated backslash (a Windows path)
// survives unchanged.
func unescapeEPGListEntry(raw string) string {
	if !strings.ContainsRune(raw, '\\') {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) && (raw[i+1] == '\\' || raw[i+1] == ',') {
			b.WriteByte(raw[i+1])
			i++
			continue
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

// unescapeLegacyEPGListEntry decodes backslash escapes in an unmarked legacy
// url-tvg / x-tvg-url list while preserving a leading Windows UNC "\\" prefix
// (e.g. "\\server\share\guide.xml"). Marked exports use unescapeEPGListEntry
// directly so every escaped backslash is decoded unambiguously.
func unescapeLegacyEPGListEntry(raw string) string {
	trimmed := strings.TrimLeft(raw, " \t")
	if len(trimmed) >= 3 && trimmed[0] == '\\' && trimmed[1] == '\\' &&
		trimmed[2] != '\\' && trimmed[2] != ',' && trimmed[2] != ' ' && trimmed[2] != '\t' {
		rest := unescapeEPGListEntry(trimmed[2:])
		if rest == trimmed[2:] {
			return raw
		}
		prefixLen := len(raw) - len(trimmed)
		return raw[:prefixLen+2] + rest
	}
	return unescapeEPGListEntry(raw)
}

// startsWithURIScheme reports whether s begins with an RFC 3986 scheme followed
// by "//", the shape of a full guide URL.
func startsWithURIScheme(s string) bool {
	if s == "" {
		return false
	}
	c := s[0]
	if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c = s[i]
		if c == ':' {
			return i+2 < len(s) && s[i+1] == '/' && s[i+2] == '/'
		}
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return false
}

func resolvePlaylistReference(raw string, base *url.URL) string {
	if raw == "" || base == nil || hasStreamSchemePrefix(raw) {
		return raw
	}
	if base.Scheme == "file" {
		if u, ok := model.LocalFileURL(raw, base); ok {
			return u.String()
		}
		return ""
	}
	if strings.ContainsRune(raw, '\\') {
		return ""
	}
	if ref, err := url.Parse(raw); err == nil && !ref.IsAbs() {
		return base.ResolveReference(ref).String()
	}
	return raw
}

// sanitizePlaylistLogo keeps only artwork references that are safe to persist: an
// HTTP(S) image URL, or a local file reference belonging to this machine. Relative
// references resolve against the playlist base; remote SMB shares, local paths in
// an HTTP(S) playlist, other schemes, and control/backslash-laden values are dropped.
// Without a base, local drive and POSIX paths are validated through model.LocalFileURL.
func sanitizePlaylistLogo(logo string, base *url.URL) string {
	logo = strings.TrimSpace(logo)
	if logo == "" || strings.ContainsFunc(logo, isASCIIControl) {
		return ""
	}
	fileBase := base != nil && base.Scheme == "file"
	if base != nil && !fileBase {
		// HTTP(S) references never use backslashes; a value that contains one
		// (an SMB share or a drive path) must not resolve against a remote list.
		if strings.ContainsRune(logo, '\\') {
			return ""
		}
		resolved := resolvePlaylistReference(logo, base)
		if !IsValidHTTPURL(resolved) || strings.ContainsRune(resolved, '\\') ||
			strings.ContainsFunc(resolved, isASCIIControl) {
			return ""
		}
		return resolved
	}
	if fileBase {
		if IsValidHTTPURL(logo) && !strings.ContainsRune(logo, '\\') {
			return logo
		}
		u, ok := model.LocalFileURL(logo, base)
		if !ok || u.Host != "" {
			return ""
		}
		return u.String()
	}
	// Without a base there is nothing to resolve against: accept an absolute
	// HTTP(S) logo (URLs cannot contain backslashes) or a local drive/POSIX path
	// that LocalFileURL validates. UNC shares resolve to a remote authority and
	// are still rejected.
	if IsValidHTTPURL(logo) {
		if strings.ContainsRune(logo, '\\') {
			return ""
		}
		return logo
	}
	if u, ok := model.LocalFileURL(logo, nil); ok && u.Host == "" {
		return logo
	}
	return ""
}

type playlistRequestOptions struct {
	userAgent   string
	referrer    string
	origin      string
	proxy       string
	socks5Proxy string
	headers     string
}

func (o *playlistRequestOptions) setOption(key, value string) {
	if isPlaylistProxyOption(key) && strings.ContainsFunc(value, isASCIIControl) {
		return
	}
	if key == keyHTTPOriginAttr && strings.ContainsFunc(value, isASCIIControl) {
		// unquotePlaylistOption trims trailing whitespace, which would silently
		// repair a control byte before normalizePlaylistOrigin sees it, so the
		// raw player-option value is checked first.
		return
	}
	value = unquotePlaylistOption(value)
	if isSingleLineHeaderAttr(key) && hasUnsafeHeaderValue(value) {
		return
	}
	switch key {
	case "http-user-agent":
		o.userAgent = value
	case "http-referrer", "http-referer":
		o.referrer = value
	case keyHTTPOriginAttr:
		if origin, ok := normalizePlaylistOrigin(value); ok {
			o.origin = origin
		}
	case "http-proxy":
		o.proxy = value
	case "socks5-proxy":
		o.socks5Proxy = value
	}
}

func (o playlistRequestOptions) merge(dst *playlistRequestOptions) {
	if o.userAgent != "" {
		dst.userAgent = o.userAgent
	}
	if o.referrer != "" {
		dst.referrer = o.referrer
	}
	if o.origin != "" {
		dst.origin = o.origin
	}
	if o.proxy != "" {
		dst.proxy = o.proxy
	}
	if o.socks5Proxy != "" {
		dst.socks5Proxy = o.socks5Proxy
	}
}

func unquotePlaylistOption(value string) string {
	v := strings.TrimLeft(strings.TrimRightFunc(value, unicode.IsSpace), " \t")
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[0] == v[len(v)-1] {
		return v[1 : len(v)-1]
	}
	return v
}

// isHeaderParamContinuation reports whether a ';'-delimited key=value segment
// is a parameter of the currently active header (e.g. Sec-CH-UA's `v="..."` or
// Alt-Svc's `ma=...` / `persist=...`) rather than the start of a new header.
func isHeaderParamContinuation(headerName, paramKey string, delim byte) bool {
	if delim != '=' {
		return false
	}
	switch strings.ToLower(headerName) {
	case "sec-ch-ua", "sec-ch-ua-full-version-list":
		return strings.EqualFold(paramKey, "v")
	case "alt-svc":
		return strings.EqualFold(paramKey, "ma") || strings.EqualFold(paramKey, "persist")
	default:
		return false
	}
}

// ParseCustomHeaders parses header assignments used by playlists and local settings.
func ParseCustomHeaders(raw string) map[string]string {
	out := make(map[string]string)
	keyByLower := make(map[string]string)
	forHeaderLine(raw, func(line, _ string) {
		visitCustomHeaderLine(line, func(name, value string) {
			if !httpguts.ValidHeaderFieldName(name) || hasUnsafeHeaderValue(value) {
				return
			}
			lower := strings.ToLower(name)
			if prev, ok := keyByLower[lower]; ok && prev != name {
				delete(out, prev)
			}
			keyByLower[lower] = name
			out[name] = value
		})
	})
	return out
}

// forHeaderLine visits physical lines with their original separators.
func forHeaderLine(raw string, visit func(line, separator string)) {
	for raw != "" {
		i := strings.IndexAny(raw, "\r\n")
		if i < 0 {
			visit(raw, "")
			return
		}
		end := i + 1
		if raw[i] == '\r' && end < len(raw) && raw[end] == '\n' {
			end++
		}
		visit(raw[:i], raw[i:end])
		raw = raw[end:]
	}
}

func hasLaterUnescapedQuote(line string, afterIdx int) bool {
	for i := afterIdx + 1; i < len(line); i++ {
		if line[i] == '\\' && i+1 < len(line) {
			i++
			continue
		}
		if line[i] == '"' {
			return true
		}
	}
	return false
}

// isHeaderValueOpeningQuote reports whether the '"' at quoteIdx begins a new
// semicolon-delimited "HeaderName=\"...\"" assignment rather than closing an
// earlier unmatched quote opened at openIdx.
func isHeaderValueOpeningQuote(line string, openIdx, quoteIdx, lastSemi int) bool {
	if lastSemi <= openIdx {
		return false
	}
	prefix := strings.TrimSpace(line[lastSemi+1 : quoteIdx])
	if !strings.HasSuffix(prefix, "=") {
		return false
	}
	name := strings.TrimSpace(prefix[:len(prefix)-1])
	if name == "" {
		return false
	}
	if _, _, delim, ok := model.SplitCustomHeaderKV(name + "=x"); !ok || delim != '=' {
		return false
	}
	return hasLaterUnescapedQuote(line, quoteIdx)
}

func hasClosingQuote(line string, openIdx int) bool {
	lastSemi := -1
	for i := openIdx + 1; i < len(line); i++ {
		if line[i] == '\\' && i+1 < len(line) {
			i++
			continue
		}
		if line[i] == ';' {
			lastSemi = i
			continue
		}
		if line[i] == '"' {
			if isHeaderValueOpeningQuote(line, openIdx, i, lastSemi) {
				return false
			}
			return true
		}
	}
	return false
}

func hasClosingParen(line string, openIdx int) bool {
	depth := 1
	inQuote := false
	for i := openIdx + 1; i < len(line); i++ {
		if line[i] == '\\' && i+1 < len(line) {
			i++
			continue
		}
		if inQuote {
			if line[i] == '"' {
				inQuote = false
			}
			continue
		}
		switch line[i] {
		case '"':
			if hasClosingQuote(line, i) {
				inQuote = true
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

// cutCustomHeaderSegment splits line at the first ';' outside balanced
// double-quoted strings (respecting '\"' escapes) and balanced '(...)'
// comment groups (respecting '\(' / '\)' escapes and quoted strings). Unmatched
// '"' or '(' are treated as literal characters so they cannot swallow
// subsequent headers.
func cutCustomHeaderSegment(line string) (segment, rest string, found bool) {
	inQuote := false
	parenDepth := 0
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inQuote {
			if ch == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if ch == '"' {
				inQuote = false
			}
			continue
		}
		if parenDepth > 0 {
			if ch == '\\' && i+1 < len(line) {
				i++
				continue
			}
			switch ch {
			case '"':
				if hasClosingQuote(line, i) {
					inQuote = true
				}
			case '(':
				parenDepth++
			case ')':
				parenDepth--
			}
			continue
		}
		switch ch {
		case '"':
			if hasClosingQuote(line, i) {
				inQuote = true
			}
		case '(':
			if hasClosingParen(line, i) {
				parenDepth++
			}
		case ';':
			return line[:i], line[i+1:], true
		}
	}
	return line, "", false
}

func visitCustomHeaderLine(line string, visit func(name, value string)) {
	model.VisitCustomHeaderLine(line, model.CustomHeaderLineOptions{
		CutSegment:          cutCustomHeaderSegment,
		IsParamContinuation: isHeaderParamContinuation,
		PreserveRestSpacing: true,
	}, visit)
}

// IsBlockedRequestHeader identifies routing, framing and hop-by-hop headers.
func IsBlockedRequestHeader(name string) bool {
	switch strings.ToLower(name) {
	case "host", "content-length", "transfer-encoding", "connection", "keep-alive",
		"proxy-connection", "proxy-authorization", "proxy-authenticate", "te", "trailer", "upgrade", "expect":
		return true
	}
	return false
}

func validPlaylistHeader(name, value string) bool {
	return httpguts.ValidHeaderFieldName(name) && !hasUnsafeHeaderValue(value) && !IsBlockedRequestHeader(name)
}

// Keep the original formatting of valid header lines for export round-trips.
func sanitizePlaylistHeaderAttribute(raw string) string {
	var filtered strings.Builder
	offset := 0
	forHeaderLine(raw, func(line, separator string) {
		start := offset
		offset += len(line) + len(separator)
		invalid := false
		visitCustomHeaderLine(line, func(name, value string) {
			invalid = invalid || !validPlaylistHeader(name, value)
		})
		if !invalid {
			if filtered.Cap() != 0 {
				filtered.WriteString(line)
				filtered.WriteString(separator)
			}
			return
		}
		if filtered.Cap() == 0 {
			filtered.Grow(len(raw))
			filtered.WriteString(raw[:start])
		}
		visitCustomHeaderLine(line, func(name, value string) {
			if !validPlaylistHeader(name, value) {
				return
			}
			filtered.WriteString(name)
			filtered.WriteString(": ")
			filtered.WriteString(value)
			if separator == "" {
				separator = "\n"
			}
			filtered.WriteString(separator)
		})
	})
	if filtered.Cap() == 0 {
		return raw
	}
	return filtered.String()
}

// playlistHeaderOptionName recognizes an option using the same key decoding
// and validation in both route import and TXT field detection.
func playlistHeaderOptionName(field string) string {
	name, _, ok := strings.Cut(field, "=")
	if !ok {
		return ""
	}
	name = strings.Trim(unescapePlaylistHeaderOption(name), " \t")
	if httpguts.ValidHeaderFieldName(name) {
		return name
	}
	return ""
}

func parsePlaylistHeaderOptions(raw string) (playlistRequestOptions, bool) {
	var options playlistRequestOptions
	var headers strings.Builder
	found := false
	for field := range strings.SplitSeq(raw, "&") {
		name := playlistHeaderOptionName(field)
		if name == "" {
			continue
		}
		_, rawValue, _ := strings.Cut(field, "=")
		found = true
		lowered := strings.ToLower(name)
		if lowered == keyHTTPOriginAttr {
			// The pipe option is the same Origin source as the attribute and
			// player-option forms: fold it through the validated merge instead of
			// writing a literal header line here, so an empty, malformed, or
			// already-assigned Origin can never produce a duplicate header.
			// The value is validated exactly as written: splitPlaylistRouteOptionsTail
			// re-attaches the physical line's trailing whitespace so a trailing
			// tab or VT refuses the source instead of being trimmed into a
			// request header.
			if origin, ok := normalizePlaylistOrigin(unescapePlaylistHeaderOption(rawValue)); ok {
				options.origin = origin
			}
			continue
		}
		// Trim only the physical-line whitespace the route parser re-attached,
		// BEFORE percent-decoding. Trimming the decoded value would silently
		// repair an encoded CR/LF (%0A, %0D) into a plain user-agent, referrer,
		// proxy, or custom header value instead of refusing it.
		value := unescapePlaylistHeaderOption(strings.TrimSpace(rawValue))
		if !validPlaylistHeader(name, value) {
			continue
		}
		if isPlaylistProxyOption(lowered) && strings.ContainsFunc(value, isASCIIControl) {
			continue
		}
		switch lowered {
		case "user-agent", "http-user-agent":
			options.userAgent = value
		case "referer", "referrer", "http-referer", "http-referrer":
			options.referrer = value
		case "http-proxy":
			options.proxy = playlistProxyOptionValue(strings.TrimSpace(rawValue))
		case "socks5-proxy":
			options.socks5Proxy = playlistProxyOptionValue(strings.TrimSpace(rawValue))
		default:
			if headers.Len() > 0 {
				headers.WriteByte('\n')
			}
			headers.WriteString(name)
			headers.WriteString(": ")
			headers.WriteString(value)
		}
	}
	options.headers = headers.String()
	return options, found
}

// playlistProxyOptionValue decodes a player-option proxy value. A value that is
// already a URI keeps its percent escapes: decoding them would turn an escaped
// '/' inside userinfo into a path separator, so the export scanner would stop
// before the '@' and write credentials to a plain-text playlist, and the proxy
// URL would no longer name the same host. A fully percent-encoded proxy value
// still decodes once. A scheme-less address with literal '@' also already
// has a userinfo delimiter and must keep the escapes inside its credentials.
func playlistProxyOptionValue(raw string) string {
	if strings.Contains(raw, "://") || strings.HasPrefix(raw, "//") || strings.Contains(raw, "@") {
		return raw
	}
	return unescapePlaylistHeaderOption(raw)
}

func unescapePlaylistHeaderOption(raw string) string {
	if decoded, err := url.QueryUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

func appendPlaylistHeaders(dst *strings.Builder, headers string) {
	if headers == "" {
		return
	}
	if dst.Len() > 0 {
		dst.WriteByte('\n')
	}
	dst.WriteString(headers)
}

func joinPlaylistHeaders(first, second string) string {
	if first == "" {
		return second
	}
	if second == "" {
		return first
	}
	return first + "\n" + second
}

// playlistHeadersContain reports whether raw already assigns the named header,
// matching the same line grammar the request pipeline uses.
func playlistHeadersContain(raw, name string) bool {
	found := false
	forHeaderLine(raw, func(line, _ string) {
		visitCustomHeaderLine(line, func(lineName, _ string) {
			if strings.EqualFold(strings.TrimSpace(lineName), name) {
				found = true
			}
		})
	})
	return found
}

// normalizePlaylistOrigin validates an http-origin value as the serialized
// origin an RFC 6454 Origin header may carry: the literal "null" opaque origin,
// or an http(s) scheme with a non-empty host and an optional port, with no
// credentials, path, query, or fragment. Surrounding spaces are trimmed; inner
// whitespace, control bytes, and malformed strings ("not an origin") are
// refused so a bad value never becomes a request header.
func normalizePlaylistOrigin(raw string) (string, bool) {
	// Any ASCII control byte refuses the value outright. Trimming first would
	// silently repair a trailing tab, VT, CR, or LF into a well-formed origin
	// and let it become a request header.
	if strings.ContainsFunc(raw, isASCIIControl) {
		return "", false
	}
	// Only plain ASCII spaces are tolerated as padding around the serialized
	// origin. Any other whitespace there is malformed, and silently trimming
	// it would change the value that goes on the wire.
	origin := strings.Trim(raw, " ")
	if origin == "" || strings.ContainsFunc(origin, unicode.IsSpace) || hasUnsafeHeaderValue(origin) {
		return "", false
	}
	if origin == "null" {
		return origin, true
	}
	// A trailing '#' or '?' leaves Fragment/RawQuery empty in net/url, so a
	// bare marker would otherwise survive url.Parse as a clean origin.
	if strings.ContainsRune(origin, '\\') || strings.ContainsAny(origin, "#?") {
		return "", false
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	if u.Host == "" || strings.TrimSpace(u.Hostname()) == "" || u.User != nil ||
		u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.Opaque != "" {
		return "", false
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n <= 0 || n > 65535 {
			return "", false
		}
	}
	return origin, true
}

// mergePlaylistOriginHeader folds a validated http-origin value into the
// http-header field as a regular Origin header. Every http-origin source
// (#EXTM3U, #EXTINF, #EXTVLCOPT, and the |http-origin= pipe option) goes
// through here: an empty or malformed value is ignored, and an existing Origin
// assignment wins, so a dedicated header and an option can never send the same
// header twice.
func mergePlaylistOriginHeader(headers, origin string) string {
	origin, ok := normalizePlaylistOrigin(origin)
	if !ok || playlistHeadersContain(headers, "Origin") {
		return headers
	}
	return joinPlaylistHeaders(headers, "Origin: "+origin)
}

// playlistOriginHeaderBytes is the materialized cost mergePlaylistOriginHeader
// adds to one http-header value, or 0 when the origin would be refused. The
// parse budget charges it for the one dedicated source that actually claims a
// route's http-header, never for a source an explicit Origin line overrides.
// existing reports whether the route's own pipe headers already materialized
// an http-header value: streamRoute.materializedBytes charged that value with
// the map key, exactly as it charges an explicit |Origin= pipe header, so the
// merge only appends "\nOrigin: <origin>"; a route without its own headers
// creates the key, and it pays the same key byte streamRoute.materializedBytes
// charges an explicit pipe header, so |Origin= and |http-origin= hit the parse
// cap at exactly the same playlist size with or without channel headers.
func playlistOriginHeaderBytes(origin string, existing bool) int {
	normalized, ok := normalizePlaylistOrigin(origin)
	if !ok {
		return 0
	}
	if existing {
		return 1 + len("Origin: ") + len(normalized)
	}
	return len(model.KeyHTTPHeader) + len("Origin: ") + len(normalized) + 1
}

// routeOriginHeaderBytes reports how many materialized bytes the dedicated
// Origin sources add to one route's http-header. It mirrors
// applyRouteAndOrigins: an Origin line already present in the channel or the
// route's own headers suppresses every source, and the first valid source
// claims the header, so an overridden #EXTM3U fallback is never charged to
// the parse budget.
func routeOriginHeaderBytes(headers string, route streamRoute, entryOrigin, pendingOrigin, globalOrigin string) int {
	if playlistHeadersContain(headers, "Origin") || playlistHeadersContain(route.options.headers, "Origin") {
		return 0
	}
	// An explicit |Origin= pipe header is charged the http-header map key by
	// streamRoute.materializedBytes once per route, even when the channel
	// already carries its own http-header value. The dedicated form must match
	// that accounting byte for byte, so only the route's own pipe headers
	// suppress the key charge here: a channel-level value alone must not,
	// or |http-origin= would buy len("http-header") bytes per route that the
	// explicit form pays.
	existing := len(route.options.headers) > 0
	for _, origin := range [...]string{entryOrigin, pendingOrigin, route.options.origin, globalOrigin} {
		if origin == "" {
			continue
		}
		if n := playlistOriginHeaderBytes(origin, existing); n > 0 {
			return n
		}
	}
	return 0
}

type streamRoute struct {
	url     string
	options playlistRequestOptions
}

// materializedBytes reports the route's own materialized cost, including its
// explicit pipe headers. The dedicated Origin sources are NOT charged here:
// routeOriginHeaderBytes is the single source of truth for those bytes, so an
// applied origin is charged once and a suppressed one is never charged.
func (r streamRoute) materializedBytes() int {
	size := len(r.url)
	if r.options.userAgent != "" {
		size += len(model.KeyHTTPUserAgent) + len(r.options.userAgent)
	}
	if r.options.referrer != "" {
		size += len(model.KeyHTTPReferrer) + len(r.options.referrer)
	}
	if r.options.proxy != "" {
		size += len(model.KeyHTTPProxy) + len(r.options.proxy)
	}
	if r.options.socks5Proxy != "" {
		size += len(model.KeySOCKS5Proxy) + len(r.options.socks5Proxy)
	}
	if r.options.headers != "" {
		size += len(model.KeyHTTPHeader) + len(r.options.headers) + 1
	}
	return size
}

func (r streamRoute) apply(ch model.Channel) {
	ch[model.KeyURL] = r.url
	if r.options.userAgent != "" {
		ch[model.KeyHTTPUserAgent] = r.options.userAgent
		delete(ch, model.KeyHTTPUserAgentLiteral)
	}
	if r.options.referrer != "" {
		ch[model.KeyHTTPReferrer] = r.options.referrer
	}
	if r.options.proxy != "" {
		ch[model.KeyHTTPProxy] = r.options.proxy
	}
	if r.options.socks5Proxy != "" {
		ch[model.KeySOCKS5Proxy] = r.options.socks5Proxy
	}
	// Explicit pipe headers join first: an Origin line among them wins over
	// every dedicated origin source, exactly like an explicit #EXTINF
	// http-header. The dedicated sources are settled by applyRouteAndOrigins.
	if r.options.headers != "" {
		ch[model.KeyHTTPHeader] = joinPlaylistHeaders(ch[model.KeyHTTPHeader], r.options.headers)
	}
}

// applyRouteAndOrigins applies one route and then folds the dedicated Origin
// sources into http-header in precedence order: #EXTINF attribute, #EXTVLCOPT
// option, |http-origin= route option, then the playlist-wide #EXTM3U fallback.
// Every merge skips when an Origin line is already present, so an explicit
// channel or pipe origin always wins and no source can duplicate the header.
func (r streamRoute) applyRouteAndOrigins(ch model.Channel, entryOrigin, pendingOrigin, globalOrigin string) {
	r.apply(ch)
	for _, origin := range [...]string{entryOrigin, pendingOrigin, r.options.origin, globalOrigin} {
		if origin == "" {
			continue
		}
		if merged := mergePlaylistOriginHeader(ch[model.KeyHTTPHeader], origin); merged != "" {
			ch[model.KeyHTTPHeader] = merged
		}
	}
}

// parseStreamRoutesInto splits multi-route syntax at '#' boundaries followed by
// a stream scheme or a network-path reference, preserving ordinary URL fragments,
// for an explicit route line (an M3U URI line, a bare unnamed TXT route, or a '#'
// alternate), and appends alternates to out. The primary route must be valid;
// malformed alternates are skipped. The whole line is the route, so every '|'
// starts the option tail without the named-TXT channel-name heuristics.
func parseStreamRoutesInto(rawURL string, base *url.URL, out []streamRoute) []streamRoute {
	return parseStreamRoutesWith(rawURL, base, out, true)
}

// parseTXTStreamRoutesInto parses routes from a candidate that starts after a
// comma of a named TXT record. The text before the pipe may belong to the
// channel name there, so a pipe whose ampersand options belong to a later
// comma-separated stream reference is not accepted as an option boundary.
func parseTXTStreamRoutesInto(rawURL string, base *url.URL, out []streamRoute) []streamRoute {
	return parseStreamRoutesWith(rawURL, base, out, false)
}

func parseStreamRoutesWith(rawURL string, base *url.URL, out []streamRoute, explicitOptions bool) []streamRoute {
	// Capture the trailing whitespace TrimSpace removes before trimming: a
	// physical URI line ending in a tab or VT keeps that byte on its final
	// pipe-option value so validation can refuse it.
	tail := playlistRouteTail(rawURL)
	s := strings.TrimSpace(rawURL)
	if s == "" || (base == nil && !hasStreamSchemePrefix(s)) {
		return out
	}
	for start := 0; start < len(s); {
		end := start + playlistRouteEnd(s[start:], base)
		part := s[start:end]
		var options playlistRequestOptions
		owned := true
		if explicitOptions || start > 0 {
			// Only the candidate primary span of a named TXT record is subject
			// to the comma-ownership heuristic. Every span after a '#' is an
			// explicit alternate route, so its pipe always starts its own
			// option tail even when an option value holds a comma followed by
			// a query-bearing URL.
			if tail != "" && end == len(s) {
				part, options = splitPlaylistRouteOptionsTail(part, tail)
			} else {
				part, options = splitPlaylistRouteOptions(part)
			}
		} else if tail != "" && end == len(s) {
			part, options, owned = splitOwnedPlaylistRouteOptionsTail(part, tail, base)
		} else {
			part, options, owned = splitOwnedPlaylistRouteOptions(part, base)
		}
		if !owned {
			// The span mixes a stream with a later reference whose query owns
			// the would-be options; skip it so a later comma can start the real
			// stream instead of importing a channel label as the URL.
			if len(out) == 0 {
				return nil
			}
			start = end + 1
			continue
		}
		route := streamRoute{url: part, options: options}
		if base != nil && (base.Scheme == "file" || !strings.ContainsAny(part, " \t\r\n")) {
			route.url = resolvePlaylistReference(part, base)
		}
		if IsSupportedStreamURL(route.url) || (base != nil && base.Scheme == "file" && strings.HasPrefix(route.url, "file://")) {
			out = append(out, route)
		} else if len(out) == 0 {
			return nil
		}
		start = end + 1
	}
	return out
}

// applyStreamRoutes attaches the primary and alternate URLs with their own headers.
func applyStreamRoutes(ch model.Channel, routes []streamRoute) {
	applyStreamRoutesWithOrigins(ch, routes, "", "", "")
}

// applyStreamRoutesWithOrigins is applyStreamRoutes plus the channel-level
// dedicated Origin sources (#EXTINF attribute and #EXTVLCOPT option) and the
// playlist-wide #EXTM3U fallback, applied through applyRouteAndOrigins.
func applyStreamRoutesWithOrigins(ch model.Channel, routes []streamRoute, entryOrigin, pendingOrigin, globalOrigin string) {
	if len(routes) == 0 {
		return
	}
	if len(routes) > 1 {
		subs := make([]model.Channel, 0, len(routes)-1)
		for _, route := range routes[1:] {
			sub := ch.Clone()
			delete(sub, model.KeySubChannels)
			delete(sub, model.KeySubChannelsCount)
			delete(sub, model.KeyChannelKey)
			route.applyRouteAndOrigins(sub, entryOrigin, pendingOrigin, globalOrigin)
			sub.EnsureKey()
			subs = append(subs, sub)
		}
		ch.SetSubChannels(subs)
	}
	routes[0].applyRouteAndOrigins(ch, entryOrigin, pendingOrigin, globalOrigin)
}

// exportAttrPrefixes precomputes ` key="` for every key in exportAttrOrder to
// avoid three separate Builder writes per attribute during ExportM3UWithStats.
var exportAttrPrefixes = func() []string {
	out := make([]string, len(exportAttrOrder))
	for i, k := range exportAttrOrder {
		out[i] = " " + k + `="`
	}
	return out
}()

// ExportM3U serializes channels and header metadata back into standard M3U format.
// Only non-empty attributes are emitted, in fixed order for deterministic diffs.
func ExportM3U(res *model.PlaylistResult) string {
	content, _, _ := ExportM3UWithStats(res)
	return content
}

// ExportM3UWithStats also counts the primary channels and alternate routes
// written to the playlist and those skipped because they have no URL.
func ExportM3UWithStats(res *model.PlaylistResult) (content string, exported int, skipped int) {
	if res == nil {
		return "#EXTM3U\n", 0, 0
	}
	var b strings.Builder
	if n := len(res.Channels); n > 0 {
		// A fully attributed #EXTINF line plus its URL averages ~500 bytes;
		// pre-sizing avoids repeated buffer doublings on large playlists while
		// the cap keeps a channel list of tiny entries from over-reserving.
		hint := n * 512
		if hint > 16<<20 {
			hint = 16 << 20
		}
		b.Grow(hint)
	}
	b.WriteString("#EXTM3U")
	if len(res.URLTvgs) > 0 {
		// Backslash-escape literal commas and backslashes inside each guide URL
		// and mark the header with x-kankan-epg-list="1" so reimport splits
		// strictly on unescaped commas for any URL combination (including
		// extensionless endpoints and queries with commas), while keeping
		// pre-existing "%2C" escapes verbatim.
		encoded := make([]string, 0, len(res.URLTvgs))
		for _, tvg := range res.URLTvgs {
			trimmed := strings.TrimSpace(tvg)
			if exportURLTvgEmbedsCredentials(trimmed) {
				continue
			}
			encoded = append(encoded, escapeAttr(escapeEPGListEntry(tvg)))
		}
		if len(encoded) > 0 {
			b.WriteString(` url-tvg="`)
			b.WriteString(strings.Join(encoded, ","))
			b.WriteString(`" x-kankan-epg-list="1"`)
		}
	}
	if res.Catchup != "" {
		b.WriteString(` catchup="`)
		b.WriteString(escapeAttr(res.Catchup))
		b.WriteByte('"')
	}
	if res.CatchupSource != "" && !exportAttributeEmbedsCredentials(model.KeyCatchupSource, res.CatchupSource) {
		b.WriteString(` catchup-source="`)
		b.WriteString(escapeAttr(res.CatchupSource))
		b.WriteByte('"')
	}
	b.WriteByte('\n')

	writeEntry := func(ch model.Channel, isAltRoute bool) (written bool, hasSubChannels bool) {
		var (
			rawURL     string
			rawNameVal string
			attrVals   [24]string
			attrMask   uint32
		)
		for k, v := range ch {
			if v == "" {
				continue
			}
			switch k {
			case model.KeyURL:
				rawURL = v
			case model.KeyName:
				rawNameVal = v
			case model.KeySubChannels:
				hasSubChannels = true
			case model.KeyTvgID:
				attrVals[0], attrMask = v, attrMask|(1<<0)
			case model.KeyTvgName:
				attrVals[1], attrMask = v, attrMask|(1<<1)
			case model.KeyTvgLogo:
				attrVals[2], attrMask = v, attrMask|(1<<2)
			case model.KeyTvgCountry:
				attrVals[3], attrMask = v, attrMask|(1<<3)
			case model.KeyTvgLanguage:
				attrVals[4], attrMask = v, attrMask|(1<<4)
			case model.KeyTvgChno:
				attrVals[5], attrMask = v, attrMask|(1<<5)
			case model.KeyTvgShift:
				attrVals[6], attrMask = v, attrMask|(1<<6)
			case model.KeyGroupTitle:
				attrVals[7], attrMask = v, attrMask|(1<<7)
			case model.KeyCatchup:
				attrVals[8], attrMask = v, attrMask|(1<<8)
			case model.KeyCatchupSource:
				attrVals[9], attrMask = v, attrMask|(1<<9)
			case model.KeyHTTPUserAgent:
				attrVals[10], attrMask = v, attrMask|(1<<10)
			case model.KeyHTTPUserAgentLiteral:
				attrVals[11], attrMask = v, attrMask|(1<<11)
			case model.KeyHTTPReferrer:
				attrVals[12], attrMask = v, attrMask|(1<<12)
			case model.KeyHTTPHeader:
				attrVals[13], attrMask = v, attrMask|(1<<13)
			case model.KeyHTTPProxy:
				attrVals[14], attrMask = v, attrMask|(1<<14)
			case model.KeySOCKS5Proxy:
				attrVals[15], attrMask = v, attrMask|(1<<15)
			case model.KeyIsFusion:
				attrVals[16], attrMask = v, attrMask|(1<<16)
			case model.KeyFusionVideo:
				attrVals[17], attrMask = v, attrMask|(1<<17)
			case model.KeyFusionAudio:
				attrVals[18], attrMask = v, attrMask|(1<<18)
			case model.KeyVideoDelay:
				attrVals[19], attrMask = v, attrMask|(1<<19)
			case model.KeyAudioDelay:
				attrVals[20], attrMask = v, attrMask|(1<<20)
			case model.KeyMediaMode:
				attrVals[21], attrMask = v, attrMask|(1<<21)
			case model.KeyMediaDurationSec:
				attrVals[22], attrMask = v, attrMask|(1<<22)
			case model.KeyMediaID:
				attrVals[23], attrMask = v, attrMask|(1<<23)
			}
		}
		u := strings.TrimSpace(rawURL)
		splitFusion := u == ""
		if splitFusion && !hasHeaderInjection(attrVals[17]) {
			u = splitFusionExportURL(ch)
		}
		if u == "" || hasHeaderInjection(rawURL) {
			skipped++
			return false, hasSubChannels
		}
		exported++
		b.WriteString("#EXTINF:")
		if attrVals[21] == "vod" {
			if seconds, ok := positiveExtInfDuration(attrVals[22]); ok {
				b.WriteString(strconv.FormatFloat(seconds, 'f', -1, 64))
			} else {
				b.WriteString("-1")
			}
		} else {
			b.WriteString("-1")
		}
		if attrMask&(1<<11) != 0 && (attrVals[11] != "1" || strings.TrimSpace(attrVals[10]) == "") {
			attrMask &^= 1 << 11
		}
		for m := attrMask; m != 0; m &= m - 1 {
			i := bits.TrailingZeros32(m)
			val := attrVals[i]
			k := exportAttrOrder[i]
			if !exportAttributeEmbedsCredentials(k, val) {
				b.WriteString(exportAttrPrefixes[i])
				b.WriteString(escapeAttr(val))
				b.WriteByte('"')
			}
		}
		if isAltRoute {
			b.WriteString(` x-kankan-route="1"`)
		}
		if splitFusion {
			b.WriteString(` x-kankan-split-fusion="1"`)
		}
		rawName := strings.TrimSpace(rawNameVal)
		if rawName == "" {
			if tn := strings.TrimSpace(attrVals[1]); tn != "" {
				rawName = tn
			} else {
				rawName = model.DefaultUntitledChannel
			}
		}
		displayName := rawName
		if strings.ContainsAny(rawName, "\r\n") {
			b.WriteString(` x-kankan-name="`)
			b.WriteString(escapeAttr(rawName))
			b.WriteByte('"')
			displayName = singleLineTitleReplacer.Replace(rawName)
		}
		b.WriteByte(',')
		b.WriteString(displayName)
		b.WriteByte('\n')
		b.WriteString(u)
		b.WriteByte('\n')
		return true, hasSubChannels
	}

	for _, ch := range res.Channels {
		hasPrimary, hasSubs := writeEntry(ch, false)
		if !hasSubs {
			continue
		}
		for _, sub := range ch.SubChannels() {
			merged := sub.Clone()
			for _, inheritKey := range []string{model.KeyName, model.KeyGroupTitle, model.KeyTvgID, model.KeyTvgName, model.KeyTvgLogo} {
				if strings.TrimSpace(merged[inheritKey]) == "" && strings.TrimSpace(ch[inheritKey]) != "" {
					merged[inheritKey] = ch[inheritKey]
				}
			}
			written, _ := writeEntry(merged, hasPrimary)
			hasPrimary = hasPrimary || written
		}
	}
	return b.String(), exported, skipped
}

// exportAttributeEmbedsCredentials reports whether a playlist attribute value
// carries credentials that must not be written into a plain-text M3U export.
// Proxy URLs are dropped only when they embed userinfo, so unauthenticated
// proxies still round-trip; catch-up templates are dropped when they embed
// userinfo or an account-identifying query parameter (for example an Xtream
// timeshift.php URL with username/password).
func exportAttributeEmbedsCredentials(key, value string) bool {
	switch key {
	case model.KeyHTTPProxy, model.KeySOCKS5Proxy:
		return exportValueHasUserinfo(value)
	case model.KeyCatchupSource:
		return exportCatchupSourceEmbedsCredentials(value)
	case model.KeyHTTPReferrer, model.KeyTvgLogo:
		if exportSimpleURLHasNoSecrets(value) {
			return false
		}
		if _, err := url.Parse(strings.TrimSpace(value)); err != nil {
			return true
		}
		return model.ShareURLHasEmbeddedSecrets(value)
	default:
		return false
	}
}

// exportSimpleURLHasNoSecrets is a zero-allocation fast path proving that raw
// parses cleanly as a URL and contains no userinfo, query parameters, percent
// escapes, control bytes, or Xtream credential path segments. Any ambiguous or
// non-simple input returns false so the caller runs full url.Parse +
// model.ShareURLHasEmbeddedSecrets.
func exportSimpleURLHasNoSecrets(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	var pathPart string
	switch {
	case len(s) > 7 && hasASCIIPrefixFold(s, "http://"):
		rest := s[7:]
		auth := rest
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			auth = rest[:slash]
			pathPart = rest[slash:]
		}
		if !isSimpleURLAuthority(auth) {
			return false
		}
	case len(s) > 8 && hasASCIIPrefixFold(s, "https://"):
		rest := s[8:]
		auth := rest
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			auth = rest[:slash]
			pathPart = rest[slash:]
		}
		if !isSimpleURLAuthority(auth) {
			return false
		}
	default:
		// Scheme-less relative paths without ':' parse cleanly if free of
		// control bytes and special URL delimiters; anything with ':' or "//"
		// falls back to url.Parse.
		if strings.HasPrefix(s, "//") || strings.IndexByte(s, ':') >= 0 {
			return false
		}
		pathPart = s
	}
	for i := 0; i < len(pathPart); i++ {
		c := pathPart[i]
		if c < 0x20 || c == 0x7f || c == '@' || c == '?' || c == '#' || c == '%' {
			return false
		}
	}
	return pathHasNoXtreamCredentialMarker(pathPart)
}

func isSimpleURLAuthority(auth string) bool {
	if auth == "" {
		return false
	}
	colon := -1
	for i := 0; i < len(auth); i++ {
		c := auth[i]
		if c <= ' ' || c >= 0x7f || c == '@' || c == '?' || c == '#' || c == '%' || c == '[' || c == ']' || c == '\\' {
			return false
		}
		if c == ':' {
			if colon >= 0 {
				return false
			}
			colon = i
		}
	}
	if colon >= 0 {
		for i := colon + 1; i < len(auth); i++ {
			if auth[i] < '0' || auth[i] > '9' {
				return false
			}
		}
	}
	return true
}

// pathHasNoXtreamCredentialMarker checks without allocating whether pathPart
// contains any Xtream route marker ("live", "timeshift", "movie", "series")
// followed by at least two non-trailing-empty segments (the only case in which
// model.RedactXtreamStreamPath modifies a path).
func pathHasNoXtreamCredentialMarker(pathPart string) bool {
	p := strings.TrimRight(pathPart, "/")
	if len(p) == 0 {
		return true
	}
	// Segments at index >= 1 start after the first '/'.
	firstSlash := strings.IndexByte(p, '/')
	if firstSlash < 0 {
		return true
	}
	rest := p[firstSlash+1:]
	for len(rest) > 0 {
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return true
		}
		seg := rest[:slash]
		tail := rest[slash+1:]
		if (len(seg) == 4 && strings.EqualFold(seg, "live")) ||
			(len(seg) == 5 && strings.EqualFold(seg, "movie")) ||
			(len(seg) == 6 && strings.EqualFold(seg, "series")) ||
			(len(seg) == 9 && strings.EqualFold(seg, "timeshift")) {
			// Two segments follow seg iff tail contains another '/'.
			if strings.IndexByte(tail, '/') >= 0 {
				return false
			}
		}
		rest = tail
	}
	return true
}

// exportURLTvgEmbedsCredentials reports whether an EPG url-tvg entry carries
// credentials (authority userinfo, Xtream path credentials, or sensitive query
// params) while allowing benign '@' characters in the URL path, query, or
// fragment (e.g. "https://epg.example/guides/@regional.xml").
func exportURLTvgEmbedsCredentials(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if exportSimpleURLHasNoSecrets(s) {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return true
	}
	if u.User != nil {
		return true
	}
	// Guard scheme-less "user:pass@host/path" where url.Parse treats "user" as
	// scheme and "pass@host/path" as opaque.
	if u.Opaque != "" {
		auth := u.Opaque
		if i := strings.IndexAny(auth, "/?#"); i >= 0 {
			auth = auth[:i]
		}
		if strings.Contains(auth, "@") {
			return true
		}
	}
	return model.ShareURLHasEmbeddedSecrets(s)
}

// exportValueHasUserinfo reports whether a URL or bare host:port value embeds
// credentials in its authority. The check fails closed: an '@' anywhere in the
// value is treated as userinfo, and a value that claims a URL scheme but does
// not parse is dropped too, because its opaque authority may still hide a
// username and password (for example "socks5://user/child:pw@host" after an
// over-eager pipe-option decode).
func exportValueHasUserinfo(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if strings.Contains(s, "@") {
		return true
	}
	if i := strings.Index(s, "://"); i >= 0 {
		if _, err := url.Parse(s); err != nil {
			return true
		}
	} else if strings.HasPrefix(s, "//") {
		if _, err := url.Parse(s); err != nil {
			return true
		}
	}
	return false
}

// exportCatchupSourceEmbedsCredentials reports whether a catch-up template
// carries credentials that must not be written into a plain-text M3U export.
// It covers userinfo, Xtream-style /timeshift|live|movie|series/user/pass/
// path credentials, and credential-named query fields in both the "?first"
// and the append-form "&later" spellings. Query parameter names are
// percent-decoded before comparison, so "?%74oken=..." is still a token.
func exportCatchupSourceEmbedsCredentials(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	// Format strings can contain percent directives that are only valid after
	// expansion. Mask the recognized placeholders for the URL syntax check.
	if strings.Contains(s, "@") || exportValueHasUserinfo(reCatchupAnyPlaceholder.ReplaceAllString(s, "0")) {
		return true
	}
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	if exportPathEmbedsProviderCredentials(s) {
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '?' && s[i] != '&' && s[i] != ';' {
			continue
		}
		field := s[i+1:]
		if j := strings.IndexAny(field, "?&;#"); j >= 0 {
			field = field[:j]
		}
		name, _, _ := strings.Cut(field, "=")
		name = strings.TrimSpace(name)
		if decoded, err := url.QueryUnescape(name); err == nil {
			name = strings.TrimSpace(decoded)
		}
		if model.IsSensitiveURLQueryKey(name) {
			return true
		}
	}
	return false
}

// exportPathEmbedsProviderCredentials reports whether the URL path places an
// account username and password directly after an Xtream stream-kind segment
// (/timeshift/user/pass/..., /live/user/pass/..., /movie/..., /series/...).
func exportPathEmbedsProviderCredentials(raw string) bool {
	pathPart := raw
	if i := strings.Index(pathPart, "://"); i >= 0 {
		rest := pathPart[i+3:]
		if j := strings.IndexByte(rest, '/'); j < 0 {
			return false
		} else {
			pathPart = rest[j:]
		}
	} else if strings.HasPrefix(pathPart, "//") {
		rest := pathPart[2:]
		if j := strings.IndexByte(rest, '/'); j < 0 {
			return false
		} else {
			pathPart = rest[j:]
		}
	} else if i := strings.IndexAny(pathPart, "?#"); i >= 0 {
		pathPart = pathPart[:i]
	}
	segments := strings.Split(pathPart, "/")
	for i := 0; i+2 < len(segments); i++ {
		segment, _ := url.PathUnescape(segments[i])
		switch strings.ToLower(segment) {
		case "live", "timeshift", "movie", "series":
			return true
		}
	}
	return false
}

// A split Fusion entry uses its video as the standard M3U URL. The marker lets
// Kankan restore the original empty primary URL when re-importing the entry.
func splitFusionExportURL(ch model.Channel) string {
	video, audio := strings.TrimSpace(ch[model.KeyFusionVideo]), strings.TrimSpace(ch[model.KeyFusionAudio])
	if IsSupportedStreamURL(video) && IsSupportedStreamURL(audio) {
		return video
	}
	return ""
}

var supportedStreamSchemes = []string{
	"http://", "https://", "rtp://", "rtsp://", "rtsps://", "rtmp://", "rtmps://", "udp://", "mms://", "mmsh://", "mmst://", "srt://",
}

// maxSchemeProbeLen bounds how many leading bytes are inspected for a stream
// scheme. The longest supported prefix is 8 bytes ("https://", "rtmps://",
// "mmsh://" plus one); 16 leaves headroom while keeping each probe O(1) so
// lines full of '#' or ',' can never trigger quadratic case-folding.
const maxSchemeProbeLen = 16

// hasASCIIPrefixFold reports whether s begins with the lowercase ASCII prefix,
// comparing letters case-insensitively and without allocating.
func hasASCIIPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

// hasSupportedStreamSchemePrefix is the allocation-free core of the scheme
// checks. Only the first maxSchemeProbeLen bytes of s are inspected.
func hasSupportedStreamSchemePrefix(s string) bool {
	if len(s) > maxSchemeProbeLen {
		s = s[:maxSchemeProbeLen]
	}
	for _, prefix := range supportedStreamSchemes {
		if hasASCIIPrefixFold(s, prefix) {
			return true
		}
	}
	return false
}

func streamSchemePrefixLen(s string) int {
	probe := s
	if len(probe) > maxSchemeProbeLen {
		probe = probe[:maxSchemeProbeLen]
	}
	for _, prefix := range supportedStreamSchemes {
		// The length guard intentionally measures the full string, not the
		// capped probe, so scheme-only inputs such as "http://" keep returning
		// 0 exactly as before.
		if hasASCIIPrefixFold(probe, prefix) && len(s) > len(prefix) {
			return len(prefix)
		}
	}
	return 0
}

func hasStreamSchemePrefix(s string) bool {
	return streamSchemePrefixLen(s) > 0
}

// isSupportedStreamURLSlow preserves exact url.Parse validation for inputs
// containing IPv6 brackets, percent-escapes, userinfo, non-ASCII, or uncommon
// host punctuation.
func isSupportedStreamURLSlow(raw string) bool {
	if strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	// Reject explicitly empty ports such as "http://example.com:/live.ts" or "http://[::1]:/live.ts".
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	host := u.Hostname()
	if host == "" || strings.ContainsAny(host, " \t\r\n") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n <= 0 || n > 65535 {
			return false
		}
	}
	return true
}

// urlFastCharClass classifies bytes for the zero-alloc ASCII URL validator:
// 0 = control/whitespace (reject), 1 = valid host LDH/underscore, 2 = valid tail ASCII,
// 3 = '/', '?', '#', 4 = ':', 5 = slow fallback ('%', non-ASCII, brackets, '@', etc.).
var urlFastCharClass = func() [256]uint8 {
	var t [256]uint8
	for c := 0x21; c < 0x7f; c++ {
		t[c] = 2
	}
	for c := 'a'; c <= 'z'; c++ {
		t[c] = 1
	}
	for c := 'A'; c <= 'Z'; c++ {
		t[c] = 1
	}
	for c := '0'; c <= '9'; c++ {
		t[c] = 1
	}
	t['.'] = 1
	t['-'] = 1
	t['_'] = 1
	t['/'] = 3
	t['?'] = 3
	t['#'] = 3
	t[':'] = 4
	t['%'] = 5
	for c := 0x80; c < 256; c++ {
		t[c] = 5
	}
	return t
}()

func fastTrimURL(s string) string {
	n := len(s)
	if n > 0 && s[0] > ' ' && s[0] < 0x80 && s[n-1] > ' ' && s[n-1] < 0x80 {
		return s
	}
	return strings.TrimSpace(s)
}

// isValidStreamURLAfterScheme validates raw[schemeLen:] using a zero-alloc ASCII
// fast path for standard host[:port][path][?query][#frag] URLs, falling back to
// isSupportedStreamURLSlow whenever brackets, userinfo, percent escapes, non-ASCII,
// or uncommon host punctuation appear.
func isValidStreamURLAfterScheme(raw string, schemeLen int) bool {
	rest := raw[schemeLen:]
	n := len(rest)
	if n == 0 {
		return false
	}
	// Scan authority up to '/', '?', or '#'.
	authEnd := n
	colonIdx := -1
	for i := 0; i < n; i++ {
		cls := urlFastCharClass[rest[i]]
		if cls == 1 {
			continue
		}
		if cls == 3 {
			authEnd = i
			break
		}
		if cls == 0 {
			return false
		}
		if cls == 4 {
			if colonIdx >= 0 {
				return isSupportedStreamURLSlow(raw)
			}
			colonIdx = i
			continue
		}
		return isSupportedStreamURLSlow(raw)
	}
	if authEnd == 0 {
		return false
	}
	if colonIdx >= 0 {
		if colonIdx == 0 || colonIdx+1 == authEnd {
			return false
		}
		port := 0
		for i := colonIdx + 1; i < authEnd; i++ {
			c := rest[i]
			if c < '0' || c > '9' {
				return false
			}
			port = port*10 + int(c-'0')
			if port > 65535 {
				return false
			}
		}
		if port == 0 {
			return false
		}
	}
	// Validate tail (path, query, fragment) for ASCII whitespace/CTLs, percent escapes, or non-ASCII.
	for i := authEnd; i < n; i++ {
		cls := urlFastCharClass[rest[i]]
		if cls == 0 {
			return false
		}
		if cls == 5 {
			return isSupportedStreamURLSlow(raw)
		}
	}
	return true
}

// IsSupportedStreamURL validates that s is a well-formed live stream URL with a supported scheme and host.
func IsSupportedStreamURL(s string) bool {
	raw := fastTrimURL(s)
	schemeLen := streamSchemePrefixLen(raw)
	if schemeLen == 0 {
		return false
	}
	return isValidStreamURLAfterScheme(raw, schemeLen)
}

// IsValidHTTPURL validates that s is a well-formed http:// or https:// URL with a valid host.
func IsValidHTTPURL(s string) bool {
	raw := fastTrimURL(s)
	var schemeLen int
	switch {
	case len(raw) > 8 &&
		(raw[0]|0x20) == 'h' && (raw[1]|0x20) == 't' && (raw[2]|0x20) == 't' && (raw[3]|0x20) == 'p' && (raw[4]|0x20) == 's' &&
		raw[5] == ':' && raw[6] == '/' && raw[7] == '/':
		schemeLen = 8
	case len(raw) > 7 &&
		(raw[0]|0x20) == 'h' && (raw[1]|0x20) == 't' && (raw[2]|0x20) == 't' && (raw[3]|0x20) == 'p' &&
		raw[4] == ':' && raw[5] == '/' && raw[6] == '/':
		schemeLen = 7
	default:
		return false
	}
	return isValidStreamURLAfterScheme(raw, schemeLen)
}

var singleLineTitleReplacer = strings.NewReplacer(
	"\r\n", " ",
	"\r", " ",
	"\n", " ",
)

// escapeAttr keeps M3U attribute values line-safe and quote-safe. It is a
// single-pass equivalent of a strings.Replacer over the single-byte patterns
// &, ", CR and LF, but only allocates when something actually needs escaping.
func escapeAttr(s string) string {
	if !strings.ContainsAny(s, "&\"\r\n") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '&':
			b.WriteString("&amp;")
		case '"':
			b.WriteString("&quot;")
		case '\r':
			b.WriteString("&#13;")
		case '\n':
			b.WriteString("&#10;")
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// attrRefDigit decodes one digit of an XML character reference. Only digits
// valid for the reference's base are accepted.
func attrRefDigit(c byte, base uint32) (uint32, bool) {
	switch {
	case c >= '0' && c <= '9':
		return uint32(c - '0'), true
	case base == 16 && c >= 'a' && c <= 'f':
		return uint32(c-'a') + 10, true
	case base == 16 && c >= 'A' && c <= 'F':
		return uint32(c-'A') + 10, true
	}
	return 0, false
}

// decodeAttrCharRef decodes one XML numeric character reference at the start of
// s ("&#DDD;" decimal or "&#xHHH;" hexadecimal) and reports the decoded rune and
// consumed byte count. References to C0/C1 controls, DEL, and NUL decode like
// any other scalar value so the caller's control scrub can remove them; only
// syntactically invalid or out-of-range references stay literal text.
func decodeAttrCharRef(s string) (rune, int, bool) {
	if len(s) < 4 || s[0] != '&' || s[1] != '#' {
		return 0, 0, false
	}
	i, base := 2, uint32(10)
	if i < len(s) && (s[i] == 'x' || s[i] == 'X') {
		base = 16
		i++
	}
	start := i
	// XML 1.0 §4.1 allows any number of leading zeros in a character
	// reference. They add no value, so skip them before bounding the
	// significant digit run: "&#0000000000065;" is still "A".
	for i < len(s) && s[i] == '0' {
		i++
	}
	sigStart := i
	var v uint64
	for i < len(s) {
		d, ok := attrRefDigit(s[i], base)
		if !ok {
			break
		}
		// 12 significant digits fit comfortably in uint64.
		if i-sigStart >= 12 {
			return 0, 0, false
		}
		v = v*uint64(base) + uint64(d)
		if v > utf8.MaxRune {
			return 0, 0, false
		}
		i++
	}
	if i == start || i >= len(s) || s[i] != ';' {
		return 0, 0, false
	}
	if v >= 0xD800 && v <= 0xDFFF {
		return 0, 0, false
	}
	return rune(v), i + 1, true
}

// unescapeAttr reverses escapeAttr in a single left-to-right pass. At each '&'
// the four entities are tried in the same order the previous Replacer used, so
// encoded values (including doubly encoded ones such as "&amp;quot;") decode
// exactly as before. Numeric character references (decimal "&#0;" or hex
// "&#x0b;") are decoded too, so a control byte cannot hide behind an entity and
// survive the single-line scrub as literal text.
func unescapeAttr(s string) string {
	i := strings.IndexByte(s, '&')
	if i < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:i])
	for i < len(s) {
		if s[i] != '&' {
			b.WriteByte(s[i])
			i++
			continue
		}
		switch {
		case strings.HasPrefix(s[i:], "&quot;"):
			b.WriteByte('"')
			i += len("&quot;")
		case strings.HasPrefix(s[i:], "&#13;"):
			b.WriteByte('\r')
			i += len("&#13;")
		case strings.HasPrefix(s[i:], "&#10;"):
			b.WriteByte('\n')
			i += len("&#10;")
		case strings.HasPrefix(s[i:], "&amp;"):
			b.WriteByte('&')
			i += len("&amp;")
		default:
			if r, n, ok := decodeAttrCharRef(s[i:]); ok {
				b.WriteRune(r)
				i += n
				continue
			}
			b.WriteByte('&')
			i++
		}
	}
	return b.String()
}

// playlistLineReader reads physical playlist lines. LF, CRLF and a lone CR all
// terminate a line, and a CRLF pair split across two buffer fills still counts
// as one separator. Lines whose text plus terminator exceed
// maxPlaylistLineBytes are rejected with ErrLineTooLong: assembling an
// unbounded line would let a crafted playlist allocate arbitrarily large
// strings before parsing ever sees the content.
//
// The reader advances through a buffered fragment by index instead of copying
// the unread tail: a full 32 KiB fragment can hold hundreds of CR-only lines,
// and re-copying the remainder per line allocated quadratically in the body
// size. A line that spans fragments is still assembled in the builder.
type playlistLineReader struct {
	br *bufio.Reader
	// pending holds the unread bytes that followed a separator inside a
	// fragment already read from br. It may alias the br buffer, and it is
	// always copied into the returned line before br is read again.
	pending []byte
	// pendingErr is the read error that produced pending: io.EOF when pending
	// ends the input, bufio.ErrBufferFull when more data follows, or a
	// transport error.
	pendingErr error
	// deferredErr is a non-EOF read error that arrived together with the bytes
	// of a line already returned. The next readLine reports it, so a transport
	// failure is never replaced by a clean io.EOF.
	deferredErr error
}

func newPlaylistLineReader(r io.Reader) *playlistLineReader {
	return &playlistLineReader{br: bufio.NewReaderSize(r, 32*1024)}
}

func (lr *playlistLineReader) readLine() (string, error) {
	if lr.deferredErr != nil {
		err := lr.deferredErr
		lr.deferredErr = nil
		return "", err
	}
	var b strings.Builder
	for {
		var frag []byte
		var err error
		if len(lr.pending) > 0 {
			frag, lr.pending = lr.pending, nil
			err, lr.pendingErr = lr.pendingErr, nil
		} else {
			frag, err = lr.br.ReadSlice('\n')
		}
		if i := bytes.IndexAny(frag, "\r\n"); i >= 0 {
			if frag[i] == '\r' && i+1 == len(frag) && err == bufio.ErrBufferFull {
				// The CR was the last byte of a full buffer. frag aliases the bufio
				// read buffer, and the Peek below refills (and rewrites) it, so the
				// line must be copied into the builder first. A LF starting the next
				// fill completes the same CRLF separator.
				b.Write(frag[:i])
				sep := 1
				next, peekErr := lr.br.Peek(1)
				if peekErr == nil && next[0] == '\n' {
					_, _ = lr.br.Discard(1)
					sep = 2
				} else if peekErr != nil && !errors.Is(peekErr, io.EOF) && !errors.Is(peekErr, bufio.ErrBufferFull) {
					// Peek consumed the underlying error; keep it for the next call.
					lr.deferredErr = peekErr
				}
				if b.Len()+sep > maxPlaylistLineBytes {
					return "", ErrLineTooLong
				}
				return b.String(), nil
			}
			sep := 1
			if frag[i] == '\r' && i+1 < len(frag) && frag[i+1] == '\n' {
				sep = 2
			}
			rest := frag[i+sep:]
			if len(rest) > 0 {
				// Keep the remainder in place; the next call slices it without copying.
				lr.pending = rest
				lr.pendingErr = err
			} else if err != nil && err != bufio.ErrBufferFull && !errors.Is(err, io.EOF) {
				// The read error arrived with the final bytes of this line and
				// belongs to the next read call.
				lr.deferredErr = err
			}
			if b.Len()+i+sep > maxPlaylistLineBytes {
				return "", ErrLineTooLong
			}
			b.Write(frag[:i])
			return b.String(), nil
		}
		if b.Len()+len(frag) > maxPlaylistLineBytes {
			return "", ErrLineTooLong
		}
		b.Write(frag)
		if err == nil || err == bufio.ErrBufferFull {
			continue
		}
		return b.String(), err
	}
}
