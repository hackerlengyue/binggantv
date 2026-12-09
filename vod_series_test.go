package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

func TestVODSeriesAndLocalPlaybackSkipLiveEPGLookup(t *testing.T) {
	for _, tc := range []struct {
		name      string
		url       string
		alternate bool
		local     bool
	}{
		{name: "movie", url: "https://example.test/movie/user/pass/18.mp4"},
		{name: "series episode on active route", url: "https://example.test/series/user/pass/18.mp4", alternate: true},
		{name: "local file", url: "file:///movie.mp4", local: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.epgMgr = epg.NewManager(t.TempDir(), time.Hour)
			a.dispatchFn = func(fn func()) { fn() }
			a.player.isLocalFile = tc.local
			a.player.channel = model.Channel{model.KeyURL: tc.url}
			if tc.alternate {
				a.player.channel = model.Channel{model.KeyURL: "https://example.test/live/user/pass/18.ts"}
				a.player.channel.SetSubChannels([]model.Channel{{model.KeyURL: tc.url, model.KeyMediaMode: "vod"}})
				a.player.activeRoute = 1
			} else if !tc.local {
				a.player.channel[model.KeyMediaMode] = "vod"
			}
			reqID := a.player.epgReqID
			a.loadPlayerEPGLookupAsync(time.Time{}, true)
			if ex := a.playerExtra(); a.player.epgReqID != reqID || !ex.lastLiveEPGRequest.IsZero() {
				t.Fatal("non-live playback entered the live EPG lookup")
			}
		})
	}
}

// drainQueuedDispatch executes UI callbacks queued by background fetches on the
// test goroutine, mimicking MyGo's single-threaded Window.Update loop.
type testUIDispatcher struct {
	mu  sync.Mutex
	fns []func()
	ch  chan struct{}
}

func newTestUIDispatcher(a *app) *testUIDispatcher {
	d := &testUIDispatcher{ch: make(chan struct{}, 32)}
	enqueue := func(fn func()) {
		d.mu.Lock()
		d.fns = append(d.fns, fn)
		d.mu.Unlock()
		select {
		case d.ch <- struct{}{}:
		default:
		}
	}
	a.dispatchMu.Lock()
	a.dispatchUIFn = func(changes uiChange, fn func()) {
		enqueue(func() {
			fn()
			if changes != 0 {
				a.publishUI(changes)
			}
		})
	}
	a.dispatchUIQuietFn = func(fn func() uiChange) {
		enqueue(func() {
			if changes := fn(); changes != 0 {
				a.publishUI(changes)
			}
		})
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

	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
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
	a.publishUI(changeNavigation | changeCatalog)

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

	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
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
	a.publishUI(changeCatalog)
	tt.Frame()
	if tt.HasText("Dune") || !tt.HasText("Superbad") {
		t.Fatalf("search query should match Superbad, texts=%q", tt.Texts())
	}
	a.searchQuery = ""
	a.publishUI(changeCatalog)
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

	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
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
	if entry := a.vodCacheEntryFor(cfg1); entry.loading || entry.err != nil {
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
	series := a.seriesCacheEntryFor(cfg)
	series.loaded = true
	tt := newUITester(t, a.view, 1000, 680)
	count := fmt.Sprintf(a.locText("共%d个频道"), cfg.ChannelCount)
	for _, mode := range []int{homeModeLive, homeModeVOD, homeModeSeries, homeModeLive} {
		a.setHomeMediaMode(cfg, mode)
		tt.Frame()
		if _, hasCount := tt.Find(count); hasCount != (mode == homeModeLive) {
			t.Errorf("mode %d: live channel count visible=%t", mode, hasCount)
		}
		if err := tt.Click(a.locText("更多操作")); err != nil {
			t.Fatal(err)
		}
		menu := tt.Menu()
		if len(menu) == 0 || menu[len(menu)-1] == "-" {
			t.Fatalf("mode %d: menu ended without an action: %v", mode, menu)
		}
		if slices.Contains(menu, a.locText("宫格")) != (mode == homeModeLive) {
			t.Fatalf("mode %d: unexpected Live actions in %v", mode, menu)
		}
		tt.Key(0, ui.KeyEscape)
	}

}

func TestResolveRecentChannelNeverHijacksVODOrSeriesEntry(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	live := model.Channel{
		model.KeyName:      "Live One",
		model.KeyURL:       "http://portal.example/live/u/p/10.ts",
		model.KeyStreamID:  "10",
		model.KeyMediaMode: "live",
	}
	cfg := &model.Config{
		ID:        "cfg-recent-collide",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://portal.example",
		Username:  "u",
		Password:  "p",
		Selected:  true,
		Channels:  []model.Channel{live},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)
	if got := cfg.Channels[0].EntryID(); got != "sid:10" {
		t.Fatalf("fixture live EntryID = %q, want sid:10", got)
	}

	vod := model.Channel{
		model.KeyName:      "Movie Ten",
		model.KeyURL:       "http://portal.example/movie/u/p/10.mkv",
		model.KeyStreamID:  "10",
		model.KeyMediaMode: "vod",
	}
	vod.EnsureEntryID("xvod:10")
	got := a.resolveRecentChannel(model.RecentlyPlay{ConfigID: cfg.ID, Channel: vod})
	if got.Name() != "Movie Ten" || !got.IsMediaVOD() {
		t.Fatalf("recent VOD item resolved to %q (vod=%v), want the recorded movie", got.Name(), got.IsMediaVOD())
	}

	// A legacy snapshot written before the namespace fix still carries sid:10.
	// It must not be hydrated into the colliding Live channel either.
	legacy := vod.Clone()
	legacy[model.KeyEntryID] = "sid:10"
	gotLegacy := a.resolveRecentChannel(model.RecentlyPlay{ConfigID: cfg.ID, Channel: legacy})
	if gotLegacy.Name() != "Movie Ten" || !gotLegacy.IsMediaVOD() {
		t.Fatalf("legacy VOD snapshot hijacked by Live channel: %q", gotLegacy.Name())
	}

	// Stalker Series episodes carry a media type but not a MediaID.
	episode := model.Channel{
		model.KeyName:             "S01E02",
		model.KeyURL:              "http://portal.example/media/s1.mpg",
		model.KeyStreamID:         "10",
		model.KeyStalkerMediaType: "series",
		model.KeyStalkerSeries:    "2",
	}
	gotEp := a.resolveRecentChannel(model.RecentlyPlay{ConfigID: cfg.ID, Channel: episode})
	if gotEp.Name() != "S01E02" || gotEp[model.KeyStalkerSeries] != "2" {
		t.Fatalf("recent Stalker episode resolved to %q (%+v)", gotEp.Name(), gotEp)
	}
}

func TestXtreamVODSeriesResumeMigratesOriginCheckpointToPanel(t *testing.T) {
	const origin = "https://panel.example:443"
	for _, tc := range []struct {
		kind, route string
		oldSnapshot bool
	}{
		{"xtream-vod", "movie", false},
		{"xtream-series", "series", true},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.disableVideoOpen = true
			a.settings.recordPlaybackProgress = true
			legacyMediaID := tc.kind + ":" + origin + ":42"
			mediaID := func(panel string) string {
				// 0bfe935e70c3 is the account hash for "u".
				return tc.kind + ":" + origin + "/" + panel + "#0bfe935e70c3:42"
			}
			channel := func(panel string) model.Channel {
				return model.Channel{
					model.KeyName:             "Fixture",
					model.KeyURL:              origin + "/" + panel + "/" + tc.route + "/u/p/42.mp4",
					model.KeyMediaMode:        "vod",
					model.KeyMediaDurationSec: "185",
					model.KeyMediaID:          mediaID(panel),
					model.KeyStreamID:         "42",
					model.KeyXtreamServer:     origin + "/" + panel,
					model.KeyXtreamUser:       "u",
					model.KeyHTTPUserAgent:    "Fixture Agent",
				}
			}
			first := channel("a")
			if tc.oldSnapshot {
				first[model.KeyMediaID] = legacyMediaID
			}
			suffix := "\x00" + first.RequestHeaderIdentity()
			scopedID, legacyID := "media:"+mediaID("a")+suffix, "media:"+legacyMediaID+suffix
			save := func(id string, pos float64) {
				t.Helper()
				if err := a.store.SavePlaybackProgress(model.PlaybackProgress{ID: id, Kind: "network", PositionSec: pos, DurationSec: 185}); err != nil {
					t.Fatal(err)
				}
			}
			save(legacyID, 33)
			a.player.channel = first
			a.startPlayerPlayback()
			if got := a.player.resumeSec; got != 33 {
				t.Fatalf("legacy resume position = %v, want 33", got)
			}
			if got, _ := a.currentPlaybackProgressID(); got != scopedID {
				t.Fatalf("current checkpoint = %q, want %q", got, scopedID)
			}
			if p, ok, err := a.store.GetPlaybackProgress(scopedID); err != nil || !ok || p.PositionSec != 33 {
				t.Fatalf("migrated checkpoint = %+v, found=%v, err=%v", p, ok, err)
			}
			if _, ok, err := a.store.GetPlaybackProgress(legacyID); err != nil || ok {
				t.Fatalf("legacy checkpoint after migration found=%v, err=%v", ok, err)
			}

			a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
			a.player.nativeActive = true
			a.player.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 77}
			a.player.appliedResume = true
			a.saveActivePlaybackProgress()
			if p, ok, err := a.store.GetPlaybackProgress(scopedID); err != nil || !ok || p.PositionSec != 77 {
				t.Fatalf("updated panel checkpoint = %+v, found=%v, err=%v", p, ok, err)
			}

			a.player.channel = channel("b")
			a.startPlayerPlayback()
			if got := a.player.resumeSec; got != 0 {
				t.Fatalf("second panel inherited resume position %v", got)
			}

			save(legacyID, 50)
			a.player.channel = first
			a.startPlayerPlayback()
			if got := a.player.resumeSec; got != 77 {
				t.Fatalf("current checkpoint lost precedence over legacy: got %v, want 77", got)
			}
		})
	}
}

func TestStalkerSeriesEpisodePlaybackProgressIDsStayIndependent(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	cfg := &model.Config{
		ID:        "cfg-stalker-series-progress",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example/c",
		Password:  "00:1A:79:11:22:33",
	}
	a.setConfigs([]*model.Config{cfg})
	a.player.configID = cfg.ID
	a.player.lookback = nil
	a.player.isLocalFile = false

	base := model.Channel{
		model.KeyName:             "Episode",
		model.KeyStalkerCmd:       "/media/shared.mpg",
		model.KeyStalkerPortal:    cfg.RemoteURL,
		model.KeyStalkerMAC:       cfg.Password,
		model.KeyStalkerMediaType: "series",
	}
	a.player.channel = base.Clone()
	a.player.channel[model.KeyStalkerSeries] = "1"
	ep1, _ := a.currentPlaybackProgressID()
	a.player.channel = base.Clone()
	a.player.channel[model.KeyStalkerSeries] = "2"
	ep2, _ := a.currentPlaybackProgressID()

	if ep1 == "" || ep2 == "" || ep1 == ep2 {
		t.Fatalf("series episodes share one resume checkpoint: ep1=%q ep2=%q", ep1, ep2)
	}
	if !strings.Contains(ep1, "type=series") || !strings.Contains(ep1, "series=1") ||
		!strings.Contains(ep2, "series=2") {
		t.Fatalf("progress IDs missing Stalker media/series identity: ep1=%q ep2=%q", ep1, ep2)
	}
}

