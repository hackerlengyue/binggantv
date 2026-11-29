package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/player"
	"kankan/internal/preview"
	"kankan/internal/scan"
	"kankan/internal/source"
	"kankan/internal/subtitle"
)

func TestRound29SOAPSeekSurvivesStaleAndQueuedFrames(t *testing.T) {
	a, control, work := round26Receiver(t)
	client := dlna.NewClient(nil)
	run := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		round23Await(t, work)()
	}
	seek := func(pos time.Duration) {
		t.Helper()
		if err := client.Seek(t.Context(), control, pos); err != nil {
			t.Fatal(err)
		}
	}
	assertPos := func(want time.Duration) {
		t.Helper()
		got, err := client.GetPositionInfo(t.Context(), control)
		if err != nil || got.RelTime != want || got.TrackDuration != 2*time.Minute {
			t.Fatalf("GetPositionInfo = %+v, error=%v, want %v of 2m", got, err, want)
		}
	}
	run(client.SetAVTransportURI(t.Context(), control, round28MediaURL, "demo-a"))
	vp := newRound27Video(t, &round26VideoDecoder{})
	a.attachVideoPlayer(vp, nil, nil, nil, round28MediaURL, "", nil, "", false, false, a.player.loadReqID)
	run(client.Play(t.Context(), control))
	run(client.Pause(t.Context(), control))
	a.seekPlayerTo(10*time.Second, vp.Duration())
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)

	seek(30 * time.Second)
	assertPos(30 * time.Second)
	view.Frame()
	assertPos(30 * time.Second)
	seek(45 * time.Second)
	assertPos(45 * time.Second)
	round23Await(t, work)()
	view.Frame()
	assertPos(45 * time.Second)
	round23Await(t, work)()
	view.Frame()
	assertPos(45 * time.Second)
	if count := a.dlnaPendingSeekCount.Load(); count != 0 {
		t.Fatalf("finished seeks left %d pending", count)
	}
	a.seekPlayerTo(0, vp.Duration())
	assertPos(0)

	seek(30 * time.Second)
	a.stopDLNAReceiver()
	round23Await(t, work)()
	if count := a.dlnaPendingSeekCount.Load(); count != 0 || a.dlnaPosNano.Load() != 0 {
		t.Fatalf("stale callback left %d seeks pending and %v cached", count, time.Duration(a.dlnaPosNano.Load()))
	}
}

func TestRound29PlayerToastLeavesSeekSliderClickable(t *testing.T) {
	for _, size := range [][2]int{{640, 400}, {720, 480}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			a, control, work := round26Receiver(t)
			client := dlna.NewClient(nil)
			run := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				round23Await(t, work)()
			}
			run(client.SetAVTransportURI(t.Context(), control, round28MediaURL, "demo-a"))
			vp := newRound27Video(t, &round26VideoDecoder{})
			a.attachVideoPlayer(vp, nil, nil, nil, round28MediaURL, "", nil, "", false, false, a.player.loadReqID)
			run(client.Play(t.Context(), control))
			run(client.Pause(t.Context(), control))

			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, size[0], size[1])
			if !view.HasText("已接收投屏：「demo-a」") {
				t.Fatal("received media toast is not visible")
			}
			closeButton, ok := view.AccessByRole(ui.RoleButton, "关闭通知")
			if !ok || closeButton.Bounds.Y >= float32(size[1])/2 {
				t.Fatalf("close button is not in the top toast viewport: %+v", closeButton)
			}
			slider, ok := view.AccessByRole(ui.RoleSlider, "播放进度")
			if !ok {
				t.Fatal("missing seek slider")
			}
			b := slider.Bounds
			view.ClickAt(b.X+b.W/2, b.Y+b.H/2)
			slider, _ = view.AccessByRole(ui.RoleSlider, "播放进度")
			if pos := a.currentPlayerPosition(); pos != time.Minute || !slider.Focused {
				t.Fatalf("midpoint click landed at %v, focused=%t", pos, slider.Focused)
			}
			view.Key(0, ui.KeyHome)
			info, err := client.GetPositionInfo(t.Context(), control)
			if err != nil || info.RelTime != 0 || info.TrackDuration != 2*time.Minute {
				t.Fatalf("Home reported %+v, error=%v", info, err)
			}
		})
	}
}

