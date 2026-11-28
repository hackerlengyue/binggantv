package source

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"kankan/internal/model"
)

func TestRound12CredentialScopingAcrossRedirects(t *testing.T) {
	var mu sync.Mutex
	var leaked []http.Header
	targetB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		leaked = append(leaked, r.Header.Clone())
		mu.Unlock()
		switch r.URL.Path {
		case "/list.m3u":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,CH1\nhttp://example.invalid/live.ts\n")
		case "/player_api.php":
			_, _ = io.WriteString(w, `[{"stream_id":1,"name":"X1","category_id":"1"}]`)
		case "/portal":
			_, _ = io.WriteString(w, `{"js":{"token":"tok"}}`)
		default:
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "ok")
		}
	}))
	defer targetB.Close()

	var originHits int
	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		originHits++
		mu.Unlock()
		http.Redirect(w, r, targetB.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer originA.Close()

	creds := map[string]string{
		"Authorization":       "Bearer top-secret",
		"Proxy-Authorization": "Basic c2VjcmV0",
		"Cookie":              "sid=secret-cookie",
		"X-Custom":            "keep-me",
	}

	assertNoLeak := func(t *testing.T, label string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(leaked) == 0 {
			t.Fatalf("%s: targetB received 0 requests", label)
		}
		for i, h := range leaked {
			for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
				if got := h.Get(k); got != "" {
					t.Fatalf("%s [req %d]: leaked %s=%q across cross-port redirect", label, i, k, got)
				}
			}
		}
		leaked = nil
	}

	// 1. FetchRemote
	if _, err := FetchRemote(context.Background(), originA.Client(), originA.URL+"/list.m3u", creds); err != nil {
		t.Fatalf("FetchRemote failed: %v", err)
	}
	assertNoLeak(t, "FetchRemote")

	// 2. XtreamClient
	xc := &XtreamClient{
		ServerURL: originA.URL,
		Username:  "u",
		Password:  "p",
		Headers:   creds,
		Client:    originA.Client(),
	}
	_, _ = xc.FetchLive(context.Background())
	assertNoLeak(t, "XtreamClient")

	// 3. StalkerClient
	sc := &StalkerClient{
		PortalURL: originA.URL + "/portal",
		MAC:       "00:1A:79:11:22:33",
		Headers:   creds,
		Client:    originA.Client(),
	}
	_, _ = sc.FetchLive(context.Background())
	assertNoLeak(t, "StalkerClient")

	// 4. StartSameOriginHTTPProxy
	localURL, stopProxy, err := StartSameOriginHTTPProxy(context.Background(), originA.URL+"/stream.ts", "TestUA", "", creds, "")
	if err != nil {
		t.Fatalf("StartSameOriginHTTPProxy failed: %v", err)
	}
	defer stopProxy()
	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatalf("GET same-origin proxy failed: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assertNoLeak(t, "StartSameOriginHTTPProxy")

	// 5. StartSameOriginHTTPProxy fails closed on invalid proxy URL.
	if _, _, err := StartSameOriginHTTPProxy(context.Background(), originA.URL+"/stream.ts", "", "", creds, "://bad-proxy"); err == nil {
		t.Fatal("expected StartSameOriginHTTPProxy to fail closed on invalid proxy URL")
	}
}

