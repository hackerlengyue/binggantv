// Package epg loads and matches electronic programme guides for live channels.
package epg

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"kankan/internal/model"
	"kankan/internal/source"
)

// Channel contains an XMLTV identifier and its display names in feed order.
type Channel struct {
	ID    string
	Names []string
}

// Programme is a scheduled broadcast and its original timing fields.
type Programme struct {
	StartRaw, StopRaw      string
	Start, Stop            time.Time
	ChannelID, ChannelName string
	Title, Desc            string
}

// Guide groups a feed's programmes by channel ID.
type Guide struct {
	SourceURL         string
	Format            string
	Channels          []Channel
	ProgramsByChannel map[string][]Programme
	LoadedAt          time.Time
	LoadDuration      time.Duration
	FromCache         bool
}

// AttemptResult describes a source considered during a lookup.
type AttemptResult struct {
	SourceURL    string
	Attempted    bool
	Success      bool
	ProgramCount int
	MatchField   string
	MatchValue   string
	Error        string
	Duration     time.Duration
	FromCache    bool
}

// LookupResult contains the first matching schedule and all source diagnostics.
type LookupResult struct {
	Programs      []Programme
	Current, Next *Programme
	SourceURL     string
	MatchField    string
	MatchValue    string
	Attempts      []AttemptResult
}

// SourceSpec identifies a provider and the options needed to query it.
type SourceSpec struct {
	URL                          string
	Kind                         string
	Headers                      map[string]string
	TransportKey                 string
	FromConfig                   bool // source belongs to the config rather than the route or defaults
	MergeMemberID                string
	Client                       *http.Client
	ClientErr                    error // transport setup failed, so skip cache and network access
	Username, Password, StreamID string
	ForceRefresh                 bool        // bypass cached XMLTV for this lookup
	CacheValid                   func() bool // whether the transport still permits committing this guide
	NativeHops                   func() map[string]string
	ValidateHops                 func(map[string]string) bool
}

const (
	formatXMLTV  = "xmltv"
	formatDIYP   = "diyp"
	formatXtream = "xtream"
)

// BuildSourcePriority returns the configured sources in lookup order.
// Credential headers are scoped to the subscription origin, or to the explicit
// guide when the config has no subscription URL.
func BuildSourcePriority(cfg *model.Config, defaultURL string, backups ...string) []SourceSpec {
	return BuildSourcePriorityForChannel(cfg, nil, defaultURL, backups...)
}

// BuildSourcePriorityForChannel returns EPG sources in APTV lookup order, additionally restoring
// materialized Xtream account EPG context carried on aggregated (merged) channels.
func BuildSourcePriorityForChannel(cfg *model.Config, ch model.Channel, defaultURL string, backups ...string) []SourceSpec {
	return BuildSourcePriorityWithMergeMembers(cfg, ch, nil, defaultURL, backups...)
}