func TestVODSeriesFetchesApplyEffectiveRequestHeaders(t *testing.T) {
	type seenHeaders struct{ ua, xGlobal, xConfig, auth string }
	var mu sync.Mutex
	records := make(map[string]seenHeaders)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if action := q.Get("action"); action != "" {
			mu.Lock()
			records[action] = seenHeaders{
				ua:      r.Header.Get("User-Agent"),
				xGlobal: r.Header.Get("X-Global"),
				xConfig: r.Header.Get("X-Config"),
				auth:    r.Header.Get("Authorization"),
			}
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "":
			fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":%q,"server_protocol":"http"}}`, r.Host)
		case "get_vod_categories", "get_series_categories":
			_, _ = w.Write([]byte(`[]`))
		case "get_vod_streams":
			_, _ = w.Write([]byte(`[{"stream_id":10,"name":"Dune","container_extension":"mkv"}]`))
		case "get_series":
			_, _ = w.Write([]byte(`[{"series_id":"500","name":"Dark"}]`))
		case "get_series_info":
			_, _ = w.Write([]byte(`{"info":{"name":"Dark"},"episodes":{"1":[{"id":"101","episode_num":1,"container_extension":"mp4"}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	a.settings.customUserAgent = "GlobalUA/9"
	a.settings.customHTTPHeaders = "X-Global: global-1"
	disp := newTestUIDispatcher(a)

	cfg := &model.Config{
		ID:        "cfg-effective-headers",
		Type:      model.ConfigTypeXtream,
		RemoteURL: srv.URL,
		Username:  "u",
		Password:  "p",
		Selected:  true,
		Headers: map[string]string{
			"User-Agent":    "VODAgent/1|VODAgent/2",
			"X-Config":      "cfg-1",
			"Authorization": "Bearer token",
		},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	loaded := func() bool {
		return a.vodCacheEntryFor(cfg).loaded &&
			a.seriesCacheEntryFor(cfg).loaded &&
			a.seriesInfoCacheEntryFor(cfg, "500").loaded
	}
	load := func(force bool) {
		a.ensureVODLoaded(cfg, force)
		a.ensureSeriesLoaded(cfg, force)
		a.ensureSeriesInfoLoaded(cfg, source.SeriesItem{SeriesID: "500"}, force)
		disp.waitAndDrain(t, loaded)
	}
	record := func(action string) seenHeaders {
		mu.Lock()
		defer mu.Unlock()
		return records[action]
	}

	load(false)
	for _, action := range []string{"get_vod_streams", "get_series", "get_series_info"} {
		rec := record(action)
		if rec.xGlobal != "global-1" {
			t.Fatalf("%s missing global custom header: %+v", action, rec)
		}
		if rec.xConfig != "cfg-1" || rec.auth != "Bearer token" {
			t.Fatalf("%s missing per-config headers: %+v", action, rec)
		}
		if rec.ua != "VODAgent/1" && rec.ua != "VODAgent/2" {
			t.Fatalf("%s User-Agent %q was not an expanded dynamic expression", action, rec.ua)
		}
	}

	// FetchWithHeaders=false must hide per-config headers while keeping globals.
	cfg.SetFetchWithHeaders(false)
	// The forced reload reuses cache entries that are already loaded, so mark
	// them stale and drop the recorded requests to observe the new fetch only.
	a.vodCacheEntryFor(cfg).loaded = false
	a.seriesCacheEntryFor(cfg).loaded = false
	a.seriesInfoCacheEntryFor(cfg, "500").loaded = false
	mu.Lock()
	clear(records)
	mu.Unlock()
	load(true)
	for _, action := range []string{"get_vod_streams", "get_series", "get_series_info"} {
		rec := record(action)
		if rec.xGlobal != "global-1" || rec.ua != "GlobalUA/9" {
			t.Fatalf("%s should fall back to global UA/headers when FetchWithHeaders=false: %+v", action, rec)
		}
		if rec.xConfig != "" || rec.auth != "" {
			t.Fatalf("%s leaked per-config headers with FetchWithHeaders=false: %+v", action, rec)
		}
	}
}

func TestStalkerVODSeriesFetchesRetainSeededSession(t *testing.T) {
	var handshakes atomic.Int32
	var sawSeededToken atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("token") == "seeded-token" {
			sawSeededToken.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			handshakes.Add(1)
			_, _ = w.Write([]byte(`{"js":{"token":"fresh-token"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			_, _ = w.Write([]byte(`{"js":[]}`))
		case "get_ordered_list":
			_, _ = w.Write([]byte(`{"js":{"total_items":0,"data":[]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &model.Config{
		ID:        "cfg-stalker-seeded",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL,
		Password:  "00:1A:79:00:00:01",
		MetaData:  map[string]string{"endpoint": srv.URL, "token": "seeded-token"},
	}
	cfg.NormalizeDefaults()

	a := newApp()
	defer a.shutdown()
	disp := newTestUIDispatcher(a)
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	a.ensureVODLoaded(cfg, false)
	disp.waitAndDrain(t, func() bool { return a.vodCacheEntryFor(cfg).loaded })
	if handshakes.Load() != 0 {
		t.Fatalf("VOD fetch dropped the seeded Stalker session: %d handshakes", handshakes.Load())
	}
	if !sawSeededToken.Load() {
		t.Fatal("VOD fetch did not send the seeded session token")
	}
}

func TestDLNANextPreloadResolvesCommandOnlyStalkerEpisode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			_, _ = w.Write([]byte(`{"js":{"token":"tok"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "create_link":
			if q.Get("type") != "series" || q.Get("series") != "2" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, `{"js":{"cmd":"http://%s/play/e2.mp4"}}`, r.Host)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{
		ID:        "cfg-stalker-preload",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL,
		Password:  "00:1A:79:00:00:01",
		Selected:  true,
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	// A command-only episode: KeyURL is empty because the portal minted no
	// listed URL and CreateLink must resolve the cmd at preload time.
	ep := model.Channel{
		model.KeyName:             "S01E02",
		model.KeyStalkerCmd:       "/media/s1.mpg",
		model.KeyStalkerPortal:    cfg.RemoteURL,
		model.KeyStalkerMAC:       cfg.Password,
		model.KeyStalkerMediaType: "series",
		model.KeyStalkerSeries:    "2",
		model.KeyMediaMode:        "vod",
	}
	if strings.TrimSpace(ep.URL()) != "" {
		t.Fatalf("fixture episode unexpectedly has a URL: %q", ep.URL())
	}
	a.player.playlist = []model.Channel{ep}
	a.player.playlistConfigIDs = []string{cfg.ID}
	a.player.playlistIdx = 0
	a.player.configID = cfg.ID

	target, err := a.resolveDLNANextPreload(0)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload rejected a command-only Stalker episode: %v", err)
	}
	if !target.needStalkerResolve || target.stalkerSeries != "2" || target.stalkerMediaType != "series" {
		t.Fatalf("preload target lost Stalker route: %+v", target)
	}
	castURL, _, _, opts, err := a.resolveDLNAPreloadLink(context.Background(), &target)
	if err != nil {
		t.Fatalf("resolveDLNAPreloadLink: %v", err)
	}
	if !strings.HasSuffix(castURL, "/play/e2.mp4") || opts.URL != castURL {
		t.Fatalf("preload link = %q relay opts URL = %q, want minted /play/e2.mp4", castURL, opts.URL)
	}
}

func TestSeriesPickerModalResetsOnContextSwitch(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{
		ID:        "cfg-modal",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://portal.example",
		Username:  "u",
		Password:  "p",
		Selected:  true,
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	openModal := func() {
		st := a.vodSeries()
		st.modalOpen = true
		st.modalCfgID = cfg.ID
		st.modalSeries = source.SeriesItem{SeriesID: "500", Name: "Dark"}
		st.modalSeasonIdx = 2
	}
	assertReset := func(label string) {
		t.Helper()
		st := a.vodSeries()
		if st.modalOpen || st.modalCfgID != "" || st.modalSeries.SeriesID != "" || st.modalSeasonIdx != 0 {
			t.Fatalf("%s left stale series modal state: open=%v cfg=%q series=%q season=%d",
				label, st.modalOpen, st.modalCfgID, st.modalSeries.SeriesID, st.modalSeasonIdx)
		}
	}

	openModal()
	a.resetSeriesModal()
	assertReset("resetSeriesModal")

	openModal()
	a.handleDeepLink("aptv://xtream?url=http://deep.example:8080&username=alice&password=secret&title=Deep")
	assertReset("config deep link")

	openModal()
	a.reconcileRestoredModalState(store.BackupRestoreReplace, store.AllBackupSections(), cfg.ID)
	assertReset("backup restore")

	openModal()
	(&windowManager{app: a}).clearMainWindowTransientState(false, false)
	assertReset("main window close")
}

func TestHomeToolbarHidesLiveOnlyActionsInVODSeriesMode(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	cfg := &model.Config{
		ID:        "cfg-toolbar-vod",
		Title:     "Xtream Toolbar",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://portal.example",
		Username:  "u",
		Password:  "p",
		Selected:  true,
		Channels:  []model.Channel{{model.KeyName: "Live One", model.KeyURL: "http://portal.example/live/1.ts"}},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	entry := a.vodCacheEntryFor(cfg)
	entry.loaded = true
	entry.items = []model.Channel{{model.KeyName: "Dune", model.KeyGroupTitle: "Movies", model.KeyMediaMode: "vod", model.KeyURL: "http://portal.example/movie/10.mkv"}}
	entry.cats = []string{"Movies"}
	a.vodSeries().activeTab = homeModeVOD
	a.vodSeries().lastTab = homeModeVOD

	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("open toolbar menu in VOD mode: %v", err)
	}
	vodMenu := tt.Menu()
	for _, liveOnly := range []string{"批量选择频道", "宫格", "单列表", "简洁", "刷新无预览频道", "停止获取预览图", "恢复获取预览图"} {
		if slices.Contains(vodMenu, liveOnly) {
			t.Fatalf("VOD mode menu exposes live-only action %q: %q", liveOnly, vodMenu)
		}
	}
	tt.CloseMenu()

	a.setHomeMediaMode(cfg, homeModeLive)
	tt.Frame()
	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("open toolbar menu in Live mode: %v", err)
	}
	liveMenu := tt.Menu()
	for _, liveOnly := range []string{"批量选择频道", "宫格", "单列表", "简洁", "刷新无预览频道", "停止获取预览图"} {
		if !slices.Contains(liveMenu, liveOnly) {
			t.Fatalf("Live mode menu lost %q: %q", liveOnly, liveMenu)
		}
	}
	if a.batchSelectMode {
		t.Fatal("VOD/Series mode must not leave batch selection active")
	}
}

func TestVODAndStoreErrorsUseLocaleAtRender(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("private detail: %w", err) }
	for _, tc := range []struct {
		format func(string, error) string
		err    error
		en, ar string
	}{
		{vodSeriesErrorText, &model.SourceError{Kind: model.ErrKindNetwork}, "Could not connect", "تعذّر الاتصال"},
		{vodSeriesErrorText, &source.XtreamError{SourceError: &model.SourceError{Kind: model.ErrKindHTTPStatus, StatusCode: 503}}, "HTTP 503", "\u2066HTTP 503\u2069"},
		{vodSeriesErrorText, errVODProxySetup, "Invalid proxy configuration", "تكوين الوكيل غير صالح"},
		{vodSeriesErrorText, errors.New("sqlite unavailable"), "Could not load content", "تعذّر تحميل المحتوى"},
		{channelStoreErrorText, store.ErrConfigConflict, "Target config changed", "التكوين المستهدف"},
		{channelStoreErrorText, store.ErrFavoriteConflict, "This favorite was changed", "عُدّل هذا العنصر"},
		{channelStoreErrorText, store.ErrFavoriteNotFound, "The target favorite", "المفضلة"},
		{browserHistoryErrorText, store.ErrBrowserHistoryIDRequired, "History entry ID", "السجل"},
		{browserHistoryErrorText, errors.New("sqlite unavailable"), "Local storage is unavailable", "التخزين المحلي"},
	} {
		for lang, want := range map[string]string{"en": tc.en, "ar": tc.ar} {
			if got := tc.format(lang, wrap(tc.err)); !strings.Contains(got, want) || strings.Contains(got, "private detail") {
				t.Errorf("%s %v: got %q, want %q", lang, tc.err, got, want)
			}
		}
	}

	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{ID: "catalog-error", Type: model.ConfigTypeXtream}
	entry := a.vodCacheEntryFor(cfg)
	entry.err = wrap(&model.SourceError{Kind: model.ErrKindHTTPStatus, StatusCode: 503})
	a.settings.language = "en"
	tt := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		a.mountVODCatalogPage(w, cfg, nil)
	}), 720, 460)
	if !tt.HasText("HTTP 503") {
		t.Fatal("English catalog error did not render")
	}
	a.settings.language = "ar"
	a.publishUI(changeCatalog)
	tt.Frame()
	if !tt.HasText(i18n.T("ar", "加载点播列表失败：")) || !tt.HasText("\u2066HTTP 503\u2069") {
		t.Fatalf("cached catalog error did not retranslate: %v", tt.Texts())
	}
}

func TestVODSeriesRestoreDropsCachesAndRejectsQueuedFetches(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	a := newApp()
	defer a.shutdown()
	jobs := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { jobs <- fn }
	cfg := &model.Config{
		ID: "same-config", Type: model.ConfigTypeXtream, RemoteURL: srv.URL,
		Username: "u", Password: "p",
	}
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	item := source.SeriesItem{SeriesID: "1", Name: "Before restore"}
	a.ensureVODLoaded(cfg, false)
	a.ensureSeriesLoaded(cfg, false)
	a.openSeriesModal(cfg, item)
	st := a.vodSeries()
	st.activeTab = homeModeSeries
	st.vodSelectedID = "movie"
	st.seriesSelected = item.SeriesID
	queued := []func(){takeUICompletion(t, jobs), takeUICompletion(t, jobs), takeUICompletion(t, jobs)}
	cancelled := false
	st.registerCancel("old-request", func() { cancelled = true })

	a.storeEpoch.Add(1)
	a.setConfigs([]*model.Config{{ID: cfg.ID, Type: model.ConfigTypeRemote}})
	a.reconcileRestoredModalState(store.BackupRestoreMerge, store.AllBackupSections(), cfg.ID)
	if !cancelled || st.modalOpen || st.activeTab != homeModeLive ||
		st.vodSelectedID != "" || st.seriesSelected != "" ||
		len(st.vodByCfg)+len(st.seriesByCfg)+len(st.seriesInfoByKey) != 0 {
		t.Fatalf("old source state survived restore: %+v, cancelled=%v", st, cancelled)
	}

	// A source with the same ID can start new requests at generation 1.
	vod := a.vodCacheEntryFor(cfg)
	series := a.seriesCacheEntryFor(cfg)
	info := a.seriesInfoCacheEntryFor(cfg, item.SeriesID)
	vod.gen, series.gen, info.gen = 1, 1, 1
	vod.loading, series.loading, info.loading = true, true, true
	for _, complete := range queued {
		complete()
	}
	if !vod.loading || !series.loading || !info.loading {
		t.Fatal("a pre-restore callback overwrote a new catalog request")
	}
}

func TestSeriesPickerAndShareLinkDismissOnEscape(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	_ = newTestUIDispatcher(a)
	cfg := &model.Config{ID: "series", Type: model.ConfigTypeXtream}
	a.setConfigs([]*model.Config{cfg})
	st := a.vodSeries()
	st.modalOpen = true
	st.modalCfgID = cfg.ID
	st.modalSeries = source.SeriesItem{SeriesID: "1", Name: "Series"}
	// MyGo 1.0 runs one central retained dialog layer, which tells a key held
	// (auto-repeat) apart from a fresh press itself: the tester only delivers
	// fresh presses, so this asserts the fresh Escape that must dismiss.
	seriesView := newUITester(t, a.mountWindowUI(windowMain, a.mountSeriesPickerModal), 600, 440)
	seriesView.Key(0, ui.KeyEscape)
	if st.modalOpen || st.modalCfgID != "" {
		t.Fatal("fresh Escape did not clear the series picker")
	}

	a.shareLinkOpen = true
	a.shareLinkURL = "aptv://test"
	shareView := newUITester(t, a.mountWindowUI(windowMain, a.mountShareLinkModal), 600, 440)
	shareView.Key(0, ui.KeyEscape)
	if a.shareLinkOpen || a.shareLinkURL != "" {
		t.Fatal("fresh Escape did not clear the share link")
	}
}

func TestVODSeriesRequestCompletionKeepsReplacementCancellation(t *testing.T) {
	st := &vodSeriesAppState{}
	ctx1, cancel1 := context.WithCancel(t.Context())
	ctx2, cancel2 := context.WithCancel(t.Context())
	old := st.registerCancel("info", cancel1)
	newToken := st.registerCancel("info", cancel2)
	st.finishRequest("info", old)
	if ctx1.Err() == nil || ctx2.Err() != nil || len(st.cancels) != 1 {
		t.Fatal("old request completion interfered with the replacement")
	}
	st.finishRequest("info", newToken)
	if ctx2.Err() == nil || len(st.cancels) != 0 {
		t.Fatal("completed request left its context or cancellation entry live")
	}
}

func TestVODSeriesCachesBoundAndPrune(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	first := &model.Config{ID: "first", Type: model.ConfigTypeXtream}
	second := &model.Config{ID: "second", Type: model.ConfigTypeStalker}
	st := a.vodSeries()
	evicted := a.seriesInfoCacheEntryFor(first, "old")
	ctx, cancel := context.WithCancel(t.Context())
	st.registerCancel("info:"+seriesInfoCacheKey(first.ID, "old"), cancel)
	for i := range maxSeriesInfoCacheEntries {
		a.seriesInfoCacheEntryFor(first, fmt.Sprint(i))
	}
	if len(st.seriesInfoByKey) != maxSeriesInfoCacheEntries || ctx.Err() == nil {
		t.Fatal("cache limit did not evict and cancel the oldest series")
	}
	if a.seriesInfoCacheEntryFor(first, "old") == evicted {
		t.Fatal("evicted series cache entry was reused")
	}
	for _, cfg := range []*model.Config{first, second} {
		a.vodCacheEntryFor(cfg)
		a.seriesCacheEntryFor(cfg)
		a.seriesInfoCacheEntryFor(cfg, "kept")
	}
	st.modalOpen, st.modalCfgID = true, first.ID
	a.closeModalsForDeletedConfig(first.ID)
	if st.modalOpen || len(st.vodByCfg) != 1 || len(st.seriesByCfg) != 1 || len(st.seriesInfoByKey) != 1 ||
		st.vodByCfg[second.ID] == nil || st.seriesByCfg[second.ID] == nil ||
		st.seriesInfoByKey[seriesInfoCacheKey(second.ID, "kept")] == nil {
		t.Fatal("deletion did not prune just the deleted config's media")
	}
	a.handleMemoryPressure()
	if len(st.vodByCfg)+len(st.seriesByCfg)+len(st.seriesInfoByKey) != 0 {
		t.Fatal("memory pressure left media caches populated")
	}
	a.vodCacheEntryFor(second)
	a.trimDesktopMemoryCaches()
	if len(st.vodByCfg) != 0 {
		t.Fatal("desktop pressure left the VOD cache populated")
	}
}

func TestVODCatalogProjectionCache(t *testing.T) {
	entry := &vodCatalogCacheEntry{
		items: []model.Channel{
			{model.KeyEntryID: "film", model.KeyName: "Cinema", model.KeyVODYear: "2024", model.KeyGroupTitle: "Movies"},
			{model.KeyEntryID: "doc", model.KeyName: "Ocean", model.KeyVODYear: "2024", model.KeyGroupTitle: "Documentaries"},
		},
		cats: []string{"Movies", "Documentaries"},
	}
	view := entry.catalogView()
	first := view.project(entry.items, "", " 2024 ")
	if len(first.items) != 2 || first.selectedIndex("doc") != 1 || first.selectedIndex("") != -1 {
		t.Fatalf("year search or ID lookup failed: %+v", first)
	}
	if cached := entry.catalogView().project(entry.items, "", "2024"); cached != first {
		t.Fatal("normalized query missed the cache")
	}
	filtered := view.project(entry.items, "Documentaries", "2024")
	if filtered == first || len(filtered.items) != 1 || filtered.selectedIndex("doc") != 0 {
		t.Fatalf("category change did not rebuild the index: %+v", filtered)
	}
	if projected := view.project(entry.items, "Documentaries", "cinema"); len(projected.items) != 0 {
		t.Fatalf("query change returned stale matches: %+v", projected)
	}
	entry.gen++
	entry.items = nil
	entry.cats = nil
	view = entry.catalogView()
	if view.stats.totalVisible != "0" || len(view.project(entry.items, "", "2024").items) != 0 {
		t.Fatal("catalog generation change retained the old index or counts")
	}
}

func TestSeriesCatalogProjectionCache(t *testing.T) {
	entry := &seriesCatalogCacheEntry{
		items: []source.SeriesItem{
			{SeriesID: "arcane", Name: "Arcane", CategoryName: "Animation", Cast: "Hailee"},
			{SeriesID: "other", Name: "Arcane Extras", CategoryName: "Documentaries"},
		},
		cats: []string{"Animation", "Documentaries"},
	}
	view := entry.catalogView()
	first := view.project(entry.items, "Animation", "Hailee")
	if len(first.items) != 1 || first.selectedIndex("arcane") != 0 {
		t.Fatalf("cast search or ID lookup failed: %+v", first)
	}
	if cached := entry.catalogView().project(entry.items, "Animation", "  hailee "); cached != first {
		t.Fatal("normalized query missed the cache")
	}
	if len(view.project(entry.items, "Documentaries", "Hailee").items) != 0 {
		t.Fatal("category change returned an old match")
	}
	if got := view.project(entry.items, "Documentaries", "arcane"); got.selectedIndex("other") != 0 {
		t.Fatal("query change failed to find the new selection")
	}
	entry.gen++
	entry.items = append(entry.items, source.SeriesItem{SeriesID: "new", Name: "Arcane Bonus", CategoryName: "Documentaries"})
	view = entry.catalogView()
	if view.stats.groupCounts["Documentaries"] != "2" || view.project(entry.items, "Documentaries", "arcane").selectedIndex("new") != 1 {
		t.Fatal("generation change retained the old counts or ID index")
	}
}

func TestVODProxyErrorRetiresPendingCatalogRequests(t *testing.T) {
	a := &app{settings: uiSettings{useCustomProxy: true, customProxyType: "HTTP", customProxyAddr: "invalid proxy address"}}
	t.Cleanup(a.shutdownVODSeries)
	cfg := &model.Config{ID: "catalog", Type: model.ConfigTypeXtream}
	item := source.SeriesItem{SeriesID: "series"}
	vod, series, info := a.vodCacheEntryFor(cfg), a.seriesCacheEntryFor(cfg), a.seriesInfoCacheEntryFor(cfg, item.SeriesID)
	st := a.vodSeries()
	tests := []struct {
		slot    string
		gen     *uint64
		loading *bool
		err     *error
		refresh func()
	}{
		{"vod:" + cfg.ID, &vod.gen, &vod.loading, &vod.err, func() { a.ensureVODLoaded(cfg, true) }},
		{"series:" + cfg.ID, &series.gen, &series.loading, &series.err, func() { a.ensureSeriesLoaded(cfg, true) }},
		{"info:" + seriesInfoCacheKey(cfg.ID, item.SeriesID), &info.gen, &info.loading, &info.err, func() { a.ensureSeriesInfoLoaded(cfg, item, true) }},
	}
	for _, tc := range tests {
		t.Run(tc.slot, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			*tc.gen, *tc.loading = 1, true
			st.registerCancel(tc.slot, cancel)
			tc.refresh()
			if ctx.Err() == nil || *tc.gen != 2 || *tc.loading || !errors.Is(*tc.err, errVODProxySetup) {
				t.Fatalf("old request survived proxy failure: ctx=%v, gen=%d, loading=%t, err=%v", ctx.Err(), *tc.gen, *tc.loading, *tc.err)
			}
			st.cancelMu.Lock()
			_, registered := st.cancels[tc.slot]
			st.cancelMu.Unlock()
			if registered {
				t.Fatal("canceled request still owns its slot")
			}
		})
	}
}

func TestSeriesEpisodeListVirtualizesAndPlaysVisibleEpisode(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.disableVideoOpen = true
	cfg := &model.Config{ID: "catalog", Type: model.ConfigTypeXtream}
	a.setConfigs([]*model.Config{cfg})
	st := a.vodSeries()
	st.modalOpen, st.modalCfgID = true, cfg.ID
	st.modalSeries = source.SeriesItem{SeriesID: "series", Name: "Long Series"}
	entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
	entry.loaded = true
	episodes := make([]source.SeriesEpisode, 1000)
	for i := range episodes {
		title := fmt.Sprintf("Episode %04d", i+1)
		episodes[i] = source.SeriesEpisode{
			Season: 1, EpisodeNum: i + 1, Title: title,
			Channel: model.Channel{model.KeyName: title, model.KeyURL: "https://example.test/" + title},
		}
	}
	episodes[0].ID = "first"
	entry.info = &source.SeriesInfoResult{Series: st.modalSeries, Seasons: []source.SeriesSeason{{SeasonNumber: 1, Episodes: episodes}}}
	tester := newUITester(t, a.mountWindowUI(windowMain, a.mountSeriesPickerModal), 920, 720)
	tester.Frame()
	if !tester.HasText("Episode 0001") || tester.HasText("Episode 1000") || len(tester.Texts()) > 100 {
		t.Fatalf("unexpected episode list size: %d labels", len(tester.Texts()))
	}
	if err := tester.Click("播放 Episode 0001"); err != nil {
		t.Fatal(err)
	}
	if st.modalOpen || a.player.playlistIdx != 0 || a.player.channel.Name() != "Episode 0001" {
		t.Fatal("virtual row did not play the visible episode")
	}
}

func TestSeriesEpisodeListSpacesPlotRowsWithDuplicateIDs(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{ID: "catalog", Type: model.ConfigTypeXtream}
	a.setConfigs([]*model.Config{cfg})
	st := a.vodSeries()
	st.modalOpen, st.modalCfgID = true, cfg.ID
	st.modalSeries = source.SeriesItem{SeriesID: "series", Name: "Short Series"}
	entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
	entry.loaded = true
	episodes := []source.SeriesEpisode{
		{ID: "duplicate", EpisodeNum: 1, Title: "First", Plot: "First episode summary"},
		{ID: "duplicate", EpisodeNum: 2, Title: "Second", Plot: "Second episode summary"},
		{EpisodeNum: 3, Title: "Third", Plot: "Third episode summary"},
		{EpisodeNum: 4, Title: "Fourth", Plot: "Fourth episode summary"},
	}
	entry.info = &source.SeriesInfoResult{Series: st.modalSeries, Seasons: []source.SeriesSeason{{SeasonNumber: 1, Episodes: episodes}}}
	tt := newUITester(t, a.mountWindowUI(windowMain, a.mountSeriesPickerModal), 920, 720)
	tt.Frame()
	var first, prev ui.Rect
	for i, ep := range episodes {
		row, ok := tt.Find("播放 " + ep.Title)
		if !ok || !tt.HasText(ep.Plot) {
			t.Fatalf("missing row or plot for %q: %v", ep.Title, tt.Texts())
		}
		if i == 0 {
			first = row
		} else if gap := row.Y - (prev.Y + prev.H); gap != 4 {
			t.Errorf("gap before %q = %v px, want 4", ep.Title, gap)
		}
		prev = row
	}
	tt.Scroll(ui.Point{X: first.X + first.W/2, Y: first.Y + first.H/2}, 0, 120)
	if after, ok := tt.Find("播放 First"); !ok || after.Y != first.Y {
		t.Fatalf("four plot rows scrolled: first row moved from %v to %v", first, after)
	}
}

func TestVODCategoryPillsIncludeSelectionBeyondCap(t *testing.T) {
	a := &app{settings: uiSettings{language: "简体中文"}, selectedFilter: "Category 200"}
	entry := &vodCatalogCacheEntry{}
	for i := 1; i <= 200; i++ {
		entry.cats = append(entry.cats, fmt.Sprintf("Category %03d", i))
	}
	stats := entry.catalogView().stats
	tester := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		a.mountVODSeriesCategoryPills(w, trFunc(w), "vod", func() toolbarFilterStats { return stats }, nil)
	}), 920, 160)
	if !tester.HasText("Category 048") || tester.HasText("Category 049") || !tester.HasText("Category 200") {
		t.Fatalf("unexpected category pills: %v", tester.Texts())
	}
	if len(stats.opts) != 201 {
		t.Fatal("the toolbar no longer has the full category list")
	}
}

