package m3u

import (
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestReview7TXTOptionBoundaryValidatesPrimaryRoute(t *testing.T) {
	fileBase, err := url.Parse("file:///tmp/playlist.txt")
	if err != nil {
		t.Fatal(err)
	}
	httpBase, err := url.Parse("https://playlist.example.test/list.txt")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		line      string
		base      *url.URL
		wantName  string
		wantURL   string
		wantAgent string
	}{
		{
			name:     "ineligible quoted field before real stream (nil base)",
			line:     `News,"HD"|Local,https://example.test/live.m3u8`,
			base:     nil,
			wantName: `News,"HD"|Local`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "quoted field with non-option pipe before real stream (file base)",
			line:     `News,"HD"|Local,https://example.test/live.m3u8`,
			base:     fileBase,
			wantName: `News,"HD"|Local`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "quoted field with non-option pipe before real stream (http base)",
			line:     `News,"HD"|Local,https://example.test/live.m3u8`,
			base:     httpBase,
			wantName: `News,"HD"|Local`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "ineligible quoted field with valid option before real stream (nil base)",
			line:     `News,"HD"|User-Agent=NotAStream,https://example.test/live.m3u8`,
			base:     nil,
			wantName: `News,"HD"|User-Agent=NotAStream`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "malformed URL with option before real stream (nil base)",
			line:     `News,http://bad host/live|User-Agent=NotAStream,https://example.test/live.m3u8`,
			base:     nil,
			wantName: `News,http://bad host/live|User-Agent=NotAStream`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "malformed URL with option before real stream (file base)",
			line:     `News,http://bad host/live|User-Agent=NotAStream,https://example.test/live.m3u8`,
			base:     fileBase,
			wantName: `News,http://bad host/live|User-Agent=NotAStream`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "malformed URL with option before real stream (http base)",
			line:     `News,http://bad host/live|User-Agent=NotAStream,https://example.test/live.m3u8`,
			base:     httpBase,
			wantName: `News,http://bad host/live|User-Agent=NotAStream`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "comma-heavy prefix with malformed URL option before real stream",
			line:     strings.Repeat("Tag,", 100) + `http://bad host/live|User-Agent=NotAStream,https://example.test/live.m3u8`,
			base:     fileBase,
			wantName: strings.Repeat("Tag,", 100) + `http://bad host/live|User-Agent=NotAStream`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "comma-heavy prefix with ineligible quoted pipe before real stream",
			line:     strings.Repeat("Tag,", 100) + `"HD"|Local,https://example.test/live.m3u8`,
			base:     nil,
			wantName: strings.Repeat("Tag,", 100) + `"HD"|Local`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:      "valid comma URL still establishes option boundary",
			line:      `News,https://example.test/live?a=1,2|User-Agent=Foo,https://example.test/meta`,
			base:      nil,
			wantName:  "News",
			wantURL:   "https://example.test/live?a=1,2",
			wantAgent: "Foo,https://example.test/meta",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseBytesWithBase([]byte(tc.line+"\n"), tc.base)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.line, err)
			}
			if len(res.Channels) != 1 {
				t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
			}
			ch := res.Channels[0]
			if ch.Name() != tc.wantName || ch.URL() != tc.wantURL || ch[model.KeyHTTPUserAgent] != tc.wantAgent {
				t.Fatalf("got name=%q url=%q ua=%q, want name=%q url=%q ua=%q",
					ch.Name(), ch.URL(), ch[model.KeyHTTPUserAgent],
					tc.wantName, tc.wantURL, tc.wantAgent)
			}
		})
	}
}

