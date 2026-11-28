package scan

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kankan/internal/model"
	"kankan/internal/parser/m3u"
)

func TestRound53ScanPreservesCustomUserAgentInResultsAndM3UExport(t *testing.T) {
	const requiredUA = "demo-b"
	const manifest = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\ndemo-a.ts\n#EXT-X-ENDLIST\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != requiredUA {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/demo-a-1.m3u8", "/demo-a-2.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, manifest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	results, phase, err := Run(t.Context(), Config{
		Template:      srv.URL + "/demo-a-(1-2).m3u8",
		Mode:          ModeHTTP,
		Concurrency:   2,
		Timeout:       3 * time.Second,
		MaxCandidates: 10,
		UserAgent:     requiredUA,
		Client:        srv.Client(),
	}, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 2 {
		t.Fatalf("Run = phase=%s len=%d err=%v", phase, len(results), err)
	}
	for i, r := range results {
		if !r.Reachable || r.UserAgent != requiredUA {
			t.Fatalf("result[%d] = %+v, want reachable with UserAgent=%q", i, r, requiredUA)
		}
	}

	channels := ResultsToChannels(results, "扫源结果", 0)
	if len(channels) != 2 {
		t.Fatalf("ResultsToChannels returned %d channels, want 2", len(channels))
	}
	for i, ch := range channels {
		if got := ch[model.KeyHTTPUserAgent]; got != requiredUA {
			t.Fatalf("channel[%d] %s = %q, want %q", i, model.KeyHTTPUserAgent, got, requiredUA)
		}
	}

	exported, count, skipped := m3u.ExportM3UWithStats(&model.PlaylistResult{Channels: channels})
	if count != 2 || skipped != 0 || !strings.Contains(exported, `http-user-agent="demo-b"`) {
		t.Fatalf("ExportM3UWithStats = count=%d skipped=%d content=%q", count, skipped, exported)
	}
	reparsed, err := m3u.ParseBytes([]byte(exported))
	if err != nil || len(reparsed.Channels) != 2 {
		t.Fatalf("ParseBytes(exported) = %+v, %v", reparsed, err)
	}
	for i, ch := range reparsed.Channels {
		if got := ch[model.KeyHTTPUserAgent]; got != requiredUA {
			t.Fatalf("reparsed channel[%d] %s = %q, want %q", i, model.KeyHTTPUserAgent, got, requiredUA)
		}
	}

	// Header-level User-Agent override is also captured on Result.
	hdrResults, phase, err := Run(t.Context(), Config{
		Template:      srv.URL + "/demo-a-(1-1).m3u8",
		Mode:          ModeHTTP,
		Concurrency:   1,
		Timeout:       3 * time.Second,
		MaxCandidates: 10,
		Headers:       map[string]string{"user-agent": requiredUA},
		Client:        srv.Client(),
	}, nil)
	if err != nil || phase != PhaseCompleted || len(hdrResults) != 1 || !hdrResults[0].Reachable || hdrResults[0].UserAgent != requiredUA {
		t.Fatalf("header UA Run = %+v, %s, %v", hdrResults, phase, err)
	}

	// Default scan without custom User-Agent does not stamp http-user-agent onto channels.
	openSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, manifest)
	}))
	defer openSrv.Close()
	defaultResults, phase, err := Run(t.Context(), Config{
		Template:      openSrv.URL + "/demo-a-(1-1).m3u8",
		Mode:          ModeHTTP,
		Concurrency:   1,
		Timeout:       3 * time.Second,
		MaxCandidates: 10,
		Client:        openSrv.Client(),
	}, nil)
	if err != nil || phase != PhaseCompleted || len(defaultResults) != 1 || !defaultResults[0].Reachable || defaultResults[0].UserAgent != "" {
		t.Fatalf("default Run = %+v, %s, %v", defaultResults, phase, err)
	}
	defaultChannels := ResultsToChannels(defaultResults, "扫源结果", 0)
	if len(defaultChannels) != 1 || defaultChannels[0][model.KeyHTTPUserAgent] != "" {
		t.Fatalf("default ResultsToChannels unexpectedly set http-user-agent: %+v", defaultChannels)
	}
}
