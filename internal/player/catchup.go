package player

import (
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/source"
)

// LookBackProgram is one scheduled programme in a channel's catchup timeline
// (APTV Ch. 7.7). Sessions carry the programmes that follow the active one so
// continuous catchup playback can roll forward without going back to the guide.
type LookBackProgram struct {
	HasXtreamClock bool
	Title          string
	Start          time.Time
	End            time.Time
	ProgressID     string
}

func (p LookBackProgram) ongoing(now time.Time) bool {
	return p.End.IsZero() || p.End.After(now)
}

// LookBackSession tracks an active catchup/timeshift playback window (APTV Ch. 7.7).
type LookBackSession struct {
	ChannelKey          string
	ProgramTitle        string
	ProgramStart        time.Time
	ProgramEnd          time.Time
	CatchupURL          string
	ProgressID          string
	IsShift             bool
	FollowsLiveTimeline bool
	// FollowingPrograms lists the programmes scheduled after the active one, in
	// chronological order. AdvanceToNextProgram consumes them as playback rolls
	// forward.
	FollowingPrograms []LookBackProgram
	// PlaybackBaseline is the offset, in seconds, from ProgramStart that the
	// current playback position corresponds to.
	PlaybackBaseline float64
}

// lookBackLiveTransitionWindow is how close to ProgramEnd a followed
// programme must be before playback hands over to the live edge, so the
// switch happens during the last moments instead of mid-programme.
const lookBackLiveTransitionWindow = 15 * time.Second

// noFutureCatchup reports whether no following programme extends past now, so
// leaving catchup and joining the live edge would lose nothing. Programmes
// that duplicate the active programme's start are ignored.
func (s *LookBackSession) noFutureCatchup(now time.Time) bool {
	for _, p := range s.FollowingPrograms {
		if p.Start.Equal(s.ProgramStart) {
			continue
		}
		if p.ongoing(now) {
			return false
		}
	}
	return true
}

// LookBackNearEndAction is the next playback step for a catchup session.
type LookBackNearEndAction uint8

const (
	LookBackNearEndNone LookBackNearEndAction = iota
	LookBackNearEndAdvance
	LookBackNearEndLive
)

// NearEndAction gives a started queued programme priority at the playback
// near-end boundary. A live-following session with no started queued programme
// may hand over at its scheduled end, or slightly early when nearEnd is true.
func (s *LookBackSession) NearEndAction(now time.Time, nearEnd bool) LookBackNearEndAction {
	if s == nil {
		return LookBackNearEndNone
	}
	if next, queued := s.NextFollowingProgram(now); queued {
		if nearEnd && (s.FollowsLiveTimeline || !next.ongoing(now)) {
			return LookBackNearEndAdvance
		}
		return LookBackNearEndNone
	}
	if !s.FollowsLiveTimeline {
		return LookBackNearEndNone
	}
	if !s.ProgramEnd.IsZero() && !now.Before(s.ProgramEnd) {
		return LookBackNearEndLive
	}
	if nearEnd && (s.ProgramEnd.IsZero() || s.ProgramEnd.Sub(now) <= lookBackLiveTransitionWindow) && s.noFutureCatchup(now) {
		return LookBackNearEndLive
	}
	return LookBackNearEndNone
}

// ShouldTransitionToLive reports whether catchup playback should hand over to
// the channel's live stream (APTV Ch. 7.7).
func (s *LookBackSession) ShouldTransitionToLive(now time.Time, nearEnd bool) bool {
	return s.NearEndAction(now, nearEnd) == LookBackNearEndLive
}

// NextFollowingProgram returns the first programme in FollowingPrograms that
// has already begun at now and is not the active programme. It does not
// consume the entry; AdvanceToNextProgram pops it once playback has moved on.
// A nil session or an empty list reports false.
func (s *LookBackSession) NextFollowingProgram(now time.Time) (LookBackProgram, bool) {
	if s == nil {
		return LookBackProgram{}, false
	}
	for _, p := range s.FollowingPrograms {
		if p.Start.After(now) {
			continue
		}
		if p.Start.Equal(s.ProgramStart) {
			continue
		}
		return p, true
	}
	return LookBackProgram{}, false
}

