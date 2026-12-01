package player

import (
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
)

// LookBackProgram is one scheduled programme in a channel's catchup timeline
// (APTV Ch. 7.7). Sessions carry the programmes that follow the active one so
// continuous catchup playback can roll forward without going back to the guide.
type LookBackProgram struct {
	Title string
	Start time.Time
	End   time.Time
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
		if p.End.IsZero() || p.End.After(now) {
			return false
		}
	}
	return true
}

// ShouldTransitionToLive reports whether catchup playback should hand over to
// the channel's live stream (APTV Ch. 7.7). It only applies to sessions that
// follow the live timeline: once now has reached ProgramEnd, or playback
// signals nearEnd and the programme ends within
// lookBackLiveTransitionWindow with no following programme left to catch up
// into, the live edge is the smooth next step.
func (s *LookBackSession) ShouldTransitionToLive(now time.Time, nearEnd bool) bool {
	if s == nil || !s.FollowsLiveTimeline {
		return false
	}
	if s.ProgramEnd.IsZero() {
		// Open-ended programme: there is no scheduled end to reach, so only the
		// playback near-end signal can start the handover.
		return nearEnd && s.noFutureCatchup(now)
	}
	if !now.Before(s.ProgramEnd) {
		return true
	}
	if !nearEnd {
		return false
	}
	return s.ProgramEnd.Sub(now) <= lookBackLiveTransitionWindow && s.noFutureCatchup(now)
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
	return a.Title == b.Title && a.Start.Equal(b.Start) && a.End.Equal(b.End)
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
	if s.ShouldTransitionToLive(now, true) {
		return nil, true, true
	}
	prog, found := s.NextFollowingProgram(now)
	if !found {
		return nil, false, false
	}
	ongoing := prog.End.IsZero() || prog.End.After(now)
	if ongoing && !s.FollowsLiveTimeline {
		// A programme that is still airing can only be joined from a session
		// that is itself tracking the live timeline; otherwise the guide data
		// is already stale and the caller should re-resolve the programme.
		return nil, false, false
	}
	catchupURL, built := BuildCatchupURL(ch, cfgCatchup, cfgCatchupSource, prog.Start, prog.End, replacePLTV)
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
	next = &LookBackSession{
		ChannelKey:          s.ChannelKey,
		ProgramTitle:        prog.Title,
		ProgramStart:        prog.Start,
		ProgramEnd:          prog.End,
		CatchupURL:          catchupURL,
		IsShift:             s.IsShift,
		FollowsLiveTimeline: prog.End.IsZero() || prog.End.After(now),
		FollowingPrograms:   append([]LookBackProgram(nil), remaining...),
	}
	return next, false, true
}

// IsFiniteCatchup reports whether a catchup window is a bounded past archive
// whose HLS output will never grow again. Only completed programmes that ended
// before now qualify. Live-following catchups and template-less "shift" streams
// without a bounded past end keep following the live timeline, so they must be
// treated as live (rolling HLS segments) instead of finite (hls_list_size=0,
// which retains every segment and would grow the temp directory without bound).
func IsFiniteCatchup(ch model.Channel, cfgCatchup, cfgCatchupSource string, start, end, now time.Time, followsLive bool) bool {
	mode, template := ch.CatchupRule(cfgCatchup, cfgCatchupSource)
	return catchupWindowIsFinite(mode == "shift" && template == "", start, end, now, followsLive)
}

// catchupWindowIsFinite is the window-shaped core of IsFiniteCatchup.
func catchupWindowIsFinite(isShift bool, start, end, now time.Time, followsLive bool) bool {
	if followsLive {
		return false
	}
	if isShift && (end.IsZero() || !end.Before(now)) {
		// Shift playback starts at the live edge: an open or still-airing end
		// means the window is still being appended to by the origin.
		return false
	}
	if end.IsZero() || !end.Before(now) {
		return false
	}
	// A malformed window that does not advance cannot be a usable archive.
	return end.After(start)
}

