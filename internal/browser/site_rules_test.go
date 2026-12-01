package browser

import (
	"os/exec"
	"strings"
	"testing"
)

func TestPresetRuleCoverage(t *testing.T) {
	for _, preset := range DefaultPresets() {
		got := ParseSniffedJSON(`[{"url":"https://cdn.example/live.m3u8"}]`, preset.URL, "", "")
		if len(got) != 1 || got[0].SiteID != preset.ID {
			t.Errorf("%s: %+v", preset.ID, got)
		}
	}
}

func TestSiteAdAndEndpointFiltering(t *testing.T) {
	for _, tc := range []struct{ page, url string }{
		{"https://v.qq.com/x/page/1", "https://lives.l.qq.com/ad.mp4"},
		{"https://v.qq.com/live/1", "https://apdcdn.tc.qq.com/tmead/v.mp4"},
		{"https://m.iqiyi.com/w_1", "https://t7z.cupid.iqiyi.com/roll.m3u8"},
		{"https://www.iqiyi.com/a_1", "https://msg.71.am/ad.mp4"},
		{"https://v.youku.com/v_show/id", "https://valf.atm.youku.com/clip.m3u8"},
		{"https://www.mgtv.com/l/123", "https://v2.da.mgtv.com/pre.mp4"},
		{"https://tv.cctv.com/live/cctv1/", "https://vdn.live.cntv.cn/api2/liveHtml5.do?format=mp4"},
	} {
		got := ParseSniffedJSON(`[{"url":"`+tc.url+`"}]`, tc.page, "", "")
		if len(got) != 0 {
			t.Errorf("%s retained %+v", tc.page, got)
		}
	}
}

func TestQueryMediaWithoutHeaders(t *testing.T) {
	for query, want := range map[string]string{"mime_type=video_mp4": "mp4", "mime_type=video_webm": "webm", "content_type=video%2Fmp4": "mp4", "format=m3u8": "hls", "format=mp4": "mp4", "format=flv": "flv"} {
		got, _, ok := ClassifyStreamURL("https://cdn.example/unique?"+query, "")
		if !ok || got != want {
			t.Errorf("%s = %q", query, got)
		}
	}
}

func TestCompanionURLPolicyAndFrameOwnership(t *testing.T) {
	page := "https://www.bilibili.com/video/BV1"
	for _, bad := range []string{"http://localhost/a.m4s", "http://10.1.2.3/a", "http://169.254.169.254/a", "file:///etc/hosts", `https://example.com\\evil`} {
		rows := ParseSniffedJSON(`[{"url":"https://cdn.example/video.m4s","audioURL":"`+bad+`"}]`, page, "", "")
		if len(rows) != 1 || rows[0].AudioURL != "" {
			t.Fatalf("companion %q: %+v", bad, rows)
		}
	}
	rows := ParseSniffedJSON(`[{"url":"https://cdn.example/v.m4s","href":"https://www.bilibili.com/video/BV1","source":"site.dash","frame":"child"}]`, "https://example.org/", "", "")
	if len(rows) != 1 || rows[0].SiteID != "" || rows[0].Kind != StreamBackup {
		t.Fatalf("unvouched site: %+v", rows)
	}
}

func TestCollectorTimelineUpgrade(t *testing.T) {
	c := NewStreamCollector()
	s := SniffedStream{URL: "https://cdn.example/v.m4s", Format: "m4s", Kind: StreamBackup}
	c.Add(s)
	s.Kind, s.MediaMode, s.DurationSec, s.AudioURL, s.Quality = StreamPrimary, "vod", 42.5, "https://cdn.example/audio.m4s", "720P"
	if !c.Add(s) || c.Count() != 1 || c.List()[0] != s || c.Add(s) {
		t.Fatalf("upgrade: %+v", c.List())
	}
	other := s
	other.frame, other.MediaMode, other.AudioURL = "another", "live", "https://other.example/a"
	if c.Add(other) || c.List()[0] != s {
		t.Fatalf("foreign frame replaced timeline: %+v", c.List())
	}
}

