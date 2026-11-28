package m3u

import (
	"bufio"
	"errors"
	"io"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/regexp"

	"kankan/internal/model"
)

// Compiled attribute token regex matching exact delimiter-bounded attribute names, powered by moego/regexp.
var (
	reAttrToken = regexp.MustCompile(`(?:^|\s)([A-Za-z0-9_-]+)="([^"]*)"`)

	knownChannelAttrKeys = map[string]struct{}{
		model.KeyTvgID:         {},
		model.KeyTvgName:       {},
		model.KeyTvgLogo:       {},
		model.KeyTvgCountry:    {},
		model.KeyTvgLanguage:   {},
		model.KeyTvgChno:       {},
		model.KeyTvgShift:      {},
		model.KeyGroupTitle:    {},
		model.KeyCatchup:       {},
		model.KeyCatchupSource: {},
		model.KeyHTTPUserAgent: {},
		model.KeyHTTPReferrer:  {},
		model.KeyHTTPHeader:    {},
		model.KeyHTTPProxy:     {},
		model.KeySOCKS5Proxy:   {},
		model.KeyIsFusion:      {},
		model.KeyFusionVideo:   {},
		model.KeyFusionAudio:   {},
		model.KeyVideoDelay:    {},
		model.KeyAudioDelay:    {},
	}
)

const (
	keyKankanRouteMarker = "x-kankan-route"
	keyKankanNameMarker  = "x-kankan-name"
)

// Parsing resource limits. They keep hostile or corrupted playlists from
// consuming unbounded CPU or memory while leaving generous headroom for real
// IPTV sources (even the largest public playlists stay well under these caps).
const (
	// maxPlaylistLineBytes caps a single physical playlist line (including its
	// terminator). Longer lines are rejected instead of being assembled in
	// unbounded memory.
	maxPlaylistLineBytes = 1 << 20 // 1 MiB

	// maxParsedChannels caps primary channels plus alternate routes across the
	// whole playlist, bounding peak heap for playlists made of millions of
	// tiny entries.
	maxParsedChannels = 250_000

	// maxSubChannelsPerChannel caps alternate routes attached to any single
	// channel (via '#' multi-route lines or x-kankan-route="1" entries),
	// preventing single-channel quadratic cloning and JSON blowup while
	// preserving large merged channels (e.g. 4,000-route round6 regression).
	maxSubChannelsPerChannel = 8_192

	// maxTotalParsedBytes caps cumulative materialized channel + sub-channel
	// string bytes across a playlist so large inherited metadata (e.g. a 500 KB
	// name or group-title duplicated across many routes) cannot amplify into
	// gigabytes of heap before rejection.
	maxTotalParsedBytes = 64 << 20 // 64 MiB

	// maxNamedLineProbes caps how many full URL validations one TXT channel
	// line may spend, so crafted lines full of scheme-like comma positions
	// cannot rescan the line tail quadratically.
	maxNamedLineProbes = 64
)