// BuildSourcePriorityWithMergeMembers uses the ordered member configs for inherited guides
// so each feed keeps its own request settings, including when several members share a feed URL.
func BuildSourcePriorityWithMergeMembers(cfg *model.Config, ch model.Channel, members []*model.Config, defaultURL string, backups ...string) []SourceSpec {
	var sources []SourceSpec
	seen := make(map[string]bool)
	add := func(spec SourceSpec) {
		spec.URL = strings.TrimSpace(spec.URL)
		if spec.URL == "" {
			return
		}
		dedupeKey := guideCacheKey(spec)
		if !seen[dedupeKey] {
			spec.Headers = maps.Clone(spec.Headers)
			sources = append(sources, spec)
			seen[dedupeKey] = true
		}
	}
	// A Merge config's XMLTV guides are shared by its routes, including routes
	// whose provider request settings come from their own saved context.
	if cfg != nil && cfg.Type != model.ConfigTypeMerge && source.IsDetachedSourceSnapshot(cfg, ch) {
		cfg = nil
	}
	if cfg != nil {
		addConfigGuide := func(owner *model.Config, endpoint, mergeMemberID string, explicit bool) {
			endpoint = resolveGuideEndpoint(owner.RemoteURL, endpoint)
			headers := owner.Headers
			origin := canonicalOrigin(owner.RemoteURL)
			if origin == "" && strings.TrimSpace(owner.EPGURL) != "" {
				origin = canonicalOrigin(owner.EPGURL)
			}
			if !(explicit && strings.TrimSpace(owner.RemoteURL) == "") && (origin == "" || canonicalOrigin(endpoint) != origin) {
				headers = stripCredentialHeaders(headers)
			}
			add(SourceSpec{URL: endpoint, Headers: headers, FromConfig: true, MergeMemberID: mergeMemberID})
		}
		addConfigGuide(cfg, source.ResolveConfigEPGURL(cfg), "", true)
		if cfg.Type == model.ConfigTypeMerge && len(members) > 0 && members[0] != nil && members[0].ID == ch[model.KeyMergeSourceID] {
			owner := members[0]
			addConfigGuide(owner, source.ResolveConfigEPGURL(owner), owner.ID, true)
		}
		if cfg.Type == model.ConfigTypeXtream {
			add(SourceSpec{
				URL: cfg.RemoteURL, Kind: formatXtream, Headers: cfg.Headers,
				Username: cfg.Username, Password: cfg.Password, FromConfig: true,
			})
		} else if ch != nil {
			if xServer := strings.TrimSpace(ch[model.KeyXtreamServer]); xServer != "" {
				add(SourceSpec{
					URL: xServer, Kind: formatXtream, Headers: channelHeadersForOrigin(ch),
					Username: strings.TrimSpace(ch[model.KeyXtreamUser]),
					Password: strings.TrimSpace(ch[model.KeyXtreamPass]),
				})
			}
		}
		memberGuideURLs := make(map[string]bool)
		for _, member := range members {
			if member == nil {
				continue
			}
			endpoint := source.ResolveConfigEPGURL(member)
			addConfigGuide(member, endpoint, member.ID, true)
			if raw := strings.TrimSpace(member.EPGURL); raw != "" {
				memberGuideURLs[raw] = true
			}
			if endpoint != "" {
				memberGuideURLs[endpoint] = true
			}
			for _, raw := range member.URLTvgs {
				raw = strings.TrimSpace(raw)
				resolved := resolveGuideEndpoint(member.RemoteURL, raw)
				addConfigGuide(member, resolved, member.ID, false)
				if raw != "" {
					memberGuideURLs[raw] = true
				}
				if resolved != "" {
					memberGuideURLs[resolved] = true
				}
			}
		}
		for _, raw := range cfg.URLTvgs {
			// Merge snapshots also store a flattened list of member guides. Use the
			// owning member's transport when it is available.
			trimmed := strings.TrimSpace(raw)
			resolved := resolveGuideEndpoint(cfg.RemoteURL, trimmed)
			if !memberGuideURLs[trimmed] && !memberGuideURLs[resolved] {
				addConfigGuide(cfg, resolved, "", false)
			}
		}
	} else if ch != nil {
		if xServer := strings.TrimSpace(ch[model.KeyXtreamServer]); xServer != "" {
			add(SourceSpec{
				URL: xServer, Kind: formatXtream, Headers: channelHeadersForOrigin(ch),
				Username: strings.TrimSpace(ch[model.KeyXtreamUser]),
				Password: strings.TrimSpace(ch[model.KeyXtreamPass]),
			})
		}
	}
	add(SourceSpec{URL: defaultURL})
	for _, endpoint := range backups {
		add(SourceSpec{URL: endpoint})
	}
	return sources
}

func resolveGuideEndpoint(baseURL, rawEndpoint string) string {
	raw := strings.TrimSpace(rawEndpoint)
	if raw == "" {
		return ""
	}
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.IsAbs() {
		return raw
	}
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || canonicalOrigin(base.String()) == "" {
		return raw
	}
	return base.ResolveReference(endpoint).String()
}