func TestCollectorRetainsAPIDurationAndExcludesConfirmedCompanion(t *testing.T) {
	c := NewStreamCollector()
	const page = "https://www.ixigua.com/42"
	capture := func(payload string) {
		for _, stream := range ParseSniffedJSON(payload, page, "", "") {
			c.Add(stream)
		}
	}
	const audioOnly = `[{"url":"https://cdn.toutiaovod.com/audio.mp4"}]`
	capture(audioOnly)
	capture(`[{"url":"https://cdn.toutiaovod.com/video.mp4","source":"site.dash","durationSec":70,
		"audioURL":"https://cdn.toutiaovod.com/audio.mp4","mediaID":"ixigua:42"}]`)
	capture(audioOnly)
	capture(`[{"url":"https://cdn.toutiaovod.com/video.mp4","source":"media.active","domTimeline":true,
		"durationSec":45,"refPolicy":"no-referrer"}]`)
	capture(`[{"url":"https://cdn.toutiaovod.com/video.mp4","source":"resource"}]`)
	rows := c.List()
	if len(rows) != 1 || rows[0].DurationSec != 70 || rows[0].MediaID != "ixigua:42" ||
		rows[0].Referer != "" || rows[0].AudioURL != "https://cdn.toutiaovod.com/audio.mp4" {
		t.Fatalf("collector lost API attribution or referrer policy: %+v", rows)
	}
}

type preloadFixture struct {
	name, page, setup, exercise string
	url, mode                   string
	sec                         float64
	audio, quality, mediaID     string
}

