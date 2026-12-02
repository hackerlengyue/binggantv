package scan

// Wave-4 Lane O3: an enhanced scan configured with a proxy must reject templates that
// expand to non-HTTP schemes up front. Before this guard, scan.Run started the shared
// loopback proxy bridge, reported PhaseRunning, and every worker failed with a
// per-candidate ConfigurationError that Run reported as an ordinary unreachable result.

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRunEnhancedRejectsProxyForNonHTTPUpfront(t *testing.T) {
	cases := []struct {
		name     string
		template string
		proxy    string
		scheme   string
	}{
		{"rtsp-http-proxy", "rtsp://127.0.0.1:554/live/(1-2)", "http://127.0.0.1:7890", "rtsp"},
		{"udp-http-proxy", "udp://239.0.0.1:5000/(1-2)", "http://127.0.0.1:7890", "udp"},
		{"rtsp-socks5-proxy", "rtsp://127.0.0.1:554/live/(1-2)", "socks5://127.0.0.1:1080", "rtsp"},
		{"udp-https-proxy", "udp://239.0.0.1:5000/(1-2)", "https://127.0.0.1:8443", "udp"},
		// url.Parse lowercases the scheme, so the guard must reject uppercase input too.
		{"uppercase-rtsp-http-proxy", "RTSP://127.0.0.1:554/live/(1-2)", "http://127.0.0.1:7890", "rtsp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probeCalls := recordProbeArgs(t)
			cfg := scanConfig(tc.template)
			cfg.Mode = ModeEnhanced
			cfg.FFprobePath = fakeFFprobe(t, `{"streams":[{"codec_type":"video","width":1280,"height":720}]}`)
			cfg.ProxyURL = tc.proxy
			var progressCalls atomic.Int32
			results, phase, err := Run(t.Context(), cfg, func(Progress) { progressCalls.Add(1) })

			var configErr *ConfigurationError
			if !errors.As(err, &configErr) || configErr.Reason != ConfigurationReasonInvalidProxy {
				t.Fatalf("error = %v, want invalid proxy configuration error", err)
			}
			wantDetail := "proxy routing is not supported for " + tc.scheme + " scan streams"
			if !strings.Contains(configErr.Detail, wantDetail) {
				t.Fatalf("detail = %q, want it to contain %q", configErr.Detail, wantDetail)
			}
			if results != nil || phase != PhaseIdle {
				t.Fatalf("run = %d results, phase %s, want nil results and PhaseIdle", len(results), phase)
			}
			// PhaseRunning is only delivered by progress.setPhase, which must not run, so a
			// started bridge or worker pool would show up here.
			if got := progressCalls.Load(); got != 0 {
				t.Fatalf("onProgress called %d times, want 0", got)
			}
			// The fake ffprobe records every invocation; none proves no worker probed and no
			// proxy bridge was used to launch a subprocess.
			if calls := probeCalls(); len(calls) != 0 {
				t.Fatalf("ffprobe invoked %d times, want 0", len(calls))
			}
		})
	}
}

func TestRunEnhancedRejectsInvalidProxyBeforeSchemeCheck(t *testing.T) {
	probeCalls := recordProbeArgs(t)
	cfg := scanConfig("rtsp://127.0.0.1:554/live/(1-2)")
	cfg.Mode = ModeEnhanced
	cfg.FFprobePath = fakeFFprobe(t, `{"streams":[{"codec_type":"video","width":1280,"height":720}]}`)
	// A malformed proxy must be reported as such even though the template scheme is also
	// unsupported, matching startSharedScanProxyBridge's validation order.
	cfg.ProxyURL = "http://127.0.0.1:7890/badpath"
	var progressCalls atomic.Int32
	results, phase, err := Run(t.Context(), cfg, func(Progress) { progressCalls.Add(1) })

	var configErr *ConfigurationError
	if !errors.As(err, &configErr) || configErr.Reason != ConfigurationReasonInvalidProxy {
		t.Fatalf("error = %v, want invalid proxy configuration error", err)
	}
	if !strings.Contains(configErr.Detail, "invalid scan proxy") {
		t.Fatalf("detail = %q, want the invalid proxy address reported", configErr.Detail)
	}
	if strings.Contains(configErr.Detail, "proxy routing is not supported") {
		t.Fatalf("detail = %q, want the invalid proxy address reported before the scheme", configErr.Detail)
	}
	if results != nil || phase != PhaseIdle {
		t.Fatalf("run = %d results, phase %s, want nil results and PhaseIdle", len(results), phase)
	}
	if got := progressCalls.Load(); got != 0 {
		t.Fatalf("onProgress called %d times, want 0", got)
	}
	if calls := probeCalls(); len(calls) != 0 {
		t.Fatalf("ffprobe invoked %d times, want 0", len(calls))
	}
}

func TestRunEnhancedProxyStillAllowsHTTPTemplates(t *testing.T) {
	// The guard must stay narrow: an HTTPS proxy starts the shared loopback bridge for an
	// HTTP template, and every candidate still probes.
	probeCalls := recordProbeArgs(t)
	cfg := scanConfig("http://192.168.1.50/(1-2)")
	cfg.Mode = ModeEnhanced
	cfg.FFprobePath = fakeFFprobe(t, `{"streams":[{"codec_type":"video","width":1280,"height":720}]}`)
	cfg.ProxyURL = "https://127.0.0.1:8443"
	results, phase, err := Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 2 || !results[0].Reachable || results[0].Meta.Height != 720 {
		t.Fatalf("enhanced run = %+v, %v, %v", results, phase, err)
	}
	if calls := probeCalls(); len(calls) != 2 {
		t.Fatalf("ffprobe invoked %d times, want 2", len(calls))
	}
}