func TestRound12MergePreservesFusionAndStalkerEndpointDistinctRoutes(t *testing.T) {
	// Case A: Same name + same video URL, differing only in fusion-audio.
	cfgF1 := &model.Config{
		ID:    "f1",
		Title: "Fusion 1",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{{
			model.KeyName:        "CCTV-1",
			model.KeyURL:         "http://cdn.example/video.m3u8",
			model.KeyIsFusion:    "1",
			model.KeyFusionVideo: "http://cdn.example/video.m3u8",
			model.KeyFusionAudio: "http://cdn.example/audio-cn.m3u8",
		}},
	}
	cfgF2 := &model.Config{
		ID:    "f2",
		Title: "Fusion 2",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{{
			model.KeyName:        "CCTV-1",
			model.KeyURL:         "http://cdn.example/video.m3u8",
			model.KeyIsFusion:    "1",
			model.KeyFusionVideo: "http://cdn.example/video.m3u8",
			model.KeyFusionAudio: "http://cdn.example/audio-en.m3u8",
		}},
	}
	resF, err := BuildMergeResult([]*model.Config{cfgF1, cfgF2})
	if err != nil {
		t.Fatalf("BuildMergeResult fusion failed: %v", err)
	}
	if len(resF.Channels) != 1 {
		t.Fatalf("expected 1 merged fusion channel, got %d", len(resF.Channels))
	}
	subsF := resF.Channels[0].SubChannels()
	if len(subsF) != 1 {
		t.Fatalf("expected fusion route with distinct audio URL to be preserved as sub-channel, got %d subs", len(subsF))
	}
	if subsF[0][model.KeyFusionAudio] != "http://cdn.example/audio-en.m3u8" {
		t.Fatalf("unexpected sub fusion audio: %q", subsF[0][model.KeyFusionAudio])
	}

	// Case B: Same name + same Stalker URL/cmd/portal/MAC, differing only in MetaData["endpoint"].
	cfgS1 := &model.Config{
		ID:        "s1",
		Title:     "Stalker 1",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example",
		Password:  "00:1A:79:00:00:01",
		MetaData:  map[string]string{"endpoint": "http://portal.example/portal.php"},
		Channels: []model.Channel{{
			model.KeyName:       "News",
			model.KeyURL:        "http://portal.example/ch/1",
			model.KeyStalkerCmd: "ffrt http://portal.example/ch/1",
		}},
	}
	cfgS2 := &model.Config{
		ID:        "s2",
		Title:     "Stalker 2",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example",
		Password:  "00:1A:79:00:00:01",
		MetaData:  map[string]string{"endpoint": "http://portal.example/server/load.php"},
		Channels: []model.Channel{{
			model.KeyName:       "News",
			model.KeyURL:        "http://portal.example/ch/1",
			model.KeyStalkerCmd: "ffrt http://portal.example/ch/1",
		}},
	}
	resS, err := BuildMergeResult([]*model.Config{cfgS1, cfgS2})
	if err != nil {
		t.Fatalf("BuildMergeResult stalker failed: %v", err)
	}
	if len(resS.Channels) != 1 {
		t.Fatalf("expected 1 merged stalker channel, got %d", len(resS.Channels))
	}
	subsS := resS.Channels[0].SubChannels()
	if len(subsS) != 1 {
		t.Fatalf("expected stalker route with distinct endpoint to be preserved as sub-channel, got %d subs", len(subsS))
	}
	if subsS[0][model.KeyStalkerEndpt] != "http://portal.example/server/load.php" {
		t.Fatalf("unexpected sub stalker endpoint: %q", subsS[0][model.KeyStalkerEndpt])
	}
}

func TestRound12MergePreservesChannelHTTPHeaderPrecedence(t *testing.T) {
	src := &model.Config{
		ID:    "c1",
		Title: "Config With Headers",
		Type:  model.ConfigTypeRemote,
		Headers: map[string]string{
			"User-Agent": "ConfigUA",
			"Referer":    "https://config.example/ref",
			"X-Token":    "cfg-tok",
		},
		Channels: []model.Channel{{
			model.KeyName:       "CH-Override",
			model.KeyURL:        "http://stream.example/live.m3u8",
			model.KeyHTTPHeader: "User-Agent: ChannelUA\nReferer: https://channel.example/ref",
		}},
	}
	res, err := BuildMergeResult([]*model.Config{src})
	if err != nil {
		t.Fatalf("BuildMergeResult failed: %v", err)
	}
	ch := res.Channels[0]
	if ch[model.KeyHTTPUserAgent] != "" {
		t.Fatalf("expected http-user-agent to stay empty when channel http-header sets User-Agent, got %q", ch[model.KeyHTTPUserAgent])
	}
	if ch[model.KeyHTTPReferrer] != "" {
		t.Fatalf("expected http-referrer to stay empty when channel http-header sets Referer, got %q", ch[model.KeyHTTPReferrer])
	}
	hdrs := ParseCustomHeaders(ch[model.KeyHTTPHeader])
	if hdrs["User-Agent"] != "ChannelUA" {
		t.Fatalf("expected ChannelUA in http-header, got %q", hdrs["User-Agent"])
	}
	if hdrs["Referer"] != "https://channel.example/ref" {
		t.Fatalf("expected channel Referer in http-header, got %q", hdrs["Referer"])
	}
	if hdrs["X-Token"] != "cfg-tok" {
		t.Fatalf("expected config X-Token preserved in http-header, got %q", hdrs["X-Token"])
	}
}
