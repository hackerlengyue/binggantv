package source

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
)

// isPlayableMergeRoute reports whether a route can actually play: a supported primary URL,
// a Stalker command resolved at play time, or a complete split Fusion pair whose video and
// audio arrive as two separate streams (those routes legitimately have an empty URL).
func isPlayableMergeRoute(ch model.Channel) bool {
	if m3u.IsSupportedStreamURL(ch.URL()) {
		return true
	}
	if strings.TrimSpace(ch[model.KeyStalkerCmd]) != "" {
		return true
	}
	return isSplitFusionRoute(ch)
}

func isSplitFusionRoute(ch model.Channel) bool {
	if strings.TrimSpace(ch[model.KeyIsFusion]) != "1" {
		return false
	}
	return m3u.IsSupportedStreamURL(ch[model.KeyFusionVideo]) && m3u.IsSupportedStreamURL(ch[model.KeyFusionAudio])
}

// stripNonHTTPChannelLogo drops artwork that is not a network image: file URLs,
// bare POSIX paths, Windows drive paths, UNC shares, and other schemes cannot
// survive into a merged snapshot or a remote batch add.
func stripNonHTTPChannelLogo(ch model.Channel) {
	if logo := ch[model.KeyTvgLogo]; logo != "" && !m3u.IsValidHTTPURL(logo) {
		delete(ch, model.KeyTvgLogo)
	}
}

// SnapshotChannelWithSource materializes source-config headers, proxy/direct policy,
// catchup defaults, and provider context onto both the primary channel and every alternate route
// (SubChannels) so standalone snapshots like Favorites and Recently Played enforce identical policy.
func SnapshotChannelWithSource(ch model.Channel, src *model.Config) model.Channel {
	return SnapshotChannelWithContext(ch, src, NewMergeSourceContext(src))
}

// SnapshotChannelWithContext is the hoisted-context variant of SnapshotChannelWithSource so
// callers iterating over large channel lists can precompute MergeSourceContext once per config.
func SnapshotChannelWithContext(ch model.Channel, cfg *model.Config, sctx *MergeSourceContext) model.Channel {
	if sctx == nil {
		sctx = NewMergeSourceContext(cfg)
	}
	snapshot := func(ch model.Channel) model.Channel {
		cp := materializeSourceContext(ch, cfg, *sctx)
		if strings.TrimSpace(cp[model.KeyStalkerCmd]) != "" {
			cp.RecomputeKey()
		}
		return cp
	}
	cp := snapshot(ch.Clone())
	if ch[model.KeySubChannels] != "" {
		if subs := ch.SubChannels(); len(subs) > 0 {
			for i, sub := range subs {
				subs[i] = snapshot(sub)
			}
			cp.SetSubChannels(subs)
		}
	}
	return cp
}

// SnapshotChannelInPlaceWithContext mutates ch in place with source context materialized,
// matching SnapshotChannelWithContext without cloning the primary channel map. Callers must
// own ch exclusively (e.g. a scratch channel map decoded during a read-only scan).
func SnapshotChannelInPlaceWithContext(ch model.Channel, cfg *model.Config, sctx *MergeSourceContext) model.Channel {
	if sctx == nil {
		sctx = NewMergeSourceContext(cfg)
	}
	snapshot := func(route model.Channel) model.Channel {
		cp := materializeSourceContext(route, cfg, *sctx)
		if strings.TrimSpace(cp[model.KeyStalkerCmd]) != "" {
			cp.RecomputeKey()
		}
		return cp
	}
	cp := snapshot(ch)
	if cp[model.KeySubChannels] != "" {
		if subs := cp.SubChannels(); len(subs) > 0 {
			for i, sub := range subs {
				subs[i] = snapshot(sub)
			}
			cp.SetSubChannels(subs)
		}
	}
	return cp
}

// ForEachMaterializedRouteHeaders invokes fn for ch and each alternate route in SubChannels
// with its source-materialized (httpHeader, httpUA, httpRef) without cloning ch or
// re-marshaling SubChannels.
func ForEachMaterializedRouteHeaders(ch model.Channel, cfg *model.Config, sctx *MergeSourceContext, fn func(route model.Channel, httpHeader, httpUA, httpRef string)) {
	if len(ch) == 0 {
		return
	}
	if sctx == nil {
		sctx = NewMergeSourceContext(cfg)
	}
	h, ua, ref := materializedRouteHeadersWithContext(ch, cfg, *sctx)
	fn(ch, h, ua, ref)
	if ch[model.KeySubChannels] != "" {
		for _, sub := range ch.SubChannels() {
			if len(sub) == 0 {
				continue
			}
			sh, sua, sref := materializedRouteHeadersWithContext(sub, cfg, *sctx)
			fn(sub, sh, sua, sref)
		}
	}
}

func materializedRouteHeadersWithContext(ch model.Channel, src *model.Config, sctx MergeSourceContext) (httpHeader, httpUA, httpRef string) {
	if ch == nil {
		return "", "", ""
	}
	httpHeader = ch[model.KeyHTTPHeader]
	httpUA = ch[model.KeyHTTPUserAgent]
	httpRef = ch[model.KeyHTTPReferrer]
	if src != nil && !IsDetachedSourceSnapshot(src, ch) {
		if sctx.prep != nil {
			applyPrep := sctx.prep
			if src.Type == model.ConfigTypeStalker && strings.TrimSpace(ch[model.KeyStalkerCmd]) == "" {
				if sctx.safePrep != sctx.prep && (sctx.stalkerPortalOrigin == "" || !allRouteTargetsMatchOrigin(ch, sctx.stalkerPortalOrigin)) {
					applyPrep = sctx.safePrep
				}
			}
			if applyPrep != nil {
				httpHeader, httpUA, httpRef = computeMergedHeaders(httpHeader, httpUA, httpRef, applyPrep)
			}
		}
		if src.Type == model.ConfigTypeXtream {
			if sctx.xtreamPortalOrigin == "" || !allRouteTargetsMatchOrigin(ch, sctx.xtreamPortalOrigin) {
				if httpHeader != "" {
					headers := StripCredentialHeaders(ParseCustomHeaders(httpHeader))
					if len(headers) == 0 {
						httpHeader = ""
					} else {
						httpHeader = formatMergeHeaders(headers)
					}
				}
				httpRef = ""
			}
		}
	}
	return httpHeader, httpUA, httpRef
}

