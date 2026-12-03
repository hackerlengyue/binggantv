package player

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/preview"
)

func TestHLSVariantPreselectDirectMiniMasterAndCookieFallback(t *testing.T) {
	masterNoRend := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-INDEPENDENT-SEGMENTS
#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=854x480
low/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,FRAME-RATE=50.000
high/index.m3u8
`
	mp, err := ParseMasterPlaylist(masterNoRend)
	if err != nil || mp == nil || len(mp.Variants) != 2 {
		t.Fatalf("ParseMasterPlaylist failed: mp=%+v err=%v", mp, err)
	}
	vMain, _ := SelectVariant(mp, DPIMain)
	vHigh, _ := SelectVariant(mp, DPIHigh)
	vLow, _ := SelectVariant(mp, DPILow)
	if vMain.URI != "low/index.m3u8" || vHigh.URI != "high/index.m3u8" || vLow.URI != "low/index.m3u8" {
		t.Fatalf("SelectVariant mismatch: main=%q high=%q low=%q", vMain.URI, vHigh.URI, vLow.URI)
	}

	// Master with separated audio rendition + Set-Cookie test.
	masterWithAudio := `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Chinese",URI="audio_zh.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="unused",NAME="Unused",URI="audio_other.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=8000000,RESOLUTION=3840x2160,AUDIO="aud"
4k.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,AUDIO="aud"
720p.m3u8
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/simple.m3u8":
			_, _ = io.WriteString(w, masterNoRend)
		case "/audio.m3u8":
			_, _ = io.WriteString(w, masterWithAudio)
		case "/audio-cookie.m3u8":
			w.Header().Add("Set-Cookie", "auth=token123; Path=/")
			_, _ = io.WriteString(w, masterWithAudio)
		}
	}))
	defer srv.Close()

	// 1. Direct variant selection (no renditions).
	resSimple, err := ResolveHLSPreselect(context.Background(), srv.Client(), srv.URL+"/simple.m3u8", DPIHigh, nil, "")
	if err != nil || resSimple.IsMiniMaster || resSimple.URL != srv.URL+"/high/index.m3u8" {
		t.Fatalf("expected direct high variant URL, got %+v err=%v", resSimple, err)
	}

	// 2. Mini-master selection pruning unused renditions.
	resMini, err := ResolveHLSPreselect(context.Background(), srv.Client(), srv.URL+"/audio.m3u8", DPIHigh, nil, "")
	if err != nil || !resMini.IsMiniMaster || !strings.Contains(resMini.MiniMasterBody, srv.URL+"/4k.m3u8") ||
		!strings.Contains(resMini.MiniMasterBody, srv.URL+"/audio_zh.m3u8") ||
		strings.Contains(resMini.MiniMasterBody, "audio_other.m3u8") {
		t.Fatalf("unexpected mini-master output: %+v err=%v", resMini, err)
	}

	// 3. Set-Cookie + mini-master skips preselection to preserve auth.
	resCookie, err := ResolveHLSPreselect(context.Background(), srv.Client(), srv.URL+"/audio-cookie.m3u8", DPIHigh, nil, "")
	if err != nil || resCookie.IsMiniMaster || resCookie.URL != srv.URL+"/audio-cookie.m3u8" || resCookie.SkippedReason == "" {
		t.Fatalf("expected Set-Cookie + mini-master to skip preselection, got %+v err=%v", resCookie, err)
	}
}

func TestPLTVCatchupKeepsQueryAndFragment(t *testing.T) {
	ch := model.Channel{model.KeyURL: "https://example.com/live/%50LTV/123/index.m3u8?channel=7#start"}
	start := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	got, ok := BuildCatchupURL(ch, "", "", start, start.Add(time.Hour), true)
	const want = "https://example.com/live/TVOD/123/index.m3u8?channel=7&playseek=20261025120000-20261025130000#start"
	if !ok || got != want {
		t.Fatalf("BuildCatchupURL = %q, %v, want %q", got, ok, want)
	}
	for _, raw := range []string{
		"https://example.com/live/PLTV%2Findex.m3u8",
		"https://example.com/live/index.m3u8?path=/PLTV/index.m3u8",
	} {
		if hasPLTVPath(raw) {
			t.Errorf("hasPLTVPath(%q) accepted a URL without a PLTV segment", raw)
		}
	}
}