// IsFinite reports whether this catchup session is a bounded past archive.
// Live-following sessions and shift sessions without a bounded past end report
// false so callers keep rolling segment deletion enabled.
func (s *LookBackSession) IsFinite(now time.Time) bool {
	if s == nil {
		return false
	}
	return catchupWindowIsFinite(s.IsShift, s.ProgramStart, s.ProgramEnd, now, s.FollowsLiveTimeline)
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
	baseURL := ch.URL()
	mode, tpl := ch.CatchupRule(cfgCatchup, cfgCatchupSource)
	switch mode {
	case "none", "disabled", "off":
		return "", false
	}

	if end.IsZero() || !end.After(start) {
		end = start.Add(time.Hour)
	}
	end = end.In(start.Location())
	durationSec := max(60, int64(end.Sub(start).Seconds()))

	var raw string
	switch {
	case tpl != "":
		expanded := m3u.ExpandCatchupURL(tpl, start, end)
		target, _, _ := strings.Cut(expanded, "#")
		target, _, _ = strings.Cut(target, "?")
		// A protocol-relative template (//host/path) is absolute once it inherits
		// the stream URL's scheme.
		if baseURL != "" && ((mode == "append" && !strings.Contains(target, "://") && !strings.HasPrefix(target, "//")) ||
			((mode == "" || mode == "default") && isCatchupQuerySuffix(expanded))) {
			raw = appendCatchupTemplate(baseURL, expanded)
		} else {
			raw = expanded
			if strings.HasPrefix(raw, "//") {
				if base, err := url.Parse(baseURL); err == nil && base.Scheme != "" {
					raw = base.Scheme + ":" + raw
				}
			}
		}
	case mode == "xc" || mode == "xtream":
		raw = buildXtreamCatchup(ch, start, durationSec/60)
	case (mode == "flussonic" || mode == "flussonic-hls" || mode == "flussonic-ts" || mode == "fs") && baseURL != "":
		raw = buildFlussonicCatchup(baseURL, start, durationSec)
	case mode == "shift" && baseURL != "":
		raw = appendCatchupQuery(baseURL, "utc="+strconv.FormatInt(start.Unix(), 10)+"&lutc="+strconv.FormatInt(time.Now().Unix(), 10))
	case hasPLTVPath(baseURL):
		// Default APTV /PLTV/ playseek convention when no explicit catchup-source is present.
		raw = appendCatchupQuery(baseURL, "playseek="+start.Format("20060102150405")+"-"+end.Format("20060102150405"))
	default:
		return "", false
	}

	if replacePLTVWithTVOD {
		raw = rewritePLTVToTVOD(raw)
	}
	raw = strings.TrimSpace(raw)
	if !m3u.IsSupportedStreamURL(raw) {
		return "", false
	}
	return raw, true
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

func appendCatchupTemplate(baseURL, expanded string) string {
	base, fragment, hasFragment := strings.Cut(baseURL, "#")
	suffix, override, hasOverride := strings.Cut(expanded, "#")
	if hasOverride {
		fragment, hasFragment = override, true
	}
	if strings.HasPrefix(suffix, "?") || strings.HasPrefix(suffix, "&") {
		base = appendCatchupQuery(base, strings.TrimLeft(suffix, "?&"))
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
		if suffix := path.Ext(u.Path); suffix == ".m3u8" || suffix == ".ts" {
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

func buildFlussonicCatchup(baseURL string, start time.Time, durationSec int64) string {
	base, fragment, hasFragment := strings.Cut(baseURL, "#")
	u, err := url.Parse(base)
	if err != nil {
		return baseURL
	}
	p := u.EscapedPath()
	slash := strings.LastIndexByte(p, '/')
	baseName, err := url.PathUnescape(p[slash+1:])
	ts := strconv.FormatInt(start.Unix(), 10)
	dur := strconv.FormatInt(durationSec, 10)
	switch {
	case slash >= 0 && err == nil && baseName == "index.m3u8":
		setCatchupEscapedPath(u, p[:slash]+"/timeshift_abs-"+ts+".m3u8")
	case slash >= 0 && err == nil && baseName == "video.m3u8":
		setCatchupEscapedPath(u, p[:slash]+"/archive-"+ts+"-"+dur+".m3u8")
	default:
		// Preserve provider parameters byte-for-byte, including signed escapes.
		var fields []string
		for field := range strings.SplitSeq(u.RawQuery, "&") {
			key, _, _ := strings.Cut(field, "=")
			name, _ := url.QueryUnescape(key)
			if u.RawQuery != "" && name != "utc" && name != "duration" {
				fields = append(fields, field)
			}
		}
		u.RawQuery = strings.Join(append(fields, "duration="+dur, "utc="+ts), "&")
	}
	return withCatchupFragment(u.String(), fragment, hasFragment)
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
		if !ok {
			return false
		}
		if isPLTVSegment(segment) {
			return true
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
