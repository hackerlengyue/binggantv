package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/browser"
	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/scan"
	"binggantv/internal/source"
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

func TestResolveChannelHeadersExplicitEmptyClears(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.customUserAgent = "GlobalUA"
	a.settings.customHTTPHeaders = "X-Token=global\nX-Stale=1\nUser-Agent=GlobalHeaderUA"

	lookup := func(hdrs map[string]string, name string) (string, bool) {
		for k, v := range hdrs {
			if strings.EqualFold(k, name) {
				return v, true
			}
		}
		return "", false
	}

	cfg := &model.Config{
		ID:      "cfg-header-clears",
		Title:   "配置",
		Type:    model.ConfigTypeRemote,
		Headers: map[string]string{"X-Token": "config-token", "X-Config": "config-value"},
	}
	ch := model.Channel{
		model.KeyName:       "Ch",
		model.KeyURL:        "http://example.com/live.m3u8",
		model.KeyHTTPHeader: "X-Token=\nX-Config=\nX-Chan=1\nuser-agent=chan-ua",
	}
	ua, _, hdrs := a.resolveChannelHeaders(cfg, ch)
	if ua != "chan-ua" {
		t.Fatalf("channel header UA should win, got %q", ua)
	}
	if v, ok := lookup(hdrs, "X-Token"); ok {
		t.Fatalf("explicit empty channel header must clear X-Token, got %q", v)
	}
	if v, ok := lookup(hdrs, "X-Config"); ok {
		t.Fatalf("explicit empty channel header must clear X-Config, got %q", v)
	}
	if v, ok := lookup(hdrs, "User-Agent"); ok {
		t.Fatalf("User-Agent must travel in the ua return, not headers, got %q", v)
	}
	if v, _ := lookup(hdrs, "X-Chan"); v != "1" {
		t.Fatalf("channel header X-Chan = %q, want 1", v)
	}
	if v, _ := lookup(hdrs, "X-Stale"); v != "1" {
		t.Fatalf("global header X-Stale = %q, want 1", v)
	}

	// Config layers apply in sorted key order, so case variants resolve to the
	// same winner on every call instead of following map iteration order.
	cfgCase := &model.Config{
		ID:      "cfg-header-case",
		Title:   "配置",
		Type:    model.ConfigTypeRemote,
		Headers: map[string]string{"x-token": "lower", "X-Token": "upper"},
	}
	_, _, hdrs = a.resolveChannelHeaders(cfgCase, model.Channel{model.KeyURL: "http://example.com/live.m3u8"})
	if v, _ := lookup(hdrs, "X-Token"); v != "lower" {
		t.Fatalf("sorted config headers should leave the last case variant, got %q", v)
	}
	count := 0
	for k := range hdrs {
		if strings.EqualFold(k, "X-Token") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("case-insensitive duplicate headers left %d entries: %+v", count, hdrs)
	}
}

func TestDisplayCredentialRedaction(t *testing.T) {
	got := redactDisplayURL("http://alice:s3cret@example.com:8080/live/alice/s3cret/42.ts?token=abc123")
	for _, secret := range []string{"alice", "s3cret", "abc123"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redactDisplayURL leaked %q in %q", secret, got)
		}
	}
	if !strings.Contains(got, "example.com:8080") {
		t.Fatalf("redactDisplayURL dropped the public host: %q", got)
	}

	got = redactDisplayURL("http://example.com:8080/live/alice/s3cret/42.ts")
	if !strings.Contains(got, "/live/***/***/") || strings.Contains(got, "alice") || strings.Contains(got, "s3cret") {
		t.Fatalf("redactDisplayURL did not mask Xtream path credentials: %q", got)
	}

	got = redactDisplayEndpoint("alice:s3cret@127.0.0.1:1080")
	if strings.Contains(got, "alice") || strings.Contains(got, "s3cret") {
		t.Fatalf("redactDisplayEndpoint leaked bare userinfo: %q", got)
	}
	if !strings.Contains(got, "127.0.0.1:1080") {
		t.Fatalf("redactDisplayEndpoint dropped the endpoint: %q", got)
	}

	got = redactDisplayHeaders("Authorization: Bearer abc.def\nCookie: sid=COOKIEVAL\nX-Api-Key: APIKEYVAL\nUser-Agent: Player/1.0")
	for _, secret := range []string{"abc.def", "COOKIEVAL", "APIKEYVAL"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redactDisplayHeaders leaked %q in %q", secret, got)
		}
	}
	if !strings.Contains(got, "User-Agent: Player/1.0") {
		t.Fatalf("redactDisplayHeaders should keep non-credential headers readable: %q", got)
	}

	// "=" and semicolon-separated header syntax must be masked identically.
	gotEq := redactDisplayHeaders("Authorization=Bearer eq-secret\nCookie=sid=EQCOOKIE; clearance=TWO\nUser-Agent=Player/2.0; X-Api-Key=EQAPIKEY")
	for _, secret := range []string{"eq-secret", "EQCOOKIE", "TWO", "EQAPIKEY"} {
		if strings.Contains(gotEq, secret) {
			t.Fatalf("redactDisplayHeaders leaked %q from '=' syntax in %q", secret, gotEq)
		}
	}
	if !strings.Contains(gotEq, "User-Agent: Player/2.0") {
		t.Fatalf("redactDisplayHeaders should keep non-credential '=' header readable: %q", gotEq)
	}
	if gotBad := redactDisplayHeaders("Bearer raw-unparseable-token"); strings.Contains(gotBad, "raw-unparseable-token") {
		t.Fatalf("redactDisplayHeaders leaked unparseable input: %q", gotBad)
	}
}

