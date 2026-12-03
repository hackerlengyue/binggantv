package m3u

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
)

// TestWave62TXTOptionCommaNeverPrimaryStream covers Review #4 finding 1: with a
// comma-heavy channel name, a comma inside a trailing "|key=value" player
// option must never be reserved as the field separator. The probe budget keeps
// the historical reserved candidate, but that candidate must be the real field
// comma before the local file, not a comma inside the option value.
func TestWave62TXTOptionCommaNeverPrimaryStream(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
	if !ok {
		t.Fatal("build file base URL")
	}
	if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	const fragments = 120
	line := strings.Repeat("Name,", fragments) + "clip.mp4|User-Agent=Foo,https://example.test/metadata\n"
	res, err := ParseBytesWithBase([]byte(line), base)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	wantName := strings.TrimSuffix(strings.Repeat("Name,", fragments), ",")
	wantURL, ok := model.LocalFileURL("clip.mp4", base)
	if !ok {
		t.Fatal("resolve local clip")
	}
	ch := res.Channels[0]
	if ch.Name() != wantName {
		t.Fatalf("channel name = %q, want the comma-heavy name", ch.Name())
	}
	if ch.URL() != wantURL.String() {
		t.Fatalf("primary stream = %q, want the local clip %q", ch.URL(), wantURL.String())
	}
	if strings.Contains(ch.URL(), "example.test/metadata") {
		t.Fatal("option value leaked into the primary stream URL")
	}
	if got := ch[model.KeyHTTPUserAgent]; got != "Foo,https://example.test/metadata" {
		t.Fatalf("user agent option = %q, want the whole option value", got)
	}
}

// TestWave62EPGEmptyListEntries covers Review #4 finding 2: a trailing comma or
// consecutive commas in a legacy guide list are delimiters, and the empty
// fields they create are discarded instead of being glued onto a guide URL.
func TestWave62EPGEmptyListEntries(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{
			"https://example.test/epg.xml,",
			[]string{"https://example.test/epg.xml"},
		},
		{
			"https://a.example/epg.xml,,https://b.example/epg.xml",
			[]string{"https://a.example/epg.xml", "https://b.example/epg.xml"},
		},
		{
			"https://a.example/epg.xml, ,https://b.example/epg.xml",
			[]string{"https://a.example/epg.xml", "https://b.example/epg.xml"},
		},
		{
			",https://a.example/epg.xml",
			[]string{"https://a.example/epg.xml"},
		},
		{
			" , ,https://a.example/epg.xml",
			[]string{"https://a.example/epg.xml"},
		},
		{
			`https://guide.test/a\,b.xml,`,
			[]string{"https://guide.test/a,b.xml"},
		},
		{
			"https://guide.test/epg?channels=news,west/coast,",
			[]string{"https://guide.test/epg?channels=news,west/coast"},
		},
	}
	for _, tc := range cases {
		got := parseURLTvgHeader(t, tc.raw)
		if !slices.Equal(got, tc.want) {
			t.Errorf("url-tvg %q parsed as %q, want %q", tc.raw, got, tc.want)
		}
	}

	// The splitter itself yields no empty entries.
	if got := epgListEntries("a.xml,,b.xml,"); !slices.Equal(got, []string{"a.xml", "b.xml"}) {
		t.Fatalf("empty fields survived the split: %q", got)
	}
}

// TestWave62PlaylistStatNoFollowRejectsRelativeLinks covers Review #4 finding 3:
// a link that stays inside the same root (which os.Root follows) must still be
// opened as the link itself, never traversed. The walk is component-relative
// and no-follow at every step, so the outcome does not depend on which link
// happens to be substituted between two path lookups.
func TestWave62PlaylistStatNoFollowRejectsRelativeLinks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "real", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "real", "nested", "clip.mp4")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := playlistStatNoFollow(target)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("direct file probe = %v, %v; want a regular file", info, err)
	}

	// A relative directory symlink that resolves inside the same root: the
	// previous os.Root walk followed it.
	if err := os.Symlink("real", filepath.Join(dir, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := playlistStatNoFollow(filepath.Join(dir, "alias", "nested", "clip.mp4")); err == nil {
		t.Fatal("walk followed a relative directory symlink")
	}

	// A relative file symlink to a real regular file must not become a probe hit.
	if err := os.Symlink(filepath.Join("real", "nested", "clip.mp4"), filepath.Join(dir, "alias.mp4")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	info, err = playlistStatNoFollow(filepath.Join(dir, "alias.mp4"))
	if err == nil && info.Mode().IsRegular() {
		t.Fatal("walk followed a relative file symlink")
	}
}