// SnapshotChannelKeyWithSource computes the exact same source-materialized channel key as
// SnapshotChannelWithSource(ch, src).RecomputeKey() without cloning ch or unmarshaling/re-marshaling
// KeySubChannels.
func SnapshotChannelKeyWithSource(ch model.Channel, src *model.Config) string {
	return SnapshotChannelKeyWithContext(ch, src, NewMergeSourceContext(src))
}

// SnapshotChannelKeyWithContext computes the exact same source-materialized channel key as
// SnapshotChannelWithContext(ch, cfg, sctx).RecomputeKey() using a precomputed MergeSourceContext.
func SnapshotChannelKeyWithContext(ch model.Channel, cfg *model.Config, sctx *MergeSourceContext) string {
	if sctx == nil {
		sctx = NewMergeSourceContext(cfg)
	}
	return snapshotChannelKeyWithContext(ch, cfg, *sctx)
}

func snapshotChannelKeyWithContext(ch model.Channel, src *model.Config, sctx MergeSourceContext) string {
	var stalkerPortal, stalkerMAC string
	if ch != nil {
		stalkerPortal = ch[model.KeyStalkerPortal]
		stalkerMAC = ch[model.KeyStalkerMAC]
	}
	httpHeader, httpUA, httpRef := materializedRouteHeadersWithContext(ch, src, sctx)
	if src != nil && !IsDetachedSourceSnapshot(src, ch) {
		if src.Type == model.ConfigTypeStalker && strings.TrimSpace(ch[model.KeyStalkerCmd]) != "" {
			if strings.TrimSpace(stalkerPortal) == "" && strings.TrimSpace(src.RemoteURL) != "" {
				stalkerPortal = strings.TrimSpace(src.RemoteURL)
			}
			if strings.TrimSpace(stalkerMAC) == "" && strings.TrimSpace(src.Password) != "" {
				stalkerMAC = strings.TrimSpace(src.Password)
			}
		}
	}
	return ch.KeyWithOverrides(stalkerPortal, stalkerMAC, httpHeader, httpUA, httpRef)
}

// parseXtreamLiveChannelCreds is a zero-allocation fast path equivalent to
// checking DetectURL(rawURL).Kind == URLKindXtreamChannel and returning
// (det.Username, det.Password, true). Unusual URLs (percent-escapes, dot
// segments, IPv6 brackets, userinfo, or get.php queries) fall back to DetectURL.
func parseXtreamLiveChannelCreds(rawURL string) (user, pass string, ok bool) {
	raw := rawURL
	// Fast ASCII trim; fall back if leading/trailing byte is non-ASCII whitespace.
	start, end := 0, len(raw)
	for start < end && (raw[start] == ' ' || raw[start] == '\t' || raw[start] == '\n' || raw[start] == '\r' || raw[start] == '\v' || raw[start] == '\f') {
		start++
	}
	for end > start && (raw[end-1] == ' ' || raw[end-1] == '\t' || raw[end-1] == '\n' || raw[end-1] == '\r' || raw[end-1] == '\v' || raw[end-1] == '\f') {
		end--
	}
	if start < end && (raw[start] >= 0x80 || raw[end-1] >= 0x80) {
		raw = strings.TrimSpace(raw)
	} else {
		raw = raw[start:end]
	}
	var schemeLen int
	switch {
	case len(raw) > 7 &&
		(raw[0]|0x20) == 'h' && (raw[1]|0x20) == 't' && (raw[2]|0x20) == 't' && (raw[3]|0x20) == 'p' &&
		raw[4] == ':' && raw[5] == '/' && raw[6] == '/':
		schemeLen = 7
	case len(raw) > 8 &&
		(raw[0]|0x20) == 'h' && (raw[1]|0x20) == 't' && (raw[2]|0x20) == 't' && (raw[3]|0x20) == 'p' && (raw[4]|0x20) == 's' &&
		raw[5] == ':' && raw[6] == '/' && raw[7] == '/':
		schemeLen = 8
	default:
		return "", "", false
	}
	rest := raw[schemeLen:]
	hasPct := strings.IndexByte(rest, '%') >= 0
	if !hasPct && strings.Index(rest, "/live/") < 0 {
		return "", "", false
	}
	if hasPct {
		if det := DetectURL(raw); det.Kind == URLKindXtreamChannel {
			return det.Username, det.Password, true
		}
		return "", "", false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			if det := DetectURL(raw); det.Kind == URLKindXtreamChannel {
				return det.Username, det.Password, true
			}
			return "", "", false
		}
	}
	slashIdx := -1
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '/' {
			slashIdx = i
			break
		}
		if c == '?' || c == '#' {
			return "", "", false
		}
		if c == '@' || c == '[' || c == ']' || c == ' ' {
			if det := DetectURL(raw); det.Kind == URLKindXtreamChannel {
				return det.Username, det.Password, true
			}
			return "", "", false
		}
	}
	if slashIdx <= 0 {
		return "", "", false
	}
	auth := rest[:slashIdx]
	if colon := strings.IndexByte(auth, ':'); colon >= 0 {
		for i := colon + 1; i < len(auth); i++ {
			if auth[i] < '0' || auth[i] > '9' {
				if det := DetectURL(raw); det.Kind == URLKindXtreamChannel {
					return det.Username, det.Password, true
				}
				return "", "", false
			}
		}
	}
	urlPath := rest[slashIdx:]
	hasQuery := false
	for i := 0; i < len(urlPath); i++ {
		if urlPath[i] == '?' {
			hasQuery = true
			urlPath = urlPath[:i]
			break
		}
		if urlPath[i] == '#' {
			urlPath = urlPath[:i]
			break
		}
	}
	if (len(urlPath) > 1 && urlPath[len(urlPath)-1] == '/') || strings.Contains(urlPath, "//") || strings.Contains(urlPath, "/.") {
		if det := DetectURL(raw); det.Kind == URLKindXtreamChannel {
			return det.Username, det.Password, true
		}
		return "", "", false
	}
	s3 := strings.LastIndexByte(urlPath, '/')
	if s3 <= 0 || s3 == len(urlPath)-1 {
		return "", "", false
	}
	stream := urlPath[s3+1:]
	if hasQuery && strings.EqualFold(stream, "get.php") {
		if det := DetectURL(raw); det.Kind == URLKindXtreamChannel {
			return det.Username, det.Password, true
		}
		return "", "", false
	}
	s2 := strings.LastIndexByte(urlPath[:s3], '/')
	if s2 <= 0 || s2+1 == s3 {
		return "", "", false
	}
	s1 := strings.LastIndexByte(urlPath[:s2], '/')
	if s1 < 0 || s1+1 == s2 {
		return "", "", false
	}
	if !strings.HasSuffix(urlPath[:s1+1], "/live/") {
		return "", "", false
	}
	return urlPath[s1+1 : s2], urlPath[s2+1 : s3], true
}