func TestCatchupURLBuilderAllSyntaxes(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	end := start.Add(90 * time.Minute)

	ch1 := model.Channel{
		model.KeyURL:           "http://tv.example/PLTV/888/224/1/index.m3u8",
		model.KeyCatchup:       "default",
		model.KeyCatchupSource: "http://tv.example/PLTV/888/224/1/index.m3u8?playseek=${(b)yyyyMMddHHmmss}-${(e)yyyyMMddHHmmss}",
	}
	got1, ok := BuildCatchupURL(ch1, "", "", start, end, true)
	if !ok || !strings.Contains(got1, "/TVOD/888/224/1/index.m3u8?playseek=20260510140000-20260510153000") {
		t.Fatalf("catchup PLTV->TVOD expansion failed: ok=%v url=%q", ok, got1)
	}

	ch2 := model.Channel{
		model.KeyURL:           "http://tv.example/live/ch2.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?start={utc:timestamp}&end={utcend:timestamp}&dur=${duration}",
	}
	got2, ok := BuildCatchupURL(ch2, "", "", start, end, false)
	if !ok || !strings.Contains(got2, "start=1778421600&end=1778427000&dur=5400") {
		t.Fatalf("append utc catchup failed: ok=%v url=%q", ok, got2)
	}

	ch3 := model.Channel{
		model.KeyURL:     "http://cdn.example/ch3/index.m3u8",
		model.KeyCatchup: "flussonic",
	}
	got3, ok := buildCatchupURLAt(ch3, "", "", start, end, end, false)
	if !ok || !strings.Contains(got3, "/ch3/index-1778421600-5400.m3u8") {
		t.Fatalf("flussonic catchup failed: ok=%v url=%q", ok, got3)
	}
}

func TestCatchupBareQuerySuffixAppendsInEveryMode(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	end := start.Add(90 * time.Minute)
	utc := strconv.FormatInt(start.UTC().Unix(), 10)
	utcend := strconv.FormatInt(end.UTC().Unix(), 10)

	const base = "https://tv.example/live/ch1.m3u8?token=secret"
	want := base + "&utc=" + utc + "&utcend=" + utcend

	modes := []string{"", "default", "append", "shift", "flussonic", "flussonic-hls", "flussonic-ts", "fs", "xtream", "xc", "vod"}
	for _, mode := range modes {
		for _, source := range []string{"?utc={utc}&utcend={utcend}", "&utc={utc}&utcend={utcend}"} {
			ch := model.Channel{model.KeyURL: base, model.KeyCatchup: mode, model.KeyCatchupSource: source}
			got, ok := BuildCatchupURL(ch, "", "", start, end, false)
			if !ok || got != want {
				t.Fatalf("mode %q source %q: BuildCatchupURL = %q, %v, want %q", mode, source, got, ok, want)
			}
		}
	}
}

func TestCatchupBareQuerySuffixKeepsFragment(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	utc := strconv.FormatInt(start.UTC().Unix(), 10)
	ch := model.Channel{
		model.KeyURL:           "https://tv.example/live/ch1.m3u8?token=secret#edge",
		model.KeyCatchup:       "shift",
		model.KeyCatchupSource: "?utc={utc}",
	}
	got, ok := BuildCatchupURL(ch, "", "", start, start.Add(time.Hour), false)
	want := "https://tv.example/live/ch1.m3u8?token=secret&utc=" + utc + "#edge"
	if !ok || got != want {
		t.Fatalf("BuildCatchupURL = %q, %v, want %q", got, ok, want)
	}
}

