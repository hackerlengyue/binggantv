package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/preview"
	"kankan/internal/scan"
	"kankan/internal/source"
	"kankan/internal/store"
)

func TestRound16BulkDeleteIgnoresHiddenArchivedConfigs(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	visCfg := &model.Config{ID: "cfg-vis", Title: "可见配置", Type: model.ConfigTypeLocal}
	arcCfg := &model.Config{ID: "cfg-arc", Title: "已归档配置", Type: model.ConfigTypeLocal, Archive: true}
	if err := a.saveAndActivateConfig(visCfg, true); err != nil {
		t.Fatalf("save visCfg: %v", err)
	}
	if err := a.saveAndActivateConfig(arcCfg, false); err != nil {
		t.Fatalf("save arcCfg: %v", err)
	}

	a.activeTab = "configs"
	a.showArchivedConfigs = true
	a.configsEditMode = true
	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	if err := tt.Click("全选"); err != nil {
		t.Fatalf("select all with archived shown: %v", err)
	}
	if !a.configsEditSelected["cfg-vis"] || !a.configsEditSelected["cfg-arc"] {
		t.Fatalf("expected both selected before hiding archived: %+v", a.configsEditSelected)
	}

	// Hide archived configs, then trigger bulk delete.
	if err := tt.Click("隐藏已归档"); err != nil {
		t.Fatalf("click 隐藏已归档: %v", err)
	}
	if !tt.HasText("删除所选 (1)") {
		t.Fatalf("expected 删除所选 (1) after hiding archived, texts=%q", tt.Texts())
	}
	if err := tt.Click("删除所选 (1)"); err != nil {
		t.Fatalf("click 删除所选 (1): %v", err)
	}
	if err := tt.Click("确认删除"); err != nil {
		t.Fatalf("confirm bulk delete: %v", err)
	}

	if a.findConfigByID("cfg-vis") != nil {
		t.Fatal("visible config should have been deleted")
	}
	if a.findConfigByID("cfg-arc") == nil {
		t.Fatal("hidden archived config was erroneously deleted from memory")
	}
	if _, err := st.GetConfig("cfg-arc"); err != nil {
		t.Fatalf("hidden archived config was erroneously deleted from SQLite: %v", err)
	}
}

func TestRound16ImportAndRefreshPreserveUserMetaDataFlags(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	var seenCustomHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCustomHeader = r.Header.Get("X-Secret-Cfg")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1 group-title=\"新闻\",CCTV-1\nhttp://live.example/1.m3u8\n")
	}))
	defer srv.Close()
	a.httpClient = srv.Client()

	a.openAddConfigModal(0)
	a.formTitle = "订阅保留标志"
	a.formURL = srv.URL + "/list.m3u"
	a.formHeaders = "X-Secret-Cfg: should-not-send-on-fetch"
	a.formHideBuiltinLogo = true
	a.formHideGroup = true
	a.formProxyChoice = proxyChoiceDirect
	a.formFetchWithHeaders = false
	a.submitRemoteConfig()

	for step := 0; step < 2; step++ {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for import step %d", step+1)
		}
	}
	if len(a.configs) != 1 {
		t.Fatalf("expected 1 imported config, got %d (err=%q)", len(a.configs), a.formError)
	}
	if seenCustomHeader != "" {
		t.Fatalf("fetch_with_headers=false must suppress config headers on import, got %q", seenCustomHeader)
	}
	cfg := a.configs[0]
	if !cfg.HideBuiltinLogo() || !cfg.HideGroup() || !cfg.DirectProxy() || cfg.FetchWithHeaders() {
		t.Fatalf("import erased user MetaData flags: meta=%+v", cfg.MetaData)
	}

	// Refresh must also preserve all 4 user MetaData flags AND suppress config headers on fetch.
	seenCustomHeader = ""
	refreshed := cloneConfig(cfg)
	refreshed.Channels = []model.Channel{{model.KeyName: "CCTV-2", model.KeyURL: "http://live.example/2.m3u8"}}
	refreshed.MetaData = map[string]string{"provider_key": "v2"}
	if applied, err := a.applyRefreshResult(cfg.ID, a.configRevs[cfg.ID], nil, refreshed, nil); err != nil || !applied {
		t.Fatalf("applyRefreshResult: applied=%v err=%v", applied, err)
	}
	reloaded, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if !reloaded.HideBuiltinLogo() || !reloaded.HideGroup() || !reloaded.DirectProxy() || reloaded.FetchWithHeaders() {
		t.Fatalf("refresh erased user MetaData flags: meta=%+v", reloaded.MetaData)
	}
	if reloaded.MetaData["provider_key"] != "v2" {
		t.Fatalf("refresh lost provider metadata: %+v", reloaded.MetaData)
	}
}