// IsDetachedSourceSnapshot reports whether ch carries Stalker or Xtream identity
// that belongs to a different source type or account. Detached routes use their
// own request context, including when stored in Favorites or Recently Played.
func IsDetachedSourceSnapshot(src *model.Config, ch model.Channel) bool {
	if src == nil || ch == nil {
		return false
	}
	// Fast pigeonhole path for minimal {name, url} channels: when len(ch) == 2 and
	// both KeyName and KeyURL are present, no Stalker/Xtream/StreamID key can exist.
	if len(ch) == 2 {
		if _, ok1 := ch[model.KeyName]; ok1 {
			if rawURL, ok2 := ch[model.KeyURL]; ok2 {
				if src.Type == model.ConfigTypeMerge || src.Type == model.ConfigTypeStalker {
					_, _, isXtream := parseXtreamLiveChannelCreds(rawURL)
					return isXtream
				}
				if src.Type == model.ConfigTypeXtream {
					if u, p, isXtream := parseXtreamLiveChannelCreds(rawURL); isXtream {
						return u != strings.TrimSpace(src.Username) || p != strings.TrimSpace(src.Password)
					}
				}
				return false
			}
		}
	}
	stalker := ch[model.KeyStalkerCmd] != "" || ch[model.KeyStalkerPortal] != "" || ch[model.KeyStalkerMAC] != ""
	if src.Type != model.ConfigTypeStalker && stalker {
		return true
	}
	chSrv := strings.TrimSpace(ch[model.KeyXtreamServer])
	chUser := strings.TrimSpace(ch[model.KeyXtreamUser])
	chPass := strings.TrimSpace(ch[model.KeyXtreamPass])
	xIdentity := chSrv != "" || chUser != "" || chPass != ""
	if src.Type != model.ConfigTypeXtream && (xIdentity || (!stalker && strings.TrimSpace(ch[model.KeyStreamID]) != "")) {
		return true
	}
	if !stalker && (src.Type == model.ConfigTypeMerge || src.Type == model.ConfigTypeStalker) {
		if _, _, isXtream := parseXtreamLiveChannelCreds(ch.URL()); isXtream {
			return true
		}
	}
	if src.Type == model.ConfigTypeStalker {
		if chPortal := strings.TrimSpace(ch[model.KeyStalkerPortal]); chPortal != "" && chPortal != strings.TrimSpace(src.RemoteURL) {
			return true
		}
		// Compare canonical MAC spellings: a config saved as "00-1A-79-11-22-33" still
		// names the same device as the channel's "00:1A:79:11:22:33".
		if chMAC := strings.TrimSpace(ch[model.KeyStalkerMAC]); chMAC != "" &&
			normalizeMAC(chMAC) != normalizeMAC(src.Password) {
			return true
		}
	}
	if src.Type == model.ConfigTypeXtream {
		if chSrv != "" && chSrv != strings.TrimSpace(src.RemoteURL) {
			return true
		}
		if chUser != "" && chUser != strings.TrimSpace(src.Username) {
			return true
		}
		if chPass != "" && chPass != strings.TrimSpace(src.Password) {
			return true
		}
		if !xIdentity {
			// Xtream server_info can advertise a different host or port for media URLs.
			if u, p, isXtream := parseXtreamLiveChannelCreds(ch.URL()); isXtream {
				return u != strings.TrimSpace(src.Username) || p != strings.TrimSpace(src.Password)
			}
		}
	}
	return false
}

// mergeSourceHeaders is the per-source normalized header template. BuildMergeResult computes
// it once per config member so materializing thousands of channels does not re-parse and
// re-sort the same playlist headers for every channel.
type mergeSourceHeaders struct {
	userAgent      string
	referer        string
	clearUserAgent bool
	clearReferer   bool
	headers        map[string]string
	formatted      string
}

func newMergeSourceHeaders(src *model.Config) *mergeSourceHeaders {
	if src == nil || len(src.Headers) == 0 {
		return nil
	}
	prep := &mergeSourceHeaders{headers: make(map[string]string, len(src.Headers))}
	// Sorted application mirrors ApplyHeaders: case-insensitive duplicates ("User-Agent" and
	// "user-agent") otherwise resolve differently on each call because Go randomizes map order.
	keys := make([]string, 0, len(src.Headers))
	for k := range src.Headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, rawKey := range keys {
		k := strings.TrimSpace(rawKey)
		v := strings.TrimSpace(src.Headers[rawKey])
		if k == "" {
			continue
		}
		for existing := range prep.headers {
			if strings.EqualFold(existing, k) {
				delete(prep.headers, existing)
				break
			}
		}
		prep.headers[k] = v
	}
	for k, v := range prep.headers {
		switch {
		case strings.EqualFold(k, "User-Agent"):
			// An empty source value is an explicit clear, not a header to emit:
			// remember it so each channel can inherit the clear only when it has
			// no User-Agent of its own.
			if v == "" {
				prep.clearUserAgent = true
			} else {
				prep.userAgent = v
			}
			delete(prep.headers, k)
		case strings.EqualFold(k, "Referer"):
			if v == "" {
				prep.clearReferer = true
			} else {
				prep.referer = v
			}
			delete(prep.headers, k)
		}
	}
	prep.formatted = formatMergeHeaders(prep.headers)
	return prep
}

// MergeSourceContext caches per-source normalized headers and canonical portal origins
// so materializing thousands of channels never recomputes them inside the channel loop.
type MergeSourceContext struct {
	prep                *mergeSourceHeaders
	safePrep            *mergeSourceHeaders
	stalkerPortalOrigin string
	xtreamPortalOrigin  string
}

// NewMergeSourceContext precomputes normalized headers and canonical portal origins once
// for cfg so callers can reuse it across large channel loops via SnapshotChannelWithContext
// and SnapshotChannelKeyWithContext.
func NewMergeSourceContext(cfg *model.Config) *MergeSourceContext {
	sctx := newMergeSourceContext(cfg)
	return &sctx
}

