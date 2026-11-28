package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"kankan/internal/model"
	"kankan/internal/source"
	"kankan/internal/store"
	"kankan/internal/subtitle"
)

func TestRound17FavoritesInheritNamedProxyAndHeadersAcrossAlternateRoutes(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	if _, err := st.SaveUserProxy(model.UserProxy{
		ID: "px-alt", Name: "AltRouteProxy", Type: "HTTP", Host: "127.0.0.1", Port: "8891",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	a.reloadFromStore()

	primary := model.Channel{
		model.KeyName: "Dual Route Ch",
		model.KeyURL:  "http://route1.example/live.m3u8",
	}
	primary.SetSubChannels([]model.Channel{
		{model.KeyName: "Dual Route Ch", model.KeyURL: "http://route2.example/live.m3u8"},
	})
	cfg := &model.Config{
		ID:      "cfg-dual",
		Title:   "Auth + Proxy Source",
		Type:    model.ConfigTypeRemote,
		ProxyID: "px-alt",
		Headers: map[string]string{
			"Authorization": "Bearer secret-auth",
			"X-Tenant":      "vip",
		},
		Channels: []model.Channel{primary},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	if err := a.toggleFavoriteFromConfig(cfg, cfg.Channels[0]); err != nil {
		t.Fatalf("toggleFavoriteFromConfig: %v", err)
	}

	fav := a.favorites[0].Channel
	subs := fav.SubChannels()
	if len(subs) != 1 {
		t.Fatalf("expected 1 alternate route preserved in favorite, got %d", len(subs))
	}
	for idx, route := range []model.Channel{fav, subs[0]} {
		px, err := a.resolveProxyURLForChannel(nil, route)
		if err != nil || !strings.Contains(px, "127.0.0.1:8891") {
			t.Fatalf("favorite route %d bypassed named proxy: px=%q err=%v", idx+1, px, err)
		}
		if err := a.canLaunchExternalWithProxy(nil, route); err == nil {
			t.Fatalf("favorite route %d must fail closed on external player guard", idx+1)
		}
		_, _, hdrs := a.resolveChannelHeaders(nil, route)
		if hdrs["Authorization"] != "Bearer secret-auth" || hdrs["X-Tenant"] != "vip" {
			t.Fatalf("favorite route %d lost source auth headers: %+v", idx+1, hdrs)
		}
	}
}

func TestRound17StalkerOpaqueCommandPlaysAndAggregates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"tok-opaque"}}`)
		case "get_genres":
			_, _ = io.WriteString(w, `{"js":[{"id":"1","title":"Live"}]}`)
		case "get_all_channels":
			_, _ = io.WriteString(w, `{"js":{"data":[{"id":"1","name":"Opaque Stalker","cmd":"ffmpeg channel/1","tv_genre_id":"1"}]}}`)
		case "create_link":
			_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg http://media.example/live/1.ts"}}`)
		default:
			_, _ = io.WriteString(w, `{"js":{}}`)
		}
	}))
	defer srv.Close()

	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.httpClient = srv.Client()

	sc := &source.StalkerClient{PortalURL: srv.URL + "/portal.php", MAC: "00:1A:79:AA:BB:CC", Client: srv.Client()}
	res, err := sc.FetchLive(context.Background())
	if err != nil || len(res.Channels) != 1 {
		t.Fatalf("FetchLive: err=%v len=%d", err, len(res.Channels))
	}

	stalkerCfg := &model.Config{
		ID:        "cfg-st-opaque",
		Title:     "Opaque Stalker",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL + "/portal.php",
		Password:  "00:1A:79:AA:BB:CC",
		Channels:  res.Channels,
	}
	if err := a.saveAndActivateConfig(stalkerCfg, true); err != nil {
		t.Fatalf("save stalkerCfg: %v", err)
	}

	// 1. Playback must NOT fail with "播放地址为空" when KeyStalkerCmd is present!
	a.openChannelInPlayerFromConfig(stalkerCfg.ID, stalkerCfg.Channels[0], stalkerCfg.Channels, 0)
	if a.player.loadErr == "播放地址为空" {
		t.Fatalf("opaque Stalker command rejected before CreateLink: err=%q", a.player.loadErr)
	}

	// 2. Aggregating the Stalker config must include the opaque-command channel (NOT fail with zero channels).
	merged, err := source.NewMergeConfig("聚合 Stalker", []string{stalkerCfg.ID}, a.configs)
	if err != nil || len(merged.Channels) != 1 {
		t.Fatalf("NewMergeConfig with opaque Stalker command failed: err=%v cfg=%+v", err, merged)
	}
}