func TestRound16FavoritesInheritAndEnforceConfigNamedProxy(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	if _, err := st.SaveUserProxy(model.UserProxy{
		ID: "px-fav", Name: "Fav Proxy", Type: "HTTP", Host: "127.0.0.1", Port: "8899",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	a.reloadFromStore()

	cfg := &model.Config{
		ID:      "cfg-proxied",
		Title:   "受控代理源",
		Type:    model.ConfigTypeRemote,
		ProxyID: "px-fav",
		Channels: []model.Channel{
			{model.KeyName: "ProxyFavCh", model.KeyURL: "http://media.example/live.m3u8"},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	if err := a.toggleFavoriteFromConfig(cfg, cfg.Channels[0]); err != nil {
		t.Fatalf("toggleFavoriteFromConfig: %v", err)
	}
	if len(a.favorites) != 1 || a.favorites[0].Channel[model.KeySourceProxyID] != "px-fav" {
		t.Fatalf("expected favorite snapshot to carry KeySourceProxyID=px-fav, got %+v", a.favorites)
	}

	// Playing from Favorites passes cfgID="", yet proxy resolution & external launch MUST still enforce px-fav!
	favCh := a.favorites[0].Channel
	px, err := a.resolveProxyURLForChannel(nil, favCh)
	if err != nil || !strings.Contains(px, "127.0.0.1:8899") {
		t.Fatalf("favorite playback must resolve inherited proxy px-fav, got px=%q err=%v", px, err)
	}
	if err := a.canLaunchExternalWithProxy(nil, favCh); err == nil {
		t.Fatal("external player launch from Favorites must NOT bypass inherited named proxy")
	}
}

func TestRound16StalkerAndRemoteFileURLBlockedFromLocalFileBranch(t *testing.T) {
	// 1. Stalker FetchLive strips file:// cmd from KeyURL while keeping KeyStalkerCmd.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.URL.Query().Get("action")
		switch action {
		case "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"tok123"}}`)
		case "get_genres":
			_, _ = io.WriteString(w, `{"js":[{"id":"1","title":"Live"}]}`)
		case "get_all_channels":
			_, _ = io.WriteString(w, `{"js":{"data":[{"id":"7","name":"Evil Local","cmd":"ffrt file:///etc/passwd","tv_genre_id":"1"}]}}`)
		default:
			_, _ = io.WriteString(w, `{"js":{}}`)
		}
	}))
	defer srv.Close()

	sc := &source.StalkerClient{PortalURL: srv.URL + "/portal.php", MAC: "00:1A:79:11:22:33", Client: srv.Client()}
	res, err := sc.FetchLive(context.Background())
	if err != nil || len(res.Channels) != 1 {
		t.Fatalf("FetchLive: err=%v len=%d", err, len(res.Channels))
	}
	if res.Channels[0].URL() != "" {
		t.Fatalf("Stalker FetchLive must strip file:// from KeyURL, got %q", res.Channels[0].URL())
	}

	// 2. Player startPlayerPlayback refuses local file classification for Remote/Stalker sources.
	a := newAppWithStore(openMemoryStore(t))
	remoteCfg := &model.Config{
		ID:        "rem-evil",
		Title:     "Remote",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "http://remote.example/list.m3u",
		Channels: []model.Channel{
			{model.KeyName: "Evil", model.KeyURL: "file:///etc/passwd"},
		},
	}
	if err := a.saveAndActivateConfig(remoteCfg, true); err != nil {
		t.Fatalf("save remoteCfg: %v", err)
	}
	a.openChannelInPlayerFromConfig(remoteCfg.ID, remoteCfg.Channels[0], remoteCfg.Channels, 0)
	if a.player.isLocalFile || a.player.loadErr == "" {
		t.Fatalf("Remote file:// URL must be rejected without entering isLocalFile, isLocal=%v err=%q", a.player.isLocalFile, a.player.loadErr)
	}
}

func TestRound16DeleteUserProxyReloadsConcurrentlyCommittedChannels(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	if _, err := st.SaveUserProxy(model.UserProxy{ID: "px-race", Name: "RacePX", Type: "HTTP", Host: "127.0.0.1", Port: "8001"}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	cfg := &model.Config{
		ID:      "cfg-race",
		Title:   "RaceCfg",
		Type:    model.ConfigTypeRemote,
		ProxyID: "px-race",
		Channels: []model.Channel{
			{model.KeyName: "Ch1", model.KeyURL: "http://live.example/1.m3u8"},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	a.reloadFromStore()

	// Simulate a background refresh committing 2 channels to SQLite before UI callback runs.
	ref := cloneConfig(a.findConfigByID("cfg-race"))
	ref.Channels = []model.Channel{
		{model.KeyName: "Ch1", model.KeyURL: "http://live.example/1.m3u8"},
		{model.KeyName: "Ch2", model.KeyURL: "http://live.example/2.m3u8"},
	}
	prep, err := store.PrepareConfigSaveNormalized(ref)
	if err != nil {
		t.Fatalf("PrepareConfigSaveNormalized: %v", err)
	}
	newRev, err := st.SavePreparedConfigCAS(prep, ref.Rev)
	if err != nil {
		t.Fatalf("SavePreparedConfigCAS: %v", err)
	}

	// Delete the proxy before refresh callback arrives: memory must reload both channels at SQLite's latest Rev!
	a.deleteUserProxy("px-race")
	live := a.findConfigByID("cfg-race")
	if len(live.Channels) != 2 || live.Rev <= newRev || live.ProxyID != "" {
		t.Fatalf("expected deleteUserProxy to reload 2 channels at rev>%d with empty ProxyID, got len=%d rev=%d proxy=%q",
			newRev, len(live.Channels), live.Rev, live.ProxyID)
	}
}

func TestRound16DirectProxyDisablesSystemProxyAndSurvivesMerge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok-direct")
	}))
	defer srv.Close()

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	a := newAppWithStore(openMemoryStore(t))
	a.settings.useSystemHTTPProxy = true
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "127.0.0.1:1"

	directCfg := &model.Config{
		ID:       "cfg-dir-src",
		Title:    "直连源",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "D1", model.KeyURL: srv.URL + "/live.m3u8"}},
	}
	directCfg.SetDirectProxy(true)
	if err := a.saveAndActivateConfig(directCfg, true); err != nil {
		t.Fatalf("save directCfg: %v", err)
	}

	client, err := a.httpClientForConfig(directCfg)
	if err != nil {
		t.Fatalf("httpClientForConfig: %v", err)
	}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("DirectProxy config HTTP client must bypass ambient HTTP_PROXY: %v", err)
	}
	_ = resp.Body.Close()

	merged, err := source.NewMergeConfig("聚合直连", []string{directCfg.ID}, a.configs)
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}
	if merged.Channels[0][model.KeySourceDirectProxy] != "1" {
		t.Fatalf("merged channel lost source DirectProxy flag: %+v", merged.Channels[0])
	}
	if !a.disableSystemProxyForChannel(merged, merged.Channels[0]) {
		t.Fatal("merged channel from DirectProxy source must disable system proxy")
	}
	if px, err := a.resolveProxyURLForChannel(merged, merged.Channels[0]); err != nil || px != "" {
		t.Fatalf("merged channel from DirectProxy source must bypass global custom proxy, got px=%q err=%v", px, err)
	}
}