func TestRemoteLogoForwardProxyBlockedForRestrictedOrigin(t *testing.T) {
	proxyHit := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit = true
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxySrv.Close)

	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	baseClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
	}

	guarded, cleanup := remoteLogoGuardedClient(baseClient, logoHostPublic)
	t.Cleanup(cleanup)

	resp, err := guarded.Get("http://rebind.example/logo.png")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, errRemoteLogoBlocked) {
		t.Fatalf("public-origin proxied logo err = %v, want errRemoteLogoBlocked", err)
	}
	if proxyHit {
		t.Fatal("forward proxy was dialed for a restricted-origin logo fetch")
	}

	// Verify remoteLogoDialContext still blocks resolved private/loopback IPs directly.
	dialCalled := false
	dialCtx := remoteLogoDialContext(
		logoHostPublic,
		func(_ context.Context, _, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("169.254.169.254")}, nil
		},
		func(_ context.Context, _, _ string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("unexpected dial")
		},
	)
	if _, err := dialCtx(context.Background(), "tcp", "rebind.example:80"); !errors.Is(err, errRemoteLogoBlocked) {
		t.Fatalf("resolved private/loopback IP err = %v, want errRemoteLogoBlocked", err)
	}
	if dialCalled {
		t.Fatal("dialer was called for blocked resolved IP")
	}
}

func TestExportM3UPreservesExplicitUserAgentClear(t *testing.T) {
	a := newApp()
	a.settings.customUserAgent = "GlobalUA/1.0"
	cfg := &model.Config{
		ID:    "cfg-ua-clear",
		Title: "UA Clear",
		Type:  model.ConfigTypeRemote,
		Headers: map[string]string{
			"User-Agent": "OwnerUA/1.0",
			"Accept":     "video/*",
		},
	}
	ch := model.Channel{
		model.KeyName:       "NoUA",
		model.KeyURL:        "http://example.com/live.m3u8",
		model.KeyHTTPHeader: "User-Agent:\nAuthorization: Bearer SECRET_TOKEN",
	}

	ua, _, _, uaCleared := a.resolveChannelHeadersWithClear(cfg, ch)
	if ua != "" || !uaCleared {
		t.Fatalf("resolveChannelHeadersWithClear = (%q, cleared=%v), want (\"\", true)", ua, uaCleared)
	}

	content, exported, skipped, err := a.buildExportM3U(context.Background(), cfg, []model.Channel{ch}, nil, nil)
	if err != nil || exported != 1 || skipped != 0 {
		t.Fatalf("buildExportM3U = (exported=%d skipped=%d err=%v), want (1, 0, nil)", exported, skipped, err)
	}
	if strings.Contains(content, "SECRET_TOKEN") {
		t.Fatalf("buildExportM3U leaked credential header: %q", content)
	}
	if strings.Contains(content, "OwnerUA/1.0") {
		t.Fatalf("buildExportM3U leaked suppressed owner UA: %q", content)
	}
	parsed, err := m3u.ParseString(content)
	if err != nil {
		t.Fatalf("ParseString exported M3U: %v", err)
	}
	if len(parsed.Channels) != 1 {
		t.Fatalf("re-parsed channel count = %d, want 1", len(parsed.Channels))
	}
	uaAfter, _, hdrsAfter, uaClearedAfter := a.resolveChannelHeadersWithClear(nil, parsed.Channels[0])
	if uaAfter != "" || !uaClearedAfter {
		t.Fatalf("re-imported channel lost explicit User-Agent clear: ua=%q cleared=%v raw=%q", uaAfter, uaClearedAfter, parsed.Channels[0][model.KeyHTTPHeader])
	}
	if hdrsAfter["Accept"] != "video/*" {
		t.Fatalf("re-imported safe owner header Accept = %q, want video/*", hdrsAfter["Accept"])
	}
}

func TestSaveUserProxyFormPreservesHTTPSAndSOCKS5H(t *testing.T) {
	a := newApp()
	for _, tc := range []struct {
		inputType  string
		wantType   string
		wantScheme string
		host       string
		port       string
	}{
		{"HTTPS", "HTTPS", "https://", "proxy.example.com", "8443"},
		{"socks5h", "SOCKS5H", "socks5h://", "127.0.0.1", "1080"},
	} {
		a.proxyEditID = ""
		a.proxyFormName = tc.wantType + " Proxy"
		a.proxyFormType = tc.inputType
		a.proxyFormHost = tc.host
		a.proxyFormPort = tc.port
		a.proxyFormUser = ""
		a.proxyFormPass = ""
		a.proxyFormErr = ""
		a.saveUserProxyForm()
		if a.proxyFormErr != "" {
			t.Fatalf("saveUserProxyForm(%s) failed: %s", tc.inputType, a.proxyFormErr)
		}
		got := a.userProxies[len(a.userProxies)-1]
		if got.Type != tc.wantType {
			t.Fatalf("saved UserProxy.Type = %q, want %q", got.Type, tc.wantType)
		}
		if !strings.HasPrefix(got.URLString(), tc.wantScheme) {
			t.Fatalf("saved UserProxy.URLString() = %q, want prefix %q", got.URLString(), tc.wantScheme)
		}
	}
}

func TestScrubModalErrorCredentials(t *testing.T) {
	raw := "http://alice:s3cret@example.com:8080/live/alice/s3cret/12.ts?token=SECRETVAL\n" +
		"Authorization: Bearer abc.def\n" +
		"Cookie: sid=COOKIEVAL\n" +
		"proxy: socks5://bob:hunter2@127.0.0.1:1080"
	got := scrubModalErrorCredentials(raw)
	for _, secret := range []string{"alice", "s3cret", "SECRETVAL", "abc.def", "COOKIEVAL", "bob", "hunter2"} {
		if strings.Contains(got, secret) {
			t.Fatalf("scrubModalErrorCredentials leaked %q in %q", secret, got)
		}
	}
	for _, want := range []string{"***@example.com", "token=***", "Authorization: ***", "***@127.0.0.1:1080"} {
		if !strings.Contains(got, want) {
			t.Fatalf("scrubModalErrorCredentials lost %q: %q", want, got)
		}
	}
}

