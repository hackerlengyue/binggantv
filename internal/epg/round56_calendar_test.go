package epg

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Round56 calendar tests: RFC 5545 export, filesystem safety, and OS dispatch
// for opening the generated .ics file.

const round56LineMax = 75

// round56Unfold validates the CRLF layout, physical line limits and UTF-8
// integrity of a document, then returns its unfolded logical lines.
func round56Unfold(t *testing.T, ics string) []string {
	t.Helper()
	if ics == "" {
		t.Fatal("empty iCalendar document")
	}
	if !strings.HasSuffix(ics, "\r\n") {
		t.Fatalf("document does not end with CRLF: %q", ics[len(ics)-min(len(ics), 16):])
	}
	if got, want := strings.Count(ics, "\n"), strings.Count(ics, "\r\n"); got != want {
		t.Fatalf("document has %d LF but %d CRLF line breaks", got, want)
	}
	if got, want := strings.Count(ics, "\r"), strings.Count(ics, "\r\n"); got != want {
		t.Fatalf("document has %d CR but %d CRLF line breaks", got, want)
	}
	physical := strings.Split(strings.TrimSuffix(ics, "\r\n"), "\r\n")
	logical := make([]string, 0, len(physical))
	for i, line := range physical {
		if len(line) > round56LineMax {
			t.Errorf("physical line %d is %d octets (limit %d): %q", i, len(line), round56LineMax, line)
		}
		if !utf8.ValidString(line) {
			t.Errorf("physical line %d is not valid UTF-8: %q", i, line)
		}
		if i > 0 && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			logical[len(logical)-1] += line[1:]
			continue
		}
		logical = append(logical, line)
	}
	return logical
}

func round56Lookup(lines []string, name string) (string, bool) {
	prefix := name + ":"
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			return line[len(prefix):], true
		}
	}
	return "", false
}

func round56Property(t *testing.T, lines []string, name string) string {
	t.Helper()
	value, ok := round56Lookup(lines, name)
	if !ok {
		t.Fatalf("missing %s in document:\n%s", name, strings.Join(lines, "\n"))
	}
	return value
}

func round56Build(t *testing.T, channel string, prog Programme, effectiveStop, now time.Time) (string, []string) {
	t.Helper()
	ics, err := BuildProgrammeICS(channel, prog, effectiveStop, now)
	if err != nil {
		t.Fatalf("BuildProgrammeICS: %v", err)
	}
	return ics, round56Unfold(t, ics)
}

func round56CountPrefix(lines []string, prefix string) int {
	count := 0
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			count++
		}
	}
	return count
}

