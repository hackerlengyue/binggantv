package browser

import (
	"os/exec"
	"testing"
)

// Review #8B (Wave-5 Lane W5-9) regression tests.

// Finding 1 (P2): A playback response for the previous Bilibili part must stay
// provisional while the ?p=2 target part's CID is unresolved, and must be
// retracted once validated page metadata resolves the target part to another CID.
func TestPreloadBilibiliStalePartResponseStaysProvisional(t *testing.T) {
	const p1 = "https://www.bilibili.com/video/BV1?p=1"
	const p2 = "https://www.bilibili.com/video/BV1?p=2"
	const part1 = "https://v.bilivideo.cn/part1.m3u8"

	setup := `ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}]}};`
	exercise := `
		const api = "https://api.bilibili.com/x/player/playurl";
		const part1 = "` + part1 + `";
		resource(part1);
		capture();
		xhr(api + "?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: part1}]}});
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [[part1, true]]);
		ctx.location.href = "` + p2 + `";
		resource(part1);
		capture();
		xhr(api + "?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: part1}]}});
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [[part1, undefined]]);
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 22}]}};
		assert.deepEqual(capture().map(r => [r.url, r.source]), [[part1, "site.suppressed"]]);
	`
	runWave5SiteFixtureWithSetup(t, p1, setup, exercise)
}

// Finding 2 (P2): The validated videoData.pages entry must take precedence over
// the early player-state CID, and a resolved-CID change must retract captures
// recorded under the superseded CID -- including an already-confirmed capture.
func TestPreloadBilibiliPagesSupersedePlayerStateCID(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const part1 = "https://v.bilivideo.cn/part1.m3u8"
	const part2 = "https://v.bilivideo.cn/part2.m3u8"

	exercise := `
		const api = "https://api.bilibili.com/x/player/playurl";
		const part1 = "` + part1 + `";
		const part2 = "` + part2 + `";
		ctx.__playinfo__ = {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: part1}]}};
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [[part1, true]]);
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 22}]}};
		assert.deepEqual(capture().map(r => [r.url, r.source]), [[part1, "site.suppressed"]]);
		xhr(api + "?bvid=BV1&cid=22", {data: {bvid: "BV1", aid: 123, cid: 22, durl: [{url: part2}]}});
		assert.deepEqual(capture().map(r => [r.url, r.confirmed, r.mediaID]), [[part2, true, "bilibili:BV1:22"]]);
	`
	stages := episodeFixtureStages(t, page, exercise, 4)
	collector := NewStreamCollector()
	addEpisodeStage(t, collector, stages[0], page, part1, true)
	for _, row := range ParseSniffedJSON(stages[1], page, "Title", "UA") {
		collector.Add(row)
	}
	if rows := collector.List(); len(rows) != 0 {
		t.Fatalf("resolved part CID kept a confirmed capture for another part: %+v, drain=%s", rows, stages[1])
	}
	if row := addEpisodeStage(t, collector, stages[2], page, part2, true); row.MediaID != "bilibili:BV1:22" {
		t.Fatalf("matching part 2 media ID = %q, want bilibili:BV1:22", row.MediaID)
	}
}

// Finding 3 (P2): Ownership changes must move DASH audio and confirmation
// together: top-frame promotion adopts the new owner's unconfirmed audio, while
// an opaque-to-verified scope upgrade may not attach unconfirmed audio to a
// confirmed capture.
func TestStreamCollectorOwnershipChangeKeepsValidatedDASHAudio(t *testing.T) {
	const pageOrigin = "https://video.example"
	const iframeOrigin = "https://player.example"
	const video = "https://cdn.example/video.m3u8"
	const audioA = "https://cdn.example/audio-a.m4s"
	const audioB = "https://cdn.example/audio-b.m4s"

	t.Run("top-frame promotion adopts the new owner's audio and confirmation", func(t *testing.T) {
		iframe := SniffedStream{
			URL: video, Referer: iframeOrigin + "/embed", AudioURL: audioA,
			SiteID: "bilibili", MediaID: "bilibili:BV1:11", confirmed: true,
			frame: "f1", frameReg: 1, frameEpoch: 1,
			frameOrigin: iframeOrigin, pageOrigin: pageOrigin,
		}
		top := SniffedStream{
			URL: video, Referer: pageOrigin + "/watch", AudioURL: audioB,
			SiteID: "bilibili", MediaID: "bilibili:BV1:11",
			topFrame: true, frameOrigin: pageOrigin, pageOrigin: pageOrigin,
		}
		c := NewStreamCollector()
		if !c.Add(iframe) {
			t.Fatal("collector dropped the confirmed iframe capture")
		}
		if !c.Add(top) {
			t.Fatal("collector did not promote the top-frame capture")
		}
		got := c.List()
		if len(got) != 1 || !got[0].topFrame || got[0].AudioURL != audioB || got[0].confirmed {
			t.Fatalf("top-frame promotion = %+v, want unconfirmed audio %q under the top owner", got, audioB)
		}
	})

	t.Run("opaque-to-verified scope upgrade keeps confirmed audio", func(t *testing.T) {
		opaque := SniffedStream{
			URL: video, Referer: iframeOrigin + "/embed", AudioURL: audioA,
			SiteID: "bilibili", MediaID: "bilibili:BV1:11", confirmed: true,
			frame: "f1", frameReg: 1, frameEpoch: 1,
			pageOrigin: pageOrigin, unverifiedFrame: true,
		}
		verified := SniffedStream{
			URL: video, Referer: iframeOrigin + "/embed", AudioURL: audioB,
			SiteID: "bilibili", MediaID: "bilibili:BV1:11",
			frame: "f1", frameReg: 1, frameEpoch: 1,
			frameOrigin: iframeOrigin, pageOrigin: pageOrigin,
		}
		c := NewStreamCollector()
		if !c.Add(opaque) {
			t.Fatal("collector dropped the opaque capture")
		}
		if !c.Add(verified) {
			t.Fatal("collector did not apply the verified scope upgrade")
		}
		got := c.List()
		if len(got) != 1 || got[0].AudioURL != audioA || !got[0].confirmed ||
			got[0].frameOrigin != iframeOrigin || got[0].unverifiedFrame {
			t.Fatalf("scope upgrade = %+v, want confirmed audio %q retained under the verified scope", got, audioA)
		}
	})
}

