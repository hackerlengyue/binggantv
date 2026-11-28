package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/source"
)

func TestRound53ScanCustomUserAgentTrialExportAndSaveConfig(t *testing.T) {
	const requiredUA = "demo-b"
	const manifest = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\ndemo-a.ts\n#EXT-X-ENDLIST\n"
	tsBody := make([]byte, 188*2)
	tsBody[0], tsBody[3] = 0x47, 0x10
	tsBody[188], tsBody[191] = 0x47, 0x10

	var forbiddenHits atomic.Int32
	var allowedHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != requiredUA {
			forbiddenHits.Add(1)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		allowedHits.Add(1)
		switch r.URL.Path {
		case "/demo-a-1.m3u8", "/demo-a-2.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, manifest)
		case "/demo-a.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(tsBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	st := openMemoryStore(t)
	relay := player.NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })

	work := make(chan func(), 128)
	a := newAppWithStore(st)
	a.appCtx = t.Context()
	a.relaySrv = relay
	a.httpClient = origin.Client()
	a.disableVideoOpen = false
	a.enableAutoProbes = true
	a.dispatchFn = func(fn func()) {
		select {
		case work <- fn:
		case <-a.appCtx.Done():
		}
	}
	a.settings.defaultPlayer = "自动 1"
	a.settings.language = "简体中文"
	a.settings.playTimeout = 5
	a.settings.customUserAgent = defaultPlatformUserAgent()
	a.testOpenVideoURL = func(string) (*ui.VideoPlayer, error) {
		return newTestVideoPlayer(t), nil
	}
	t.Cleanup(a.closePlayerSession)
	t.Cleanup(a.stopScanTool)

	// Configure scanner with custom User-Agent "demo-b" (even if global customHTTPHeaders has another UA).
	a.settings.customHTTPHeaders = "User-Agent: demo-a-global"
	a.openScanModal()
	a.scanTemplate = origin.URL + "/demo-a-(1-2).m3u8"
	a.scanCustomUA = requiredUA
	a.scanMode = 0
	a.scanConcurrency = 2
	a.scanTimeout = 5

	scanView := ui.NewTester(a.scanWindowView, 900, 600)
	if err := scanView.Click("开始扫描"); err != nil {
		t.Fatalf("click 开始扫描: %v", err)
	}
	drainDispatchUntil(t, work, 10*time.Second, func() bool {
		return !a.scanRunning && len(a.scanResults) == 2
	})
	for i, r := range a.scanResults {
		if !r.Reachable || r.UserAgent != requiredUA {
			t.Fatalf("scanResults[%d] = %+v, want reachable with UserAgent=%q", i, r, requiredUA)
		}
	}

	// Clear both scanner input and global headers to prove trial play, export, and saved config
	// carry the User-Agent captured on the scan results themselves.
	a.scanCustomUA = ""
	a.settings.customHTTPHeaders = ""

	verifyRelayPlaysHTTP200 := func(label string) {
		t.Helper()
		drainDispatchUntil(t, work, 10*time.Second, func() bool {
			return !a.player.loading
		})
		if a.player.loadErr != "" || a.player.relaySess == nil || a.player.relaySess.LocalURL == "" {
			t.Fatalf("%s failed to start relay: loadErr=%q sess=%+v", label, a.player.loadErr, a.player.relaySess)
		}
		resp, err := http.Get(a.player.relaySess.LocalURL)
		if err != nil {
			t.Fatalf("%s GET relay %s: %v", label, a.player.relaySess.LocalURL, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "#EXTM3U") {
			t.Fatalf("%s relay status=%d body=%q", label, resp.StatusCode, string(body))
		}
		a.closePlayerSession()
	}

	// 1. Trial playback (试播) sends User-Agent: demo-b and receives HTTP 200.
	scanView.Frame()
	if err := scanView.Click("试播"); err != nil {
		t.Fatalf("click 试播: %v, texts=%q", err, scanView.Texts())
	}
	if got := a.activeRouteChannel()[model.KeyHTTPUserAgent]; got != requiredUA {
		t.Fatalf("试播 active channel %s = %q, want %q", model.KeyHTTPUserAgent, got, requiredUA)
	}
	verifyRelayPlaysHTTP200("trial playback (试播)")

	// 2. Exported M3U preserves http-user-agent="demo-b" and plays with HTTP 200 after reimport.
	exportedM3U, ok := a.buildScanExportM3U()
	if !ok || !strings.Contains(exportedM3U, `http-user-agent="demo-b"`) {
		t.Fatalf("buildScanExportM3U ok=%v content=%q", ok, exportedM3U)
	}
	reimported, err := source.ImportLocalBytes("demo-b-reimport", []byte(exportedM3U))
	if err != nil || len(reimported.Channels) != 2 {
		t.Fatalf("ImportLocalBytes(exported) = %+v, %v", reimported, err)
	}
	reimported.ID = "cfg-demo-b-reimport"
	a.configs = append(a.configs, reimported)
	for i, ch := range reimported.Channels {
		if got := ch[model.KeyHTTPUserAgent]; got != requiredUA {
			t.Fatalf("reimported channel[%d] %s = %q, want %q", i, model.KeyHTTPUserAgent, got, requiredUA)
		}
	}
	a.openChannelInPlayerFromConfig(reimported.ID, reimported.Channels[0], reimported.Channels, 0)
	verifyRelayPlaysHTTP200("reimported M3U playback")

	// 3. Save as config (全部添加) persists User-Agent on channels and config Headers and plays with HTTP 200.
	scanView.Frame()
	if err := scanView.Click("全部添加"); err != nil {
		t.Fatalf("click 全部添加: %v, texts=%q", err, scanView.Texts())
	}
	drainDispatchUntil(t, work, 5*time.Second, func() bool {
		return !a.scanModalOpen && len(a.configs) == 2
	})
	reloaded, err := st.ListConfigs()
	if err != nil || len(reloaded) != 1 {
		t.Fatalf("ListConfigs = %+v, %v", reloaded, err)
	}
	saved := reloaded[0]
	if len(saved.Channels) != 2 || saved.Headers["User-Agent"] != requiredUA {
		t.Fatalf("saved scan config channels=%d headers=%v", len(saved.Channels), saved.Headers)
	}
	for i, ch := range saved.Channels {
		if got := ch[model.KeyHTTPUserAgent]; got != requiredUA {
			t.Fatalf("saved channel[%d] %s = %q, want %q", i, model.KeyHTTPUserAgent, got, requiredUA)
		}
	}
	a.openChannelInPlayerFromConfig(saved.ID, saved.Channels[0], saved.Channels, 0)
	verifyRelayPlaysHTTP200("saved scan config playback")

	if forbiddenHits.Load() != 0 || allowedHits.Load() == 0 {
		t.Fatalf("origin hits: allowed=%d forbidden=%d, want >0 allowed and 0 forbidden", allowedHits.Load(), forbiddenHits.Load())
	}
}

func TestRound53ScanDefaultUserAgentDoesNotStampChannelAttribute(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\ndemo-a.ts\n#EXT-X-ENDLIST\n"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, manifest)
	}))
	defer origin.Close()

	st := openMemoryStore(t)
	work := make(chan func(), 32)
	a := newAppWithStore(st)
	a.appCtx = t.Context()
	a.httpClient = origin.Client()
	a.dispatchFn = func(fn func()) { work <- fn }
	a.settings.customUserAgent = defaultPlatformUserAgent()
	t.Cleanup(a.stopScanTool)

	a.openScanModal()
	a.scanTemplate = origin.URL + "/demo-a-(1-1).m3u8"
	a.scanCustomUA = ""
	a.scanMode = 0
	a.scanConcurrency = 1
	a.scanTimeout = 5

	a.startScanTool()
	drainDispatchUntil(t, work, 10*time.Second, func() bool {
		return !a.scanRunning && len(a.scanResults) == 1
	})
	if a.scanResults[0].UserAgent != "" {
		t.Fatalf("default scan unexpectedly recorded UserAgent=%q", a.scanResults[0].UserAgent)
	}
	if ch := a.scanResultChannel(a.scanResults[0]); ch[model.KeyHTTPUserAgent] != "" {
		t.Fatalf("default scan trial channel unexpectedly set http-user-agent=%q", ch[model.KeyHTTPUserAgent])
	}
	if exported, ok := a.buildScanExportM3U(); !ok || strings.Contains(exported, "http-user-agent=") {
		t.Fatalf("default scan export unexpectedly stamped http-user-agent: ok=%v content=%q", ok, exported)
	}
	a.saveScanResultsAsConfig(0, "全部")
	drainDispatchUntil(t, work, 5*time.Second, func() bool {
		return len(a.configs) == 1
	})
	if len(a.configs[0].Headers) != 0 || a.configs[0].Channels[0][model.KeyHTTPUserAgent] != "" {
		t.Fatalf("default saved scan config unexpectedly stamped UA: headers=%v ch=%+v", a.configs[0].Headers, a.configs[0].Channels[0])
	}
}
