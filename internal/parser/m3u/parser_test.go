package m3u

import (
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"

	"binggantv/internal/model"
)

func TestM3UIgnoresCommentWithExtInfPrefix(t *testing.T) {
	res, err := ParseString(`#EXTM3U
#EXTINF:-1 tvg-id="news",News
#EXTVLCOPT:http-user-agent=ProviderAgent
#EXTINFORMATION: additional station information
https://example.com/news.m3u8
`)
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Channels[0]
	if ch.Name() != "News" || ch[model.KeyTvgID] != "news" || ch[model.KeyHTTPUserAgent] != "ProviderAgent" {
		t.Fatalf("channel lost its entry metadata: %+v", ch)
	}
}

func TestM3UAcceptsWhitespaceAfterExtInf(t *testing.T) {
	res, err := ParseString("#EXTM3U\n#EXTINF -1 tvg-id=\"news\",News\nhttps://example.com/news.m3u8\n" +
		"#extinf\t-1,Weather\nhttps://example.com/weather.m3u8\n")
	if err != nil {
		t.Fatal(err)
	}
	if chs := res.Channels; len(chs) != 2 || chs[0].Name() != "News" || chs[0].TvgID() != "news" || chs[1].Name() != "Weather" {
		t.Fatalf("channel metadata lost on colonless EXTINF entries: %+v", chs)
	}
}

func TestParseM3UFullAttributesAndRoundTrip(t *testing.T) {
	input := `#EXTM3U url-tvg="https://epg.aptv.app/,https://epg.aptv.app/pp.xml.gz" catchup="append" catchup-source="?start=${(b)timestamp}&end=${(e)timestamp}" http-user-agent="GlobalUA/1.0"
#EXTGRP:央视频道
#EXTINF:-1 tvg-id="cctv1" tvg-name="CCTV-1" tvg-logo="https://img.example/cctv1.png" tvg-country="CN" tvg-language="zh" tvg-chno="1" tvg-shift="0" group-title="央视" http-header="X-Token=abc=123;X-App=kankan" http-proxy="127.0.0.1:7890" socks5-proxy="",CCTV-1 综合
http://[2409:8087::1]/cctv1.m3u8
#EXTINF:-1 tvg-id="" group-title="",CCTV-2 财经
#EXTVLCOPT:http-user-agent=VLC/3.0
#EXTVLCOPT:http-referrer=https://ref.example/
http://example.com/cctv2.m3u8
#EXTINF:-1,无地址应被丢弃
#EXTINF:-1,裸分组频道
http://example.com/cctv3.m3u8
http://example.com/bare.ts
`

	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString failed: %v", err)
	}
	if len(res.URLTvgs) != 2 || res.URLTvgs[0] != "https://epg.aptv.app/" {
		t.Fatalf("unexpected urlTvgs: %+v", res.URLTvgs)
	}
	if len(res.Channels) != 4 {
		t.Fatalf("expected 4 channels, got %d: %+v", len(res.Channels), res.Channels)
	}

	c0 := res.Channels[0]
	if c0.Name() != "CCTV-1 综合" || c0.Group() != "央视" || c0.TvgID() != "cctv1" || !c0.IsIPv6() {
		t.Fatalf("unexpected channel 0: %+v", c0)
	}
	if c0[model.KeyHTTPHeader] != "X-Token=abc=123;X-App=kankan" || c0[model.KeyHTTPUserAgent] != "GlobalUA/1.0" {
		t.Fatalf("headers/UA mismatch on c0: %+v", c0)
	}

	c1 := res.Channels[1]
	if c1.Group() != "央视频道" || c1[model.KeyHTTPUserAgent] != "VLC/3.0" || c1[model.KeyHTTPReferrer] != "https://ref.example/" {
		t.Fatalf("EXTGRP/EXTVLCOPT mismatch on c1: %+v", c1)
	}

	c3 := res.Channels[3]
	if c3.Name() != model.DefaultUntitledChannel || c3.URL() != "http://example.com/bare.ts" {
		t.Fatalf("bare url mismatch on c3: %+v", c3)
	}

	// Lossless round-trip: Export -> Re-parse.
	exported := ExportM3U(res)
	if strings.Contains(exported, `socks5-proxy=""`) {
		t.Fatalf("empty attributes should not be exported:\n%s", exported)
	}
	res2, err := ParseString(exported)
	if err != nil {
		t.Fatalf("re-parse exported M3U failed: %v", err)
	}
	if len(res2.Channels) != len(res.Channels) {
		t.Fatalf("round-trip channel count changed: %d -> %d", len(res.Channels), len(res2.Channels))
	}
	if res2.Channels[0][model.KeyHTTPHeader] != c0[model.KeyHTTPHeader] || res2.Channels[1][model.KeyHTTPReferrer] != c1[model.KeyHTTPReferrer] {
		t.Fatalf("round-trip lost custom attributes: c0=%+v c1=%+v", res2.Channels[0], res2.Channels[1])
	}
}

