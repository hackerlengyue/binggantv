package browser

import (
	"os/exec"
	"strings"
	"testing"
)

// Finding 1 (P2): A Bilibili ?p=2 part route must resolve the selected part to
// its CID from validated page metadata, so a prefetch of another part's CID is
// rejected instead of being confirmed as the current part.
func TestPreloadBilibiliPartRouteResolvesSelectedPartCID(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"
	const part1URL = "https://v.bilivideo.cn/part1.m3u8"
	const part2URL = "https://v.bilivideo.cn/part2.m3u8"

	t.Run("player state pins the selected part", func(t *testing.T) {
		stages := episodeFixtureStages(t, page, `
			ctx.__playinfo__ = {data: {bvid: "BV1", aid: 123, cid: 22}};
			resource("`+part1URL+`");
			capture();
			xhr("`+api+`?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: "`+part1URL+`"}]}});
			capture();
			xhr("`+api+`?bvid=BV1&cid=22", {data: {bvid: "BV1", aid: 123, cid: 22, durl: [{url: "`+part2URL+`"}]}});
			capture();
		`, 4)
		collector := NewStreamCollector()
		addEpisodeStage(t, collector, stages[0], page, part1URL, false)
		// The player-state CID is only a hint until page metadata or the URL verifies it, so
		// the part 1 response stays provisional instead of retracting part 1.
		for _, row := range ParseSniffedJSON(stages[1], page, "Title", "UA") {
			if row.URL != part1URL {
				t.Fatalf("unexpected drain row %+v", row)
			}
			if row.suppressed || row.episodeMismatch || row.confirmed {
				t.Fatalf("the unverified player-state CID rejected the other part: %+v", row)
			}
			collector.Add(row)
		}
		if got := collector.List(); len(got) != 1 || got[0].URL != part1URL || got[0].confirmed {
			t.Fatalf("collector = %+v, want the provisional part 1 capture", got)
		}
		part2Seen := false
		for _, row := range ParseSniffedJSON(stages[2], page, "Title", "UA") {
			if row.URL != part2URL || !row.confirmed || row.MediaID != "bilibili:BV1:22" {
				t.Fatalf("part 2 drain row = %+v, want confirmed bilibili:BV1:22", row)
			}
			collector.Add(row)
			part2Seen = true
		}
		if !part2Seen {
			t.Fatalf("the verified part 2 response was not emitted: %s", stages[2])
		}
	})

	t.Run("initial state pages list resolves the selected part", func(t *testing.T) {
		const setup = `ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, cid: 22, pages: [{page: 1, cid: 11}, {page: 2, cid: 22}]}};`
		b := NewSnifferBridge()
		preload := writeTemp(t, "preload.js", b.PreloadScript())
		drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
		harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
		exercise := `
			resource("` + part1URL + `");
			assert.deepEqual(capture().map(r => r.url), ["` + part1URL + `"]);
			xhr("` + api + `?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: "` + part1URL + `"}]}});
			assert.deepEqual(capture().map(r => [r.url, r.source]), [["` + part1URL + `", "site.suppressed"]]);
			xhr("` + api + `?bvid=BV1&cid=22", {data: {bvid: "BV1", aid: 123, cid: 22, durl: [{url: "` + part2URL + `"}]}});
			assert.deepEqual(capture().map(r => [r.url, r.confirmed, r.mediaID]), [["` + part2URL + `", true, "bilibili:BV1:22"]]);
		`
		out, err := exec.Command(mustNode(t), harness, preload, drain, page, setup, exercise, b.Secret(), b.PropertyName()).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	})
}

// Finding 2 (P2): A Bilibili playback response may name its payload under
// result instead of data. The envelope must be resolved before response
// aliases are validated, so a disagreeing result.video cannot confirm durl.
func TestPreloadBilibiliResolvesResultEnvelopeBeforeAliasValidation(t *testing.T) {
	const page = "https://www.bilibili.com/video/av123"
	const api = "https://api.bilibili.com/x/player/playurl"
	const manifest = "https://v.bilivideo.cn/episode.m3u8"
	stages := episodeFixtureStages(t, page, `
		resource("`+manifest+`");
		capture();
		xhr("`+api+`?aid=123", {result: {video: {aid: 999}, durl: [{url: "`+manifest+`"}]}});
		capture();
	`, 3)
	collector := NewStreamCollector()
	addEpisodeStage(t, collector, stages[0], page, manifest, false)
	retractEpisodeStage(t, collector, stages[1], page, manifest)
}

