package browser

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// Review #9 (Wave-5 Lane W5-9) regression tests.

// review9Fixture runs one exercise against the real preload in node.
func review9Fixture(t *testing.T, page, setup, exercise string) {
	t.Helper()
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
	out, err := exec.Command(mustNode(t), harness, preload, drain, page, setup, exercise, b.Secret(), b.PropertyName()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// review9Stages runs one exercise and returns every captured drain.
func review9Stages(t *testing.T, page, setup, exercise string, want int) []string {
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

// Finding 1 (P2): A part 1 response must not be confirmed on the ?p=2 route
// just because the target part's CID is not known yet. Verified route history
// and the same-video part transition prove the video is multipart, so the
// replayed response stays provisional until a verified target CID resolves.
func TestPreloadReview9PreviousPartResponseStaysProvisional(t *testing.T) {
	const p1 = "https://www.bilibili.com/video/BV1?p=1&cid=11"
	const p2 = "https://www.bilibili.com/video/BV1?p=2"
	const video = "https://v.bilivideo.cn/part1.m3u8"

	review9Fixture(t, p1, "", `
		const api = "https://api.bilibili.com/x/player/playurl?bvid=BV1&cid=11";
		const video = "`+video+`";
		xhr(api, {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: video}]}});
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [[video, true]]);
		ctx.location.href = "`+p2+`";
		capture();
		xhr(api, {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: video}]}});
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [[video, undefined]]);
	`)
}

// Finding 2 (P2): A player-state CID is only a hint. A response naming the
// target part's own CID must stay provisional instead of being suppressed as an
// episode mismatch while the route CID is unverified.
func TestPreloadReview9UnverifiedPlayerCIDDoesNotSuppressTargetPart(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const stale = "https://v.bilivideo.cn/stale-part1.m3u8"
	const part2 = "https://v.bilivideo.cn/part2.m3u8"

	setup := `ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}]}};
		ctx.__playinfo__ = {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: "` + stale + `"}]}};`
	review9Fixture(t, page, setup, `
		const api = "https://api.bilibili.com/x/player/playurl";
		const part2 = "`+part2+`";
		resource(part2);
		capture();
		xhr(api + "?bvid=BV1&cid=22", {data: {bvid: "BV1", aid: 123, cid: 22, durl: [{url: part2}]}});
		const rows = capture();
		const row = rows.find(r => r.url === part2);
		assert.ok(row, "the target part response was not emitted: " + JSON.stringify(rows));
		assert.notEqual(row.source, "site.suppressed", "the unverified player CID suppressed the target part");
		assert.equal(row.confirmed, undefined);
	`)
}

// Finding 3 (P2): An iframe's authoritative part-mismatch retraction must reach
// the top frame with episodeStale intact so StreamCollector retires an already
// confirmed wrong-part stream.
func TestReview9IframeStaleRetractionReachesCollector(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const video = "https://v.bilivideo.cn/iframe-part1.m3u8"

	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	harness := writeTemp(t, "review9-iframe.cjs", review9IframeHarness)
	out, err := exec.Command(mustNode(t), harness, preload, b.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("iframe harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("iframe harness failed: %v", err)
	}
	var payloads struct {
		First string `json:"first"`
		Stale string `json:"stale"`
	}
	if err := json.Unmarshal(out, &payloads); err != nil {
		t.Fatalf("harness printed %q, which is not JSON: %v", out, err)
	}

	collector := NewStreamCollector()
	confirmed := false
	for _, row := range ParseSnifferDrain(payloads.First).Streams(page, "Title", "UA") {
		if row.URL == video {
			confirmed = row.confirmed
			collector.Add(row)
		}
	}
	if !confirmed {
		t.Fatalf("the iframe capture was not confirmed before the retraction")
	}
	if rows := collector.List(); len(rows) != 1 {
		t.Fatalf("collector = %+v, want the confirmed iframe capture", rows)
	}

	staleSeen := false
	for _, row := range ParseSnifferDrain(payloads.Stale).Streams(page, "Title", "UA") {
		if row.URL != video {
			continue
		}
		if !row.episodeStale {
			t.Fatalf("the top frame dropped episodeStale from the iframe retraction: %+v", row)
		}
		staleSeen = true
		collector.Add(row)
	}
	if !staleSeen {
		t.Fatal("the top-frame drain did not carry the iframe's part-mismatch retraction")
	}
	if rows := collector.List(); len(rows) != 0 {
		t.Fatalf("collector kept the confirmed wrong-part iframe stream: %+v", rows)
	}
}

// Finding 4 (P3): A retained player-state payload whose route CID becomes
// verified must be reprocessed on an ordinary drain so its provisional captures
// can be confirmed, even though the numeric CID is unchanged.
func TestPreloadReview9VerifiedRouteReprocessesRetainedPlayerState(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const video = "https://v.bilivideo.cn/player-part2.m3u8"

	setup := `ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}]}};
		ctx.__playinfo__ = {data: {bvid: "BV1", aid: 123, cid: 22, durl: [{url: "` + video + `"}]}};`
	review9Fixture(t, page, setup, `
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [["`+video+`", undefined]]);
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 22}]}};
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [["`+video+`", true]]);
	`)
}

// Finding 5 (P3): The confirmed observation owns mediaID, including an empty
// value, so a later provisional observation cannot refill it in either the JS
// enrich path or the Go collector merge path.
func TestReview9ConfirmedEmptyMediaIDSurvivesProvisionalRefill(t *testing.T) {
	t.Run("preload enrich", func(t *testing.T) {
		const page = "https://www.bilibili.com/video/BV1"
		const api = "https://api.bilibili.com/x/player/playurl"
		const video = "https://upos-a.bilivideo.com/video.m4s"
		const audio = "https://upos-a.bilivideo.com/audio.m4s"

		review9Fixture(t, page, "", `
			const api = "`+api+`";
			const dash = {duration: 60, video: [{baseUrl: "`+video+`", height: 1080}], audio: [{baseUrl: "`+audio+`"}]};
			xhr(api, {data: {cid: 11, dash: dash}});
			assert.deepEqual(capture().map(r => [r.url, r.confirmed, r.mediaID]), [["`+video+`", undefined, "bilibili:BV1:11"]]);
			xhr(api + "?bvid=BV1", {data: {bvid: "BV1", dash: dash}});
			assert.deepEqual(capture().map(r => [r.url, r.confirmed, r.mediaID]), [["`+video+`", true, undefined]]);
			xhr(api, {data: {cid: 22, dash: dash}});
			// The provisional observation is identical to the confirmed one once its
			// mediaID is preserved, so an ordinary drain emits nothing new.
			assert.deepEqual(capture(), []);
			// A forced drain replays retained history: the confirmed observation's empty
			// mediaID must still be in effect.
			assert.deepEqual(capture(true).map(r => [r.url, r.confirmed, r.mediaID]), [["`+video+`", true, undefined]]);
		`)
	})

	t.Run("collector merge", func(t *testing.T) {
		const video = "https://upos-a.bilivideo.com/video.m4s"
		collector := NewStreamCollector()
		collector.Add(SniffedStream{URL: video, SiteID: "bilibili", MediaID: "bilibili:BV1:11", topFrame: true})
		collector.Add(SniffedStream{URL: video, SiteID: "bilibili", MediaID: "", confirmed: true, topFrame: true})
		if got := collector.List(); len(got) != 1 || !got[0].confirmed || got[0].MediaID != "" {
			t.Fatalf("confirmed capture = %+v, want the confirming observation's empty mediaID", got)
		}
		collector.Add(SniffedStream{URL: video, SiteID: "bilibili", MediaID: "bilibili:BV1:22", topFrame: true})
		if got := collector.List(); len(got) != 1 || !got[0].confirmed || got[0].MediaID != "" {
			t.Fatalf("a provisional observation refilled the confirmed empty mediaID: %+v", got)
		}
	})
}

// Finding 6 (P3): A URL the collector may still hold must outrank recent drain
// cache entries when selecting up to the per-response retraction quota, so a
// full collector is not shielded by URLs it already dropped.
func TestPreloadReview9RetractionQuotaPrefersHeldURLs(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const api = "https://v.qq.com/proxyhttp"
	const manifest = "https://apdcdn.tc.qq.com/original.m3u8"

	review9Fixture(t, page, "", `
		const api = "`+api+`";
		const manifest = "`+manifest+`";
		const fillers = [];
		resource(manifest);
		assert.deepEqual(capture().map(r => r.url), [manifest]);
		for (let batch = 0; batch < 11; batch++) {
			for (let i = 0; i < 60; i++) {
				const url = "https://apdcdn.tc.qq.com/fill-" + batch + "-" + i + ".m3u8";
				fillers.push(url);
				resource(url);
			}
			capture();
		}
		const items = [];
		for (const url of fillers.slice(-64)) items.push({vid: "ep2", hls_url: url});
		items.push({vid: "ep2", hls_url: manifest});
		xhr(api, {vinfo: JSON.stringify({vl: {vi: items}})});
		const rows = capture();
		const row = rows.find(r => r.url === manifest);
		assert.ok(row, "the collector-held URL lost the retraction quota to recent drain entries");
		assert.equal(row.source, "site.suppressed");
	`)
}

// Finding 7 (P3): CID history must keep the records of URLs the collector can
// still hold, so resolving the route CID retracts every confirmed wrong-part
// stream instead of leaving the oldest ones collected.
func TestReview9CIDHistoryRetainsCollectorHeldEvidence(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"

	stages := review9Stages(t, page, "", `
		const api = "`+api+`";
		for (let batch = 0; batch < 3; batch++) {
			const durl = [];
			for (let i = 0; i < 60; i++) durl.push({url: "https://v.bilivideo.cn/b" + batch + "-" + i + ".m3u8"});
			xhr(api + "?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: durl}});
			const rows = capture();
			assert.equal(rows.length, 60, "response " + batch + " emitted " + rows.length + " rows");
			assert.ok(rows.every(r => r.confirmed === true && r.mediaID === "bilibili:BV1:11"));
		}
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 22}]}};
		assert.ok(capture().length > 0, "the resolved part CID retracted nothing");
	`, 5)

	collector := NewStreamCollector()
	for i := 0; i < 3; i++ {
		for _, row := range ParseSniffedJSON(stages[i], page, "Title", "UA") {
			collector.Add(row)
		}
	}
	if got := len(collector.List()); got != MaxStreamsPerTab {
		t.Fatalf("collector holds %d streams before the retraction, want %d", got, MaxStreamsPerTab)
	}
	for _, row := range ParseSniffedJSON(stages[3], page, "Title", "UA") {
		collector.Add(row)
	}
	if rows := collector.List(); len(rows) != 0 {
		t.Fatalf("CID history lost the evidence for %d collector-held confirmed streams: %+v", len(rows), rows)
	}
}

// review9IframeHarness drives the top window and one Bilibili iframe. The
// iframe publishes a player-state CID 11 capture, then validated page metadata
// resolves part 2 to CID 22, which makes the iframe retract its confirmed
// capture with episodeStale. Every iframe post is forwarded to the top through
// the browser-verified origin, exactly as a real postMessage would be.
const review9IframeHarness = `"use strict";
const fs = require("node:fs");
const vm = require("node:vm");
const preloadSrc = fs.readFileSync(process.argv[2], "utf8");
const secret = process.argv[3];
const page = "https://www.bilibili.com/video/BV1?p=2";
const video = "https://v.bilivideo.cn/iframe-part1.m3u8";

function makePage(options) {
  const listeners = {};
  class MessageEvent {
    #fields;
    constructor(fields) { this.#fields = fields; this.isTrusted = fields.isTrusted; }
    get data() { return this.#fields.data; }
    get source() { return this.#fields.source; }
    get origin() { return this.#fields.origin; }
  }
  const context = {
    URL, MessageEvent,
    document: {
      baseURI: options.baseURI,
      readyState: "complete",
      documentElement: null,
      addEventListener: function () {},
      querySelectorAll: function () { return []; }
    },
    location: { href: options.href },
    history: { pushState: function () {}, replaceState: function () {} },
    performance: { timeOrigin: 1000, now: function () { return 10; }, getEntriesByType: function () { return []; } },
    addEventListener: function (type, fn) { (listeners[type] || (listeners[type] = [])).push(fn); }
  };
  context.window = context;
  context.top = options.top || context;
  if (options.setup) { options.setup(context); }
  if (options.postMessage) { context.postMessage = options.postMessage; }
  context.emit = function (type, event) {
    const fns = listeners[type] || [];
    for (let i = 0; i < fns.length; i++) { fns[i](event); }
  };
  vm.createContext(context);
  vm.runInContext(preloadSrc, context);
  return { context, MessageEvent };
}

function bridgeCall(pageContext, op, a, b, c, d) {
  const name = Object.getOwnPropertyNames(pageContext).find(n => /^kb-bridge-[a-f0-9]{32}$/.test(n));
  const fn = name ? pageContext[name] : undefined;
  return typeof fn === "function" ? fn(secret, op, a, b, c, d) : "[]";
}

// drain acknowledges the previous batch like the host does, so the next drain
// delivers newly queued captures instead of replaying the unacknowledged one.
function drain(pageContext) {
  const raw = bridgeCall(pageContext, "drain", false, true, "", "");
  const parsed = JSON.parse(raw || "[]");
  const last = parsed.length ? parsed[parsed.length - 1] : null;
  if (last && last.__kankanBatch) { bridgeCall(pageContext, "ack", last.__kankanBatch); }
  return raw;
}

const pending = [];
const top = makePage({ href: page, baseURI: page });
const child = makePage({
  href: page,
  baseURI: page,
  top: top.context,
  setup: function (context) {
    context.__playinfo__ = { data: { bvid: "BV1", aid: 123, cid: 11, durl: [{ url: video }] } };
  },
  postMessage: function (message) { pending.push(message); }
});

function forward() {
  while (pending.length) {
    top.context.emit("message", new top.MessageEvent({
      data: pending.shift(), source: child.context, isTrusted: true, origin: "https://www.bilibili.com"
    }));
  }
}

forward();
const first = drain(top.context);
child.context.__INITIAL_STATE__ = { videoData: { bvid: "BV1", aid: 123, pages: [{ page: 1, cid: 11 }, { page: 2, cid: 22 }] } };
bridgeCall(child.context, "drain", false, true, "", "");
forward();
const stale = drain(top.context);
process.stdout.write(JSON.stringify({ first: first, stale: stale }));
`