func TestParseTXTWithGBKEncodingAndMultiRoutes(t *testing.T) {
	txt := "央视,#genre#\nCCTV-1,综合,http://a.example/1.m3u8#http://b.example/1.m3u8\n卫视频道,#genre#\n,http://c.example/no-name.ts\n"
	gbkBytes, _, err := transform.Bytes(simplifiedchinese.GB18030.NewEncoder(), []byte(txt))
	if err != nil {
		t.Fatalf("encode GB18030: %v", err)
	}

	res, err := ParseBytes(gbkBytes)
	if err != nil {
		t.Fatalf("ParseBytes GBK failed: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("expected 2 channels, got %d", len(res.Channels))
	}
	if res.Channels[0].Name() != "CCTV-1,综合" || res.Channels[0].Group() != "央视" {
		t.Fatalf("last-comma split failed: %+v", res.Channels[0])
	}
	if res.Channels[0].SubChannelCount() != 1 || res.Channels[0].SubChannels()[0].URL() != "http://b.example/1.m3u8" {
		t.Fatalf("multi-route # split failed: %+v", res.Channels[0])
	}
	if res.Channels[1].Name() != model.DefaultUntitledChannel || res.Channels[1].Group() != "卫视频道" {
		t.Fatalf("empty-name TXT fallback failed: %+v", res.Channels[1])
	}
}

func TestParseErrors(t *testing.T) {
	_, err := ParseString("#EXTM3U\n# only comments\n")
	var se *model.SourceError
	if !errors.As(err, &se) || se.Kind != model.ErrKindZeroChannels {
		t.Fatalf("expected ErrKindZeroChannels, got %v", err)
	}

	_, err = ParseString("<!DOCTYPE html><html><body>404</body></html>")
	if !errors.As(err, &se) || se.Kind != model.ErrKindInvalidContent {
		t.Fatalf("expected ErrKindInvalidContent for HTML, got %v", err)
	}
}

func TestExpandCatchupURL(t *testing.T) {
	start := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 27, 11, 30, 0, 0, time.UTC)

	got := ExpandCatchupURL("https://example.com/playback?start=${(b)timestamp}&end=${(e)timestamp}&u={utc:yyyyMMddHHmmss}&ue={utcend:yyyyMMddHHmmss}", start, end)
	want := "https://example.com/playback?start=1795773600&end=1795779000&u=20261127100000&ue=20261127113000"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestExportAndReparseMultiRoutePreservesPerRouteHeaders(t *testing.T) {
	primary := model.Channel{
		model.KeyName:          "CCTV-1 综合",
		model.KeyURL:           "http://primary.example/cctv1.m3u8",
		model.KeyGroupTitle:    "央视",
		model.KeyTvgID:         "cctv1",
		model.KeyHTTPUserAgent: "PrimaryUA/1.0",
		model.KeyHTTPReferrer:  "https://primary.ref/",
		model.KeyHTTPHeader:    "X-Route=1",
		model.KeyHTTPProxy:     "127.0.0.1:8080",
	}
	alt1 := model.Channel{
		model.KeyName:          "CCTV-1 综合",
		model.KeyURL:           "http://backup1.example/cctv1.m3u8",
		model.KeyHTTPUserAgent: "BackupUA/2.0",
		model.KeyHTTPReferrer:  "https://backup1.ref/",
		model.KeyHTTPHeader:    "X-Route=2;X-Key=abc",
		model.KeySOCKS5Proxy:   "127.0.0.1:1080",
	}
	alt2 := model.Channel{
		model.KeyName:          "CCTV-1 综合",
		model.KeyURL:           "http://backup2.example/cctv1.m3u8",
		model.KeyHTTPUserAgent: "BackupUA/3.0",
	}
	primary.SetSubChannels([]model.Channel{alt1, alt2})

	exported := ExportM3U(&model.PlaylistResult{
		Channels: []model.Channel{primary},
		URLTvgs:  []string{"https://epg.example/guide.xml"},
	})
	reparsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("reparse exported multi-route M3U: %v\n%s", err, exported)
	}
	if len(reparsed.Channels) != 1 {
		t.Fatalf("expected 1 merged channel after round-trip, got %d:\n%s", len(reparsed.Channels), exported)
	}
	got := reparsed.Channels[0]
	if got.URL() != primary.URL() || got[model.KeyHTTPUserAgent] != "PrimaryUA/1.0" || got[model.KeyHTTPProxy] != "127.0.0.1:8080" {
		t.Fatalf("primary route attributes lost: %+v", got)
	}
	subs := got.SubChannels()
	if len(subs) != 2 {
		t.Fatalf("expected 2 alternate routes after round-trip, got %d: %+v", len(subs), subs)
	}
	if subs[0].URL() != alt1.URL() ||
		subs[0][model.KeyHTTPUserAgent] != "BackupUA/2.0" ||
		subs[0][model.KeyHTTPReferrer] != "https://backup1.ref/" ||
		subs[0][model.KeyHTTPHeader] != "X-Route=2;X-Key=abc" ||
		subs[0][model.KeySOCKS5Proxy] != "127.0.0.1:1080" {
		t.Fatalf("alt1 route attributes lost: %+v", subs[0])
	}
	if subs[1].URL() != alt2.URL() || subs[1][model.KeyHTTPUserAgent] != "BackupUA/3.0" {
		t.Fatalf("alt2 route attributes lost: %+v", subs[1])
	}
}

