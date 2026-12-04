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
	if ch == nil {
		return ""
	}
	// The raw http-header text keeps the request parser's ASCII-only padding rules, but the
	// dedicated fields must match the playback resolver (channel_manage.go), which drops a
	// dedicated User-Agent/Referer that is blank under strings.TrimSpace. A field holding only
	// a Unicode space such as NBSP therefore must not override a real in-header User-Agent, or
	// two routes with distinct raw agents would collapse onto one channel key.
	rawHeader := headerIdentityASCIITrim(ch[KeyHTTPHeader])
	ua := strings.TrimSpace(ch[KeyHTTPUserAgent])
	ref := strings.TrimSpace(ch[KeyHTTPReferrer])
	if rawHeader == "" && ua == "" && ref == "" {
		// Fast path: no per-channel header fields at all, so skip the map entirely.
		return ""
	}
	hdrs := make(map[string]string)
	setHeader := func(k, v string) {
		k = strings.ToLower(headerIdentityASCIITrim(k))
		v = headerIdentityASCIITrim(v)
		if k == "" {
			return
		}
		// Every explicit assignment records the effective value, including an empty
		// one. source.ParseCustomHeaders keeps a `Name=`/`Name:` line as a present
		// header with an empty value, and the request pipeline sends that empty header
		// instead of the value it would otherwise inherit from the source, config
		// defaults or the built-in User-Agent. Dropping `Name=` when no earlier value
		// existed made a channel that explicitly clears a header collide with one that
		// inherits it, even though the two requests differ.
		hdrs[k] = v
	}
	if rawHeader != "" {
		if strings.ContainsRune(rawHeader, '\r') {
			rawHeader = headerIdentityNewlineReplacer.Replace(rawHeader)
		}
		for line := range strings.SplitSeq(rawHeader, "\n") {
			line = headerIdentityASCIITrim(line)
			if line == "" {
				continue
			}
			if firstK, firstV, delim, ok := splitHeaderIdentityKV(line, headerIdentityASCIITrim); ok && delim == ':' {
				setHeader(firstK, firstV)
				continue
			}
			var curKey string
			rest := line
			for rest != "" {
				var seg string
				if idx := strings.IndexByte(rest, ';'); idx >= 0 {
					seg = headerIdentityASCIITrim(rest[:idx])
					rest = headerIdentityASCIITrim(rest[idx+1:])
				} else {
					seg = headerIdentityASCIITrim(rest)
					rest = ""
				}
				if seg == "" {
					continue
				}
				k, v, _, ok := splitHeaderIdentityKV(seg, headerIdentityASCIITrim)
				if !ok {
					if curKey != "" {
						// Match m3u.ParseCustomHeaders / visitCustomHeaderLine: a continuation
						// segment always retains its "; " separator, even when the preceding
						// assignment was empty (e.g. "X-Token=;flag" -> "; flag", distinct from
						// "X-Token=flag" -> "flag").
						hdrs[curKey] = hdrs[curKey] + "; " + seg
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
					setHeader(lk, val)
					break
				}
				setHeader(lk, v)
				curKey = lk
			}
		}
	}
	prefix := "hdr:"
	if ua != "" {
		if ch[KeyHTTPUserAgentLiteral] == "1" {
			// A captured literal is a dedicated channel override and needs a
			// distinct fingerprint even when the raw header clears User-Agent.
			hdrs["user-agent"] = ua
			prefix = "hdr-literal-ua:"
		} else if cur, exists := hdrs["user-agent"]; !exists || cur != "" {
			// Keep the existing identity for legacy channels with explicit clears.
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
	if ch == nil {
		return ""
	}
	rawHeader := strings.TrimSpace(ch[KeyHTTPHeader])
	ua := strings.TrimSpace(ch[KeyHTTPUserAgent])
	ref := strings.TrimSpace(ch[KeyHTTPReferrer])
	if rawHeader == "" && ua == "" && ref == "" {
		return ""
	}
	hdrs := make(map[string]string)
	setHeader := func(k, v string, explicitClear bool) {
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k == "" {
			return
		}
		if v == "" {
			if explicitClear {
				hdrs[k] = ""
				return
			}
			if _, exists := hdrs[k]; exists || k == "user-agent" {
				hdrs[k] = ""
			}
			return
		}
		hdrs[k] = v
	}
	if rawHeader != "" {
		if strings.ContainsRune(rawHeader, '\r') {
			rawHeader = headerIdentityNewlineReplacer.Replace(rawHeader)
		}
		for line := range strings.SplitSeq(rawHeader, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if firstK, firstV, delim, ok := splitHeaderIdentityKV(line, strings.TrimSpace); ok && delim == ':' {
				setHeader(firstK, firstV, true)
				continue
			}
			var curKey string
			rest := line
			for rest != "" {
				var seg string
				if idx := strings.IndexByte(rest, ';'); idx >= 0 {
					seg = strings.TrimSpace(rest[:idx])
					rest = strings.TrimSpace(rest[idx+1:])
				} else {
					seg = strings.TrimSpace(rest)
					rest = ""
				}
				if seg == "" {
					continue
				}
				k, v, delim, ok := splitHeaderIdentityKV(seg, strings.TrimSpace)
				if !ok {
					if curKey != "" {
						if prev := hdrs[curKey]; prev != "" {
							hdrs[curKey] = prev + "; " + seg
						} else {
							hdrs[curKey] = seg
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
	}
	if ua != "" {
		// This build never let http-user-agent override an explicit empty in-header
		// User-Agent, only an absent or non-empty one.
		if cur, exists := hdrs["user-agent"]; !exists || cur != "" {
			hdrs["user-agent"] = ua
		}
	}
	if ref != "" {
		hdrs["referer"] = ref
	}
	if len(hdrs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(hdrs))
	for k := range hdrs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString("hdr:")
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

// Key returns the deduplication key for the channel name and stream identity.
func (ch Channel) Key() string {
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
	input := append(scratch[:0], strings.ToLower(ch.Name())...)
	input = append(input, 0)
	input = append(input, identity...)
	if reqHdrs != "" {
		input = append(input, 0)
		input = append(input, reqHdrs...)
	}
	sum := sha1.Sum(input)
	var key [16]byte
	hex.Encode(key[:], sum[:8])
	return string(key[:])
}

// EnsureKey populates KeyChannelKey and refreshes legacy split Fusion and header-scoped keys.
func (ch Channel) EnsureKey() {
	if ch == nil {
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