func round29PNG(t *testing.T) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestRound29AggregateSearchReuses257RemoteLogos(t *testing.T) {
	const total = 257
	var hits [total]atomic.Int32
	logo := round29PNG(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/demo-a/"))
		if err != nil || i < 0 || i >= len(hits) {
			http.NotFound(w, r)
			return
		}
		hits[i].Add(1)
		_, _ = w.Write(logo)
	}))
	t.Cleanup(server.Close)
	work := make(chan func(), total)
	a := &app{enableAutoProbes: true, globalSearchQuery: "demo-a", httpClient: server.Client(),
		dispatchFn: func(fn func()) { work <- fn }}
	for j := range 5 {
		a.configs = append(a.configs, &model.Config{ID: fmt.Sprintf("demo-b-%d", j), Type: model.ConfigTypeRemote})
	}
	for i := range total {
		logoURL := fmt.Sprintf("%s/demo-a/%d", server.URL, i)
		channel := model.Channel{model.KeyName: fmt.Sprintf("demo-a-%d", i), model.KeyURL: logoURL, model.KeyTvgLogo: logoURL}
		channel.EnsureKey()
		cfg := a.configs[i%len(a.configs)]
		cfg.Channels = append(cfg.Channels, channel)
	}
	view := ui.NewTester(a.renderSearchPage, 720, 480)
	// Round 58 caps every search strip at 20 cards initially to avoid eager
	// 60×N probe storms; the reuse invariant spans all 257 hits, so show them
	// all here. (The +20 paging itself is covered by the Round 16 pagination test.)
	view.Frame()
	a.searchStripLimit = make(map[string]int, len(a.configs))
	for _, cfg := range a.configs {
		a.searchStripLimit[cfg.ID] = total
	}
	view.Frame()
	for range total {
		round23Await(t, work)()
	}
	for range 2 {
		view.Frame()
		a.remoteLogoMu.Lock()
		cached, inFlight := len(a.remoteLogoBitmaps), len(a.remoteLogoInFlight)
		a.remoteLogoMu.Unlock()
		if cached != total || inFlight != 0 {
			t.Fatalf("rebuild has %d cached and %d pending logos", cached, inFlight)
		}
		for i := range hits {
			if got := hits[i].Load(); got != 1 {
				t.Errorf("logo %d was requested %d times", i, got)
			}
		}
	}
}

func TestRound29RemoteLogoLRUEvictsOneEntryAndClearsRecency(t *testing.T) {
	logo := round29PNG(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(logo)
	}))
	t.Cleanup(server.Close)
	work := make(chan func(), 1)
	a := &app{httpClient: server.Client(), dispatchFn: func(fn func()) { work <- fn }}
	logoURL := func(i int) string { return fmt.Sprintf("%s/demo-a/%d", server.URL, i) }
	fetch := func(i int) {
		t.Helper()
		if a.getRemoteLogoBitmap(nil, nil, logoURL(i)) != nil {
			t.Fatalf("logo %d unexpectedly cached", i)
		}
		round23Await(t, work)()
	}
	for i := range maxRemoteLogoCache {
		fetch(i)
	}
	if a.getRemoteLogoBitmap(nil, nil, logoURL(0)) == nil {
		t.Fatal("first cached logo is missing")
	}
	fetch(maxRemoteLogoCache)
	a.remoteLogoMu.Lock()
	cached, tracked := len(a.remoteLogoBitmaps), len(a.remoteLogoLastUsed)
	var evicted []string
	for i := range maxRemoteLogoCache + 1 {
		if a.remoteLogoBitmaps["|nosys|"+logoURL(i)] == nil {
			evicted = append(evicted, logoURL(i))
		}
	}
	a.remoteLogoMu.Unlock()
	if cached != maxRemoteLogoCache || tracked != cached || len(evicted) != 1 || evicted[0] != logoURL(1) {
		t.Fatalf("cached=%d, tracked=%d, evicted count=%d", cached, tracked, len(evicted))
	}

	view := ui.NewTester(a.renderAPTVSettingsCache, 720, 480)
	if err := view.Click("清除台标缓存"); err != nil {
		t.Fatal(err)
	}
	a.remoteLogoMu.Lock()
	defer a.remoteLogoMu.Unlock()
	if len(a.remoteLogoBitmaps) != 0 || len(a.remoteLogoLastUsed) != 0 || a.remoteLogoAccessSeq != 0 {
		t.Fatal("clearing logo caches retained LRU entries")
	}
}