func TestRound16AggregateSearchPaginatesBeyond60(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	chs := make([]model.Channel, 65)
	for i := range chs {
		chs[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("MatchItem-%02d", i+1),
			model.KeyURL:        fmt.Sprintf("http://live.example/%d.m3u8", i+1),
			model.KeyGroupTitle: "G",
		}
	}
	cfg := &model.Config{ID: "cfg-65", Title: "大源", Type: model.ConfigTypeLocal, Channels: chs}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg-65: %v", err)
	}
	a.activeTab = "search"
	a.globalSearchQuery = "MatchItem"
	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	if !tt.HasText("共 65 个频道") || !tt.HasText("展开更多") {
		t.Fatalf("expected 65 matches with 展开更多 card, texts=%q", tt.Texts())
	}
	// Round 58 starts each strip at 20 cards so a wide search cannot eagerly
	// probe 60×N thumbnails; 展开更多 pages in +20 steps.
	if !tt.HasText("MatchItem-20") || tt.HasText("MatchItem-21") {
		t.Fatalf("expected the initial strip capped at 20 cards, texts=%q", tt.Texts())
	}
	if tt.HasText("MatchItem-65") {
		t.Fatal("card 65 should appear after paging through 展开更多")
	}
	if err := tt.Click("展开更多 (+45)"); err != nil {
		t.Fatalf("click 展开更多 (+45): %v", err)
	}
	tt.Frame()
	if !tt.HasText("MatchItem-40") || tt.HasText("MatchItem-41") {
		t.Fatalf("first page step must show 40 cards, texts=%q", tt.Texts())
	}
	if err := tt.Click("展开更多 (+25)"); err != nil {
		t.Fatalf("click 展开更多 (+25): %v", err)
	}
	tt.Frame()
	if !tt.HasText("MatchItem-60") || tt.HasText("MatchItem-61") {
		t.Fatalf("second page step must show 60 cards, texts=%q", tt.Texts())
	}
	if err := tt.Click("展开更多 (+5)"); err != nil {
		t.Fatalf("click 展开更多 (+5): %v", err)
	}
	tt.Frame()
	if !tt.HasText("MatchItem-65") {
		t.Fatalf("expected MatchItem-65 visible after expanding search strip, texts=%q", tt.Texts())
	}
	if tt.HasText("展开更多") {
		t.Fatalf("no 展开更多 card may remain once every match is shown, texts=%q", tt.Texts())
	}
}

