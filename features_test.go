package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/netx"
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

func TestCategoryOrderCASPreservesConcurrentRefreshCategory(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := &model.Config{
		ID:    "cfg-cat-cas",
		Title: "Remote CAS",
		Type:  model.ConfigTypeRemote,
		Channels: []model.Channel{
			{model.KeyName: "ChA", model.KeyURL: "https://example.test/a.m3u8", model.KeyGroupTitle: "A"},
			{model.KeyName: "ChB", model.KeyURL: "https://example.test/b.m3u8", model.KeyGroupTitle: "B"},
		},
		CategoryList: []string{"A", "B"},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	live := a.findConfigByID("cfg-cat-cas")
	staleRev := live.Rev

	// Simulate concurrent background remote refresh writing new category "C" to SQLite.
	refreshed, err := st.GetConfig("cfg-cat-cas")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	refreshed.Channels = append(refreshed.Channels, model.Channel{
		model.KeyName: "ChC", model.KeyURL: "https://example.test/c.m3u8", model.KeyGroupTitle: "C",
	})
	refreshed.CategoryList = []string{"A", "B", "C"}
	if err := st.SaveConfig(refreshed); err != nil {
		t.Fatalf("SaveConfig refreshed: %v", err)
	}
	if live.Rev != staleRev {
		t.Fatalf("expected live in-memory rev to remain stale %d, got %d", staleRev, live.Rev)
	}

	// Pinning "B" must hit CAS conflict, reload ["A", "B", "C"], recompute pin, and preserve "C".
	a.pinCategoryToTop(live, "B")
	wantPin := []string{"B", "A", "C"}
	if !slices.Equal(live.CategoryList, wantPin) {
		t.Fatalf("in-memory CategoryList after CAS pin = %+v, want %+v", live.CategoryList, wantPin)
	}
	persisted, err := st.GetConfig("cfg-cat-cas")
	if err != nil {
		t.Fatalf("GetConfig after pin: %v", err)
	}
	if !slices.Equal(persisted.CategoryList, wantPin) || persisted.CategoryMap["B"] != 0 || persisted.CategoryMap["C"] != 2 {
		t.Fatalf("persisted CategoryList/Map after CAS pin = %+v / %+v, want %+v", persisted.CategoryList, persisted.CategoryMap, wantPin)
	}

	// Simulate another concurrent refresh adding "D" before moveCategoryOrder("A", +1).
	persisted.Channels = append(persisted.Channels, model.Channel{
		model.KeyName: "ChD", model.KeyURL: "https://example.test/d.m3u8", model.KeyGroupTitle: "D",
	})
	persisted.CategoryList = model.ApplyCategoryOrder([]string{"A", "B", "C", "D"}, persisted.CategoryMap)
	if err := st.SaveConfig(persisted); err != nil {
		t.Fatalf("SaveConfig second refresh: %v", err)
	}
	a.moveCategoryOrder(live, "A", 1)
	wantMove := []string{"B", "C", "A", "D"}
	if !slices.Equal(live.CategoryList, wantMove) {
		t.Fatalf("in-memory CategoryList after CAS move = %+v, want %+v", live.CategoryList, wantMove)
	}
	persisted, err = st.GetConfig("cfg-cat-cas")
	if err != nil {
		t.Fatalf("GetConfig after move: %v", err)
	}
	if !slices.Equal(persisted.CategoryList, wantMove) {
		t.Fatalf("persisted CategoryList after CAS move = %+v, want %+v", persisted.CategoryList, wantMove)
	}
}

func TestPinningBlockedDuringStoreRestorePendingGap(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := &model.Config{
		ID:    "cfg-restore-pin",
		Title: "Restore Guard",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "Ch1", model.KeyURL: "https://example.test/1.m3u8", model.KeyGroupTitle: "G1"},
			{model.KeyName: "Ch2", model.KeyURL: "https://example.test/2.m3u8", model.KeyGroupTitle: "G1"},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	live := a.findConfigByID("cfg-restore-pin")
	ch2ID := live.Channels[1].EntryID()

	if err := a.toggleFavoriteFromConfig(live, live.Channels[0]); err != nil {
		t.Fatalf("fav 0: %v", err)
	}
	if err := a.toggleFavoriteFromConfig(live, live.Channels[1]); err != nil {
		t.Fatalf("fav 1: %v", err)
	}
	origFavOrder := []string{a.favorites[0].Key, a.favorites[1].Key}

	// Simulate the backup-restore commit→reload gap: storeEpoch has already bumped,
	// storeRestoreMu is unlocked, and storeRestorePending remains true.
	a.storeEpoch.Add(1)
	a.storeRestorePending.Store(true)

	// 1. Synchronous pinChannelToTopInConfig must refuse and leave SQLite untouched.
	if err := a.pinChannelToTopInConfig("cfg-restore-pin", ch2ID); !errors.Is(err, errStoreRestorePending) {
		t.Fatalf("sync pinChannelToTopInConfig err = %v, want errStoreRestorePending", err)
	}

	// 2. Async pinChannelToTopInConfig with dispatcher must also refuse at UI admission.
	dispatchCh := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }
	if err := a.pinChannelToTopInConfig("cfg-restore-pin", ch2ID); !errors.Is(err, errStoreRestorePending) {
		t.Fatalf("async pinChannelToTopInConfig err = %v, want errStoreRestorePending", err)
	}

	// 3. Direct runStoreMutation while storeRestorePending flips true before worker RLock must not execute work.
	a.storeRestorePending.Store(false)
	a.storeRestoreMu.Lock()
	ranWork := false
	a.runStoreMutation(func(db *store.Store) func() {
		ranWork = true
		return nil
	})
	a.storeRestorePending.Store(true)
	a.storeRestoreMu.Unlock()
	a.storeWriteWG.Wait()
	if ranWork {
		t.Fatalf("runStoreMutation worker executed despite storeRestorePending becoming true before RLock")
	}

	// 4. pinFavoriteToTop must refuse during storeRestorePending and leave SQLite order untouched.
	a.pinFavoriteToTop(origFavOrder[1])
	gotCfg, err := st.GetConfig("cfg-restore-pin")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if gotCfg.Channels[0].Name() != "Ch1" || gotCfg.Channels[1].Name() != "Ch2" {
		t.Fatalf("restored channel order mutated during restore gap: %+v", gotCfg.Channels)
	}
	gotFavs, err := st.ListFavorites()
	if err != nil || len(gotFavs) != 2 || gotFavs[0].Key != origFavOrder[0] || gotFavs[1].Key != origFavOrder[1] {
		t.Fatalf("restored favorite order mutated during restore gap: %+v err=%v", gotFavs, err)
	}
}

