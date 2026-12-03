package m3u

import (
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

func review10HTTPBase(t *testing.T) *url.URL {
	t.Helper()
	base, err := url.Parse("https://playlist.example.test/list.txt")
	if err != nil {
		t.Fatal(err)
	}
	return base
}

func parseReview10Line(t *testing.T, line string) model.Channel {
	t.Helper()
	res, err := ParseBytesWithBase([]byte(line+"\n"), review10HTTPBase(t))
	if err != nil {
		t.Fatalf("parse %q: %v", line, err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("parsed %d channels for %q: %+v", len(res.Channels), line, res.Channels)
	}
	return res.Channels[0]
}

func assertReview10NoHeaderLeak(t *testing.T, ch model.Channel) {
	t.Helper()
	for _, key := range []string{model.KeyHTTPHeader, model.KeyHTTPUserAgent, model.KeyHTTPReferrer} {
		if got := ch[key]; got != "" {
			t.Fatalf("query parameter leaked into %s: %q", key, got)
		}
	}
}

// TestReview10TXTLeadingWhitespaceQueryOwnership covers Review #10 finding 1:
// a space after the separating comma must not hide that a later candidate
// stream owns the "&lang=en" option. The pipe in "CCTV/HD|City" stays inside
// the channel name and the comma inside the stream query stays in the URL.
func TestReview10TXTLeadingWhitespaceQueryOwnership(t *testing.T) {
	const line = `News,CCTV/HD|City, https://example.test/live.m3u8?quality=hd,sd&lang=en`
	ch := parseReview10Line(t, line)
	if want := "News,CCTV/HD|City"; ch.Name() != want {
		t.Fatalf("channel name = %q, want %q", ch.Name(), want)
	}
	if want := "https://example.test/live.m3u8?quality=hd,sd&lang=en"; ch.URL() != want {
		t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
	}
	assertReview10NoHeaderLeak(t, ch)
}

// TestReview10TXTOptionBoundaryRequiresQueryEvidence covers Review #10 finding
// 2: a comma followed by a bare URL inside an option value must not turn the
// following "&User-Agent=Foo" into a later candidate's query parameter. The
// Referer keeps its comma-separated value and the option tail stays intact.
func TestReview10TXTOptionBoundaryRequiresQueryEvidence(t *testing.T) {
	const line = `News,https://example.test/live.m3u8|Referer=https://ref.example.test/r,https://ref.example.test/s&User-Agent=Foo`
	ch := parseReview10Line(t, line)
	if want := "https://example.test/live.m3u8"; ch.URL() != want {
		t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
	}
	if want := "https://ref.example.test/r,https://ref.example.test/s"; ch[model.KeyHTTPReferrer] != want {
		t.Fatalf("referrer = %q, want %q", ch[model.KeyHTTPReferrer], want)
	}
	if want := "Foo"; ch[model.KeyHTTPUserAgent] != want {
		t.Fatalf("user agent = %q, want %q", ch[model.KeyHTTPUserAgent], want)
	}
	if got := ch[model.KeyHTTPHeader]; got != "" {
		t.Fatalf("headers = %q, want none", got)
	}

	// Positive control: the later candidate really starts a query before the
	// ampersand, so it still owns that option and the pipe is not a boundary.
	const owned = `News,https://example.test/live.m3u8|Referer=https://ref.example.test/r,https://ref.example.test/s?token=1&User-Agent=Foo`
	ch = parseReview10Line(t, owned)
	if want := "https://ref.example.test/s?token=1&User-Agent=Foo"; ch.URL() != want {
		t.Fatalf("query-owning control URL = %q, want %q", ch.URL(), want)
	}
}

// TestReview10TXTOptionScanBoundedTime covers Review #10 finding 3: rejected
// pipes must clear their fallback state and quoted tails must reuse one
// precomputed ownership boundary, so crafted lines scan in linear time instead
// of rescanning the growing suffix once per pipe or quote.
func TestReview10TXTOptionScanBoundedTime(t *testing.T) {
	base := review10HTTPBase(t)

	pipes := "News,https://a.test/x?q=1," + strings.Repeat("|junk,", 20_000) +
		"https://example.test/live.m3u8"
	if len(pipes) >= maxPlaylistLineBytes {
		t.Fatalf("rejected-pipe line is %d bytes, want below the %d-byte line cap", len(pipes), maxPlaylistLineBytes)
	}
	start := time.Now()
	limit, comma := playlistTXTOptionLimit(pipes, base)
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("rejected-pipe option scan took %v, want linear time", elapsed)
	}
	if limit <= 0 || limit > len(pipes) || comma < 0 || pipes[comma] != ',' ||
		!strings.HasPrefix(pipes[comma+1:], "https://example.test/live.m3u8") {
		t.Fatalf("rejected-pipe scan = limit %d comma %d, want the trailing stream separator", limit, comma)
	}

	var quoted strings.Builder
	quoted.WriteString("News,")
	for range 4_000 {
		quoted.WriteString(`"https://a.test/live.m3u8"|x=1,https://later.test/live.m3u8?q=1&User-Agent=Foo,`)
	}
	quoted.WriteString("https://real.test/live.m3u8")
	line := quoted.String()
	if len(line) >= maxPlaylistLineBytes {
		t.Fatalf("quoted-tail line is %d bytes, want below the %d-byte line cap", len(line), maxPlaylistLineBytes)
	}
	start = time.Now()
	limit, comma = playlistTXTOptionLimit(line, base)
	elapsed = time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("quoted-tail option scan took %v, want linear time", elapsed)
	}
	if limit != len(line) || comma < 0 || line[comma] != ',' {
		t.Fatalf("quoted-tail scan = limit %d comma %d, want end of line %d and a separator", limit, comma, len(line))
	}
	start = time.Now()
	preferred, last := namedPlaylistCommas(line, base, -1, len(line))
	elapsed = time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("quoted-tail named scan took %v, want linear time", elapsed)
	}
	if preferred < 0 || last < 0 {
		t.Fatalf("quoted-tail named scan = preferred %d last %d, want a separator", preferred, last)
	}
}

