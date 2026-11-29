package m3u

import (
	"strconv"
	"testing"
	"time"

	"kankan/internal/model"
)

// TestRound59VLCUserAgentBeforeExtInfIsPreserved covers APTV Ch. 5.1: player
// options are accumulated before the entry header, so "#EXTVLCOPT ..." written
// above "#EXTINF" must still reach the channel that follows it.
func TestRound59VLCUserAgentBeforeExtInfIsPreserved(t *testing.T) {
	input := "#EXTM3U\n" +
		"#EXTVLCOPT:http-user-agent=VLCUA/1.0\n" +
		"#EXTVLCOPT:http-referrer=https://ref.example/\n" +
		"#EXTINF:-1,选项在前\n" +
		"http://a.example/first.m3u8\n" +
		"#EXTINF:-1,后续频道\n" +
		"http://a.example/second.m3u8\n"
	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("channels = %d, want 2", len(res.Channels))
	}
	first := res.Channels[0]
	if first[model.KeyHTTPUserAgent] != "VLCUA/1.0" {
		t.Fatalf("#EXTVLCOPT UA before #EXTINF was lost: %+v", first)
	}
	if first[model.KeyHTTPReferrer] != "https://ref.example/" {
		t.Fatalf("#EXTVLCOPT referrer before #EXTINF was lost: %+v", first)
	}
	// The option is consumed by the first stream URL and must not leak onward.
	second := res.Channels[1]
	if ua := second[model.KeyHTTPUserAgent]; ua != "" {
		t.Fatalf("consumed #EXTVLCOPT UA leaked into the next entry: %q", ua)
	}
	if ref := second[model.KeyHTTPReferrer]; ref != "" {
		t.Fatalf("consumed #EXTVLCOPT referrer leaked into the next entry: %q", ref)
	}
}

// TestRound59VLCUserAgentBetweenExtInfAndURL keeps per-entry options working.
func TestRound59VLCUserAgentBetweenExtInfAndURL(t *testing.T) {
	input := "#EXTM3U\n" +
		"#EXTINF:-1,行内选项\n" +
		"#EXTVLCOPT:http-user-agent=INLINE/2.0\n" +
		"http://a.example/inline.m3u8\n"
	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 1 || res.Channels[0][model.KeyHTTPUserAgent] != "INLINE/2.0" {
		t.Fatalf("per-entry #EXTVLCOPT was lost: %+v", res.Channels)
	}
}

// TestRound59OrphanExtInfClearsStaleVLCOptions covers the other half of APTV
// Ch. 5.1: an #EXTINF that never receives a URL is discarded together with the
// options accumulated for it, so they cannot attach to the next channel.
func TestRound59OrphanExtInfClearsStaleVLCOptions(t *testing.T) {
	input := "#EXTM3U\n" +
		"#EXTVLCOPT:http-user-agent=STALE/1.0\n" +
		"#EXTVLCOPT:http-referrer=https://stale.example/\n" +
		"#EXTINF:-1,被丢弃的条目\n" +
		"#EXTINF:-1,真正频道\n" +
		"http://a.example/real.m3u8\n"
	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("channels = %d, want 1: %+v", len(res.Channels), res.Channels)
	}
	ch := res.Channels[0]
	if ch.Name() != "真正频道" {
		t.Fatalf("channel name = %q, want 真正频道", ch.Name())
	}
	if ua := ch[model.KeyHTTPUserAgent]; ua != "" {
		t.Fatalf("stale #EXTVLCOPT UA leaked past an orphan #EXTINF: %q", ua)
	}
	if ref := ch[model.KeyHTTPReferrer]; ref != "" {
		t.Fatalf("stale #EXTVLCOPT referrer leaked past an orphan #EXTINF: %q", ref)
	}
}