func TestFavoriteGroupModalGuardsCleanupAndRestoreProtection(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	ch1 := model.Channel{model.KeyName: "FavAlpha", model.KeyURL: "https://example.test/alpha.m3u8", model.KeyGroupTitle: "旧组"}
	ch2 := model.Channel{model.KeyName: "FavBeta", model.KeyURL: "https://example.test/beta.m3u8", model.KeyGroupTitle: "影院"}
	if err := a.toggleFavoriteFromConfig(nil, ch1); err != nil {
		t.Fatalf("toggle fav 1: %v", err)
	}
	if err := a.toggleFavoriteFromConfig(nil, ch2); err != nil {
		t.Fatalf("toggle fav 2: %v", err)
	}
	favKey := a.favorites[0].Key
	if a.favorites[0].Channel.Name() != "FavAlpha" {
		favKey = a.favorites[1].Key
	}

	a.activeTab = "favorites"
	a.openFavoriteGroupModal(favKey)
	if !a.pageModalOpen() {
		t.Fatalf("expected pageModalOpen() == true when favGroupModalOpen is true on favorites tab")
	}

	// Cmd+1 must be blocked while favGroupModalOpen is open.
	tt := ui.NewTester(a.view, 1080, 720)
	tt.Frame()
	tt.Key(ui.Cmd, ui.Key1)
	tt.Frame()
	if a.activeTab != "favorites" || !a.favGroupModalOpen {
		t.Fatalf("Cmd+1 bypassed favGroupModalOpen guard: tab=%q open=%v", a.activeTab, a.favGroupModalOpen)
	}

	// Switching away from favorites tab orphans the modal; pageModalOpen clears it.
	a.activeTab = "home"
	if a.pageModalOpen() || a.favGroupModalOpen || a.favGroupModalHasSnap {
		t.Fatalf("expected orphaned favGroupModal cleared off favorites tab: open=%v snap=%v", a.favGroupModalOpen, a.favGroupModalHasSnap)
	}

	// Fav group popover must block Escape from exiting batch mode and block Cmd+1 tab switch.
	a.activeTab = "favorites"
	a.batchSelectMode = true
	a.setBatchSelected(favKey, true)
	tt.Frame()
	if err := tt.Click("收藏分组筛选"); err != nil {
		t.Fatalf("Click 收藏分组筛选: %v", err)
	}
	tt.Frame()
	tt.Key(ui.Cmd, ui.Key1)
	tt.Frame()
	if a.activeTab != "favorites" {
		t.Fatalf("Cmd+1 switched tab while favGroupPopover was open: tab=%q", a.activeTab)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !a.batchSelectMode || !a.batchSelected[favKey] {
		t.Fatalf("Escape while favGroupPopover was open exited batch mode or wiped selection: mode=%v selected=%v", a.batchSelectMode, a.batchSelected)
	}
	a.batchSelectMode = false
	a.clearBatchSelection()

	// clearMainWindowTransientState clears favorite group modal state.
	a.openFavoriteGroupModal(favKey)
	(&windowManager{app: a}).clearMainWindowTransientState(false, false)
	if a.favGroupModalOpen || a.favGroupModalKey != "" || a.favGroupModalHasSnap {
		t.Fatalf("clearMainWindowTransientState did not clear favGroupModal")
	}

	// handleDeepLink clears favorite group modal state.
	a.openFavoriteGroupModal(favKey)
	a.handleDeepLink("binggantv://add?type=blank&title=DeepLinkReset")
	if a.favGroupModalOpen || a.favGroupModalKey != "" || a.favGroupModalHasSnap {
		t.Fatalf("handleDeepLink did not clear favGroupModal")
	}
	a.closeAddConfigModal()

	// reconcileRestoredModalState / applyRestoredBackupState clears favorite group modal state.
	a.activeTab = "favorites"
	a.openFavoriteGroupModal(favKey)
	a.reconcileRestoredModalState(store.BackupRestoreMerge, a.activeConfigID)
	if a.favGroupModalOpen || a.favGroupModalKey != "" || a.favGroupModalHasSnap {
		t.Fatalf("reconcileRestoredModalState(merge) did not clear favGroupModal")
	}

	// Snapshot protection: if SQLite row changes underneath an open modal, saving must fail with ErrFavoriteConflict.
	a.openFavoriteGroupModal(favKey)
	if _, err := st.UpdateFavoriteGroup(favKey, "恢复组"); err != nil {
		t.Fatalf("simulate restore update in SQLite: %v", err)
	}
	if err := a.updateFavoriteGroup(favKey, "陈旧覆盖"); !errors.Is(err, store.ErrFavoriteConflict) {
		t.Fatalf("expected ErrFavoriteConflict when favorite changed underneath open modal, got %v", err)
	}
	persistedFavs, err := st.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	for _, f := range persistedFavs {
		if f.Key == favKey && f.Channel[model.KeyGroupTitle] != "恢复组" {
			t.Fatalf("stale modal overwrote restored favorite group: got %q", f.Channel[model.KeyGroupTitle])
		}
	}
	a.clearFavoriteGroupModal()

	// Oversized group name (> 65,536 bytes) rejected in modal validation without breaking backup export.
	a.openFavoriteGroupModal(favKey)
	a.favGroupModalVal = strings.Repeat("x", store.MaxBackupStringLen+1)
	if err := a.updateFavoriteGroup(a.favGroupModalKey, a.favGroupModalVal); !errors.Is(err, store.ErrFavoriteGroupTooLong) {
		t.Fatalf("expected ErrFavoriteGroupTooLong, got %v", err)
	}
	if _, err := st.ExportBackup(); err != nil {
		t.Fatalf("ExportBackup failed after oversized favorite group rejection: %v", err)
	}
}

func TestFavoriteGroupPopoverSearchEnterAndDistinctKeys(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	groups := []string{"Sports", "Sports HD", "__all__", "__ungrouped__", "News", "Movies", "Kids"}
	for i, g := range groups {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Ch-%d", i),
			model.KeyURL:        fmt.Sprintf("https://example.test/%d.m3u8", i),
			model.KeyGroupTitle: g,
		}
		if err := a.toggleFavoriteFromConfig(nil, ch); err != nil {
			t.Fatalf("toggle fav %s: %v", g, err)
		}
	}
	// Also add an ungrouped favorite so built-in "未分组" row is present alongside custom "__ungrouped__".
	if err := a.toggleFavoriteFromConfig(nil, model.Channel{
		model.KeyName: "Solo",
		model.KeyURL:  "https://example.test/solo.m3u8",
	}); err != nil {
		t.Fatalf("toggle ungrouped fav: %v", err)
	}

	opts, valid := a.favoriteGroupOptions()
	if !valid || len(opts) != len(groups)+2 {
		t.Fatalf("unexpected opts len=%d valid=%v", len(opts), valid)
	}
	rows := filterFavoriteGroupRows(opts, "", "全部分组", "未分组")
	seenKeys := make(map[string]bool, len(rows))
	for _, r := range rows {
		if seenKeys[r.rowKey] {
			t.Fatalf("duplicate popover row key %q", r.rowKey)
		}
		seenKeys[r.rowKey] = true
	}
	for _, wantKey := range []string{
		"fav-grp-builtin-all",
		"fav-grp-builtin-ungrouped",
		"fav-grp-user-__all__",
		"fav-grp-user-__ungrouped__",
	} {
		if !seenKeys[wantKey] {
			t.Fatalf("missing expected distinct key %q in %+v", wantKey, seenKeys)
		}
	}

	a.activeTab = "favorites"
	tt := ui.NewTester(a.view, 1080, 720)
	tt.Frame()
	if err := tt.Click("收藏分组筛选"); err != nil {
		t.Fatalf("Click 收藏分组筛选: %v", err)
	}
	tt.Frame()

	// Typing "Sports" matches TWO groups ("Sports" and "Sports HD"): Enter must NOT select the first match.
	tt.Type("Sports")
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.favGroupFilter != "" {
		t.Fatalf("Enter selected %q when multiple groups matched 'Sports'", a.favGroupFilter)
	}

	// Narrowing to "Sports HD" leaves 1 unique match: Enter must select "Sports HD".
	tt.Type(" HD")
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.favGroupFilter != "Sports HD" {
		t.Fatalf("Enter did not select unique match 'Sports HD': got %q", a.favGroupFilter)
	}

	// Reopen popover and verify custom "__all__" and built-in "全部分组" both click cleanly without key collision.
	if err := tt.Click("收藏分组筛选"); err != nil {
		t.Fatalf("reopen 收藏分组筛选: %v", err)
	}
	tt.Frame()
	if err := tt.Click("分组：__all__"); err != nil {
		t.Fatalf("Click custom __all__ row: %v", err)
	}
	tt.Frame()
	if a.favGroupFilter != "__all__" {
		t.Fatalf("expected favGroupFilter == __all__, got %q", a.favGroupFilter)
	}
}

