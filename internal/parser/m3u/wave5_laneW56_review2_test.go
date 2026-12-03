package m3u

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

// epgListEntries collects every entry forEachEPGListEntry yields.
func epgListEntries(raw string) []string {
	var out []string
	forEachEPGListEntry(raw, func(entry string) bool {
		out = append(out, entry)
		return true
	})
	return out
}

// TestWave5EPGListSplitLinearScaling pins the single-pass splitter: a 64 KiB
// comma-heavy query must be scanned once. The old implementation lowercased
// and rescanned the accumulated prefix at every comma, allocating one copy per
// comma (quadratic time and thousands of allocations).
func TestWave5EPGListSplitLinearScaling(t *testing.T) {
	raw := "https://example.test/guide.xml?channels=" + strings.Repeat("news,sports,", 5_500) + "final"
	if len(raw) < 64<<10 {
		t.Fatalf("test value is %d bytes, want at least 64 KiB", len(raw))
	}
	if got := epgListEntries(raw); len(got) != 1 || got[0] != raw {
		t.Fatalf("query commas split the guide reference: %d entries", len(got))
	}

	// The whole value is one guide reference, so a linear scan performs no
	// allocation at all (no lowercase copy, no growing slice per comma).
	visit := func(string) bool { return true }
	allocs := testing.AllocsPerRun(5, func() { forEachEPGListEntry(raw, visit) })
	if allocs > 2 {
		t.Fatalf("comma-heavy split allocated %.0f times per call, want a constant number", allocs)
	}
	start := time.Now()
	forEachEPGListEntry(raw, visit)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("comma-heavy split took %v, want linear time", elapsed)
	}

	// The guide cap stops the scan immediately on entry 64 without walking the
	// remaining tail (Finding 10). Build 64 distinct guide URLs followed by a
	// huge non-splitting tail AND a huge x-tvg-url alias, and verify both
	// forEachEPGListEntry and ParseString stop right at entry 64.
	var distinct64 strings.Builder
	for i := range maxPlaylistEPGURLs {
		if i > 0 {
			distinct64.WriteByte(',')
		}
		fmt.Fprintf(&distinct64, "https://epg.example.test/%d.xml", i)
	}
	hugeTail := ",https://epg.example.test/65.xml?channels=" + strings.Repeat("tail,", 20_000) + "end"
	capped := distinct64.String() + hugeTail
	entries := 0
	forEachEPGListEntry(capped, func(string) bool {
		entries++
		return entries < maxPlaylistEPGURLs
	})
	if entries != maxPlaylistEPGURLs {
		t.Fatalf("capped scan visited %d entries, want %d", entries, maxPlaylistEPGURLs)
	}

	// Verify ParseString itself returns false right after guide 64 (not on 65)
	// and skips scanning x-tvg-url altogether once full.
	playlist := "#EXTM3U url-tvg=\"" + capped + "\" x-tvg-url=\"" +
		"https://alias.example.test/guide.xml?q=" + strings.Repeat("x,", 20_000) +
		"\"\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n"
	res, err := ParseString(playlist)
	if err != nil {
		t.Fatalf("parse capped url-tvg playlist: %v", err)
	}
	if len(res.URLTvgs) != maxPlaylistEPGURLs {
		t.Fatalf("ParseString kept %d EPG URLs, want %d", len(res.URLTvgs), maxPlaylistEPGURLs)
	}
	if res.URLTvgs[0] != "https://epg.example.test/0.xml" ||
		res.URLTvgs[maxPlaylistEPGURLs-1] != fmt.Sprintf("https://epg.example.test/%d.xml", maxPlaylistEPGURLs-1) {
		t.Fatalf("unexpected capped EPG bounds: first=%q last=%q", res.URLTvgs[0], res.URLTvgs[maxPlaylistEPGURLs-1])
	}
	// Verify the escaped-list scanner also stops immediately after entry 64.
	escapedEntries := 0
	forEachEscapedEPGListEntry(capped, func(string) bool {
		escapedEntries++
		return escapedEntries < maxPlaylistEPGURLs
	})
	if escapedEntries != maxPlaylistEPGURLs {
		t.Fatalf("escaped capped scan visited %d entries, want %d", escapedEntries, maxPlaylistEPGURLs)
	}

	// Prove parseHeaderEPGURLs does NOT scan entry 65 or x-tvg-url once 64
	// guides are collected: an escaped huge 65th entry or x-tvg-url would
	// allocate a ~200 KiB builder in unescapeEPGListEntry if walked.
	escapedTail := `,https://epg.example.test/65.xml?q=` + strings.Repeat(`a\,b,`, 40_000)
	attrsNoTail := map[string]string{"url-tvg": distinct64.String()}
	attrsWithTail := map[string]string{
		"url-tvg":   distinct64.String() + escapedTail,
		"x-tvg-url": `https://alias.example.test/guide.xml?q=` + strings.Repeat(`c\,d,`, 40_000),
	}
	baseAllocs := testing.AllocsPerRun(5, func() { _ = parseHeaderEPGURLs(attrsNoTail) })
	tailAllocs := testing.AllocsPerRun(5, func() { _ = parseHeaderEPGURLs(attrsWithTail) })
	if tailAllocs > baseAllocs {
		t.Fatalf("parseHeaderEPGURLs allocated more with tail/x-tvg-url (%.0f vs %.0f), meaning it scanned past entry 64",
			tailAllocs, baseAllocs)
	}
	for _, tc := range []struct {
		name string
		tail string
	}{
		{"escaped_relative_tail", `,guides/` + strings.Repeat(`west\,`, 30_000) + `extra.xml`},
		{"escaped_scheme_relative_tail", `,//guide.test/` + strings.Repeat(`west\,`, 30_000) + `extra.xml`},
		{"escaped_scheme_relative_literal_percent_query_tail", `,//guide.test/` + strings.Repeat(`west\,`, 30_000) + `extra.xml?label=50%`},
		{"escaped_authority_tail", `,//west\,east@guide.test/extra.xml`},
		{"zoned_ipv6_authority_tail", `,//[fe80::1%25eth0]/extra.xml`},
	} {
		attrs := map[string]string{"url-tvg": distinct64.String() + tc.tail}
		got := parseHeaderEPGURLs(attrs)
		if len(got) != maxPlaylistEPGURLs {
			t.Fatalf("%s returned %d guides, want %d", tc.name, len(got), maxPlaylistEPGURLs)
		}
		allocs := testing.AllocsPerRun(5, func() { _ = parseHeaderEPGURLs(attrs) })
		if allocs > baseAllocs {
			t.Fatalf("%s allocated more (%.0f vs %.0f) on discarded tail after cap", tc.name, allocs, baseAllocs)
		}
	}
}

