package player

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kankan/internal/model"
	"kankan/internal/parser/m3u"
)

var (
	reCatchupAnyPlaceholder = regexp.MustCompile(`\$\{\(?b\)([^}]+)\}|\$\{\(?e\)([^}]+)\}|\{utc(?::([^}]+))?\}|\{utcend(?::([^}]+))?\}`)
)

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
