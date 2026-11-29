package subtitle

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/MoeForge/moego/regexp"

	"kankan/internal/source"
)

// Cue is a subtitle active from Start up to, but excluding, End.
type Cue struct {
	Start      time.Duration
	End        time.Duration
	Text       string
	Translated string
}

var (
	captionTags  = regexp.MustCompile(`(?i)</?(?:b|i|u|s|font|c|v|lang|ruby|rt)(?:\.[^\s>.]+)*(?:[ \t][^>]*|/)?>|<[0-9]{2}:(?:[0-9]{2}:)?[0-9]{2}\.[0-9]{3}>`)
	assOverrides = regexp.MustCompile(`\{[^}]*\}`)

	// assEscapeReplacer expands ASS text escapes once; hoisted so a long
	// subtitle file does not rebuild it per dialogue line.
	assEscapeReplacer = strings.NewReplacer(`\N`, " ", `\n`, " ", `\h`, " ")
)

// ParseSRT returns valid SubRip cues in start-time order.
func ParseSRT(raw string) []Cue {
	return parseArrowCues(captionLines(raw), false)
}

// ParseWebVTT returns valid WebVTT cues in start-time order.
func ParseWebVTT(raw string) []Cue {
	return parseWebVTTLines(captionLines(raw))
}

// parseWebVTTLines parses WebVTT from already split lines.
func parseWebVTTLines(lines []string) []Cue {
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	if len(lines) > 0 && isVTTHeader(strings.TrimSpace(lines[0])) {
		// A blank line separates the WebVTT header metadata from the body. A
		// malformed stream without one keeps the first real cue-timing line;
		// metadata that merely contains "-->" must not shadow that cue.
		for len(lines) > 0 && strings.TrimSpace(lines[0]) != "" {
			if _, _, ok := parseCueTimingLine(lines[0]); ok {
				break
			}
			lines = lines[1:]
		}
	}
	return parseArrowCues(lines, true)
}

func captionLines(raw string) []string {
	raw = strings.TrimPrefix(raw, "\ufeff")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	return strings.Split(strings.ReplaceAll(raw, "\r", "\n"), "\n")
}

func parseArrowCues(lines []string, vtt bool) []Cue {
	var cues []Cue
	for len(lines) > 0 {
		if strings.TrimSpace(lines[0]) == "" {
			lines = lines[1:]
			continue
		}
		end := 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "" {
			end++
		}
		block := lines[:end]
		lines = lines[end:]
		if vtt {
			keyword, _, _ := strings.Cut(strings.ReplaceAll(strings.TrimSpace(block[0]), "\t", " "), " ")
			if keyword == "NOTE" || keyword == "STYLE" || keyword == "REGION" {
				continue
			}
		}

		// Both formats permit a cue identifier on the line before timing. A line
		// containing "-->" is only timing when both sides parse as timestamps, so
		// header-style metadata cannot swallow the cue that follows it.
		start, stop, ok := parseCueTimingLine(block[0])
		if !ok {
			block = block[1:]
			if len(block) < 2 {
				continue
			}
			start, stop, ok = parseCueTimingLine(block[0])
			if !ok {
				continue
			}
		} else if len(block) < 2 {
			continue
		}
		text := html.UnescapeString(captionTags.ReplaceAllString(strings.Join(block[1:], "\n"), ""))
		cues = appendCueAt(cues, start, stop, text)
	}
	return sortCues(cues)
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
	endFields := strings.Fields(rest) // WebVTT cue layout follows the ending time.
	if len(endFields) == 0 {
		return 0, 0, false
	}
	start, startOK := captionTimestamp(from)
	end, endOK := captionTimestamp(endFields[0])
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

// parseASSLines parses ASS/SSA from already split lines.
func parseASSLines(lines []string) []Cue {
	var cues []Cue
	inEvents := true // also accept a standalone events block
	count, startIndex, endIndex, textIndex := 10, 1, 2, 9
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inEvents = strings.EqualFold(line, "[Events]")
			continue
		}
		kind, fields, ok := strings.Cut(line, ":")
		if !inEvents || !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(kind)) {
		case "format":
			names := strings.Split(fields, ",")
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
		case "dialogue":
			if startIndex < 0 || endIndex < 0 || textIndex < 0 {
				continue
			}
			values := splitASSFields(fields, count, textIndex)
			if values == nil {
				continue
			}
			text := assOverrides.ReplaceAllString(values[textIndex], "")
			text = assEscapeReplacer.Replace(text)
			cues = appendCue(cues, values[startIndex], values[endIndex], text)
		}
	}
	return sortCues(cues)
}

// The Text field can contain commas. Preserve it while reading the fixed-width
// set of leading and trailing fields.
func splitASSFields(line string, count, textIndex int) []string {
	fields := strings.SplitN(line, ",", textIndex+1)
	if len(fields) != textIndex+1 {
		return nil
	}
	text := fields[textIndex]
	if count == len(fields) {
		return fields
	}
	fields = append(fields, make([]string, count-len(fields))...)
	for i := count - 1; i > textIndex; i-- {
		comma := strings.LastIndexByte(text, ',')
		if comma < 0 {
			return nil
		}
		text, fields[i] = text[:comma], text[comma+1:]
	}
	fields[textIndex] = text
	return fields
}