// Finding 3 (P3): Retained player state whose explicit identity changes to
// match the new route must be revalidated instead of force-rejected as stale.
func TestPreloadRetainedStateRevalidatesWhenIdentityChangesToNewRoute(t *testing.T) {
	const page1 = "https://www.bilibili.com/video/BV1?cid=11"
	const page2 = "https://www.bilibili.com/video/BV1?cid=22"
	const url1 = "https://v.bilivideo.cn/part1.m3u8"
	const url2 = "https://v.bilivideo.cn/part2.m3u8"
	episodeFixtureStages(t, page1, `
		const sharedDurl = [{url: "`+url1+`"}];
		ctx.__playinfo__ = {data: {bvid: "BV1", aid: 123, cid: 11, durl: sharedDurl}};
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [["`+url1+`", true]]);
		ctx.location.href = "`+page2+`";
		sharedDurl[0].url = "`+url2+`";
		ctx.__playinfo__.data.cid = 22;
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [["`+url2+`", true]]);
	`, 3)
}

// Finding 4 (P2): A confirmed DASH audio pairing must survive metadata
// enrichment from an unconfirmed or ID-less replacement.
func TestPreloadEnrichPreservesConfirmedDASHAudio(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?cid=11"
	const api = "https://api.bilibili.com/x/player/playurl"
	const video = "https://upos-a.bilivideo.com/video.m4s"
	const audioA = "https://upos-a.bilivideo.com/audio-a.m4s"
	const audioB = "https://upos-a.bilivideo.com/audio-b.m4s"
	stages := episodeFixtureStages(t, page, `
		xhr("`+api+`?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, dash: {duration: 60,
			video: [{baseUrl: "`+video+`", height: 1080}], audio: [{baseUrl: "`+audioA+`"}]}}});
		assert.deepEqual(capture().map(r => [r.url, r.audioURL, r.confirmed]), [["`+video+`", "`+audioA+`", true]]);
		xhr("`+api+`", {data: {dash: {duration: 60,
			video: [{baseUrl: "`+video+`", height: 1080}], audio: [{baseUrl: "`+audioB+`"}]}}});
		assert.deepEqual(capture(), []);
	`, 3)
	collector := NewStreamCollector()
	addEpisodeStage(t, collector, stages[0], page, video, true)
	for _, row := range ParseSniffedJSON(stages[1], page, "Title", "UA") {
		collector.Add(row)
	}
	got := collector.List()
	if len(got) != 1 || got[0].URL != video || got[0].AudioURL != audioA || !got[0].confirmed {
		t.Fatalf("collector = %+v, want %q paired with confirmed audio %q", got, video, audioA)
	}
}

// Finding 5 (P3): The 64-URL publish cap bounds new URLs only; a URL already
// published without confirmation can still be upgraded by matching evidence.
func TestPreloadPublishCapStillAllowsConfirmationUpgrade(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?cid=11"
	const api = "https://api.bilibili.com/x/player/playurl"
	const shared = "https://v.bilivideo.cn/shared.m3u8"
	episodeFixtureStages(t, page, `
		const fillers = [];
		for (let i = 0; i < 63; i++) fillers.push({durl: [{url: "https://v.bilivideo.cn/fill-" + i + ".m3u8"}]});
		xhr("`+api+`", {data: {
			first: {durl: [{url: "`+shared+`"}]},
			fill: fillers,
			bad: {bvid: "BV2", cid: 11, durl: [{url: "`+shared+`"}]},
			good: {bvid: "BV1", cid: 11, durl: [{url: "`+shared+`"}]}
		}});
		const rows = capture();
		const sharedRows = rows.filter(r => r.url === "`+shared+`");
		assert.equal(sharedRows.length, 1);
		assert.equal(sharedRows[0].confirmed, true);
		assert.notEqual(sharedRows[0].source, "site.suppressed");
	`, 2)
}

