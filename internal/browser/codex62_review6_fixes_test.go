package browser

import (
	"fmt"
	"strings"
	"testing"
)

// Finding 1 (P2): Bilibili drops verified aliases from response metadata (data.video)
// and must reject disagreements between dataMedia and request/route before using dataMedia
// as confirmation evidence.
func TestPreloadBilibiliMergesDataMediaAliasesAndRejectsDisagreement(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?cid=11"
	const api = "https://api.bilibili.com/x/player/playurl"
	const siblingURL = "https://v.bilivideo.cn/sibling.m3u8"
	const goodURL = "https://v.bilivideo.cn/good.m3u8"

	t.Run("merges nonconflicting data.video aid into rootMedia", func(t *testing.T) {
		stages := episodeFixtureStages(t, page, `
			resource("`+siblingURL+`");
			capture();
			xhr("`+api+`", {
				data: {
					video: {bvid: "BV1", aid: 123, cid: 11},
					sibling: {aid: 999, durl: [{url: "`+siblingURL+`"}]},
					current: {durl: [{url: "`+goodURL+`"}]}
				}
			});
			capture();
		`, 3)
		collector := NewStreamCollector()
		addEpisodeStage(t, collector, stages[0], page, siblingURL, false)
		for _, row := range ParseSniffedJSON(stages[1], page, "Title", "UA") {
			collector.Add(row)
		}
		got := collector.List()
		if len(got) != 1 || got[0].URL != goodURL || !got[0].confirmed || got[0].MediaID != "bilibili:BV1:11" {
			t.Fatalf("collector = %+v, want only confirmed %q (sibling %q must be retracted), drain=%s", got, goodURL, siblingURL, stages[1])
		}
	})

	t.Run("rejects data.video disagreeing with request alias", func(t *testing.T) {
		stages := episodeFixtureStages(t, page, `
			resource("`+goodURL+`");
			capture();
			xhr("`+api+`?bvid=BV1&aid=123&cid=11", {
				data: {
					video: {bvid: "BV1", aid: 999, cid: 11},
					durl: [{url: "`+goodURL+`"}]
				}
			});
			capture();
		`, 3)
		collector := NewStreamCollector()
		addEpisodeStage(t, collector, stages[0], page, goodURL, false)
		retractEpisodeStage(t, collector, stages[1], page, goodURL)
	})

	t.Run("rejects self-conflicting data.video aliases", func(t *testing.T) {
		stages := episodeFixtureStages(t, page, `
			resource("`+goodURL+`");
			capture();
			xhr("`+api+`", {
				data: {
					video: {bvid: "BV1", aid: 123, avid: 999, cid: 11},
					durl: [{url: "`+goodURL+`"}]
				}
			});
			capture();
		`, 3)
		collector := NewStreamCollector()
		addEpisodeStage(t, collector, stages[0], page, goodURL, false)
		retractEpisodeStage(t, collector, stages[1], page, goodURL)
	})
}

