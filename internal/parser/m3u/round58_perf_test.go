package m3u

import (
	"fmt"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/regexp"

	"kankan/internal/model"
)

// raceEnabled reports whether the test binary was built with -race, so timing
// assertions can keep a generous budget while still guarding against
// quadratic regressions.
func raceEnabled() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "-race" {
			return s.Value == "true"
		}
	}
	return false
}

// buildLargeM3U synthesizes a realistic APTV-style playlist with n channels.
// Every channel carries the full kebab-case attribute set plus a #EXTVLCOPT
// line, so the generator exercises every per-line code path in the parser.
func buildLargeM3U(n int) string {
	var b strings.Builder
	b.Grow(n*260 + 256)
	b.WriteString(`#EXTM3U url-tvg="https://epg.example.com/guide.xml" catchup="append" catchup-source="?start=${(b)timestamp}&end=${(e)timestamp}" http-user-agent="KankanPlayer/1.0" http-referrer="https://ref.example.com/" http-proxy="127.0.0.1:7890" socks5-proxy="127.0.0.1:1080"` + "\n")
	b.WriteString("#EXTGRP:默认分组\n")
	for i := 0; i < n; i++ {
		b.WriteString(fmt.Sprintf(
			`#EXTINF:-1 tvg-id="ch%05d" tvg-name="频道 %05d" tvg-logo="https://logo.example.com/%05d.png" tvg-country="CN" tvg-language="zh" tvg-chno="%d" tvg-shift="0" group-title="分组%d" catchup="append" catchup-source="?start=${(b)timestamp}&end=${(e)timestamp}" http-user-agent="UA-%d/1.0" http-referrer="https://ref.example.com/%d" http-header="X-Token=abc%d;X-Key=%d" http-proxy="127.0.0.1:7890" socks5-proxy="127.0.0.1:1080",频道 %05d 综合`+"\n",
			i, i, i, i, i%16, i, i, i, i, i))
		b.WriteString(fmt.Sprintf("#EXTVLCOPT:http-user-agent=UA-%d/1.0\n", i))
		b.WriteString(fmt.Sprintf("http://cdn%d.example.com/live/%05d.m3u8\n", i%8, i))
	}
	return b.String()
}

// TestRound58AttributeScannerMatchesRegex pins the hand-written #EXTINF
// attribute scanner to the exact leftmost, non-overlapping semantics of the
// previous moego/regexp pattern `(?:^|\s)([A-Za-z0-9_-]+)="([^"]*)"`, including
// duplicates (first wins), empty values, values without a closing quote and
// names glued to a previous token.
func TestRound58AttributeScannerMatchesRegex(t *testing.T) {
	re := regexp.MustCompile(`(?:^|\s)([A-Za-z0-9_-]+)="([^"]*)"`)
	viaRegexp := func(raw string) map[string]string {
		matches := re.FindAllStringSubmatch(raw, -1)
		if len(matches) == 0 {
			return nil
		}
		out := make(map[string]string, len(matches))
		for _, m := range matches {
			k := strings.ToLower(m[1])
			if _, exists := out[k]; !exists {
				out[k] = unescapeAttr(m[2])
			}
		}
		return out
	}

	pieces := []string{
		`tvg-id="cctv1"`, `a="b"`, `="x"`, `x=`, `x="`, `"`, ` `, "\t", "\n",
		`#EXTINF:-1`, `-1`, `foo-x-kankan-route="1"`, `tvg-id=""`,
		`tvg-id="a"tvg-name="b"`, `a=b="c"`, `&quot;&amp;`, `A_B-C9="v v"`,
		`a="x y" b="z"`, `ü="v"`, `"a"="b"`, `a="b" `, ` a="c"`, `a="&quot;q&quot;"`,
	}
	// Deterministic pseudo-random assembly keeps this reproducible.
	state := uint64(0x9E3779B97F4A7C15)
	next := func(n int) int {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		return int(state % uint64(n))
	}
	const cases = 20000
	for n := 0; n < cases; n++ {
		var sb strings.Builder
		for k := 0; k < 1+next(6); k++ {
			sb.WriteString(pieces[next(len(pieces))])
		}
		raw := sb.String()
		got := map[string]string{}
		parseQuotedAttrsInto(got, raw)
		if len(got) == 0 {
			got = nil
		}
		want := viaRegexp(raw)
		if len(got) != len(want) {
			t.Fatalf("raw=%q: scanner=%v regexp=%v", raw, got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("raw=%q: key %q scanner=%q regexp=%q", raw, k, got[k], v)
			}
		}
	}
}