// Finding 6 (P3): A shared object first visited under weaker inherited
// evidence must be revisited once that evidence strengthens to confirmed.
func TestPreloadSharedObjectRevisitedWhenEvidenceStrengthens(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?cid=11"
	const shared = "https://v.bilivideo.cn/shared.m3u8"
	episodeFixtureStages(t, page, `
		const sharedDurl = [{url: "`+shared+`"}];
		ctx.__playinfo__ = {data: {branches: [
			{idless: true, durl: sharedDurl},
			{bvid: "BV1", cid: 11, durl: sharedDurl}
		]}};
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [["`+shared+`", true]]);
	`, 2)
}

// Finding 7 (P3): A URL already captured and held by the host must still be
// retracted when a mismatched response names it after 64 unseen URLs.
func TestPreloadRetractionQuotaPrioritizesCapturedURLs(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const captured = "https://apdcdn.tc.qq.com/captured.m3u8"
	episodeFixtureStages(t, page, `
		resource("`+captured+`");
		assert.deepEqual(capture().map(r => r.url), ["`+captured+`"]);
		const items = [];
		for (let i = 0; i < 64; i++) items.push({vid: "ep2", hls_url: "https://apdcdn.tc.qq.com/unseen-" + i + ".m3u8"});
		items.push({vid: "ep2", hls_url: "`+captured+`"});
		xhr("https://v.qq.com/proxyhttp", {vinfo: JSON.stringify({vl: {vi: items}})});
		assert.deepEqual(capture().map(r => [r.url, r.source]), [["`+captured+`", "site.suppressed"]]);
	`, 3)
}

// Finding 8 (P3) Go half: a permanent ad/companion block must never be lifted
// by replaying a confirmed capture, while a reversible episode-mismatch block
// still is.
func TestStreamCollectorPermanentBlockSurvivesConfirmedReplay(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const manifest = "https://apdcdn.tc.qq.com/main.m3u8"
	addAll := func(c *StreamCollector, raw string) {
		t.Helper()
		for _, row := range ParseSniffedJSON(raw, page, "Title", "UA") {
			c.Add(row)
		}
	}
	confirmed := `[{"url":"` + manifest + `","source":"site.dash","top":true,"href":"` + page + `","epoch":0,"mediaID":"tencent:ep1","confirmed":true}]`
	permanent := `[{"url":"` + manifest + `","source":"site.suppressed","top":true,"href":"` + page + `","epoch":0}]`
	reversible := `[{"url":"` + manifest + `","source":"site.suppressed","top":true,"href":"` + page + `","epoch":0,"episodeMismatch":true}]`

	c := NewStreamCollector()
	addAll(c, permanent)
	addAll(c, confirmed)
	if got := c.List(); len(got) != 0 {
		t.Fatalf("a confirmed replay lifted a permanent block: %+v", got)
	}

	c = NewStreamCollector()
	addAll(c, reversible)
	addAll(c, confirmed)
	if got := c.List(); len(got) != 1 || got[0].URL != manifest || !got[0].confirmed {
		t.Fatalf("a confirmed capture failed to lift a reversible episode block: %+v", got)
	}
}

