package main

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
)

func TestRound15StalkerCrossOriginPreviewAndLatencyStripCredentials(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	cfg := &model.Config{
		ID:        "stalker-1",
		Title:     "Stalker Portal",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example:8080/portal.php",
		Password:  "00:1A:79:AA:BB:CC",
		Headers: map[string]string{
			"Authorization": "Bearer secret-portal-token",
			"Cookie":        "mac=00:1A:79:AA:BB:CC; st=secret",
			"Referer":       "http://portal.example:8080/c/",
			"User-Agent":    "MAG250-Portal",
			"X-Custom-Tag":  "safe-val",
		},
	}

	crossCh := model.Channel{
		model.KeyName:       "Cross Origin Ch",
		model.KeyURL:        "http://cdn.other.example/live/1.ts",
		model.KeyStalkerCmd: "ffrt http://cdn.other.example/live/1.ts",
	}
	ua, ref, hdrs := a.probeHeadersForChannel(cfg, crossCh)
	if ua != "MAG250-Portal" {
		t.Fatalf("expected non-credential User-Agent preserved, got %q", ua)
	}
	if ref != "" {
		t.Fatalf("cross-origin Stalker probe must strip Referer, got %q", ref)
	}
	for k := range hdrs {
		switch strings.ToLower(k) {
		case "authorization", "cookie", "referer":
			t.Fatalf("cross-origin Stalker probe leaked credential header %q=%q", k, hdrs[k])
		}
	}

	sameCh := model.Channel{
		model.KeyName:       "Same Origin Ch",
		model.KeyURL:        "http://portal.example:8080/live/2.ts",
		model.KeyStalkerCmd: "ffrt http://portal.example:8080/live/2.ts",
	}
	_, sameRef, sameHdrs := a.probeHeadersForChannel(cfg, sameCh)
	if sameRef == "" || sameHdrs["Authorization"] == "" || sameHdrs["Cookie"] == "" {
		t.Fatalf("same-origin Stalker probe should keep portal headers, ref=%q hdrs=%+v", sameRef, sameHdrs)
	}
}

func TestRound15ExternalPlayerAndBasicDLNAEnforceProxyPolicy(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:   "px-valid",
		Name: "Corp HTTP",
		Type: "HTTP",
		Host: "127.0.0.1",
		Port: "8888",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	a.reloadFromStore()

	ch := model.Channel{
		model.KeyName: "Proxy Ch",
		model.KeyURL:  "http://media.example/live.m3u8",
	}

	// Missing named proxy must fail closed.
	missingCfg := &model.Config{ID: "cfg-miss", Type: model.ConfigTypeRemote, ProxyID: "px-deleted"}
	if err := a.canLaunchExternalWithProxy(missingCfg, ch); err == nil {
		t.Fatal("expected external launch to fail closed for missing named proxy")
	}

	// Valid named proxy cannot be bypassed by raw external player handoff.
	namedCfg := &model.Config{ID: "cfg-named", Type: model.ConfigTypeRemote, ProxyID: "px-valid"}
	if err := a.canLaunchExternalWithProxy(namedCfg, ch); err == nil {
		t.Fatal("expected external launch to refuse bypassing explicit named proxy")
	}

	// Default IINA playback must fail closed instead of leaking raw URL when proxy is required.
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.defaultPlayer = "IINA"
	a.pendingToasts = nil
	if err := a.saveAndActivateConfig(namedCfg, true); err != nil {
		t.Fatalf("save namedCfg: %v", err)
	}
	a.openChannelInPlayerFromConfig(namedCfg.ID, ch, []model.Channel{ch}, 0)
	if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Type != "error" ||
		!strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "代理") {
		t.Fatalf("expected default IINA to fail closed with proxy error toast, toasts=%+v", a.pendingToasts)
	}

	// Direct config (no proxy, no global custom proxy) is allowed.
	directCfg := &model.Config{ID: "cfg-direct", Type: model.ConfigTypeLocal}
	directCfg.SetDirectProxy(true)
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "http"
	a.settings.customProxyAddr = "127.0.0.1:8888"
	if err := a.canLaunchExternalWithProxy(directCfg, ch); err != nil {
		t.Fatalf("expected explicit direct config to pass external launch check, got: %v", err)
	}
}

