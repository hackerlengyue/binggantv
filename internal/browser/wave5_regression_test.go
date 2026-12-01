package browser

import (
	"net/url"
	"os/exec"
	"testing"
)

func TestBrowserSiteStateAcrossRouteEpochs(t *testing.T) {
	t.Run("bilibili-replace-state", func(t *testing.T) {
		runWave5SiteFixture(t, "https://www.bilibili.com/video/BVFilm?spm_id_from=home", `
			ctx.__playinfo__={data:{dash:{video:[{baseUrl:"https://v.bilivideo.com/film.m4s"}]}}};
		`, `
			const urls = rows => rows.map(row => row.url);
			const film = "https://v.bilivideo.com/film.m4s";
			assert.deepEqual(urls(capture()), [film]);
			ctx.history.replaceState(null, "", "/video/BVFilm");
			assert.deepEqual(urls(capture()), [film]);
			ctx.history.replaceState(null, "", "/video/BVFilm?spm_id_from=player");
			assert.deepEqual(urls(capture(true)), [film]);
			ctx.history.pushState(null, "", "/video/BVFilm?p=2");
			assert.deepEqual(capture(true), []);
			ctx.history.pushState(null, "", "/video/BVOther");
			assert.deepEqual(capture(true), []);
		`)
	})
	t.Run("xiaohongshu-cached-return", func(t *testing.T) {
		runWave5SiteFixture(t, "https://www.xiaohongshu.com/explore/noteA", `
			ctx.__INITIAL_STATE__={note:{noteDetailMap:{
				noteA:{note:{noteId:"noteA",video:{masterUrl:"https://sns-video-a.xhscdn.com/a"}}},
				noteB:{note:{noteId:"noteB",video:{masterUrl:"https://sns-video-a.xhscdn.com/b"}}},
				stale:{note:{noteId:"noteB",video:{masterUrl:"https://sns-video-a.xhscdn.com/b"}}}
			}}};
		`, `
			const captures = rows => rows.map(row => [row.url, row.mediaID]);
			const noteA = [["https://sns-video-a.xhscdn.com/a", "xiaohongshu:noteA"]];
			assert.deepEqual(captures(capture()), noteA);
			ctx.history.pushState(null, "", "/explore/noteB");
			assert.deepEqual(captures(capture()), [["https://sns-video-a.xhscdn.com/b", "xiaohongshu:noteB"]]);
			ctx.location.href = page;
			handlers.popstate();
			assert.deepEqual(captures(capture()), noteA);
			ctx.history.pushState(null, "", "/explore/stale");
			assert.deepEqual(capture(true), []);
			ctx.history.pushState(null, "", "/explore/noteA");
			assert.deepEqual(captures(capture()), noteA);
		`)
	})
}

func TestBrowserSiteFLVPullURLMIME(t *testing.T) {
	runWave5SiteFixture(t, "https://live.douyin.com/1", "", `
		xhr("https://live.douyin.com/webcast/room/web/enter/", {data:{
			flv_pull_url:"https://pull-flv.douyincdn.com/live",
			FLV_PULL_URL:{HD:"https://pull-flv.douyincdn.com/hd"},
			playUrl:"https://pull-flv.douyincdn.com/clip.FLV?key=1",
			play_url:"https://pull-flv.douyincdn.com/movie.mp4"
		}});
		assert.deepEqual(capture().map(row => row.mime), ["video/x-flv", "video/x-flv", "video/x-flv", "video/mp4"]);
	`)
}

func TestBrowserSiteExtractorsUseNativeStartsWith(t *testing.T) {
	runWave5SiteFixture(t, "https://www.bilibili.com/video/BVFilm", "", `
		vm.runInContext('String.prototype.startsWith = () => { throw new Error("page override") };', ctx);
		const api = "https://api.bilibili.com/x/player/playurl";
		xhr(api + "?bvid=BVOther&cid=1", {data:{dash:{video:[{baseUrl:"https://v.bilivideo.com/stale.m4s"}]}}});
		assert.deepEqual(capture(), []);
		xhr(api + "?avid=123&cid=2", {data:{aid:123,dash:{video:[{baseUrl:"https://v.bilivideo.com/film.m4s"}]}}});
		assert.deepEqual(capture().map(row => row.mediaID), ["bilibili:BVFilm:2"]);
	`)
}

func TestBrowserSiteMGTVDistinguishesEpisodesInOneClip(t *testing.T) {
	runWave5SiteFixture(t, "https://www.mgtv.com/b/11/22.html", "", `
		const api = "https://pcweb.api.mgtv.com/player/video";
		xhr(api, {data:{info:{clip_id:11,videoId:22},stream:[{url:"https://cdn.mgtv.com/22.m3u8"}]}});
		assert.deepEqual(capture().map(row => row.mediaID), ["mgtv:22"]);
		ctx.history.pushState(null, "", "/b/11/23.html");
		xhr(api + "?clipId=11&video_id=22", {data:{stream:[{url:"https://cdn.mgtv.com/old.m3u8"}]}});
		assert.deepEqual(capture(), []);
		xhr(api + "?clipId=11&video_id=23", {data:{clip_id:11,stream:[{url:"https://cdn.mgtv.com/23.m3u8"}]}});
		assert.deepEqual(capture().map(row => [row.url,row.mediaID]), [["https://cdn.mgtv.com/23.m3u8","mgtv:23"]]);
		xhr(api, {data:{info:{clipId:11,vid:23},stream:[{url:"https://cdn.mgtv.com/backup.m3u8"}]}});
		assert.deepEqual(capture().map(row => row.mediaID), ["mgtv:23"]);
	`)
}

func runWave5SiteFixture(t *testing.T, page, setup, exercise string) {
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

func TestBrowserNormalizeBareIPv6(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"[::1]:8080/live", "https://[::1]:8080/live"},
		{"[::1]", "https://[::1]"},
		{"::1", "https://[::1]"},
		{"2001:db8::1", "https://[2001:db8::1]"},
		{"fe80::1", "https://[fe80::1]"},
		{"fe80::1%en0", "https://[fe80::1%25en0]"},
		{" [2001:DB8::1]:443/watch?q=1#top ", "https://[2001:db8::1]/watch?q=1#top"},
		{"[::ffff:192.0.2.1]:8443", "https://[::ffff:192.0.2.1]:8443"},
		{"http://[::1]:80/live", "http://[::1]/live"},
		{"搜索:视频", searchEnginePrefix + url.QueryEscape("搜索:视频")},
		{"movie: trailer", searchEnginePrefix + url.QueryEscape("movie: trailer")},
		{"[::1]:invalid", searchEnginePrefix + url.QueryEscape("[::1]:invalid")},
		{"ftp://[::1]/live", ""},
		{"file://[::1]/live", ""},
		{"javascript:alert(1)", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := NormalizeAddressInput(tc.input)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("NormalizeAddressInput(%q) = %q, %v; want %q", tc.input, got, err, tc.want)
			}
		})
	}
}