func TestRoundTripFragmentsTitleRouteMarkerQuotesAndTXTCommaURL(t *testing.T) {
	// 1. M3U: title literally containing x-kankan-route="1", URL with fragment, and header with quotes & ampersand.
	ch1 := model.Channel{
		model.KeyName:       `CCTV-1 x-kankan-route="1"`,
		model.KeyURL:        "http://example.com/live.m3u8#token=abc&sig=1",
		model.KeyGroupTitle: "央视",
		model.KeyHTTPHeader: `X-Meta="quoted"&v=1`,
	}
	ch2 := model.Channel{
		model.KeyName:       `第二频道 x-kankan-route="1"`,
		model.KeyURL:        "http://example.com/ch2.m3u8#part=2",
		model.KeyGroupTitle: "央视",
	}
	exported := ExportM3U(&model.PlaylistResult{Channels: []model.Channel{ch1, ch2}})
	parsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("ParseString exported: %v\n%s", err, exported)
	}
	if len(parsed.Channels) != 2 {
		t.Fatalf("title containing x-kankan-route=\"1\" must stay a top-level channel, got %d:\n%s", len(parsed.Channels), exported)
	}
	if parsed.Channels[0].URL() != ch1.URL() {
		t.Fatalf("M3U URL fragment lost: got %q, want %q", parsed.Channels[0].URL(), ch1.URL())
	}
	if parsed.Channels[0][model.KeyHTTPHeader] != ch1[model.KeyHTTPHeader] {
		t.Fatalf("quoted header corrupted on round-trip: got %q, want %q", parsed.Channels[0][model.KeyHTTPHeader], ch1[model.KeyHTTPHeader])
	}
	if parsed.Channels[1].Name() != ch2.Name() || parsed.Channels[1].URL() != ch2.URL() {
		t.Fatalf("ch2 mismatch: %+v", parsed.Channels[1])
	}

	// 2. TXT: preserves URL fragments, multi-route with fragments, AND commas inside URLs.
	txt := "测试,#genre#\n" +
		"带锚点,http://a.example/live.m3u8#sec=1#http://b.example/live.m3u8#sec=2\n" +
		"News,Part 1,http://example.test/live?a=1,2\n"
	txtRes, err := ParseString(txt)
	if err != nil {
		t.Fatalf("ParseString TXT: %v", err)
	}
	if len(txtRes.Channels) != 2 {
		t.Fatalf("expected 2 TXT channels, got %d: %+v", len(txtRes.Channels), txtRes.Channels)
	}
	if txtRes.Channels[0].URL() != "http://a.example/live.m3u8#sec=1" ||
		txtRes.Channels[0].SubChannelCount() != 1 ||
		txtRes.Channels[0].SubChannels()[0].URL() != "http://b.example/live.m3u8#sec=2" {
		t.Fatalf("TXT URL fragment / multi-route mismatch: %+v", txtRes.Channels[0])
	}
	if txtRes.Channels[1].Name() != "News,Part 1" || txtRes.Channels[1].URL() != "http://example.test/live?a=1,2" {
		t.Fatalf("TXT URL with comma mismatch: %+v", txtRes.Channels[1])
	}

	// 3. Strict URL validation rejects malformed hosts / whitespace.
	if IsSupportedStreamURL("http://not a host/") {
		t.Fatal("expected IsSupportedStreamURL to reject whitespace in host")
	}
	if IsValidHTTPURL("not a URL") || IsValidHTTPURL("rtsp://example.com/live") {
		t.Fatal("expected IsValidHTTPURL to reject non-HTTP and malformed URLs")
	}
	if !IsValidHTTPURL("https://example.com:8443/live.m3u") {
		t.Fatal("expected valid HTTPS URL accepted")
	}
}

func TestRound3AttributeBoundaryTXTQueryURLCRLFAndEmptyPort(t *testing.T) {
	// 1. Prefixed custom attributes must never override real attributes or fake route markers.
	input := "#EXTM3U\n" +
		`#EXTINF:-1 custom-tvg-id="bad" tvg-id="good" group-title="央视",CCTV-1` + "\n" +
		"http://example.com/1.m3u8\n" +
		`#EXTINF:-1 foo-x-kankan-route="1" group-title="卫视",独立频道` + "\n" +
		"http://example.com/2.m3u8\n"
	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("foo-x-kankan-route must not fold channel into previous routes, got %d channels", len(res.Channels))
	}
	if res.Channels[0].TvgID() != "good" {
		t.Fatalf("custom-tvg-id overrode tvg-id: got %q, want good", res.Channels[0].TvgID())
	}

	// 2. TXT URL containing a comma followed by another URL in query keeps full URL.
	txtRes, err := ParseString("News,http://a.example/live?next=1,http://b.example/x\n")
	if err != nil {
		t.Fatalf("ParseString TXT query URL: %v", err)
	}
	if len(txtRes.Channels) != 1 || txtRes.Channels[0].Name() != "News" || txtRes.Channels[0].URL() != "http://a.example/live?next=1,http://b.example/x" {
		t.Fatalf("TXT comma+URL query mismatch: %+v", txtRes.Channels)
	}

	// 3. Export preserves leading/trailing CR/LF in attribute values via reversible escaping.
	chWithCRLF := model.Channel{
		model.KeyName:       "CRLF Test",
		model.KeyURL:        "http://example.com/crlf.m3u8",
		model.KeyHTTPHeader: "\r\nX-Line=1\nX-Line=2\r\n",
	}
	exported := ExportM3U(&model.PlaylistResult{Channels: []model.Channel{chWithCRLF}})
	reparsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("reparse CRLF export: %v", err)
	}
	if reparsed.Channels[0][model.KeyHTTPHeader] != chWithCRLF[model.KeyHTTPHeader] {
		t.Fatalf("leading/trailing CR/LF lost: got %q, want %q", reparsed.Channels[0][model.KeyHTTPHeader], chWithCRLF[model.KeyHTTPHeader])
	}

	// 4. Empty ports and out-of-range ports rejected.
	for _, bad := range []string{
		"http://example.com:/live.ts",
		"http://[::1]:/live.ts",
		"http://example.com:99999/live.ts",
	} {
		if IsSupportedStreamURL(bad) {
			t.Fatalf("expected IsSupportedStreamURL to reject %q", bad)
		}
		if IsValidHTTPURL(bad) {
			t.Fatalf("expected IsValidHTTPURL to reject %q", bad)
		}
	}
}