// TestRound58HeaderAttributesAndFallbackPrecedence covers APTV Ch. 5.1-5.3
// #EXTM3U header attributes and their per-channel fallback order:
// channel attribute > #EXTVLCOPT > header attribute.
func TestRound58HeaderAttributesAndFallbackPrecedence(t *testing.T) {
	input := `#EXTM3U url-tvg="https://epg.example.com/a.xml, https://epg.example.com/b.xml" x-tvg-url="https://epg.example.com/b.xml,https://epg.example.com/c.xml" catchup="append" catchup-source="?start=${(b)timestamp}" http-user-agent="HeaderUA/1.0" http-referrer="https://header.example/ref" http-proxy="127.0.0.1:7890" socks5-proxy="127.0.0.1:1080"
#EXTINF:-1 tvg-id="h1",HeaderDefaults
http://a.example/1.m3u8
#EXTINF:-1 tvg-id="h2" http-user-agent="OwnUA/2.0" http-referrer="https://own.example/ref" http-proxy="10.0.0.1:8080" socks5-proxy="10.0.0.2:1080",PerChannelWins
http://a.example/2.m3u8
#EXTINF:-1 tvg-id="h3",VlcOptWins
#EXTVLCOPT:http-user-agent=VLCUA/3.0
#EXTVLCOPT:http-referrer=https://vlc.example/ref
http://a.example/3.m3u8
`
	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	wantTvgs := []string{"https://epg.example.com/a.xml", "https://epg.example.com/b.xml", "https://epg.example.com/c.xml"}
	if len(res.URLTvgs) != len(wantTvgs) {
		t.Fatalf("url-tvg/x-tvg-url merge = %v, want %v", res.URLTvgs, wantTvgs)
	}
	for i, want := range wantTvgs {
		if res.URLTvgs[i] != want {
			t.Fatalf("urlTvgs[%d] = %q, want %q (all: %v)", i, res.URLTvgs[i], want, res.URLTvgs)
		}
	}
	if res.Catchup != "append" || res.CatchupSource != "?start=${(b)timestamp}" {
		t.Fatalf("header catchup = %q/%q", res.Catchup, res.CatchupSource)
	}
	if len(res.Channels) != 3 {
		t.Fatalf("channels = %d, want 3", len(res.Channels))
	}

	headerOnly := res.Channels[0]
	if headerOnly[model.KeyHTTPUserAgent] != "HeaderUA/1.0" ||
		headerOnly[model.KeyHTTPReferrer] != "https://header.example/ref" ||
		headerOnly[model.KeyHTTPProxy] != "127.0.0.1:7890" ||
		headerOnly[model.KeySOCKS5Proxy] != "127.0.0.1:1080" {
		t.Fatalf("header fallbacks not applied: %+v", headerOnly)
	}

	own := res.Channels[1]
	if own[model.KeyHTTPUserAgent] != "OwnUA/2.0" ||
		own[model.KeyHTTPReferrer] != "https://own.example/ref" ||
		own[model.KeyHTTPProxy] != "10.0.0.1:8080" ||
		own[model.KeySOCKS5Proxy] != "10.0.0.2:1080" {
		t.Fatalf("per-channel attributes must beat header attributes: %+v", own)
	}

	vlc := res.Channels[2]
	if vlc[model.KeyHTTPUserAgent] != "VLCUA/3.0" ||
		vlc[model.KeyHTTPReferrer] != "https://vlc.example/ref" ||
		vlc[model.KeyHTTPProxy] != "127.0.0.1:7890" ||
		vlc[model.KeySOCKS5Proxy] != "127.0.0.1:1080" {
		t.Fatalf("#EXTVLCOPT must beat header but keep proxy fallbacks: %+v", vlc)
	}

	// The effective per-channel values must survive export -> re-import.
	reparsed, err := ParseString(ExportM3U(res))
	if err != nil {
		t.Fatalf("re-parse export: %v", err)
	}
	if len(reparsed.URLTvgs) != 3 || reparsed.Catchup != "append" || reparsed.CatchupSource != "?start=${(b)timestamp}" {
		t.Fatalf("header metadata lost on round-trip: tvgs=%v catchup=%q/%q", reparsed.URLTvgs, reparsed.Catchup, reparsed.CatchupSource)
	}
	for i, want := range []string{"HeaderUA/1.0", "OwnUA/2.0", "VLCUA/3.0"} {
		if got := reparsed.Channels[i][model.KeyHTTPUserAgent]; got != want {
			t.Fatalf("round-trip UA[%d] = %q, want %q", i, got, want)
		}
	}
}