func TestRound56CalendarBuildBasicEvent(t *testing.T) {
	start := time.Date(2026, 11, 28, 20, 0, 0, 0, time.FixedZone("CST", 8*60*60))
	stop := start.Add(90 * time.Minute)
	now := time.Date(2026, 11, 28, 12, 34, 56, 0, time.UTC)
	prog := Programme{
		Start: start, Stop: stop, ChannelID: "cctv1.example",
		Title: " 新闻联播 ", Desc: "每日新闻",
	}
	ics, lines := round56Build(t, "CCTV-1 综合", prog, time.Time{}, now)

	header := []string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//kankan//IPTV EPG//EN",
		"CALSCALE:GREGORIAN",
		"METHOD:PUBLISH",
		"BEGIN:VEVENT",
	}
	for i, want := range header {
		if lines[i] != want {
			t.Fatalf("header line %d = %q, want %q", i, lines[i], want)
		}
	}
	if !strings.HasSuffix(ics, "END:VCALENDAR\r\n") {
		t.Fatalf("document does not end with END:VCALENDAR CRLF: %q", ics)
	}
	if got := strings.Count(ics, "BEGIN:VEVENT\r\n"); got != 1 {
		t.Fatalf("VEVENT count = %d, want 1", got)
	}
	if got := round56CountPrefix(lines, "END:VEVENT"); got != 1 {
		t.Fatalf("END:VEVENT count = %d, want 1", got)
	}

	// Times convert to UTC regardless of the provider's location.
	if got := round56Property(t, lines, "DTSTAMP"); got != "20261128T123456Z" {
		t.Errorf("DTSTAMP = %q", got)
	}
	if got := round56Property(t, lines, "DTSTART"); got != "20261128T120000Z" {
		t.Errorf("DTSTART = %q", got)
	}
	if got := round56Property(t, lines, "DTEND"); got != "20261128T133000Z" {
		t.Errorf("DTEND = %q", got)
	}
	if got := round56Property(t, lines, "SUMMARY"); got != "CCTV-1 综合 - 新闻联播" {
		t.Errorf("SUMMARY = %q", got)
	}
	if got := round56Property(t, lines, "DESCRIPTION"); got != "每日新闻" {
		t.Errorf("DESCRIPTION = %q", got)
	}

	uid := round56Property(t, lines, "UID")
	if !strings.HasSuffix(uid, "@kankan.local") {
		t.Fatalf("UID %q lacks the local domain suffix", uid)
	}
	raw, err := hex.DecodeString(strings.TrimSuffix(uid, "@kankan.local"))
	if err != nil || len(raw) != 16 {
		t.Fatalf("UID %q does not carry a 16-byte SHA-256 prefix: %v", uid, err)
	}

	// The UID is stable across exports and independent of DTSTAMP/DTEND, but
	// changes when the programme identity changes.
	_, againLines := round56Build(t, "CCTV-1 综合", prog, time.Time{}, now.Add(time.Hour))
	if got := round56Property(t, againLines, "UID"); got != uid {
		t.Errorf("UID changed between exports: %q vs %q", got, uid)
	}
	if got := round56Property(t, againLines, "DTSTAMP"); got != "20261128T133456Z" {
		t.Errorf("DTSTAMP did not follow now: %q", got)
	}
	otherStop := prog
	otherStop.Stop = start.Add(3 * time.Hour)
	_, stopLines := round56Build(t, "CCTV-1 综合", otherStop, time.Time{}, now)
	if got := round56Property(t, stopLines, "UID"); got != uid {
		t.Errorf("UID changed with event end: %q vs %q", got, uid)
	}
	otherTitle := prog
	otherTitle.Title = "焦点访谈"
	_, otherLines := round56Build(t, "CCTV-1 综合", otherTitle, time.Time{}, now)
	if got := round56Property(t, otherLines, "UID"); got == uid {
		t.Error("different programmes share a UID")
	}

	// An empty channel name leaves only the programme title.
	_, bareLines := round56Build(t, "  ", prog, time.Time{}, now)
	if got := round56Property(t, bareLines, "SUMMARY"); got != "新闻联播" {
		t.Errorf("SUMMARY without channel = %q", got)
	}

	// A blank description is omitted entirely rather than emitted empty.
	noDesc := prog
	noDesc.Desc = " \t "
	_, noDescLines := round56Build(t, "CCTV-1 综合", noDesc, time.Time{}, now)
	if _, ok := round56Lookup(noDescLines, "DESCRIPTION"); ok {
		t.Error("blank description was exported")
	}
}