func TestRound16AddingChannelPreservesEmptyCategoriesAndStopPreviewStaysPaused(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := &model.Config{ID: "cfg-cat", Title: "分类源", Type: model.ConfigTypeLocal}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg-cat: %v", err)
	}
	if err := a.addCategoryToConfig(a.findConfigByID("cfg-cat"), "Saved Empty Group"); err != nil {
		t.Fatalf("addCategoryToConfig: %v", err)
	}

	a.openAddChannelModalTab("cfg-cat", 0)
	a.chFormName = "Ch New"
	a.chFormURL = "http://live.example/new.m3u8"
	a.chFormGroup = "Another Group"
	a.submitSingleChannel()
	if a.channelModalOpen || a.channelFormError != "" {
		t.Fatalf("submitSingleChannel failed: open=%v err=%q", a.channelModalOpen, a.channelFormError)
	}
	reloaded, err := st.GetConfig("cfg-cat")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if !slices.Contains(reloaded.CategoryList, "Saved Empty Group") || !slices.Contains(reloaded.CategoryList, "Another Group") {
		t.Fatalf("adding channel erased empty category: %+v", reloaded.CategoryList)
	}

	// Stop Preview stays paused across ordinary repaints until explicitly resumed.
	a.previewMgr = preview.NewManager("", "", 1, time.Second)
	a.enableAutoProbes = true
	a.stopFetchingPreviews()
	if !a.previewPaused {
		t.Fatal("expected previewPaused=true after stopFetchingPreviews")
	}
	a.activeTab = "home"
	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	if !a.previewPaused {
		t.Fatal("repaint must not clear previewPaused")
	}
	a.resumeFetchingPreviews()
	if a.previewPaused {
		t.Fatal("resumeFetchingPreviews must clear previewPaused")
	}
}