// TestRound58AttributeEdgeCases covers empty attributes, duplicate names with
// mixed case, bare stream URLs without #EXTINF, #EXTXAptv-style extension
// lines, semicolon-separated http-header values and per-entry #EXTVLCOPT.
func TestRound58AttributeEdgeCases(t *testing.T) {
	input := "#EXTM3U\n" +
		"#EXTGRP:扩展组\n" +
		`#EXTINF:-1 tvg-id="" tvg-name="" group-title="" ,空属性频道` + "\n" +
		"http://a.example/empty.m3u8\n" +
		`#EXTINF:-1 TVG-ID="first" tvg-id="second" TVG-NAME="kept",大小写重复` + "\n" +
		"http://a.example/dup.m3u8\n" +
		"#EXTXAptv logo=\"ignored\" epg=\"ignored\"\n" +
		`#EXTINF:-1 tvg-id="aptv1" http-header="A=1;B=2",扩展指令后` + "\n" +
		"http://a.example/aptv.m3u8\n" +
		"http://bare.example/no-extinf.ts\n" +
		"#EXTINF:-1,空VLC选项\n" +
		"#EXTVLCOPT:http-user-agent=\n" +
		"#EXTVLCOPT:http-referrer=\n" +
		"http://a.example/empty-vlc.m3u8\n"

	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 5 {
		t.Fatalf("channels = %d, want 5: %+v", len(res.Channels), res.Channels)
	}

	empty := res.Channels[0]
	if _, ok := empty[model.KeyTvgID]; ok {
		t.Fatalf(`tvg-id="" must not be materialized: %+v`, empty)
	}
	if _, ok := empty[model.KeyTvgName]; ok {
		t.Fatalf(`tvg-name="" must not be materialized: %+v`, empty)
	}
	if empty.Name() != "空属性频道" || empty.Group() != "扩展组" {
		t.Fatalf(`empty attributes must fall back to title and #EXTGRP: %+v`, empty)
	}

	dup := res.Channels[1]
	if dup.TvgID() != "first" {
		t.Fatalf("duplicate attribute names: first occurrence must win, got %q", dup.TvgID())
	}
	if dup[model.KeyTvgName] != "kept" {
		t.Fatalf("mixed-case attribute name not lowercased: %+v", dup)
	}
	if dup.Group() != "扩展组" {
		t.Fatalf("batch #EXTGRP must persist across entries, got %q", dup.Group())
	}

	aptv := res.Channels[2]
	if aptv.TvgID() != "aptv1" || aptv[model.KeyHTTPHeader] != "A=1;B=2" {
		t.Fatalf("#EXTXAptv must be ignored without disturbing the next entry: %+v", aptv)
	}
	if !strings.HasPrefix(aptv.URL(), "http://a.example/aptv.m3u8") {
		t.Fatalf("unexpected URL after #EXTXAptv: %q", aptv.URL())
	}

	bare := res.Channels[3]
	if bare.Name() != model.DefaultUntitledChannel || bare.Group() != "扩展组" ||
		bare.URL() != "http://bare.example/no-extinf.ts" {
		t.Fatalf("bare stream URL without #EXTINF mishandled: %+v", bare)
	}

	emptyVLC := res.Channels[4]
	if emptyVLC[model.KeyHTTPUserAgent] != "" || emptyVLC[model.KeyHTTPReferrer] != "" {
		t.Fatalf("empty #EXTVLCOPT values must not populate attributes: %+v", emptyVLC)
	}

	// http-header and all other kebab-case attributes survive the round-trip.
	reparsed, err := ParseString(ExportM3U(res))
	if err != nil {
		t.Fatalf("re-parse export: %v", err)
	}
	if len(reparsed.Channels) != 5 {
		t.Fatalf("round-trip channels = %d, want 5", len(reparsed.Channels))
	}
	if got := reparsed.Channels[2][model.KeyHTTPHeader]; got != "A=1;B=2" {
		t.Fatalf("http-header lost on round-trip: %q", got)
	}
	if got := reparsed.Channels[1].TvgID(); got != "first" {
		t.Fatalf("duplicate-case tvg-id lost on round-trip: %q", got)
	}

	// Lowercase directive spellings keep working exactly like before.
	lower, err := ParseString("#EXTM3U\n#extgrp:小写组\n#extinf:-1 tvg-id=\"lower\",小写指令\n#extvlcopt:http-user-agent=LowerVLC/1.0\nhttp://a.example/lower.m3u8\n")
	if err != nil {
		t.Fatalf("ParseString lowercase directives: %v", err)
	}
	if len(lower.Channels) != 1 {
		t.Fatalf("lowercase directives channels = %d, want 1", len(lower.Channels))
	}
	lc := lower.Channels[0]
	if lc.TvgID() != "lower" || lc.Name() != "小写指令" || lc.Group() != "小写组" || lc[model.KeyHTTPUserAgent] != "LowerVLC/1.0" {
		t.Fatalf("lowercase directives misparsed: %+v", lc)
	}
}

