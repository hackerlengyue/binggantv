package browser

import (
	"net/url"
	"os/exec"
	"strings"
	"testing"
)

func TestSitePreloadRejectsPrefetchedNextEpisodeTencentAndYouku(t *testing.T) {
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)

	cases := []struct{ name, page, exercise string }{
		{
			name: "tencent-video-rejects-next-episode-keeps-match-and-missing-id",
			page: "https://v.qq.com/x/cover/cid1/ep1.html",
			exercise: `
				// Prefetched next episode in vinfo body must be rejected.
				await api("https://v.qq.com/proxyhttp", {
					vinfo: JSON.stringify({vl: {vi: [{td: "60", vid: "ep2", fn: "next.mp4", fvkey: "k2", ul: {ui: [{url: "https://apdcdn.tc.qq.com/"}]}}]}})
				});
				assert.deepEqual(capture(), []);

				// Prefetched next episode via API query vid must be rejected.
				await api("https://video.qq.com/getvinfo?vid=ep2", {
					vl: {vi: [{td: "60", fn: "query-next.mp4", fvkey: "k3", ul: {ui: [{url: "https://apdcdn.tc.qq.com/"}]}}]}
				});
				assert.deepEqual(capture(), []);

				// Matching episode ID succeeds.
				await api("https://v.qq.com/proxyhttp", {
					vinfo: JSON.stringify({vl: {vi: [{td: "65", vid: "ep1", fn: "current.mp4", fvkey: "k1", ul: {ui: [{url: "https://apdcdn.tc.qq.com/"}]}}]}})
				});
				const matched = capture();
				assert.equal(matched.length, 1);
				assert.equal(matched[0].url, "https://apdcdn.tc.qq.com/current.mp4?vkey=k1");
				assert.equal(matched[0].mediaID, "tencent:ep1");

				// Missing episode ID in response still falls back to route ID.
				await api("https://v.qq.com/proxyhttp", {
					vinfo: JSON.stringify({vl: {vi: [{td: "65", fn: "fallback.mp4", fvkey: "kf", ul: {ui: [{url: "https://apdcdn.tc.qq.com/"}]}}]}})
				});
				const fallback = capture();
				assert.equal(fallback.length, 1);
				assert.equal(fallback[0].url, "https://apdcdn.tc.qq.com/fallback.mp4?vkey=kf");
				assert.equal(fallback[0].mediaID, "tencent:ep1");
			`,
		},
		{
			name: "youku-rejects-next-episode-keeps-match-and-missing-id",
			page: "https://v.youku.com/v_show/id_XEP1==.html",
			exercise: `
				// Prefetched next episode via query vid must be rejected.
				xhr("https://ups.youku.com/ups/get.json?vid=XEP2==", {
					data: {video: {seconds: 70}, stream: [{m3u8_url: "https://pl-ali.youku.com/query-next.m3u8"}]}
				});
				assert.deepEqual(capture(), []);

				// Prefetched next episode in data.video.encodeid must be rejected.
				xhr("https://ups.youku.com/ups/get.json", {
					data: {video: {encodeid: "XEP2==", seconds: 70}, stream: [{m3u8_url: "https://pl-ali.youku.com/body-next.m3u8"}]}
				});
				assert.deepEqual(capture(), []);

				// Matching encodeid (with padding normalized) succeeds.
				xhr("https://ups.youku.com/ups/get.json", {
					data: {video: {encodeid: "XEP1==", seconds: 72}, stream: [{m3u8_url: "https://pl-ali.youku.com/current.m3u8"}]}
				});
				const matched = capture();
				assert.equal(matched.length, 1);
				assert.equal(matched[0].url, "https://pl-ali.youku.com/current.m3u8");
				assert.equal(matched[0].mediaID, "youku:XEP1");

				// Missing encodeid/vid in response still falls back to route ID.
				xhr("https://ups.youku.com/ups/get.json", {
					data: {video: {seconds: 72}, stream: [{m3u8_url: "https://pl-ali.youku.com/fallback.m3u8"}]}
				});
				const fallback = capture();
				assert.equal(fallback.length, 1);
				assert.equal(fallback[0].url, "https://pl-ali.youku.com/fallback.m3u8");
				assert.equal(fallback[0].mediaID, "youku:XEP1");
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(mustNode(t), harness, preload, drain, tc.page, "", tc.exercise, b.Secret(), b.PropertyName()).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		})
	}
}

func TestTrailingDNSDotSiteExtractionGoAndJS(t *testing.T) {
	mustURL := func(raw string) *url.URL {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	rule, mode := siteForPage(mustURL("https://bilibili.com./video/BV1"))
	if rule == nil || rule.ID != "bilibili" || mode != "vod" {
		t.Fatalf("siteForPage(bilibili.com.) = (%v, %q), want (bilibili, vod)", rule, mode)
	}
	if !rule.mediaHost("upos-a.bilivideo.com.") {
		t.Fatal("mediaHost rejected trailing DNS dot host")
	}
	if !rule.directMedia(mustURL("https://upos-a.bilivideo.com./upgcxcode/stream")) {
		t.Fatal("directMedia rejected trailing DNS dot host")
	}
	if !rule.exclude(mustURL("https://api.bilibili.com./x/player/playurl"), "application/json") {
		t.Fatal("exclude did not match trailing DNS dot API host")
	}

	// Verify preload JS extraction works when page, API, and media hosts carry trailing DNS dots.
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)

	cases := []struct {
		name, page, setup, exercise string
		wantURL, wantMediaID        string
	}{
		{
			name:        "bilibili-page-and-media-trailing-dot",
			page:        "https://bilibili.com./video/BV1",
			setup:       `ctx.__playinfo__={data:{bvid:"BV1",cid:101,dash:{duration:132.5,video:[{baseUrl:"https://upos-a.bilivideo.com./v.m4s",height:1080}],audio:[{base_url:"https://upos-a.bilivideo.com./a.m4s"}]}}}`,
			wantURL:     "https://upos-a.bilivideo.com./v.m4s",
			wantMediaID: "bilibili:BV1:101",
		},
		{
			name:        "bilibili-api-trailing-dot",
			page:        "https://www.bilibili.com./bangumi/play/ep1",
			exercise:    `xhr("https://api.bilibili.com./pgc/player/web/playurl",{result:{timelength:101250,durl:[{url:"https://v.bilivideo.cn./v.flv"}]}})`,
			wantURL:     "https://v.bilivideo.cn./v.flv",
			wantMediaID: "",
		},
		{
			name:     "douyin-direct-media-trailing-dot",
			page:     "https://www.douyin.com./video/1",
			exercise: `resource("https://v1.zjcdn.com./video/tos/signed-id")`,
			wantURL:  "https://v1.zjcdn.com./video/tos/signed-id",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(mustNode(t), harness, preload, drain, tc.page, tc.setup, tc.exercise, b.Secret(), b.PropertyName()).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			collector := NewStreamCollector()
			for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
				for _, row := range ParseSniffedJSON(line, tc.page, "Title", "UA") {
					collector.Add(row)
				}
			}
			rows := collector.List()
			if len(rows) != 1 || rows[0].URL != tc.wantURL || rows[0].MediaID != tc.wantMediaID {
				t.Fatalf("rows = %+v, want url=%q mediaID=%q; raw=%s", rows, tc.wantURL, tc.wantMediaID, out)
			}
		})
	}
}

// TestSitePreloadSuppressesRejectedPrefetchedManifest covers the Youku
// prefetch flow: the next episode's playback response is rejected, but the
// page has already loaded its manifest through generic resource/fetch/XHR
// channels. Those independent captures must be suppressed for the route, and
// the suppression must be cleared when the route changes.
func TestSitePreloadSuppressesRejectedPrefetchedManifest(t *testing.T) {
	const page = "https://v.youku.com/v_show/id_XEP1%3D%3D.html"
	const rejected = "https://pl-ali.youku.com/query-next.m3u8"

	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)

	cases := []struct {
		name, exercise, wantURL, wantMediaID string
	}{
		{
			name: "encoded-padding-route-rejects-next-episode-and-suppresses-manifest",
			exercise: `
				// "XEP1%3D%3D" must decode before the episode check: vid=XEP2 is
				// rejected instead of bypassing the mismatch with an empty route ID.
				xhr("https://ups.youku.com/ups/get.json?vid=XEP2==", {data:{video:{seconds:70},stream:[{m3u8_url:"` + rejected + `"}]}});
				assert.deepEqual(capture(), []);

				// The prefetched manifest then loads through every generic channel;
				// none may reach the collector for the current route.
				resource("` + rejected + `");
				assert.deepEqual(capture(), []);
				await api("` + rejected + `", "manifest");
				assert.deepEqual(capture(), []);
				xhr("` + rejected + `", "manifest");
				assert.deepEqual(capture(), []);

				// The current episode still publishes with its decoded route ID.
				xhr("https://ups.youku.com/ups/get.json", {data:{video:{encodeid:"XEP1==",seconds:72},stream:[{m3u8_url:"https://pl-ali.youku.com/current.m3u8"}]}});
				assert.deepEqual(capture().map(row => [row.url, row.mediaID]),
					[["https://pl-ali.youku.com/current.m3u8", "youku:XEP1"]]);
			`,
			wantURL:     "https://pl-ali.youku.com/current.m3u8",
			wantMediaID: "youku:XEP1",
		},
		{
			name: "route-change-clears-rejected-manifest-suppression",
			exercise: `
				xhr("https://ups.youku.com/ups/get.json?vid=XEP2==", {data:{video:{seconds:70},stream:[{m3u8_url:"` + rejected + `"}]}});
				assert.deepEqual(capture(), []);
				resource("` + rejected + `");
				assert.deepEqual(capture(), []);

				// The same URL belongs to the new route once the page moves to it.
				ctx.history.pushState(null, "", "/v_show/id_XEP2%3D%3D.html");
				assert.ok(capture(true).some(row => row.url === "` + rejected + `"));
			`,
			wantURL: rejected,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(mustNode(t), harness, preload, drain, page, "", tc.exercise, b.Secret(), b.PropertyName()).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			collector := NewStreamCollector()
			for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
				for _, row := range ParseSniffedJSON(line, page, "Title", "UA") {
					collector.Add(row)
				}
			}
			rows := collector.List()
			if len(rows) != 1 || rows[0].URL != tc.wantURL || (tc.wantMediaID != "" && rows[0].MediaID != tc.wantMediaID) {
				t.Fatalf("collector rows = %+v, want url=%q mediaID=%q; raw=%s", rows, tc.wantURL, tc.wantMediaID, out)
			}
		})
	}
}

// TestSiteHostMultiplyDottedNamesRejected proves both the Go and preload host
// checks strip at most one trailing DNS dot, so "youku.com.." and
// "youku.com..." never fold into "youku.com" through nested normalization.
func TestSiteHostMultiplyDottedNamesRejected(t *testing.T) {
	if got := normalizeSiteHost("youku.com."); got != "youku.com" {
		t.Fatalf("normalizeSiteHost(single dot) = %q, want %q", got, "youku.com")
	}
	for _, host := range []string{"youku.com..", "youku.com...", "pl-ali.youku.com..", "pl-ali.youku.com..."} {
		if got := normalizeSiteHost(host); got != host {
			t.Errorf("normalizeSiteHost(%q) = %q, want the malformed name unchanged", host, got)
		}
		if matchesDomain(host, "youku.com") {
			t.Errorf("matchesDomain(%q, youku.com) = true, want false", host)
		}
	}
	rule, _ := siteForPage(func() *url.URL {
		u, err := url.Parse("https://v.youku.com/v_show/id_X.html")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}())
	if rule == nil {
		t.Fatal("youku page rule not found")
	}
	mustURL := func(raw string) *url.URL {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	if !rule.mediaHost("pl-ali.youku.com.") {
		t.Fatal("mediaHost rejected a single trailing DNS dot")
	}
	if !rule.directMedia(mustURL("https://pl-ali.youku.com./stream")) {
		t.Fatal("directMedia rejected a single trailing DNS dot on an extensionless path")
	}
	for _, host := range []string{"pl-ali.youku.com..", "pl-ali.youku.com..."} {
		if rule.mediaHost(host) {
			t.Errorf("mediaHost(%q) = true, want false", host)
		}
		if rule.directMedia(mustURL("https://" + host + "/stream")) {
			t.Errorf("directMedia(%q) = true, want false", host)
		}
	}
	dottedPage, err := url.Parse("https://v.youku.com../v_show/id_X.html")
	if err != nil {
		t.Fatal(err)
	}
	if dottedRule, _ := siteForPage(dottedPage); dottedRule != nil {
		t.Fatal("siteForPage accepted a multiply dotted page host")
	}

	// The preload's own host normalization must reject the same names while
	// still accepting a single trailing dot.
	runWave5SiteFixture(t, "https://v.youku.com/v_show/id_X.html", "", `
		for (const bad of ["https://youku.com../bad.m3u8", "https://pl-ali.youku.com../bad.m3u8", "https://pl-ali.youku.com.../bad3.m3u8"]) {
			xhr("https://ups.youku.com/ups/get.json", {data:{video:{seconds:70},stream:[{m3u8_url:bad}]}});
			assert.deepEqual(capture(), []);
		}
		xhr("https://ups.youku.com/ups/get.json", {data:{video:{seconds:70},stream:[{m3u8_url:"https://pl-ali.youku.com./good.m3u8"}]}});
		assert.deepEqual(capture().map(row => row.url), ["https://pl-ali.youku.com./good.m3u8"]);
	`)
}

// TestLatePrefetchRetractionRemovesCapturedWrongEpisode verifies Finding 1:
// when a prefetched wrong-episode manifest reaches Go's StreamCollector before
// the playback API response is rejected, Go accepts site.suppressed for both
// Youku and Tencent Video (retaining media-host checks) and removes the
// already-captured stream.
func TestLatePrefetchRetractionRemovesCapturedWrongEpisode(t *testing.T) {
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)

	cases := []struct {
		name        string
		page        string
		rejectedURL string
		currentURL  string
		wantMediaID string
		exercise    string
	}{
		{
			name:        "youku-late-retraction",
			page:        "https://v.youku.com/v_show/id_XEP1==.html",
			rejectedURL: "https://pl-ali.youku.com/late-next.m3u8",
			currentURL:  "https://pl-ali.youku.com/current.m3u8",
			wantMediaID: "youku:XEP1",
			exercise: `
				// 1. Prefetched wrong-episode manifest loads and drains into Go first.
				resource("https://pl-ali.youku.com/late-next.m3u8");
				assert.deepEqual(capture().map(row => row.url), ["https://pl-ali.youku.com/late-next.m3u8"]);

				// 2. Rejected playback response arrives later and retracts it.
				xhr("https://ups.youku.com/ups/get.json?vid=XEP2==", {
					data: {video: {seconds: 70}, stream: [{m3u8_url: "https://pl-ali.youku.com/late-next.m3u8"}]}
				});
				const retracted = capture();
				assert.deepEqual(retracted.map(row => [row.url, row.source]),
					[["https://pl-ali.youku.com/late-next.m3u8", "site.suppressed"]]);

				// 3. Current episode still publishes normally.
				xhr("https://ups.youku.com/ups/get.json", {
					data: {video: {encodeid: "XEP1==", seconds: 72}, stream: [{m3u8_url: "https://pl-ali.youku.com/current.m3u8"}]}
				});
				assert.deepEqual(capture().map(row => row.url), ["https://pl-ali.youku.com/current.m3u8"]);
			`,
		},
		{
			name:        "tencent-late-retraction",
			page:        "https://v.qq.com/x/cover/cid1/ep1.html",
			rejectedURL: "https://apdcdn.tc.qq.com/late-next.m3u8",
			currentURL:  "https://apdcdn.tc.qq.com/current.mp4?vkey=k1",
			wantMediaID: "tencent:ep1",
			exercise: `
				// 1. Prefetched wrong-episode manifest loads and drains into Go first.
				resource("https://apdcdn.tc.qq.com/late-next.m3u8");
				assert.deepEqual(capture().map(row => row.url), ["https://apdcdn.tc.qq.com/late-next.m3u8"]);

				// 2. Rejected playback response arrives later and retracts it.
				await api("https://v.qq.com/proxyhttp", {
					vinfo: JSON.stringify({vl: {vi: [{td: "60", vid: "ep2", ul: {ui: [{url: "https://apdcdn.tc.qq.com/", hls: {pt: "late-next.m3u8"}}]}}]}})
				});
				const retracted = capture();
				assert.deepEqual(retracted.map(row => [row.url, row.source]),
					[["https://apdcdn.tc.qq.com/late-next.m3u8", "site.suppressed"]]);

				// 3. Current episode still publishes normally.
				await api("https://v.qq.com/proxyhttp", {
					vinfo: JSON.stringify({vl: {vi: [{td: "65", vid: "ep1", fn: "current.mp4", fvkey: "k1", ul: {ui: [{url: "https://apdcdn.tc.qq.com/"}]}}]}})
				});
				assert.deepEqual(capture().map(row => row.url), ["https://apdcdn.tc.qq.com/current.mp4?vkey=k1"]);
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(mustNode(t), harness, preload, drain, tc.page, "", tc.exercise, b.Secret(), b.PropertyName()).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			collector := NewStreamCollector()
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if len(lines) < 3 {
				t.Fatalf("expected at least 3 drain lines (capture, retract, current), got %d: %s", len(lines), out)
			}
			// Drain 1: wrong-episode stream enters collector.
			for _, row := range ParseSniffedJSON(lines[0], tc.page, "Title", "UA") {
				collector.Add(row)
			}
			if rows := collector.List(); len(rows) != 1 || rows[0].URL != tc.rejectedURL {
				t.Fatalf("after drain 1: rows = %+v, want [%q]", rows, tc.rejectedURL)
			}
			// Drain 2: site.suppressed retracts the wrong-episode stream.
			for _, row := range ParseSniffedJSON(lines[1], tc.page, "Title", "UA") {
				collector.Add(row)
			}
			if rows := collector.List(); len(rows) != 0 {
				t.Fatalf("after drain 2 retraction: rows = %+v, want empty", rows)
			}
			// Drain 3: current episode enters collector.
			for _, line := range lines[2:] {
				for _, row := range ParseSniffedJSON(line, tc.page, "Title", "UA") {
					collector.Add(row)
				}
			}
			rows := collector.List()
			if len(rows) != 1 || rows[0].URL != tc.currentURL || rows[0].MediaID != tc.wantMediaID {
				t.Fatalf("final collector rows = %+v, want url=%q mediaID=%q", rows, tc.currentURL, tc.wantMediaID)
			}
		})
	}

	// Non-media-host site.suppressed markers must still be ignored for Youku and Tencent.
	for _, tc := range []struct{ page, foreign string }{
		{"https://v.youku.com/v_show/id_XEP1==.html", "https://cdn.other.example/foreign.m3u8"},
		{"https://v.qq.com/x/cover/cid1/ep1.html", "https://cdn.other.example/foreign.m3u8"},
	} {
		raw := `[{"url":"` + tc.foreign + `","source":"site.suppressed","top":true,"href":"` + tc.page + `","epoch":0}]`
		if got := ParseSniffedJSON(raw, tc.page, "Title", "UA"); len(got) != 0 {
			t.Fatalf("ParseSniffedJSON(%q) accepted non-media-host suppression: %+v", tc.page, got)
		}
	}
}

