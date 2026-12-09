// Package epg loads and matches electronic programme guides for live channels.
package epg

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

// Channel contains an XMLTV identifier and its display names in feed order.
type Channel struct {
	ID    string
	Names []string
}

// Programme is a scheduled broadcast and its original timing fields.
type Programme struct {
	// HasXtreamClock means Start carries a wall-clock offset supplied by the panel.
	HasXtreamClock         bool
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
	descriptionBytes  int // retained by the parsed programme descriptions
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
	// IsDIYP reports that this source's successful result came from a DIYP
	// schedule, including an XMLTV-looking endpoint that actually served DIYP
	// JSON.
	IsDIYP bool
}

// LookupResult contains the first matching schedule and all source diagnostics.
type LookupResult struct {
	Programs      []Programme
	Current, Next *Programme
	SourceURL     string
	MatchField    string
	MatchValue    string
	Attempts      []AttemptResult
	// UsedDIYP reports that the winning source returned a DIYP schedule, either
	// detected directly or through the XMLTV-to-DIYP fallback. Callers use this
	// to offer the multi-day backfill drawer even when the URL looks like XMLTV.
	UsedDIYP bool
	// Failed reports that no source returned a confirmed schedule and the lookup
	// failed (for example due to network, HTTP, parse, or cancellation errors)
	// rather than every source returning a valid empty schedule.
	Failed bool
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
	Username, Password, StreamID, Timezone string
	ForceRefresh                 bool        // bypass cached XMLTV for this lookup
	CacheValid                   func() bool // whether the transport still permits committing this guide
	NativeHops                   func() map[string]string
	// ValidateHops accepts or rejects a set of native proxy decisions. The map
	// handed to it from a disk warmup uses the disk .hops contract: keys are
	// scheme+host+path only, with userinfo, query strings and fragments
	// stripped.
	ValidateHops func(map[string]string) bool
	// ValidateHopsCanonicalOnly opts into persisting hop metadata to disk even
	// when a live hop URL had userinfo, query string or fragment stripped to
	// form its scheme+host+path disk key. Leave false (the default) whenever
	// ValidateHops may inspect query parameters (for example, OS PAC rules),
	// so query/userinfo/fragment-bearing hops stay memory-only and a future
	// policy change cannot misvalidate a stripped key.
	ValidateHopsCanonicalOnly bool
}

const (
	formatXMLTV  = "xmltv"
	formatDIYP   = "diyp"
	formatXtream = "xtream"
)

var (
	errNoMatchingXMLTVProgrammes = errors.New("no matching XMLTV programmes")
	errNoDIYPProgrammes          = errors.New("no DIYP programmes for channel name")
	errNoXtreamProgrammes        = errors.New("no Xtream programmes for stream ID")
	errNoProgrammesOnDate        = errors.New("请求日期没有节目")
)