// TestRound58ExtGrpPersistenceAndPriority pins the APTV group precedence:
// group-title > #EXTGRP on the entry > #EXTGRP seen before the entry, with
// #EXTGRP persisting for all following entries.
func TestRound58ExtGrpPersistenceAndPriority(t *testing.T) {
	input := "#EXTM3U\n" +
		"#EXTGRP:批次组\n" +
		"#EXTINF:-1,继承批次组\n" +
		"http://a.example/1.ts\n" +
		`#EXTINF:-1 group-title="属性组",属性优先` + "\n" +
		"http://a.example/2.ts\n" +
		"#EXTINF:-1,条目EXTGRP\n" +
		"#EXTGRP:条目组\n" +
		"http://a.example/3.ts\n" +
		"#EXTINF:-1,条目组之后继承\n" +
		"http://a.example/4.ts\n"

	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 4 {
		t.Fatalf("channels = %d, want 4", len(res.Channels))
	}
	for i, want := range []string{"批次组", "属性组", "条目组", "条目组"} {
		if got := res.Channels[i].Group(); got != want {
			t.Fatalf("channel %d group = %q, want %q (full: %+v)", i, got, want, res.Channels[i])
		}
	}

	reparsed, err := ParseString(ExportM3U(res))
	if err != nil {
		t.Fatalf("re-parse export: %v", err)
	}
	for i, want := range []string{"批次组", "属性组", "条目组", "条目组"} {
		if got := reparsed.Channels[i].Group(); got != want {
			t.Fatalf("round-trip channel %d group = %q, want %q", i, got, want)
		}
	}
}

