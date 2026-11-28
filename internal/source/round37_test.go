package source

import (
	"net/http"
	"net/url"
	"testing"

	"kankan/internal/model"
)

func TestRound37SnapshotCatchupOnlyInheritsApplicableDefaults(t *testing.T) {
	const template = "?utc={utc}"
	const live = "http://127.0.0.1/demo-a.ts"
	detached := model.Channel{model.KeyURL: "http://127.0.0.1/live/demo-a/demo-b/101.ts"}
	for _, tc := range []struct {
		mode, ownTemplate, wantMode, wantTemplate string
	}{
		{wantMode: "append", wantTemplate: template},
		{mode: "default", wantMode: "default", wantTemplate: template},
		{mode: "append", wantMode: "append", wantTemplate: template},
		{mode: "vod", wantMode: "vod", wantTemplate: template},
		{mode: " Shift ", wantMode: " Shift "},
		{mode: "flussonic", wantMode: "flussonic"},
		{mode: "flussonic-hls", wantMode: "flussonic-hls"},
		{mode: "flussonic-ts", wantMode: "flussonic-ts"},
		{mode: "fs", wantMode: "fs"},
		{mode: "shift", ownTemplate: "?start={utc}", wantMode: "shift", wantTemplate: "?start={utc}"},
	} {
		t.Run(tc.mode+"/"+tc.ownTemplate, func(t *testing.T) {
			primary := model.Channel{model.KeyURL: live, model.KeyCatchup: tc.mode, model.KeyCatchupSource: tc.ownTemplate}
			primary.SetSubChannels([]model.Channel{detached})
			cfg := &model.Config{Type: model.ConfigTypeMerge, Catchup: " append ", CatchupSource: " " + template + " "}
			cp := SnapshotChannelWithSource(primary, cfg)
			if cp[model.KeyCatchup] != tc.wantMode || cp[model.KeyCatchupSource] != tc.wantTemplate {
				t.Fatalf("snapshot catchup rule = %q/%q, want %q/%q", cp[model.KeyCatchup], cp[model.KeyCatchupSource], tc.wantMode, tc.wantTemplate)
			}
			if alt := cp.SubChannels()[0]; alt[model.KeyCatchup] != "" || alt[model.KeyCatchupSource] != "" {
				t.Fatalf("detached alternate inherited catchup: %v", alt)
			}
			if primary[model.KeyCatchup] != tc.mode || primary[model.KeyCatchupSource] != tc.ownTemplate {
				t.Fatalf("snapshot mutated the live route: %v", primary)
			}
		})
	}

	// Materializing a complete config rule must also preserve a template paired
	// with a built-in mode by the playlist itself.
	ch := model.Channel{model.KeyURL: live}
	cfg := &model.Config{Type: model.ConfigTypeRemote, Catchup: "shift", CatchupSource: template}
	cp := SnapshotChannelWithSource(ch, cfg)
	if cp[model.KeyCatchup] != "shift" || cp[model.KeyCatchupSource] != template {
		t.Fatalf("snapshot changed the playlist rule: %v", cp)
	}
}

func TestRound37MergePreservesDifferentCatchupOnSameLiveURL(t *testing.T) {
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.ts"}
	first := &model.Config{ID: "demo-a", Type: model.ConfigTypeRemote, Channels: []model.Channel{ch},
		Catchup: "append", CatchupSource: "?utc={utc}"}
	second := &model.Config{ID: "demo-b", Type: model.ConfigTypeRemote, Channels: []model.Channel{ch},
		Catchup: "append", CatchupSource: "?start={utc}"}
	result, err := BuildMergeResult([]*model.Config{first, second, first})
	if err != nil || len(result.Channels) != 1 {
		t.Fatalf("merge = %+v, error = %v", result, err)
	}
	primary := result.Channels[0]
	subs := primary.SubChannels()
	if primary[model.KeyCatchupSource] != first.CatchupSource || len(subs) != 1 ||
		subs[0][model.KeyCatchupSource] != second.CatchupSource || subs[0].URL() != primary.URL() {
		t.Fatalf("catchup routes collapsed or used the wrong defaults: primary=%v alternate=%v", primary, subs)
	}
}

func TestRound37SystemProxySnapshotAppliesCapturedEnvironment(t *testing.T) {
	for _, name := range proxyEnvNames {
		t.Setenv(name, "")
	}
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8080")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8081")
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:8082")
	t.Setenv("NO_PROXY", "demo-b.test:80")
	snap := CaptureSystemProxySnapshot()
	const initial = "http://127.0.0.1/demo-a.xml"
	key := snap.TransportKey(initial)

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8083")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("NO_PROXY", "*")
	for raw, want := range map[string]string{
		initial:                          "",
		"http://demo-a.test/demo-a.xml":  "http://127.0.0.1:8080",
		"https://demo-a.test/demo-a.xml": "http://127.0.0.1:8081",
		"http://demo-b.test/demo-a.xml":  "",
		"http://demo-b.test:8080/guide":  "http://127.0.0.1:8080",
		"ftp://demo-a.test/demo-a.xml":   "socks5://127.0.0.1:8082",
	} {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := snap.ProxyFunc()(req)
		if got := proxyDecisionKey(proxy, err); got != want {
			t.Errorf("captured proxy for %s = %q, want %q", raw, got, want)
		}
	}
	if key != snap.TransportKey(initial) || key == CaptureSystemProxySnapshot().TransportKey(initial) || !snap.CacheValid(initial) {
		t.Fatal("captured key or cache eligibility changed with the live environment")
	}
}

func TestRound37SystemProxySnapshotDetectsNativeDrift(t *testing.T) {
	for _, name := range proxyEnvNames {
		t.Setenv(name, "")
	}
	const initial = "http://127.0.0.1/demo-a.xml"
	const redirect = "http://demo-a.test/demo-a.xml"
	const first = "http://127.0.0.1:8080"
	const second = "http://127.0.0.1:8081"
	previous := nativeSystemProxy
	t.Cleanup(func() { nativeSystemProxy = previous })
	activeProxy := first
	nativeSystemProxy = func(*http.Request) (*url.URL, error) { return url.Parse(activeProxy) }
	req, err := http.NewRequest(http.MethodGet, redirect, nil)
	if err != nil {
		t.Fatal(err)
	}

	newSnapshot := func() *SystemProxySnapshot {
		snapshot := CaptureSystemProxySnapshot()
		snapshot.TransportKey(initial)
		return snapshot
	}
	stable := newSnapshot()
	if got := proxyDecisionKey(stable.ProxyFunc()(req)); got != first || !stable.CacheValid(initial) {
		t.Fatalf("stable native proxy = %q, cache valid = %t", got, stable.CacheValid(initial))
	}

	transient := newSnapshot()
	activeProxy = second
	if got := proxyDecisionKey(transient.ProxyFunc()(req)); got != second {
		t.Fatalf("native proxy on redirect = %q, want %q", got, second)
	}
	activeProxy = first
	if transient.CacheValid(initial) {
		t.Fatal("cache accepted a response after transient native proxy drift")
	}

	activeProxy = second
	if stable.CacheValid(initial) {
		t.Fatal("cache accepted a response after a native proxy change following the request")
	}
	activeProxy = first
	envChange := newSnapshot()
	t.Setenv("HTTP_PROXY", second)
	if _, err := envChange.ProxyFunc()(req); err == nil || envChange.CacheValid(initial) {
		t.Fatal("native snapshot allowed a newly introduced environment proxy")
	}
}