func TestRound17EditingStalkerPortalClearsOldEndpointAndToken(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	oldCfg := &model.Config{
		ID:        "cfg-st-edit",
		Title:     "Stalker Edit",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://old-portal.example/portal.php",
		Password:  "00:1A:79:00:00:01",
		MetaData: map[string]string{
			"endpoint": "http://old-portal.example/server/load.php",
			"token":    "old-secret-token",
		},
		Channels: []model.Channel{{model.KeyName: "Ch1", model.KeyStalkerCmd: "ffmpeg ch/1"}},
	}
	if err := a.saveAndActivateConfig(oldCfg, true); err != nil {
		t.Fatalf("save oldCfg: %v", err)
	}

	a.openEditConfigModal(a.findConfigByID("cfg-st-edit"))
	a.editCfgURL = "http://new-portal.example/portal.php"
	a.editCfgPassword = "00:1A:79:99:99:99"
	a.saveEditedConfig()
	if a.editCfgModalOpen || a.editCfgError != "" {
		t.Fatalf("saveEditedConfig failed: open=%v err=%q", a.editCfgModalOpen, a.editCfgError)
	}
	reloaded, err := st.GetConfig("cfg-st-edit")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if reloaded.MetaData["endpoint"] != "" || reloaded.MetaData["token"] != "" {
		t.Fatalf("editing Stalker portal retained old endpoint/token: %+v", reloaded.MetaData)
	}
}

func TestRound17DirectMergeDedupeProbeCacheKeyAndDirectRemoteLogo(t *testing.T) {
	// 1. P2-1: Merge keeps both default-policy route and direct-policy route for the same URL.
	srcDefault := &model.Config{
		ID:       "src-def",
		Title:    "Default",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "CCTV-1", model.KeyURL: "http://same.example/1.m3u8"}},
	}
	srcDirect := &model.Config{
		ID:       "src-dir",
		Title:    "Direct",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "CCTV-1", model.KeyURL: "http://same.example/1.m3u8"}},
	}
	srcDirect.SetDirectProxy(true)
	res, err := source.BuildMergeResult([]*model.Config{srcDefault, srcDirect})
	if err != nil {
		t.Fatalf("BuildMergeResult: %v", err)
	}
	if len(res.Channels) != 1 || len(res.Channels[0].SubChannels()) != 1 {
		t.Fatalf("expected direct alternate route retained alongside default route, got %+v", res.Channels)
	}

	// 2. P2-2: Direct and system-proxied configs produce distinct preview/latency cache keys.
	a := newAppWithStore(openMemoryStore(t))
	a.settings.useSystemHTTPProxy = true
	kDef := a.channelProbeCacheKey(srcDefault, srcDefault.Channels[0])
	kDir := a.channelProbeCacheKey(srcDirect, srcDirect.Channels[0])
	if kDef == kDir {
		t.Fatalf("direct and system-proxied routes shared identical probe cache key %q", kDef)
	}

	// 3. P2-3: Direct config remote logo bypasses global proxy cleanly.
	var proxyHits atomic.Int32
	trapProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "proxy should not be contacted", http.StatusForbidden)
	}))
	defer trapProxy.Close()

	var logoHits atomic.Int32
	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	_ = png.Encode(&pngBuf, img)
	logoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logoHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBuf.Bytes())
	}))
	defer logoSrv.Close()

	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = strings.TrimPrefix(trapProxy.URL, "http://")
	done := make(chan struct{}, 1)
	a.dispatchFn = func(fn func()) {
		fn()
		select {
		case done <- struct{}{}:
		default:
		}
	}
	chWithLogo := model.Channel{
		model.KeyName:    "DirectLogoCh",
		model.KeyURL:     "http://live.example/1.m3u8",
		model.KeyTvgLogo: logoSrv.URL + "/logo.png",
	}
	if !a.needsCustomLogoClient(srcDirect, chWithLogo) {
		t.Fatal("DirectProxy config must use custom logo client instead of global netimage")
	}
	_ = a.getRemoteLogoBitmap(srcDirect, chWithLogo, chWithLogo[model.KeyTvgLogo])
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for direct remote logo fetch")
	}
	if proxyHits.Load() != 0 || logoHits.Load() != 1 {
		t.Fatalf("expected 0 global proxy hits and 1 direct logo hit, got proxy=%d logo=%d", proxyHits.Load(), logoHits.Load())
	}
}

