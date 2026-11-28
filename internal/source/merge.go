package source

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"slices"
	"strings"

	"kankan/internal/model"
)

// SnapshotChannelWithSource materializes source-config headers, proxy/direct policy,
// catchup defaults, and provider context onto both the primary channel and every alternate route
// (SubChannels) so standalone snapshots like Favorites and Recently Played enforce identical policy.
func SnapshotChannelWithSource(ch model.Channel, src *model.Config) model.Channel {
	snapshot := func(ch model.Channel) model.Channel {
		cp := materializeSourceContext(ch, src)
		if strings.TrimSpace(cp[model.KeyStalkerCmd]) != "" {
			cp.RecomputeKey()
		}
		return cp
	}
	cp := snapshot(ch)
	if subs := ch.SubChannels(); len(subs) > 0 {
		outSubs := make([]model.Channel, len(subs))
		for i, sub := range subs {
			outSubs[i] = snapshot(sub)
		}
		cp.SetSubChannels(outSubs)
	}
	return cp
}

// IsDetachedSourceSnapshot reports whether ch carries Stalker or Xtream identity
// that belongs to a different source type or account. Detached routes use their
// own request context, including when stored in Favorites or Recently Played.
func IsDetachedSourceSnapshot(src *model.Config, ch model.Channel) bool {
	if src == nil || ch == nil {
		return false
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
	if !stalker && (src.Type == model.ConfigTypeMerge || src.Type == model.ConfigTypeStalker) &&
		DetectURL(ch.URL()).Kind == URLKindXtreamChannel {
		return true
	}
	if src.Type == model.ConfigTypeStalker {
		if chPortal := strings.TrimSpace(ch[model.KeyStalkerPortal]); chPortal != "" && chPortal != strings.TrimSpace(src.RemoteURL) {
			return true
		}
		if chMAC := strings.TrimSpace(ch[model.KeyStalkerMAC]); chMAC != "" && !strings.EqualFold(chMAC, strings.TrimSpace(src.Password)) {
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
			if det := DetectURL(ch.URL()); det.Kind == URLKindXtreamChannel {
				return det.Username != strings.TrimSpace(src.Username) || det.Password != strings.TrimSpace(src.Password)
			}
		}
	}
	return false
}

func materializeSourceContext(ch model.Channel, src *model.Config) model.Channel {
	cp := ch.Clone()
	if src == nil || IsDetachedSourceSnapshot(src, cp) {
		return cp
	}
	materializeCatchupDefaults(cp, src)
	if len(src.Headers) > 0 {
		chHdrs := ParseCustomHeaders(cp[model.KeyHTTPHeader])
		chHasHeader := func(name string) bool {
			for k, v := range chHdrs {
				if strings.EqualFold(k, name) && strings.TrimSpace(v) != "" {
					return true
				}
			}
			return false
		}
		merged := make(map[string]string, len(src.Headers)+len(chHdrs))
		setCI := func(k, v string) {
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if k == "" || v == "" {
				return
			}
			for existing := range merged {
				if strings.EqualFold(existing, k) {
					delete(merged, existing)
					break
				}
			}
			merged[k] = v
		}
		for k, v := range src.Headers {
			if strings.EqualFold(k, "User-Agent") {
				// Never copy config User-Agent into http-user-agent when the channel already
				// overrides User-Agent in http-header (http-user-agent has higher precedence).
				if strings.TrimSpace(cp[model.KeyHTTPUserAgent]) == "" && !chHasHeader("User-Agent") && strings.TrimSpace(v) != "" {
					cp[model.KeyHTTPUserAgent] = strings.TrimSpace(v)
				}
				continue
			}
			if strings.EqualFold(k, "Referer") {
				// Never copy config Referer into http-referrer when the channel already
				// overrides Referer in http-header (http-referrer has higher precedence).
				if strings.TrimSpace(cp[model.KeyHTTPReferrer]) == "" && !chHasHeader("Referer") && strings.TrimSpace(v) != "" {
					cp[model.KeyHTTPReferrer] = strings.TrimSpace(v)
				}
				continue
			}
			setCI(k, v)
		}
		for k, v := range chHdrs {
			setCI(k, v)
		}
		if len(merged) > 0 {
			keys := make([]string, 0, len(merged))
			for k := range merged {
				keys = append(keys, k)
			}
			slices.SortFunc(keys, func(a, b string) int {
				return strings.Compare(strings.ToLower(a), strings.ToLower(b))
			})
			lines := make([]string, 0, len(keys))
			for _, k := range keys {
				lines = append(lines, k+": "+merged[k])
			}
			cp[model.KeyHTTPHeader] = strings.Join(lines, "\n")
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
	_, template := ch.CatchupRule(src.Catchup, src.CatchupSource)
	if mode := strings.TrimSpace(src.Catchup); strings.TrimSpace(ch[model.KeyCatchup]) == "" && mode != "" {
		ch[model.KeyCatchup] = mode
	}
	if strings.TrimSpace(ch[model.KeyCatchupSource]) == "" && template != "" {
		ch[model.KeyCatchupSource] = template
	}
}

func routeIdentity(ch model.Channel) string {
	return strings.Join([]string{
		ch.URL(),
		strings.ToLower(strings.TrimSpace(ch[model.KeyCatchup])),
		strings.TrimSpace(ch[model.KeyCatchupSource]),
		strings.TrimSpace(ch[model.KeyHTTPUserAgent]),
		strings.TrimSpace(ch[model.KeyHTTPReferrer]),
		strings.TrimSpace(ch[model.KeyHTTPHeader]),
		strings.TrimSpace(ch[model.KeyHTTPProxy]),
		strings.TrimSpace(ch[model.KeySOCKS5Proxy]),
		strings.TrimSpace(ch[model.KeySourceProxyID]),
		strings.TrimSpace(ch[model.KeySourceDirectProxy]),
		strings.TrimSpace(ch[model.KeyIsFusion]),
		strings.TrimSpace(ch[model.KeyFusionVideo]),
		strings.TrimSpace(ch[model.KeyFusionAudio]),
		strings.TrimSpace(ch[model.KeyVideoDelay]),
		strings.TrimSpace(ch[model.KeyAudioDelay]),
		strings.TrimSpace(ch[model.KeyStalkerCmd]),
		strings.TrimSpace(ch[model.KeyStalkerPortal]),
		strings.TrimSpace(ch[model.KeyStalkerMAC]),
		strings.TrimSpace(ch[model.KeyStalkerEndpt]),
		strings.TrimSpace(ch[model.KeyXtreamServer]),
		strings.TrimSpace(ch[model.KeyXtreamUser]),
		strings.TrimSpace(ch[model.KeyXtreamPass]),
	}, "\x00")
}

// RouteFingerprint identifies routes that share a channel key but differ in playback settings.
func RouteFingerprint(ch model.Channel) string {
	sum := sha256.Sum256([]byte(routeIdentity(ch)))
	return hex.EncodeToString(sum[:])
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
		primary    model.Channel
		subs       []model.Channel
		seenRoutes map[string]struct{}
	}

	indexByName := make(map[string]int, 256)
	entries := make([]*mergedEntry, 0, 256)
	seenTvgs := make(map[string]struct{})
	var urlTvgs []string
	addGuide := func(tvg string) {
		tvg = strings.TrimSpace(tvg)
		if tvg == "" {
			return
		}
		if _, ok := seenTvgs[tvg]; !ok {
			seenTvgs[tvg] = struct{}{}
			urlTvgs = append(urlTvgs, tvg)
		}
	}

	appendRoute := func(e *mergedEntry, route model.Channel) {
		if route.URL() == "" && strings.TrimSpace(route[model.KeyStalkerCmd]) == "" {
			return
		}
		rk := routeIdentity(route)
		if _, dup := e.seenRoutes[rk]; dup {
			return
		}
		e.seenRoutes[rk] = struct{}{}
		cp := route.Clone()
		delete(cp, model.KeySubChannels)
		delete(cp, model.KeySubChannelsCount)
		delete(cp, model.KeyChannelKey)
		cp.EnsureKey()
		e.subs = append(e.subs, cp)
	}

	for _, src := range sources {
		if src == nil || src.Archive {
			continue
		}
		addGuide(ResolveConfigEPGURL(src))
		for _, tvg := range src.URLTvgs {
			addGuide(resolveConfigGuideURL(src, tvg))
		}

		snapshot := func(raw model.Channel) model.Channel {
			ch := materializeSourceContext(raw, src)
			if src.ID != "" {
				ch[model.KeyMergeSourceID] = src.ID
			}
			return ch
		}

		for _, rawCh := range src.Channels {
			u := rawCh.URL()
			if u == "" && strings.TrimSpace(rawCh[model.KeyStalkerCmd]) == "" {
				continue
			}
			ch := snapshot(rawCh)
			normName := normalizeMergeName(ch.Name())
			if idx, exists := indexByName[normName]; exists {
				entry := entries[idx]
				appendRoute(entry, ch)
				for _, sub := range rawCh.SubChannels() {
					appendRoute(entry, snapshot(sub))
				}
				continue
			}

			primary := ch
			existingSubs := rawCh.SubChannels()
			delete(primary, model.KeySubChannels)
			delete(primary, model.KeySubChannelsCount)
			primary.EnsureKey()

			entry := &mergedEntry{
				primary:    primary,
				seenRoutes: map[string]struct{}{routeIdentity(primary): {}},
			}
			for _, sub := range existingSubs {
				appendRoute(entry, snapshot(sub))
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