// Finding 2 (P2): DASH video and audio tracks must be validated against inherited
// episode identity before publishing, pairing, or excluding.
func TestPreloadDASHTracksValidateEpisodeIdentity(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?cid=11"
	const api = "https://api.bilibili.com/x/player/playurl"
	const badVideo = "https://upos-a.bilivideo.com/bad-video.m4s"
	const goodVideo = "https://upos-a.bilivideo.com/good-video.m4s"
	const badAudio = "https://upos-a.bilivideo.com/bad-audio.m4s"
	const goodAudio = "https://upos-a.bilivideo.com/good-audio.m4s"

	stages := episodeFixtureStages(t, page, `
		resource("`+badVideo+`");
		resource("`+badAudio+`");
		capture();
		xhr("`+api+`?bvid=BV1&cid=11", {
			data: {
				bvid: "BV1",
				aid: 123,
				cid: 11,
				dash: {
					duration: 60,
					audio: [
						{aid: 999, baseUrl: "`+badAudio+`"},
						{aid: 123, baseUrl: "`+goodAudio+`"}
					],
					video: [
						{aid: 999, height: 1080, baseUrl: "`+badVideo+`"},
						{aid: 123, height: 720, baseUrl: "`+goodVideo+`"}
					]
				}
			}
		});
		capture();
	`, 3)

	collector := NewStreamCollector()
	for _, row := range ParseSniffedJSON(stages[0], page, "Title", "UA") {
		collector.Add(row)
	}
	if got := collector.List(); len(got) != 2 {
		t.Fatalf("stage 0 collector = %+v, want 2 unconfirmed captures", got)
	}
	for _, row := range ParseSniffedJSON(stages[1], page, "Title", "UA") {
		collector.Add(row)
	}
	got := collector.List()
	if len(got) != 1 || got[0].URL != goodVideo || got[0].AudioURL != goodAudio || !got[0].confirmed || got[0].MediaID != "bilibili:BV1:11" {
		t.Fatalf("stage 1 collector = %+v, want only confirmed %q paired with %q, drain=%s", got, goodVideo, goodAudio, stages[1])
	}
}

