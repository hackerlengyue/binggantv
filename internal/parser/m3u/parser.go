package m3u

import (
	"bufio"
	"io"
	"strings"

	"github.com/MoeForge/moego/regexp"

	"kankan/internal/model"
)

// Compiled attribute regexes matching APTV chapter 5 specification, powered by moego/regexp.
var (
	attrPatterns = []struct {
		key string
		re  *regexp.Regexp
	}{
		{model.KeyTvgID, regexp.MustCompile(`tvg-id="(.?|.+?)"`)},
		{model.KeyTvgName, regexp.MustCompile(`tvg-name="(.?|.+?)"`)},
		{model.KeyTvgLogo, regexp.MustCompile(`tvg-logo="(.?|.+?)"`)},
		{model.KeyTvgCountry, regexp.MustCompile(`tvg-country="(.?|.+?)"`)},
		{model.KeyTvgLanguage, regexp.MustCompile(`tvg-language="(.?|.+?)"`)},
		{model.KeyTvgChno, regexp.MustCompile(`tvg-chno="(.?|.+?)"`)},
		{model.KeyTvgShift, regexp.MustCompile(`tvg-shift="(.?|.+?)"`)},
		{model.KeyGroupTitle, regexp.MustCompile(`group-title="(.?|.+?)"`)},
		{model.KeyCatchup, regexp.MustCompile(`catchup="(.?|.+?)"`)},
		{model.KeyCatchupSource, regexp.MustCompile(`catchup-source="(.?|.+?)"`)},
		{model.KeyHTTPUserAgent, regexp.MustCompile(`http-user-agent="(.?|.+?)"`)},
		{model.KeyHTTPReferrer, regexp.MustCompile(`http-referrer="(.?|.+?)"`)},
		{model.KeyHTTPHeader, regexp.MustCompile(`http-header="(.?|.+?)"`)},
		{model.KeyHTTPProxy, regexp.MustCompile(`http-proxy="(.?|.+?)"`)},
		{model.KeySOCKS5Proxy, regexp.MustCompile(`socks5-proxy="(.?|.+?)"`)},
	}

	reURLTvg        = regexp.MustCompile(`url-tvg="(.?|.+?)"`)
	reXTvgURL       = regexp.MustCompile(`x-tvg-url="(.?|.+?)"`)
	reCatchup       = regexp.MustCompile(`catchup="(.?|.+?)"`)
	reCatchupSource = regexp.MustCompile(`catchup-source="(.?|.+?)"`)
	reGlobalUA      = regexp.MustCompile(`http-user-agent="(.?|.+?)"`)
	reGlobalRef     = regexp.MustCompile(`http-referrer="(.?|.+?)"`)
	reGlobalProxy   = regexp.MustCompile(`http-proxy="(.?|.+?)"`)
	reGlobalSOCKS5  = regexp.MustCompile(`socks5-proxy="(.?|.+?)"`)
)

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

	// Parse #EXTM3U header global attributes.
	urlTvgs := make([]string, 0, 2)
	seenTvg := make(map[string]struct{})
	addTvgs := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			u := strings.TrimSpace(part)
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
	if v, ok := firstSubmatch(reURLTvg, headerLine); ok {
		addTvgs(v)
	}
	if v, ok := firstSubmatch(reXTvgURL, headerLine); ok {
		addTvgs(v)
	}
	res.URLTvgs = urlTvgs

	if v, ok := firstSubmatch(reCatchup, headerLine); ok {
		res.Catchup = v
	}
	if v, ok := firstSubmatch(reCatchupSource, headerLine); ok {
		res.CatchupSource = v
	}
	globalUA, _ := firstSubmatch(reGlobalUA, headerLine)
	globalRef, _ := firstSubmatch(reGlobalRef, headerLine)
	globalProxy, _ := firstSubmatch(reGlobalProxy, headerLine)
	globalSOCKS5, _ := firstSubmatch(reGlobalSOCKS5, headerLine)

	var (
		hasInfo        bool
		currentInfo    string
		currentExtGrp  string
		pendingVLCUA   string
		pendingVLCRef  string
		pendingExtGrp  string
	)

	resetPendingEntry := func() {
		hasInfo = false
		currentInfo = ""
		pendingVLCUA = ""
		pendingVLCRef = ""
		pendingExtGrp = ""
	}

	for {
		line, err := readLine(br)
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "#EXTINF"):
				// If a previous #EXTINF had no source URL, discard it cleanly.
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
				if IsSupportedStreamURL(trimmed) {
					ch := buildM3UChannel(currentInfo, trimmed, hasInfo, pendingExtGrp, currentExtGrp,
						pendingVLCUA, pendingVLCRef, globalUA, globalRef, globalProxy, globalSOCKS5)
					res.Channels = append(res.Channels, ch)
					resetPendingEntry()
				}
			}
		}

		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, &model.SourceError{Kind: model.ErrKindInvalidContent, Err: err}
		}
	}

	if len(res.Channels) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels}
	}
	res.Categories = model.ExtractCategories(res.Channels)
	return res, nil
}