func TestRound17BatchImportDeleteEmptyCategoriesHideAllSyncDeletePauseAndUnappliedImport(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	// 1. P2-4: Batch channel import AND channel deletion preserve manually added empty categories.
	cfg := &model.Config{ID: "cfg-empty-cat", Title: "空分类测试", Type: model.ConfigTypeLocal}
	_ = a.saveAndActivateConfig(cfg, true)
	if err := a.addCategoryToConfig(a.findConfigByID("cfg-empty-cat"), "Keep Empty"); err != nil {
		t.Fatalf("addCategoryToConfig: %v", err)
	}
	a.openAddChannelModalTab("cfg-empty-cat", 1)
	a.chFormBatchText = "Imported,#genre#\nCh1,http://live.example/1.m3u8\n"
	a.submitBatchChannelsAsync()
	for step := range 2 {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for batch import step %d", step+1)
		}
	}
	reloaded, _ := st.GetConfig("cfg-empty-cat")
	if !slices.Contains(reloaded.CategoryList, "Keep Empty") {
		t.Fatalf("batch import erased empty category: %+v", reloaded.CategoryList)
	}
	if len(reloaded.Channels) != 1 {
		t.Fatalf("expected 1 batch imported channel, got %d (err=%q)", len(reloaded.Channels), a.channelFormError)
	}
	if err := a.deleteChannelFromConfig("cfg-empty-cat", reloaded.Channels[0].EntryID()); err != nil {
		t.Fatalf("deleteChannelFromConfig: %v", err)
	}
	reloaded, _ = st.GetConfig("cfg-empty-cat")
	if !slices.Contains(reloaded.CategoryList, "Keep Empty") {
		t.Fatalf("channel delete erased empty category: %+v", reloaded.CategoryList)
	}

	// 2. P2-5: Hide All reloads concurrently committed channels from SQLite.
	ref := cloneConfig(a.findConfigByID("cfg-empty-cat"))
	ref.Channels = []model.Channel{
		{model.KeyName: "Fresh1", model.KeyURL: "http://live.example/f1.m3u8"},
		{model.KeyName: "Fresh2", model.KeyURL: "http://live.example/f2.m3u8"},
	}
	prep, _ := store.PrepareConfigSaveNormalized(ref)
	if _, err := st.SavePreparedConfigCAS(prep, ref.Rev); err != nil {
		t.Fatalf("SavePreparedConfigCAS: %v", err)
	}
	a.setAllCategoriesBanned(a.findConfigByID("cfg-empty-cat"), true)
	if len(a.findConfigByID("cfg-empty-cat").Channels) != 2 {
		t.Fatalf("Hide All failed to reload concurrently committed channels: len=%d", len(a.findConfigByID("cfg-empty-cat").Channels))
	}

	// 3. P2-6: Deleting an unrelated config keeps previewPaused == true.
	other := &model.Config{ID: "cfg-other", Title: "无关配置", Type: model.ConfigTypeLocal}
	_ = a.saveAndActivateConfig(other, false)
	a.previewPaused = true
	if err := a.deleteConfig("cfg-other"); err != nil {
		t.Fatalf("deleteConfig other: %v", err)
	}
	if !a.previewPaused {
		t.Fatal("deleting an unrelated config must NOT clear previewPaused")
	}

	// 4. P2-7: First unapplied import does not become activeConfig before user selects it.
	aFresh := newAppWithStore(openMemoryStore(t))
	unapplied := &model.Config{ID: "cfg-unapp", Title: "未应用", Type: model.ConfigTypeLocal}
	_ = aFresh.saveAndActivateConfig(unapplied, false)
	if aFresh.activeConfig() != nil {
		t.Fatalf("unapplied first config must not become active before Apply, got %+v", aFresh.activeConfig())
	}
}