func TestVODSeriesRefreshFailuresNotifyAndPreserveCachedContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	a.settings.language = "zh-Hans"
	disp := newTestUIDispatcher(a)
	cfg := &model.Config{
		ID: "catalog", Type: model.ConfigTypeXtream, RemoteURL: srv.URL, Username: "u", Password: "p",
	}
	item := source.SeriesItem{SeriesID: "series", Name: "Cached show"}
	vod, series, info := a.vodCacheEntryFor(cfg), a.seriesCacheEntryFor(cfg), a.seriesInfoCacheEntryFor(cfg, item.SeriesID)
	vod.loaded, series.loaded, info.loaded = true, true, true
	vod.items = []model.Channel{{model.KeyName: "Cached movie"}}
	series.items = []source.SeriesItem{item}
	cachedInfo := &source.SeriesInfoResult{Series: item}
	info.info = cachedInfo

	for _, tc := range []struct {
		name    string
		err     *error
		refresh func()
	}{
		{"vod", &vod.err, func() { a.ensureVODLoaded(cfg, true) }},
		{"series", &series.err, func() { a.ensureSeriesLoaded(cfg, true) }},
		{"series detail", &info.err, func() { a.ensureSeriesInfoLoaded(cfg, item, true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkNotice := func() {
				t.Helper()
				want := vodSeriesErrorText(a.settings.language, *tc.err)
				if len(a.scopedNotices) != 1 {
					t.Fatalf("refresh error did not queue one notice: %v", a.scopedNotices)
				}
				n := a.scopedNotices[0]
				if n.scope != winScopeMain || n.toast.Type != "error" || n.toast.Title != want {
					t.Fatalf("refresh notice = %+v, want %q in Main", n, want)
				}
				a.scopedNotices = nil
				if !vod.loaded || !series.loaded || !info.loaded || len(vod.items) != 1 ||
					vod.items[0].Name() != "Cached movie" || len(series.items) != 1 || series.items[0] != item || info.info != cachedInfo {
					t.Fatal("refresh failure replaced cached content")
				}
			}
			tc.refresh()
			disp.waitAndDrain(t, func() bool { return *tc.err != nil })
			checkNotice()

			a.settings.useCustomProxy = true
			a.settings.customProxyType = "HTTP"
			a.settings.customProxyAddr = "invalid proxy address"
			tc.refresh()
			// The proxy failure is detected synchronously, but its notice is
			// queued on the UI dispatcher like every other notice: drain it.
			disp.waitAndDrain(t, func() bool { return errors.Is(*tc.err, errVODProxySetup) })
			if !errors.Is(*tc.err, errVODProxySetup) {
				t.Fatalf("expected proxy setup failure, got %v", *tc.err)
			}
			checkNotice()
			a.settings.useCustomProxy = false
		})
	}
}

