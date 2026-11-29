package scan

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRound58RunManagedClientHonorsProxyPolicy pins the fix for a nil Config.Client
// silently bypassing ProxyURL / DisableSystemProxy through http.DefaultClient.
func TestRound58RunManagedClientHonorsProxyPolicy(t *testing.T) {
	for i, badProxy := range []string{"://bad-proxy", "ftp://127.0.0.1:21", "http://127.0.0.1:70000"} {
		t.Run(fmt.Sprintf("invalid-proxy-%d", i), func(t *testing.T) {
			cfg := scanConfig("http://scan-origin.invalid/(1-2)")
			cfg.ProxyURL = badProxy
			var events atomic.Int32
			results, phase, err := Run(t.Context(), cfg, func(Progress) { events.Add(1) })
			if err == nil || !strings.Contains(err.Error(), "invalid scan proxy") || phase != PhaseIdle ||
				len(results) != 0 || events.Load() != 0 {
				t.Fatalf("Run with proxy %q = %v, %v, %v after %d progress events", badProxy, results, phase, err, events.Load())
			}
		})
	}

	// The scan target does not resolve, so every reachable result proves the request
	// went through the configured proxy and never straight to the origin.
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !r.URL.IsAbs() {
			t.Errorf("scan proxy received a relative request URI %q", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1,Live\nhttp://scan-origin.invalid/live.ts\n")
	}))
	defer proxy.Close()
	cfg := scanConfig("http://scan-origin.invalid/(1-3)")
	cfg.ProxyURL = proxy.URL
	results, phase, err := Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 3 || hits.Load() != 3 {
		t.Fatalf("proxied run = %v, %v, %v after %d proxy hits", results, phase, err, hits.Load())
	}
	for i, result := range results {
		if !result.Reachable || result.Error != "" || result.Candidate.Index != i {
			t.Errorf("proxied result %d = %+v", i, result)
		}
	}

	// Transport policy is asserted directly because ProxyFromEnvironment caches the
	// process environment, making an os.Setenv based test unreliable.
	direct, err := newManagedScanHTTPClient(Config{Concurrency: 7, DisableSystemProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	directTransport := direct.Transport.(*http.Transport)
	if directTransport.MaxIdleConnsPerHost != 16 {
		t.Errorf("small scan MaxIdleConnsPerHost = %d, want 16", directTransport.MaxIdleConnsPerHost)
	}
	req, err := http.NewRequest(http.MethodGet, "http://scan-origin.invalid/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	var directProxyURL *url.URL
	if directTransport.Proxy != nil {
		directProxyURL, err = directTransport.Proxy(req)
	}
	if err != nil || directProxyURL != nil {
		t.Errorf("DisableSystemProxy transport proxy = %v, %v", directProxyURL, err)
	}
	wide, err := newManagedScanHTTPClient(Config{Concurrency: 40, ProxyURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatal(err)
	}
	wideTransport := wide.Transport.(*http.Transport)
	if wideTransport.MaxIdleConnsPerHost != 40 {
		t.Errorf("wide scan MaxIdleConnsPerHost = %d, want 40", wideTransport.MaxIdleConnsPerHost)
	}
	if proxyURL, err := wideTransport.Proxy(req); err != nil || proxyURL == nil || proxyURL.String() != "http://127.0.0.1:9" {
		t.Errorf("custom proxy transport proxy = %v, %v", proxyURL, err)
	}
}

// TestRound58ProgressCallbacksRunWithoutStateLock proves progress delivery never holds the
// state mutex: a callback that reads a consistent snapshot must not deadlock.
func TestRound58ProgressCallbacksRunWithoutStateLock(t *testing.T) {
	var sink *progressSink
	var calls atomic.Int32
	sink = newProgressSink(func(p Progress) {
		snapshot, results := sink.snapshot()
		if snapshot.Completed != p.Completed || len(results) != p.Completed {
			t.Errorf("callback saw Completed=%d with %d results for snapshot %+v", snapshot.Completed, len(results), p)
		}
		calls.Add(1)
	})
	sink.progress = Progress{Phase: PhaseRunning, Total: 3}
	sink.results = make([]Result, 0, 3)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 3; i++ {
			sink.record(Result{Candidate: Candidate{Index: i}, Reachable: true})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("progress callback deadlocked on the scan state lock")
	}
	if calls.Load() != 3 {
		t.Fatalf("callback ran %d times, want 3", calls.Load())
	}
	final, results := sink.snapshot()
	if final.Completed != 3 || final.Found != 3 || len(results) != 3 {
		t.Errorf("final sink state = %+v with %d results", final, len(results))
	}
}

// TestRound58RunProgressMonotonicUnderConcurrency asserts serial, forward-only progress
// delivery while many workers complete probes at once.
func TestRound58RunProgressMonotonicUnderConcurrency(t *testing.T) {
	const total = 96
	cfg := scanConfig("http://a.test/(0-95)")
	cfg.Concurrency = 16
	cfg.Client = &http.Client{Transport: r55scanTransport(func(r *http.Request) (*http.Response, error) {
		return r55scanMedia(r), nil
	})}
	var mu sync.Mutex
	var events []Progress
	var active, overlapped atomic.Bool
	results, phase, err := Run(t.Context(), cfg, func(p Progress) {
		if active.Swap(true) {
			overlapped.Store(true)
		}
		defer active.Store(false)
		mu.Lock()
		events = append(events, p)
		mu.Unlock()
	})
	if err != nil || phase != PhaseCompleted || len(results) != total {
		t.Fatalf("run = %d results, %v, %v", len(results), phase, err)
	}
	if overlapped.Load() {
		t.Error("progress callbacks overlapped")
	}
	if len(events) != total+2 {
		t.Fatalf("got %d progress events, want %d", len(events), total+2)
	}
	if events[0] != (Progress{Phase: PhaseRunning, Total: total}) {
		t.Errorf("initial progress = %+v", events[0])
	}
	for i := 1; i <= total; i++ {
		p := events[i]
		if p.Completed != i || p.Found != i || p.Phase != PhaseRunning || p.Total != total || p.Latest == nil {
			t.Fatalf("progress event %d = %+v, want a monotonic running snapshot", i, p)
		}
	}
	if final := events[total+1]; final != (Progress{Phase: PhaseCompleted, Total: total, Completed: total, Found: total}) {
		t.Errorf("final progress = %+v", final)
	}
	for i, result := range results {
		if result.Candidate.Index != i || !result.Reachable {
			t.Errorf("result %d out of order or unreachable: %+v", i, result)
		}
	}
}

// TestRound58RunEnhancedSharesOneProxyBridgeAndUsesFastProbe verifies that every
// candidate of one enhanced scan reaches FFprobe through the same loopback bridge
// (never a per-candidate listener) and that scans request the fast probe window.
func TestRound58RunEnhancedSharesOneProxyBridgeAndUsesFastProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake ffprobe requires a POSIX shell")
	}
	logPath := filepath.Join(t.TempDir(), "probes.log")
	t.Setenv("ROUND58_SCAN_PROBE_LOG", logPath)
	ffprobe := fakeFFprobe(t, `
fast=no
case "$*" in
  *"-probesize 512k -analyzeduration 1000000"*"-i "*)
    fast=yes ;;
esac
printf 'proxy=%s fast=%s\n' "${http_proxy:-none}" "$fast" >> "$ROUND58_SCAN_PROBE_LOG"
printf '%s' '{"streams":[{"codec_type":"video","codec_name":"h264","width":1280,"height":720}]}'
`)
	cfg := scanConfig("http://scan-stream-(1-2).invalid/live.ts")
	cfg.Mode = ModeEnhanced
	cfg.FFprobePath = ffprobe
	cfg.ProxyURL = "socks5://127.0.0.1:9"
	cfg.Concurrency = 2
	results, phase, err := Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 2 {
		t.Fatalf("enhanced proxied run = %v, %v, %v", results, phase, err)
	}
	for i, result := range results {
		if !result.Reachable || result.Meta.DPI != "720P" {
			t.Errorf("enhanced proxied result %d = %+v", i, result)
		}
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d FFprobe invocations, want 2: %q", len(lines), data)
	}
	var sharedProxy string
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.HasPrefix(fields[0], "proxy=") || !strings.HasPrefix(fields[1], "fast=") {
			t.Fatalf("unexpected FFprobe log line %q", line)
		}
		proxyURL := strings.TrimPrefix(fields[0], "proxy=")
		if !strings.HasPrefix(proxyURL, "http://127.0.0.1:") {
			t.Errorf("FFprobe did not receive the shared loopback proxy URL: %q", proxyURL)
		}
		if sharedProxy == "" {
			sharedProxy = proxyURL
		} else if proxyURL != sharedProxy {
			t.Errorf("FFprobe saw per-candidate proxy bridges %q and %q, want one shared bridge", sharedProxy, proxyURL)
		}
		if strings.TrimPrefix(fields[1], "fast=") != "yes" {
			t.Errorf("FFprobe invocation %q is missing the fast probe window before -i", line)
		}
	}
}

