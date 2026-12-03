package browser

import (
	"os/exec"
	"strings"
	"testing"
)

func TestPreloadBilibiliRequiresMatchingEpisodeEvidence(t *testing.T) {
	const api = "https://api.bilibili.com/x/player/playurl"
	const manifest = "https://v.bilivideo.cn/episode.m3u8"
	for _, tc := range []struct {
		name, pageQuery, rejectedQuery, unverifiedQuery, unverifiedResponse string
	}{
		{"unverified AV alias", "", "?bvid=BV2&cid=11", "?avid=999&cid=11", "{}"},
		{"missing CID", "?cid=11", "?bvid=BV1&cid=22", "", `{bvid:"BV1"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exercise := `
				const response = (ids) => ({data:{...ids,durl:[{url:"` + manifest + `"}]}});
				resource("` + manifest + `");
				capture();
				xhr("` + api + tc.rejectedQuery + `", response({}));
				capture();
				xhr("` + api + tc.unverifiedQuery + `", response(` + tc.unverifiedResponse + `));
				capture();
				xhr("` + api + `?bvid=BV1", response({avid:123,cid:11}));
				capture();
			`
			page := "https://www.bilibili.com/video/BV1" + tc.pageQuery
			stages := episodeFixtureStages(t, page, exercise, 5)
			collector := NewStreamCollector()
			addEpisodeStage(t, collector, stages[0], page, manifest, false)
			retractEpisodeStage(t, collector, stages[1], page, manifest)
			if rows := ParseSniffedJSON(stages[2], page, "Title", "UA"); len(rows) != 0 {
				t.Errorf("preload restored the stream without matching episode evidence: %+v", rows)
				for _, row := range rows {
					collector.Add(row)
				}
			}
			if rows := collector.List(); len(rows) != 0 {
				t.Errorf("collector restored the stream without matching episode evidence: %+v", rows)
			}
			if row := addEpisodeStage(t, collector, stages[3], page, manifest, true); row.MediaID != "bilibili:BV1:11" {
				t.Errorf("matching Bilibili media ID = %q, want bilibili:BV1:11", row.MediaID)
			}
		})
	}
}

func TestPreloadMGTVRetractionReachesCollector(t *testing.T) {
	const page = "https://www.mgtv.com/b/555/111.html"
	const manifest = "https://cdn.mgtv.com/episode.m3u8"
	exercise := `
		resource("` + manifest + `");
		capture();
		xhr("https://pcweb.api.mgtv.com/player/video?videoId=222", {
			data:{info:{videoId:222},stream:[{url:"` + manifest + `"}]}
		});
		assert.deepEqual(capture().map(row => [row.url,row.source]), [["` + manifest + `","site.suppressed"]]);
	`
	stages := episodeFixtureStages(t, page, exercise, 3)
	collector := NewStreamCollector()
	addEpisodeStage(t, collector, stages[0], page, manifest, false)
	retractEpisodeStage(t, collector, stages[1], page, manifest)
}

func TestPreloadDouyinMismatchedAdDoesNotPermanentlyExcludeURL(t *testing.T) {
	const page = "https://www.douyin.com/video/1"
	const video = "https://v.zjcdn.com/shared.mp4"
	for _, tc := range []struct{ name, query string }{
		{"mismatch in request and response", "?aweme_id=2"},
		{"mismatch in response only", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exercise := `
				const apiURL = "https://www.douyin.com/aweme/v1/web/aweme/detail/";
				const response = (id, ads) => ({aweme_detail:{
					aweme_id:id, is_ads:ads, video:{play_addr:{url_list:["` + video + `"]}}
				}});
				resource("` + video + `");
				capture();
				xhr(apiURL + "` + tc.query + `", response(2,true));
				capture();
				xhr(apiURL + "?aweme_id=1", response(1,false));
				capture();
			`
			stages := episodeFixtureStages(t, page, exercise, 4)
			collector := NewStreamCollector()
			addEpisodeStage(t, collector, stages[0], page, video, false)
			retractEpisodeStage(t, collector, stages[1], page, video)
			if row := addEpisodeStage(t, collector, stages[2], page, video, true); row.MediaID != "douyin:1" {
				t.Errorf("matching Douyin media ID = %q, want douyin:1", row.MediaID)
			}
		})
	}
}

func episodeFixtureStages(t *testing.T, page, exercise string, want int) []string {
	t.Helper()
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
	out, err := exec.Command(mustNode(t), harness, preload, drain, page, "", exercise, b.Secret(), b.PropertyName()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	stages := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(stages) != want {
		t.Fatalf("got %d drains, want %d: %s", len(stages), want, out)
	}
	return stages
}

func addEpisodeStage(t *testing.T, collector *StreamCollector, stage, page, url string, confirmed bool) SniffedStream {
	t.Helper()
	for _, row := range ParseSniffedJSON(stage, page, "Title", "UA") {
		collector.Add(row)
	}
	got := collector.List()
	if len(got) != 1 || got[0].URL != url || got[0].confirmed != confirmed {
		t.Fatalf("collector = %+v, want one capture for %q (confirmed=%v), drain=%s", got, url, confirmed, stage)
	}
	return got[0]
}

func retractEpisodeStage(t *testing.T, collector *StreamCollector, stage, page, url string) {
	t.Helper()
	for _, row := range ParseSniffedJSON(stage, page, "Title", "UA") {
		collector.Add(row)
	}
	if got := collector.List(); len(got) != 0 {
		t.Fatalf("collector retained %q after a retraction: %+v, drain=%s", url, got, stage)
	}
}