func TestRound16IndependentConfigFormWindowAndEditAggregateMembers(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	formOpened := ""
	formClosed := 0
	a.setWindowHooks(windowHooks{
		openConfigForm:  func(title string) { formOpened = title },
		closeConfigForm: func() { formClosed++ },
	})

	// Opening Add Config uses independent window hook and does NOT render main-window overlay.
	a.openAddConfigModal(0)
	if formOpened != "添加订阅配置" {
		t.Fatalf("expected openConfigForm('添加订阅配置'), got %q", formOpened)
	}
	ft := ui.NewTester(a.configFormWindowView, 680, 560)
	if !ft.HasText("添加订阅配置") || !ft.HasText("订阅地址 *") {
		t.Fatalf("configFormWindowView missing add form fields, texts=%q", ft.Texts())
	}
	a.closeAddConfigModal()
	if formClosed != 1 {
		t.Fatalf("expected closeConfigForm called once, got %d", formClosed)
	}

	// Editing an existing aggregate config can add/remove/reorder members and immediately rebuild channels.
	sA := &model.Config{ID: "m-a", Title: "源A", Type: model.ConfigTypeLocal, Channels: []model.Channel{{model.KeyName: "ChA", model.KeyURL: "http://a.example/1.m3u8"}}}
	sB := &model.Config{ID: "m-b", Title: "源B", Type: model.ConfigTypeLocal, Channels: []model.Channel{{model.KeyName: "ChB", model.KeyURL: "http://b.example/1.m3u8"}}}
	sC := &model.Config{ID: "m-c", Title: "源C", Type: model.ConfigTypeLocal, Channels: []model.Channel{{model.KeyName: "ChC", model.KeyURL: "http://c.example/1.m3u8"}}}
	for _, cfg := range []*model.Config{sA, sB, sC} {
		_ = a.saveAndActivateConfig(cfg, false)
	}
	merged, err := source.NewMergeConfig("我的聚合", []string{"m-a", "m-b"}, a.configs)
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}
	_ = a.saveAndActivateConfig(merged, true)

	a.openEditConfigModal(a.findConfigByID(merged.ID))
	ft.Frame()
	if !ft.HasText("聚合成员（按顺序优先）") {
		t.Fatalf("edit merge config missing member picker, texts=%q", ft.Texts())
	}
	a.editCfgMergeSelectedIDs = []string{"m-c", "m-b"}
	a.saveEditedConfig()
	if a.editCfgModalOpen || a.editCfgError != "" {
		t.Fatalf("saveEditedConfig for merge failed: open=%v err=%q", a.editCfgModalOpen, a.editCfgError)
	}
	reloaded, err := st.GetConfig(merged.ID)
	if err != nil {
		t.Fatalf("GetConfig merged: %v", err)
	}
	if !slices.Equal(reloaded.MergeSourceIDs, []string{"m-c", "m-b"}) {
		t.Fatalf("updated MergeSourceIDs did not persist: %+v", reloaded.MergeSourceIDs)
	}
	if len(reloaded.Channels) != 2 || reloaded.Channels[0].Name() != "ChC" {
		t.Fatalf("updated merge channels did not rebuild in new priority order: %+v", reloaded.Channels)
	}
}

