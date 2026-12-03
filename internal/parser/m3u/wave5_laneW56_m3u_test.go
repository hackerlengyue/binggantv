package m3u

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
)

// TestWave5M3UEPGURLCommaRoundTrip covers the export/import handling of guide
// URLs that contain commas or literal "%2C" bytes. The list separator must be
// unambiguous without rewriting URL bytes: "a,b.xml" is exported as
// "a\,b.xml", while "a%2Cb.xml" is left verbatim. Legacy comma-separated
// lists, including mixed absolute/relative entries, still split.
func TestWave5M3UEPGURLCommaRoundTrip(t *testing.T) {
	const (
		guideEscapedComma = "https://guide.test/a%2Cb.xml"
		guideLiteralComma = "https://guide.test/a,b.xml"
		guideQueryComma   = "https://guide.example/epg?channels=news,sports"
		guideRelative     = "guides/local.xml"
		plainGuide        = "https://epg.example/guide.xml"
		headerEnd         = "\n"
	)
	orig := &model.PlaylistResult{
		URLTvgs: []string{guideEscapedComma, guideLiteralComma, guideQueryComma, plainGuide},
		Channels: []model.Channel{
			{model.KeyName: "Ch1", model.KeyURL: "http://a.example/1.m3u8"},
		},
	}
	exported := ExportM3U(orig)
	header, _, _ := strings.Cut(exported, headerEnd)
	if !strings.Contains(header, `https://guide.test/a\,b.xml`) {
		t.Fatalf("a literal comma was exported unescaped:\n%s", header)
	}
	if !strings.Contains(header, guideEscapedComma) {
		t.Fatalf("pre-existing %%2C escape was rewritten:\n%s", header)
	}
	if strings.Contains(header, "a%25") {
		t.Fatalf("export double-escaped the percent sign:\n%s", header)
	}
	reparsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("reparse exported playlist: %v\n%s", err, exported)
	}
	if !slices.Equal(reparsed.URLTvgs, orig.URLTvgs) {
		t.Fatalf("round-trip EPG URLs = %q, want %q", reparsed.URLTvgs, orig.URLTvgs)
	}

	parseHeader := func(headerValue string) []string {
		t.Helper()
		res, err := ParseString(`#EXTM3U url-tvg="` + headerValue + "\"\n#EXTINF:-1,Ch\nhttp://a.example/1.m3u8\n")
		if err != nil {
			t.Fatalf("parse url-tvg %q: %v", headerValue, err)
		}
		return res.URLTvgs
	}
	// A legacy percent escape is a path byte, never our list escaping.
	if got := parseHeader(guideEscapedComma); !slices.Equal(got, []string{guideEscapedComma}) {
		t.Errorf("%%2C escape was decoded: %q", got)
	}
	// A path comma whose left side is not a complete reference stays literal.
	if got := parseHeader(guideLiteralComma); !slices.Equal(got, []string{guideLiteralComma}) {
		t.Errorf("literal path comma split: %q", got)
	}
	if got := parseHeader(guideQueryComma); !slices.Equal(got, []string{guideQueryComma}) {
		t.Errorf("query comma split: %q", got)
	}
	if got := parseHeader(guideLiteralComma + "," + plainGuide); !slices.Equal(got, []string{guideLiteralComma, plainGuide}) {
		t.Errorf("literal comma plus list separator parsed as %q", got)
	}
	if got := parseHeader(guideEscapedComma + "," + plainGuide); !slices.Equal(got, []string{guideEscapedComma, plainGuide}) {
		t.Errorf("percent-encoded comma plus list separator parsed as %q", got)
	}
	if got := parseHeader(plainGuide + ", " + plainGuide + "?x=1"); !slices.Equal(got, []string{plainGuide, plainGuide + "?x=1"}) {
		t.Errorf("legacy space-separated list parsed as %q", got)
	}
	// Mixed absolute and relative references must still split.
	if got := parseHeader(plainGuide + "," + guideRelative); !slices.Equal(got, []string{plainGuide, guideRelative}) {
		t.Errorf("mixed absolute/relative list parsed as %q", got)
	}
	// The export escaping is unambiguous for literal commas and backslashes.
	if got := parseHeader(`a\,b.xml,c.xml`); !slices.Equal(got, []string{"a,b.xml", "c.xml"}) {
		t.Errorf("escaped list parsed as %q", got)
	}
}