func TestQuickPlayDASHManifestPayloadGuardedRequest(t *testing.T) {
	pubURL, _ := url.Parse("https://media.example.com/manifest")
	guarded, cleanup := quickPlayGuardedSourceClient(&http.Client{Transport: &http.Transport{}}, pubURL)
	t.Cleanup(cleanup)
	if !source.IsRestrictedDialGuarded(guarded) {
		t.Fatal("public quickPlayGuardedSourceClient missing restricted dial guard")
	}
	originReq, _ := http.NewRequest(http.MethodGet, pubURL.String(), nil)
	originReq.Header.Set("Authorization", "Bearer top-secret")
	originReq.Header.Set("Cookie", "sid=abc")
	originReq.Header.Set("Referer", "https://media.example.com/watch")

	for _, blocked := range []string{
		"http://127.0.0.1:8080/internal.mpd",
		"http://192.168.1.10/lan.mpd",
		"http://169.254.169.254/latest/meta-data",
		"file:///etc/passwd",
	} {
		nextReq, _ := http.NewRequest(http.MethodGet, blocked, nil)
		if err := guarded.CheckRedirect(nextReq, []*http.Request{originReq}); err == nil {
			t.Fatalf("CheckRedirect allowed restricted target %q from public entry", blocked)
		}
	}

	crossReq, _ := http.NewRequest(http.MethodGet, "https://cdn.other.example/manifest.mpd", nil)
	crossReq.Header = originReq.Header.Clone()
	if err := guarded.CheckRedirect(crossReq, []*http.Request{originReq}); err != nil {
		t.Fatalf("CheckRedirect rejected public cross-origin redirect: %v", err)
	}
	for _, h := range []string{"Authorization", "Cookie", "Referer"} {
		if got := crossReq.Header.Get(h); got != "" {
			t.Fatalf("cross-origin redirect leaked %s=%q", h, got)
		}
	}

	// End-to-end: public entry redirecting to loopback must be blocked before hitting loopback.
	var touchedRestricted bool
	rtClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "media.example.com" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"http://127.0.0.1:9999/secret.mpd"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
			touchedRestricted = true
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/xml"}},
				Body:       io.NopCloser(strings.NewReader(`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"></MPD>`)),
				Request:    req,
			}, nil
		}),
	}
	if quickPlayDASHManifestPayload(t.Context(), rtClient, "https://media.example.com/script.php", map[string]string{"Authorization": "Bearer secret"}) {
		t.Fatal("quickPlayDASHManifestPayload accepted redirect to loopback")
	}
	if touchedRestricted {
		t.Fatal("quickPlayDASHManifestPayload sent request to restricted redirect target")
	}
	if quickPlayDASHManifestPayload(t.Context(), rtClient, "http://169.254.169.254/latest", nil) {
		t.Fatal("quickPlayDASHManifestPayload allowed metadata entry")
	}
}

func TestMergeConfigLogoTierAndLoopbackDialGuard(t *testing.T) {
	a := newApp()
	pubCfg := &model.Config{
		ID:        "pub-remote",
		Title:     "Public",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://public.example.com/list.m3u",
	}
	localCfg := &model.Config{
		ID:    "local-src",
		Title: "Local",
		Type:  model.ConfigTypeLocal,
	}
	mergeCfg := &model.Config{
		ID:             "merged",
		Title:          "Merged",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{pubCfg.ID, localCfg.ID},
	}
	a.setConfigs([]*model.Config{pubCfg, localCfg, mergeCfg})

	pubCh := model.Channel{model.KeyName: "Pub", model.KeyURL: "https://public.example.com/1.m3u8", model.KeyMergeSourceID: pubCfg.ID}
	localCh := model.Channel{model.KeyName: "Loc", model.KeyURL: "http://127.0.0.1:8080/1.m3u8", model.KeyMergeSourceID: localCfg.ID}
	orphanCh := model.Channel{model.KeyName: "Orphan", model.KeyURL: "https://public.example.com/2.m3u8"}

	if got := logoOriginTier(mergeCfg, pubCh); got != logoHostPublic {
		t.Fatalf("logoOriginTier(mergeCfg) = %v, want logoHostPublic", got)
	}
	if got := a.logoOriginTierForChannel(mergeCfg, pubCh); got != logoHostPublic {
		t.Fatalf("logoOriginTierForChannel(pub member) = %v, want logoHostPublic", got)
	}
	if got := a.logoOriginTierForChannel(mergeCfg, orphanCh); got != logoHostPublic {
		t.Fatalf("logoOriginTierForChannel(no member) = %v, want logoHostPublic", got)
	}
	if got := a.logoOriginTierForChannel(mergeCfg, localCh); got != logoHostLoopback {
		t.Fatalf("logoOriginTierForChannel(local member) = %v, want logoHostLoopback", got)
	}

	// Unconditional guardRemoteLogoTransport even for logoHostLoopback:
	proxyHit := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit = true
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxySrv.Close)
	proxyURL, _ := url.Parse(proxySrv.URL)
	baseClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	guarded, cleanup := remoteLogoGuardedClient(baseClient, logoHostLoopback)
	t.Cleanup(cleanup)
	resp, err := guarded.Get("http://logo.example.com/icon.png")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, errRemoteLogoBlocked) || proxyHit {
		t.Fatalf("logoHostLoopback proxied fetch = (err=%v, proxyHit=%v), want errRemoteLogoBlocked and no proxy hit", err, proxyHit)
	}

	// Resolved metadata/link-local addresses must be blocked even on logoHostLoopback.
	dialCalled := false
	dialCtx := remoteLogoDialContext(
		logoHostLoopback,
		func(_ context.Context, _, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("100.100.100.200")}, nil
		},
		func(_ context.Context, _, _ string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("unexpected dial")
		},
	)
	if _, err := dialCtx(context.Background(), "tcp", "rebind.example:80"); !errors.Is(err, errRemoteLogoBlocked) || dialCalled {
		t.Fatalf("logoHostLoopback metadata dial = (err=%v, dialCalled=%v), want errRemoteLogoBlocked", err, dialCalled)
	}
}