func channelHeadersForOrigin(ch model.Channel) map[string]string {
	if ch == nil {
		return nil
	}
	hdrs := source.ParseCustomHeaders(ch[model.KeyHTTPHeader])
	if ua := strings.TrimSpace(ch[model.KeyHTTPUserAgent]); ua != "" {
		hdrs["User-Agent"] = ua
	}
	if ref := strings.TrimSpace(ch[model.KeyHTTPReferrer]); ref != "" {
		hdrs["Referer"] = ref
	}
	if len(hdrs) == 0 {
		return nil
	}
	return hdrs
}

// Lookup tries sources in order and records a diagnostic for each one.
func (m *Manager) Lookup(ctx context.Context, client *http.Client, ch model.Channel, sources []SourceSpec, now time.Time) LookupResult {
	result := LookupResult{Attempts: make([]AttemptResult, len(sources))}
	for i, spec := range sources {
		result.Attempts[i].SourceURL = spec.URL
	}
	for i, spec := range sources {
		if ctx.Err() != nil {
			break
		}
		attempt := &result.Attempts[i]
		attempt.Attempted = true
		started := time.Now()
		programs, err := m.lookupSource(ctx, client, ch, spec, now, attempt)
		attempt.Duration = time.Since(started)
		if err != nil {
			attempt.Error = err.Error()
			continue
		}
		attempt.Success = true
		attempt.ProgramCount = len(programs)
		result.Programs = programs
		result.Current, result.Next = FindNowNext(programs, now)
		result.SourceURL = attempt.SourceURL
		result.MatchField = attempt.MatchField
		result.MatchValue = attempt.MatchValue
		break
	}
	return result
}

func (m *Manager) lookupSource(ctx context.Context, client *http.Client, ch model.Channel, spec SourceSpec, now time.Time, attempt *AttemptResult) ([]Programme, error) {
	if spec.ClientErr != nil {
		return nil, spec.ClientErr
	}
	if spec.Client != nil {
		client = spec.Client
	}
	spec.URL = strings.TrimSpace(spec.URL)
	if spec.URL == "" {
		return nil, errors.New("empty EPG source URL")
	}
	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	if kind == "" {
		kind = inferredFormat(spec.URL)
	}
	switch kind {
	case formatXMLTV:
		entry, cached, err := m.loadGuide(ctx, client, spec)
		if errors.Is(err, errDIYPResponse) {
			return lookupDIYP(ctx, client, ch, spec, now, attempt)
		}
		attempt.FromCache = cached
		if err != nil {
			return nil, err
		}
		programs, field, value := entry.match(ch)
		attempt.MatchField, attempt.MatchValue = field, value
		if len(programs) == 0 {
			return nil, errors.New("no matching XMLTV programmes")
		}
		return slices.Clone(programs), nil
	case formatDIYP:
		programs, err := lookupDIYP(ctx, client, ch, spec, now, attempt)
		if err != nil && (errors.Is(err, errXMLTVResponse) || strings.TrimSpace(spec.Kind) == "") {
			entry, cached, xmlErr := m.loadGuide(ctx, client, spec)
			if xmlErr == nil {
				attempt.FromCache = cached
				matched, field, value := entry.match(ch)
				attempt.MatchField, attempt.MatchValue = field, value
				if len(matched) == 0 {
					return nil, errors.New("no matching XMLTV programmes")
				}
				return slices.Clone(matched), nil
			}
			if errors.Is(err, errXMLTVResponse) {
				attempt.FromCache = cached
				return nil, xmlErr
			}
		}
		return programs, err
	case formatXtream:
		id := strings.TrimSpace(spec.StreamID)
		if id == "" {
			id = strings.TrimSpace(ch[model.KeyStreamID])
		}
		if id == "" {
			return nil, errors.New("missing Xtream stream ID")
		}
		attempt.MatchField, attempt.MatchValue = model.KeyStreamID, id
		programs, err := FetchXtreamEPG(ctx, client, spec.URL, spec.Username, spec.Password, id, spec.Headers)
		if err == nil && len(programs) == 0 {
			err = errors.New("no Xtream programmes for stream ID")
		}
		return programs, err
	default:
		return nil, fmt.Errorf("unsupported EPG source kind %q", kind)
	}
}

