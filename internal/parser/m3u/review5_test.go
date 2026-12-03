package m3u

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestReview5TXTOptionBoundary(t *testing.T) {
	base, ok := model.LocalFileURL(filepath.Join(t.TempDir(), "playlist.txt"), nil)
	if !ok {
		t.Fatal("build file base")
	}
	clip, ok := model.LocalFileURL("clip.mp4", base)
	if !ok {
		t.Fatal("resolve clip")
	}
	for _, tc := range []struct {
		name, line, wantURL, wantAgent string
	}{
		{"short name", "Name,clip.mp4", clip.String(), "Foo|Bar,https://example.test/metadata"},
		{"pipe in name", "Name|Channel,clip.mp4", clip.String(), "Foo|Bar,https://example.test/metadata"},
		{"quoted clip", `Name,"clip.mp4"`, clip.String(), "Foo|Bar,https://example.test/metadata"},
		{"reserved", strings.Repeat("Name,", 120) + "clip.mp4", clip.String(), "Foo|Bar,https://example.test/metadata"},
		// A malformed primary route before '|' must not hide a real trailing stream URL.
		{"invalid route before real stream", "Name,https://bad host/live", "https://example.test/metadata", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const agent = "Foo|Bar,https://example.test/metadata"
			res, err := ParseBytesWithBase([]byte(tc.line+"|User-Agent="+agent), base)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Channels) != 1 || res.Channels[0].URL() != tc.wantURL ||
				res.Channels[0][model.KeyHTTPUserAgent] != tc.wantAgent {
				t.Fatalf("got %+v, want %s with user agent %q", res.Channels, tc.wantURL, tc.wantAgent)
			}
		})
	}
	if res, err := ParseBytesWithBase([]byte("Name,https://bad host/live|User-Agent=Foo|Bar"), base); err == nil {
		t.Fatalf("invalid stream without fallback URL parsed as %+v", res.Channels)
	}
}

func TestReview5TXTFinalSeparatorAfterDecoy(t *testing.T) {
	base, ok := model.LocalFileURL(filepath.Join(t.TempDir(), "playlist.txt"), nil)
	if !ok {
		t.Fatal("build file base")
	}
	prefix := strings.Repeat("Name,", 120) + "https://decoy.test, with space,Real"
	res, err := ParseBytesWithBase([]byte(prefix+",https://actual.test/live"), base)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Channels) != 1 || res.Channels[0].URL() != "https://actual.test/live" ||
		res.Channels[0].Name() != prefix {
		t.Fatalf("final channel = %+v", res.Channels)
	}
}

func TestReview5LegacyEPGSeparators(t *testing.T) {
	const query = "https://guide.test/epg?channels=news"
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{query + ",,sports", []string{query + ",,sports"}},
		{query + ", ,sports", []string{query + ", ,sports"}},
		{query + ", ,guides/next.xml", []string{query, "guides/next.xml"}},
		{query + ",,https://other.test/next", []string{query, "https://other.test/next"}},
		{"a.xml,guide/", []string{"a.xml", "guide/"}},
		{"https://guide.test/xmltv,,", []string{"https://guide.test/xmltv"}},
		{"https://guide.test/a,,b.xml", []string{"https://guide.test/a,,b.xml"}},
	} {
		if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
			t.Errorf("%q split as %q, want %q", tc.raw, got, tc.want)
		}
	}
}