func TestFavoriteGroupModalChipsScrollKeepsFooterVisible(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	for i := range 30 {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Fav-%02d", i),
			model.KeyURL:        fmt.Sprintf("https://example.test/fav-%02d.m3u8", i),
			model.KeyGroupTitle: fmt.Sprintf("超长测试分组名称-%02d", i),
		}
		if err := a.toggleFavoriteFromConfig(nil, ch); err != nil {
			t.Fatalf("toggle fav %d: %v", i, err)
		}
	}

	a.activeTab = "favorites"
	a.openFavoriteGroupModal(a.favorites[0].Key)
	tt := ui.NewTester(a.view, minWindowWidth, minWindowHeight)
	tt.Frame()

	cancelRect, okCancel := tt.Find("取消")
	saveRect, okSave := tt.Find("保存")
	if !okCancel || !okSave {
		t.Fatalf("expected 取消 and 保存 buttons rendered (cancel=%v save=%v)", okCancel, okSave)
	}
	if cancelRect.Y+cancelRect.H > float32(minWindowHeight) || saveRect.Y+saveRect.H > float32(minWindowHeight) {
		t.Fatalf("modal footer buttons pushed off-screen at %dx%d: cancel=%+v save=%+v", minWindowWidth, minWindowHeight, cancelRect, saveRect)
	}
}