// Finding 8 (P3) preload half: enrich() must never let a site-extractor entry
// overwrite a permanent site.suppressed marker; only a confirmed entry may
// override an episode-mismatch marker.
func TestPreloadEnrichNeverLiftsPermanentSuppression(t *testing.T) {
	b := NewSnifferBridge()
	script := strings.Replace(b.PreloadScript(),
		"    function changedEntry(entry, prior) {",
		"    pageWindow.__review7Enrich = enrich;\n    function changedEntry(entry, prior) {", 1)
	if !strings.Contains(script, "__review7Enrich") {
		t.Fatal("could not install the enrich hook into the preload script")
	}
	preload := writeTemp(t, "preload.js", script)
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
	const page = "https://www.bilibili.com/video/BV1?cid=11"
	exercise := `
		const url = "https://v.bilivideo.cn/episode.m3u8";
		const base = {url, mime: "application/vnd.apple.mpegurl", top: true, frame: "", epoch: 0};
		const permanent = Object.assign({}, base, {source: "site.suppressed"});
		const reversible = Object.assign({}, base, {source: "site.suppressed", episodeMismatch: true});
		const confirmed = () => Object.assign({}, base, {source: "site.playurl", confirmed: true, mediaID: "bilibili:BV1:11"});
		let entry = confirmed();
		ctx.__review7Enrich(entry, permanent);
		assert.equal(entry.source, "site.suppressed");
		assert.equal(entry.episodeMismatch, undefined);
		entry = confirmed();
		ctx.__review7Enrich(entry, reversible);
		assert.equal(entry.source, "site.playurl");
		entry = confirmed();
		entry.confirmed = undefined;
		ctx.__review7Enrich(entry, reversible);
		assert.equal(entry.source, "site.suppressed");
		assert.equal(entry.episodeMismatch, true);
	`
	out, err := exec.Command(mustNode(t), harness, preload, drain, page, "", exercise, b.Secret(), b.PropertyName()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// Finding 9 (Audit AW P2): A Xiaohongshu note whose note.video carries its own
// id must not be rejected as an identity conflict with the note.
func TestPreloadXiaohongshuNoteVideoIDIsNotEpisodeEvidence(t *testing.T) {
	const page = "https://www.xiaohongshu.com/explore/note1"
	const stream = "https://sns-video-a.xhscdn.com/stream"
	episodeFixtureStages(t, page, `
		xhr("https://www.xiaohongshu.com/api/sns/web/v1/feed", {data: {items: [
			{id: "note1", note_card: {video: {id: "video-internal", masterUrl: "`+stream+`"}}}
		]}});
		assert.deepEqual(capture().map(r => r.url), ["`+stream+`"]);
	`, 2)
}

// Finding 10 (Audit AW P2): A payload rejected on the wrong route must not be
// bound to that route in stateSeen and force-rejected on its actual route.
func TestPreloadRejectedStateOnWrongRouteDoesNotPoisonStateSeen(t *testing.T) {
	const wrongPage = "https://www.bilibili.com/video/av123"
	const rightPage = "https://www.bilibili.com/video/BV999"
	const manifest = "https://v.bilivideo.cn/right.m3u8"
	episodeFixtureStages(t, wrongPage, `
		ctx.__playinfo__ = {data: {bvid: "BV999", aid: 999, cid: 11, durl: [{url: "`+manifest+`"}]}};
		assert.deepEqual(capture(), []);
		ctx.location.href = "`+rightPage+`";
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [["`+manifest+`", true]]);
	`, 3)
}

// Finding 11 (Audit AW P3): A confirmed capture still queued for delivery must
// be protected from a mismatched-response retraction even after the preload
// lookup caches evicted it and the routeConfirmed cap is full.
func TestPreloadRetractionProtectsUndrainedConfirmedCaptures(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const api = "https://v.qq.com/proxyhttp"
	const shared = "https://apdcdn.tc.qq.com/shared-confirmed.m3u8"
	exercise := `
		// Nine responses confirm 540 URLs, filling the preload's 512-entry routeConfirmed cap.
		for (let batch = 0; batch < 9; batch++) {
			const items = [];
			for (let i = 0; i < 60; i++) items.push({vid: "ep1", hls_url: "https://apdcdn.tc.qq.com/c-" + batch + "-" + i + ".m3u8"});
			xhr("` + api + `", {vinfo: JSON.stringify({vl: {vi: items}})});
		}
		// A further confirmed response names the shared URL while routeConfirmed is full,
		// and none of these drains reach the host yet.
		xhr("` + api + `", {vinfo: JSON.stringify({vl: {vi: [{vid: "ep1", hls_url: "` + shared + `"}]}})});
		const more = [];
		for (let i = 0; i < 70; i++) more.push({vid: "ep1", hls_url: "https://apdcdn.tc.qq.com/e-" + i + ".m3u8"});
		xhr("` + api + `", {vinfo: JSON.stringify({vl: {vi: more}})});
		// A mismatched response names the shared URL: it must not retract the queued
		// confirmed capture.
		xhr("` + api + `", {vinfo: JSON.stringify({vl: {vi: [{vid: "ep2", hls_url: "` + shared + `"}]}})});
		const rows = capture();
		const row = rows.find(r => r.url === "` + shared + `");
		assert.ok(row, "queued confirmed capture was dropped");
		assert.equal(row.confirmed, true);
		assert.notEqual(row.source, "site.suppressed");
	`
	episodeFixtureStages(t, page, exercise, 2)
}