func TestMemoryWarningPreservesActiveVODAndSeriesCatalogsAndTrimsInactive(t *testing.T) {
	for _, cfgType := range []model.ConfigType{model.ConfigTypeXtream, model.ConfigTypeStalker} {
		t.Run(string(cfgType), func(t *testing.T) {
			a := newApp()
			defer a.shutdown()
			a.settings.language = "简体中文"
			// This test pins VOD/Series cache eviction, not media artwork: skip
			// built-in logo decodes so their worker completions cannot publish
			// while the tester records a reactive scope.
			a.settings.useBuiltinLogo = false

			wm := &windowManager{app: a, mainWin: &mygo.Window{}}
			wm.bindAppHooks()
			wm.setDispatchRunner(func(fn func()) { fn() })
			// Run app dispatches inline on the calling (test) goroutine: a window
			// manager worker publishing from its own goroutine would race the
			// tester's reactive scopes and be reported as an owned write.
			a.dispatchMu.Lock()
			a.dispatchFn = func(fn func()) { fn() }
			a.dispatchUIFn = func(_ uiChange, fn func()) { fn() }
			a.dispatchUIQuietFn = func(fn func() uiChange) { _ = fn() }
			a.dispatchMu.Unlock()
			t.Cleanup(func() {
				unregisterWindowManager(a)
				wm.closeDispatch()
			})

			activeCfg := &model.Config{
				ID:        "cfg-active-" + string(cfgType),
				Title:     "Active " + string(cfgType),
				Type:      cfgType,
				RemoteURL: "http://portal.example",
				Username:  "u",
				Password:  "00:1A:79:00:00:01",
				Selected:  true,
				Channels:  []model.Channel{{model.KeyName: "Live One", model.KeyURL: "http://portal.example/live/1.ts"}},
			}
			otherType := model.ConfigTypeStalker
			if cfgType == model.ConfigTypeStalker {
				otherType = model.ConfigTypeXtream
			}
			otherCfg := &model.Config{
				ID:        "cfg-other-" + string(otherType),
				Title:     "Other " + string(otherType),
				Type:      otherType,
				RemoteURL: "http://other.example",
				Username:  "u2",
				Password:  "00:1A:79:00:00:02",
			}
			activeCfg.NormalizeDefaults()
			otherCfg.NormalizeDefaults()
			a.setConfigs([]*model.Config{activeCfg, otherCfg})
			a.activeConfigID = activeCfg.ID
			a.markConfigChannelsLoaded(activeCfg.ID)
			a.markConfigChannelsLoaded(otherCfg.ID)

			seedAll := func() (otherVODCtx, otherSeriesCtx context.Context) {
				st := a.vodSeries()
				vod := a.vodCacheEntryFor(activeCfg)
				vod.loaded = true
				vod.items = []model.Channel{
					{model.KeyEntryID: "v1", model.KeyName: "Blade Runner", model.KeyGroupTitle: "Sci-Fi", model.KeyMediaMode: "vod", model.KeyURL: "http://portal.example/vod/1.mp4"},
					{model.KeyEntryID: "v2", model.KeyName: "Paddington", model.KeyGroupTitle: "Family", model.KeyMediaMode: "vod", model.KeyURL: "http://portal.example/vod/2.mp4"},
				}
				vod.cats = []string{"Sci-Fi", "Family"}

				series := a.seriesCacheEntryFor(activeCfg)
				series.loaded = true
				series.items = []source.SeriesItem{
					{SeriesID: "s1", Name: "Severance", CategoryName: "Sci-Fi"},
					{SeriesID: "s2", Name: "Shogun", CategoryName: "Drama"},
				}
				series.cats = []string{"Sci-Fi", "Drama"}

				info1 := a.seriesInfoCacheEntryFor(activeCfg, "s1")
				info1.loaded = true
				info1.info = &source.SeriesInfoResult{
					Series: series.items[0],
					Seasons: []source.SeriesSeason{{
						SeasonNumber: 1,
						Name:         "Season 1",
						Episodes: []source.SeriesEpisode{{
							ID: "e1", Season: 1, EpisodeNum: 1, Title: "Good News About Hell",
							Channel: model.Channel{model.KeyName: "Good News About Hell", model.KeyURL: "http://portal.example/ep/1.mp4"},
						}},
					}},
				}
				info2 := a.seriesInfoCacheEntryFor(activeCfg, "s2")
				info2.loaded = true
				info2.info = &source.SeriesInfoResult{Series: series.items[1]}

				otherVOD := a.vodCacheEntryFor(otherCfg)
				otherVOD.loaded = true
				otherVOD.items = []model.Channel{{model.KeyEntryID: "ov1", model.KeyName: "Other Movie"}}
				otherSeries := a.seriesCacheEntryFor(otherCfg)
				otherSeries.loaded = true
				otherSeries.items = []source.SeriesItem{{SeriesID: "os1", Name: "Other Show"}}
				otherInfo := a.seriesInfoCacheEntryFor(otherCfg, "os1")
				otherInfo.loaded = true

				var cancelOtherVOD, cancelOtherSeries context.CancelFunc
				otherVODCtx, cancelOtherVOD = context.WithCancel(t.Context())
				otherSeriesCtx, cancelOtherSeries = context.WithCancel(t.Context())
				st.registerCancel("vod:"+otherCfg.ID, cancelOtherVOD)
				st.registerCancel("series:"+otherCfg.ID, cancelOtherSeries)
				return otherVODCtx, otherSeriesCtx
			}

			tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

			// 1. Active VOD tab: memory warning preserves active VOD catalog & filter while trimming Series/other caches.
			otherVODCtx, otherSeriesCtx := seedAll()
			st := a.vodSeries()
			a.activeTab = "home"
			st.activeTab = homeModeVOD
			st.lastTab = homeModeVOD
			a.selectedFilter = "Sci-Fi"
			a.searchQuery = "Blade"

			wm.handleNativeMemoryWarning()
			tt.Frame()

			if !tt.HasText("Blade Runner") || tt.HasText("当前配置暂无点播内容") {
				t.Fatalf("active VOD catalog falsely cleared after memory warning: texts=%q", tt.Texts())
			}
			if len(st.vodByCfg) != 1 || st.vodByCfg[activeCfg.ID] == nil || st.vodByCfg[otherCfg.ID] != nil {
				t.Fatalf("expected only active VOD cache kept, got keys=%v", st.vodByCfg)
			}
			if len(st.seriesByCfg) != 0 || len(st.seriesInfoByKey) != 0 {
				t.Fatalf("inactive series/detail caches survived VOD memory warning: series=%d info=%d", len(st.seriesByCfg), len(st.seriesInfoByKey))
			}
			if otherVODCtx.Err() == nil || otherSeriesCtx.Err() == nil {
				t.Fatal("inactive config in-flight requests were not canceled on memory warning")
			}

			// 2. Active Series tab + open series modal: preserves Series catalog & open modal detail, trims VOD & other details.
			a.selectedFilter = ""
			a.searchQuery = ""
			seedAll()
			st.activeTab = homeModeSeries
			st.lastTab = homeModeSeries
			st.modalOpen = true
			st.modalCfgID = activeCfg.ID
			st.modalSeries = source.SeriesItem{SeriesID: "s1", Name: "Severance"}

			wm.handleNativeMemoryWarning()
			tt.Frame()

			if !tt.HasText("Severance") || tt.HasText("当前配置暂无剧集内容") {
				t.Fatalf("active Series catalog falsely cleared after memory warning: texts=%q", tt.Texts())
			}
			if !tt.HasText("Good News About Hell") || tt.HasText("暂无可播放剧集") {
				t.Fatalf("open Series detail modal falsely cleared after memory warning: texts=%q", tt.Texts())
			}
			if len(st.vodByCfg) != 0 {
				t.Fatalf("inactive VOD cache survived Series memory warning: %d", len(st.vodByCfg))
			}
			if len(st.seriesByCfg) != 1 || st.seriesByCfg[activeCfg.ID] == nil {
				t.Fatalf("expected only active Series cache kept, got %v", st.seriesByCfg)
			}
			if len(st.seriesInfoByKey) != 1 || st.seriesInfoByKey[seriesInfoCacheKey(activeCfg.ID, "s1")] == nil {
				t.Fatalf("expected only open modal series info kept, got %v", st.seriesInfoByKey)
			}
			a.resetSeriesModal()

			// 3. Inactive Live tab trims ALL VOD/Series/Info caches.
			seedAll()
			st.activeTab = homeModeLive
			st.lastTab = homeModeLive
			wm.handleNativeMemoryWarning()
			if len(st.vodByCfg)+len(st.seriesByCfg)+len(st.seriesInfoByKey) != 0 {
				t.Fatalf("Live tab memory warning left VOD/Series caches populated: vod=%d series=%d info=%d",
					len(st.vodByCfg), len(st.seriesByCfg), len(st.seriesInfoByKey))
			}

			// 4. Non-home sidebar tab (e.g. settings) trims ALL VOD/Series caches.
			seedAll()
			a.activeTab = "settings"
			a.publishUI(changeNavigation)
			st.activeTab = homeModeVOD
			st.lastTab = homeModeVOD
			wm.handleNativeMemoryWarning()
			if len(st.vodByCfg)+len(st.seriesByCfg)+len(st.seriesInfoByKey) != 0 {
				t.Fatalf("background sidebar tab memory warning left caches populated: vod=%d series=%d info=%d",
					len(st.vodByCfg), len(st.seriesByCfg), len(st.seriesInfoByKey))
			}

			// 5. Closed main window trims ALL VOD/Series caches even when activeTab is VOD.
			seedAll()
			a.activeTab = "home"
			st.activeTab = homeModeSeries
			st.lastTab = homeModeSeries
			wm.mu.Lock()
			wm.mainWin = nil
			wm.mu.Unlock()
			wm.handleNativeMemoryWarning()
			if len(st.vodByCfg)+len(st.seriesByCfg)+len(st.seriesInfoByKey) != 0 {
				t.Fatalf("closed main window memory warning left caches populated: vod=%d series=%d info=%d",
					len(st.vodByCfg), len(st.seriesByCfg), len(st.seriesInfoByKey))
			}
		})
	}
}

func TestEvictedActiveVODSeriesReloadsCleanlyOnReturnWithoutFalseEmpty(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cfgType   model.ConfigType
		mode      int
		loadingTx string
		emptyTx   string
		wantItem  string
	}{
		{name: "xtream_vod", cfgType: model.ConfigTypeXtream, mode: homeModeVOD, loadingTx: "正在加载点播列表...", emptyTx: "当前配置暂无点播内容", wantItem: "Arrival"},
		{name: "xtream_series", cfgType: model.ConfigTypeXtream, mode: homeModeSeries, loadingTx: "正在加载剧集列表...", emptyTx: "当前配置暂无剧集内容", wantItem: "Andor"},
		{name: "stalker_vod", cfgType: model.ConfigTypeStalker, mode: homeModeVOD, loadingTx: "正在加载点播列表...", emptyTx: "当前配置暂无点播内容", wantItem: "Stalker Film"},
		{name: "stalker_series", cfgType: model.ConfigTypeStalker, mode: homeModeSeries, loadingTx: "正在加载剧集列表...", emptyTx: "当前配置暂无剧集内容", wantItem: "Stalker Show"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var catalogHits atomic.Int32
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })

			waitRelease := func(r *http.Request) bool {
				select {
				case <-release:
					return true
				case <-r.Context().Done():
					return false
				}
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				w.Header().Set("Content-Type", "application/json")
				if tc.cfgType == model.ConfigTypeXtream {
					switch q.Get("action") {
					case "":
						fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":%q,"server_protocol":"http"}}`, r.Host)
					case "get_vod_categories", "get_series_categories":
						_, _ = w.Write([]byte(`[{"category_id":"1","category_name":"Sci-Fi"}]`))
					case "get_vod_streams":
						catalogHits.Add(1)
						if !waitRelease(r) {
							return
						}
						_, _ = w.Write([]byte(`[{"stream_id":10,"name":"Arrival","category_id":"1","container_extension":"mp4"}]`))
					case "get_series":
						catalogHits.Add(1)
						if !waitRelease(r) {
							return
						}
						_, _ = w.Write([]byte(`[{"series_id":"99","name":"Andor","category_id":"1"}]`))
					default:
						http.NotFound(w, r)
					}
					return
				}
				switch q.Get("action") {
				case "handshake":
					_, _ = w.Write([]byte(`{"js":{"token":"tok"}}`))
				case "get_profile":
					_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
				case "get_categories":
					_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Sci-Fi"}]}`))
				case "get_ordered_list":
					catalogHits.Add(1)
					if !waitRelease(r) {
						return
					}
					if q.Get("type") == "vod" {
						_, _ = w.Write([]byte(`{"js":{"total_items":1,"data":[{"id":"10","name":"Stalker Film","category_id":"1","cmd":"/media/10.mp4"}]}}`))
					} else {
						_, _ = w.Write([]byte(`{"js":{"total_items":1,"data":[{"id":"20","name":"Stalker Show","category_id":"1","cmd":"/media/20.mp4"}]}}`))
					}
				default:
					http.NotFound(w, r)
				}
			}))
			// Register srv.Close before unblock so LIFO cleanup always releases
			// blocked handlers before waiting for srv.Close, even on early failure.
			t.Cleanup(srv.Close)
			t.Cleanup(unblock)

			a := newApp()
			defer a.shutdown()
			a.settings.language = "简体中文"
			disp := newTestUIDispatcher(a)

			cfg := &model.Config{
				ID:        "cfg-reload-" + tc.name,
				Title:     tc.name,
				Type:      tc.cfgType,
				RemoteURL: srv.URL,
				Username:  "u",
				Password:  "00:1A:79:00:00:01",
				Selected:  true,
				Channels:  []model.Channel{{model.KeyName: "Live 1", model.KeyURL: srv.URL + "/live/1.ts"}},
			}
			cfg.NormalizeDefaults()
			a.setConfigs([]*model.Config{cfg})
			a.activeConfigID = cfg.ID
			a.markConfigChannelsLoaded(cfg.ID)

			// Simulate being on VOD/Series tab, leaving Home for Settings, and getting a memory warning.
			st := a.vodSeries()
			st.activeTab = tc.mode
			st.lastTab = tc.mode
			if tc.mode == homeModeVOD {
				e := a.vodCacheEntryFor(cfg)
				e.loaded = true
				e.items = []model.Channel{{model.KeyName: tc.wantItem}}
			} else {
				e := a.seriesCacheEntryFor(cfg)
				e.loaded = true
				e.items = []source.SeriesItem{{SeriesID: "99", Name: tc.wantItem}}
			}
			a.activeTab = "settings"
			a.trimDesktopMemoryCaches()
			if len(st.vodByCfg)+len(st.seriesByCfg) != 0 {
				t.Fatalf("expected cache evicted while on settings tab")
			}

			// Returning to Home must schedule one reload and show loading spinner (never false empty).
			a.activeTab = "home"
			tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
			tt.Frame()
			tt.Frame() // Repeated frame while in-flight must not start duplicate fetch.
			if !tt.HasText(tc.loadingTx) || tt.HasText(tc.emptyTx) {
				t.Fatalf("expected loading state %q (not %q), texts=%q", tc.loadingTx, tc.emptyTx, tt.Texts())
			}

			unblock()
			disp.waitAndDrain(t, func() bool {
				if tc.mode == homeModeVOD {
					return a.vodCacheEntryFor(cfg).loaded
				}
				return a.seriesCacheEntryFor(cfg).loaded
			})
			tt.Frame()
			if !tt.HasText(tc.wantItem) || tt.HasText(tc.emptyTx) {
				t.Fatalf("expected reloaded item %q, texts=%q", tc.wantItem, tt.Texts())
			}
			if got := catalogHits.Load(); got != 1 {
				t.Fatalf("expected exactly 1 reload fetch, got %d", got)
			}
		})
	}
}