// TestRound58TXTParsingEdgeCases covers APTV Ch. 5.4 TXT playlists: names with
// commas (last-comma splitting), #genre# group headers (case-insensitive, may
// themselves contain commas), bare URL lines inheriting the current group and
// URLs whose query strings contain commas.
func TestRound58TXTParsingEdgeCases(t *testing.T) {
	txt := "央视,#genre#\n" +
		"Name, with, commas,http://a.example/1.m3u8\n" +
		"http://bare.example/2.m3u8\n" +
		"体育,赛事,#genre#\n" +
		"News,http://a.example/live?a=1,2\n" +
		"综艺,#GENRE#\n" +
		"Show,http://a.example/7.m3u8\n"

	res, err := ParseString(txt)
	if err != nil {
		t.Fatalf("ParseString TXT: %v", err)
	}
	if len(res.Channels) != 4 {
		t.Fatalf("channels = %d, want 4: %+v", len(res.Channels), res.Channels)
	}
	checks := []struct {
		name, group, url string
	}{
		{"Name, with, commas", "央视", "http://a.example/1.m3u8"},
		{model.DefaultUntitledChannel, "央视", "http://bare.example/2.m3u8"},
		{"News", "体育,赛事", "http://a.example/live?a=1,2"},
		{"Show", "综艺", "http://a.example/7.m3u8"},
	}
	for i, want := range checks {
		ch := res.Channels[i]
		if ch.Name() != want.name || ch.Group() != want.group || ch.URL() != want.url {
			t.Fatalf("TXT channel %d = name %q group %q url %q, want %+v", i, ch.Name(), ch.Group(), ch.URL(), want)
		}
	}
	if len(res.Categories) != 3 {
		t.Fatalf("categories = %v, want 3 groups", res.Categories)
	}
}

// TestRound58ExportReimportLosslessAllAttributes verifies that an APTV-style
// playlist survives export -> re-import with every kebab-case attribute and
// every header field intact, including values with ampersands, quotes, commas
// and catchup templates.
func TestRound58ExportReimportLosslessAllAttributes(t *testing.T) {
	input := "#EXTM3U url-tvg=\"https://epg.example.com/a.xml,https://epg.example.com/b.xml\" catchup=\"append\" catchup-source=\"?start=${(b)timestamp}&end=${(e)timestamp}\"\n" +
		`#EXTINF:-1 tvg-id="cctv1" tvg-name="CCTV-1,综合" tvg-logo="https://img.example/1.png?w=64&h=64" tvg-country="CN" tvg-language="zh" tvg-chno="1" tvg-shift="+8" group-title="央视 &quot;高清&quot;" catchup="append" catchup-source="?start=${(b)timestamp}&end=${(e)timestamp}" http-user-agent="UA/1.0 (x;y)" http-referrer="https://ref.example/?a=1&b=2" http-header="X-Token=abc=123;X-App=kankan" http-proxy="127.0.0.1:7890" socks5-proxy="127.0.0.1:1080",CCTV-1 综合, 高清` + "\n" +
		"http://cdn.example/live/cctv1.m3u8?a=1,2#token=abc\n" +
		`#EXTINF:-1 tvg-id="hunan" group-title="卫视",湖南卫视` + "\n" +
		"https://cdn.example/live/hunan.m3u8\n"

	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("channels = %d, want 2", len(res.Channels))
	}

	exported := ExportM3U(res)
	if strings.Contains(exported, `tvg-id=""`) {
		t.Fatalf("empty attributes must not be exported:\n%s", exported)
	}
	// Attributes are emitted in the documented kebab-case order.
	if strings.Index(exported, "tvg-id=") > strings.Index(exported, "group-title=") {
		t.Fatalf("attribute order changed:\n%s", exported)
	}

	reparsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("re-parse export: %v", err)
	}
	if len(reparsed.Channels) != len(res.Channels) {
		t.Fatalf("round-trip channel count %d -> %d", len(res.Channels), len(reparsed.Channels))
	}
	if len(reparsed.URLTvgs) != 2 || reparsed.URLTvgs[0] != "https://epg.example.com/a.xml" {
		t.Fatalf("header url-tvg lost: %v", reparsed.URLTvgs)
	}
	if reparsed.Catchup != "append" || reparsed.CatchupSource != "?start=${(b)timestamp}&end=${(e)timestamp}" {
		t.Fatalf("header catchup lost: %q/%q", reparsed.Catchup, reparsed.CatchupSource)
	}

	for i := range res.Channels {
		before, after := res.Channels[i], reparsed.Channels[i]
		if len(after) != len(before) {
			t.Fatalf("channel %d key count %d -> %d\nbefore=%+v\nafter=%+v", i, len(before), len(after), before, after)
		}
		for k, want := range before {
			if got := after[k]; got != want {
				t.Fatalf("channel %d attribute %q = %q, want %q", i, k, got, want)
			}
		}
	}

	want := map[string]string{
		model.KeyTvgID:         "cctv1",
		model.KeyTvgName:       "CCTV-1,综合",
		model.KeyTvgLogo:       "https://img.example/1.png?w=64&h=64",
		model.KeyTvgCountry:    "CN",
		model.KeyTvgLanguage:   "zh",
		model.KeyTvgChno:       "1",
		model.KeyTvgShift:      "+8",
		model.KeyGroupTitle:    `央视 "高清"`,
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?start=${(b)timestamp}&end=${(e)timestamp}",
		model.KeyHTTPUserAgent: "UA/1.0 (x;y)",
		model.KeyHTTPReferrer:  "https://ref.example/?a=1&b=2",
		model.KeyHTTPHeader:    "X-Token=abc=123;X-App=kankan",
		model.KeyHTTPProxy:     "127.0.0.1:7890",
		model.KeySOCKS5Proxy:   "127.0.0.1:1080",
	}
	for k, wantVal := range want {
		if got := reparsed.Channels[0][k]; got != wantVal {
			t.Fatalf("attribute %q = %q, want %q", k, got, wantVal)
		}
	}
	if got := reparsed.Channels[0].Name(); got != "CCTV-1 综合, 高清" {
		t.Fatalf("title with comma/space changed: %q", got)
	}
	if got := reparsed.Channels[0].URL(); got != "http://cdn.example/live/cctv1.m3u8?a=1,2#token=abc" {
		t.Fatalf("URL with comma/fragment changed: %q", got)
	}
}