func TestReadOnlyListURLLabelsRedactCredentials(t *testing.T) {
	secretURL := "http://alice:s3cret@example.com:8080/live/alice/s3cret/42.ts?token=TOK999"
	assertRedacted := func(name string, texts []string) {
		t.Helper()
		joined := strings.Join(texts, "\n")
		for _, secret := range []string{"s3cret", "TOK999"} {
			if strings.Contains(joined, secret) {
				t.Fatalf("%s leaked %q in rendered text: %q", name, secret, joined)
			}
		}
		if !strings.Contains(joined, "example.com:8080") {
			t.Fatalf("%s did not render redacted host in %q", name, joined)
		}
	}

	// 1. Quick Play history row (and verify Fill keeps full URL).
	a := newApp()
	a.quickPlayHistory = []quickPlayRecord{{ID: "qp-1", Name: "Secret Stream", URL: secretURL}}
	qp := ui.NewTester(a.quickPlayWindowView, 900, 600)
	qp.Frame()
	assertRedacted("quickplay history", qp.Texts())
	if err := qp.Click("填入"); err != nil {
		t.Fatalf("click quickplay fill: %v", err)
	}
	qp.Frame()
	if a.quickPlayURL != secretURL {
		t.Fatalf("quickplay fill URL = %q, want original %q", a.quickPlayURL, secretURL)
	}

	// 2. Add Channel from Favorites modal list.
	aFav := newApp()
	aFav.setConfigs([]*model.Config{{ID: "cfg1", Title: "Local", Type: model.ConfigTypeBlank}})
	aFav.favorites = []model.Favorite{{
		Key:     "fav-1",
		Channel: model.Channel{model.KeyName: "Fav Ch", model.KeyGroupTitle: "News", model.KeyURL: secretURL},
	}}
	aFav.channelModalOpen = true
	aFav.channelModalTab = 3
	favView := ui.NewTester(func(c *ui.Context) { aFav.renderAddChannelModal(c) }, 900, 640)
	favView.Frame()
	assertRedacted("add-from-favorites modal", favView.Texts())

	// 3. Scan modal results row.
	aScan := newApp()
	aScan.scanPhase = scan.PhaseCompleted
	aScan.scanTotal = 1
	aScan.scanCompleted = 1
	aScan.scanFound = 1
	aScan.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Name: "Scanned", URL: secretURL},
		Reachable: true,
		Meta:      scan.ProbeMetadata{Latency: 20 * time.Millisecond},
	}}
	scanView := ui.NewTester(aScan.scanWindowView, 960, 640)
	scanView.Frame()
	assertRedacted("scan results", scanView.Texts())

	// 4 & 5. Browser bookmark row and sniffed stream card.
	aBr := newApp()
	st := aBr.browserState()
	t.Cleanup(aBr.closeBrowserRuntime)
	st.showBookmarks = true
	st.bookmarks = []model.BrowserBookmark{{RecordID: "bm-1", Title: "BM", URL: secretURL}}
	st.showSniffer = true
	tab := st.activeTab()
	tab.collector.Add(browser.SniffedStream{URL: secretURL, Format: "TS", MediaMode: "live"})
	brView := ui.NewTester(aBr.browserWindowView, 1100, 720)
	brView.Frame()
	assertRedacted("browser bookmark and sniffed stream", brView.Texts())
}

func TestRecentlyPlayedAsyncResolutionUsesSingleIndexAndGuardsIntent(t *testing.T) {
	ch1 := model.Channel{model.KeyName: "Ch1", model.KeyURL: "http://new.example/1.m3u8", model.KeyEntryID: "e-1"}
	ch2 := model.Channel{model.KeyName: "Ch2", model.KeyURL: "http://new.example/2.m3u8", model.KeyEntryID: "e-2"}
	cfg := &model.Config{ID: "cfg-big", Type: model.ConfigTypeRemote, Title: "Big", Channels: []model.Channel{ch1, ch2}}
	recs := []model.RecentlyPlay{
		{Key: "r1", ConfigID: "cfg-big", Channel: model.Channel{model.KeyName: "Ch1", model.KeyURL: "http://old.example/1.m3u8", model.KeyEntryID: "e-1"}},
		{Key: "r2", ConfigID: "cfg-big", Channel: model.Channel{model.KeyName: "Ch2", model.KeyURL: "http://old.example/2.m3u8", model.KeyEntryID: "e-2"}},
	}

	indexBuilds := make(map[string]int)
	resolved, cfgIDs := resolveRecentChannelsWithSnapshots(recs, map[string]*model.Config{"cfg-big": cfg}, func(id string) {
		indexBuilds[id]++
	})
	if indexBuilds["cfg-big"] != 1 {
		t.Fatalf("index builds for cfg-big = %d, want 1", indexBuilds["cfg-big"])
	}
	if len(resolved) != 2 || resolved[0].URL() != ch1.URL() || resolved[1].URL() != ch2.URL() || cfgIDs[0] != "cfg-big" {
		t.Fatalf("resolved recent channels = %+v, want refreshed URLs", resolved)
	}

	// Verify openRecentlyPlayedAt runs off UI thread and discards stale launch if storeEpoch bumps.
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	a := newAppWithStore(st)
	a.disableVideoOpen = true
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	a.openRecentlyPlayedAt(recs, 0)
	// Simulate store epoch change before worker completion publishes -> must NOT open stale player.
	a.storeEpoch.Add(1)
	drainDispatchUntil(t, dispatchCh, 2*time.Second, func() bool {
		return len(dispatchCh) == 0
	})
	if a.player.sessionActive {
		t.Fatal("stale recent launch opened player after storeEpoch changed")
	}

	// Fresh launch with matching epoch succeeds and opens refreshed URL.
	a.openRecentlyPlayedAt(recs, 1)
	drainDispatchUntil(t, dispatchCh, 2*time.Second, func() bool {
		return a.player.sessionActive
	})
	if a.player.channel.URL() != ch2.URL() {
		t.Fatalf("opened recent channel URL = %q, want %q", a.player.channel.URL(), ch2.URL())
	}
}

