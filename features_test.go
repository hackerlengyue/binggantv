package main

import (
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/preview"
	"binggantv/internal/store"
	"binggantv/internal/subtitle"
)

func drainDispatchUntil(t *testing.T, ch <-chan func(), timeout time.Duration, done func() bool) {
	t.Helper()
	deadline := time.After(timeout)
	for !done() {
		select {
		case fn := <-ch:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for async UI dispatch condition")
		}
	}
}

func TestFullScanModalEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ch1.m3u8", "/ch3.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg1.ts\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	dispatchCh := make(chan func(), 64)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }
	a.httpClient = srv.Client()

	a.openScanModal()
	a.scanTemplate = srv.URL + "/ch(1-3).m3u8"
	a.scanMode = 0
	a.scanConcurrency = 3
	a.scanTimeout = 3

	tt := ui.NewTester(a.view, 1080, 720)
	if !tt.HasText("将展开 3 个候选地址") {
		t.Fatalf("expected candidate count hint, texts=%q", tt.Texts())
	}
	if err := tt.Click("开始扫描"); err != nil {
		t.Fatalf("click 开始扫描: %v", err)
	}
	drainDispatchUntil(t, dispatchCh, 10*time.Second, func() bool {
		return !a.scanRunning && len(a.scanResults) == 2
	})
	tt.Frame()
	if !tt.HasText("发现可用 2 条") {
		t.Fatalf("expected scan summary for 2 hits, texts=%q", tt.Texts())
	}

	// Save scan hits as a new persisted local config.
	if err := tt.Click("全部添加"); err != nil {
		t.Fatalf("click 全部添加: %v", err)
	}
	drainDispatchUntil(t, dispatchCh, 5*time.Second, func() bool {
		return !a.scanModalOpen && len(a.configs) == 1
	})
	if a.configs[0].ChannelCount != 2 {
		t.Fatalf("expected 2 saved channels, got %d", a.configs[0].ChannelCount)
	}
	reloaded, err := st.ListConfigs()
	if err != nil || len(reloaded) != 1 || len(reloaded[0].Channels) != 2 {
		t.Fatalf("expected 2 persisted scan channels, err=%v got=%+v", err, reloaded)
	}
}