// TestRound59EXTXAptvMetadataParsedAndIgnored covers APTV Ch. 5.2: #EXTXAptv
// lines are APTV's private extension metadata. Their key/value attributes are
// parsed as metadata, never as #EXTINF attributes, so they cannot override or
// size the next channel.
func TestRound59EXTXAptvMetadataParsedAndIgnored(t *testing.T) {
	input := "#EXTM3U\n" +
		`#EXTXAptv tvg-id="metadata-id" logo="ignored" epg="ignored"` + "\n" +
		`#EXTINF:-1 tvg-id="real-id" group-title="扩展组",真实频道` + "\n" +
		"http://a.example/ext.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"inline\",行内扩展\n" +
		`#EXTXAptv http-user-agent="ignored" catchup="append"` + "\n" +
		"http://a.example/inline-ext.m3u8\n" +
		`#EXTXAptv:tvg-id="colon-metadata" logo="ignored"` + "\n" +
		"#EXTINF:-1,冒号扩展\n" +
		"http://a.example/colon-ext.m3u8\n"
	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(res.Channels) != 3 {
		t.Fatalf("channels = %d, want 3: %+v", len(res.Channels), res.Channels)
	}
	first := res.Channels[0]
	if first.TvgID() != "real-id" {
		t.Fatalf("#EXTXAptv attribute overrode #EXTINF: tvg-id = %q", first.TvgID())
	}
	if first.Name() != "真实频道" || first.Group() != "扩展组" {
		t.Fatalf("#EXTXAptv disturbed the next entry: %+v", first)
	}
	if first[model.KeyTvgLogo] != "" {
		t.Fatalf("#EXTXAptv logo leaked into the channel: %+v", first)
	}
	second := res.Channels[1]
	if second.TvgID() != "inline" {
		t.Fatalf("inline #EXTXAptv overrode #EXTINF: tvg-id = %q", second.TvgID())
	}
	if second[model.KeyHTTPUserAgent] != "" || second[model.KeyCatchup] != "" {
		t.Fatalf("inline #EXTXAptv attributes leaked into the channel: %+v", second)
	}
	if second.URL() != "http://a.example/inline-ext.m3u8" {
		t.Fatalf("unexpected URL after inline #EXTXAptv: %q", second.URL())
	}
	third := res.Channels[2]
	if third.Name() != "冒号扩展" || third.TvgID() != "" || third[model.KeyTvgLogo] != "" {
		t.Fatalf("colon-form #EXTXAptv metadata leaked into the channel: %+v", third)
	}
}

// TestRound59CatchupLengthHeuristic covers APTV Ch. 5.5: an ambiguous numeric
// {utc:X}/{start:X} spec is resolved by digit length, 10 -> Unix seconds and
// 14 -> yyyyMMddHHmmss.
func TestRound59CatchupLengthHeuristic(t *testing.T) {
	start := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	end := start.Add(90 * time.Minute)

	tmpl := "https://e.test/playback?u={utc:10}&d={utc:14}&s={start:14}&m={utc:13}" +
		"&b=${(b)14}&e=${(e)10}&ue={utcend:14}"
	got := ExpandCatchupURL(tmpl, start, end)
	want := "https://e.test/playback?u=" + strconv.FormatInt(start.Unix(), 10) +
		"&d=20261127100000" +
		"&s=20261127100000" +
		"&m=" + strconv.FormatInt(start.UnixMilli(), 10) +
		"&b=20261127100000" +
		"&e=" + strconv.FormatInt(end.Unix(), 10) +
		"&ue=20261127113000"
	if got != want {
		t.Fatalf("ExpandCatchupURL =\n  %q\nwant\n  %q", got, want)
	}

	// Named format specs keep their existing meaning.
	if got := ExpandCatchupURL("https://e.test/?t={utc:yyyyMMddHHmmss}&u={utc:timestamp}", start, end); got !=
		"https://e.test/?t=20261127100000&u="+strconv.FormatInt(start.Unix(), 10) {
		t.Fatalf("named catchup specs regressed: %q", got)
	}
}