func TestRound4TXTBareCommaNamedGenreAndHeaderCRLF(t *testing.T) {
	// 1. Bare URL with comma + second URL in query must NOT be split into name + second URL.
	txt := "央视,#genre#\n" +
		"http://a.example/live?next=1,http://b.example/x\n" +
		"News,http://a.example/live?x=1,#genre#\n" +
		"http://a.example/live?bare=1,#genre#\n"
	res, err := ParseString(txt)
	if err != nil {
		t.Fatalf("ParseString TXT failed: %v", err)
	}
	if len(res.Channels) != 3 {
		t.Fatalf("expected 3 channels, got %d: %+v", len(res.Channels), res.Channels)
	}
	if res.Channels[0].URL() != "http://a.example/live?next=1,http://b.example/x" || res.Channels[0].Group() != "央视" {
		t.Fatalf("bare comma URL misclassified: %+v", res.Channels[0])
	}
	if res.Channels[1].Name() != "News" || res.Channels[1].URL() != "http://a.example/live?x=1,#genre#" || res.Channels[1].Group() != "央视" {
		t.Fatalf("named URL ending in ,#genre# misclassified: %+v", res.Channels[1])
	}
	if res.Channels[2].URL() != "http://a.example/live?bare=1,#genre#" || res.Channels[2].Group() != "央视" {
		t.Fatalf("bare URL ending in ,#genre# misclassified: %+v", res.Channels[2])
	}

	// 2. M3U url-tvg header must preserve leading/trailing CR/LF across ExportM3U -> ParseString.
	orig := &model.PlaylistResult{
		URLTvgs: []string{"\r\nhttps://epg.example/guide.xml\n"},
		Channels: []model.Channel{
			{model.KeyName: "Ch1", model.KeyURL: "http://a.example/1.m3u8"},
		},
	}
	exported := ExportM3U(orig)
	reparsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("reparse url-tvg CRLF: %v", err)
	}
	if len(reparsed.URLTvgs) != 1 || reparsed.URLTvgs[0] != orig.URLTvgs[0] {
		t.Fatalf("url-tvg CR/LF lost: got %q, want %q", reparsed.URLTvgs, orig.URLTvgs)
	}
}

func TestRound5MultilineTitleM3URoundTrip(t *testing.T) {
	orig := &model.PlaylistResult{
		Channels: []model.Channel{
			{model.KeyName: "News\nHD", model.KeyURL: "http://a.example/1.m3u8", model.KeyGroupTitle: "新闻"},
			{model.KeyName: "Sports\r\n4K", model.KeyURL: "http://a.example/2.m3u8", model.KeyGroupTitle: "体育"},
			{model.KeyName: "Normal Title", model.KeyURL: "http://a.example/3.m3u8", model.KeyGroupTitle: "综合"},
		},
	}
	exported := ExportM3U(orig)
	// Ensure exported M3U has no raw newline splitting an #EXTINF line (3 channels = 1 header + 6 lines).
	if strings.Contains(exported, "News\nHD") {
		t.Fatalf("ExportM3U wrote raw newline into #EXTINF title:\n%s", exported)
	}
	reparsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("ParseString exported multiline title M3U: %v", err)
	}
	if len(reparsed.Channels) != 3 {
		t.Fatalf("expected 3 channels, got %d", len(reparsed.Channels))
	}
	if reparsed.Channels[0].Name() != "News\nHD" {
		t.Fatalf("multiline LF title truncated: got %q, want %q", reparsed.Channels[0].Name(), "News\nHD")
	}
	if reparsed.Channels[1].Name() != "Sports\r\n4K" {
		t.Fatalf("multiline CRLF title truncated: got %q, want %q", reparsed.Channels[1].Name(), "Sports\r\n4K")
	}
	if reparsed.Channels[2].Name() != "Normal Title" {
		t.Fatalf("normal title changed: got %q", reparsed.Channels[2].Name())
	}
}

func TestRound6LinearAlternateRoutesImport(t *testing.T) {
	subs := make([]model.Channel, 4000)
	for i := range subs {
		subs[i] = model.Channel{
			model.KeyName:       "MultiRoute",
			model.KeyURL:        fmt.Sprintf("http://route%d.example/live.m3u8", i+1),
			model.KeyGroupTitle: "测试",
		}
	}
	ch := model.Channel{
		model.KeyName:       "MultiRoute",
		model.KeyURL:        "http://route0.example/live.m3u8",
		model.KeyGroupTitle: "测试",
	}
	ch.SetSubChannels(subs)
	exported := ExportM3U(&model.PlaylistResult{Channels: []model.Channel{ch}})

	start := time.Now()
	reparsed, err := ParseString(exported)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("reparse 4000 alternate routes: %v", err)
	}
	if len(reparsed.Channels) != 1 || len(reparsed.Channels[0].SubChannels()) != 4000 {
		t.Fatalf("expected 1 channel with 4000 sub-channels, got %d / %d", len(reparsed.Channels), len(reparsed.Channels[0].SubChannels()))
	}
	// Race instrumentation and a busy test runner can push the linear path past 500 ms.
	if elapsed > 5*time.Second {
		t.Fatalf("parsing 4000 alternate routes took %v (quadratic regression)", elapsed)
	}
}

func TestRound7MalformedM3UEntryDoesNotLeakMetadata(t *testing.T) {
	input := "#EXTM3U\n" +
		`#EXTINF:-1 http-user-agent="first-only" group-title="BrokenGrp",Broken entry` + "\n" +
		"not-a-url\n" +
		"https://example.test/valid.ts\n"
	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString failed: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("expected 1 valid channel, got %d: %+v", len(res.Channels), res.Channels)
	}
	ch := res.Channels[0]
	if ch.URL() != "https://example.test/valid.ts" {
		t.Fatalf("unexpected url: %q", ch.URL())
	}
	if ch.Name() != model.DefaultUntitledChannel || ch[model.KeyHTTPUserAgent] != "" || ch.Group() != model.DefaultUncategorizedGroup {
		t.Fatalf("malformed M3U entry leaked metadata onto next stream: %+v", ch)
	}
}