func TestRound29M3UExportResolvesSeededStalkerRoutesWithOwnerProxy(t *testing.T) {
	const portal = "http://demo-a/portal.php"
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		mac, _ := r.Cookie("mac")
		if r.URL.Host != "demo-a" || q.Get("action") != "create_link" || q.Get("token") != "demo-a" ||
			r.Header.Get("Authorization") != "Bearer demo-a" || r.Header.Get("X-Sample") != "sample-header" ||
			r.UserAgent() != "sample-header" || mac == nil || mac.Value != "DEMO%3AB" {
			t.Errorf("unexpected Stalker request: %s %v", r.URL, r.Header)
		}
		cmd := q.Get("cmd")
		if r.Header.Get("X-Route") != cmd {
			t.Errorf("command %q got headers for %q", cmd, r.Header.Get("X-Route"))
		}
		fmt.Fprintf(w, `{"js":{"cmd":"ffmpeg http://127.0.0.1/%s"}}`, cmd)
	}))
	t.Cleanup(proxy.Close)
	cp := &model.Config{ID: "demo-a", Type: model.ConfigTypeStalker, RemoteURL: portal, Password: "demo-b",
		ProxyID: "demo-b", Headers: map[string]string{"X-Sample": "sample-header", "User-Agent": "sample-header"},
		MetaData: map[string]string{"endpoint": portal, "token": "demo-a"}}
	host, port, err := net.SplitHostPort(proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	a := &app{configs: []*model.Config{cp}, userProxies: []model.UserProxy{
		{ID: "demo-b", Type: "HTTP", Host: host, Port: port},
	}}
	channel := model.Channel{model.KeyName: "demo-a", model.KeyStalkerCmd: "demo-a",
		model.KeyHTTPHeader: "X-Route: demo-a\nCookie: " + "demo-a=" + "sample-header", model.KeyHTTPReferrer: portal}
	channel.SetSubChannels([]model.Channel{{model.KeyStalkerCmd: "demo-b", model.KeyHTTPHeader: "X-Route: demo-b"}})
	meta := &model.PlaylistResult{URLTvgs: []string{"http://127.0.0.1/demo-a.xml"}}
	content, exported, skipped, err := a.buildExportM3U(t.Context(), nil, []model.Channel{channel}, []string{cp.ID}, meta)
	if err != nil || exported != 2 || skipped != 0 || calls.Load() != 2 {
		t.Fatalf("exported=%d skipped=%d requests=%d error=%v\n%s", exported, skipped, calls.Load(), err, content)
	}
	parsed, err := m3u.ParseString(content)
	if err != nil || len(parsed.Channels) != 1 || parsed.Channels[0].URL() != round28MediaURL ||
		parsed.Channels[0].SubChannelCount() != 1 || parsed.Channels[0].SubChannels()[0].URL() != "http://127.0.0.1/demo-b" ||
		len(parsed.URLTvgs) != 1 {
		t.Fatalf("Stalker export missed content or metadata: %s (%v)", content, err)
	}
	for _, private := range []string{portal, "sample-header", "mac=", "stalker-", "Bearer"} {
		if strings.Contains(content, private) {
			t.Errorf("export contains portal credential %q: %s", private, content)
		}
	}
	if channel.URL() != "" || channel.SubChannels()[0].URL() != "" || channel[model.KeyHTTPReferrer] != portal {
		t.Fatal("export modified source channels")
	}
}

