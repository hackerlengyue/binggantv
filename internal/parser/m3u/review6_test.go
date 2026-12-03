package m3u

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestReview6TXTFinalRelativeRouteAfterQueryDecoy(t *testing.T) {
	const name = "Name,https://decoy.test?p=x, has space"
	const agent = "Foo|Bar,https://example.test/metadata"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, options := range []string{"", "|User-Agent=" + agent} {
		ch := parseReview6LocalTXT(t, dir, name+",clip.mp4"+options, name, "clip.mp4")
		if options != "" && ch[model.KeyHTTPUserAgent] != agent {
			t.Errorf("user agent = %q, want %q", ch[model.KeyHTTPUserAgent], agent)
		}
	}
}

func TestReview6TXTLocalFileUsesOneProbeSlot(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const file = "clip,part.mp4"
	if err := os.WriteFile(filepath.Join(dir, file), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	labels := strings.Repeat("Label,", 63)
	name := strings.TrimSuffix(labels, ",")
	parseReview6LocalTXT(t, dir, labels+file, name, file)

	const alternate = "https://example.test/backup"
	ch := parseReview6LocalTXT(t, dir, labels+file+"|User-Agent=Primary#https://bad host/live#"+alternate, name, file)
	subs := ch.SubChannels()
	if ch[model.KeyHTTPUserAgent] != "Primary" || len(subs) != 1 || subs[0].URL() != alternate {
		t.Fatalf("primary options = %q, alternates = %+v", ch[model.KeyHTTPUserAgent], subs)
	}
}

func parseReview6LocalTXT(t *testing.T, dir, line, name, file string) model.Channel {
	t.Helper()
	base, ok := model.LocalFileURL(filepath.Join(dir, "playlist.txt"), nil)
	if !ok {
		t.Fatal("build file base")
	}
	want, ok := model.LocalFileURL(file, base)
	if !ok {
		t.Fatal("resolve expected file")
	}
	res, err := ParseBytesWithBase([]byte(line), base)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Channels) != 1 || res.Channels[0].Name() != name || res.Channels[0].URL() != want.String() {
		t.Fatalf("got %+v, want channel %q with URL %s", res.Channels, name, want)
	}
	return res.Channels[0]
}

func TestReview6LegacyExtensionlessGuideSeparator(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{"https://guide.test/epg, guide/", []string{"https://guide.test/epg", "guide/"}},
		{"https://guide.test/epg,\tguide.xml", []string{"https://guide.test/epg", "guide.xml"}},
		{"https://guide.test/epg,guide/", []string{"https://guide.test/epg,guide/"}},
		{"https://guide.test/epg, words", []string{"https://guide.test/epg, words"}},
	} {
		if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
			t.Errorf("%q split as %q, want %q", tc.raw, got, tc.want)
		}
	}
}