// parseURLTvgHeader parses one header value through the public parser.
func parseURLTvgHeader(t *testing.T, value string) []string {
	t.Helper()
	res, err := ParseString(`#EXTM3U url-tvg="` + value + "\"\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n")
	if err != nil {
		t.Fatalf("parse url-tvg %q: %v", value, err)
	}
	return res.URLTvgs
}

// TestWave5EPGQueryReferenceSplit covers guide lists where a query-bearing URL
// is followed by a relative guide path, and where a relative reference itself
// carries a query: both must split cleanly, while a query comma with a bare
// value stays inside one entry.
func TestWave5EPGQueryReferenceSplit(t *testing.T) {
	const (
		queryGuide     = "https://example.test/guide.php?token=abc"
		phpGuide       = "https://example.test/guide.php"
		relativePath   = "guides/local.xml"
		baseGuide      = "base.xml"
		queryChild     = "child.xml?token=abc"
		queryComma     = "https://guide.example/epg?channels=news,sports"
		querySlashVal  = "https://guide.example/epg?channels=news,west/coast"
		literalComma   = "https://guide.test/a,b.xml"
		extensionless1 = "https://example.test/epg"
		extensionless2 = "guides/custom"
	)
	if got := parseURLTvgHeader(t, queryGuide+","+relativePath); len(got) != 2 ||
		got[0] != queryGuide || got[1] != relativePath {
		t.Fatalf("query URL + relative path = %q, want [%q %q]", got, queryGuide, relativePath)
	}
	if got := parseURLTvgHeader(t, phpGuide+","+queryChild); len(got) != 2 ||
		got[0] != phpGuide || got[1] != queryChild {
		t.Fatalf("php guide + relative query child = %q, want [%q %q]", got, phpGuide, queryChild)
	}
	if got := parseURLTvgHeader(t, baseGuide+","+queryChild); len(got) != 2 ||
		got[0] != baseGuide || got[1] != queryChild {
		t.Fatalf("relative query reference = %q, want [%q %q]", got, baseGuide, queryChild)
	}
	if got := parseURLTvgHeader(t, queryComma); len(got) != 1 || got[0] != queryComma {
		t.Fatalf("query comma split into %q", got)
	}
	if got := parseURLTvgHeader(t, querySlashVal); len(got) != 1 || got[0] != querySlashVal {
		t.Fatalf("query comma with slash value split into %q", got)
	}
	if got := parseURLTvgHeader(t, literalComma); len(got) != 1 || got[0] != literalComma {
		t.Fatalf("literal path comma split into %q", got)
	}

	// Export + reimport of any combination of guide URLs must round-trip 100%
	// faithfully, including php + relative query child, query values containing
	// commas and slashes, and extensionless endpoints.
	for _, want := range [][]string{
		{queryGuide, relativePath},
		{phpGuide, queryChild},
		{baseGuide, queryChild},
		{querySlashVal},
		{querySlashVal, phpGuide},
		{extensionless1, extensionless2},
	} {
		exported := ExportM3U(&model.PlaylistResult{
			URLTvgs:  want,
			Channels: []model.Channel{{model.KeyName: "Ch1", model.KeyURL: "https://example.test/live.m3u8"}},
		})
		reparsed, err := ParseString(exported)
		if err != nil {
			t.Fatalf("reparse exported list %q: %v", want, err)
		}
		if len(reparsed.URLTvgs) != len(want) {
			t.Fatalf("round-trip %q = %q", want, reparsed.URLTvgs)
		}
		for i := range want {
			if reparsed.URLTvgs[i] != want[i] {
				t.Fatalf("round-trip %q = %q", want, reparsed.URLTvgs)
			}
		}
	}
}