func TestRound58SharedScanProxyBridge(t *testing.T) {
	if local, cleanup, err := startSharedScanProxyBridge("://bad-proxy"); err == nil || cleanup != nil || local != "" {
		t.Fatalf("invalid proxy bridge = %q, %v, cleanup %v", local, err, cleanup != nil)
	}
	direct, cleanup, err := startSharedScanProxyBridge("http://127.0.0.1:9")
	if err != nil || direct != "http://127.0.0.1:9" || cleanup == nil {
		t.Fatalf("plain HTTP proxy bridge = %q, %v", direct, err)
	}
	cleanup()
	bridged, cleanup, err := startSharedScanProxyBridge("socks5://127.0.0.1:9")
	if err != nil || !strings.HasPrefix(bridged, "http://127.0.0.1:") || bridged == "socks5://127.0.0.1:9" || cleanup == nil {
		t.Fatalf("SOCKS5 proxy bridge = %q, %v", bridged, err)
	}
	cleanup()
}

func TestRound58MediaProbeArgsFastScanWindow(t *testing.T) {
	args := mediaProbeArgs("http", "https://example.test/live", []string{"-user_agent", "ScanUA"}, false, true)
	probe := slices.Index(args, "-probesize")
	analyze := slices.Index(args, "-analyzeduration")
	input := slices.Index(args, "-i")
	if probe < 0 || analyze != probe+2 || input < 0 {
		t.Fatalf("fast args = %q", args)
	}
	if probe+3 >= len(args) || args[probe+1] != "512k" || args[probe+3] != "1000000" {
		t.Errorf("fast probe window = %q", args)
	}
	if probe > input || analyze > input || input != len(args)-2 || args[input+1] != "https://example.test/live" {
		t.Errorf("fast probe window is not before -i: %q", args)
	}

	legacy := mediaProbeArgs("rtsp", "rtsp://example.test/live", nil, true, false)
	wantLegacy := []string{"-v", "quiet", "-print_format", "json", "-show_streams", "-show_format",
		"-rtsp_transport", "tcp", "-i", "rtsp://example.test/live"}
	if !slices.Equal(legacy, wantLegacy) {
		t.Errorf("standalone probe args = %q, want %q", legacy, wantLegacy)
	}
	if slices.Contains(mediaProbeArgs("http", "http://example.test/live", nil, false, false), "-probesize") {
		t.Error("standalone probe args gained the scan-only fast window")
	}
}

func TestRound58ConfigureScanSubprocess(t *testing.T) {
	configureScanSubprocess(nil) // nil must be a no-op
	if runtime.GOOS == "windows" {
		t.Skip("process-group semantics are POSIX-only")
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 30 & wait")
	configureScanSubprocess(cmd)
	if cmd.WaitDelay != scanSubprocessWaitDelay || cmd.Cancel == nil || cmd.SysProcAttr == nil {
		t.Fatalf("subprocess config = WaitDelay %v, Cancel %v, SysProcAttr %v", cmd.WaitDelay, cmd.Cancel != nil, cmd.SysProcAttr)
	}
	field := reflect.ValueOf(cmd.SysProcAttr).Elem().FieldByName("Setpgid")
	if !field.IsValid() || !field.Bool() {
		t.Fatal("scan subprocess is not placed in its own process group")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Cancel(); err != nil {
		t.Fatalf("Cancel = %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("scan process group survived Cancel")
	}
}