func newMergeSourceContext(src *model.Config) MergeSourceContext {
	if src == nil {
		return MergeSourceContext{}
	}
	prep := newMergeSourceHeaders(src)
	sctx := MergeSourceContext{prep: prep}
	switch src.Type {
	case model.ConfigTypeStalker:
		sctx.stalkerPortalOrigin = CanonicalOrigin(stalkerConfigPortalURL(src))
		if prep != nil {
			sctx.safePrep = safeOnlyMergeSourceHeaders(prep)
		}
	case model.ConfigTypeXtream:
		sctx.xtreamPortalOrigin = CanonicalOrigin(src.RemoteURL)
	}
	return sctx
}

// computeMergedHeaders merges prep under a channel's own http-header, http-user-agent,
// and http-referrer without mutating any Channel map.
func computeMergedHeaders(raw, ua, ref string, prep *mergeSourceHeaders) (outHeader, outUA, outRef string) {
	outHeader, outUA, outRef = raw, ua, ref
	var chHdrs map[string]string
	if raw != "" {
		chHdrs = ParseCustomHeaders(raw)
	}
	// Presence alone marks an override, including an explicit empty-value clear.
	chHasHeader := func(name string) bool {
		for k := range chHdrs {
			if strings.EqualFold(k, name) {
				return true
			}
		}
		return false
	}
	// Never copy config User-Agent/Referer into the dedicated keys when the channel already
	// overrides them in http-header (the dedicated keys have higher precedence).
	if prep.userAgent != "" && strings.TrimSpace(outUA) == "" && !chHasHeader("User-Agent") {
		outUA = prep.userAgent
	}
	if prep.referer != "" && strings.TrimSpace(outRef) == "" && !chHasHeader("Referer") {
		outRef = prep.referer
	}
	// A source-level clear is inherited only by channels that carry no User-Agent/Referer
	// of their own; a channel's dedicated key or http-header entry always wins.
	needClearUA := prep.clearUserAgent && strings.TrimSpace(outUA) == "" && !chHasHeader("User-Agent")
	needClearRef := prep.clearReferer && strings.TrimSpace(outRef) == "" && !chHasHeader("Referer")
	if len(chHdrs) == 0 && !needClearUA && !needClearRef {
		if prep.formatted != "" {
			outHeader = prep.formatted
		}
		return outHeader, outUA, outRef
	}
	merged := make(map[string]string, len(prep.headers)+len(chHdrs)+2)
	deleteCI := func(name string) {
		if name == "" {
			return
		}
		for existing := range merged {
			if strings.EqualFold(existing, name) {
				delete(merged, existing)
			}
		}
	}
	setCI := func(k, v string) {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			return
		}
		// An explicit clear ("Cookie:") removes every case-insensitive match and is kept as an
		// empty-value entry so the serialized header block still carries the clear.
		deleteCI(k)
		merged[k] = v
	}
	for k, v := range prep.headers {
		setCI(k, v)
	}
	if needClearUA {
		setCI("User-Agent", "")
	}
	if needClearRef {
		setCI("Referer", "")
	}
	for k, v := range chHdrs {
		setCI(k, v)
		if v == "" {
			switch {
			case strings.EqualFold(k, "User-Agent"):
				outUA = ""
			case strings.EqualFold(k, "Referer"):
				outRef = ""
			}
		}
	}
	if len(merged) == 0 {
		return outHeader, outUA, outRef
	}
	outHeader = formatMergeHeaders(merged)
	return outHeader, outUA, outRef
}

// applyMergeSourceHeaders merges the source's normalized headers under any channel-level
// overrides. It is the per-channel half of the precomputed template above.
//
// RFC 9110 "Name:" with no value is an explicit clear: it suppresses the header a channel
// would otherwise inherit from the source config (or from the global defaults downstream),
// so a clear must both stop the dedicated userAgent/referer keys from being populated and
// survive serialization as a bare "Name:" line.
func applyMergeSourceHeaders(cp model.Channel, prep *mergeSourceHeaders) {
	origRaw := cp[model.KeyHTTPHeader]
	origUA := cp[model.KeyHTTPUserAgent]
	origRef := cp[model.KeyHTTPReferrer]
	newRaw, newUA, newRef := computeMergedHeaders(origRaw, origUA, origRef, prep)
	if newUA != origUA {
		if newUA == "" {
			delete(cp, model.KeyHTTPUserAgent)
		} else {
			cp[model.KeyHTTPUserAgent] = newUA
		}
	}
	if newRef != origRef {
		if newRef == "" {
			delete(cp, model.KeyHTTPReferrer)
		} else {
			cp[model.KeyHTTPReferrer] = newRef
		}
	}
	if newRaw != origRaw {
		cp[model.KeyHTTPHeader] = newRaw
	}
}

func formatMergeHeaders(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	type headerKV struct {
		key   string
		lower string
		val   string
	}
	var scratch [8]headerKV
	items := scratch[:0]
	size := -1
	for k, v := range headers {
		items = append(items, headerKV{key: k, lower: strings.ToLower(k), val: v})
		size += len(k) + 2 // ':' + '\n'
		if v != "" {
			size += 1 + len(v) // ' ' + v
		}
	}
	slices.SortFunc(items, func(a, b headerKV) int {
		return strings.Compare(a.lower, b.lower)
	})
	var b strings.Builder
	b.Grow(size)
	for i, it := range items {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(it.key)
		if it.val != "" {
			b.WriteString(": ")
			b.WriteString(it.val)
		} else {
			// Bare "Name:" is the RFC 9110 explicit clear spelling.
			b.WriteByte(':')
		}
	}
	return b.String()
}

// stripMaterializedPortalCredentials removes origin-scoped headers from a
// materialized Xtream route whose stream URL left the portal origin. The
// dedicated Referer is cleared with the header block because it is just as
// origin-bound; cross-origin-safe fields (User-Agent, Accept, Range, ...) stay.
func stripMaterializedPortalCredentials(cp model.Channel) {
	if raw := cp[model.KeyHTTPHeader]; raw != "" {
		headers := StripCredentialHeaders(ParseCustomHeaders(raw))
		if len(headers) == 0 {
			delete(cp, model.KeyHTTPHeader)
		} else {
			cp[model.KeyHTTPHeader] = formatMergeHeaders(headers)
		}
	}
	delete(cp, model.KeyHTTPReferrer)
}