// Finding 3 (P2): Conflicting Bilibili child CID must be rejected whenever the request
// or an ancestor already supplied a CID, even when the route URL only has ?p=2 (no ?cid=).
func TestPreloadBilibiliRejectsConflictingChildCIDOnPartRoute(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"
	const part1URL = "https://v.bilivideo.cn/part1.m3u8"
	const part2URL = "https://v.bilivideo.cn/part2.m3u8"

	for _, tc := range []struct {
		name  string
		query string
		body  string
	}{
		{
			name:  "request CID vs child CID",
			query: "?bvid=BV1&cid=22",
			body:  `{data:{child:{cid:11,durl:[{url:"` + part1URL + `"}]},durl:[{url:"` + part2URL + `"}]}}`,
		},
		{
			name:  "ancestor CID vs child CID",
			query: "",
			body:  `{data:{bvid:"BV1",cid:22,child:{cid:11,durl:[{url:"` + part1URL + `"}]},durl:[{url:"` + part2URL + `"}]}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stages := episodeFixtureStages(t, page, `
				resource("`+part1URL+`");
				capture();
				xhr("`+api+tc.query+`", `+tc.body+`);
				capture();
			`, 3)
			collector := NewStreamCollector()
			addEpisodeStage(t, collector, stages[0], page, part1URL, false)
			for _, row := range ParseSniffedJSON(stages[1], page, "Title", "UA") {
				collector.Add(row)
			}
			got := collector.List()
			if len(got) != 1 || got[0].URL != part2URL || !got[0].confirmed || got[0].MediaID != "bilibili:BV1:22" {
				t.Fatalf("collector = %+v, want only confirmed %q (bilibili:BV1:22), drain=%s", got, part2URL, stages[1])
			}
		})
	}
}

// Finding 4 (P2): Reaching the 64-URL publish cap must not stop traversal from
// discovering and retracting a subsequent mismatched episode branch.
func TestPreloadPublishCapStillRetractsLaterMismatchedBranch(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const ep2Manifest = "https://apdcdn.tc.qq.com/ep2.m3u8"

	stages := episodeFixtureStages(t, page, `
		resource("`+ep2Manifest+`");
		capture();
		const ep1Branches = [];
		for (let i = 0; i < 64; i++) {
			ep1Branches.push({vid: "ep1", hls_url: "https://apdcdn.tc.qq.com/ep1-" + i + ".m3u8"});
		}
		ep1Branches.push({vid: "ep2", hls_url: "`+ep2Manifest+`"});
		xhr("https://v.qq.com/proxyhttp", {vinfo: JSON.stringify({vl: {vi: ep1Branches}})});
		const second = capture();
		const published = second.filter(r => r.source !== "site.suppressed");
		const retracted = second.filter(r => r.source === "site.suppressed");
		assert.equal(published.length, 64);
		assert.deepEqual(retracted.map(r => r.url), ["`+ep2Manifest+`"]);
	`, 3)

	collector := NewStreamCollector()
	addEpisodeStage(t, collector, stages[0], page, ep2Manifest, false)
	for _, row := range ParseSniffedJSON(stages[1], page, "Title", "UA") {
		collector.Add(row)
	}
	for _, row := range collector.List() {
		if row.URL == ep2Manifest {
			t.Fatalf("collector still holds retracted %q after 64-URL publish cap", ep2Manifest)
		}
	}
}

// Finding 5 (P2): Retained ID-less player state from a previous route must be routed
// through the bounded rejection walk on the new route so stale URLs cannot enter as
// fresh resources (and are retracted if already observed).
func TestPreloadRetainedIDLessStateRejectsStaleStreamOnNewRoute(t *testing.T) {
	const pageBV1 = "https://www.bilibili.com/video/BV1"
	const pageBV2 = "https://www.bilibili.com/video/BV2"
	const staleURL = "https://v.bilivideo.cn/bv1-stale.m3u8"

	t.Run("blocks subsequent resource observation on new route", func(t *testing.T) {
		stages := episodeFixtureStages(t, pageBV1, `
			ctx.__playinfo__ = {data: {durl: [{url: "`+staleURL+`"}]}};
			assert.deepEqual(capture().map(r => r.url), ["`+staleURL+`"]);
			ctx.location.href = "`+pageBV2+`";
			assert.deepEqual(capture(), []);
			resource("`+staleURL+`");
			assert.deepEqual(capture(), []);
		`, 4)
		if rows := ParseSniffedJSON(stages[2], pageBV2, "Title", "UA"); len(rows) != 0 {
			t.Fatalf("stale resource entered new route: %+v", rows)
		}
	})

	t.Run("retracts resource observed on new route before state scan", func(t *testing.T) {
		stages := episodeFixtureStages(t, pageBV1, `
			const retained = {data: {durl: [{url: "`+staleURL+`"}]}};
			ctx.__playinfo__ = retained;
			assert.deepEqual(capture().map(r => r.url), ["`+staleURL+`"]);
			ctx.__playinfo__ = null;
			ctx.location.href = "`+pageBV2+`";
			handlers.popstate();
			resource("`+staleURL+`");
			assert.deepEqual(capture().map(r => r.url), ["`+staleURL+`"]);
			ctx.__playinfo__ = retained;
			assert.deepEqual(capture().map(r => [r.url, r.source]), [["`+staleURL+`", "site.suppressed"]]);
		`, 4)
		collector := NewStreamCollector()
		addEpisodeStage(t, collector, stages[1], pageBV2, staleURL, false)
		retractEpisodeStage(t, collector, stages[2], pageBV2, staleURL)
	})
}

// Finding 7 (P2): MIME ranking and site extractor provenance must be ranked
// independently, with confirmed carried independently.
func TestPreloadMIMERankingAndExtractorProvenanceAreIndependent(t *testing.T) {
	t.Run("ID-less Youku playurl keeps site.playurl and earlier XHR HLS MIME", func(t *testing.T) {
		const page = "https://v.youku.com/v_show/id_XEP1==.html"
		const streamURL = "https://pl-ali.youku.com/stream"
		stages := episodeFixtureStages(t, page, `
			const url = "`+streamURL+`";
			const x = new ctx.XMLHttpRequest();
			x.open("GET", url);
			x.responseURL = url;
			x.getResponseHeader = name => name === "content-type" ? "application/x-mpegurl" : null;
			x.readyState = 4;
			x.fn();
			assert.equal(capture()[0].source, "xhr.response");
			xhr("https://ups.youku.com/ups/get.json", {
				data: {stream: [{playUrl: url}]}
			});
			const rows = capture();
			assert.equal(rows.length, 1);
			assert.equal(rows[0].source, "site.playurl");
			assert.equal(rows[0].mime, "application/x-mpegurl");
			assert.equal(rows[0].confirmed, undefined);
		`, 3)
		rows := ParseSniffedJSON(stages[1], page, "Title", "UA")
		if len(rows) != 1 || rows[0].Format != "hls" || rows[0].confirmed {
			t.Fatalf("parsed Youku rows = %+v, want unconfirmed hls", rows)
		}
	})

	t.Run("Bilibili site.dash keeps earlier XHR HLS MIME for extensionless URL", func(t *testing.T) {
		const page = "https://www.bilibili.com/video/BV1?cid=11"
		const streamURL = "https://upos-a.bilivideo.com/stream"
		stages := episodeFixtureStages(t, page, `
			const url = "`+streamURL+`";
			const x = new ctx.XMLHttpRequest();
			x.open("GET", url);
			x.responseURL = url;
			x.getResponseHeader = name => name === "content-type" ? "application/x-mpegurl" : null;
			x.readyState = 4;
			x.fn();
			assert.equal(capture()[0].mime, "application/x-mpegurl");
			xhr("https://api.bilibili.com/x/player/playurl?bvid=BV1&cid=11", {
				data: {bvid: "BV1", cid: 11, dash: {video: [{baseUrl: url, height: 1080}]}}
			});
			const rows = capture();
			assert.equal(rows.length, 1);
			assert.equal(rows[0].source, "site.dash");
			assert.equal(rows[0].mime, "application/x-mpegurl");
			assert.equal(rows[0].confirmed, true);
		`, 3)
		rows := ParseSniffedJSON(stages[1], page, "Title", "UA")
		if len(rows) != 1 || rows[0].Format != "hls" || !rows[0].confirmed {
			t.Fatalf("parsed Bilibili rows = %+v, want confirmed hls", rows)
		}
	})
}

// Finding 8 (P3): A rejected branch must not mark shared player state objects visited
// for a subsequent matching branch.
func TestPreloadRejectedBranchDoesNotSuppressSharedDurlForMatchingBranch(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?cid=11"
	const manifest = "https://v.bilivideo.cn/shared.m3u8"

	stages := episodeFixtureStages(t, page, `
		const sharedDurl = [{url: "`+manifest+`"}];
		ctx.__playinfo__ = {
			data: {
				branches: [
					{bvid: "BV2", cid: 11, durl: sharedDurl},
					{bvid: "BV1", cid: 11, durl: sharedDurl}
				]
			}
		};
		capture();
	`, 2)

	collector := NewStreamCollector()
	if row := addEpisodeStage(t, collector, stages[0], page, manifest, true); row.MediaID != "bilibili:BV1:11" {
		t.Fatalf("row = %+v, want confirmed bilibili:BV1:11", row)
	}
}

// Finding 9 (P3): Late episode retractions must still emit site.suppressed after
// preload lookup caches (mediaHistory and emittedMedia) have evicted the URL while
// Go's collector still holds it.
func TestPreloadLateEpisodeRetractionAfterLookupCacheEviction(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const original = "https://apdcdn.tc.qq.com/original.m3u8"

	var sb strings.Builder
	sb.WriteString(`resource("` + original + `"); capture();`)
	sb.WriteString(`
		for (let batch = 0; batch < 10; batch++) {
			for (let i = 0; i < 60; i++) {
				resource("https://apdcdn.tc.qq.com/fill-" + batch + "-" + i + ".m3u8");
			}
			capture();
		}
		xhr("https://v.qq.com/proxyhttp", {
			vinfo: JSON.stringify({vl: {vi: [{vid: "ep2", hls_url: "` + original + `"}]}})
		});
		const retract = capture();
		assert.deepEqual(retract.map(r => [r.url, r.source]), [["` + original + `", "site.suppressed"]]);
	`)

	stages := episodeFixtureStages(t, page, sb.String(), 13)
	collector := NewStreamCollector()
	for i := 0; i < 11; i++ {
		for _, row := range ParseSniffedJSON(stages[i], page, "Title", "UA") {
			collector.Add(row)
		}
	}
	foundOriginal := false
	for _, row := range collector.List() {
		if row.URL == original {
			foundOriginal = true
			break
		}
	}
	if !foundOriginal {
		t.Fatalf("expected collector to still hold %q before late retraction", original)
	}
	for _, row := range ParseSniffedJSON(stages[11], page, "Title", "UA") {
		collector.Add(row)
	}
	for _, row := range collector.List() {
		if row.URL == original {
			t.Fatalf("collector retained %q after late episode retraction", original)
		}
	}
}

// Finding 10 (P3): Filling preload's 512-entry routeConfirmed cap must not allow a later
// mismatched episode response to remove an already-confirmed higher-priority stream from
// Go's collector, while permanent ad/companion exclusions still remove confirmed streams.
func TestPreloadAndCollectorProtectConfirmedStreamAfterRouteConfirmedCap(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const hlsManifest = "https://apdcdn.tc.qq.com/main.m3u8"

	// 9 batches * 60 confirmed MP4 URLs = 540 (> 512 routeConfirmed cap),
	// then confirm the higher-priority HLS manifest, then evict it from preload's
	// mediaHistory/emittedMedia with 600 more MP4s, then send a mismatched ep2
	// response naming the HLS manifest.
	exercise := fmt.Sprintf(`
		for (let batch = 0; batch < 9; batch++) {
			const items = [];
			for (let i = 0; i < 60; i++) {
				items.push({vid: "ep1", playUrl: "https://apdcdn.tc.qq.com/c-" + batch + "-" + i + ".mp4"});
			}
			xhr("https://v.qq.com/proxyhttp", {vinfo: JSON.stringify({vl: {vi: items}})});
			capture();
		}
		xhr("https://v.qq.com/proxyhttp", {
			vinfo: JSON.stringify({vl: {vi: [{vid: "ep1", hls_url: %q}]}})
		});
		capture();
		for (let batch = 0; batch < 10; batch++) {
			for (let i = 0; i < 60; i++) {
				resource("https://apdcdn.tc.qq.com/evict-" + batch + "-" + i + ".mp4");
			}
			capture();
		}
		xhr("https://v.qq.com/proxyhttp", {
			vinfo: JSON.stringify({vl: {vi: [{vid: "ep2", hls_url: %q}]}})
		});
		capture();
	`, hlsManifest, hlsManifest)

	// 9 + 1 + 10 + 1 + 1 (final drain in harness) = 22 stages
	stages := episodeFixtureStages(t, page, exercise, 22)
	collector := NewStreamCollector()
	for i := 0; i < 20; i++ {
		for _, row := range ParseSniffedJSON(stages[i], page, "Title", "UA") {
			collector.Add(row)
		}
	}
	hasConfirmedHLS := func() bool {
		for _, row := range collector.List() {
			if row.URL == hlsManifest && row.confirmed {
				return true
			}
		}
		return false
	}
	if !hasConfirmedHLS() {
		t.Fatalf("expected collector to hold confirmed HLS %q before mismatch", hlsManifest)
	}
	// Apply the mismatch drain (stage 20).
	for _, row := range ParseSniffedJSON(stages[20], page, "Title", "UA") {
		collector.Add(row)
	}
	if !hasConfirmedHLS() {
		t.Fatalf("later episode mismatch removed confirmed HLS %q after routeConfirmed cap, drain=%s", hlsManifest, stages[20])
	}

	// Verify a permanent ad/companion exclusion (no episodeMismatch flag) still removes it.
	permJSON := fmt.Sprintf(`[{"url":%q,"source":"site.suppressed","top":true,"href":%q,"epoch":0}]`, hlsManifest, page)
	for _, row := range ParseSniffedJSON(permJSON, page, "Title", "UA") {
		collector.Add(row)
	}
	if hasConfirmedHLS() {
		t.Fatalf("permanent ad/companion exclusion failed to remove %q", hlsManifest)
	}
}
