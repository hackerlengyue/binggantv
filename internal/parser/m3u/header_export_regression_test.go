package m3u

import (
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestParseCustomHeadersPreservesQuotedAndParenthesizedSemicolons(t *testing.T) {
	t.Run("firefox user-agent equals assignment stays intact", func(t *testing.T) {
		const ua = "Mozilla/5.0 (X11; Linux x86_64; rv:128.0) Gecko/20100101 Firefox/128.0"
		got := ParseCustomHeaders("User-Agent=" + ua)
		if len(got) != 1 || got["User-Agent"] != ua {
			t.Fatalf("ParseCustomHeaders(Firefox UA) = %#v, want User-Agent=%q only", got, ua)
		}
	})

	t.Run("firefox user-agent followed by another header splits cleanly", func(t *testing.T) {
		const ua = "Mozilla/5.0 (X11; Linux x86_64; rv:128.0) Gecko/20100101 Firefox/128.0"
		got := ParseCustomHeaders("User-Agent=" + ua + ";Referer=https://a.example")
		if len(got) != 2 || got["User-Agent"] != ua || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(Firefox UA + Referer) = %#v", got)
		}
	})

	t.Run("sec-ch-ua and alt-svc semicolon parameter headers stay intact", func(t *testing.T) {
		cases := []struct {
			raw  string
			key  string
			want string
		}{
			{
				raw:  `Sec-CH-UA="Chromium";v="124"`,
				key:  "Sec-CH-UA",
				want: `"Chromium";v="124"`,
			},
			{
				raw:  `Sec-CH-UA-Full-Version-List="Chromium";v="124.0.6367.207", "Not-A.Brand";v="99.0.0.0"`,
				key:  "Sec-CH-UA-Full-Version-List",
				want: `"Chromium";v="124.0.6367.207", "Not-A.Brand";v="99.0.0.0"`,
			},
			{
				raw:  `Alt-Svc=h3=":443"; ma=2592000`,
				key:  "Alt-Svc",
				want: `h3=":443"; ma=2592000`,
			},
		}
		for _, tc := range cases {
			got := ParseCustomHeaders(tc.raw)
			if len(got) != 1 || got[tc.key] != tc.want {
				t.Errorf("ParseCustomHeaders(%q) = %#v, want %s=%q only", tc.raw, got, tc.key, tc.want)
			}
		}
	})

	t.Run("multi-header equals lines still split outside quotes and comments", func(t *testing.T) {
		got := ParseCustomHeaders("User-Agent=Foo;Referer=https://a.example")
		if len(got) != 2 || got["User-Agent"] != "Foo" || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(User-Agent + Referer) = %#v", got)
		}

		got = ParseCustomHeaders("X-Foo=1;X-Bar=2")
		if len(got) != 2 || got["X-Foo"] != "1" || got["X-Bar"] != "2" {
			t.Fatalf("ParseCustomHeaders(X-Foo + X-Bar) = %#v", got)
		}

		got = ParseCustomHeaders(`X-Quoted="a;b=1;\"c;d\"";X-Bar=2`)
		if len(got) != 2 || got["X-Quoted"] != `"a;b=1;\"c;d\""` || got["X-Bar"] != "2" {
			t.Fatalf("ParseCustomHeaders(quoted) = %#v", got)
		}

		got = ParseCustomHeaders(`X-Comment=val (nested (a; b:1); c=2);X-Next=ok`)
		if len(got) != 2 || got["X-Comment"] != `val (nested (a; b:1); c=2)` || got["X-Next"] != "ok" {
			t.Fatalf("ParseCustomHeaders(nested comment) = %#v", got)
		}
	})

	t.Run("sec-ch-ua and alt-svc stop before subsequent headers", func(t *testing.T) {
		got := ParseCustomHeaders(`Sec-CH-UA="Chromium";v="124";Referer=https://a.example`)
		if len(got) != 2 || got["Sec-CH-UA"] != `"Chromium";v="124"` || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(Sec-CH-UA + Referer) = %#v", got)
		}

		got = ParseCustomHeaders(`Sec-CH-UA="Chromium";v="124", "Not-A.Brand";v="99";Referer=https://a.example`)
		if len(got) != 2 || got["Sec-CH-UA"] != `"Chromium";v="124", "Not-A.Brand";v="99"` || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(Sec-CH-UA multi-brand + Referer) = %#v", got)
		}

		got = ParseCustomHeaders(`Alt-Svc=h3=":443"; ma=86400; Referer=https://a.example`)
		if len(got) != 2 || got["Alt-Svc"] != `h3=":443"; ma=86400` || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(Alt-Svc + Referer) = %#v", got)
		}

		got = ParseCustomHeaders(`Alt-Svc=h3=":443"; ma=86400; persist=1; Referer=https://a.example`)
		if len(got) != 2 || got["Alt-Svc"] != `h3=":443"; ma=86400; persist=1` || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(Alt-Svc persist + Referer) = %#v", got)
		}
	})

	t.Run("unmatched quote or paren does not swallow following header", func(t *testing.T) {
		got := ParseCustomHeaders(`X-Foo="abc;Referer=https://a.example`)
		if len(got) != 2 || got["X-Foo"] != `"abc` || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(unmatched quote) = %#v", got)
		}

		got = ParseCustomHeaders(`User-Agent=Broken(foo;Referer=https://a.example`)
		if len(got) != 2 || got["User-Agent"] != `Broken(foo` || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(unmatched paren) = %#v", got)
		}

		got = ParseCustomHeaders(`X-Foo="abc;Referer=https://a.example;X-Quoted="ok"`)
		if len(got) != 3 || got["X-Foo"] != `"abc` || got["Referer"] != "https://a.example" || got["X-Quoted"] != `"ok"` {
			t.Fatalf("ParseCustomHeaders(unmatched quote before later quoted header) = %#v", got)
		}

		got = ParseCustomHeaders(`User-Agent=Broken(foo;Referer=https://a.example;X-Quoted=")"`)
		if len(got) != 3 || got["User-Agent"] != `Broken(foo` || got["Referer"] != "https://a.example" || got["X-Quoted"] != `")"` {
			t.Fatalf("ParseCustomHeaders(unmatched paren before later quoted paren) = %#v", got)
		}

		got = ParseCustomHeaders(`X-Foo="abc;X-Quoted="ok"`)
		if len(got) != 2 || got["X-Foo"] != `"abc` || got["X-Quoted"] != `"ok"` {
			t.Fatalf("ParseCustomHeaders(unmatched quote directly before quoted header) = %#v", got)
		}

		// Balanced quoted/parenthesized values containing internal key=val segments stay intact.
		got = ParseCustomHeaders(`X-Foo="region=us;mode=fast";Referer=https://a.example`)
		if len(got) != 2 || got["X-Foo"] != `"region=us;mode=fast"` || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(balanced quoted internal kv) = %#v", got)
		}

		got = ParseCustomHeaders(`User-Agent=Example/1.0 (build; engine=custom);Referer=https://a.example`)
		if len(got) != 2 || got["User-Agent"] != `Example/1.0 (build; engine=custom)` || got["Referer"] != "https://a.example" {
			t.Fatalf("ParseCustomHeaders(balanced paren internal kv) = %#v", got)
		}
	})
}