func TestReview7TXTOptionBoundaryMultiCommaRoutes(t *testing.T) {
	fileBase, err := url.Parse("file:///tmp/playlist.txt")
	if err != nil {
		t.Fatal(err)
	}
	httpBase, err := url.Parse("https://playlist.example.test/list.txt")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		line      string
		base      *url.URL
		wantName  string
		wantURL   string
		wantAgent string
		wantSubs  []string
		wantSubUA string
	}{
		{
			name:     "file base relative dot label before option pipe",
			line:     `CCTV 1.0,HD|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     fileBase,
			wantName: `CCTV 1.0,HD|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "file base named relative dot label before option pipe",
			line:     `News,CCTV 1.0,HD|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     fileBase,
			wantName: `News,CCTV 1.0,HD|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "http base relative slash label before option pipe",
			line:     `CCTV/1,HD|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     httpBase,
			wantName: `CCTV/1,HD|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "http base named relative slash label before option pipe",
			line:     `News,CCTV/1,HD|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     httpBase,
			wantName: `News,CCTV/1,HD|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "http base relative slash label before hash alternate and option pipe",
			line:     `CCTV/1,HD#https://backup.test/live|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     httpBase,
			wantName: `CCTV/1,HD#https://backup.test/live|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "file base query-bearing relative path with spaced comma field before option pipe",
			line:     `News,clip.mp4?a=1, has space,HD|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     fileBase,
			wantName: `News,clip.mp4?a=1, has space,HD|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "file base query-bearing relative path with leading-space-only comma field before option pipe",
			line:     `News,clip.mp4?a=1, 2,HD|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     fileBase,
			wantName: `News,clip.mp4?a=1, 2,HD|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "file base query-bearing relative path with space in pipe field",
			line:     `News,clip.mp4?a=1,has space|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     fileBase,
			wantName: `News,clip.mp4?a=1,has space|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "http base query-bearing relative path with quote before option pipe",
			line:     `News,clip.mp4?a=1,foo"bar,HD|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     httpBase,
			wantName: `News,clip.mp4?a=1,foo"bar,HD|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:     "file base non-stream-ext query relative path before option pipe",
			line:     `News,CCTV1.0?a=1,HD|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     fileBase,
			wantName: `News,CCTV1.0?a=1,HD|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
		{
			name:      "http base valid query-bearing relative path preserves comma option boundary",
			line:      `News,clip.mp4?a=1,2|User-Agent=Foo,Bar`,
			base:      httpBase,
			wantName:  "News",
			wantURL:   "https://playlist.example.test/clip.mp4?a=1,2",
			wantAgent: "Foo,Bar",
		},
		{
			name:      "http base valid single-field relative route with hash alternate option comma",
			line:      `clip.mp4#https://backup.test/live|User-Agent=Foo,Bar`,
			base:      httpBase,
			wantName:  model.DefaultUntitledChannel,
			wantURL:   "https://playlist.example.test/clip.mp4",
			wantSubs:  []string{"https://backup.test/live"},
			wantSubUA: "Foo,Bar",
		},
		{
			name:      "http base named relative route with hash alternate option comma",
			line:      `News,clip.mp4#https://backup.test/live|User-Agent=Foo,Bar`,
			base:      httpBase,
			wantName:  "News",
			wantURL:   "https://playlist.example.test/clip.mp4",
			wantSubs:  []string{"https://backup.test/live"},
			wantSubUA: "Foo,Bar",
		},
		{
			name:      "scheme decoy with leading space after comma yields to real comma URL option boundary",
			line:      strings.Repeat("Tag,", 100) + `https://decoy.test?p=x, https://real.test/live?a=1,2|User-Agent=Foo,https://example.test/meta`,
			base:      httpBase,
			wantName:  strings.Repeat("Tag,", 100) + `https://decoy.test?p=x`,
			wantURL:   "https://real.test/live?a=1,2",
			wantAgent: "Foo,https://example.test/meta",
		},
		{
			name:      "file base relative dot label before real comma URL option boundary",
			line:      strings.Repeat("Tag,", 100) + `CCTV 1.0,https://example.test/live?a=1,2|User-Agent=Foo,Bar`,
			base:      fileBase,
			wantName:  strings.Repeat("Tag,", 100) + `CCTV 1.0`,
			wantURL:   "https://example.test/live?a=1,2",
			wantAgent: "Foo,Bar",
		},
		{
			name:     "comma-heavy prefix with relative slash label before hash alternate and option pipe",
			line:     strings.Repeat("Tag,", 100) + `CCTV/1,HD#https://backup.test/live|User-Agent=Foo,https://example.test/live.m3u8`,
			base:     httpBase,
			wantName: strings.Repeat("Tag,", 100) + `CCTV/1,HD#https://backup.test/live|User-Agent=Foo`,
			wantURL:  "https://example.test/live.m3u8",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseBytesWithBase([]byte(tc.line+"\n"), tc.base)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.line, err)
			}
			if len(res.Channels) != 1 {
				t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
			}
			ch := res.Channels[0]
			if ch.Name() != tc.wantName || ch.URL() != tc.wantURL || ch[model.KeyHTTPUserAgent] != tc.wantAgent {
				t.Fatalf("got name=%q url=%q ua=%q, want name=%q url=%q ua=%q",
					ch.Name(), ch.URL(), ch[model.KeyHTTPUserAgent],
					tc.wantName, tc.wantURL, tc.wantAgent)
			}
			subs := ch.SubChannels()
			if len(subs) != len(tc.wantSubs) {
				t.Fatalf("got %d subchannels %+v, want %d", len(subs), subs, len(tc.wantSubs))
			}
			for i, wantSub := range tc.wantSubs {
				if subs[i].URL() != wantSub || subs[i][model.KeyHTTPUserAgent] != tc.wantSubUA {
					t.Fatalf("sub[%d] = url=%q ua=%q, want url=%q ua=%q",
						i, subs[i].URL(), subs[i][model.KeyHTTPUserAgent], wantSub, tc.wantSubUA)
				}
			}
		})
	}

	t.Run("existing comma-bearing local files with option commas still resolve", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		base, ok := model.LocalFileURL(filepath.ToSlash(filepath.Join(dir, "playlist.txt")), nil)
		if !ok {
			t.Fatal("build file base")
		}
		if err := os.MkdirAll(filepath.Join(dir, "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{"a,b.mp4", filepath.Join("dir", "a,b")} {
			if err := os.WriteFile(filepath.Join(dir, rel), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		for _, tc := range []struct {
			name      string
			line      string
			wantRel   string
			wantAgent string
		}{
			{
				name:      "extension on trailing segment",
				line:      "News,a,b.mp4|User-Agent=Foo,Bar",
				wantRel:   "a,b.mp4",
				wantAgent: "Foo,Bar",
			},
			{
				name:      "extension on trailing segment with URL-like option comma",
				line:      "News,a,b.mp4|User-Agent=Foo,https://example.test/meta",
				wantRel:   "a,b.mp4",
				wantAgent: "Foo,https://example.test/meta",
			},
			{
				name:      "slash on leading segment only",
				line:      "News,dir/a,b|User-Agent=Foo,Bar",
				wantRel:   "dir/a,b",
				wantAgent: "Foo,Bar",
			},
			{
				name:      "slash on leading segment only with URL-like option comma",
				line:      "News,dir/a,b|User-Agent=Foo,https://example.test/meta",
				wantRel:   "dir/a,b",
				wantAgent: "Foo,https://example.test/meta",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wantURL, ok := model.LocalFileURL(tc.wantRel, base)
				if !ok {
					t.Fatalf("resolve %q", tc.wantRel)
				}
				res, err := ParseBytesWithBase([]byte(tc.line+"\n"), base)
				if err != nil {
					t.Fatalf("parse %q: %v", tc.line, err)
				}
				if len(res.Channels) != 1 {
					t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
				}
				ch := res.Channels[0]
				if ch.Name() != "News" || ch.URL() != wantURL.String() || ch[model.KeyHTTPUserAgent] != tc.wantAgent {
					t.Fatalf("got name=%q url=%q ua=%q, want name=%q url=%q ua=%q",
						ch.Name(), ch.URL(), ch[model.KeyHTTPUserAgent],
						"News", wantURL.String(), tc.wantAgent)
				}
			})
		}
	})
}

