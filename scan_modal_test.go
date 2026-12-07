package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/scan"
)

func laneCDispatchQueue(a *app) <-chan func() {
	jobs := make(chan func(), 16)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	return jobs
}

func TestLaneCScanPreservesUserAgentTemplate(t *testing.T) {
	const expr = "Scan/RANDOM(16)"
	for _, origin := range []string{"modal", "global setting", "global header"} {
		t.Run(origin, func(t *testing.T) { testScanModalUserAgentTemplate(t, origin, expr) })
	}
}

func testScanModalUserAgentTemplate(t *testing.T, origin, expr string) {
	t.Helper()
	agents := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents <- r.UserAgent()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nsegment.ts\n")
	}))
	defer server.Close()
	a := newApp()
	switch origin {
	case "modal":
		a.scanCustomUA = expr
		a.settings.customHTTPHeaders = "User-Agent: Ignored"
	case "global setting":
		a.settings.customUserAgent = expr
	case "global header":
		a.settings.customUserAgent = "Ignored"
		a.settings.customHTTPHeaders = "User-Agent: " + expr
	}
	a.settings.useSystemHTTPProxy = false
	a.scanTemplate = server.URL + "/(1-2)"
	jobs := laneCDispatchQueue(a)
	a.startScanTool()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for a.snapshotScanState().running {
		select {
		case fn := <-jobs:
			fn()
		case <-deadline.C:
			t.Fatal("scan did not complete")
		}
	}
	snap := a.snapshotScanState()
	if snap.err != "" || len(snap.results) != 2 || len(agents) != 2 {
		t.Fatalf("scan results: %+v, %d HTTP requests", snap, len(agents))
	}
	first, second := <-agents, <-agents
	suffix, ok := strings.CutPrefix(first, "Scan/")
	if !ok || len(suffix) != 16 || strings.Trim(suffix, "0123456789") != "" || first != second {
		t.Errorf("expected one resolved wire UA for this scan, got %q and %q", first, second)
	}
	for _, result := range snap.results {
		if result.UserAgent != expr || a.scanResultChannel(result)[model.KeyHTTPUserAgent] != expr {
			t.Errorf("scan result and saved channel should keep the template, got %+v", result)
		}
	}
}

func TestScanRejectedStartPreservesResultsAndRunUserAgent(t *testing.T) {
	a := newApp()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nsegment.ts\n")
	}))
	defer server.Close()
	a.scanTemplate, a.scanCustomUA = server.URL+"/(1-2)", "Original-UA"
	jobs := laneCDispatchQueue(a)
	a.startScanTool()
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return !a.snapshotScanState().running })
	before := a.snapshotScanState()
	if len(before.results) != 2 {
		t.Fatalf("scan did not find both hits: %+v", before)
	}
	a.scanCustomUA = "Edited-UA"
	a.scanTemplate = "invalid"
	a.startScanTool()
	after := a.snapshotScanState()
	if after.err == "" || len(after.results) != 2 || after.total != before.total {
		t.Fatalf("rejected template changed prior results: %+v", after)
	}
	a.scanTemplate = server.URL + "/(1-2)"
	a.httpClient = server.Client() // Route validation still runs with an injected client.
	a.settings.useCustomProxy, a.settings.customProxyType, a.settings.customProxyAddr = true, "HTTP", "invalid address"
	a.startScanTool()
	after = a.snapshotScanState()
	if after.running || after.err == "" || len(after.results) != 2 || after.total != before.total {
		t.Fatalf("rejected proxy changed prior results: %+v", after)
	}
	result := after.results[0]
	result.UserAgent = "" // Exercise results whose probe did not supply a UA.
	if got := a.scanResultChannel(result)[model.KeyHTTPUserAgent]; got != "Original-UA" {
		t.Fatalf("scan result changed after input edit: %q", got)
	}
}

// TestScanRetainedWindowProjectsScanState mounts the retained Scanner window and
// checks that progress counters, the result list, and the running controls
// follow the canonical scanner state through changeScan publication.
func TestScanRetainedWindowProjectsScanState(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.scanTemplate = "http://scan.example/ch(1-2).m3u8"
	tt := newUITester(t, a.scanWindowView, 900, 600)
	if !tt.HasText("开始扫描") {
		t.Fatalf("start button missing, texts=%q", tt.Texts())
	}
	if !tt.HasText("将展开 2 个候选地址") {
		t.Fatalf("candidate hint missing, texts=%q", tt.Texts())
	}

	scanStateMu.Lock()
	a.scanRunning = true
	a.scanPhase = scan.PhaseRunning
	a.scanTotal = 2
	a.scanCompleted = 2
	a.scanFound = 1
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 7, Name: "测试频道", URL: "http://scan.example/ch1.m3u8"},
		Reachable: true,
		Meta: scan.ProbeMetadata{
			Codec:       "h264",
			Width:       1920,
			Height:      1080,
			DPI:         "1080P",
			FPS:         30,
			Latency:     1200 * time.Millisecond,
			AudioLayout: "aac",
		},
	}}
	scanStateMu.Unlock()
	a.publishUI(changeScan)
	tt.Frame()
	for _, want := range []string{"停止扫描", "测试频道", "进度 2 / 2", "发现可用 1 条"} {
		if !tt.HasText(want) {
			t.Fatalf("%q missing after scan publication, texts=%q", want, tt.Texts())
		}
	}
}

// TestScanRetainedModalFollowsOpenFlag mounts the fallback scanner modal inside a
// mountWindowUI main-window mount and checks that closeScanModal state projects
// through the modal's open signal.
func TestScanRetainedModalFollowsOpenFlag(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.scanModalOpen = true
	a.scanTemplate = "http://scan.example/ch(1-2).m3u8"
	tt := newUITester(t, a.mountWindowUI(windowMain, a.mountScanModal), 1080, 720)
	if !tt.HasText("扫源工具") {
		t.Fatalf("scan modal header missing, texts=%q", tt.Texts())
	}
	if !tt.HasText("开始扫描") {
		t.Fatalf("scan modal body missing, texts=%q", tt.Texts())
	}

	a.scanModalOpen = false
	a.publishUI(changeScan)
	tt.Frame()
	if a.scanModalOpen {
		t.Fatal("programmatic close did not clear scanModalOpen")
	}
	tt.Advance(600 * time.Millisecond)
	if tt.HasText("开始扫描") {
		t.Fatalf("scan modal content stayed mounted after close, texts=%q", tt.Texts())
	}
}
