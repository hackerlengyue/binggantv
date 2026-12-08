package subtitle

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/net/http/httpguts"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"

	"binggantv/internal/parser/m3u"
	"binggantv/internal/source"
)

// Cue is a subtitle active from Start up to, but excluding, End.
type Cue struct {
	Start      time.Duration
	End        time.Duration
	Text       string
	Translated string
}

// subtitleFFmpegForbiddenHeaders are the routing, framing and hop-by-hop headers that must
// never reach an FFmpeg -headers block. Forwarding them lets playlist metadata or a saved
// header string reconfigure how FFmpeg frames and routes its own request: Host would name
// another virtual host, Content-Length/Transfer-Encoding a different body, Connection and
// its friends a different hop. They are dropped case-insensitively.
var subtitleFFmpegForbiddenHeaders = map[string]struct{}{
	"host":                {},
	"content-length":      {},
	"transfer-encoding":   {},
	"connection":          {},
	"keep-alive":          {},
	"proxy-connection":    {},
	"proxy-authorization": {},
	"proxy-authenticate":  {},
	"te":                  {},
	"trailer":             {},
	"upgrade":             {},
	"expect":              {},
}

// isForbiddenSubtitleFFmpegHeader reports whether name must be dropped from an FFmpeg
// -headers block regardless of its value. The comparison is case-insensitive, and the
// playlist parser's own block list is honored as well so the two never drift apart.
func isForbiddenSubtitleFFmpegHeader(name string) bool {
	if _, forbidden := subtitleFFmpegForbiddenHeaders[strings.ToLower(strings.TrimSpace(name))]; forbidden {
		return true
	}
	return m3u.IsBlockedRequestHeader(name)
}

// sanitizeSubtitleFFmpegHeader validates one header for an FFmpeg -headers block. It reports
// false when the name is forbidden or either half fails RFC 7230's field grammar or carries a
// line break or NUL, which is how a CRLF injection would append a second header line and how a
// NUL truncates FFmpeg's own C string. Otherwise it returns the trimmed name and value.
func sanitizeSubtitleFFmpegHeader(name, value string) (string, string, bool) {
	trimmed := strings.Trim(name, " \t")
	if trimmed == "" || !httpguts.ValidHeaderFieldName(trimmed) {
		return "", "", false
	}
	if isForbiddenSubtitleFFmpegHeader(trimmed) {
		return "", "", false
	}
	if !httpguts.ValidHeaderFieldValue(value) || strings.ContainsAny(name+value, "\r\n\x00") {
		return "", "", false
	}
	return trimmed, strings.Trim(value, " \t"), true
}

// writeSubtitleFFmpegHeaderBlock appends sanitized "Name: value\r\n" lines for FFmpeg's
// -headers argument, skipping the User-Agent line when FFmpeg already sends it through
// -user_agent. Every input header is filtered, so a caller cannot hand FFmpeg a block that
// carries a forbidden, malformed or injected field.
func writeSubtitleFFmpegHeaderBlock(b *strings.Builder, headers map[string]string, userAgent string) {
	skipUserAgent := strings.TrimSpace(userAgent) != ""
	for _, key := range slices.Sorted(maps.Keys(headers)) {
		name, value, ok := sanitizeSubtitleFFmpegHeader(key, headers[key])
		if !ok {
			continue
		}
		// FFmpeg sends -user_agent as its own header; forwarding a second
		// User-Agent line from Headers would duplicate it.
		if skipUserAgent && strings.EqualFold(name, "user-agent") {
			continue
		}
		b.WriteString(name)
		b.WriteString(": ")
		b.WriteString(value)
		b.WriteString("\r\n")
	}
}

// ParseSRT returns valid SubRip cues in start-time order.
func ParseSRT(raw string) []Cue {
	lines := captionLines(raw)
	return parseArrowCues(lines.next, false, len(lines))
}

// ParseWebVTT returns valid WebVTT cues in start-time order.
func ParseWebVTT(raw string) []Cue {
	return parseWebVTTLines(captionLines(raw))
}

func parseWebVTTLines(lines captionInput) []Cue {
	for len(lines) > 0 {
		before := lines
		line, _ := lines.next()
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !isVTTHeader(line) {
			lines = before
			break
		}
		// A malformed header without a blank separator ends at the first
		// real timing line. Metadata may itself contain an arrow.
		for len(lines) > 0 {
			before = lines
			line, _ = lines.next()
			if strings.TrimSpace(line) == "" {
				break
			}
			if _, _, ok := parseCueTimingLine(line); ok {
				lines = before
				break
			}
		}
		break
	}
	return parseArrowCues(lines.next, true, len(lines))
}

// A copy of the cursor can inspect the format without consuming parser input.
type captionInput string

func captionLines(raw string) captionInput {
	return captionInput(strings.TrimPrefix(raw, "\ufeff"))
}

func (lines *captionInput) next() (string, bool) {
	raw := string(*lines)
	if raw == "" {
		return "", false
	}
	if nl := strings.IndexByte(raw, '\n'); nl >= 0 {
		// Check for a standalone CR before this LF (rare classic Mac endings).
		if cr := strings.IndexByte(raw[:nl], '\r'); cr >= 0 {
			if cr == nl-1 {
				*lines = captionInput(raw[nl+1:])
				return raw[:cr], true
			}
			*lines = captionInput(raw[cr+1:])
			return raw[:cr], true
		}
		*lines = captionInput(raw[nl+1:])
		return raw[:nl], true
	}
	if cr := strings.IndexByte(raw, '\r'); cr >= 0 {
		*lines = captionInput(raw[cr+1:])
		return raw[:cr], true
	}
	*lines = ""
	return raw, true
}

type parsedCueSpan struct {
	start, end time.Duration
	off, n     int
}

func finalizeCueSpans(spans []parsedCueSpan, textBuf []byte) []Cue {
	if len(spans) == 0 {
		return nil
	}
	flat := string(textBuf)
	cues := make([]Cue, len(spans))
	for i, sp := range spans {
		cues[i] = Cue{Start: sp.start, End: sp.end, Text: flat[sp.off : sp.off+sp.n]}
	}
	return sortCues(cues)
}

func parseArrowCues(next func() (string, bool), vtt bool, rawLen int) []Cue {
	var spans []parsedCueSpan
	var textBuf []byte
	if rawLen >= 256 {
		spans = make([]parsedCueSpan, 0, min(rawLen/64, 8192))
		textBuf = make([]byte, 0, min(rawLen/2, 256<<10))
	}
	parseArrowCueSpans(next, vtt, func(start, end time.Duration, text string) {
		if start >= end || text == "" {
			return
		}
		off := len(textBuf)
		textBuf = append(textBuf, text...)
		spans = append(spans, parsedCueSpan{start: start, end: end, off: off, n: len(text)})
	})
	return finalizeCueSpans(spans, textBuf)
}

// parseArrowCueSpans parses SRT/WebVTT cue blocks and hands each trimmed cue
// text to emit without copying it. The text may alias the parser's reusable
// scratch buffers, so a caller that keeps it past the next parser step must
// copy or clone it; parseArrowCues and ExtractEmbeddedSubtitlesWithOptions pack
// the bytes into one flat buffer instead of paying a per-cue allocation.
func parseArrowCueSpans(next func() (string, bool), vtt bool, emit func(start, end time.Duration, text string)) {
	var textBuf []byte
	var stripBuf []byte
	for {
		first, more := next()
		if !more {
			break
		}
		first = strings.TrimSpace(first)
		if first == "" {
			continue
		}
		note := false
		if vtt {
			kind, _, _ := strings.Cut(first, " ")
			kind, _, _ = strings.Cut(kind, "\t")
			note = kind == "NOTE"
		}
		start, stop, timed := parseCueTimingLine(first)
		if !timed && !note {
			// Both formats permit one identifier immediately before timing.
			line, _ := next()
			if strings.TrimSpace(line) == "" {
				continue
			}
			start, stop, timed = parseCueTimingLine(line)
		}

		var body string
		lineCount := 0
		textBuf = textBuf[:0]
		for {
			line, more := next()
			if !more || strings.TrimSpace(line) == "" {
				break
			}
			if timed && !note {
				switch lineCount {
				case 0:
					body = line
				case 1:
					textBuf = append(textBuf, body...)
					textBuf = append(textBuf, '\n')
					textBuf = append(textBuf, line...)
				default:
					textBuf = append(textBuf, '\n')
					textBuf = append(textBuf, line...)
				}
				lineCount++
			}
		}
		if lineCount == 0 {
			continue
		}
		if lineCount > 1 {
			body = unsafe.String(unsafe.SliceData(textBuf), len(textBuf))
		}
		body, stripBuf = stripCaptionMarkup(body, stripBuf)
		if strings.IndexByte(body, '&') >= 0 {
			body = html.UnescapeString(body)
		}
		body = strings.TrimSpace(body)
		if start >= stop || body == "" {
			continue
		}
		emit(start, stop, body)
	}
}

// stripCaptionMarkup removes WebVTT/SRT formatting tags, WebVTT inline cue
// timestamps, and ASS/SubRip brace overrides using a reusable byte scratch
// buffer without regex overhead. When markup is stripped, the returned string
// aliases scratch; callers that retain it past the next call must clone it.
func stripCaptionMarkup(s string, scratch []byte) (string, []byte) {
	if strings.IndexByte(s, '<') < 0 && strings.IndexByte(s, '{') < 0 {
		return s, scratch
	}
	scratch = scratch[:0]
	last := 0
	for i := 0; i < len(s); {
		switch s[i] {
		case '<':
			if end := matchCaptionAngleTag(s, i); end > 0 {
				scratch = append(scratch, s[last:i]...)
				i = end
				last = end
				continue
			}
		case '{':
			if end := matchCaptionBraceTag(s, i); end > 0 {
				scratch = append(scratch, s[last:i]...)
				i = end
				last = end
				continue
			}
		}
		i++
	}
	if last == 0 {
		return s, scratch
	}
	scratch = append(scratch, s[last:]...)
	if len(scratch) == 0 {
		return "", scratch
	}
	return unsafe.String(unsafe.SliceData(scratch), len(scratch)), scratch
}

func isCaptionASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