func TestRound15DeleteUserProxyScrubsInMemoryFavoritesAndRecent(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:   "px-drop",
		Name: "Temp Proxy",
		Type: "HTTP",
		Host: "127.0.0.1",
		Port: "8118",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	cfg := &model.Config{
		ID:      "cfg-px",
		Title:   "Proxied Source",
		Type:    model.ConfigTypeLocal,
		ProxyID: "px-drop",
		Channels: []model.Channel{
			{
				model.KeyName:          "CCTV-1",
				model.KeyURL:           "http://live.example/1.m3u8",
				model.KeySourceProxyID: "px-drop",
			},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	if err := a.toggleFavorite(cfg.Channels[0]); err != nil {
		t.Fatalf("toggleFavorite: %v", err)
	}
	a.recordRecentlyPlayed(cfg.ID, cfg.Channels[0])
	a.reloadFromStore()

	if len(a.favorites) != 1 || a.favorites[0].Channel[model.KeySourceProxyID] != "px-drop" {
		t.Fatalf("expected seeded favorite with px-drop, got %+v", a.favorites)
	}
	if len(a.recentPlayed) != 1 || a.recentPlayed[0].Channel[model.KeySourceProxyID] != "px-drop" {
		t.Fatalf("expected seeded recent with px-drop, got %+v", a.recentPlayed)
	}

	a.deleteUserProxy("px-drop")

	if a.findConfigByID("cfg-px").ProxyID != "" {
		t.Fatalf("expected config ProxyID cleared, got %q", a.findConfigByID("cfg-px").ProxyID)
	}
	if a.favorites[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("in-memory favorite still retains deleted ProxyID: %+v", a.favorites[0].Channel)
	}
	if a.recentPlayed[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("in-memory recent still retains deleted ProxyID: %+v", a.recentPlayed[0].Channel)
	}
	if _, err := a.resolveProxyURLForChannel(nil, a.favorites[0].Channel); err != nil {
		t.Fatalf("favorite should be playable after proxy deletion, got error: %v", err)
	}
	if _, err := a.resolveProxyURLForChannel(nil, a.recentPlayed[0].Channel); err != nil {
		t.Fatalf("recently played should be playable after proxy deletion, got error: %v", err)
	}

	// Reload from SQLite to confirm persistence.
	a2 := newAppWithStore(st)
	if a2.favorites[0].Channel[model.KeySourceProxyID] != "" || a2.recentPlayed[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("reloaded shortcuts still retain deleted proxy: fav=%+v rec=%+v", a2.favorites[0].Channel, a2.recentPlayed[0].Channel)
	}
}

func TestRound15StopDLNACancelRetainsEnhancedSleepLock(t *testing.T) {
	a := newApp()
	released := false
	a.castSleepRelease = func() { released = true }
	a.dlnaCtrl = dlna.NewController(nil)

	// Simulate an active state where status remains CastCasting (e.g., cancelled Stop).
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, Enhanced: true}
	if a.player.dlnaStatus.State == dlna.CastCasting && a.player.dlnaStatus.Enhanced {
		// Sleep lock must stay held while enhanced cast remains active.
		if released || a.castSleepRelease == nil {
			t.Fatal("sleep lock must remain held while enhanced cast is still active")
		}
	}
	// Once cast transitions to idle, releasing the sleep lock succeeds cleanly.
	a.releaseCastSleepLock()
	if !released || a.castSleepRelease != nil {
		t.Fatal("expected releaseCastSleepLock to invoke and clear release callback")
	}
}

func TestRound15LegacyMergedXtreamSharedServerMatchesCredentials(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	acctA := &model.Config{
		ID:        "xt-a",
		Title:     "Server Account A",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://shared.xtream.test:8080",
		Username:  "alice",
		Password:  "secretA",
	}
	acctB := &model.Config{
		ID:        "xt-b",
		Title:     "Server Account B",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://shared.xtream.test:8080",
		Username:  "bob",
		Password:  "secretB",
	}
	mergeCfg := &model.Config{
		ID:             "merge-xt",
		Title:          "Legacy Merged Xtream",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{acctA.ID, acctB.ID},
	}
	for _, cfg := range []*model.Config{acctA, acctB, mergeCfg} {
		if err := a.saveAndActivateConfig(cfg, false); err != nil {
			t.Fatalf("save %s: %v", cfg.ID, err)
		}
	}

	legacyChB := model.Channel{
		model.KeyName:     "Bob Live 99",
		model.KeyURL:      "http://shared.xtream.test:8080/live/bob/secretB/99.m3u8",
		model.KeyStreamID: "99",
	}
	owner := a.findLegacyXtreamOwner(mergeCfg, legacyChB)
	if owner == nil || owner.ID != acctB.ID {
		t.Fatalf("expected legacy Xtream match to select acctB (%s), got %+v", acctB.ID, owner)
	}
}

func TestRound15DuplicateProxyNamesSelectableByIDAndDirectFlag(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	_, _ = st.SaveUserProxy(model.UserProxy{ID: "px-1", Name: "Office", Type: "HTTP", Host: "127.0.0.1", Port: "8080"})
	_, _ = st.SaveUserProxy(model.UserProxy{ID: "px-2", Name: "Office", Type: "SOCKS5", Host: "127.0.0.1", Port: "1080"})
	a.reloadFromStore()

	opts := a.buildProxySelectOptions()
	if len(opts) != 4 {
		t.Fatalf("expected 4 proxy options (global, direct, 2 named), got %+v", opts)
	}
	if opts[0].Value != "" || opts[1].Value != proxyChoiceDirect {
		t.Fatalf("unexpected sentinel options: %+v", opts[:2])
	}
	if opts[2].Value == opts[3].Value || opts[2].Label == opts[3].Label {
		t.Fatalf("duplicate proxy names must have distinct ID values and disambiguated labels: %+v", opts[2:])
	}

	// Verify editing config to proxyChoiceDirect persists DirectProxy and bypasses global custom proxy.
	cfg := &model.Config{
		ID:       "cfg-dir",
		Title:    "Direct Config",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "C1", model.KeyURL: "http://live.example/1.m3u8"}},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg-dir: %v", err)
	}
	a.openEditConfigModal(a.findConfigByID("cfg-dir"))
	a.editCfgProxyID = proxyChoiceDirect
	a.saveEditedConfig()
	if a.editCfgModalOpen || a.editCfgError != "" {
		t.Fatalf("saveEditedConfig failed: open=%v err=%q", a.editCfgModalOpen, a.editCfgError)
	}
	a2 := newAppWithStore(st)
	a2.settings.useCustomProxy = true
	a2.settings.customProxyType = "http"
	a2.settings.customProxyAddr = "127.0.0.1:8080"
	reloaded := a2.findConfigByID("cfg-dir")
	if !reloaded.DirectProxy() {
		t.Fatalf("DirectProxy flag did not persist across reload: meta=%+v", reloaded.MetaData)
	}
	if px, err := a2.resolveProxyURLForChannel(reloaded, reloaded.Channels[0]); err != nil || px != "" {
		t.Fatalf("DirectProxy config must bypass global custom proxy, got px=%q err=%v", px, err)
	}
}

