package m3u

import (
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/regexp"
)

var (
	reCatchupStart     = regexp.MustCompile(`\$\{\(?b\)(.?|.+?)\}`)
	reCatchupEnd       = regexp.MustCompile(`\$\{\(?e\)(.?|.+?)\}`)
	reCatchupUTC       = regexp.MustCompile(`\{utc:(.?|.+?)\}`)
	reCatchupUTCEnd    = regexp.MustCompile(`\{utcend:(.?|.+?)\}`)
	reCatchupStartTime = regexp.MustCompile(`\{start:(.?|.+?)\}`)
)

// ExpandCatchupURL expands APTV / IPTV catchup template placeholders for a program window.
func ExpandCatchupURL(tmpl string, start, end time.Time) string {
	out := reCatchupStart.ReplaceAllStringFunc(tmpl, func(match string) string {
		m := reCatchupStart.FindStringSubmatch(match)
		if len(m) < 2 {
			return match
		}
		return formatCatchupToken(m[1], start)
	})
	out = reCatchupEnd.ReplaceAllStringFunc(out, func(match string) string {
		m := reCatchupEnd.FindStringSubmatch(match)
		if len(m) < 2 {
			return match
		}
		return formatCatchupToken(m[1], end)
	})
	out = reCatchupUTC.ReplaceAllStringFunc(out, func(match string) string {
		m := reCatchupUTC.FindStringSubmatch(match)
		if len(m) < 2 {
			return match
		}
		return formatCatchupToken(m[1], start.UTC())
	})
	out = reCatchupUTCEnd.ReplaceAllStringFunc(out, func(match string) string {
		m := reCatchupUTCEnd.FindStringSubmatch(match)
		if len(m) < 2 {
			return match
		}
		return formatCatchupToken(m[1], end.UTC())
	})
	out = reCatchupStartTime.ReplaceAllStringFunc(out, func(match string) string {
		m := reCatchupStartTime.FindStringSubmatch(match)
		if len(m) < 2 {
			return match
		}
		return formatCatchupToken(m[1], start)
	})
	return out
}

// formatCatchupToken expands one placeholder spec (APTV Ch. 5.5).
func formatCatchupToken(spec string, t time.Time) string {
	s := strings.TrimSpace(spec)
	lower := strings.ToLower(s)
	switch lower {
	case "timestamp", "utc", "epoch", "s":
		return strconv.FormatInt(t.Unix(), 10)
	case "iso", "iso8601":
		return t.UTC().Format(time.RFC3339)
	}
	// Ambiguous numeric specs are resolved by digit length, matching APTV's
	// "seconds or yyyyMMddHHmmss, guessed by length" rule: {utc:10} asks for a
	// 10-digit Unix timestamp while {utc:14} asks for yyyyMMddHHmmss (a 14-digit
	// epoch is year ~5138, so the format is unambiguous in practice). 13 and 8
	// cover the millisecond and date-only variants found in real templates.
	if n, err := strconv.Atoi(lower); err == nil {
		switch n {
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
	// Common IPTV date formats (yyyyMMddHHmmss, yyyy-MM-dd-HH-mm-ss, etc.).
	repl := strings.NewReplacer(
		"yyyy", "2006",
		"YYYY", "2006",
		"MM", "01",
		"dd", "02",
		"DD", "02",
		"HH", "15",
		"mm", "04",
		"ss", "05",
	)
	return t.Format(repl.Replace(s))
}