// matchCaptionAngleTag matches WebVTT/SRT formatting tags
// `</?(?:b|i|u|s|font|c|v|lang|ruby|rt)(?:\.[^\s>.]+)*(?:[ \t][^>]*|/)?>`
// (case-insensitive) and inline cue timestamps `<[0-9]{2}:(?:[0-9]{2}:)?[0-9]{2}\.[0-9]{3}>`.
// Returns the index immediately after '>' on match, or -1 otherwise.
func matchCaptionAngleTag(s string, start int) int {
	n := len(s)
	i := start + 1
	if i >= n {
		return -1
	}
	// Inline WebVTT timestamp tag: <MM:SS.mmm> or <HH:MM:SS.mmm>.
	if isCaptionASCIIDigit(s[i]) {
		if start+11 <= n &&
			isCaptionASCIIDigit(s[start+2]) && s[start+3] == ':' &&
			isCaptionASCIIDigit(s[start+4]) && isCaptionASCIIDigit(s[start+5]) && s[start+6] == '.' &&
			isCaptionASCIIDigit(s[start+7]) && isCaptionASCIIDigit(s[start+8]) && isCaptionASCIIDigit(s[start+9]) &&
			s[start+10] == '>' {
			return start + 11
		}
		if start+14 <= n &&
			isCaptionASCIIDigit(s[start+2]) && s[start+3] == ':' &&
			isCaptionASCIIDigit(s[start+4]) && isCaptionASCIIDigit(s[start+5]) && s[start+6] == ':' &&
			isCaptionASCIIDigit(s[start+7]) && isCaptionASCIIDigit(s[start+8]) && s[start+9] == '.' &&
			isCaptionASCIIDigit(s[start+10]) && isCaptionASCIIDigit(s[start+11]) && isCaptionASCIIDigit(s[start+12]) &&
			s[start+13] == '>' {
			return start + 14
		}
		return -1
	}
	if s[i] == '/' {
		i++
		if i >= n {
			return -1
		}
	}
	// Tag name: b|i|u|s|font|c|v|lang|ruby|rt (case-insensitive).
	nameStart := i
	var lower [4]byte
	nameLen := 0
	for i < n && nameLen < len(lower) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		} else if c < 'a' || c > 'z' {
			break
		}
		lower[nameLen] = c
		nameLen++
		i++
	}
	if nameLen == 0 || (i < n && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z'))) {
		return -1
	}
	_ = nameStart
	switch nameLen {
	case 1:
		switch lower[0] {
		case 'b', 'i', 'u', 's', 'c', 'v':
		default:
			return -1
		}
	case 2:
		if lower[0] != 'r' || lower[1] != 't' {
			return -1
		}
	case 4:
		if !((lower[0] == 'f' && lower[1] == 'o' && lower[2] == 'n' && lower[3] == 't') ||
			(lower[0] == 'l' && lower[1] == 'a' && lower[2] == 'n' && lower[3] == 'g') ||
			(lower[0] == 'r' && lower[1] == 'u' && lower[2] == 'b' && lower[3] == 'y')) {
			return -1
		}
	default:
		return -1
	}
	// Optional dot-separated class names: (?:\.[^\s>.]+)*
	for i < n && s[i] == '.' {
		i++
		segStart := i
		for i < n && s[i] != '>' && s[i] != '.' && !isASCIIWhitespace(s[i]) {
			i++
		}
		if i == segStart {
			return -1
		}
	}
	if i >= n {
		return -1
	}
	if s[i] == '>' {
		return i + 1
	}
	if s[i] == '/' {
		if i+1 < n && s[i+1] == '>' {
			return i + 2
		}
		return -1
	}
	if s[i] == ' ' || s[i] == '\t' {
		if rel := strings.IndexByte(s[i+1:], '>'); rel >= 0 {
			return i + 1 + rel + 1
		}
	}
	return -1
}

// matchCaptionBraceTag matches ASS override blocks `{\...}` and SubRip style
// brace tags `{b}`, `{/b}`, `{i}`, `{/i}`, `{u}`, `{/u}`, `{s}`, `{/s}`.
func matchCaptionBraceTag(s string, start int) int {
	if start+2 >= len(s) {
		return -1
	}
	rel := strings.IndexByte(s[start+1:], '}')
	if rel <= 0 {
		return -1
	}
	end := start + 1 + rel + 1
	inner := s[start+1 : start+1+rel]
	if inner[0] == '\\' {
		return end
	}
	if len(inner) == 1 {
		c := inner[0] | 0x20
		if c == 'b' || c == 'i' || c == 'u' || c == 's' {
			return end
		}
	} else if len(inner) == 2 && inner[0] == '/' {
		c := inner[1] | 0x20
		if c == 'b' || c == 'i' || c == 'u' || c == 's' {
			return end
		}
	}
	return -1
}

// parseCueTimingLine recognizes a real cue timing line: text on both sides of
// the arrow must parse as timestamps and the cue must end after it starts.
// WebVTT header metadata such as "X-Comment: A --> B" is therefore not
// mistaken for a cue timing line. Both timestamps are parsed once here so
// callers never re-parse the same line.
func parseCueTimingLine(line string) (start, end time.Duration, ok bool) {
	from, rest, found := strings.Cut(line, "-->")
	if !found {
		return 0, 0, false
	}
	// WebVTT cue layout follows the ending time.
	i := 0
	for i < len(rest) && isASCIIWhitespace(rest[i]) {
		i++
	}
	if i == len(rest) {
		return 0, 0, false
	}
	endStart := i
	for i < len(rest) && !isASCIIWhitespace(rest[i]) {
		i++
	}
	endField := rest[endStart:i]
	start, startOK := captionTimestamp(from)
	end, endOK := captionTimestamp(endField)
	if !startOK || !endOK || start >= end {
		return 0, 0, false
	}
	return start, end, true
}

func isVTTHeader(line string) bool {
	return line == "WEBVTT" || strings.HasPrefix(line, "WEBVTT ") || strings.HasPrefix(line, "WEBVTT\t")
}

// ParseASS returns Advanced SubStation Alpha / SubStation Alpha dialogue cues
// in start-time order, with ASS layout tags removed.
func ParseASS(raw string) []Cue {
	return parseASSLines(captionLines(raw))
}

func parseASSLines(lines captionInput) []Cue {
	var spans []parsedCueSpan
	var textBuf []byte
	if len(lines) >= 256 {
		spans = make([]parsedCueSpan, 0, min(len(lines)/64, 8192))
		textBuf = make([]byte, 0, min(len(lines)/2, 256<<10))
	}
	var scratch []byte
	var values [maxASSFormatFields]string
	inEvents := true // also accept a standalone events block
	count, startIndex, endIndex, textIndex := 10, 1, 2, 9
	for len(lines) > 0 {
		line, _ := lines.next()
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inEvents = strings.EqualFold(line, "[Events]")
			continue
		}
		kind, fields, ok := strings.Cut(line, ":")
		if !inEvents || !ok {
			continue
		}
		kind = strings.TrimSpace(kind)
		if kind != "Dialogue" && kind != "Format" {
			kind = strings.ToLower(kind)
		}
		switch kind {
		case "Format", "format":
			names, ok := splitASSFormat(fields)
			if !ok {
				// An absurdly wide Format line is rejected as a whole so the
				// previous (or default) layout keeps parsing the events.
				continue
			}
			count, startIndex, endIndex, textIndex = len(names), -1, -1, -1
			for i, name := range names {
				switch strings.ToLower(strings.TrimSpace(name)) {
				case "start":
					startIndex = i
				case "end":
					endIndex = i
				case "text":
					textIndex = i
				}
			}
		case "Dialogue", "dialogue":
			if startIndex < 0 || endIndex < 0 || textIndex < 0 {
				continue
			}
			if !splitASSFields(fields, values[:count], textIndex) {
				continue
			}
			start, startOK := captionTimestamp(values[startIndex])
			end, endOK := captionTimestamp(values[endIndex])
			if !startOK || !endOK || start >= end {
				continue
			}
			var text string
			text, scratch = formatASSText(values[textIndex], scratch)
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			off := len(textBuf)
			textBuf = append(textBuf, text...)
			spans = append(spans, parsedCueSpan{start: start, end: end, off: off, n: len(text)})
		}
	}
	return finalizeCueSpans(spans, textBuf)
}

// maxASSFormatFields bounds a [Events] Format line. Real ASS/SSA files declare at
// most ten columns; an untrusted sidecar could otherwise advertise millions of
// columns and make the fixed-width field split allocate far past any legitimate
// layout.
const maxASSFormatFields = 64

// splitASSFormat splits a Format line into field names, refusing a line wider
// than maxASSFormatFields. SplitN stops at the cap, so a hostile column list
// costs a bounded number of allocations instead of one per column.
func splitASSFormat(fields string) ([]string, bool) {
	names := strings.SplitN(fields, ",", maxASSFormatFields+1)
	if len(names) > maxASSFormatFields {
		return nil, false
	}
	return names, true
}

// The Text field can contain commas. Preserve it while reading the fixed-width
// set of leading and trailing fields.
func splitASSFields(line string, fields []string, textIndex int) bool {
	for i := 0; i < textIndex; i++ {
		var ok bool
		fields[i], line, ok = strings.Cut(line, ",")
		if !ok {
			return false
		}
	}
	for i := len(fields) - 1; i > textIndex; i-- {
		comma := strings.LastIndexByte(line, ',')
		if comma < 0 {
			return false
		}
		line, fields[i] = line[:comma], line[comma+1:]
	}
	fields[textIndex] = line
	return true
}

