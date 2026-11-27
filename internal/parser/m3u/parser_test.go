package m3u

import (
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"

	"kankan/internal/model"
)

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
