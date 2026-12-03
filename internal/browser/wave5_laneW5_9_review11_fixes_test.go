package browser

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// Review #11 (Wave-5 Lane W5-9) regression tests.

// review11Stages runs one exercise against the real preload in node and
// returns every drain it printed.
func review11Stages(t *testing.T, page, setup, exercise string, want int) []string {
	t.Helper()
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
	out, err := exec.Command(mustNode(t), harness, preload, drain, page, setup, exercise, b.Secret(), b.PropertyName()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	stages := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(stages) != want {
		t.Fatalf("got %d drains, want %d: %s", len(stages), want, out)
	}
	return stages
}

func review11Collect(t *testing.T, collector *StreamCollector, stages []string, page string) {
	t.Helper()
	for _, stage := range stages {
		for _, row := range ParseSniffedJSON(stage, page, "Title", "UA") {
			collector.Add(row)
		}
	}
}

// Finding 1 (P2): A confirmed capture that names no episode owns the effective
// capture's empty mediaID. The ledger must keep that confirmed-empty record, or
// a later provisional observation repopulates a CID and resolving the route's
// real CID retracts a stream the page confirmed.
func TestPreloadReview11ConfirmedEmptyLedgerSurvivesProvisionalRefill(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"
	const shared = "https://v.bilivideo.cn/review11-empty-ledger.m3u8"

	exercise := `
		const api = "` + api + `";
		const shared = "` + shared + `";
		// 1. Provisional CID 11 observation of the shared URL.
		xhr(api + "?cid=11", {data: {cid: 11, durl: [{url: shared}]}});
		const provisional = capture().find(r => r.url === shared);
		assert.ok(provisional, "the provisional CID 11 capture was not emitted");
		assert.equal(provisional.confirmed, undefined);
		assert.equal(provisional.mediaID, "bilibili:BV1:11");
		// 2. Confirming observation with bvid=BV1 and no CID: the effective
		// capture's mediaID is empty and the ledger must remember that.
		xhr(api + "?bvid=BV1", {data: {bvid: "BV1", durl: [{url: shared}]}});
		const confirmed = capture().find(r => r.url === shared);
		assert.ok(confirmed, "the confirmed capture was not emitted");
		assert.equal(confirmed.confirmed, true);
		assert.equal(confirmed.mediaID, undefined);
		// 3. Another provisional CID 22 observation must not refill the ledger.
		xhr(api + "?cid=22", {data: {cid: 22, durl: [{url: shared}]}});
		capture();
		// 4. Validating the route's own CID 33 must not retract the confirmed
		// capture: its ledger record is confirmed-empty, not CID 22.
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 33}]}};
		const rows = capture();
		assert.ok(!rows.some(r => r.url === shared && r.source === "site.suppressed"),
			"verifying CID 33 retracted the confirmed-empty capture: " + JSON.stringify(rows));
	`
	stages := review11Stages(t, page, "", exercise, 5)
	collector := NewStreamCollector()
	review11Collect(t, collector, stages, page)
	rows := collector.List()
	if len(rows) != 1 || rows[0].URL != shared || !rows[0].confirmed || rows[0].MediaID != "" {
		t.Fatalf("collector = %+v, want the confirmed capture with an empty mediaID", rows)
	}
}

// Finding 2 (P2): The preload's collectorPriority must rank every capture
// exactly as Go's ClassifyStreamURL + parseDrain transformations +
// StreamCollector.streamPriority do. The matrix pins the five divergences from
// Review #11 and the surrounding classification surface.
func TestReview11CollectorPriorityParityWithGo(t *testing.T) {
	const (
		siteDash = "site.dash"
		hint     = "media.hint"
	)
	cases := []review11PriorityCase{
		// Normal container recognition by path.
		{name: "hls-path", url: "https://cdn.example/live.m3u8", want: 3},
		{name: "dash-path", url: "https://cdn.example/live.mpd", want: 3},
		{name: "mp4-path", url: "https://cdn.example/video.mp4", want: 2},
		{name: "flv-path", url: "https://cdn.example/video.flv", want: 2},
		{name: "ts-path", url: "https://cdn.example/seg.ts", want: 1},
		{name: "m4s-path", url: "https://cdn.example/seg.m4s", want: 1},
		{name: "webm-path", url: "https://cdn.example/video.webm", want: 1},
		{name: "mkv-path", url: "https://cdn.example/video.mkv", want: 1},
		{name: "mov-path", url: "https://cdn.example/video.mov", want: 1},
		// MIME-based recognition.
		{name: "hls-mime", url: "https://cdn.example/live", mime: "application/vnd.apple.mpegurl", want: 3},
		{name: "hls-mime-params", url: "https://cdn.example/live", mime: "Application/X-MpegURL; charset=utf-8", want: 3},
		{name: "dash-mime", url: "https://cdn.example/live", mime: "application/dash+xml", want: 3},
		{name: "mp4-mime", url: "https://cdn.example/live", mime: "video/mp4", want: 2},
		{name: "flv-mime", url: "https://cdn.example/live", mime: "video/x-flv", want: 2},
		{name: "ts-mime", url: "https://cdn.example/live", mime: "video/mp2t", want: 1},
		// Query-embedded format hints.
		{name: "query-format-hls", url: "https://cdn.example/play?format=hls", want: 3},
		{name: "query-format-video-mp4", url: "https://cdn.example/play?format=video_mp4", want: 2},
		{name: "query-mime-dash", url: "https://cdn.example/play?mime_type=application%2Fdash%2Bxml", want: 3},
		{name: "query-embedded-hls", url: "https://cdn.example/proxy?src=https%3A%2F%2Fmedia.example%2Fclip.m3u8", want: 3},
		{name: "query-octet-format-hls", url: "https://cdn.example/play?format=hls", mime: "application/octet-stream", want: 3},
		{name: "octet-no-format", url: "https://cdn.example/play", mime: "application/octet-stream", want: 0},
		// Path spelling edge cases.
		{name: "trailing-slash-hls", url: "https://cdn.example/live.m3u8/", want: 3},
		{name: "matrix-hls", url: "https://cdn.example/live.m3u8;session=1", want: 3},
		{name: "fragment-hls", url: "https://cdn.example/live.m3u8#t=10", want: 3},
		{name: "upper-scheme-hls", url: "HTTPS://CDN.EXAMPLE/LIVE.M3U8", want: 3},
		// media.hint downgrades primaries to backup lines.
		{name: "hint-hls", url: "https://cdn.example/live.m3u8", source: hint, want: 1},
		{name: "hint-mp4", url: "https://cdn.example/video.mp4", source: hint, want: 1},
		// DASH video-only vs audio-paired captures.
		{name: "dash-video-only", url: "https://upos-a.bilivideo.com/v.m4s", mime: "video/mp4", source: siteDash, site: "bilibili", want: 2},
		{name: "dash-audio-paired", url: "https://upos-a.bilivideo.com/v.m4s", mime: "video/mp4", source: siteDash, audio: "https://upos-a.bilivideo.com/a.m4s", site: "bilibili", want: 3},
		{name: "dash-ixigua-audio", url: "https://a.toutiaovod.com/v", mime: "video/mp4", source: siteDash, audio: "https://a.toutiaovod.com/a", site: "ixigua", want: 3},
		{name: "dash-other-site", url: "https://cdn.example/v.m4s", source: siteDash, site: "cctv", want: 1},
		{name: "dash-ad-not-upgraded", url: "https://cdn.example/ads/v.m4s", source: siteDash, site: "bilibili", want: 0},
		{name: "dash-audio-self", url: "https://cdn.example/v.mp4", mime: "video/mp4", source: siteDash, audio: "https://cdn.example/v.mp4", site: "bilibili", want: 2},
		// Ad and tracker traffic is disposable.
		{name: "ad-host-label", url: "https://ads.doubleclick.net/v.m3u8", want: 0},
		{name: "ad-host-vast", url: "https://vast.example.com/v.mp4", want: 0},
		{name: "ad-stat-prefix", url: "https://stat.example.com/v.m3u8", want: 0},
		{name: "ad-log-prefix", url: "https://log.example.com/v.mp4", want: 0},
		{name: "ad-path", url: "https://cdn.example/ads/v.mp4", want: 0},
		{name: "ad-path-preroll", url: "https://cdn.example/preroll/v.m3u8", want: 0},
		{name: "ad-path-dot", url: "https://cdn.example/ads.mp4", want: 0},
		{name: "ad-path-matrix", url: "https://cdn.example/ads;x=1/v.mp4", want: 0},
		{name: "ad-upper-host", url: "https://ADS.DoubleClick.NET/v.m3u8", want: 0},
		// Percent-encoded ad paths: Go matches the decoded u.Path.
		{name: "ad-percent-segment", url: "https://cdn.example/%61ds/v.m3u8", want: 0},
		{name: "ad-percent-segment-upper", url: "https://cdn.example/%61DS/v.m3u8", want: 0},
		{name: "ad-percent-slash", url: "https://cdn.example/%2Fads%2F/v.m3u8", want: 0},
		{name: "ad-percent-slash-lower", url: "https://cdn.example/%2fads%2f/v.m3u8", want: 0},
		{name: "ad-percent-dot", url: "https://cdn.example/%61ds.mp4", want: 0},
		{name: "ad-double-encoded", url: "https://cdn.example/%252Fads/v.m3u8", want: 3},
		{name: "ad-html-response", url: "https://cdn.example/ads/live.m3u8", mime: "text/html", want: 0},
		// A dotfile is not an extension.
		{name: "dotfile-m3u8-mp4-mime", url: "https://cdn.example/.m3u8", mime: "video/mp4", want: 2},
		{name: "dotfile-m3u8-no-mime", url: "https://cdn.example/.m3u8", want: 0},
		{name: "dotfile-mpd-dash-mime", url: "https://cdn.example/.mpd", mime: "application/dash+xml", want: 3},
		// HTML responses are not media, whatever their path says.
		{name: "html-hls-response", url: "https://cdn.example/live.m3u8", mime: "text/html", want: 0},
		{name: "html-hls-charset", url: "https://cdn.example/live.m3u8", mime: "text/html; charset=utf-8", want: 0},
		{name: "xhtml-hls-response", url: "https://cdn.example/live.m3u8", mime: "application/xhtml+xml", want: 0},
		{name: "html-extensionless", url: "https://cdn.example/live", mime: "text/html", want: 0},
		// A companion track equal to the video URL is not a paired track.
		{name: "audio-self-mp4", url: "https://cdn.example/video.mp4", mime: "video/mp4", audio: "https://cdn.example/video.mp4", want: 2},
		{name: "audio-distinct-mp4", url: "https://cdn.example/video.mp4", mime: "video/mp4", audio: "https://cdn.example/audio.m4a", want: 3},
		{name: "audio-self-hls", url: "https://cdn.example/live.m3u8", audio: "https://cdn.example/live.m3u8", want: 3},
		{name: "audio-distinct-flv", url: "https://cdn.example/video.flv", audio: "https://cdn.example/audio.aac", want: 3},
		{name: "audio-empty-mp4", url: "https://cdn.example/video.mp4", mime: "video/mp4", want: 2},
		// Transport schemes.
		{name: "rtmp", url: "rtmp://live.example/app/stream", want: 2},
		{name: "rtmp-audio", url: "rtmp://live.example/app/stream", audio: "https://cdn.example/a.aac", want: 3},
		{name: "rtmps", url: "rtmps://live.example/app/stream", want: 2},
		{name: "rtsp", url: "rtsp://cam.example/stream", want: 2},
		{name: "unsupported-scheme", url: "ftp://cdn.example/v.m3u8", want: 0},
		{name: "blank-authority", url: "https:///live.m3u8", mime: "video/mp4", want: 0},
		{name: "backslash-url", url: "https://cdn.example\\@evil.example/live.m3u8", want: 0},
		// Ordinary non-DASH site capture.
		{name: "bilibili-mp4", url: "https://upos-a.bilivideo.com/main.mp4", source: "site.playurl", site: "bilibili", want: 2},
	}

	b := NewSnifferBridge()
	preload := b.PreloadScript()
	var script strings.Builder
	script.WriteString(review11PriorityPrelude)
	for _, name := range []string{
		"collectorPriority", "streamFormatOf", "formatForExtension", "formatForMime",
		"isBinaryMime", "queryMediaFormat", "streamKindOfFormat", "isAdStreamURL",
		"adHostLabel", "adPathSegment", "urlPath", "pathExtension",
		"decodeQueryKey", "decodeQueryComponent", "streamScheme",
	} {
		script.WriteString(review11ExtractFunction(t, preload, name))
		script.WriteString("\n")
	}
	script.WriteString(review11PriorityDriver)

	type jsCase struct {
		URL    string `json:"url"`
		MIME   string `json:"mime"`
		Source string `json:"source"`
		Audio  string `json:"audio"`
		Site   string `json:"site"`
	}
	items := make([]jsCase, len(cases))
	for i, c := range cases {
		items[i] = jsCase{URL: c.url, MIME: c.mime, Source: c.source, Audio: c.audio, Site: c.site}
	}
	casesJSON, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	casesPath := writeTemp(t, "priority-cases.json", string(casesJSON))
	out, err := exec.Command(mustNode(t), writeTemp(t, "priority.cjs", script.String()), casesPath).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var js []int
	if err := json.Unmarshal(out, &js); err != nil {
		t.Fatalf("node printed %q, which is not a priority array: %v", out, err)
	}
	if len(js) != len(cases) {
		t.Fatalf("node returned %d priorities for %d cases", len(js), len(cases))
	}
	for i, c := range cases {
		if got := review11GoPriority(c); got != c.want {
			t.Errorf("%s: Go priority = %d, want %d (the test model or ClassifyStreamURL changed)", c.name, got, c.want)
		}
		if js[i] != c.want {
			t.Errorf("%s: JS collectorPriority = %d, want Go's %d (url=%q mime=%q source=%q audio=%q site=%q)",
				c.name, js[i], c.want, c.url, c.mime, c.source, c.audio, c.site)
		}
	}
}

// review11PriorityCase is one row of the JS-vs-Go collector priority matrix.
type review11PriorityCase struct {
	name   string
	url    string
	mime   string
	source string
	audio  string
	site   string
	want   int
}

// review11GoPriority mirrors parseDrain's classification of one capture before
// StreamCollector.streamPriority ranks it: ClassifyStreamURL, the media.hint
// downgrade, the self-companion clear and the site.dash upgrade.
func review11GoPriority(c review11PriorityCase) int {
	format, kind, ok := ClassifyStreamURL(c.url, c.mime)
	if !ok {
		return 0
	}
	if c.source == "media.hint" && kind == StreamPrimary {
		kind = StreamBackup
	}
	audio := c.audio
	if audio == c.url {
		audio = ""
	}
	if kind != StreamAd && c.source == "site.dash" && (c.site == "bilibili" || c.site == "ixigua") {
		kind = StreamPrimary
	}
	return streamPriority(SniffedStream{Format: format, Kind: kind, AudioURL: audio})
}

// review11PriorityPrelude re-creates the preload's snapshotted string and URL
// helpers so the extracted functions run exactly as they do in the page.
const review11PriorityPrelude = `"use strict";
const fs = require("node:fs");
const bindCall = method => Function.call.bind(method);
const nativeURL = URL;
const urlHostname = bindCall(Object.getOwnPropertyDescriptor(URL.prototype, "hostname").get);
const urlPathname = bindCall(Object.getOwnPropertyDescriptor(URL.prototype, "pathname").get);
const decodeURLComponent = decodeURIComponent;
const charCodeAt = bindCall(String.prototype.charCodeAt);
const stringSlice = bindCall(String.prototype.slice);
const stringTrim = bindCall(String.prototype.trim);
const stringLower = bindCall(String.prototype.toLowerCase);
const stringIndex = bindCall(String.prototype.indexOf);
const stringLastIndex = bindCall(String.prototype.lastIndexOf);
const startsWith = bindCall(String.prototype.startsWith);
var site = null;
`

const review11PriorityDriver = `
const cases = JSON.parse(fs.readFileSync(process.argv[2], "utf8"));
const out = [];
for (let i = 0; i < cases.length; i++) {
  const c = cases[i];
  site = c.site ? { id: c.site } : null;
  out.push(collectorPriority({ url: c.url, mime: c.mime, source: c.source, audioURL: c.audio }));
}
process.stdout.write(JSON.stringify(out));
`

// review11ExtractFunction returns one function declaration from the preload
// source, brace-matched with string and comment skipping, so the parity test
// exercises the shipped JS rather than a copy.
func review11ExtractFunction(t *testing.T, src, name string) string {
	t.Helper()
	marker := "function " + name + "("
	start := strings.Index(src, marker)
	if start < 0 {
		t.Fatalf("the preload no longer defines %s; keep the JS and Go priority mirrors in sync", name)
	}
	open := strings.IndexByte(src[start:], '{')
	if open < 0 {
		t.Fatalf("function %s has no body", name)
	}
	open += start
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '\'', '"', '`':
			quote := src[i]
			i++
			closed := false
			for ; i < len(src); i++ {
				if src[i] == '\\' {
					i++
					continue
				}
				if src[i] == quote {
					closed = true
					break
				}
			}
			if !closed {
				t.Fatalf("unterminated string while extracting %s", name)
			}
		case '/':
			if i+1 < len(src) && src[i+1] == '/' {
				for i < len(src) && src[i] != '\n' {
					i++
				}
			} else if i+1 < len(src) && src[i+1] == '*' {
				i += 2
				for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
					i++
				}
				i++
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[start : i+1]
			}
		}
	}
	t.Fatalf("unbalanced braces while extracting %s", name)
	return ""
}