// sameLookBackProgram compares programmes by schedule identity and title so a
// programme popped from FollowingPrograms survives time zone differences in
// the stored instants.
func sameLookBackProgram(a, b LookBackProgram) bool {
	return a.Title == b.Title && a.Start.Equal(b.Start) && a.End.Equal(b.End) && a.ProgressID == b.ProgressID
}

// AdvanceToNextProgram rolls continuous catchup playback forward (APTV Ch. 7.7).
// When the session follows the live timeline and has caught up with live it
// reports switchedToLive with no next session. Otherwise the next programme
// that has already begun is expanded through BuildCatchupURL into a fresh
// session, the consumed entries are popped from FollowingPrograms, and ok is
// true. Nothing is consumed when no transition is possible.
func (s *LookBackSession) AdvanceToNextProgram(
	ch model.Channel,
	cfgCatchup, cfgCatchupSource string,
	replacePLTV bool,
	now time.Time,
) (next *LookBackSession, switchedToLive bool, ok bool) {
	if s == nil {
		return nil, false, false
	}
	prog, found := s.NextFollowingProgram(now)
	if !found {
		if s.ShouldTransitionToLive(now, true) {
			return nil, true, true
		}
		return nil, false, false
	}
	ongoing := prog.ongoing(now)
	if ongoing && !s.FollowsLiveTimeline {
		// A programme that is still airing can only be joined from a session
		// that is itself tracking the live timeline; otherwise the guide data
		// is already stale and the caller should re-resolve the programme.
		return nil, false, false
	}
	catchupURL, built := prog.catchupURLAt(ch, cfgCatchup, cfgCatchupSource, now, replacePLTV)
	if !built {
		return nil, false, false
	}
	remaining := make([]LookBackProgram, 0, len(s.FollowingPrograms))
	popped := false
	for _, p := range s.FollowingPrograms {
		if !popped && sameLookBackProgram(p, prog) {
			popped = true
			continue
		}
		if p.Start.Equal(s.ProgramStart) {
			// Drop stale copies of the programme playback just left.
			continue
		}
		remaining = append(remaining, p)
	}
	s.FollowingPrograms = remaining
	// Classify the next window by the rule that built its URL, not by the
	// window playback is leaving: a channel can switch between template-less
	// shift playback and a bounded archive template, and the two have
	// different finiteness and live-edge semantics.
	mode, template := ch.CatchupRule(cfgCatchup, cfgCatchupSource)
	next = &LookBackSession{
		ChannelKey:          s.ChannelKey,
		ProgramTitle:        prog.Title,
		ProgramStart:        prog.Start,
		ProgramEnd:          prog.End,
		CatchupURL:          catchupURL,
		ProgressID:          prog.ProgressID,
		IsShift:             mode == "shift" && template == "",
		FollowsLiveTimeline: ongoing,
		FollowingPrograms:   append([]LookBackProgram(nil), remaining...),
	}
	return next, false, true
}

// IsFiniteCatchup reports whether a catchup window is a bounded past archive
// whose HLS output will never grow again. Only completed programmes qualify.
// Live-following catchups always stay non-finite, and so does template-less
// "shift" catchup: catchupURLAt builds that URL from the programme start and
// the live edge (utc/lutc) with no end bound, so even a completed programme
// leaves a window the origin keeps appending to. Such windows must keep rolling
// HLS segments instead of finite output (hls_list_size=0, which retains every
// segment and would grow the temp directory without bound).
func IsFiniteCatchup(ch model.Channel, cfgCatchup, cfgCatchupSource string, start, end, now time.Time, followsLive bool) bool {
	mode, template := ch.CatchupRule(cfgCatchup, cfgCatchupSource)
	raw, ok := buildCatchupURLAt(ch, cfgCatchup, cfgCatchupSource, start, end, now, false)
	if !ok {
		// Callers can also classify a channel that already points at an archive.
		raw = ch.URL()
	}
	session := LookBackSession{
		ProgramStart: start, ProgramEnd: end, CatchupURL: raw,
		IsShift: mode == "shift" && template == "", FollowsLiveTimeline: followsLive,
	}
	return session.IsFinite(now)
}