func TestSitePreloadToCollector(t *testing.T) {
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
	cases := []preloadFixture{
		{name: "bilibili-dash", page: "https://m.bilibili.com/video/BV1", setup: `ctx.__playinfo__={data:{bvid:"BV1",cid:101,dash:{duration:132.5,video:[{baseUrl:"https://upos-a.bilivideo.com/v.m4s",height:1080}],audio:[{base_url:"https://upos-a.bilivideo.com/a.m4s"}]}}}`, url: "https://upos-a.bilivideo.com/v.m4s", mode: "vod", sec: 132.5, audio: "https://upos-a.bilivideo.com/a.m4s", quality: "1080P", mediaID: "bilibili:BV1:101"},
		{name: "bilibili-durl", page: "https://www.bilibili.com/bangumi/play/ep1", exercise: `xhr("https://api.bilibili.com/pgc/player/web/playurl",{result:{timelength:101250,durl:[{url:"https://v.bilivideo.cn/v.flv"}]}})`, url: "https://v.bilivideo.cn/v.flv", mode: "vod", sec: 101.25},
		{name: "bilibili-live", page: "https://live.bilibili.com/1", setup: `ctx.__NEPTUNE_IS_MY_WAIFU__={playurl_info:{playurl:{stream:[{format:[{codec:[{base_url:"/live.m3u8",url_info:[{host:"https://a.bilivideo.cn",extra:"?token=1"}]}]}]}]}}}`, url: "https://a.bilivideo.cn/live.m3u8?token=1", mode: "live"},
		{name: "tencent-video", page: "https://v.qq.com/x/cover/id", exercise: `await api("https://vd.l.qq.com/proxyhttp",{vinfo:"{}"});await api("https://v.qq.com/proxyhttp",{vinfo:JSON.stringify({vl:{vi:[{td:"60",vid:"q1",fn:"film.mp4",fvkey:"abc",ul:{ui:[{url:"https://apdcdn.tc.qq.com/"}]}}]}})})`, url: "https://apdcdn.tc.qq.com/film.mp4?vkey=abc", mode: "vod", sec: 60, mediaID: "tencent:q1"},
		{name: "tencent-live", page: "https://v.qq.com/live/p1", exercise: `resource("https://vlive.tc.qq.com/live.m3u8")`, url: "https://vlive.tc.qq.com/live.m3u8", mode: "live"},
		{name: "iqiyi", page: "https://www.iqiyi.com/v_1", exercise: `xhr("https://cache.video.iqiyi.com/dash?tvid=77",{data:{program:{video:[{duration:99,m3u8Url:"https://stream.qy.net/v.m3u8"}]}}})`, url: "https://stream.qy.net/v.m3u8", mode: "vod", sec: 99, mediaID: "iqiyi:77"},
		{name: "youku", page: "https://v.youku.com/v_show/id_X.html", exercise: `xhr("https://ups.youku.com/ups/get.json",{data:{video:{seconds:70},stream:[{m3u8_url:"https://pl-ali.youku.com/a.m3u8"}]}})`, url: "https://pl-ali.youku.com/a.m3u8", mode: "vod", sec: 70, mediaID: "youku:X"},
		{name: "mgtv", page: "https://www.mgtv.com/b/1/2", exercise: `await api("https://pcweb.api.mgtv.com/player/video",{data:{info:{duration:81},stream:[{url:"https://cdn.mgtv.com/a.m3u8"}]}})`, url: "https://cdn.mgtv.com/a.m3u8", mode: "vod", sec: 81, mediaID: "mgtv:2"},
		{name: "cctv-live", page: "https://tv.cctv.com/live/cctv1/", exercise: `await api("https://vdn.live.cntv.cn/api2/liveHtml5.do",{hls_url:{hls6:"https://a.myalicdn.com/cctv1.m3u8"}})`, url: "https://a.myalicdn.com/cctv1.m3u8", mode: "live"},
		{name: "cctv-vod", page: "https://tv.cctv.com/2026/01/01/123", exercise: `xhr("https://vdn.apps.cntv.cn/api/getHttpVideoInfo.do?pid=guid1",{video:{total:"92",chapters:[{url:"https://a.cntv.cn/film.mp4",duration:42}]}})`, url: "https://a.cntv.cn/film.mp4", mode: "vod", sec: 42, quality: "#1", mediaID: "cctv:guid1:chapter:1"},
		{name: "ixigua", page: "https://www.ixigua.com/123", setup: `ctx._SSR_HYDRATED_DATA={videoResource:{video_duration:19,dynamic_video:{dynamic_video_list:[{main_url:btoa("https://v.toutiaovod.com/v?mime_type=video_mp4")}],dynamic_audio_list:[{main_url:btoa("https://v.toutiaovod.com/audio")}]}}}`, url: "https://v.toutiaovod.com/v?mime_type=video_mp4", audio: "https://v.toutiaovod.com/audio", mode: "vod", sec: 19, mediaID: "ixigua:123"},
		{name: "douyin", page: "https://www.douyin.com/video/1", exercise: `video("https://v.zjcdn.com/video/tos/id?mime_type=video_mp4",12.25)`, url: "https://v.zjcdn.com/video/tos/id?mime_type=video_mp4", mode: "vod", sec: 12.25},
		{name: "douyin-api", page: "https://www.douyin.com/video/1", exercise: `xhr("https://www.douyin.com/aweme/v1/web/aweme/detail/?aweme_id=1",{aweme_detail:{aweme_id:"1",video:{duration:12250,play_addr:{url_list:["https://v.zjcdn.com/clip.mp4?sign=new"]}}}})`, url: "https://v.zjcdn.com/clip.mp4?sign=new", mode: "vod", sec: 12.25, mediaID: "douyin:1"},
		{name: "douyin-live", page: "https://live.douyin.com/1", exercise: `video("https://pull-flv.douyincdn.com/live.flv",300)`, url: "https://pull-flv.douyincdn.com/live.flv", mode: "live"},
		{name: "xiaohongshu", page: "https://www.xiaohongshu.com/explore/id", setup: `ctx.__INITIAL_STATE__={note:{noteDetailMap:{id:{note:{video:{media:{video:{duration:13400},stream:{h264:[{masterUrl:"https://sns-video-a.xhscdn.com/v",qualityType:"HD"}]}}}}}}}}`, url: "https://sns-video-a.xhscdn.com/v", mode: "vod", sec: 13.4, quality: "HD", mediaID: "xiaohongshu:id"},
		{name: "generic-mse", page: "https://example.org/watch", exercise: `resource("https://cdn.example/a.m3u8"); capture(); video("blob:https://example.org/id",62.25)`, url: "https://cdn.example/a.m3u8", mode: "vod", sec: 62.25},
		{name: "generic-unknown", page: "https://example.org/watch", exercise: `resource("https://cdn.example/a.m3u8")`, url: "https://cdn.example/a.m3u8"},
		{name: "generic-live", page: "https://example.org/watch", exercise: `video("https://cdn.example/camera.m3u8",Infinity)`, url: "https://cdn.example/camera.m3u8", mode: "live"},
		{name: "api-host-boundary", page: "https://www.iqiyi.com/v_1", exercise: `await api("https://cache.video.iqiyi.com.other.example/dash",{m3u8Url:"https://v.qy.net/fake.m3u8"})`},
		{name: "api-path-boundary", page: "https://www.iqiyi.com/v_1", exercise: `xhr("https://cache.video.iqiyi.com/dashboard",{m3u8Url:"https://v.qy.net/fake.m3u8"})`},
		{name: "oversize-fetch", page: "https://tv.cctv.com/live/1", exercise: `await api("https://vdn.live.cntv.cn/api2/liveHtml5.do",{hls_url:{hls1:"https://a.cntv.cn/oversize.m3u8"},padding:"a".repeat(524289)})`},
		{name: "oversize-xhr", page: "https://tv.cctv.com/live/1", exercise: `xhr("https://vdn.live.cntv.cn/api2/liveHtml5.do",{hls_url:{hls1:"https://a.cntv.cn/oversize.m3u8"},padding:"a".repeat(524289)})`},
		{name: "stale-fetch", page: "https://www.iqiyi.com/v_1", exercise: `const pending=api("https://cache.video.iqiyi.com/dash",{m3u8Url:"https://v.qy.net/stale.m3u8"});ctx.location.href="https://www.iqiyi.com/v_2";await pending;`},
		{name: "douyin-opaque", page: "https://www.douyin.com/video/1", exercise: `resource("https://v1.zjcdn.com/video/tos/signed-id")`, url: "https://v1.zjcdn.com/video/tos/signed-id", mode: "vod"},
		{name: "generic-late-duration", page: "https://example.org/watch", exercise: `resource("https://cdn.example/v.mp4");capture();video("https://cdn.example/v.mp4",44.75)`, url: "https://cdn.example/v.mp4", mode: "vod", sec: 44.75},
		{name: "xhs-backup", page: "https://www.xiaohongshu.com/discovery/item/abc", setup: `ctx.__INITIAL_STATE__={note:{noteDetailMap:{abc:{video:{duration:5220,backupUrls:["https://sns-video-a.xhscdn.com/backup"]}},other:{masterUrl:"https://sns-video-a.xhscdn.com/wrong"}}}}`, url: "https://sns-video-a.xhscdn.com/backup", mode: "vod", sec: 5.22, mediaID: "xiaohongshu:abc"},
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
			if tc.url == "" && len(rows) == 0 {
				return
			}
			if len(rows) != 1 {
				t.Fatalf("streams %+v, payload %s", rows, out)
			}
			r := rows[0]
			if r.URL != tc.url || r.MediaMode != tc.mode || r.DurationSec != tc.sec || r.AudioURL != tc.audio || r.Quality != tc.quality || r.MediaID != tc.mediaID || r.Kind != StreamPrimary {
				t.Fatalf("stream %+v, payload %s", r, out)
			}
		})
	}
}

