package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

// drainQueuedDispatch executes UI callbacks queued by background fetches on the
// test goroutine, mimicking MyGo's single-threaded Window.Update loop.
type testUIDispatcher struct {
	mu  sync.Mutex
	fns []func()
	ch  chan struct{}
}

func newTestUIDispatcher(a *app) *testUIDispatcher {
	d := &testUIDispatcher{ch: make(chan struct{}, 32)}
	a.dispatchMu.Lock()
	a.dispatchScopedFn = func(_ windowScope, fn func()) {
		d.mu.Lock()
		d.fns = append(d.fns, fn)
		d.mu.Unlock()
		select {
		case d.ch <- struct{}{}:
		default:
		}
	}
	a.dispatchMu.Unlock()
	return d
}

func (d *testUIDispatcher) waitAndDrain(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		d.drain()
		if cond() {
			return
		}
		select {
		case <-d.ch:
		case <-deadline:
			d.drain()
			if cond() {
				return
			}
			t.Fatal("timed out waiting for async VOD/Series UI update")
		}
	}
}

func (d *testUIDispatcher) drain() {
	for {
		d.mu.Lock()
		if len(d.fns) == 0 {
			d.mu.Unlock()
			return
		}
		batch := d.fns
		d.fns = nil
		d.mu.Unlock()
		for _, fn := range batch {
			fn()
		}
	}
}

func TestVODSeriesSegmentedBarVisibilityAndDefaultLive(t *testing.T) {
	var vodHits atomic.Int32
	var seriesHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "get_vod_categories", "get_vod_streams":
			vodHits.Add(1)
		case "get_series_categories", "get_series":
			seriesHits.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	a := newApp()
	defer a.shutdown()

	// 1. Non-Xtream/Stalker config must NOT show VOD/Series segmented bar.
	remoteCfg := &model.Config{
		ID:       "cfg-remote",
		Title:    "Remote Live",
		Type:     model.ConfigTypeRemote,
		Selected: true,
		Channels: []model.Channel{{model.KeyName: "CCTV-1", model.KeyURL: "http://example.com/1.m3u8"}},
	}
	remoteCfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{remoteCfg})
	a.activeConfigID = remoteCfg.ID
	a.markConfigChannelsLoaded(remoteCfg.ID)

	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	if tt.HasText("剧集") {
		t.Fatalf("remote config should not render VOD/Series segmented bar, texts=%q", tt.Texts())
	}

	// 2. Xtream config defaults to Live with zero VOD/Series network fetches.
	xtreamCfg := &model.Config{
		ID:        "cfg-xtream",
		Title:     "Xtream Panel",
		Type:      model.ConfigTypeXtream,
		RemoteURL: srv.URL,
		Username:  "u",
		Password:  "p",
		Selected:  true,
		Channels:  []model.Channel{{model.KeyName: "Live One", model.KeyURL: srv.URL + "/live/u/p/1.ts"}},
	}
	xtreamCfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{remoteCfg, xtreamCfg})
	a.activeConfigID = xtreamCfg.ID
	a.markConfigChannelsLoaded(xtreamCfg.ID)

	tt.Frame()
	if !tt.HasText("直播") || !tt.HasText("点播") || !tt.HasText("剧集") || !tt.HasText("Live One") {
		t.Fatalf("expected Xtream home page to show Live|VOD|Series bar and live channel, texts=%q", tt.Texts())
	}
	if vodHits.Load() != 0 || seriesHits.Load() != 0 {
		t.Fatalf("default Live mode must make zero VOD/Series requests, got vod=%d series=%d", vodHits.Load(), seriesHits.Load())
	}
}