// TestReview10TXTQueryRouteKeepsSeparatorAfterDecoys covers Review #10 finding
// 4: when decoys exhaust the probe budget, the fallback must reserve the comma
// at the start of the validated query-bearing route, not the comma inside that
// route's query.
func TestReview10TXTQueryRouteKeepsSeparatorAfterDecoys(t *testing.T) {
	const decoys = 80
	prefix := "News," + strings.Repeat("https://decoy.test,", decoys)
	line := prefix + `https://example.test/live.m3u8?next=1,https://nested.test/live.m3u8&lang=en`
	ch := parseReview10Line(t, line)
	if want := strings.TrimSuffix(prefix, ","); ch.Name() != want {
		t.Fatalf("channel name = %q, want the decoy prefix", ch.Name())
	}
	if want := "https://example.test/live.m3u8?next=1,https://nested.test/live.m3u8&lang=en"; ch.URL() != want {
		t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
	}
	assertReview10NoHeaderLeak(t, ch)
}

// TestReview10LegacyEPGUnspacedNativeFragment covers Review #10 finding 5: the
// legacy EPG whitespace rule applies to absolute native path fragments before
// the guide-extension and trailing-slash checks, so an unspaced continuation
// such as "/west.xml" or "/west/" stays inside the current guide URL. Spaced
// commas still split native paths, and unspaced relative references still
// split like ordinary guide documents.
func TestReview10LegacyEPGUnspacedNativeFragment(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "posix fragment with guide extension",
			raw:  "https://guide.test/epg?region=east,/west.xml",
			want: []string{"https://guide.test/epg?region=east,/west.xml"},
		},
		{
			name: "posix fragment with compound guide extension",
			raw:  "https://guide.test/epg?region=east,/west.xml.gz",
			want: []string{"https://guide.test/epg?region=east,/west.xml.gz"},
		},
		{
			name: "posix fragment with trailing slash",
			raw:  "https://guide.test/epg?region=east,/west/",
			want: []string{"https://guide.test/epg?region=east,/west/"},
		},
		{
			name: "extensionless posix fragment stays merged",
			raw:  "https://guide.test/epg?region=east,/west",
			want: []string{"https://guide.test/epg?region=east,/west"},
		},
		{
			name: "windows drive fragment with guide extension",
			raw:  `https://guide.test/epg?region=east,C:\west.xml`,
			want: []string{`https://guide.test/epg?region=east,C:\west.xml`},
		},
		{
			name: "unc fragment with guide extension",
			raw:  `https://guide.test/epg?region=east,\\server\share\west.xml`,
			want: []string{`https://guide.test/epg?region=east,\server\share\west.xml`},
		},
		{
			name: "spaced comma still separates native path",
			raw:  "https://guide.test/epg?region=east, /west.xml",
			want: []string{"https://guide.test/epg?region=east", "/west.xml"},
		},
		{
			name: "unspaced relative guide reference still separates",
			raw:  "https://guide.test/epg?region=east,west.xml",
			want: []string{"https://guide.test/epg?region=east", "west.xml"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
				t.Fatalf("url-tvg %q parsed as %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