func TestSitePreloadRouteAndMetadataRegressions(t *testing.T) {
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
	cases := []struct{ name, page, setup, exercise string }{
		{"bilibili-spa", "https://www.bilibili.com/video/BVA", `
			ctx.__playinfo__={data:{dash:{duration:21,video:[{baseUrl:"https://a.bilivideo.com/a.m4s"}],audio:[{baseUrl:"https://a.bilivideo.com/audio-a.m4s"}]}}};
		`, `
			assert.equal(capture()[0].durationSec,21);
			const staleDash=ctx.__playinfo__.data.dash;
			ctx.location.href="https://www.bilibili.com/video/BVB";
			assert.deepEqual(capture(),[]);
			ctx.__playinfo__.data={dash:staleDash};
			assert.deepEqual(capture(),[]);
			ctx.__playinfo__.data={bvid:"BVA",cid:"1",dash:{video:[{baseUrl:"https://a.bilivideo.com/stale.m4s"}]}};
			assert.deepEqual(capture(),[]);
			ctx.__playinfo__.data={bvid:"BVB",cid:"2",dash:{duration:55,
				video:[{baseUrl:"https://other.example/rejected.m4s",backupUrl:["https://a.bilivideo.com/b.m4s"]}],
				audio:[{base_url:"invalid",backup_url:["https://other.example/rejected.m4s","https://a.bilivideo.com/audio-b.m4s"]}]}};
			const [row]=capture();
			assert.equal(row.url,"https://a.bilivideo.com/b.m4s");
			assert.equal(row.audioURL,"https://a.bilivideo.com/audio-b.m4s");
			assert.equal(row.durationSec,55);
			assert.equal(row.mediaID,"bilibili:BVB:2");
			ctx.__playinfo__.data={bvid:"BVB",cid:"2",dash:{duration:55,video:[{baseUrl:"https://a.bilivideo.com/b.m4s?sign=next"}]}};
			assert.equal(capture()[0].mediaID,"bilibili:BVB:2");
		`},
		{"ixigua-spa", "https://www.ixigua.com/111", `
			ctx._SSR_HYDRATED_DATA={videoResource:{video_duration:11,dynamic_video:{dynamic_video_list:[{main_url:"https://a.toutiaovod.com/a"}]}}};
		`, `
			assert.equal(capture()[0].mediaID,"ixigua:111");
			ctx.location.href="https://www.ixigua.com/222";
			assert.deepEqual(capture(),[]);
			ctx._SSR_HYDRATED_DATA.videoResource={item_id:"222",video_duration:22,dynamic_video:{
				dynamic_video_list:[{main_url:"https://a.toutiaovod.com/b"}],
				dynamic_audio_list:[{main_url:"https://a.toutiaovod.com/audio"}]}};
			resource("https://a.toutiaovod.com/audio");
			const [row]=capture();
			assert.equal(row.url,"https://a.toutiaovod.com/b");
			assert.equal(row.audioURL,"https://a.toutiaovod.com/audio");
			assert.equal(row.durationSec,22);
			assert.equal(row.mediaID,"ixigua:222");
		`},
		{"dom-timeline", "https://www.douyin.com/video/1", "", `
			const stale=video("blob:https://www.douyin.com/old",10);
			ctx.location.href="https://www.douyin.com/video/2";
			assert.deepEqual(capture(),[]);
			for(const type of ["playing","loadedmetadata","durationchange"]){handlers[type]({type,target:stale});}
			const first="https://v.zjcdn.com/first.mp4", second="https://v.zjcdn.com/second.mp4";
			resource(first);
			const [guess]=capture();
			assert.equal(guess.durationSec,undefined);
			xhr("https://www.douyin.com/aweme/v1/web/aweme/detail/?aweme_id=2",{aweme_detail:{
				aweme_id:"2",video:{duration:54000,play_addr:{url_list:[first]}}}});
			assert.equal(capture()[0].durationSec,54);
			stale.src=first;
			handlers.loadedmetadata({type:"loadedmetadata",target:stale});
			assert.deepEqual(capture(),[]);
			stale.currentSrc=first;
			stale.duration=99;
			handlers.loadedmetadata({type:"loadedmetadata",target:stale});
			assert.ok(capture().every(row=>row.durationSec===54));
			stale.src=stale.currentSrc="blob:https://www.douyin.com/new";
			stale.duration=42;
			stale.readyState=0;
			resource(second);
			assert.equal(capture()[0].durationSec,undefined);
			stale.readyState=1;
			handlers.loadedmetadata({type:"loadedmetadata",target:stale});
			const [backfill]=capture();
			assert.equal(backfill.url,second);
			assert.equal(backfill.durationSec,42);
		`},
		{"xiaohongshu-feed", "https://www.xiaohongshu.com/explore/current", "", `
			const url="https://www.xiaohongshu.com/api/sns/web/v1/feed";
			const other={id:"other",note_card:{video:{masterUrl:"https://sns-video-a.xhscdn.com/wrong"}}};
			const current={id:"current",note_card:{video:{masterUrl:"https://sns-video-a.xhscdn.com/right"}}};
			xhr(url,{data:{items:[other]}});
			assert.deepEqual(capture(),[]);
			xhr(url,{data:{items:[other,current]}});
			assert.deepEqual(capture().map(row=>row.mediaID),["xiaohongshu:current"]);
			current.note_card.video.masterUrl+="?sign=next";
			await api(url,{data:{items:[current,other]}});
			assert.deepEqual(capture().map(row=>row.url),[current.note_card.video.masterUrl]);
		`},
		{"cctv-chapters", "https://tv.cctv.com/2026/01/01/123", "", `
			const url="https://vdn.apps.cntv.cn/api/getHttpVideoInfo.do?pid=guid123";
			const video={total:90,chapters:[{url:"https://a.cntv.cn/1.mp4",duration:45},{url:"https://a.cntv.cn/2.mp4"}]};
			xhr(url,{video});
			assert.deepEqual(capture().map(row=>[row.quality,row.durationSec,row.mediaID]),
				[["#1",45,"cctv:guid123:chapter:1"],["#2",undefined,"cctv:guid123:chapter:2"]]);
			video.chapters[0].url="https://a.cntv.cn/immerse.mp4";
			const hls_url="https://a.cntv.cn/full.m3u8";
			xhr(url,{video,hls_url});
			assert.deepEqual(capture().map(row=>[row.url,row.durationSec,row.mediaID]),
				[[hls_url,90,"cctv:guid123"]]);
		`},
		{"document-referrer", "https://example.org/watch/private?token=secret#fragment", "", `
			ctx.document.querySelector=selector=>selector.includes("referrer")?{content:"no-referrer"}:null;
			resource("https://cdn.example/film.mp4");
			assert.equal(capture()[0].refPolicy,"no-referrer");
		`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(mustNode(t), harness, preload, drain, tc.page, tc.setup, tc.exercise, b.Secret(), b.PropertyName()).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		})
	}
}