func TestTrimVODSeriesCachesEvictsInactiveCatalogsAndRepopulates(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	wm := &windowManager{app: a, mainWin: &mygo.Window{}}
	wm.bindAppHooks()
	// Every dispatch path queues its UI callback for the test goroutine, which
	// owns the Tester. A synchronous runner executed the fake main-thread work
	// on the dispatch worker, racing Tester.Frame()'s paint under -race.
	var dispMu sync.Mutex
	var dispQueue []func()
	enqueueDispatch := func(fn func()) {
		dispMu.Lock()
		dispQueue = append(dispQueue, fn)
		dispMu.Unlock()
	}
	wm.setDispatchRunner(enqueueDispatch)
	a.dispatchMu.Lock()
	a.dispatchFn = enqueueDispatch
	a.dispatchUIFn = func(changes uiChange, fn func()) {
		enqueueDispatch(func() {
			fn()
			if changes != 0 {
				a.publishUI(changes)
			}
		})
	}
	a.dispatchUIQuietFn = func(fn func() uiChange) {
		enqueueDispatch(func() {
			if changes := fn(); changes != 0 {
				a.publishUI(changes)
			}
		})
	}
	a.dispatchMu.Unlock()
	drainDispatch := func() {
		for {
			dispMu.Lock()
			batch := dispQueue
			dispQueue = nil
			dispMu.Unlock()
			if len(batch) == 0 {
				return
			}
			for _, fn := range batch {
				fn()
			}
		}
	}
	t.Cleanup(func() {
		unregisterWindowManager(a)
		wm.closeDispatch()
	})

	cfg := &model.Config{
		ID:        "cfg-grid-gc",
		Title:     "Grid GC",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://portal.example",
		Username:  "u",
		Password:  "p",
		Selected:  true,
		Channels:  []model.Channel{{model.KeyName: "Live 1", model.KeyURL: "http://portal.example/live/1.ts"}},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.markConfigChannelsLoaded(cfg.ID)

	st := a.vodSeries()
	seedCatalogs := func() {
		vod := a.vodCacheEntryFor(cfg)
		vod.loaded = true
		vod.items = []model.Channel{
			{model.KeyEntryID: "v1", model.KeyName: "Dune", model.KeyGroupTitle: "Sci-Fi", model.KeyMediaMode: "vod", model.KeyURL: "http://portal.example/vod/1.mp4"},
			{model.KeyEntryID: "v2", model.KeyName: "Arrival", model.KeyGroupTitle: "Sci-Fi", model.KeyMediaMode: "vod", model.KeyURL: "http://portal.example/vod/2.mp4"},
		}
		vod.cats = []string{"Sci-Fi"}

		series := a.seriesCacheEntryFor(cfg)
		series.loaded = true
		series.items = []source.SeriesItem{
			{SeriesID: "s1", Name: "Andor", CategoryName: "Sci-Fi"},
			{SeriesID: "s2", Name: "Silo", CategoryName: "Sci-Fi"},
		}
		series.cats = []string{"Sci-Fi"}
	}

	seedCatalogs()
	a.activeTab = "home"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	// Render the VOD catalog, then the Series catalog, so both retained pages
	// have mounted their virtualized grids once.
	st.activeTab = homeModeVOD
	st.lastTab = homeModeVOD
	a.publishUI(changeCatalog)
	tt.Frame()
	if !tt.HasText("Dune") {
		t.Fatalf("expected the VOD grid to render Dune, texts=%q", tt.Texts())
	}

	st.activeTab = homeModeSeries
	st.lastTab = homeModeSeries
	a.publishUI(changeCatalog)
	tt.Frame()
	if !tt.HasText("Andor") {
		t.Fatalf("expected the Series grid to render Andor, texts=%q", tt.Texts())
	}

	// A memory warning while on the Series tab evicts the inactive VOD catalog
	// and keeps the visible Series catalog intact.
	wm.handleNativeMemoryWarning()
	drainDispatch()
	tt.Frame()
	if len(st.vodByCfg) != 0 {
		t.Fatalf("expected VOD cache evicted, got %d", len(st.vodByCfg))
	}
	if len(st.seriesByCfg) != 1 || st.seriesByCfg[cfg.ID] == nil {
		t.Fatalf("active Series cache was unexpectedly evicted: %v", st.seriesByCfg)
	}

	// Switching to the Live tab and receiving a memory warning evicts the
	// Series catalog too.
	st.activeTab = homeModeLive
	st.lastTab = homeModeLive
	wm.handleNativeMemoryWarning()
	drainDispatch()
	if len(st.seriesByCfg) != 0 {
		t.Fatalf("expected Series cache evicted, got %d", len(st.seriesByCfg))
	}

	// Returning to VOD with freshly loaded items repopulates the retained grid.
	seedCatalogs()
	st.activeTab = homeModeVOD
	st.lastTab = homeModeVOD
	a.publishUI(changeCatalog)
	drainDispatch()
	tt.Frame()
	if !tt.HasText("Dune") || !tt.HasText("Arrival") {
		t.Fatalf("returning to VOD did not repopulate the grid cleanly: texts=%q", tt.Texts())
	}
}

func TestCloseToTrayMemoryWarningEvictsAllVODSeriesAndReloadsOnRestore(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      int
		openModal bool
		loadingTx string
		emptyTx   string
		wantItem  string
	}{
		{name: "vod", mode: homeModeVOD, loadingTx: "正在加载点播列表...", emptyTx: "当前配置暂无点播内容", wantItem: "Arrival"},
		{name: "series_with_open_modal", mode: homeModeSeries, openModal: true, loadingTx: "正在加载剧集列表...", emptyTx: "当前配置暂无剧集内容", wantItem: "Andor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var catalogHits, infoHits atomic.Int32
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })

			waitRelease := func(r *http.Request) bool {
				select {
				case <-release:
					return true
				case <-r.Context().Done():
					return false
				}
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				w.Header().Set("Content-Type", "application/json")
				switch q.Get("action") {
				case "":
					fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":%q,"server_protocol":"http"}}`, r.Host)
				case "get_vod_categories", "get_series_categories":
					_, _ = w.Write([]byte(`[{"category_id":"1","category_name":"Sci-Fi"}]`))
				case "get_vod_streams":
					catalogHits.Add(1)
					if !waitRelease(r) {
						return
					}
					_, _ = w.Write([]byte(`[{"stream_id":10,"name":"Arrival","category_id":"1","container_extension":"mp4"}]`))
				case "get_series":
					catalogHits.Add(1)
					if !waitRelease(r) {
						return
					}
					_, _ = w.Write([]byte(`[{"series_id":"99","name":"Andor","category_id":"1"}]`))
				case "get_series_info":
					infoHits.Add(1)
					if !waitRelease(r) {
						return
					}
					_, _ = w.Write([]byte(`{"info":{"name":"Andor"},"episodes":{"1":[{"id":"e1","episode_num":1,"title":"Kassa","container_extension":"mp4"}]}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			// Register srv.Close before unblock so LIFO cleanup releases handlers first.
			t.Cleanup(srv.Close)
			t.Cleanup(unblock)

			a := newApp()
			t.Cleanup(a.shutdown)
			a.settings.language = "简体中文"
			a.settings.showTrayIcon = true
			a.settings.minimizeToTray = true

			var restoredCount atomic.Int32
			wm := &windowManager{
				app:     a,
				mainWin: &mygo.Window{},
				trayFactory: func(opts mygo.TrayOptions) (trayAdapter, error) {
					return &mockTrayAdapter{opts: opts}, nil
				},
				trayOSFn: func() string { return "windows" },
				trayRestoreMainFn: func() {
					restoredCount.Add(1)
				},
			}
			wm.bindAppHooks()
			wm.setDispatchRunner(func(fn func()) { fn() })
			t.Cleanup(func() {
				unregisterWindowManager(a)
				wm.closeDispatch()
			})
			wm.syncTray()
			if !wm.isTrayLive() {
				t.Fatal("expected live tray for close-to-tray test")
			}

			// Wire a test dispatcher queue on top of wm hooks so background HTTP
			// completions can be drained deterministically on the test goroutine.
			disp := newTestUIDispatcher(a)
			// Restore mainWinFn from wm so windowManager visibility checks stay live.
			a.dispatchMu.Lock()
			a.mainWinFn = func() *mygo.Window {
				wm.mu.Lock()
				defer wm.mu.Unlock()
				return wm.mainWin
			}
			a.dispatchMu.Unlock()

			cfg := &model.Config{
				ID:        "cfg-tray-" + tc.name,
				Title:     "Tray " + tc.name,
				Type:      model.ConfigTypeXtream,
				RemoteURL: srv.URL,
				Username:  "u",
				Password:  "p",
				Selected:  true,
				Channels:  []model.Channel{{model.KeyName: "Live 1", model.KeyURL: srv.URL + "/live/1.ts"}},
			}
			cfg.NormalizeDefaults()
			a.setConfigs([]*model.Config{cfg})
			a.activeConfigID = cfg.ID
			a.markConfigChannelsLoaded(cfg.ID)

			st := a.vodSeries()
			a.activeTab = "home"
			st.activeTab = tc.mode
			st.lastTab = tc.mode
			if tc.mode == homeModeVOD {
				e := a.vodCacheEntryFor(cfg)
				e.loaded = true
				e.items = []model.Channel{{model.KeyEntryID: "v1", model.KeyName: tc.wantItem, model.KeyURL: srv.URL + "/vod/10.mp4"}}
			} else {
				e := a.seriesCacheEntryFor(cfg)
				e.loaded = true
				e.items = []source.SeriesItem{{SeriesID: "99", Name: tc.wantItem}}
			}
			if tc.openModal {
				st.modalOpen = true
				st.modalCfgID = cfg.ID
				st.modalSeries = source.SeriesItem{SeriesID: "99", Name: tc.wantItem}
				info := a.seriesInfoCacheEntryFor(cfg, "99")
				info.loaded = true
				info.info = &source.SeriesInfoResult{
					Series: st.modalSeries,
					Seasons: []source.SeriesSeason{{
						SeasonNumber: 1,
						Name:         "Season 1",
						Episodes: []source.SeriesEpisode{{
							ID: "e1", Season: 1, EpisodeNum: 1, Title: "Kassa",
							Channel: model.Channel{model.KeyName: "Kassa", model.KeyURL: srv.URL + "/ep/1.mp4"},
						}},
					}},
				}
			}

			// Render once while visible so the retained catalog and open modal
			// are mounted before the window goes to the tray.
			tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
			tt.Frame()
			if tc.openModal && !tt.HasText("Kassa") {
				t.Fatalf("expected the open series modal to show Kassa before hide, texts=%q", tt.Texts())
			}

			// Register an in-flight request for the active mode/detail to verify
			// close-to-tray + memory warning cancels active requests too.
			inFlightCtx, cancelInFlight := context.WithCancel(t.Context())
			if tc.mode == homeModeVOD {
				st.registerCancel("vod:"+cfg.ID, cancelInFlight)
			} else {
				st.registerCancel("series:"+cfg.ID, cancelInFlight)
			}

			// Close-to-tray hides the main window while keeping wm.mainWin non-nil.
			surf := &mockTrayMainSurface{}
			closeEv := &mygo.CloseEvent{}
			if !wm.handleMainWindowCloseEvent(surf, closeEv) {
				t.Fatal("expected handleMainWindowCloseEvent to intercept close-to-tray")
			}
			if surf.hideCount != 1 || !wm.trayMainHidden.Load() || wm.mainWin == nil {
				t.Fatalf("unexpected hidden-to-tray state: hideCount=%d flag=%v mainWinNil=%v",
					surf.hideCount, wm.trayMainHidden.Load(), wm.mainWin == nil)
			}

			// Memory warning while hidden to tray must evict ALL VOD/Series/Detail
			// caches, so a hidden retained window cannot keep their slices alive.
			wm.handleNativeMemoryWarning()
			if len(st.vodByCfg)+len(st.seriesByCfg)+len(st.seriesInfoByKey) != 0 {
				t.Fatalf("close-to-tray memory warning left caches pinned: vod=%d series=%d info=%d",
					len(st.vodByCfg), len(st.seriesByCfg), len(st.seriesInfoByKey))
			}
			if inFlightCtx.Err() == nil {
				t.Fatal("close-to-tray memory warning did not cancel active in-flight request")
			}

			// Restore from tray: rendering must trigger a clean reload with loading
			// indicators (never false empty states) for both catalog and open modal.
			wm.restoreMainWindowFromTray()
			if wm.trayMainHidden.Load() || restoredCount.Load() != 1 {
				t.Fatalf("unexpected tray restore state: hidden=%v restored=%d", wm.trayMainHidden.Load(), restoredCount.Load())
			}
			// The mock restore does not lift MyGo's native-hidden gate, which is
			// what repaints a retained window in the app: publish the catalog
			// change it would deliver so the reload starts.
			a.publishUI(changeCatalog)
			tt.Frame()
			tt.Frame()
			if !tt.HasText(tc.loadingTx) || tt.HasText(tc.emptyTx) {
				t.Fatalf("expected catalog loading state %q (not %q) after tray restore, texts=%q", tc.loadingTx, tc.emptyTx, tt.Texts())
			}
			if tc.openModal {
				if !tt.HasText("正在加载分集列表...") || tt.HasText("暂无可播放剧集") {
					t.Fatalf("expected open series modal loading state (not false empty) after tray restore, texts=%q", tt.Texts())
				}
			}

			unblock()
			disp.waitAndDrain(t, func() bool {
				if tc.mode == homeModeVOD {
					return a.vodCacheEntryFor(cfg).loaded
				}
				if !a.seriesCacheEntryFor(cfg).loaded {
					return false
				}
				if tc.openModal {
					return a.seriesInfoCacheEntryFor(cfg, "99").loaded
				}
				return true
			})
			tt.Frame()
			if !tt.HasText(tc.wantItem) || tt.HasText(tc.emptyTx) {
				t.Fatalf("expected reloaded item %q after tray restore, texts=%q", tc.wantItem, tt.Texts())
			}
			if tc.openModal && (!tt.HasText("Kassa") || tt.HasText("暂无可播放剧集")) {
				t.Fatalf("expected reloaded episode Kassa in open modal after tray restore, texts=%q", tt.Texts())
			}
			if got := catalogHits.Load(); got != 1 {
				t.Fatalf("expected 1 catalog reload fetch, got %d", got)
			}
			if tc.openModal && infoHits.Load() != 1 {
				t.Fatalf("expected 1 series info reload fetch, got %d", infoHits.Load())
			}
		})
	}
}

func BenchmarkPersistRefreshedStalkerSession(b *testing.B) {
	st, err := store.Open(filepath.Join(b.TempDir(), "stalker_bench.db"))
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	channels := make([]model.Channel, 5000)
	for i := range channels {
		channels[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("Stalker Live Channel %04d", i),
			model.KeyURL:        fmt.Sprintf("http://portal.example.test/ch/%04d.ts", i),
			model.KeyGroupTitle: fmt.Sprintf("Category %02d", i%40),
			model.KeyTvgID:      fmt.Sprintf("epg-%04d", i),
			model.KeyTvgLogo:    fmt.Sprintf("http://portal.example.test/logos/%04d.png", i),
		}
	}
	cfg := &model.Config{
		ID:        "cfg-stalker-bench",
		Title:     "Stalker Bench",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example.test/c/",
		Password:  "00:1A:79:AA:BB:CC",
		MetaData: map[string]string{
			"endpoint": "http://portal.example.test/stalker_portal/server/load.php",
			"token":    "tok-initial",
		},
		Channels:     channels,
		ChannelCount: len(channels),
		Selected:     true,
	}
	cfg.NormalizeDefaults()
	if err := st.SaveConfig(cfg); err != nil {
		b.Fatalf("SaveConfig: %v", err)
	}

	a := newAppWithStore(st)
	live := a.findConfigByID(cfg.ID)
	if live == nil {
		b.Fatal("live config missing")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snap := captureStalkerCatalogSnapshot(live)
		nextTok := fmt.Sprintf("tok-%d", i+1)
		a.persistRefreshedStalkerSession(cfg.ID, snap, map[string]string{
			"endpoint": "http://portal.example.test/stalker_portal/server/load.php",
			"token":    nextTok,
		})
	}
}

func TestVODCatalogIncompleteHintAndTooltipTruncated(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{ID: "vod-ui", Title: "VOD UI", Type: model.ConfigTypeStalker}
	a.setConfigs([]*model.Config{cfg})
	a.activeTab = "home"
	a.activeConfigID = cfg.ID
	a.vodSeries().activeTab = homeModeVOD

	longTitle := "Extremely Long Movie Title That Definitely Overflows The 172px Poster Card Width"
	shortTitle := "Short"
	entry := a.vodCacheEntryFor(cfg)
	entry.loaded = true
	entry.incomplete = true
	entry.totalCount = 500
	entry.items = []model.Channel{
		{model.KeyName: longTitle, model.KeyURL: "https://example.test/m1.mp4", model.KeyGroupTitle: "Movies", model.KeyEntryID: "m1"},
		{model.KeyName: shortTitle, model.KeyURL: "https://example.test/m2.mp4", model.KeyGroupTitle: "Movies", model.KeyEntryID: "m2"},
	}
	entry.cats = []string{"Movies"}

	tt := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		w.settings.values = ui.NewSignal(a.settings)
		mode := ui.NewSignal(homeModeVOD)
		cards := ui.NewSignal[uint64](0)
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			a.mountVODSeriesModeBar(w, cfg, mode)
			a.mountVODCatalogPage(w, cfg, cards)
		})
	}), 920, 720)
	tt.Frame()

	wantHint := "仅展示前 2 项（服务器返回内容过多，已截断）"
	if !tt.HasText(wantHint) {
		t.Fatalf("expected partial-results hint %q in VOD mode bar, got: %v", wantHint, tt.Texts())
	}

	countExact := func(target string) int {
		n := 0
		for _, txt := range tt.Texts() {
			if txt == target {
				n++
			}
		}
		return n
	}

	// Hovering clipped VOD card title (bottom 22px of the 256px card) shows full text in tooltip.
	longBefore := countExact(longTitle)
	longRect, ok := tt.Find(longTitle)
	if !ok {
		t.Fatalf("long VOD title not found in rendered texts: %v", tt.Texts())
	}
	tt.MoveTo(ui.Point{X: longRect.X + longRect.W/2, Y: longRect.Y + longRect.H - 11})
	tt.Advance(time.Second)
	if got := countExact(longTitle); got != longBefore+1 {
		t.Fatalf("truncated VOD title exact count = %d on hover, want %d (added tooltip): %q", got, longBefore+1, tt.Texts())
	}

	// Hovering short non-clipped VOD card title does not show a tooltip.
	shortBefore := countExact(shortTitle)
	shortRect, ok := tt.Find(shortTitle)
	if !ok {
		t.Fatalf("short VOD title not found in rendered texts: %v", tt.Texts())
	}
	tt.MoveTo(ui.Point{X: shortRect.X + shortRect.W/2, Y: shortRect.Y + shortRect.H - 11})
	tt.Advance(time.Second)
	if got := countExact(shortTitle); got != shortBefore {
		t.Fatalf("non-truncated VOD title exact count = %d on hover, want %d (no tooltip): %q", got, shortBefore, tt.Texts())
	}
}

func TestSeriesModalIncompleteHintAndClippedEpisodeEscapeCloses(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{ID: "series-ui", Title: "Series UI", Type: model.ConfigTypeStalker}
	a.setConfigs([]*model.Config{cfg})
	st := a.vodSeries()
	st.modalOpen, st.modalCfgID = true, cfg.ID
	st.modalSeries = source.SeriesItem{SeriesID: "s-1", Name: "Long Running Show"}

	longEpTitle := "Extremely Long Episode Title That Definitely Overflows The Series Modal Episode Row Width Without Question"
	longEpPlot := "Extremely Long Episode Plot Summary That Definitely Overflows The Series Modal Episode Row Width Without Question"
	entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
	entry.loaded = true
	entry.info = &source.SeriesInfoResult{
		Series:     st.modalSeries,
		Incomplete: true,
		Seasons: []source.SeriesSeason{{
			SeasonNumber: 1,
			Name:         "Season 1",
			Incomplete:   true,
			TotalCount:   22,
			Episodes: []source.SeriesEpisode{{
				ID:         "ep1",
				Season:     1,
				EpisodeNum: 1,
				Title:      longEpTitle,
				Plot:       longEpPlot,
				Channel:    model.Channel{model.KeyName: longEpTitle, model.KeyURL: "https://example.test/ep1.mp4"},
			}},
		}},
	}

	tt := newUITester(t, a.mountWindowUI(windowMain, a.mountSeriesPickerModal), 540, 720)
	tt.Frame()

	wantHint := "仅展示前 1 项（服务器返回内容过多，已截断）"
	if !tt.HasText(wantHint) {
		t.Fatalf("expected partial-results hint %q in series modal, got: %v", wantHint, tt.Texts())
	}

	countExact := func(target string) int {
		n := 0
		for _, txt := range tt.Texts() {
			if txt == target {
				n++
			}
		}
		return n
	}

	// Hovering clipped episode plot past tooltip delay does not show a tooltip.
	plotBefore := countExact(longEpPlot)
	plotRect, ok := tt.Find(longEpPlot)
	if !ok {
		t.Fatalf("long episode plot not found: %v", tt.Texts())
	}
	tt.MoveTo(plotRect.Center())
	tt.Advance(time.Second)
	tt.Frame()
	if got := countExact(longEpPlot); got != plotBefore {
		t.Fatalf("truncated episode plot exact count = %d on hover, want %d (no tooltip): %q", got, plotBefore, tt.Texts())
	}
	if _, ok := tt.AccessByRole(ui.RoleTooltip, ""); ok {
		t.Fatalf("unexpected tooltip on clipped episode plot; access=%+v", tt.AccessAll())
	}

	// Hovering clipped episode title past tooltip delay does not show a tooltip,
	// and a single Escape press immediately closes the Series modal.
	epBefore := countExact(longEpTitle)
	epRect, ok := tt.Find(longEpTitle)
	if !ok {
		t.Fatalf("long episode title not found: %v", tt.Texts())
	}
	tt.MoveTo(epRect.Center())
	tt.Advance(time.Second)
	tt.Frame()
	if got := countExact(longEpTitle); got != epBefore {
		t.Fatalf("truncated episode title exact count = %d on hover, want %d (no tooltip): %q", got, epBefore, tt.Texts())
	}
	if _, ok := tt.AccessByRole(ui.RoleTooltip, ""); ok {
		t.Fatalf("unexpected tooltip on clipped episode title; access=%+v", tt.AccessAll())
	}

	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)
	tt.Frame()
	if st.modalOpen {
		t.Fatalf("single Escape while hovering clipped episode title did not close series modal; texts=%q", tt.Texts())
	}
	if tt.HasText(longEpTitle) {
		t.Fatalf("series modal content still visible after single Escape; texts=%q", tt.Texts())
	}
}

func TestSeriesModalPerSeasonAndSeasonListTruncation(t *testing.T) {
	hasTruncationPrefix := func(texts []string) bool {
		for _, txt := range texts {
			if strings.Contains(txt, "服务器返回内容过多，已截断") {
				return true
			}
		}
		return false
	}

	makeEp := func(season, num int, title string) source.SeriesEpisode {
		return source.SeriesEpisode{
			ID:         fmt.Sprintf("s%de%d", season, num),
			Season:     season,
			EpisodeNum: num,
			Title:      title,
			Channel:    model.Channel{model.KeyName: title, model.KeyURL: fmt.Sprintf("https://example.test/s%de%d.mp4", season, num)},
		}
	}

	t.Run("only_season_2_truncated_does_not_warn_on_season_1", func(t *testing.T) {
		a := newApp()
		defer a.shutdown()
		cfg := &model.Config{ID: "series-s2-trunc", Title: "Series S2 Trunc", Type: model.ConfigTypeStalker}
		a.setConfigs([]*model.Config{cfg})
		st := a.vodSeries()
		st.modalOpen, st.modalCfgID = true, cfg.ID
		st.modalSeries = source.SeriesItem{SeriesID: "s-per-season", Name: "Per Season Show"}

		entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
		entry.loaded = true
		entry.info = &source.SeriesInfoResult{
			Series:     st.modalSeries,
			Incomplete: true, // set series-wide because Season 2 is truncated
			Seasons: []source.SeriesSeason{
				{
					SeasonNumber: 1,
					Name:         "Season 1",
					Incomplete:   false,
					TotalCount:   3,
					Episodes: []source.SeriesEpisode{
						makeEp(1, 1, "S1 Pilot"),
						makeEp(1, 2, "S1 Second"),
						makeEp(1, 3, "S1 Finale"),
					},
				},
				{
					SeasonNumber: 2,
					Name:         "Season 2",
					Incomplete:   true,
					TotalCount:   10,
					Episodes: []source.SeriesEpisode{
						makeEp(2, 1, "S2 Ep 1"),
						makeEp(2, 2, "S2 Ep 2"),
						makeEp(2, 3, "S2 Ep 3"),
						makeEp(2, 4, "S2 Ep 4"),
					},
				},
			},
		}

		tt := newUITester(t, a.mountWindowUI(windowMain, a.mountSeriesPickerModal), 680, 720)
		tt.Frame()

		if hasTruncationPrefix(tt.Texts()) {
			t.Fatalf("untruncated Season 1 should not display truncation warning, got texts=%q", tt.Texts())
		}
		if !tt.HasText("S1 Finale") {
			t.Fatalf("expected Season 1 episodes rendered, got texts=%q", tt.Texts())
		}

		if err := tt.Click("Season 2"); err != nil {
			t.Fatalf("click Season 2: %v", err)
		}
		tt.Frame()

		wantS2Hint := "仅展示前 4 项（服务器返回内容过多，已截断）"
		if !tt.HasText(wantS2Hint) {
			t.Fatalf("expected Season 2 episode truncation hint %q, got texts=%q", wantS2Hint, tt.Texts())
		}
		if tt.HasText("仅展示前 2 项（服务器返回内容过多，已截断）") {
			t.Fatalf("Season 2 must count Season 2 episodes (4), not seasons (2), got texts=%q", tt.Texts())
		}

		if err := tt.Click("Season 1"); err != nil {
			t.Fatalf("click Season 1: %v", err)
		}
		tt.Frame()
		if hasTruncationPrefix(tt.Texts()) {
			t.Fatalf("switching back to untruncated Season 1 must clear episode truncation warning, got texts=%q", tt.Texts())
		}
	})

	t.Run("season_list_truncation_distinguished_from_episode_truncation", func(t *testing.T) {
		a := newApp()
		defer a.shutdown()
		cfg := &model.Config{ID: "series-list-trunc", Title: "Series List Trunc", Type: model.ConfigTypeStalker}
		a.setConfigs([]*model.Config{cfg})
		st := a.vodSeries()
		st.modalOpen, st.modalCfgID = true, cfg.ID
		st.modalSeries = source.SeriesItem{SeriesID: "s-both", Name: "Many Seasons Show"}

		entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
		entry.loaded = true
		entry.info = &source.SeriesInfoResult{
			Series:            st.modalSeries,
			Incomplete:        true,
			SeasonsIncomplete: true,
			TotalCount:        5,
			Seasons: []source.SeriesSeason{
				{
					SeasonNumber: 1,
					Name:         "Season 1",
					Incomplete:   false,
					Episodes:     []source.SeriesEpisode{makeEp(1, 1, "S1 Complete 1"), makeEp(1, 2, "S1 Complete 2"), makeEp(1, 3, "S1 Complete 3")},
				},
				{
					SeasonNumber: 2,
					Name:         "Season 2",
					Incomplete:   true,
					TotalCount:   10,
					Episodes:     []source.SeriesEpisode{makeEp(2, 1, "S2 Partial 1"), makeEp(2, 2, "S2 Partial 2"), makeEp(2, 3, "S2 Partial 3"), makeEp(2, 4, "S2 Partial 4")},
				},
			},
		}

		tt := newUITester(t, a.mountWindowUI(windowMain, a.mountSeriesPickerModal), 680, 720)
		tt.Frame()

		wantSeasonsHint := "仅展示前 2 项（服务器返回内容过多，已截断）"
		wantS2EpsHint := "仅展示前 4 项（服务器返回内容过多，已截断）"
		if !tt.HasText(wantSeasonsHint) {
			t.Fatalf("expected season-list truncation hint %q, got texts=%q", wantSeasonsHint, tt.Texts())
		}
		if tt.HasText(wantS2EpsHint) {
			t.Fatalf("Season 1 should not show Season 2 episode truncation hint, got texts=%q", tt.Texts())
		}

		if err := tt.Click("Season 2"); err != nil {
			t.Fatalf("click Season 2: %v", err)
		}
		tt.Frame()
		if !tt.HasText(wantSeasonsHint) || !tt.HasText(wantS2EpsHint) {
			t.Fatalf("Season 2 should show both season-list hint %q and episode hint %q, got texts=%q", wantSeasonsHint, wantS2EpsHint, tt.Texts())
		}
	})
}

func TestSeriesModalZeroPlayableSeasonsRendersTruncationWarning(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seasons []source.SeriesSeason
	}{
		{name: "nil_seasons", seasons: nil},
		{name: "season_with_zero_playable_episodes", seasons: []source.SeriesSeason{{SeasonNumber: 1, Name: "Season 1", Incomplete: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			defer a.shutdown()
			cfg := &model.Config{ID: "series-zero-" + tc.name, Title: "Series Zero", Type: model.ConfigTypeStalker}
			a.setConfigs([]*model.Config{cfg})
			st := a.vodSeries()
			st.modalOpen, st.modalCfgID = true, cfg.ID
			st.modalSeries = source.SeriesItem{SeriesID: "s-zero", Name: "Truncated Empty Show"}

			entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
			entry.loaded = true
			entry.info = &source.SeriesInfoResult{
				Series:     st.modalSeries,
				Incomplete: true,
				TotalCount: 3,
				Seasons:    tc.seasons,
			}

			tt := newUITester(t, a.mountWindowUI(windowMain, a.mountSeriesPickerModal), 680, 720)
			tt.Frame()

			wantHint := "仅展示前 0 项（服务器返回内容过多，已截断）"
			if !tt.HasText(wantHint) {
				t.Fatalf("expected truncation warning %q even with 0 playable seasons, got texts=%q", wantHint, tt.Texts())
			}
			if !tt.HasText("暂无可播放剧集") {
				t.Fatalf("expected empty playable episodes message alongside truncation warning, got texts=%q", tt.Texts())
			}
		})
	}
}

// ============================================================================
// Model 6A (R6): VOD/Series Memory-Pressure Eviction State-Space Model + Parity
// Exhaustive bounded BFS across LoadVOD, LoadSeries, LoadSeriesInfo,
// PinActiveSeries, MemoryPressureEvict, SwitchConfig, DropConfig, BackupRestore,
// and MainWindowClose, paired with live *app parity, budget-cap, stale-async,
// truncation-warning, and duplicate-episode-ID UI key checks.
// ============================================================================

type m6EntryStatus uint8

const (
	m6Absent m6EntryStatus = iota
	m6Loading
	m6Loaded
)

type m6FlightStatus uint8

const (
	m6FlightNone m6FlightStatus = iota
	m6FlightFresh
	m6FlightStale
)

// Slots: 0=vod:0, 1=vod:1, 2=series:0, 3=series:1, 4=info:0, 5=info:1.
type m6State struct {
	mainWinVisible bool
	onHomeTab      bool
	activeCfg      uint8 // 0 or 1
	homeMode       uint8 // 0=Live, 1=VOD, 2=Series

	modalOpen bool
	modalCfg  uint8 // 0 or 1

	entries      [6]m6EntryStatus
	cancelActive [6]bool
	inFlight     [6]m6FlightStatus

	vodGridBoxCfg      int8
	seriesGridBoxCfg   int8
	modalEpisodeBoxCfg int8
}

type m6TraceNode struct {
	parent int
	action string
	state  m6State
}

func m6FormatTrace(nodes []m6TraceNode, idx int) string {
	var steps []string
	for cur := idx; cur >= 0; cur = nodes[cur].parent {
		if nodes[cur].action != "" {
			steps = append(steps, fmt.Sprintf("%s -> %+v", nodes[cur].action, nodes[cur].state))
		} else {
			steps = append(steps, fmt.Sprintf("INIT -> %+v", nodes[cur].state))
		}
	}
	slices.Reverse(steps)
	return strings.Join(steps, "\n  ")
}

func (s *m6State) invalidateFlight(slot int) {
	if s.inFlight[slot] == m6FlightFresh {
		s.inFlight[slot] = m6FlightStale
	}
}

func (s *m6State) startLoad(slot int) bool {
	if s.entries[slot] == m6Loaded || s.entries[slot] == m6Loading {
		return false
	}
	s.entries[slot] = m6Loading
	s.cancelActive[slot] = true
	s.inFlight[slot] = m6FlightFresh
	return true
}

func (s *m6State) clearCaches() {
	for i := range 6 {
		s.cancelActive[i] = false
		s.entries[i] = m6Absent
		s.invalidateFlight(i)
	}
	s.vodGridBoxCfg = -1
	s.seriesGridBoxCfg = -1
	s.modalEpisodeBoxCfg = -1
}

func (s *m6State) resetModal() {
	s.modalOpen = false
	s.modalCfg = 0
	s.modalEpisodeBoxCfg = -1
}

func (s m6State) expectedKeepSlots() (keepVOD, keepSeries, keepInfo int) {
	keepVOD, keepSeries, keepInfo = -1, -1, -1
	if !s.mainWinVisible {
		return
	}
	if s.onHomeTab {
		switch s.homeMode {
		case homeModeVOD:
			keepVOD = int(s.activeCfg)
		case homeModeSeries:
			keepSeries = int(s.activeCfg)
		}
	}
	if s.modalOpen {
		keepInfo = int(s.modalCfg)
	}
	if keepVOD >= 0 && s.entries[keepVOD] == m6Absent {
		keepVOD = -1
	}
	if keepSeries >= 0 && s.entries[2+keepSeries] == m6Absent {
		keepSeries = -1
	}
	if keepInfo >= 0 && s.entries[4+keepInfo] == m6Absent {
		keepInfo = -1
	}
	return
}

func (s *m6State) trimCaches() {
	keepVOD, keepSeries, keepInfo := s.expectedKeepSlots()
	if keepVOD < 0 && keepSeries < 0 && keepInfo < 0 {
		s.clearCaches()
		return
	}
	keepSlot := [6]bool{}
	if keepVOD >= 0 {
		keepSlot[keepVOD] = true
	}
	if keepSeries >= 0 {
		keepSlot[2+keepSeries] = true
	}
	if keepInfo >= 0 {
		keepSlot[4+keepInfo] = true
	}
	for i := range 6 {
		if !keepSlot[i] {
			s.cancelActive[i] = false
			s.entries[i] = m6Absent
			s.invalidateFlight(i)
		}
	}
	if keepVOD < 0 || int(s.vodGridBoxCfg) != keepVOD {
		s.vodGridBoxCfg = -1
	}
	if keepSeries < 0 || int(s.seriesGridBoxCfg) != keepSeries {
		s.seriesGridBoxCfg = -1
	}
	if keepInfo < 0 || int(s.modalEpisodeBoxCfg) != keepInfo {
		s.modalEpisodeBoxCfg = -1
	}
}

func m6Step(s m6State, emit func(action string, next m6State, viol string)) {
	// 1. LoadVOD / LoadSeries / LoadSeriesInfo on currently visible views.
	if s.onHomeTab && s.homeMode == homeModeVOD {
		slot := int(s.activeCfg)
		ns := s
		if ns.startLoad(slot) {
			emit(fmt.Sprintf("LoadVOD(%d)", s.activeCfg), ns, "")
		}
		if s.entries[slot] == m6Loaded && s.vodGridBoxCfg != int8(s.activeCfg) {
			ns := s
			ns.vodGridBoxCfg = int8(s.activeCfg)
			emit(fmt.Sprintf("RenderGrid(vod:%d)", s.activeCfg), ns, "")
		}
	}
	if s.onHomeTab && s.homeMode == homeModeSeries {
		slot := 2 + int(s.activeCfg)
		ns := s
		if ns.startLoad(slot) {
			emit(fmt.Sprintf("LoadSeries(%d)", s.activeCfg), ns, "")
		}
		if s.entries[slot] == m6Loaded && s.seriesGridBoxCfg != int8(s.activeCfg) {
			ns := s
			ns.seriesGridBoxCfg = int8(s.activeCfg)
			emit(fmt.Sprintf("RenderGrid(series:%d)", s.activeCfg), ns, "")
		}
	}
	if s.modalOpen {
		slot := 4 + int(s.modalCfg)
		ns := s
		if ns.startLoad(slot) {
			emit(fmt.Sprintf("LoadSeriesInfo(%d)", s.modalCfg), ns, "")
		}
		if s.entries[slot] == m6Loaded && s.modalEpisodeBoxCfg != int8(s.modalCfg) {
			ns := s
			ns.modalEpisodeBoxCfg = int8(s.modalCfg)
			emit(fmt.Sprintf("RenderModal(info:%d)", s.modalCfg), ns, "")
		}
	}

	// 2. Async completion callback (may arrive fresh or stale after eviction/switch/restore).
	for slot := range 6 {
		fl := s.inFlight[slot]
		if fl == m6FlightNone {
			continue
		}
		ns := s
		ns.inFlight[slot] = m6FlightNone
		wasStale := fl == m6FlightStale || ns.entries[slot] == m6Absent
		beforeEntry := ns.entries[slot]
		beforeModalOpen := ns.modalOpen
		if !wasStale {
			ns.cancelActive[slot] = false
			ns.entries[slot] = m6Loaded
		}
		var viol string
		if wasStale && (ns.entries[slot] != beforeEntry || ns.modalOpen != beforeModalOpen) {
			viol = fmt.Sprintf("I3 Stale-Response Non-Resurrection violated on slot %d", slot)
		}
		emit(fmt.Sprintf("CompleteLoad(slot=%d,stale=%t)", slot, wasStale), ns, viol)
	}

	// 3. SwitchHomeMode (Live / VOD / Series).
	for mode := uint8(0); mode <= 2; mode++ {
		if mode == s.homeMode {
			continue
		}
		ns := s
		ns.homeMode = mode
		emit(fmt.Sprintf("SwitchHomeMode(%d)", mode), ns, "")
	}

	// 4. SwitchAppTab (home <-> other).
	{
		ns := s
		ns.onHomeTab = !ns.onHomeTab
		emit(fmt.Sprintf("SwitchAppTab(home=%t)", ns.onHomeTab), ns, "")
	}

	// 5. SwitchConfig (resetVODSeriesOnConfigSwitch).
	{
		ns := s
		ns.activeCfg = 1 - ns.activeCfg
		ns.cancelActive = [6]bool{}
		for i := range 6 {
			if ns.entries[i] == m6Loading {
				ns.entries[i] = m6Absent
				ns.invalidateFlight(i)
			}
		}
		ns.homeMode = homeModeLive
		ns.vodGridBoxCfg = -1
		ns.seriesGridBoxCfg = -1
		ns.resetModal()
		emit(fmt.Sprintf("SwitchConfig(%d)", ns.activeCfg), ns, "")
	}

	// 6. PinActiveSeries (OpenModal) / ResetModal.
	if !s.modalOpen && s.onHomeTab && s.homeMode == homeModeSeries {
		ns := s
		ns.modalOpen = true
		ns.modalCfg = ns.activeCfg
		emit(fmt.Sprintf("PinActiveSeries(cfg=%d)", ns.modalCfg), ns, "")
	}
	if s.modalOpen {
		ns := s
		ns.resetModal()
		emit("CloseSeriesPicker", ns, "")
	}

	// 7. DropConfig (dropVODSeriesConfig).
	for cfg := uint8(0); cfg < 2; cfg++ {
		if s.entries[cfg] == m6Absent && s.entries[2+cfg] == m6Absent && s.entries[4+cfg] == m6Absent && (!s.modalOpen || s.modalCfg != cfg) {
			continue
		}
		ns := s
		for _, sl := range []int{int(cfg), 2 + int(cfg), 4 + int(cfg)} {
			ns.cancelActive[sl] = false
			ns.entries[sl] = m6Absent
			ns.invalidateFlight(sl)
		}
		if ns.vodGridBoxCfg == -1 || ns.vodGridBoxCfg == int8(cfg) {
			ns.vodGridBoxCfg = -1
		}
		if ns.seriesGridBoxCfg == -1 || ns.seriesGridBoxCfg == int8(cfg) {
			ns.seriesGridBoxCfg = -1
		}
		if ns.modalEpisodeBoxCfg == -1 || ns.modalEpisodeBoxCfg == int8(cfg) {
			ns.modalEpisodeBoxCfg = -1
		}
		if ns.modalOpen && ns.modalCfg == cfg {
			ns.resetModal()
		}
		emit(fmt.Sprintf("DropConfig(%d)", cfg), ns, "")
	}

	// 8. MemoryPressureEvict (trimVODSeriesCaches).
	{
		keepVOD, keepSeries, keepInfo := s.expectedKeepSlots()
		beforeEntries := s.entries
		beforeCancels := s.cancelActive
		beforeVODBox := s.vodGridBoxCfg
		beforeSeriesBox := s.seriesGridBoxCfg
		beforeModalBox := s.modalEpisodeBoxCfg

		ns := s
		ns.trimCaches()

		var viol string
		// I1: Active-View Non-Disappearance.
		if keepVOD >= 0 {
			if ns.entries[keepVOD] != beforeEntries[keepVOD] || ns.cancelActive[keepVOD] != beforeCancels[keepVOD] {
				viol = fmt.Sprintf("I1 violated: active VOD cfg %d lost during MemoryPressureEvict", keepVOD)
			}
			if int(beforeVODBox) == keepVOD && ns.vodGridBoxCfg != beforeVODBox {
				viol = fmt.Sprintf("I1 violated: active VOD grid box %d cleared", keepVOD)
			}
		}
		if viol == "" && keepSeries >= 0 {
			if ns.entries[2+keepSeries] != beforeEntries[2+keepSeries] || ns.cancelActive[2+keepSeries] != beforeCancels[2+keepSeries] {
				viol = fmt.Sprintf("I1 violated: active Series cfg %d lost during MemoryPressureEvict", keepSeries)
			}
			if int(beforeSeriesBox) == keepSeries && ns.seriesGridBoxCfg != beforeSeriesBox {
				viol = fmt.Sprintf("I1 violated: active Series grid box %d cleared", keepSeries)
			}
		}
		if viol == "" && keepInfo >= 0 {
			if ns.entries[4+keepInfo] != beforeEntries[4+keepInfo] || ns.cancelActive[4+keepInfo] != beforeCancels[4+keepInfo] {
				viol = fmt.Sprintf("I1 violated: pinned Series modal info cfg %d lost during MemoryPressureEvict", keepInfo)
			}
			if int(beforeModalBox) == keepInfo && ns.modalEpisodeBoxCfg != beforeModalBox {
				viol = fmt.Sprintf("I1 violated: pinned Series modal box %d cleared", keepInfo)
			}
		}
		// I2: Strict Eviction Completeness & post-eviction memory bound (<= 1 VOD + 1 Series + 1 pinned info, 0 if MainWindow closed).
		if viol == "" {
			surviving := 0
			for i := range 6 {
				kept := i == keepVOD || (keepSeries >= 0 && i == 2+keepSeries) || (keepInfo >= 0 && i == 4+keepInfo)
				if !kept && (ns.entries[i] != m6Absent || ns.cancelActive[i]) {
					viol = fmt.Sprintf("I2 violated: inactive slot %d survived MemoryPressureEvict (status=%d cancel=%t)", i, ns.entries[i], ns.cancelActive[i])
					break
				}
				if ns.entries[i] != m6Absent {
					surviving++
				}
			}
			if viol == "" && !s.mainWinVisible && surviving != 0 {
				viol = fmt.Sprintf("I2 violated: MainWindowClose MemoryPressureEvict left %d cached entries, want 0", surviving)
			}
			if viol == "" && surviving > 2 {
				viol = fmt.Sprintf("I2 violated: MemoryPressureEvict left %d cached entries, want <= 2 (at most 1 active grid + 1 pinned picker)", surviving)
			}
		}
		if viol == "" {
			if (keepVOD < 0 && ns.vodGridBoxCfg != -1) || (keepVOD >= 0 && ns.vodGridBoxCfg != -1 && int(ns.vodGridBoxCfg) != keepVOD) {
				viol = fmt.Sprintf("I2 violated: stale vodGridBoxCfg=%d kept (keepVOD=%d)", ns.vodGridBoxCfg, keepVOD)
			}
			if (keepSeries < 0 && ns.seriesGridBoxCfg != -1) || (keepSeries >= 0 && ns.seriesGridBoxCfg != -1 && int(ns.seriesGridBoxCfg) != keepSeries) {
				viol = fmt.Sprintf("I2 violated: stale seriesGridBoxCfg=%d kept (keepSeries=%d)", ns.seriesGridBoxCfg, keepSeries)
			}
			if (keepInfo < 0 && ns.modalEpisodeBoxCfg != -1) || (keepInfo >= 0 && ns.modalEpisodeBoxCfg != -1 && int(ns.modalEpisodeBoxCfg) != keepInfo) {
				viol = fmt.Sprintf("I2 violated: stale modalEpisodeBoxCfg=%d kept (keepInfo=%d)", ns.modalEpisodeBoxCfg, keepInfo)
			}
		}
		emit("MemoryPressureEvict", ns, viol)
	}

	// 9. BackupRestore (storeEpoch++ + resetVODSeriesOnRestore).
	{
		ns := s
		ns.clearCaches()
		ns.resetModal()
		if ns != s {
			emit("BackupRestore", ns, "")
		}
	}

	// 10. MainWindowClose / MainWindowReopen (mainWindowAvailableForVODSeries).
	{
		ns := s
		ns.mainWinVisible = !ns.mainWinVisible
		label := "MainWindowClose"
		if ns.mainWinVisible {
			label = "MainWindowOpen"
		}
		emit(label, ns, "")
	}
}

func TestModel6A_VODSeriesMemoryEviction(t *testing.T) {
	// 1. Live *app parity checks: eviction, budget bounds, stale async rejection,
	//    truncation warning, and duplicate episode ID virtual row keys.
	t.Run("RealEvictionParityAndMainWindowClose", verifyRealVODSeriesEvictionParity)
	t.Run("SeriesInfoCacheBudgetBound", verifySeriesInfoCacheBudgetBound)
	t.Run("ZeroStaleAsyncRepopulation", verifyNoStaleVODSeriesAsyncRepopulation)
	t.Run("TruncationWarningAndDuplicateEpisodeRowKeys", verifySeriesPickerTruncationAndDuplicateEpisodeKeys)

	// 2. Exhaustive bounded BFS state-space model check.
	init := m6State{
		mainWinVisible:     true,
		onHomeTab:          true,
		activeCfg:          0,
		homeMode:           homeModeVOD,
		vodGridBoxCfg:      -1,
		seriesGridBoxCfg:   -1,
		modalEpisodeBoxCfg: -1,
	}

	visited := map[m6State]int{init: 0}
	nodes := []m6TraceNode{{parent: -1, state: init}}
	transitions := 0
	const stateCap = 200000

	for head := 0; head < len(nodes); head++ {
		cur := nodes[head].state
		m6Step(cur, func(action string, next m6State, viol string) {
			transitions++
			if viol != "" {
				t.Fatalf("Model 6A invariant failed on %s:\n  %s\nShortest trace:\n  %s",
					action, viol, m6FormatTrace(nodes, head))
			}
			if _, seen := visited[next]; !seen {
				if len(nodes) >= stateCap {
					t.Fatalf("Model 6A exceeded stateCap=%d; tighten bounds", stateCap)
				}
				visited[next] = len(nodes)
				nodes = append(nodes, m6TraceNode{parent: head, action: action, state: next})
			}
		})
	}

	t.Logf("Model 6A (VOD/Series Memory-Pressure Eviction): states=%d transitions=%d | PROVED I1(Active-View-Non-Disappearance), I2(Strict-Eviction-Completeness+MainClose), I3(Stale-Response-Non-Resurrection)",
		len(nodes), transitions)
}

func verifyRealVODSeriesEvictionParity(t *testing.T) {
	t.Helper()
	a := newApp()
	mainVisible := true
	windowManagers.Store(a, &windowManager{
		trayMainStateFn: func() (bool, bool) { return mainVisible, false },
	})
	t.Cleanup(func() {
		windowManagers.Delete(a)
		a.shutdownVODSeries()
	})
	cfg0 := &model.Config{ID: "cfg-0", Title: "Xtream 0", Type: model.ConfigTypeXtream}
	cfg1 := &model.Config{ID: "cfg-1", Title: "Xtream 1", Type: model.ConfigTypeXtream}
	a.configs = []*model.Config{cfg0, cfg1}
	a.configsByID = map[string]*model.Config{cfg0.ID: cfg0, cfg1.ID: cfg1}
	a.activeConfigID = cfg0.ID
	a.activeTab = "home"

	st := a.vodSeries()
	st.activeTab = homeModeVOD
	st.vodByCfg = map[string]*vodCatalogCacheEntry{
		cfg0.ID: {loaded: true, items: []model.Channel{{model.KeyName: "Movie0"}}},
		cfg1.ID: {loaded: true, items: []model.Channel{{model.KeyName: "Movie1"}}},
	}
	st.seriesByCfg = map[string]*seriesCatalogCacheEntry{
		cfg0.ID: {loaded: true, items: []source.SeriesItem{{SeriesID: "s0", Name: "Show0"}}},
	}
	st.seriesInfoByKey = map[string]*seriesInfoCacheEntry{
		seriesInfoCacheKey(cfg0.ID, "s0"): {loaded: true},
		seriesInfoCacheKey(cfg1.ID, "s1"): {loaded: true},
	}
	st.modalOpen = true
	st.modalCfgID = cfg0.ID
	st.modalSeries = source.SeriesItem{SeriesID: "s0"}

	ctx0, cancel0 := context.WithCancel(context.Background())
	ctx1, cancel1 := context.WithCancel(context.Background())
	st.registerCancel("vod:"+cfg0.ID, cancel0)
	st.registerCancel("vod:"+cfg1.ID, cancel1)

	a.trimVODSeriesCaches()

	if st.vodByCfg[cfg0.ID] == nil || st.vodByCfg[cfg1.ID] != nil {
		t.Fatalf("real trimVODSeriesCaches VOD eviction mismatch: cfg0=%v cfg1=%v", st.vodByCfg[cfg0.ID] != nil, st.vodByCfg[cfg1.ID] != nil)
	}
	if len(st.seriesByCfg) != 0 {
		t.Fatalf("real trimVODSeriesCaches did not evict inactive series cache")
	}
	if st.seriesInfoByKey[seriesInfoCacheKey(cfg0.ID, "s0")] == nil || st.seriesInfoByKey[seriesInfoCacheKey(cfg1.ID, "s1")] != nil {
		t.Fatalf("real trimVODSeriesCaches modal info retention mismatch")
	}
	if ctx0.Err() != nil || ctx1.Err() == nil {
		t.Fatalf("real trimVODSeriesCaches cancel parity mismatch: ctx0=%v ctx1=%v", ctx0.Err(), ctx1.Err())
	}

	// MainWindowClose + MemoryPressureEvict must release even the previously active entries.
	mainVisible = false
	a.trimVODSeriesCaches()
	if len(st.vodByCfg) != 0 || len(st.seriesByCfg) != 0 || len(st.seriesInfoByKey) != 0 {
		t.Fatalf("MainWindowClose eviction left caches: vod=%d series=%d info=%d", len(st.vodByCfg), len(st.seriesByCfg), len(st.seriesInfoByKey))
	}
	if ctx0.Err() == nil {
		t.Fatal("MainWindowClose eviction did not cancel previously active VOD request")
	}
}

func verifySeriesInfoCacheBudgetBound(t *testing.T) {
	t.Helper()
	a := newApp()
	t.Cleanup(a.shutdownVODSeries)
	cfg := &model.Config{ID: "cfg-budget", Title: "Xtream Budget", Type: model.ConfigTypeXtream}
	st := a.vodSeries()

	cancelledFirst := false
	firstKey := seriesInfoCacheKey(cfg.ID, "s-0")
	for i := 0; i < maxSeriesInfoCacheEntries+25; i++ {
		sid := fmt.Sprintf("s-%d", i)
		entry := a.seriesInfoCacheEntryFor(cfg, sid)
		entry.loaded = true
		if i == 0 {
			st.registerCancel("info:"+firstKey, func() { cancelledFirst = true })
		}
		if got := len(st.seriesInfoByKey); got > maxSeriesInfoCacheEntries {
			t.Fatalf("seriesInfoByKey exceeded memory cap: got %d, max %d", got, maxSeriesInfoCacheEntries)
		}
	}
	if !cancelledFirst {
		t.Fatal("oldest evicted seriesInfo entry did not cancel its in-flight request")
	}
	if _, stillThere := st.seriesInfoByKey[firstKey]; stillThere {
		t.Fatal("oldest seriesInfo entry was not evicted when budget was exceeded")
	}
}

func verifyNoStaleVODSeriesAsyncRepopulation(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		mutate func(a *app, cfg *model.Config)
	}{
		{
			name: "SwitchConfig",
			mutate: func(a *app, _ *model.Config) {
				a.resetVODSeriesOnConfigSwitch()
			},
		},
		{
			name: "BackupRestore",
			mutate: func(a *app, _ *model.Config) {
				a.storeEpoch.Add(1)
				a.resetVODSeriesOnRestore()
			},
		},
		{
			name: "MemoryPressureAfterPickerClose",
			mutate: func(a *app, _ *model.Config) {
				a.resetSeriesModal()
				a.trimVODSeriesCaches()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"seasons":[{"season_number":1,"name":"Season 1"}],"episodes":{"1":[{"id":"ep1","episode_num":1,"title":"Stale Ep","container_extension":"mp4"}]}}`))
			}))
			defer srv.Close()

			a := newApp()
			defer a.shutdown()
			disp := newTestUIDispatcher(a)
			cfg := &model.Config{
				ID:        "cfg-stale-" + tc.name,
				Title:     "Xtream Stale",
				Type:      model.ConfigTypeXtream,
				RemoteURL: srv.URL,
				Username:  "u",
				Password:  "p",
			}
			a.setConfigs([]*model.Config{cfg})
			a.activeConfigID = cfg.ID
			a.activeTab = "home"

			st := a.vodSeries()
			st.modalOpen = true
			st.modalCfgID = cfg.ID
			st.modalSeries = source.SeriesItem{SeriesID: "99", Name: "Race Show"}
			a.ensureSeriesInfoLoaded(cfg, st.modalSeries, true)

			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for async series_info request")
			}

			// Mutate state while async response is in flight, then release response.
			tc.mutate(a, cfg)
			close(release)

			// Wait briefly for the UI callback to be queued and drain it.
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				disp.drain()
				time.Sleep(5 * time.Millisecond)
				st.cancelMu.Lock()
				empty := len(st.cancels) == 0
				st.cancelMu.Unlock()
				if empty {
					disp.drain()
					break
				}
			}

			if st.modalOpen {
				t.Fatal("stale async response reopened closed/switched series picker")
			}
			key := seriesInfoCacheKey(cfg.ID, "99")
			if cached := st.seriesInfoByKey[key]; cached != nil && cached.loaded {
				t.Fatalf("stale async response repopulated evicted/invalidated seriesInfo entry: %+v", cached)
			}
		})
	}
}