func TestCatchupNonSuffixTemplatesUnchanged(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	utc := strconv.FormatInt(start.UTC().Unix(), 10)

	// A root-relative path template still resolves against the channel host.
	ch := model.Channel{
		model.KeyURL:           "https://tv.example/live/ch1.m3u8?token=secret",
		model.KeyCatchup:       "shift",
		model.KeyCatchupSource: "/archive/ch1-{utc}.m3u8",
	}
	got, ok := BuildCatchupURL(ch, "", "", start, end, false)
	if want := "https://tv.example/archive/ch1-" + utc + ".m3u8"; !ok || got != want {
		t.Fatalf("relative template: BuildCatchupURL = %q, %v, want %q", got, ok, want)
	}

	// An absolute template still replaces the channel URL.
	ch = model.Channel{
		model.KeyURL:           "https://tv.example/live/ch1.m3u8?token=secret",
		model.KeyCatchup:       "shift",
		model.KeyCatchupSource: "https://cdn.example/archive/ch1-{utc}.m3u8",
	}
	got, ok = BuildCatchupURL(ch, "", "", start, end, false)
	if want := "https://cdn.example/archive/ch1-" + utc + ".m3u8"; !ok || got != want {
		t.Fatalf("absolute template: BuildCatchupURL = %q, %v, want %q", got, ok, want)
	}
}

func TestRelayServerHTTPProxyHeadersRewritingAndSpeed(t *testing.T) {
	var seenUA, seenRef, seenTok string
	segPayload := strings.Repeat("TSDATA0123456789", 256)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA = r.Header.Get("User-Agent")
		seenRef = r.Header.Get("Referer")
		seenTok = r.Header.Get("X-Auth")
		switch r.URL.Path {
		case "/live/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXTINF:2.0,\nseg0.ts\n")
		case "/live/seg0.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, segPayload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartSession(context.Background(), StreamOptions{
		URL:        origin.URL + "/live/index.m3u8",
		UserAgent:  "KankanCustomUA/2.0",
		Referer:    "https://portal.example/",
		Headers:    map[string]string{"X-Auth": "secret-42"},
		HTTPClient: origin.Client(),
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	// Fetch rewritten playlist through local relay.
	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET relay playlist: %v", err)
	}
	plBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	pl := string(plBytes)
	if !strings.Contains(pl, "/proxy/"+sess.ID+"/seg.ts?t=") || !strings.Contains(pl, `URI="/proxy/`+sess.ID) {
		t.Fatalf("expected rewritten segment & key URIs in playlist:\n%s", pl)
	}
	if seenUA != "KankanCustomUA/2.0" || seenRef != "https://portal.example/" || seenTok != "secret-42" {
		t.Fatalf("upstream headers not forwarded: ua=%q ref=%q tok=%q", seenUA, seenRef, seenTok)
	}

	// Fetch rewritten segment and verify live byte counter / throughput.
	var segRel string
	for _, line := range strings.Split(pl, "\n") {
		if strings.HasPrefix(line, "/proxy/") {
			segRel = line
			break
		}
	}
	segResp, err := http.Get("http://" + relay.baseAddr + segRel)
	if err != nil {
		t.Fatalf("GET relayed seg: %v", err)
	}
	gotSeg, _ := io.ReadAll(segResp.Body)
	_ = segResp.Body.Close()
	if string(gotSeg) != segPayload {
		t.Fatalf("segment payload mismatch: len=%d", len(gotSeg))
	}
	if sess.TotalBytes() < int64(len(segPayload)) || sess.BytesPerSecond() <= 0 {
		t.Fatalf("expected positive relay metrics, total=%d bps=%f", sess.TotalBytes(), sess.BytesPerSecond())
	}
}

