package source

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"kankan/internal/model"
)

func TestRound36URLOnlyXtreamSnapshotPolicy(t *testing.T) {
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/live/demo-a/demo-b/101.ts"}
	for _, tc := range []struct {
		typ      model.ConfigType
		detached bool
	}{
		{model.ConfigTypeMerge, true},
		{model.ConfigTypeStalker, true},
		{model.ConfigTypeRemote, false},
		{model.ConfigTypeLocal, false},
		{model.ConfigTypeBlank, false},
	} {
		t.Run(string(tc.typ), func(t *testing.T) {
			cfg := &model.Config{Type: tc.typ, Headers: map[string]string{"X-Demo": "sample-header"}, ProxyID: "demo-b"}
			wantHeader, wantProxy, wantDirect := "X-Demo: sample-header", cfg.ProxyID, "1"
			if tc.detached {
				wantHeader, wantProxy, wantDirect = "", "", ""
			}
			if got := IsDetachedSourceSnapshot(cfg, ch); got != tc.detached {
				t.Fatalf("detached = %t, want %t", got, tc.detached)
			}
			entry := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.ts"}
			entry.SetSubChannels([]model.Channel{ch})
			route := SnapshotChannelWithSource(entry, cfg).SubChannels()[0]
			if route.URL() != ch.URL() || route[model.KeyHTTPHeader] != wantHeader || route[model.KeySourceProxyID] != wantProxy {
				t.Fatalf("snapshot route = %v", route)
			}
			cfg.SetDirectProxy(true)
			route = SnapshotChannelWithSource(ch, cfg)
			if route[model.KeySourceDirectProxy] != wantDirect {
				t.Fatalf("snapshot Direct = %q, want %q", route[model.KeySourceDirectProxy], wantDirect)
			}
		})
	}
}

func TestRound36DetectXtreamStreamID(t *testing.T) {
	for _, suffix := range []string{"101", "101.ts?demo-a=demo-b", "%31%30%31.m3u8"} {
		det := DetectURL("http://127.0.0.1/demo-a/live/demo%2Fa/demo%3Fb/" + suffix)
		if det.Kind != URLKindXtreamChannel || det.StreamID != "101" || det.Username != "demo/a" ||
			det.Password != "demo?b" || det.ServerURL != "http://127.0.0.1/demo-a" {
			t.Errorf("DetectURL for %q = %+v", suffix, det)
		}
	}
}

func TestRound36SystemProxyTransportKey(t *testing.T) {
	const loopback = "http://127.0.0.1/demo-a.xml"
	for _, name := range proxyEnvNames {
		t.Setenv(name, "")
	}
	original := nativeSystemProxy
	t.Cleanup(func() { nativeSystemProxy = original })
	httpPort, httpsPort := "8080", "8081"
	nativeSystemProxy = func(req *http.Request) (*url.URL, error) {
		switch req.URL.String() {
		case httpProxyProbe:
			return url.Parse("http://127.0.0.1:" + httpPort)
		case httpsProxyProbe:
			return url.Parse("http://127.0.0.1:" + httpsPort)
		default:
			return nil, nil
		}
	}
	base := SystemProxyTransportKey(loopback)
	if !strings.HasPrefix(base, "sysproxy:") || SystemProxyTransportKey(loopback) != base ||
		EffectiveSystemProxyForURL(loopback) != "" {
		t.Fatalf("unexpected key for the bypassed first hop = %q", base)
	}
	httpPort = "8082"
	next := SystemProxyTransportKey(loopback)
	if next == base {
		t.Fatal("native HTTP proxy change reused the cache key")
	}
	httpsPort = "8083"
	if SystemProxyTransportKey(loopback) == next {
		t.Fatal("native HTTPS proxy change reused the cache key")
	}

	for _, name := range proxyEnvNames {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "http://127.0.0.1:8084")
			first := SystemProxyTransportKey(loopback)
			t.Setenv(name, "http://127.0.0.1:8085")
			if got := SystemProxyTransportKey(loopback); got == first {
				t.Errorf("%s change kept the bypassed URL's key at %q", name, got)
			}
		})
	}
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8084")
	t.Setenv("NO_PROXY", "demo-a.test")
	if SystemProxyTransportKey("http://demo-a.test/demo-a.xml") != SystemProxyTransportKey(loopback) ||
		SystemProxyTransportKey("http://demo-b.test/demo-a.xml") == SystemProxyTransportKey(loopback) {
		t.Fatal("transport key did not include the effective first-hop proxy")
	}
}