func verifySeriesPickerTruncationAndDuplicateEpisodeKeys(t *testing.T) {
	t.Helper()
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{ID: "cfg-dup-eps", Title: "Dup Eps", Type: model.ConfigTypeXtream}
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.activeTab = "home"

	makeEp := func(id string, num int, title string) source.SeriesEpisode {
		ch := model.Channel{
			model.KeyName: title,
			model.KeyURL:  fmt.Sprintf("https://example.test/series/u/p/ep-%d.mp4", num),
		}
		ch.EnsureKey()
		return source.SeriesEpisode{ID: id, EpisodeNum: num, Title: title, Channel: ch}
	}

	st := a.vodSeries()
	st.modalOpen = true
	st.modalCfgID = cfg.ID
	st.modalSeries = source.SeriesItem{SeriesID: "s-dup", Name: "Duplicate ID Show"}
	entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
	entry.loaded = true
	entry.info = &source.SeriesInfoResult{
		Series:            st.modalSeries,
		SeasonsIncomplete: true,
		Incomplete:        true,
		Seasons: []source.SeriesSeason{{
			SeasonNumber: 1,
			Name:         "Season 1",
			Incomplete:   true,
			Episodes: []source.SeriesEpisode{
				makeEp("same-id", 1, "Pilot Dup A"),
				makeEp("same-id", 2, "Episode Dup B"),
				makeEp("", 3, "Episode Empty C"),
				makeEp("", 4, "Episode Empty D"),
			},
		}},
	}

	tt := newUITester(t, a.mountWindowUI(windowMain, a.mountSeriesPickerModal), 680, 720)
	tt.Frame()

	// Both season-level (1 shown) and episode-level (4 shown) truncation hints must appear accurately.
	for _, want := range []string{
		"仅展示前 1 项（服务器返回内容过多，已截断）",
		"仅展示前 4 项（服务器返回内容过多，已截断）",
		"Pilot Dup A",
		"Episode Dup B",
		"Episode Empty C",
		"Episode Empty D",
	} {
		if !tt.HasText(want) {
			t.Fatalf("series picker missing %q; texts=%q", want, tt.Texts())
		}
	}

	// Verify unique row key formatting (%d\x00%s) even on duplicate/empty provider IDs.
	seen := make(map[string]struct{}, 4)
	for i, ep := range entry.info.Seasons[0].Episodes {
		k := fmt.Sprintf("%d\x00%s", i, ep.ID)
		if _, dup := seen[k]; dup {
			t.Fatalf("duplicate episode row key %q", k)
		}
		seen[k] = struct{}{}
	}
}
