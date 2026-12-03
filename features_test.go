package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/netx"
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

func TestChannelPinCategoryOrderRecentDeleteAndFavoritesGrouping(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := &model.Config{
		ID:    "cfg-org",
		Title: "组织测试配置",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "隐藏频道", model.KeyURL: "https://example.test/h.m3u8", model.KeyGroupTitle: "隐藏"},
			{model.KeyName: "央视1", model.KeyURL: "https://example.test/1.m3u8", model.KeyGroupTitle: "央视"},
			{model.KeyName: "卫视1", model.KeyURL: "https://example.test/2.m3u8", model.KeyGroupTitle: "卫视"},
			{model.KeyName: "体育1", model.KeyURL: "https://example.test/3.m3u8", model.KeyGroupTitle: "体育"},
		},
		CategoryList:    []string{"隐藏", "央视", "卫视", "体育"},
		BanCategoryList: []string{"隐藏"},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg-org: %v", err)
	}

	// 1. Channel Pin-to-Top preserves hidden banned prefix and moves channel to top visible slot.
	live := a.findConfigByID("cfg-org")
	sportsID := live.Channels[3].EntryID()
	if err := a.pinChannelToTopInConfig("cfg-org", sportsID); err != nil {
		t.Fatalf("pinChannelToTopInConfig: %v", err)
	}
	live = a.findConfigByID("cfg-org")
	if live.Channels[0].Name() != "隐藏频道" || live.Channels[1].Name() != "体育1" || live.Channels[2].Name() != "央视1" || live.Channels[3].Name() != "卫视1" {
		t.Fatalf("unexpected channel order after pin: %+v", live.Channels)
	}
	reloadedCfg, err := st.GetConfig("cfg-org")
	if err != nil {
		t.Fatalf("GetConfig after pin: %v", err)
	}
	if reloadedCfg.Channels[1].Name() != "体育1" {
		t.Fatalf("expected persisted pinned channel at index 1, got %q", reloadedCfg.Channels[1].Name())
	}

	// 2. Category Management Reorder & Pin persists CategoryMap + updates Home filter stats + survives refresh.
	a.pinCategoryToTop(live, "体育")
	a.moveCategoryOrder(live, "卫视", -1) // order: 体育, 隐藏, 卫视, 央视
	if live.CategoryList[0] != "体育" || live.CategoryMap["体育"] != 0 {
		t.Fatalf("expected 体育 pinned to top, got list=%+v map=%+v", live.CategoryList, live.CategoryMap)
	}
	stats := a.toolbarFilterStatsFor(live)
	// Banned "隐藏" is omitted; opts[0] is "全部频道", followed by 体育, 卫视, 央视.
	if len(stats.opts) != 4 || stats.opts[1].value != "体育" || stats.opts[2].value != "卫视" || stats.opts[3].value != "央视" {
		t.Fatalf("toolbarFilterStatsFor did not reflect custom category order: %+v", stats.opts)
	}
	// Remote refresh preserves custom order and appends newly arrived upstream categories.
	refreshedOrder := model.ApplyCategoryOrder([]string{"央视", "卫视", "体育", "新闻"}, live.CategoryMap)
	if len(refreshedOrder) != 4 || refreshedOrder[0] != "体育" || refreshedOrder[3] != "新闻" {
		t.Fatalf("ApplyCategoryOrder after refresh = %+v", refreshedOrder)
	}
	// Exercise renderCategoryManageModal UI across frames.
	a.openCategoryManageModal(live)
	tt := ui.NewTester(a.view, 1080, 720)
	tt.Frame()
	if !tt.HasText("频道分类") || !tt.HasText("体育") {
		t.Fatalf("expected category manage modal rendered, texts=%q", tt.Texts())
	}
	a.catModalOpen = false
	tt.Frame()

	// 3. Recently Played single-item removal deletes only the target item.
	a.settings.showRecently = true
	a.openChannelInPlayerFromConfig("cfg-org", live.Channels[1], live.Channels, 1)
	a.openChannelInPlayerFromConfig("cfg-org", live.Channels[2], live.Channels, 2)
	a.openChannelInPlayerFromConfig("cfg-org", live.Channels[3], live.Channels, 3)
	if len(a.recentPlayed) != 3 {
		t.Fatalf("expected 3 recently played items, got %d", len(a.recentPlayed))
	}
	targetKey := a.recentPlayed[1].Key
	keepFirst := a.recentPlayed[0].Key
	keepLast := a.recentPlayed[2].Key
	if err := a.deleteRecentlyPlayedItem(targetKey); err != nil {
		t.Fatalf("deleteRecentlyPlayedItem: %v", err)
	}
	if len(a.recentPlayed) != 2 || a.recentPlayed[0].Key != keepFirst || a.recentPlayed[1].Key != keepLast {
		t.Fatalf("unexpected in-memory recentPlayed after single delete: %+v", a.recentPlayed)
	}
	dbRecents, err := st.ListRecentlyPlayed(10)
	if err != nil || len(dbRecents) != 2 || dbRecents[0].Key != keepFirst || dbRecents[1].Key != keepLast {
		t.Fatalf("unexpected SQLite recentPlayed after single delete: %+v err=%v", dbRecents, err)
	}
	tt.Frame()
	if !tt.HasText("最近播放") {
		t.Fatalf("expected Recently Played strip still visible with 2 items")
	}

	// 4. Favorites Pin-to-Top + Grouping filter + Group edit modal.
	ungroupedCh := model.Channel{model.KeyName: "独立台", model.KeyURL: "https://example.test/solo.m3u8"}
	_ = a.toggleFavoriteFromConfig(live, live.Channels[1]) // 体育1 (体育)
	_ = a.toggleFavoriteFromConfig(live, live.Channels[2]) // 央视1 (央视)
	_ = a.toggleFavoriteFromConfig(nil, ungroupedCh)       // 独立台 (ungrouped)
	if len(a.favorites) != 3 {
		t.Fatalf("expected 3 favorites, got %d", len(a.favorites))
	}
	lastFavKey := a.favorites[2].Key
	a.pinFavoriteToTop(lastFavKey)
	if a.favorites[0].Key != lastFavKey {
		t.Fatalf("expected pinned favorite at index 0, got %+v", a.favorites)
	}
	reloadedFavs, err := st.ListFavorites()
	if err != nil || reloadedFavs[0].Key != lastFavKey {
		t.Fatalf("expected persisted pinned favorite at index 0, got %+v err=%v", reloadedFavs, err)
	}

	opts, valid := a.favoriteGroupOptions()
	if !valid || len(opts) != 4 || opts[0].label != "全部分组" || opts[0].count != 3 || opts[3].value != favGroupUngroupedFilter || opts[3].count != 1 {
		t.Fatalf("unexpected favoriteGroupOptions: valid=%v opts=%+v", valid, opts)
	}
	a.favGroupFilter = "体育"
	proj := a.favoritesChannelsProjection()
	if len(proj.items) != 1 || proj.items[0].Name() != "体育1" {
		t.Fatalf("expected 1 favorite in 体育, got %+v", proj.items)
	}
	a.favGroupFilter = favGroupUngroupedFilter
	proj = a.favoritesChannelsProjection()
	if len(proj.items) != 1 || proj.items[0].Name() != "独立台" {
		t.Fatalf("expected 1 ungrouped favorite, got %+v", proj.items)
	}

	// Move the ungrouped favorite into "自选" via modal helper; group filter auto-resets since ungrouped is now empty.
	soloKey := proj.items[0].Key()
	a.openFavoriteGroupModal(soloKey)
	if !a.favGroupModalOpen || a.favGroupModalVal != "" {
		t.Fatalf("expected empty prefill for ungrouped favorite, got open=%v val=%q", a.favGroupModalOpen, a.favGroupModalVal)
	}
	a.activeTab = "favorites"
	tt.Frame()
	if !tt.HasText("修改收藏分组") {
		t.Fatalf("expected favorite group modal rendered, texts=%q", tt.Texts())
	}
	if err := a.updateFavoriteGroup(soloKey, "自选"); err != nil {
		t.Fatalf("updateFavoriteGroup: %v", err)
	}
	a.favGroupModalOpen = false
	proj = a.favoritesChannelsProjection()
	if a.favGroupFilter != "" || len(proj.items) != 3 {
		t.Fatalf("expected favGroupFilter auto-reset when last item left bucket, filter=%q count=%d", a.favGroupFilter, len(proj.items))
	}
	a.favGroupFilter = "自选"
	proj = a.favoritesChannelsProjection()
	if len(proj.items) != 1 || proj.items[0].Name() != "独立台" {
		t.Fatalf("expected 独立台 in 自选, got %+v", proj.items)
	}
	tt.Frame()
	if !tt.HasText("自选") {
		t.Fatalf("expected toolbar to show active group 自选, texts=%q", tt.Texts())
	}
}