func TestManualPreviewKeysScopedBoundedAndClearedOnPressure(t *testing.T) {
	cacheDir := t.TempDir()
	a := newApp()
	a.previewMgr = preview.NewManager(cacheDir, "", 1, time.Second)
	t.Cleanup(a.previewMgr.CancelAll)
	cfg := a.activeConfig()
	if cfg == nil || len(cfg.Channels) < 2 {
		t.Fatal("expected demo config with >= 2 channels")
	}

	// Seed a cached disk+memory thumbnail ONLY for channel 0; channel 1 is uncached.
	k0 := a.channelProbeCacheKey(cfg, cfg.Channels[0])
	k1 := a.channelProbeCacheKey(cfg, cfg.Channels[1])
	sum := sha256.Sum256([]byte(k0))
	thumbPath := filepath.Join(cacheDir, hex.EncodeToString(sum[:12])+".jpg")
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	f, err := os.Create(thumbPath)
	if err != nil {
		t.Fatalf("create thumb: %v", err)
	}
	if err := jpeg.Encode(f, img, nil); err != nil {
		_ = f.Close()
		t.Fatalf("encode jpeg: %v", err)
	}
	_ = f.Close()
	if _, ok := a.previewMgr.GetThumbnail(k0); !ok {
		t.Fatal("expected seeded thumbnail to load into memory cache")
	}

	a.forceChannelProbesKeyed(a, cfg, true, false)
	extra := a.pagesExtra()
	if _, ok := extra.manualPreviewKeys[k0]; !ok {
		t.Fatal("cached thumbnail key was not armed in manualPreviewKeys")
	}
	if _, ok := extra.manualPreviewKeys[k1]; ok {
		t.Fatal("uncached channel key should not be armed in manualPreviewKeys")
	}

	// Bumping config rev invalidates scope on consume.
	a.bumpConfigRev(cfg.ID)
	if a.consumeManualPreviewKey(k0) {
		t.Fatal("consumeManualPreviewKey accepted stale key after config rev change")
	}
	if len(extra.manualPreviewKeys) != 0 {
		t.Fatal("stale manualPreviewKeys were not cleared")
	}

	// Re-arm and verify memory pressure clears manualPreviewKeys.
	if _, ok := a.previewMgr.GetThumbnail(k0); !ok {
		t.Fatal("expected seeded thumbnail to reload")
	}
	a.forceChannelProbesKeyed(a, cfg, true, false)
	if len(extra.manualPreviewKeys) == 0 {
		t.Fatal("expected manualPreviewKeys armed before memory pressure")
	}
	a.handleMemoryPressure()
	if len(extra.manualPreviewKeys) != 0 {
		t.Fatal("handleMemoryPressure did not clear manualPreviewKeys")
	}
}

func TestCategoryEditsAndFavoriteTogglesRunSerializedOffUIThread(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &model.Config{
		ID:           "cfg-cat-async",
		Type:         model.ConfigTypeLocal,
		Title:        "Local",
		CategoryList: []string{"新闻", "体育"},
		Channels: []model.Channel{
			{model.KeyName: "Ch1", model.KeyURL: "http://example.com/1.m3u8", model.KeyGroupTitle: "新闻"},
			{model.KeyName: "Ch2", model.KeyURL: "http://example.com/2.m3u8", model.KeyGroupTitle: "体育"},
		},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}

	a := newAppWithStore(st)
	dispatchCh := make(chan func(), 32)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }
	memCfg := a.findConfigByID(cfg.ID)

	// 1. Add category off UI thread (worker CAS) and verify completion callback.
	addDone := make(chan error, 1)
	a.addCategoryToConfigAsync(memCfg, "电影", func(err error) { addDone <- err })
	drainDispatchUntil(t, dispatchCh, 2*time.Second, func() bool {
		return len(addDone) > 0
	})
	if err := <-addDone; err != nil {
		t.Fatalf("addCategoryToConfigAsync: %v", err)
	}
	if !categoryConfigHas(a.findConfigByID(cfg.ID), "电影") {
		t.Fatal("added category missing after async CAS commit")
	}

	// 2. Rename category off UI thread.
	renDone := make(chan error, 1)
	a.renameCategoryInConfigAsync(memCfg, "电影", "影视", func(err error) { renDone <- err })
	drainDispatchUntil(t, dispatchCh, 2*time.Second, func() bool {
		return len(renDone) > 0
	})
	if err := <-renDone; err != nil {
		t.Fatalf("renameCategoryInConfigAsync: %v", err)
	}
	if !categoryConfigHas(a.findConfigByID(cfg.ID), "影视") || categoryConfigHas(a.findConfigByID(cfg.ID), "电影") {
		t.Fatal("renamed category not reflected in config")
	}

	// 3. Serialized toggleBanCategory & favorite toggles off UI thread.
	a.toggleBanCategory(memCfg, "体育")
	drainDispatchUntil(t, dispatchCh, 2*time.Second, func() bool {
		return len(a.findConfigByID(cfg.ID).BanCategoryList) == 1
	})

	ch := memCfg.Channels[0]
	startFavRev := a.favoritesRev
	if err := a.toggleFavoriteFromConfig(memCfg, ch); err != nil {
		t.Fatalf("toggleFavoriteFromConfig(1): %v", err)
	}
	if err := a.toggleFavoriteFromConfig(memCfg, ch); err != nil {
		t.Fatalf("toggleFavoriteFromConfig(2): %v", err)
	}
	// Two rapid serialized toggles add then remove the favorite cleanly in FIFO order.
	drainDispatchUntil(t, dispatchCh, 2*time.Second, func() bool {
		return a.favoritesRev >= startFavRev+2
	})
	if len(a.favorites) != 0 {
		t.Fatalf("favorites len after add+remove serialized toggles = %d, want 0", len(a.favorites))
	}
}

