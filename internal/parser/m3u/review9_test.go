package m3u

import (
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

func review9HTTPBase(t *testing.T) *url.URL {
	t.Helper()
	base, err := url.Parse("https://playlist.example.test/list.txt")
	if err != nil {
		t.Fatal(err)
	}
	return base
}

func parseReview9Line(t *testing.T, line string) model.Channel {
	t.Helper()
	res, err := ParseBytesWithBase([]byte(line+"\n"), review9HTTPBase(t))
	if err != nil {
		t.Fatalf("parse %q: %v", line, err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels for %q: %+v", len(res.Channels), line, res.Channels)
	}
	return res.Channels[0]
}

func assertReview9NoHeaderLeak(t *testing.T, ch model.Channel) {
	t.Helper()
	for _, key := range []string{model.KeyHTTPHeader, model.KeyHTTPUserAgent, model.KeyHTTPReferrer} {
		if got := ch[key]; got != "" {
			t.Fatalf("query parameter leaked into %s: %q", key, got)
		}
	}
}

// TestReview9TXTCommaQueryNeverHeaderBoundary covers Review #9 finding 1 Bug A:
// a comma inside the later stream's query string must stay inside that stream
// span, so the earlier "CCTV/HD|City" pipe is not an option boundary and the
// "lang=en" query parameter never becomes a request header.
func TestReview9TXTCommaQueryNeverHeaderBoundary(t *testing.T) {
	const line = `News,CCTV/HD|City,https://example.test/live.m3u8?quality=hd,sd&lang=en`
	ch := parseReview9Line(t, line)
	if ch.Name() != "News,CCTV/HD|City" {
		t.Fatalf("channel name = %q, want %q", ch.Name(), "News,CCTV/HD|City")
	}
	if want := "https://example.test/live.m3u8?quality=hd,sd&lang=en"; ch.URL() != want {
		t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
	}
	assertReview9NoHeaderLeak(t, ch)
}

// TestReview9TXTQuotedLabelNeverStream covers Review #9 finding 1 Bug B: the
// quoted label "CCTV/HD" must not be imported as the stream even when the later
// stream's query has no comma; its "lang=en" parameter belongs to that stream.
func TestReview9TXTQuotedLabelNeverStream(t *testing.T) {
	const line = `News,"CCTV/HD"|City,https://example.test/live.m3u8?quality=hd&lang=en`
	ch := parseReview9Line(t, line)
	if ch.Name() != `News,"CCTV/HD"|City` {
		t.Fatalf("channel name = %q, want %q", ch.Name(), `News,"CCTV/HD"|City`)
	}
	if want := "https://example.test/live.m3u8?quality=hd&lang=en"; ch.URL() != want {
		t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
	}
	assertReview9NoHeaderLeak(t, ch)
}

// TestReview9TXTQueryLabelNeverStream covers Review #9 finding 1 Bug C: a
// query-shaped label must not be imported as the stream during final route
// parsing; the later absolute stream keeps its query intact.
func TestReview9TXTQueryLabelNeverStream(t *testing.T) {
	const line = `News,clip.m3u8?label|City,https://example.test/live.m3u8?quality=hd&lang=en`
	ch := parseReview9Line(t, line)
	if ch.Name() != "News,clip.m3u8?label|City" {
		t.Fatalf("channel name = %q, want %q", ch.Name(), "News,clip.m3u8?label|City")
	}
	if want := "https://example.test/live.m3u8?quality=hd&lang=en"; ch.URL() != want {
		t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
	}
	assertReview9NoHeaderLeak(t, ch)
}

// TestReview9TXTHeaderOptionsStayPositive is the positive control for finding
// 1: legitimate ampersand-separated options after the stream's own pipe and
// comma-carrying option values must still import as headers.
func TestReview9TXTHeaderOptionsStayPositive(t *testing.T) {
	for _, tc := range []struct {
		name        string
		line        string
		wantURL     string
		wantUA      string
		wantReferer string
		wantHeader  string
	}{
		{
			name:        "ampersand options after stream",
			line:        `News,https://example.test/live.m3u8|User-Agent=Foo&Referer=Bar`,
			wantURL:     "https://example.test/live.m3u8",
			wantUA:      "Foo",
			wantReferer: "Bar",
		},
		{
			name:    "comma inside option value",
			line:    `News,https://example.test/live.m3u8|Referer=a,b&User-Agent=Foo`,
			wantURL: "https://example.test/live.m3u8",
			wantUA:  "Foo", wantReferer: "a,b",
		},
		{
			name:       "query comma then option",
			line:       `News,https://example.test/live.m3u8?quality=hd,sd&lang=en|User-Agent=Foo`,
			wantURL:    "https://example.test/live.m3u8?quality=hd,sd&lang=en",
			wantUA:     "Foo",
			wantHeader: "",
		},
		{
			name:        "comma-separated header values are not stream references",
			line:        `News,https://example.test/live.m3u8|Referer=Foo,Bar&User-Agent=Baz`,
			wantURL:     "https://example.test/live.m3u8",
			wantUA:      "Baz",
			wantReferer: "Foo,Bar",
			wantHeader:  "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := parseReview9Line(t, tc.line)
			if ch.URL() != tc.wantURL {
				t.Fatalf("stream URL = %q, want %q", ch.URL(), tc.wantURL)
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

// TestReview9TXTTrailingStreamAfterDecoyProbes covers Review #9 finding 2 Bug A:
// the first decoy candidate stays active until the pipe, its combined span
// fails validation, and the real separator before the trailing stream must be
// retained as a bounded fallback so the route is still imported after the probe
// budget is exhausted.
func TestReview9TXTTrailingStreamAfterDecoyProbes(t *testing.T) {
	const decoys = 80
	prefix := "News," + strings.Repeat("https://decoy.test,", decoys)
	const tail = "https://example.test/live.m3u8?token=1,2|User-Agent=Foo"
	line := prefix + tail

	ch := parseReview9Line(t, line)
	wantName := strings.TrimSuffix(prefix, ",")
	if ch.Name() != wantName {
		t.Fatalf("channel name = %q, want the decoy prefix", ch.Name())
	}
	if want := "https://example.test/live.m3u8?token=1,2"; ch.URL() != want {
		t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
	}
	if got := ch[model.KeyHTTPUserAgent]; got != "Foo" {
		t.Fatalf("user agent = %q, want %q", got, "Foo")
	}
}

// TestReview9TXTTrailingStreamWithoutOptionPipe covers Review #9 finding 2 Bug B:
// a line without any option pipe must still reserve the separator before a
// trailing relative route whose query carries commas.
func TestReview9TXTTrailingStreamWithoutOptionPipe(t *testing.T) {
	const line = `News,clip%GG.m3u8?label,live.m3u8?token=1,2`
	ch := parseReview9Line(t, line)
	if ch.Name() != "News,clip%GG.m3u8?label" {
		t.Fatalf("channel name = %q, want %q", ch.Name(), "News,clip%GG.m3u8?label")
	}
	if want := "https://playlist.example.test/live.m3u8?token=1,2"; ch.URL() != want {
		t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
	}
}

// TestReview9TXTOptionScanLinearScaling pins the comma/pipe-heavy scan to a
// single linear pass: the fallback candidate and the reserved separator must not
// rescan the growing prefix for every decoy.
func TestReview9TXTOptionScanLinearScaling(t *testing.T) {
	base := review9HTTPBase(t)

	withPipe := "News," + strings.Repeat("https://decoy.test,", 3000) +
		"https://example.test/live.m3u8?token=1,2|User-Agent=Foo"
	start := time.Now()
	limit, comma := playlistTXTOptionLimit(withPipe, base)
	elapsed := time.Since(start)
	if limit <= 0 || limit >= len(withPipe) || withPipe[limit] != '|' {
		t.Fatalf("option limit = %d, want the pipe index", limit)
	}
	if comma < 0 || withPipe[comma] != ',' ||
		!strings.HasPrefix(withPipe[comma+1:], "https://example.test/live.m3u8?token=1,2") {
		t.Fatalf("route comma = %d, want the separator before the trailing stream", comma)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("comma-heavy option scan took %v, want linear time", elapsed)
	}

	withoutPipe := "News," + strings.Repeat("clip%GG.m3u8?label,", 3000) + "live.m3u8?token=1,2"
	start = time.Now()
	limit, comma = playlistTXTOptionLimit(withoutPipe, base)
	elapsed = time.Since(start)
	if limit != len(withoutPipe) {
		t.Fatalf("option limit = %d, want end of line %d", limit, len(withoutPipe))
	}
	if comma < 0 || withoutPipe[comma] != ',' ||
		!strings.HasPrefix(withoutPipe[comma+1:], "live.m3u8?token=1,2") {
		t.Fatalf("route comma = %d, want the separator before the trailing route", comma)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("comma-heavy no-pipe scan took %v, want linear time", elapsed)
	}
}

// TestReview9LegacyEPGUnspacedNativeContinuation covers Review #9 finding 3:
// slash-prefixed continuations after an unspaced comma stay inside the current
// guide URL, while spaced commas still separate native absolute paths.
func TestReview9LegacyEPGUnspacedNativeContinuation(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "query continuation after unspaced comma",
			raw:  "https://guide.test/epg?region=east,/west",
			want: []string{"https://guide.test/epg?region=east,/west"},
		},
		{
			name: "guide document continuation after unspaced comma",
			raw:  "https://guide.test/a.xml,/suffix",
			want: []string{"https://guide.test/a.xml,/suffix"},
		},
		{
			name: "spaced native path still splits",
			raw:  "guides/main, /tmp/guides/extra",
			want: []string{"guides/main", "/tmp/guides/extra"},
		},
		{
			name: "spaced windows drive path still splits",
			raw:  `guides/main, C:\guides\extra`,
			want: []string{"guides/main", `C:\guides\extra`},
		},
		{
			name: "spaced unc path still splits",
			raw:  `guides/main, \\server\share\extra`,
			want: []string{"guides/main", `\\server\share\extra`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
				t.Fatalf("url-tvg %q parsed as %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
