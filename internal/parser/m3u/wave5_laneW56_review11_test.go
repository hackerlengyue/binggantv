package m3u

import (
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func review11ParseLine(t *testing.T, line string) model.Channel {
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

// TestReview11ExplicitRouteKeepsOptionBoundary covers Review #11 finding 1: an
// explicit route (an M3U URI line or a bare unnamed TXT line) carries its
// option tail after the pipe, even when an option value holds a comma followed
// by a URL-shaped reference with a query. The TXT channel-name separator
// heuristic must not reject either line.
func TestReview11ExplicitRouteKeepsOptionBoundary(t *testing.T) {
	const (
		route        = `https://stream.test/live.m3u8|Referer=https://ref.test/r,https://ref.test/s?tab=one&User-Agent=Foo`
		wantReferrer = `https://ref.test/r,https://ref.test/s?tab=one`
	)

	assertRoute := func(t *testing.T, ch model.Channel, wantName string) {
		t.Helper()
		if ch.Name() != wantName {
			t.Fatalf("channel name = %q, want %q", ch.Name(), wantName)
		}
		if want := "https://stream.test/live.m3u8"; ch.URL() != want {
			t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
		}
		if want := wantReferrer; ch[model.KeyHTTPReferrer] != want {
			t.Fatalf("referrer = %q, want %q", ch[model.KeyHTTPReferrer], want)
		}
		if want := "Foo"; ch[model.KeyHTTPUserAgent] != want {
			t.Fatalf("user agent = %q, want %q", ch[model.KeyHTTPUserAgent], want)
		}
		if got := ch[model.KeyHTTPHeader]; got != "" {
			t.Fatalf("headers = %q, want none", got)
		}
	}

	t.Run("M3U URI line", func(t *testing.T) {
		res, err := ParseString("#EXTM3U\n#EXTINF:-1,News\n" + route + "\n")
		if err != nil {
			t.Fatalf("parse M3U route line: %v", err)
		}
		if len(res.Channels) != 1 {
			t.Fatalf("parsed %d channels: %+v", len(res.Channels), res.Channels)
		}
		assertRoute(t, res.Channels[0], "News")
	})

	t.Run("bare TXT route line", func(t *testing.T) {
		assertRoute(t, review11ParseLine(t, route), model.DefaultUntitledChannel)
	})
}

// TestReview11FragmentQuestionIsNotQueryEvidence covers Review #11 finding 2:
// a '?' inside a fragment is fragment text, so the later comma-separated
// reference must not be treated as owning the pipe's ampersand options. The
// stream keeps its headers; a real query before the fragment still owns the
// comma.
func TestReview11FragmentQuestionIsNotQueryEvidence(t *testing.T) {
	const line = `News,https://stream.test/live.m3u8|Referer=https://ref.test/r,https://ref.test/s#chapter?tab=one&User-Agent=Foo`
	ch := review11ParseLine(t, line)
	if want := "https://stream.test/live.m3u8"; ch.URL() != want {
		t.Fatalf("stream URL = %q, want %q", ch.URL(), want)
	}
	if want := `https://ref.test/r,https://ref.test/s#chapter?tab=one`; ch[model.KeyHTTPReferrer] != want {
		t.Fatalf("referrer = %q, want %q", ch[model.KeyHTTPReferrer], want)
	}
	if want := "Foo"; ch[model.KeyHTTPUserAgent] != want {
		t.Fatalf("user agent = %q, want %q", ch[model.KeyHTTPUserAgent], want)
	}
	if got := ch[model.KeyHTTPHeader]; got != "" {
		t.Fatalf("headers = %q, want none", got)
	}

	// Positive control: the query starts before the fragment, so the later
	// reference still owns the option and its URL is imported as the stream.
	const owned = `News,https://stream.test/live.m3u8|Referer=https://ref.test/r,https://ref.test/s?tab=one#chapter&User-Agent=Foo`
	ch = review11ParseLine(t, owned)
	if want := `https://ref.test/s?tab=one#chapter&User-Agent=Foo`; ch.URL() != want {
		t.Fatalf("query-owning control URL = %q, want %q", ch.URL(), want)
	}
}

// TestReview11AltRouteKeepsQuerySeparatorAfterDecoys covers Review #11 finding
// 3: crossing a '#' alternate-route delimiter must preserve the separator of
// the validated query-bearing primary, so decoys that exhaust the named scan's
// probe budget do not promote the query's nested comma to the primary stream.
func TestReview11AltRouteKeepsQuerySeparatorAfterDecoys(t *testing.T) {
	const (
		tail    = `https://stream.test/live.m3u8?next=1,https://nested.test/live.m3u8&lang=en#https://backup.test/live.m3u8`
		wantURL = `https://stream.test/live.m3u8?next=1,https://nested.test/live.m3u8&lang=en`
		backup  = `https://backup.test/live.m3u8`
	)
	assertLine := func(t *testing.T, line, wantName string) {
		t.Helper()
		ch := review11ParseLine(t, line)
		if ch.Name() != wantName {
			t.Fatalf("channel name = %q, want %q", ch.Name(), wantName)
		}
		if ch.URL() != wantURL {
			t.Fatalf("stream URL = %q, want %q", ch.URL(), wantURL)
		}
		subs := ch.SubChannels()
		if len(subs) != 1 || subs[0].URL() != backup {
			t.Fatalf("alternate routes = %+v, want the single backup %q", subs, backup)
		}
	}

	// Control: without decoys the primary and the backup import as expected.
	assertLine(t, "News,"+tail, "News")

	// With decoys the probes run out before the real stream separator; the
	// preserved query separator must still select the real primary.
	const decoys = 80
	prefix := "News," + strings.Repeat("https://decoy.test,", decoys)
	assertLine(t, prefix+tail, strings.TrimSuffix(prefix, ","))
}

// TestReview11LegacyEPGAbsolutePathListSplits covers Review #11 finding 4: an
// absolute native guide path is a list separator only when the preceding entry
// carries a query or fragment that could own the comma. Complete absolute guide
// documents therefore split, while query/fragment continuations and
// extensionless suffixes stay merged.
func TestReview11LegacyEPGAbsolutePathListSplits(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "posix absolute guide pair",
			raw:  "/guides/east.xml,/guides/west.xml",
			want: []string{"/guides/east.xml", "/guides/west.xml"},
		},
		{
			name: "windows drive guide pair",
			raw:  `C:\guides\east.xml,C:\guides\west.xml`,
			want: []string{`C:\guides\east.xml`, `C:\guides\west.xml`},
		},
		{
			name: "unc guide pair",
			raw:  `\\server\share\east.xml,\\server\share\west.xml`,
			want: []string{`\\server\share\east.xml`, `\\server\share\west.xml`},
		},
		{
			name: "query-owned comma stays merged",
			raw:  "https://guide.test/epg?region=east,/west.xml",
			want: []string{"https://guide.test/epg?region=east,/west.xml"},
		},
		{
			name: "fragment-owned comma stays merged",
			raw:  "https://guide.test/epg#region=east,/west.xml",
			want: []string{"https://guide.test/epg#region=east,/west.xml"},
		},
		{
			name: "extensionless suffix stays merged",
			raw:  "https://guide.test/a.xml,/suffix",
			want: []string{"https://guide.test/a.xml,/suffix"},
		},
		{
			name: "spaced native path still splits",
			raw:  "guides/main, /tmp/guides/extra",
			want: []string{"guides/main", "/tmp/guides/extra"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseURLTvgHeader(t, tc.raw); !slices.Equal(got, tc.want) {
				t.Fatalf("url-tvg %q parsed as %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