// formatASSText reuses scratch across dialogue lines. Strip overrides first
// so an escape split by an override is read the same way as a contiguous one.
func formatASSText(text string, scratch []byte) (string, []byte) {
	if strings.IndexAny(text, "{\\") < 0 {
		return text, scratch
	}
	scratch = scratch[:0]
	remaining := text
	drawing := false
	for {
		plain, override, found := strings.Cut(remaining, "{")
		if !found {
			break
		}
		tags, rest, closed := strings.Cut(override, "}")
		if !closed {
			break
		}
		if !drawing {
			scratch = append(scratch, plain...)
		}
		_, tags, _ = strings.Cut(tags, `\`)
		for tag := range strings.SplitSeq(tags, `\`) {
			if level, ok := strings.CutPrefix(tag, "p"); ok {
				level = strings.TrimSpace(level)
				n := 0
				for n < len(level) && level[n] >= '0' && level[n] <= '9' {
					n++
				}
				if n > 0 {
					drawing = strings.Trim(level[:n], "0") != ""
				}
			}
		}
		remaining = rest
	}
	if !drawing {
		scratch = append(scratch, remaining...)
	}
	read, written := 0, 0
	for {
		next := bytes.IndexByte(scratch[read:], '\\')
		if next < 0 || read+next+1 == len(scratch) {
			written += copy(scratch[written:], scratch[read:])
			break
		}
		end := read + next
		switch scratch[end+1] {
		case 'N', 'n', 'h':
			written += copy(scratch[written:], scratch[read:end])
			scratch[written] = ' '
			written++
			read = end + 2
		default:
			read, written = end+1, written+copy(scratch[written:], scratch[read:end+1])
		}
	}
	if written == 0 {
		return "", scratch
	}
	return unsafe.String(unsafe.SliceData(scratch), written), scratch
}

func sortCues(cues []Cue) []Cue {
	if !cuesSortedByStart(cues) {
		slices.SortStableFunc(cues, func(a, b Cue) int { return cmp.Compare(a.Start, b.Start) })
	}
	return cues
}

// Accept hours:minutes:seconds and WebVTT's shortened minutes:seconds.
// SRT uses comma milliseconds, while WebVTT and ASS use a period.
func captionTimestamp(raw string) (time.Duration, bool) {
	s := strings.TrimSpace(raw)
	if len(s) < 7 {
		return 0, false
	}
	var parts [3]string
	n := 0
	for {
		colon := strings.IndexByte(s, ':')
		if colon < 0 {
			if n >= len(parts) {
				return 0, false
			}
			parts[n] = s
			n++
			break
		}
		if n >= len(parts)-1 {
			return 0, false
		}
		parts[n] = s[:colon]
		n++
		s = s[colon+1:]
	}
	if n < 2 {
		return 0, false
	}
	last := parts[n-1]
	dot := strings.IndexByte(last, '.')
	if dot < 0 {
		dot = strings.IndexByte(last, ',')
	}
	fracLen := len(last) - dot - 1
	if dot < 1 || fracLen < 1 || fracLen > 9 {
		return 0, false
	}
	fraction, ok := parseASCIIUint32(last[dot+1:])
	if !ok {
		return 0, false
	}
	for i := fracLen; i < 9; i++ {
		fraction *= 10
	}
	parts[n-1] = last[:dot]
	var seconds uint64
	for i := 0; i < n; i++ {
		value, ok := parseASCIIUint32(parts[i])
		if !ok || (value >= 60 && (i != 0 || n != 3)) {
			return 0, false
		}
		seconds = seconds*60 + value
	}
	if seconds > (math.MaxInt64-fraction)/uint64(time.Second) {
		return 0, false
	}
	return time.Duration(seconds*uint64(time.Second) + fraction), true
}

func parseASCIIUint32(s string) (uint64, bool) {
	if len(s) == 0 || len(s) > 10 {
		return 0, false
	}
	var v uint64
	for i := 0; i < len(s); i++ {
		d := s[i] - '0'
		if d > 9 {
			return 0, false
		}
		v = v*10 + uint64(d)
	}
	if v > math.MaxUint32 {
		return 0, false
	}
	return v, true
}

// DecodeCaptionBytes recognizes Unicode, GB18030 (including GBK), and
// Windows-1252. It preserves the bytes if no legible decoding fits.
func DecodeCaptionBytes(raw []byte) string {
	return decodeCaptionBytes(raw, "")
}

func decodeCaptionBytes(raw []byte, charset string) string {
	switch {
	case bytes.HasPrefix(raw, []byte{0xff, 0xfe}):
		return strings.TrimPrefix(decodeUTF16Caption(raw[2:], binary.LittleEndian), "\ufeff")
	case bytes.HasPrefix(raw, []byte{0xfe, 0xff}):
		return strings.TrimPrefix(decodeUTF16Caption(raw[2:], binary.BigEndian), "\ufeff")
	case bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")):
		return string(raw[3:])
	}
	// An explicit legacy charset takes precedence over encoding guesses.
	label := strings.ToLower(strings.TrimSpace(charset))
	var declared encoding.Encoding
	switch label {
	case "", "utf-8", "utf8":
	case "windows-1252", "cp1252":
		declared = charmap.Windows1252
	case "iso-8859-1":
		declared = charmap.ISO8859_1
	case "gbk", "gb2312", "cp936", "windows-936":
		declared = simplifiedchinese.GBK
	case "gb18030":
		declared = simplifiedchinese.GB18030
	default:
		declared, _ = htmlindex.Get(label)
		if declared == nil || declared == encoding.Replacement {
			declared, _ = ianaindex.MIME.Encoding(label)
		}
	}
	if declared != nil && declared != encoding.Replacement {
		if decoded, err := declared.NewDecoder().Bytes(raw); err == nil && isLegibleCaptionText(decoded) {
			return strings.TrimPrefix(string(decoded), "\ufeff")
		}
	}
	if order, ok := detectBOMlessCaptionUTF16(raw); ok {
		return decodeUTF16Caption(raw, order)
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	return decodeLegacyCaptionBytes(raw)
}

// decodeLegacyCaptionBytes chooses a reading for an unlabeled, non-UTF-8
// caption by decoding the whole document with every supported legacy encoding
// and keeping the candidate whose byte structure and characters are plausible.
//
// A single two-byte sequence proves nothing: the Windows-1252 reading of
// "\u00a1\u00c1nimo!" (A1 C1) is also a valid GBK pair, the GBK reading of a Big5 note is
// often valid, and Shift-JIS text reads as plausible (if rare) GB18030
// ideographs. The decision therefore looks at the document as a whole. Full
// width kana are decisive for Shift-JIS, an unreadable GB18030 candidate points
// at Big5, strong GB2312/GB18030 structures stand on their own, and a GBK
// extension pair is accepted only when the Windows-1252 reading is implausible
// mojibake rather than Western prose.
func decodeLegacyCaptionBytes(raw []byte) string {
	gb, gbOK := decodeLegacyCaptionCandidate(simplifiedchinese.GB18030, raw)
	big5, big5OK := decodeLegacyCaptionCandidate(traditionalchinese.Big5, raw)
	sjis, sjisOK := decodeLegacyCaptionCandidate(japanese.ShiftJIS, raw)
	win, winOK := decodeLegacyCaptionCandidate(charmap.Windows1252, raw)
	winPlausible := winOK && plausibleWindows1252CaptionText(win)
	switch {
	case sjisOK && captionKanaDominates(sjis):
		return strings.TrimPrefix(sjis, "\ufeff")
	case big5OK && hasCaptionHan(big5) && (!(gbOK && hasCaptionHan(gb)) || hasCaptionKana(gb)):
		return strings.TrimPrefix(big5, "\ufeff")
	case gbOK && (hasGB18030CaptionEvidence(raw) ||
		hasGB18030CaptionPairEvidence(raw) && !winPlausible):
		return strings.TrimPrefix(gb, "\ufeff")
	case winPlausible:
		return win
	case gbOK && hasCaptionHan(gb):
		return strings.TrimPrefix(gb, "\ufeff")
	case big5OK && hasCaptionHan(big5):
		return strings.TrimPrefix(big5, "\ufeff")
	case winOK:
		return win
	}
	return string(raw)
}

// decodeLegacyCaptionCandidate decodes raw with one legacy encoding and rejects
// a reading that produced replacement characters, controls or private-use
// runes. A decoder does not report those as errors, so the decoded text is the
// only signal that the bytes did not belong to this encoding.
func decodeLegacyCaptionCandidate(enc encoding.Encoding, raw []byte) (string, bool) {
	decoded, err := enc.NewDecoder().Bytes(raw)
	if err != nil || !isLegibleCaptionText(decoded) {
		return "", false
	}
	return string(decoded), true
}

// hasCaptionHan reports whether decoded contains a Han ideograph. Kana and
// fullwidth punctuation do not count, so a GB18030 reading of Big5 text (whose
// kana rows decode to hiragana) never stands in for Chinese.
func hasCaptionHan(decoded string) bool {
	return strings.ContainsFunc(decoded, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}

// isCaptionKana reports fullwidth Japanese kana. Halfwidth katakana is not
// included: it is what a Chinese GBK pair usually becomes under Shift-JIS, so
// counting it would make every legacy Chinese caption look Japanese.
func isCaptionKana(r rune) bool {
	return r >= 0x3041 && r <= 0x309f || r >= 0x30a1 && r <= 0x30ff || r >= 0x31f0 && r <= 0x31ff
}

func hasCaptionKana(decoded string) bool {
	return strings.ContainsFunc(decoded, isCaptionKana)
}

// captionKanaDominates reports a coherent Japanese reading: at least two kana
// and kana making up at least half of the non-ASCII text. One stray kana in an
// otherwise Chinese document must not select Shift-JIS.
func captionKanaDominates(decoded string) bool {
	kana, nonASCII := 0, 0
	for _, r := range decoded {
		if r > 0x7e {
			nonASCII++
		}
		if isCaptionKana(r) {
			kana++
		}
	}
	return kana >= 2 && kana*2 >= nonASCII
}

// plausibleWindows1252CaptionText reports whether decoded looks like Western
// prose rather than the output of reading CJK bytes as Windows-1252. The
// Windows-1252 symbol block (\u0192, \u02c6, \u02dc, \u00a4 and their neighbours) is typical of
// mojibake and is rejected; the euro sign, smart quotes, dashes, ellipsis,
// bullets and the Latin-1 letters and punctuation are ordinary caption text
// only when they appear in plausible context rather than isolated mojibake
// clusters such as "1‚€" (GBK "1個").
func plausibleWindows1252CaptionText(decoded string) bool {
	runes := []rune(decoded)
	for _, r := range runes {
		if !isAllowedWindows1252CaptionRune(r) {
			return false
		}
	}
	for i := 0; i < len(runes); {
		if !isWin1252NonASCIIPunctOrSymbol(runes[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(runes) && isWin1252NonASCIIPunctOrSymbol(runes[j]) {
			j++
		}
		if !plausibleWin1252PunctSymbolCluster(runes, i, j) {
			return false
		}
		i = j
	}
	return true
}

func isAllowedWindows1252CaptionRune(r rune) bool {
	switch {
	case r == '\r' || r == '\n' || r == '\t':
		return true
	case r >= 0x20 && r <= 0x7e:
		return true
	case r >= 0xc0 && r <= 0xff: // Latin-1 letters plus × (0xd7) and ÷ (0xf7).
		return true
	case r == 0xa1 || r == 0xa2 || r == 0xa3 || r == 0xa5 || r == 0xa7 ||
		r == 0xa9 || r == 0xaa || r == 0xab || r == 0xae ||
		r == 0xb0 || r == 0xb1 || r == 0xb2 || r == 0xb3 || r == 0xb5 ||
		r == 0xb7 || r == 0xb9 || r == 0xba || r == 0xbb ||
		r == 0xbc || r == 0xbd || r == 0xbe || r == 0xbf:
		return true
	case r == 0x20ac: // €
		return true
	case r == 0x2018 || r == 0x2019 || r == 0x201a || r == 0x201c || r == 0x201d || r == 0x201e:
		return true
	case r == 0x2013 || r == 0x2014 || r == 0x2026 || r == 0x2022 || r == 0x2122:
		return true
	case r == 0x0152 || r == 0x0153 || r == 0x0160 || r == 0x0161 || r == 0x017d || r == 0x017e || r == 0x0178:
		return true
	default:
		return false
	}
}

func isWin1252NonASCIIPunctOrSymbol(r rune) bool {
	return r > 0x7e && !unicode.IsLetter(r)
}

func isWin1252OpenQuote(r rune) bool {
	return r == 0x2018 || r == 0x201c || r == 0x201a || r == 0x201e || r == 0x00ab
}

func isWin1252CloseQuote(r rune) bool {
	return r == 0x2019 || r == 0x201d || r == 0x00bb
}

func isWin1252Dash(r rune) bool {
	return r == 0x2013 || r == 0x2014
}

func isWin1252Inverted(r rune) bool {
	return r == 0x00a1 || r == 0x00bf
}

func isWin1252Currency(r rune) bool {
	return r == 0x20ac || r == 0x00a3 || r == 0x00a5 || r == 0x00a2
}

func isWin1252NumericSuffix(r rune) bool {
	return r == 0x00b0 || r == 0x00b2 || r == 0x00b3 || r == 0x00b9 ||
		r == 0x00bc || r == 0x00bd || r == 0x00be
}

// plausibleWin1252PunctSymbolCluster checks a maximal contiguous run of
// non-ASCII punctuation/symbol runes in context. Low-9 quotes (‚ „) only open
// Western quotations (never directly after a word/digit or ending a line), and
// multi-rune clusters must consist of natural Western typographic pairs.
func plausibleWin1252PunctSymbolCluster(runes []rune, start, end int) bool {
	if end-start > 3 {
		return false
	}
	for k := start; k < end; k++ {
		if runes[k] == 0x201a || runes[k] == 0x201e {
			if k > 0 && (unicode.IsLetter(runes[k-1]) || unicode.IsDigit(runes[k-1])) {
				return false
			}
			if k+1 >= len(runes) || unicode.IsSpace(runes[k+1]) {
				return false
			}
			right := runes[k+1]
			if isWin1252Currency(right) && (k+2 >= len(runes) || !unicode.IsDigit(runes[k+2])) {
				return false
			}
		}
	}
	for k := start; k+1 < end; k++ {
		var prev, next rune
		if k > 0 {
			prev = runes[k-1]
		}
		if k+2 < len(runes) {
			next = runes[k+2]
		}
		if !plausibleWin1252PunctPair(runes[k], runes[k+1], prev, next) {
			return false
		}
	}
	return true
}

func plausibleWin1252PunctPair(a, b, prev, next rune) bool {
	switch {
	case a == 0x2026 && (isWin1252CloseQuote(b) || b == 0x2018 || b == 0x201c || isWin1252Dash(b)):
		return true
	case isWin1252OpenQuote(a) && (b == 0x2026 || isWin1252Inverted(b) || isWin1252OpenQuote(b)):
		return true
	case isWin1252Dash(a) && (isWin1252OpenQuote(b) || b == 0x2026 || isWin1252Inverted(b)):
		return true
	case (isWin1252CloseQuote(a) || a == 0x2018 || a == 0x201c) && (isWin1252Dash(b) || isWin1252CloseQuote(b)):
		return true
	case isWin1252Inverted(a) && isWin1252OpenQuote(b):
		return true
	case isWin1252OpenQuote(a) && isWin1252Currency(b) && unicode.IsDigit(next):
		return true
	case (isWin1252Currency(a) || isWin1252NumericSuffix(a)) && unicode.IsDigit(prev) &&
		(isWin1252CloseQuote(b) || b == 0x2026 || isWin1252Dash(b)):
		return true
	case (a == 0x2122 || a == 0x00ae) && (unicode.IsLetter(prev) || unicode.IsDigit(prev)) &&
		(isWin1252CloseQuote(b) || b == 0x2026 || isWin1252Dash(b)):
		return true
	default:
		return false
	}
}

func decodeUTF16Caption(raw []byte, order binary.ByteOrder) string {
	var text strings.Builder
	// Two output bytes per code unit leave room for mixed ASCII and CJK text.
	text.Grow(len(raw))
	for len(raw) >= 2 {
		r := rune(order.Uint16(raw))
		raw = raw[2:]
		if utf16.IsSurrogate(r) {
			if len(raw) >= 2 {
				r = utf16.DecodeRune(r, rune(order.Uint16(raw)))
				if r != utf8.RuneError {
					raw = raw[2:]
				}
			} else {
				r = utf8.RuneError
			}
		}
		text.WriteRune(r)
	}
	return strings.TrimRight(text.String(), "\x00")
}

// maxCaptionEncodingSample bounds the prefix inspected for BOM-less UTF-16.
const maxCaptionEncodingSample = 512

// detectBOMlessCaptionUTF16 recognizes UTF-16LE/UTF-16BE text that carries no
// BOM. ASCII code units put a NUL on the odd index for little endian and the
// even index for big endian. A caption marker identifies the byte order even
// when non-ASCII dialogue dominates the sample.
func detectBOMlessCaptionUTF16(raw []byte) (binary.ByteOrder, bool) {
	sample := raw[:min(len(raw)&^1, maxCaptionEncodingSample)]
	if len(raw)&^1 == len(sample) {
		for len(sample) >= 2 && sample[len(sample)-2] == 0 && sample[len(sample)-1] == 0 {
			sample = sample[:len(sample)-2]
		}
	}
	if len(sample) < 4 {
		return nil, false
	}
	pairs := len(sample) / 2
	var oddNul, evenNul int
	for i := 0; i < len(sample); i += 2 {
		if sample[i] == 0 && sample[i+1] == 0 {
			return nil, false
		}
		if sample[i+1] == 0 {
			oddNul++
		} else if sample[i] == 0 {
			evenNul++
		}
	}
	var likely binary.ByteOrder
	for _, candidate := range []struct {
		order      binary.ByteOrder
		nul, other int
	}{{binary.LittleEndian, oddNul, evenNul}, {binary.BigEndian, evenNul, oddNul}} {
		if candidate.nul < 2 {
			continue
		}
		probe := sample
		last := candidate.order.Uint16(sample[len(sample)-2:])
		if last >= 0xd800 && last <= 0xdbff {
			// Keep a surrogate pair together when the sample ends between its units.
			if len(raw) >= len(sample)+2 && len(sample) == maxCaptionEncodingSample {
				probe = raw[:len(sample)+2]
			} else if len(raw)&^1 == len(sample) {
				probe = sample[:len(sample)-2]
			}
		}
		decoded := decodeUTF16Caption(probe, candidate.order)
		if strings.ContainsRune(decoded, utf8.RuneError) || strings.ContainsFunc(decoded, isCaptionControl) {
			continue
		}
		if strings.Contains(decoded, "-->") || strings.HasPrefix(decoded, "WEBVTT") || strings.Contains(decoded, "[Events]") {
			return candidate.order, true
		}
		if 4*candidate.nul >= pairs && 4*candidate.other <= candidate.nul {
			likely = candidate.order
		}
	}
	return likely, likely != nil
}

// A GBK lead byte paired with an ASCII letter can also be a Windows-1252
// accent or quote followed by an ordinary letter. Look for stronger evidence
// before replacing the original bytes with a legacy decode.
//
// Windows-1252 subtitles routinely contain single high bytes (0x80 is the euro
// sign, 0x85/0x91-0x97 are ellipsis, quotes and dashes) and pairs such as
// "…”" or "café…". Every one of those byte pairs decodes as a valid
// two-byte GB18030 ideograph, so treating any adjacent high bytes as GB18030
// evidence silently turns Western text into CJK mojibake.
//
// Strong evidence is a structure a Windows-1252 document cannot produce: a
// byte undefined in Windows-1252, a complete four-byte GB18030 sequence, a
// GB2312 ideograph pair (lead 0xB0..0xF7, trail 0xA1..0xFE), or a GBK ideograph
// with an ASCII trail that cannot continue a Latin word ("語" but not "Ça").
// GBK extension pairs such as 83 C9 / 82 80 ("兩個") are handled separately:
// they are also a Windows-1252 symbol pair, so they only count when that
// reading is implausible.
func hasGB18030CaptionEvidence(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		lead := raw[i]
		switch lead {
		case 0x81, 0x8d, 0x8f, 0x90, 0x9d:
			// Undefined in Windows-1252, so these bytes only occur in GBK/GB18030 text.
			return true
		}
		if lead < 0x81 || lead == 0xff || i+1 >= len(raw) {
			continue
		}
		trail := raw[i+1]
		if trail >= '0' && trail <= '9' {
			// A four-byte GB18030 sequence is lead, digit, lead, digit. A lone
			// digit after a lead is neither a GBK pair nor a Windows-1252
			// letter-plus-digit ("N°2") worth re-decoding.
			if i+3 < len(raw) && raw[i+2] >= 0x81 && raw[i+2] <= 0xfe &&
				raw[i+3] >= '0' && raw[i+3] <= '9' {
				return true
			}
			continue
		}
		// Common GB2312/GBK ideographs pair a lead in 0xB0..0xF7 with a trail
		// in 0xA1..0xFE. Windows-1252 reaches this pair only with an unusual
		// adjacent accent pair, so it is strong evidence. The 0xA1..0xAF rows
		// are GBK symbols, Greek and Cyrillic, which Windows-1252 text can
		// reproduce ("¡Ánimo!"), so they are not counted here.
		if lead >= 0xb0 && lead <= 0xf7 && trail >= 0xa1 && trail <= 0xfe {
			return true
		}
		// Two adjacent GBK Han extension pairs can look like alternating
		// Latin-1 accents and Windows-1252 extensions (電話 reads as ëŠÔ’).
		// Require an extended letter in that pattern so ordinary smart
		// punctuation adjoining an accented letter is still plausible.
		if i+3 < len(raw) && lead >= 0xb0 && lead <= 0xf7 &&
			trail >= 0x80 && trail <= 0x9f &&
			raw[i+2] >= 0xb0 && raw[i+2] <= 0xf7 &&
			raw[i+3] >= 0x80 && raw[i+3] <= 0x9f &&
			(unicode.IsLetter(charmap.Windows1252.DecodeByte(trail)) ||
				unicode.IsLetter(charmap.Windows1252.DecodeByte(raw[i+3]))) {
			return true
		}
		// A standalone GBK pair with an ASCII trail (for example "語") is
		// delimited by whitespace on both sides. The same bytes inside an
		// ASCII word are a Windows-1252 accent or quote ("don’t"), and a
		// lowercase trail is a natural accented word start ("Ça va"), so only
		// an uppercase letter or a symbol counts here.
		if trail >= 0x40 && trail < 0x7f && (trail < 'a' || trail > 'z') &&
			(i == 0 || raw[i-1] <= ' ') &&
			(i+2 == len(raw) || raw[i+2] <= ' ') {
			return true
		}
	}
	return false
}

// hasGB18030CaptionPairEvidence reports a valid two-byte GB18030 pair without
// deciding what it means: the same bytes are a GBK extension ideograph
// ("兩個") or a Western accented word or symbol pair. The caller accepts this
// softer evidence only when the Windows-1252 reading is implausible.
func hasGB18030CaptionPairEvidence(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		lead := raw[i]
		if lead < 0x81 || lead == 0xff || i+1 >= len(raw) {
			continue
		}
		trail := raw[i+1]
		if trail < 0x40 || trail == 0x7f || trail == 0xff {
			continue
		}
		if trail >= '0' && trail <= '9' {
			// A lone digit after a lead belongs to neither a GBK pair nor a
			// Western accent; four-byte sequences are strong evidence above.
			continue
		}
		return true
	}
	return false
}

func isCaptionControl(r rune) bool {
	return r != '\r' && r != '\n' && r != '\t' && unicode.IsControl(r)
}

// isLegibleCaptionText reports whether decoded text looks like real UTF-8 text
// rather than the output of decoding a different encoding with GB18030.
func isLegibleCaptionText(decoded []byte) bool {
	return len(decoded) > 0 && !bytes.ContainsFunc(decoded, func(r rune) bool {
		return r == utf8.RuneError || isCaptionControl(r) || unicode.Is(unicode.Co, r)
	})
}

// ParseAutoBytes decodes and parses a SubRip, WebVTT, or ASS/SSA sidecar.
func ParseAutoBytes(raw []byte) []Cue {
	return parseCaptionText(DecodeCaptionBytes(raw))
}

// ParseAuto detects WebVTT and ASS/SSA and otherwise tries SubRip. Strings
// with NUL bytes or invalid UTF-8 use the same decoding as ParseAutoBytes.
func ParseAuto(raw string) []Cue {
	if strings.IndexByte(raw, 0) >= 0 || !utf8.ValidString(raw) {
		return ParseAutoBytes([]byte(raw))
	}
	return parseCaptionText(strings.TrimPrefix(raw, "\ufeff"))
}

func parseCaptionText(raw string) []Cue {
	lines := captionLines(raw)
	for probe := lines; len(probe) > 0; {
		line, _ := probe.next()
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if isVTTHeader(line) {
			return parseWebVTTLines(lines)
		}
		switch strings.ToLower(line) {
		case "[script info]", "[events]", "[v4 styles]", "[v4+ styles]":
			return parseASSLines(lines)
		}
		break
	}
	srt := lines
	if cues := parseArrowCues(srt.next, false, len(srt)); len(cues) > 0 {
		return cues
	}
	return parseASSLines(lines)
}

// maxURLSubtitleBytes bounds an online subtitle download to 8 MiB so a hostile
// or misbehaving URL can never exhaust memory.
const maxURLSubtitleBytes = 8 << 20

// urlSubtitleHTTPClient is used when FetchSubtitleFromURL receives a nil client
// and the subtitle URL points at a restricted origin (a LAN or loopback
// provider). It is deliberately unguarded: the user asked for that exact
// internal address, so the restricted-dial guard would refuse every connection
// the download is supposed to make.
var urlSubtitleHTTPClient = &http.Client{Timeout: 30 * time.Second}

// defaultPublicSubtitleHTTPClient is the shared fallback for a nil client and a
// public subtitle origin. It carries the restricted-dial guard, installed once
// at construction so the pool stays warm across downloads instead of cloning
// (and abandoning) two transports per call. The redirect policy is layered on a
// per-call shallow copy, which is free.
var defaultPublicSubtitleHTTPClient = source.WithRestrictedDialGuard(source.SameOriginClient(urlSubtitleHTTPClient))

// errSubtitleRestrictedRedirect refuses a redirect that would take a subtitle
// download launched at a public origin onto loopback, RFC1918, link-local or a
// cloud metadata endpoint.
var errSubtitleRestrictedRedirect = errors.New("字幕下载禁止重定向到受限地址")

// subtitleURLHeaderAllowed validates the on-wire name and value and filters
// routing, framing and hop-by-hop fields. Subtitle metadata cannot supply tabs
// in values, which HTTP field syntax otherwise permits.
func subtitleURLHeaderAllowed(key, value string) bool {
	if !httpguts.ValidHeaderFieldName(key) || !httpguts.ValidHeaderFieldValue(value) ||
		strings.ContainsRune(value, '\t') || isForbiddenSubtitleFFmpegHeader(key) {
		return false
	}
	name := strings.ToLower(key)
	switch name {
	case "proxy", "forwarded", "x-real-ip", "x-original-host", "x-original-url", "x-rewrite-url":
		return false
	}
	return !strings.HasPrefix(name, "x-forwarded-") &&
		!strings.HasPrefix(name, "proxy-") && !strings.HasPrefix(name, "sec-")
}

// subtitleConnectionHeaders returns the fields the metadata marks hop-by-hop.
func subtitleConnectionHeaders(headers map[string]string) map[string]struct{} {
	var nominated map[string]struct{}
	for key, value := range headers {
		if !strings.EqualFold(key, "Connection") && !strings.EqualFold(key, "Proxy-Connection") {
			continue
		}
		if !httpguts.ValidHeaderFieldValue(value) {
			continue
		}
		for token := range strings.SplitSeq(value, ",") {
			name := strings.Trim(token, " \t")
			if httpguts.ValidHeaderFieldName(name) {
				if nominated == nil {
					nominated = make(map[string]struct{})
				}
				nominated[strings.ToLower(name)] = struct{}{}
			}
		}
	}
	return nominated
}

func isRestrictedSubtitleHost(host string) bool {
	host = source.NormalizeMediaHost(host)
	return host != "" && (source.IsRestrictedMediaHost(host) || !strings.ContainsAny(host, ".:"))
}

// subtitleOriginJar keeps net/http from reattaching a domain cookie after the
// redirect hook has stripped the request headers. Each fetch owns its wrapper.
type subtitleOriginJar struct {
	base   http.CookieJar
	origin string
	left   bool
}

func (j *subtitleOriginJar) Cookies(u *url.URL) []*http.Cookie {
	if !j.left && source.CanonicalOrigin(u.String()) == j.origin {
		return j.base.Cookies(u)
	}
	return nil
}

func (j *subtitleOriginJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if !j.left && source.CanonicalOrigin(u.String()) == j.origin {
		j.base.SetCookies(u, cookies)
	}
}

func subtitleSameOriginClient(client *http.Client, endpoint *url.URL) *http.Client {
	scoped := source.SameOriginClient(client)
	if scoped.Jar != nil && endpoint != nil {
		jar := &subtitleOriginJar{base: scoped.Jar, origin: source.CanonicalOrigin(endpoint.String())}
		scoped.Jar = jar
		check := scoped.CheckRedirect
		scoped.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if err := check(req, via); err != nil {
				return err
			}
			jar.left = jar.left || source.CanonicalOrigin(req.URL.String()) != jar.origin
			return nil
		}
	}
	return scoped
}

// subtitleURLGuardRedirects layers the restricted redirect policy onto client,
// which already carries source.SameOriginClient's credential-stripping policy.
// It refuses a redirect from a public origin onto a restricted destination both
// before and after the wrapped policy runs, so neither the order of the two
// hooks nor a custom caller CheckRedirect can let one through.
func subtitleURLGuardRedirects(client *http.Client) *http.Client {
	cp := *client
	origCheck := client.CheckRedirect
	allowed := func(u *url.URL) bool {
		return u != nil && (u.Scheme == "http" || u.Scheme == "https") &&
			source.NormalizeMediaHost(u.Hostname()) != "" && !isRestrictedSubtitleHost(u.Hostname())
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !allowed(req.URL) {
			return errSubtitleRestrictedRedirect
		}
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		}
		if !allowed(req.URL) {
			return errSubtitleRestrictedRedirect
		}
		return nil
	}
	return &cp
}

// subtitleURLClient prepares the client for one subtitle download.
//
// A restricted origin (a LAN or loopback provider, or a loopback test server)
// keeps its previous behaviour: same-origin credential stripping only, with no
// dial or redirect guard, so local providers still work. A public origin gets
// both halves of the SSRF fix — the restricted-dial guard, which refuses a DNS
// answer pointing at loopback / RFC1918 / link-local / cloud-metadata before the
// socket opens, and the redirect guard, which refuses a 302 towards one of them.
//
// A nil client uses a shared, pre-guarded (or deliberately unguarded local)
// client so the connection pool survives across downloads. A caller-supplied
// client is cloned for this call; when that clone owns a private guarded pool the
// returned cleanup closes its idle connections, since they would otherwise sit
// parked until GC. A caller client that already carries the guard keeps its pool.
func subtitleURLClient(client *http.Client, endpoint *url.URL) (*http.Client, func()) {
	noop := func() {}
	restricted := endpoint != nil && isRestrictedSubtitleHost(endpoint.Hostname())
	if restricted {
		if client == nil {
			return source.SameOriginClient(urlSubtitleHTTPClient), noop
		}
		return subtitleSameOriginClient(client, endpoint), noop
	}
	if client == nil {
		return subtitleURLGuardRedirects(defaultPublicSubtitleHTTPClient), noop
	}
	guarded := subtitleURLGuardRedirects(source.WithRestrictedDialGuard(subtitleSameOriginClient(client, endpoint)))
	if source.IsRestrictedDialGuarded(client) || !source.IsRestrictedDialGuarded(guarded) {
		// Either the caller already shares a guarded pool, or its transport is a
		// custom RoundTripper with no dialer to guard (a fake transport in tests).
		return guarded, noop
	}
	return guarded, guarded.CloseIdleConnections
}

// FetchSubtitleFromURL downloads an online subtitle (APTV's
// URLSubtitleDataSource) and parses it as SubRip, WebVTT, or ASS/SSA.
// headers carry the channel's request headers (User-Agent, Referer, cookies)
// when the source requires them; invalid names, hop-by-hop/framing headers and
// invalid values are skipped.
func FetchSubtitleFromURL(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) ([]Cue, error) {
	if strings.ContainsRune(rawURL, '\\') {
		return nil, errors.New("字幕地址必须是有效的 HTTP(S) URL")
	}
	endpoint, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || source.NormalizeMediaHost(endpoint.Hostname()) == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.User != nil {
		return nil, errors.New("字幕地址必须是有效的 HTTP(S) URL")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("无法创建字幕下载请求")
	}
	nominated := subtitleConnectionHeaders(headers)
	for key, value := range headers {
		_, hopByHop := nominated[strings.ToLower(key)]
		if !hopByHop && subtitleURLHeaderAllowed(key, value) {
			req.Header.Set(key, value)
		}
	}
	// The request carries the channel's headers, which may include credentials.
	// A cross-origin redirect must not forward them to whatever host a signed
	// subtitle URL points at, so the client carries a same-origin redirect policy
	// that strips anything outside source.IsCrossOriginSafeHeader. A public
	// origin additionally refuses redirects onto restricted destinations and
	// dials only verified public addresses.
	doClient, cleanup := subtitleURLClient(client, endpoint)
	defer cleanup()
	resp, err := doClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载字幕失败：%w", source.ScrubURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("下载字幕失败：HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxURLSubtitleBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取字幕内容失败：%w", err)
	}
	if int64(len(data)) > maxURLSubtitleBytes {
		return nil, errors.New("字幕文件超过 8 MiB 限制")
	}
	_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	cues := parseCaptionText(decodeCaptionBytes(data, params["charset"]))
	if len(cues) == 0 {
		return nil, errors.New("未在字幕文件中解析到有效字幕条")
	}
	return cues, nil
}

// CueAt returns the most recently started active cue, or nil. The returned
// pointer refers to the input slice. Equal start times favor the first cue.
//
// Parsers return cues sorted by Start, so the common path binary-searches the
// last started cue and scans backwards for an active cue. Unsorted input
// follows the same lookup rules through a linear scan.
func CueAt(cues []Cue, pos time.Duration) *Cue {
	if len(cues) == 0 {
		return nil
	}
	if !cuesSortedByStart(cues) {
		return cueAtLinear(cues, pos)
	}
	return cueAtSorted(cues, pos)
}

// CueAtSorted returns the most recently started active cue, or nil, for a slice
// already ordered by Start, as ParseSRT, ParseWebVTT, ParseASS, ParseAuto and
// sortCues all produce. It skips CueAt's O(N) ordering check and binary-searches
// immediately, which is what per-frame callers such as a 60fps player loop over
// thousands of cues need. Activeness rules and equal-start tie-breaking are
// identical to CueAt; pass unordered slices to CueAt instead.
func CueAtSorted(cues []Cue, pos time.Duration) *Cue {
	return cueAtSorted(cues, pos)
}

// CuesAt returns all cues active at pos (Start <= pos < End) in ascending
// start-time order, preserving input order for equal starts. Returned pointers
// refer into the input slice.
func CuesAt(cues []Cue, pos time.Duration) []*Cue {
	if len(cues) == 0 {
		return nil
	}
	if !cuesSortedByStart(cues) {
		var active []*Cue
		for i := range cues {
			cue := &cues[i]
			if cue.Start <= pos && pos < cue.End {
				active = append(active, cue)
			}
		}
		if len(active) > 1 {
			slices.SortStableFunc(active, func(a, b *Cue) int { return cmp.Compare(a.Start, b.Start) })
		}
		return active
	}
	return CuesAtSorted(cues, pos)
}

// CuesAtSorted returns all cues active at pos (Start <= pos < End) for a slice
// already ordered by Start, in ascending start-time (and input) order.
func CuesAtSorted(cues []Cue, pos time.Duration) []*Cue {
	if len(cues) == 0 {
		return nil
	}
	hi := sort.Search(len(cues), func(i int) bool { return cues[i].Start > pos })
	var active []*Cue
	for i := hi - 1; i >= 0; i-- {
		if pos < cues[i].End {
			active = append(active, &cues[i])
		}
	}
	slices.Reverse(active)
	return active
}

// SortedCueIndex accelerates repeated playback lookups on a start-sorted track
// using a flat max-end segment tree. Single-cue At runs in O(log N), and
// ActiveIndices prunes expired subtrees in O(log N + K log(N/K) + K) (with the
// K log(N/K) output term defined as 0 at K = 0), even when an early long-running
// cue spans the entire track. It retains the original cues so later text
// translations remain visible. Rebuild it whenever the slice or its start/end
// timings change.
type SortedCueIndex struct {
	cues    []Cue
	size    int             // smallest power of two >= len(cues)
	maxTree []time.Duration // 1-indexed binary segment tree of End maxima over [0, size)
}

type cueSegFrame struct {
	node int
	l    int
	r    int
}

func NewSortedCueIndex(cues []Cue) *SortedCueIndex {
	n := len(cues)
	if n == 0 {
		return &SortedCueIndex{cues: cues}
	}
	size := 1
	for size < n {
		size <<= 1
	}
	tree := make([]time.Duration, 2*size)
	for i, c := range cues {
		tree[size+i] = c.End
	}
	for i := n; i < size; i++ {
		tree[size+i] = math.MinInt64
	}
	for i := size - 1; i >= 1; i-- {
		tree[i] = max(tree[i<<1], tree[i<<1|1])
	}
	return &SortedCueIndex{cues: cues, size: size, maxTree: tree}
}

func (idx *SortedCueIndex) findEdgeActive(lo, hi int, pos time.Duration, rightmost bool) int {
	if lo >= hi || idx.size == 0 || idx.maxTree[1] <= pos {
		return -1
	}
	var stack [64]cueSegFrame
	sp := 1
	stack[0] = cueSegFrame{node: 1, l: 0, r: idx.size}
	for sp > 0 {
		sp--
		f := stack[sp]
		if f.r <= lo || f.l >= hi || idx.maxTree[f.node] <= pos {
			continue
		}
		if f.r-f.l == 1 {
			return f.l
		}
		mid := (f.l + f.r) >> 1
		left := f.node << 1
		right := left | 1
		if rightmost {
			if lo < mid && idx.maxTree[left] > pos {
				stack[sp] = cueSegFrame{node: left, l: f.l, r: mid}
				sp++
			}
			if mid < hi && idx.maxTree[right] > pos {
				stack[sp] = cueSegFrame{node: right, l: mid, r: f.r}
				sp++
			}
		} else {
			if mid < hi && idx.maxTree[right] > pos {
				stack[sp] = cueSegFrame{node: right, l: mid, r: f.r}
				sp++
			}
			if lo < mid && idx.maxTree[left] > pos {
				stack[sp] = cueSegFrame{node: left, l: f.l, r: mid}
				sp++
			}
		}
	}
	return -1
}

// At returns the same cue as CueAtSorted in O(log N) time.
func (idx *SortedCueIndex) At(pos time.Duration) *Cue {
	if idx == nil || len(idx.cues) == 0 {
		return nil
	}
	hi := sort.Search(len(idx.cues), func(i int) bool { return idx.cues[i].Start > pos })
	last := idx.findEdgeActive(0, hi, pos, true)
	if last < 0 {
		return nil
	}
	start := idx.cues[last].Start
	startLo := sort.Search(last, func(i int) bool { return idx.cues[i].Start >= start })
	first := idx.findEdgeActive(startLo, last+1, pos, false)
	if first < 0 {
		return &idx.cues[last]
	}
	return &idx.cues[first]
}

// AllAt returns pointers to all cues active at pos (Start <= pos < End) in
// ascending start-time (and input) order in O(log N + K log(N/K) + K) time
// (with the K log(N/K) output term defined as 0 at K = 0).
func (idx *SortedCueIndex) AllAt(pos time.Duration) []*Cue {
	if idx == nil || len(idx.cues) == 0 {
		return nil
	}
	indices, _, _ := idx.ActiveIndices(pos, nil)
	if len(indices) == 0 {
		return nil
	}
	out := make([]*Cue, len(indices))
	for i, cueIdx := range indices {
		out[i] = &idx.cues[cueIdx]
	}
	return out
}

// ActiveIndices appends the indices of all cues active at pos (Start <= pos <
// End) to dst in ascending index order (start-time and input order), and
// returns the earliest transition instant after pos at which the active set can
// change (either the earliest End among active cues or the next cue's Start).
// Visits O(log N + K log(N/K) + K) nodes (with the K log(N/K) output term
// defined as 0 at K = 0), even when long-running cues span many expired cues.
func (idx *SortedCueIndex) ActiveIndices(pos time.Duration, dst []int) (indices []int, nextChange time.Duration, hasNext bool) {
	indices, nextChange, hasNext, _ = idx.activeIndicesCounted(pos, dst)
	return indices, nextChange, hasNext
}

func (idx *SortedCueIndex) activeIndicesCounted(pos time.Duration, dst []int) (indices []int, nextChange time.Duration, hasNext bool, visited int) {
	if idx == nil || len(idx.cues) == 0 {
		return dst, 0, false, 0
	}
	hi := sort.Search(len(idx.cues), func(i int) bool { return idx.cues[i].Start > pos })
	if hi < len(idx.cues) {
		nextChange, hasNext = idx.cues[hi].Start, true
	}
	if hi == 0 || idx.size == 0 || idx.maxTree[1] <= pos {
		return dst, nextChange, hasNext, 1
	}
	var stack [64]cueSegFrame
	sp := 1
	stack[0] = cueSegFrame{node: 1, l: 0, r: idx.size}
	for sp > 0 {
		sp--
		f := stack[sp]
		visited++
		if f.l >= hi || idx.maxTree[f.node] <= pos {
			continue
		}
		if f.r-f.l == 1 {
			cueIdx := f.l
			dst = append(dst, cueIdx)
			if end := idx.cues[cueIdx].End; !hasNext || end < nextChange {
				nextChange, hasNext = end, true
			}
			continue
		}
		mid := (f.l + f.r) >> 1
		left := f.node << 1
		right := left | 1
		if mid < hi && idx.maxTree[right] > pos {
			stack[sp] = cueSegFrame{node: right, l: mid, r: f.r}
			sp++
		}
		if idx.maxTree[left] > pos {
			stack[sp] = cueSegFrame{node: left, l: f.l, r: mid}
			sp++
		}
	}
	return dst, nextChange, hasNext, visited
}

func cuesSortedByStart(cues []Cue) bool {
	for i := 1; i < len(cues); i++ {
		if cues[i].Start < cues[i-1].Start {
			return false
		}
	}
	return true
}

func cueAtLinear(cues []Cue, pos time.Duration) *Cue {
	var active *Cue
	for i := range cues {
		cue := &cues[i]
		if cue.Start <= pos && pos < cue.End && (active == nil || cue.Start > active.Start) {
			active = cue
		}
	}
	return active
}

// cueAtSorted assumes cues are ordered by Start. It finds the first cue that
// starts after pos, then walks backward until it finds an active cue.
// Within that start time it chooses the first active cue in input order.
func cueAtSorted(cues []Cue, pos time.Duration) *Cue {
	hi := sort.Search(len(cues), func(i int) bool { return cues[i].Start > pos })
	return latestActiveCue(cues[:hi], pos)
}

func latestActiveCue(cues []Cue, pos time.Duration) *Cue {
	for i := len(cues) - 1; i >= 0; i-- {
		if pos >= cues[i].End {
			continue
		}
		first := i
		for earlier := i - 1; earlier >= 0 && cues[earlier].Start == cues[i].Start; earlier-- {
			if pos < cues[earlier].End {
				first = earlier
			}
		}
		return &cues[first]
	}
	return nil
}

const commandWaitDelay = 3 * time.Second

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isWindowsDrivePrefix(s string) bool {
	return len(s) == 2 && isASCIIAlpha(s[0]) && s[1] == ':'
}

func isWindowsDrivePath(p string) bool {
	if len(p) < 3 || !isASCIIAlpha(p[0]) || p[1] != ':' {
		return false
	}
	if p[2] != '\\' && p[2] != '/' {
		return false
	}
	// Reject hypothetical single-letter URL schemes such as "a://host".
	return !strings.HasPrefix(p[1:], "://")
}

func stripWindowsExtendedPrefix(p string) string {
	if len(p) >= 8 && (strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `//?/`)) &&
		strings.EqualFold(p[4:7], "UNC") && (p[7] == '\\' || p[7] == '/') {
		if p[0] == '/' {
			return "//" + p[8:]
		}
		return `\\` + p[8:]
	}
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `//?/`) {
		rest := p[4:]
		if isWindowsDrivePath(rest) {
			return rest
		}
	}
	return p
}

func isLocalMediaInput(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	scheme, hasScheme := ffmpegProtocolScheme(trimmed)
	return !hasScheme || scheme == "file"
}

func parseWindowsExtendedFileURL(rest, goos string) (string, bool) {
	s := rest
	if len(s) > len("localhost") && strings.EqualFold(s[:len("localhost")], "localhost") &&
		(s[len("localhost")] == '/' || s[len("localhost")] == '\\') {
		s = s[len("localhost"):]
	}
	var after string
	switch {
	case strings.HasPrefix(s, `/\\?\`):
		after = s[len(`/\\?\`):]
	case strings.HasPrefix(s, `\\?\`):
		after = s[len(`\\?\`):]
	case strings.HasPrefix(s, `/?/`):
		after = s[len(`/?/`):]
	case strings.HasPrefix(s, `?/`):
		after = s[len(`?/`):]
	case len(s) >= 5 && strings.EqualFold(s[:5], `/%3F/`):
		after = s[5:]
	case len(s) >= 4 && strings.EqualFold(s[:4], `%3F/`):
		after = s[4:]
	default:
		return "", false
	}
	if len(after) > 4 && strings.EqualFold(after[:3], "UNC") && (after[3] == '/' || after[3] == '\\') {
		tail := after[4:]
		if decoded, err := url.PathUnescape(tail); err == nil {
			tail = decoded
		}
		if tail == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + strings.ReplaceAll(tail, "/", `\`), true
		}
		return "//" + strings.ReplaceAll(tail, `\`, "/"), true
	}
	if isWindowsDrivePath(after) {
		decoded := after
		if d, err := url.PathUnescape(after); err == nil {
			decoded = d
		}
		if goos == "windows" {
			return strings.ReplaceAll(decoded, "/", `\`), true
		}
		return strings.ReplaceAll(decoded, `\`, "/"), true
	}
	return "", false
}

func fileURLToLocalPathForOS(rawURL, goos string) (string, bool) {
	// Trim only leading whitespace and trailing line breaks so trailing spaces in filenames survive.
	trimmed := strings.TrimRight(strings.TrimLeft(rawURL, " \t\r\n"), "\r\n")
	if len(trimmed) < len("file://") || !strings.EqualFold(trimmed[:len("file://")], "file://") {
		return "", false
	}
	rest := trimmed[len("file://"):]

	if extPath, ok := parseWindowsExtendedFileURL(rest, goos); ok {
		return extPath, true
	}

	parseTarget := trimmed
	if isWindowsDrivePath(rest) && strings.Contains(rest, `\`) {
		parseTarget = "file://" + strings.ReplaceAll(rest, `\`, "/")
	}

	u, err := url.Parse(parseTarget)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return "", false
	}

	p := u.Path
	if isWindowsDrivePrefix(u.Host) {
		if p == "" {
			return "", false
		}
		drivePath := u.Host + p
		if goos == "windows" {
			return strings.ReplaceAll(drivePath, "/", `\`), true
		}
		return drivePath, true
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		if p == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + u.Host + strings.ReplaceAll(p, "/", `\`), true
		}
		return "//" + u.Host + p, true
	}
	if p == "" {
		return "", false
	}
	if len(p) > 1 && p[0] == '/' && (strings.HasPrefix(p[1:], `\\?\`) || strings.HasPrefix(p[1:], `//?/`)) {
		stripped := stripWindowsExtendedPrefix(p[1:])
		if goos == "windows" {
			return strings.ReplaceAll(stripped, "/", `\`), true
		}
		return strings.ReplaceAll(stripped, `\`, "/"), true
	}
	if len(p) >= 4 && p[0] == '/' && isWindowsDrivePath(p[1:]) {
		if goos == "windows" {
			return strings.ReplaceAll(p[1:], "/", `\`), true
		}
	}
	if goos == "windows" {
		return strings.ReplaceAll(p, "/", `\`), true
	}
	return p, true
}

func normalizeMediaInputForOS(raw, goos string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	if localPath, ok := fileURLToLocalPathForOS(raw, goos); ok {
		return localPath
	}
	return stripWindowsExtendedPrefix(raw)
}

func normalizeMediaInput(raw string) string {
	return normalizeMediaInputForOS(raw, runtime.GOOS)
}

func isHTTPMediaInput(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// Only credential-free local HTTP inputs may bypass the guarded upstream proxy.
func subtitleHTTPInputNeedsProxy(rawURL string, headers map[string]string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	return err != nil || u.Hostname() == "" || u.User != nil ||
		!source.IsRestrictedMediaHost(u.Hostname()) || source.HasCredentialHeaders(headers)
}

// ffmpegNetworkProtocols limits top-level and nested remote input protocols.
// HTTPS needs TLS and TCP, and encrypted HLS needs crypto. File access stays
// disabled for remote playlists and their segments.
const ffmpegNetworkProtocols = "http,https,tls,tcp,udp,rtp,rtsp,rtsps,rtmp,rtmps,srt,mms,mmsh,mmst,httpproxy,crypto,pipe"

// ffmpegLocalProtocols disables network protocols for local files.
const ffmpegLocalProtocols = "file,pipe"

// ffmpegNetworkSchemes lists the supported top-level remote stream schemes.
// The protocol whitelist also includes their transports and wrappers. A scheme
// outside the top-level list (other than file) is rejected outright so a
// hostile channel URL cannot reach an FFmpeg pseudo-protocol ("lavfi:", "fd:",
// "concat:", "data:", "cache:", "crypto:", "gopher:", ...).
var ffmpegNetworkSchemes = map[string]struct{}{
	"http": {}, "https": {}, "rtsp": {}, "rtsps": {}, "rtmp": {}, "rtmps": {},
	"rtp": {}, "udp": {}, "mms": {}, "mmsh": {}, "mmst": {}, "srt": {},
}

// ffmpegInputOptionsAfterPacing takes a fully built argument tail and inserts
// the protocol guard directly before its -i. Inserting instead of appending
// keeps every existing "option immediately before -i" relationship (notably -re
// and -ss) intact and keeps the guard from reaching the output arguments.
func ffmpegInputOptionsAfterPacing(prefix, tail []string) []string {
	idx := slices.Index(tail, "-i")
	if idx < 0 {
		return tail
	}
	out := make([]string, 0, len(tail)+len(prefix))
	out = append(out, tail[:idx]...)
	out = append(out, prefix...)
	return append(out, tail[idx:]...)
}

// ffmpegInputOptionsFor returns the guard options to insert before -i. A local
// path only ever needs file access, while a remote input is limited to the
// network protocols IPTV playback needs (pipe stays available because it is
// FFmpeg's internal recycling protocol for nested inputs).
func ffmpegInputOptionsFor(input string) []string {
	if isLocalMediaInput(input) {
		return []string{"-protocol_whitelist", ffmpegLocalProtocols}
	}
	return []string{"-protocol_whitelist", ffmpegNetworkProtocols}
}

// ffmpegProtocolScheme returns the token FFmpeg would look up as a protocol:
// everything before the first colon, provided that colon comes before any path
// separator and the token is not a Windows drive letter. FFmpeg matches the
// whole prefix, so "concat:" and a decorated form such as
// "subfile,,start,0,end,99,,:" are both reported as the protocol they name.
func ffmpegProtocolScheme(input string) (scheme string, ok bool) {
	colon := strings.IndexByte(input, ':')
	if colon <= 0 {
		return "", false
	}
	if sep := strings.IndexAny(input, `/\`); sep >= 0 && sep < colon {
		// A path separator before the colon: this is a relative or absolute
		// path (or a UNC path), not a protocol URL.
		return "", false
	}
	if colon == 1 && isASCIIAlpha(input[0]) && !strings.HasPrefix(input[2:], "//") {
		// "C:" followed by a path separator or a plain path is a drive letter;
		// "c://host" is a one-letter URL scheme and stays a protocol token.
		return "", false
	}
	return strings.ToLower(input[:colon]), true
}

// validateFFmpegMediaInput guards the argument passed to FFmpeg's -i option.
// Bare paths can contain control characters that are invalid in protocol URLs.
// A "scheme:payload" input is only accepted for a Windows drive path or one of
// the remote stream schemes, and every remote scheme must carry an authority
// with a non-empty host ("scheme://host"): FFmpeg accepts
// "http:169.254.169.254/live.m3u8" as a URL even though the HTTP-side header
// and proxy guards only recognize "http://", so an authority-less spelling must
// be rejected here rather than passed down. "scheme:///path" and
// "scheme://:port/path" carry no host at all and are rejected the same way.
// Every other colon prefix is an FFmpeg pseudo-protocol (subfile:, concat:,
// data:, cache:, lavfi:, fd:, pipe:, ...) and is rejected before FFmpeg can
// interpret it.
func validateFFmpegMediaInput(input string) error {
	if strings.TrimSpace(input) == "" {
		return errors.New("media input is empty")
	}
	if strings.HasPrefix(input, "-") {
		return errors.New("media input starts with an FFmpeg option prefix (-)")
	}
	if strings.ContainsRune(input, 0) {
		return errors.New("media input contains a NUL character")
	}
	scheme, hasScheme := ffmpegProtocolScheme(input)
	if hasScheme {
		if scheme != "file" {
			if _, remote := ffmpegNetworkSchemes[scheme]; !remote {
				return fmt.Errorf("media input uses the unsupported FFmpeg protocol %q", scheme+":")
			}
		}
		for i := range len(input) {
			if input[i] < ' ' || input[i] == 0x7f {
				return errors.New("media URL contains an ASCII control character")
			}
		}
		if scheme == "file" {
			return nil
		}
		if !strings.HasPrefix(input[len(scheme):], "://") {
			return fmt.Errorf("media input uses the network protocol %q without an authority", scheme+":")
		}
		// "://" alone is not an authority: "rtsp:///clip", "rtsp://:8554/clip"
		// and "rtmp://" carry an empty host. FFmpeg would still accept them and
		// resolve the payload through the protocol default (or the local
		// machine), so require a parseable URL with a non-empty hostname.
		parsed, err := url.Parse(input)
		if err != nil || strings.TrimSpace(parsed.Hostname()) == "" {
			return fmt.Errorf("media input uses the network protocol %q without a host", scheme+":")
		}
	} else if strings.Contains(input, "://") {
		for i := range len(input) {
			if input[i] < ' ' || input[i] == 0x7f {
				return errors.New("media URL contains an ASCII control character")
			}
		}
	}
	if isHTTPMediaInput(input) {
		parsed, err := url.Parse(strings.TrimSpace(input))
		if err != nil || parsed.Hostname() == "" {
			return errors.New("malformed HTTP(S) media URL")
		}
	}
	return nil
}

func validatedFFmpegMediaInput(raw string) (string, error) {
	if err := validateFFmpegMediaInput(raw); err != nil {
		return "", err
	}
	scheme, hasScheme := ffmpegProtocolScheme(raw)
	if !hasScheme {
		input := normalizeMediaInput(raw)
		if subtitleNetworkFilePath(raw) || subtitleNetworkFilePath(input) {
			return "", errors.New("media path must point to a local file")
		}
		return input, nil
	}
	if scheme == "file" {
		u, err := url.Parse(raw)
		if err != nil || u.User != nil || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) ||
			u.Path == "" || u.Path[0] != '/' || u.Opaque != "" {
			return "", errors.New("file URL must point to a local file")
		}
		// Parse has already unescaped URL.Path, including encoded separators.
		if strings.ContainsFunc(u.Path, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return "", errors.New("file URL path contains an ASCII control character")
		}
		if subtitleNetworkFilePath(u.Path) {
			return "", errors.New("file URL must point to a local file")
		}
		input := u.Path
		if runtime.GOOS == "windows" {
			if isWindowsDrivePath(input[1:]) {
				input = input[1:]
			}
			input = strings.ReplaceAll(input, "/", `\`)
		}
		return input, nil
	}
	// FFmpeg's protocol lookup expects lowercase scheme names.
	return scheme + raw[len(scheme):], nil
}

func subtitleNetworkFilePath(path string) bool {
	return len(path) >= 2 && strings.ContainsRune(`/\`, rune(path[0])) && strings.ContainsRune(`/\`, rune(path[1]))
}

const (
	// maxEmbeddedSubtitleBytes bounds the memory ExtractEmbeddedSubtitles
	// retains: all extracted cue text plus one exact-size Cue per cue. That
	// accumulator keeps every cue until EOF, so a hostile or unbounded live
	// track could otherwise OOM the app.
	maxEmbeddedSubtitleBytes = 32 << 20
	// maxEmbeddedSubtitleCues bounds the cue count for tracks of tiny cues,
	// where per-cue retention overhead dominates the text length.
	maxEmbeddedSubtitleCues = 1 << 18
	// goHeapPageBytes is Go's heap page size. Allocations larger than the
	// 32 KiB small-object threshold occupy whole pages, so the budget must
	// charge rounded allocation sizes or an exact 32 MiB payload retains
	// more than 32 MiB.
	goHeapPageBytes = 8192
)

// roundUpHeapAlloc rounds n up to the bytes Go's allocator retains for it.
// Every allocation at or below Go's 32 KiB small-object threshold takes a
// size class no larger than roundUp(n, goHeapPageBytes), and every larger
// allocation occupies whole 8 KiB pages, so page-rounding each live
// allocation is a tight upper bound on retained heap.
func roundUpHeapAlloc(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return (n + goHeapPageBytes - 1) / goHeapPageBytes * goHeapPageBytes
}

// embeddedCueSpan is one cue's position in the shared extraction text buffer.
// One buffer plus these spans, instead of a string per cue, keeps the retained
// heap equal to what the finalized cues hold: Go rounds every allocation up to
// a size class or page boundary, so a 32 KiB cue stored as its own string
// occupies a 40 KiB object, and a track just under 32 MiB of text would retain
// more than 32 MiB of heap.
type embeddedCueSpan struct {
	start, end time.Duration
	off, n     int
}

// ExtractEmbeddedSubtitles reads one zero-indexed subtitle track via FFmpeg.
// The track must be text based so FFmpeg can transcode it into WebVTT.
//
// The extraction runs under a cancellable child context and fails closed once
// the retained cue payload exceeds maxEmbeddedSubtitleBytes or the track holds
// more than maxEmbeddedSubtitleCues cues: sorted VOD output is small, while a
// hostile or never-ending live track must not grow the accumulator without
// bound.
func ExtractEmbeddedSubtitles(ctx context.Context, ffmpegPath, mediaURL string, trackIdx int) ([]Cue, error) {
	if ctx == nil {
		// StreamEmbeddedSubtitles defaults a nil context; do the same before
		// deriving the cancellable child context.
		ctx = context.Background()
	}
	extractCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Cue text is packed into one contiguous buffer as it streams in, and each
	// cue keeps only a small span. The finalized cues retain one exact-size
	// string plus one exact-size []Cue, and Go rounds each of those
	// allocations up to a heap page or size class. The byte budget therefore
	// charges what the finalized cues actually retain: the page-rounded
	// Sizeof(Cue{}) per cue plus the page-rounded buffer length, with no
	// per-string allocation rounding and no 128-byte placeholder charge that
	// would reject 262,144 tiny cues.
	var textBuf []byte
	var spans []embeddedCueSpan
	var limitErr error
	err := streamEmbeddedSubtitleSpansWithOptions(extractCtx, ffmpegPath, mediaURL, "", nil, "", false, trackIdx,
		func(start, end time.Duration, text string) {
			if limitErr != nil {
				return
			}
			retained := roundUpHeapAlloc(int64(len(spans)+1)*int64(unsafe.Sizeof(Cue{}))) +
				roundUpHeapAlloc(int64(len(textBuf)+len(text)))
			if len(spans) >= maxEmbeddedSubtitleCues || retained > maxEmbeddedSubtitleBytes {
				// Cancel the child context so FFmpeg is killed and the read end
				// is dropped; the accumulated text becomes garbage on return.
				limitErr = fmt.Errorf("嵌入式字幕轨道超过内存上限（%d MiB 或 %d 条字幕，已缓冲 %d 条）",
					maxEmbeddedSubtitleBytes>>20, maxEmbeddedSubtitleCues, len(spans))
				cancel()
				return
			}
			off := len(textBuf)
			textBuf = append(textBuf, text...)
			spans = append(spans, embeddedCueSpan{start: start, end: end, off: off, n: len(text)})
		})
	if limitErr != nil {
		return nil, limitErr
	}
	if err != nil && len(spans) == 0 {
		return nil, err
	}
	// Finalize with one exact-size text allocation and one exact-size cue
	// slice: no growth slack, and every cue text is a slice of that single
	// string.
	flat := string(textBuf)
	cues := make([]Cue, len(spans))
	for i, sp := range spans {
		cues[i] = Cue{Start: sp.start, End: sp.end, Text: flat[sp.off : sp.off+sp.n]}
	}
	return sortCues(cues), err
}

// StreamEmbeddedSubtitles extracts text cues incrementally via FFmpeg so both VOD and ongoing live
// streams publish cues immediately without waiting for EOF, honoring HTTP headers and proxies.
func StreamEmbeddedSubtitles(
	ctx context.Context,
	ffmpegPath, mediaURL, userAgent string,
	headers map[string]string,
	proxyURL string,
	trackIdx int,
	onCue func(Cue),
) error {
	return StreamEmbeddedSubtitlesWithOptions(ctx, ffmpegPath, mediaURL, userAgent, headers, proxyURL, false, trackIdx, onCue)
}

// StreamEmbeddedSubtitlesWithOptions extracts embedded text subtitles with explicit system-proxy policy.
func StreamEmbeddedSubtitlesWithOptions(
	ctx context.Context,
	ffmpegPath, mediaURL, userAgent string,
	headers map[string]string,
	proxyURL string,
	disableSystemProxy bool,
	trackIdx int,
	onCue func(Cue),
) error {
	return streamEmbeddedSubtitleSpansWithOptions(ctx, ffmpegPath, mediaURL, userAgent, headers, proxyURL, disableSystemProxy, trackIdx,
		func(start, end time.Duration, text string) {
			if onCue != nil {
				// Detach the emitted text from the block's joined line buffer,
				// which is dropped once the block is flushed; a consumer that
				// keeps the cue must not pin that transient allocation.
				onCue(Cue{Start: start, End: end, Text: strings.Clone(text)})
			}
		})
}

// streamEmbeddedSubtitleSpansWithOptions is the span-level core of
// StreamEmbeddedSubtitlesWithOptions. It hands each cue over as its timing
// plus trimmed text, so an accumulating caller can pack the bytes into one
// buffer instead of paying a heap allocation per cue string.
func streamEmbeddedSubtitleSpansWithOptions(
	ctx context.Context,
	ffmpegPath, mediaURL, userAgent string,
	headers map[string]string,
	proxyURL string,
	disableSystemProxy bool,
	trackIdx int,
	emit func(start, end time.Duration, text string),
) error {
	// Defensive default, matching FetchSubtitleFromURL and the punctuation
	// helper: a nil context must not panic inside WithCancel or ctx.Err().
	if ctx == nil {
		ctx = context.Background()
	}
	if trackIdx < 0 {
		return errors.New("provide a non-negative subtitle track index")
	}
	inputTarget, err := validatedFFmpegMediaInput(mediaURL)
	if err != nil {
		return fmt.Errorf("invalid subtitle media input: %w", err)
	}
	ffmpegPath = strings.TrimSpace(ffmpegPath)
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	bin, err := lookPathOrStandardPaths(ffmpegPath)
	if err != nil {
		return fmt.Errorf("install FFmpeg or set its executable path: %w", err)
	}
	isHTTP := isHTTPMediaInput(mediaURL)
	isLocal := isLocalMediaInput(mediaURL)
	if p := strings.TrimSpace(proxyURL); p != "" && !isHTTP && !isLocal {
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return fmt.Errorf("invalid subtitle extraction proxy: %w", pErr)
		}
		return errors.New("proxy routing is not supported for non-HTTP subtitle streams")
	}
	opts := source.SameOriginProxyOptions{
		UserAgent: userAgent, Headers: headers, ProxyURL: proxyURL, DisableSystemProxy: disableSystemProxy,
	}
	if isHTTP {
		if err := opts.ValidateHeaders(); err != nil {
			return fmt.Errorf("invalid subtitle extraction request: %w", err)
		}
	}
	useProxyUpstream := isHTTP && subtitleHTTPInputNeedsProxy(mediaURL, headers)
	emitted := false
	wrapped := func(start, end time.Duration, text string) {
		emitted = true
		if emit != nil {
			emit(start, end, text)
		}
	}
	err = streamEmbeddedSubtitleSpans(ctx, bin, mediaURL, inputTarget, opts, trackIdx, isHTTP, useProxyUpstream, wrapped)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && !emitted && ctx.Err() == nil && errors.As(err, &exitErr) {
		return streamEmbeddedSubtitleSpans(ctx, bin, mediaURL, inputTarget, opts, trackIdx, true, true, wrapped)
	}
	return err
}

func streamEmbeddedSubtitleSpans(ctx context.Context, bin, mediaURL, inputTarget string, opts source.SameOriginProxyOptions, trackIdx int, isHTTP, useProxyUpstream bool, emit func(start, end time.Duration, text string)) error {
	args := []string{"-nostdin", "-v", "error"}
	if useProxyUpstream {
		localURL, stopProxy, pErr := source.StartSameOriginHTTPProxyWithOptions(ctx, mediaURL, opts)
		if pErr != nil {
			return fmt.Errorf("start same-origin subtitle proxy: %w", pErr)
		}
		defer stopProxy()
		inputTarget = localURL
	} else if isHTTP {
		if ua := strings.TrimSpace(opts.UserAgent); ua != "" {
			args = append(args, "-user_agent", ua)
		}
		var hdrBuf strings.Builder
		writeSubtitleFFmpegHeaderBlock(&hdrBuf, opts.Headers, opts.UserAgent)
		if hdrBuf.Len() > 0 {
			args = append(args, "-headers", hdrBuf.String())
		}
	}
	// The protocol guard is inserted directly before -i (see
	// ffmpegInputOptionsAfterPacing) so it applies to this input and to nothing
	// after it - in particular not to the webvtt pipe:1 output.
	tail := []string{"-i", inputTarget, "-map", fmt.Sprintf("0:s:%d", trackIdx), "-c:s", "webvtt", "-f", "webvtt", "pipe:1"}
	args = append(args, ffmpegInputOptionsAfterPacing(ffmpegInputOptionsFor(inputTarget), tail)...)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	cmd := exec.CommandContext(runCtx, bin, args...)
	configureSubprocess(cmd)
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), mediaURL, opts.ProxyURL, isHTTP, opts.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return fmt.Errorf("invalid subtitle extraction proxy: %w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env

	capture, err := startCapturedStdout(cmd)
	if err != nil {
		return fmt.Errorf("start FFmpeg subtitle extraction: %w", err)
	}
	stopClose := context.AfterFunc(runCtx, func() { _ = capture.Close() })
	defer stopClose()

	const maxBytes = 32 << 20
	limitedStdout := &rawByteLimitReader{
		r:     capture,
		limit: maxBytes,
		onExceed: func() {
			// Terminate FFmpeg and drop the read end before finish waits for it
			// so a producer writing past 32 MiB never deadlocks.
			cancelRun()
			_ = capture.Close()
		},
	}
	scanner := bufio.NewScanner(limitedStdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var blockBuf []byte
	var lineEnds []int
	flushBlock := func() {
		if len(lineEnds) == 0 {
			return
		}
		idx := 0
		pos := 0
		parseArrowCueSpans(func() (string, bool) {
			if idx >= len(lineEnds) {
				return "", false
			}
			end := lineEnds[idx]
			idx++
			var line string
			if end > pos {
				line = unsafe.String(unsafe.SliceData(blockBuf[pos:end]), end-pos)
			}
			pos = end
			return line, true
		}, true, emit)
		if cap(blockBuf) > 256<<10 {
			blockBuf = nil
		} else {
			blockBuf = blockBuf[:0]
		}
		if cap(lineEnds) > 4096 {
			lineEnds = nil
		} else {
			lineEnds = lineEnds[:0]
		}
		// The 32 MiB cap guards one cue block, not the whole stream: a live
		// subtitle track can legitimately run for days.
		limitedStdout.read = 0
	}
	for scanner.Scan() {
		rawLine := bytes.TrimRight(scanner.Bytes(), "\r")
		if len(bytes.TrimSpace(rawLine)) == 0 {
			flushBlock()
			continue
		}
		blockBuf = append(blockBuf, rawLine...)
		lineEnds = append(lineEnds, len(blockBuf))
	}
	scanErr := scanner.Err()
	overflow := limitedStdout.overflow
	if scanErr != nil && !overflow {
		cancelRun()
		_ = capture.Close()
	}
	flushBlock()
	// The helper is reaped concurrently; finish returns as soon as it exited and
	// its leftover process group was terminated (see capturedStdout).
	waitErr := capture.finish()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if overflow || errors.Is(scanErr, errSubtitleSizeLimit) {
		return errors.New("embedded subtitle track exceeds the 32 MiB extraction limit")
	}
	if scanErr != nil {
		return fmt.Errorf("read FFmpeg subtitle output: %w", scanErr)
	}
	if waitErr != nil {
		return fmt.Errorf("extract text subtitle track %d with FFmpeg: %w", trackIdx, waitErr)
	}
	return nil
}

var errSubtitleSizeLimit = errors.New("embedded subtitle track exceeds raw byte limit")

type rawByteLimitReader struct {
	r        io.Reader
	limit    int64
	read     int64
	overflow bool
	onExceed func()
}

func (l *rawByteLimitReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.read += int64(n)
	if l.read > l.limit {
		if !l.overflow {
			l.overflow = true
			if l.onExceed != nil {
				l.onExceed()
			}
		}
		return 0, errSubtitleSizeLimit
	}
	return n, err
}

// Keep subprocess output bounded even when the producer sends malformed data.
// The buffer is a named field rather than embedded: embedding would promote
// bytes.Buffer.ReadFrom, which io.Copy uses to bypass Write and the limit.
type limitedCommandOutput struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (out *limitedCommandOutput) Write(data []byte) (int, error) {
	remaining := out.limit - out.buf.Len()
	if len(data) > remaining {
		out.overflow = true
		n, _ := out.buf.Write(data[:remaining])
		return n, errors.New("subprocess output limit exceeded")
	}
	return out.buf.Write(data)
}

func (out *limitedCommandOutput) String() string { return out.buf.String() }