// Sentinel causes wrapped in model.SourceError (errors.Is reaches them).
var (
	// ErrLineTooLong reports a single playlist line above maxPlaylistLineBytes.
	ErrLineTooLong = errors.New("m3u: playlist line exceeds 1 MiB")
	// ErrTooManyChannels reports a playlist above maxParsedChannels entries or
	// a single channel above maxSubChannelsPerChannel alternate routes.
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
func checkChannelBudget(totalChannels, totalBytes *int, ch model.Channel, urls []string) error {
	if len(urls) == 0 {
		return nil
	}
	subCount := len(urls) - 1
	if subCount > maxSubChannelsPerChannel {
		return ErrTooManyChannels
	}
	if *totalChannels+len(urls) > maxParsedChannels {
		return ErrTooManyChannels
	}
	baseBytes := int64(channelMaterializedBytes(ch))
	var urlBytes int64
	for _, u := range urls {
		urlBytes += int64(len(u))
	}
	// Account for both the in-memory channel/sub-channel maps and the JSON
	// copy stored inside KeySubChannels when subCount > 0.
	est := baseBytes*int64(len(urls)) + urlBytes
	if subCount > 0 {
		est += baseBytes*int64(subCount) + urlBytes
	}
	if int64(*totalBytes)+est > maxTotalParsedBytes {
		return ErrPlaylistTooLarge
	}
	*totalChannels += len(urls)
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

func parseQuotedAttrs(raw string) map[string]string {
	matches := reAttrToken.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make(map[string]string, len(matches))
	for _, m := range matches {
		if len(m) < 3 {
			continue
		}
		k := strings.ToLower(m[1])
		if _, exists := out[k]; !exists {
			out[k] = unescapeAttr(m[2])
		}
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
}

// ParseBytes decodes arbitrary charset bytes and parses either M3U or TXT playlists.
func ParseBytes(raw []byte) (*model.PlaylistResult, error) {
	return ParseString(DecodeToUTF8(raw))
}

// ParseString parses UTF-8 M3U or TXT playlist text into a unified PlaylistResult.
func ParseString(content string) (*model.PlaylistResult, error) {
	return ParseReader(strings.NewReader(content))
}

// ParseReader streams a playlist line-by-line using bufio.Reader (no 64KB line limit).
func ParseReader(r io.Reader) (*model.PlaylistResult, error) {
	br := bufio.NewReaderSize(r, 32*1024)

	var firstNonEmpty string
	for {
		line, err := readLine(br)
		if err != nil && err != io.EOF {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: err}
		}
		trimmed := strings.TrimSpace(strings.TrimPrefix(line, "\uFEFF"))
		if trimmed != "" {
			firstNonEmpty = trimmed
			if err == io.EOF {
				return parseSingleLine(firstNonEmpty)
			}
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
		return parseM3U(firstNonEmpty, br)
	}
	return parseTXT(firstNonEmpty, br)
}

func parseSingleLine(line string) (*model.PlaylistResult, error) {
	if strings.HasPrefix(strings.ToUpper(line), "#EXTM3U") {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels}
	}
	return parseTXT(line, bufio.NewReader(strings.NewReader("")))
}

func parseM3U(headerLine string, br *bufio.Reader) (*model.PlaylistResult, error) {
	res := &model.PlaylistResult{}

	// Parse #EXTM3U header global attributes using exact delimiter-bounded tokens.
	hdrAttrs := parseQuotedAttrs(headerLine)
	urlTvgs := make([]string, 0, 2)
	seenTvg := make(map[string]struct{})
	addTvgs := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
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

	var (
		hasInfo           bool
		currentInfo       string
		currentExtGrp     string
		pendingVLCUA      string
		pendingVLCRef     string
		pendingExtGrp     string
		pendingSubs       []model.Channel
		canAttachAltRoute bool
	)

	resetPendingEntry := func() {
		hasInfo = false
		currentInfo = ""
		pendingVLCUA = ""
		pendingVLCRef = ""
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
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "#EXTINF"):
				// If a previous #EXTINF had no source URL, discard it cleanly and sever
				// alternate-route attachment to any earlier primary channel.
				if hasInfo {
					flushPendingSubs()
					canAttachAltRoute = false
				}
				currentInfo = trimmed
				hasInfo = true
				pendingVLCUA = ""
				pendingVLCRef = ""
				pendingExtGrp = ""
			case strings.HasPrefix(upper, "#EXTGRP:"):
				grp := strings.TrimSpace(trimmed[len("#EXTGRP:"):])
				if hasInfo {
					pendingExtGrp = grp
				} else {
					currentExtGrp = grp
				}
			case strings.HasPrefix(upper, "#EXTVLCOPT:"):
				opt := strings.TrimSpace(trimmed[len("#EXTVLCOPT:"):])
				if k, v, ok := strings.Cut(opt, "="); ok {
					switch strings.ToLower(strings.TrimSpace(k)) {
					case "http-user-agent":
						pendingVLCUA = strings.TrimSpace(v)
					case "http-referrer", "http-referer":
						pendingVLCRef = strings.TrimSpace(v)
					}
				}
			case strings.HasPrefix(trimmed, "#"):
				// Ignore other comment / metadata lines (#EXT-X-..., #EXTXAptv, etc.).
			default:
				if urls := splitMultiRouteURLs(trimmed); len(urls) > 0 {
					attrPart, titlePart := splitExtInfLine(currentInfo)
					var attrs map[string]string
					if hasInfo {
						attrs = parseQuotedAttrs(attrPart)
					}
					ch := buildM3UChannelMeta(attrs, titlePart, hasInfo, pendingExtGrp, currentExtGrp,
						pendingVLCUA, pendingVLCRef, globalUA, globalRef, globalProxy, globalSOCKS5)
					if berr := checkChannelBudget(&totalChannels, &totalParsedBytes, ch, urls); berr != nil {
						return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: berr}
					}
					isAltRoute := hasInfo && attrs[keyKankanRouteMarker] == "1"
					if isAltRoute && canAttachAltRoute && len(res.Channels) > 0 {
						if pendingSubs == nil {
							pendingSubs = res.Channels[len(res.Channels)-1].SubChannels()
						}
						if len(pendingSubs)+1 > maxSubChannelsPerChannel {
							return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: ErrTooManyChannels}
						}
						// Account for the JSON serialization copy produced by flushPendingSubs.
						altJSONBytes := channelMaterializedBytes(ch) + len(urls[0])
						if int64(totalParsedBytes)+int64(altJSONBytes) > maxTotalParsedBytes {
							return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: ErrPlaylistTooLarge}
						}
						totalParsedBytes += altJSONBytes
						ch[model.KeyURL] = urls[0]
						ch.EnsureKey()
						pendingSubs = append(pendingSubs, ch)
					} else {
						applyURLWithMultiRoutesSlice(ch, urls)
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
		if err != nil {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: err}
		}
	}
	flushPendingSubs()

	if len(res.Channels) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels}
	}
	res.Categories = model.ExtractCategories(res.Channels)
	return res, nil
}