// IsFinite reports whether this catchup session is a bounded past archive.
// Live-following sessions and template-less shift sessions report false so
// callers keep rolling segment deletion enabled.
func (s *LookBackSession) IsFinite(now time.Time) bool {
	return s != nil && !s.IsShift && !s.FollowsLiveTimeline &&
		!s.ProgramEnd.IsZero() && !s.ProgramEnd.After(now) && s.ProgramEnd.After(s.ProgramStart) &&
		!isOpenFlussonicStream(s.CatchupURL)
}

// SupportsCatchup reports whether ch or its owning config has catchup playback configured,
// including APTV's default /PLTV/ catchup stream heuristic.
func SupportsCatchup(ch model.Channel, cfgCatchup, cfgCatchupSource string) bool {
	start := time.Now()
	_, ok := BuildCatchupURL(ch, cfgCatchup, cfgCatchupSource, start, start.Add(time.Hour), false)
	return ok
}

// BuildCatchupURL expands APTV catchup-source placeholders (${(b)X}, ${(e)X}, {utc:X}, {utcend:X},
// ${duration}, ${duration_min}, :utc suffix, strftime tokens, and optional PLTV->TVOD rewrite)
// into a playable lookback URL (APTV Ch. 5.5).
func BuildCatchupURL(
	ch model.Channel,
	cfgCatchup, cfgCatchupSource string,
	start, end time.Time,
	replacePLTVWithTVOD bool,
) (string, bool) {
	return buildCatchupURLAt(ch, cfgCatchup, cfgCatchupSource, start, end, time.Now(), replacePLTVWithTVOD)
}

func buildCatchupURLAt(ch model.Channel, cfgCatchup, cfgCatchupSource string, start, end, now time.Time, replacePLTVWithTVOD bool) (string, bool) {
	return LookBackProgram{Start: start, End: end}.catchupURLAt(ch, cfgCatchup, cfgCatchupSource, now, replacePLTVWithTVOD)
}

// CatchupURL expands the channel template using this programme's guide timing.
func (p LookBackProgram) CatchupURL(ch model.Channel, cfgCatchup, cfgCatchupSource string, replacePLTVWithTVOD bool) (string, bool) {
	return p.catchupURLAt(ch, cfgCatchup, cfgCatchupSource, time.Now(), replacePLTVWithTVOD)
}

const maxCatchupRetentionDays = 36500

// CatchupRetentionDays returns the positive catchup retention window in days
// advertised by ch[source.KeyCatchupDays] (e.g. Xtream tv_archive_duration or
// M3U catchup-days), or 0 when unset or invalid.
func CatchupRetentionDays(ch model.Channel) int {
	raw := strings.TrimSpace(ch[source.KeyCatchupDays])
	if raw == "" {
		return 0
	}
	days, err := strconv.Atoi(raw)
	if err != nil || days <= 0 {
		return 0
	}
	if days > maxCatchupRetentionDays {
		return maxCatchupRetentionDays
	}
	return days
}

