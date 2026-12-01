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

type preloadFixture struct {
	name, page, setup, exercise string
	url, mode                   string
	sec                         float64
	audio, quality              string
}

func TestSitePreloadToCollector(t *testing.T) {
	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
	cases := []preloadFixture{
		{name: "bilibili-dash", page: "https://m.bilibili.com/video/BV1", setup: `ctx.__playinfo__={data:{dash:{duration:132.5,video:[{baseUrl:"https://upos-a.bilivideo.com/v.m4s",height:1080}],audio:[{base_url:"https://upos-a.bilivideo.com/a.m4s"}]}}}`, url: "https://upos-a.bilivideo.com/v.m4s", mode: "vod", sec: 132.5, audio: "https://upos-a.bilivideo.com/a.m4s", quality: "1080P"},
		{name: "bilibili-durl", page: "https://www.bilibili.com/bangumi/play/ep1", exercise: `xhr("https://api.bilibili.com/pgc/player/web/playurl",{result:{timelength:101250,durl:[{url:"https://v.bilivideo.cn/v.flv"}]}})`, url: "https://v.bilivideo.cn/v.flv", mode: "vod", sec: 101.25},
		{name: "bilibili-live", page: "https://live.bilibili.com/1", setup: `ctx.__NEPTUNE_IS_MY_WAIFU__={playurl_info:{playurl:{stream:[{format:[{codec:[{base_url:"/live.m3u8",url_info:[{host:"https://a.bilivideo.cn",extra:"?token=1"}]}]}]}]}}}`, url: "https://a.bilivideo.cn/live.m3u8?token=1", mode: "live"},
		{name: "tencent-video", page: "https://v.qq.com/x/cover/id", exercise: `await api("https://vd.l.qq.com/proxyhttp",{vinfo:"{}"});await api("https://v.qq.com/proxyhttp",{vinfo:JSON.stringify({vl:{vi:[{td:"60",fn:"film.mp4",fvkey:"abc",ul:{ui:[{url:"https://apdcdn.tc.qq.com/"}]}}]}})})`, url: "https://apdcdn.tc.qq.com/film.mp4?vkey=abc", mode: "vod", sec: 60},
		{name: "tencent-live", page: "https://v.qq.com/live/p1", exercise: `resource("https://vlive.tc.qq.com/live.m3u8")`, url: "https://vlive.tc.qq.com/live.m3u8", mode: "live"},
		{name: "iqiyi", page: "https://www.iqiyi.com/v_1", exercise: `xhr("https://cache.video.iqiyi.com/dash",{data:{program:{video:[{duration:99,m3u8Url:"https://stream.qy.net/v.m3u8"}]}}})`, url: "https://stream.qy.net/v.m3u8", mode: "vod", sec: 99},
		{name: "youku", page: "https://v.youku.com/v_show/id_X.html", exercise: `xhr("https://ups.youku.com/ups/get.json",{data:{video:{seconds:70},stream:[{m3u8_url:"https://pl-ali.youku.com/a.m3u8"}]}})`, url: "https://pl-ali.youku.com/a.m3u8", mode: "vod", sec: 70},
		{name: "mgtv", page: "https://www.mgtv.com/b/1/2", exercise: `await api("https://pcweb.api.mgtv.com/player/video",{data:{info:{duration:81},stream:[{url:"https://cdn.mgtv.com/a.m3u8"}]}})`, url: "https://cdn.mgtv.com/a.m3u8", mode: "vod", sec: 81},
		{name: "cctv-live", page: "https://tv.cctv.com/live/cctv1/", exercise: `await api("https://vdn.live.cntv.cn/api2/liveHtml5.do",{hls_url:{hls6:"https://a.myalicdn.com/cctv1.m3u8"}})`, url: "https://a.myalicdn.com/cctv1.m3u8", mode: "live"},
		{name: "cctv-vod", page: "https://tv.cctv.com/2026/01/01/123", exercise: `xhr("https://vdn.apps.cntv.cn/api/getHttpVideoInfo.do",{video:{total:"92",chapters:[{url:"https://a.cntv.cn/film.mp4"}]}})`, url: "https://a.cntv.cn/film.mp4", mode: "vod", sec: 92},
		{name: "ixigua", page: "https://www.ixigua.com/123", setup: `ctx._SSR_HYDRATED_DATA={videoResource:{video_duration:19,dynamic_video:{dynamic_video_list:[{main_url:btoa("https://v.toutiaovod.com/v?mime_type=video_mp4")}],dynamic_audio_list:[{main_url:btoa("https://v.toutiaovod.com/audio")}]}}}`, url: "https://v.toutiaovod.com/v?mime_type=video_mp4", audio: "https://v.toutiaovod.com/audio", mode: "vod", sec: 19},
		{name: "douyin", page: "https://www.douyin.com/video/1", exercise: `video("https://v.zjcdn.com/video/tos/id?mime_type=video_mp4",12.25)`, url: "https://v.zjcdn.com/video/tos/id?mime_type=video_mp4", mode: "vod", sec: 12.25},
		{name: "douyin-live", page: "https://live.douyin.com/1", exercise: `video("https://pull-flv.douyincdn.com/live.flv",300)`, url: "https://pull-flv.douyincdn.com/live.flv", mode: "live"},
		{name: "xiaohongshu", page: "https://www.xiaohongshu.com/explore/id", setup: `ctx.__INITIAL_STATE__={note:{noteDetailMap:{id:{note:{video:{media:{video:{duration:13400},stream:{h264:[{masterUrl:"https://sns-video-a.xhscdn.com/v",qualityType:"HD"}]}}}}}}}}`, url: "https://sns-video-a.xhscdn.com/v", mode: "vod", sec: 13.4, quality: "HD"},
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
		{name: "xhs-backup", page: "https://www.xiaohongshu.com/discovery/item/abc", setup: `ctx.__INITIAL_STATE__={note:{noteDetailMap:{abc:{video:{duration:5220,backupUrls:["https://sns-video-a.xhscdn.com/backup"]}},other:{masterUrl:"https://sns-video-a.xhscdn.com/wrong"}}}}`, url: "https://sns-video-a.xhscdn.com/backup", mode: "vod", sec: 5.22},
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
			if r.URL != tc.url || r.MediaMode != tc.mode || r.DurationSec != tc.sec || r.AudioURL != tc.audio || r.Quality != tc.quality || r.Kind != StreamPrimary {
				t.Fatalf("stream %+v, payload %s", r, out)
			}
		})
	}
}