func TestRound56CalendarEscapesICSText(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "plain", "plain"},
		{"backslash", `a\b`, `a\\b`},
		{"semicolon and comma", "a;b,c", `a\;b\,c`},
		{"crlf", "a\r\nb", `a\nb`},
		{"lone cr", "a\rb", `a\nb`},
		{"lone lf", "a\nb", `a\nb`},
		{"controls", "a\x00b\x01c\x1fd\x7fe\tf", "abcdef"},
		{"unicode", "中文📺", "中文📺"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := escapeICSText(tc.in); got != tc.want {
				t.Fatalf("escapeICSText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRound56CalendarEscapesEventText(t *testing.T) {
	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	title := "A\\B;C,D\r\nE\rF\nG\x00\x01\x1fH\tI"
	desc := "line1;line2,line3\\end\r\nnext\ttab\x7f"
	prog := Programme{
		Start: start, Stop: start.Add(time.Hour), ChannelID: "c",
		Title: title, Desc: desc,
	}
	ics, lines := round56Build(t, "", prog, time.Time{}, start)

	const wantSummary = `A\\B\;C\,D\nE\nF\nGHI`
	if got := round56Property(t, lines, "SUMMARY"); got != wantSummary {
		t.Fatalf("escaped SUMMARY = %q, want %q", got, wantSummary)
	}
	const wantDesc = `line1\;line2\,line3\\end\nnexttab`
	if got := round56Property(t, lines, "DESCRIPTION"); got != wantDesc {
		t.Fatalf("escaped DESCRIPTION = %q, want %q", got, wantDesc)
	}
	// Embedded line breaks must not create extra properties or physical lines.
	if got := round56CountPrefix(lines, "SUMMARY:"); got != 1 {
		t.Errorf("SUMMARY lines = %d, want 1", got)
	}
	if got := round56CountPrefix(lines, "DESCRIPTION:"); got != 1 {
		t.Errorf("DESCRIPTION lines = %d, want 1", got)
	}
	for _, forbidden := range []string{"\x00", "\x01", "\x1f", "\x7f", "\t"} {
		if strings.Contains(ics, forbidden) {
			t.Errorf("document still contains control character %q", forbidden)
		}
	}
}

func TestRound56CalendarFoldsUTF8Safely(t *testing.T) {
	start := time.Date(2026, 11, 28, 19, 30, 0, 0, time.UTC)
	longTitle := strings.Repeat("央视新闻联播📺", 40)
	longDesc := strings.Repeat("节目介绍：新闻、天气；还有\\符号\r\n", 25)
	channel := "CCTV-1 综合"
	prog := Programme{
		Start: start, Stop: start.Add(2 * time.Hour), ChannelID: "cctv",
		Title: longTitle, Desc: longDesc,
	}
	ics, lines := round56Build(t, channel, prog, time.Time{}, start)

	if !utf8.ValidString(ics) {
		t.Fatal("folded document is not valid UTF-8")
	}
	if got := round56Property(t, lines, "SUMMARY"); got != channel+" - "+longTitle {
		t.Fatalf("unfolded SUMMARY does not recover the original text: %q", got)
	}
	wantDesc := strings.ReplaceAll(longDesc, "\r\n", "\n")
	wantDesc = strings.ReplaceAll(wantDesc, `\`, `\\`)
	wantDesc = strings.ReplaceAll(wantDesc, ";", `\;`)
	wantDesc = strings.ReplaceAll(wantDesc, ",", `\,`)
	wantDesc = strings.ReplaceAll(wantDesc, "\n", `\n`)
	if got := round56Property(t, lines, "DESCRIPTION"); got != wantDesc {
		t.Fatalf("unfolded DESCRIPTION does not recover the original text:\n got %q\nwant %q", got, wantDesc)
	}
	physical := strings.Split(strings.TrimSuffix(ics, "\r\n"), "\r\n")
	continuations := 0
	for _, line := range physical[1:] {
		if strings.HasPrefix(line, " ") {
			continuations++
		}
	}
	if continuations < 10 {
		t.Fatalf("expected folded continuation lines, got %d", continuations)
	}
}

func TestRound56CalendarFoldsAtOctetBoundary(t *testing.T) {
	ascii75 := strings.Repeat("a", 75)
	if parts := foldICSLine(ascii75); len(parts) != 1 || parts[0] != ascii75 {
		t.Fatalf("75-octet line folded unexpectedly: %q", parts)
	}
	parts := foldICSLine(strings.Repeat("a", 76))
	if len(parts) != 2 || len(parts[0]) != 75 || parts[1] != "a" {
		t.Fatalf("76-octet line folded as %q", parts)
	}

	// 74 ASCII bytes plus a 3-byte rune: a hard 75-byte cut would split 中.
	mixed := strings.Repeat("a", 74) + "中"
	parts = foldICSLine(mixed)
	if len(parts) != 2 || parts[0] != strings.Repeat("a", 74) || parts[1] != "中" {
		t.Fatalf("multibyte boundary folded as %q", parts)
	}
	// 73 ASCII bytes plus a 4-byte emoji behaves the same way.
	emoji := strings.Repeat("a", 73) + "📺"
	parts = foldICSLine(emoji)
	if len(parts) != 2 || parts[0] != strings.Repeat("a", 73) || parts[1] != "📺" {
		t.Fatalf("emoji boundary folded as %q", parts)
	}
	for i, part := range parts {
		if !utf8.ValidString(part) {
			t.Errorf("part %d is not valid UTF-8: %q", i, part)
		}
		if i > 0 {
			part = " " + part
		}
		if len(part) > round56LineMax {
			t.Errorf("physical part %d is %d octets: %q", i, len(part), part)
		}
	}
	// Long ASCII lines stay within the limit including continuation spaces.
	long := strings.Repeat("b", 150)
	parts = foldICSLine(long)
	if len(parts) != 3 {
		t.Fatalf("150-octet line split into %d parts: %q", len(parts), parts)
	}
	total := 0
	for i, part := range parts {
		total += len(part)
		if i > 0 {
			if len(part) > round56LineMax-1 {
				t.Errorf("continuation part %d is %d octets", i, len(part))
			}
		}
	}
	if total != len(long) {
		t.Errorf("folding lost data: %d of %d octets preserved", total, len(long))
	}
}

func TestRound56CalendarOpenEndedStopResolution(t *testing.T) {
	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	base := Programme{Start: start, ChannelID: "c", Title: "Open"}
	cases := []struct {
		name      string
		stop      time.Time
		effective time.Time
		wantEnd   string
	}{
		{"explicit stop wins", start.Add(time.Hour), start.Add(3 * time.Hour), "20261128T130000Z"},
		{"effective stop fills open end", time.Time{}, start.Add(2 * time.Hour), "20261128T140000Z"},
		{"default duration when no end is known", time.Time{}, time.Time{}, "20261128T123000Z"},
		{"stop before start ignored", start.Add(-time.Hour), start.Add(2 * time.Hour), "20261128T140000Z"},
		{"stop equal to start ignored", start, start.Add(time.Hour), "20261128T130000Z"},
		{"effective stop before start ignored", time.Time{}, start.Add(-time.Hour), "20261128T123000Z"},
		{"effective stop equal to start ignored", time.Time{}, start, "20261128T123000Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog := base
			prog.Stop = tc.stop
			_, lines := round56Build(t, "", prog, tc.effective, start)
			if got := round56Property(t, lines, "DTEND"); got != tc.wantEnd {
				t.Fatalf("DTEND = %q, want %q", got, tc.wantEnd)
			}
			if got := round56Property(t, lines, "DTSTART"); got != "20261128T120000Z" {
				t.Errorf("DTSTART = %q", got)
			}
		})
	}
}

func TestRound56CalendarRejectsInvalidProgrammes(t *testing.T) {
	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	if _, err := BuildProgrammeICS("", Programme{Start: start, Title: " \t "}, time.Time{}, start); !errors.Is(err, ErrICSProgrammeTitle) {
		t.Fatalf("empty title error = %v", err)
	}
	if _, err := BuildProgrammeICS("", Programme{Title: "ok"}, time.Time{}, start); !errors.Is(err, ErrICSProgrammeStart) {
		t.Fatalf("zero start error = %v", err)
	}
	dir := filepath.Join(t.TempDir(), "not-created")
	if _, err := WriteProgrammeICSFile(dir, "", Programme{Start: start, Title: " "}, time.Time{}); !errors.Is(err, ErrICSProgrammeTitle) {
		t.Fatalf("WriteProgrammeICSFile title error = %v", err)
	}
	// Invalid input must fail before touching the filesystem.
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("calendar directory was created for an invalid programme: %v", err)
	}
}

func TestRound56CalendarWriteSanitizesFilename(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	channel := `../CCTV:1<>"|\?* <script>`
	prog := Programme{Start: start, Stop: start.Add(time.Hour), ChannelID: "c1", Title: "新闻/联播?"}

	path, err := WriteProgrammeICSFile(dir, channel, prog, time.Time{})
	if err != nil {
		t.Fatalf("WriteProgrammeICSFile: %v", err)
	}
	if !filepath.IsAbs(path) {
		t.Fatalf("returned path is not absolute: %q", path)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != absDir {
		t.Fatalf("file written outside the requested directory: %q (dir %q)", path, absDir)
	}
	base := filepath.Base(path)
	if !strings.HasPrefix(base, icsFilenamePrefix) || !strings.HasSuffix(base, ".ics") {
		t.Fatalf("unexpected filename %q", base)
	}
	if strings.ContainsAny(base, `<>:"/\|?*`) {
		t.Fatalf("filename keeps Windows-reserved characters: %q", base)
	}
	if strings.Contains(base, "..") || strings.ContainsAny(base, "\x00\r\n\t") {
		t.Fatalf("filename is not traversal-safe: %q", base)
	}
	if rel, err := filepath.Rel(absDir, path); err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("path escapes the export directory: %q (%v)", rel, err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("export is not a regular file: %v", info.Mode())
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("export permissions = %o, want 600", info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(data) {
		t.Fatal("exported document is not valid UTF-8")
	}
	lines := round56Unfold(t, string(data))
	if got := round56Property(t, lines, "SUMMARY"); !strings.Contains(got, "新闻") || !strings.Contains(got, "联播") {
		t.Errorf("SUMMARY lost the programme text: %q", got)
	}

	// Filenames are deterministic for the same programme and distinct for
	// different programmes.
	again, err := WriteProgrammeICSFile(dir, channel, prog, time.Time{})
	if err != nil {
		t.Fatalf("second write: %v", err)
	}
	if again != path {
		t.Fatalf("filename is not stable: %q vs %q", again, path)
	}
	other := prog
	other.Title = "另一档节目"
	otherPath, err := WriteProgrammeICSFile(dir, channel, other, time.Time{})
	if err != nil {
		t.Fatalf("third write: %v", err)
	}
	if otherPath == path {
		t.Fatal("different programmes share an export filename")
	}
}

func TestRound56CalendarWriteBoundsFilenameLength(t *testing.T) {
	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	channel := strings.Repeat("非常长的频道名称", 60)
	prog := Programme{Start: start, Stop: start.Add(time.Hour), ChannelID: "c", Title: strings.Repeat("节目", 60)}
	path, err := WriteProgrammeICSFile(t.TempDir(), channel, prog, time.Time{})
	if err != nil {
		t.Fatalf("WriteProgrammeICSFile: %v", err)
	}
	base := filepath.Base(path)
	if len(base) > icsFilenameBaseMaxBytes+len(icsFilenamePrefix)+len("-00000000.ics") {
		t.Fatalf("filename is %d octets, beyond the bounded limit: %q", len(base), base)
	}
	if len(base) > 255 {
		t.Fatalf("filename exceeds common filesystem limits: %d octets", len(base))
	}
	if !utf8.ValidString(base) {
		t.Fatalf("filename is not valid UTF-8: %q", base)
	}
}

func TestRound56CalendarWritePrunesStaleFiles(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	write := func(name string, mtime time.Time) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return path
	}
	staleOwn := write(icsFilenamePrefix+"stale-00000000.ics", now.Add(-48*time.Hour))
	freshOwn := write(icsFilenamePrefix+"fresh-11111111.ics", now)
	foreign := write("family-calendar.ics", now.Add(-48*time.Hour))
	other := write("notes.txt", now.Add(-48*time.Hour))
	folder := filepath.Join(dir, icsFilenamePrefix+"folder-22222222.ics")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-48 * time.Hour)
	if err := os.Chtimes(folder, old, old); err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	path, err := WriteProgrammeICSFile(dir, "CCTV-1", Programme{
		Start: start, Stop: start.Add(time.Hour), ChannelID: "c", Title: "新闻",
	}, time.Time{})
	if err != nil {
		t.Fatalf("WriteProgrammeICSFile: %v", err)
	}

	if _, err := os.Stat(staleOwn); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale export was not pruned: %v", err)
	}
	for _, keep := range []string{freshOwn, foreign, other, folder, path} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("expected %s to survive: %v", keep, err)
		}
	}

	// A full sweep (as used for the dedicated default directory) also removes
	// foreign stale calendar files, but never fresh ones or non-regular entries.
	pruneStaleICSFiles(dir, time.Now().Add(-icsStaleAge), false)
	if _, err := os.Stat(foreign); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign stale calendar survived a full sweep: %v", err)
	}
	for _, keep := range []string{freshOwn, other, folder, path} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("full sweep removed %s: %v", keep, err)
		}
	}
}

