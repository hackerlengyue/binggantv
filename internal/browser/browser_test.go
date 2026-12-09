package browser

import (
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDefaultPresets(t *testing.T) {
	presets := DefaultPresets()
	if len(presets) != 9 {
		t.Fatalf("expected 9 preset sites, got %d", len(presets))
	}
	ids := make(map[string]bool, len(presets))
	urls := make(map[string]bool, len(presets))
	for _, p := range presets {
		if p.ID == "" || p.Name == "" || p.URL == "" || p.Category == "" {
			t.Fatalf("preset has empty fields: %+v", p)
		}
		if ids[p.ID] {
			t.Fatalf("duplicate preset ID %q", p.ID)
		}
		if urls[p.URL] {
			t.Fatalf("duplicate preset URL %q", p.URL)
		}
		ids[p.ID] = true
		urls[p.URL] = true
		if !strings.HasPrefix(p.URL, "https://") {
			t.Fatalf("preset %s must use https, got %q", p.ID, p.URL)
		}
	}
	for _, want := range []string{"哔哩哔哩", "腾讯视频", "爱奇艺", "优酷", "芒果 TV", "央视网", "西瓜视频", "抖音", "小红书"} {
		found := false
		for _, p := range presets {
			if p.Name == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing preset %q", want)
		}
	}
	// Each call must return an independent slice.
	presets[0].Name = "mutated"
	if again := DefaultPresets(); again[0].Name == "mutated" {
		t.Fatal("DefaultPresets returned shared mutable state")
	}
}

func TestNormalizeAddressInput(t *testing.T) {
	search := func(q string) string { return searchEnginePrefix + url.QueryEscape(q) }
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "bilibili.com", want: "https://bilibili.com"},
		{in: "www.example.com/watch?v=1", want: "https://www.example.com/watch?v=1"},
		{in: "  https://v.qq.com/cover  ", want: "https://v.qq.com/cover"},
		{in: "HTTP://EXAMPLE.COM/Path", want: "http://example.com/Path"},
		{in: "localhost:8080", want: "https://localhost:8080"},
		{in: "127.0.0.1:8000/live", want: "https://127.0.0.1:8000/live"},
		{in: "复仇者联盟 预告", want: search("复仇者联盟 预告")},
		{in: "复仇者联盟:终局之战", want: search("复仇者联盟:终局之战")},
		{in: "bilibili", want: search("bilibili")},
		{in: "javascript:alert(1)", wantErr: true},
		{in: "JavaScript:alert(1)", wantErr: true},
		{in: "java\nscript:alert(1)", wantErr: true},
		{in: "data:text/html,<b>x</b>", wantErr: true},
		{in: "file:///etc/passwd", wantErr: true},
		{in: "ftp://files.example.com/x", wantErr: true},
		{in: "chrome://settings", wantErr: true},
		{in: "https://exa mple.com", wantErr: true},
		{in: "", wantErr: true},
		{in: "   ", wantErr: true},
	}
	for _, tc := range cases {
		got, err := NormalizeAddressInput(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeAddressInput(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeAddressInput(%q): unexpected error %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeAddressInput(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestClassifyStreamURL(t *testing.T) {
	cases := []struct {
		name   string
		url    string
		mime   string
		format string
		kind   StreamKind
		ok     bool
	}{
		{name: "hls manifest", url: "https://cdn.example.com/live/index.m3u8", format: "hls", kind: StreamPrimary, ok: true},
		{name: "hls with token", url: "https://cdn.example.com/live/index.m3u8?token=abc", format: "hls", kind: StreamPrimary, ok: true},
		{name: "hls uppercase ext", url: "https://cdn.example.com/live/stream.M3U8", format: "hls", kind: StreamPrimary, ok: true},
		{name: "hls trailing slash", url: "https://cdn.example.com/live/play.m3u8/", format: "hls", kind: StreamPrimary, ok: true},
		{name: "hls encoded path", url: "https://cdn.example.com/live/a%2Em3u8", format: "hls", kind: StreamPrimary, ok: true},
		{name: "hls matrix parameters", url: "https://cdn.example.com/live.m3u8;jsessionid=abc", format: "hls", kind: StreamPrimary, ok: true},
		{name: "hls embedded query URL", url: "https://cdn.example.com/play?u=https%3A%2F%2Fother%2Fa.m3u8%3Ftoken%3Dx", format: "hls", kind: StreamPrimary, ok: true},
		{name: "hls encoded query pair", url: "https://cdn.example.com/get?file%3Dindex.m3u8", format: "hls", kind: StreamPrimary, ok: true},
		{name: "dash manifest", url: "https://cdn.example.com/dash/manifest.mpd", format: "dash", kind: StreamPrimary, ok: true},
		{name: "flv", url: "https://cdn.example.com/live/stream.flv", format: "flv", kind: StreamPrimary, ok: true},
		{name: "mp4", url: "https://cdn.example.com/vod/movie.mp4", format: "mp4", kind: StreamPrimary, ok: true},
		{name: "ts segment", url: "https://cdn.example.com/live/seg-1.ts", format: "ts", kind: StreamBackup, ok: true},
		{name: "m4s segment", url: "https://cdn.example.com/live/seg-1.m4s", format: "m4s", kind: StreamBackup, ok: true},
		{name: "webm", url: "https://cdn.example.com/vod/clip.webm", format: "webm", kind: StreamBackup, ok: true},
		{name: "mkv", url: "https://cdn.example.com/vod/clip.mkv", format: "mkv", kind: StreamBackup, ok: true},
		{name: "mov", url: "https://cdn.example.com/vod/clip.mov", format: "mov", kind: StreamBackup, ok: true},
		{name: "rtmp", url: "rtmp://live.example.com/app/stream", format: "rtmp", kind: StreamPrimary, ok: true},
		{name: "rtsp", url: "rtsp://cam.example.com/stream", format: "rtsp", kind: StreamPrimary, ok: true},
		{name: "rtmps", url: "rtmps://live.example.com/app/stream", format: "rtmps", kind: StreamPrimary, ok: true},
		{name: "rtsps", url: "rtsps://cam.example.com/stream", format: "rtsps", kind: StreamPrimary, ok: true},
		{name: "mime hls no ext", url: "https://cdn.example.com/play?id=7", mime: "application/vnd.apple.mpegurl", format: "hls", kind: StreamPrimary, ok: true},
		{name: "mime dash with charset", url: "https://cdn.example.com/play?id=7", mime: "application/dash+xml; charset=utf-8", format: "dash", kind: StreamPrimary, ok: true},
		{name: "mime ts segment", url: "https://cdn.example.com/play?id=7", mime: "video/mp2t", format: "ts", kind: StreamBackup, ok: true},
		{name: "mime flv", url: "https://cdn.example.com/play?id=7", mime: "video/x-flv", format: "flv", kind: StreamPrimary, ok: true},
		{name: "flv octet MIME", url: "https://cdn.example.com/play?id=7", mime: "flv-application/octet-stream", format: "flv", kind: StreamPrimary, ok: true},
		{name: "binary with media hint", url: "https://cdn.example.com/play?format=flv", mime: "binary/octet-stream", format: "flv", kind: StreamPrimary, ok: true},
		{name: "binary with MIME hint", url: "https://cdn.example.com/play?format=unknown&mime=video%2Fx-flv", mime: "binary/octet-stream", format: "flv", kind: StreamPrimary, ok: true},
		{name: "binary without a media hint", url: "https://cdn.example.com/play?id=7", mime: "binary/octet-stream"},
		{name: "application octet stream with a media hint", url: "https://cdn.example.com/play?format=hls", mime: "application/octet-stream; charset=binary", format: "hls", kind: StreamPrimary, ok: true},
		{name: "application octet stream without a media hint", url: "https://cdn.example.com/play?id=7", mime: "application/octet-stream"},
		{name: "ad media", url: "https://cdn.example.com/ads/preroll.m3u8", format: "hls", kind: StreamAd, ok: true},
		{name: "ad host media", url: "https://ads.doubleclick.net/master.m3u8", format: "hls", kind: StreamAd, ok: true},
		{name: "ad keyword inside hostname", url: "https://devast-cdn.example.com/master.m3u8", format: "hls", kind: StreamPrimary, ok: true},
		{name: "tracking section with media", url: "https://cdn.example.com/live/tracking/", mime: "application/vnd.apple.mpegurl", format: "hls", kind: StreamPrimary, ok: true},
		{name: "ad keyword in query token", url: "https://cdn.example.com/master.m3u8?token=preroll", format: "hls", kind: StreamPrimary, ok: true},
		{name: "tracking pixel", url: "https://doubleclick.net/pixel.js", kind: StreamAd, ok: false},
		{name: "beacon", url: "https://analytics.example.com/beacon?e=1", kind: StreamAd, ok: false},
		{name: "stat host", url: "https://stat.example.com/ping", kind: StreamAd, ok: false},
		{name: "js", url: "https://example.com/assets/app.js", ok: false},
		{name: "css", url: "https://example.com/assets/style.css", ok: false},
		{name: "png", url: "https://example.com/assets/logo.png", ok: false},
		{name: "svg", url: "https://example.com/assets/icon.svg", ok: false},
		{name: "font", url: "https://example.com/fonts/x.woff2", ok: false},
		{name: "ico", url: "https://example.com/favicon.ico", ok: false},
		{name: "json", url: "https://example.com/data.json", ok: false},
		{name: "no format", url: "https://example.com/live/play", ok: false},
		{name: "blob", url: "blob:https://example.com/9b1c", ok: false},
		{name: "javascript", url: "javascript:alert(1)", ok: false},
		{name: "empty", url: "", ok: false},
	}
	for _, tc := range cases {
		format, kind, ok := ClassifyStreamURL(tc.url, tc.mime)
		if ok != tc.ok || format != tc.format || kind != tc.kind {
			t.Errorf("%s: ClassifyStreamURL(%q, %q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.name, tc.url, tc.mime, format, kind, ok, tc.format, tc.kind, tc.ok)
		}
	}
}

func TestStreamCollectorDedupeAndUpgrade(t *testing.T) {
	c := NewStreamCollector()
	if c.Count() != 0 {
		t.Fatalf("new collector count = %d", c.Count())
	}
	if !c.Add(SniffedStream{URL: "https://cdn.example.com/live/index.m3u8", Format: "hls", Kind: StreamPrimary, Referer: "https://a.example/"}) {
		t.Fatal("first Add should report a change")
	}
	if c.Add(SniffedStream{URL: "https://CDN.example.com/live/index.m3u8", Kind: StreamPrimary}) {
		t.Fatal("duplicate differing only by host case should not be added")
	}
	if c.Count() != 1 {
		t.Fatalf("count after duplicate = %d, want 1", c.Count())
	}

	// A backup entry upgraded to primary by a later discovery.
	c2 := NewStreamCollector()
	if !c2.Add(SniffedStream{URL: "https://cdn.example.com/live/seg.ts", Format: "ts", Kind: StreamBackup}) {
		t.Fatal("first backup Add should report a change")
	}
	if !c2.Add(SniffedStream{URL: "https://cdn.example.com/live/seg.ts", Kind: StreamPrimary}) {
		t.Fatal("upgrade to primary should report a change")
	}
	list := c2.List()
	if len(list) != 1 || list[0].Kind != StreamPrimary {
		t.Fatalf("expected one primary stream after upgrade, got %+v", list)
	}
	if c2.Add(SniffedStream{URL: "https://cdn.example.com/live/seg.ts", Kind: StreamPrimary}) {
		t.Fatal("re-adding an already primary stream should not report a change")
	}

	// Empty URLs are ignored.
	if c2.Add(SniffedStream{URL: "   "}) {
		t.Fatal("blank URL should not be added")
	}

	c2.Clear()
	if c2.Count() != 0 || len(c2.List()) != 0 {
		t.Fatalf("collector not empty after Clear: count=%d", c2.Count())
	}
	if !c2.Add(SniffedStream{URL: "https://cdn.example.com/x.m3u8", Kind: StreamPrimary}) {
		t.Fatal("collector should accept streams after Clear")
	}
}

func TestStreamCollectorCap(t *testing.T) {
	c := NewStreamCollector()
	for i := 0; i < MaxStreamsPerTab; i++ {
		u := "https://cdn.example.com/live/seg-" + itoa(i) + ".ts"
		if !c.Add(SniffedStream{URL: u, Kind: StreamBackup}) {
			t.Fatalf("stream %d should be added", i)
		}
	}
	if c.Count() != MaxStreamsPerTab {
		t.Fatalf("count = %d, want %d", c.Count(), MaxStreamsPerTab)
	}
	if c.Add(SniffedStream{URL: "https://cdn.example.com/live/overflow.ts", Kind: StreamBackup}) {
		t.Fatal("stream past the cap should be dropped")
	}
	if c.Count() != MaxStreamsPerTab {
		t.Fatalf("count grew past cap: %d", c.Count())
	}
	// A duplicate of a collected stream still upgrades its kind at the cap.
	if !c.Add(SniffedStream{URL: "https://cdn.example.com/live/seg-0.ts", Kind: StreamPrimary}) {
		t.Fatal("upgrade at the cap should still be applied")
	}
	if got := c.List()[0].Kind; got != StreamPrimary {
		t.Fatalf("first stream kind = %q, want primary", got)
	}
}

func TestStreamCollectorConcurrent(t *testing.T) {
	c := NewStreamCollector()
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				u := "https://cdn.example.com/g" + itoa(g) + "/seg-" + itoa(i) + ".ts"
				c.Add(SniffedStream{URL: u, Kind: StreamBackup})
				_ = c.Count()
				_ = c.List()
			}
		}(g)
	}
	wg.Wait()
	if n := c.Count(); n > MaxStreamsPerTab || n == 0 {
		t.Fatalf("concurrent count = %d, want 1..%d", n, MaxStreamsPerTab)
	}
	if len(c.List()) != c.Count() {
		t.Fatalf("List length %d disagrees with Count %d", len(c.List()), c.Count())
	}
}

func TestSnifferScripts(t *testing.T) {
	preload := SnifferPreloadScript()
	for _, marker := range []string{
		`defineProperty(pageWindow, "kb-bridge-`,
		"postMessage",
		"MutationObserver",
		"HTMLMediaElement",
		"XMLHttpRequest",
		"window.fetch",
		"__kankanSnifferInstalled",
		"try {",
		"} catch (e)",
		"MAX_ITEMS",
	} {
		if !strings.Contains(preload, marker) {
			t.Errorf("preload script missing %q", marker)
		}
	}
	if strings.Contains(preload, "</script") {
		t.Fatal("preload script must not contain a closing script tag")
	}
	if !strings.HasPrefix(preload, "(function ()") {
		t.Fatal("preload script should be a self-invoking function expression")
	}

	drain := DrainSniffedJS()
	for _, marker := range []string{`page["kb-bridge-`, `, "drain", `, "return \"[]\""} {
		if !strings.Contains(drain, marker) {
			t.Errorf("drain script missing %q", marker)
		}
	}
	if strings.Contains(drain, "</script") {
		t.Fatal("drain script must not contain a closing script tag")
	}
}

func TestParseSniffedJSON(t *testing.T) {
	raw := `[
		{"url":"https://cdn.example.com/live/index.m3u8","mime":"application/vnd.apple.mpegurl","source":"fetch"},
		{"url":"/media/clip.mp4","mime":"video/mp4","source":"dom"},
		{"url":"https://example.com/assets/app.js","source":"fetch"},
		{"url":"https://doubleclick.net/promo.m3u8","source":"xhr"},
		{"url":"https://cdn.example.com/live/index.m3u8","source":"dom"},
		{"url":"https://cdn.example.com/play?id=1","mimeType":"application/x-mpegurl"}
	]`
	streams := ParseSniffedJSON(raw, "https://www.example.com/watch?v=1", "测试页面", "Mozilla/5.0 kankan")
	if len(streams) != 4 {
		t.Fatalf("expected 4 streams, got %d: %+v", len(streams), streams)
	}
	if streams[0].URL != "https://cdn.example.com/live/index.m3u8" || streams[0].Kind != StreamPrimary || streams[0].Format != "hls" {
		t.Fatalf("unexpected first stream: %+v", streams[0])
	}
	if streams[0].Referer != "https://www.example.com/" || streams[0].PageTitle != "测试页面" || streams[0].UserAgent != "Mozilla/5.0 kankan" {
		t.Fatalf("stream context not propagated: %+v", streams[0])
	}
	if streams[0].DetectedAt.IsZero() {
		t.Fatal("DetectedAt should be set")
	}
	if streams[1].URL != "https://www.example.com/media/clip.mp4" || streams[1].Kind != StreamPrimary {
		t.Fatalf("relative URL not resolved: %+v", streams[1])
	}
	if streams[2].URL != "https://doubleclick.net/promo.m3u8" || streams[2].Kind != StreamAd {
		t.Fatalf("ad media entry not classified as StreamAd: %+v", streams[2])
	}
	if streams[3].URL != "https://cdn.example.com/play?id=1" || streams[3].Format != "hls" {
		t.Fatalf("mimeType alias not honored: %+v", streams[3])
	}

	// Ad media is kept and labelled; tracking-only and non-media entries are dropped above.
	adStreams := ParseSniffedJSON(`[{"url":"https://ads.example.com/preroll.m3u8"}]`, "https://example.com/", "t", "ua")
	if len(adStreams) != 1 || adStreams[0].Kind != StreamAd {
		t.Fatalf("ad media entry should be classified StreamAd, got %+v", adStreams)
	}

	for _, bad := range []string{"", "   ", "not json", "null", "{}", `[{"url":""}]`} {
		if got := ParseSniffedJSON(bad, "https://example.com/", "t", "ua"); len(got) != 0 {
			t.Errorf("ParseSniffedJSON(%q) = %+v, want empty", bad, got)
		}
	}

	// Without a usable page URL, relative entries cannot be classified.
	if got := ParseSniffedJSON(`[{"url":"/media/clip.mp4"}]`, "", "", ""); len(got) != 0 {
		t.Fatalf("relative URL without base should be dropped, got %+v", got)
	}

	// Control bytes in a captured URL never reach the result.
	withControls := ParseSniffedJSON(`[{"url":"https://cdn.example.com/live/index.m3u8\u0000\u000d"}]`, "https://example.com/", "", "")
	if len(withControls) != 1 || strings.ContainsAny(withControls[0].URL, "\x00\r") {
		t.Fatalf("control bytes not stripped: %+v", withControls)
	}
	if withControls[0].DetectedAt.After(time.Now()) {
		t.Fatal("DetectedAt should not be in the future")
	}
}

// itoa avoids importing strconv in several tests.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestAddressBarKeepsWindowsPathsOutOfSearch(t *testing.T) {
	for _, path := range []string{`C:\Users\Local User\clip.mp4`, `"D:\My Videos\clip.mp4"`, `C:/My Videos/clip.mp4`, `\\server\shared videos\clip.mp4`, `\\?\C:\long\clip.mp4`} {
		if got, err := NormalizeAddressInput(path); err == nil || got != "" {
			t.Errorf("local path %q produced %q, %v", path, got, err)
		}
	}
}

func TestSniffedMediaRefererKeepsOnlyHTTPFields(t *testing.T) {
	const page = "https://viewer@example.test/watch?q=movie#chapter-1"
	const want = "https://example.test/"
	const stream = "https://cdn.example.test/film.mp4"
	got := ParseSniffedJSON(`[{"url":"https://cdn.example.test/film.mp4"}]`, page, "", "")
	if len(got) != 1 || got[0].Referer != want {
		t.Fatalf("captured streams = %+v, want referer %q", got, want)
	}
	c := NewStreamCollector()
	c.Add(SniffedStream{URL: stream, Referer: page})
	if items := c.List(); len(items) != 1 || items[0].Referer != want {
		t.Fatalf("stored streams = %+v", items)
	}
}

func TestMediaRefererPolicy(t *testing.T) {
	const page = "https://viewer@example.test/watch/token-in-path?token=share#fragment"
	for _, tc := range []struct{ policy, target, want string }{
		{"", "https://example.test/film.mp4", "https://example.test/watch/token-in-path"},
		{"", "https://cdn.example.test/film.mp4", "https://example.test/"},
		{"unsafe-url", "https://cdn.example.test/film.mp4", "https://example.test/"},
		{"no-referrer", "https://example.test/film.mp4", ""},
		{"same-origin", "https://cdn.example.test/film.mp4", ""},
		{"strict-origin-when-cross-origin", "http://cdn.example.test/film.mp4", ""},
		{"origin", "http://cdn.example.test/film.mp4", "https://example.test/"},
		{"origin", "https://example.test/film.mp4", "https://example.test/"},
	} {
		t.Run(tc.policy+"/"+tc.target, func(t *testing.T) {
			raw := `[{"url":"` + tc.target + `","refPolicy":"` + tc.policy + `"}]`
			streams := ParseSniffedJSON(raw, page, "", "")
			c := NewStreamCollector()
			if len(streams) != 1 || !c.Add(streams[0]) {
				t.Fatalf("captures %+v", streams)
			}
			got, _ := c.List()[0].PlaybackContext()
			if got != tc.want {
				t.Fatalf("Referer = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHTMLResponsesAreNotMedia(t *testing.T) {
	for _, endpoint := range []string{
		"https://example.test/login?next=trailer.mp4",
		"https://example.test/trailer.mp4",
	} {
		if f, k, ok := ClassifyStreamURL(endpoint, "Text/HTML; charset=UTF-8"); ok || f != "" || k != "" {
			t.Errorf("HTML response classified as media: %q, %q, %v", f, k, ok)
		}
		if f, _, ok := ClassifyStreamURL(endpoint, "video/mp4"); !ok || f != "mp4" {
			t.Errorf("same URL with video/mp4 classified as %q, %v", f, ok)
		}
	}
}

func TestAddressBarKeepsPOSIXPathsOutOfSearch(t *testing.T) {
	for _, input := range []string{"/Users/Local User/private.mp4", "~/secret/list.m3u", "~local/secret/list.m3u", "'/tmp/A B.m3u'", "./playlist.m3u"} {
		if got, err := NormalizeAddressInput(input); err == nil || got != "" {
			t.Errorf("local path %q produced %q, %v", input, got, err)
		}
	}
	if got, err := NormalizeAddressInput("film trailer"); err != nil || got != "https://www.bing.com/search?q=film+trailer" {
		t.Fatalf("ordinary search = %q, %v", got, err)
	}
}

func TestBrowserKeysStripDefaultPorts(t *testing.T) {
	for raw, want := range map[string]string{
		"HTTP://EXAMPLE.test:80/Live?Sig=Ab": "http://example.test/Live?Sig=Ab",
		"https://[2001:db8::1]:0443/a":       "https://[2001:db8::1]/a",
		"https://example.test:8443/a":        "https://example.test:8443/a",
	} {
		if got, err := NormalizeAddressInput(raw); err != nil || got != want {
			t.Errorf("address %q = %q, %v, want %q", raw, got, err, want)
		}
		if got := normalizeStreamKey(raw); got != want {
			t.Errorf("stream key %q = %q, want %q", raw, got, want)
		}
	}
}

func TestSniffedStreamCookieContext(t *testing.T) {
	// Top-frame capture with Referrer-Policy: no-referrer still preserves its
	// verified page origin for SameSite cookie evaluation even though Referer is omitted.
	topRaw := `[{"url":"https://cdn.site-b.example/live.m3u8","top":true,"refPolicy":"no-referrer"}]`
	topStreams := ParseSniffedJSON(topRaw, "https://watch.site-a.example/player", "", "")
	if len(topStreams) != 1 {
		t.Fatalf("parsed %d top streams, want 1", len(topStreams))
	}
	page, frame, opaque := topStreams[0].CookieContext()
	if opaque || page != "https://watch.site-a.example" || frame != "https://watch.site-a.example" {
		t.Fatalf("top CookieContext = (%q, %q, %v), want (https://watch.site-a.example, https://watch.site-a.example, false)",
			page, frame, opaque)
	}

	// Verified cross-site iframe carries both top page origin and frame origin.
	iframeRaw := `[{"url":"https://cdn.site-b.example/live.m3u8","frame":"f1","frameOrigin":"https://embed.site-b.example"}]`
	iframeStreams := ParseSniffedJSON(iframeRaw, "https://watch.site-a.example/player", "", "")
	if len(iframeStreams) != 1 {
		t.Fatalf("parsed %d iframe streams, want 1", len(iframeStreams))
	}
	page, frame, opaque = iframeStreams[0].CookieContext()
	if opaque || page != "https://watch.site-a.example" || frame != "https://embed.site-b.example" {
		t.Fatalf("iframe CookieContext = (%q, %q, %v), want (https://watch.site-a.example, https://embed.site-b.example, false)",
			page, frame, opaque)
	}

	// Unverified/opaque subframe reports opaque=true so SameSite=Strict/Lax
	// cookies are withheld regardless of the top page.
	unverifiedRaw := `[{"url":"https://cdn.site-a.example/live.m3u8","frame":"f1"}]`
	unverifiedStreams := ParseSniffedJSON(unverifiedRaw, "https://watch.site-a.example/player", "", "")
	if len(unverifiedStreams) != 1 {
		t.Fatalf("parsed %d unverified streams, want 1", len(unverifiedStreams))
	}
	if _, _, opaque = unverifiedStreams[0].CookieContext(); !opaque {
		t.Fatal("unverified subframe CookieContext did not report opaque=true")
	}

	// RFC 6265bis §5.2.1: A -> B -> A nested iframe (same-site leaf inside a
	// cross-site intermediate iframe) MUST report opaque=true!
	abaRaw := `[{"url":"https://cdn.site-a.example/live.m3u8","frame":"f2","frameOrigin":"https://watch.site-a.example","frameAncestors":["https://embed.site-b.example"]}]`
	abaStreams := ParseSniffedJSON(abaRaw, "https://watch.site-a.example/player", "", "")
	if len(abaStreams) != 1 {
		t.Fatalf("parsed %d A->B->A streams, want 1", len(abaStreams))
	}
	if _, _, opaque = abaStreams[0].CookieContext(); !opaque {
		t.Fatal("A -> B -> A nested iframe CookieContext did not report opaque=true")
	}

	// An unverified/cross-origin intermediate ancestor reported as "" by the top
	// window's parent walk MUST also report opaque=true.
	opaqueAncRaw := `[{"url":"https://cdn.site-a.example/live.m3u8","frame":"f2","frameOrigin":"https://watch.site-a.example","frameAncestors":[""]}]`
	opaqueAncStreams := ParseSniffedJSON(opaqueAncRaw, "https://watch.site-a.example/player", "", "")
	if len(opaqueAncStreams) != 1 {
		t.Fatalf("parsed %d opaque-ancestor streams, want 1", len(opaqueAncStreams))
	}
	if _, _, opaque = opaqueAncStreams[0].CookieContext(); !opaque {
		t.Fatal("opaque intermediate ancestor CookieContext did not report opaque=true")
	}

	// Scheme-mismatched intermediate ancestor (https://A -> http://A -> https://A)
	// is schemefully cross-site and MUST report opaque=true.
	schemeAncRaw := `[{"url":"https://cdn.site-a.example/live.m3u8","frame":"f2","frameOrigin":"https://watch.site-a.example","frameAncestors":["http://watch.site-a.example"]}]`
	schemeAncStreams := ParseSniffedJSON(schemeAncRaw, "https://watch.site-a.example/player", "", "")
	if len(schemeAncStreams) != 1 {
		t.Fatalf("parsed %d scheme-ancestor streams, want 1", len(schemeAncStreams))
	}
	if _, _, opaque = schemeAncStreams[0].CookieContext(); !opaque {
		t.Fatal("scheme-mismatched intermediate ancestor CookieContext did not report opaque=true")
	}

	// Schemefully same-site intermediate ancestor (https://A -> https://sub.A -> https://A)
	// remains same-site (opaque=false).
	sameSiteAncRaw := `[{"url":"https://cdn.site-a.example/live.m3u8","frame":"f2","frameOrigin":"https://watch.site-a.example","frameAncestors":["https://embed.site-a.example"]}]`
	sameSiteAncStreams := ParseSniffedJSON(sameSiteAncRaw, "https://watch.site-a.example/player", "", "")
	if len(sameSiteAncStreams) != 1 {
		t.Fatalf("parsed %d same-site-ancestor streams, want 1", len(sameSiteAncStreams))
	}
	page, frame, opaque = sameSiteAncStreams[0].CookieContext()
	if opaque || page != "https://watch.site-a.example" || frame != "https://watch.site-a.example" {
		t.Fatalf("same-site ancestor CookieContext = (%q, %q, %v), want same-site non-opaque", page, frame, opaque)
	}
}

func TestPlaybackOrigin(t *testing.T) {
	t.Run("cross-origin verified top frame emits normalized origin", func(t *testing.T) {
		raw := `[{"url":"https://cdn.example.net/live/stream.m3u8","top":true}]`
		streams := ParseSniffedJSON(raw, "https://user:pass@Player.Example.com:443/watch/1?foo=bar#frag", "", "")
		if len(streams) != 1 {
			t.Fatalf("parsed %d streams, want 1", len(streams))
		}
		if got := streams[0].PlaybackOrigin(); got != "https://player.example.com" {
			t.Fatalf("PlaybackOrigin() = %q, want %q", got, "https://player.example.com")
		}
	})

	t.Run("preserves non-default port", func(t *testing.T) {
		raw := `[{"url":"https://cdn.example.net/live/stream.m3u8","top":true}]`
		streams := ParseSniffedJSON(raw, "https://player.example.com:8443/watch", "", "")
		if len(streams) != 1 {
			t.Fatalf("parsed %d streams, want 1", len(streams))
		}
		if got := streams[0].PlaybackOrigin(); got != "https://player.example.com:8443" {
			t.Fatalf("PlaybackOrigin() = %q, want %q", got, "https://player.example.com:8443")
		}
	})

	t.Run("same-origin stream omits redundant origin", func(t *testing.T) {
		raw := `[{"url":"https://player.example.com/hls/live.m3u8","top":true}]`
		streams := ParseSniffedJSON(raw, "https://player.example.com/watch", "", "")
		if len(streams) != 1 {
			t.Fatalf("parsed %d streams, want 1", len(streams))
		}
		if got := streams[0].PlaybackOrigin(); got != "" {
			t.Fatalf("PlaybackOrigin() = %q, want empty for same-origin stream", got)
		}
	})

	t.Run("no-referrer omits Referer while preserving verified cross-origin Origin", func(t *testing.T) {
		raw := `[{"url":"https://cdn.example.net/live.m3u8","top":true,"refPolicy":"no-referrer"}]`
		streams := ParseSniffedJSON(raw, "https://player.example.com/watch", "", "")
		if len(streams) != 1 {
			t.Fatalf("parsed %d streams, want 1", len(streams))
		}
		ref, _ := streams[0].PlaybackContext()
		if ref != "" {
			t.Fatalf("PlaybackContext() referer = %q, want empty under no-referrer", ref)
		}
		if got := streams[0].PlaybackOrigin(); got != "https://player.example.com" {
			t.Fatalf("PlaybackOrigin() = %q, want %q under no-referrer", got, "https://player.example.com")
		}
	})

	t.Run("opaque or unverified iframe emits empty origin", func(t *testing.T) {
		unverified := ParseSniffedJSON(
			`[{"url":"https://cdn.example.net/live.m3u8","frame":"f1"}]`,
			"https://player.example.com/watch", "", "",
		)
		if len(unverified) != 1 {
			t.Fatalf("parsed %d unverified streams, want 1", len(unverified))
		}
		if got := unverified[0].PlaybackOrigin(); got != "" {
			t.Fatalf("unverified iframe PlaybackOrigin() = %q, want empty", got)
		}

		opaqueAnc := ParseSniffedJSON(
			`[{"url":"https://cdn.example.net/live.m3u8","frame":"f2","frameOrigin":"https://embed.example.com","frameAncestors":["null"]}]`,
			"https://player.example.com/watch", "", "",
		)
		if len(opaqueAnc) != 1 {
			t.Fatalf("parsed %d opaque-ancestor streams, want 1", len(opaqueAnc))
		}
		if got := opaqueAnc[0].PlaybackOrigin(); got != "" {
			t.Fatalf("opaque-ancestor iframe PlaybackOrigin() = %q, want empty", got)
		}
	})

	t.Run("verified nested iframe inside cross-site intermediary retains Origin while keeping SameSite isolation", func(t *testing.T) {
		nested := ParseSniffedJSON(
			`[{"url":"https://cdn.example.net/live/stream.m3u8","frame":"f-nested","frameOrigin":"https://player.example.com","frameAncestors":["https://intermediary.other.test"]}]`,
			"https://watch.site-a.example/page", "", "",
		)
		if len(nested) != 1 {
			t.Fatalf("parsed %d nested streams, want 1", len(nested))
		}
		if got := nested[0].PlaybackOrigin(); got != "https://player.example.com" {
			t.Fatalf("nested verified iframe PlaybackOrigin() = %q, want %q", got, "https://player.example.com")
		}
		if _, _, opaque := nested[0].CookieContext(); !opaque {
			t.Fatal("nested iframe inside cross-site intermediary CookieContext() opaque = false, want true")
		}
	})

	t.Run("preserves trailing dot in serialized Origin", func(t *testing.T) {
		raw := `[{"url":"https://cdn.example.net/live/stream.m3u8","top":true}]`
		for _, tc := range []struct {
			page string
			want string
		}{
			{"https://player.example.com./watch", "https://player.example.com."},
			{"https://Player.Example.com.:443/watch", "https://player.example.com."},
			{"http://Player.Example.com.:80/watch", "http://player.example.com."},
			{"https://player.example.com.:8443/watch", "https://player.example.com.:8443"},
		} {
			streams := ParseSniffedJSON(raw, tc.page, "", "")
			if len(streams) != 1 {
				t.Fatalf("parsed %d streams for %q, want 1", len(streams), tc.page)
			}
			if got := streams[0].PlaybackOrigin(); got != tc.want {
				t.Fatalf("PlaybackOrigin() for %q = %q, want %q", tc.page, got, tc.want)
			}
		}

		// Double trailing dot is an invalid DNS host and must be rejected.
		bad := SniffedStream{
			URL:     "https://cdn.example.net/live/stream.m3u8",
			Referer: "https://player.example.com../watch",
		}
		if got := bad.PlaybackOrigin(); got != "" {
			t.Fatalf("PlaybackOrigin() for invalid double trailing dot = %q, want empty", got)
		}
	})

	t.Run("blocked SSRF loopback target emits neither Referer nor Origin", func(t *testing.T) {
		s := SniffedStream{
			URL:         "http://127.0.0.1:8080/live.m3u8",
			Referer:     "https://player.example.com/watch",
			pageOrigin:  "https://player.example.com",
			frameOrigin: "https://player.example.com",
		}
		if ref, _ := s.PlaybackContext(); ref != "" {
			t.Fatalf("PlaybackContext() referer = %q, want empty for blocked loopback target", ref)
		}
		if got := s.PlaybackOrigin(); got != "" {
			t.Fatalf("PlaybackOrigin() = %q, want empty for blocked loopback target", got)
		}
	})

	t.Run("rejects file scheme and control characters", func(t *testing.T) {
		for _, bad := range []SniffedStream{
			{URL: "https://cdn.example.net/live.m3u8", Referer: "file:///tmp/player.html"},
			{URL: "https://cdn.example.net/live.m3u8", Referer: "null"},
			{URL: "https://cdn.example.net/live.m3u8", Referer: "https://evil.example\r\nX-Injected: 1/watch"},
		} {
			if got := bad.PlaybackOrigin(); got != "" {
				t.Fatalf("PlaybackOrigin() for %q = %q, want empty", bad.Referer, got)
			}
		}
	})
}