func TestRound8MalformedPrimaryDoesNotAttachAltRouteToPrecedingChannel(t *testing.T) {
	// Case A: valid channel 1, malformed second primary ("not-a-url"), then x-kankan-route="1".
	input := "#EXTM3U\n" +
		"#EXTINF:-1,FirstCh\n" +
		"https://example.test/first.ts\n" +
		"#EXTINF:-1,BrokenPrimary\n" +
		"not-a-url\n" +
		`#EXTINF:-1 x-kankan-route="1" http-user-agent="AltOnlyUA",BrokenPrimary` + "\n" +
		"https://example.test/broken-alt.ts\n"
	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString failed: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("expected 2 separate channels (alt route must not attach to FirstCh), got %d: %+v", len(res.Channels), res.Channels)
	}
	if len(res.Channels[0].SubChannels()) != 0 || res.Channels[0][model.KeyHTTPUserAgent] != "" {
		t.Fatalf("FirstCh was contaminated by malformed primary's alt route: %+v subs=%+v", res.Channels[0], res.Channels[0].SubChannels())
	}
	if res.Channels[1].URL() != "https://example.test/broken-alt.ts" || res.Channels[1][model.KeyHTTPUserAgent] != "AltOnlyUA" {
		t.Fatalf("orphaned alt route lost its own metadata: %+v", res.Channels[1])
	}

	// Case B: valid channel 1, dangling #EXTINF with NO URL line at all, then x-kankan-route="1".
	inputDangling := "#EXTM3U\n" +
		"#EXTINF:-1,FirstCh\n" +
		"https://example.test/first.ts\n" +
		"#EXTINF:-1,MissingURLPrimary\n" +
		`#EXTINF:-1 x-kankan-route="1",MissingURLAlt` + "\n" +
		"https://example.test/dangling-alt.ts\n"
	resD, err := ParseString(inputDangling)
	if err != nil {
		t.Fatalf("ParseString dangling failed: %v", err)
	}
	if len(resD.Channels) != 2 || len(resD.Channels[0].SubChannels()) != 0 {
		t.Fatalf("dangling #EXTINF attached alt route to FirstCh: channels=%d subs=%+v", len(resD.Channels), resD.Channels[0].SubChannels())
	}

	// Case C: normal valid primary + x-kankan-route="1" still attaches as a sub-channel.
	inputValid := "#EXTM3U\n" +
		"#EXTINF:-1,FirstCh\n" +
		"https://example.test/first.ts\n" +
		`#EXTINF:-1 x-kankan-route="1",FirstCh` + "\n" +
		"https://example.test/first-backup.ts\n"
	resV, err := ParseString(inputValid)
	if err != nil {
		t.Fatalf("ParseString valid alt failed: %v", err)
	}
	if len(resV.Channels) != 1 || len(resV.Channels[0].SubChannels()) != 1 {
		t.Fatalf("valid alt route failed to attach: channels=%d subs=%d", len(resV.Channels), len(resV.Channels[0].SubChannels()))
	}
}

func TestTXTRelativeURLWithCommasInQuery(t *testing.T) {
	base, err := url.Parse("https://example.com/lists/main.txt")
	if err != nil {
		t.Fatal(err)
	}
	playlist := "News, Local,streams/live.m3u8?ids=1,2\nstreams/music.m3u8?ids=3,4\nOther,https://example.com/other\n"
	res, err := ParseBytesWithBase([]byte(playlist), base)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Channels) != 3 {
		t.Fatalf("parsed %d channels: %v", len(res.Channels), res.Channels)
	}
	if ch := res.Channels[0]; ch.Name() != "News, Local" || ch.URL() != "https://example.com/lists/streams/live.m3u8?ids=1,2" {
		t.Errorf("named relative URL = %v", ch)
	}
	if ch := res.Channels[1]; ch.Name() != model.DefaultUntitledChannel || ch.URL() != "https://example.com/lists/streams/music.m3u8?ids=3,4" {
		t.Errorf("bare relative URL = %v", ch)
	}
}

func TestExportParseRoundTripMediaMetadata(t *testing.T) {
	ch := model.Channel{
		model.KeyName:             "B站视频",
		model.KeyURL:              "https://example.com/vod/video.m4s",
		model.KeyMediaMode:        "vod",
		model.KeyMediaDurationSec: "312.5",
		model.KeyMediaID:          "bilibili:BV123:42",
	}
	ch.EnsureKey()
	exported := ExportM3U(&model.PlaylistResult{Channels: []model.Channel{ch}})
	if !strings.Contains(exported, "#EXTINF:312.5 ") {
		t.Fatalf("exported VOD without standard duration: %s", exported)
	}
	parsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("ParseString exported: %v", err)
	}
	if len(parsed.Channels) != 1 {
		t.Fatalf("got %d channels, want 1", len(parsed.Channels))
	}
	got := parsed.Channels[0]
	if !got.IsMediaVOD() || got.MediaDuration() != 312500*1e6 || got.MediaID() != ch.MediaID() {
		t.Fatalf("round-trip media metadata lost: mode=%q dur=%q (%v)", got[model.KeyMediaMode], got[model.KeyMediaDurationSec], got.MediaDuration())
	}
}

