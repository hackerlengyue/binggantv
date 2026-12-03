package m3u

import (
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // catchup templates may carry IANA zone names; keep them resolvable on every platform

	"github.com/MoeForge/moego/regexp"
)

var reCatchupAnyPlaceholder = regexp.MustCompile(`\$\{\(?([be])\)([^}]+)\}|\$?\{(utcend|utc|lutc|timestamp|offset|start|end|duration_min|duration|Y|m|d|H|M|S)(?::([^}]+))?\}`)

// ExpandCatchupURL expands APTV / IPTV catchup template placeholders for a programme window.
func ExpandCatchupURL(tmpl string, start, end time.Time) string {
	return expandCatchupURL(tmpl, start, end, time.Now())
}

func expandCatchupURL(tmpl string, start, end, now time.Time) string {
	if end.IsZero() || !end.After(start) {
		end = start.Add(time.Hour)
	}
	end = end.In(start.Location())
	duration := max(60, int64(end.Sub(start).Seconds()))
	offsetSec := max(0, int64(now.Sub(start).Seconds()))

	// Track URL context from the literal template only. A formatter may itself
	// contain '?' or '#', which should never change how later tokens are escaped.
	matches := reCatchupAnyPlaceholder.FindAllStringSubmatchIndex(tmpl, -1)
	if len(matches) == 0 {
		return tmpl
	}
	inQuery := strings.HasPrefix(strings.TrimSpace(tmpl), "&")
	inFragment := false
	var out strings.Builder
	out.Grow(len(tmpl) + 32)
	prev := 0
	for _, match := range matches {
		literal := tmpl[prev:match[0]]
		out.WriteString(literal)
		if !inFragment {
			beforeFragment, _, hasFragment := strings.Cut(literal, "#")
			inFragment = hasFragment
			inQuery = !inFragment && (inQuery || strings.Contains(beforeFragment, "?"))
		}
		group := func(index int) string {
			if match[index] < 0 {
				return ""
			}
			return tmpl[match[index]:match[index+1]]
		}
		token, spec := group(6), group(8)
		if legacy := group(2); legacy != "" {
			token, spec = legacy, group(4)
		}
		switch {
		case token == "duration" && spec == "":
			out.WriteString(strconv.FormatInt(duration, 10))
		case token == "duration_min" && spec == "":
			out.WriteString(strconv.FormatInt(duration/60, 10))
		case token == "duration" || token == "duration_min":
			if divisor, ok := catchupDivisor(spec); ok && token == "duration" {
				out.WriteString(strconv.FormatInt(duration/divisor, 10))
			} else {
				out.WriteString(tmpl[match[0]:match[1]])
			}
		default:
			t := start
			switch token {
			case "e", "end":
				t = end
			case "utc":
				t = start.UTC()
			case "utcend":
				t = end.UTC()
			case "lutc", "timestamp":
				t = now
			case "offset":
				t = time.Unix(offsetSec, 0).UTC()
				if divisor, ok := catchupDivisor(spec); ok {
					t = time.Unix(offsetSec/divisor, 0).UTC()
					spec = ""
				}
			case "Y", "m", "d", "H", "M", "S":
				if spec == "" {
					spec = "%" + token
				}
			}
			if (token == "start" || token == "end") && spec == "" {
				spec = "2006-01-02:15-04"
			}
			out.WriteString(formatCatchupTimeTokenInContext(spec, t, inQuery))
		}
		prev = match[1]
	}
	out.WriteString(tmpl[prev:])
	return out.String()
}

func catchupDivisor(spec string) (int64, bool) {
	if spec == "" || spec[0] < '0' || spec[0] > '9' {
		return 0, false
	}
	n, err := strconv.ParseInt(spec, 10, 64)
	return n, err == nil && n > 0
}

func formatCatchupTimeTokenInContext(spec string, t time.Time, inQuery bool) string {
	spec = strings.TrimSpace(spec)
	s, t := catchupTimeZone(spec, t)
	switch strings.ToLower(s) {
	case "", "timestamp", "unix", "epoch", "utc", "s":
		return strconv.FormatInt(t.Unix(), 10)
	case "ms", "timestamp_ms":
		return strconv.FormatInt(t.UnixMilli(), 10)
	case "iso", "iso8601":
		if s == spec {
			t = t.UTC()
		}
		return escapeCatchupToken(t.Format(time.RFC3339), inQuery)
	}
	// APTV interprets numeric specs as the desired timestamp or date length.
	if digits, err := strconv.Atoi(s); err == nil {
		switch digits {
		case 8:
			return t.Format("20060102")
		case 10:
			return strconv.FormatInt(t.Unix(), 10)
		case 13:
			return strconv.FormatInt(t.UnixMilli(), 10)
		case 14:
			return t.Format("20060102150405")
		}
	}
	return escapeCatchupToken(formatCatchupSpec(s, t), inQuery)
}

