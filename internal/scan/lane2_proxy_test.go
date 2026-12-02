package scan

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"binggantv/internal/source"
)

const bareProxy = "127.0.0.1:7890"

func TestMediaSubprocessProxyEnvAcceptsBareProxy(t *testing.T) {
	env, cleanup, err := source.MediaSubprocessProxyEnv(nil, "http://192.168.1.50/live.ts", bareProxy, true, false, false)
	if err != nil {
		t.Fatalf("MediaSubprocessProxyEnv: %v", err)
	}
	defer cleanup()
	want := "http_proxy=http://127.0.0.1:7890"
	found := false
	for _, entry := range env {
		if strings.EqualFold(entry, want) {
			found = true
		}
	}
	if !found {
		t.Fatalf("env = %v, want %q", env, want)
	}
}

func TestMediaSubprocessProxyEnvRejectsInvalidProxy(t *testing.T) {
	if _, _, err := source.MediaSubprocessProxyEnv(nil, "http://192.168.1.50/live.ts", "http://127.0.0.1:7890/badpath", true, false, false); err == nil {
		t.Fatal("invalid proxy accepted")
	}
}

func TestProbeMediaAcceptsBareProxy(t *testing.T) {
	ffprobe := fakeFFprobe(t, `{"streams":[{"codec_type":"video","width":1280,"height":720}]}`)
	streamURL, err := url.Parse("http://192.168.1.50/live.ts")
	if err != nil {
		t.Fatal(err)
	}
	meta, err := probeMediaWithProxy(t.Context(), ffprobe, streamURL, "UA", nil, bareProxy, false)
	if err != nil || meta.Height != 720 {
		t.Fatalf("probe = %+v, %v", meta, err)
	}
}

func TestRunEnhancedAcceptsBareProxy(t *testing.T) {
	cfg := scanConfig("http://192.168.1.50/(1-2)")
	cfg.Mode = ModeEnhanced
	cfg.FFprobePath = fakeFFprobe(t, `{"streams":[{"codec_type":"video","width":1280,"height":720}]}`)
	cfg.ProxyURL = bareProxy
	results, phase, err := Run(t.Context(), cfg, nil)
	if err != nil || phase != PhaseCompleted || len(results) != 2 || !results[0].Reachable || results[0].Meta.Height != 720 {
		t.Fatalf("enhanced run = %+v, %v, %v", results, phase, err)
	}
}

func TestRunEnhancedRejectsInvalidProxyUpfront(t *testing.T) {
	cfg := scanConfig("http://192.168.1.50/(1-2)")
	cfg.Mode = ModeEnhanced
	cfg.FFprobePath = fakeFFprobe(t, `{"streams":[{"codec_type":"video","width":1280,"height":720}]}`)
	cfg.ProxyURL = "http://127.0.0.1:7890/badpath"
	results, phase, err := Run(t.Context(), cfg, nil)
	var configErr *ConfigurationError
	if !errors.As(err, &configErr) || configErr.Reason != ConfigurationReasonInvalidProxy {
		t.Fatalf("error = %v, want invalid proxy configuration error", err)
	}
	if phase != PhaseIdle || len(results) != 0 {
		t.Fatalf("run = %d results, phase %s, want PhaseIdle", len(results), phase)
	}
}