func TestImportStandardExtInfDuration(t *testing.T) {
	cases := []struct {
		header, mode, duration, exported string
	}{
		{`#EXTINF:45.25 tvg-id="clip"`, "vod", "45.25", "45.25"},
		{`#EXTINF 60`, "vod", "60", "60"},
		{`#EXTINF:30 media-mode="live"`, "live", "", "-1"},
		{`#EXTINF:30 media-mode="vod"`, "vod", "", "-1"},
		{`#EXTINF:30 media-mode="vod" media-duration-sec="12.5"`, "vod", "12.5", "12.5"},
		{`#EXTINF:30 media-duration-sec="13"`, "", "13", "-1"},
		{`#EXTINF:0`, "", "", "-1"},
		{`#EXTINF:-1`, "", "", "-1"},
		{`#EXTINF:NaN`, "", "", "-1"},
		{`#EXTINF:+Inf`, "", "", "-1"},
	}
	for _, tc := range cases {
		t.Run(tc.header, func(t *testing.T) {
			parsed, err := ParseString("#EXTM3U\n" + tc.header + ",Film\nhttps://example.com/media.mp4\n")
			if err != nil {
				t.Fatal(err)
			}
			if len(parsed.Channels) != 1 {
				t.Fatalf("parsed %+v", parsed.Channels)
			}
			ch := parsed.Channels[0]
			if ch[model.KeyMediaMode] != tc.mode || ch[model.KeyMediaDurationSec] != tc.duration {
				t.Fatalf("parsed %+v, want mode %q and duration %q", ch, tc.mode, tc.duration)
			}
			line := strings.SplitN(ExportM3U(parsed), "\n", 3)[1]
			if duration := strings.SplitN(strings.TrimPrefix(line, "#EXTINF:"), " ", 2)[0]; duration != tc.exported {
				t.Fatalf("exported %q, want %s", line, tc.exported)
			}
		})
	}
}

func TestKodiHeadersAndGlobalShift(t *testing.T) {
	result, err := ParseString(`#EXTM3U tvg-shift="2"
#EXTINF:-1,First
#KODIPROP:inputstream.adaptive.common_headers=User-Agent=Kodi&X-Common=one%20two
#KODIPROP:inputstream.adaptive.manifest_headers=Referer=https%3A%2F%2Fexample.test&X-Manifest=manifest
https://example.test/first
#EXTINF:-1 tvg-shift="0",Second
https://example.test/second
`)
	if err != nil || len(result.Channels) != 2 {
		t.Fatalf("playlist = %+v, %v", result, err)
	}
	first, second := result.Channels[0], result.Channels[1]
	headers := ParseCustomHeaders(first[model.KeyHTTPHeader])
	if first[model.KeyTvgShift] != "2" ||
		first[model.KeyHTTPUserAgent] != "Kodi" || first[model.KeyHTTPReferrer] != "https://example.test" ||
		headers["X-Common"] != "one two" || headers["X-Manifest"] != "manifest" {
		t.Fatalf("first = %+v, headers = %+v", first, headers)
	}
	if second[model.KeyTvgShift] != "0" || second[model.KeyHTTPHeader] != "" {
		t.Fatalf("second = %+v", second)
	}
}

func TestM3UImportsSRTAndMMST(t *testing.T) {
	const srt = "srt://example.test:9000"
	const mmst = "mmst://example.test/radio"
	got, err := ParseString("#EXTM3U\n#EXTINF:-1,First\n" + srt + "\n#EXTINF:-1,Second\n" + mmst + "\n")
	if err != nil || len(got.Channels) != 2 || got.Channels[0].URL() != srt || got.Channels[1].URL() != mmst {
		t.Fatalf("playlist = %+v, %v", got, err)
	}
}

func TestExportRoundTripSplitFusionWithEmptyPrimaryURL(t *testing.T) {
	fusion := model.Channel{model.KeyName: "Fusion", model.KeyIsFusion: "1",
		model.KeyFusionVideo: "https://example.test/video", model.KeyFusionAudio: "https://example.test/audio"}
	alternate := fusion.Clone()
	alternate[model.KeyFusionAudio] = "https://example.test/audio2"
	fusion.SetSubChannels([]model.Channel{alternate})
	data, exported, skipped := ExportM3UWithStats(&model.PlaylistResult{Channels: []model.Channel{fusion}})
	if exported != 2 || skipped != 0 || !strings.Contains(data, "\nhttps://example.test/video\n") {
		t.Fatalf("export = %d, skipped = %d, data = %q", exported, skipped, data)
	}
	got, err := ParseString(data)
	if err != nil || len(got.Channels) != 1 {
		t.Fatalf("reimport = %+v, %v", got, err)
	}
	ch := got.Channels[0]
	subs := ch.SubChannels()
	if ch.URL() != "" || ch.FusionIdentity() != fusion.FusionIdentity() || len(subs) != 1 ||
		subs[0].URL() != "" || subs[0].FusionIdentity() != alternate.FusionIdentity() {
		t.Fatalf("reimported fusion = %+v, routes = %+v", ch, subs)
	}
}