// TestTencentSuppressionCoversAssembledFormatsAndRequestMismatchVinfo verifies
// Finding 2: Tencent rejection suppression reuses playback URL assembly for
// ul.ui[].url + hls.pt and fn/fvkey, and parses embedded vinfo JSON even on a
// request-level episode mismatch.
func TestTencentSuppressionCoversAssembledFormatsAndRequestMismatchVinfo(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	runWave5SiteFixture(t, page, "", `
		// 1. ul.ui[].url + hls.pt inside a mismatched branch is suppressed.
		await api("https://v.qq.com/proxyhttp", {
			vinfo: JSON.stringify({vl: {vi: [{td: "60", vid: "ep2", ul: {ui: [{url: "https://apdcdn.tc.qq.com/", hls: {pt: "branch-next.m3u8?tok=abc"}}]}}]}})
		});
		assert.deepEqual(capture(), []);
		resource("https://apdcdn.tc.qq.com/branch-next.m3u8?tok=abc");
		assert.deepEqual(capture(), []);

		// 2. Request-level mismatch (?vid=ep2) still parses embedded vinfo JSON
		//    and suppresses ul.ui[].url + fn/fvkey AND ul.ui[].url + hls.pt.
		await api("https://v.qq.com/proxyhttp?vid=ep2", {
			vinfo: JSON.stringify({vl: {vi: [
				{td: "60", fn: "req-next.mp4", fvkey: "k9", ul: {ui: [{url: "https://apdcdn.tc.qq.com/"}]}},
				{td: "60", ul: {ui: [{url: "https://apdcdn.tc.qq.com/", hls: {pt: "req-next.m3u8"}}]}}
			]}})
		});
		assert.deepEqual(capture(), []);
		resource("https://apdcdn.tc.qq.com/req-next.mp4?vkey=k9");
		resource("https://apdcdn.tc.qq.com/req-next.m3u8");
		assert.deepEqual(capture(), []);

		// 3. Matching current episode still publishes cleanly.
		await api("https://v.qq.com/proxyhttp", {
			vinfo: JSON.stringify({vl: {vi: [{td: "65", vid: "ep1", fn: "cur.mp4", fvkey: "k1", ul: {ui: [{url: "https://apdcdn.tc.qq.com/"}]}}]}})
		});
		assert.deepEqual(capture().map(row => [row.url, row.mediaID]),
			[["https://apdcdn.tc.qq.com/cur.mp4?vkey=k1", "tencent:ep1"]]);
	`)
}

