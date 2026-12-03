package m3u

import (
	"slices"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

// TestReview12NamedTXTAlternateKeepsExplicitOptions covers Review #12 finding
// 1: the named-TXT comma-ownership heuristic applies only to the candidate
// primary span. A '#' alternate is an explicit route, so its pipe always starts
// its own option tail even when an option value holds a comma followed by a
// query-bearing URL.
func TestReview12NamedTXTAlternateKeepsExplicitOptions(t *testing.T) {
	const (
		line        = `N,https://s.test/p#https://b.test/p|Referer=https://r.test/p,https://q.test/p?k=v&User-Agent=Foo`
		wantPrimary = `https://s.test/p`
		wantAlt     = `https://b.test/p`
		wantReferer = `https://r.test/p,https://q.test/p?k=v`
	)

	res, err := ParseBytesWithBase([]byte(line+"\n"), review10HTTPBase(t))
	if err != nil {
		t.Fatalf("parse %q: %v", line, err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	ch := res.Channels[0]
	if ch.Name() != "N" || ch.URL() != wantPrimary {
		t.Fatalf("primary = name %q url %q, want name %q url %q", ch.Name(), ch.URL(), "N", wantPrimary)
	}
	subs := ch.SubChannels()
	if len(subs) != 1 {
		t.Fatalf("alternates = %+v, want the single alternate %q", subs, wantAlt)
	}
	alt := subs[0]
	if alt.URL() != wantAlt || alt[model.KeyHTTPReferrer] != wantReferer ||
		alt[model.KeyHTTPUserAgent] != "Foo" || alt[model.KeyHTTPHeader] != "" {
		t.Fatalf("alternate = url %q referrer %q user agent %q headers %q, want %q %q %q and no headers",
			alt.URL(), alt[model.KeyHTTPReferrer], alt[model.KeyHTTPUserAgent], alt[model.KeyHTTPHeader],
			wantAlt, wantReferer, "Foo")
	}
}

// TestReview12TXTPrimarySeparatorSurvivesAlternates covers Review #12 finding
// 2: after decoys spend the named scan's probe budget, the validated primary's
// separator is preserved once across alternate spans and returned both at an
// alternate's option boundary and when a malformed final alternate leaves no
// candidate.
func TestReview12TXTPrimarySeparatorSurvivesAlternates(t *testing.T) {
	const primary = `https://s.test/p?x=1,https://n.test/p`
	prefix := "N," + strings.Repeat("https://d.test,", 63)
	base := review10HTTPBase(t)

	for _, tc := range []struct {
		name   string
		suffix string
	}{
		{name: "alternate option pipe", suffix: `#https://b.test/p|User-Agent=Foo`},
		{name: "malformed final alternate", suffix: `#https://b.test/p#https://`},
		{name: "later alternate query candidate", suffix: `#https://b.test/p,https://q.test/p?x=1#https://z.test/p`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := prefix + primary + tc.suffix

			// The option scan must reserve the comma that introduces the
			// validated query-bearing primary, never a later alternate's.
			limit, comma := playlistTXTOptionLimit(line, base)
			if limit <= 0 || limit > len(line) || comma < 0 || line[comma] != ',' ||
				!strings.HasPrefix(line[comma+1:], primary) {
				t.Fatalf("option scan = limit %d comma %d, want the separator before %q", limit, comma, primary)
			}

			res, err := ParseBytesWithBase([]byte(line+"\n"), base)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			if len(res.Channels) != 1 {
				t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
			}
			ch := res.Channels[0]
			if ch.URL() != primary {
				t.Fatalf("primary = %q, want %q", ch.URL(), primary)
			}
			if want := strings.TrimSuffix(prefix, ","); ch.Name() != want {
				t.Fatalf("channel name = %q, want the decoy prefix %q", ch.Name(), want)
			}
		})
	}
}

// TestReview12TXTPrimarySeparatorScanLinearScaling keeps the preserved
// separator scan linear across disjoint alternate spans: neither the crossing
// assignment nor the malformed-tail fallback may rescan earlier spans.
func TestReview12TXTPrimarySeparatorScanLinearScaling(t *testing.T) {
	const primary = `https://s.test/p?x=1,https://n.test/p`
	line := "News," + strings.Repeat("https://decoy.test,", 80) + primary +
		strings.Repeat(`#https://alt.test/p?q=1,https://nested.test/p`, 4_000) + `#https://`
	if len(line) >= maxPlaylistLineBytes {
		t.Fatalf("alternate-span line is %d bytes, want below the %d-byte line cap", len(line), maxPlaylistLineBytes)
	}

	start := time.Now()
	limit, comma := playlistTXTOptionLimit(line, review10HTTPBase(t))
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("alternate-span option scan took %v, want linear time", elapsed)
	}
	if limit != len(line) || comma < 0 || line[comma] != ',' ||
		!strings.HasPrefix(line[comma+1:], primary) {
		t.Fatalf("alternate-span scan = limit %d comma %d, want end of line %d and the primary separator", limit, comma, len(line))
	}
}

// parseXTvgURLHeader parses one x-tvg-url alias value through the public
// parser, mirroring parseURLTvgHeader.
func parseXTvgURLHeader(t *testing.T, value string) []string {
	t.Helper()
	res, err := ParseString(`#EXTM3U x-tvg-url="` + value + "\"\n#EXTINF:-1,Ch\nhttps://example.test/live.m3u8\n")
	if err != nil {
		t.Fatalf("parse x-tvg-url %q: %v", value, err)
	}
	return res.URLTvgs
}

// TestReview12LegacyEPGSpacedNativePathList covers Review #12 finding 3: an
// unspaced EPG list still splits absolute native paths whose document names
// contain internal spaces. Both header aliases and both path syntaxes must
// agree, while the query/fragment ownership guard keeps slash continuations
// merged.
func TestReview12LegacyEPGSpacedNativePathList(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "posix spaced path pair",
			raw:  "/TV Guides/east.xml,/TV Guides/west.xml",
			want: []string{"/TV Guides/east.xml", "/TV Guides/west.xml"},
		},
		{
			name: "windows spaced path pair",
			raw:  `C:\Program Files\east.xml,C:\Program Files\west.xml`,
			want: []string{`C:\Program Files\east.xml`, `C:\Program Files\west.xml`},
		},
		{
			name: "query-owned spaced continuation stays merged",
			raw:  "https://guide.test/epg?region=east,/TV Guides/west.xml",
			want: []string{"https://guide.test/epg?region=east,/TV Guides/west.xml"},
		},
		{
			name: "fragment-owned spaced continuation stays merged",
			raw:  "https://guide.test/epg#region=east,/TV Guides/west.xml",
			want: []string{"https://guide.test/epg#region=east,/TV Guides/west.xml"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, parse := range []struct {
				alias string
				fn    func(*testing.T, string) []string
			}{
				{alias: "url-tvg", fn: parseURLTvgHeader},
				{alias: "x-tvg-url", fn: parseXTvgURLHeader},
			} {
				if got := parse.fn(t, tc.raw); !slices.Equal(got, tc.want) {
					t.Fatalf("%s %q parsed as %q, want %q", parse.alias, tc.raw, got, tc.want)
				}
			}
		})
	}
}

// TestReview12LegacyEPGWhitespaceBeforeComma covers Review #12 finding 4:
// whitespace immediately before a list comma marks the delimiter exactly like
// whitespace after it, so an extensionless relative guide followed by an
// absolute native path splits in both header aliases.
func TestReview12LegacyEPGWhitespaceBeforeComma(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "space before comma", raw: "guides/main ,/tmp/guides/extra"},
		{name: "tab before comma", raw: "guides/main\t,/tmp/guides/extra"},
		{name: "space around comma", raw: "guides/main , /tmp/guides/extra"},
		{name: "control space after comma", raw: "guides/main, /tmp/guides/extra"},
	} {
		want := []string{"guides/main", "/tmp/guides/extra"}
		t.Run(tc.name, func(t *testing.T) {
			for _, parse := range []struct {
				alias string
				fn    func(*testing.T, string) []string
			}{
				{alias: "url-tvg", fn: parseURLTvgHeader},
				{alias: "x-tvg-url", fn: parseXTvgURLHeader},
			} {
				if got := parse.fn(t, tc.raw); !slices.Equal(got, want) {
					t.Fatalf("%s %q parsed as %q, want %q", parse.alias, tc.raw, got, want)
				}
			}
		})
	}
}