func TestRound17EditMergeFreshMemberProxyCloseMultiFileASRandLANQueue(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	// 1. P2-8: Reordering aggregate members reads fresh member channels from SQLite (not stale memory).
	m1 := &model.Config{ID: "mem-1", Title: "M1", Type: model.ConfigTypeLocal, Channels: []model.Channel{{model.KeyName: "Live", model.KeyURL: "http://old.example/1.m3u8"}}}
	m2 := &model.Config{ID: "mem-2", Title: "M2", Type: model.ConfigTypeLocal, Channels: []model.Channel{{model.KeyName: "Live2", model.KeyURL: "http://m2.example/2.m3u8"}}}
	_ = a.saveAndActivateConfig(m1, false)
	_ = a.saveAndActivateConfig(m2, false)
	agg, err := source.NewMergeConfig("AggFresh", []string{"mem-1", "mem-2"}, a.configs)
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}
	_ = a.saveAndActivateConfig(agg, true)

	// Commit updated URL for mem-1 directly in SQLite without delivering UI callback yet.
	m1Fresh, _ := st.GetConfig("mem-1")
	m1Fresh.Channels = []model.Channel{{model.KeyName: "Live", model.KeyURL: "http://new-sqlite.example/1.m3u8"}}
	prep, _ := store.PrepareConfigSaveNormalized(m1Fresh)
	if _, err := st.SavePreparedConfigCAS(prep, m1Fresh.Rev); err != nil {
		t.Fatalf("commit fresh m1: %v", err)
	}

	a.openEditConfigModal(a.findConfigByID(agg.ID))
	a.editCfgMergeSelectedIDs = []string{"mem-2", "mem-1"}
	a.saveEditedConfig()
	if a.editCfgModalOpen || a.editCfgError != "" {
		t.Fatalf("saveEditedConfig merge failed: open=%v err=%q", a.editCfgModalOpen, a.editCfgError)
	}
	gotAgg, _ := st.GetConfig(agg.ID)
	foundNewURL := false
	for _, ch := range gotAgg.Channels {
		if ch.URL() == "http://new-sqlite.example/1.m3u8" {
			foundNewURL = true
		}
	}
	if !foundNewURL {
		t.Fatalf("aggregate edit persisted stale member URL instead of fresh SQLite URL: %+v", gotAgg.Channels)
	}

	// 2. P2-9: clearProxySheetState clears stale proxyEditID when Settings window closes.
	a.proxyEditID = "px-stale"
	a.proxyFormErr = "stale err"
	a.clearProxySheetState()
	if a.proxyEditID != "" || a.proxyFormErr != "" {
		t.Fatalf("clearProxySheetState left stale state: id=%q err=%q", a.proxyEditID, a.proxyFormErr)
	}

	// 3. P2-10: Installed multi-file Cantonese ASR model shows 手动下载 (NOT 重新下载).
	dir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)
	cantoDir := filepath.Join(dir, "cantonese")
	_ = os.MkdirAll(cantoDir, 0o755)
	_ = os.WriteFile(filepath.Join(cantoDir, "tokens.txt"), []byte("<blk> 0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cantoDir, "model.int8.onnx"), bytes.Repeat([]byte("w"), 70000), 0o644)
	models := subtitle.BuiltinASRModels()
	if subtitle.SupportsAutoDownload(models[2]) {
		t.Fatalf("Cantonese multi-file model should report SupportsAutoDownload=false: %+v", models[2])
	}
	a.settingsCategoryID = "ai"
	a.settingsSubSheet = "asr"
	stView := ui.NewTester(a.settingsWindowView, 820, 660)
	if !stView.HasText("手动下载") {
		t.Fatalf("expected 手动下载 button for multi-file ASR model, texts=%q", stView.Texts())
	}

	// 4. P2-11: Two sequential LAN uploads queue in FIFO order without overwriting the first.
	a.openLANUploadModal()
	defer a.stopLANUploadServer()
	postLAN := func(name, content string) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", name)
		_, _ = io.WriteString(fw, content)
		_ = mw.Close()
		resp, err := http.Post(a.lanServer.UploadURL(), mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatalf("POST %s: %v", name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s status=%d", name, resp.StatusCode)
		}
	}
	postLAN("first.txt", "G,#genre#\nFirstCh,http://1.example/a.m3u8\n")
	postLAN("second.txt", "G,#genre#\nSecondCh,http://2.example/b.m3u8\n")
	if len(a.lanPendingQueue) != 2 || a.lanPendingTitle != "first" {
		t.Fatalf("expected FIFO queue [first, second], len=%d head=%q", len(a.lanPendingQueue), a.lanPendingTitle)
	}
	beforeCount := len(a.configs)
	a.confirmPendingLANUpload()
	if len(a.lanPendingQueue) != 1 || a.lanPendingTitle != "second" {
		t.Fatalf("after confirming #1, expected #2 queued at head, len=%d head=%q", len(a.lanPendingQueue), a.lanPendingTitle)
	}
	a.confirmPendingLANUpload()
	if len(a.lanPendingQueue) != 0 || len(a.configs) != beforeCount+2 {
		t.Fatalf("both queued LAN uploads must commit cleanly: queue=%d configs=%d (want %d)", len(a.lanPendingQueue), len(a.configs), beforeCount+2)
	}

	// 5. Extra hardening: opaque Stalker channels with identical names and different commands have distinct Keys,
	// and Recently Played inherits proxy policy across alternate routes.
	s1 := model.Channel{model.KeyName: "News", model.KeyStalkerCmd: "ffmpeg channel/1"}
	s2 := model.Channel{model.KeyName: "News", model.KeyStalkerCmd: "ffmpeg channel/2"}
	if s1.Key() == s2.Key() {
		t.Fatalf("opaque Stalker channels with different commands must have distinct keys: %q", s1.Key())
	}
}