// safeOnlyMergeSourceHeaders returns a copy of prep with portal-scoped
// credentials (Authorization, Cookie, Referer, API keys, etc.) removed so
// cross-origin direct routes inside a Stalker config still inherit safe headers
// like User-Agent and Accept without leaking portal secrets or overriding
// explicit per-channel headers.
func safeOnlyMergeSourceHeaders(prep *mergeSourceHeaders) *mergeSourceHeaders {
	if prep == nil {
		return nil
	}
	safeHdrs := StripCredentialHeaders(prep.headers)
	safe := &mergeSourceHeaders{
		userAgent:      prep.userAgent,
		clearUserAgent: prep.clearUserAgent,
		headers:        safeHdrs,
		formatted:      formatMergeHeaders(safeHdrs),
	}
	if safe.userAgent == "" && !safe.clearUserAgent && len(safe.headers) == 0 {
		return nil
	}
	if prep.referer == "" && !prep.clearReferer && len(safeHdrs) == len(prep.headers) {
		return prep
	}
	return safe
}

// allRouteTargetsMatchOrigin reports whether cp has at least one playback URL
// (primary URL, fusion video, or fusion audio) and every populated target shares
// portalOrigin.
func allRouteTargetsMatchOrigin(cp model.Channel, portalOrigin string) bool {
	if portalOrigin == "" || cp == nil {
		return false
	}
	hasTarget := false
	check := func(raw string) bool {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return true
		}
		hasTarget = true
		return CanonicalOrigin(raw) == portalOrigin
	}
	return check(cp[model.KeyFusionVideo]) && check(cp.URL()) && check(cp[model.KeyFusionAudio]) && hasTarget
}

// stalkerConfigPortalURL returns the Stalker portal address configured on src,
// falling back to MetaData["endpoint"] when RemoteURL is empty.
func stalkerConfigPortalURL(src *model.Config) string {
	if src == nil || src.Type != model.ConfigTypeStalker {
		return ""
	}
	if p := strings.TrimSpace(src.RemoteURL); p != "" {
		return p
	}
	if src.MetaData != nil {
		return strings.TrimSpace(src.MetaData["endpoint"])
	}
	return ""
}

// materializeSourceContextWithHeaders mutates a route owned by its caller.
func materializeSourceContextWithHeaders(cp model.Channel, src *model.Config, prep *mergeSourceHeaders) model.Channel {
	sctx := MergeSourceContext{prep: prep}
	if src != nil {
		switch src.Type {
		case model.ConfigTypeStalker:
			sctx.stalkerPortalOrigin = CanonicalOrigin(stalkerConfigPortalURL(src))
			if prep != nil {
				sctx.safePrep = safeOnlyMergeSourceHeaders(prep)
			}
		case model.ConfigTypeXtream:
			sctx.xtreamPortalOrigin = CanonicalOrigin(src.RemoteURL)
		}
	}
	return materializeSourceContext(cp, src, sctx)
}

// materializeSourceContext mutates a route owned by its caller using precomputed source context.
func materializeSourceContext(cp model.Channel, src *model.Config, sctx MergeSourceContext) model.Channel {
	if cp == nil {
		cp = model.Channel{}
	}
	if src == nil || IsDetachedSourceSnapshot(src, cp) {
		return cp
	}
	materializeCatchupDefaults(cp, src)
	if sctx.prep != nil {
		applyPrep := sctx.prep
		if src.Type == model.ConfigTypeStalker && strings.TrimSpace(cp[model.KeyStalkerCmd]) == "" {
			if sctx.safePrep != sctx.prep && (sctx.stalkerPortalOrigin == "" || !allRouteTargetsMatchOrigin(cp, sctx.stalkerPortalOrigin)) {
				applyPrep = sctx.safePrep
			}
		}
		if applyPrep != nil {
			applyMergeSourceHeaders(cp, applyPrep)
		}
	}
	// An Xtream portal's credential headers and Referer are scoped to the
	// portal origin. A materialized route pointing anywhere else (including a
	// non-HTTP scheme or a cross-origin Fusion stream, whose CanonicalOrigin
	// differs or is empty) must not carry them: playback would replay the
	// portal's Authorization/Cookie/token fields or Referer to a third-party
	// direct source. A match requires both origins to be known: two empty
	// origins say nothing, so an empty or malformed RemoteURL must fail safe
	// and strip.
	if src.Type == model.ConfigTypeXtream {
		if sctx.xtreamPortalOrigin == "" || !allRouteTargetsMatchOrigin(cp, sctx.xtreamPortalOrigin) {
			stripMaterializedPortalCredentials(cp)
		}
	}
	if strings.TrimSpace(cp[model.KeyHTTPProxy]) == "" &&
		strings.TrimSpace(cp[model.KeySOCKS5Proxy]) == "" &&
		strings.TrimSpace(cp[model.KeySourceProxyID]) == "" &&
		strings.TrimSpace(cp[model.KeySourceDirectProxy]) == "" {
		if src.DirectProxy() {
			cp[model.KeySourceDirectProxy] = "1"
		} else if strings.TrimSpace(src.ProxyID) != "" {
			cp[model.KeySourceProxyID] = strings.TrimSpace(src.ProxyID)
		}
	}
	if src.Type == model.ConfigTypeStalker && strings.TrimSpace(cp[model.KeyStalkerCmd]) != "" {
		if strings.TrimSpace(cp[model.KeyStalkerPortal]) == "" && strings.TrimSpace(src.RemoteURL) != "" {
			cp[model.KeyStalkerPortal] = strings.TrimSpace(src.RemoteURL)
		}
		if strings.TrimSpace(cp[model.KeyStalkerMAC]) == "" && strings.TrimSpace(src.Password) != "" {
			cp[model.KeyStalkerMAC] = strings.TrimSpace(src.Password)
		}
		if strings.TrimSpace(cp[model.KeyStalkerEndpt]) == "" && src.MetaData != nil {
			if ep := strings.TrimSpace(src.MetaData["endpoint"]); ep != "" {
				cp[model.KeyStalkerEndpt] = ep
			}
		}
	}
	if src.Type == model.ConfigTypeXtream {
		if strings.TrimSpace(cp[model.KeyXtreamServer]) == "" && strings.TrimSpace(src.RemoteURL) != "" {
			cp[model.KeyXtreamServer] = strings.TrimSpace(src.RemoteURL)
		}
		if strings.TrimSpace(cp[model.KeyXtreamUser]) == "" && strings.TrimSpace(src.Username) != "" {
			cp[model.KeyXtreamUser] = strings.TrimSpace(src.Username)
		}
		if strings.TrimSpace(cp[model.KeyXtreamPass]) == "" && strings.TrimSpace(src.Password) != "" {
			cp[model.KeyXtreamPass] = strings.TrimSpace(src.Password)
		}
		if strings.TrimSpace(cp[model.KeyXtreamTimezone]) == "" && src.MetaData != nil {
			if tz := strings.TrimSpace(src.MetaData[XtreamTimezoneMetaKey]); tz != "" {
				cp[model.KeyXtreamTimezone] = tz
			}
		}
	}
	return cp
}