func buildM3UChannelMeta(
	attrs map[string]string,
	titlePart string,
	hasInfo bool,
	entryExtGrp, batchExtGrp string,
	vlcUA, vlcRef string,
	globalUA, globalRef, globalProxy, globalSOCKS5 string,
) model.Channel {
	ch := model.Channel{}
	if hasInfo {
		for k, val := range attrs {
			if _, ok := knownChannelAttrKeys[k]; ok && val != "" {
				ch[k] = val
			}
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

	// Apply #EXTVLCOPT and header-level fallbacks without overriding explicit per-channel attributes.
	if ch[model.KeyHTTPUserAgent] == "" {
		if vlcUA != "" {
			ch[model.KeyHTTPUserAgent] = vlcUA
		} else if globalUA != "" {
			ch[model.KeyHTTPUserAgent] = globalUA
		}
	}
	if ch[model.KeyHTTPReferrer] == "" {
		if vlcRef != "" {
			ch[model.KeyHTTPReferrer] = vlcRef
		} else if globalRef != "" {
			ch[model.KeyHTTPReferrer] = globalRef
		}
	}
	if ch[model.KeyHTTPProxy] == "" && globalProxy != "" {
		ch[model.KeyHTTPProxy] = globalProxy
	}
	if ch[model.KeySOCKS5Proxy] == "" && globalSOCKS5 != "" {
		ch[model.KeySOCKS5Proxy] = globalSOCKS5
	}

	return ch
}

func parseTXT(firstLine string, br *bufio.Reader) (*model.PlaylistResult, error) {
	res := &model.PlaylistResult{}
	currentGroup := model.DefaultUncategorizedGroup

	// totalChannels and totalParsedBytes enforce channel, route, and byte
	// limits BEFORE cloning or JSON-marshaling multi-route entries.
	totalChannels := 0
	totalParsedBytes := 0

	processLine := func(line string) error {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			return nil
		}

		// 1. Bare single stream or multi-route URL line (checked BEFORE comma/group splitting so
		// bare URLs with commas in query strings like "http://a?next=1,http://b" or trailing
		// ",#genre#" fragments are never split or discarded).
		if urls := splitMultiRouteURLs(trimmed); len(urls) > 0 {
			ch := model.Channel{
				model.KeyName:       model.DefaultUntitledChannel,
				model.KeyGroupTitle: currentGroup,
			}
			if berr := checkChannelBudget(&totalChannels, &totalParsedBytes, ch, urls); berr != nil {
				return berr
			}
			applyURLWithMultiRoutesSlice(ch, urls)
			ch.EnsureKey()
			res.Channels = append(res.Channels, ch)
			return nil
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
			// Cheap O(1) gate: splitMultiRouteURLs rejects anything whose
			// right-hand side does not start with a supported scheme after
			// leading whitespace, so the O(remainder) validation below can
			// only succeed when this holds. Without it a line full of commas
			// would rescan its tail once per comma (quadratic).
			if !hasStreamSchemePrefix(trimLeadingSpace(trimmed[searchStart:])) {
				continue
			}
			// Budget the full validations so a crafted line with thousands of
			// scheme-like comma positions cannot rescan the tail repeatedly.
			if probes >= maxNamedLineProbes {
				break
			}
			probes++
			right := strings.TrimSpace(trimmed[searchStart:])
			if urls := splitMultiRouteURLs(right); len(urls) > 0 {
				name := strings.TrimSpace(trimmed[:idx])
				if name == "" {
					name = model.DefaultUntitledChannel
				}
				ch := model.Channel{
					model.KeyName:       name,
					model.KeyGroupTitle: currentGroup,
				}
				if berr := checkChannelBudget(&totalChannels, &totalParsedBytes, ch, urls); berr != nil {
					return berr
				}
				applyURLWithMultiRoutesSlice(ch, urls)
				ch.EnsureKey()
				res.Channels = append(res.Channels, ch)
				return nil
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
	res.Categories = model.ExtractCategories(res.Channels)
	return res, nil
}

// splitMultiRouteURLs splits Chinese TXT multi-route syntax ("http://a#http://b")
// ONLY at '#' boundaries followed by a supported stream scheme, preserving URL fragments (#token=...).
// The leading (primary) segment must be a valid stream URL; if it is invalid, returns nil.
// Malformed subsequent alternate segments are skipped instead of discarding the entire channel.
func splitMultiRouteURLs(rawURL string) []string {
	s := strings.TrimSpace(rawURL)
	if s == "" || !hasStreamSchemePrefix(s) {
		return nil
	}
	var out []string
	start := 0
	segIdx := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && hasSupportedStreamSchemePrefix(trimLeadingSpace(s[i+1:])) {
			part := strings.TrimSpace(s[start:i])
			if IsSupportedStreamURL(part) {
				out = append(out, part)
			} else if segIdx == 0 {
				return nil
			}
			segIdx++
			start = i + 1
		}
	}
	last := strings.TrimSpace(s[start:])
	if IsSupportedStreamURL(last) {
		out = append(out, last)
	} else if segIdx == 0 {
		return nil
	}
	return out
}

func isSupportedStreamOrMultiRoute(rawURL string) bool {
	return len(splitMultiRouteURLs(rawURL)) > 0
}

// applyURLWithMultiRoutesSlice attaches pre-split multi-route URLs to ch.
func applyURLWithMultiRoutesSlice(ch model.Channel, urls []string) {
	if len(urls) == 0 {
		return
	}
	ch[model.KeyURL] = urls[0]
	if len(urls) > 1 {
		subs := make([]model.Channel, 0, len(urls)-1)
		for _, u := range urls[1:] {
			sub := ch.Clone()
			delete(sub, model.KeySubChannels)
			delete(sub, model.KeySubChannelsCount)
			delete(sub, model.KeyChannelKey)
			sub[model.KeyURL] = u
			sub.EnsureKey()
			subs = append(subs, sub)
		}
		ch.SetSubChannels(subs)
	}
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

	writeEntry := func(ch model.Channel, isAltRoute bool) {
		u := ch.URL()
		if u == "" {
			skipped++
			return
		}
		exported++
		b.WriteString("#EXTINF:-1")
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
	}

	for _, ch := range res.Channels {
		writeEntry(ch, false)
		hasPrimary := ch.URL() != ""
		for _, sub := range ch.SubChannels() {
			merged := sub.Clone()
			for _, inheritKey := range []string{model.KeyName, model.KeyGroupTitle, model.KeyTvgID, model.KeyTvgName, model.KeyTvgLogo} {
				if strings.TrimSpace(merged[inheritKey]) == "" && strings.TrimSpace(ch[inheritKey]) != "" {
					merged[inheritKey] = ch[inheritKey]
				}
			}
			writeEntry(merged, hasPrimary)
			hasPrimary = hasPrimary || merged.URL() != ""
		}
	}
	return b.String(), exported, skipped
}

var supportedStreamSchemes = []string{
	"http://", "https://", "rtp://", "rtsp://", "rtsps://", "rtmp://", "rtmps://", "udp://", "mms://", "mmsh://",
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

// splitExtInfLine splits an #EXTINF line at the first unquoted comma into (attrPart, titlePart).
func splitExtInfLine(line string) (attrPart, titlePart string) {
	inQuotes := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			inQuotes = !inQuotes
		case ',':
			if !inQuotes {
				return line[:i], strings.TrimSpace(line[i+1:])
			}
		}
	}
	return line, ""
}

var singleLineTitleReplacer = strings.NewReplacer(
	"\r\n", " ",
	"\r", " ",
	"\n", " ",
)

var attrEscaper = strings.NewReplacer(
	"&", "&amp;",
	`"`, "&quot;",
	"\r", "&#13;",
	"\n", "&#10;",
)

var attrUnescaper = strings.NewReplacer(
	"&quot;", `"`,
	"&#13;", "\r",
	"&#10;", "\n",
	"&amp;", "&",
)

func escapeAttr(s string) string {
	return attrEscaper.Replace(s)
}

func unescapeAttr(s string) string {
	if !strings.ContainsRune(s, '&') {
		return s
	}
	return attrUnescaper.Replace(s)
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