func TestSearchCachesClearedOnEmptyQueryExitAndMemoryPressure(t *testing.T) {
	a := newApp()
	a.activeTab = "search"
	a.globalSearchQuery = "CCTV"

	// Populate search catalog, projection, and loweredChannels for multiple configs.
	proj := a.searchProjection("cctv", false)
	if !proj.valid {
		t.Fatal("expected valid search projection")
	}
	for _, cfg := range a.configs {
		_ = a.loweredChannelsForConfig(cfg)
	}
	extra := a.pagesExtra()
	if len(extra.searchCatalog) == 0 || len(extra.loweredChannels) < 2 {
		t.Fatalf("expected populated search caches: catalog=%d lowered=%d", len(extra.searchCatalog), len(extra.loweredChannels))
	}

	// 1. Leaving search tab clears searchCatalog, searchProj, and inactive loweredChannels.
	a.activeTab = "home"
	a.resetPrimaryTabSelection()
	if len(extra.searchCatalog) != 0 || extra.searchProj.valid {
		t.Fatal("search exit did not clear searchCatalog and searchProj")
	}
	if len(extra.loweredChannels) > 1 {
		t.Fatalf("search exit kept %d loweredChannels entries, want <= 1 (active config only)", len(extra.loweredChannels))
	}

	// 2. Empty query on search page clears caches too.
	a.activeTab = "search"
	_ = a.searchProjection("cctv", false)
	a.globalSearchQuery = ""
	tt := ui.NewTester(a.renderSearchPage, 800, 500)
	tt.Frame()
	if len(extra.searchCatalog) != 0 || extra.searchProj.valid {
		t.Fatal("empty search query did not clear searchCatalog and searchProj")
	}

	// 3. Memory pressure clears all loweredChannels including active config.
	_ = a.loweredChannelsForConfig(a.activeConfig())
	a.trimDesktopMemoryCaches()
	if len(extra.loweredChannels) != 0 {
		t.Fatalf("trimDesktopMemoryCaches left %d loweredChannels entries", len(extra.loweredChannels))
	}
}

func TestBrowserSnifferParksWhenHiddenOrBlank(t *testing.T) {
	origActive := browserHostWindowActive
	origAlive := browserWebViewAlive
	t.Cleanup(func() {
		browserHostWindowActive = origActive
		browserWebViewAlive = origAlive
	})
	browserWebViewAlive = func(wv *mygo.WebView) bool { return wv != nil }

	a := newApp()
	st := a.browserState()
	t.Cleanup(func() {
		st.mu.Lock()
		for _, tab := range st.tabs {
			tab.webView = nil
		}
		st.mu.Unlock()
		a.closeBrowserRuntime()
	})

	st.mu.Lock()
	st.hostWin = &mygo.Window{}
	tab := st.activeTabLocked()
	tab.webView = &mygo.WebView{}
	tab.viewGen = 1
	tab.url = "https://example.com/watch"
	st.mu.Unlock()

	// Active window on real page -> non-zero poll interval.
	browserHostWindowActive = func(*mygo.Window) bool { return true }
	if d := st.nextSnifferPollInterval(); d <= 0 {
		t.Fatalf("active page nextSnifferPollInterval = %v, want > 0", d)
	}

	// Hidden/minimized window -> parked (0).
	browserHostWindowActive = func(*mygo.Window) bool { return false }
	if d := st.nextSnifferPollInterval(); d != 0 {
		t.Fatalf("hidden window nextSnifferPollInterval = %v, want 0 (parked)", d)
	}

	// Visible window on blank/about:blank page -> parked (0).
	browserHostWindowActive = func(*mygo.Window) bool { return true }
	st.mu.Lock()
	tab.url = "about:blank"
	st.mu.Unlock()
	if d := st.nextSnifferPollInterval(); d != 0 {
		t.Fatalf("about:blank nextSnifferPollInterval = %v, want 0 (parked)", d)
	}
	st.mu.Lock()
	tab.url = ""
	st.mu.Unlock()
	if d := st.nextSnifferPollInterval(); d != 0 {
		t.Fatalf("empty URL nextSnifferPollInterval = %v, want 0 (parked)", d)
	}
}