// TestRound58ExportReimportLargePlaylistLossless is the APTV Ch. 11.6
// 10,000-channel export + re-import lossless round-trip.
func TestRound58ExportReimportLargePlaylistLossless(t *testing.T) {
	const channels = 10000
	res, err := ParseString(buildLargeM3U(channels))
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != channels {
		t.Fatalf("parsed %d channels, want %d", len(res.Channels), channels)
	}

	exported := ExportM3U(res)
	start := time.Now()
	reparsed, err := ParseString(exported)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("re-parse %d-channel export: %v", channels, err)
	}
	budget := 400 * time.Millisecond
	if raceEnabled() {
		budget = 4 * time.Second
	}
	if elapsed > budget {
		t.Fatalf("re-importing %d channels took %v, want under %v", channels, elapsed, budget)
	}
	if len(reparsed.Channels) != channels {
		t.Fatalf("round-trip channels = %d, want %d", len(reparsed.Channels), channels)
	}
	for i := range res.Channels {
		before, after := res.Channels[i], reparsed.Channels[i]
		if len(after) != len(before) {
			t.Fatalf("channel %d key count %d -> %d", i, len(before), len(after))
		}
		for k, want := range before {
			if got := after[k]; got != want {
				t.Fatalf("channel %d attribute %q = %q, want %q", i, k, got, want)
			}
		}
	}
}