func TestRound56CalendarWriteDefaultDirectory(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TMPDIR", base)
	t.Setenv("TMP", base)
	t.Setenv("TEMP", base)
	wantDir := filepath.Join(os.TempDir(), defaultCalendarDirName)
	if err := os.MkdirAll(wantDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(wantDir, "old-calendar.ics")
	if err := os.WriteFile(stale, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	path, err := WriteProgrammeICSFile("", "CCTV-1", Programme{
		Start: start, Stop: start.Add(time.Hour), ChannelID: "c", Title: "新闻",
	}, time.Time{})
	if err != nil {
		t.Fatalf("WriteProgrammeICSFile: %v", err)
	}
	if filepath.Dir(path) != wantDir {
		t.Fatalf("default export dir = %q, want %q", filepath.Dir(path), wantDir)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale file in the default directory was not pruned: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("export is not a regular file: %v", info.Mode())
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("export permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestRound56CalendarOpenDispatchesPerOS(t *testing.T) {
	icsPath := filepath.Join(t.TempDir(), "epg.ics")
	if err := os.WriteFile(icsPath, []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		goos     string
		wantName string
		wantArgs []string
		wantErr  bool
	}{
		{"darwin", "open", []string{icsPath}, false},
		{"linux", "xdg-open", []string{icsPath}, false},
		{"windows", "rundll32", []string{"url.dll,FileProtocolHandler", icsPath}, false},
		{"plan9", "", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.goos, func(t *testing.T) {
			oldGOOS, oldRunner := calendarGOOS, calendarCommandRunner
			t.Cleanup(func() { calendarGOOS, calendarCommandRunner = oldGOOS, oldRunner })
			calendarGOOS = tc.goos
			var calls [][]string
			calendarCommandRunner = func(name string, args ...string) error {
				calls = append(calls, append([]string{name}, args...))
				return nil
			}

			err := OpenICSFile(icsPath)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an unsupported-OS error")
				}
				if len(calls) != 0 {
					t.Fatalf("runner was invoked on an unsupported OS: %v", calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("OpenICSFile: %v", err)
			}
			if len(calls) != 1 {
				t.Fatalf("runner calls = %v, want one call", calls)
			}
			if calls[0][0] != tc.wantName {
				t.Fatalf("command = %q, want %q", calls[0][0], tc.wantName)
			}
			if gotArgs := calls[0][1:]; !slices.Equal(gotArgs, tc.wantArgs) {
				t.Fatalf("args = %q, want %q", gotArgs, tc.wantArgs)
			}
		})
	}
}

func TestRound56CalendarOpenValidatesPath(t *testing.T) {
	oldGOOS, oldRunner := calendarGOOS, calendarCommandRunner
	t.Cleanup(func() { calendarGOOS, calendarCommandRunner = oldGOOS, oldRunner })
	calendarGOOS = "linux"
	calls := 0
	calendarCommandRunner = func(string, ...string) error {
		calls++
		return nil
	}

	dir := t.TempDir()
	text := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(text, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "calendar.ics")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(dir, "UPPER.ICS")
	if err := os.WriteFile(valid, []byte("BEGIN:VCALENDAR\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"", "   ", text, filepath.Join(dir, "missing.ics"), folder} {
		if err := OpenICSFile(bad); err == nil {
			t.Errorf("OpenICSFile(%q) succeeded, want an error", bad)
		}
	}
	if calls != 0 {
		t.Fatalf("runner was invoked for invalid paths: %d", calls)
	}
	// Extension matching is case-insensitive.
	if err := OpenICSFile(valid); err != nil {
		t.Fatalf("OpenICSFile with an uppercase extension: %v", err)
	}
	if calls != 1 {
		t.Fatalf("runner calls = %d, want 1", calls)
	}
}

func TestRound56CalendarOpenPropagatesLaunchError(t *testing.T) {
	icsPath := filepath.Join(t.TempDir(), "epg.ics")
	if err := os.WriteFile(icsPath, []byte("BEGIN:VCALENDAR\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldGOOS, oldRunner := calendarGOOS, calendarCommandRunner
	t.Cleanup(func() { calendarGOOS, calendarCommandRunner = oldGOOS, oldRunner })
	calendarGOOS = "darwin"
	boom := errors.New("boom")
	calendarCommandRunner = func(string, ...string) error { return boom }

	if err := OpenICSFile(icsPath); !errors.Is(err, boom) {
		t.Fatalf("launch error = %v, want %v", err, boom)
	}
}

func TestRound56CalendarControlCharAndSubsecondHardening(t *testing.T) {
	start := time.Date(2026, 11, 28, 12, 0, 0, 100_000_000, time.UTC)

	// Control-character-only title must fail validation.
	if _, err := BuildProgrammeICS("CCTV-1", Programme{Start: start, Title: "\x00\x01\x1f\x7f"}, time.Time{}, start); !errors.Is(err, ErrICSProgrammeTitle) {
		t.Fatalf("control-only title error = %v, want ErrICSProgrammeTitle", err)
	}

	// Control-character-only channelName and Desc must not leave dangling separators or empty DESCRIPTION.
	_, lines := round56Build(t, "\x00\x07", Programme{
		Start: start,
		Stop:  start.Add(500 * time.Millisecond), // same UTC second as start -> must fall back to +30m!
		Title: "News",
		Desc:  "\x00\x01\x7f",
	}, start.Add(800*time.Millisecond), start)
	if got := round56Property(t, lines, "SUMMARY"); got != "News" {
		t.Fatalf("SUMMARY = %q, want News (no dangling separator)", got)
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "DESCRIPTION:") {
			t.Fatalf("control-only Desc emitted DESCRIPTION line: %q", line)
		}
	}
	if got := round56Property(t, lines, "DTEND"); got != "20261128T123000Z" {
		t.Fatalf("sub-second stop DTEND = %q, want 20261128T123000Z", got)
	}
}

func TestRound56CalendarOpenRejectsSymlinkAndAbsolutesRelativeNames(t *testing.T) {
	oldGOOS, oldRunner := calendarGOOS, calendarCommandRunner
	t.Cleanup(func() { calendarGOOS, calendarCommandRunner = oldGOOS, oldRunner })
	calendarGOOS = "darwin"
	var gotArgs [][]string
	calendarCommandRunner = func(name string, args ...string) error {
		gotArgs = append(gotArgs, append([]string{name}, args...))
		return nil
	}

	dir := t.TempDir()
	// 1. Symlink named evil.ics pointing to a regular non-.ics file must be rejected.
	target := filepath.Join(dir, "payload.sh")
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "evil.ics")
	if err := os.Symlink(target, linkPath); err == nil {
		if err := OpenICSFile(linkPath); err == nil {
			t.Fatal("OpenICSFile accepted symlink evil.ics pointing to payload.sh")
		}
		if len(gotArgs) != 0 {
			t.Fatalf("runner invoked for symlink: %v", gotArgs)
		}
	}

	// 2. Relative filenames starting with '-' or URI-like prefixes must be converted
	// to absolute paths before invoking the OS opener.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	for _, relName := range []string{"-flag.ics", "mailto:event.ics"} {
		if runtime.GOOS == "windows" && strings.Contains(relName, ":") {
			continue
		}
		if err := os.WriteFile(relName, []byte("BEGIN:VCALENDAR\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gotArgs = nil
		if err := OpenICSFile(relName); err != nil {
			t.Fatalf("OpenICSFile(%q): %v", relName, err)
		}
		if len(gotArgs) != 1 || len(gotArgs[0]) != 2 || !filepath.IsAbs(gotArgs[0][1]) {
			t.Fatalf("OpenICSFile(%q) passed non-absolute arg: %v", relName, gotArgs)
		}
		if strings.HasPrefix(gotArgs[0][1], "-") || strings.HasPrefix(gotArgs[0][1], "mailto:") {
			t.Fatalf("OpenICSFile(%q) leaked unsafe prefix: %q", relName, gotArgs[0][1])
		}
	}
}
