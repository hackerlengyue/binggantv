package m3u

import (
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/regexp"
)

var (
	reCatchupStart  = regexp.MustCompile(`\$\{\(?b\)(.?|.+?)\}`)
	reCatchupEnd    = regexp.MustCompile(`\$\{\(?e\)(.?|.+?)\}`)
	reCatchupUTC    = regexp.MustCompile(`\{utc:(.?|.+?)\}`)
	reCatchupUTCEnd = regexp.MustCompile(`\{utcend:(.?|.+?)\}`)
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
	return out
}

func formatCatchupToken(spec string, t time.Time) string {
	s := strings.TrimSpace(spec)
	lower := strings.ToLower(s)
	switch lower {
	case "timestamp", "utc", "epoch", "s":
		return strconv.FormatInt(t.Unix(), 10)
	case "iso", "iso8601":
		return t.UTC().Format(time.RFC3339)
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
