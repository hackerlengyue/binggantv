package scan

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

func TestExpandTemplate(t *testing.T) {
	tests := []struct {
		template string
		count    int
		first    string
		last     string
	}{
		{"(0-9)", 10, "0", "9"},
		{"(1-20)", 20, "1", "20"},
		{"(00-99)", 100, "00", "99"},
		{"(000-010)", 11, "000", "010"},
		{"(0-f)", 16, "0", "f"},
		{"(0-F)", 16, "0", "F"},
		{"(00-ff)", 256, "00", "ff"},
		{"(0a-1f)", 22, "0a", "1f"},
		{"(0A-0C)", 3, "0A", "0C"},
		{"(a-0f)", 6, "0a", "0f"},
		{"(99999999999999999999-100000000000000000000)", 2, "99999999999999999999", "100000000000000000000"},
	}
	for _, tt := range tests {
		t.Run(tt.template, func(t *testing.T) {
			template := " https://example.test/" + tt.template + ".m3u8 "
			count, err := CountCandidates(template, tt.count)
			if err != nil || count != tt.count {
				t.Fatalf("CountCandidates = %d, %v; want %d", count, err, tt.count)
			}
			got, err := ExpandTemplate(template, tt.count)
			if err != nil || len(got) != tt.count {
				t.Fatalf("got %d candidates, %v; want %d", len(got), err, tt.count)
			}
			if got[0].URL != "https://example.test/"+tt.first+".m3u8" || got[len(got)-1].URL != "https://example.test/"+tt.last+".m3u8" {
				t.Fatalf("unexpected endpoints: %v and %v", got[0], got[len(got)-1])
			}
			for i, candidate := range got {
				if candidate.Index != i || candidate.Name != fmt.Sprintf("扫源 %d", i+1) {
					t.Fatalf("candidate %d = %+v", i, candidate)
				}
			}
		})
	}

	got, err := ExpandTemplate("https://example.test/(09-10)/(b-c)(3-3)", 4)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"09/b3", "09/c3", "10/b3", "10/c3"}
	for i, suffix := range want {
		if got[i].URL != "https://example.test/"+suffix {
			t.Errorf("candidate %d = %s, want suffix %s", i, got[i].URL, suffix)
		}
	}
}

func TestExpansionErrors(t *testing.T) {
	tests := []struct {
		template string
		limit    int
		kind     ExpansionErrorKind
	}{
		{"  ", 10, ExpansionEmptyTemplate},
		{"http://host/index.m3u8", 10, ExpansionMissingRange},
		{"http://host/(1-z)", 10, ExpansionMalformedRange},
		{"http://host/(1-2", 10, ExpansionMalformedRange},
		{"http://host/1-2)", 10, ExpansionMalformedRange},
		{"http://host/((1-2))", 10, ExpansionMalformedRange},
		{"http://host/(1-2-3)", 10, ExpansionMalformedRange},
		{"http://host/(9-0)", 10, ExpansionDescendingRange},
		{"http://host/(f-0)", 100, ExpansionDescendingRange},
		{"http://host/(00-09)/(0-9)", 99, ExpansionTooManyCandidates},
		{"http://host/(0-9999999999999999999999999999)", math.MaxInt, ExpansionTooManyCandidates},
		{"http://host/" + strings.Repeat("(0-9)", 20), math.MaxInt, ExpansionTooManyCandidates},
		{"http://host/(1-2)", 0, ExpansionInvalidMaximumCandidateCount},
		{"http://host/(1-2)", -1, ExpansionInvalidMaximumCandidateCount},
	}
	for _, tt := range tests {
		t.Run(tt.template, func(t *testing.T) {
			candidates, expandErr := ExpandTemplate(tt.template, tt.limit)
			count, countErr := CountCandidates(tt.template, tt.limit)
			if candidates != nil || count != 0 {
				t.Fatalf("invalid template returned %v candidates and count %d", candidates, count)
			}
			for _, err := range []error{expandErr, countErr} {
				var expansionErr *ExpansionError
				if !errors.As(err, &expansionErr) || expansionErr.Kind != tt.kind {
					t.Fatalf("error = %v, want ExpansionError %q", err, tt.kind)
				}
				if tt.kind == ExpansionTooManyCandidates && expansionErr.Limit != tt.limit {
					t.Errorf("reported limit = %d, want %d", expansionErr.Limit, tt.limit)
				}
			}
		})
	}
}