func inferredFormat(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		p := strings.ToLower(strings.TrimSuffix(u.Path, "/"))
		if strings.HasSuffix(p, ".xml") || strings.HasSuffix(p, ".gz") || path.Base(p) == "xmltv.php" {
			return formatXMLTV
		}
	}
	return formatDIYP
}

func lookupDIYP(ctx context.Context, client *http.Client, ch model.Channel, spec SourceSpec, now time.Time, attempt *AttemptResult) ([]Programme, error) {
	tvgName, name := ch.TvgName(), ch.Name()
	var failures []error
	for _, candidate := range []struct{ field, value string }{
		{model.KeyTvgName, tvgName}, {model.KeyName, name},
	} {
		if candidate.value == "" || (candidate.field == model.KeyName && tvgName == name) {
			continue
		}
		attempt.MatchField, attempt.MatchValue = candidate.field, candidate.value
		programs, err := FetchDIYP(ctx, client, spec.URL, candidate.value, now, spec.Headers)
		if err == nil && len(programs) > 0 {
			return programs, nil
		}
		if err != nil {
			failures = append(failures, err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	return nil, errors.New("no DIYP programmes for channel name")
}

// FindNowNext finds the latest-starting active programme and the earliest upcoming programme starting strictly after now.
// A programme without a stop time runs until the next programme starts. The scan is a single linear pass, so guides
// with many open-ended programmes stay O(N).
func FindNowNext(programs []Programme, now time.Time) (current *Programme, next *Programme) {
	stopIdx, openIdx, nextIdx := -1, -1, -1
	var latestStarted time.Time
	hasLatestStarted := false
	for i := range programs {
		p := &programs[i]
		if p.Start.IsZero() {
			continue
		}
		if p.Start.After(now) {
			if nextIdx < 0 || p.Start.Before(programs[nextIdx].Start) {
				nextIdx = i
			}
			continue
		}
		if !hasLatestStarted || p.Start.After(latestStarted) {
			latestStarted = p.Start
			hasLatestStarted = true
		}
		if p.Stop.IsZero() {
			if openIdx < 0 || p.Start.After(programs[openIdx].Start) {
				openIdx = i
			}
			continue
		}
		if p.Stop.After(now) && (stopIdx < 0 || p.Start.After(programs[stopIdx].Start)) {
			stopIdx = i
		}
	}
	currentIdx := stopIdx
	// An open-ended programme runs until the next later-starting programme
	// begins, so it is active only while its start is the latest started one.
	if openIdx >= 0 && hasLatestStarted && programs[openIdx].Start.Equal(latestStarted) &&
		(currentIdx < 0 || programs[openIdx].Start.After(programs[currentIdx].Start) ||
			(programs[openIdx].Start.Equal(programs[currentIdx].Start) && openIdx < currentIdx)) {
		currentIdx = openIdx
	}
	if currentIdx >= 0 {
		current = &programs[currentIdx]
	}
	if nextIdx >= 0 {
		next = &programs[nextIdx]
	}
	return current, next
}

// EffectiveStop returns when a programme stops: its explicit stop time, or, for
// an open-ended programme, the start of the next later-starting programme. A
// zero time means the programme has no known end.
func EffectiveStop(programs []Programme, idx int) time.Time {
	if idx < 0 || idx >= len(programs) {
		return time.Time{}
	}
	p := &programs[idx]
	if !p.Stop.IsZero() {
		return p.Stop
	}
	var stop time.Time
	for i := range programs {
		q := &programs[i]
		if i != idx && !q.Start.IsZero() && q.Start.After(p.Start) &&
			(stop.IsZero() || q.Start.Before(stop)) {
			stop = q.Start
		}
	}
	return stop
}

// NormalizeChannelName normalizes provider spelling and common resolution suffixes.
func NormalizeChannelName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			r -= '！' - '!'
		}
		if unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, name)
	for {
		normalized := stripQuality(name)
		if normalized == name {
			break
		}
		name = normalized
	}
	if number, ok := strings.CutPrefix(name, "cctv-"); ok && len(number) > 0 && number[0] >= '0' && number[0] <= '9' {
		name = "cctv" + number
	}
	return name
}