func TestRemoteLogoSysProxyScopeCachedPerRenderPass(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8111")
	a := newApp()
	cfg := a.activeConfig()
	if cfg == nil {
		t.Fatal("expected active config")
	}
	cfg.Channels = make([]model.Channel, 12)
	for i := range cfg.Channels {
		cfg.Channels[i] = model.Channel{
			model.KeyName:    fmt.Sprintf("Ch-%d", i),
			model.KeyURL:     fmt.Sprintf("http://example.com/%d.m3u8", i),
			model.KeyTvgLogo: fmt.Sprintf("https://cdn.example.com/logo-%d.png", i%4),
		}
	}

	remoteLogoSysProxyScopeCalls.Store(0)
	endPass1 := a.beginRemoteLogoRenderPass()
	var keyPass1 string
	for _, ch := range cfg.Channels {
		k, ok := a.remoteLogoCacheKey(cfg, ch, ch[model.KeyTvgLogo], logoHostPublic)
		if !ok {
			t.Fatal("remoteLogoCacheKey failed on pass 1")
		}
		if keyPass1 == "" {
			keyPass1 = k
		}
	}
	endPass1()
	if got := remoteLogoSysProxyScopeCalls.Load(); got != 1 {
		t.Fatalf("pass 1 remoteLogoSysProxyScope calls = %d, want 1", got)
	}

	// Next pass picks up proxy env change immediately with 1 new computation.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8222")
	endPass2 := a.beginRemoteLogoRenderPass()
	keyPass2, ok := a.remoteLogoCacheKey(cfg, cfg.Channels[0], cfg.Channels[0][model.KeyTvgLogo], logoHostPublic)
	endPass2()
	if !ok {
		t.Fatal("remoteLogoCacheKey failed on pass 2")
	}
	if got := remoteLogoSysProxyScopeCalls.Load(); got != 2 {
		t.Fatalf("pass 2 remoteLogoSysProxyScope calls = %d, want 2", got)
	}
	if keyPass1 == keyPass2 {
		t.Fatalf("next render pass did not pick up HTTP_PROXY change: key=%q", keyPass2)
	}
}

func TestFilteredEmptyStateResetBatchMoveInlineErrorAndQuickPlaySubmit(t *testing.T) {
	// 1. Channels filtered empty state renders 重置 button and clears filter+query.
	a := newApp()
	a.searchQuery = "no-such-channel-xyz"
	a.selectedFilter = "央视"
	chView := ui.NewTester(a.renderChannelsPage, 900, 600)
	chView.Frame()
	if err := chView.Click("重置"); err != nil {
		t.Fatalf("filtered empty channels state click 重置: %v", err)
	}
	chView.Frame()
	if a.searchQuery != "" || a.selectedFilter != "" {
		t.Fatalf("reset button did not clear filters: query=%q filter=%q", a.searchQuery, a.selectedFilter)
	}

	// 2. Favorites filtered empty state renders 重置 button and clears favSearchQuery.
	a.favSearchQuery = "no-such-fav-xyz"
	favView := ui.NewTester(a.renderFavoritesPage, 900, 600)
	favView.Frame()
	if err := favView.Click("重置"); err != nil {
		t.Fatalf("filtered empty favorites state click 重置: %v", err)
	}
	favView.Frame()
	if a.favSearchQuery != "" {
		t.Fatalf("favorites reset button did not clear favSearchQuery=%q", a.favSearchQuery)
	}

	// 3. modal-batch-move shows inline error on invalid separator.
	cfg := a.activeConfig()
	cfg.Type = model.ConfigTypeLocal
	a.batchSelectMode = true
	a.batchMoveModalOpen = true
	a.batchMoveGroup = "bad,group"
	a.setBatchSelected(itemSelectionID(cfg.Channels[0], false), true)
	bmView := ui.NewTester(a.renderChannelsPage, 900, 600)
	bmView.Frame()
	if err := bmView.Click("移动"); err != nil {
		t.Fatalf("click 移动 in modal-batch-move: %v", err)
	}
	bmView.Frame()
	if a.pagesExtra().batchMoveError == "" {
		t.Fatal("modal-batch-move did not show inline error for invalid group separator")
	}
	if !bmView.HasText(a.pagesExtra().batchMoveError) {
		t.Fatalf("inline batch-move error %q not rendered inside modal", a.pagesExtra().batchMoveError)
	}

	// 4. Quick Play single-line inputs submit on Enter while multiline qp-headers keeps newline editing.
	for _, fieldLabel := range []string{"频道名称", "User-Agent", "Referer", "HTTP 代理", "SOCKS5 代理"} {
		aQP := newApp()
		aQP.quickPlayURL = "not-a-valid-url" // triggers synchronous validation error on submitQuickPlayNetwork
		qpView := ui.NewTester(aQP.quickPlayWindowView, 760, 620)
		qpView.Frame()
		if err := qpView.Click(fieldLabel); err != nil {
			t.Fatalf("focus quick play field %q: %v", fieldLabel, err)
		}
		qpView.Frame()
		qpView.Key(0, ui.KeyEnter)
		qpView.Frame()
		if aQP.quickPlayError == "" {
			t.Fatalf("pressing Enter in %q did not trigger submitQuickPlayNetwork", fieldLabel)
		}
	}
	// Multiline qp-headers must NOT submit on plain Enter.
	aQPHeaders := newApp()
	aQPHeaders.quickPlayURL = "not-a-valid-url"
	qpHView := ui.NewTester(aQPHeaders.quickPlayWindowView, 760, 620)
	qpHView.Frame()
	if err := qpHView.Click("HTTP 请求头"); err != nil {
		t.Fatalf("focus qp-headers: %v", err)
	}
	qpHView.Frame()
	qpHView.Key(0, ui.KeyEnter)
	qpHView.Frame()
	if aQPHeaders.quickPlayError != "" {
		t.Fatalf("plain Enter in multiline qp-headers unexpectedly submitted form: %q", aQPHeaders.quickPlayError)
	}
}

func takeUICompletion(t *testing.T, jobs <-chan func()) func() {
	t.Helper()
	select {
	case fn := <-jobs:
		return fn
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UI completion")
		return nil
	}
}