// TestRejectedPayloadDoesNotHideCurrentEpisode verifies Finding 3:
//  1. Unrelated metadata URLs in a rejected payload are never suppressed.
//  2. A URL shared by mismatched and matching branches (in the same response or
//     across separate responses, even after a prior site.suppressed drain) is
//     kept/restored when matching episode evidence confirms it.
func TestRejectedPayloadDoesNotHideCurrentEpisode(t *testing.T) {
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)

	t.Run("unrelated-metadata-url-not-suppressed", func(t *testing.T) {
		runWave5SiteFixture(t, "https://v.youku.com/v_show/id_XEP1==.html", "", `
			xhr("https://ups.youku.com/ups/get.json?vid=XEP2==", {
				data: {
					video: {seconds: 70},
					meta: {currentManifest: "https://pl-ali.youku.com/current-meta.m3u8"},
					stream: [{m3u8_url: "https://pl-ali.youku.com/rejected-next.m3u8"}]
				}
			});
			assert.deepEqual(capture(), []);
			// Rejected playback URL is suppressed, but the unrelated metadata URL is not.
			resource("https://pl-ali.youku.com/rejected-next.m3u8");
			resource("https://pl-ali.youku.com/current-meta.m3u8");
			assert.deepEqual(capture().map(row => row.url), ["https://pl-ali.youku.com/current-meta.m3u8"]);
		`)
		runWave5SiteFixture(t, "https://v.qq.com/x/cover/cid1/ep1.html", "", `
			await api("https://v.qq.com/proxyhttp?vid=ep2", {
				extra: {previous: "https://apdcdn.tc.qq.com/current-meta.m3u8"},
				vinfo: JSON.stringify({vl: {vi: [{td: "60", fn: "rejected.mp4", fvkey: "k2", ul: {ui: [{url: "https://apdcdn.tc.qq.com/"}]}}]}})
			});
			assert.deepEqual(capture(), []);
			resource("https://apdcdn.tc.qq.com/rejected.mp4?vkey=k2");
			resource("https://apdcdn.tc.qq.com/current-meta.m3u8");
			assert.deepEqual(capture().map(row => row.url), ["https://apdcdn.tc.qq.com/current-meta.m3u8"]);
		`)
	})

	t.Run("shared-url-in-same-payload-matching-branch-wins", func(t *testing.T) {
		runWave5SiteFixture(t, "https://v.qq.com/x/cover/cid1/ep1.html", "", `
			await api("https://v.qq.com/proxyhttp", {
				vinfo: JSON.stringify({vl: {vi: [
					{td: "60", vid: "ep2", ul: {ui: [{url: "https://apdcdn.tc.qq.com/", hls: {pt: "shared.m3u8"}}]}},
					{td: "65", vid: "ep1", ul: {ui: [{url: "https://apdcdn.tc.qq.com/", hls: {pt: "shared.m3u8"}}]}}
				]}})
			});
			assert.deepEqual(capture().map(row => [row.url, row.mediaID]),
				[["https://apdcdn.tc.qq.com/shared.m3u8", "tencent:ep1"]]);
		`)
	})

	t.Run("matching-response-overrides-prior-suppression-end-to-end", func(t *testing.T) {
		const page = "https://v.youku.com/v_show/id_XEP1==.html"
		const shared = "https://pl-ali.youku.com/shared.m3u8"
		exercise := `
			// 1. Generic capture of shared URL drains into Go collector.
			resource("` + shared + `");
			assert.deepEqual(capture().map(row => row.url), ["` + shared + `"]);

			// 2. Rejected ep2 response suppresses shared URL (retracted in Go).
			xhr("https://ups.youku.com/ups/get.json?vid=XEP2==", {
				data: {video: {seconds: 70}, stream: [{m3u8_url: "` + shared + `"}]}
			});
			assert.deepEqual(capture().map(row => [row.url, row.source]), [["` + shared + `", "site.suppressed"]]);

			// 3. Matching ep1 response confirms shared URL; must override suppression.
			xhr("https://ups.youku.com/ups/get.json", {
				data: {video: {encodeid: "XEP1==", seconds: 72}, stream: [{m3u8_url: "` + shared + `"}]}
			});
			assert.deepEqual(capture().map(row => [row.url, row.mediaID]), [["` + shared + `", "youku:XEP1"]]);

			// 4. Subsequent rejected ep3 response mentioning the same URL must NOT suppress it again.
			xhr("https://ups.youku.com/ups/get.json?vid=XEP3==", {
				data: {video: {seconds: 70}, stream: [{m3u8_url: "` + shared + `"}]}
			});
			assert.deepEqual(capture(), []);
		`
		out, err := exec.Command(mustNode(t), harness, preload, drain, page, "", exercise, b.Secret(), b.PropertyName()).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		collector := NewStreamCollector()
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) < 3 {
			t.Fatalf("expected at least 3 drain lines, got %d: %s", len(lines), out)
		}
		for _, row := range ParseSniffedJSON(lines[0], page, "Title", "UA") {
			collector.Add(row)
		}
		if rows := collector.List(); len(rows) != 1 || rows[0].URL != shared {
			t.Fatalf("after drain 1: rows = %+v", rows)
		}
		for _, row := range ParseSniffedJSON(lines[1], page, "Title", "UA") {
			collector.Add(row)
		}
		if rows := collector.List(); len(rows) != 0 {
			t.Fatalf("after drain 2 suppression: rows = %+v, want empty", rows)
		}
		for _, line := range lines[2:] {
			for _, row := range ParseSniffedJSON(line, page, "Title", "UA") {
				collector.Add(row)
			}
		}
		rows := collector.List()
		if len(rows) != 1 || rows[0].URL != shared || rows[0].MediaID != "youku:XEP1" {
			t.Fatalf("after matching confirmation: rows = %+v, want url=%q mediaID=%q", rows, shared, "youku:XEP1")
		}
	})
}