func TestRenameCategoryInConfigDeterministicCategoryMap(t *testing.T) {
	// Case 1: Rank collision when CategoryMap holds a stale entry for newName ("A": 0) while oldName ("Z": 2) is mapped.
	for trial := range 20 {
		a := newApp()
		cfg := &model.Config{
			ID:    "cfg-ren-1",
			Title: "Local",
			Type:  model.ConfigTypeLocal,
			Channels: []model.Channel{
				{model.KeyName: "ChB", model.KeyURL: "https://example.test/b.m3u8", model.KeyGroupTitle: "B"},
				{model.KeyName: "ChZ", model.KeyURL: "https://example.test/z.m3u8", model.KeyGroupTitle: "Z"},
			},
			CategoryList: []string{"B", "Z"},
			CategoryMap:  map[string]int{"A": 0, "B": 1, "Z": 2},
		}
		a.configs = []*model.Config{cfg}
		if err := a.renameCategoryInConfig(cfg, "Z", "A"); err != nil {
			t.Fatalf("trial %d rename Z->A: %v", trial, err)
		}
		if !slices.Equal(cfg.CategoryList, []string{"B", "A"}) || cfg.CategoryMap["A"] != 2 || cfg.CategoryMap["B"] != 1 {
			t.Fatalf("trial %d nondeterministic rank collision: list=%+v map=%+v", trial, cfg.CategoryList, cfg.CategoryMap)
		}
		if _, hasOld := cfg.CategoryMap["Z"]; hasOld {
			t.Fatalf("trial %d oldName Z leaked in CategoryMap: %+v", trial, cfg.CategoryMap)
		}
	}

	// Case 2: Stale-rank inheritance when oldName ("Z") is unmapped while newName ("A") has stale rank 0.
	a := newApp()
	cfg := &model.Config{
		ID:    "cfg-ren-2",
		Title: "Local",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "ChB", model.KeyURL: "https://example.test/b.m3u8", model.KeyGroupTitle: "B"},
			{model.KeyName: "ChZ", model.KeyURL: "https://example.test/z.m3u8", model.KeyGroupTitle: "Z"},
		},
		CategoryList: []string{"B", "Z"},
		CategoryMap:  map[string]int{"A": 0, "B": 1},
	}
	a.configs = []*model.Config{cfg}
	if err := a.renameCategoryInConfig(cfg, "Z", "A"); err != nil {
		t.Fatalf("rename unmapped Z->A: %v", err)
	}
	if !slices.Equal(cfg.CategoryList, []string{"B", "A"}) {
		t.Fatalf("unmapped Z renamed to A inherited stale rank 0: list=%+v map=%+v", cfg.CategoryList, cfg.CategoryMap)
	}
	if _, hasStale := cfg.CategoryMap["A"]; hasStale {
		t.Fatalf("stale rank for A was not cleared: map=%+v", cfg.CategoryMap)
	}
}