func TestFavoriteToggleReorderAndDeleteShareFIFO(t *testing.T) {
	a := newTestAppWithStore(t)
	channel := func(name string) model.Channel {
		return model.Channel{model.KeyName: name, model.KeyURL: "https://example.com/" + name}
	}
	for _, name := range []string{"A", "B", "C"} {
		if err := a.toggleFavoriteFromConfig(nil, channel(name)); err != nil {
			t.Fatal(err)
		}
	}
	listed := []model.Channel{a.favorites[0].Channel, a.favorites[1].Channel, a.favorites[2].Channel}
	keyA, keyC := a.favorites[0].Key, a.favorites[2].Key
	jobs := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { jobs <- fn }

	if err := a.toggleFavoriteFromConfig(nil, channel("D")); err != nil {
		t.Fatal(err)
	}
	a.moveFavoriteOrder(keyA, 1)
	if err := a.batchDeleteFavorites([]string{keyC}); err != nil {
		t.Fatal(err)
	}
	if !a.reorderListedFavorites(listed, []int{1}, len(listed)) {
		t.Fatal("drag reorder was refused")
	}
	for range 4 {
		takeUICompletion(t, jobs)()
	}

	stored, err := a.store.ListFavorites()
	if err != nil {
		t.Fatal(err)
	}
	names := func(favs []model.Favorite) []string {
		out := make([]string, 0, len(favs))
		for _, fav := range favs {
			out = append(out, fav.Channel.Name())
		}
		return out
	}
	want := []string{"A", "D", "B"}
	if got, persisted := names(a.favorites), names(stored); !slices.Equal(got, want) || !slices.Equal(persisted, want) {
		t.Fatalf("UI favorites = %v, SQLite favorites = %v, want both %v", got, persisted, want)
	}
}

func TestSerializedCommitPublicationUsesRestoreEpoch(t *testing.T) {
	for _, restoreCommitted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restoreCommitted=%t", restoreCommitted), func(t *testing.T) {
			a := newTestAppWithStore(t)
			jobs := make(chan func(), 8)
			a.dispatchFn = func(fn func()) { jobs <- fn }
			ch := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.com/news"}
			if err := a.toggleFavoriteFromConfig(nil, ch); err != nil {
				t.Fatal(err)
			}
			publish := takeUICompletion(t, jobs)
			a.storeRestorePending.Store(true)
			if restoreCommitted {
				a.storeEpoch.Add(1)
			}
			publish()
			if !restoreCommitted {
				if _, err := a.restoreBackup(a.store, []byte("invalid backup"), store.BackupRestoreMerge); err == nil {
					t.Fatal("expected fixture restore to fail")
				}
			}
			a.storeRestorePending.Store(false)
			if got := len(a.favorites); (got == 1) == restoreCommitted {
				t.Fatalf("UI has %d favorites after restoreCommitted=%t", got, restoreCommitted)
			}
		})
	}
}

func TestRecentlyPlayedLaunchYieldsToLaterExternalLaunch(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	jobs := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { jobs <- fn }
	old := model.Channel{model.KeyName: "Earlier", model.KeyURL: "https://example.com/earlier.m3u8"}
	later := model.Channel{model.KeyName: "Later", model.KeyURL: "https://example.com/later.m3u8", model.KeySourceDirectProxy: "1"}
	a.openRecentlyPlayedAt([]model.RecentlyPlay{{Channel: old}}, 0)
	publish := takeUICompletion(t, jobs)
	reqID := a.player.loadReqID
	var target string
	a.testLaunchExternalPlayer = func(_ player.ExternalPlayerKind, url string) error {
		target = url
		return nil
	}
	a.launchChannelInExternal("", later, player.ExternalVLC)
	if target != later.URL() || a.player.loadReqID != reqID {
		t.Fatalf("external launch target = %q, internal request = %d", target, a.player.loadReqID)
	}
	publish()
	if a.player.sessionActive || a.player.loadReqID != reqID {
		t.Fatal("older Recently Played result launched after the external player")
	}
}

func TestDLNABrowserHandoffRequiresRelayAndKeepsProxyClient(t *testing.T) {
	a := newTestAppWithStore(t)
	ch := model.Channel{model.KeyURL: "http://example.test/video"}
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.useSystemHTTPProxy = false
	a.setBrowserHandoffCookies(ch, newBrowserPlaybackCookieJar([]mygo.Cookie{
		{Name: "session", Value: "value", Domain: "example.test", Path: "/"},
	}))
	a.castToDLNADeviceAsync(dlna.Device{})
	if a.player.dlnaCastReqID != 0 || a.player.dlnaStatus.Error == "" {
		t.Fatal("direct cast should require enhanced relay without consulting the renderer")
	}

	a.player.playlist[0][model.KeyHTTPProxy] = "127.0.0.1:8080"
	a.player.dlnaEnhanced = true
	next, err := a.resolveDLNANextPreload(0)
	if err != nil {
		t.Fatal(err)
	}
	if !next.requiresRelay || next.proxyURL == "" || next.relayOptions.ProxyURL != "" || !clientHasBrowserHandoffCookies(next.relayOptions.HTTPClient) {
		t.Fatalf("cast did not preserve the proxied cookie transport: %+v", next.relayOptions)
	}
}

func TestDLNAActiveLiveSeekWindowSurvivesFailedReplacement(t *testing.T) {
	a := &app{}
	a.dlnaCastSeek.pending = map[uint64]dlnaCastSeekMeta{1: {}}
	a.commitDLNACastPendingSeekMetadata(1, 10)
	a.player.dlnaCastReqID = 2
	a.dlnaCastSeek.pending[2] = dlnaCastSeekMeta{finite: true, duration: time.Hour}
	a.discardDLNACastPendingSeekMetadata(2)
	if seek, dur := a.activeDLNACastSeekWindow(true, time.Hour); seek || dur != 0 {
		t.Fatalf("active live cast inherited local VOD seek window, seek=%v duration=%v", seek, dur)
	}
}