// TestRound58LargePlaylistParsesWithinBudget is the APTV Ch. 11.6 latency
// baseline: a 5,000-channel, 15,000+-line playlist must parse well under
// 400ms (with a generous -race budget) and lose no fields.
func TestRound58LargePlaylistParsesWithinBudget(t *testing.T) {
	const channels = 5000
	content := buildLargeM3U(channels)
	if lines := strings.Count(content, "\n"); lines < 2*channels {
		t.Fatalf("generated playlist has %d lines, want at least %d", lines, 2*channels)
	}

	start := time.Now()
	res, err := ParseString(content)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ParseString %d-channel playlist: %v", channels, err)
	}
	budget := 400 * time.Millisecond
	if raceEnabled() {
		budget = 4 * time.Second
	}
	if elapsed > budget {
		t.Fatalf("parsing %d-channel playlist took %v, want under %v", channels, elapsed, budget)
	}
	if len(res.Channels) != channels {
		t.Fatalf("parsed %d channels, want %d", len(res.Channels), channels)
	}
	t.Logf("parsed %d channels (%d bytes) in %v", channels, len(content), elapsed)

	// Zero lost fields on every channel.
	for i, ch := range res.Channels {
		checks := [...]struct {
			key  string
			want string
		}{
			{model.KeyTvgID, fmt.Sprintf("ch%05d", i)},
			{model.KeyTvgName, fmt.Sprintf("频道 %05d", i)},
			{model.KeyTvgLogo, fmt.Sprintf("https://logo.example.com/%05d.png", i)},
			{model.KeyTvgCountry, "CN"},
			{model.KeyTvgLanguage, "zh"},
			{model.KeyTvgChno, fmt.Sprintf("%d", i)},
			{model.KeyTvgShift, "0"},
			{model.KeyGroupTitle, fmt.Sprintf("分组%d", i%16)},
			{model.KeyCatchup, "append"},
			{model.KeyCatchupSource, "?start=${(b)timestamp}&end=${(e)timestamp}"},
			{model.KeyHTTPUserAgent, fmt.Sprintf("UA-%d/1.0", i)},
			{model.KeyHTTPReferrer, fmt.Sprintf("https://ref.example.com/%d", i)},
			{model.KeyHTTPHeader, fmt.Sprintf("X-Token=abc%d;X-Key=%d", i, i)},
			{model.KeyHTTPProxy, "127.0.0.1:7890"},
			{model.KeySOCKS5Proxy, "127.0.0.1:1080"},
			{model.KeyName, fmt.Sprintf("频道 %05d 综合", i)},
			{model.KeyURL, fmt.Sprintf("http://cdn%d.example.com/live/%05d.m3u8", i%8, i)},
		}
		for _, c := range checks {
			if got := ch[c.key]; got != c.want {
				t.Fatalf("channel %d attribute %q = %q, want %q", i, c.key, got, c.want)
			}
		}
		if ch[model.KeyChannelKey] == "" {
			t.Fatalf("channel %d missing computed key", i)
		}
	}
}

// TestRound58AttributeScanStaysLinear guards the attribute scanner against
// backtracking: a single #EXTINF line carrying tens of thousands of attributes
// (and unterminated ones) must parse in linear time.
func TestRound58AttributeScanStaysLinear(t *testing.T) {
	const repeats = 40000
	line := "#EXTINF:-1 " + strings.Repeat(`a="x" b="y" `, repeats) + `tvg-id="tail",Bulk`
	content := "#EXTM3U\n" + line + "\nhttp://a.example/bulk.m3u8\n"

	budget := 500 * time.Millisecond
	start := time.Now()
	res, err := ParseString(content)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ParseString bulk attributes: %v", err)
	}
	if raceEnabled() {
		budget = 2 * time.Second
	}
	if elapsed > budget {
		t.Fatalf("attribute scan took %v for %d attributes, want < %v", elapsed, repeats, budget)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("channels = %d, want 1", len(res.Channels))
	}
	if got := res.Channels[0].TvgID(); got != "tail" {
		t.Fatalf("trailing attribute lost: tvg-id = %q", got)
	}
}

func BenchmarkParseM3U5000(b *testing.B) {
	content := buildLargeM3U(5000)
	b.SetBytes(int64(len(content)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ParseString(content); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExportM3U5000(b *testing.B) {
	res, err := ParseString(buildLargeM3U(5000))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if out := ExportM3U(res); len(out) == 0 {
			b.Fatal("empty export")
		}
	}
}