// ApplySourceCatchupDefaults adds applicable playlist defaults to an attached route.
func ApplySourceCatchupDefaults(ch model.Channel, src *model.Config) {
	if ch != nil && src != nil && !IsDetachedSourceSnapshot(src, ch) {
		materializeCatchupDefaults(ch, src)
	}
}

func materializeCatchupDefaults(ch model.Channel, src *model.Config) {
	if src.Catchup == "" && src.CatchupSource == "" {
		return
	}
	_, template := ch.CatchupRule(src.Catchup, src.CatchupSource)
	if mode := strings.TrimSpace(src.Catchup); strings.TrimSpace(ch[model.KeyCatchup]) == "" && mode != "" {
		ch[model.KeyCatchup] = mode
	}
	if strings.TrimSpace(ch[model.KeyCatchupSource]) == "" && template != "" {
		ch[model.KeyCatchupSource] = template
	}
}

type routeKey struct {
	url               string
	catchup           string
	catchupSource     string
	httpUserAgent     string
	httpReferrer      string
	httpHeader        string
	httpProxy         string
	socks5Proxy       string
	sourceProxyID     string
	sourceDirectProxy string
	isFusion          string
	fusionVideo       string
	fusionAudio       string
	videoDelay        string
	audioDelay        string
	stalkerCmd        string
	stalkerPortal     string
	stalkerMAC        string
	stalkerEndpt      string
	xtreamServer      string
	xtreamUser        string
	xtreamPass        string
}

func makeRouteKey(ch model.Channel) routeKey {
	return routeKey{
		url:               ch.URL(),
		catchup:           strings.ToLower(strings.TrimSpace(ch[model.KeyCatchup])),
		catchupSource:     strings.TrimSpace(ch[model.KeyCatchupSource]),
		httpUserAgent:     strings.TrimSpace(ch[model.KeyHTTPUserAgent]),
		httpReferrer:      strings.TrimSpace(ch[model.KeyHTTPReferrer]),
		httpHeader:        strings.TrimSpace(ch[model.KeyHTTPHeader]),
		httpProxy:         strings.TrimSpace(ch[model.KeyHTTPProxy]),
		socks5Proxy:       strings.TrimSpace(ch[model.KeySOCKS5Proxy]),
		sourceProxyID:     strings.TrimSpace(ch[model.KeySourceProxyID]),
		sourceDirectProxy: strings.TrimSpace(ch[model.KeySourceDirectProxy]),
		isFusion:          strings.TrimSpace(ch[model.KeyIsFusion]),
		fusionVideo:       strings.TrimSpace(ch[model.KeyFusionVideo]),
		fusionAudio:       strings.TrimSpace(ch[model.KeyFusionAudio]),
		videoDelay:        strings.TrimSpace(ch[model.KeyVideoDelay]),
		audioDelay:        strings.TrimSpace(ch[model.KeyAudioDelay]),
		stalkerCmd:        strings.TrimSpace(ch[model.KeyStalkerCmd]),
		stalkerPortal:     strings.TrimSpace(ch[model.KeyStalkerPortal]),
		stalkerMAC:        strings.TrimSpace(ch[model.KeyStalkerMAC]),
		stalkerEndpt:      strings.TrimSpace(ch[model.KeyStalkerEndpt]),
		xtreamServer:      strings.TrimSpace(ch[model.KeyXtreamServer]),
		xtreamUser:        strings.TrimSpace(ch[model.KeyXtreamUser]),
		xtreamPass:        strings.TrimSpace(ch[model.KeyXtreamPass]),
	}
}

type mergeRouteKey struct {
	playback       routeKey
	tvgID          string
	tvgName        string
	tvgShift       string
	streamID       string
	xtreamTimezone string
	guideSource    string
}

func mergeRouteIdentity(ch model.Channel, guideSource string) mergeRouteKey {
	return mergeRouteKey{
		playback:       makeRouteKey(ch),
		tvgID:          ch.TvgID(),
		tvgName:        ch.TvgName(),
		tvgShift:       strings.TrimSpace(ch[model.KeyTvgShift]),
		streamID:       strings.TrimSpace(ch[model.KeyStreamID]),
		xtreamTimezone: strings.TrimSpace(ch[model.KeyXtreamTimezone]),
		guideSource:    guideSource,
	}
}

// mergeMemberGuideIdentity captures a merge member's effective EPG fetch identity
// (resolved explicit EPGURL and ordered unique resolved URLTvgs, each paired with
// its origin-scoped canonical request headers, plus member proxy/UA policy) so
// routes sharing a playback URL and TVG fields still survive merge deduplication
// when their owning subscriptions supply different guides or fetch the same guide
// URL with different credentials, headers, or proxy transport.
func mergeMemberGuideIdentity(src *model.Config) string {
	if src == nil {
		return ""
	}
	explicit := ResolveConfigEPGURL(src)
	var tvgs []string
	var seen map[string]struct{}
	for _, raw := range src.URLTvgs {
		resolved := resolveConfigGuideURL(src, raw)
		if resolved == "" || resolved == explicit {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(src.URLTvgs))
		}
		if _, ok := seen[resolved]; ok {
			continue
		}
		seen[resolved] = struct{}{}
		tvgs = append(tvgs, resolved)
	}
	if explicit == "" && len(tvgs) == 0 {
		return ""
	}
	var b strings.Builder
	// Member-level proxy transport policy used when querying this member's guides.
	switch {
	case src.DirectProxy():
		writeIdentityField(&b, "direct")
	case strings.TrimSpace(src.ProxyID) != "":
		writeIdentityField(&b, "proxy:"+strings.TrimSpace(src.ProxyID))
	default:
		writeIdentityField(&b, "")
	}
	// Stalker configs skip the global fallback User-Agent in withEffectiveEPGHeaders
	// unless the config sets an explicit User-Agent header.
	if src.Type == model.ConfigTypeStalker && !hasValidConfigHeader(src.Headers, "User-Agent") {
		writeIdentityField(&b, "stalker-no-global-ua")
	} else {
		writeIdentityField(&b, "")
	}
	// Always encode the explicit EPGURL slot first so an explicit EPGURL (which
	// runs before Xtream EPG and keeps credentials when RemoteURL is empty) never
	// collides with an identical URL in URLTvgs.
	writeIdentityField(&b, explicit)
	if explicit != "" {
		writeIdentityField(&b, canonicalMemberGuideHeaders(src, explicit, true))
	} else {
		writeIdentityField(&b, "")
	}
	for _, tvg := range tvgs {
		writeIdentityField(&b, tvg)
		writeIdentityField(&b, canonicalMemberGuideHeaders(src, tvg, false))
	}
	return b.String()
}