func isEmptyScheduleError(err error) bool {
	return errors.Is(err, errNoMatchingXMLTVProgrammes) ||
		errors.Is(err, errNoDIYPProgrammes) ||
		errors.Is(err, errNoXtreamProgrammes) ||
		errors.Is(err, errNoProgrammesOnDate)
}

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
				Username: cfg.Username, Password: cfg.Password,
				Timezone: xtreamSourceTimezone(cfg, ch), FromConfig: true,
			})
		} else if ch != nil {
			if xServer := strings.TrimSpace(ch[model.KeyXtreamServer]); xServer != "" {
				add(SourceSpec{
					URL: xServer, Kind: formatXtream, Headers: xtreamChannelHeaders(ch, xServer),
					Username: strings.TrimSpace(ch[model.KeyXtreamUser]),
					Password: strings.TrimSpace(ch[model.KeyXtreamPass]),
					Timezone: xtreamChannelTimezone(ch),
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
				URL: xServer, Kind: formatXtream, Headers: xtreamChannelHeaders(ch, xServer),
				Username: strings.TrimSpace(ch[model.KeyXtreamUser]),
				Password: strings.TrimSpace(ch[model.KeyXtreamPass]),
				Timezone: xtreamChannelTimezone(ch),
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

func xtreamChannelHeaders(ch model.Channel, endpoint string) map[string]string {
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
	return scopeXtreamPlaybackHeaders(hdrs, ch.URL(), endpoint)
}

func scopeXtreamPlaybackHeaders(headers map[string]string, streamURL, endpoint string) map[string]string {
	if origin := canonicalOrigin(streamURL); origin != "" && origin == canonicalOrigin(normalizeXtreamServerURL(endpoint)) {
		return headers
	}
	return stripCredentialHeaders(headers)
}

func xtreamSourceTimezone(cfg *model.Config, ch model.Channel) string {
	if cfg != nil && cfg.Type == model.ConfigTypeXtream {
		if cfg.MetaData != nil {
			if tz := strings.TrimSpace(cfg.MetaData[source.XtreamTimezoneMetaKey]); tz != "" && ParseXtreamTimezone(tz) != nil {
				return tz
			}
		}
	}
	if tz := xtreamChannelTimezone(ch); tz != "" {
		return tz
	}
	if cfg != nil && cfg.Type == model.ConfigTypeXtream {
		if tz := xtreamCatchupSourceTimezone(cfg.CatchupSource); tz != "" && ParseXtreamTimezone(tz) != nil {
			return tz
		}
	}
	return ""
}

func xtreamChannelTimezone(ch model.Channel) string {
	if ch == nil {
		return ""
	}
	if tz := strings.TrimSpace(ch[model.KeyXtreamTimezone]); tz != "" && ParseXtreamTimezone(tz) != nil {
		return tz
	}
	if tz := xtreamCatchupSourceTimezone(ch[model.KeyCatchupSource]); tz != "" && ParseXtreamTimezone(tz) != nil {
		return tz
	}
	return ""
}

// ExtractXtreamCatchupTimezone extracts a panel timezone descriptor encoded in
// a generated Xtream catch-up template (or returns empty when none is present).
func ExtractXtreamCatchupTimezone(raw string) string {
	return xtreamCatchupSourceTimezone(raw)
}

func xtreamCatchupSourceTimezone(raw string) string {
	const marker = "&start=${(b)yyyy-MM-dd:HH-mm"
	_, after, ok := strings.Cut(raw, marker)
	if !ok {
		return ""
	}
	zone, _, ok := strings.Cut(after, "}")
	if !ok {
		return ""
	}
	zone = strings.TrimSpace(zone)
	if strings.EqualFold(zone, ":utc") {
		return "UTC"
	}
	if tz, ok := strings.CutPrefix(zone, "|"); ok {
		return strings.TrimSpace(tz)
	}
	return ""
}

func diagnosticSourceURL(spec SourceSpec) string {
	raw := strings.TrimSpace(spec.URL)
	if raw == "" {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(spec.Kind), formatXtream) {
		raw = normalizeXtreamServerURL(raw)
	}
	if _, err := parseEndpoint(raw); err != nil {
		return "[invalid EPG URL]"
	}
	return RedactURL(raw)
}

// MaxEPGBackfillDays is how many days back LookupForDate can resolve a DIYP
// schedule, matching APTV's catch-up drawer (yesterday..7 days ago).
const MaxEPGBackfillDays = 7

// lookupDay carries the civil day a lookup is restricted to. explicit is false
// for the normal "now" lookup, which keeps every programme a source returns.
type lookupDay struct {
	explicit bool
	date     time.Time
}

// Lookup tries sources in order and records a diagnostic for each one.
func (m *Manager) Lookup(ctx context.Context, client *http.Client, ch model.Channel, sources []SourceSpec, now time.Time) LookupResult {
	return m.lookup(ctx, client, ch, sources, now, lookupDay{})
}

func isSelectableEPGDate(now, date time.Time) (day time.Time, ok bool) {
	loc := date.Location()
	if loc == nil {
		loc = time.Local
	}
	day = civilDayStart(date, loc)
	today := civilDayStart(now.In(loc), loc)
	if day.After(today) || day.Before(addCivilDays(today, -MaxEPGBackfillDays)) {
		return day, false
	}
	return day, true
}

// LookupForDate resolves the programmes for one civil day (today or up to
// MaxEPGBackfillDays ago), as needed by the catch-up EPG drawer. DIYP sources
// are queried with the target date and cached per (URL, channel, date); other
// sources are matched normally and filtered to the requested day.
func (m *Manager) LookupForDate(ctx context.Context, client *http.Client, ch model.Channel, sources []SourceSpec, now, date time.Time) LookupResult {
	day, ok := isSelectableEPGDate(now, date)
	if !ok {
		result := LookupResult{
			Attempts: make([]AttemptResult, len(sources)),
			Failed:   true,
		}
		for i, spec := range sources {
			result.Attempts[i] = AttemptResult{
				SourceURL: diagnosticSourceURL(spec),
				Error:     fmt.Sprintf("请求的节目单日期超出可回放范围（今天及前 %d 天）", MaxEPGBackfillDays),
			}
		}
		return result
	}
	return m.lookup(ctx, client, ch, sources, now, lookupDay{explicit: true, date: day})
}

func civilDayStart(t time.Time, loc *time.Location) time.Time {
	return atClock(civilDate{year: t.Year(), month: t.Month(), day: t.Day()}, 0, loc)
}

func addCivilDays(day time.Time, days int) time.Time {
	date := time.Date(day.Year(), day.Month(), day.Day()+days, 0, 0, 0, 0, time.UTC)
	start := civilDayStart(date, day.Location())
	// A date-line change can skip an entire date. civilDayStart moves gaps
	// forward, so a backward lookup must step past the missing date itself.
	for days < 0 && (start.Year() != date.Year() || start.Month() != date.Month() || start.Day() != date.Day()) {
		date = date.AddDate(0, 0, -1)
		start = civilDayStart(date, day.Location())
	}
	return start
}

const maxProgrammeCivilDays = 366

// ProgrammeCivilDays yields up to 366 local dates touched by [start, stop).
// A programme with no usable stop belongs to its start date only.
func ProgrammeCivilDays(start, stop time.Time, loc *time.Location) iter.Seq[time.Time] {
	if loc == nil {
		loc = start.Location()
		if loc == nil {
			loc = time.UTC
		}
	}
	return func(yield func(time.Time) bool) {
		if start.IsZero() {
			return
		}
		day := civilDayStart(start.In(loc), loc)
		if !yield(day) || !stop.After(start) {
			return
		}
		for days := 1; days < maxProgrammeCivilDays; days++ {
			day = addCivilDays(day, 1)
			if !day.Before(stop) || !yield(day) {
				return
			}
		}
	}
}

func (m *Manager) lookup(ctx context.Context, client *http.Client, ch model.Channel, sources []SourceSpec, now time.Time, day lookupDay) LookupResult {
	version := m.beginDIYPLookup()
	result := LookupResult{Attempts: make([]AttemptResult, len(sources))}
	today := civilDayStart(now, now.Location())
	for i, spec := range sources {
		result.Attempts[i].SourceURL = diagnosticSourceURL(spec)
	}
	var (
		hasExpired        bool
		expiredUsedDIYP   bool
		expiredPrograms   []Programme
		expiredSourceURL  string
		expiredMatchField string
		expiredMatchValue string
		canceled          bool
		anySucceeded      bool
		anySourceFailed   bool
	)
	for i, spec := range sources {
		if ctx.Err() != nil {
			canceled = true
			break
		}
		attempt := &result.Attempts[i]
		attempt.Attempted = true
		started := time.Now()
		programs, err := m.lookupSource(ctx, client, ch, spec, now, day, attempt, version)
		attempt.Duration = time.Since(started)
		if ctx.Err() != nil {
			if err == nil || !errors.Is(err, ctx.Err()) {
				err = ctx.Err()
			}
			attempt.FromCache = false
			attempt.MatchField = ""
			attempt.MatchValue = ""
		}
		var shiftedAcrossZero bool
		if err == nil {
			offset, _ := ParseTVGShift(ch[model.KeyTvgShift])
			if day.explicit {
				programs = programmesOnDayShifted(programs, day.date, offset)
				if len(programs) == 0 {
					err = errNoProgrammesOnDate
				}
			} else {
				// XMLTV matches borrow the immutable index. Only return owned slices.
				if !attempt.IsDIYP {
					programs = slices.Clone(programs)
				}
				if offset != 0 {
					shiftedAcrossZero = shiftProgrammes(programs, offset)
				}
			}
		}
		if err != nil {
			attempt.Error = sanitizeErrorMessage(err, nil)
			// A DIYP schedule that did not survive the lookup's day filter is not
			// a successful DIYP result.
			attempt.IsDIYP = false
			if isContextCancelError(ctx, err) {
				canceled = true
				break
			}
			if !isEmptyScheduleError(err) {
				anySourceFailed = true
			}
			continue
		}
		anySucceeded = true
		attempt.Success = true
		attempt.ProgramCount = len(programs)
		var current, next *Programme
		if shiftedAcrossZero {
			current, next = FindNowNext(programs, now)
		} else {
			current, next = FindNowNextSorted(programs, now)
		}
		if !day.explicit && current == nil && next == nil &&
			(attempt.IsDIYP || attempt.MatchField == model.KeyStreamID || !hasProgrammeOnDay(programs, today)) {
			// Keep the first expired match locally in case no later source can
			// supply a programme today or an upcoming programme. Do not publish
			// it onto result until fallback completes without cancellation.
			if !hasExpired {
				hasExpired = true
				expiredUsedDIYP = attempt.IsDIYP
				expiredPrograms = programs
				expiredSourceURL = attempt.SourceURL
				expiredMatchField, expiredMatchValue = attempt.MatchField, attempt.MatchValue
			}
			continue
		}
		result.UsedDIYP = attempt.IsDIYP
		result.Programs = programs
		result.Current, result.Next = current, next
		result.SourceURL = attempt.SourceURL
		result.MatchField = attempt.MatchField
		result.MatchValue = attempt.MatchValue
		break
	}
	if !canceled && result.Programs == nil && hasExpired {
		result.UsedDIYP = expiredUsedDIYP
		result.Programs = expiredPrograms
		result.SourceURL = expiredSourceURL
		result.MatchField = expiredMatchField
		result.MatchValue = expiredMatchValue
	}
	if canceled || (!anySucceeded && anySourceFailed) {
		result.Failed = true
	}
	return result
}

func (m *Manager) lookupSource(ctx context.Context, client *http.Client, ch model.Channel, spec SourceSpec, now time.Time, day lookupDay, attempt *AttemptResult, version diypLookupVersion) ([]Programme, error) {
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
		var diypErr error
		var diypFallback []Programme
		var diypField, diypValue string
		var diypFromCache bool
		var preloaded preloadedGuideResult
		if !spec.ForceRefresh && m.hasDetectedDIYP(spec) {
			// Select a usable DIYP schedule from cache before allowing network
			// probes, so a hanging backfill request cannot starve either a
			// usable cached DIYP alias or a warm live XMLTV guide.
			if cachedPrograms, ok := m.lookupCachedDIYP(ctx, ch, spec, now, day, attempt); ok {
				return cachedPrograms, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if entry, ok := m.warmGuide(ctx, spec); ok {
				matched, field, value := entry.match(ch)
				if len(matched) > 0 && xmltvHasLiveOrUpcomingShifted(matched, ch[model.KeyTvgShift], day.explicit, day.date, now) {
					attempt.IsDIYP = false
					attempt.FromCache = true
					attempt.MatchField, attempt.MatchValue = field, value
					return matched, nil
				}
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			programs, err := m.lookupDIYPWithPreload(ctx, client, ch, spec, now, day, attempt, version, &preloaded)
			if err == nil {
				if !day.explicit {
					offset, _ := ParseTVGShift(ch[model.KeyTvgShift])
					if current, next := FindNowNextSorted(programs, now.Add(-offset)); current == nil && next == nil {
						if entry, ok := m.warmGuide(ctx, spec); ok {
							matched, field, value := entry.match(ch)
							if len(matched) > 0 && xmltvHasLiveOrUpcomingShifted(matched, ch[model.KeyTvgShift], false, day.date, now) {
								attempt.IsDIYP = false
								attempt.FromCache = true
								attempt.MatchField, attempt.MatchValue = field, value
								return matched, nil
							}
						}
					}
				}
				return programs, nil
			}
			if isContextCancelError(ctx, err) {
				return nil, err
			}
			diypErr = err
			if len(programs) > 0 {
				diypFallback = programs
				diypField, diypValue = attempt.MatchField, attempt.MatchValue
				diypFromCache = attempt.FromCache
			}
		}
		var entry *guideEntry
		var cached bool
		var err error
		if preloaded.tried {
			entry, cached, err = preloaded.entry, preloaded.cached, preloaded.err
		} else {
			entry, cached, err = m.loadGuide(ctx, client, spec)
		}
		if errors.Is(err, errDIYPResponse) {
			if len(diypFallback) > 0 {
				attempt.IsDIYP = true
				attempt.FromCache = diypFromCache
				attempt.MatchField, attempt.MatchValue = diypField, diypValue
				return diypFallback, nil
			}
			if diypErr != nil {
				return nil, diypErr
			}
			var coldPreload preloadedGuideResult
			programs, fallbackErr := m.lookupDIYPWithPreload(ctx, client, ch, spec, now, day, attempt, version, &coldPreload)
			if fallbackErr == nil {
				return programs, nil
			}
			if isContextCancelError(ctx, fallbackErr) {
				return nil, fallbackErr
			}
			if coldPreload.tried && coldPreload.err == nil && coldPreload.entry != nil {
				matched, field, value := coldPreload.entry.match(ch)
				if len(matched) > 0 && (len(programs) == 0 || xmltvMatchesLookupShifted(matched, ch[model.KeyTvgShift], day.explicit, day.date, now)) {
					attempt.IsDIYP = false
					attempt.FromCache = coldPreload.cached
					attempt.MatchField, attempt.MatchValue = field, value
					return matched, nil
				}
			}
			if errors.Is(fallbackErr, errXMLTVResponse) && len(programs) > 0 {
				attempt.IsDIYP = true
				return programs, nil
			}
			return programs, fallbackErr
		}
		if err != nil {
			if len(diypFallback) > 0 && !isContextCancelError(ctx, err) {
				attempt.IsDIYP = true
				attempt.FromCache = diypFromCache
				attempt.MatchField, attempt.MatchValue = diypField, diypValue
				return diypFallback, nil
			}
			attempt.FromCache = cached
			return nil, err
		}
		programs, field, value := entry.match(ch)
		if len(programs) > 0 && (len(diypFallback) == 0 || xmltvMatchesLookupShifted(programs, ch[model.KeyTvgShift], day.explicit, day.date, now)) {
			attempt.FromCache = cached
			attempt.MatchField, attempt.MatchValue = field, value
			return programs, nil
		}
		if len(diypFallback) > 0 {
			attempt.IsDIYP = true
			attempt.FromCache = diypFromCache
			attempt.MatchField, attempt.MatchValue = diypField, diypValue
			return diypFallback, nil
		}
		attempt.FromCache = cached
		attempt.MatchField, attempt.MatchValue = field, value
		return nil, errNoMatchingXMLTVProgrammes
	case formatDIYP:
		if strings.TrimSpace(spec.Kind) == "" && !spec.ForceRefresh {
			// An extensionless endpoint may serve XMLTV. Answer from a warm
			// guide before probing DIYP over the network, so a slow probe can
			// never starve a guide that is already cached. When the warm guide
			// has no matching programmes for ch on the requested day, continue
			// to DIYP so a cached DIYP schedule remains reachable.
			if entry, ok := m.warmGuide(ctx, spec); ok {
				matched, field, value := entry.match(ch)
				if len(matched) > 0 && xmltvHasLiveOrUpcomingShifted(matched, ch[model.KeyTvgShift], day.explicit, day.date, now) {
					attempt.FromCache = true
					attempt.MatchField, attempt.MatchValue = field, value
					return matched, nil
				}
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		if !spec.ForceRefresh {
			// Check for a fully cached usable DIYP schedule before issuing
			// network probes so a hanging backfill request cannot block a
			// usable cached DIYP alias on extensionless or explicit DIYP endpoints.
			if cachedPrograms, ok := m.lookupCachedDIYP(ctx, ch, spec, now, day, attempt); ok {
				return cachedPrograms, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		var preloaded preloadedGuideResult
		programs, err := m.lookupDIYPWithPreload(ctx, client, ch, spec, now, day, attempt, version, &preloaded)
		if err != nil && !isContextCancelError(ctx, err) && (errors.Is(err, errXMLTVResponse) || errors.Is(err, errMissingDIYPChannelName) || strings.TrimSpace(spec.Kind) == "") {
			fallbackField, fallbackValue := attempt.MatchField, attempt.MatchValue
			fallbackFromCache := attempt.FromCache
			var entry *guideEntry
			var cached bool
			var xmlErr error
			if preloaded.tried {
				entry, cached, xmlErr = preloaded.entry, preloaded.cached, preloaded.err
			} else {
				entry, cached, xmlErr = m.loadGuide(ctx, client, spec)
			}
			if xmlErr == nil {
				matched, field, value := entry.match(ch)
				if len(matched) > 0 && (len(programs) == 0 || xmltvMatchesLookupShifted(matched, ch[model.KeyTvgShift], day.explicit, day.date, now)) {
					attempt.FromCache = cached
					attempt.MatchField, attempt.MatchValue = field, value
					return matched, nil
				}
				if len(programs) > 0 {
					attempt.IsDIYP = true
					attempt.FromCache = fallbackFromCache
					attempt.MatchField, attempt.MatchValue = fallbackField, fallbackValue
					return programs, nil
				}
				attempt.FromCache = cached
				attempt.MatchField, attempt.MatchValue = field, value
				return nil, errNoMatchingXMLTVProgrammes
			}
			if isContextCancelError(ctx, xmlErr) {
				// The fallback request was cancelled after the DIYP failure. The
				// cancellation is what the caller needs to see; reporting the
				// earlier DIYP error would hide it and invite more requests.
				return nil, xmlErr
			}
			if len(programs) > 0 {
				attempt.IsDIYP = true
				attempt.FromCache = fallbackFromCache
				attempt.MatchField, attempt.MatchValue = fallbackField, fallbackValue
				return programs, nil
			}
			if errors.Is(err, errXMLTVResponse) {
				attempt.FromCache = cached
				return nil, xmlErr
			}
			if errors.Is(xmlErr, errUnexpectedHTMLResponse) && !errors.Is(err, errUnexpectedHTMLResponse) {
				return nil, errors.Join(err, xmlErr)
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
		headers := spec.Headers
		if !spec.FromConfig {
			// Callers may attach additional playback headers after building sources.
			// Config headers are already scoped to the configured Xtream server.
			headers = scopeXtreamPlaybackHeaders(headers, ch.URL(), spec.URL)
		}
		tz := strings.TrimSpace(spec.Timezone)
		zone := ParseXtreamTimezone(tz)
		if zone == nil {
			zone = ParseXtreamTimezone(xtreamChannelTimezone(ch))
		}
		body, err := fetchXtreamEPGJSON(ctx, client, spec.URL, spec.Username, spec.Password, id, headers)
		if err != nil {
			return nil, err
		}
		if zone == nil && xtreamBodyNeedsTimezone(body) {
			zone = m.resolveXtreamAccountTimezone(ctx, client, spec, headers)
		}
		programs, err := parseXtreamEPGForStream(body, id, zone)
		if err == nil && len(programs) == 0 {
			err = errNoXtreamProgrammes
		}
		return programs, err
	default:
		return nil, fmt.Errorf("unsupported EPG source kind %q", kind)
	}
}

func inferredFormat(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		p := strings.ToLower(strings.TrimSuffix(u.Path, "/"))
		if strings.HasSuffix(p, ".xml") || strings.HasSuffix(p, ".gz") ||
			strings.HasSuffix(p, ".xml.xz") || path.Base(p) == "xmltv.php" {
			return formatXMLTV
		}
	}
	return formatDIYP
}

// lookupCachedDIYP selects a usable DIYP schedule exclusively from the in-memory
// cache without issuing any network requests (including overnight backfill).
func (m *Manager) lookupCachedDIYP(ctx context.Context, ch model.Channel, spec SourceSpec, now time.Time, day lookupDay, attempt *AttemptResult) ([]Programme, bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	candidates := diypChannelNames(ch)
	if len(candidates) == 0 {
		return nil, false
	}
	shift, _ := ParseTVGShift(ch[model.KeyTvgShift])
	requestedDay := civilDayStart(now, now.Location())
	if day.explicit {
		requestedDay = day.date
	}
	threshold := requestedDay.Add(-shift)
	last := addCivilDays(requestedDay, 1).Add(-shift).Add(-time.Nanosecond)
	firstDate := civilDayStart(threshold, threshold.Location())
	lastDate := civilDayStart(last, last.Location())
	providerNow := now.Add(-shift)
	cacheNow := time.Now()
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return nil, false
		}
		var programs []Programme
		allDatesCached := true
		for date := firstDate; !date.After(lastDate); date = addCivilDays(date, 1) {
			if ctx.Err() != nil {
				return nil, false
			}
			schedule, ok := m.cachedDIYPScheduleContext(ctx, spec, diypCacheKey(spec, candidate.value, date), cacheNow)
			if ctx.Err() != nil {
				return nil, false
			}
			if !ok {
				allDatesCached = false
				break
			}
			programs = append(programs, schedule...)
			if date.Equal(firstDate) && diypNeedsOvernightBackfill(schedule, threshold) {
				previous, prevOK := m.cachedDIYPScheduleContext(ctx, spec, diypCacheKey(spec, candidate.value, addCivilDays(date, -1)), cacheNow)
				if ctx.Err() != nil {
					return nil, false
				}
				if !prevOK {
					if day.explicit {
						allDatesCached = false
						break
					}
				} else {
					for i, p := range previous {
						if stop := EffectiveStopSorted(previous, i); !p.Start.After(threshold) && stop.After(threshold) {
							p.Stop = stop
							programs = append(programs, p)
						}
					}
				}
			}
		}
		if !allDatesCached || len(programs) == 0 {
			continue
		}
		programs = mergeDIYPProgrammes(programs)
		if day.explicit {
			if !hasProgrammeInInterval(programs, threshold, last.Add(time.Nanosecond)) {
				continue
			}
		} else {
			current, next := FindNowNextSorted(programs, providerNow)
			if current == nil && next == nil {
				continue
			}
		}
		attempt.IsDIYP = true
		attempt.FromCache = true
		attempt.MatchField, attempt.MatchValue = candidate.field, candidate.value
		return programs, true
	}
	return nil, false
}

type preloadedGuideResult struct {
	tried  bool
	entry  *guideEntry
	cached bool
	err    error
}

// lookupDIYPWithPreload queries the DIYP endpoint for the lookup's civil day
// (now for a normal lookup, the requested day for a catch-up lookup), caching
// each parsed schedule per (URL, channel, date).
func (m *Manager) lookupDIYPWithPreload(ctx context.Context, client *http.Client, ch model.Channel, spec SourceSpec, now time.Time, day lookupDay, attempt *AttemptResult, version diypLookupVersion, preloaded *preloadedGuideResult) ([]Programme, error) {
	candidates := diypChannelNames(ch)
	if len(candidates) == 0 {
		return nil, errMissingDIYPChannelName
	}
	shift, _ := ParseTVGShift(ch[model.KeyTvgShift])
	requestedDay := civilDayStart(now, now.Location())
	if day.explicit {
		requestedDay = day.date
	}
	threshold := requestedDay.Add(-shift)
	last := addCivilDays(requestedDay, 1).Add(-shift).Add(-time.Nanosecond)
	firstDate := civilDayStart(threshold, threshold.Location())
	lastDate := civilDayStart(last, last.Location())
	var failures []error
	var expired []Programme
	var expiredAlias diypChannelName
	var expiredFromCache bool
	var xmltvErr error
	var backfillXMLTVErr error
	triedBackfillXMLTV := false
	providerNow := now.Add(-shift)
	providerNowDate := civilDayStart(providerNow, providerNow.Location())
	for _, candidate := range candidates {
		attempt.MatchField, attempt.MatchValue = candidate.field, candidate.value
		var programs []Programme
		todayFailed := false
		allCached := true
		anyProgram := false
		needBackfill := false
		candidateBackfillXMLTV := false
		for date := firstDate; !date.After(lastDate); date = addCivilDays(date, 1) {
			var schedule []Programme
			var dateCached bool
			var err error
			cacheMiss := false
			if xmltvErr != nil {
				// A previous probe already saw XMLTV on this endpoint. Check
				// only the DIYP cache so pure XMLTV endpoints never receive
				// extra probes for secondary channel aliases or dates.
				if !spec.ForceRefresh {
					if cached, ok := m.cachedDIYPScheduleContext(ctx, spec, diypCacheKey(spec, candidate.value, date), time.Now()); ok {
						schedule = cached
						dateCached = true
					} else {
						cacheMiss = true
					}
				} else {
					cacheMiss = true
				}
			} else {
				schedule, dateCached, err = m.fetchDIYPForDate(ctx, client, spec, candidate.value, date, version)
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// A transport- or client-level cancellation is not a per-alias
			// failure: retrying another date or channel alias would issue more
			// requests the caller no longer wants.
			if isContextCancelError(ctx, err) {
				return nil, err
			}
			if cacheMiss || errors.Is(err, errXMLTVResponse) {
				if errors.Is(err, errXMLTVResponse) && xmltvErr == nil {
					xmltvErr = err
				}
				if date.Equal(providerNowDate) {
					todayFailed = true
				}
				if date.Equal(firstDate) {
					needBackfill = true
				}
				// Continue checking any remaining shifted dates in cache only
				// (xmltvErr != nil prevents further network probes), then
				// evaluate any accumulated DIYP rows before falling back to XMLTV.
				continue
			}
			if err != nil && !slices.ContainsFunc(failures, func(previous error) bool { return previous.Error() == err.Error() }) {
				failures = append(failures, err)
			}
			if len(schedule) > 0 {
				programs = append(programs, schedule...)
				anyProgram = true
				if !dateCached {
					allCached = false
				}
			}
			// Today's schedule starts at midnight, except when it is unavailable
			// altogether (for example HTTP 404 just after midnight). The overnight
			// programme that is still airing belongs to yesterday's schedule, so
			// the backfill check runs for a failed request too. A wrong-format
			// response stays a format fallback, and a cancelled lookup stays
			// cancelled, exactly as before.
			dateUnavailable := err != nil && !errors.Is(err, errXMLTVResponse)
			// Track failure for the provider date containing providerNow rather
			// than merely index 0: a positive tvg-shift fetches yesterday first
			// and today second.
			if date.Equal(providerNowDate) && dateUnavailable {
				todayFailed = true
			}
			if date.Equal(firstDate) &&
				(dateUnavailable || (err == nil && diypNeedsOvernightBackfill(schedule, threshold))) {
				needBackfill = true
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		// Run optional overnight backfill only after all required provider dates
		// for this candidate have been fetched, so a format response on the
		// preceding date cannot suppress fetching the remaining required dates
		// or block later DIYP aliases unless XMLTV actually yields a usable guide.
		if needBackfill && ctx.Err() == nil {
			var previous []Programme
			var prevCached bool
			var prevErr error
			if xmltvErr != nil {
				if !spec.ForceRefresh {
					if cached, ok := m.cachedDIYPScheduleContext(ctx, spec, diypCacheKey(spec, candidate.value, addCivilDays(firstDate, -1)), time.Now()); ok {
						previous = cached
						prevCached = true
					}
				}
			} else {
				previous, prevCached, prevErr = m.fetchDIYPForDate(ctx, client, spec, candidate.value, addCivilDays(firstDate, -1), version)
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if isContextCancelError(ctx, prevErr) {
				return nil, prevErr
			}
			if errors.Is(prevErr, errXMLTVResponse) {
				candidateBackfillXMLTV = true
				if backfillXMLTVErr == nil {
					backfillXMLTVErr = prevErr
				}
			}
			for i, p := range previous {
				// Only bring in an overnight programme that reaches the
				// requested interval. Keep today's schedule first on ties.
				if stop := EffectiveStopSorted(previous, i); !p.Start.After(threshold) && stop.After(threshold) {
					p.Stop = stop
					programs = append(programs, p)
					anyProgram = true
					if !prevCached {
						allCached = false
					}
				}
			}
		}
		usableCandidate := false
		if len(programs) > 0 {
			programs = mergeDIYPProgrammes(programs)
			if day.explicit {
				usableCandidate = hasProgrammeInInterval(programs, threshold, last.Add(time.Nanosecond))
			} else {
				current, next := FindNowNextSorted(programs, providerNow)
				if current != nil || next != nil {
					usableCandidate = true
				} else if !todayFailed && expired == nil {
					expired, expiredAlias, expiredFromCache = programs, candidate, anyProgram && allCached
				}
			}
		}
		if usableCandidate {
			// Record the DIYP win on the attempt so callers know the schedule
			// came from DIYP even when the URL looked like XMLTV.
			attempt.IsDIYP = true
			attempt.FromCache = anyProgram && allCached
			return programs, nil
		}
		if candidateBackfillXMLTV && xmltvErr == nil && !triedBackfillXMLTV {
			// An optional overnight backfill answered with XMLTV, and this alias
			// did not produce a usable DIYP schedule. Check whether the endpoint
			// actually serves a usable XMLTV guide before probing further aliases:
			// if XMLTV answers for ch, return it immediately with zero extra alias
			// probes; otherwise keep xmltvErr nil so remaining DIYP aliases can
			// still fetch their required dates.
			triedBackfillXMLTV = true
			entry, cached, guideErr := m.loadGuide(ctx, client, spec)
			if preloaded != nil {
				*preloaded = preloadedGuideResult{
					tried:  true,
					entry:  entry,
					cached: cached,
					err:    guideErr,
				}
			}
			if isContextCancelError(ctx, guideErr) {
				return nil, guideErr
			}
			if guideErr == nil {
				matched, field, value := entry.match(ch)
				if len(matched) > 0 && xmltvHasLiveOrUpcomingShifted(matched, ch[model.KeyTvgShift], day.explicit, day.date, now) {
					attempt.IsDIYP = false
					attempt.FromCache = cached
					attempt.MatchField, attempt.MatchValue = field, value
					return matched, nil
				}
			}
		}
	}
	if xmltvErr == nil {
		xmltvErr = backfillXMLTVErr
	}
	if xmltvErr != nil {
		if expired != nil {
			attempt.MatchField, attempt.MatchValue = expiredAlias.field, expiredAlias.value
			attempt.FromCache = expiredFromCache
			return expired, xmltvErr
		}
		return nil, xmltvErr
	}
	if expired != nil {
		attempt.IsDIYP = true
		attempt.MatchField, attempt.MatchValue = expiredAlias.field, expiredAlias.value
		attempt.FromCache = expiredFromCache
		return expired, nil
	}
	if len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	return nil, errNoDIYPProgrammes
}

var errMissingDIYPChannelName = errors.New("missing DIYP channel name")

// isContextCancelError reports whether err must terminate the lookup because
// the caller's context is no longer usable. A per-request http.Client.Timeout
// also surfaces as context.DeadlineExceeded, but while ctx is still live only
// that one request timed out, so the lookup may still try the next channel
// alias or fall back to XMLTV. An explicit context.Canceled, or any error once
// the caller's ctx has expired, still terminates immediately.
func isContextCancelError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	return ctx != nil && ctx.Err() != nil
}

func mergeDIYPProgrammes(programs []Programme) []Programme {
	type identity struct {
		start, stop time.Time
		title       string
	}
	seen := make(map[identity]struct{}, len(programs))
	merged := programs[:0]
	for _, p := range programs {
		key := identity{p.Start.UTC(), p.Stop.UTC(), p.Title}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			merged = append(merged, p)
		}
	}
	sortProgrammes(merged)
	return merged
}

type diypChannelName struct{ field, value string }

func diypChannelNames(ch model.Channel) []diypChannelName {
	var names []diypChannelName
	add := func(field, value string) {
		if value != "" && value != model.DefaultUntitledChannel &&
			!slices.ContainsFunc(names, func(n diypChannelName) bool { return n.value == value }) {
			names = append(names, diypChannelName{field, value})
		}
	}
	add(model.KeyTvgName, ch.TvgName())
	add(model.KeyName, ch.Name())
	for _, name := range names {
		stripped := name.value
		for {
			value := stripQuality(stripped)
			if value == stripped {
				break
			}
			stripped = value
		}
		add(name.field, stripped)
		add(name.field, NormalizeChannelName(name.value))
	}
	return names
}

// fetchDIYPForDate returns one channel's DIYP schedule for date, answering from
// the bounded in-memory cache when the (URL, transport, channel, date) entry is
// fresh and still belongs to this lookup's proxy route.
func (m *Manager) fetchDIYPForDate(ctx context.Context, client *http.Client, spec SourceSpec, channelName string, date time.Time, version diypLookupVersion) ([]Programme, bool, error) {
	key := diypCacheKey(spec, channelName, date)
	if !spec.ForceRefresh {
		if programs, ok := m.cachedDIYPScheduleContext(ctx, spec, key, time.Now()); ok {
			return programs, true, nil
		}
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
	}
	programs, err := FetchDIYP(ctx, client, spec.URL, channelName, date, spec.Headers)
	if err != nil {
		return nil, false, err
	}
	// Never publish a schedule fetched through a route the transport no longer
	// permits. Use the lookup's original generation across all its date requests
	// so a cache clear also covers secondary requests from the same lookup.
	if spec.CacheValid == nil || spec.CacheValid() {
		m.storeDIYPSchedule(key, spec, date, programs, version)
	}
	return programs, false, nil
}

// programmesOnDay keeps programmes whose [Start, Stop) interval overlaps the
// civil day beginning at day. An open-ended programme runs up to the next
// distinct start, if present.
func programmesOnDay(programs []Programme, day time.Time) []Programme {
	return programmesOnDayShifted(programs, day, 0)
}

func programmesOnDayShifted(programs []Programme, day time.Time, offset time.Duration) []Programme {
	start, end := day.Add(-offset), addCivilDays(day, 1).Add(-offset)
	n := len(programs)
	if n == 0 {
		return make([]Programme, 0)
	}
	upper := sort.Search(n, func(i int) bool {
		return !programs[i].Start.Before(end)
	})
	if upper == 0 {
		return make([]Programme, 0)
	}
	firstInWindow := sort.Search(upper, func(i int) bool {
		return !programs[i].Start.Before(start)
	})
	var preStack [8]int
	preMatches := preStack[:0]
	if firstInWindow > 0 {
		lastGroupStart := firstInWindow - 1
		lastStart := programs[lastGroupStart].Start
		for lastGroupStart > 0 && programs[lastGroupStart-1].Start.Equal(lastStart) {
			lastGroupStart--
		}
		if start.After(time.Time{}) {
			for i := 0; i < lastGroupStart; i++ {
				if programs[i].Stop.After(start) && !programs[i].Start.IsZero() {
					preMatches = append(preMatches, i)
				}
			}
		} else {
			for i := 0; i < lastGroupStart; i++ {
				p := &programs[i]
				if !p.Start.IsZero() && !p.Stop.IsZero() && p.Stop.After(start) {
					preMatches = append(preMatches, i)
				}
			}
		}
		for i := lastGroupStart; i < firstInWindow; i++ {
			p := &programs[i]
			if p.Start.IsZero() {
				continue
			}
			stop := EffectiveStopSorted(programs, i)
			if !stop.IsZero() && stop.After(start) {
				preMatches = append(preMatches, i)
			}
		}
	}
	out := make([]Programme, 0, len(preMatches)+(upper-firstInWindow))
	for _, i := range preMatches {
		p := programs[i]
		if p.Stop.IsZero() {
			stop := EffectiveStopSorted(programs, i)
			if !stop.IsZero() && !stop.Before(end) {
				p.Stop = stop
			}
		}
		if offset != 0 {
			p.Start = p.Start.Add(offset)
			if !p.Stop.IsZero() {
				p.Stop = p.Stop.Add(offset)
			}
		}
		out = append(out, p)
	}
	for i := firstInWindow; i < upper; i++ {
		p := &programs[i]
		if p.Start.IsZero() {
			continue
		}
		var stop time.Time
		if !p.Stop.IsZero() {
			if !p.Stop.After(start) {
				continue
			}
		} else {
			stop = EffectiveStopSorted(programs, i)
			if !stop.IsZero() && !stop.After(start) {
				continue
			}
		}
		cp := *p
		if cp.Stop.IsZero() && !stop.IsZero() && !stop.Before(end) {
			cp.Stop = stop
		}
		if offset != 0 {
			cp.Start = cp.Start.Add(offset)
			if !cp.Stop.IsZero() {
				cp.Stop = cp.Stop.Add(offset)
			}
		}
		out = append(out, cp)
	}
	return out
}

// ApplyTVGShift shifts programme Start and Stop by the channel's tvg-shift
// hours ("+1", "-2", "+0.5"). It never mutates the input: a shifted copy is
// returned for a valid nonzero offset and the original slice otherwise.
func ApplyTVGShift(programs []Programme, tvgShift string) []Programme {
	offset, ok := ParseTVGShift(tvgShift)
	if !ok || offset == 0 || len(programs) == 0 {
		return programs
	}
	shifted := slices.Clone(programs)
	shiftProgrammes(shifted, offset)
	return shifted
}

// shiftProgrammes reports whether an unshifted zero start could disrupt
// the ordering of shifted starts.
func shiftProgrammes(programs []Programme, offset time.Duration) (hasZeroStart bool) {
	for i := range programs {
		if !programs[i].Start.IsZero() {
			programs[i].Start = programs[i].Start.Add(offset)
		} else {
			hasZeroStart = true
		}
		if !programs[i].Stop.IsZero() {
			programs[i].Stop = programs[i].Stop.Add(offset)
		}
	}
	return hasZeroStart
}

// ParseTVGShift parses APTV's tvg-shift value: signed decimal hours ("+1",
// "-2", "+0.5") or signed HH:MM ("+01:30").
func ParseTVGShift(raw string) (time.Duration, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	sign := 1.0
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		sign, s = -1, s[1:]
	}
	if s == "" || strings.ContainsAny(s, "+-_") {
		return 0, false
	}
	if hoursPart, minutesPart, hasColon := strings.Cut(s, ":"); hasColon {
		hours, errH := strconv.Atoi(hoursPart)
		minutes, errM := strconv.Atoi(minutesPart)
		if errH != nil || errM != nil || hours < 0 || minutes < 0 || minutes >= 60 || hours > 24*7 || (hours == 24*7 && minutes != 0) {
			return 0, false
		}
		return time.Duration(sign * (float64(hours)*float64(time.Hour) + float64(minutes)*float64(time.Minute))), true
	}
	if strings.Trim(s, "0123456789.") != "" {
		return 0, false
	}
	hours, err := strconv.ParseFloat(s, 64)
	if err != nil || hours > 24*7 {
		return 0, false
	}
	return time.Duration(sign * hours * float64(time.Hour)), true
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

func startsAscending(programs []Programme) bool {
	for i := 1; i < len(programs); i++ {
		if programs[i].Start.Before(programs[i-1].Start) {
			return false
		}
	}
	return true
}

// FindNowNextSorted is FindNowNext for programmes sorted ascending by Start, as
// every guide parser stores them. It uses sort.Search to jump to the newest
// started programme group instead of rescanning the slice, and then matches
// FindNowNext's rules exactly: an open-ended programme is current only while its
// start is the latest started one, and among equal-start active programmes the
// first in feed order wins.
func FindNowNextSorted(programs []Programme, now time.Time) (current *Programme, next *Programme) {
	nextIdx := sort.Search(len(programs), func(i int) bool {
		return programs[i].Start.After(now)
	})
	newest := nextIdx - 1
	for nextIdx < len(programs) && programs[nextIdx].Start.IsZero() {
		nextIdx++
	}
	if nextIdx < len(programs) {
		next = &programs[nextIdx]
	}
	for last := newest; last >= 0; {
		start := programs[last].Start
		first := last
		for first > 0 && programs[first-1].Start.Equal(start) {
			first--
		}
		if start.IsZero() {
			if last == newest {
				newest = first - 1
			}
			last = first - 1
			continue
		}
		openIdx, stopIdx := -1, -1
		for i := first; i <= last; i++ {
			p := &programs[i]
			if p.Stop.IsZero() {
				// Only the newest started group may supply the open-ended
				// current programme; an older open programme already ended when
				// a later programme started.
				if last == newest && openIdx < 0 {
					openIdx = i
				}
				continue
			}
			if stopIdx < 0 && p.Stop.After(now) {
				stopIdx = i
			}
		}
		switch {
		case openIdx >= 0 && (stopIdx < 0 || openIdx < stopIdx):
			current = &programs[openIdx]
		case stopIdx >= 0:
			current = &programs[stopIdx]
		}
		if current != nil {
			break
		}
		last = first - 1
	}
	return current, next
}

// EffectiveStopSorted is EffectiveStop for programmes sorted ascending by Start.
// It skips the full ascending-order verification EffectiveStop performs for
// arbitrary slices, so an open-ended programme resolves its end in O(1) for
// distinct starts and O(log N) when duplicate starts exist.
func EffectiveStopSorted(programs []Programme, idx int) time.Time {
	if idx < 0 || idx >= len(programs) {
		return time.Time{}
	}
	p := &programs[idx]
	if !p.Stop.IsZero() {
		return p.Stop
	}
	next := idx + 1
	if next >= len(programs) {
		return time.Time{}
	}
	if programs[next].Start.After(p.Start) {
		return programs[next].Start
	}
	rest := programs[next:]
	if i := sort.Search(len(rest), func(i int) bool {
		return rest[i].Start.After(p.Start)
	}); i < len(rest) {
		return rest[i].Start
	}
	return time.Time{}
}

// NormalizeChannelName normalizes provider spelling and common resolution suffixes.
func NormalizeChannelName(name string) string {
	name = normalizeChannelSpelling(name)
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

func canonicalFoldRune(r rune) rune {
	smallest := r
	for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
		smallest = min(smallest, next)
	}
	return unicode.ToLower(smallest)
}

func normalizeChannelSpelling(name string) string {
	ascii := true
	needsChange := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 0x80 {
			ascii = false
			break
		}
		if (c >= 'A' && c <= 'Z') || c == ' ' || (c >= '\t' && c <= '\r') {
			needsChange = true
		}
	}
	if ascii {
		if !needsChange {
			return name
		}
		var scratch [64]byte
		var buf []byte
		if len(name) <= len(scratch) {
			buf = scratch[:0]
		} else {
			buf = make([]byte, 0, len(name))
		}
		for i := 0; i < len(name); i++ {
			c := name[i]
			if c == ' ' || (c >= '\t' && c <= '\r') {
				continue
			}
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf = append(buf, c)
		}
		return string(buf)
	}
	return strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			r -= '！' - '!'
		}
		if unicode.IsSpace(r) {
			return -1
		}
		if r < 0x80 {
			if r >= 'A' && r <= 'Z' {
				return r + ('a' - 'A')
			}
			return r
		}
		return unicode.ToLower(canonicalFoldRune(r))
	}, name)
}

var qualitySuffixes = []string{
	"50fps", "60fps", "1080p", "1080i", "720p", "hevc", "h.265", "h.264", "h265", "h264",
	"4k", "8k", "uhd", "fhd", "hd", "sd", "超高清", "高清", "超清", "标清", "蓝光",
}

// An ASCII final byte can match only suffixes ending in that byte (ignoring
// case). Non-ASCII endings still use EqualFold for Unicode equivalents.
var asciiQualitySuffixEndings = func() [128]bool {
	var endings [128]bool
	for _, suffix := range qualitySuffixes {
		last := suffix[len(suffix)-1]
		if last < byte(len(endings)) {
			endings[last] = true
		}
	}
	return endings
}()

func stripQuality(name string) string {
	for _, pair := range [][2]string{{"(", ")"}, {"[", "]"}, {"【", "】"}} {
		if inside, ok := strings.CutSuffix(name, pair[1]); ok {
			if at := strings.LastIndex(inside, pair[0]); at >= 0 {
				base := trimQualitySeparator(name[:at])
				qualifier := normalizeChannelSpelling(inside[at+len(pair[0]):])
				if base != "" && qualifier != "" {
					var resolution string
					for qualifier != "" {
						rest, suffix := cutQualitySuffix(qualifier)
						if suffix == "" {
							return name
						}
						if suffix == "4k" || suffix == "8k" {
							resolution = suffix
						}
						qualifier = strings.TrimRight(rest, ",/+·")
					}
					if resolution != "" && isCCTVResolutionBase(base) {
						return base[:4] + resolution
					}
					return base
				}
			}
			return name
		}
	}
	base, suffix := cutQualitySuffix(name)
	if base == "" || suffix == "" {
		return name
	}
	if (suffix == "4k" || suffix == "8k") && isCCTVResolutionBase(base) {
		return base[:4] + name[len(name)-len(suffix):]
	}
	return base
}

func isCCTVResolutionBase(name string) bool {
	if len(name) < 4 || !strings.EqualFold(name[:4], "cctv") {
		return false
	}
	for !strings.EqualFold(name, "cctv") {
		base, suffix := cutQualitySuffix(name)
		if suffix == "" {
			return false
		}
		name = base
	}
	return true
}

func cutQualitySuffix(name string) (base, suffix string) {
	if name == "" {
		return name, ""
	}
	last := name[len(name)-1]
	if last < byte(len(asciiQualitySuffixEndings)) && !asciiQualitySuffixEndings[last|0x20] {
		return name, ""
	}
	for _, suffix := range qualitySuffixes {
		if i := len(name) - len(suffix); i >= 0 && strings.EqualFold(name[i:], suffix) {
			return trimQualitySeparator(name[:i]), suffix
		}
	}
	return name, ""
}

func trimQualitySeparator(value string) string {
	return strings.TrimRightFunc(value, func(r rune) bool { return r == '-' || r == '_' || unicode.IsSpace(r) })
}

func sortProgrammes(programs []Programme) {
	if !startsAscending(programs) {
		slices.SortStableFunc(programs, func(a, b Programme) int { return a.Start.Compare(b.Start) })
	}
}

// foldKey uses the same equivalence classes as strings.EqualFold for exact lookups.
func foldKey(value string) string {
	// ASCII fast path: fold ASCII letters to lowercase (matching canonicalFoldRune)
	// so already-lowercase XMLTV IDs allocate nothing.
	start, end := 0, len(value)
	for start < end && value[start] < 0x80 && isASCIISpace(value[start]) {
		start++
	}
	for end > start && value[end-1] < 0x80 && isASCIISpace(value[end-1]) {
		end--
	}
	trimmed := value[start:end]
	ascii, needsFold := true, false
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b >= 0x80 {
			ascii = false
			break
		}
		if b >= 'A' && b <= 'Z' {
			needsFold = true
		}
	}
	if ascii {
		if !needsFold {
			return trimmed
		}
		var scratch [64]byte
		var buf []byte
		if len(trimmed) <= len(scratch) {
			buf = scratch[:len(trimmed)]
		} else {
			buf = make([]byte, len(trimmed))
		}
		for i := 0; i < len(trimmed); i++ {
			b := trimmed[i]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			buf[i] = b
		}
		return string(buf)
	}
	return strings.Map(canonicalFoldRune, strings.TrimSpace(value))
}

type guideEntry struct {
	guide            *Guide
	nativeHops       map[string]string
	hopsStripped     bool
	diskBacked       bool
	exactIDs         map[string]string              // XMLTV id verbatim -> canonical id
	foldedIDs        map[string]string              // case-folded id -> canonical id when unique
	ambiguous        map[string]bool                // case-folded ids claimed by several channels
	names            map[string]string              // folded display-name -> canonical id, or "" if ambiguous
	normalizedNames  map[string]string              // normalized display-name -> canonical id, or "" if ambiguous
	ambiguousNormIDs map[string]map[string]struct{} // normalized display-name -> set of colliding channel IDs (lazily allocated)
	normalizedIDs    map[string]string              // normalized XMLTV id -> canonical id, or "" if ambiguous
	programmes       int
	lastUsed         time.Time
}

// addID indexes an XMLTV id exactly and, separately, case-insensitively while
// tracking folded keys that more than one channel claims.
func (entry *guideEntry) addID(id, programID, key string) {
	if id == "" {
		return
	}
	entry.exactIDs[id] = programID
	if entry.ambiguous[key] {
		return
	}
	if existing, ok := entry.foldedIDs[key]; ok && existing != programID {
		entry.ambiguous[key] = true
		delete(entry.foldedIDs, key)
		return
	}
	entry.foldedIDs[key] = programID
}

func indexGuide(guide *Guide) *guideEntry {
	nameCap := 0
	for i := range guide.Channels {
		nameCap += len(guide.Channels[i].Names)
	}
	if nameCap < len(guide.Channels) {
		nameCap = len(guide.Channels)
	}
	entry := &guideEntry{
		guide:           guide,
		exactIDs:        make(map[string]string, len(guide.ProgramsByChannel)),
		foldedIDs:       make(map[string]string, len(guide.ProgramsByChannel)),
		ambiguous:       make(map[string]bool),
		names:           make(map[string]string, nameCap),
		normalizedNames: make(map[string]string, nameCap),
		normalizedIDs:   make(map[string]string, len(guide.ProgramsByChannel)),
	}
	addUnique := func(index map[string]string, key, id string) {
		if key == "" || id == "" {
			return
		}
		if existing, ok := index[key]; !ok {
			index[key] = id
		} else if existing != id {
			index[key] = ""
		}
	}
	addName := func(name, id string) {
		folded := foldKey(name)
		addUnique(entry.names, folded, id)
		norm := NormalizeChannelName(folded)
		if norm == "" || id == "" {
			return
		}
		if existing, ok := entry.normalizedNames[norm]; !ok {
			entry.normalizedNames[norm] = id
		} else if existing != id {
			if entry.ambiguousNormIDs == nil {
				entry.ambiguousNormIDs = make(map[string]map[string]struct{})
			}
			set := entry.ambiguousNormIDs[norm]
			if set == nil {
				set = make(map[string]struct{}, 2)
				entry.ambiguousNormIDs[norm] = set
			}
			if existing != "" {
				set[existing] = struct{}{}
				entry.normalizedNames[norm] = ""
			}
			set[id] = struct{}{}
		}
	}
	// Resolve programme references that differ in case only when one channel
	// and one set of programmes claim that folded spelling.
	for id, programs := range guide.ProgramsByChannel {
		if len(programs) != 0 {
			key := foldKey(id)
			entry.addID(id, id, key)
			entry.programmes += len(programs)
		}
	}
	channelIDs := make(map[string]string, len(guide.Channels))
	foldedChIDs := make([]string, len(guide.Channels))
	for i := range guide.Channels {
		chID := guide.Channels[i].ID
		key := foldKey(chID)
		foldedChIDs[i] = key
		if existing, ok := channelIDs[key]; !ok {
			channelIDs[key] = chID
		} else if existing != chID {
			channelIDs[key] = ""
		}
	}
	for key, id := range channelIDs {
		if id == "" {
			entry.ambiguous[key] = true
			delete(entry.foldedIDs, key)
		}
	}
	for i := range guide.Channels {
		ch := &guide.Channels[i]
		id := ch.ID
		if len(guide.ProgramsByChannel[id]) == 0 {
			key := foldedChIDs[i]
			if entry.ambiguous[key] || channelIDs[key] != ch.ID {
				continue
			}
			id = entry.foldedIDs[key]
			if id == "" {
				continue
			}
			entry.addID(ch.ID, id, key)
		}
		for _, name := range ch.Names {
			addName(name, id)
		}
	}
	// addUnique is commutative and order-independent, so indexing every exactIDs
	// entry once covers both declared and undeclared channels without sorting or
	// recomputing NormalizeChannelName on declared IDs.
	for id, programID := range entry.exactIDs {
		addUnique(entry.normalizedIDs, NormalizeChannelName(id), programID)
	}
	return entry
}

func (entry *guideEntry) match(ch model.Channel) ([]Programme, string, string) {
	if value := ch.TvgID(); value != "" {
		// Exact XMLTV ids always win; a case-folded fallback is used only when
		// no exact id exists and the folded key maps to a single channel.
		if id := entry.exactIDs[value]; id != "" {
			return entry.guide.ProgramsByChannel[id], model.KeyTvgID, value
		}
		key := foldKey(value)
		if !entry.ambiguous[key] {
			if id := entry.foldedIDs[key]; id != "" {
				return entry.guide.ProgramsByChannel[id], model.KeyTvgID, value
			}
		}
	}
	candidates := [2]struct{ field, value string }{
		{model.KeyTvgName, ch.TvgName()}, {model.KeyName, ch.Name()},
	}
	var ambiguousName [2]bool
	for i, candidate := range candidates {
		if candidate.value == "" {
			continue
		}
		if id, ok := entry.names[foldKey(candidate.value)]; ok {
			if id != "" {
				return entry.guide.ProgramsByChannel[id], candidate.field, candidate.value
			}
			ambiguousName[i] = true
		}
	}
	for i, candidate := range candidates {
		if ambiguousName[i] || candidate.value == "" {
			continue
		}
		norm := NormalizeChannelName(candidate.value)
		normNameID, hasNormName := entry.normalizedNames[norm]
		normAmbiguous := hasNormName && normNameID == ""

		id := entry.exactIDs[candidate.value]
		if id == "" {
			key := foldKey(candidate.value)
			if !entry.ambiguous[key] {
				id = entry.foldedIDs[key]
			}
		}
		if id != "" {
			// An ambiguous normalized display name between two *other* channels must
			// never block a unique exact/folded XMLTV ID match. Only suppress when the
			// matched ID is itself one of the channels colliding on that normalized name.
			if normAmbiguous {
				if _, collides := entry.ambiguousNormIDs[norm][id]; collides {
					continue
				}
			}
			return entry.guide.ProgramsByChannel[id], candidate.field, candidate.value
		}
		if normAmbiguous {
			continue
		}
		id = normNameID
		if id == "" {
			id = entry.normalizedIDs[norm]
		}
		if id != "" {
			return entry.guide.ProgramsByChannel[id], candidate.field, candidate.value
		}
	}
	return nil, "", ""
}