// Finding 2 (P2), end-to-end: percent-encoded ad paths must rank as disposable
// in the preload exactly as Go's decoded-path ad check ranks them. When the
// ads rank too high, they displace the emission evidence of the 64 confirmed
// wrong-part MP4s the collector still holds, the CID ledger evicts those MP4
// records, and validating the route's own CID retracts nothing.
func TestPreloadReview11PercentEncodedAdsDoNotDisplaceCIDEvidence(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"

	exercise := `
		const api = "` + api + `";
		const durl = [];
		for (let i = 0; i < 64; i++) durl.push({url: "https://upos-a.bilivideo.com/main-" + i + ".mp4"});
		xhr(api + "?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: durl}});
		assert.equal(capture().length, 64);
		for (let batch = 0; batch < 12; batch++) {
			const ads = [];
			for (let i = 0; i < 16; i++) {
				ads.push({url: "https://upos-a.bilivideo.com/%61ds/ad-" + batch + "-" + i + ".m3u8"});
			}
			xhr(api + "?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: ads}});
			capture();
		}
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 22}]}};
		capture();
	`
	stages := review11Stages(t, page, "", exercise, 15)
	collector := NewStreamCollector()
	review11Collect(t, collector, stages[:13], page)
	if rows := collector.List(); len(rows) != MaxStreamsPerTab {
		t.Fatalf("collector holds %d streams before the retraction, want %d", len(rows), MaxStreamsPerTab)
	}
	review11Collect(t, collector, stages[13:], page)
	if rows := collector.List(); len(rows) != 0 {
		t.Fatalf("percent-encoded ads displaced the CID evidence for %d collector-held streams: %+v", len(rows), rows)
	}
}