func TestPlaylistSocks5ProxyOptionIsNotAnHTTPHeader(t *testing.T) {
	const proxy = "socks5://alice:pw@127.0.0.1:1080"
	playlists := map[string]string{
		"pipe":     "#EXTM3U\n#EXTINF:-1,Pipe\nhttps://example.test/live.m3u8|socks5-proxy=" + proxy + "\n",
		"vlcopt":   "#EXTM3U\n#EXTVLCOPT:socks5-proxy=" + proxy + "\n#EXTINF:-1,VLC\nhttps://example.test/live.m3u8\n",
		"kodiprop": "#EXTM3U\n#KODIPROP:socks5-proxy=" + proxy + "\n#EXTINF:-1,Kodi\nhttps://example.test/live.m3u8\n",
		"kodiheaders": "#EXTM3U\n#KODIPROP:inputstream.adaptive.stream_headers=socks5-proxy=" + proxy +
			"\n#EXTINF:-1,Kodi\nhttps://example.test/live.m3u8\n",
	}
	for name, playlist := range playlists {
		t.Run(name, func(t *testing.T) {
			res, err := ParseString(playlist)
			if err != nil || len(res.Channels) != 1 {
				t.Fatalf("parse = %+v, %v", res, err)
			}
			ch := res.Channels[0]
			if got := ch[model.KeySOCKS5Proxy]; got != proxy {
				t.Errorf("socks5-proxy = %q, want %q", got, proxy)
			}
			if hdr := ch[model.KeyHTTPHeader]; hdr != "" {
				t.Errorf("socks5-proxy leaked into http-header: %q", hdr)
			}
		})
	}
}

func TestTXTSkipsSpacelessProtocolRelativeBanners(t *testing.T) {
	base, err := url.Parse("https://example.com/lists/main.txt")
	if err != nil {
		t.Fatal(err)
	}
	playlist := "//-----央视频道-----\n" +
		"//=====\n" +
		"//cdn.example.com/live.m3u8\n" +
		"News,https://example.com/news.m3u8\n"
	res, err := ParseBytesWithBase([]byte(playlist), base)
	if err != nil {
		t.Fatalf("ParseBytesWithBase: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("parsed %d channels, want 2: %+v", len(res.Channels), res.Channels)
	}
	if ch := res.Channels[0]; ch.Name() != model.DefaultUntitledChannel || ch.URL() != "https://cdn.example.com/live.m3u8" {
		t.Errorf("protocol-relative stream = %v", ch)
	}
	if ch := res.Channels[1]; ch.Name() != "News" || ch.URL() != "https://example.com/news.m3u8" {
		t.Errorf("named stream = %v", ch)
	}
}

func TestTXTAcceptsProtocolRelativeRootAuthorities(t *testing.T) {
	base, err := url.Parse("https://example.com/lists/main.txt")
	if err != nil {
		t.Fatal(err)
	}
	playlist := "//root.example.test:8080\n" +
		"//stream.example.test|User-Agent=Player\n" +
		"//CCTV|User-Agent=Banner\n" +
		"//---\n" +
		"//cdn.example.test/live.m3u8\n" +
		"//[2001:db8::1]:8080\n" +
		"//127.0.0.1:8080\n"
	res, err := ParseBytesWithBase([]byte(playlist), base)
	if err != nil {
		t.Fatalf("ParseBytesWithBase: %v", err)
	}
	want := []string{
		"https://root.example.test:8080",
		"https://stream.example.test",
		"https://cdn.example.test/live.m3u8",
		"https://[2001:db8::1]:8080",
		"https://127.0.0.1:8080",
	}
	if len(res.Channels) != len(want) {
		t.Fatalf("parsed %d channels, want %d: %+v", len(res.Channels), len(want), res.Channels)
	}
	for i, value := range want {
		if got := res.Channels[i].URL(); got != value {
			t.Errorf("channel %d URL = %q, want %q", i, got, value)
		}
	}
	if got := res.Channels[1][model.KeyHTTPUserAgent]; got != "Player" {
		t.Errorf("root stream user agent = %q, want Player", got)
	}
}

func TestExportDropsCatchupSourcePathAndEncodedQueryCredentials(t *testing.T) {
	credentialSources := []string{
		"timeshift/alice/pw/60/{utc}/7.ts",
		"https://portal.example.test/timeshift/alice/pw/60/${(b)%Y-%m-%d}/7.ts",
		"/timeshift/alice/pw/60/2026-01-01/7.ts",
		"http://portal.example.test/live/alice/pw/1.ts",
		"http://portal.example.test/movie/alice/pw/9.mkv",
		"http://portal.example.test/series/alice/pw/s1/e1.mkv",
		"?%74oken=sample",
		"?start=1&token=sample",
		"&token=sample",
		"?pass%77ord=sample",
	}
	for _, source := range credentialSources {
		playlistLevel := ExportM3U(&model.PlaylistResult{CatchupSource: source})
		if strings.Contains(playlistLevel, "catchup-source=") || strings.Contains(playlistLevel, "alice") ||
			strings.Contains(playlistLevel, "token") || strings.Contains(playlistLevel, "sample") {
			t.Errorf("playlist catchup-source %q leaked: %s", source, playlistLevel)
		}
		channelLevel := ExportM3U(&model.PlaylistResult{Channels: []model.Channel{{
			model.KeyName:          "Secret",
			model.KeyURL:           "https://example.test/live.m3u8",
			model.KeyCatchupSource: source,
		}}})
		if strings.Contains(channelLevel, "catchup-source=") || strings.Contains(channelLevel, "alice") {
			t.Errorf("channel catchup-source %q leaked: %s", source, channelLevel)
		}
	}

	cleanSources := []string{
		"?playseek=${(b)yyyyMMddHHmmss}",
		"&start=${(b)timestamp}&end=${(e)timestamp}",
		"https://portal.example.test/archive?start=${(b)yyyyMMddHHmmss}",
		"https://example.test/archive/${(b)%Y-%m-%d}.ts",
	}
	for _, source := range cleanSources {
		out := ExportM3U(&model.PlaylistResult{
			CatchupSource: source,
			Channels: []model.Channel{{
				model.KeyName:          "Clean",
				model.KeyURL:           "https://example.test/live.m3u8",
				model.KeyCatchupSource: source,
			}},
		})
		if count := strings.Count(out, `catchup-source="`+escapeAttr(source)+`"`); count != 2 {
			t.Errorf("clean catchup-source %q appeared %d times, want it in both attributes: %s", source, count, out)
		}
	}
}

func TestPlaylistProxyOptionKeepsURIEscapesAndExportDropsCredentials(t *testing.T) {
	const uriProxy = "socks5://name%2Fchild:zzzpw@proxy.example.test:1080"
	res, err := ParseString("#EXTM3U\n#EXTINF:-1,Pipe\nhttps://example.test/live.m3u8|socks5-proxy=" + uriProxy + "\n")
	if err != nil || len(res.Channels) != 1 {
		t.Fatalf("parse = %+v, %v", res, err)
	}
	if got := res.Channels[0][model.KeySOCKS5Proxy]; got != uriProxy {
		t.Fatalf("socks5-proxy = %q, want the URI with escapes preserved", got)
	}
	if out := ExportM3U(res); strings.Contains(out, "socks5-proxy") || strings.Contains(out, "zzzpw") {
		t.Fatalf("export leaked an escaped proxy credential: %s", out)
	}

	const bareProxy = "name%2Fchild:pw@proxy.example.test:1080"
	res, err = ParseString("#EXTM3U\n#EXTINF:-1,Bare\nhttps://example.test/live.m3u8|socks5-proxy=" + bareProxy + "\n")
	if err != nil || len(res.Channels) != 1 {
		t.Fatalf("parse bare proxy = %+v, %v", res, err)
	}
	gotBareProxy := res.Channels[0][model.KeySOCKS5Proxy]
	if gotBareProxy != bareProxy {
		t.Fatalf("bare socks5-proxy = %q, want %q", gotBareProxy, bareProxy)
	}
	proxy, err := url.Parse("socks5://" + gotBareProxy)
	if err != nil || proxy.User.Username() != "name/child" || proxy.Host != "proxy.example.test:1080" {
		t.Fatalf("parse imported SOCKS URI = %v, %v", proxy, err)
	}
	if out := ExportM3U(res); strings.Contains(out, "socks5-proxy") || strings.Contains(out, "name%2Fchild") {
		t.Fatalf("export leaked a scheme-less proxy credential: %s", out)
	}

	// A fully percent-encoded proxy option still decodes exactly once.
	const encoded = "socks5%3A%2F%2Fname%3Azzzpw%40proxy.example.test%3A1080"
	res, err = ParseString("#EXTM3U\n#EXTINF:-1,Encoded\nhttps://example.test/live.m3u8|socks5-proxy=" + encoded + "\n")
	if err != nil || len(res.Channels) != 1 {
		t.Fatalf("parse encoded = %+v, %v", res, err)
	}
	if got := res.Channels[0][model.KeySOCKS5Proxy]; got != "socks5://name:zzzpw@proxy.example.test:1080" {
		t.Fatalf("decoded socks5-proxy = %q", got)
	}

	// A proxy value whose authority was already corrupted into a path still
	// must never be written to a plain-text export.
	corrupted := &model.PlaylistResult{Channels: []model.Channel{{
		model.KeyName:        "Corrupt",
		model.KeyURL:         "https://example.test/live.m3u8",
		model.KeySOCKS5Proxy: "socks5://name/child:zzzpw@proxy.example.test:1080",
	}}}
	if out := ExportM3U(corrupted); strings.Contains(out, "socks5-proxy") || strings.Contains(out, "zzzpw") {
		t.Fatalf("export leaked a malformed credential-bearing proxy: %s", out)
	}
}

func TestWindowsExtendedLengthPathIsNotTreatedAsUNC(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("playlistPathLocality uses the Windows drive-type API")
	}
	plainLocal, plainKnown := playlistPathLocality(`C:\Windows`)
	extLocal, extKnown := playlistPathLocality(`\\?\C:\Windows`)
	if extKnown != plainKnown || extLocal != plainLocal {
		t.Fatalf(`\\?\C:\Windows locality = (%t, %t), want the C: drive result (%t, %t)`,
			extLocal, extKnown, plainLocal, plainKnown)
	}
	if local, known := playlistPathLocality(`\\server\share\playlist.txt`); local || !known {
		t.Fatalf(`UNC locality = (%t, %t), want (false, true)`, local, known)
	}
}