func TestVODSeriesLazyLoadCacheRefreshAndPlayback(t *testing.T) {
	var vodStreamCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "":
			fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":%q,"server_protocol":"http"}}`, r.Host)
		case "get_vod_categories":
			_, _ = w.Write([]byte(`[{"category_id":"1","category_name":"Sci-Fi"},{"category_id":"2","category_name":"Comedy"}]`))
		case "get_vod_streams":
			vodStreamCalls.Add(1)
			_, _ = w.Write([]byte(`[
				{"stream_id":10,"name":"Dune","category_id":"1","container_extension":"mkv","rating":"8.4","year":"2021"},
				{"stream_id":11,"name":"Superbad","category_id":"2","container_extension":"mp4","rating":"7.6","year":"2007"}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	a.disableVideoOpen = true
	disp := newTestUIDispatcher(a)
	playerOpened := 0
	a.openPlayerFn = func() { playerOpened++ }

	cfg := &model.Config{
		ID:        "cfg-xtream-vod",
		Title:     "Xtream VOD",
		Type:      model.ConfigTypeXtream,
		RemoteURL: srv.URL,
		Username:  "u",
		Password:  "p",
		Selected:  true,
		Channels:  []model.Channel{{model.KeyName: "Live 1", model.KeyURL: srv.URL + "/live/u/p/1.ts"}},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()

	// Switch to VOD mode -> triggers lazy load.
	a.setHomeMediaMode(cfg, homeModeVOD)
	disp.waitAndDrain(t, func() bool { return a.vodCacheEntryFor(cfg).loaded })
	tt.Frame()

	if vodStreamCalls.Load() != 1 {
		t.Fatalf("expected 1 lazy VOD fetch, got %d", vodStreamCalls.Load())
	}
	if !tt.HasText("Dune") || !tt.HasText("Superbad") || !tt.HasText("Sci-Fi") || !tt.HasText("Comedy") {
		t.Fatalf("expected VOD items and category pills, texts=%q", tt.Texts())
	}

	// Category pill + search query filtering.
	if err := tt.Click("Sci-Fi"); err != nil {
		t.Fatalf("click Sci-Fi category pill: %v", err)
	}
	tt.Frame()
	if !tt.HasText("Dune") || tt.HasText("Superbad") {
		t.Fatalf("Sci-Fi filter should show Dune and hide Superbad, texts=%q", tt.Texts())
	}
	a.selectedFilter = ""
	a.searchQuery = "super"
	tt.Frame()
	if tt.HasText("Dune") || !tt.HasText("Superbad") {
		t.Fatalf("search query should match Superbad, texts=%q", tt.Texts())
	}
	a.searchQuery = ""
	tt.Frame()

	// Switching Live -> VOD reuses in-memory cache (still 1 HTTP call).
	a.setHomeMediaMode(cfg, homeModeLive)
	tt.Frame()
	a.setHomeMediaMode(cfg, homeModeVOD)
	tt.Frame()
	if vodStreamCalls.Load() != 1 {
		t.Fatalf("cache miss on Live->VOD roundtrip, calls=%d", vodStreamCalls.Load())
	}

	// Manual refresh forces a second fetch.
	a.ensureVODLoaded(cfg, true)
	disp.waitAndDrain(t, func() bool { return !a.vodCacheEntryFor(cfg).loading })
	if vodStreamCalls.Load() != 2 {
		t.Fatalf("manual refresh should fetch again, calls=%d", vodStreamCalls.Load())
	}

	// Clicking a VOD movie opens it directly in player with IsMediaVOD() == true.
	if err := tt.Click("播放 Dune"); err != nil {
		t.Fatalf("click VOD card: %v", err)
	}
	tt.Frame()
	if playerOpened == 0 || a.player.channel == nil || !a.player.channel.IsMediaVOD() || a.player.channel.Name() != "Dune" {
		t.Fatalf("expected player opened for VOD Dune (IsMediaVOD=true), opened=%d ch=%+v", playerOpened, a.player.channel)
	}
}

func TestVODSeriesModalSeasonEpisodePlaylistAndStalkerProgress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "":
			fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":%q,"server_protocol":"http"}}`, r.Host)
		case "get_series_categories":
			_, _ = w.Write([]byte(`[{"category_id":"1","category_name":"Drama"}]`))
		case "get_series":
			_, _ = w.Write([]byte(`[{"series_id":"99","name":"Andor","category_id":"1","plot":"Rebellion begins","rating":"8.5","releaseDate":"2022"}]`))
		case "get_series_info":
			_, _ = w.Write([]byte(`{
				"seasons": [{"season_number":1,"name":"Season 1"},{"season_number":2,"name":"Season 2"}],
				"info": {"name":"Andor","plot":"Rebellion begins","cast":"Diego Luna","genre":"Sci-Fi","rating":"8.5"},
				"episodes": {
					"1": [
						{"id":"1001","episode_num":1,"title":"Kassa","container_extension":"mp4","info":{"duration":"00:42:00"}},
						{"id":"1002","episode_num":2,"title":"That Would Be Me","container_extension":"mp4","info":{"duration":"00:38:00"}},
						{"id":"1003","episode_num":3,"title":"Reckoning","container_extension":"mp4","info":{"duration":"00:41:00"}}
					],
					"2": [
						{"id":"2001","episode_num":1,"title":"One Year Later","container_extension":"mkv"}
					]
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	a.disableVideoOpen = true
	disp := newTestUIDispatcher(a)
	playerOpened := 0
	a.openPlayerFn = func() { playerOpened++ }

	cfg := &model.Config{
		ID:        "cfg-xtream-series",
		Title:     "Xtream Series",
		Type:      model.ConfigTypeXtream,
		RemoteURL: srv.URL,
		Username:  "u",
		Password:  "p",
		Selected:  true,
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	a.setHomeMediaMode(cfg, homeModeSeries)
	disp.waitAndDrain(t, func() bool { return a.seriesCacheEntryFor(cfg).loaded })
	tt.Frame()

	if !tt.HasText("Andor") {
		t.Fatalf("expected series card Andor, texts=%q", tt.Texts())
	}

	// Clicking series card opens Season & Episode picker modal and lazy-loads episodes.
	if err := tt.Click("选择季和剧集 Andor"); err != nil {
		t.Fatalf("click series card: %v", err)
	}
	disp.waitAndDrain(t, func() bool { return a.seriesInfoCacheEntryFor(cfg, "99").loaded })
	tt.Frame()

	if !a.pageModalOpen() || !tt.HasText("Season 1") || !tt.HasText("Season 2") || !tt.HasText("That Would Be Me") {
		t.Fatalf("expected series modal with seasons and episodes, modalOpen=%v texts=%q", a.pageModalOpen(), tt.Texts())
	}

	// Switch to Season 2 tab and verify episode changes, then switch back to Season 1.
	if err := tt.Click("Season 2"); err != nil {
		t.Fatalf("click Season 2 tab: %v", err)
	}
	tt.Frame()
	if !tt.HasText("One Year Later") {
		t.Fatalf("expected Season 2 episode One Year Later, texts=%q", tt.Texts())
	}
	if err := tt.Click("Season 1"); err != nil {
		t.Fatalf("click Season 1 tab: %v", err)
	}
	tt.Frame()

	// Click Episode 2 ("That Would Be Me") -> opens player with all 3 Season 1 episodes at index 1!
	if err := tt.Click("播放 That Would Be Me"); err != nil {
		t.Fatalf("click episode 2: %v", err)
	}
	tt.Frame()
	if a.vodSeriesModalOpen() {
		t.Fatal("expected series picker modal to close after picking an episode")
	}
	if playerOpened == 0 || len(a.player.playlist) != 3 || a.player.playlistIdx != 1 {
		t.Fatalf("expected season playlist of 3 at index 1, opened=%d len=%d idx=%d", playerOpened, len(a.player.playlist), a.player.playlistIdx)
	}
	if a.player.channel == nil || a.player.channel.Name() != "That Would Be Me" || !a.player.channel.IsMediaVOD() {
		t.Fatalf("unexpected active episode channel: %+v", a.player.channel)
	}

	// Verify Stalker VOD & Series playback progress IDs stay distinct while Live ITV keeps legacy format.
	stalkerCfg := &model.Config{
		ID:        "cfg-stalker-prog",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example.com/c",
		Password:  "00:1A:79:11:22:33",
	}
	a.setConfigs([]*model.Config{cfg, stalkerCfg})
	a.player.configID = stalkerCfg.ID
	a.player.lookback = nil
	a.player.isLocalFile = false

	liveCh := model.Channel{
		model.KeyName:          "Live 1",
		model.KeyStalkerCmd:    "/media/shared.mpg",
		model.KeyStalkerPortal: stalkerCfg.RemoteURL,
		model.KeyStalkerMAC:    stalkerCfg.Password,
	}
	a.player.channel = liveCh
	liveID, _ := a.currentPlaybackProgressID()
	if liveID != "stalker:http://portal.example.com/c\x0000:1a:79:11:22:33\x00/media/shared.mpg" {
		t.Fatalf("legacy Stalker live progress ID changed: %q", liveID)
	}

	vodCh := liveCh.Clone()
	vodCh[model.KeyStalkerMediaType] = "vod"
	a.player.channel = vodCh
	vodID, _ := a.currentPlaybackProgressID()

	ep1Ch := liveCh.Clone()
	ep1Ch[model.KeyStalkerMediaType] = "series"
	ep1Ch[model.KeyStalkerSeries] = "1"
	a.player.channel = ep1Ch
	ep1ID, _ := a.currentPlaybackProgressID()

	ep2Ch := liveCh.Clone()
	ep2Ch[model.KeyStalkerMediaType] = "series"
	ep2Ch[model.KeyStalkerSeries] = "2"
	a.player.channel = ep2Ch
	ep2ID, _ := a.currentPlaybackProgressID()

	ids := []string{liveID, vodID, ep1ID, ep2ID}
	slices.Sort(ids)
	if len(slices.Compact(ids)) != 4 {
		t.Fatalf("expected 4 distinct Stalker progress IDs, got %q", []string{liveID, vodID, ep1ID, ep2ID})
	}
}

func TestVODSeriesStaleGenerationAndConfigSwitchCancellation(t *testing.T) {
	reqStarted := make(chan struct{}, 1)
	reqCanceled := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case reqStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		select {
		case reqCanceled <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	disp := newTestUIDispatcher(a)

	cfg1 := &model.Config{
		ID:        "cfg-slow",
		Title:     "Slow Xtream",
		Type:      model.ConfigTypeXtream,
		RemoteURL: srv.URL,
		Username:  "u",
		Password:  "p",
		Selected:  true,
	}
	cfg2 := &model.Config{
		ID:    "cfg-other",
		Title: "Other Remote",
		Type:  model.ConfigTypeRemote,
	}
	cfg1.NormalizeDefaults()
	cfg2.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg1, cfg2})
	a.activeConfigID = cfg1.ID
	a.markConfigChannelsLoaded(cfg1.ID)
	a.markConfigChannelsLoaded(cfg2.ID)

	a.setHomeMediaMode(cfg1, homeModeVOD)
	select {
	case <-reqStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow VOD request to start")
	}

	// Switch config while VOD request is in flight -> cancels context & resets to Live.
	if err := a.selectConfig(cfg2.ID); err != nil {
		t.Fatalf("selectConfig failed: %v", err)
	}
	select {
	case <-reqCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("expected config switch to cancel in-flight VOD request")
	}
	disp.drain()
	if a.vodSeries().activeTab != homeModeLive {
		t.Fatalf("expected mode reset to Live after config switch, got %d", a.vodSeries().activeTab)
	}
	if entry := a.vodCacheEntryFor(cfg1); entry.loading || entry.err != "" {
		t.Fatalf("stale canceled VOD fetch must be discarded, got loading=%v err=%q", entry.loading, entry.err)
	}
}

func TestXtreamVODCrossOriginAndNonHTTPSchemeHeaderScoping(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	cfg := &model.Config{
		ID:        "cfg-sec",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example.com:8443",
		Username:  "u",
		Password:  "p",
		Headers: map[string]string{
			"Authorization": "Bearer portal-secret",
			"Cookie":        "session=abc",
			"X-API-Key":     "custom-secret",
			"Referer":       "https://portal.example.com:8443/",
			"User-Agent":    "CustomAgent/1.0",
		},
	}

	sameOriginVOD := model.Channel{
		model.KeyName:         "Same Origin Movie",
		model.KeyURL:          "https://portal.example.com:8443/movie/u/p/10.mp4",
		model.KeyMediaMode:    "vod",
		model.KeyXtreamServer: cfg.RemoteURL,
	}
	crossOriginVOD := model.Channel{
		model.KeyName:         "Cross Origin Movie",
		model.KeyURL:          "https://cdn.thirdparty.example/movie/10.mp4",
		model.KeyMediaMode:    "vod",
		model.KeyXtreamServer: cfg.RemoteURL,
	}
	rtspTarget := "rtsp://stream.thirdparty.example/vod/10"

	_, refSame, hdrsSame := a.resolveChannelHeaders(cfg, sameOriginVOD)
	if refSame == "" || hdrsSame["Authorization"] != "Bearer portal-secret" || hdrsSame["Cookie"] != "session=abc" {
		t.Fatalf("same-origin VOD should retain portal headers, ref=%q hdrs=%v", refSame, hdrsSame)
	}

	_, refCross, hdrsCross := a.resolveChannelHeaders(cfg, crossOriginVOD)
	if refCross != "" || hdrsCross["Authorization"] != "" || hdrsCross["Cookie"] != "" || hdrsCross["X-API-Key"] != "" {
		t.Fatalf("cross-origin VOD leaked portal credentials: ref=%q hdrs=%v", refCross, hdrsCross)
	}

	// Non-HTTP scheme must also strip Xtream credentials via scopePlaybackHeadersForTarget.
	refRTSP, hdrsRTSP := a.scopePlaybackHeadersForTarget(cfg, sameOriginVOD, rtspTarget, refSame, hdrsSame)
	if refRTSP != "" || hdrsRTSP["Authorization"] != "" || hdrsRTSP["Cookie"] != "" || hdrsRTSP["X-API-Key"] != "" {
		t.Fatalf("non-HTTP target leaked Xtream portal credentials: ref=%q hdrs=%v", refRTSP, hdrsRTSP)
	}

	// Verify SeriesInfo metadata helper preserves non-empty fields without panicking.
	if got := filterSeriesItems([]source.SeriesItem{{Name: "Arcane", CategoryName: "Anim", Cast: "Hailee"}}, "Anim", "hailee"); len(got) != 1 {
		t.Fatalf("expected filterSeriesItems to match cast + category, got %+v", got)
	}
}

func TestVODSeriesToolbarFilterIntegration(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{
		ID:        "cfg-tb",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example",
		Password:  "00:1A:79:00:00:01",
		Selected:  true,
		Channels:  []model.Channel{{model.KeyName: "Live News", model.KeyGroupTitle: "News", model.KeyStalkerCmd: "c1"}},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	// Live mode uses live categories.
	liveStats := a.effectiveHomeToolbarFilterStats(cfg)
	if liveStats.groupCounts["News"] != "1" {
		t.Fatalf("expected live stats to contain News=1, got %+v", liveStats.groupCounts)
	}

	// VOD mode uses VOD categories.
	entry := a.vodCacheEntryFor(cfg)
	entry.loaded = true
	entry.cats = []string{"Action", "Sci-Fi"}
	entry.items = []model.Channel{
		{model.KeyName: "M1", model.KeyGroupTitle: "Action", model.KeyMediaMode: "vod"},
		{model.KeyName: "M2", model.KeyGroupTitle: "Action", model.KeyMediaMode: "vod"},
		{model.KeyName: "M3", model.KeyGroupTitle: "Sci-Fi", model.KeyMediaMode: "vod"},
	}
	a.vodSeries().activeTab = homeModeVOD
	a.vodSeries().lastTab = homeModeVOD

	vodStats := a.effectiveHomeToolbarFilterStats(cfg)
	if vodStats.totalVisible != "3" || vodStats.groupCounts["Action"] != "2" || vodStats.groupCounts["Sci-Fi"] != "1" {
		t.Fatalf("unexpected VOD toolbar filter stats: %+v", vodStats)
	}
	if _, hasNews := vodStats.groupLabels["News"]; hasNews {
		t.Fatalf("VOD toolbar filter stats should not contain Live category News")
	}
	if !strings.Contains(vodStats.opts[1].label, "Action") {
		t.Fatalf("expected Action in VOD toolbar filter opts: %+v", vodStats.opts)
	}
}