func TestReview7LegacyEPGExtensionlessRelativePathSplit(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{"guides/main, guides/extra.xml", []string{"guides/main", "guides/extra.xml"}},
		{"guides/main ,guides/extra.xml", []string{"guides/main", "guides/extra.xml"}},
		{"guides/main,\tguide/", []string{"guides/main", "guide/"}},
		{"guides/main, extra.xml?token=1", []string{"guides/main", "extra.xml?token=1"}},
		{"guides/main,", []string{"guides/main"}},
		{"guides/a,b.xml", []string{"guides/a,b.xml"}},
		{"guides/main, words", []string{"guides/main, words"}},
		{"not a path/main, guides/extra.xml", []string{"not a path/main, guides/extra.xml"}},
	} {
		if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
			t.Errorf("%q split as %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestReview7TXTQuotedNativePathPreservesPercent(t *testing.T) {
	base, err := url.Parse("file:///tmp/playlist.txt")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		line      string
		wantName  string
		wantPath  string
		wantAgent string
	}{
		{
			name:     "percent-encoded comma stays literal",
			line:     `News,"clips/a%2Cb.mp4"`,
			wantName: "News",
			wantPath: "/tmp/clips/a%2Cb.mp4",
		},
		{
			name:      "literal percent-25 with options stays literal",
			line:      `News,"clips/100%25.mp4"|User-Agent=Custom/1.0`,
			wantName:  "News",
			wantPath:  "/tmp/clips/100%25.mp4",
			wantAgent: "Custom/1.0",
		},
		{
			name:     "leading percent-2F stays relative and eligible",
			line:     `News,"%2Fetc/clip.mp4"`,
			wantName: "News",
			wantPath: "/tmp/%2Fetc/clip.mp4",
		},
		{
			name:     "comma-heavy prefix uses same eligibility as route resolution",
			line:     strings.Repeat("Tag,", 100) + `"%2Fetc/a%2Cb.mp4"`,
			wantName: strings.TrimSuffix(strings.Repeat("Tag,", 100), ","),
			wantPath: "/tmp/%2Fetc/a%2Cb.mp4",
		},
		{
			name:     "explicit file URI still decodes URI escapes",
			line:     `News,"file:///tmp/clips/a%2Cb.mp4"`,
			wantName: "News",
			wantPath: "/tmp/clips/a,b.mp4",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseBytesWithBase([]byte(tc.line+"\n"), base)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.line, err)
			}
			if len(res.Channels) != 1 {
				t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
			}
			ch := res.Channels[0]
			if ch.Name() != tc.wantName || ch[model.KeyHTTPUserAgent] != tc.wantAgent {
				t.Fatalf("got name=%q ua=%q, want name=%q ua=%q",
					ch.Name(), ch[model.KeyHTTPUserAgent], tc.wantName, tc.wantAgent)
			}
			parsed, err := url.Parse(ch.URL())
			if err != nil {
				t.Fatalf("parse channel URL %q: %v", ch.URL(), err)
			}
			if parsed.Scheme != "file" || parsed.Path != tc.wantPath {
				t.Fatalf("resolved URL = %q (path %q), want file path %q", ch.URL(), parsed.Path, tc.wantPath)
			}
		})
	}
}