func TestExportDropsCredentialsFromArtworkAndReferer(t *testing.T) {
	ch := model.Channel{
		model.KeyURL:           "https://example.test/channel.m3u8",
		model.KeyHTTPReferrer:  "https://account:fixture-pass@ref.example.test/",
		model.KeyTvgLogo:       "https://example.test/series/account/fixture-pass/10.png",
		model.KeyCatchupSource: "?start=0;%61uth_token=fixture-token",
	}
	out := ExportM3U(&model.PlaylistResult{Channels: []model.Channel{ch}})
	for _, key := range []string{model.KeyHTTPReferrer, model.KeyTvgLogo, model.KeyCatchupSource} {
		if strings.Contains(out, key+"=") {
			t.Errorf("credential-bearing attribute %s was exported", key)
		}
	}
	ch[model.KeyHTTPReferrer] = "https://ref.example.test/?watch=1"
	ch[model.KeyTvgLogo] = "https://example.test/artwork/logo@2x.png"
	out = ExportM3U(&model.PlaylistResult{Channels: []model.Channel{ch}})
	for _, key := range []string{model.KeyHTTPReferrer, model.KeyTvgLogo} {
		if !strings.Contains(out, ch[key]) {
			t.Errorf("public %s was dropped", key)
		}
	}
}