func TestRTSPRedirectDetectionAndFusionSyncEngine(t *testing.T) {
	// 1. Fake RTSP server returning 302 Location.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake rtsp: %v", err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 1024)
		_, _ = c.Read(buf)
		_, _ = io.WriteString(c, "RTSP/1.0 302 Moved Temporarily\r\nCSeq: 1\r\nLocation: rtsp://edge.example:554/stream2\r\n\r\n")
	}()
	redir, err := DetectRTSPRedirect(context.Background(), "rtsp://"+ln.Addr().String()+"/stream1", "Kankan/1.0")
	if err != nil || redir != "rtsp://edge.example:554/stream2" {
		t.Fatalf("DetectRTSPRedirect failed: redir=%q err=%v", redir, err)
	}

	// 2. FusionSyncEngine micro-rate adjustment and hard-seek fallback.
	v := &fakePlayable{ready: true, pos: 10 * time.Second, rate: 1.0}
	a := &fakePlayable{ready: true, pos: 10 * time.Second, rate: 1.0}
	eng := NewFusionSyncEngine(v, a)
	baseTime := time.Now()
	eng.nowFn = func() time.Time { return baseTime }
	eng.SetOffsetMs(100)

	// Initial schedule places delayed audio 100 ms behind video.
	if _, ok := eng.Step(); !ok || a.pos != 9900*time.Millisecond {
		t.Fatalf("initial sync failed: a.pos=%v", a.pos)
	}
	// Advance past initial grace window and inject +300ms drift (audio ahead).
	baseTime = baseTime.Add(3 * time.Second)
	a.pos = 10200 * time.Millisecond
	if drift, ok := eng.Step(); !ok || drift < 250 || a.rate >= 1.0 {
		t.Fatalf("expected audio slowed down for positive drift, drift=%f rate=%f", drift, a.rate)
	}
	// Inject >1500ms drift -> triggers hard seek back to target.
	a.pos = 13 * time.Second
	if _, ok := eng.Step(); !ok || a.pos != 9900*time.Millisecond || a.rate != 1.0 {
		t.Fatalf("expected hard seek fallback, pos=%v rate=%f", a.pos, a.rate)
	}

	// 3. External player launcher uses injectable command runner cleanly.
	var ranName string
	var ranArgs []string
	savedRunner := externalCommandRunner
	savedGOOS := externalGOOS
	savedStat := externalStat
	externalGOOS = "darwin"
	externalStat = func(string) (os.FileInfo, error) { return nil, nil }
	externalCommandRunner = func(name string, args ...string) error {
		ranName = name
		ranArgs = args
		return nil
	}
	t.Cleanup(func() {
		externalCommandRunner = savedRunner
		externalGOOS = savedGOOS
		externalStat = savedStat
	})
	if err := LaunchExternalPlayer(ExternalIINA, "http://live.example/1.m3u8"); err != nil || ranName == "" || len(ranArgs) == 0 {
		t.Fatalf("LaunchExternalPlayer failed: name=%q args=%v err=%v", ranName, ranArgs, err)
	}

	// 4. Optional FFmpeg local HLS transmux smoke test when ffmpeg is installed.
	if ff := preview.FindFFmpeg(""); ff != "" {
		mp4Path := filepath.Join(t.TempDir(), "clip.mp4")
		gen := exec.Command(ff, "-y", "-f", "lavfi", "-i", "testsrc=duration=3:size=160x90:rate=15",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", mp4Path)
		if err := gen.Run(); err == nil {
			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartSession(context.Background(), StreamOptions{
				URL:            mp4Path,
				AllowLocalFile: true,
				ForceTransmux:  true,
				FFmpegPath:     ff,
				Timeout:        8 * time.Second,
			})
			if err != nil {
				t.Fatalf("FFmpeg local HLS StartSession failed: %v", err)
			}
			defer sess.Stop()
			resp, err := http.Get(sess.LocalURL)
			if err != nil {
				t.Fatalf("GET ffmpeg local HLS playlist: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if !strings.Contains(string(body), "#EXT-X-APP APTV") || !strings.Contains(string(body), ".ts") {
				t.Fatalf("expected APTV local HLS markers and segments:\n%s", string(body))
			}
			if fp := FindFFprobe(""); fp != "" {
				info, err := ProbeStreamInfo(context.Background(), fp, mp4Path, "", nil, false)
				if err != nil || info.Width != 160 || info.Height != 90 {
					t.Fatalf("ProbeStreamInfo mismatch: info=%+v err=%v", info, err)
				}
			}
		}
	}
}

type fakePlayable struct {
	ready   bool
	playing bool
	pos     time.Duration
	rate    float64
}

func (f *fakePlayable) Ready() bool             { return f.ready }
func (f *fakePlayable) Playing() bool           { return f.playing }
func (f *fakePlayable) Position() time.Duration { return f.pos }
func (f *fakePlayable) Play()                   { f.playing = true }
func (f *fakePlayable) Pause()                  { f.playing = false }
func (f *fakePlayable) Seek(d time.Duration)    { f.pos = d }
func (f *fakePlayable) SetRate(r float64)       { f.rate = r }

func TestFlussonicArchivePreservesProviderQuery(t *testing.T) {
	start := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)
	const base = "https://tv.example/channel/live.ts?z=a%20b&utc=old&scope=foo%2fbar&%64uration=0&z=x%2by#watch"
	ch := model.Channel{model.KeyURL: base, model.KeyCatchup: "flussonic"}
	got, ok := BuildCatchupURL(ch, "", "", start, end, false)
	if !ok {
		t.Fatal("archive URL rejected")
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u.RawQuery, "z=a%20b&scope=foo%2fbar&z=x%2by") ||
		u.Query().Get("utc") != strconv.FormatInt(start.Unix(), 10) || u.Query().Get("duration") != "7200" ||
		len(u.Query()["duration"]) != 1 || len(u.Query()["utc"]) != 1 || u.Fragment != "watch" {
		t.Fatalf("archive query changed provider fields or failed to replace the window: %s", got)
	}
}