func buildM3UChannel(
	infoLine, rawURL string,
	hasInfo bool,
	entryExtGrp, batchExtGrp string,
	vlcUA, vlcRef string,
	globalUA, globalRef, globalProxy, globalSOCKS5 string,
) model.Channel {
	ch := model.Channel{}
	if hasInfo {
		for _, ap := range attrPatterns {
			if val, ok := firstSubmatch(ap.re, infoLine); ok && val != "" {
				ch[ap.key] = val
			}
		}
		if name := extractExtInfTitle(infoLine); name != "" {
			ch[model.KeyName] = name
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

	applyURLWithMultiRoutes(ch, rawURL)
	ch.EnsureKey()
	return ch
}

func parseTXT(firstLine string, br *bufio.Reader) (*model.PlaylistResult, error) {
	res := &model.PlaylistResult{}
	currentGroup := model.DefaultUncategorizedGroup

	processLine := func(line string) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			return
		}
		// Group line: "央视,#genre#"
		if idx := strings.LastIndex(trimmed, ","); idx >= 0 {
			left := strings.TrimSpace(trimmed[:idx])
			right := strings.TrimSpace(trimmed[idx+1:])
			if strings.EqualFold(right, "#genre#") {
				if left != "" {
					currentGroup = left
				} else {
					currentGroup = model.DefaultUncategorizedGroup
				}
				return
			}
			if IsSupportedStreamURL(right) {
				name := left
				if name == "" {
					name = model.DefaultUntitledChannel
				}
				ch := model.Channel{
					model.KeyName:       name,
					model.KeyGroupTitle: currentGroup,
				}
				applyURLWithMultiRoutes(ch, right)
				ch.EnsureKey()
				res.Channels = append(res.Channels, ch)
				return
			}
		}

		// Bare single stream URL line.
		if IsSupportedStreamURL(trimmed) {
			ch := model.Channel{
				model.KeyName:       model.DefaultUntitledChannel,
				model.KeyGroupTitle: currentGroup,
			}
			applyURLWithMultiRoutes(ch, trimmed)
			ch.EnsureKey()
			res.Channels = append(res.Channels, ch)
		}
	}

	processLine(firstLine)
	for {
		line, err := readLine(br)
		processLine(line)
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

// applyURLWithMultiRoutes handles Chinese TXT multi-route syntax ("http://a#http://b").
func applyURLWithMultiRoutes(ch model.Channel, rawURL string) {
	parts := strings.Split(rawURL, "#")
	if len(parts) <= 1 {
		ch[model.KeyURL] = strings.TrimSpace(rawURL)
		return
	}

	var urls []string
	for _, p := range parts {
		u := strings.TrimSpace(p)
		if IsSupportedStreamURL(u) {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		ch[model.KeyURL] = strings.TrimSpace(rawURL)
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
	if res == nil {
		return "#EXTM3U\n"
	}
	var b strings.Builder
	b.WriteString("#EXTM3U")
	if len(res.URLTvgs) > 0 {
		b.WriteString(` url-tvg="`)
		b.WriteString(strings.Join(res.URLTvgs, ","))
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

	for _, ch := range res.Channels {
		u := ch.URL()
		if u == "" {
			continue
		}
		b.WriteString("#EXTINF:-1")
		for _, k := range exportAttrOrder {
			if val := strings.TrimSpace(ch[k]); val != "" {
				b.WriteByte(' ')
				b.WriteString(k)
				b.WriteString(`="`)
				b.WriteString(escapeAttr(val))
				b.WriteByte('"')
			}
		}
		b.WriteByte(',')
		b.WriteString(ch.Name())
		b.WriteByte('\n')
		b.WriteString(u)
		b.WriteByte('\n')
	}
	return b.String()
}

// IsSupportedStreamURL reports whether s starts with a supported live stream scheme.
func IsSupportedStreamURL(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	for _, prefix := range []string{"http://", "https://", "rtp://", "rtsp://", "rtmp://", "rtmps://", "udp://", "mms://", "mmsh://"} {
		if strings.HasPrefix(lower, prefix) && len(lower) > len(prefix) {
			return true
		}
	}
	return false
}

// extractExtInfTitle extracts the display title after the last comma outside double quotes.
func extractExtInfTitle(line string) string {
	inQuotes := false
	lastComma := -1
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			inQuotes = !inQuotes
		case ',':
			if !inQuotes {
				lastComma = i
			}
		}
	}
	if lastComma < 0 || lastComma+1 >= len(line) {
		return ""
	}
	return strings.TrimSpace(line[lastComma+1:])
}

func firstSubmatch(re *regexp.Regexp, s string) (string, bool) {
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return "", false
	}
	return m[1], true
}

func escapeAttr(s string) string {
	return strings.ReplaceAll(s, `"`, `'`)
}

func readLine(br *bufio.Reader) (string, error) {
	line, err := br.ReadString('\n')
	line = strings.TrimRight(line, "\r\n")
	return line, err
}
