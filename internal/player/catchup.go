package player

import (
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/regexp"

	"kankan/internal/model"
	"kankan/internal/parser/m3u"
)

var (
	reCatchupAnyPlaceholder = regexp.MustCompile(`\$\{\(?b\)([^}]+)\}|\$\{\(?e\)([^}]+)\}|\{utc(?::([^}]+))?\}|\{utcend(?::([^}]+))?\}`)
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
	mode, src := ch.CatchupRule(cfgCatchup, cfgCatchupSource)
	if src != "" {
		return true
	}
	switch mode {
	case "flussonic", "flussonic-hls", "flussonic-ts", "fs", "shift":
		return ch.URL() != ""
	}
	return hasPLTVPath(ch.URL())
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
	baseURL := strings.TrimSpace(ch.URL())
	mode, tpl := ch.CatchupRule(cfgCatchup, cfgCatchupSource)

	if end.IsZero() || !end.After(start) {
		end = start.Add(time.Hour)
	}
	durationSec := int64(end.Sub(start).Seconds())
	if durationSec < 60 {
		durationSec = 60
	}

	var raw string
	switch {
	case tpl != "":
		expanded := expandCatchupTemplate(tpl, start, end, durationSec)
		target, _, _ := strings.Cut(expanded, "#")
		target, _, _ = strings.Cut(target, "?")
		// A protocol-relative template (//host/path) is absolute once it inherits
		// the stream URL's scheme.
		if mode == "append" && !strings.Contains(target, "://") && !strings.HasPrefix(target, "//") && baseURL != "" {
			raw = appendCatchupTemplate(baseURL, expanded)
		} else {
			raw = expanded
			if strings.HasPrefix(raw, "//") {
				if base, err := url.Parse(baseURL); err == nil && base.Scheme != "" {
					raw = base.Scheme + ":" + raw
				}
			}
		}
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

func appendCatchupQuery(baseURL, query string) string {
	base, fragment, hasFragment := strings.Cut(baseURL, "#")
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return withCatchupFragment(base+sep+query, fragment, hasFragment)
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

func expandCatchupTemplate(tpl string, start, end time.Time, durationSec int64) string {
	out := expandCatchupTimePlaceholders(tpl, start, end)
	durStr := strconv.FormatInt(durationSec, 10)
	durMinStr := strconv.FormatInt(max(1, durationSec/60), 10)
	out = strings.NewReplacer(
		"${duration}", durStr,
		"{duration}", durStr,
		"${duration_min}", durMinStr,
		"{duration_min}", durMinStr,
		"${start}", start.Format("2006-01-02:15-04"),
		"{start}", start.Format("2006-01-02:15-04"),
	).Replace(out)
	return out
}

// expandCatchupTimePlaceholders expands all time placeholders in a single
// left-to-right pass while tracking URL path/query/fragment context strictly
// from literal template bytes outside placeholders. That way a quoted '?' or
// '#' inside an earlier placeholder can never corrupt the context of a later one.
func expandCatchupTimePlaceholders(tpl string, start, end time.Time) string {
	locs := reCatchupAnyPlaceholder.FindAllStringSubmatchIndex(tpl, -1)
	if len(locs) == 0 {
		return tpl
	}
	inQuery := strings.HasPrefix(strings.TrimSpace(tpl), "&")
	inFragment := false
	var b strings.Builder
	b.Grow(len(tpl) + 32)
	prev := 0
	for _, loc := range locs {
		startIdx, endIdx := loc[0], loc[1]
		literal := tpl[prev:startIdx]
		b.WriteString(literal)
		for i := 0; i < len(literal); i++ {
			switch literal[i] {
			case '#':
				inFragment = true
				inQuery = false
			case '?':
				if !inFragment {
					inQuery = true
				}
			}
		}
		var expanded string
		switch {
		case loc[2] >= 0 && loc[3] >= 0: // ${(b)...}
			expanded = formatCatchupTimeTokenInContext(tpl[loc[2]:loc[3]], start, inQuery)
		case loc[4] >= 0 && loc[5] >= 0: // ${(e)...}
			expanded = formatCatchupTimeTokenInContext(tpl[loc[4]:loc[5]], end, inQuery)
		case strings.HasPrefix(tpl[startIdx:endIdx], "{utcend"):
			token := "timestamp"
			if loc[8] >= 0 && loc[9] >= 0 && strings.TrimSpace(tpl[loc[8]:loc[9]]) != "" {
				token = tpl[loc[8]:loc[9]]
			}
			expanded = formatCatchupTimeTokenInContext(token, end.UTC(), inQuery)
		default: // {utc...}
			token := "timestamp"
			if loc[6] >= 0 && loc[7] >= 0 && strings.TrimSpace(tpl[loc[6]:loc[7]]) != "" {
				token = tpl[loc[6]:loc[7]]
			}
			expanded = formatCatchupTimeTokenInContext(token, start.UTC(), inQuery)
		}
		b.WriteString(expanded)
		prev = endIdx
	}
	b.WriteString(tpl[prev:])
	return b.String()
}

func formatCatchupTimeToken(spec string, t time.Time) string {
	return formatCatchupTimeTokenInContext(spec, t, false)
}

func formatCatchupTimeTokenInContext(spec string, t time.Time, inQuery bool) string {
	s := strings.TrimSpace(spec)
	// Parse optional timezone qualifier suffix (:utc / |utc / :gmt / :local) per APTV docs.
	for _, sep := range []string{":", "|"} {
		if idx := strings.LastIndex(s, sep); idx >= 0 {
			tail := strings.ToLower(strings.TrimSpace(s[idx+1:]))
			switch tail {
			case "utc", "gmt", "z":
				t = t.UTC()
				s = strings.TrimSpace(s[:idx])
			case "local":
				t = t.Local()
				s = strings.TrimSpace(s[:idx])
			}
		}
	}
	switch strings.ToLower(s) {
	case "", "timestamp", "unix", "utc", "s":
		return strconv.FormatInt(t.Unix(), 10)
	case "ms", "timestamp_ms":
		return strconv.FormatInt(t.UnixMilli(), 10)
	case "iso", "iso8601":
		return t.UTC().Format(time.RFC3339)
	}
	// Format the mixed Java SimpleDateFormat / strftime / Go reference layout
	// pattern in a single pass. Quoted literals are copied verbatim instead of
	// being handed to t.Format, while unquoted non-token runs still support Go
	// reference layouts (such as "20060102150405" or ".000"). '' is a literal
	// apostrophe both inside and outside quotes.
	out := formatCatchupSpec(s, t)
	return escapeCatchupToken(out, inQuery)
}

func escapeCatchupToken(s string, inQuery bool) string {
	// Percent-encode literal '%' first so subsequent %XX escapes are never double-encoded.
	s = strings.ReplaceAll(s, "%", "%25")
	s = strings.ReplaceAll(s, " ", "%20")
	s = strings.ReplaceAll(s, "#", "%23")
	if inQuery {
		s = strings.ReplaceAll(s, "&", "%26")
		s = strings.ReplaceAll(s, "+", "%2B")
		s = strings.ReplaceAll(s, "=", "%3D")
		s = strings.ReplaceAll(s, ";", "%3B")
	} else {
		s = strings.ReplaceAll(s, "?", "%3F")
	}
	return s
}

var catchupStrftimeLayouts = map[string]string{
	"%Y": "2006",
	"%y": "06",
	"%m": "01",
	"%d": "02",
	"%H": "15",
	"%I": "03",
	"%M": "04",
	"%S": "05",
	"%z": "-0700",
}

// catchupJavaLayouts lists Java/Unicode and Go Z07 timezone tokens longest first
// so "yyyy" wins over "yy" and Go's "Z07:00" wins over Java's single-letter "Z".
var catchupJavaLayouts = []struct{ token, layout string }{
	{"Z07:00:00", "Z07:00:00"},
	{"Z07:00", "Z07:00"},
	{"Z070000", "Z070000"},
	{"Z0700", "Z0700"},
	{"Z07", "Z07"},
	{"yyyy", "2006"},
	{"YYYY", "2006"},
	{"yy", "06"},
	{"MM", "01"},
	{"dd", "02"},
	{"DD", "02"},
	{"HH", "15"},
	{"hh", "03"},
	{"mm", "04"},
	{"ss", "05"},
	{"Y", "2006"},
	{"m", "01"},
	{"d", "02"},
	{"H", "15"},
	{"M", "04"},
	{"S", "05"},
	{"Z", "-0700"},
}

// formatCatchupSpec expands Java, strftime, and unquoted Go reference layout
// tokens while copying Java-quoted literals verbatim. Strftime tokens and %%
// expand only outside quotes, and %s is the epoch-second value only when
// unquoted, so "%%s" and "'%s'" both produce literal "%s".
func formatCatchupSpec(spec string, t time.Time) string {
	var out strings.Builder
	var unquoted strings.Builder
	out.Grow(len(spec) + 16)
	flushUnquoted := func() {
		if unquoted.Len() == 0 {
			return
		}
		out.WriteString(t.Format(unquoted.String()))
		unquoted.Reset()
	}
	for i := 0; i < len(spec); {
		switch c := spec[i]; {
		case c == '\'':
			flushUnquoted()
			// Java quoting: a doubled quote is a literal apostrophe; a lone
			// quote opens a literal run (possibly unterminated at the end).
			if i+1 < len(spec) && spec[i+1] == '\'' {
				out.WriteByte('\'')
				i += 2
				continue
			}
			i++
			for i < len(spec) {
				if spec[i] == '\'' {
					if i+1 < len(spec) && spec[i+1] == '\'' {
						out.WriteByte('\'')
						i += 2
						continue
					}
					i++
					break
				}
				out.WriteByte(spec[i])
				i++
			}
		case c == '%':
			flushUnquoted()
			if i+1 >= len(spec) {
				out.WriteByte('%')
				i++
				continue
			}
			token := spec[i : i+2]
			switch token {
			case "%%":
				out.WriteByte('%')
			case "%s":
				out.WriteString(strconv.FormatInt(t.Unix(), 10))
			default:
				layout, ok := catchupStrftimeLayouts[token]
				if !ok {
					out.WriteString(token)
					i += 2
					continue
				}
				out.WriteString(t.Format(layout))
			}
			i += 2
		default:
			matched := false
			for _, tok := range catchupJavaLayouts {
				if strings.HasPrefix(spec[i:], tok.token) {
					flushUnquoted()
					out.WriteString(t.Format(tok.layout))
					i += len(tok.token)
					matched = true
					break
				}
			}
			if !matched {
				unquoted.WriteByte(c)
				i++
			}
		}
	}
	flushUnquoted()
	return out.String()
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
		q := u.Query()
		q.Set("utc", ts)
		q.Set("duration", dur)
		u.RawQuery = q.Encode()
	}
	return withCatchupFragment(u.String(), fragment, hasFragment)
}

func hasPLTVPath(raw string) bool {
	base, _, _ := strings.Cut(strings.TrimSpace(raw), "#")
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	segs := strings.Split(u.EscapedPath(), "/")
	for i := 1; i+1 < len(segs); i++ {
		if isPLTVSegment(segs[i]) {
			return true
		}
	}
	return false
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