func TestReview7LegacyEPGPreservesUNCBackslashes(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{`\\server\share\guide.xml`, []string{`\\server\share\guide.xml`}},
		{` \\server\share\guide.xml`, []string{`\\server\share\guide.xml`}},
		{`\\server1\share\a.xml, \\server2\share\b.xml`, []string{`\\server1\share\a.xml`, `\\server2\share\b.xml`}},
		{`\\server\share\a\,b.xml`, []string{`\\server\share\a,b.xml`}},
	} {
		if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
			t.Errorf("url-tvg %q parsed as %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Unmarked x-tvg-url alias must also preserve the leading UNC prefix.
	res, err := ParseString("#EXTM3U x-tvg-url=\"\\\\server\\share\\guide.xml\"\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n")
	if err != nil {
		t.Fatalf("parse x-tvg-url: %v", err)
	}
	if want := []string{`\\server\share\guide.xml`}; !slices.Equal(res.URLTvgs, want) {
		t.Fatalf("x-tvg-url parsed as %q, want %q", res.URLTvgs, want)
	}

	// Marked exports keep full backslash decoding so both UNC ("\\...") and
	// single-leading-backslash ("\...") values round-trip faithfully.
	for _, want := range [][]string{
		{`\\server\share\guide.xml`},
		{`\server\share\guide.xml`},
		{`\\server\share\a,b.xml`, `\other\guide.xml`},
	} {
		exported := ExportM3U(&model.PlaylistResult{
			URLTvgs:  want,
			Channels: []model.Channel{{model.KeyName: "Ch1", model.KeyURL: "https://example.test/live.m3u8"}},
		})
		reparsed, err := ParseString(exported)
		if err != nil {
			t.Fatalf("reparse exported %q: %v", want, err)
		}
		if !slices.Equal(reparsed.URLTvgs, want) {
			t.Fatalf("marked export round-trip %q = %q", want, reparsed.URLTvgs)
		}
	}
}