// TestWave5TXTCommaRelativePathWithBase covers a local TXT playlist whose
// relative filename contains commas ("News,video/news,local.mp4"), which was
// imported as name "News,video/news" pointing at "local.mp4".
func TestWave5TXTCommaRelativePathWithBase(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
	if !ok {
		t.Fatal("build file base URL")
	}
	if err := os.MkdirAll(filepath.Join(dir, "video"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "video", "news,local.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolve := func(raw string) string {
		t.Helper()
		u, ok := model.LocalFileURL(raw, base)
		if !ok {
			t.Fatalf("resolve %q", raw)
		}
		return u.String()
	}

	// 1. An existing file proves the name ends at the first comma.
	res, err := ParseBytesWithBase([]byte("News,video/news,local.mp4\n"), base)
	if err != nil {
		t.Fatalf("parse existing comma path: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels, want 1: %+v", len(res.Channels), res.Channels)
	}
	if ch := res.Channels[0]; ch.Name() != "News" || ch.URL() != resolve("video/news,local.mp4") {
		t.Fatalf("existing comma path = name %q url %q", ch.Name(), ch.URL())
	}

	// 2. Double quotes are unambiguous even when the file does not exist yet.
	res, err = ParseBytesWithBase([]byte("News,\"video/quoted,clip.mp4\"\n"), base)
	if err != nil {
		t.Fatalf("parse quoted comma path: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("quoted path parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	if ch := res.Channels[0]; ch.Name() != "News" || ch.URL() != resolve("video/quoted,clip.mp4") {
		t.Fatalf("quoted comma path = name %q url %q", ch.Name(), ch.URL())
	}

	// 3. A missing file keeps the historical last-comma split, so names that
	// end in a comma-separated fragment stay intact.
	res, err = ParseBytesWithBase([]byte("Other,video/missing,clip.mp4\n"), base)
	if err != nil {
		t.Fatalf("parse missing comma path: %v", err)
	}
	if ch := res.Channels[0]; ch.Name() != "Other,video/missing" || ch.URL() != resolve("clip.mp4") {
		t.Fatalf("missing comma path = name %q url %q", ch.Name(), ch.URL())
	}

	// 4. Existing compatibility: a name with a comma still splits at the last
	// comma when the trailing fragment is the stream.
	res, err = ParseBytesWithBase([]byte("News, Local,relative clip.ts\n"), base)
	if err != nil {
		t.Fatalf("parse name with comma: %v", err)
	}
	if ch := res.Channels[0]; ch.Name() != "News, Local" || ch.URL() != resolve("relative clip.ts") {
		t.Fatalf("name with comma = name %q url %q", ch.Name(), ch.URL())
	}
}

// TestWave5M3UCROnlyPlaylists covers playlists whose physical lines end in a
// lone CR: the line reader only split on LF, so the whole body arrived as one
// header line and the playlist imported zero channels.
func TestWave5M3UCROnlyPlaylists(t *testing.T) {
	crOnly := "#EXTM3U\r#EXTINF:-1,A\rhttp://a.example/1.m3u8\r#EXTINF:-1,B\rhttp://b.example/2.m3u8\r"
	res, err := ParseString(crOnly)
	if err != nil {
		t.Fatalf("CR-only M3U: %v", err)
	}
	if len(res.Channels) != 2 || res.Channels[0].Name() != "A" || res.Channels[1].Name() != "B" {
		t.Fatalf("CR-only M3U channels = %+v", res.Channels)
	}
	if res.Channels[0].URL() != "http://a.example/1.m3u8" || res.Channels[1].URL() != "http://b.example/2.m3u8" {
		t.Fatalf("CR-only M3U URLs = %q, %q", res.Channels[0].URL(), res.Channels[1].URL())
	}

	txt := "央视,#genre#\rCCTV-1,http://a.example/1.m3u8\rCCTV-2,http://a.example/2.m3u8\r"
	res, err = ParseString(txt)
	if err != nil {
		t.Fatalf("CR-only TXT: %v", err)
	}
	if len(res.Channels) != 2 || res.Channels[0].Group() != "央视" || res.Channels[0].Name() != "CCTV-1" {
		t.Fatalf("CR-only TXT channels = %+v", res.Channels)
	}

	mixed := "#EXTM3U\r\n#EXTINF:-1,A\nhttp://a.example/1.m3u8\r#EXTINF:-1,B\r\nhttp://b.example/2.m3u8\n"
	res, err = ParseString(mixed)
	if err != nil {
		t.Fatalf("mixed separators: %v", err)
	}
	if len(res.Channels) != 2 || res.Channels[0].Name() != "A" || res.Channels[1].Name() != "B" {
		t.Fatalf("mixed separator channels = %+v", res.Channels)
	}
}

// TestWave5M3ULineReaderCRLFAcrossBuffer ensures a CRLF pair split by the
// reader's buffer boundary is consumed as one separator instead of producing a
// stray empty line.
func TestWave5M3ULineReaderCRLFAcrossBuffer(t *testing.T) {
	long := strings.Repeat("a", 32767)
	lr := newPlaylistLineReader(strings.NewReader(long + "\r\nnext\n"))
	line, err := lr.readLine()
	if err != nil || line != long {
		t.Fatalf("first line = %d bytes, error %v", len(line), err)
	}
	line, err = lr.readLine()
	if err != nil || line != "next" {
		t.Fatalf("second line = %q, error %v", line, err)
	}
	if line, err = lr.readLine(); err != io.EOF || line != "" {
		t.Fatalf("end of input = %q, %v", line, err)
	}

	// The same boundary with CR-only lines must not merge CR and LF either.
	lr = newPlaylistLineReader(strings.NewReader(strings.Repeat("b", 32768) + "\rnext\n"))
	line, err = lr.readLine()
	if err != nil || line != strings.Repeat("b", 32768) {
		t.Fatalf("CR-only first line = %d bytes, error %v", len(line), err)
	}
	if line, err = lr.readLine(); err != nil || line != "next" {
		t.Fatalf("CR-only second line = %q, error %v", line, err)
	}
}
