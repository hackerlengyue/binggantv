package model

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
)

// ConfigType matches the 8 configuration source types in APTV.
type ConfigType string

const (
	ConfigTypeRemote  ConfigType = "remote"
	ConfigTypeLocal   ConfigType = "local"
	ConfigTypeBlank   ConfigType = "blank"
	ConfigTypeLike    ConfigType = "like"
	ConfigTypeAll     ConfigType = "all"
	ConfigTypeXtream  ConfigType = "xtream"
	ConfigTypeStalker ConfigType = "stalker"
	ConfigTypeMerge   ConfigType = "merge"
)

// DisplayName returns the Chinese UI label for a ConfigType.
func (t ConfigType) DisplayName() string {
	switch t {
	case ConfigTypeRemote:
		return "订阅"
	case ConfigTypeLocal:
		return "本地"
	case ConfigTypeBlank:
		return "空白"
	case ConfigTypeLike:
		return "收藏模板"
	case ConfigTypeAll:
		return "全部"
	case ConfigTypeXtream:
		return "Xtream"
	case ConfigTypeStalker:
		return "Stalker"
	case ConfigTypeMerge:
		return "聚合"
	default:
		return string(t)
	}
}

// Standard kebab-case channel dictionary keys (import/export zero-mapping).
const (
	KeyMediaMode        = "media-mode"
	KeyMediaDurationSec = "media-duration-sec"
	KeyMediaID          = "media-id"
	KeyName             = "name"
	KeyURL              = "url"
	KeyTvgID            = "tvg-id"
	KeyTvgName          = "tvg-name"
	KeyTvgLogo          = "tvg-logo"
	KeyTvgCountry       = "tvg-country"
	KeyTvgLanguage      = "tvg-language"
	KeyTvgChno          = "tvg-chno"
	KeyTvgShift         = "tvg-shift"
	// Internal attributes for explicit EPG edits. Playlist parsers do not import them.
	KeyEPGProviderSeed  = "cookietv-epg-provider-seed"
	KeyManualTvgID      = "cookietv-manual-tvg-id"
	KeyManualTvgShift   = "cookietv-manual-tvg-shift"
	KeyGroupTitle       = "group-title"
	KeyCatchup          = "catchup"
	KeyCatchupSource    = "catchup-source"
	KeyHTTPUserAgent    = "http-user-agent"
	KeyHTTPReferrer     = "http-referrer"
	KeyHTTPHeader       = "http-header"
	KeyHTTPProxy        = "http-proxy"
	KeySOCKS5Proxy      = "socks5-proxy"
	KeySubChannels      = "sub-channels"
	KeySubChannelsCount = "sub-channels-count"
	KeyChannelKey       = "key"
	KeyEntryID          = "entry-id"
	KeySeq              = "seq"
	KeyStalkerCmd       = "stalker-cmd"
	KeyStreamID         = "stream-id"
)

const (
	DefaultRefreshIntervalMinutes = 480
	DefaultUntitledChannel        = "无标题"
	DefaultUncategorizedGroup     = "未分类"
	FilterAllChannels             = "全部频道"
)

// Channel stores channel metadata and playback attributes in a flexible dictionary.
type Channel map[string]string

// Clone returns a shallow copy of the channel map.
func (ch Channel) Clone() Channel {
	if ch == nil {
		return Channel{}
	}
	cp := make(Channel, len(ch))
	for k, v := range ch {
		cp[k] = v
	}
	return cp
}

// IsMediaVOD reports whether the source was identified as finite, including
// videos whose duration has not yet been announced by the demuxer.
func (ch Channel) IsMediaVOD() bool { return ch[KeyMediaMode] == "vod" }

func (ch Channel) IsMediaLive() bool { return ch[KeyMediaMode] == "live" }

// MediaID returns the optional, site-scoped playback identity, independent of
// stream URL and quality. An empty result means callers should use their URL-based identity.
func (ch Channel) MediaID() string { return strings.TrimSpace(ch[KeyMediaID]) }

