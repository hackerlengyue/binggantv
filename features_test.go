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
	"runtime"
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

	tt := newUITester(t, a.view, 1080, 720)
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
	pt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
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
	a.publishUI(changePlayerChrome)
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
	a.publishUI(changePlayerCaptions)
	pt.Frame()
	if !pt.HasText("今晚突发新闻") || !pt.HasText("Breaking news tonight") {
		t.Fatalf("expected bilingual subtitle overlay lines, texts=%q", pt.Texts())
	}
	a.settings.subTranslationMode = "仅译文"
	a.publishUI(changeSettings | changePlayerCaptions)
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
	defer a.shutdown()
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
	tt := newUITester(t, a.view, 1080, 720)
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
	a.publishUI(changeSettings)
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
	stView := newUITester(t, a.settingsWindowView, 860, 620)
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
	ttMain := newUITester(t, a.view, 1080, 720)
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
		return a.player.channel != nil && a.dlnaLastReceivedURL == "http://live.example/cast.m3u8" &&
			a.ownsDLNAGuardProxyURL(a.player.channel.URL())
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
	qp := newUITester(t, a.quickPlayWindowView, 900, 720)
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
	favView := newUITester(t, func() { aFav.renderAddChannelModal() }, 900, 640)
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
	scanView := newUITester(t, aScan.scanWindowView, 960, 640)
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
	brView := newUITester(t, aBr.browserWindowView, 1100, 720)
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
	a.recentPlayed = recs

	a.openRecentlyPlayedAt(recs, 0)
	// Simulate store epoch change before worker completion publishes -> must NOT open stale player.
	a.storeEpoch.Add(1)
	takeUICompletion(t, dispatchCh)()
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
	cfg := a.activeConfig()
	if cfg == nil || len(cfg.Channels) < 2 {
		t.Fatal("expected demo config with >= 2 channels")
	}

	// Seed a cached disk thumbnail ONLY for channel 0 BEFORE creating
	// preview.Manager so startup disk-index recovery observes it deterministically.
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

	a.previewMgr = preview.NewManager(cacheDir, "", 1, time.Second)
	t.Cleanup(a.previewMgr.CancelAll)
	if _, ok := a.previewMgr.GetThumbnail(k0); !ok {
		t.Fatal("expected seeded thumbnail to load into memory cache")
	}

	a.forceChannelProbes(cfg, true, false)
	extra := a.pagesExtra()
	if _, ok := extra.manualPreviewKeys[k0]; !ok {
		t.Fatal("cached thumbnail key was not armed in manualPreviewKeys")
	}
	if _, ok := extra.manualPreviewKeys[k1]; ok {
		t.Fatal("uncached channel key should not be armed in manualPreviewKeys")
	}

	// Bumping config rev invalidates the armed refresh scope.
	a.bumpConfigRev(cfg.ID)
	if a.hasManualPreviewKey(cfg, k0) {
		t.Fatal("hasManualPreviewKey accepted stale key after config rev change")
	}
	if len(extra.manualPreviewKeys) != 0 {
		t.Fatal("stale manualPreviewKeys were not cleared")
	}

	a.forceChannelProbes(cfg, true, false)
	a.settings.customUserAgent = "manual-preview-network-change"
	if a.hasManualPreviewKey(cfg, k0) || len(extra.manualPreviewKeys) != 0 {
		t.Fatal("manual preview keys survived a network settings change")
	}
	a.settings.customUserAgent = ""

	// Re-arm and verify memory pressure clears manualPreviewKeys.
	if _, ok := a.previewMgr.GetThumbnail(k0); !ok {
		t.Fatal("expected seeded thumbnail to reload")
	}
	a.forceChannelProbes(cfg, true, false)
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
	tt := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountSearchPage(w)
	}), 800, 500)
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
	chView := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountChannelsPage(w)
	}), 900, 600)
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
	favView := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountFavoritesPage(w)
	}), 900, 600)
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
	a.setBatchSelected(itemSelectionID(cfg.Channels[0], false), true)
	a.openBatchMoveDialog(cfg.ID, cfg.Channels)
	a.batchMoveGroup = "bad,group"
	bmView := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountChannelsPage(w)
	}), 900, 600)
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
		qpView := newUITester(t, aQP.quickPlayWindowView, 760, 620)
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
	qpHView := newUITester(t, aQPHeaders.quickPlayWindowView, 760, 620)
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
	a.dispatchMu.Lock()
	a.dispatchFn = func(fn func()) { jobs <- fn }
	// Notices share the UI FIFO; run them inline so the four store
	// completions below stay the only jobs this test drains.
	a.dispatchUIFn = func(_ uiChange, fn func()) { fn() }
	a.dispatchMu.Unlock()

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
	a.recentPlayed = []model.RecentlyPlay{{Key: old.Key(), Channel: old}}
	a.openRecentlyPlayedAt(a.recentPlayed, 0)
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

	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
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

	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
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
	a.publishUI(changeNavigation)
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
	a.publishUI(changeCatalog)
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
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	if err := tt.Click("移动分组..."); err != nil {
		t.Fatal(err)
	}
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, cfg.Channels[1]), preview.LatencyEntry{Reachable: true, DelayMs: 20})
	tt.Frame()
	if got := len(a.homeChannelsProjection(cfg).items); got != 2 {
		t.Fatalf("probe did not reveal the second selected row: %d", got)
	}
	// The dialog's target-group field is focused on open: type the destination
	// through the input so the dialog's own signal carries it.
	tt.Type("Moved")
	tt.Frame()
	if a.batchMoveGroup != "Moved" {
		t.Fatalf("dialog target group = %q, want Moved", a.batchMoveGroup)
	}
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
	tt := newUITester(t, func() {
		ui.Button("Open menu").Key("channel-menu").Menu(func(m *ui.Menu) {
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

func TestChannelPinCategoryOrderRecentDeleteAndFavoritesGrouping(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()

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
	tt := newUITester(t, a.view, 1080, 720)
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
	a.publishUI(changeNavigation | changeCatalog)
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
	defer a.shutdown()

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
	tt := newUITester(t, a.view, 1080, 720)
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
	a.publishUI(changeNavigation | changeCatalog)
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
	a.reconcileRestoredModalState(store.BackupRestoreMerge, store.AllBackupSections(), a.activeConfigID)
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
	tt := newUITester(t, a.view, 1080, 720)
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
	tt := newUITester(t, a.view, minWindowWidth, minWindowHeight)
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

func TestDeletingRecentEntryRetiresQueuedPlayback(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	ch := model.Channel{model.KeyURL: "https://example.test/recent.m3u8"}
	a.recentPlayed = []model.RecentlyPlay{{Key: ch.Key(), Channel: ch}}
	jobs := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { jobs <- fn }
	a.openRecentlyPlayedAt(a.recentPlayed, 0)
	publish := takeUICompletion(t, jobs)

	if err := a.deleteRecentlyPlayedItem(ch.Key()); err != nil {
		t.Fatal(err)
	}
	publish()
	if a.player.sessionActive || len(a.recentPlayed) != 0 {
		t.Fatal("queued playback reopened a deleted history entry")
	}
}

func TestFavoritePinAndGroupEditFollowQueuedToggle(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()
	pinned := model.Channel{model.KeyName: "Pin", model.KeyURL: "https://example.test/pinned"}
	added := model.Channel{model.KeyName: "Add", model.KeyURL: "https://example.test/added"}
	if err := a.toggleFavoriteFromConfig(nil, pinned); err != nil {
		t.Fatal(err)
	}
	key := a.favorites[0].Key
	jobs := make(chan func(), 8)
	a.dispatchMu.Lock()
	a.dispatchFn = func(fn func()) { jobs <- fn }
	// Notices share the UI FIFO; run them inline so the queued store
	// mutations below stay the only jobs this test drains.
	a.dispatchUIFn = func(_ uiChange, fn func()) { fn() }
	a.dispatchMu.Unlock()

	if err := a.toggleFavoriteFromConfig(nil, added); err != nil {
		t.Fatal(err)
	}
	toggleComplete := takeUICompletion(t, jobs)
	// The queued toggle put Add first in SQLite, while the UI still has Pin first.
	a.pinFavoriteToTop(key)
	// Edit from the latest committed row after the reorder.
	if err := a.updateFavoriteGroup(key, "Updated"); err != nil {
		t.Fatal(err)
	}
	toggleComplete()
	takeUICompletion(t, jobs)()
	takeUICompletion(t, jobs)()
	favs, err := st.ListFavorites()
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range [][]model.Favorite{favs, a.favorites} {
		if len(got) != 2 || got[0].Key != key || got[0].Channel.Group() != "Updated" || got[1].Channel.URL() != added.URL() {
			t.Fatalf("favorite order and group after queued writes: %+v", got)
		}
	}
}

func TestSearchHistoryPersistenceQueuesBehindRestore(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})
	a.storeRestoreMu.Lock()
	locked := true
	defer func() {
		if locked {
			a.storeRestoreMu.Unlock()
		}
	}()
	submitted := make(chan struct{})
	go func() {
		a.recordGlobalSearchHistory("first")
		a.recordGlobalSearchHistory("second")
		close(submitted)
	}()
	select {
	case <-submitted:
	case <-time.After(3 * time.Second):
		t.Fatal("history submission waited for backup restore")
	}
	a.storeRestoreMu.Unlock()
	locked = false
	select {
	case <-a.storeSerialTail:
	case <-time.After(3 * time.Second):
		t.Fatal("queued search history was not saved")
	}
	reloaded := newAppWithStore(st)
	defer reloaded.shutdown()
	reloaded.loadPersistedStateFromStore()
	if got := reloaded.globalSearchHistory(); !slices.Equal(got, []string{"second", "first"}) {
		t.Fatalf("persisted search history was reordered: %v", got)
	}
}

func TestExportSafeEPGURLsDropsCredentialKeysAndPaths(t *testing.T) {
	const public = "https://epg.example.test/guide.xml?region=eu"
	urls := []string{public, public, "https://epg.example.test/series/cat/pw/guide.xml"}
	for _, key := range []string{"passwd", "key", "signature", "access_token", "refresh_token",
		"session", "mac", "api-key", "access_key", "auth_token", "id_token"} {
		urls = append(urls, "https://epg.example.test/guide.xml?"+key+"=fixture")
	}
	if got := exportSafeEPGURLs(urls); !slices.Equal(got, []string{public}) {
		t.Fatalf("exported guide URLs = %v, want only the public guide", got)
	}
}

func TestHomeProjectionHasNoRetryForUnprobeableOrCoolingChannels(t *testing.T) {
	unprobeable := model.Channel{model.KeyName: "Catalog only", model.KeyEntryID: "catalog", model.KeyStalkerCmd: "ffmpeg auto"}
	cooling := model.Channel{model.KeyName: "Radio", model.KeyEntryID: "radio", model.KeyURL: "https://example.test/radio"}
	a, cfg := newPreviewRefreshTestApp(t, unprobeable, cooling)
	a.enableAutoProbes = true
	a.previewPaused = false
	extra := a.pagesExtra()
	extra.homeFilterMask = homeFilterHD

	key := a.channelProbeCacheKey(cfg, cooling)
	a.previewMgr.RequestThumbnail(t.Context(), preview.ThumbnailRequest{Key: key, StreamURL: "-invalid", Force: true}, nil)
	waitPreviewRefreshTest(t, a)
	if busy, _ := a.previewMgr.IsPendingOrCooling(key); !busy {
		t.Fatal("fixture did not enter the thumbnail cooldown")
	}
	rev := a.homeChannelsProjection(cfg).rev
	if !extra.homeProjUntil.IsZero() || a.homeChannelsProjection(cfg).rev != rev {
		t.Fatalf("idle projection scheduled another pass at %v", extra.homeProjUntil)
	}
}

func TestHomeLargePlaylistProbeKeysSurviveLatencySort(t *testing.T) {
	channels := make([]model.Channel, 10_000)
	for i := range channels {
		id := fmt.Sprintf("channel-%d", i)
		channels[i] = model.Channel{model.KeyEntryID: id, model.KeyURL: "https://example.test/" + id}
	}
	a, cfg := newPreviewRefreshTestApp(t, channels...)
	extra := a.pagesExtra()
	extra.homeSortMode = homeSortLatency
	a.homeChannelsProjection(cfg)
	if got := len(extra.probeKeys); got != len(channels) {
		t.Fatalf("cached %d keys, want %d", got, len(channels))
	}
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, channels[len(channels)-1]), preview.LatencyEntry{Reachable: true, DelayMs: 1})
	if first := a.homeChannelsProjection(cfg).items[0].EntryID(); first != channels[len(channels)-1].EntryID() {
		t.Fatalf("latency sort placed %s first", first)
	}
	if got := len(extra.probeKeys); got != len(channels) {
		t.Fatalf("retained %d keys after rebuilding projection, want %d", got, len(channels))
	}
}