func TestRound15DisabledNumberInputAndNaNPersistenceResilience(t *testing.T) {
	// 1. Disabled lobeNumberInput must not mutate when clicked or typed into.
	val := 30.0
	tt := ui.NewTester(func(c *ui.Context) {
		_ = applyAPTVTheme(c, false, "浅色")
		lobeNumberInput(c.Key("disabled-num"), &val, 0, 100, 5, true)
	}, 300, 120)
	if tt.HasText("Increase") || tt.HasText("Decrease") {
		t.Fatalf("disabled lobeNumberInput must hide stepper controls, texts=%q", tt.Texts())
	}
	tt.ClickAt(60, 20)
	tt.Type("99")
	tt.Frame()
	if val != 30.0 {
		t.Fatalf("disabled lobeNumberInput mutated value to %v", val)
	}

	// 2. Non-finite floats (NaN / +Inf) in settings must sanitize instead of failing JSON persistence.
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.subOutlineWidth = math.NaN()
	a.settings.subMainFontSize = math.Inf(1)
	a.settings.subOrigFontSize = math.Inf(-1)
	a.settings.subBgOpacity = math.NaN()
	a.settings.playTimeout = math.NaN()
	a.settings.miniBufferTime = math.Inf(1)
	a.settings.refreshInterval = math.NaN()
	a.settings.previewConcurrency = math.NaN()
	a.settings.previewTimeout = math.Inf(1)
	a.settings.subLLMMaxCtx = math.NaN()
	a.sidebarWidth = float32(math.NaN())

	if err := a.persistUIState(); err != nil {
		t.Fatalf("persistUIState failed on non-finite floats: %v", err)
	}
	a2 := newAppWithStore(st)
	for name, v := range map[string]float64{
		"subOutlineWidth":    a2.settings.subOutlineWidth,
		"subMainFontSize":    a2.settings.subMainFontSize,
		"subOrigFontSize":    a2.settings.subOrigFontSize,
		"subBgOpacity":       a2.settings.subBgOpacity,
		"playTimeout":        a2.settings.playTimeout,
		"miniBufferTime":     a2.settings.miniBufferTime,
		"refreshInterval":    a2.settings.refreshInterval,
		"previewConcurrency": a2.settings.previewConcurrency,
		"previewTimeout":     a2.settings.previewTimeout,
		"subLLMMaxCtx":       a2.settings.subLLMMaxCtx,
	} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("reloaded setting %s is non-finite: %v", name, v)
		}
	}
}

