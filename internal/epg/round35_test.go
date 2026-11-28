package epg

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

const round35Guide = `<tv>
<channel id="demo-a"><display-name>demo-a</display-name></channel>
<programme channel="demo-a" start="20261128100000 +0000" stop="20261128110000 +0000"><title>demo-b</title></programme>
</tv>`

func TestRound35SourcePriorityMarksConfigOwnership(t *testing.T) {
	const base = "http://127.0.0.1"
	cfg := &model.Config{Type: model.ConfigTypeMerge, EPGURL: base + "/demo-a.xml", URLTvgs: []string{base + "/demo-b.xml"}}
	ch := model.Channel{model.KeyXtreamServer: base + "/demo-a", model.KeyXtreamUser: "demo-a", model.KeyXtreamPass: "demo-b"}
	defaultURL, backupURL := base+"/demo-c.xml", base+"/demo-d.xml"

	assertSources := func(specs []SourceSpec, urls []string) {
		t.Helper()
		var got []string
		for i, spec := range specs {
			got = append(got, spec.URL)
			if want := i == 0 || i == 2 || (i == 1 && cfg.Type == model.ConfigTypeXtream); spec.FromConfig != want {
				t.Errorf("source %s config ownership = %t, want %t", spec.URL, spec.FromConfig, want)
			}
		}
		if !slices.Equal(got, urls) {
			t.Errorf("source order = %v, want %v", got, urls)
		}
	}
	assertSources(BuildSourcePriorityForChannel(cfg, ch, defaultURL, backupURL),
		[]string{cfg.EPGURL, ch[model.KeyXtreamServer], cfg.URLTvgs[0], defaultURL, backupURL})
	cfg.Type, cfg.RemoteURL = model.ConfigTypeXtream, base+"/demo-b"
	assertSources(BuildSourcePriority(cfg, defaultURL, backupURL),
		[]string{cfg.EPGURL, cfg.RemoteURL, cfg.URLTvgs[0], defaultURL, backupURL})
}

func TestRound35LookupUsesSourceClientAndRejectsCacheOnClientError(t *testing.T) {
	var directHits, proxyHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		_, _ = io.WriteString(w, round35Guide)
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		_, _ = io.WriteString(w, round35Guide)
	}))
	defer proxy.Close()

	manager := NewManager("", 0)
	ch := model.Channel{model.KeyTvgID: "demo-a"}
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	t.Cleanup(transport.CloseIdleConnections)
	spec := SourceSpec{URL: origin.URL + "/demo-a.xml", Client: &http.Client{Transport: transport}, TransportKey: "demo-a"}
	now := time.Now()
	result := manager.Lookup(t.Context(), origin.Client(), ch, []SourceSpec{spec}, now)
	if !result.Attempts[0].Success || len(result.Programs) != 1 || proxyHits.Load() != 1 || directHits.Load() != 0 {
		t.Fatalf("lookup = %+v, override hits = %d, fallback hits = %d", result, proxyHits.Load(), directHits.Load())
	}

	spec.ClientErr = errors.New("demo-a proxy unavailable")
	fallback := SourceSpec{URL: origin.URL + "/demo-b.xml"}
	result = manager.Lookup(t.Context(), origin.Client(), ch, []SourceSpec{spec, fallback}, now)
	first := result.Attempts[0]
	if !first.Attempted || first.Success || first.FromCache || first.Error != spec.ClientErr.Error() ||
		!result.Attempts[1].Success || result.SourceURL != fallback.URL || proxyHits.Load() != 1 || directHits.Load() != 1 {
		t.Fatalf("lookup did not fail closed and continue: %+v, override hits = %d, fallback hits = %d",
			result, proxyHits.Load(), directHits.Load())
	}
}