func (p LookBackProgram) catchupURLAt(ch model.Channel, cfgCatchup, cfgCatchupSource string, now time.Time, replacePLTVWithTVOD bool) (string, bool) {
	start, end := p.Start, p.End
	baseURL := ch.URL()
	mode, tpl := ch.CatchupRule(cfgCatchup, cfgCatchupSource)
	switch mode {
	case "none", "disabled", "off":
		return "", false
	}
	if days := CatchupRetentionDays(ch); days > 0 && !start.IsZero() && !now.IsZero() {
		cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
		if start.Before(cutoff) {
			return "", false
		}
	}

	hasEnd := !end.IsZero() && end.After(start)
	ended := hasEnd && !end.After(now)
	if !hasEnd {
		if now.After(start) {
			end = now
		} else {
			end = start.Add(time.Hour)
		}
	}
	end = end.In(start.Location())
	durationSec := max(60, int64(end.Sub(start).Seconds()))
	xtream := mode == "xc" || mode == "xtream"

	var raw string
	switch {
	case tpl != "":
		if xtream {
			tpl = prepareXtreamCatchupTemplate(tpl, start, end, ch[model.KeyStreamID] != "", p.HasXtreamClock)
		}
		expanded := m3u.ExpandCatchupURL(tpl, start, end)
		suffix := strings.TrimSpace(expanded)
		target, _, _ := strings.Cut(suffix, "#")
		target, _, _ = strings.Cut(target, "?")
		// A bare query suffix can never stand alone as a stream URL, and it is a
		// query fragment of the channel URL rather than a replacement reference.
		// Append it in every catch-up mode so shift/flussonic/xtream/vod routes
		// keep the provider's own query (tokens, credentials) instead of letting
		// RFC 3986 resolution replace the query or overwrite the last path segment.
		if baseURL != "" && ((mode == "append" && !strings.Contains(target, "://") && !strings.HasPrefix(target, "//")) ||
			isCatchupQuerySuffix(suffix)) {
			raw = appendCatchupTemplate(baseURL, suffix)
		} else {
			raw = strings.TrimSpace(expanded)
			if strings.ContainsRune(raw, '\\') {
				return "", false
			}
			ref, err := url.Parse(raw)
			if err != nil {
				return "", false
			}
			if !ref.IsAbs() {
				base, err := url.Parse(baseURL)
				if err != nil || !base.IsAbs() {
					return "", false
				}
				raw = base.ResolveReference(ref).String()
			}
		}
	case xtream:
		raw = buildXtreamCatchup(ch, start, xtreamCatchupMinutes(floorCatchupMinute(start), end))
	case (mode == "flussonic" || mode == "flussonic-hls" || mode == "flussonic-ts" || mode == "fs") && baseURL != "":
		if ended {
			durationSec = end.Unix() - start.Unix()
			if end.Nanosecond() != 0 {
				durationSec++
			}
		}
		raw = buildFlussonicCatchup(baseURL, start, durationSec, ended)
	case mode == "shift" && baseURL != "":
		base, fragment, hasFragment := strings.Cut(baseURL, "#")
		stream, query, _ := strings.Cut(base, "?")
		query = replaceCatchupQueryPair(query, "utc", strconv.FormatInt(start.Unix(), 10), "lutc", strconv.FormatInt(now.Unix(), 10))
		raw = withCatchupFragment(stream+"?"+query, fragment, hasFragment)
	case hasPLTVPath(baseURL):
		// Default APTV /PLTV/ playseek convention when no explicit catchup-source is present.
		raw = appendCatchupQuery(baseURL, "playseek="+start.Format("20060102150405")+"-"+end.Format("20060102150405"))
	default:
		return "", false
	}

	if strings.ContainsRune(raw, '\\') {
		return "", false
	}
	if replacePLTVWithTVOD {
		raw = rewritePLTVToTVOD(raw)
	}
	raw = strings.TrimSpace(raw)
	if !m3u.IsSupportedStreamURL(raw) {
		return "", false
	}
	target, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	normTarget := source.NormalizeMediaHost(target.Hostname())
	if normTarget == "" {
		return "", false
	}
	if isLocalCatchupHost(normTarget) {
		base, err := url.Parse(baseURL)
		if err != nil || !isLocalCatchupHost(base.Hostname()) {
			return "", false
		}
	}
	return raw, true
}

func isLocalCatchupHost(host string) bool {
	norm := source.NormalizeMediaHost(host)
	return norm != "" && source.IsRestrictedMediaHost(norm)
}