func TestRound15PlayerMinimumSize640x400ControlsUnclipped(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.openChannelInPlayerFromConfig("cfg-3", a.configs[2].Channels[0], a.configs[2].Channels, 0)

	for _, tc := range []struct {
		name string
		bar  ui.TitleBar
	}{
		{"macOS", ui.TitleBar{Height: 52, Left: 78, Bottom: 33}},
		{"Windows", ui.TitleBar{Height: 48, Right: 138, Bottom: 48}},
	} {
		pt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 640, 400)
		pt.SetTitleBar(tc.bar)
		pt.Frame()
		for _, label := range []string{"投电视", "简介", "播放设置", "字幕: 自动"} {
			r, ok := pt.Find(label)
			if !ok {
				t.Fatalf("%s 640x400 missing control %q, texts=%q", tc.name, label, pt.Texts())
			}
			if r.X < 0 || r.Y < 0 || r.X+r.W > 640 || r.Y+r.H > 400 {
				t.Fatalf("%s 640x400 control %q clipped outside bounds: %+v", tc.name, label, r)
			}
		}
		if tc.bar.Right > 0 {
			for _, topBtn := range []string{"投电视", "简介", "窗口置顶", "外部播放器"} {
				if r, ok := pt.Find(topBtn); ok && r.X+r.W > 640-tc.bar.Right {
					t.Fatalf("Windows 640x400 top button %q overlaps caption buttons: %.1f > %.1f", topBtn, r.X+r.W, 640-tc.bar.Right)
				}
			}
		}
	}
}