func TestDeleteRecentlyPlayedItemBackfillsFromStore(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	// Record 5 channels with distinct timestamps so SQLite holds 5 rows newest-first.
	for i := 1; i <= 5; i++ {
		ch := model.Channel{
			model.KeyName: fmt.Sprintf("Recent-%d", i),
			model.KeyURL:  fmt.Sprintf("https://example.test/r%d.m3u8", i),
		}
		if err := st.RecordRecentlyPlayed("cfg-r", ch, 10); err != nil {
			t.Fatalf("RecordRecentlyPlayed %d: %v", i, err)
		}
	}
	allRows, err := st.ListRecentlyPlayed(10)
	if err != nil || len(allRows) != 5 {
		t.Fatalf("ListRecentlyPlayed(10): len=%d err=%v", len(allRows), err)
	}

	// Lower display cap to 3; UI holds top 3 rows [0, 1, 2] while SQLite still holds [3, 4].
	a.settings.recentlyMax = 3
	rec, err := st.ListRecentlyPlayed(3)
	if err != nil || len(rec) != 3 {
		t.Fatalf("ListRecentlyPlayed(3): len=%d err=%v", len(rec), err)
	}
	a.recentPlayed = rec

	// Deleting row[1] must backfill row[3] from SQLite so a.recentPlayed stays length 3.
	if err := a.deleteRecentlyPlayedItem(allRows[1].Key); err != nil {
		t.Fatalf("deleteRecentlyPlayedItem: %v", err)
	}
	if len(a.recentPlayed) != 3 {
		t.Fatalf("expected backfilled len 3, got %d: %+v", len(a.recentPlayed), a.recentPlayed)
	}
	if a.recentPlayed[0].Key != allRows[0].Key || a.recentPlayed[1].Key != allRows[2].Key || a.recentPlayed[2].Key != allRows[3].Key {
		t.Fatalf("unexpected backfilled order: got [%s, %s, %s], want [%s, %s, %s]",
			a.recentPlayed[0].Key, a.recentPlayed[1].Key, a.recentPlayed[2].Key,
			allRows[0].Key, allRows[2].Key, allRows[3].Key)
	}
}