func TestPlayerEPGCatchupFusionAndSubtitleOverlay(t *testing.T) {
	now := time.Now().UTC()
	pastStart := now.Add(-2 * time.Hour).Format("20060102150405 +0000")
	pastStop := now.Add(-1 * time.Hour).Format("20060102150405 +0000")
	curStart := now.Add(-20 * time.Minute).Format("20060102150405 +0000")
	curStop := now.Add(40 * time.Minute).Format("20060102150405 +0000")

	xmltv := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="cctv1"><display-name>CCTV-1</display-name></channel>
  <programme start="%s" stop="%s" channel="cctv1"><title>早间新闻</title><desc>昨日回看测试</desc></programme>
  <programme start="%s" stop="%s" channel="cctv1"><title>新闻联播</title><desc>正在直播测试</desc></programme>
</tv>`, pastStart, pastStop, curStart, curStop)

	epgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(xmltv))
	}))
	defer epgSrv.Close()

	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	dispatchCh := make(chan func(), 32)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }
	a.httpClient = epgSrv.Client()
	a.settings.epgDefaultURL = epgSrv.URL + "/guide.xml"
	a.settings.epgBackupURL1 = ""
	a.settings.lookBackReplacePLTV = true

	cfg := &model.Config{
		ID:            "cfg-epg",
		Title:         "EPG 测试源",
		Type:          model.ConfigTypeLocal,
		Catchup:       "default",
		CatchupSource: "http://live.example/PLTV/88888888/224/3221225/index.m3u8?playseek=${(b)yyyyMMddHHmmss}-${(e)yyyyMMddHHmmss}",
		Channels: []model.Channel{
			{
				model.KeyName:       "CCTV-1 综合",
				model.KeyURL:        "http://live.example/PLTV/88888888/224/3221225/index.m3u8",
				model.KeyTvgID:      "cctv1",
				model.KeyGroupTitle: "央视",
			},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	a.openChannelInPlayerFromConfig(cfg.ID, a.configs[0].Channels[0], a.configs[0].Channels, 0)
	a.loadPlayerEPGAsync()
	drainDispatchUntil(t, dispatchCh, 5*time.Second, func() bool {
		return !a.player.epgLoading && a.player.epgResult != nil
	})
	if len(a.player.epgResult.Programs) != 2 {
		t.Fatalf("expected 2 EPG programmes, got %d (attempts=%+v)", len(a.player.epgResult.Programs), a.player.epgResult.Attempts)
	}

	a.player.drawerOpen = true
	a.player.drawerTab = 1
	pt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	if !pt.HasText("新闻联播") || !pt.HasText("直播中") || !pt.HasText("回看") {
		t.Fatalf("expected live EPG programme & catchup button, texts=%q", pt.Texts())
	}

	// Open diagnostics panel.
	if err := pt.Click("诊断"); err != nil {
		t.Fatalf("click 诊断: %v", err)
	}
	if !pt.HasText("EPG 加载诊断详情") || !pt.HasText("命中字段") {
		t.Fatalf("expected EPG diagnostics breakdown, texts=%q", pt.Texts())
	}

	// Trigger catchup playback and verify PLTV->TVOD rewrite & back-to-live button.
	a.startCatchupPlayback(a.player.epgResult.Programs[0])
	if a.player.lookback == nil || !strings.Contains(a.player.lookback.CatchupURL, "/TVOD/") {
		t.Fatalf("expected PLTV->TVOD catchup URL, got %+v", a.player.lookback)
	}
	pt.Frame()
	if !pt.HasText("返回直播") {
		t.Fatalf("expected 返回直播 button in catchup mode, texts=%q", pt.Texts())
	}
	if err := pt.Click("返回直播"); err != nil {
		t.Fatalf("click 返回直播: %v", err)
	}
	if a.player.lookback != nil {
		t.Fatalf("expected lookback session cleared after returning to live")
	}

	// FusionSync calibration persists to SQLite.
	a.player.drawerTab = 0
	pt.Frame()
	if err := pt.Click("+100"); err != nil {
		t.Fatalf("click +100: %v", err)
	}
	cal, ok, err := st.GetFusionCalibration(a.activeRouteFusionCalibrationKey(a.player.channel))
	if err != nil || !ok || cal.AudioDelayMs != 100 {
		t.Fatalf("expected persisted Fusion calibration +100ms, ok=%v cal=%+v err=%v", ok, cal, err)
	}

	// Bilingual AI subtitle overlay renders translated & original lines.
	a.player.subtitleMode = 3
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{
		{ID: 1, Original: "Breaking news tonight", Translated: "今晚突发新闻", Final: true},
	}
	pt.Frame()
	if !pt.HasText("今晚突发新闻") || !pt.HasText("Breaking news tonight") {
		t.Fatalf("expected bilingual subtitle overlay lines, texts=%q", pt.Texts())
	}
	a.settings.subTranslationMode = "仅译文"
	pt.Frame()
	if !pt.HasText("今晚突发新闻") || pt.HasText("Breaking news tonight") {
		t.Fatalf("expected translated-only subtitle overlay, texts=%q", pt.Texts())
	}
	if cur, _ := epg.FindNowNext(a.player.epgResult.Programs, now); cur == nil || cur.Title != "新闻联播" {
		t.Fatalf("expected FindNowNext current programme 新闻联播, got %+v", cur)
	}
}

func TestChannelManagementCategoriesBatchOrderRecentlyAndDeepLink(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"

	cfg1 := &model.Config{
		ID:    "cfg-a",
		Title: "配置甲",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "央视1", model.KeyURL: "http://a.example/1.m3u8", model.KeyGroupTitle: "央视"},
			{model.KeyName: "卫视1", model.KeyURL: "http://a.example/2.m3u8", model.KeyGroupTitle: "卫视"},
			{model.KeyName: "体育1", model.KeyURL: "http://a.example/3.m3u8", model.KeyGroupTitle: "体育"},
		},
	}
	cfg2 := &model.Config{
		ID:    "cfg-b",
		Title: "配置乙",
		Type:  model.ConfigTypeBlank,
	}
	if err := a.saveAndActivateConfig(cfg1, true); err != nil {
		t.Fatalf("save cfg1: %v", err)
	}
	if err := a.saveAndActivateConfig(cfg2, false); err != nil {
		t.Fatalf("save cfg2: %v", err)
	}

	// 1. Category ban hides banned category channels everywhere on Channels page.
	a.toggleBanCategory(a.findConfigByID("cfg-a"), "体育")
	tt := ui.NewTester(a.view, 1080, 720)
	if tt.HasText("体育1") {
		t.Fatalf("expected banned category channel 体育1 hidden from Channels page, texts=%q", tt.Texts())
	}
	if !tt.HasText("央视1") || !tt.HasText("卫视1") {
		t.Fatalf("expected unbanned channels visible, texts=%q", tt.Texts())
	}
	reloadedCfg, _ := st.GetConfig("cfg-a")
	if len(reloadedCfg.BanCategoryList) != 1 || reloadedCfg.BanCategoryList[0] != "体育" {
		t.Fatalf("expected BanCategoryList persisted, got %+v", reloadedCfg.BanCategoryList)
	}

	// 2. Batch move group & batch delete via SQLite CAS.
	liveCfg := a.findConfigByID("cfg-a")
	ch0ID := liveCfg.Channels[0].EntryID()
	ch1ID := liveCfg.Channels[1].EntryID()
	if err := a.batchMoveChannelsGroup("cfg-a", map[string]bool{ch0ID: true}, "精选"); err != nil {
		t.Fatalf("batchMoveChannelsGroup: %v", err)
	}
	if a.findConfigByID("cfg-a").Channels[0].Group() != "精选" {
		t.Fatalf("expected moved group 精选, got %q", a.findConfigByID("cfg-a").Channels[0].Group())
	}
	if err := a.batchDeleteChannelsFromConfig("cfg-a", map[string]bool{ch1ID: true}); err != nil {
		t.Fatalf("batchDeleteChannelsFromConfig: %v", err)
	}
	if len(a.findConfigByID("cfg-a").Channels) != 2 {
		t.Fatalf("expected 2 remaining channels after batch delete, got %d", len(a.findConfigByID("cfg-a").Channels))
	}

	// 3. Reorder configs & favorites persist across store reload.
	a.moveConfigOrder("cfg-b", -1)
	if a.configs[0].ID != "cfg-b" {
		t.Fatalf("expected cfg-b moved to index 0, got %s", a.configs[0].ID)
	}
	cfgsReloaded, _ := st.ListConfigs()
	if cfgsReloaded[0].ID != "cfg-b" {
		t.Fatalf("expected persisted config order cfg-b first, got %s", cfgsReloaded[0].ID)
	}

	_ = a.toggleFavorite(a.findConfigByID("cfg-a").Channels[0])
	_ = a.toggleFavorite(a.findConfigByID("cfg-a").Channels[1])
	secondKey := a.favorites[1].Key
	a.moveFavoriteOrder(secondKey, -1)
	if a.favorites[0].Key != secondKey {
		t.Fatalf("expected reordered favorite at index 0")
	}
	favsReloaded, _ := st.ListFavorites()
	if favsReloaded[0].Key != secondKey {
		t.Fatalf("expected persisted favorite order, got %+v", favsReloaded)
	}

	// 4. Recently Played strip renders and clears cleanly.
	a.settings.showRecently = true
	a.openChannelInPlayerFromConfig("cfg-a", a.findConfigByID("cfg-a").Channels[0], a.findConfigByID("cfg-a").Channels, 0)
	tt.Frame()
	if !tt.HasText("最近播放") || !tt.HasText("清空") {
		t.Fatalf("expected Recently Played strip on Channels page, texts=%q", tt.Texts())
	}
	if err := tt.Click("清空"); err != nil {
		t.Fatalf("click 清空 recently played: %v", err)
	}
	if len(a.recentPlayed) != 0 {
		t.Fatalf("expected recently played cleared, got %d", len(a.recentPlayed))
	}

	// 5. Deep links prefill Xtream / Stalker / Remote forms and open play URLs.
	a.handleDeepLink("aptv://xtream?url=http://xt.example:8080&username=alice&password=secret&title=我的Xtream")
	if !a.addModalOpen || a.addTabIndex != 4 || a.formUsername != "alice" || a.formTitle != "我的Xtream" {
		t.Fatalf("xtream deep link prefill mismatch: open=%v tab=%d user=%q title=%q", a.addModalOpen, a.addTabIndex, a.formUsername, a.formTitle)
	}
	a.handleDeepLink("aptv://play?url=http://stream.example/live.m3u8&name=快播频道&ua=CustomDL")
	if a.player.channel.Name() != "快播频道" || a.player.channel[model.KeyHTTPUserAgent] != "CustomDL" {
		t.Fatalf("play deep link mismatch: %+v", a.player.channel)
	}
}

func TestSettingsProxyCRUDUAExpressionCacheClearAndI18n(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	// 1. Named Proxy CRUD + config ProxyID binding + cascade clear on delete.
	a.proxyFormName = "香港节点"
	a.proxyFormType = "SOCKS5"
	a.proxyFormHost = "127.0.0.1"
	a.proxyFormPort = "1080"
	a.saveUserProxyForm()
	if len(a.userProxies) != 1 || a.userProxies[0].DisplayName() != "香港节点" {
		t.Fatalf("expected saved user proxy, got %+v", a.userProxies)
	}
	proxyID := a.userProxies[0].ID

	cfg := &model.Config{
		ID:      "cfg-proxy",
		Title:   "代理配置",
		Type:    model.ConfigTypeRemote,
		ProxyID: proxyID,
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	resolvedProxy, err := a.resolveProxyURLForChannel(a.findConfigByID("cfg-proxy"), model.Channel{model.KeyURL: "http://live.example/a.m3u8"})
	if err != nil || resolvedProxy != "socks5://127.0.0.1:1080" {
		t.Fatalf("expected config-bound proxy socks5://127.0.0.1:1080, got %q (err=%v)", resolvedProxy, err)
	}
	if c, err := a.httpClientForConfig(a.findConfigByID("cfg-proxy")); err != nil || c == nil {
		t.Fatalf("httpClientForConfig failed: %v", err)
	}
	a.deleteUserProxy(proxyID)
	if len(a.userProxies) != 0 || a.findConfigByID("cfg-proxy").ProxyID != "" {
		t.Fatalf("expected proxy deleted and config ProxyID cleared")
	}

	// 2. UA random expression & 4-layer header precedence (global customHTTPHeaders UA must not shadow channel UA).
	a.settings.customUserAgent = "Kankan/(1|2)-[0-9]{3}"
	if err := netx.ValidateUAExpr(a.settings.customUserAgent); err != nil {
		t.Fatalf("expected valid UA expr: %v", err)
	}
	a.settings.customHTTPHeaders = "User-Agent=GlobalOverrideUA\nX-Global=1"
	ch := model.Channel{
		model.KeyName:          "Ch",
		model.KeyURL:           "http://example.com/live.m3u8",
		model.KeyHTTPUserAgent: "ChannelSpecificUA",
	}
	ua, _, hdrs := a.resolveChannelHeaders(nil, ch)
	if ua != "ChannelSpecificUA" {
		t.Fatalf("expected channel UA override, got %q", ua)
	}
	for k := range hdrs {
		if strings.EqualFold(k, "User-Agent") {
			t.Fatalf("global User-Agent leaked into headers map: %+v", hdrs)
		}
	}

	// 3. Settings Cache Clear buttons & Language switch (i18n).
	a.settingsCategoryID = "cache"
	stView := ui.NewTester(a.settingsWindowView, 860, 620)
	if err := stView.Click("清除预览图缓存"); err != nil {
		t.Fatalf("click clear preview cache: %v", err)
	}
	if err := stView.Click("清除台标缓存"); err != nil {
		t.Fatalf("click clear icon cache: %v", err)
	}
	if err := stView.Click("清除 EPG 缓存"); err != nil {
		t.Fatalf("click clear epg cache: %v", err)
	}

	a.settings.language = "English"
	ttMain := ui.NewTester(a.view, 1080, 720)
	if !ttMain.HasText("Channels") || !ttMain.HasText("Favorites") || !ttMain.HasText("Configs") || !ttMain.HasText("Settings") {
		t.Fatalf("expected English sidebar labels after language switch, texts=%q", ttMain.Texts())
	}
}

func TestDLNAReceiverAndControllerIntegration(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	a.dlnaRecv = &dlna.Receiver{
		FriendlyName: "kankan-test-recv",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		OnReceive: func(media dlna.ReceivedMedia) {
			a.dispatch(func() {
				if media.URL != "" {
					ch := model.Channel{model.KeyName: media.Title, model.KeyURL: media.URL}
					ch.EnsureKey()
					a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
				}
			})
		},
	}
	a.startDLNAReceiver()
	defer a.stopDLNAReceiver()
	if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
		t.Fatalf("expected DLNA receiver running, err=%q", a.dlnaRecvErr)
	}

	// Fetch and parse real UPnP description.xml advertised by Receiver.
	descURL := "http://" + a.dlnaRecvAddr + "/description.xml"
	resp, err := http.Get(descURL)
	if err != nil {
		t.Fatalf("GET description.xml: %v", err)
	}
	defer resp.Body.Close()
	body := make([]byte, 0, 2048)
	buf := make([]byte, 1024)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			body = append(body, buf[:n]...)
		}
		if rErr != nil {
			break
		}
	}
	devPtr, err := dlna.ParseDeviceDescription(descURL, body)
	if err != nil {
		t.Fatalf("ParseDeviceDescription: %v", err)
	}
	dev := *devPtr
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.dlnaCtrl.Cast(ctx, dev, "投屏测试频道", "http://live.example/cast.m3u8", nil, false, nil); err != nil {
		t.Fatalf("dlna cast failed: %v", err)
	}
	drainDispatchUntil(t, dispatchCh, 3*time.Second, func() bool {
		return a.player.channel != nil && a.player.channel.URL() == "http://live.example/cast.m3u8"
	})
	if a.player.channel.Name() != "投屏测试频道" {
		t.Fatalf("expected received title 投屏测试频道, got %q", a.player.channel.Name())
	}
	if err := a.dlnaCtrl.Stop(ctx); err != nil {
		t.Fatalf("dlna stop failed: %v", err)
	}
	a.shutdown()
}

type stubIPv6Checker struct {
	cached map[string]bool
}

func (s stubIPv6Checker) HasIPv6(_ context.Context, rawURL string) bool {
	return s.cached[rawURL]
}

func (s stubIPv6Checker) CachedHasIPv6Until(rawURL string) (bool, bool, time.Time) {
	v, ok := s.cached[rawURL]
	return v, ok, time.Time{}
}

func TestHomeChannelsSortAndQuickFilters(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.previewMgr = preview.NewManager(t.TempDir(), "", 2, 2*time.Second)
	a.pagesExtra().ipv6Checker = stubIPv6Checker{
		cached: map[string]bool{
			"http://v6domain.example/live.m3u8": true,
		},
	}

	chA := model.Channel{
		model.KeyEntryID: "ch-a", model.KeyName: "zeta HD", model.KeyGroupTitle: "News",
		model.KeyURL: "http://[2001:db8::1]/live.m3u8", model.KeyCatchup: "default",
		model.KeyCatchupSource: "http://[2001:db8::1]/replay?s=${(b)yyyyMMddHHmmss}",
	}
	chB := model.Channel{
		model.KeyEntryID: "ch-b", model.KeyName: "Alpha 4K", model.KeyGroupTitle: "Sports",
		model.KeyURL: "http://v6domain.example/live.m3u8", "dpi": "4K",
	}
	chC := model.Channel{
		model.KeyEntryID: "ch-c", model.KeyName: "Beta SD", model.KeyGroupTitle: "News",
		model.KeyURL: "http://v4.example/sd.m3u8", "dpi": "576P",
	}
	chD := model.Channel{
		model.KeyEntryID: "ch-d", model.KeyName: "Gamma Unprobed", model.KeyGroupTitle: "Movies",
		model.KeyURL: "http://v4.example/PLTV/88888888/224/3221225/index.m3u8",
	}
	cfg := &model.Config{
		ID:       "cfg-sort",
		Title:    "Sort Test",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{chA, chB, chC, chD},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	// Record latencies: chB=45ms (reachable), chA=180ms (reachable), chC=failed, chD=unprobed.
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, chA), preview.LatencyEntry{DelayMs: 180, Reachable: true})
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, chB), preview.LatencyEntry{DelayMs: 45, Reachable: true})
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, chC), preview.LatencyEntry{DelayMs: 0, Reachable: false})
	a.previewMgr.SetResolution(a.channelProbeCacheKey(cfg, chA), 1920, 1080)

	names := func(proj *pagesChannelProjection) []string {
		out := make([]string, len(proj.items))
		for i, ch := range proj.items {
			out[i] = ch.Name()
		}
		return out
	}

	extra := a.pagesExtra()

	// Default order preserves config order.
	p0 := a.homeChannelsProjection(cfg)
	if got := names(p0); !slices.Equal(got, []string{"zeta HD", "Alpha 4K", "Beta SD", "Gamma Unprobed"}) {
		t.Fatalf("default order = %v", got)
	}
	// Cached O(1) reuse returns the same revision.
	if p0Again := a.homeChannelsProjection(cfg); p0Again.rev != p0.rev {
		t.Fatalf("expected cached projection reuse, rev changed %d -> %d", p0.rev, p0Again.rev)
	}

	// Name sort (case-insensitive) without mutating cfg.Channels.
	extra.homeSortMode = homeSortName
	if got := names(a.homeChannelsProjection(cfg)); !slices.Equal(got, []string{"Alpha 4K", "Beta SD", "Gamma Unprobed", "zeta HD"}) {
		t.Fatalf("name sort = %v", got)
	}
	if cfg.Channels[0].Name() != "zeta HD" {
		t.Fatal("sorting mutated cfg.Channels in place")
	}

	// Group sort (group then name, case-insensitive).
	extra.homeSortMode = homeSortGroup
	if got := names(a.homeChannelsProjection(cfg)); !slices.Equal(got, []string{"Gamma Unprobed", "Beta SD", "zeta HD", "Alpha 4K"}) {
		t.Fatalf("group sort = %v", got)
	}

	// Latency sort: reachable asc (45ms, 180ms) -> unprobed (chD) -> failed (chC).
	extra.homeSortMode = homeSortLatency
	pLat := a.homeChannelsProjection(cfg)
	if got := names(pLat); !slices.Equal(got, []string{"Alpha 4K", "zeta HD", "Gamma Unprobed", "Beta SD"}) {
		t.Fatalf("latency sort = %v", got)
	}
	// Updating a latency invalidates latency-sorted projection automatically.
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, chD), preview.LatencyEntry{DelayMs: 20, Reachable: true})
	if got := names(a.homeChannelsProjection(cfg)); !slices.Equal(got, []string{"Gamma Unprobed", "Alpha 4K", "zeta HD", "Beta SD"}) {
		t.Fatalf("latency sort after new probe = %v", got)
	}

	// Quick filter: Reachable only.
	extra.homeSortMode = homeSortDefault
	extra.homeFilterMask = homeFilterReachable
	if got := names(a.homeChannelsProjection(cfg)); !slices.Equal(got, []string{"zeta HD", "Alpha 4K", "Gamma Unprobed"}) {
		t.Fatalf("reachable filter = %v", got)
	}

	// Quick filter: IPv6 only (literal + cached AAAA).
	extra.homeFilterMask = homeFilterIPv6
	if got := names(a.homeChannelsProjection(cfg)); !slices.Equal(got, []string{"zeta HD", "Alpha 4K"}) {
		t.Fatalf("ipv6 filter = %v", got)
	}

	// Quick filter: Catchup only (explicit catchup-source + /PLTV/).
	extra.homeFilterMask = homeFilterCatchup
	if got := names(a.homeChannelsProjection(cfg)); !slices.Equal(got, []string{"zeta HD", "Gamma Unprobed"}) {
		t.Fatalf("catchup filter = %v", got)
	}

	// Quick filter: HD/4K only (1080P from previewMgr + 4K from dpi; excludes 576P and unprobed).
	extra.homeFilterMask = homeFilterHD
	if got := names(a.homeChannelsProjection(cfg)); !slices.Equal(got, []string{"zeta HD", "Alpha 4K"}) {
		t.Fatalf("hd filter = %v", got)
	}

	// Resolution label parser edge cases.
	for _, tc := range []struct {
		label string
		want  bool
	}{
		{"4K", true},
		{"8K", true},
		{"2160P", true},
		{"1080P", true},
		{"1080i", true},
		{"1080P60", true},
		{"720P", true},
		{"1920x1080", true},
		{"1280×720", true},
		{"576P", false},
		{"480P", false},
		{"720x576", false},
		{"SD", false},
		{"", false},
	} {
		if got := isResolutionLabelHD(tc.label); got != tc.want {
			t.Errorf("isResolutionLabelHD(%q) = %v, want %v", tc.label, got, tc.want)
		}
	}
}

func TestHomeSortFilterToolbarMenuAndEmptyStateClear(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.previewMgr = preview.NewManager(t.TempDir(), "", 2, 2*time.Second)
	cfg := &model.Config{
		ID:    "cfg-menu",
		Title: "Menu Test",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyEntryID: "c1", model.KeyName: "CCTV-1", model.KeyGroupTitle: "央视", model.KeyURL: "http://example.test/1.m3u8"},
		},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.activeTab = "home"

	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()

	// Open 排序与筛选 menu and enable 仅看可用 (no probes yet -> 0 matches).
	if err := tt.Click("排序与筛选"); err != nil {
		t.Fatalf("open 排序与筛选 menu: %v", err)
	}
	if err := tt.ChooseMenuItem("仅看可用"); err != nil {
		t.Fatalf("choose 仅看可用: %v", err)
	}
	tt.Frame()
	if a.pagesExtra().homeFilterMask&homeFilterReachable == 0 {
		t.Fatal("expected homeFilterReachable to be enabled")
	}
	if _, ok := tt.Find("暂无符合筛选条件的频道"); !ok {
		t.Fatalf("expected filtered empty state text, got %q", tt.Texts())
	}
	if err := tt.Click("清除筛选"); err != nil {
		t.Fatalf("click 清除筛选: %v", err)
	}
	tt.Frame()
	if a.pagesExtra().homeFilterMask != 0 {
		t.Fatalf("expected 清除筛选 to clear homeFilterMask, got %d", a.pagesExtra().homeFilterMask)
	}

	// Enable 按名称排序 and verify 重置筛选与排序 clears it.
	if err := tt.Click("排序与筛选"); err != nil {
		t.Fatalf("reopen 排序与筛选 menu: %v", err)
	}
	if err := tt.ChooseMenuItem("按名称排序"); err != nil {
		t.Fatalf("choose 按名称排序: %v", err)
	}
	tt.Frame()
	if a.pagesExtra().homeSortMode != homeSortName {
		t.Fatalf("homeSortMode = %q, want %q", a.pagesExtra().homeSortMode, homeSortName)
	}
	if err := tt.Click("排序与筛选"); err != nil {
		t.Fatalf("reopen 排序与筛选 menu for reset: %v", err)
	}
	if err := tt.ChooseMenuItem("重置筛选与排序"); err != nil {
		t.Fatalf("choose 重置筛选与排序: %v", err)
	}
	tt.Frame()
	if a.pagesExtra().hasHomeSortOrFilter() {
		t.Fatal("expected 重置筛选与排序 to reset sort and filter state")
	}
}

func TestGlobalSearchScopeSwitcherAndHistoryPersistence(t *testing.T) {
	// Pure history helpers: deduplication, newest-first ordering, max 10 cap, control-char stripping.
	var hist []string
	for i := 1; i <= 12; i++ {
		hist = recordSearchHistory(hist, fmt.Sprintf("Query %d", i))
	}
	if len(hist) != maxGlobalSearchHistory {
		t.Fatalf("history len = %d, want %d", len(hist), maxGlobalSearchHistory)
	}
	if hist[0] != "Query 12" || hist[len(hist)-1] != "Query 3" {
		t.Fatalf("unexpected bounded history order: %v", hist)
	}
	// Case-insensitive dedup promotes existing term to front with latest casing.
	hist = recordSearchHistory(hist, "  query 5\n\t ")
	if hist[0] != "query 5" || len(hist) != maxGlobalSearchHistory {
		t.Fatalf("dedup failed: %v", hist)
	}
	hist = removeSearchHistoryItem(hist, "QUERY 5")
	if slices.Contains(hist, "query 5") {
		t.Fatalf("removeSearchHistoryItem did not remove term: %v", hist)
	}

	// Store persistence + backup/restore round-trip.
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.recordGlobalSearchHistory("CCTV")
	a.recordGlobalSearchHistory("凤凰卫视")

	// Reload into a fresh app from SQLite.
	reloaded := newAppWithStore(st)
	defer reloaded.shutdown()
	reloaded.loadPersistedStateFromStore()
	if got := reloaded.globalSearchHistory(); !slices.Equal(got, []string{"凤凰卫视", "CCTV"}) {
		t.Fatalf("reloaded search history = %v, want [凤凰卫视 CCTV]", got)
	}

	// Ensure the exported v2 UI blob has been written and has no history field.
	a.saveUIState()
	backupData, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	if strings.Contains(string(backupData), "searchHistory") ||
		strings.Contains(string(backupData), "global_search_history_v1") ||
		strings.Contains(string(backupData), "凤凰卫视") {
		t.Fatal("v2 backup contains device-local search history")
	}
	st2 := openMemoryStore(t)
	restored := newAppWithStore(st2)
	defer restored.shutdown()
	restored.recordGlobalSearchHistory("device-local")
	for _, mode := range []store.BackupRestoreMode{store.BackupRestoreMerge, store.BackupRestoreReplace} {
		if _, err := st2.ImportBackup(backupData, mode); err != nil {
			t.Fatalf("ImportBackup(%v): %v", mode, err)
		}
		restored.loadPersistedStateFromStore()
		if got := restored.globalSearchHistory(); !slices.Equal(got, []string{"device-local"}) {
			t.Fatalf("after %v, local history = %v", mode, got)
		}
	}

	// UI test: scope switcher + clickable history pills + clear history.
	cfg1 := &model.Config{
		ID: "cfg-s1", Title: "Config One", Type: model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyEntryID: "s1", model.KeyName: "CCTV-1", model.KeyURL: "http://example.test/1.m3u8"}},
	}
	cfg2 := &model.Config{
		ID: "cfg-s2", Title: "Config Two", Type: model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyEntryID: "s2", model.KeyName: "CCTV-5", model.KeyURL: "http://example.test/5.m3u8"}},
	}
	cfg1.NormalizeDefaults()
	cfg2.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg1, cfg2})
	a.activeConfigID = cfg1.ID
	a.activeTab = "search"
	a.globalSearchQuery = ""

	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()

	// Empty search page displays recent search pills.
	if _, ok := tt.Find("最近搜索"); !ok {
		t.Fatalf("expected 最近搜索 heading on empty search page, texts=%q", tt.Texts())
	}
	if err := tt.Click("CCTV"); err != nil {
		t.Fatalf("click history pill CCTV: %v", err)
	}
	tt.Frame()
	if a.globalSearchQuery != "CCTV" {
		t.Fatalf("globalSearchQuery = %q, want CCTV", a.globalSearchQuery)
	}
	// All-config scope returns both hits.
	if proj := a.globalSearchProjection("cctv"); proj.totalHits != 2 {
		t.Fatalf("all-configs totalHits = %d, want 2", proj.totalHits)
	}

	// Switch scope to 当前配置 via toolbar switcher.
	if err := tt.Click("搜索范围"); err != nil {
		t.Fatalf("open 搜索范围 menu: %v", err)
	}
	if err := tt.ChooseMenuItem("当前配置"); err != nil {
		t.Fatalf("choose 当前配置: %v", err)
	}
	tt.Frame()
	if a.pagesExtra().searchScope != pagesSearchScopeCurrent {
		t.Fatalf("searchScope = %q, want %q", a.pagesExtra().searchScope, pagesSearchScopeCurrent)
	}
	if proj := a.globalSearchProjection("cctv"); proj.totalHits != 1 {
		t.Fatalf("current-config totalHits = %d, want 1", proj.totalHits)
	}

	a.activeConfigID = "missing"
	tt.Frame()
	if _, ok := tt.Find("搜索范围"); ok {
		t.Fatal("toolbar offered current scope for a missing config")
	}
	if _, ok := tt.Find("在您添加的所有配置中搜索频道"); !ok {
		t.Fatal("toolbar did not advertise all-config search")
	}
	if proj := a.globalSearchProjection("cctv"); proj.totalHits != 2 {
		t.Fatalf("stale config search hits = %d, want 2", proj.totalHits)
	}

	// Clear search query to return to empty page and click 清空历史.
	a.globalSearchQuery = ""
	tt.Frame()
	if err := tt.Click("清空历史"); err != nil {
		t.Fatalf("click 清空历史: %v", err)
	}
	tt.Frame()
	if got := a.globalSearchHistory(); len(got) != 0 {
		t.Fatalf("expected empty history after 清空历史, got %v", got)
	}
}

type gatedIPv6Checker struct {
	started chan string
	release chan struct{}
	answer  chan struct{}
	expires time.Time
}

func (d *gatedIPv6Checker) HasIPv6(ctx context.Context, rawURL string) bool {
	d.started <- rawURL
	select {
	case <-d.release:
		close(d.answer)
		return true
	case <-ctx.Done():
		return false
	}
}

func (d *gatedIPv6Checker) CachedHasIPv6Until(string) (bool, bool, time.Time) {
	select {
	case <-d.answer:
		if d.expires.After(time.Now()) {
			return true, true, d.expires
		}
	default:
	}
	return false, false, time.Time{}
}

func TestHomeCapabilityProbesRunBeforeFiltering(t *testing.T) {
	t.Run("reachability", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			fmt.Fprint(w, "stream data")
		}))
		defer server.Close()
		a := newApp()
		defer a.shutdown()
		updates := make(chan func(), 16)
		a.dispatchFn = func(fn func()) { updates <- fn }
		a.enableAutoProbes = true
		a.settings.showDelay = false
		cfg := &model.Config{ID: "reach", HideDelay: true, Channels: []model.Channel{
			{model.KeyName: "Hidden stream", model.KeyURL: server.URL + "/live.ts"},
		}}
		cfg.NormalizeDefaults()
		a.setConfigs([]*model.Config{cfg})
		a.pagesExtra().homeFilterMask = homeFilterReachable | homeFilterHD
		// Missing HD must not prevent latency admission.
		cfg.NoPreview = true
		key := a.channelProbeCacheKey(cfg, cfg.Channels[0])
		if got := len(a.homeChannelsProjection(cfg).items); got != 0 {
			t.Fatalf("cold stream passed capability filters: %d", got)
		}
		drainDispatchUntil(t, updates, 5*time.Second, func() bool {
			entry, ok := a.previewMgr.GetLatency(key)
			return ok && entry.Reachable
		})
		a.pagesExtra().homeFilterMask = homeFilterReachable
		if got := len(a.homeChannelsProjection(cfg).items); got != 1 {
			t.Fatalf("reachable stream was not included after probe: %d", got)
		}
	})

	t.Run("IPv6", func(t *testing.T) {
		a := newApp()
		defer a.shutdown()
		a.enableAutoProbes = true
		a.settings.showIPv6Icon = false
		updates := make(chan func(), 16)
		a.dispatchFn = func(fn func()) { updates <- fn }
		det := &gatedIPv6Checker{
			started: make(chan string, 2), release: make(chan struct{}), answer: make(chan struct{}),
			expires: time.Now().Add(time.Hour),
		}
		extra := a.pagesExtra()
		extra.ipv6Checker = det
		extra.homeFilterMask = homeFilterIPv6
		cfg := &model.Config{ID: "ipv6", Channels: []model.Channel{
			{model.KeyName: "First", model.KeyURL: "HTTP://example.test/first"},
			{model.KeyName: "Second", model.KeyURL: "HTTPS://EXAMPLE.TEST/second"},
		}}
		cfg.NormalizeDefaults()
		if got := len(a.homeChannelsProjection(cfg).items); got != 0 {
			t.Fatalf("unprobed host passed IPv6 filter: %d", got)
		}
		select {
		case rawURL := <-det.started:
			if rawURL != "http://example.test/first" {
				t.Fatalf("probe URL = %s", rawURL)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no AAAA probe scheduled for the hidden uppercase URL")
		}
		if rev := extra.currentIPv6ProbedRev(); rev != 0 || len(extra.ipv6InFlight) != 1 {
			t.Fatal("expected one in-flight request for the shared hostname")
		}
		close(det.release)
		drainDispatchUntil(t, updates, 5*time.Second, func() bool { return extra.currentIPv6ProbedRev() != 0 })
		if got := len(a.homeChannelsProjection(cfg).items); got != 2 {
			t.Fatalf("IPv6 projection after probe = %d, want 2", got)
		}
		a.enableAutoProbes = false
		// Establish a non-probing cache, then put its deadline and the DNS
		// answer in the past without sleeping or advancing a probe revision.
		a.homeChannelsProjection(cfg)
		if !extra.homeProjUntil.Equal(det.expires) {
			t.Fatalf("projection deadline %v, want DNS expiration %v", extra.homeProjUntil, det.expires)
		}
		det.expires = time.Now().Add(-time.Second)
		extra.homeProjUntil = det.expires
		if got := len(a.homeChannelsProjection(cfg).items); got != 0 {
			t.Fatalf("expired AAAA answer remained in the projection: %d", got)
		}
	})

	t.Run("resolution", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test uses a POSIX shell as the FFmpeg fixture")
		}
		dir := t.TempDir()
		frame, err := os.Create(filepath.Join(dir, "frame.jpg"))
		if err != nil {
			t.Fatal(err)
		}
		err = jpeg.Encode(frame, image.NewGray(image.Rect(0, 0, 32, 32)), nil)
		closeErr := frame.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("write fixture: %v, %v", err, closeErr)
		}
		ffmpeg := filepath.Join(dir, "fake-ffmpeg")
		if err := os.WriteFile(ffmpeg, []byte(`#!/bin/sh
for output do :; done
echo 'Stream #0:0: Video: h264, yuv420p, 1920x1080, 30 fps' >&2
cp "$(dirname "$0")/frame.jpg" "$output"
`), 0o700); err != nil {
			t.Fatal(err)
		}

		a := newApp()
		defer a.shutdown()
		a.previewMgr = preview.NewManager("", ffmpeg, 1, 5*time.Second)
		updates := make(chan func(), 16)
		a.dispatchFn = func(fn func()) { updates <- fn }
		a.enableAutoProbes = true
		a.settings.showPreview = false
		a.settings.showResolution = false
		a.pagesExtra().homeFilterMask = homeFilterHD
		cfg := &model.Config{ID: "hd", Channels: []model.Channel{
			{model.KeyName: "Hidden HD stream", model.KeyURL: "http://127.0.0.1:1/live.ts"},
		}}
		cfg.NormalizeDefaults()
		a.setConfigs([]*model.Config{cfg})
		a.homeChannelsProjection(cfg)
		key := a.channelProbeCacheKey(cfg, cfg.Channels[0])
		drainDispatchUntil(t, updates, 6*time.Second, func() bool {
			meta, ok := a.previewMgr.GetStreamMeta(key)
			return ok && meta.Height == 1080
		})
		if got := len(a.homeChannelsProjection(cfg).items); got != 1 {
			t.Fatalf("HD stream was not included after capture: %d", got)
		}
	})
}

func TestHomeLatencyProjectionExpiresAndInvalidates(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{ID: "latency", Channels: []model.Channel{
		{model.KeyName: "Slow", model.KeyURL: "http://example.test/slow"},
		{model.KeyName: "Fast", model.KeyURL: "http://example.test/fast"},
	}}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	key := a.channelProbeCacheKey(cfg, cfg.Channels[1])
	now := time.Now()
	latency := preview.LatencyEntry{Reachable: true, DelayMs: 10, ProbedAt: now}
	extra := a.pagesExtra()
	extra.homeSortMode = homeSortLatency
	a.previewMgr.SetLatency(key, latency)
	if got := a.homeChannelsProjection(cfg).items[0].Name(); got != "Fast" {
		t.Fatalf("fresh sort starts with %s", got)
	}
	if !extra.homeProjUntil.Equal(latency.ExpiresAt()) {
		t.Fatalf("projection deadline %v, want %v", extra.homeProjUntil, latency.ExpiresAt())
	}
	// Simulate an expiry after the projection was built while its cache key
	// still agrees with the manager's revision.
	latency.ProbedAt = now.Add(-time.Hour)
	a.previewMgr.SetLatency(key, latency)
	extra.homeProjKey.probeRev = a.previewMgr.ProbeRev()
	extra.homeProjUntil = latency.ExpiresAt()
	if got := a.homeChannelsProjection(cfg).items[0].Name(); got != "Slow" {
		t.Fatalf("expired latency still controls sorting: %s", got)
	}

	extra.homeFilterMask = homeFilterReachable
	latency.ProbedAt = now
	a.previewMgr.SetLatency(key, latency)
	if got := len(a.homeChannelsProjection(cfg).items); got != 1 {
		t.Fatalf("fresh reachable projection = %d", got)
	}
	a.previewMgr.InvalidateLatencies([]string{key})
	if got := len(a.homeChannelsProjection(cfg).items); got != 0 {
		t.Fatalf("invalidated result still passes the reachable filter: %d", got)
	}
}

func TestHomeMoveGroupUsesSelectionAtDialogOpen(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{ID: "move", Type: model.ConfigTypeLocal, Channels: []model.Channel{
		{model.KeyName: "Visible", model.KeyGroupTitle: "Original", model.KeyURL: "http://example.test/visible"},
		{model.KeyName: "Pending", model.KeyGroupTitle: "Original", model.KeyURL: "http://example.test/pending"},
	}}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID, a.activeTab = cfg.ID, "home"
	a.batchSelectMode = true
	a.setListedChannelSelection(cfg.Channels, false, true)
	a.pagesExtra().homeFilterMask = homeFilterReachable
	a.settings.language = "简体中文"
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, cfg.Channels[0]), preview.LatencyEntry{Reachable: true, DelayMs: 10})
	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	if err := tt.Click("移动分组..."); err != nil {
		t.Fatal(err)
	}
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, cfg.Channels[1]), preview.LatencyEntry{Reachable: true, DelayMs: 20})
	tt.Frame()
	if got := len(a.homeChannelsProjection(cfg).items); got != 2 {
		t.Fatalf("probe did not reveal the second selected row: %d", got)
	}
	a.batchMoveGroup = "Moved"
	if err := tt.Click("移动"); err != nil {
		t.Fatal(err)
	}
	if cfg.Channels[0].Group() != "Moved" || cfg.Channels[1].Group() != "Original" {
		t.Fatalf("groups after move = %q, %q", cfg.Channels[0].Group(), cfg.Channels[1].Group())
	}
}

func TestHomeContextMenuReorderGuard(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	cfg := &model.Config{ID: "reorder", Type: model.ConfigTypeLocal, Channels: []model.Channel{
		{model.KeyName: "First", model.KeyURL: "http://example.test/first"},
		{model.KeyName: "Second", model.KeyURL: "http://example.test/second"},
	}}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID, a.activeTab = cfg.ID, "home"
	id := cfg.Channels[0].EntryID()
	extra := a.pagesExtra()
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Button(c.Key("channel-menu"), "Open menu").Menu(func(m *ui.Menu) {
			a.buildChannelMenu(m, cfg.ID, cfg.Channels[0], cfg.Channels, 0, false)
		})
	}, 800, 600)
	for _, tc := range []struct {
		sort string
		mask uint8
	}{
		{homeSortName, 0}, {homeSortDefault, homeFilterHD},
	} {
		extra.homeSortMode, extra.homeFilterMask = tc.sort, tc.mask
		if err := tt.Click("Open menu"); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(tt.Menu(), "调整顺序") {
			t.Fatalf("reorder offered under sort %q, filter %d", tc.sort, tc.mask)
		}
		tt.CloseMenu()
		if err := a.moveChannelOrderInConfig(cfg.ID, id, 1); err != nil || cfg.Channels[0].EntryID() != id {
			t.Fatalf("blocked menu action reordered the playlist: %v", err)
		}
	}
	extra.homeSortMode, extra.homeFilterMask = homeSortDefault, 0
	if err := tt.Click("Open menu"); err != nil {
		t.Fatal(err)
	}
	if err := tt.ChooseMenuItem("调整顺序", "下移"); err != nil {
		t.Fatal(err)
	}
	if cfg.Channels[1].EntryID() != id {
		t.Fatal("default context-menu reorder failed")
	}
}
