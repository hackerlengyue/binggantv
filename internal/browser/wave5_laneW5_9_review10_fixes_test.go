package browser

import (
	"os/exec"
	"strings"
	"testing"
)

// Review #10 (Wave-5 Lane W5-9) regression tests.

// review10Stages runs one exercise against the real preload in node and
// returns every drain it printed.
func review10Stages(t *testing.T, page, setup, exercise string, want int) []string {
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

func review10Collect(t *testing.T, collector *StreamCollector, stages []string, page string) {
	t.Helper()
	for _, stage := range stages {
		for _, row := range ParseSniffedJSON(stage, page, "Title", "UA") {
			collector.Add(row)
		}
	}
}

// Finding 1 (P2), repro A: an unverified player-state hint is not evidence
// that the route targets another part. Introducing it must not emit an
// authoritative episodeStale retraction for a stream the page already
// confirmed.
func TestPreloadReview10UnverifiedHintDoesNotRetractConfirmedStream(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"
	const part2 = "https://v.bilivideo.cn/part2.m3u8"
	const part1 = "https://v.bilivideo.cn/part1.m3u8"

	exercise := `
		const api = "` + api + `";
		const part2 = "` + part2 + `";
		const part1 = "` + part1 + `";
		xhr(api + "?bvid=BV1&cid=22", {data: {bvid: "BV1", aid: 123, cid: 22, durl: [{url: part2}]}});
		assert.deepEqual(capture().map(r => [r.url, r.confirmed]), [[part2, true]]);
		ctx.__playinfo__ = {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: part1}]}};
		const rows = capture();
		assert.ok(!rows.some(r => r.url === part2 && r.source === "site.suppressed"),
			"the unverified player-state hint retracted the confirmed stream: " + JSON.stringify(rows));
	`
	stages := review10Stages(t, page, "", exercise, 3)
	collector := NewStreamCollector()
	review10Collect(t, collector, stages[:2], page)
	found := false
	for _, row := range collector.List() {
		if row.URL == part2 && row.confirmed {
			found = true
		}
	}
	if !found {
		t.Fatalf("collector lost the confirmed part-2 stream after the unverified hint: %+v", collector.List())
	}
}

// Finding 1 (P2), repro B: the first transition from a hinted CID to a
// verified one must revalidate even when the numeric CID is unchanged, so a
// provisional capture recorded under another CID is retracted.
func TestPreloadReview10HintToVerifiedTransitionRetractsWrongPart(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"
	const wrong = "https://v.bilivideo.cn/wrong-part.m3u8"

	setup := `ctx.__playinfo__ = {data: {bvid: "BV1", aid: 123, cid: 22}};`
	exercise := `
		const api = "` + api + `";
		const wrong = "` + wrong + `";
		assert.deepEqual(capture(), []);
		xhr(api + "?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: wrong}]}});
		const provisional = capture().find(r => r.url === wrong);
		assert.ok(provisional, "the provisional wrong-part capture was not emitted");
		assert.equal(provisional.confirmed, undefined);
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 22}]}};
		const rows = capture();
		assert.ok(rows.some(r => r.url === wrong && r.source === "site.suppressed" && r.episodeStale === true),
			"verifying CID 22 did not retract the wrong-part capture: " + JSON.stringify(rows));
	`
	stages := review10Stages(t, page, setup, exercise, 4)
	collector := NewStreamCollector()
	review10Collect(t, collector, stages[:2], page)
	if rows := collector.List(); len(rows) != 1 || rows[0].URL != wrong || rows[0].confirmed {
		t.Fatalf("collector = %+v, want one provisional wrong-part capture", rows)
	}
	review10Collect(t, collector, stages[2:3], page)
	if rows := collector.List(); len(rows) != 0 {
		t.Fatalf("collector kept the wrong-part capture after the verified CID change: %+v", rows)
	}
}

// Finding 2 (P2), repro A: the active route's URL CID is authoritative even
// when the bounded route-CID history is saturated, and saturation must evict
// an older entry instead of refusing to track the active route.
func TestPreloadReview10SaturatedRouteCIDHistoryTrustsURL(t *testing.T) {
	const page = "https://www.bilibili.com/video/BVseed"
	const wrong = "https://v.bilivideo.cn/wrong.m3u8"

	exercise := `
		for (let i = 0; i < 64; i++) {
			ctx.location.href = "https://www.bilibili.com/video/BVfill" + i + "?p=1&cid=" + (100 + i);
			capture();
		}
		ctx.location.href = "https://www.bilibili.com/video/BVnew?p=2&cid=22";
		capture();
		xhr("https://api.bilibili.com/x/player/playurl?bvid=BVnew&cid=11",
			{data: {bvid: "BVnew", aid: 9, cid: 11, durl: [{url: "` + wrong + `"}]}});
		const rows = capture();
		assert.deepEqual(rows.filter(r => r.url === "` + wrong + `"), [],
			"a CID 11 response was emitted on the ?cid=22 route after saturation");
	`
	review10Stages(t, page, "", exercise, 67)
}

// Finding 2 (P2), repro B: a same-video p=1 -> p=2 transition must prove the
// video multipart even after the bounded route-part history is saturated, so a
// replayed part-1 response stays provisional on the p=2 route.
func TestPreloadReview10SaturatedRoutePartsTracksMultipart(t *testing.T) {
	const page = "https://www.bilibili.com/video/BVseed"
	const part1 = "https://v.bilivideo.cn/replayed-part1.m3u8"

	exercise := `
		for (let i = 0; i < 64; i++) {
			ctx.location.href = "https://www.bilibili.com/video/BVfill" + i + "?p=1";
			capture();
		}
		ctx.location.href = "https://www.bilibili.com/video/BVnew?p=1";
		capture();
		ctx.location.href = "https://www.bilibili.com/video/BVnew?p=2";
		capture();
		xhr("https://api.bilibili.com/x/player/playurl?bvid=BVnew&cid=11",
			{data: {bvid: "BVnew", aid: 9, cid: 11, durl: [{url: "` + part1 + `"}]}});
		const row = capture().find(r => r.url === "` + part1 + `");
		assert.ok(row, "the replayed part-1 response was not emitted");
		assert.equal(row.confirmed, undefined,
			"the replayed part-1 response was confirmed after route-part saturation");
	`
	review10Stages(t, page, "", exercise, 68)
}

// Finding 3 (P2), repro A: a provisional CID observation must not overwrite
// the CID ledger entry of the effective confirmed capture, so verifying the
// confirmed CID later does not retract the URL.
func TestPreloadReview10ProvisionalCIDDoesNotOverwriteConfirmedLedger(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"
	const shared = "https://v.bilivideo.cn/shared.m3u8"

	exercise := `
		const api = "` + api + `";
		const shared = "` + shared + `";
		xhr(api + "?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: shared}]}});
		const confirmed = capture().find(r => r.url === shared);
		assert.ok(confirmed, "the confirmed capture was not emitted");
		assert.equal(confirmed.confirmed, true);
		assert.equal(confirmed.mediaID, "bilibili:BV1:11");
		xhr(api + "?cid=22", {data: {cid: 22, durl: [{url: shared}]}});
		// The provisional observation is identical to the confirmed one once
		// its mediaID is preserved, so a forced drain replays retained history.
		const merged = capture(true).find(r => r.url === shared);
		assert.ok(merged, "the merged capture was not emitted");
		assert.equal(merged.mediaID, "bilibili:BV1:11",
			"the visible capture no longer names the confirmed CID");
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 11}]}};
		const rows = capture();
		assert.ok(!rows.some(r => r.url === shared && r.source === "site.suppressed"),
			"verifying the confirmed CID retracted the URL after a provisional overwrite: " + JSON.stringify(rows));
	`
	stages := review10Stages(t, page, "", exercise, 4)
	collector := NewStreamCollector()
	review10Collect(t, collector, stages[:3], page)
	if rows := collector.List(); len(rows) != 1 || rows[0].URL != shared || !rows[0].confirmed ||
		rows[0].MediaID != "bilibili:BV1:11" {
		t.Fatalf("collector = %+v, want the confirmed capture with CID 11", rows)
	}
}

// Finding 3 (P2), repro B: a confirmed observation with an empty mediaID owns
// the effective capture's CID and must clear the URL's provisional ledger
// entry, so verifying the route CID later does not retract it.
func TestPreloadReview10ConfirmedEmptyMediaIDClearsCIDLedger(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"
	const shared = "https://v.bilivideo.cn/empty-id.m3u8"

	exercise := `
		const api = "` + api + `";
		const shared = "` + shared + `";
		xhr(api + "?cid=22", {data: {cid: 22, durl: [{url: shared}]}});
		const provisional = capture().find(r => r.url === shared);
		assert.ok(provisional, "the provisional CID 22 capture was not emitted");
		assert.equal(provisional.confirmed, undefined);
		assert.equal(provisional.mediaID, "bilibili:BV1:22");
		xhr(api + "?bvid=BV1", {data: {durl: [{url: shared}]}});
		const confirmed = capture().find(r => r.url === shared);
		assert.ok(confirmed, "the confirmed capture was not emitted");
		assert.equal(confirmed.confirmed, true);
		assert.equal(confirmed.mediaID, undefined,
			"the confirming observation did not own the empty mediaID");
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 11}]}};
		const rows = capture();
		assert.ok(!rows.some(r => r.url === shared && r.source === "site.suppressed"),
			"a verified route CID retracted a capture with no CID evidence: " + JSON.stringify(rows));
	`
	stages := review10Stages(t, page, "", exercise, 4)
	collector := NewStreamCollector()
	review10Collect(t, collector, stages[:3], page)
	if rows := collector.List(); len(rows) != 1 || rows[0].URL != shared || !rows[0].confirmed || rows[0].MediaID != "" {
		t.Fatalf("collector = %+v, want the confirmed capture with an empty mediaID", rows)
	}
}

// Finding 4 (P2): emission evidence must use the collector's own retention
// priority. One confirmed MP4 followed by 180 confirmed video-only DASH URLs
// leaves both at priority 2, so the collector keeps the first MP4 and the
// preload must keep its CID evidence: verifying CID 22 then retracts every
// wrong-part capture, including the MP4.
func TestPreloadReview10EmissionEvidencePriorityMatchesCollector(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?p=2"
	const api = "https://api.bilibili.com/x/player/playurl"
	const mp4 = "https://upos-a.bilivideo.com/main.mp4"

	setup := `ctx.__playinfo__ = {data: {bvid: "BV1", aid: 123, cid: 11}};`
	exercise := `
		const api = "` + api + `";
		const mp4 = "` + mp4 + `";
		xhr(api + "?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11, durl: [{url: mp4}]}});
		capture();
		for (let i = 0; i < 180; i++) {
			xhr(api + "?bvid=BV1&cid=11", {data: {bvid: "BV1", aid: 123, cid: 11,
				dash: {duration: 60, video: [{baseUrl: "https://upos-a.bilivideo.com/seg-" + i + ".m4s", height: 1080}]}}});
			if ((i + 1) % 30 === 0) capture();
		}
		ctx.__INITIAL_STATE__ = {videoData: {bvid: "BV1", aid: 123, pages: [{page: 1, cid: 11}, {page: 2, cid: 22}]}};
		capture();
	`
	stages := review10Stages(t, page, setup, exercise, 9)
	collector := NewStreamCollector()
	// The first seven drains deliver the MP4 and all 180 DASH captures.
	review10Collect(t, collector, stages[:7], page)
	found := false
	for _, row := range collector.List() {
		if row.URL == mp4 {
			found = true
		}
	}
	if !found {
		t.Fatalf("collector dropped the first MP4 before the retraction: %+v", collector.List())
	}
	// The eighth drain verifies CID 22 and retracts the wrong-part captures.
	review10Collect(t, collector, stages[7:8], page)
	for _, row := range collector.List() {
		if row.URL == mp4 {
			t.Fatalf("collector kept the wrong-part MP4 after the verified CID change: %+v", collector.List())
		}
	}
	if rows := collector.List(); len(rows) != 0 {
		t.Fatalf("collector kept wrong-part streams after the verified CID change: %+v", rows)
	}
}

// Finding 5 (P3), repro A: an ownership change takes the incoming capture's
// mediaID with its context, including a provisional capture in a newer epoch
// and a provisional top-frame promotion.
func TestStreamCollectorOwnershipChangeAdoptsIncomingMediaID(t *testing.T) {
	const (
		pageOrigin  = "https://video.example"
		frameOrigin = "https://player.example"
		video       = "https://cdn.example/video.m3u8"
	)

	t.Run("newer epoch", func(t *testing.T) {
		c := NewStreamCollector()
		confirmed := SniffedStream{
			URL: video, Format: "hls", Kind: StreamPrimary,
			Referer: frameOrigin + "/embed", SiteID: "bilibili", MediaID: "bilibili:BV1:11",
			confirmed: true, frame: "f1", frameReg: 1, frameEpoch: 1,
			frameOrigin: frameOrigin, pageOrigin: pageOrigin,
		}
		if !c.Add(confirmed) {
			t.Fatal("collector dropped the confirmed capture")
		}
		replacement := SniffedStream{
			URL: video, Format: "hls", Kind: StreamPrimary,
			Referer: frameOrigin + "/embed", SiteID: "bilibili", MediaID: "bilibili:BV1:22",
			frame: "f1", frameReg: 1, frameEpoch: 2,
			frameOrigin: frameOrigin, pageOrigin: pageOrigin,
		}
		if !c.Add(replacement) {
			t.Fatal("collector did not apply the newer-epoch observation")
		}
		got := c.List()
		if len(got) != 1 || got[0].MediaID != "bilibili:BV1:22" || got[0].confirmed {
			t.Fatalf("newer-epoch capture = %+v, want the incoming provisional mediaID", got)
		}
	})

	t.Run("top-frame promotion", func(t *testing.T) {
		c := NewStreamCollector()
		iframe := SniffedStream{
			URL: video, Format: "hls", Kind: StreamPrimary,
			Referer: frameOrigin + "/embed", SiteID: "bilibili", MediaID: "bilibili:BV1:11",
			confirmed: true, frame: "f1", frameReg: 1, frameEpoch: 1,
			frameOrigin: frameOrigin, pageOrigin: pageOrigin,
		}
		if !c.Add(iframe) {
			t.Fatal("collector dropped the confirmed iframe capture")
		}
		top := SniffedStream{
			URL: video, Format: "hls", Kind: StreamPrimary,
			Referer: pageOrigin + "/watch", SiteID: "bilibili", MediaID: "bilibili:BV1:22",
			topFrame: true, frameOrigin: pageOrigin, pageOrigin: pageOrigin,
		}
		if !c.Add(top) {
			t.Fatal("collector did not promote the top-frame capture")
		}
		got := c.List()
		if len(got) != 1 || !got[0].topFrame || got[0].MediaID != "bilibili:BV1:22" || got[0].confirmed {
			t.Fatalf("top-frame promotion = %+v, want the incoming provisional mediaID", got)
		}
	})
}

// Finding 5 (P3), repro B: an observation from a different registration of the
// same frame ID is a different owner and must not overwrite the selected
// owner's confirmed empty mediaID.
func TestStreamCollectorForeignRegistrationCannotRefillEmptyMediaID(t *testing.T) {
	const (
		pageOrigin  = "https://video.example"
		frameOrigin = "https://player.example"
		video       = "https://cdn.example/video.m3u8"
	)
	c := NewStreamCollector()
	selected := SniffedStream{
		URL: video, Format: "hls", Kind: StreamPrimary,
		Referer: frameOrigin + "/embed", SiteID: "bilibili",
		confirmed: true, frame: "f1", frameReg: 1, frameEpoch: 1,
		frameOrigin: frameOrigin, pageOrigin: pageOrigin,
	}
	if !c.Add(selected) {
		t.Fatal("collector dropped the confirmed selected capture")
	}
	foreign := SniffedStream{
		URL: video, Format: "hls", Kind: StreamPrimary,
		Referer: frameOrigin + "/embed", SiteID: "bilibili", MediaID: "bilibili:BV1:22",
		confirmed: true, frame: "f1", frameReg: 2, frameEpoch: 1,
		frameOrigin: frameOrigin, pageOrigin: pageOrigin,
	}
	// The observation is recorded as another owner even when it cannot change
	// the selected stream, so Add may report false.
	c.Add(foreign)
	if len(c.owners[0]) != 2 {
		t.Fatalf("foreign registration was not recorded: %d owners", len(c.owners[0]))
	}
	got := c.List()
	if len(got) != 1 || got[0].MediaID != "" || !got[0].confirmed {
		t.Fatalf("selected owner = %+v, want its confirmed empty mediaID preserved", got)
	}
}