func writeIdentityField(b *strings.Builder, s string) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
	b.Write(lenBuf[:])
	b.WriteString(s)
}

func hasValidConfigHeader(headers map[string]string, target string) bool {
	for rawKey, rawVal := range headers {
		k := strings.TrimSpace(rawKey)
		v := strings.TrimSpace(rawVal)
		if k != "" && strings.EqualFold(k, target) && httpguts.ValidHeaderFieldName(k) && httpguts.ValidHeaderFieldValue(v) {
			return true
		}
	}
	return false
}

// canonicalMemberGuideHeaders mirrors epg.BuildSourcePriorityWithMergeMembers's
// origin scoping for member guide requests and returns a canonical fingerprint of
// the headers that will actually be applied when fetching endpoint.
func canonicalMemberGuideHeaders(src *model.Config, endpoint string, explicit bool) string {
	if src == nil || len(src.Headers) == 0 {
		return ""
	}
	headers := src.Headers
	origin := CanonicalOrigin(src.RemoteURL)
	if origin == "" && strings.TrimSpace(src.EPGURL) != "" {
		origin = CanonicalOrigin(src.EPGURL)
	}
	if !(explicit && strings.TrimSpace(src.RemoteURL) == "") && (origin == "" || CanonicalOrigin(endpoint) != origin) {
		headers = StripCredentialHeaders(headers)
	}
	return canonicalEPGHeadersFingerprint(headers)
}

func canonicalEPGHeadersFingerprint(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	rawKeys := make([]string, 0, len(headers))
	for k := range headers {
		rawKeys = append(rawKeys, k)
	}
	slices.Sort(rawKeys)

	var hostVal string
	normalized := make(map[string]string, len(headers))
	for _, rawKey := range rawKeys {
		k := strings.TrimSpace(rawKey)
		v := strings.TrimSpace(headers[rawKey])
		if k == "" || !httpguts.ValidHeaderFieldName(k) || !httpguts.ValidHeaderFieldValue(v) {
			continue
		}
		name := http.CanonicalHeaderKey(k)
		if name == "Host" {
			if v != "" && httpguts.ValidHostHeader(v) {
				hostVal = v
			}
			continue
		}
		if m3u.IsBlockedRequestHeader(name) {
			continue
		}
		normalized[name] = v
	}
	if hostVal == "" && len(normalized) == 0 {
		return ""
	}
	var b strings.Builder
	writeIdentityField(&b, hostVal)
	canonKeys := make([]string, 0, len(normalized))
	for k := range normalized {
		canonKeys = append(canonKeys, k)
	}
	slices.Sort(canonKeys)
	for _, k := range canonKeys {
		writeIdentityField(&b, k)
		writeIdentityField(&b, normalized[k])
	}
	return b.String()
}

// RouteFingerprint identifies routes that share a channel key but differ in playback settings.
func RouteFingerprint(ch model.Channel) string {
	rk := makeRouteKey(ch)
	fields := [...]string{
		rk.url,
		rk.catchup,
		rk.catchupSource,
		rk.httpUserAgent,
		rk.httpReferrer,
		rk.httpHeader,
		rk.httpProxy,
		rk.socks5Proxy,
		rk.sourceProxyID,
		rk.sourceDirectProxy,
		rk.isFusion,
		rk.fusionVideo,
		rk.fusionAudio,
		rk.videoDelay,
		rk.audioDelay,
		rk.stalkerCmd,
		rk.stalkerPortal,
		rk.stalkerMAC,
		rk.stalkerEndpt,
		rk.xtreamServer,
		rk.xtreamUser,
		rk.xtreamPass,
	}
	var scratch [512]byte
	buf := scratch[:0]
	for i, f := range fields {
		if i > 0 {
			buf = append(buf, 0)
		}
		buf = append(buf, f...)
	}
	sum := sha256.Sum256(buf)
	var out [sha256.Size * 2]byte
	hex.Encode(out[:], sum[:])
	return string(out[:])
}

// ResolveConfigEPGURL accepts a guide URL relative to the subscription URL.
func ResolveConfigEPGURL(cfg *model.Config) string {
	if cfg == nil {
		return ""
	}
	return resolveConfigGuideURL(cfg, cfg.EPGURL)
}

func resolveConfigGuideURL(cfg *model.Config, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || cfg == nil {
		return raw
	}
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.IsAbs() {
		return raw
	}
	base, err := url.Parse(strings.TrimSpace(cfg.RemoteURL))
	if err != nil || CanonicalOrigin(base.String()) == "" {
		return raw
	}
	return base.ResolveReference(endpoint).String()
}