func appendCue(cues []Cue, from, to, text string) []Cue {
	start, startOK := captionTimestamp(from)
	end, endOK := captionTimestamp(to)
	if !startOK || !endOK {
		return cues
	}
	return appendCueAt(cues, start, end, text)
}

func appendCueAt(cues []Cue, start, end time.Duration, text string) []Cue {
	text = strings.TrimSpace(text)
	if start >= end || text == "" {
		return cues
	}
	return append(cues, Cue{Start: start, End: end, Text: text})
}

func sortCues(cues []Cue) []Cue {
	sort.SliceStable(cues, func(i, j int) bool { return cues[i].Start < cues[j].Start })
	return cues
}

// Accept hours:minutes:seconds and WebVTT's shortened minutes:seconds.
// SRT uses comma milliseconds, while WebVTT and ASS use a period.
func captionTimestamp(raw string) (time.Duration, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	last := parts[len(parts)-1]
	dot := strings.IndexAny(last, ".,")
	if dot < 1 || len(last)-dot-1 < 1 || len(last)-dot-1 > 9 {
		return 0, false
	}
	fraction, err := strconv.ParseUint(last[dot+1:], 10, 32)
	if err != nil {
		return 0, false
	}
	for i := len(last) - dot - 1; i < 9; i++ {
		fraction *= 10
	}
	parts[len(parts)-1] = last[:dot]
	var seconds uint64
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 32)
		if err != nil || (value >= 60 && (i != 0 || len(parts) != 3)) {
			return 0, false
		}
		seconds = seconds*60 + value
	}
	if seconds > (math.MaxInt64-fraction)/uint64(time.Second) {
		return 0, false
	}
	return time.Duration(seconds*uint64(time.Second) + fraction), true
}

// DecodeCaptionBytes decodes UTF-16 sidecars with a BOM and strips a UTF-8 BOM.
func DecodeCaptionBytes(raw []byte) string {
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(raw, []byte{0xff, 0xfe}):
		order = binary.LittleEndian
	case bytes.HasPrefix(raw, []byte{0xfe, 0xff}):
		order = binary.BigEndian
	default:
		return string(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")))
	}
	raw = raw[2:]
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = order.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(units))
}

// ParseAutoBytes decodes and parses a SubRip, WebVTT, or ASS/SSA sidecar.
func ParseAutoBytes(raw []byte) []Cue {
	return parseCaptionText(DecodeCaptionBytes(raw))
}

// ParseAuto detects WebVTT and ASS/SSA and otherwise tries SubRip.
func ParseAuto(raw string) []Cue {
	if strings.HasPrefix(raw, "\xff\xfe") || strings.HasPrefix(raw, "\xfe\xff") {
		return ParseAutoBytes([]byte(raw))
	}
	return parseCaptionText(strings.TrimPrefix(raw, "\ufeff"))
}