var qualitySuffixes = []string{
	"50fps", "60fps", "hevc", "h265", "h264", "4k", "uhd", "fhd", "hd", "sd", "高清", "超清", "标清", "蓝光",
}

func stripQuality(name string) string {
	qualifier := name
	bracketStart := -1
	for _, pair := range [][2]string{{"(", ")"}, {"[", "]"}, {"【", "】"}} {
		if inside, ok := strings.CutSuffix(name, pair[1]); ok {
			if at := strings.LastIndex(inside, pair[0]); at >= 0 {
				qualifier, bracketStart = inside[at+len(pair[0]):], at
			}
			break
		}
	}
	for _, suffix := range qualitySuffixes {
		if base, ok := strings.CutSuffix(qualifier, suffix); ok && (bracketStart < 0 || base == "") {
			if bracketStart >= 0 {
				base = name[:bracketStart]
			}
			if base = strings.TrimRight(base, "-_"); base != "" {
				return base
			}
		}
	}
	return name
}

func sortProgrammes(programs []Programme) {
	slices.SortStableFunc(programs, func(a, b Programme) int { return a.Start.Compare(b.Start) })
}

// foldKey uses the same equivalence classes as strings.EqualFold for exact lookups.
func foldKey(value string) string {
	return strings.Map(func(r rune) rune {
		smallest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			smallest = min(smallest, next)
		}
		return smallest
	}, strings.TrimSpace(value))
}

type guideEntry struct {
	guide      *Guide
	nativeHops map[string]string
	ids        map[string]string
	names      map[string]string
	normalized map[string]string
}

func indexGuide(guide *Guide) *guideEntry {
	entry := &guideEntry{
		guide: guide, ids: make(map[string]string), names: make(map[string]string),
		normalized: make(map[string]string),
	}
	add := func(index map[string]string, key, id string) {
		if key != "" && index[key] == "" {
			index[key] = id
		}
	}
	addName := func(name, id string) {
		add(entry.names, foldKey(name), id)
		add(entry.normalized, NormalizeChannelName(name), id)
	}
	declared := make(map[string]bool, len(guide.Channels))
	addChannel := func(ch Channel) {
		if len(guide.ProgramsByChannel[ch.ID]) == 0 {
			return
		}
		declared[ch.ID] = true
		add(entry.ids, foldKey(ch.ID), ch.ID)
		addName(ch.ID, ch.ID)
		for _, name := range ch.Names {
			addName(name, ch.ID)
		}
	}
	for _, ch := range guide.Channels {
		addChannel(ch)
	}
	var undeclared []string
	for id := range guide.ProgramsByChannel {
		if !declared[id] {
			undeclared = append(undeclared, id)
		}
	}
	slices.Sort(undeclared)
	for _, id := range undeclared {
		addChannel(Channel{ID: id})
	}
	return entry
}

func (entry *guideEntry) match(ch model.Channel) ([]Programme, string, string) {
	if value := ch.TvgID(); value != "" {
		if id := entry.ids[foldKey(value)]; id != "" {
			return entry.guide.ProgramsByChannel[id], model.KeyTvgID, value
		}
	}
	for _, candidate := range []struct{ field, value string }{
		{model.KeyTvgName, ch.TvgName()}, {model.KeyName, ch.Name()},
	} {
		id := entry.names[foldKey(candidate.value)]
		if id == "" {
			id = entry.normalized[NormalizeChannelName(candidate.value)]
		}
		if id != "" {
			return entry.guide.ProgramsByChannel[id], candidate.field, candidate.value
		}
	}
	return nil, "", ""
}
