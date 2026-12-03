package browser

import "testing"

func TestPreloadBilibiliRejectsConflictingEpisodeAliases(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?cid=11"
	const manifest = "https://v.bilivideo.cn/episode.m3u8"
	for _, tc := range []struct{ name, branch string }{
		{"aid", `{aid:999,cid:11}`},
		{"avid", `{avid:999,cid:11}`},
		{"conflicting AV aliases", `{bvid:"BV1",aid:123,avid:999,cid:11}`},
		{"bvid", `{bvid:"BV2",aid:123,cid:11}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stages := episodeFixtureStages(t, page, `
				const apiURL = "https://api.bilibili.com/x/player/playurl";
				const url = "`+manifest+`";
				const branch = ids => ({...ids,durl:[{url}]});
				resource(url);
				capture();
				xhr(apiURL + "?bvid=BV2&cid=11", {data:branch({})});
				capture();
				xhr(apiURL, {data:{bvid:"BV1",aid:123,cid:11,child:branch(`+tc.branch+`)}});
				capture();
				xhr(apiURL, {data:{bvid:"BV1",aid:123,cid:11,child:branch({aid:123,cid:11})}});
				capture();
			`, 5)
			collector := NewStreamCollector()
			addEpisodeStage(t, collector, stages[0], page, manifest, false)
			retractEpisodeStage(t, collector, stages[1], page, manifest)
			if rows := ParseSniffedJSON(stages[2], page, "Title", "UA"); len(rows) != 0 {
				t.Fatalf("conflicting branch restored %s", stages[2])
			}
			if row := addEpisodeStage(t, collector, stages[3], page, manifest, true); row.MediaID != "bilibili:BV1:11" {
				t.Errorf("matching Bilibili media ID = %q", row.MediaID)
			}
		})
	}
}

func TestPreloadTencentRejectedBranchLeavesBudgetForMatchingSibling(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const next = "https://apdcdn.tc.qq.com/next.m3u8"
	const current = "https://apdcdn.tc.qq.com/current.m3u8"
	stages := episodeFixtureStages(t, page, `
		resource("`+next+`");
		capture();
		const next = {vid:"ep2",hls_url:"`+next+`"};
		for (let i = 0; i < 14; i++) next["unused"+i] = Array(125).fill(1);
		xhr("https://v.qq.com/proxyhttp", {vinfo:JSON.stringify({vl:{vi:[
			next, {vid:"ep1",hls_url:"`+current+`"}
		]}})});
		capture();
	`, 3)
	collector := NewStreamCollector()
	addEpisodeStage(t, collector, stages[0], page, next, false)
	if row := addEpisodeStage(t, collector, stages[1], page, current, true); row.MediaID != "tencent:ep1" {
		t.Errorf("matching Tencent media ID = %q", row.MediaID)
	}
}

func TestPreloadBilibiliUnidentifiedRouteDoesNotConfirmEpisode(t *testing.T) {
	const manifest = "https://v.bilivideo.cn/episode.m3u8"
	for _, tc := range []struct {
		path      string
		confirmed bool
	}{
		{"/bangumi/play/ep123", false},
		{"/video/BV4?cid=42", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			page := "https://www.bilibili.com" + tc.path
			stages := episodeFixtureStages(t, page, `
				xhr("https://api.bilibili.com/x/player/playurl?bvid=BV4&cid=42", {
					data:{durl:[{url:"`+manifest+`"}]}
				});
			`, 1)
			addEpisodeStage(t, NewStreamCollector(), stages[0], page, manifest, tc.confirmed)
		})
	}
}

func TestPreloadRepeatedRejectedURLDoesNotConsumeRetractionSlots(t *testing.T) {
	const page = "https://www.douyin.com/video/1"
	const repeated = "https://v.zjcdn.com/repeated.mp4"
	const next = "https://v.zjcdn.com/next.mp4"
	stages := episodeFixtureStages(t, page, `
		resource("`+repeated+`");
		resource("`+next+`");
		capture();
		xhr("https://www.douyin.com/aweme/v1/web/aweme/detail/?aweme_id=2", {aweme_detail:{
			aweme_id:2, video:{play_addr:{url_list:[...Array(64).fill("`+repeated+`"),"`+next+`"]}}
		}});
		capture();
	`, 3)
	collector := NewStreamCollector()
	for _, row := range ParseSniffedJSON(stages[0], page, "Title", "UA") {
		collector.Add(row)
	}
	if got := collector.List(); len(got) != 2 {
		t.Fatalf("initial collector = %+v, want both resource captures", got)
	}
	retractEpisodeStage(t, collector, stages[1], page, next)
}

func TestPreloadMismatchedEmbeddedStateRetractsResourceCapture(t *testing.T) {
	const page = "https://www.bilibili.com/video/BV1?cid=11"
	const manifest = "https://v.bilivideo.cn/episode.m3u8"
	stages := episodeFixtureStages(t, page, `
		const url = "`+manifest+`";
		const playerState = bvid => ({data:{bvid,cid:11,durl:[{url}]}});
		resource(url);
		capture();
		ctx.__playinfo__ = playerState("BV2");
		capture();
		ctx.__playinfo__ = playerState("BV1");
		capture();
	`, 4)
	collector := NewStreamCollector()
	addEpisodeStage(t, collector, stages[0], page, manifest, false)
	retractEpisodeStage(t, collector, stages[1], page, manifest)
	addEpisodeStage(t, collector, stages[2], page, manifest, true)
}

func TestPreloadEnrichmentPreservesConfirmedSourceAndXHRMIME(t *testing.T) {
	const page = "https://v.youku.com/v_show/id_XEP1==.html"
	const manifest = "https://pl-ali.youku.com/episode.m3u8"
	stages := episodeFixtureStages(t, page, `
		const url = "`+manifest+`";
		const loadManifest = () => {
			const x = new ctx.XMLHttpRequest();
			x.open("GET",url);
			x.responseURL = url;
			x.getResponseHeader = name => name === "content-type" ? "application/x-mpegurl" : null;
			x.readyState = 4;
			x.fn();
		};
		loadManifest();
		assert.equal(capture()[0].source, "xhr.response");
		xhr("https://ups.youku.com/ups/get.json?vid=XEP1==", {
			data:{video:{encodeid:"XEP1=="},stream:[{playUrl:url}]}
		});
		assert.equal(capture()[0].mime, "application/x-mpegurl");
		loadManifest();
		capture();
	`, 4)
	collector := NewStreamCollector()
	addEpisodeStage(t, collector, stages[0], page, manifest, false)
	if row := addEpisodeStage(t, collector, stages[1], page, manifest, true); row.MediaID != "youku:XEP1" {
		t.Errorf("matching Youku media ID = %q", row.MediaID)
	}
	if rows := ParseSniffedJSON(stages[2], page, "Title", "UA"); len(rows) != 0 {
		t.Errorf("duplicate XHR changed confirmed evidence: %s", stages[2])
	}
}
