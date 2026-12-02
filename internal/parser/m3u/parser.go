package m3u

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"math"
	"net/url"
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
	model.KeyTvgID:            {},
	model.KeyTvgName:          {},
	model.KeyTvgLogo:          {},
	model.KeyTvgCountry:       {},
	model.KeyTvgLanguage:      {},
	model.KeyTvgChno:          {},
	model.KeyTvgShift:         {},
	model.KeyGroupTitle:       {},
	model.KeyCatchup:          {},
	model.KeyCatchupSource:    {},
	model.KeyHTTPUserAgent:    {},
	model.KeyHTTPReferrer:     {},
	model.KeyHTTPHeader:       {},
	model.KeyHTTPProxy:        {},
	model.KeySOCKS5Proxy:      {},
	model.KeyIsFusion:         {},
	model.KeyFusionVideo:      {},
	model.KeyFusionAudio:      {},
	model.KeyVideoDelay:       {},
	model.KeyAudioDelay:       {},
	model.KeyMediaMode:        {},
	model.KeyMediaDurationSec: {},
	model.KeyMediaID:          {},
}

const (
	keyKankanRouteMarker = "x-kankan-route"
	keyKankanSplitFusion = "x-kankan-split-fusion"
	keyKankanNameMarker  = "x-kankan-name"
	keyHTTPRefererAlias  = "http-referer"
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
func checkChannelBudget(totalChannels, totalBytes *int, ch model.Channel, routes []streamRoute) error {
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
	var routeBytes int64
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
	"http-origin",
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
	case model.KeyHTTPUserAgent, model.KeyHTTPReferrer, keyHTTPRefererAlias, "http-origin":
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
			value := raw[valueStart:valueEnd]
			isProxy := isPlaylistProxyOption(key)
			if keep != nil && !isSingleLineHeaderAttr(key) && key != model.KeyHTTPHeader && !isProxy {
				value = strings.ReplaceAll(value, "\n", " ")
			}
			value = unescapeAttr(value)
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
	br := bufio.NewReaderSize(r, 32*1024)

	var firstNonEmpty string
	for {
		line, err := readLine(br)
		if err != nil && err != io.EOF {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: err}
		}
		trimmed := playlistLine(line)
		if trimmed != "" {
			firstNonEmpty = trimmed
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
		return parseM3U(firstNonEmpty, br, base)
	}
	return parseTXT(firstNonEmpty, br, base)
}

func parseM3U(headerLine string, br *bufio.Reader, base *url.URL) (*model.PlaylistResult, error) {
	res := &model.PlaylistResult{}

	// Parse #EXTM3U header global attributes using exact delimiter-bounded tokens.
	hdrAttrs := parseQuotedAttrs(headerLine)
	sanitizeSingleLineHeaderAttrs(hdrAttrs)
	applyPlaylistAttrAliases(hdrAttrs)
	urlTvgs := make([]string, 0, 2)
	seenTvg := make(map[string]struct{})
	addTvgs := func(raw string) {
		for part := range strings.SplitSeq(raw, ",") {
			if len(urlTvgs) == maxPlaylistEPGURLs {
				break
			}
			// Trim horizontal spaces/tabs around comma-separated URLs while preserving
			// literal CR/LF characters decoded from &#13;/&#10; entities.
			u := strings.Trim(part, " \t")
			if u == "" {
				continue
			}
			if _, ok := seenTvg[u]; ok {
				continue
			}
			seenTvg[u] = struct{}{}
			urlTvgs = append(urlTvgs, u)
		}
	}
	if v := hdrAttrs["url-tvg"]; v != "" {
		addTvgs(v)
	}
	if v := hdrAttrs["x-tvg-url"]; v != "" {
		addTvgs(v)
	}
	res.URLTvgs = urlTvgs

	res.Catchup = hdrAttrs[model.KeyCatchup]
	res.CatchupSource = hdrAttrs[model.KeyCatchupSource]
	globalUA := hdrAttrs[model.KeyHTTPUserAgent]
	globalRef := hdrAttrs[model.KeyHTTPReferrer]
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
		line, err := readLine(br)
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
				if routes := parseStreamRoutesInto(trimmed, base, routeScratch[:0]); len(routes) > 0 {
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
					if berr := checkChannelBudget(&totalChannels, &totalParsedBytes, ch, routes); berr != nil {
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
							altJSONBytes += baseAltBytes + route.materializedBytes()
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
							route.apply(alt)
							if splitFusion {
								delete(alt, model.KeyURL)
							}
							alt.EnsureKey()
							pendingSubs = append(pendingSubs, alt)
						}
					} else {
						applyStreamRoutes(ch, routes)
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
	if attrs[model.KeySOCKS5Proxy] == "" && globalSOCKS5 != "" {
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
	if ch[model.KeySOCKS5Proxy] == "" && globalSOCKS5 != "" {
		ch[model.KeySOCKS5Proxy] = globalSOCKS5
	}

	return ch
}

func finalizePlaylist(res *model.PlaylistResult) {
	res.Categories = model.ExtractCategories(res.Channels)
	model.AssignPlaylistEntryIDs(res.Channels)
}

func parseTXT(firstLine string, br *bufio.Reader, base *url.URL) (*model.PlaylistResult, error) {
	res := &model.PlaylistResult{}
	currentGroup := model.DefaultUncategorizedGroup

	// totalChannels and totalParsedBytes enforce channel, route, and byte
	// limits BEFORE cloning or JSON-marshaling multi-route entries.
	totalChannels := 0
	totalParsedBytes := 0
	var routeScratch [1]streamRoute

	processLine := func(line string) error {
		trimmed := playlistLine(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || (base == nil && strings.HasPrefix(trimmed, "//")) {
			return nil
		}
		addChannel := func(name string, routes []streamRoute) error {
			ch := model.Channel{model.KeyName: name, model.KeyGroupTitle: currentGroup}
			if err := checkChannelBudget(&totalChannels, &totalParsedBytes, ch, routes); err != nil {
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
		relativeSeparator := -1
		if base != nil {
			beforeOptions, _, _ := strings.Cut(trimmed, "|")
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
			if routes := parseStreamRoutesInto(trimmed, base, routeScratch[:0]); len(routes) > 0 {
				return addChannel(model.DefaultUntitledChannel, routes)
			}
		}

		// 2. Named TXT channel line: scan commas left-to-right for the first comma whose right-hand side
		// is a valid stream/multi-route URL. Handles commas in names ("CCTV-1,综合,http://..."),
		// commas in URLs ("News,http://host/live?a=1,2"), query URLs ("News,http://a?next=1,http://b"),
		// and named URLs ending in ",#genre#" ("News,http://a/live?x=1,#genre#").
		probes := 0
		for searchStart := 0; searchStart < len(trimmed); {
			rel := strings.IndexByte(trimmed[searchStart:], ',')
			if rel < 0 {
				break
			}
			idx := searchStart + rel
			searchStart = idx + 1
			// Only check relative URLs after the last comma before player options.
			// Earlier commas can still introduce absolute routes containing URL commas.
			right := trimLeadingSpace(trimmed[searchStart:])
			if !hasStreamSchemePrefix(right) && !(base != nil && base.Scheme == "file" && absoluteFilePrefix(right)) && (base == nil || idx != relativeSeparator || !looksLikePlaylistStream(right, base)) {
				continue
			}
			// Budget the full validations so a crafted line with thousands of
			// scheme-like comma positions cannot rescan the tail repeatedly.
			if probes >= maxNamedLineProbes {
				break
			}
			probes++
			if routes := parseStreamRoutesInto(right, base, routeScratch[:0]); len(routes) > 0 {
				name := strings.TrimSpace(trimmed[:idx])
				if name == "" {
					name = model.DefaultUntitledChannel
				}
				return addChannel(name, routes)
			}
		}

		// 3. Group declaration line: "央视,#genre#" (checked after valid stream URL lines).
		if idx := strings.LastIndex(trimmed, ","); idx >= 0 {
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
		line, err := readLine(br)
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

func absoluteFilePrefix(raw string) bool {
	return hasASCIIPrefixFold(raw, "file:") || strings.HasPrefix(raw, `\\`) ||
		strings.HasPrefix(raw, "/") || (len(raw) >= 3 && raw[1] == ':' && (raw[2] == '/' || raw[2] == '\\'))
}

// TXT has both bare paths and "name,path" records. An extension or path
// separator distinguishes a bare local file from a channel or genre label.
func looksLikeLocalPath(raw string) bool {
	return !strings.ContainsAny(raw, "\"\t\r\n") &&
		(strings.ContainsAny(raw, `/\`) || strings.LastIndexByte(raw, '.') >= 0)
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
	userAgent string
	referrer  string
	proxy     string
	headers   string
}

func (o *playlistRequestOptions) setOption(key, value string) {
	if isPlaylistProxyOption(key) && strings.ContainsFunc(value, isASCIIControl) {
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
	case "http-proxy":
		o.proxy = value
	}
}

func (o playlistRequestOptions) merge(dst *playlistRequestOptions) {
	if o.userAgent != "" {
		dst.userAgent = o.userAgent
	}
	if o.referrer != "" {
		dst.referrer = o.referrer
	}
	if o.proxy != "" {
		dst.proxy = o.proxy
	}
}

func unquotePlaylistOption(value string) string {
	v := strings.TrimLeft(strings.TrimRightFunc(value, unicode.IsSpace), " \t")
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[0] == v[len(v)-1] {
		return v[1 : len(v)-1]
	}
	return v
}

// splitHeaderKV splits a single header assignment at the earliest valid '=' or ':' delimiter.
// Returns key, value, delimiter ('=' or ':'), ok.
func splitHeaderKV(seg string) (string, string, byte, bool) {
	eqIdx := strings.IndexByte(seg, '=')
	colIdx := strings.IndexByte(seg, ':')
	var delim byte
	idx := -1
	switch {
	case eqIdx >= 0 && (colIdx < 0 || eqIdx < colIdx):
		idx = eqIdx
		delim = '='
	case colIdx >= 0:
		idx = colIdx
		delim = ':'
	default:
		return "", "", 0, false
	}
	k := strings.Trim(seg[:idx], " \t")
	v := strings.Trim(seg[idx+1:], " \t")
	if k == "" || strings.ContainsAny(k, " \t") {
		return "", "", 0, false
	}
	return k, v, delim, true
}

// semicolonValueHeaders are HTTP headers whose standard syntax natively uses ';' inside a single
// header value (cookie pairs, media-type parameters, link params, etc.).
var semicolonValueHeaders = map[string]struct{}{
	"cookie":                    {},
	"content-type":              {},
	"content-disposition":       {},
	"accept":                    {},
	"accept-language":           {},
	"accept-encoding":           {},
	"cache-control":             {},
	"link":                      {},
	"forwarded":                 {},
	"prefer":                    {},
	"strict-transport-security": {},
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

func visitCustomHeaderLine(line string, visit func(name, value string)) {
	line = strings.Trim(line, " \t")
	if line == "" {
		return
	}
	// A colon assignment treats the remainder of the line as its value.
	if name, value, delim, ok := splitHeaderKV(line); ok && delim == ':' {
		visit(name, value)
		return
	}
	var name, value string
	var continuation strings.Builder
	emit := func() {
		if continuation.Len() != 0 {
			value = continuation.String()
			continuation.Reset()
		}
		visit(name, value)
	}
	for line != "" {
		segment, rest, _ := strings.Cut(line, ";")
		line = strings.Trim(rest, " \t")
		segment = strings.Trim(segment, " \t")
		if segment == "" {
			continue
		}
		key, val, _, ok := splitHeaderKV(segment)
		if !ok && name != "" {
			if continuation.Len() == 0 {
				continuation.WriteString(value)
			}
			continuation.WriteString("; ")
			continuation.WriteString(segment)
			continue
		}
		if name != "" {
			emit()
		}
		if !ok {
			visit("", segment)
			continue
		}
		name, value = key, val
		if _, wholeLine := semicolonValueHeaders[strings.ToLower(key)]; wholeLine {
			if line != "" {
				if value != "" {
					value += "; "
				}
				value += line
			}
			break
		}
	}
	if name != "" {
		emit()
	}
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

func parsePlaylistHeaderOptions(raw string) (playlistRequestOptions, bool) {
	var options playlistRequestOptions
	var headers strings.Builder
	found := false
	for field := range strings.SplitSeq(raw, "&") {
		name, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		name = strings.Trim(unescapePlaylistHeaderOption(name), " \t")
		value = unescapePlaylistHeaderOption(value)
		if !httpguts.ValidHeaderFieldName(name) {
			continue
		}
		found = true
		if !validPlaylistHeader(name, value) {
			continue
		}
		lowered := strings.ToLower(name)
		if isPlaylistProxyOption(lowered) && strings.ContainsFunc(value, isASCIIControl) {
			continue
		}
		switch lowered {
		case "user-agent", "http-user-agent":
			options.userAgent = value
		case "referer", "referrer", "http-referer", "http-referrer":
			options.referrer = value
		case "http-proxy":
			options.proxy = value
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

type streamRoute struct {
	url     string
	options playlistRequestOptions
}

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
	if r.options.headers != "" {
		size += len(model.KeyHTTPHeader) + len(r.options.headers) + 1
	}
	return size
}

func (r streamRoute) apply(ch model.Channel) {
	ch[model.KeyURL] = r.url
	if r.options.userAgent != "" {
		ch[model.KeyHTTPUserAgent] = r.options.userAgent
	}
	if r.options.referrer != "" {
		ch[model.KeyHTTPReferrer] = r.options.referrer
	}
	if r.options.proxy != "" {
		ch[model.KeyHTTPProxy] = r.options.proxy
	}
	if r.options.headers != "" {
		ch[model.KeyHTTPHeader] = joinPlaylistHeaders(ch[model.KeyHTTPHeader], r.options.headers)
	}
}

func splitMultiRouteURLs(rawURL string) []string {
	routes := parseStreamRoutes(rawURL, nil)
	if len(routes) == 0 {
		return nil
	}
	urls := make([]string, 0, len(routes))
	for _, route := range routes {
		urls = append(urls, route.url)
	}
	return urls
}

// parseStreamRoutes splits multi-route syntax at '#' boundaries followed by
// a stream scheme or a network-path reference, preserving ordinary URL fragments.
// The primary route must be valid. Malformed alternates are skipped.
func parseStreamRoutes(rawURL string, base *url.URL) []streamRoute {
	return parseStreamRoutesInto(rawURL, base, nil)
}

func parseStreamRoutesInto(rawURL string, base *url.URL, out []streamRoute) []streamRoute {
	s := strings.TrimSpace(rawURL)
	if s == "" || (base == nil && !hasStreamSchemePrefix(s)) {
		return nil
	}
	start := 0
	for i := 0; i <= len(s); {
		end := len(s)
		if rel := strings.IndexByte(s[i:], '#'); rel >= 0 {
			end = i + rel
			next := trimLeadingSpace(s[end+1:])
			if !hasSupportedStreamSchemePrefix(next) && !(base != nil && (strings.HasPrefix(next, "//") || base.Scheme == "file" && absoluteFilePrefix(next))) {
				i = end + 1
				continue
			}
		}
		part := strings.TrimSpace(s[start:end])
		route := streamRoute{}
		if stream, suffix, ok := strings.Cut(part, "|"); ok {
			if options, found := parsePlaylistHeaderOptions(suffix); found {
				part = strings.TrimSpace(stream)
				route.options = options
			}
		}
		route.url = part
		if base != nil && (base.Scheme == "file" || !strings.ContainsAny(part, " \t\r\n")) {
			route.url = resolvePlaylistReference(part, base)
		}
		if IsSupportedStreamURL(route.url) || (base != nil && base.Scheme == "file" && strings.HasPrefix(route.url, "file://")) {
			out = append(out, route)
		} else if start == 0 {
			return nil
		}
		start, i = end+1, end+1
	}
	return out
}

func isSupportedStreamOrMultiRoute(rawURL string) bool {
	return len(parseStreamRoutes(rawURL, nil)) > 0
}

// applyStreamRoutes attaches the primary and alternate URLs with their own headers.
func applyStreamRoutes(ch model.Channel, routes []streamRoute) {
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
			route.apply(sub)
			sub.EnsureKey()
			subs = append(subs, sub)
		}
		ch.SetSubChannels(subs)
	}
	routes[0].apply(ch)
}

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
		b.WriteString(` url-tvg="`)
		b.WriteString(escapeAttr(strings.Join(res.URLTvgs, ",")))
		b.WriteByte('"')
	}
	if res.Catchup != "" {
		b.WriteString(` catchup="`)
		b.WriteString(escapeAttr(res.Catchup))
		b.WriteByte('"')
	}
	if res.CatchupSource != "" {
		b.WriteString(` catchup-source="`)
		b.WriteString(escapeAttr(res.CatchupSource))
		b.WriteByte('"')
	}
	b.WriteByte('\n')

	writeEntry := func(ch model.Channel, isAltRoute bool) bool {
		u := ch.URL()
		splitFusion := u == ""
		if splitFusion && !hasHeaderInjection(ch[model.KeyFusionVideo]) {
			u = splitFusionExportURL(ch)
		}
		if u == "" || hasHeaderInjection(ch[model.KeyURL]) {
			skipped++
			return false
		}
		exported++
		b.WriteString("#EXTINF:")
		if seconds, ok := positiveExtInfDuration(ch[model.KeyMediaDurationSec]); ch.IsMediaVOD() && ok {
			b.WriteString(strconv.FormatFloat(seconds, 'f', -1, 64))
		} else {
			b.WriteString("-1")
		}
		for _, k := range exportAttrOrder {
			if val := ch[k]; val != "" {
				b.WriteByte(' ')
				b.WriteString(k)
				b.WriteString(`="`)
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
		rawName := ch.Name()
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
		return true
	}

	for _, ch := range res.Channels {
		hasPrimary := writeEntry(ch, false)
		for _, sub := range ch.SubChannels() {
			merged := sub.Clone()
			for _, inheritKey := range []string{model.KeyName, model.KeyGroupTitle, model.KeyTvgID, model.KeyTvgName, model.KeyTvgLogo} {
				if strings.TrimSpace(merged[inheritKey]) == "" && strings.TrimSpace(ch[inheritKey]) != "" {
					merged[inheritKey] = ch[inheritKey]
				}
			}
			written := writeEntry(merged, hasPrimary)
			hasPrimary = hasPrimary || written
		}
	}
	return b.String(), exported, skipped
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

func startsWithSupportedStreamScheme(s string) bool {
	return hasSupportedStreamSchemePrefix(s)
}

func hasStreamSchemePrefix(s string) bool {
	probe := s
	if len(probe) > maxSchemeProbeLen {
		probe = probe[:maxSchemeProbeLen]
	}
	for _, prefix := range supportedStreamSchemes {
		// The length guard intentionally measures the full string, not the
		// capped probe, so scheme-only inputs such as "http://" keep returning
		// false exactly as before.
		if hasASCIIPrefixFold(probe, prefix) && len(s) > len(prefix) {
			return true
		}
	}
	return false
}

// IsSupportedStreamURL validates that s is a well-formed live stream URL with a supported scheme and host.
func IsSupportedStreamURL(s string) bool {
	raw := strings.TrimSpace(s)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") || !hasStreamSchemePrefix(raw) {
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

// IsValidHTTPURL validates that s is a well-formed http:// or https:// URL with a valid host.
func IsValidHTTPURL(s string) bool {
	raw := strings.TrimSpace(s)
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return false
	}
	return IsSupportedStreamURL(raw)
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

// unescapeAttr reverses escapeAttr in a single left-to-right pass. At each '&'
// the four entities are tried in the same order the previous Replacer used, so
// encoded values (including doubly encoded ones such as "&amp;quot;") decode
// exactly as before.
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
			b.WriteByte('&')
			i++
		}
	}
	return b.String()
}

// readLine reads one physical line, stripping trailing CR/LF. Lines longer
// than maxPlaylistLineBytes are rejected with ErrLineTooLong: assembling an
// unbounded line would let a crafted playlist allocate arbitrarily large
// strings before parsing ever sees the content.
func readLine(br *bufio.Reader) (string, error) {
	frag, err := br.ReadSlice('\n')
	if err == nil {
		return strings.TrimRight(string(frag), "\r\n"), nil
	}
	if err != bufio.ErrBufferFull {
		return strings.TrimRight(string(frag), "\r\n"), err
	}
	// The line spans more than one buffer fill; reassemble it in bounded memory.
	var b strings.Builder
	for {
		b.Write(frag)
		if b.Len() > maxPlaylistLineBytes {
			return "", ErrLineTooLong
		}
		frag, err = br.ReadSlice('\n')
		if err != bufio.ErrBufferFull {
			break
		}
	}
	b.Write(frag)
	if b.Len() > maxPlaylistLineBytes {
		return "", ErrLineTooLong
	}
	return strings.TrimRight(b.String(), "\r\n"), err
}