// Finding 3 (P3): A verified route CID that changes within one route epoch
// (mutated player state and pages metadata) must reset the player-state memo so
// an ordinary drain rescans the mutated payload and emits the replacement URL.
func TestPreloadReview11VerifiedCIDChangeRescansPlayerState(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=1"
	const oldURL = "https://v.bilivideo.cn/review11-part11.m3u8"
	const newURL = "https://v.bilivideo.cn/review11-part22.m3u8"

	setup := `ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}]}};
		ctx.__playinfo__ = {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: "` + oldURL + `"}]}};`
	exercise := `
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [["` + oldURL + `", true]]);
		// Mutate the retained player state in place: same durl array object, new
		// URL, new player-state CID, and pages metadata now validating CID 22.
		ctx.__playinfo__.data.cid = 22;
		ctx.__playinfo__.data.durl[0].url = "` + newURL + `";
		ctx.__INITIAL_STATE__.videoData.pages[0].cid = 22;
		const rows = capture();
		const replacement = rows.find(r => r.url === "` + newURL + `");
		assert.ok(replacement, "the replacement URL was not emitted: " + JSON.stringify(rows));
		assert.equal(replacement.confirmed, true);
		assert.ok(rows.some(r => r.url === "` + oldURL + `" && r.source === "site.suppressed"),
			"the superseded URL was not retracted: " + JSON.stringify(rows));
	`
	stages := review11Stages(t, page, setup, exercise, 3)
	collector := NewStreamCollector()
	review11Collect(t, collector, stages[:1], page)
	if rows := collector.List(); len(rows) != 1 || rows[0].URL != oldURL || !rows[0].confirmed {
		t.Fatalf("collector after the first drain = %+v, want the confirmed old URL", rows)
	}
	review11Collect(t, collector, stages[1:], page)
	rows := collector.List()
	if len(rows) != 1 || rows[0].URL != newURL || !rows[0].confirmed {
		t.Fatalf("collector after the verified CID change = %+v, want only the confirmed replacement", rows)
	}
}