func TestHTTPProbe(t *testing.T) {
	ts := make([]byte, 188*2)
	ts[0], ts[188] = 0x47, 0x47
	tests := []struct {
		name        string
		contentType string
		status      int
		body        string
		wantErr     bool
	}{
		{"HLS", "text/plain", 200, "\xef\xbb\xbf#EXTM3U\n#EXT-X-VERSION:3\n", false},
		{"TS", "text/plain", 206, string(ts), false},
		{"FLV", "text/plain", 200, "FLV\x01\x05", false},
		{"MP4", "text/plain", 200, "\x00\x00\x00\x18ftypisom", false},
		{"WebM", "text/plain", 200, "\x1a\x45\xdf\xa3\x01", false},
		{"video MIME", "video/mp4; charset=utf-8", 200, "sample bytes", false},
		{"audio MIME", "audio/aac", 200, "sample bytes", false},
		{"HLS MIME", "application/vnd.apple.mpegurl", 200, "#EXTM3U\n#EXT-X-VERSION:3\n", false},
		{"mislabeled playlist MIME", "application/x-mpegurl", 200, "sample bytes", true},
		{"M3U subscription", "audio/x-mpegurl", 200, "#EXTM3U\n#EXTINF:-1,News #EXT-X-KEY\nhttps://example.test/news\n", true},
		{"raw MP3", "application/octet-stream", 200, "\xff\xfb\x90\x64", false},
		{"invalid MP3 header", "application/octet-stream", 200, "\xff\xfb\xfc\x64", true},
		{"binary TS MIME", "application/octet-stream", 200, string(ts), false},
		{"JSON with binary MIME", "application/octet-stream", 200, `{"error":"channel offline"}`, true},
		{"arbitrary binary MIME", "application/octet-stream", 200, "\x01\x02\x03", true},
		{"HTML with binary MIME", "application/octet-stream", 200, " \n\xef\xbb\xbf<!DOCTYPE html><html>Access denied</html>", true},
		{"HTML with video MIME", "video/mp4", 200, "<HtMl lang=en>Access denied</HtMl>", true},
		{"HTML MIME", "text/html; charset=utf-8", 200, "<html>Access denied</html>", true},
		{"not found", "video/mp4", 404, "#EXTM3U\n", true},
		{"empty response", "video/mp4", 204, "", true},
		{"plain text", "text/plain", 200, "Gone", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Range") != "bytes=0-65535" || r.Host != "stream.example.test" ||
					r.UserAgent() != "CustomScanAgent" || r.Header.Get("X-Scan-Test") != "present" {
					t.Errorf("unexpected request: method=%s host=%s headers=%v", r.Method, r.Host, r.Header)
				}
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			meta, err := HTTPProbe(t.Context(), server.Client(), server.URL, "fallback", map[string]string{
				"user-agent": "CustomScanAgent", "x-scan-test": "present", "Host": "stream.example.test",
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("probe error = %v, want error = %v", err, tt.wantErr)
			}
			if meta.StatusCode != tt.status || meta.ContentType != tt.contentType || meta.Latency < 0 {
				t.Errorf("unexpected response metadata: %+v", meta)
			}
		})
	}
	t.Run("records positive latency", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(25 * time.Millisecond)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n")
		}))
		defer server.Close()
		meta, err := HTTPProbe(t.Context(), server.Client(), server.URL, "fallback", nil)
		if err != nil {
			t.Fatalf("probe error = %v, want nil", err)
		}
		if meta.Latency <= 0 {
			t.Fatalf("expected positive latency after 25ms server delay, got %v", meta.Latency)
		}
	})
	if err := checkHTTPMedia(iotest.OneByteReader(strings.NewReader("\xef\xbb\xbf<html>error")), "video/mp4"); !errors.Is(err, errUnsupportedContent) {
		t.Errorf("fragmented HTML response returned %v", err)
	}
	if _, err := HTTPProbe(t.Context(), nil, "rtsp://example.test/live", "", nil); err == nil {
		t.Error("HTTP probe accepted an RTSP stream")
	}
}

func TestHTTPProbeStopsOnMediaAndClosesBody(t *testing.T) {
	closed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := HTTPProbe(ctx, nil, server.URL, "", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("response body remained open")
	}

	sample := bytes.NewReader(bytes.Repeat([]byte("-"), maxHTTPProbeBytes+128))
	if err := checkHTTPMedia(sample, "text/plain"); !errors.Is(err, errUnsupportedContent) || sample.Len() != 128 {
		t.Fatalf("unexpected sampling outcome: %v, %d bytes unread", err, sample.Len())
	}
}

// TestMain lets the real command runner invoke this binary with FFprobe's argv.
func TestMain(m *testing.M) {
	output, helper := os.LookupEnv("KANKAN_SCAN_TEST_OUTPUT")
	if !helper {
		os.Exit(m.Run())
	}
	switch os.Getenv("KANKAN_SCAN_TEST_ACTION") {
	case "stall":
		time.Sleep(time.Minute)
	case "fail":
		os.Exit(1)
	}
	if dir := os.Getenv("KANKAN_SCAN_TEST_RECORD"); dir != "" {
		f, err := os.CreateTemp(dir, "args-*")
		if err != nil {
			panic(err)
		}
		if err := json.NewEncoder(f).Encode(os.Args[1:]); err != nil {
			panic(err)
		}
		if err := f.Close(); err != nil {
			panic(err)
		}
	}
	if diagnostic := os.Getenv("KANKAN_SCAN_TEST_STDERR"); diagnostic != "" {
		fmt.Fprintln(os.Stderr, diagnostic)
		os.Exit(1)
	}
	fmt.Print(output)
	os.Exit(0)
}