const siteFixtureHarness = `
const fs=require("node:fs"), vm=require("node:vm");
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
  fetch: async url=>new Response(JSON.stringify(body)),addEventListener(){}};
ctx.window=ctx.top=ctx;
eval(setup);
vm.createContext(ctx);
vm.runInContext(fs.readFileSync(preload,"utf8"),ctx);
function resource(url){resources.push({name:url,startTime:1});}
function video(url,duration){const node={tagName:"video",nodeType:1,currentSrc:url,src:url,duration,readyState:1};nodes.push(node);handlers.loadedmetadata({type:"loadedmetadata",target:node});}
function xhr(url,data){const x=new ctx.XMLHttpRequest();x.open("GET",url);x.responseURL=url;x.responseText=JSON.stringify(data);x.readyState=4;x.fn();}
async function api(url,data){body=data;await ctx.fetch(url);await new Promise(resolve=>setTimeout(resolve,15));}
function capture(){const result=vm.runInContext(fs.readFileSync(drain,"utf8"),ctx);console.log(result);const id=JSON.parse(result).at(-1)?.__kankanBatch;if(id)ctx[property](secret,"ack",id);}
(async()=>{await eval("(async()=>{"+exercise+"})()");capture();})().catch(e=>{console.error(e);process.exitCode=1;});
`