// TestWave5TXTLocalProbeRejectsSymlink covers links planted in the playlist
// base directory, in an ancestor above it, or below it: the locality walk must
// inspect every component from the volume root without following any symlink.
func TestWave5TXTLocalProbeRejectsSymlink(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
	if !ok {
		t.Fatal("build file base URL")
	}
	if err := os.MkdirAll(filepath.Join(dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "real", "seg,part.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "target.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "target.mp4"), filepath.Join(dir, "linkfile.mp4")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// The real file proves a direct probe still works.
	if playlistExistingLocalFileURL("real/seg,part.mp4", base) == "" {
		t.Fatal("probe rejected a real local file")
	}
	// The same bytes reached through a directory symlink must not be probed.
	if playlistExistingLocalFileURL("link/seg,part.mp4", base) != "" {
		t.Fatal("probe followed a directory symlink")
	}
	// A symlinked file must not be probed either.
	if playlistExistingLocalFileURL("linkfile.mp4", base) != "" {
		t.Fatal("probe followed a file symlink")
	}
	// A symlinked playlist base directory itself must not be trusted.
	symlinkBase, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "link", "playlist.txt")), nil)
	if !ok {
		t.Fatal("build symlinked base URL")
	}
	if playlistExistingLocalFileURL("seg,part.mp4", symlinkBase) != "" {
		t.Fatal("probe followed a symlinked playlist base directory")
	}
	// A symlinked ancestor above the playlist base directory must also be rejected.
	if err := os.MkdirAll(filepath.Join(dir, "real", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "real", "nested", "a,b.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ancestorLinkBase, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "link", "nested", "playlist.txt")), nil)
	if !ok {
		t.Fatal("build ancestor-symlinked base URL")
	}
	if playlistExistingLocalFileURL("a,b.mp4", ancestorLinkBase) != "" {
		t.Fatal("probe followed a symlinked ancestor of the playlist base directory")
	}

	// End to end, both a symlink below base and a symlinked base directory keep
	// the historical last-comma split instead of following the link.
	res, err := ParseBytesWithBase([]byte("News,link/seg,part.mp4\n"), base)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	want, ok := model.LocalFileURL("part.mp4", base)
	if !ok {
		t.Fatal("resolve last-comma path")
	}
	if ch := res.Channels[0]; ch.Name() != "News,link/seg" || ch.URL() != want.String() {
		t.Fatalf("symlink record = name %q url %q, want last-comma split", ch.Name(), ch.URL())
	}

	resBase, err := ParseBytesWithBase([]byte("News,seg,part.mp4\n"), symlinkBase)
	if err != nil {
		t.Fatalf("parse via symlinked base: %v", err)
	}
	if len(resBase.Channels) != 1 || resBase.Channels[0].Name() != "News,seg" {
		t.Fatalf("symlinked base record = %+v, want last-comma split", resBase.Channels)
	}
}

// TestWave5TXTUnicodeSpaceAfterComma covers a leading NBSP between the channel
// name and an absolute stream URL: Unicode whitespace is skipped like ASCII
// space, so the record is imported instead of dropped.
func TestWave5TXTUnicodeSpaceAfterComma(t *testing.T) {
	res, err := ParseString("Channel, https://example.test/live.m3u8\n")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	if ch := res.Channels[0]; ch.Name() != "Channel" || ch.URL() != "https://example.test/live.m3u8" {
		t.Fatalf("NBSP record = name %q url %q", ch.Name(), ch.URL())
	}
}

// TestWave5TXTCommaHeavyNameKeepsFinalURL covers a file-backed record whose name
// carries far more commas than the probe budget: the historical last-comma
// candidate keeps a reserved validation slot, so the final HTTPS URL is never
// dropped.
func TestWave5TXTCommaHeavyNameKeepsFinalURL(t *testing.T) {
	dir := t.TempDir()
	base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
	if !ok {
		t.Fatal("build file base URL")
	}
	const fragments = 100
	line := strings.Repeat("frag,", fragments) + "https://example.test/live.m3u8\n"
	res, err := ParseBytesWithBase([]byte(line), base)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	wantName := strings.TrimSuffix(strings.Repeat("frag,", fragments), ",")
	if ch := res.Channels[0]; ch.Name() != wantName || ch.URL() != "https://example.test/live.m3u8" {
		t.Fatalf("comma-heavy record = name %q url %q", ch.Name(), ch.URL())
	}

	// The reserved candidate also covers a double-quoted final path containing
	// commas: the quoted path is unambiguous and must not be lost to the
	// exhausted speculative budget.
	quotedLine := strings.Repeat("frag,", fragments) + "\"clips/a,b.mp4\"\n"
	res, err = ParseBytesWithBase([]byte(quotedLine), base)
	if err != nil {
		t.Fatalf("parse quoted final path: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("quoted final path parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	wantQuoted, ok := model.LocalFileURL("clips/a,b.mp4", base)
	if !ok {
		t.Fatal("resolve quoted comma path")
	}
	if ch := res.Channels[0]; ch.Name() != wantName || ch.URL() != wantQuoted.String() {
		t.Fatalf("quoted final path = name %q url %q", ch.Name(), ch.URL())
	}

	// Finding 3 regression cases after 100+ commas in the channel name:
	// 1. URL query containing a comma.
	queryLine := strings.Repeat("frag,", fragments) + "https://host/live?a=1,2\n"
	res, err = ParseBytesWithBase([]byte(queryLine), base)
	if err != nil {
		t.Fatalf("parse comma-heavy URL query: %v", err)
	}
	if len(res.Channels) != 1 || res.Channels[0].Name() != wantName || res.Channels[0].URL() != "https://host/live?a=1,2" {
		t.Fatalf("comma-heavy URL query = %+v", res.Channels)
	}

	// 2. Quoted path preceded by NBSP (\u00a0).
	nbspQuotedLine := strings.Repeat("frag,", fragments) + "\u00a0\"a,b.mp4\"\n"
	res, err = ParseBytesWithBase([]byte(nbspQuotedLine), base)
	if err != nil {
		t.Fatalf("parse comma-heavy NBSP quoted path: %v", err)
	}
	wantAB, ok := model.LocalFileURL("a,b.mp4", base)
	if !ok {
		t.Fatal("resolve a,b.mp4")
	}
	if len(res.Channels) != 1 || res.Channels[0].Name() != wantName || res.Channels[0].URL() != wantAB.String() {
		t.Fatalf("comma-heavy NBSP quoted path = %+v", res.Channels)
	}

	// 3. Quoted path followed by a route option value containing a comma.
	quotedOptLine := strings.Repeat("frag,", fragments) + "\"a,b.mp4\"|User-Agent=Foo,Bar\n"
	res, err = ParseBytesWithBase([]byte(quotedOptLine), base)
	if err != nil {
		t.Fatalf("parse comma-heavy quoted path with option comma: %v", err)
	}
	if len(res.Channels) != 1 || res.Channels[0].Name() != wantName ||
		res.Channels[0].URL() != wantAB.String() || res.Channels[0][model.KeyHTTPUserAgent] != "Foo,Bar" {
		t.Fatalf("comma-heavy quoted path with option comma = %+v", res.Channels)
	}
}

// TestWave5TXTFragmentProbeMatchesImport covers a relative path whose '#'
// fragment stays part of the filename: the existence probe must check the same
// path the parser imports instead of stripping the fragment and matching a
// different file.
func TestWave5TXTFragmentProbeMatchesImport(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
	if !ok {
		t.Fatal("build file base URL")
	}
	if err := os.WriteFile(filepath.Join(dir, "one,two.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The fragment-free file exists but is not what the parser imports.
	if playlistExistingLocalFileURL("one,two.mp4#fragment", base) != "" {
		t.Fatal("probe matched the file without its fragment")
	}
	res, err := ParseBytesWithBase([]byte("News,one,two.mp4#fragment\n"), base)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	if ch := res.Channels[0]; ch.Name() != "News,one" {
		t.Fatalf("fragment record name = %q, want the last-comma split", ch.Name())
	}

	// When the file with the literal fragment exists, the probe matches it and
	// the name ends at the first comma.
	if err := os.WriteFile(filepath.Join(dir, "one,two.mp4#fragment"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if playlistExistingLocalFileURL("one,two.mp4#fragment", base) == "" {
		t.Fatal("probe rejected the fragment-bearing file")
	}
	res, err = ParseBytesWithBase([]byte("News,one,two.mp4#fragment\n"), base)
	if err != nil {
		t.Fatalf("parse with fragment file: %v", err)
	}
	if len(res.Channels) != 1 || res.Channels[0].Name() != "News" {
		t.Fatalf("fragment file record = %+v", res.Channels)
	}
}

// TestWave5TXTQuotedPathKeepsSpaces covers spaces inside a double-quoted path:
// leading and interior spaces survive import untouched on all platforms, and
// trailing spaces survive on POSIX, while whitespace outside the quotes is
// still trimmed.
func TestWave5TXTQuotedPathKeepsSpaces(t *testing.T) {
	dir := t.TempDir()
	base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
	if !ok {
		t.Fatal("build file base URL")
	}
	// Leading and interior spaces are valid on all platforms including Windows.
	const rawPath = " clips/ leading space.mp4"
	want, ok := model.LocalFileURL(rawPath, base)
	if !ok {
		t.Fatal("resolve quoted path")
	}
	res, err := ParseBytesWithBase([]byte("News,\""+rawPath+"\"\n"), base)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	ch := res.Channels[0]
	if ch.Name() != "News" || ch.URL() != want.String() {
		t.Fatalf("quoted spaces = name %q url %q, want %q", ch.Name(), ch.URL(), want.String())
	}
	if !strings.Contains(ch.URL(), "%20clips/%20leading%20space.mp4") {
		t.Fatalf("quoted path spaces were trimmed: %q", ch.URL())
	}

	// Trailing space inside a filename is valid on POSIX but rejected on Windows.
	t.Run("posix trailing space in quoted path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows filenames cannot end with a space")
		}
		const posixPath = " clips/ leading space.mp4 "
		wantPosix, ok := model.LocalFileURL(posixPath, base)
		if !ok {
			t.Fatal("resolve posix quoted path")
		}
		res, err := ParseBytesWithBase([]byte("News,\""+posixPath+"\"\n"), base)
		if err != nil {
			t.Fatalf("parse posix path: %v", err)
		}
		if len(res.Channels) != 1 || res.Channels[0].URL() != wantPosix.String() {
			t.Fatalf("posix quoted spaces = %+v, want %q", res.Channels, wantPosix.String())
		}
		if !strings.Contains(res.Channels[0].URL(), "%20clips/%20leading%20space.mp4%20") {
			t.Fatalf("posix trailing space was trimmed: %q", res.Channels[0].URL())
		}
	})

	// Trailing whitespace after the closing quote is still not part of the path.
	res, err = ParseBytesWithBase([]byte("News,\"clips/a.mp4\"  \n"), base)
	if err != nil {
		t.Fatalf("parse trailing space: %v", err)
	}
	want, ok = model.LocalFileURL("clips/a.mp4", base)
	if !ok {
		t.Fatal("resolve trailing-space path")
	}
	if len(res.Channels) != 1 || res.Channels[0].URL() != want.String() {
		t.Fatalf("trailing space after quote changed the path: %+v", res.Channels)
	}
}