func fakeFFprobe(t *testing.T, output string) string {
	t.Helper()
	t.Setenv("KANKAN_SCAN_TEST_OUTPUT", output)
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// Each process records its own argv, including header arguments with embedded CRLF.
func recordProbeArgs(t *testing.T) func() [][]string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("KANKAN_SCAN_TEST_RECORD", dir)
	return func() [][]string {
		t.Helper()
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var calls [][]string
		for _, f := range files {
			path := filepath.Join(dir, f.Name())
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var args []string
			if err := json.Unmarshal(data, &args); err != nil {
				t.Fatal(err)
			}
			calls = append(calls, args)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		return calls
	}
}

func TestMediaProbe(t *testing.T) {
	recorded := recordProbeArgs(t)
	readArgs := func() []string {
		t.Helper()
		calls := recorded()
		if len(calls) != 1 {
			t.Fatalf("got %d FFprobe calls, want one", len(calls))
		}
		return calls[0]
	}
	ffprobe := fakeFFprobe(t, `{"streams":[{"codec_type":"video","codec_name":"mjpeg","disposition":{"attached_pic":1}},
{"codec_type":"video","codec_name":"hevc","width":3840,"height":2160,"avg_frame_rate":"0/0","r_frame_rate":"30000/1001"},
{"codec_type":"audio","codec_name":"aac","channel_layout":"5.1","channels":6}]}`)
	if meta, err := MediaProbe(t.Context(), ffprobe, "https://127.0.0.1/live", "ScanAgent", map[string]string{
		"Accept-Language": "en-US",
	}, true); err != nil || meta.Codec != "hevc" || meta.Width != 3840 || meta.Height != 2160 || meta.DPI != "4K" ||
		math.Abs(meta.FPS-30000.0/1001) > 0.0001 || meta.AudioLayout != "5.1" || meta.Latency <= 0 {
		t.Fatalf("media probe = %+v, %v", meta, err)
	}
	base := []string{"-v", "warning", "-print_format", "json", "-show_entries", probeEntries}
	wantHTTP := append(slices.Clone(base), "-user_agent", "ScanAgent", "-headers",
		"Accept: */*\r\nAccept-Language: en-US\r\n", "-protocol_whitelist", probeProtocolWhitelist, "-i", "https://127.0.0.1/live")
	if got := readArgs(); !slices.Equal(got, wantHTTP) {
		t.Errorf("HTTP args = %q, want %q", got, wantHTTP)
	}
	// Custom/origin-scoped headers (such as X-API-Key, X-Route, Referer) MUST be fronted by the local same-origin proxy.
	for _, hdr := range []map[string]string{
		{"Referer": "https://example.test/"},
		{"X-API-Key": "secret-key"},
		{"X-Route": "main", "Host": "origin.example.test"},
	} {
		if _, err := MediaProbe(t.Context(), ffprobe, "https://example.test/live", "ScanAgent", hdr, false); err != nil {
			t.Fatalf("media probe with %v = %v", hdr, err)
		}
		if got := readArgs(); slices.Contains(got, "-headers") || !strings.HasPrefix(got[len(got)-1], "http://127.0.0.1:") {
			t.Errorf("origin-scoped HTTP probe %v was not routed through local same-origin proxy: args=%q", hdr, got)
		}
	}
	if _, err := MediaProbe(t.Context(), ffprobe, "rtsp://example.test/live", "ScanAgent", nil, true); err != nil {
		t.Fatal(err)
	}
	wantRTSP := append(slices.Clone(base), "-rtsp_transport", "tcp", "-protocol_whitelist", probeProtocolWhitelist, "-i", "rtsp://example.test/live")
	if got := readArgs(); !slices.Equal(got, wantRTSP) {
		t.Errorf("RTSP args = %q, want %q", got, wantRTSP)
	}
	if _, err := MediaProbe(t.Context(), ffprobe, "file:///tmp/test.mp4", "", nil, false); err == nil {
		t.Error("media probe accepted a file URL")
	}
	if _, err := MediaProbe(t.Context(), ffprobe, "https://example.test/live", "agent\r\nX-Test: extra", nil, false); err == nil {
		t.Error("media probe accepted a multiline User-Agent")
	}
}

func TestMediaProbeAudioAndErrors(t *testing.T) {
	const streamURL = "rtmps://example.test/live"
	audioProbe := fakeFFprobe(t, `{"streams":[{"codec_type":"audio","codec_name":"aac","channels":2}]}`)
	if meta, err := MediaProbe(t.Context(), audioProbe, streamURL, "", nil, false); err != nil || meta.Codec != "aac" ||
		meta.AudioLayout != "2 channels" || meta.Height != 0 || meta.DPI != "" {
		t.Fatalf("audio probe = %+v, %v", meta, err)
	}
	videoProbe := fakeFFprobe(t, `{"streams":[{"codec_type":"video","codec_name":"h264","height":1080,"avg_frame_rate":"50/1","r_frame_rate":"25/1"}]}`)
	if meta, err := MediaProbe(t.Context(), videoProbe, streamURL, "", nil, false); err != nil || meta.FPS != 50 || meta.DPI != "1080P" {
		t.Fatalf("video probe = %+v, %v", meta, err)
	}
	noMedia := fakeFFprobe(t, `{"streams":[{"codec_type":"subtitle"}]}`)
	if _, err := MediaProbe(t.Context(), noMedia, streamURL, "", nil, false); !errors.Is(err, ErrNoMediaStream) {
		t.Errorf("subtitle-only probe returned %v", err)
	}
	for _, action := range []string{"malformed", "fail"} {
		t.Setenv("KANKAN_SCAN_TEST_ACTION", action)
		if _, err := MediaProbe(t.Context(), fakeFFprobe(t, `{"streams":`), streamURL, "", nil, false); err == nil || errors.Is(err, ErrNoMediaStream) {
			t.Errorf("%s probe returned %v", action, err)
		}
	}
	t.Setenv("KANKAN_SCAN_TEST_ACTION", "stall")
	slow := fakeFFprobe(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := MediaProbe(ctx, slow, streamURL, "", nil, false); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 10*time.Second {
		t.Fatalf("slow probe took %s and returned %v", time.Since(started), err)
	}
}

func scanConfig(template string) Config {
	return Config{Template: template, Mode: ModeHTTP, Concurrency: 3, Timeout: 3 * time.Second, MaxCandidates: 100}
}

func TestRunConcurrentProgress(t *testing.T) {
	var active, peak, started atomic.Int32
	firstWave := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inFlight := active.Add(1)
		defer active.Add(-1)
		for prev := peak.Load(); inFlight > prev && !peak.CompareAndSwap(prev, inFlight); prev = peak.Load() {
		}
		if started.Add(1) == 3 {
			close(firstWave)
		}
		select {
		case <-r.Context().Done():
			return
		case <-firstWave:
		}
		if r.URL.Path == "/4" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4")
	}))
	defer server.Close()
	var events []Progress
	results, phase, err := Run(t.Context(), scanConfig(server.URL+"/(1-9)"), func(p Progress) {
		events = append(events, p)
	})
	if err != nil || phase != PhaseCompleted || len(results) != 9 || peak.Load() != 3 {
		t.Fatalf("run = phase %s, %d results, %d max concurrent requests, error %v", phase, len(results), peak.Load(), err)
	}
	if len(events) != 11 || events[0] != (Progress{Phase: PhaseRunning, Total: 9}) ||
		events[10] != (Progress{Phase: PhaseCompleted, Total: 9, Completed: 9, Found: 8}) {
		t.Fatalf("unexpected progress events: %+v", events)
	}
	found := 0
	for i, p := range events[1:10] {
		if p.Latest == nil || p.Completed != i+1 || p.Total != 9 || p.Phase != PhaseRunning {
			t.Fatalf("unexpected progress update: %+v", p)
		}
		if p.Latest.Reachable {
			found++
		}
		if p.Found != found || results[p.Latest.Candidate.Index] != *p.Latest {
			t.Errorf("inconsistent progress update: %+v (%+v)", p, p.Latest)
		}
	}
	for i, result := range results {
		if result.Candidate.Index != i || result.Reachable != (i != 3) || (result.Error != "") != (i == 3) {
			t.Errorf("unexpected result at index %d: %+v", i, result)
		}
	}
}

func TestRunCancellationPreservesPartialResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var started atomic.Int32
	thirdFound, blockedStarted, blockedDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started.Add(1)
		switch r.URL.Path {
		case "/0":
			select {
			case <-thirdFound:
			case <-r.Context().Done():
				return
			}
		case "/1":
			close(blockedStarted)
			<-r.Context().Done()
			close(blockedDone)
			return
		case "/2":
			select {
			case <-blockedStarted:
			case <-r.Context().Done():
				return
			}
		default:
			<-r.Context().Done()
			return
		}
		fmt.Fprintln(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4")
	}))
	defer server.Close()
	var final Progress
	var completionOrder []int
	results, phase, err := Run(ctx, scanConfig(server.URL+"/(0-99)"), func(p Progress) {
		final = p
		if p.Latest != nil {
			completionOrder = append(completionOrder, p.Latest.Candidate.Index)
			if p.Latest.Candidate.Index == 2 {
				close(thirdFound)
			}
			if p.Found == 2 {
				cancel()
			}
		}
	})
	if err != nil || phase != PhaseCancelled || len(results) != 2 || final != (Progress{Phase: PhaseCancelled, Total: 100, Completed: 2, Found: 2}) {
		t.Fatalf("cancelled run = phase %s, progress %+v, results %+v, error %v", phase, final, results, err)
	}
	if !slices.Equal(completionOrder, []int{2, 0}) || results[0].Candidate.Index != 0 || results[1].Candidate.Index != 2 || started.Load() > 4 {
		t.Fatalf("completion order %v, results %+v, %d requests", completionOrder, results, started.Load())
	}
	select {
	case <-blockedDone:
	case <-time.After(time.Second):
		t.Fatal("active HTTP probe was not cancelled")
	}
}