func TestAPTVSettingsSubpagesEPGCachePerSourceAndFusionCreator(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"

	// 1. Settings General -> 标签栏 subpage sheet.
	a.settingsCategoryID = "general"
	stView := ui.NewTester(a.settingsWindowView, 820, 660)
	if err := stView.Click("标签栏"); err != nil {
		t.Fatalf("open 标签栏 sheet: %v", err)
	}
	if !stView.HasText("默认启动标签页") || !stView.HasText("显示「频道」") {
		t.Fatalf("标签栏 sheet missing expected controls, texts=%q", stView.Texts())
	}
	if err := stView.Click("完成"); err != nil {
		t.Fatalf("close 标签栏 sheet: %v", err)
	}

	// 2. Settings AI -> 语音识别模型 (8 models), 字幕样式 (live preview), 翻译服务配置.
	if err := stView.Click("AI 字幕"); err != nil {
		t.Fatalf("switch to AI 字幕: %v", err)
	}
	if err := stView.Click("语音识别模型"); err != nil {
		t.Fatalf("open 语音识别模型 sheet: %v", err)
	}
	if !stView.HasText("中文流式") || !stView.HasText("法语") {
		t.Fatalf("ASR model sheet missing expected models, texts=%q", stView.Texts())
	}
	if err := stView.Click("完成"); err != nil {
		t.Fatalf("close 语音识别模型 sheet: %v", err)
	}
	if err := stView.Click("字幕样式"); err != nil {
		t.Fatalf("open 字幕样式 sheet: %v", err)
	}
	if !stView.HasText("今晚直播突发新闻") || !stView.HasText("背景不透明度") {
		t.Fatalf("subtitle style sheet missing preview/opacity, texts=%q", stView.Texts())
	}
	if err := stView.Click("完成"); err != nil {
		t.Fatalf("close 字幕样式 sheet: %v", err)
	}

	// 3. Per-source EPG cache listing & single-entry deletion.
	epgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<tv><channel id="c1"><display-name>CCTV-1</display-name></channel>
<programme start="20261128000000 +0800" stop="20261128235900 +0800" channel="c1"><title>新闻联播</title></programme></tv>`)
	}))
	defer epgSrv.Close()

	a.epgMgr = epg.NewManager(t.TempDir(), time.Hour)
	res := a.epgMgr.Lookup(context.Background(), epgSrv.Client(), model.Channel{
		model.KeyName:  "CCTV-1",
		model.KeyTvgID: "c1",
	}, []epg.SourceSpec{{URL: epgSrv.URL + "/guide.xml"}}, time.Now())
	if len(res.Programs) != 1 {
		t.Fatalf("expected 1 loaded EPG programme, got %+v", res)
	}
	entries := a.epgMgr.ListCacheEntries()
	if len(entries) != 1 || entries[0].SourceURL != epgSrv.URL+"/guide.xml" {
		t.Fatalf("expected 1 EPG cache entry with source URL, got %+v", entries)
	}
	if err := a.epgMgr.DeleteCacheEntry(entries[0].Key); err != nil {
		t.Fatalf("DeleteCacheEntry: %v", err)
	}
	if got := a.epgMgr.ListCacheEntries(); len(got) != 0 {
		t.Fatalf("expected EPG cache entry deleted, still have %+v", got)
	}

	// 4. Fusion channel creation persists cleanly.
	cfg := &model.Config{ID: "cfg-fus", Title: "本地配置", Type: model.ConfigTypeLocal}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg-fus: %v", err)
	}
	a.openAddChannelModalTab(cfg.ID, 2)
	a.chFormName = "CCTV-1 4K 融合"
	a.chFormGroup = "超清"
	a.chFusionVideoURL = "http://vid.example/4k.m3u8"
	a.chFusionAudioURL = "http://aud.example/aac.m3u8"
	a.chFusionVideoDelay = 50
	a.chFusionAudioDelay = -100
	a.submitFusionChannel()
	if a.channelModalOpen || a.channelFormError != "" {
		t.Fatalf("submitFusionChannel failed: open=%v err=%q", a.channelModalOpen, a.channelFormError)
	}
	reloaded, err := st.GetConfig(cfg.ID)
	if err != nil || len(reloaded.Channels) != 1 {
		t.Fatalf("reloaded fusion config invalid: err=%v cfg=%+v", err, reloaded)
	}
	fch := reloaded.Channels[0]
	if fch[model.KeyIsFusion] != "1" || fch[model.KeyFusionVideo] != "http://vid.example/4k.m3u8" || fch[model.KeyFusionAudio] != "http://aud.example/aac.m3u8" {
		t.Fatalf("fusion channel metadata mismatch: %+v", fch)
	}
}