func floorCatchupMinute(t time.Time) time.Time {
	return t.Add(-time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
}

func xtreamCatchupMinutes(start, end time.Time) int64 {
	d := end.Sub(start)
	minutes := int64(d / time.Minute)
	if d%time.Minute != 0 {
		minutes++
	}
	return max(1, minutes)
}

func prepareXtreamCatchupTemplate(tpl string, start, end time.Time, imported, hasXtreamClock bool) string {
	const startField = "&start=${(b)yyyy-MM-dd:HH-mm"
	endpoint, _, _ := strings.Cut(tpl, "?")
	before, after, hasStart := strings.Cut(tpl, startField)
	zone, rest, hasFormatEnd := strings.Cut(after, "}")
	if imported && strings.HasSuffix(endpoint, "/streaming/timeshift.php") && hasStart && hasFormatEnd {
		// A clock supplied by the panel may differ from its offset at import.
		if hasXtreamClock {
			offset, numeric := strings.CutPrefix(zone, "|")
			_, offsetErr := time.Parse("-07:00", offset)
			if zone == ":utc" || (numeric && offsetErr == nil) {
				tpl = before + startField + "}" + rest
			}
		}
		start = floorCatchupMinute(start)
	}
	minutes := strconv.FormatInt(xtreamCatchupMinutes(start, end), 10)
	tpl = strings.ReplaceAll(tpl, "${duration_min}", minutes)
	return strings.ReplaceAll(tpl, "{duration_min}", minutes)
}

// isCatchupQuerySuffix reports whether a template is a bare query suffix that
// has to be appended to the channel URL instead of replacing it. Both "?" and
// "&" introduce one: APTV playlists write `&utc={utc}` as readily as
// `?utc={utc}`, and neither can stand alone as a stream URL.
func isCatchupQuerySuffix(expanded string) bool {
	return strings.HasPrefix(expanded, "?") || strings.HasPrefix(expanded, "&")
}

func appendCatchupQuery(baseURL, query string) string {
	base, fragment, hasFragment := strings.Cut(baseURL, "#")
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	if hasFragment {
		return base + sep + query + "#" + fragment
	}
	return base + sep + query
}

// Keep provider parameters byte-for-byte, including their order and escapes.
func replaceCatchupQueryPair(query, firstKey, firstValue, secondKey, secondValue string) string {
	var fields []string
	if query != "" {
		for field := range strings.SplitSeq(query, "&") {
			key, _, _ := strings.Cut(field, "=")
			name, _ := url.QueryUnescape(key)
			if name != firstKey && name != secondKey {
				fields = append(fields, field)
			}
		}
	}
	return strings.Join(append(fields, firstKey+"="+firstValue, secondKey+"="+secondValue), "&")
}

func appendCatchupTemplate(baseURL, expanded string) string {
	base, fragment, hasFragment := strings.Cut(baseURL, "#")
	suffix, override, hasOverride := strings.Cut(expanded, "#")
	if hasOverride {
		fragment, hasFragment = override, true
	}
	if strings.HasPrefix(suffix, "?") || strings.HasPrefix(suffix, "&") {
		// A bare "?" or "&" carries no query content. Appending its empty
		// remainder would still add a separator (and turn "?key=1" into
		// "?key=1&"), changing the request; leave the original query untouched
		// while still honoring a fragment override such as "?#newfrag".
		if query := strings.TrimLeft(suffix, "?&"); query != "" {
			base = appendCatchupQuery(base, query)
		}
	} else {
		path, baseQuery, hasBaseQuery := strings.Cut(base, "?")
		pathSuffix, suffixQuery, hasSuffixQuery := strings.Cut(suffix, "?")
		base = path + pathSuffix
		if hasBaseQuery {
			base += "?" + baseQuery
		}
		if hasSuffixQuery {
			base = appendCatchupQuery(base, suffixQuery)
		}
	}
	return withCatchupFragment(base, fragment, hasFragment)
}

func withCatchupFragment(base, fragment string, hasFragment bool) string {
	if hasFragment {
		return base + "#" + fragment
	}
	return base
}

func buildXtreamCatchup(ch model.Channel, start time.Time, durationMin int64) string {
	window := "/" + strconv.FormatInt(durationMin, 10) + "/" + start.Format("2006-01-02:15-04") + "/"
	base := ch.URL()
	ext := ".ts"
	if m3u.IsValidHTTPURL(base) {
		u, _ := url.Parse(base)
		escaped := u.EscapedPath()
		segments := strings.Split(strings.TrimPrefix(escaped, "/"), "/")
		n := len(segments)
		if n == 3 || (n > 3 && segments[n-4] == "live") {
			user, pass, stream := segments[n-3], segments[n-2], segments[n-1]
			streamExt := path.Ext(stream)
			if user != "" && pass != "" && streamExt != "" && stream != streamExt {
				root := ""
				if n > 4 {
					root = "/" + strings.Join(segments[:n-4], "/")
				}
				setCatchupEscapedPath(u, root+"/timeshift/"+user+"/"+pass+window+stream)
				return u.String()
			}
		}
		if suffix := strings.ToLower(path.Ext(u.Path)); suffix == ".m3u8" || suffix == ".ts" {
			ext = suffix
		}
	}
	server := strings.TrimSpace(ch[model.KeyXtreamServer])
	user, pass := strings.TrimSpace(ch[model.KeyXtreamUser]), strings.TrimSpace(ch[model.KeyXtreamPass])
	stream := strings.TrimSpace(ch[model.KeyStreamID])
	if !m3u.IsValidHTTPURL(server) || user == "" || pass == "" || stream == "" {
		return ""
	}
	u, _ := url.Parse(server)
	// The endpoint's own query and fragment address the portal script, never
	// the timeshift stream the path below describes. Carrying them over would
	// paste `?username=u&password=p#frag` onto a URL whose path
	// already names the user and password.
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	root := xtreamPortalRoot(u.EscapedPath())
	setCatchupEscapedPath(u, root+"/timeshift/"+url.PathEscape(user)+"/"+url.PathEscape(pass)+window+url.PathEscape(stream)+ext)
	return u.String()
}

// xtreamPortalAPIEndpoints are the endpoint scripts an Xtream portal address is
// normally spelled with, along with the directory each one may sit in. Matching
// is case-insensitive, because a portal answers the same way whether the
// playlist spells its endpoint `player_api.php` or `PLAYER_API.PHP`.
var xtreamPortalAPIEndpoints = []struct {
	suffix, dir string
}{
	{"/player_api.php", "/player"},
	{"/get.php", ""},
	{"/xmltv.php", ""},
}

// xtreamPortalRoot turns a portal endpoint address into the portal root that
// timeshift paths are built under.
func xtreamPortalRoot(escapedPath string) string {
	root := strings.TrimRight(escapedPath, "/")
	for _, endpoint := range xtreamPortalAPIEndpoints {
		n := len(endpoint.suffix)
		if len(root) >= n && strings.EqualFold(root[len(root)-n:], endpoint.suffix) {
			root = root[:len(root)-n]
			// The endpoint can advertise itself through its panel directory, and
			// the timeshift stream lives one level above that directory.
			if d := len(endpoint.dir); d > 0 && len(root) >= d && strings.EqualFold(root[len(root)-d:], endpoint.dir) {
				root = root[:len(root)-d]
			}
			return root
		}
	}
	return root
}

func buildFlussonicCatchup(baseURL string, start time.Time, durationSec int64, ended bool) string {
	base, fragment, hasFragment := strings.Cut(baseURL, "#")
	u, err := url.Parse(base)
	if err != nil {
		return baseURL
	}
	p := u.EscapedPath()
	slash := strings.LastIndexByte(p, '/')
	baseName, err := url.PathUnescape(p[slash+1:])
	baseName = strings.ToLower(baseName)
	ts := strconv.FormatInt(start.Unix(), 10)
	dur := strconv.FormatInt(durationSec, 10)
	switch {
	case slash >= 0 && err == nil && baseName == "mpegts":
		name := "timeshift_abs-" + ts
		if ended {
			name = "archive-" + ts + "-" + dur
		}
		setCatchupEscapedPath(u, p[:slash]+"/"+name+".ts")
	case slash >= 0 && err == nil && (baseName == "index.mpd" || baseName == "playlist.m3u8"):
		stem, ext := "archive", ".mpd"
		if baseName == "playlist.m3u8" {
			stem, ext = "index", ".m3u8"
		}
		if !ended {
			dur = "now"
		}
		setCatchupEscapedPath(u, p[:slash]+"/"+stem+"-"+ts+"-"+dur+ext)
	case slash >= 0 && err == nil && (baseName == "index.m3u8" || baseName == "index.fmp4.m3u8" || baseName == "video.m3u8" || baseName == "mono.m3u8"):
		stem, ext, _ := strings.Cut(baseName, ".")
		name := "timeshift_abs-" + ts
		if stem == "mono" {
			name = "timeshift_abs_mono-" + ts
		}
		if ended {
			if stem == "video" {
				stem = "archive"
			}
			name = stem + "-" + ts + "-" + dur
		}
		setCatchupEscapedPath(u, p[:slash]+"/"+name+"."+ext)
	default:
		u.RawQuery = replaceCatchupQueryPair(u.RawQuery, "duration", dur, "utc", ts)
	}
	return withCatchupFragment(u.String(), fragment, hasFragment)
}

// isOpenFlussonicStream recognizes timeshift, rewind, and open event URLs whose
// playback window can outlive the EPG programme.
func isOpenFlussonicStream(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	base := strings.ToLower(path.Base(u.Path))
	// Relative MPEG-TS timeshift also uses a slash before the delay.
	if path.Base(path.Dir(u.Path)) == "timeshift_rel" {
		_, err := strconv.ParseInt(base, 10, 64)
		if err == nil {
			return true
		}
	}
	ext := path.Ext(base)
	hls, dash := ext == ".m3u8", ext == ".mpd"
	// A numeric rewind directory only opens the documented manifest and
	// transport endpoints. Other media in such a directory can be finite.
	if i := strings.LastIndex(u.Path, "/rewind/"); i >= 0 {
		prefix, tail := u.Path[:i], u.Path[i+len("/rewind/"):]
		delay, endpoint, _ := strings.Cut(tail, "/")
		if _, err := strconv.ParseUint(delay, 10, 64); err == nil {
			switch {
			case endpoint == "":
				if path.Base(prefix) == "ts" {
					return true
				}
			case hls || dash || ext == ".ts", base == "mpegts", base == "index", base == "mono",
				strings.HasPrefix(base, "tracks-") && ext == "":
				return true
			}
		}
	}
	if !hls && !dash && ext != ".ts" {
		return false
	}
	name := strings.TrimSuffix(base, ext)
	name = strings.TrimSuffix(strings.TrimSuffix(name, ".fmp4"), ".ts")
	if hls {
		switch {
		case strings.HasPrefix(name, "index-rewind-"):
			name = strings.TrimPrefix(name, "index-")
		case strings.HasPrefix(name, "mono-rewind-"), strings.HasPrefix(name, "mono-timeshift_abs-"), strings.HasPrefix(name, "mono-timeshift_rel-"):
			name = strings.TrimPrefix(name, "mono-")
		case strings.HasPrefix(name, "tracks-"):
			tracks, delay, ok := strings.Cut(strings.TrimPrefix(name, "tracks-"), "-rewind-")
			if !ok || tracks == "" {
				return false
			}
			name = "rewind-" + delay
		}
	}
	kind, seconds, _ := strings.Cut(name, "-")
	switch {
	case kind == "timeshift_abs" || kind == "timeshift_rel":
	case hls && (kind == "timeshift_abs_video" || kind == "timeshift_rel_video" ||
		kind == "timeshift_abs_mono" || kind == "timeshift_rel_mono"):
	case (hls || dash) && kind == "rewind":
	case hls && (kind == "index" || kind == "archive"), dash && (kind == "manifest" || kind == "archive"):
		var open bool
		seconds, open = strings.CutSuffix(seconds, "-now")
		if !open {
			return false
		}
	default:
		return false
	}
	_, err = strconv.ParseInt(seconds, 10, 64)
	return err == nil
}

func hasPLTVPath(raw string) bool {
	base, _, _ := strings.Cut(strings.TrimSpace(raw), "#")
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(u.EscapedPath(), "/")
	for {
		segment, tail, ok := strings.Cut(rest, "/")
		if isPLTVSegment(segment) {
			return true
		}
		if !ok {
			return false
		}
		rest = tail
	}
}

func isPLTVSegment(escaped string) bool {
	decoded, err := url.PathUnescape(escaped)
	return err == nil && strings.EqualFold(decoded, "PLTV")
}

func rewritePLTVToTVOD(raw string) string {
	base, fragment, hasFragment := strings.Cut(raw, "#")
	u, err := url.Parse(base)
	if err != nil {
		return withCatchupFragment(strings.ReplaceAll(base, "/PLTV/", "/TVOD/"), fragment, hasFragment)
	}
	segs := strings.Split(u.EscapedPath(), "/")
	changed := false
	for i, seg := range segs {
		if isPLTVSegment(seg) {
			segs[i] = "TVOD"
			changed = true
		}
	}
	if changed {
		setCatchupEscapedPath(u, strings.Join(segs, "/"))
		return withCatchupFragment(u.String(), fragment, hasFragment)
	}
	return raw
}

func setCatchupEscapedPath(u *url.URL, rawPath string) {
	if path, err := url.PathUnescape(rawPath); err == nil {
		u.Path, u.RawPath = path, rawPath
	}
}