func catchupTimeZone(spec string, t time.Time) (string, time.Time) {
	// A colon inside a numeric timezone or a quoted literal belongs to the
	// formatter. Only consume an unquoted suffix that parses as a timezone.
	// IANA zone names are recognized only after '|', the explicit named-zone
	// syntax: a legacy colon-delimited formatter such as "yyyy-MM-dd:CET"
	// keeps "CET" as literal output instead of shifting the programme's date.
	quoted := false
	for i := 0; i < len(spec); i++ {
		if spec[i] == '\'' {
			quoted = !quoted
			continue
		}
		if quoted || (spec[i] != ':' && spec[i] != '|') {
			continue
		}
		separator := spec[i]
		rawTail := strings.TrimSpace(spec[i+1:])
		tail := strings.ToLower(rawTail)
		switch tail {
		case "utc", "gmt", "z":
			return strings.TrimSpace(spec[:i]), t.UTC()
		case "local":
			return strings.TrimSpace(spec[:i]), t.Local()
		}
		if offset, ok := catchupNumericOffset(tail); ok {
			return strings.TrimSpace(spec[:i]), t.In(time.FixedZone(tail, offset))
		}
		if separator == '|' {
			if location, ok := catchupIANAZone(rawTail); ok {
				return strings.TrimSpace(spec[:i]), t.In(location)
			}
		}
	}
	if offset, ok := catchupNumericOffset(spec); ok {
		return "", t.In(time.FixedZone(spec, offset))
	}
	return spec, t
}

// catchupIANAZone loads an IANA timezone name carried as a catch-up formatter
// suffix. Keeping the name (instead of a numeric offset) makes the formatter
// follow the zone's DST rules for the programme's own date, so a catchup URL
// built across a DST transition still names the panel's wall clock. "Local"
// and names containing anything but the characters IANA zone names use are
// rejected so a formatting spec can never be mistaken for a zone.
func catchupIANAZone(name string) (*time.Location, bool) {
	if name == "" || len(name) > 64 || strings.EqualFold(name, "local") {
		return nil, false
	}
	hasLetter := false
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
			hasLetter = true
		case r >= '0' && r <= '9', r == '/', r == '_', r == '-', r == '+':
		default:
			return nil, false
		}
	}
	if !hasLetter {
		return nil, false
	}
	location, err := time.LoadLocation(name)
	if err != nil || location == nil {
		return nil, false
	}
	return location, true
}

func catchupNumericOffset(zone string) (int, bool) {
	digits, hasPrefix := strings.CutPrefix(strings.ToLower(zone), "utc")
	if len(digits) < 2 || (digits[0] != '+' && digits[0] != '-') {
		return 0, false
	}
	sign := digits[0]
	digits = digits[1:]
	var hours, minutes string
	switch {
	case len(digits) == 1 && hasPrefix, len(digits) == 2:
		hours, minutes = digits, "00"
	case len(digits) == 4:
		hours, minutes = digits[:2], digits[2:]
	case len(digits) == 5 && digits[2] == ':':
		hours, minutes = digits[:2], digits[3:]
	default:
		return 0, false
	}
	hour, errH := strconv.ParseUint(hours, 10, 8)
	minute, errM := strconv.ParseUint(minutes, 10, 8)
	if errH != nil || errM != nil || hour > 23 || minute > 59 {
		return 0, false
	}
	offset := int(hour)*3600 + int(minute)*60
	if sign == '-' {
		offset = -offset
	}
	return offset, true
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
	firstControl := strings.IndexFunc(s, isASCIIControl)
	if firstControl < 0 {
		return s
	}
	const hex = "0123456789ABCDEF"
	var escaped strings.Builder
	escaped.Grow(len(s) + 2)
	escaped.WriteString(s[:firstControl])
	for i := firstControl; i < len(s); i++ {
		b := s[i]
		if isASCIIControl(rune(b)) {
			escaped.WriteByte('%')
			escaped.WriteByte(hex[b>>4])
			escaped.WriteByte(hex[b&15])
		} else {
			escaped.WriteByte(b)
		}
	}
	return escaped.String()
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
