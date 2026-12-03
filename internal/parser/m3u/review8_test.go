package m3u

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func review8HTTPBase(t *testing.T) *url.URL {
	t.Helper()
	base, err := url.Parse("https://playlist.example.test/list.txt")
	if err != nil {
		t.Fatal(err)
	}
	return base
}

// TestReview8TXTTrailingRelativeStreamAfterPercentDecoy covers Review #8
// finding 1: the option scan validates the trailing relative route up to its
// option pipe, so the comma right before that route must still be tried even
// though an earlier field (with a bad percent escape) was the relative
// candidate reported by the comma scans.
func TestReview8TXTTrailingRelativeStreamAfterPercentDecoy(t *testing.T) {
	base := review8HTTPBase(t)
	const line = `News,clip%GG.m3u8?label,live.m3u8?token=1,2|User-Agent=Foo,Bar`

	res, err := ParseBytesWithBase([]byte(line+"\n"), base)
	if err != nil {
		t.Fatalf("parse %q: %v", line, err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	ch := res.Channels[0]
	const wantName = "News,clip%GG.m3u8?label"
	const wantURL = "https://playlist.example.test/live.m3u8?token=1,2"
	if ch.Name() != wantName || ch.URL() != wantURL || ch[model.KeyHTTPUserAgent] != "Foo,Bar" {
		t.Fatalf("got name=%q url=%q ua=%q, want name=%q url=%q ua=%q",
			ch.Name(), ch.URL(), ch[model.KeyHTTPUserAgent], wantName, wantURL, "Foo,Bar")
	}
}

// TestReview8TXTTrailingAbsoluteStreamAfterExhaustedProbes covers Review #8
// finding 1's second shape: enough scheme-shaped decoys exhaust the comma probe
// budget before the validated separator of a trailing absolute stream is
// reached, so that separator must be reserved by the option scan itself.
func TestReview8TXTTrailingAbsoluteStreamAfterExhaustedProbes(t *testing.T) {
	base := review8HTTPBase(t)
	prefix := "News,http://decoy.test/1," + strings.Repeat("http://bad host/x,", 80)
	const tail = "https://example.test/live.m3u8?token=1,2|User-Agent=Foo"
	line := prefix + tail

	res, err := ParseBytesWithBase([]byte(line+"\n"), base)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	ch := res.Channels[0]
	wantName := strings.TrimSuffix(prefix, ",")
	const wantURL = "https://example.test/live.m3u8?token=1,2"
	if ch.Name() != wantName || ch.URL() != wantURL || ch[model.KeyHTTPUserAgent] != "Foo" {
		t.Fatalf("got name=%q url=%q ua=%q, want name=%q url=%q ua=%q",
			ch.Name(), ch.URL(), ch[model.KeyHTTPUserAgent], wantName, wantURL, "Foo")
	}
}

// TestReview8TXTQueryParameterNeverHeaderBoundary covers Review #8 finding 2:
// the "&lang=en" query parameter of the later absolute stream must not turn the
// earlier "|City" into a player-option boundary.
func TestReview8TXTQueryParameterNeverHeaderBoundary(t *testing.T) {
	base := review8HTTPBase(t)
	const line = `News,CCTV/HD|City,https://example.test/live.m3u8?quality=hd&lang=en`

	res, err := ParseBytesWithBase([]byte(line+"\n"), base)
	if err != nil {
		t.Fatalf("parse %q: %v", line, err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
	}
	ch := res.Channels[0]
	const wantName = "News,CCTV/HD|City"
	const wantURL = "https://example.test/live.m3u8?quality=hd&lang=en"
	if ch.Name() != wantName || ch.URL() != wantURL {
		t.Fatalf("got name=%q url=%q, want name=%q url=%q", ch.Name(), ch.URL(), wantName, wantURL)
	}
	if hdr := ch[model.KeyHTTPHeader]; hdr != "" {
		t.Fatalf("query parameter leaked into headers: %q", hdr)
	}
}

// TestReview8TXTHeaderOptionsStayInTail is the positive control for finding 2:
// ampersand-separated options that stay within the same option tail must keep
// establishing the pipe boundary.
func TestReview8TXTHeaderOptionsStayInTail(t *testing.T) {
	base := review8HTTPBase(t)
	const wantURL = "https://example.test/live.m3u8"
	for _, tc := range []struct {
		name, line, wantUA, wantReferer, wantHeader string
	}{
		{
			name:        "user agent then referer",
			line:        `News,https://example.test/live.m3u8|User-Agent=Foo&Referer=Bar`,
			wantUA:      "Foo",
			wantReferer: "Bar",
		},
		{
			name:       "unknown option then user agent",
			line:       `News,https://example.test/live.m3u8|x=1&User-Agent=Foo`,
			wantUA:     "Foo",
			wantHeader: "x: 1",
		},
		{
			name:       "capitalized unknown option then user agent",
			line:       `News,https://example.test/live.m3u8|Unknown=1&User-Agent=Foo`,
			wantUA:     "Foo",
			wantHeader: "Unknown: 1",
		},
		{
			name:        "comma inside option value before ampersand option",
			line:        `News,https://example.test/live.m3u8|Referer=a,b&User-Agent=Foo`,
			wantUA:      "Foo",
			wantReferer: "a,b",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseBytesWithBase([]byte(tc.line+"\n"), base)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.line, err)
			}
			if len(res.Channels) != 1 {
				t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
			}
			ch := res.Channels[0]
			if ch.Name() != "News" || ch.URL() != wantURL {
				t.Fatalf("got name=%q url=%q, want name=%q url=%q", ch.Name(), ch.URL(), "News", wantURL)
			}
			if got := ch[model.KeyHTTPUserAgent]; got != tc.wantUA {
				t.Fatalf("user agent = %q, want %q", got, tc.wantUA)
			}
			if got := ch[model.KeyHTTPReferrer]; got != tc.wantReferer {
				t.Fatalf("referrer = %q, want %q", got, tc.wantReferer)
			}
			if got := ch[model.KeyHTTPHeader]; got != tc.wantHeader {
				t.Fatalf("headers = %q, want %q", got, tc.wantHeader)
			}
		})
	}
}

// TestReview8LegacyEPGNativePathSeparators covers Review #8 finding 3: spaced
// commas before absolute native paths, and after extensionless native paths
// with literal percent bytes, separate guide entries instead of merging.
func TestReview8LegacyEPGNativePathSeparators(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "posix absolute path after spaced comma",
			raw:  "guides/main, /tmp/guides/extra",
			want: []string{"guides/main", "/tmp/guides/extra"},
		},
		{
			name: "windows drive path after spaced comma",
			raw:  `guides/main, C:\guides\extra`,
			want: []string{"guides/main", `C:\guides\extra`},
		},
		{
			name: "unc path after spaced comma",
			raw:  `guides/main, \\server\share\extra`,
			want: []string{"guides/main", `\\server\share\extra`},
		},
		{
			name: "literal percent in extensionless relative path",
			raw:  "guides/100%/main, guides/extra.xml",
			want: []string{"guides/100%/main", "guides/extra.xml"},
		},
		{
			name: "non-reference word stays merged",
			raw:  "guides/main, words",
			want: []string{"guides/main, words"},
		},
		{
			name: "unspaced comma stays merged",
			raw:  "guides/a,b.xml",
			want: []string{"guides/a,b.xml"},
		},
		{
			name: "non-path left side stays merged",
			raw:  "not a path/main, guides/extra.xml",
			want: []string{"not a path/main, guides/extra.xml"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
				t.Fatalf("url-tvg %q parsed as %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