// MediaDuration returns a known VOD duration or zero when it is unavailable.
func (ch Channel) MediaDuration() time.Duration {
	if !ch.IsMediaVOD() {
		return 0
	}
	seconds, err := strconv.ParseFloat(ch[KeyMediaDurationSec], 64)
	if err != nil || !(seconds > 0 && seconds < float64(time.Duration(1<<63-1))/float64(time.Second)) {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

// Name returns the display title, falling back to tvg-name or "无标题".
func (ch Channel) Name() string {
	if v := strings.TrimSpace(ch[KeyName]); v != "" {
		return v
	}
	if v := strings.TrimSpace(ch[KeyTvgName]); v != "" {
		return v
	}
	return DefaultUntitledChannel
}

// URL returns the primary stream URL.
func (ch Channel) URL() string {
	return strings.TrimSpace(ch[KeyURL])
}

// CatchupRule resolves the route's playback mode and template with playlist defaults.
func (ch Channel) CatchupRule(defaultMode, defaultTemplate string) (mode, template string) {
	defaultMode = strings.ToLower(strings.TrimSpace(defaultMode))
	mode = strings.ToLower(strings.TrimSpace(ch[KeyCatchup]))
	if mode == "" {
		mode = defaultMode
	}
	switch mode {
	case "none", "disabled", "off":
		return mode, ""
	}
	template = strings.TrimSpace(ch[KeyCatchupSource])
	if template == "" && (mode == defaultMode || mode == "default" || mode == "append" || mode == "vod") {
		template = strings.TrimSpace(defaultTemplate)
	}
	return mode, template
}

// Group returns the category name, falling back to "未分类".
func (ch Channel) Group() string {
	if v := strings.TrimSpace(ch[KeyGroupTitle]); v != "" {
		return v
	}
	return DefaultUncategorizedGroup
}

// TvgID returns tvg-id.
func (ch Channel) TvgID() string { return strings.TrimSpace(ch[KeyTvgID]) }

// TvgName returns tvg-name.
func (ch Channel) TvgName() string { return strings.TrimSpace(ch[KeyTvgName]) }

// TvgLogo returns tvg-logo.
func (ch Channel) TvgLogo() string { return strings.TrimSpace(ch[KeyTvgLogo]) }

// normalizePortalKey lowercases only scheme and host while preserving case-sensitive URL path and query.
func normalizePortalKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Host == "" {
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

// FusionIdentity identifies the paired streams of a split Fusion channel.
func (ch Channel) FusionIdentity() string {
	video := strings.TrimSpace(ch[KeyFusionVideo])
	audio := strings.TrimSpace(ch[KeyFusionAudio])
	if audio == "" || (video == "" && strings.TrimSpace(ch[KeyIsFusion]) != "1") {
		return ""
	}
	if video == "" {
		video = ch.URL()
	}
	return "fusion:" + video + "\x00" + audio
}

var headerIdentitySemicolonValues = map[string]struct{}{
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

func splitHeaderIdentityKV(seg string, trim func(string) string) (string, string, byte, bool) {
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
	k := trim(seg[:idx])
	v := trim(seg[idx+1:])
	if k == "" || strings.ContainsAny(k, " \t") {
		return "", "", 0, false
	}
	return k, v, delim, true
}

// headerIdentityASCIITrim matches the request parser's exact padding rules: m3u.ParseCustomHeaders
// and source.ApplyHeaders treat only ASCII space and tab as insignificant. A Unicode space such
// as NBSP is a significant header byte that reaches the wire, so trimming it here would collapse
// "X-Token= " onto the empty clear "X-Token:" and give two different requests one key.
func headerIdentityASCIITrim(s string) string {
	return strings.Trim(s, " \t")
}

// headerIdentityNewlineReplacer normalizes CRLF and lone CR line endings in http-header.
// Hoisted to package scope so repeated RequestHeaderIdentity calls allocate no replacer.
var headerIdentityNewlineReplacer = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// RequestHeaderIdentity returns a canonical fingerprint of per-channel request headers
// (http-header, http-user-agent, http-referrer) matching source.ParseCustomHeaders syntax
// ("Name: Value" or "Name=Value" with ';' separators), so streams differentiated only by
// request headers retain distinct Favorite, Recently Played, and playback progress keys.
// An assignment with no value ("Name:" or "Name=") is an explicit clear: it suppresses the
// header a caller would otherwise inherit from the source, config defaults or the built-in
// User-Agent, so it is fingerprinted differently from an absent header.
// Returns "" when none are set.
func (ch Channel) RequestHeaderIdentity() string {
	return ch.requestHeaderIdentity(false)
}

// LegacyRequestHeaderIdentity reproduces, byte for byte, the request-header fingerprint this
// package computed at revision 3625505e, before explicit empty header clears ("X-Token=") and
// empty continuation delimiters ("X-Token=;flag") were distinguished. At that revision an
// assignment with an empty value was dropped unless it overrode an earlier value or named
// User-Agent, an empty continuation segment was appended without its "; " delimiter, and a
// whole-line "Name:" always won. It exists only so the store's one-time key migration can find
// keys written by those older builds; it must never be used to derive a new identity.
//
// In particular, "X-Token=;flag" fingerprints as "hdr:x-token: flag" here (the empty assignment
// is dropped, so the continuation has no previous value to extend), while the current
// RequestHeaderIdentity records the explicit empty assignment and produces
// "hdr:x-token: ; flag". The two must differ or the migration skips exactly the keys written by
// 3625505e.
func (ch Channel) LegacyRequestHeaderIdentity() string {
	return ch.requestHeaderIdentity(true)
}

// RequestHeaderIdentityForParts computes RequestHeaderIdentity from explicit header fields
// without requiring a Channel map clone.
func RequestHeaderIdentityForParts(rawHeader, ua, ref, uaLit string) string {
	return requestHeaderIdentityParts(rawHeader, ua, ref, uaLit, false)
}

// LegacyRequestHeaderIdentityForParts computes LegacyRequestHeaderIdentity from explicit header
// fields without requiring a Channel map clone.
func LegacyRequestHeaderIdentityForParts(rawHeader, ua, ref, uaLit string) string {
	return requestHeaderIdentityParts(rawHeader, ua, ref, uaLit, true)
}

func (ch Channel) requestHeaderIdentity(legacy bool) string {
	if ch == nil {
		return ""
	}
	return requestHeaderIdentityParts(
		ch[KeyHTTPHeader],
		ch[KeyHTTPUserAgent],
		ch[KeyHTTPReferrer],
		ch[KeyHTTPUserAgentLiteral],
		legacy,
	)
}

type requestHeaderIdentityCacheEntry struct {
	rawHeader string
	ua        string
	ref       string
	uaLit     string
	id        string
}

const requestHeaderIdentityCacheSize = 256

var requestHeaderIdentityCache [requestHeaderIdentityCacheSize]atomic.Pointer[requestHeaderIdentityCacheEntry]

func requestHeaderIdentityCacheIndex(rawHeader, ua, ref, uaLit string) uint32 {
	var h uint32 = 2166136261
	if rawHeader != "" {
		h ^= uint32(len(rawHeader))
		h *= 16777619
		h ^= uint32(rawHeader[0])
		h *= 16777619
		h ^= uint32(rawHeader[len(rawHeader)>>1])
		h *= 16777619
		h ^= uint32(rawHeader[len(rawHeader)-1])
		h *= 16777619
	}
	if ua != "" {
		h ^= uint32(len(ua)) ^ 0x11
		h *= 16777619
		h ^= uint32(ua[0])
		h *= 16777619
		h ^= uint32(ua[len(ua)>>1])
		h *= 16777619
		h ^= uint32(ua[len(ua)-1])
		h *= 16777619
	}
	if ref != "" {
		h ^= uint32(len(ref)) ^ 0x22
		h *= 16777619
		h ^= uint32(ref[0])
		h *= 16777619
		h ^= uint32(ref[len(ref)>>1])
		h *= 16777619
		h ^= uint32(ref[len(ref)-1])
		h *= 16777619
	}
	if uaLit == "1" {
		h ^= 0x55
		h *= 16777619
	}
	return h & (requestHeaderIdentityCacheSize - 1)
}

func requestHeaderIdentityParts(rawHeaderIn, uaIn, refIn, uaLit string, legacy bool) string {
	if legacy && rawHeaderIn == "" {
		// Without http-header, legacy and current formats differ only when
		// uaLit == "1" (which legacy ignores); reuse the lock-free cache.
		return requestHeaderIdentityParts("", uaIn, refIn, "", false)
	}
	// Zero-alloc lock-free cache for non-legacy requests (common single-UA, UA+Ref,
	// and shared source header templates across 20k+ channels).
	if !legacy {
		if rawHeaderIn == "" && uaIn == "" && refIn == "" {
			return ""
		}
		if len(rawHeaderIn)+len(uaIn)+len(refIn) <= 512 {
			normLit := ""
			if uaLit == "1" {
				normLit = "1"
			}
			slot := requestHeaderIdentityCacheIndex(rawHeaderIn, uaIn, refIn, normLit)
			if e := requestHeaderIdentityCache[slot].Load(); e != nil &&
				e.ua == uaIn && e.ref == refIn && e.rawHeader == rawHeaderIn && e.uaLit == normLit {
				return e.id
			}
			id := computeRequestHeaderIdentityParts(rawHeaderIn, uaIn, refIn, normLit, false)
			// Clone keys before storing in global cache so large playlist backing arrays are never retained.
			requestHeaderIdentityCache[slot].Store(&requestHeaderIdentityCacheEntry{
				rawHeader: strings.Clone(rawHeaderIn),
				ua:        strings.Clone(uaIn),
				ref:       strings.Clone(refIn),
				uaLit:     normLit,
				id:        id,
			})
			return id
		}
	}
	return computeRequestHeaderIdentityParts(rawHeaderIn, uaIn, refIn, uaLit, legacy)
}

func computeRequestHeaderIdentityParts(rawHeaderIn, uaIn, refIn, uaLit string, legacy bool) string {
	// The raw http-header text keeps the request parser's ASCII-only padding rules in the
	// current format, while dedicated fields match the playback resolver (strings.TrimSpace).
	trim := headerIdentityASCIITrim
	if legacy {
		trim = strings.TrimSpace
	}
	rawHeader := trim(rawHeaderIn)
	ua := strings.TrimSpace(uaIn)
	ref := strings.TrimSpace(refIn)
	if rawHeader == "" {
		if ua == "" && ref == "" {
			return ""
		}
		// Zero-map fast path: only dedicated User-Agent and/or Referer are set.
		// Alphabetically "referer" < "user-agent".
		prefix := "hdr:"
		if !legacy && ua != "" && uaLit == "1" {
			prefix = "hdr-literal-ua:"
		}
		switch {
		case ref != "" && ua != "":
			return prefix + "referer: " + ref + "\nuser-agent: " + ua
		case ua != "":
			return prefix + "user-agent: " + ua
		default:
			return prefix + "referer: " + ref
		}
	}

	hdrs := make(map[string]string)
	setHeader := func(k, v string, explicitClear bool) {
		k = strings.ToLower(trim(k))
		v = trim(v)
		if k == "" {
			return
		}
		if legacy && v == "" && !explicitClear {
			if _, exists := hdrs[k]; exists || k == "user-agent" {
				hdrs[k] = ""
			}
			return
		}
		// In the current format, every explicit assignment records the effective value,
		// including an empty clear ("Name=" / "Name:").
		hdrs[k] = v
	}

	if strings.ContainsRune(rawHeader, '\r') {
		rawHeader = headerIdentityNewlineReplacer.Replace(rawHeader)
	}
	for line := range strings.SplitSeq(rawHeader, "\n") {
		line = trim(line)
		if line == "" {
			continue
		}
		if firstK, firstV, delim, ok := splitHeaderIdentityKV(line, trim); ok && delim == ':' {
			setHeader(firstK, firstV, true)
			continue
		}
		var curKey string
		rest := line
		for rest != "" {
			var seg string
			if idx := strings.IndexByte(rest, ';'); idx >= 0 {
				seg = trim(rest[:idx])
				rest = trim(rest[idx+1:])
			} else {
				seg = trim(rest)
				rest = ""
			}
			if seg == "" {
				continue
			}
			k, v, delim, ok := splitHeaderIdentityKV(seg, trim)
			if !ok {
				if curKey != "" {
					if legacy {
						if prev := hdrs[curKey]; prev != "" {
							hdrs[curKey] = prev + "; " + seg
						} else {
							hdrs[curKey] = seg
						}
					} else {
						// Match m3u.ParseCustomHeaders / visitCustomHeaderLine: a continuation
						// segment always retains its "; " separator, even when the preceding
						// assignment was empty.
						hdrs[curKey] = hdrs[curKey] + "; " + seg
					}
				}
				continue
			}
			lk := strings.ToLower(k)
			if _, wholeLine := headerIdentitySemicolonValues[lk]; wholeLine {
				val := v
				if rest != "" {
					if val != "" {
						val = val + "; " + rest
					} else {
						val = rest
					}
				}
				setHeader(lk, val, delim == ':')
				break
			}
			setHeader(lk, v, delim == ':')
			curKey = lk
		}
	}

	prefix := "hdr:"
	if ua != "" {
		if !legacy && uaLit == "1" {
			// A captured literal is a dedicated channel override and needs a
			// distinct fingerprint even when the raw header clears User-Agent.
			hdrs["user-agent"] = ua
			prefix = "hdr-literal-ua:"
		} else if cur, exists := hdrs["user-agent"]; !exists || cur != "" {
			hdrs["user-agent"] = ua
		}
	}
	if ref != "" {
		hdrs["referer"] = ref
	}
	if len(hdrs) == 0 {
		return ""
	}
	var keyScratch [8]string
	keys := keyScratch[:0]
	size := len(prefix) - 1 // No newline before the first header.
	for k, v := range hdrs {
		keys = append(keys, k)
		size += len(k) + len(": ") + len(v) + 1
	}
	slices.Sort(keys)
	var b strings.Builder
	b.Grow(size)
	b.WriteString(prefix)
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(hdrs[k])
	}
	return b.String()
}

type channelKeyStampExtra struct {
	tvgName          string
	streamID         string
	isFusion         string
	fusionVideo      string
	fusionAudio      string
	stalkerCmd       string
	stalkerPortal    string
	stalkerMAC       string
	stalkerMediaType string
	stalkerSeries    string
}

type channelKeyStamp struct {
	key              string
	name             string
	url              string
	rawHeader        string
	ua               string
	ref              string
	uaLit            string
	extra            *channelKeyStampExtra
	nameBlank        bool
	urlBlank         bool
	exactSimpleCount uint8
	hasUA            bool
	hasRef           bool
}

const channelKeyCacheSets = 65536

// 2-way set-associative cache (131,072 total slots) indexed by the top 4 hex
// nibbles of the 16-char SHA-1 channel key (>99.6% hit rate at 20k channels).
var channelKeyCache [channelKeyCacheSets][2]atomic.Pointer[channelKeyStamp]

func hexNibble(b byte) uint32 {
	if b <= '9' {
		return uint32(b-'0') & 0xF
	}
	return (uint32(b-'a') + 10) & 0xF
}

func channelKeyCacheIndex(k string) uint32 {
	// k is a 16-byte lowercase hex string; decode 4 hex nibbles for a uniform 16-bit index.
	return (hexNibble(k[0]) << 12) | (hexNibble(k[1]) << 8) | (hexNibble(k[2]) << 4) | hexNibble(k[3])
}

func (ch Channel) stampEquals(e *channelKeyStamp) bool {
	// Fast pigeonhole path: when len(ch) equals the exact count of verified
	// distinct keys (KeyChannelKey + KeyName + KeyURL [+ KeyHTTPUserAgent] [+ KeyHTTPReferrer]),
	// no other key-affecting field can possibly exist in the map.
	if e.exactSimpleCount != 0 && len(ch) == int(e.exactSimpleCount) {
		if v, ok := ch[KeyName]; !ok || v != e.name {
			return false
		}
		if v, ok := ch[KeyURL]; !ok || v != e.url {
			return false
		}
		if e.hasUA {
			if v, ok := ch[KeyHTTPUserAgent]; !ok || v != e.ua {
				return false
			}
		}
		if e.hasRef {
			if v, ok := ch[KeyHTTPReferrer]; !ok || v != e.ref {
				return false
			}
		}
		return true
	}
	if ch[KeyName] != e.name ||
		ch[KeyURL] != e.url ||
		ch[KeyHTTPUserAgent] != e.ua ||
		ch[KeyHTTPReferrer] != e.ref ||
		ch[KeyHTTPHeader] != e.rawHeader ||
		ch[KeyHTTPUserAgentLiteral] != e.uaLit {
		return false
	}
	var ex *channelKeyStampExtra = e.extra
	if ex == nil {
		if ch[KeyFusionAudio] != "" || ch[KeyStalkerCmd] != "" {
			return false
		}
		if e.nameBlank && ch[KeyTvgName] != "" {
			return false
		}
		if e.urlBlank && ch[KeyStreamID] != "" {
			return false
		}
		return true
	}
	if ch[KeyFusionAudio] != ex.fusionAudio || ch[KeyStalkerCmd] != ex.stalkerCmd {
		return false
	}
	if e.nameBlank && ch[KeyTvgName] != ex.tvgName {
		return false
	}
	if e.urlBlank && ch[KeyStreamID] != ex.streamID {
		return false
	}
	if ex.fusionAudio != "" && (ch[KeyIsFusion] != ex.isFusion || ch[KeyFusionVideo] != ex.fusionVideo) {
		return false
	}
	if ex.stalkerCmd != "" && (ch[KeyStalkerPortal] != ex.stalkerPortal ||
		ch[KeyStalkerMAC] != ex.stalkerMAC ||
		ch[KeyStalkerMediaType] != ex.stalkerMediaType ||
		ch[KeyStalkerSeries] != ex.stalkerSeries) {
		return false
	}
	return true
}

func (ch Channel) matchesKeyStamp(stored string) bool {
	if len(stored) != 16 {
		return false
	}
	set := &channelKeyCache[channelKeyCacheIndex(stored)]
	if e0 := set[0].Load(); e0 != nil && e0.key == stored {
		return ch.stampEquals(e0)
	}
	if e1 := set[1].Load(); e1 != nil && e1.key == stored {
		return ch.stampEquals(e1)
	}
	return false
}

func (ch Channel) storeKeyStamp(key string) {
	if len(key) != 16 {
		return
	}
	name, hasName := ch[KeyName]
	rawURL, hasURL := ch[KeyURL]
	ua, hasUA := ch[KeyHTTPUserAgent]
	ref, hasRef := ch[KeyHTTPReferrer]
	rawHeader := ch[KeyHTTPHeader]
	uaLit := ch[KeyHTTPUserAgentLiteral]
	fusionAudio := ch[KeyFusionAudio]
	stalkerCmd := ch[KeyStalkerCmd]
	e := &channelKeyStamp{
		key:       key,
		name:      name,
		url:       rawURL,
		rawHeader: rawHeader,
		ua:        ua,
		uaLit:     uaLit,
		ref:       ref,
		nameBlank: strings.TrimSpace(name) == "",
		urlBlank:  strings.TrimSpace(rawURL) == "",
	}
	if hasName && hasURL && !e.nameBlank && !e.urlBlank &&
		rawHeader == "" && uaLit == "" && fusionAudio == "" && stalkerCmd == "" {
		cnt := uint8(3) // KeyChannelKey + KeyName + KeyURL
		if hasUA {
			cnt++
			e.hasUA = true
		}
		if hasRef {
			cnt++
			e.hasRef = true
		}
		if _, hasKey := ch[KeyChannelKey]; hasKey && len(ch) == int(cnt) {
			e.exactSimpleCount = cnt
		} else if !hasKey && len(ch)+1 == int(cnt) {
			// EnsureKey stores ch[KeyChannelKey] immediately after keyForIdentity returns.
			e.exactSimpleCount = cnt
		}
	}
	if e.nameBlank || e.urlBlank || fusionAudio != "" || stalkerCmd != "" {
		ex := &channelKeyStampExtra{
			fusionAudio: fusionAudio,
			stalkerCmd:  stalkerCmd,
		}
		if e.nameBlank {
			ex.tvgName = ch[KeyTvgName]
		}
		if e.urlBlank {
			ex.streamID = ch[KeyStreamID]
		}
		if fusionAudio != "" {
			ex.isFusion = ch[KeyIsFusion]
			ex.fusionVideo = ch[KeyFusionVideo]
		}
		if stalkerCmd != "" {
			ex.stalkerPortal = ch[KeyStalkerPortal]
			ex.stalkerMAC = ch[KeyStalkerMAC]
			ex.stalkerMediaType = ch[KeyStalkerMediaType]
			ex.stalkerSeries = ch[KeyStalkerSeries]
		}
		e.extra = ex
	}
	set := &channelKeyCache[channelKeyCacheIndex(key)]
	e0 := set[0].Load()
	if e0 == nil || e0.key == key {
		set[0].Store(e)
		return
	}
	e1 := set[1].Load()
	if e1 == nil || e1.key == key {
		set[1].Store(e)
		return
	}
	set[1].Store(e0)
	set[0].Store(e)
}

func appendLowerString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return append(dst, strings.ToLower(s[i:])...)
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}

// Key returns the deduplication key for the channel name and stream identity.
func (ch Channel) Key() string {
	if ch != nil {
		if stored := ch[KeyChannelKey]; stored != "" && ch.matchesKeyStamp(stored) {
			return stored
		}
	}
	return ch.keyForIdentities(ch.FusionIdentity(), ch.RequestHeaderIdentity())
}

// keyForIdentities computes Key from already-resolved identities so callers that need the
// identities anyway (e.g. NormalizeDefaults) never recompute them.
func (ch Channel) keyForIdentities(fusion, reqHdrs string) string {
	if fusion == "" && reqHdrs == "" {
		if v := strings.TrimSpace(ch[KeyChannelKey]); v != "" {
			return v
		}
	}
	identity := fusion
	if identity == "" {
		identity = ch.URL()
		if cmd := strings.TrimSpace(ch[KeyStalkerCmd]); cmd != "" {
			portal := normalizePortalKey(ch[KeyStalkerPortal])
			mac := strings.ToLower(strings.TrimSpace(ch[KeyStalkerMAC]))
			stalkerSuffix := ""
			if mt := strings.ToLower(strings.TrimSpace(ch[KeyStalkerMediaType])); mt != "" && mt != "itv" {
				stalkerSuffix += "\x00type=" + mt
			}
			if ep := strings.TrimSpace(ch[KeyStalkerSeries]); ep != "" {
				stalkerSuffix += "\x00series=" + ep
			}
			switch {
			case mac != "":
				identity = "stalker-mac:" + portal + "\x00" + mac + "\x00" + cmd + stalkerSuffix
			case portal != "":
				identity = "stalker:" + portal + "\x00" + cmd + stalkerSuffix
			case identity == "":
				identity = "stalker-cmd:" + cmd + stalkerSuffix
			}
		} else if identity == "" {
			if sid := strings.TrimSpace(ch[KeyStreamID]); sid != "" {
				identity = "stream-id:" + sid
			}
		}
	}
	return ch.keyForIdentity(identity, reqHdrs)
}

func (ch Channel) keyForIdentity(identity, reqHdrs string) string {
	var scratch [256]byte
	input := appendLowerString(scratch[:0], ch.Name())
	input = append(input, 0)
	input = append(input, identity...)
	if reqHdrs != "" {
		input = append(input, 0)
		input = append(input, reqHdrs...)
	}
	sum := sha1.Sum(input)
	var key [16]byte
	hex.Encode(key[:], sum[:8])
	if ch != nil {
		if stored := ch[KeyChannelKey]; stored == string(key[:]) {
			ch.storeKeyStamp(stored)
			return stored
		}
	}
	k := string(key[:])
	if ch != nil {
		ch.storeKeyStamp(k)
	}
	return k
}

// KeyWithOverrides computes the channel key as if KeyChannelKey were unset and the
// supplied Stalker portal/MAC and request header fields replaced ch's values, without
// cloning or mutating ch.
func (ch Channel) KeyWithOverrides(stalkerPortal, stalkerMAC, httpHeader, httpUA, httpRef string) string {
	var uaLit string
	if ch != nil {
		uaLit = ch[KeyHTTPUserAgentLiteral]
	}
	reqHdrs := requestHeaderIdentityParts(httpHeader, httpUA, httpRef, uaLit, false)
	identity := ch.FusionIdentity()
	if identity == "" {
		identity = ch.URL()
		if cmd := strings.TrimSpace(ch[KeyStalkerCmd]); cmd != "" {
			portal := normalizePortalKey(stalkerPortal)
			mac := strings.ToLower(strings.TrimSpace(stalkerMAC))
			stalkerSuffix := ""
			if mt := strings.ToLower(strings.TrimSpace(ch[KeyStalkerMediaType])); mt != "" && mt != "itv" {
				stalkerSuffix += "\x00type=" + mt
			}
			if ep := strings.TrimSpace(ch[KeyStalkerSeries]); ep != "" {
				stalkerSuffix += "\x00series=" + ep
			}
			switch {
			case mac != "":
				identity = "stalker-mac:" + portal + "\x00" + mac + "\x00" + cmd + stalkerSuffix
			case portal != "":
				identity = "stalker:" + portal + "\x00" + cmd + stalkerSuffix
			case identity == "":
				identity = "stalker-cmd:" + cmd + stalkerSuffix
			}
		} else if identity == "" {
			if sid := strings.TrimSpace(ch[KeyStreamID]); sid != "" {
				identity = "stream-id:" + sid
			}
		}
	}
	var scratch [256]byte
	input := appendLowerString(scratch[:0], ch.Name())
	input = append(input, 0)
	input = append(input, identity...)
	if reqHdrs != "" {
		input = append(input, 0)
		input = append(input, reqHdrs...)
	}
	sum := sha1.Sum(input)
	var key [16]byte
	hex.Encode(key[:], sum[:8])
	if ch != nil {
		if stored := ch[KeyChannelKey]; stored == string(key[:]) {
			return stored
		}
	}
	return string(key[:])
}

// EnsureKey populates KeyChannelKey and refreshes legacy split Fusion and header-scoped keys.
func (ch Channel) EnsureKey() {
	if ch == nil {
		return
	}
	if stored := ch[KeyChannelKey]; stored != "" && ch.matchesKeyStamp(stored) {
		return
	}
	fusion, headers := ch.FusionIdentity(), ch.RequestHeaderIdentity()
	if fusion != "" || headers != "" || strings.TrimSpace(ch[KeyChannelKey]) == "" {
		ch[KeyChannelKey] = ch.keyForIdentities(fusion, headers)
	}
}

// RecomputeKey recalculates KeyChannelKey from the current name and stream identity.
func (ch Channel) RecomputeKey() string {
	if ch == nil {
		return ""
	}
	delete(ch, KeyChannelKey)
	k := ch.Key()
	ch[KeyChannelKey] = k
	return k
}

// LegacyStalkerHistoryKeys returns portal-only and unscoped keys for a Stalker channel.
func (ch Channel) LegacyStalkerHistoryKeys() []string {
	if strings.TrimSpace(ch[KeyStalkerCmd]) == "" {
		return nil
	}
	portal := strings.TrimSpace(ch[KeyStalkerPortal])
	mac := strings.TrimSpace(ch[KeyStalkerMAC])
	if portal == "" && mac == "" {
		return nil
	}
	legacy := ch.Clone()
	var keys []string
	delete(legacy, KeyStalkerMAC)
	if portal != "" && mac != "" {
		keys = append(keys, legacy.RecomputeKey())
	}
	delete(legacy, KeyStalkerPortal)
	return append(keys, legacy.RecomputeKey())
}

// EntryID returns the stable per-entry record identifier (distinct from deduplication Key).
func (ch Channel) EntryID() string {
	if v := strings.TrimSpace(ch[KeyEntryID]); v != "" {
		return v
	}
	return ch.EntryIdentitySeed()
}

// EntryIdentitySeed computes a deterministic identity seed for a channel entry,
// preferring stable provider IDs (stream-id / stalker-cmd) when present, otherwise
// hashing name + url + group + tvg-id so same-name/URL entries in different groups stay distinct.
func (ch Channel) EntryIdentitySeed() string {
	if sid := strings.TrimSpace(ch[KeyStreamID]); sid != "" {
		// Provider VOD tables can reuse stream IDs from the live catalog.
		switch {
		case strings.EqualFold(strings.TrimSpace(ch[KeyStalkerMediaType]), "vod"):
			return "svod:" + sid
		case strings.HasPrefix(ch.MediaID(), "xtream-vod:"):
			return "xvod:" + sid
		}
		return "sid:" + sid
	}
	if cmd := strings.TrimSpace(ch[KeyStalkerCmd]); cmd != "" {
		seed := "cmd\x00" + cmd
		if mt := strings.ToLower(strings.TrimSpace(ch[KeyStalkerMediaType])); mt != "" && mt != "itv" {
			seed += "\x00type=" + mt
		}
		if ep := strings.TrimSpace(ch[KeyStalkerSeries]); ep != "" {
			seed += "\x00series=" + ep
		}
		sum := sha1.Sum([]byte(seed))
		return "cmd:" + hex.EncodeToString(sum[:8])
	}
	identity := ch.FusionIdentity()
	if identity == "" {
		identity = ch.URL()
	}
	sum := sha1.Sum([]byte(
		strings.ToLower(strings.TrimSpace(ch.Name())) + "\x00" +
			identity + "\x00" +
			strings.ToLower(strings.TrimSpace(ch.Group())) + "\x00" +
			strings.TrimSpace(ch[KeyTvgID]),
	))
	return hex.EncodeToString(sum[:8])
}

// EnsureEntryID assigns a unique stable entry-id if absent.
func (ch Channel) EnsureEntryID(fallback string) {
	if ch == nil {
		return
	}
	if strings.TrimSpace(ch[KeyEntryID]) == "" {
		if fallback != "" {
			ch[KeyEntryID] = fallback
		} else {
			ch[KeyEntryID] = ch.EntryIdentitySeed()
		}
	}
}

// AssignPlaylistEntryIDs sets stable unique IDs on newly parsed, exclusively
// owned channel maps. Reserve existing explicit IDs before filling gaps, as
// NormalizeDefaults does for potentially shared configs.
func AssignPlaylistEntryIDs(channels []Channel) {
	used := make(map[string]bool, len(channels))
	for _, ch := range channels {
		if id := strings.TrimSpace(ch[KeyEntryID]); id != "" {
			used[id] = false
		}
	}
	next := make(map[string]int)
	for _, ch := range channels {
		if ch == nil {
			continue
		}
		id := strings.TrimSpace(ch[KeyEntryID])
		if id == "" || used[id] {
			id = allocateEntryID(ch.EntryIdentitySeed(), next, used)
		}
		used[id] = true
		ch[KeyEntryID] = id
	}
}

func allocateEntryID(base string, next map[string]int, used map[string]bool) string {
	if _, reserved := used[base]; !reserved {
		return base
	}
	for n := max(1, next[base]); ; n++ {
		candidate := fmt.Sprintf("%s#%d", base, n)
		if _, reserved := used[candidate]; !reserved {
			next[base] = n + 1
			return candidate
		}
	}
}

func newFreshEntryID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "e-" + hex.EncodeToString(b[:])
}

// ReconcileRefreshedEntryIDs preserves EntryIDs across a refresh ONLY for channels that match
// 1-to-1 unambiguously by stable provider identity or (name, url, group, tvg-id) fingerprint.
// Ambiguous or brand-new entries receive globally fresh random IDs so multi-refresh aliasing
// can never reuse an earlier generation's EntryID for a different duplicate.
// Null elements are excluded from matching. Incoming nulls become empty channels with fresh IDs.
func ReconcileRefreshedEntryIDs(prev, next []Channel) {
	if len(next) == 0 {
		return
	}
	// Provider IDs are local to a merge member. Keep an unscoped count as
	// well so legacy snapshots without membership can still match uniquely.
	type matchKey struct{ seed, member string }
	keyFor := func(ch Channel) matchKey {
		key := matchKey{seed: ch.EntryIdentitySeed()}
		if ch[KeyStreamID] != "" || ch[KeyStalkerCmd] != "" {
			key.member = strings.TrimSpace(ch[KeyMergeSourceID])
		}
		return key
	}
	type matchCounts struct {
		prev, next         int
		prevID, prevMember string
	}
	matches := make(map[matchKey]matchCounts, max(len(prev), len(next)))
	idCounts := make(map[string]int, len(prev)+len(next))
	record := func(key matchKey, entryID, member string, previous bool) {
		m := matches[key]
		if previous {
			m.prev++
			m.prevID, m.prevMember = entryID, member
		} else {
			m.next++
		}
		matches[key] = m
	}
	for _, ch := range prev {
		if ch == nil {
			continue
		}
		key := keyFor(ch)
		if providerSeed := ch[KeyEPGProviderSeed]; providerSeed != "" {
			key.seed = providerSeed
		}
		id := strings.TrimSpace(ch[KeyEntryID])
		if id == "" {
			id = key.seed
		}
		idCounts[id]++
		record(key, id, key.member, true)
		if key.member != "" {
			record(matchKey{seed: key.seed}, id, key.member, true)
		}
	}
	nextKeys := make([]matchKey, len(next))
	for i, ch := range next {
		if ch == nil {
			continue
		}
		key := keyFor(ch)
		nextKeys[i] = key
		record(key, "", "", false)
		if key.member != "" {
			record(matchKey{seed: key.seed}, "", "", false)
		}
	}
	for i, ch := range next {
		if ch == nil {
			ch = Channel{}
			next[i] = ch
		} else {
			key := nextKeys[i]
			match := matches[key]
			if match.next > 1 {
				// Two incoming occurrences may refer to the same map. Give each
				// its own storage before assigning distinct record IDs.
				ch = ch.Clone()
				next[i] = ch
			}
			if match.prev == 0 && key.member != "" {
				match = matches[matchKey{seed: key.seed}]
			}
			if match.prev == 1 && match.next == 1 && idCounts[match.prevID] == 1 &&
				(key.member == "" || match.prevMember == "" || key.member == match.prevMember) {
				ch[KeyEntryID] = match.prevID
				continue
			}
		}
		// Ambiguous or new entry: allocate a globally fresh ID that never collides with prior generations.
		candidate := newFreshEntryID()
		for idCounts[candidate] != 0 {
			candidate = newFreshEntryID()
		}
		idCounts[candidate] = 1
		ch[KeyEntryID] = candidate
	}
}

// IsIPv6 reports whether the channel's URL host is a literal IPv6 address (including scoped zone IDs).
func (ch Channel) IsIPv6() bool {
	raw := ch.URL()
	if strings.IndexByte(raw, '[') < 0 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(u.Hostname())
	return err == nil && addr.Is6() && !addr.Is4In6()
}

// SubChannels decodes alternate routes stored in KeySubChannels.
func (ch Channel) SubChannels() []Channel {
	raw := strings.TrimSpace(ch[KeySubChannels])
	if raw == "" {
		return nil
	}
	var subs []Channel
	if err := json.Unmarshal([]byte(raw), &subs); err != nil {
		return nil
	}
	return subs
}

// SetSubChannels stores alternate routes and updates sub-channels-count.
func (ch Channel) SetSubChannels(subs []Channel) {
	if ch == nil {
		return
	}
	if len(subs) == 0 {
		delete(ch, KeySubChannels)
		delete(ch, KeySubChannelsCount)
		return
	}
	data, err := json.Marshal(subs)
	if err != nil {
		return
	}
	ch[KeySubChannels] = string(data)
	ch[KeySubChannelsCount] = strconv.Itoa(len(subs))
}

// SubChannelCount returns the number of alternate routes.
func (ch Channel) SubChannelCount() int {
	if v := strings.TrimSpace(ch[KeySubChannelsCount]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return len(ch.SubChannels())
}

// Config represents a live-TV source configuration (remote, local, blank, merge, xtream, stalker).
type Config struct {
	ID                 string            `json:"id"`
	Title              string            `json:"title"`
	Type               ConfigType        `json:"configType"`
	RemoteURL          string            `json:"remoteUrl,omitempty"`
	Username           string            `json:"username,omitempty"`
	Password           string            `json:"password,omitempty"` // Reused for MAC address on Stalker
	EPGURL             string            `json:"epgUrl,omitempty"`
	URLTvgs            []string          `json:"urlTvgs,omitempty"`
	Catchup            string            `json:"catchup,omitempty"`
	CatchupSource      string            `json:"catchupSource,omitempty"`
	Headers            map[string]string `json:"headers,omitempty"`
	MetaData           map[string]string `json:"metaData,omitempty"`
	ExtraInfo          string            `json:"extraInfo,omitempty"`
	Channels           []Channel         `json:"channels,omitempty"`
	CategoryList       []string          `json:"categoryList,omitempty"`
	CategoryMap        map[string]int    `json:"categoryMap,omitempty"` // category -> index/count cache (APTV Ch. 3.2)
	BanCategoryList    []string          `json:"banCategoryList,omitempty"`
	SelectedCategory   string            `json:"selectedCategory,omitempty"`
	ChannelCount       int               `json:"channelCount"`
	Seq                int               `json:"seq"`
	RefreshInterval    int               `json:"refreshInterval"`
	AutoRefresh        bool              `json:"autoRefresh"`
	AutoRefreshPreview bool              `json:"autoRefreshPreview"`
	NoPreview          bool              `json:"noPreview"`
	HideDelay          bool              `json:"hideDelay"`
	Archive            bool              `json:"archive"`
	Invalid            bool              `json:"invalid"`
	ExpDate            string            `json:"expDate,omitempty"`
	LastPlay           Channel           `json:"lastPlay,omitempty"` // last channel played in this config (APTV Ch. 3.2)
	MergeSourceIDs     []string          `json:"mergeSourceIds,omitempty"`
	ProxyID            string            `json:"proxyId,omitempty"`
	Selected           bool              `json:"selected"`
	Rev                int64             `json:"-"`
	CreatedAt          time.Time         `json:"createdAt"`
	UpdatedAt          time.Time         `json:"updatedAt"`
}

// DisplayTitle returns the config title or "无标题".
func (c *Config) DisplayTitle() string {
	if c == nil || strings.TrimSpace(c.Title) == "" {
		return DefaultUntitledChannel
	}
	return strings.TrimSpace(c.Title)
}

func (c *Config) metaFlag(key string) bool {
	if c == nil || c.MetaData == nil {
		return false
	}
	return c.MetaData[key] == "1"
}

func (c *Config) setMetaFlag(key string, on bool) {
	if c == nil {
		return
	}
	if !on {
		if c.MetaData != nil {
			delete(c.MetaData, key)
		}
		return
	}
	if c.MetaData == nil {
		c.MetaData = make(map[string]string)
	}
	c.MetaData[key] = "1"
}

// HideBuiltinLogo reports whether per-config display disables built-in channel logos.
func (c *Config) HideBuiltinLogo() bool { return c.metaFlag("hide_builtin_logo") }

// SetHideBuiltinLogo toggles per-config built-in logo suppression.
func (c *Config) SetHideBuiltinLogo(v bool) { c.setMetaFlag("hide_builtin_logo", v) }

// HideGroup reports whether per-config display hides group badges on channel cards.
func (c *Config) HideGroup() bool { return c.metaFlag("hide_group") }

// SetHideGroup toggles per-config group badge suppression.
func (c *Config) SetHideGroup(v bool) { c.setMetaFlag("hide_group", v) }

// DirectProxy reports whether this configuration explicitly forces direct connections (bypassing global custom proxy).
func (c *Config) DirectProxy() bool { return c.metaFlag("direct_proxy") }

// SetDirectProxy toggles explicit direct connection mode on this configuration.
func (c *Config) SetDirectProxy(v bool) { c.setMetaFlag("direct_proxy", v) }

// FetchWithHeaders reports whether subscription playlist fetch should also apply the config's custom headers.
func (c *Config) FetchWithHeaders() bool {
	if c == nil || c.MetaData == nil {
		return true
	}
	return c.MetaData["fetch_with_headers"] != "0"
}

// SetFetchWithHeaders stores whether playlist fetch should apply per-config headers.
func (c *Config) SetFetchWithHeaders(v bool) {
	if c == nil {
		return
	}
	if v {
		if c.MetaData != nil {
			delete(c.MetaData, "fetch_with_headers")
		}
		return
	}
	if c.MetaData == nil {
		c.MetaData = make(map[string]string)
	}
	c.MetaData["fetch_with_headers"] = "0"
}

var userMetaDataKeys = []string{"hide_builtin_logo", "hide_group", "direct_proxy", "fetch_with_headers"}

// PreserveUserMetaData merges provider-supplied metadata with user-owned per-config flags
// so subscription imports and refreshes never erase user choices.
func PreserveUserMetaData(providerMeta, existingMeta map[string]string) map[string]string {
	var out map[string]string
	if len(providerMeta) > 0 {
		out = make(map[string]string, len(providerMeta)+len(userMetaDataKeys))
		for k, v := range providerMeta {
			out[k] = v
		}
	}
	if len(existingMeta) > 0 {
		for _, k := range userMetaDataKeys {
			if v, ok := existingMeta[k]; ok && v != "" {
				if out == nil {
					out = make(map[string]string, len(userMetaDataKeys))
				}
				out[k] = v
			}
		}
	}
	return out
}

// MergeCategoriesPreservingExisting retains manually added (including empty) categories in order
// and appends any newly observed group names from channels.
func MergeCategoriesPreservingExisting(existing []string, channels []Channel) []string {
	seen := make(map[string]struct{}, len(existing)+16)
	out := make([]string, 0, len(existing)+8)
	for _, raw := range existing {
		g := strings.TrimSpace(raw)
		if g == "" {
			continue
		}
		if _, ok := seen[g]; ok {
			continue
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	for _, g := range ExtractCategories(channels) {
		if _, ok := seen[g]; ok {
			continue
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	return out
}

// BuildCategoryOrderMap builds a 0-based explicit ordering map from a slice of category names.
func BuildCategoryOrderMap(categories []string) map[string]int {
	if len(categories) == 0 {
		return nil
	}
	m := make(map[string]int, len(categories))
	idx := 0
	for _, raw := range categories {
		cat := strings.TrimSpace(raw)
		if cat == "" {
			continue
		}
		if _, exists := m[cat]; exists {
			continue
		}
		m[cat] = idx
		idx++
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// ApplyCategoryOrder returns a deduplicated copy of categories ordered by orderMap (ascending
// rank) for mapped entries, with any unmapped entries appended in their original order.
func ApplyCategoryOrder(categories []string, orderMap map[string]int) []string {
	if len(categories) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(categories))
	dedup := make([]string, 0, len(categories))
	for _, raw := range categories {
		cat := strings.TrimSpace(raw)
		if cat == "" {
			continue
		}
		if _, ok := seen[cat]; ok {
			continue
		}
		seen[cat] = struct{}{}
		dedup = append(dedup, cat)
	}
	if len(orderMap) == 0 || len(dedup) <= 1 {
		return dedup
	}
	type rankedCat struct {
		name string
		rank int
		orig int
	}
	mapped := make([]rankedCat, 0, len(dedup))
	unmapped := make([]string, 0, len(dedup))
	for i, cat := range dedup {
		if rank, ok := orderMap[cat]; ok {
			mapped = append(mapped, rankedCat{name: cat, rank: rank, orig: i})
		} else {
			unmapped = append(unmapped, cat)
		}
	}
	if len(mapped) == 0 {
		return dedup
	}
	slices.SortFunc(mapped, func(a, b rankedCat) int {
		if a.rank != b.rank {
			if a.rank < b.rank {
				return -1
			}
			return 1
		}
		if a.orig < b.orig {
			return -1
		}
		if a.orig > b.orig {
			return 1
		}
		return 0
	})
	out := make([]string, 0, len(dedup))
	for _, item := range mapped {
		out = append(out, item.name)
	}
	return append(out, unmapped...)
}

// OrderedCategories returns the config's categories ordered according to CategoryMap when set,
// falling back to CategoryList or channel-extracted categories in original order.
func (c *Config) OrderedCategories() []string {
	if c == nil {
		return nil
	}
	base := c.CategoryList
	if len(base) == 0 {
		base = ExtractCategories(c.Channels)
	}
	return ApplyCategoryOrder(base, c.CategoryMap)
}

// NormalizeDefaults ensures required defaults and cached counts are consistent.
// Existing already-normalized channel maps are not written to, allowing worker goroutines
// to share read-only slices of previously normalized channels without data races.
func (c *Config) NormalizeDefaults() {
	if c == nil {
		return
	}
	if c.RefreshInterval <= 0 {
		c.RefreshInterval = DefaultRefreshIntervalMinutes
	}
	if c.Type == "" {
		c.Type = ConfigTypeRemote
	}
	if c.Type == ConfigTypeStalker {
		c.NoPreview = true
	}
	// Two-pass O(N) unique EntryID allocator: reserve all existing unique IDs first,
	// then allocate non-colliding IDs in linear time using per-seed cursors.
	// Clone a channel map before changing its key or entry ID.
	usedIDs := make(map[string]bool, len(c.Channels))
	type pendingEntryID struct {
		index  int
		cloned bool
	}
	var needsID []pendingEntryID
	// Config copies can share the slice as well as its maps. Detach the
	// backing array on the first replacement, keeping normalized lists shared.
	detached := false
	replaceChannel := func(i int, ch Channel) {
		if !detached {
			c.Channels = slices.Clone(c.Channels)
			detached = true
		}
		c.Channels[i] = ch
	}
	for i := range c.Channels {
		// Resolve both identities once: Key() and the stored-key check below need them,
		// and recomputing them per condition doubled map allocations for header-scoped channels.
		ch := c.Channels[i]
		fusion := ch.FusionIdentity()
		hdrIdentity := ch.RequestHeaderIdentity()
		cloned := false
		if storedKey := ch[KeyChannelKey]; strings.TrimSpace(storedKey) == "" || fusion != "" || hdrIdentity != "" {
			if key := ch.keyForIdentities(fusion, hdrIdentity); key != storedKey {
				ch = ch.Clone()
				ch[KeyChannelKey] = key
				replaceChannel(i, ch)
				cloned = true
			}
		}
		rawEID := ch[KeyEntryID]
		eid := strings.TrimSpace(rawEID)
		if eid != "" && !usedIDs[eid] {
			usedIDs[eid] = true
			if rawEID != eid {
				if !cloned {
					ch = ch.Clone()
					replaceChannel(i, ch)
				}
				ch[KeyEntryID] = eid
			}
		} else {
			needsID = append(needsID, pendingEntryID{index: i, cloned: cloned})
		}
	}
	nextSeq := make(map[string]int)
	for _, pending := range needsID {
		ch := c.Channels[pending.index]
		candidate := allocateEntryID(ch.EntryIdentitySeed(), nextSeq, usedIDs)
		usedIDs[candidate] = true
		if !pending.cloned {
			ch = ch.Clone()
			replaceChannel(pending.index, ch)
		}
		ch[KeyEntryID] = candidate
	}
	c.ChannelCount = len(c.Channels)
	if len(c.CategoryList) == 0 && len(c.Channels) > 0 {
		c.CategoryList = ExtractCategories(c.Channels)
	} else if len(c.CategoryList) > 1 {
		seenCats := make(map[string]struct{}, len(c.CategoryList))
		hasDup := false
		for _, cat := range c.CategoryList {
			if _, ok := seenCats[cat]; ok {
				hasDup = true
				break
			}
			seenCats[cat] = struct{}{}
		}
		if hasDup {
			dedup := make([]string, 0, len(c.CategoryList))
			clear(seenCats)
			for _, cat := range c.CategoryList {
				if _, ok := seenCats[cat]; ok {
					continue
				}
				seenCats[cat] = struct{}{}
				dedup = append(dedup, cat)
			}
			c.CategoryList = dedup
		}
	}
	if len(c.CategoryMap) > 0 && len(c.CategoryList) > 1 {
		c.CategoryList = ApplyCategoryOrder(c.CategoryList, c.CategoryMap)
	}
	now := time.Now()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now
	}
}

// ExtractCategories builds a deduplicated ordered list of categories from channels.
func ExtractCategories(channels []Channel) []string {
	seen := make(map[string]struct{}, 16)
	var out []string
	for _, ch := range channels {
		g := ch.Group()
		if _, ok := seen[g]; ok {
			continue
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	return out
}

// Favorite stores a standalone snapshot of a favorited channel.
type Favorite struct {
	Key       string    `json:"key"`
	Channel   Channel   `json:"channel"`
	Seq       int       `json:"seq"`
	CreatedAt time.Time `json:"createdAt"`
}

// PlaylistResult is the unified output of every parser and source provider (1-5).
type PlaylistResult struct {
	Channels      []Channel
	Categories    []string
	URLTvgs       []string
	Catchup       string
	CatchupSource string
	ExpDate       string
	ExtraInfo     string
	MetaData      map[string]string
}

// ErrorKind categorizes source fetch & parse failures for actionable UI feedback.
type ErrorKind string

const (
	ErrKindNetwork        ErrorKind = "network"
	ErrKindHTTPStatus     ErrorKind = "http_status"
	ErrKindInvalidContent ErrorKind = "invalid_content"
	ErrKindZeroChannels   ErrorKind = "zero_channels"
	ErrKindAuth           ErrorKind = "auth"
	ErrKindExpired        ErrorKind = "expired"
	ErrKindDisabled       ErrorKind = "disabled"
	ErrKindValidation     ErrorKind = "validation"
)

// SourceError is a structured error with stage and user-facing Chinese guidance.
type SourceError struct {
	Kind       ErrorKind
	Stage      string
	StatusCode int
	Detail     string
	Err        error
}

func (e *SourceError) Error() string {
	if e == nil {
		return ""
	}
	prefix := ""
	if e.Stage != "" {
		prefix = "[" + e.Stage + "] "
	}
	if e.Detail != "" {
		return prefix + e.Detail
	}
	switch e.Kind {
	case ErrKindNetwork:
		return prefix + "网络不可达，请检查网络连接或代理设置"
	case ErrKindHTTPStatus:
		return fmt.Sprintf("%s服务器返回异常状态码 HTTP %d", prefix, e.StatusCode)
	case ErrKindInvalidContent:
		return prefix + "该地址返回了无效的内容，请检查网络或地址内容"
	case ErrKindZeroChannels:
		return prefix + "播放列表已失效（0 个分组、0 个频道），请检查配置内容或联系直播源提供方"
	case ErrKindAuth:
		return prefix + "认证失败，请检查账号、密码或 MAC 地址"
	case ErrKindExpired:
		return prefix + "账号已过期，请检查订阅有效期"
	case ErrKindDisabled:
		return prefix + "账号已被禁用"
	default:
		if e.Err != nil {
			return prefix + e.Err.Error()
		}
		return prefix + "未知错误"
	}
}

func (e *SourceError) Unwrap() error { return e.Err }
