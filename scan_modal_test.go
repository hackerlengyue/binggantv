package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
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