func TestExportM3UWithStatsScrubsCredentialBearingURLTvgs(t *testing.T) {
	t.Run("scrubs basic-auth and xtream url-tvg while preserving clean entries", func(t *testing.T) {
		res := &model.PlaylistResult{
			URLTvgs: []string{
				"https://user:pass@epg.example/basic.xml",
				"https://portal.example/xmltv.php?username=alice&password=secret",
				"https://epg.example/clean.xml",
			},
			Channels: []model.Channel{{
				model.KeyName: "Ch1",
				model.KeyURL:  "https://stream.example/live.m3u8",
			}},
		}
		out, exported, skipped := ExportM3UWithStats(res)
		if exported != 1 || skipped != 0 {
			t.Fatalf("ExportM3UWithStats stats = (%d, %d), want (1, 0)", exported, skipped)
		}
		for _, leaked := range []string{"user:pass@", "username=alice", "password=secret", "basic.xml", "xmltv.php"} {
			if strings.Contains(out, leaked) {
				t.Fatalf("export leaked %q in url-tvg:\n%s", leaked, out)
			}
		}
		if !strings.Contains(out, `url-tvg="https://epg.example/clean.xml" x-kankan-epg-list="1"`) {
			t.Fatalf("export did not preserve clean url-tvg:\n%s", out)
		}
	})

	t.Run("omits url-tvg attribute cleanly when all entries contain secrets", func(t *testing.T) {
		res := &model.PlaylistResult{
			URLTvgs: []string{
				"https://user:pass@epg.example/basic.xml",
				"https://portal.example/xmltv.php?username=alice&password=secret",
			},
			Channels: []model.Channel{{
				model.KeyName: "Ch1",
				model.KeyURL:  "https://stream.example/live.m3u8",
			}},
		}
		out, exported, skipped := ExportM3UWithStats(res)
		if exported != 1 || skipped != 0 {
			t.Fatalf("ExportM3UWithStats stats = (%d, %d), want (1, 0)", exported, skipped)
		}
		if strings.Contains(out, "url-tvg=") || strings.Contains(out, "x-kankan-epg-list=") {
			t.Fatalf("export should omit url-tvg when all entries are scrubbed:\n%s", out)
		}
		if !strings.HasPrefix(out, "#EXTM3U\n") {
			t.Fatalf("export header malformed:\n%s", out)
		}
	})

	t.Run("preserves url-tvg with at-sign in path while scrubbing authority userinfo and xtream creds", func(t *testing.T) {
		res := &model.PlaylistResult{
			URLTvgs: []string{
				"https://epg.example/guides/@regional.xml",
				"https://alice:pw@epg.example/guide.xml",
				"https://portal.example/xmltv.php?username=alice&password=secret",
			},
			Channels: []model.Channel{{
				model.KeyName: "Ch1",
				model.KeyURL:  "https://stream.example/live.m3u8",
			}},
		}
		out, exported, skipped := ExportM3UWithStats(res)
		if exported != 1 || skipped != 0 {
			t.Fatalf("ExportM3UWithStats stats = (%d, %d), want (1, 0)", exported, skipped)
		}
		if !strings.Contains(out, `url-tvg="https://epg.example/guides/@regional.xml" x-kankan-epg-list="1"`) {
			t.Fatalf("export dropped clean @-path url-tvg:\n%s", out)
		}
		for _, leaked := range []string{"alice:pw@", "username=alice", "password=secret", "guide.xml", "xmltv.php"} {
			if strings.Contains(out, leaked) {
				t.Fatalf("export leaked %q in url-tvg:\n%s", leaked, out)
			}
		}
	})
}