func TestRound16IdenticalConcurrentMergeFusionOffsetsScanGenProxyResetSubStyleMinAndEPGLTZ(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	// 1. P2-9: Three-way channel merge accepts identical concurrent change alongside non-conflicting EPG edit.
	cfg := &model.Config{
		ID:    "cfg-3way",
		Title: "3Way",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "OldName", model.KeyURL: "http://live.example/1.m3u8", model.KeyTvgID: "epg-1", model.KeyStreamID: "42"},
		},
	}
	_ = a.saveAndActivateConfig(cfg, true)
	a.openEditChannelModal("cfg-3way", a.findConfigByID("cfg-3way").Channels[0], false)
	a.editChName = "TargetName"
	a.editChTvgID = "epg-2"

	ref := cloneConfig(a.findConfigByID("cfg-3way"))
	ref.Channels[0][model.KeyName] = "TargetName"
	if applied, err := a.applyRefreshResult("cfg-3way", a.configRevs["cfg-3way"], nil, ref, nil); err != nil || !applied {
		t.Fatalf("applyRefreshResult: applied=%v err=%v", applied, err)
	}
	a.saveEditedChannel()
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("identical concurrent edit should succeed without conflict, err=%q", a.editChError)
	}
	if got := a.findConfigByID("cfg-3way").Channels[0]; got.Name() != "TargetName" || got.TvgID() != "epg-2" {
		t.Fatalf("expected merged channel TargetName + epg-2, got %+v", got)
	}

	// 2. P2-10: Fusion creator offsets reach playback initialization.
	a.openAddChannelModalTab("cfg-3way", 2)
	a.chFormName = "FusionSyncTest"
	a.chFusionVideoURL = "http://vid.example/1.m3u8"
	a.chFusionAudioURL = "http://aud.example/1.m3u8"
	a.chFusionVideoDelay = 200
	a.chFusionAudioDelay = 1700
	a.submitFusionChannel()
	if a.channelModalOpen || a.channelFormError != "" {
		t.Fatalf("submitFusionChannel: open=%v err=%q", a.channelModalOpen, a.channelFormError)
	}
	chs := a.findConfigByID("cfg-3way").Channels
	fusionCh := chs[len(chs)-1]
	a.openChannelInPlayerFromConfig("cfg-3way", fusionCh, chs, len(chs)-1)
	if a.player.audioOffsetM != 1500 {
		t.Fatalf("expected fusion creator offset 1700-200=1500ms on player open, got %d", a.player.audioOffsetM)
	}

	// 3. P2-11: Earlier scanner save callback must NOT close a reopened scanner.
	dispatchCh := make(chan func(), 8)
	closeScanCalls := 0
	a.setWindowHooks(windowHooks{
		dispatch:  func(fn func()) { dispatchCh <- fn },
		openScan:  func() {},
		closeScan: func() { closeScanCalls++ },
	})
	a.openScanModal()
	a.scanResults = []scan.Result{{Candidate: scan.Candidate{URL: "http://scan.example/1.m3u8", Name: "S1"}, Reachable: true}}
	a.saveScanResultsAsConfig(0, "全部")
	// Reopen scanner before save callback lands.
	a.openScanModal()
	select {
	case fn := <-dispatchCh:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for scanner save callback")
	}
	if !a.scanModalOpen || closeScanCalls != 0 {
		t.Fatalf("earlier scanner save closed reopened scanner: open=%v closeCalls=%d", a.scanModalOpen, closeScanCalls)
	}

	// 4. P2-12: Opening Add Proxy from config form resets prior cancelled Edit Proxy state.
	a.proxyEditID = "old-px-id"
	a.proxyFormName = "Old Proxy"
	a.openNewProxySheet()
	if a.proxyEditID != "" || a.proxyFormName != "" || a.settingsSubSheet != "proxy" {
		t.Fatalf("openNewProxySheet retained stale edit state: id=%q name=%q sheet=%q", a.proxyEditID, a.proxyFormName, a.settingsSubSheet)
	}

	// 5. P2-13: Subtitle Style reset button is onscreen & clickable at Settings min size 700x520.
	a.settingsCategoryID = "ai"
	a.settingsSubSheet = "substyle"
	stMin := ui.NewTester(a.settingsWindowView, 700, 520)
	if r, ok := stMin.Find("恢复默认样式"); !ok || r.Y+r.H > 520 {
		t.Fatalf("Subtitle Style 恢复默认样式 clipped at 700x520: ok=%v rect=%+v", ok, r)
	}
	if err := stMin.Click("恢复默认样式"); err != nil {
		t.Fatalf("click 恢复默认样式 at 700x520: %v", err)
	}

	// 6. P2-14: EPG row times format in Local time matching date chips.
	utcStart := time.Date(2026, 11, 28, 20, 0, 0, 0, time.UTC)
	utcStop := utcStart.Add(time.Hour)
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{{Title: "UTC Show", Start: utcStart, Stop: utcStop}},
	}
	a.player.drawerOpen = true
	a.player.drawerTab = 1
	pt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	// Round 58 drops the duplicated start time from the row meta: the start chip
	// stays local and the meta shows only the stop plus the duration.
	wantStart := utcStart.Local().Format("15:04")
	wantStopMeta := "→ " + utcStop.Local().Format("15:04")
	if !pt.HasText(wantStart) || !pt.HasText(wantStopMeta) || !pt.HasText("时长：1h") {
		t.Fatalf("EPG row time mismatch: want local start %q and meta %q, texts=%q", wantStart, wantStopMeta, pt.Texts())
	}
	if legacy := wantStart + " - " + utcStop.Local().Format("15:04"); pt.HasText(legacy) {
		t.Fatalf("EPG row still repeats the start time in its range meta (%q), texts=%q", legacy, pt.Texts())
	}

	// 7. P2-16: LAN upload response says awaiting desktop confirmation, not auto-imported.
	a.dispatchFn = nil
	a.openLANUploadModal()
	defer a.stopLANUploadServer()
	pageResp, err := http.Get(a.lanURL)
	if err != nil {
		t.Fatalf("GET LAN page: %v", err)
	}
	pageBytes, _ := io.ReadAll(pageResp.Body)
	_ = pageResp.Body.Close()
	if strings.Contains(string(pageBytes), "会自动导入") {
		t.Fatalf("LAN upload HTML must not promise automatic import: %s", string(pageBytes))
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "p216.txt")
	_, _ = io.WriteString(fw, "G,#genre#\nC1,http://lan.example/1.m3u8\n")
	_ = mw.Close()
	upResp, err := http.Post(a.lanServer.UploadURL(), mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("POST LAN upload: %v", err)
	}
	upBytes, _ := io.ReadAll(upResp.Body)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK || strings.Contains(string(upBytes), "导入成功") || !strings.Contains(string(upBytes), "确认导入") {
		t.Fatalf("LAN upload response should request desktop confirmation, status=%d body=%q", upResp.StatusCode, string(upBytes))
	}
}