func parseCaptionText(raw string) []Cue {
	lines := captionLines(raw)
	for _, line := range lines {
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
	if cues := parseArrowCues(lines, false); len(cues) > 0 {
		return cues
	}
	return parseASSLines(lines)
}

// maxURLSubtitleBytes bounds an online subtitle download to 8 MiB so a hostile
// or misbehaving URL can never exhaust memory.
const maxURLSubtitleBytes = 8 << 20

// urlSubtitleHTTPClient is used when FetchSubtitleFromURL receives a nil client.
var urlSubtitleHTTPClient = &http.Client{Timeout: 30 * time.Second}

// FetchSubtitleFromURL downloads an online subtitle (APTV's
// URLSubtitleDataSource) and parses it as SubRip, WebVTT, or ASS/SSA.
// headers carry the channel's request headers (User-Agent, Referer, cookies)
// when the source requires them; invalid header names or values are skipped.
func FetchSubtitleFromURL(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) ([]Cue, error) {
	endpoint, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || endpoint.Hostname() == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.User != nil {
		return nil, errors.New("字幕地址必须是有效的 HTTP(S) URL")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		client = urlSubtitleHTTPClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("无法创建字幕下载请求")
	}
	for key, value := range headers {
		if validSubtitleURLHeader(key, value) {
			req.Header.Set(key, value)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载字幕失败：%w", err)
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
	cues := ParseAutoBytes(data)
	if len(cues) == 0 {
		return nil, errors.New("未在字幕文件中解析到有效字幕条")
	}
	return cues, nil
}

// validSubtitleURLHeader rejects header names or values that would corrupt the
// HTTP request or inject additional header lines.
func validSubtitleURLHeader(key, value string) bool {
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, " \t\r\n:") {
		return false
	}
	return !strings.ContainsAny(value, "\r\n")
}

// CueAt returns the most recently started active cue, or nil. The returned
// pointer refers to the input slice. Equal start times favor the first cue.
//
// Parsers return cues sorted by Start, so the common path binary-searches the
// last started cue and scans backwards over overlapping groups. Callers that
// pass unsorted slices (legacy test fixtures) keep the exact linear semantics
// through a fallback scan.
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
// starts after pos, then walks backwards group by group (cues sharing a Start)
// until it finds an active one, choosing the earliest index inside the group
// to match the linear scan's tie-breaking.
func cueAtSorted(cues []Cue, pos time.Duration) *Cue {
	hi := sort.Search(len(cues), func(i int) bool { return cues[i].Start > pos })
	for hi > 0 {
		start := cues[hi-1].Start
		lo := hi - 1
		for lo > 0 && cues[lo-1].Start == start {
			lo--
		}
		for i := lo; i < hi; i++ {
			if pos < cues[i].End {
				return &cues[i]
			}
		}
		hi = lo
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
	if isWindowsDrivePath(trimmed) || strings.HasPrefix(trimmed, `\\`) {
		return true
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "file://") {
		return true
	}
	return !strings.Contains(lower, "://")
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

// ExtractEmbeddedSubtitles reads one zero-indexed subtitle track via FFmpeg.
// The track must be text based so FFmpeg can transcode it into WebVTT.
func ExtractEmbeddedSubtitles(ctx context.Context, ffmpegPath, mediaURL string, trackIdx int) ([]Cue, error) {
	var cues []Cue
	err := StreamEmbeddedSubtitles(ctx, ffmpegPath, mediaURL, "", nil, "", trackIdx, func(c Cue) {
		cues = append(cues, c)
	})
	if err != nil && len(cues) == 0 {
		return nil, err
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
	if trackIdx < 0 || strings.TrimSpace(mediaURL) == "" {
		return errors.New("provide a media URL and a non-negative subtitle track index")
	}
	ffmpegPath = strings.TrimSpace(ffmpegPath)
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	bin, err := lookPathOrStandardPaths(ffmpegPath)
	if err != nil {
		return fmt.Errorf("install FFmpeg or set its executable path: %w", err)
	}
	lower := strings.ToLower(strings.TrimSpace(mediaURL))
	isHTTP := strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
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
	useProxyUpstream := isHTTP && source.HasCredentialHeaders(headers)
	emitted := false
	emit := func(cue Cue) {
		emitted = true
		if onCue != nil {
			onCue(cue)
		}
	}
	err = streamEmbeddedSubtitles(ctx, bin, mediaURL, opts, trackIdx, isHTTP, useProxyUpstream, emit)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && !emitted && ctx.Err() == nil && errors.As(err, &exitErr) {
		return streamEmbeddedSubtitles(ctx, bin, mediaURL, opts, trackIdx, true, true, emit)
	}
	return err
}

func streamEmbeddedSubtitles(ctx context.Context, bin, mediaURL string, opts source.SameOriginProxyOptions, trackIdx int, isHTTP, useProxyUpstream bool, emit func(Cue)) error {
	args := []string{"-nostdin", "-v", "error"}
	inputTarget := normalizeMediaInput(mediaURL)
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
		for _, key := range slices.Sorted(maps.Keys(opts.Headers)) {
			if !strings.EqualFold(key, "user-agent") {
				fmt.Fprintf(&hdrBuf, "%s: %s\r\n", key, opts.Headers[key])
			}
		}
		if hdrBuf.Len() > 0 {
			args = append(args, "-headers", hdrBuf.String())
		}
	}
	args = append(args, "-i", inputTarget, "-map", fmt.Sprintf("0:s:%d", trackIdx), "-c:s", "webvtt", "-f", "webvtt", "pipe:1")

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
	stopClose := context.AfterFunc(runCtx, func() { _ = capture.read.Close() })
	defer stopClose()

	const maxBytes = 32 << 20
	limitedStdout := &rawByteLimitReader{
		r:     capture.read,
		limit: maxBytes,
		onExceed: func() {
			// Terminate FFmpeg and drop the read end before finish waits for it
			// so a producer writing past 32 MiB never deadlocks.
			cancelRun()
			_ = capture.read.Close()
		},
	}
	scanner := bufio.NewScanner(limitedStdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var block []string
	flushBlock := func() {
		if len(block) == 0 {
			return
		}
		parsed := parseArrowCues(block, true)
		block = block[:0]
		for _, cue := range parsed {
			emit(cue)
		}
	}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			flushBlock()
			continue
		}
		block = append(block, line)
	}
	scanErr := scanner.Err()
	overflow := limitedStdout.overflow
	if scanErr != nil && !overflow {
		cancelRun()
		_ = capture.read.Close()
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
	// The drain deadline only fires when a descendant escaped the process-tree
	// guard after FFmpeg exited, so the cues already emitted are the complete
	// output and the closed pipe is not a capture failure.
	if scanErr != nil && !capture.drainExpired() {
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