func TestSitePreloadRemovesPreviouslyCapturedAudioAndAds(t *testing.T) {
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
	cases := []struct{ name, page, exercise, wantURL string }{
		{"audio", "https://www.ixigua.com/222", `
			const audio="https://a.toutiaovod.com/audio";
			resource(audio);
			assert.equal(capture()[0].url,audio);
			xhr("https://www.ixigua.com/api/public/videov2/play",{item_id:"222",videoResource:{
				dynamic_video_list:[{main_url:"https://a.toutiaovod.com/film"}],dynamic_audio_list:[{main_url:audio}]}});
			capture();
			resource(audio);
		`, "https://a.toutiaovod.com/film"},
		{"advertisement", "https://www.douyin.com/video/2", `
			const ad="https://v.douyinvod.com/video/tos/opaque-ad";
			resource(ad);
			assert.equal(capture()[0].url,ad);
			xhr("https://www.douyin.com/aweme/v1/web/aweme/detail/?aweme_id=2",{
				aweme_detail:{aweme_id:"9",is_ads:true,video:{play_addr:{url_list:[ad]}}}});
			capture();
			resource(ad);
			xhr("https://www.douyin.com/aweme/v1/web/aweme/detail/?aweme_id=2",{
				aweme_detail:{aweme_id:"2",video:{play_addr:{url_list:["https://v.douyinvod.com/film.mp4"]}}}});
		`, "https://v.douyinvod.com/film.mp4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(mustNode(t), harness, preload, drain, tc.page, "", tc.exercise, b.Secret(), b.PropertyName()).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			collector := NewStreamCollector()
			for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
				for _, row := range ParseSniffedJSON(line, tc.page, "", "") {
					collector.Add(row)
				}
			}
			if rows := collector.List(); len(rows) != 1 || rows[0].URL != tc.wantURL {
				t.Fatalf("collector retained unwanted media: %+v, payload %s", rows, out)
			}
		})
	}
}