// Finding 4 (P3): When a provisional capture is upgraded to confirmed, the
// confirming observation owns mediaID -- including an empty value.
func TestPreloadConfirmedObservationOwnsMediaID(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1"
	const api = "https://api.bilibili.com/x/player/playurl"
	const video = "https://upos-a.bilivideo.com/video.m4s"
	const audio = "https://upos-a.bilivideo.com/audio.m4s"

	exercise := `
		const api = "` + api + `";
		const video = "` + video + `";
		const audio = "` + audio + `";
		xhr(api, {data: {cid: 11, dash: {duration: 60,
			video: [{baseUrl: video, height: 1080}], audio: [{baseUrl: audio}]}}});
		assert.deepEqual(capture().map(r => [r.url, r.confirmed, r.mediaID]),
			[[video, undefined, "bilibili:BV1:11"]]);
		xhr(api + "?bvid=BV1", {data: {bvid: "BV1", dash: {duration: 60,
			video: [{baseUrl: video, height: 1080}], audio: [{baseUrl: audio}]}}});
		assert.deepEqual(capture().map(r => [r.url, r.confirmed, r.mediaID]),
			[[video, true, undefined]]);
	`
	stages := episodeFixtureStages(t, page, exercise, 3)
	collector := NewStreamCollector()
	for _, row := range ParseSniffedJSON(stages[0], page, "Title", "UA") {
		collector.Add(row)
	}
	if got := collector.List(); len(got) != 1 || got[0].MediaID != "bilibili:BV1:11" || got[0].confirmed {
		t.Fatalf("provisional capture = %+v, want unconfirmed mediaID bilibili:BV1:11", got)
	}
	for _, row := range ParseSniffedJSON(stages[1], page, "Title", "UA") {
		collector.Add(row)
	}
	got := collector.List()
	if len(got) != 1 || !got[0].confirmed || got[0].MediaID != "" {
		t.Fatalf("confirmed capture = %+v, want the confirming observation's empty mediaID", got)
	}
}

// Finding 5 (P3): Bounded evidence of earlier emissions must survive the
// 600-URL drain eviction so the per-response 64-cap retraction still
// prioritizes a URL the host may hold.
func TestPreloadRetractionEvidenceSurvivesDrainEviction(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const api = "https://v.qq.com/proxyhttp"
	const manifest = "https://apdcdn.tc.qq.com/original.m3u8"

	exercise := `
		const api = "` + api + `";
		const manifest = "` + manifest + `";
		resource(manifest);
		assert.deepEqual(capture().map(r => r.url), [manifest]);
		for (let batch = 0; batch < 10; batch++) {
			for (let i = 0; i < 60; i++) resource("https://apdcdn.tc.qq.com/fill-" + batch + "-" + i + ".m3u8");
			capture();
		}
		const items = [];
		for (let i = 0; i < 64; i++) items.push({vid: "ep2", hls_url: "https://apdcdn.tc.qq.com/unseen-" + i + ".m3u8"});
		items.push({vid: "ep2", hls_url: manifest});
		xhr(api, {vinfo: JSON.stringify({vl: {vi: items}})});
		const rows = capture();
		const row = rows.find(r => r.url === manifest);
		assert.ok(row, "evicted captured URL missed the per-response retraction");
		assert.equal(row.source, "site.suppressed");
	`
	stages := episodeFixtureStages(t, page, exercise, 13)
	collector := NewStreamCollector()
	for i := 0; i < 11; i++ {
		for _, row := range ParseSniffedJSON(stages[i], page, "Title", "UA") {
			collector.Add(row)
		}
	}
	found := false
	for _, row := range collector.List() {
		if row.URL == manifest {
			found = true
		}
	}
	if !found {
		t.Fatalf("collector no longer holds %q before the late retraction", manifest)
	}
	for _, row := range ParseSniffedJSON(stages[11], page, "Title", "UA") {
		collector.Add(row)
	}
	for _, row := range collector.List() {
		if row.URL == manifest {
			t.Fatalf("collector retained %q after the per-response retraction", manifest)
		}
	}
}

// runWave5SiteFixtureWithSetup is runWave5SiteFixture with a setup script that
// seeds page state before the preload runs.
func runWave5SiteFixtureWithSetup(t *testing.T, page, setup, exercise string) {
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