// BuildMergeResult merges multiple source configs in click order.
// Channels sharing the same normalized name are combined into primary + sub-channels.
func BuildMergeResult(sources []*model.Config) (*model.PlaylistResult, error) {
	if len(sources) == 0 {
		return nil, &model.SourceError{
			Kind:   model.ErrKindValidation,
			Detail: "请至少选择一个配置进行聚合",
		}
	}

	type mergedEntry struct {
		primary       model.Channel
		primaryGuide  string
		firstSubGuide string
		subs          []model.Channel
		seenRoutes    map[mergeRouteKey]struct{}
	}

	// Use one member as the estimate because channel names may overlap across members.
	channelHint := 0
	for _, src := range sources {
		if src != nil && !src.Archive {
			channelHint = max(channelHint, len(src.Channels))
		}
	}
	channelHint = min(channelHint, 32_768)
	indexByName := make(map[string]int, channelHint)
	entries := make([]mergedEntry, 0, channelHint)
	seenTvgs := make(map[string]struct{})
	var urlTvgs []string
	addGuide := func(tvg string) {
		tvg = strings.TrimSpace(tvg)
		if tvg == "" || len(urlTvgs) == m3u.MaxConfigEPGURLs {
			return
		}
		if _, ok := seenTvgs[tvg]; !ok {
			seenTvgs[tvg] = struct{}{}
			urlTvgs = append(urlTvgs, tvg)
		}
	}

	appendRoute := func(e *mergedEntry, route model.Channel, guideSource string) {
		if len(e.subs) >= m3u.MaxSubChannelsPerChannel {
			return
		}
		if len(e.subs) == 0 {
			url, primaryURL := route.URL(), e.primary.URL()
			// A different URL already distinguishes the routes unless it
			// can contain the separator used by the legacy identity.
			if url == primaryURL || strings.ContainsRune(url, 0) || strings.ContainsRune(primaryURL, 0) {
				if mergeRouteIdentity(route, guideSource) == mergeRouteIdentity(e.primary, e.primaryGuide) {
					return
				}
			}
			e.firstSubGuide = guideSource
		} else {
			rk := mergeRouteIdentity(route, guideSource)
			if e.seenRoutes == nil {
				e.seenRoutes = map[mergeRouteKey]struct{}{
					mergeRouteIdentity(e.primary, e.primaryGuide):  {},
					mergeRouteIdentity(e.subs[0], e.firstSubGuide): {},
				}
			}
			if _, dup := e.seenRoutes[rk]; dup {
				return
			}
			e.seenRoutes[rk] = struct{}{}
		}
		// snapshot already gave the merge its own copy of this map.
		delete(route, model.KeySubChannels)
		delete(route, model.KeySubChannelsCount)
		delete(route, model.KeyChannelKey)
		route.EnsureKey()
		e.subs = append(e.subs, route)
	}

	for _, src := range sources {
		if src == nil || src.Archive {
			continue
		}
		addGuide(ResolveConfigEPGURL(src))
		for _, tvg := range src.URLTvgs {
			if len(urlTvgs) == m3u.MaxConfigEPGURLs {
				break
			}
			addGuide(resolveConfigGuideURL(src, tvg))
		}

		// Normalize this member's headers, portal origin, and guide identity once instead of once per channel.
		sctx := newMergeSourceContext(src)
		memberGuide := mergeMemberGuideIdentity(src)
		snapshot := func(raw model.Channel) model.Channel {
			ch := materializeSourceContext(raw, src, sctx)
			// Local artwork belongs to the member playlist, including on alternate routes.
			stripNonHTTPChannelLogo(ch)
			if src.ID != "" {
				ch[model.KeyMergeSourceID] = src.ID
			}
			return ch
		}

		for _, rawCh := range src.Channels {
			existingSubs := rawCh.SubChannels()
			ch := rawCh.Clone()
			if !isPlayableMergeRoute(ch) {
				i := slices.IndexFunc(existingSubs, isPlayableMergeRoute)
				if i < 0 {
					continue
				}
				ch = existingSubs[i]
				existingSubs = slices.Delete(existingSubs, i, i+1)
				for _, key := range []string{model.KeyName, model.KeyGroupTitle, model.KeyTvgID, model.KeyTvgName, model.KeyTvgLogo, model.KeyTvgShift} {
					if strings.TrimSpace(ch[key]) == "" && rawCh[key] != "" {
						ch[key] = rawCh[key]
					}
				}
			}
			ch = snapshot(ch)
			normName := normalizeMergeName(ch.Name())
			if idx, exists := indexByName[normName]; exists {
				entry := &entries[idx]
				appendRoute(entry, ch, memberGuide)
				for _, sub := range existingSubs {
					if isPlayableMergeRoute(sub) {
						appendRoute(entry, snapshot(sub), memberGuide)
					}
				}
				continue
			}

			primary := ch
			delete(primary, model.KeySubChannels)
			delete(primary, model.KeySubChannelsCount)
			// A pre-materialization key (legacy Stalker channels carry one scoped to
			// nothing but the name) must not survive: EnsureKey keeps any existing key,
			// so the snapshot's portal/MAC-scoped identity would never be applied and the
			// primary would disagree with its own alternate routes.
			delete(primary, model.KeyChannelKey)
			primary.EnsureKey()

			entry := mergedEntry{primary: primary, primaryGuide: memberGuide}
			for _, sub := range existingSubs {
				if isPlayableMergeRoute(sub) {
					appendRoute(&entry, snapshot(sub), memberGuide)
				}
			}
			indexByName[normName] = len(entries)
			entries = append(entries, entry)
		}
	}

	if len(entries) == 0 {
		return nil, &model.SourceError{Kind: model.ErrKindZeroChannels}
	}

	channels := make([]model.Channel, len(entries))
	for i, e := range entries {
		if len(e.subs) > 0 {
			e.primary.SetSubChannels(e.subs)
		}
		channels[i] = e.primary
	}

	return &model.PlaylistResult{
		Channels:   channels,
		Categories: model.ExtractCategories(channels),
		URLTvgs:    urlTvgs,
	}, nil
}

// NewMergeConfig creates a merge Config referencing sourceIDs in order.
func NewMergeConfig(title string, sourceIDs []string, allConfigs []*model.Config) (*model.Config, error) {
	if len(sourceIDs) == 0 {
		return nil, &model.SourceError{
			Kind:   model.ErrKindValidation,
			Detail: "请至少选择一个配置进行聚合",
		}
	}
	byID := make(map[string]*model.Config, len(allConfigs))
	for _, c := range allConfigs {
		if c != nil {
			byID[c.ID] = c
		}
	}
	selected := make([]*model.Config, 0, len(sourceIDs))
	validIDs := make([]string, 0, len(sourceIDs))
	for _, id := range sourceIDs {
		if c, ok := byID[id]; ok && !c.Archive && c.Type != model.ConfigTypeMerge {
			selected = append(selected, c)
			validIDs = append(validIDs, id)
			delete(byID, id)
		}
	}
	res, err := BuildMergeResult(selected)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(title) == "" {
		title = "聚合配置"
	}
	cfg := &model.Config{
		Title:          strings.TrimSpace(title),
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: validIDs,
		Channels:       res.Channels,
		CategoryList:   res.Categories,
		URLTvgs:        res.URLTvgs,
	}
	cfg.NormalizeDefaults()
	return cfg, nil
}

func normalizeMergeName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