const siteFixtureHarness = `
const fs=require("node:fs"), vm=require("node:vm"), assert=require("node:assert/strict");
const [preload,drain,page,setup,exercise,secret,property]=process.argv.slice(2);
const resources=[],nodes=[],handlers={};
let body;
class XHR {
  open() {}
  addEventListener(name,fn){this.fn=fn;}
  getResponseHeader(){return null;}
}
const ctx={URL,atob,TextDecoder,XMLHttpRequest:XHR,location:{href:page},
  document:{baseURI:page,readyState:"complete",addEventListener:(n,f)=>handlers[n]=f,querySelectorAll:()=>nodes},
  performance:{now:()=>0,getEntriesByType:()=>resources},
  fetch: async url=>new Response(JSON.stringify(body)),addEventListener(n,f){if(n==="popstate")handlers[n]=f;}};
ctx.window=ctx.top=ctx;
function navigateState(_, __, href){ctx.location.href=new URL(href,ctx.location.href).href;}
ctx.history={pushState:navigateState,replaceState:navigateState};
eval(setup);
vm.createContext(ctx);
vm.runInContext(fs.readFileSync(preload,"utf8"),ctx);
function resource(url){resources.push({name:url,startTime:1});}
function video(url,duration){const node={tagName:"video",nodeType:1,currentSrc:url,src:url,duration,readyState:1};nodes.push(node);handlers.loadedmetadata({type:"loadedmetadata",target:node});return node;}
function xhr(url,data){const x=new ctx.XMLHttpRequest();x.open("GET",url);x.responseURL=url;x.responseText=JSON.stringify(data);x.readyState=4;x.fn();}
async function api(url,data){body=data;await ctx.fetch(url);await new Promise(setImmediate);}
function capture(manual=false){const result=manual?ctx[property](secret,"drain",true,true,"",""):vm.runInContext(fs.readFileSync(drain,"utf8"),ctx);console.log(result);const rows=JSON.parse(result);const id=rows.at(-1)?.__kankanBatch;if(id)ctx[property](secret,"ack",id);return rows.filter(row=>row.url);}
(async()=>{await eval("(async()=>{"+exercise+"})()");capture();})().catch(e=>{console.error(e);process.exitCode=1;});
`