func TestRunValidatesConfiguration(t *testing.T) {
	base := scanConfig("http://example.test/(1-2)")
	tests := []struct {
		field string
		edit  func(*Config)
	}{
		{"concurrency", func(cfg *Config) { cfg.Concurrency = 0 }},
		{"concurrency", func(cfg *Config) { cfg.Concurrency = 100 }},
		{"timeout", func(cfg *Config) { cfg.Timeout = time.Second - 1 }},
		{"timeout", func(cfg *Config) { cfg.Timeout = 99*time.Second + 1 }},
		{"mode", func(cfg *Config) { cfg.Mode = "unknown" }},
		{"range", func(cfg *Config) { cfg.Template = "http://example.test" }},
		{"http or https", func(cfg *Config) { cfg.Template = "rtsp://example.test/(1-2)" }},
		{"absolute URL", func(cfg *Config) { cfg.Template = "stream/(1-2)" }},
		{"scheme", func(cfg *Config) { cfg.Mode, cfg.Template = ModeEnhanced, "ftp://example.test/(1-2)" }},
	}
	for _, tt := range tests {
		t.Run(tt.field, func(t *testing.T) {
			cfg := base
			tt.edit(&cfg)
			results, phase, err := Run(t.Context(), cfg, func(Progress) { t.Error("invalid configuration emitted progress") })
			if err == nil || !strings.Contains(err.Error(), tt.field) || phase != PhaseIdle || len(results) != 0 {
				t.Errorf("invalid run = %v, %v, %v", results, phase, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	results, phase, err := Run(ctx, base, nil)
	if err != nil || phase != PhaseCancelled || len(results) != 0 {
		t.Errorf("already-cancelled run = %v, %v, %v", results, phase, err)
	}
}

func TestRunEnhancedAndProbeTimeout(t *testing.T) {
	cfg := scanConfig("udp://@239.1.2.(1-2):1234")
	cfg.Mode = ModeEnhanced
	cfg.FFprobePath = fakeFFprobe(t, `{"streams":[{"codec_type":"video","width":1280,"height":720}]}`)
	results, phase, err := Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 2 || !results[0].Reachable || results[1].Meta.DPI != "720P" {
		t.Fatalf("enhanced run = %v, %v, %v", results, phase, err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	cfg = scanConfig(server.URL + "/(1-1)")
	cfg.Timeout = time.Second
	results, phase, err = Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 1 || results[0].Reachable || !strings.Contains(results[0].Error, "deadline exceeded") {
		t.Fatalf("run with probe timeout = %v, %v, %v", results, phase, err)
	}
}

func TestResolutionFiltersAndChannels(t *testing.T) {
	for _, tt := range []struct {
		height int
		want   string
	}{{0, ""}, {576, "SD"}, {720, "720P"}, {1080, "1080P"}, {1440, "1080P"}, {2160, "4K"}, {4320, "4K"}} {
		if got := FormatDPI(3840, tt.height); got != tt.want {
			t.Errorf("FormatDPI(3840, %d) = %q, want %q", tt.height, got, tt.want)
		}
	}
	results := []Result{
		{Candidate: Candidate{Name: "4K", URL: "https://example.test/4k"}, Reachable: true, Meta: ProbeMetadata{Width: 3840, Height: 2160, DPI: "4K"}},
		{Candidate: Candidate{Name: "HD", URL: "https://example.test/hd"}, Reachable: true, Meta: ProbeMetadata{Height: 1080}},
		{Candidate: Candidate{Name: "unknown", URL: "https://example.test/unknown"}, Reachable: true},
		{Candidate: Candidate{Name: "unreachable", URL: "https://example.test/missing"}},
	}
	if got := MinHeightFilter(results, 2160); !slices.Equal(got, results[:1]) {
		t.Errorf("4K filter = %+v", got)
	}
	if got := MinHeightFilter(results, 1080); !slices.Equal(got, results[:2]) {
		t.Errorf("1080P filter = %+v", got)
	}
	if got := MinHeightFilter(results, 0); !slices.Equal(got, results) {
		t.Errorf("zero height filter = %+v", got)
	}
	channels := ResultsToChannels(results, "扫源结果", 1080)
	if len(channels) != 2 {
		t.Fatalf("wanted two channels, got %+v", channels)
	}
	for i, channel := range channels {
		if channel[model.KeyName] != results[i].Candidate.Name || channel[model.KeyURL] != results[i].Candidate.URL || channel.Group() != "扫源结果" {
			t.Errorf("unexpected channel: %+v", channel)
		}
	}
	if channels[0]["dpi"] != "4K" || channels[0]["width"] != "3840" || channels[0]["height"] != "2160" || channels[1]["dpi"] != "1080P" {
		t.Errorf("channels lost resolution metadata: %+v", channels)
	}
	if all := ResultsToChannels(results, "", 0); len(all) != 3 || all[2]["dpi"] != "" {
		t.Errorf("unexpected unfiltered channels: %+v", all)
	}
}

func TestRound56CodexEnhancedScanSupportsRTSPS(t *testing.T) {
	cfg := scanConfig("rtsps://camera.example.test:322/live/(1-1)")
	cfg.Mode = ModeEnhanced
	cfg.RTSPOverTCP = true
	recorded := recordProbeArgs(t)
	cfg.FFprobePath = fakeFFprobe(t, `{"streams":[{"codec_type":"video","codec_name":"h264","width":1920,"height":1080}]}`)
	results, phase, err := Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 1 || !results[0].Reachable || results[0].Meta.DPI != "1080P" {
		t.Fatalf("rtsps enhanced scan = %+v, phase=%v, err=%v", results, phase, err)
	}
	calls := recorded()
	if len(calls) != 1 {
		t.Fatalf("got %d FFprobe calls, want one", len(calls))
	}
	args := calls[0]
	idx := slices.Index(args, "-rtsp_transport")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != "tcp" {
		t.Fatalf("missing RTSP transport in %q", args)
	}
}

func TestRunResolvesHeaderUserAgentOnceForAllCandidates(t *testing.T) {
	const expr = "Scan/RANDOM(16)"
	cfg := Config{
		Template: "http://127.0.0.1/(1-4)", Concurrency: 4, Timeout: 2 * time.Second, MaxCandidates: 4,
		UserAgent: "unused/[]", Headers: map[string]string{" user-agent ": expr},
	}
	check := func(t *testing.T, results []Result, agents []string, phase Phase, err error) {
		t.Helper()
		if err != nil || phase != PhaseCompleted || len(results) != 4 || len(agents) != 4 {
			t.Fatalf("run = %d results, %d agents, %s, %v", len(results), len(agents), phase, err)
		}
		if suffix, ok := strings.CutPrefix(agents[0], "Scan/"); !ok || len(suffix) != 16 ||
			strings.Trim(suffix, "0123456789") != "" {
			t.Fatalf("UA = %q, want resolved decimal suffix", agents[0])
		}
		for i, result := range results {
			if !result.Reachable || result.UserAgent != expr || agents[i] != agents[0] {
				t.Fatalf("result %d = %+v, UA = %q, want reachable with template %q and wire UA %q", i, result, agents[i], expr, agents[0])
			}
		}
	}

	t.Run("HTTP", func(t *testing.T) {
		cfg := cfg
		agents := make(chan string, 4)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			agents <- r.UserAgent()
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:1,\nsegment.ts\n")
		}))
		defer origin.Close()
		cfg.Mode = ModeHTTP
		cfg.Template = origin.URL + "/(1-4)"
		results, phase, err := Run(t.Context(), cfg, nil)
		close(agents)
		var got []string
		for agent := range agents {
			got = append(got, agent)
		}
		check(t, results, got, phase, err)
	})

	t.Run("enhanced", func(t *testing.T) {
		cfg := cfg
		cfg.Mode = ModeEnhanced
		recorded := recordProbeArgs(t)
		cfg.FFprobePath = fakeFFprobe(t, `{"streams":[{"codec_type":"video","codec_name":"h264","width":1280,"height":720}]}`)
		results, phase, err := Run(t.Context(), cfg, nil)
		var agents []string
		for _, args := range recorded() {
			idx := slices.Index(args, "-user_agent")
			if idx < 0 || idx+1 >= len(args) {
				t.Fatalf("missing user agent in %q", args)
			}
			agents = append(agents, args[idx+1])
		}
		check(t, results, agents, phase, err)
	})
}

func TestProbeHLSMarkerAtReadBoundary(t *testing.T) {
	for _, tc := range []struct {
		tail  string
		valid bool
	}{{"UNKNOWN", false}, {"\n#EXTINF:1,", false}, {"\n#EXT-X-ENDLIST", true}, {"", false}} {
		reader := io.MultiReader(strings.NewReader("#EXTM3U"), strings.NewReader(tc.tail))
		err := checkHTTPMedia(reader, "application/octet-stream")
		if (err == nil) != tc.valid {
			t.Errorf("split #EXTM3U%q classification = %v, want valid %v", tc.tail, err, tc.valid)
		}
	}
}

func TestProxyProbeRetryHTTPStatus(t *testing.T) {
	binary := fakeFFprobe(t, "")
	calls := recordProbeArgs(t)
	for _, test := range []struct {
		code  string
		calls int
	}{{"401", 1}, {"403", 1}, {"404", 1}, {"410", 1}, {"416", 2}} {
		t.Setenv("KANKAN_SCAN_TEST_STDERR", "[http] HTTP error "+test.code+" response")
		_, err := MediaProbe(t.Context(), binary, "http://127.0.0.1/playlist", "", nil, false)
		if err == nil || len(calls()) != test.calls {
			t.Fatalf("HTTP %s: want %d calls and a failure", test.code, test.calls)
		}
	}
}

func TestEnhancedProbeSupportsSRTAndMMST(t *testing.T) {
	for _, target := range []string{"srt://example.test:9000", "mmst://example.test/radio"} {
		if got, err := validateStreamURL(target, ModeEnhanced); got == nil || err != nil {
			t.Errorf("enhanced scan of %s: %v", target, err)
		}
		if _, err := validateStreamURL(target, ModeHTTP); err == nil {
			t.Errorf("HTTP scan accepted %s", target)
		}
	}
}

func TestMediaMetadataExcludesAudioCoverArt(t *testing.T) {
	data := []byte(`{"streams":[{"codec_type":"video","codec_name":"mjpeg","width":1920,"height":1080,"disposition":{"attached_pic":1}},{"codec_type":"audio","codec_name":"mp3","channels":2}]}`)
	meta, err := parseMediaMetadata(ProbeMetadata{}, data)
	if err != nil || meta.Codec != "mp3" || meta.DPI != "" || meta.Width != 0 || meta.Height != 0 || meta.AudioLayout != "2 channels" {
		t.Fatalf("audio metadata = %+v, %v", meta, err)
	}
}

func TestHTTPProbeRetriesPartialGzipChecksumBeyond4KiB(t *testing.T) {
	gzipBytes := func(raw []byte) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write(raw); err != nil {
			t.Fatalf("gzip write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}
		return buf.Bytes()
	}

	// Build a >4 KiB comment preamble so netx.DoHTTPProbe's 4 KiB sample peek
	// succeeds without hitting the corrupted gzip trailer, leaving checkHTTPMediaWithRange
	// to encounter gzip.ErrChecksum while scanning for an HLS directive.
	preamble := "#EXTM3U\n" + strings.Repeat("# padding-comment-line-for-gzip-range-retry-regression-test\n", 140)
	fullPlaylist := preamble + "#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nseg0.ts\n"

	badRangeGzip := gzipBytes([]byte(preamble))
	badRangeGzip[len(badRangeGzip)-1] ^= 0xff // damage gzip trailer -> gzip.ErrChecksum
	goodFullGzip := gzipBytes([]byte(fullPlaylist))

	var calls atomic.Int32
	var sawRange, sawNoRange atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Encoding", "gzip")
		if r.Header.Get("Range") != "" {
			sawRange.Store(true)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(badRangeGzip)-1, len(goodFullGzip)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(badRangeGzip)
			return
		}
		sawNoRange.Store(true)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(goodFullGzip)
	}))
	defer srv.Close()

	meta, err := HTTPProbe(t.Context(), srv.Client(), srv.URL+"/live.m3u8", "", nil)
	if err != nil {
		t.Fatalf("HTTPProbe failed instead of retrying without Range on gzip.ErrChecksum: %v", err)
	}
	if meta.StatusCode != http.StatusOK {
		t.Fatalf("StatusCode = %d, want 200 after retry", meta.StatusCode)
	}
	if got := calls.Load(); got != 2 || !sawRange.Load() || !sawNoRange.Load() {
		t.Fatalf("calls=%d sawRange=%v sawNoRange=%v, want 2 calls (Range then no-Range)", got, sawRange.Load(), sawNoRange.Load())
	}

	// Explicit caller Range must not be stripped/retried automatically.
	calls.Store(0)
	if _, err := HTTPProbe(t.Context(), srv.Client(), srv.URL+"/live.m3u8", "", map[string]string{"Range": "bytes=0-65535"}); err == nil {
		t.Fatal("expected explicit Range request with corrupted gzip trailer to fail without retry")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("explicit Range calls = %d, want 1", got)
	}
}

// TestEnhancedRelayedProbeUsesOriginalProxyWithoutBridge pins Wave-7 R2-C6:
// Go HTTP upstream clients receive the original normalized proxy, so a relayed
// probe never inserts the ephemeral FFprobe bridge endpoint into the
// process-global pooled transport cache.
func TestEnhancedRelayedProbeUsesOriginalProxyWithoutBridge(t *testing.T) {
	ffprobe := fakeFFprobe(t, `{"streams":[{"codec_type":"video","width":1280,"height":720}]}`)
	baseline := source.PooledHTTPTransportKeys()
	baselineSet := make(map[string]struct{}, len(baseline))
	for _, key := range baseline {
		baselineSet[key] = struct{}{}
	}
	cfg := scanConfig("http://media.example.test/(1-1)")
	cfg.Mode = ModeEnhanced
	cfg.FFprobePath = ffprobe
	cfg.ProxyURL = "socks5://127.0.0.1:1"
	cfg.Headers = map[string]string{"Authorization": "Bearer fixture"}
	results, phase, err := Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 1 || !results[0].Reachable {
		t.Fatalf("enhanced run = %v, %v, %v", results, phase, err)
	}
	usedProxy := false
	for _, key := range source.PooledHTTPTransportKeys() {
		if _, existed := baselineSet[key]; existed {
			continue
		}
		if strings.Contains(key, "kankan@") {
			t.Fatalf("relayed probe inserted the ephemeral FFprobe bridge: %q", key)
		}
		if strings.Contains(key, "socks5://127.0.0.1:1") {
			usedProxy = true
		}
	}
	if !usedProxy {
		t.Fatalf("relayed probe did not reach the configured proxy; pool = %v", source.PooledHTTPTransportKeys())
	}
}

func TestHTTPProbeMPEGDASH(t *testing.T) {
	const minimalMPD = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" minBufferTime="PT2S"><Period id="0"/></MPD>`
	const fullMPD = "\xef\xbb\xbf  \n<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!-- DASH manifest -->\n<MPD xmlns=\"urn:mpeg:dash:schema:mpd:2011\" profiles=\"urn:mpeg:dash:profile:isoff-live:2011\" type=\"static\">\n  <Period><AdaptationSet mimeType=\"video/mp4\"/></Period>\n</MPD>\n"

	tests := []struct {
		name        string
		contentType string
		body        string
		wantErr     bool
	}{
		{"MPD with dash+xml", "application/dash+xml", minimalMPD, false},
		{"MPD with BOM xml decl and comment", "application/dash+xml; charset=utf-8", fullMPD, false},
		{"MPD with DOCTYPE prolog", "application/dash+xml", `<!DOCTYPE MPD><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"><Period/></MPD>`, false},
		{"MPD with xml decl and DOCTYPE prolog", "application/dash+xml", `<?xml version="1.0" encoding="UTF-8"?><!DOCTYPE MPD SYSTEM "urn:mpeg:dash:schema:mpd:2011"><MPD type="dynamic"/>`, false},
		{"MPD with namespace prefix", "application/dash+xml", `<?xml version="1.0"?><dash:MPD xmlns:dash="urn:mpeg:dash:schema:mpd:2011"><dash:Period/></dash:MPD>`, false},
		{"MPD with unicode namespace prefix", "application/dash+xml", `<?xml version="1.0"?><é:MPD xmlns:é="urn:mpeg:dash:schema:mpd:2011"/>`, false},
		{"MPD with self-closing root", "application/xml", `<MPD/>`, false},
		{"MPD with text/xml", "text/xml", minimalMPD, false},
		{"MPD with octet-stream", "application/octet-stream", fullMPD, false},
		{"MPD with text/html MIME rejected", "text/html", minimalMPD, true},
		{"DOCTYPE MPD without root rejected", "application/dash+xml", `<!DOCTYPE MPD>`, true},
		{"HTML error page with dash+xml rejected", "application/dash+xml", `<!DOCTYPE html><html><body>404 Not Found</body></html>`, true},
		{"HTML after long XML comment with dash+xml rejected", "application/dash+xml", "<!-- " + strings.Repeat("x", 5000) + " --><html><body>Error</body></html>", true},
		{"non-MPD XML with dash+xml rejected", "application/dash+xml", `<?xml version="1.0"?><Error><Code>AccessDenied</Code></Error>`, true},
		{"lowercase mpd rejected", "application/dash+xml", `<?xml version="1.0"?><mpd xmlns="urn:mpeg:dash:schema:mpd:2011"/>`, true},
		{"MPD prefix collision rejected", "application/dash+xml", `<?xml version="1.0"?><MPDError>offline</MPDError>`, true},
		{"MPD inside comment before error XML rejected", "application/dash+xml", `<!-- <MPD/> --><error>offline</error>`, true},
		{"truncated MPD tag rejected", "application/dash+xml", `<?xml version="1.0"?><MPD`, true},
		{"invalid self-closing MPD rejected", "application/dash+xml", `<MPD/bad>`, true},
		{"empty namespace prefix rejected", "application/dash+xml", `<:MPD/>`, true},
		{"double colon QName rejected", "application/dash+xml", `<a:b:MPD/>`, true},
		{"MPD as namespace prefix rejected", "application/dash+xml", `<MPD:error/>`, true},
		{"invalid UTF-8 namespace prefix rejected", "application/dash+xml", "<\x80:MPD/>", true},
		{"plain text with dash+xml rejected", "application/dash+xml", "Not Found", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()

			_, err := HTTPProbe(t.Context(), srv.Client(), srv.URL+"/manifest.mpd", "", nil)
			if (err != nil) != tt.wantErr {
				t.Fatalf("HTTPProbe(%s) err = %v, wantErr = %v", tt.name, err, tt.wantErr)
			}
			// Also verify 1-byte incremental delivery produces the exact same classification.
			incErr := checkHTTPMedia(iotest.OneByteReader(strings.NewReader(tt.body)), tt.contentType)
			if (incErr != nil) != tt.wantErr {
				t.Fatalf("incremental checkHTTPMedia(%s) err = %v, wantErr = %v", tt.name, incErr, tt.wantErr)
			}
		})
	}

	t.Run("Run marks valid DASH reachable and rejects HTML error page", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/dash+xml")
			if r.URL.Path == "/1.mpd" {
				_, _ = io.WriteString(w, fullMPD)
				return
			}
			_, _ = io.WriteString(w, `<html><body>Channel offline</body></html>`)
		}))
		defer srv.Close()

		results, phase, err := Run(t.Context(), scanConfig(srv.URL+"/(1-2).mpd"), nil)
		if err != nil || phase != PhaseCompleted || len(results) != 2 {
			t.Fatalf("Run = %+v, phase=%v, err=%v", results, phase, err)
		}
		if !results[0].Reachable || results[1].Reachable {
			t.Fatalf("results reachability = [%v, %v], want [true, false]", results[0].Reachable, results[1].Reachable)
		}
	})
}