// An empty query suffix ("?" or "&" alone) must not add a separator or rewrite
// the channel's existing query; an explicit fragment override still applies.
func TestCatchupEmptyQuerySuffixLeavesQueryUntouched(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	const base = "https://media.example/watch?key=1#edge"
	for _, source := range []string{"?", "&", "?&"} {
		ch := model.Channel{
			model.KeyURL:           base,
			model.KeyCatchup:       "shift",
			model.KeyCatchupSource: source,
		}
		got, ok := BuildCatchupURL(ch, "", "", start, start.Add(time.Hour), false)
		if !ok || got != base {
			t.Fatalf("empty suffix %q: BuildCatchupURL = %q, %v, want %q", source, got, ok, base)
		}
	}
	ch := model.Channel{
		model.KeyURL:           base,
		model.KeyCatchup:       "shift",
		model.KeyCatchupSource: "?#newfrag",
	}
	got, ok := BuildCatchupURL(ch, "", "", start, start.Add(time.Hour), false)
	if want := "https://media.example/watch?key=1#newfrag"; !ok || got != want {
		t.Fatalf("fragment override: BuildCatchupURL = %q, %v, want %q", got, ok, want)
	}
}

func TestOpenEndedCatchupURLUsesCurrentTimeForConcreteEnd(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	now := start.Add(12 * time.Minute)
	var openEnd time.Time

	chTpl := model.Channel{
		model.KeyURL:           "http://tv.example/live/ch.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?start={utc:timestamp}&end={utcend:timestamp}&dur=${duration}",
	}
	gotTpl, ok := buildCatchupURLAt(chTpl, "", "", start, openEnd, now, false)
	wantTpl := "http://tv.example/live/ch.m3u8?start=" + strconv.FormatInt(start.Unix(), 10) +
		"&end=" + strconv.FormatInt(now.Unix(), 10) + "&dur=720"
	if !ok || gotTpl != wantTpl {
		t.Fatalf("open-ended template URL = %q, %v; want %q", gotTpl, ok, wantTpl)
	}

	chPLTV := model.Channel{
		model.KeyURL: "http://tv.example/PLTV/888/224/1/index.m3u8",
	}
	gotPLTV, ok := buildCatchupURLAt(chPLTV, "", "", start, openEnd, now, false)
	const wantPLTV = "http://tv.example/PLTV/888/224/1/index.m3u8?playseek=20260510140000-20260510141200"
	if !ok || gotPLTV != wantPLTV {
		t.Fatalf("open-ended PLTV URL = %q, %v; want %q", gotPLTV, ok, wantPLTV)
	}

	chFluss := model.Channel{
		model.KeyURL:     "http://cdn.example/ch3/index.m3u8",
		model.KeyCatchup: "flussonic",
	}
	gotFluss, ok := buildCatchupURLAt(chFluss, "", "", start, openEnd, now, false)
	if !ok || !strings.Contains(gotFluss, "/ch3/timeshift_abs-1778421600.m3u8") {
		t.Fatalf("open-ended Flussonic URL = %q, %v; want open timeshift_abs", gotFluss, ok)
	}
	if IsFiniteCatchup(chFluss, "", "", start, openEnd, now, true) {
		t.Fatal("open-ended Flussonic catchup must not be classified as finite")
	}
}