func TestRound29FavoritesExportReusesStalkerHandshakeAndReportsSkipped(t *testing.T) {
	var handshakes, links atomic.Int32
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch q := r.URL.Query(); q.Get("action") {
		case "handshake":
			handshakes.Add(1)
			_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
		case "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
		case "create_link":
			links.Add(1)
			if q.Get("cmd") == "demo-b" {
				_, _ = io.WriteString(w, `{"js":{"cmd":""}}`)
			} else {
				_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg http://127.0.0.1/demo-a"}}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(portal.Close)
	cfg := &model.Config{Type: model.ConfigTypeStalker, RemoteURL: portal.URL + "/portal.php", Password: "demo-b"}
	channel := func(cmd string) model.Channel {
		return source.SnapshotChannelWithSource(model.Channel{model.KeyName: cmd, model.KeyStalkerCmd: cmd}, cfg)
	}
	a := &app{httpClient: portal.Client()}
	chs := []model.Channel{channel("demo-a"), channel("demo-b"), channel("demo-a")}
	content, exported, skipped, err := a.buildExportM3U(t.Context(), nil, chs, nil, nil)
	if err != nil || exported != 2 || skipped != 1 || handshakes.Load() != 1 || links.Load() != 3 {
		t.Fatalf("exported=%d skipped=%d, handshakes=%d links=%d, err=%v", exported, skipped, handshakes.Load(), links.Load(), err)
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "demo-a.m3u")
	a.writeM3UExport(out, content, exported, skipped, err)
	data, err := os.ReadFile(out)
	if err != nil || string(data) != content || a.pendingToasts[0].Type != "info" ||
		!strings.Contains(a.pendingToasts[0].Title, "已导出 2 个频道") || !strings.Contains(a.pendingToasts[0].Title, "已跳过 1 个") {
		t.Fatalf("partial export: data=%s error=%v notices=%v", data, err, a.pendingToasts)
	}

	content, exported, skipped, err = a.buildExportM3U(t.Context(), nil, chs[1:2], nil, nil)
	if err == nil || exported != 0 || skipped != 1 {
		t.Fatalf("empty export: exported=%d skipped=%d, error=%v", exported, skipped, err)
	}
	empty := filepath.Join(dir, "demo-b.m3u")
	a.writeM3UExport(empty, content, exported, skipped, err)
	if _, err := os.Stat(empty); !os.IsNotExist(err) || a.pendingToasts[1].Type != "error" {
		t.Fatalf("empty export touched its destination or missed the error toast: %v, %v", err, a.pendingToasts)
	}
}

func TestRound29MediaSubprocessesHonorSystemProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("media subprocess fixtures use a POSIX shell")
	}
	const dump = `
printf '%s\n' "${http_proxy-}" "${HTTP_PROXY-}" "${no_proxy-}" "${NO_PROXY-}" "${ALL_PROXY-}" > "$ROUND29_PROXY_ENV"
`
	dir := t.TempDir()
	dumpPath := filepath.Join(dir, "demo-a.env")
	modelPath := filepath.Join(dir, "demo-a.bin")
	pngPath := filepath.Join(dir, "demo-a.png")
	t.Setenv("ROUND29_PROXY_ENV", dumpPath)
	t.Setenv("ROUND29_PNG", pngPath)
	if err := os.WriteFile(modelPath, []byte("demo-a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pngPath, round29PNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	round27Executable(t, dir, "whisper-cli", "exit 0")
	round27Executable(t, dir, "relay", dump+`
for out do :; done
printf 'ts' > "${out%/*}/seg_00000.ts"
printf '#EXTM3U\n#EXTINF:2,\nseg_00000.ts\n' > "$out"
`)
	round27Executable(t, dir, "ffprobe", dump+`printf '%s' '{"streams":[{"codec_type":"video","width":640,"height":400}]}'`)
	round27Executable(t, dir, "asr", dump)
	round27Executable(t, dir, "captions", dump+`printf 'WEBVTT\n\n00:00:00.000 --> 00:00:01.000\ndemo-a\n\n'`)
	round27Executable(t, dir, "preview", dump+`
for out do :; done
/bin/cp "$ROUND29_PNG" "$out"
`)

	target := func(scheme string) string { return scheme + "://demo-a/demo-a.mp4" }
	const proxyURL = "http://127.0.0.1:8091"
	const socksURL = "socks5://127.0.0.1:8091"
	for _, tc := range []struct {
		name, url, envName, envValue, noProxy string
		disable, loopback, bridge             bool
		wantProxy, httpsProxy                 string
	}{
		{name: "HTTP_PROXY only", url: target("http"), envName: "HTTP_PROXY", envValue: proxyURL, bridge: true},
		{name: "HTTPS_PROXY only", url: target("https"), envName: "HTTPS_PROXY", envValue: proxyURL, bridge: true},
		{name: "shared HTTP and HTTPS proxy", url: target("http"), envName: "HTTP_PROXY", envValue: proxyURL, httpsProxy: proxyURL, wantProxy: proxyURL},
		{name: "ALL_PROXY", url: target("http"), envName: "ALL_PROXY", envValue: proxyURL, wantProxy: proxyURL},
		{name: "NO_PROXY", url: target("http"), envName: "http_proxy", envValue: proxyURL, httpsProxy: proxyURL, noProxy: "demo-a:80", bridge: true},
		{name: "disabled", url: target("http"), envName: "http_proxy", envValue: proxyURL, disable: true},
		{name: "same-origin relay", url: target("http"), envName: "HTTP_PROXY", envValue: proxyURL, loopback: true},
		{name: "SOCKS5 bridge", url: target("http"), envName: "ALL_PROXY", envValue: socksURL, bridge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
				t.Setenv(k, "")
			}
			t.Setenv("HTTPS_PROXY", tc.httpsProxy)
			t.Setenv(tc.envName, tc.envValue)
			t.Setenv("NO_PROXY", tc.noProxy)
			var headers map[string]string
			if tc.loopback {
				headers = map[string]string{"Authorization": "sample-header"}
			}
			for _, site := range []string{"relay", "ffprobe", "asr", "captions", "preview", "scan"} {
				t.Run(site, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					if err := os.Remove(dumpPath); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					bin := filepath.Join(dir, site)
					var err error
					switch site {
					case "relay":
						relay := player.NewRelayServer(false)
						_, err = relay.StartSession(ctx, player.StreamOptions{
							URL: tc.url, Headers: headers, FFmpegPath: bin, ForceTransmux: true,
							DisableSystemProxy: tc.disable, Timeout: time.Second,
						})
						relay.Close()
					case "ffprobe":
						_, err = player.ProbeStreamInfoWithProxyOpts(ctx, bin, tc.url, "", headers, "", tc.disable, false)
					case "asr":
						session := subtitle.NewLiveASRSession(subtitle.LiveASRConfig{
							StreamURL: tc.url, Headers: headers, FFmpegPath: bin, DisableSystemProxy: tc.disable,
							ModelID: modelPath, WhisperBinPath: filepath.Join(dir, "whisper-cli"),
						}, nil)
						err = session.Run(ctx)
					case "captions":
						err = subtitle.StreamEmbeddedSubtitlesWithOptions(ctx, bin, tc.url, "", headers, "", tc.disable, 0, nil)
					case "preview":
						mgr := preview.NewManager(t.TempDir(), bin, 1, time.Second)
						defer mgr.CancelAll()
						results := make(chan preview.ThumbnailResult, 1)
						mgr.RequestThumbnail(ctx, preview.ThumbnailRequest{
							Key: "demo-a", StreamURL: tc.url, Headers: headers, DisableSystemProxy: tc.disable,
						}, func(res preview.ThumbnailResult) { results <- res })
						select {
						case res := <-results:
							err = res.Err
						case <-ctx.Done():
							err = ctx.Err()
						}
					case "scan":
						var results []scan.Result
						results, _, err = scan.Run(ctx, scan.Config{
							Template: strings.TrimSuffix(tc.url, ".mp4") + "(0-0).mp4", Mode: scan.ModeEnhanced, Concurrency: 1, Timeout: time.Second,
							MaxCandidates: 1, FFprobePath: filepath.Join(dir, "ffprobe"),
							Headers: headers, DisableSystemProxy: tc.disable,
						}, nil)
						if err == nil && (len(results) != 1 || !results[0].Reachable) {
							t.Fatalf("scan failed: %+v", results)
						}
					}
					if err != nil {
						t.Fatal(err)
					}
					raw, err := os.ReadFile(dumpPath)
					if err != nil {
						t.Fatal(err)
					}
					lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
					wantProxy := tc.wantProxy
					wantBypass := ""
					if tc.loopback {
						wantBypass = "127.0.0.1,localhost,::1"
					} else if tc.wantProxy != "" || tc.bridge {
						wantBypass = "127.0.0.1,localhost,::1"
					}
					if tc.bridge {
						wantProxy = lines[0]
						if !strings.HasPrefix(wantProxy, "http://127.0.0.1:") {
							t.Fatalf("did not create a local proxy bridge: %q", wantProxy)
						}
						if conn, err := net.DialTimeout("tcp", strings.TrimPrefix(wantProxy, "http://"), time.Second); err == nil {
							_ = conn.Close()
							t.Errorf("proxy bridge still listening after subprocess cleanup")
						}
					}
					if want := fmt.Sprintf("%s\n%s\n%s\n%s\n\n", wantProxy, wantProxy, wantBypass, wantBypass); string(raw) != want {
						t.Errorf("subprocess proxy environment = %q, want %q", raw, want)
					}
				})
			}
		})
	}
}
